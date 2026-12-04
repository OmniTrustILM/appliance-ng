package replica

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OmniTrustILM/appliance-ng/internal/peer"
)

const (
	backupFile = "backups/ilm-20261128T020000Z-0.4.0.ilmbackup"
	bundleFile = "bundles/system/0.4.0-arm64/metadata.json"
)

// TestCopyCatchesUpReturningFollower is a follower that was down while the leader wrote: the next rounds report it
// behind, and once it answers again it gets every file it missed without any other action.
func TestCopyCatchesUpReturningFollower(t *testing.T) {
	c := newCluster(t)
	write(t, c.leader, "audit.log", "{\"n\":1}\n")
	c.copier.round(context.Background())
	if got := contents(t, c.first); got["audit.log"] != "{\"n\":1}\n" {
		t.Fatalf("first follower holds %v", got)
	}

	c.net.setDown(firstAddr, true)
	write(t, c.leader, "audit.log", "{\"n\":1}\n{\"n\":2}\n")
	write(t, c.leader, backupFile, "backup")
	write(t, c.leader, bundleFile, "{}")
	c.copier.round(context.Background())
	c.copier.round(context.Background())
	if len(c.reports) != 2 || !maps.Equal(c.reports[1], map[string]bool{selfHost: false, firstHost: true, secondHost: false}) {
		t.Fatalf("reports %v, want the first follower behind once", c.reports)
	}
	if got := contents(t, c.second); len(got) != 3 {
		t.Errorf("second follower holds %v", got)
	}

	c.net.setDown(firstAddr, false)
	c.copier.round(context.Background())
	if got, want := contents(t, c.first), contents(t, c.leader); !maps.Equal(got, want) {
		t.Errorf("returned follower holds %v, want %v", got, want)
	}
	if last := c.reports[len(c.reports)-1]; !maps.Equal(last, map[string]bool{selfHost: false, firstHost: false, secondHost: false}) {
		t.Errorf("last report %v, want no follower behind", last)
	}
}

// TestAuditAppendsFromOffset sends only what a follower lacks of the audit file, and the whole file once the
// follower's copy is no longer its prefix, as after a rotation.
func TestAuditAppendsFromOffset(t *testing.T) {
	c := newCluster(t)
	c.net.setDown(secondAddr, true)
	first := "{\"n\":1}\n"
	write(t, c.leader, "audit.log", first)
	write(t, c.first, "audit.log", first)
	write(t, c.leader, "audit.log", first+"{\"n\":2}\n")
	if behind, err := c.copier.Sync(context.Background(), firstAddr); behind || err != nil {
		t.Fatalf("sync: behind %v, %v", behind, err)
	}
	want := []call{{method: "append", addr: firstAddr, path: "audit.log", offset: int64(len(first))}}
	if !slices.Equal(c.net.calls, want) {
		t.Errorf("calls %v, want %v", c.net.calls, want)
	}
	if got := contents(t, c.first)["audit.log"]; got != first+"{\"n\":2}\n" {
		t.Errorf("follower's audit file %q", got)
	}

	c.net.calls = nil
	write(t, c.leader, "audit.log.1", first+"{\"n\":2}\n")
	write(t, c.leader, "audit.log", "{\"n\":3}\n")
	if _, err := c.copier.Sync(context.Background(), firstAddr); err != nil {
		t.Fatal(err)
	}
	for _, cl := range c.net.calls {
		if cl.method != "replace" || cl.keep {
			t.Errorf("call %v, want whole files after the rotation, nothing kept aside", cl)
		}
	}
	if kept := keptFiles(t, c.first); len(kept) != 0 {
		t.Errorf("kept aside after a rotation: %v", kept)
	}
	if got, want := contents(t, c.first), contents(t, c.leader); !maps.Equal(got, want) {
		t.Errorf("follower holds %v, want %v", got, want)
	}
}

// TestUnreachableFollowerDoesNotFailBackup awaits a new backup with one follower down: the follower that answers holds
// the backup when Await returns, and the one that is down fails nothing.
func TestUnreachableFollowerDoesNotFailBackup(t *testing.T) {
	c := newCluster(t)
	c.net.setDown(secondAddr, true)
	write(t, c.leader, backupFile, "backup")
	write(t, c.leader, bundleFile, "{}")
	if err := c.copier.Await(context.Background(), filepath.Join(c.leader, backupFile)); err != nil {
		t.Fatalf("await: %v", err)
	}
	if got := contents(t, c.first); !maps.Equal(got, map[string]string{backupFile: "backup"}) {
		t.Errorf("reachable follower holds %v, want only the backup", got)
	}
	if got := contents(t, c.second); len(got) != 0 {
		t.Errorf("unreachable follower holds %v", got)
	}
}

func TestAwaitCopiesADirectory(t *testing.T) {
	c := newCluster(t)
	write(t, c.leader, bundleFile, "{}")
	write(t, c.leader, "bundles/system/0.4.0-arm64/notes.md", "notes")
	write(t, c.leader, "bundles/system/0.4.1-arm64/notes.md", "other")
	if err := c.copier.Await(context.Background(), filepath.Join(c.leader, "bundles/system/0.4.0-arm64")); err != nil {
		t.Fatal(err)
	}
	if got := contents(t, c.second); len(got) != 2 || got[bundleFile] != "{}" {
		t.Errorf("follower holds %v", got)
	}
	if err := c.copier.Await(context.Background(), "/elsewhere/file"); !errors.Is(err, peer.ErrPath) {
		t.Errorf("await outside the data directory: %v", err)
	}
}

// TestPruneFollowsLeader removes from the followers that answer a file this leader removes, and the directories that
// leaves empty; a follower down at that moment keeps its copy.
func TestPruneFollowsLeader(t *testing.T) {
	c := newCluster(t)
	oldBackup, oldBundle := "backups/ilm-20261127T020000Z-0.4.0.ilmbackup", "bundles/system/0.3.0-arm64/metadata.json"
	write(t, c.leader, backupFile, "backup")
	write(t, c.leader, oldBackup, "old")
	write(t, c.leader, oldBundle, "{}")
	write(t, c.first, "restore/upload.ilmbackup", "not copied")
	c.copier.round(context.Background())
	if got := contents(t, c.first); len(got) != 3 {
		t.Fatalf("first follower holds %v", got)
	}

	c.net.setDown(secondAddr, true)
	for _, rel := range []string{oldBackup, oldBundle} {
		if err := os.Remove(filepath.Join(c.leader, rel)); err != nil {
			t.Fatal(err)
		}
	}
	c.copier.round(context.Background())
	if got := contents(t, c.first); !maps.Equal(got, map[string]string{backupFile: "backup"}) {
		t.Errorf("first follower holds %v", got)
	}
	if _, err := os.Stat(filepath.Join(c.first, "bundles/system")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("empty bundle directory left: %v", err)
	}
	if _, err := os.Stat(filepath.Join(c.first, "bundles")); err != nil {
		t.Errorf("the bundles tree itself: %v", err)
	}
	if _, err := os.Stat(filepath.Join(c.first, "restore/upload.ilmbackup")); err != nil {
		t.Errorf("a file outside the copied trees: %v", err)
	}

	c.net.setDown(secondAddr, false)
	c.copier.round(context.Background())
	if got := contents(t, c.second); len(got) != 3 {
		t.Errorf("follower that missed the removal holds %v, want its extra copies kept", got)
	}
	if last := c.reports[len(c.reports)-1]; last[secondHost] {
		t.Errorf("extra copies reported behind: %v", last)
	}
}

// TestCatchUpKeepsFilesLeaderLacks never removes a follower's file the leader does not hold, such as a backup taken
// while the leader was away, neither on a catch-up nor on a new leader's first rounds.
func TestCatchUpKeepsFilesLeaderLacks(t *testing.T) {
	c := newCluster(t)
	taken := "backups/ilm-20261128T030000Z-0.4.0.ilmbackup"
	write(t, c.first, taken, "taken while away")
	write(t, c.first, "bundles/system/0.4.1-arm64/metadata.json", "{}")
	write(t, c.leader, backupFile, "backup")
	if behind, err := c.copier.Sync(context.Background(), firstAddr); behind || err != nil {
		t.Fatalf("sync: behind %v, %v", behind, err)
	}
	c.copier.round(context.Background())
	c.copier.round(context.Background())
	for _, cl := range c.net.calls {
		if cl.method == "remove" {
			t.Errorf("call %v", cl)
		}
	}
	if got := contents(t, c.first); len(got) != 3 || got[taken] != "taken while away" || got[backupFile] != "backup" {
		t.Errorf("follower holds %v", got)
	}
}

func TestCopyFencedWhenLeaseStale(t *testing.T) {
	c := newCluster(t)
	removed := "backups/ilm-20261127T020000Z-0.4.0.ilmbackup"
	write(t, c.leader, removed, "old")
	c.copier.round(context.Background())
	c.net.calls = nil

	c.fenced = true
	write(t, c.leader, backupFile, "backup")
	behind, err := c.copier.Sync(context.Background(), firstAddr)
	if !behind || !errors.Is(err, ErrFenced) {
		t.Errorf("sync: behind %v, %v", behind, err)
	}
	if err := c.copier.Await(context.Background(), filepath.Join(c.leader, backupFile)); !errors.Is(err, ErrFenced) {
		t.Errorf("await: %v", err)
	}
	if err := os.Remove(filepath.Join(c.leader, removed)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(c.leader, backupFile)); err != nil {
		t.Fatal(err)
	}
	c.copier.round(context.Background())
	if len(c.net.calls) != 0 {
		t.Errorf("calls %v", c.net.calls)
	}
	if got := contents(t, c.first); got[removed] != "old" {
		t.Errorf("follower holds %v", got)
	}
}

// TestRunReportsUntilStopped runs rounds until its context ends and keeps the report when recording it fails.
func TestRunReportsUntilStopped(t *testing.T) {
	c := newCluster(t)
	c.net.setDown(firstAddr, true)
	failures := 0
	report := c.copier.Report
	c.copier.Report = func(ctx context.Context, behind map[string]bool) error {
		if failures == 0 {
			failures++
			return errors.New("conflict")
		}
		return report(ctx, behind)
	}
	c.copier.Every = time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- c.copier.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && len(c.reportsSeen()) == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := c.reportsSeen(); len(got) != 1 || !got[0][firstHost] {
		t.Errorf("reports %v", got)
	}

	c.copier.Nodes = func(context.Context) ([]peer.Node, error) { return nil, errors.New("cache not synced") }
	c.copier.round(context.Background())
	if err := c.copier.Await(context.Background(), filepath.Join(c.leader, backupFile)); err == nil ||
		!strings.Contains(err.Error(), "cache") {
		t.Errorf("await without the voting nodes: %v", err)
	}
}

func (c *cluster) reportsSeen() []map[string]bool {
	c.net.mu.Lock()
	defer c.net.mu.Unlock()
	return c.reports
}

// TestDivergedAuditKeptOnFollower keeps aside, on the follower, an audit file that holds entries the leader lacks,
// longer than the leader's or different from it, before the leader's whole file replaces it.
func TestDivergedAuditKeptOnFollower(t *testing.T) {
	for name, follower := range map[string]string{
		"longer":    "{\"n\":1}\n{\"n\":2}\n{\"n\":3}\n",
		"divergent": "{\"n\":1}\n{\"n\":9}\n",
	} {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t)
			leader := "{\"n\":1}\n{\"n\":2}\n"
			write(t, c.leader, "audit.log", leader)
			write(t, c.first, "audit.log", follower)
			if behind, err := c.copier.Sync(context.Background(), firstAddr); behind || err != nil {
				t.Fatalf("sync: behind %v, %v", behind, err)
			}
			want := []call{{method: "replace", addr: firstAddr, path: "audit.log", keep: true}}
			if !slices.Equal(c.net.calls, want) {
				t.Errorf("calls %v, want %v", c.net.calls, want)
			}
			if got := contents(t, c.first); !maps.Equal(got, map[string]string{"audit.log": leader}) {
				t.Errorf("follower's copied files %v", got)
			}
			if kept := keptFiles(t, c.first); len(kept) != 1 || slices.Collect(maps.Values(kept))[0] != follower {
				t.Errorf("kept aside %v, want the follower's own file", kept)
			}
		})
	}
}

// keptFiles returns the audit files kept aside under dir with their content.
func keptFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	names, err := filepath.Glob(filepath.Join(dir, "audit.log"+keptSuffix+"*"))
	if err != nil {
		t.Fatal(err)
	}
	kept := map[string]string{}
	for _, name := range names {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		kept[filepath.Base(name)] = string(data)
	}
	return kept
}

// TestRunClearsLeadersOwnCopyBehind is a manager that takes the lead with its own node still shown behind from when
// it followed, and with a report remembered from an earlier lead in the same process: its first round records every
// node, its own as not behind.
func TestRunClearsLeadersOwnCopyBehind(t *testing.T) {
	c := newCluster(t)
	status := map[string]bool{selfHost: true, firstHost: false, secondHost: false}
	var mu sync.Mutex
	c.copier.Report = func(_ context.Context, behind map[string]bool) error {
		mu.Lock()
		defer mu.Unlock()
		maps.Copy(status, behind)
		return nil
	}
	c.copier.reported = map[string]bool{selfHost: false, firstHost: false, secondHost: false}
	c.copier.Every = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- c.copier.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		cleared := !status[selfHost]
		mu.Unlock()
		if cleared {
			break
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if status[selfHost] {
		t.Errorf("status %v, want the leader's own node not behind", status)
	}
}

// TestOneNodeRoundOnlyReports leaves the files alone without a follower: a round records the leader's own node as not
// behind once, and Await returns at once.
func TestOneNodeRoundOnlyReports(t *testing.T) {
	c := newCluster(t)
	c.copier.Nodes = func(context.Context) ([]peer.Node, error) {
		return []peer.Node{{HostName: selfHost, NodeName: selfNode, Address: netip.MustParseAddr("10.0.1.11")}}, nil
	}
	write(t, c.leader, backupFile, "backup")
	c.copier.round(context.Background())
	c.copier.round(context.Background())
	if got := c.reportsSeen(); len(got) != 1 || !maps.Equal(got[0], map[string]bool{selfHost: false}) {
		t.Errorf("reports %v, want the leader's own node not behind once", got)
	}
	if c.copier.held != nil {
		t.Errorf("held %v, want the files not listed without a follower", c.copier.held)
	}
	if err := c.copier.Await(context.Background(), filepath.Join(c.leader, backupFile)); err != nil {
		t.Errorf("await without a follower: %v", err)
	}
	if len(c.net.calls) != 0 {
		t.Errorf("calls %v, want none", c.net.calls)
	}
}

// TestAwaitRetriesAFollowerThatFails tries a follower that answers with a failure again within AwaitRetry: one that
// recovers holds the file when Await returns, and one that keeps failing is logged and fails nothing.
func TestAwaitRetriesAFollowerThatFails(t *testing.T) {
	c := newCluster(t)
	c.net.setDown(secondAddr, true)
	c.copier.Every = time.Millisecond
	c.copier.AwaitRetry = time.Second
	var logs bytes.Buffer
	c.copier.Log = slog.New(slog.NewTextHandler(&logs, nil))
	write(t, c.leader, backupFile, "backup")
	c.net.fail[firstAddr] = 2
	if err := c.copier.Await(context.Background(), filepath.Join(c.leader, backupFile)); err != nil {
		t.Fatalf("await: %v", err)
	}
	if got := contents(t, c.first); !maps.Equal(got, map[string]string{backupFile: "backup"}) {
		t.Errorf("recovered follower holds %v, want the backup", got)
	}

	write(t, c.leader, bundleFile, "{}")
	c.net.fail[firstAddr] = 1 << 30
	c.copier.AwaitRetry = 20 * time.Millisecond
	if err := c.copier.Await(context.Background(), filepath.Join(c.leader, bundleFile)); err != nil {
		t.Fatalf("await: %v", err)
	}
	if _, held := contents(t, c.first)[bundleFile]; held {
		t.Error("the failing follower holds the bundle")
	}
	if !strings.Contains(logs.String(), "failed to store the new file") {
		t.Errorf("no warning of the failing follower:\n%s", logs.String())
	}
}

// TestFileChangedSinceListedIsLeftToTheNextRound skips an audit file rotated, or a file removed, after the files
// were listed, copies the others and reports the follower behind.
func TestFileChangedSinceListedIsLeftToTheNextRound(t *testing.T) {
	c := newCluster(t)
	write(t, c.leader, "audit.log", "{\"n\":1}\n")
	write(t, c.leader, backupFile, "backup")
	write(t, c.leader, bundleFile, "{}")
	local, err := c.copier.Files.List()
	if err != nil {
		t.Fatal(err)
	}
	write(t, c.leader, "audit.log", "{\"n\":9}\n")
	if err := os.Remove(filepath.Join(c.leader, bundleFile)); err != nil {
		t.Fatal(err)
	}
	behind, err := c.copier.sync(context.Background(), firstAddr, local, nil)
	if err != nil || !behind {
		t.Errorf("sync: behind %v, %v; want behind without an error", behind, err)
	}
	if got := contents(t, c.first); !maps.Equal(got, map[string]string{backupFile: "backup"}) {
		t.Errorf("follower holds %v, want only the unchanged backup", got)
	}
}

// TestBundleMetadataCopiedLast sends a bundle's metadata after the other files of its directory, in Await and in a
// round, leaves it with a file that changed meanwhile, and removes it first.
func TestBundleMetadataCopiedLast(t *testing.T) {
	const dir = "bundles/platform/1.1.0-amd64/"
	files := []string{dir + "bundle.json", dir + "ilm-operator.yaml", dir + "manager.yaml", dir + "notes.md"}
	c := newCluster(t)
	for _, f := range files {
		write(t, c.leader, f, f)
	}
	c.net.setDown(secondAddr, true)
	if err := c.copier.Await(context.Background(), filepath.Join(c.leader, dir)); err != nil {
		t.Fatal(err)
	}
	c.net.setDown(secondAddr, false)
	var sent []string
	for _, call := range c.net.calls {
		if call.addr == firstAddr {
			sent = append(sent, call.path)
		}
	}
	if want := append(slices.Clone(files[1:]), files[0]); !slices.Equal(sent, want) {
		t.Errorf("sent %v, want the metadata last %v", sent, want)
	}

	local, err := c.copier.Files.List()
	if err != nil {
		t.Fatal(err)
	}
	write(t, c.leader, files[2], "changed")
	behind, err := c.copier.sync(context.Background(), secondAddr, local, nil)
	if err != nil || !behind {
		t.Errorf("sync: behind %v, %v; want behind", behind, err)
	}
	if got := contents(t, c.second); len(got) != 2 || got[files[0]] != "" || got[files[2]] != "" {
		t.Errorf("second follower holds %v, want the unchanged files without the metadata", got)
	}

	c.copier.held = map[string]bool{files[0]: true, files[1]: true, files[2]: true, files[3]: true}
	if removed := c.copier.removedSince(nil); len(removed) != 4 || removed[0] != files[0] {
		t.Errorf("removed %v, want the metadata first", removed)
	}
}

// TestSyncStaysBehindWhenARemovalFails keeps a follower behind for a file left to the next round when a removal
// after it fails.
func TestSyncStaysBehindWhenARemovalFails(t *testing.T) {
	c := newCluster(t)
	write(t, c.leader, "audit.log", "{\"n\":1}\n")
	write(t, c.first, backupFile, "old backup")
	local, err := c.copier.Files.List()
	if err != nil {
		t.Fatal(err)
	}
	write(t, c.leader, "audit.log", "{\"n\":9}\n")
	c.fenced = true
	behind, err := c.copier.sync(context.Background(), firstAddr, local, []string{backupFile})
	if !errors.Is(err, ErrFenced) || !behind {
		t.Errorf("sync: behind %v, %v; want behind and fenced", behind, err)
	}
}

// TestCopiesAreFencedWrites: every copy and removal reaches a follower inside the leader's fence, which counts it in
// flight, so that a leader stepping down waits for it before another manager could lead.
func TestCopiesAreFencedWrites(t *testing.T) {
	c := newCluster(t)
	removed := "backups/ilm-20261127T020000Z-0.4.0.ilmbackup"
	write(t, c.leader, removed, "old")
	write(t, c.leader, "audit.log", "{\"n\":1}\n")
	c.copier.round(context.Background())
	write(t, c.leader, "audit.log", "{\"n\":1}\n{\"n\":2}\n")
	if err := os.Remove(filepath.Join(c.leader, removed)); err != nil {
		t.Fatal(err)
	}
	c.copier.round(context.Background())
	if len(c.net.calls) == 0 || c.net.unfenced != 0 {
		t.Errorf("%d of %d writes reached a follower outside the fence", c.net.unfenced, len(c.net.calls))
	}
}

// TestBehindCopiesNow: Behind copies what the leader wrote since the last round to every follower at once, without
// reporting, and returns which followers are still behind; a follower that does not answer is.
func TestBehindCopiesNow(t *testing.T) {
	c := newCluster(t)
	write(t, c.leader, "audit.log", "{\"n\":1}\n")
	c.copier.round(context.Background())
	write(t, c.leader, "audit.log", "{\"n\":1}\n{\"n\":2}\n")
	c.net.setDown(secondAddr, true)
	behind, err := c.copier.Behind(context.Background())
	if err != nil || !maps.Equal(behind, map[string]bool{firstHost: false, secondHost: true}) {
		t.Fatalf("Behind = %v, %v; want the unreachable follower only", behind, err)
	}
	if got := contents(t, c.first); got["audit.log"] != "{\"n\":1}\n{\"n\":2}\n" {
		t.Errorf("first follower holds %v, want the entry written since the last round", got)
	}
	if len(c.reportsSeen()) != 1 {
		t.Errorf("reports %v, want none from Behind", c.reportsSeen())
	}

	c.copier.Nodes = func(context.Context) ([]peer.Node, error) { return nil, errors.New("cache not synced") }
	if _, err := c.copier.Behind(context.Background()); err == nil {
		t.Error("Behind without the voting nodes succeeded")
	}
}

// TestBehindStopsWaitingForABusyFollower: Behind, which runs while the lead is renewed, stops waiting for a follower
// another copy holds once its context ends, and returns that follower behind, while the other followers are synced.
func TestBehindStopsWaitingForABusyFollower(t *testing.T) {
	c := newCluster(t)
	write(t, c.leader, "audit.log", "{\"n\":1}\n")
	release, err := c.copier.lock(context.Background(), firstAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	type result struct {
		behind map[string]bool
		err    error
	}
	done := make(chan result, 1)
	go func() {
		behind, err := c.copier.Behind(ctx)
		done <- result{behind, err}
	}()
	select {
	case r := <-done:
		if r.err != nil || !maps.Equal(r.behind, map[string]bool{firstHost: true, secondHost: false}) {
			t.Errorf("Behind = %v, %v; want the busy follower only", r.behind, r.err)
		}
	case <-time.After(time.Second):
		t.Fatal("Behind still waits for the busy follower after its context ended")
	}
}

// TestBehindStopsListingOnceItsContextEnds: Behind, which runs while the lead is renewed, stops hashing the files it
// lists, which takes long for a large backup not hashed yet, once its context ends, and sends nothing.
func TestBehindStopsListingOnceItsContextEnds(t *testing.T) {
	c := newCluster(t)
	write(t, c.leader, backupFile, "backup")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.copier.Behind(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("Behind = %v, want the context's end", err)
	}
	if len(c.net.calls) != 0 {
		t.Errorf("Behind sent %v after its context ended", c.net.calls)
	}
}

// TestStaleListingKeepsALongerAuditCopy: a round that listed the files before Behind copied newer audit entries, and
// takes the follower after it, leaves the follower's longer copy of the audit file as it is.
func TestStaleListingKeepsALongerAuditCopy(t *testing.T) {
	c := newCluster(t)
	write(t, c.leader, "audit.log", "{\"n\":1}\n")
	stale, err := c.copier.Files.List()
	if err != nil {
		t.Fatal(err)
	}
	write(t, c.leader, "audit.log", "{\"n\":1}\n{\"n\":2}\n")
	if behind, err := c.copier.Behind(context.Background()); err != nil || behind[firstHost] {
		t.Fatalf("Behind = %v, %v; want the first follower caught up", behind, err)
	}
	behind, err := c.copier.sync(context.Background(), firstAddr, stale, nil)
	if err != nil || behind {
		t.Errorf("sync: behind %v, %v; want caught up", behind, err)
	}
	if got := contents(t, c.first); got["audit.log"] != "{\"n\":1}\n{\"n\":2}\n" {
		t.Errorf("follower holds %v, want the newer audit entries kept", got)
	}
	if kept := keptFiles(t, c.first); len(kept) != 0 {
		t.Errorf("follower kept %v aside, want nothing", kept)
	}
}
