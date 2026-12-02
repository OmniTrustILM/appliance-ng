// Package firstboot turns a freshly booted Talos node into a running ILM appliance: it configures the node,
// bootstraps etcd, hands the setup over to the Appliance Manager and reports the Appliance status.
package firstboot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"time"

	configdoc "github.com/siderolabs/talos/pkg/machinery/config/config"
	k8sconfig "github.com/siderolabs/talos/pkg/machinery/config/types/k8s"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/auth"
	"github.com/OmniTrustILM/appliance-ng/internal/machineconfig"
	"github.com/OmniTrustILM/appliance-ng/internal/setup"
	"github.com/OmniTrustILM/appliance-ng/internal/talos"
)

// resetTimeout is how long a requested reset may take before the system images are checked again.
var resetTimeout = 10 * time.Minute

const (
	maxBackoff             = time.Minute
	defaultConsoleInterval = 60 * time.Second
)

// Wizard is wizard part 1, which collects the node settings and the administrator in maintenance mode.
type Wizard interface {
	// Run serves the wizard for the node address ip, shows its console lines through show, and returns the machine
	// configuration input once the administrator applied it. It stops serving before it returns.
	Run(ctx context.Context, ip netip.Addr, show func(lines []string)) (machineconfig.Input, error)
}

// Deps is what Run needs. Console and Log must not be nil; ConsoleInterval defaults to defaultConsoleInterval.
// Manager is the Appliance Manager manifest with its image set; HostName and ILMVersion are the release defaults
// of the default Appliance, which a node without a hand-over file gets.
type Deps struct {
	Node       talos.Node
	Wizard     Wizard
	NewCluster func([]byte) (Cluster, error)
	Manager    []byte
	Generate   func(machineconfig.Input) ([]byte, error)
	Console    io.Writer
	// SwitchVT brings the console to the front; nil leaves the screen in the background.
	SwitchVT        vtSwitcher
	Log             *slog.Logger
	Retry           time.Duration
	InstallerImage  string
	HostName        string
	ILMVersion      string
	ClusterName     string
	Version         string
	ConsoleInterval time.Duration
}

func (d Deps) validate() error {
	switch {
	case d.Node == nil || d.Wizard == nil || d.NewCluster == nil || d.Generate == nil || len(d.Manager) == 0:
		return errors.New("first boot: node, wizard, cluster, generator and manager manifest are required")
	case d.Console == nil || d.Log == nil:
		return errors.New("first boot: console and logger are required")
	case d.Retry <= 0:
		return errors.New("first boot: retry interval must be positive")
	case d.InstallerImage == "" || d.HostName == "" || d.ILMVersion == "" || d.ClusterName == "":
		return errors.New("first boot: installer image, host name, ILM version and cluster name are required")
	}
	return nil
}

// Run drives the node to a running cluster, hands the setup over to the Appliance Manager and then reports the
// Appliance status until ctx is done. Every decision is taken from what the node and the cluster report, so a
// restart at any point resumes where the setup stands.
// It returns nil when ctx is cancelled and an error only for invalid Deps.
func Run(ctx context.Context, d Deps, s *StatusStore) error {
	if err := d.validate(); err != nil {
		return err
	}
	interval := d.ConsoleInterval
	if interval <= 0 {
		interval = defaultConsoleInterval
	}
	go runConsole(ctx, d, interval, s)

	r := &runner{d: d, s: s}
	r.run(ctx)
	return nil
}

type runner struct {
	d       Deps
	s       *StatusStore
	nodeIP  string
	applied bool // a configuration was applied by this process; never apply a second one
	// answers are the settings of wizard part 1, kept until a configuration generated from them is applied.
	answers *machineconfig.Input
	// resetting is set once a reset to recover system images was requested at resetAt; the reset ends this
	// process. Talos runs the reset after it answered, so a reset that fails leaves the process running.
	resetting bool
	resetAt   time.Time
	// resetMissed is set when a requested reset did not happen within resetTimeout.
	resetMissed bool
	// wasReady is set once META shows, or cannot rule out, that the node has been ready; its storage then holds
	// user data and is never reset.
	wasReady bool
	// marked is set once this process wrote the ready marker.
	marked bool
	// joined is set once the node is known to carry the join request, worker once it joins as a worker.
	joined, worker bool
}

func (r *runner) run(ctx context.Context) {
	if r.retry(ctx, r.nodePass) != nil {
		return
	}
	if r.retry(ctx, func(ctx context.Context) (bool, error) { err := r.readJoin(ctx); return err == nil, err }) != nil {
		return
	}
	if r.worker {
		r.idle(ctx)
		return
	}
	var cluster Cluster
	err := r.retry(ctx, func(ctx context.Context) (bool, error) {
		var err error
		cluster, err = r.connect(ctx)
		return err == nil, err
	})
	if err != nil {
		return
	}
	// A joined node is the cluster's: its manager runs from the cluster's DaemonSet and its Appliance is the cluster's.
	if !r.joined && r.retry(ctx, func(ctx context.Context) (bool, error) { return r.handover(ctx, cluster) }) != nil {
		return
	}
	r.mirror(ctx, cluster)
}

// idle marks a joined worker ready, which keeps its storage from being reset, reports it joined and waits until ctx
// is done: a worker has neither etcd nor a manager of its own.
func (r *runner) idle(ctx context.Context) {
	if !r.marked && r.recordReady(ctx) != nil {
		return
	}
	r.marked, r.wasReady = true, true
	r.set(StateJoined, "", "the worker joined the cluster")
	<-ctx.Done()
}

// markReady marks the node in META as having been ready, which disables the storage reset for good, and then
// forgets the reset record. The record stays while the marker is missing, so it still bounds the reset.
func (r *runner) markReady(ctx context.Context) error {
	if err := r.d.Node.MarkReady(ctx); err != nil {
		return err
	}
	if err := r.d.Node.ClearResetRecord(ctx); err != nil {
		r.d.Log.Warn("could not clear the record of the node storage reset", "error", err)
	}
	return nil
}

// recordReady writes the ready marker, waiting as retry does between failures, until it succeeds or ctx is done.
// It never checks the system images: the platform is up, so no reset may be requested while the marker is missing.
func (r *runner) recordReady(ctx context.Context) error {
	for failures := 0; ; failures++ {
		err := r.markReady(ctx)
		if err == nil {
			r.d.Log.Info("node marked as ready")
			return nil
		}
		cur := r.s.Get()
		r.set(cur.State, cur.Step, "recording the ready marker: "+err.Error())
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff(r.d.Retry, failures)):
		}
	}
}

// retry calls pass until it reports done, unless broken system images are being recovered. Between calls it waits
// Retry, doubling while the state and step stay the same, up to one minute. An error is recorded in the status
// message and the log; it never ends the loop.
func (r *runner) retry(ctx context.Context, pass func(context.Context) (bool, error)) error {
	failures := 0
	last := r.s.Get()
	for {
		recovering, err := r.recoverImages(ctx)
		done := false
		if !recovering {
			done, err = pass(ctx)
		}
		if done {
			return nil
		}
		cur := r.s.Get()
		if err != nil {
			r.set(cur.State, cur.Step, err.Error())
		}
		if cur.State != last.State || cur.Step != last.Step {
			failures, last = 0, cur
		}
		wait := backoff(r.d.Retry, failures)
		failures++
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

// backoff returns retry doubled failures times, capped at one minute.
func backoff(retry time.Duration, failures int) time.Duration {
	d := retry
	for range failures {
		d *= 2
		if d >= maxBackoff {
			return maxBackoff
		}
	}
	return min(d, maxBackoff)
}

// set records the status and logs state changes and new messages. Messages never contain configuration or
// kubeconfig bytes: every error that could carry them is replaced by a fixed text before it gets here.
func (r *runner) set(state State, step, message string) {
	moved, changed := r.s.set(state, step, message)
	switch {
	case moved:
		r.d.Log.Info("state changed", "state", string(state), "step", step, "message", message)
	case changed:
		r.d.Log.Info("status", "state", string(state), "step", step, "message", message)
	}
}

// recoverImages resets the node storage when a system service cannot execute the binary of its image, as a power
// cut shortly after the image was unpacked leaves it. Removing the image does not help: containerd keeps the
// unpacked layers while a container uses them and reuses them on the next unpack. The reset wipes EPHEMERAL, which
// holds the images, their layers and the half-built cluster, and keeps the machine configuration, so the setup
// starts over from a configured node. It runs only on a node that has never been ready, as marked in META, when
// there is no user data yet; a marker that cannot be read counts as set.
// The node is reset once until it is ready, as recorded in META before the reset: an image that still fails after
// a reset is broken in the image cache itself, so it is reported instead of resetting again. Without that record
// there is no reset at all. It reports whether a reset is under way or blocked; a failed check is logged and
// leaves the pass to run.
func (r *runner) recoverImages(ctx context.Context) (bool, error) {
	if r.resetting {
		if time.Since(r.resetAt) < resetTimeout {
			return true, nil
		}
		r.resetting, r.resetMissed = false, true
		r.d.Log.Warn("the requested reset did not happen, checking the system images again", "waited", resetTimeout)
	}
	if r.wasReady {
		return false, nil
	}
	broken, err := r.d.Node.BrokenSystemImages(ctx)
	if err != nil {
		r.d.Log.Debug("system image check failed", "error", err)
		return false, nil
	}
	if len(broken) == 0 {
		return false, nil
	}
	if wasReady, err := r.d.Node.WasReady(ctx); err != nil || wasReady {
		r.wasReady = true
		r.d.Log.Warn("system images fail to execute, not resetting node storage: the node may have been ready",
			"images", broken, "error", err)
		return false, nil
	}
	recorded, err := r.d.Node.ResetRecorded(ctx)
	if err != nil {
		return true, err
	}
	switch {
	case recorded && r.resetMissed:
		return true, fmt.Errorf("requested node storage reset did not happen, system image %s fails to execute", broken[0])
	case recorded:
		return true, fmt.Errorf("system image %s fails to execute after a reset", broken[0])
	}
	if err := r.d.Node.RecordReset(ctx); err != nil {
		return true, err
	}
	cur := r.s.Get()
	r.d.Log.Warn("system images fail to execute", "images", broken)
	r.set(cur.State, cur.Step, "resetting node storage to recover broken system images")
	err = r.d.Node.ResetEphemeral(ctx)
	if err != nil && resetRejected(err) {
		// No reset happened, so it is not used up: the next pass may try again.
		r.d.Log.Warn("could not reset node storage", "error", err)
		if err := r.d.Node.ClearResetRecord(ctx); err != nil {
			r.d.Log.Warn("could not clear the record of the node storage reset", "error", err)
		}
		return true, fmt.Errorf("could not reset node storage: %s", status.Code(err))
	}
	if err != nil {
		// machined may have scheduled the reset before the answer was lost, so wait for it as for an accepted one.
		r.d.Log.Warn("node storage reset not confirmed, waiting for it", "error", err)
	}
	r.resetting, r.resetAt = true, time.Now()
	return true, nil
}

// resetRejected reports whether err proves that machined refused the reset before scheduling it: machined answers
// those cases with a status of its own, while a lost connection, a timeout or an internal error leave it open
// whether the reset runs.
func resetRejected(err error) bool {
	switch status.Code(err) {
	case codes.InvalidArgument, codes.PermissionDenied, codes.FailedPrecondition, codes.Unimplemented,
		codes.Unauthenticated, codes.AlreadyExists:
		return true
	default:
		return false
	}
}

// nodePass looks at the node once and moves it one stage forward. It reports done once etcd is bootstrapped.
func (r *runner) nodePass(ctx context.Context) (bool, error) {
	addr, addrErr := r.refreshAddress(ctx)
	stage, err := r.d.Node.Stage(ctx)
	if err != nil {
		return false, err
	}
	switch stage {
	case talos.StageMaintenance:
		return false, r.maintenance(ctx, addr, addrErr)
	case talos.StageRunning:
		return r.bootstrap(ctx)
	case talos.StageBooting:
		return r.booting(ctx, stage)
	default:
		r.set(StateInstalling, "", fmt.Sprintf("node stage %s", stage))
		return false, nil
	}
}

// booting bootstraps a configured node: Talos stays in the booting stage until etcd runs, and etcd waits for the
// bootstrap. A node without a configuration is still starting up and is left alone.
func (r *runner) booting(ctx context.Context, stage talos.Stage) (bool, error) {
	configured, err := r.d.Node.Configured(ctx)
	if err != nil || !configured {
		r.set(StateInstalling, "", fmt.Sprintf("node stage %s", stage))
		return false, err
	}
	return r.bootstrap(ctx)
}

// maintenance configures a node in maintenance mode from the answers of wizard part 1 unless it already has a
// configuration: the node stays in maintenance while it installs, so a restarted service must not generate and apply
// a second one. It waits in the wizard until the administrator applies it.
func (r *runner) maintenance(ctx context.Context, addr string, addrErr error) error {
	// applied covers the gap between ApplyConfig returning and the node reporting its configuration.
	if r.applied {
		r.set(StateInstalling, "", "configuration applied, waiting for the node to install")
		return nil
	}
	configured, err := r.d.Node.Configured(ctx)
	if err != nil {
		return err
	}
	if configured {
		r.set(StateInstalling, "", "the node has a configuration, waiting for it to install")
		return nil
	}
	if addrErr != nil {
		r.set(StateWaitingForAddress, "", "")
		return addrErr
	}
	if addr == "" {
		r.set(StateWaitingForAddress, "", "no global IPv4 address yet")
		return nil
	}
	ip, err := netip.ParseAddr(addr)
	if err != nil {
		return err
	}
	if r.answers == nil {
		in, err := r.d.Wizard.Run(ctx, ip, func(lines []string) {
			r.s.setConsole(StateSetup, lines)
			r.set(StateSetup, "", "waiting for wizard part 1")
		})
		if err != nil {
			return err
		}
		r.answers = &in
	}
	return r.configure(ctx, ip)
}

// refreshAddress reads the node addresses and returns the first global unicast IPv4 address, or "" if none.
func (r *runner) refreshAddress(ctx context.Context) (string, error) {
	prefixes, err := r.d.Node.Addresses(ctx)
	if err != nil {
		return "", err
	}
	addr, ok := machineconfig.PickAddress(prefixes)
	if !ok {
		return "", nil
	}
	if ip := addr.String(); ip != r.nodeIP {
		r.nodeIP = ip
		r.s.setNodeIP(ip)
		r.d.Log.Info("node address", "ip", ip)
	}
	return r.nodeIP, nil
}

// configure generates the machine configuration from the wizard answers for the node at ip and applies it; the node
// then installs and reboots. A static address goes on the link that holds ip, and the data volume goes on the
// largest empty second disk, if there is one. Answers the generator or the node refuses are dropped, so the wizard
// runs again.
func (r *runner) configure(ctx context.Context, ip netip.Addr) error {
	r.set(StateConfiguring, "", "generating the machine configuration")
	in := *r.answers
	if in.Join != nil {
		return r.apply(ctx, in.Join, "Joining the cluster; the node is managed from the cluster's console")
	}
	in.ClusterName, in.InstallerImage, in.NodeIP = r.d.ClusterName, r.d.InstallerImage, ip.String()
	if in.Address.IsValid() {
		nw, err := r.d.Node.Network(ctx, ip)
		if err != nil {
			return err
		}
		if nw.Link == "" {
			return fmt.Errorf("no link holds the address %s", ip)
		}
		in.NodeIP, in.Link = in.Address.Addr().String(), nw.Link
	}
	disks, err := r.d.Node.Disks(ctx, machineconfig.InstallDiskSelector)
	if err != nil {
		return err
	}
	r.logDataDisk(disks, &in)
	cfg, err := r.d.Generate(in)
	if err != nil {
		// The error may quote the input, which holds the hand-over with the password hash and TOTP seed.
		r.answers = nil
		return errors.New("generate machine configuration failed: the answers were refused, the setup runs again")
	}
	return r.apply(ctx, cfg, "Installing, the console moves to https://"+in.NodeIP+":"+setup.Port+auth.BasePath+"/")
}

// apply applies the machine configuration cfg and shows line on the console; the node then installs and reboots.
func (r *runner) apply(ctx context.Context, cfg []byte, line string) error {
	if err := r.d.Node.ApplyConfig(ctx, cfg); err != nil {
		if status.Code(err) == codes.InvalidArgument {
			// Applying the same answers again would be refused again.
			r.answers = nil
		}
		return redacted("apply machine configuration", err)
	}
	r.applied = true
	r.s.setConsole(StateInstalling, []string{line})
	r.set(StateInstalling, "", "configuration applied, the node installs and reboots")
	return nil
}

// logDataDisk picks the data disk into in and logs the choice by device path only. A disk the node has not probed
// yet is never chosen, so it is logged: it explains a fallback to the system disk.
func (r *runner) logDataDisk(disks []talos.Disk, in *machineconfig.Input) {
	for _, d := range disks {
		if !d.Probed {
			r.d.Log.Info("disk not probed yet, it cannot hold the data volume", "device", d.DevPath)
		}
	}
	if disk, ok := talos.DataDisk(disks); ok {
		in.DataDisk = disk.ID
		r.d.Log.Info("the data volume goes on a second disk", "device", disk.DevPath)
		return
	}
	system := ""
	for _, d := range disks {
		if d.System {
			system = d.DevPath
		}
	}
	r.d.Log.Info("the data volume goes on the system disk", "device", system)
}

// bootstrap bootstraps etcd unless the node says it already is. A failed check is not trusted: Bootstrap
// reports an existing etcd as ErrAlreadyBootstrapped, so calling it is always safe. A node that joins a cluster is
// never bootstrapped, which would start a second etcd cluster: it waits until its etcd joined.
func (r *runner) bootstrap(ctx context.Context) (bool, error) {
	r.set(StateBootstrapping, "", "checking etcd")
	ok, err := r.d.Node.IsBootstrapped(ctx)
	if err == nil && ok {
		return true, nil
	}
	joins, jerr := r.joins(ctx)
	switch {
	case jerr != nil:
		return false, jerr
	case r.worker:
		// A worker has no etcd: it joined once it runs.
		return true, nil
	case joins:
		r.set(StateBootstrapping, "", "waiting for etcd to join the cluster")
		return false, nil
	}
	if err != nil {
		r.d.Log.Debug("etcd check failed, bootstrapping anyway", "error", err)
	}
	switch err := r.d.Node.Bootstrap(ctx); {
	case errors.Is(err, talos.ErrAlreadyBootstrapped):
		r.d.Log.Info("etcd already bootstrapped")
	case err != nil:
		return false, err
	default:
		r.d.Log.Info("etcd bootstrapped")
	}
	return true, nil
}

// joins reports whether the node joins a cluster that another node bootstrapped: it carries the join request, or
// its cluster endpoint is not its own address, as a joining configuration always names the cluster's endpoint. A
// node whose address is not known yet counts as joining until it is.
func (r *runner) joins(ctx context.Context) (bool, error) {
	if err := r.readJoin(ctx); err != nil {
		return false, err
	}
	if r.joined {
		return true, nil
	}
	docs, err := r.d.Node.Documents(ctx, k8sconfig.KubeClusterConfig)
	if err != nil {
		return false, redacted("read the cluster endpoint", err)
	}
	for _, doc := range docs {
		c, ok := doc.(configdoc.K8sClusterConfig)
		if !ok || c.ClusterEndpoint() == nil || c.ClusterEndpoint().Hostname() == "" {
			continue
		}
		return c.ClusterEndpoint().Hostname() != r.nodeIP, nil
	}
	return false, errors.New("the machine configuration names no cluster endpoint")
}

// readJoin reads the join request of the node's configuration into joined and worker.
func (r *runner) readJoin(ctx context.Context) error {
	request, err := r.d.Node.ExtensionConfigFile(ctx, machineconfig.HandoverService, machineconfig.JoinPath)
	if err != nil {
		return redacted("read the join request", err)
	}
	r.joined = request != nil
	r.worker = r.joined && machineconfig.JoinRole(request) == v1alpha1.NodeRoleWorker
	return nil
}

func (r *runner) connect(ctx context.Context) (Cluster, error) {
	r.set(StateHandover, "", "connecting to Kubernetes")
	kc, err := r.d.Node.Kubeconfig(ctx)
	if err != nil {
		return nil, redacted("fetch kubeconfig", err)
	}
	cluster, err := r.d.NewCluster(kc)
	if err != nil {
		return nil, errors.New("connect to Kubernetes: kubeconfig rejected")
	}
	return cluster, nil
}

// redacted replaces an error that may quote the configuration or kubeconfig with a fixed text and its gRPC code.
func redacted(what string, err error) error {
	return fmt.Errorf("%s failed (%s)", what, status.Code(err))
}
