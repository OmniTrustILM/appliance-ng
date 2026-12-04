package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/OmniTrustILM/appliance-ng/internal/kube"
	"github.com/OmniTrustILM/appliance-ng/internal/platform"
)

// ErrDatabaseUnreachable means the external database did not answer, so there is nothing to dump.
var ErrDatabaseUnreachable = errors.New("database unreachable")

var errDumpIncomplete = errors.New("the dump ended before pg_dump's completion trailer")

const (
	// dumpTrailer ends a complete plain dump; pg_dump 18 follows it with the \unrestrict line of its 63-character
	// key only.
	dumpTrailer = "\n--\n-- PostgreSQL database dump complete\n--"
	unrestrict  = `\unrestrict `
	// tailSize is how much of the end of a dump is kept to find the trailer in.
	tailSize = 256
)

// tailWriter passes writes on to w and keeps the last tailSize bytes written.
type tailWriter struct {
	w    io.Writer
	tail []byte
}

func (t *tailWriter) Write(p []byte) (int, error) {
	n, err := t.w.Write(p)
	t.tail = append(t.tail, p[max(0, n-tailSize):n]...)
	if over := len(t.tail) - tailSize; over > 0 {
		t.tail = append(t.tail[:0], t.tail[over:]...)
	}
	return n, err
}

// dumpTo runs a pg_dump into w and fails a stream that ends without pg_dump's completion trailer: an exec whose
// connection closes early without an exit status ends the stream as if pg_dump had succeeded.
func dumpTo(w io.Writer, run func(io.Writer) error) error {
	t := &tailWriter{w: w}
	if err := run(t); err != nil {
		return err
	}
	if !complete(t.tail) {
		return errDumpIncomplete
	}
	return nil
}

// complete reports whether tail, the end of a dump, ends with pg_dump's trailer, followed at most by an \unrestrict
// line whose newline shows its key is whole. The trailer's text alone may be a row of the data.
func complete(tail []byte) bool {
	if !bytes.HasSuffix(tail, []byte("\n")) {
		return false
	}
	s := strings.TrimRight(string(tail), "\n")
	if i := strings.LastIndexByte(s, '\n'); i >= 0 && strings.HasPrefix(s[i+1:], unrestrict) {
		s = strings.TrimRight(s[:i], "\n")
	}
	return strings.HasSuffix(s, dumpTrailer)
}

// Dumper moves the platform database in and out of a backup. Neither direction touches a disk: the dump streams
// from pg_dump into w, and r streams into psql.
type Dumper interface {
	Dump(ctx context.Context, w io.Writer) error
	Load(ctx context.Context, r io.Reader) error
}

// execFunc runs a command in a container, as kube.Exec does.
type execFunc func(ctx context.Context, cfg *rest.Config, c kube.Container, cmd []string, stdin io.Reader, stdout io.Writer) error

// The managed database, as the operator names it for the Platform.
const (
	managedClusterName = platform.Name + "-db"
	managedContainer   = "postgres"
)

var clusterGVK = schema.GroupVersionKind{Group: "postgresql.cnpg.io", Version: "v1", Kind: "Cluster"}

// psqlStopOnError makes psql stop at the first failing statement and exit with an error.
const psqlStopOnError = "ON_ERROR_STOP=1"

func dumpCommand(database string) []string {
	return []string{"pg_dump", "--no-owner", "--no-privileges", "--clean", "--if-exists", "-d", database}
}

func loadCommand(database string) []string {
	return []string{"psql", "-v", psqlStopOnError, "-d", database}
}

// recreateSQL ends the other sessions of the database, drops it and creates it empty for its owner. psql quotes the
// names it is given as variables; the CREATE is skipped when CloudNativePG created the database again in between.
const recreateSQL = "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = :'db' AND pid <> pg_backend_pid();\n" +
	"DROP DATABASE IF EXISTS :\"db\" WITH (FORCE);\n" +
	"SELECT format('CREATE DATABASE %I OWNER %I', :'db', :'owner') WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = :'db')\\gexec\n"

func recreateCommand(database, owner string) []string {
	return []string{"psql", "-v", psqlStopOnError, "-v", "db=" + database, "-v", "owner=" + owner, "-d", "postgres"}
}

// The wait for the replicas after a load: how often their replay is checked and how long they may take.
const (
	followPoll    = 2 * time.Second
	followTimeout = 10 * time.Minute
)

// walPositionSQL prints the primary's current WAL position; replicasCaughtUpSQL counts the replicas that have
// replayed it, given as a validated literal.
// primaryHoldsSQL prints t when a primary's current WAL position is at least the given one.
const (
	walPositionSQL      = "SELECT pg_current_wal_lsn();\n"
	replicasCaughtUpSQL = "SELECT count(*) FROM pg_stat_replication WHERE replay_lsn >= '%s'::pg_lsn;\n"
	primaryHoldsSQL     = "SELECT pg_current_wal_lsn() >= '%s'::pg_lsn;\n"
)

// walPosition matches the text form of a pg_lsn.
var walPosition = regexp.MustCompile(`^[0-9A-F]{1,8}/[0-9A-F]{1,8}$`)

type managedDumper struct {
	reader client.Reader
	cfg    *rest.Config
	exec   execFunc

	poll, followTimeout time.Duration
}

// NewManagedDumper dumps and loads the database the operator manages through CloudNativePG, by exec into the
// primary. It runs as the postgres superuser over the local socket, so no password is involved. reader must read
// the API server directly: it gets the Cluster once per call.
func NewManagedDumper(reader client.Reader, cfg *rest.Config) Dumper {
	return newManagedDumper(reader, cfg, kube.Exec)
}

func newManagedDumper(reader client.Reader, cfg *rest.Config, exec execFunc) *managedDumper {
	return &managedDumper{reader: reader, cfg: cfg, exec: exec, poll: followPoll, followTimeout: followTimeout}
}

// managedTarget is where the managed database runs: the primary's pod, the database and its owner, and how many
// replicas are ready.
type managedTarget struct {
	pod, database, owner string
	replicas             int64
}

func (t managedTarget) container() kube.Container {
	return kube.Container{Namespace: platform.Namespace, Pod: t.pod, Name: managedContainer}
}

func (d *managedDumper) Dump(ctx context.Context, w io.Writer) error {
	t, err := d.target(ctx)
	if err != nil {
		return err
	}
	err = dumpTo(w, func(out io.Writer) error {
		return d.exec(ctx, d.cfg, t.container(), dumpCommand(t.database), nil, out)
	})
	if err != nil {
		return fmt.Errorf("dump the managed database: %w", err)
	}
	return nil
}

// Load restores a dump on the primary as the application user, so what it creates is owned by that user, not by
// postgres, and then waits until the ready replicas have replayed it.
func (d *managedDumper) Load(ctx context.Context, r io.Reader) error {
	t, err := d.target(ctx)
	if err != nil {
		return err
	}
	role := `SET ROLE "` + strings.ReplaceAll(t.owner, `"`, `""`) + "\";\n"
	stdin := io.MultiReader(strings.NewReader(role), r)
	if err := d.exec(ctx, d.cfg, t.container(), loadCommand(t.database), stdin, io.Discard); err != nil {
		return fmt.Errorf("load the managed database: %w", err)
	}
	return d.follow(ctx, t)
}

// follow waits until at least the t.replicas ready replicas have replayed the primary's WAL up to its current position.
// After a failover, the new primary holding that position is enough, whether or not the former primary still answers.
func (d *managedDumper) follow(ctx context.Context, t managedTarget) error {
	if t.replicas <= 0 {
		return nil
	}
	out, err := d.query(ctx, t, walPositionSQL)
	if err != nil {
		return err
	}
	if !walPosition.MatchString(out) {
		return fmt.Errorf("the primary reports an unexpected WAL position %q", out)
	}
	ctx, cancel := context.WithTimeout(ctx, d.followTimeout)
	defer cancel()
	caught := ""
	for {
		if caught, err = d.query(ctx, t, fmt.Sprintf(replicasCaughtUpSQL, out)); err == nil && atLeast(caught, t.replicas) {
			return nil
		}
		if moved, failed := d.failedOver(ctx, t, out); moved {
			return failed
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s of %d replicas replayed the load within %s (last error: %v)", caught, t.replicas, d.followTimeout, err)
		case <-time.After(d.poll):
		}
	}
}

// failedOver reports whether the primary moved from t's since the load, and fails unless the new primary holds the WAL
// position the load ended at. A primary that cannot be read yet, or did not move, is no failover.
func (d *managedDumper) failedOver(ctx context.Context, t managedTarget, position string) (bool, error) {
	now, err := d.target(ctx)
	if err != nil || now.pod == t.pod {
		return false, nil
	}
	holds, err := d.query(ctx, now, fmt.Sprintf(primaryHoldsSQL, position))
	switch {
	case err != nil:
		return false, nil
	case holds != "t":
		return true, fmt.Errorf("the primary moved from %s to %s, which lacks the load", t.pod, now.pod)
	}
	return true, nil
}

// atLeast reports whether the count psql printed is at least want: a replica that became ready since counts too.
func atLeast(count string, want int64) bool {
	n, err := strconv.ParseInt(count, 10, 64)
	return err == nil && n >= want
}

// query runs sql through psql on the primary and returns its unaligned, trimmed answer.
func (d *managedDumper) query(ctx context.Context, t managedTarget, sql string) (string, error) {
	var out bytes.Buffer
	cmd := []string{"psql", "-v", psqlStopOnError, "-tA", "-d", "postgres"}
	if err := d.exec(ctx, d.cfg, t.container(), cmd, strings.NewReader(sql), &out); err != nil {
		return "", fmt.Errorf("query the managed database's replication: %w", err)
	}
	return strings.TrimSpace(out.String()), nil
}

// Recreate replaces the database with an empty one of the same owner, so that a load starts from nothing.
func (d *managedDumper) Recreate(ctx context.Context) error {
	t, err := d.target(ctx)
	if err != nil {
		return err
	}
	if err := d.exec(ctx, d.cfg, t.container(), recreateCommand(t.database, t.owner), strings.NewReader(recreateSQL), io.Discard); err != nil {
		return fmt.Errorf("recreate the managed database: %w", err)
	}
	return nil
}

// target returns the primary of the operator's Cluster, its database and owner, and its ready replicas.
func (d *managedDumper) target(ctx context.Context) (managedTarget, error) {
	cluster := &unstructured.Unstructured{}
	cluster.SetGroupVersionKind(clusterGVK)
	key := types.NamespacedName{Namespace: platform.Namespace, Name: managedClusterName}
	if err := d.reader.Get(ctx, key, cluster); err != nil {
		return managedTarget{}, fmt.Errorf("read cluster %s: %w", key, err)
	}
	var t managedTarget
	t.database, _, _ = unstructured.NestedString(cluster.Object, "spec", "bootstrap", "initdb", "database")
	t.owner, _, _ = unstructured.NestedString(cluster.Object, "spec", "bootstrap", "initdb", "owner")
	if t.database == "" || t.owner == "" {
		return managedTarget{}, fmt.Errorf("cluster %s names no database or owner", key)
	}
	ready, _, _ := unstructured.NestedInt64(cluster.Object, "status", "readyInstances")
	t.replicas = ready - 1
	var err error
	t.pod, err = primary(cluster)
	return t, err
}

// primary returns the instance the CloudNativePG status names as the current primary, whose pod has the instance's
// name. It refuses while the status names none, or while a switchover or failover moves the primary elsewhere.
func primary(cluster *unstructured.Unstructured) (string, error) {
	current, _, _ := unstructured.NestedString(cluster.Object, "status", "currentPrimary")
	target, _, _ := unstructured.NestedString(cluster.Object, "status", "targetPrimary")
	switch {
	case current == "":
		return "", fmt.Errorf("cluster %s names no current primary", managedClusterName)
	case target != "" && target != current:
		return "", fmt.Errorf("cluster %s moves its primary from %s to %s", managedClusterName, current, target)
	}
	return current, nil
}
