package cluster

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"runtime"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/api/setupapi"
	"github.com/OmniTrustILM/appliance-ng/internal/audit"
	"github.com/OmniTrustILM/appliance-ng/internal/auth"
	"github.com/OmniTrustILM/appliance-ng/internal/kube"
	"github.com/OmniTrustILM/appliance-ng/internal/nodeconfig"
	"github.com/OmniTrustILM/appliance-ng/internal/peer"
	"github.com/OmniTrustILM/appliance-ng/internal/setup"
	"github.com/OmniTrustILM/appliance-ng/internal/talos"
)

// Reasons an addition of nodes is refused or a node fails to join.
const (
	ReasonJoining          = "joining"
	ReasonNoClusterAddress = "noClusterAddress"
	ReasonTooManyNodes     = "tooManyNodes"
	// ReasonClusterUnhealthy is a voting node that is not ready or an etcd member that is not a healthy voter.
	ReasonClusterUnhealthy = "clusterUnhealthy"
	ReasonHostNameTaken    = "hostNameTaken"
	ReasonInvalidCode      = "invalidCode"
	// ReasonFingerprintUnconfirmed is a node whose fingerprint the administrator did not confirm.
	ReasonFingerprintUnconfirmed = "fingerprintUnconfirmed"
	// ReasonFingerprintChanged is a node that presents another certificate than the confirmed one.
	ReasonFingerprintChanged = "fingerprintChanged"
	// ReasonNodeTooOld is an appliance whose first-boot service cannot take a join.
	ReasonNodeTooOld = "nodeTooOld"
	// ReasonNodeNotFresh is a node that does not wait in wizard part 1, such as one whose join was undone.
	ReasonNodeNotFresh    = "nodeNotFresh"
	ReasonNodeBusy        = "nodeBusy"
	ReasonNodeUnreachable = "nodeUnreachable"
	// ReasonReleaseMismatch is a node of another release that cannot install the cluster's.
	ReasonReleaseMismatch = "releaseMismatch"
	// ReasonArchMismatch is a node of another CPU architecture, which the cluster's installer and images do not run on.
	ReasonArchMismatch = "archMismatch"
	// ReasonConfigTooLarge is a configuration larger than the first-boot service takes, such as one with a large
	// trust bundle; it was not sent.
	ReasonConfigTooLarge = "configTooLarge"
	// ReasonJoinTimedOut is a node that did not join in time; it was undone.
	ReasonJoinTimedOut = "joinTimedOut"
	// ReasonJoinStalled is a voting node whose etcd member was promoted but did not get healthy; it is kept, as the
	// cluster may need it for its majority.
	ReasonJoinStalled = "joinStalledAfterPromotion"
	// ReasonInterrupted is a node whose turn came after the leader changed, which kept no setup code.
	ReasonInterrupted  = "interrupted"
	ReasonCopiesBehind = "copiesBehind"
)

// AuditNodeJoin is the audit action of a node that joined or failed to.
const AuditNodeJoin = "node-join"

// maxNodes is the most nodes a cluster has.
const maxNodes = 7

// votingNodes is how many voting nodes a cluster has before nodes join as workers.
const votingNodes = 3

// Defaults of JoinDeps.
const (
	// JoinTimeout bounds the install of a node and the promotion of its etcd member, from the configuration sent;
	// Talos backs off pulls of the installer up to about 5 minutes.
	JoinTimeout = 20 * time.Minute
	// CopyTimeout bounds the copy of the leader's files to a new voting node.
	CopyTimeout = 30 * time.Minute
)

// AuditWriter records entries in the audit log.
type AuditWriter interface {
	Write(e audit.Entry) error
}

// JoinDeps is what Joins need. Left unset, FirstBoot, Dial, Now, Poll and the time-outs take the HTTPS client, a
// TCP connection, time.Now and the defaults.
type JoinDeps struct {
	// Client reads and writes the Appliance, the nodes and the pods, and reads the Platform, past the cache.
	Client    client.Client
	Admission Admission
	// Nodes returns the Talos API of every node, fenced by the leadership.
	Nodes     func(ctx context.Context) (talos.Cluster, error)
	FirstBoot FirstBoot
	// Installer reports whether zot holds the installer image.
	Installer func(ctx context.Context, image string) (bool, error)
	// Copies copies the leader's files to the manager at addr and reports whether it is still behind.
	Copies func(ctx context.Context, addr string) (behind bool, err error)
	// Announce refreshes the announcement of the virtual address for the voting nodes' links.
	Announce func(ctx context.Context) error
	// Queues adds the broker member on the voting node with the host name to ILM's quorum queues once the cluster has
	// three voting nodes; nil does nothing.
	Queues func(ctx context.Context, node string) error
	// Dial checks that address answers on the API server's port.
	Dial  func(ctx context.Context, address string) error
	Audit AuditWriter
	// Secrets returns the trusted CA certificates and the registry credentials the running nodes get; none when unset.
	Secrets func(ctx context.Context, a *v1alpha1.Appliance) (nodeconfig.Secrets, error)
	// Upstreams are the registries zot mirrors.
	Upstreams []string
	// Release is the appliance release the cluster runs.
	Release string
	// PCRKey is the fingerprint of the key the cluster's release, and so its installer, signs its PCRs with; empty
	// when the release names none.
	PCRKey string
	// SigningKey is the fingerprint of the key the cluster's release, and so its installer, signs its images with;
	// empty when the release names none.
	SigningKey string
	// Arch is the CPU architecture the cluster runs; the manager's own when unset.
	Arch          string
	Log           *slog.Logger
	Now           func() time.Time
	Poll          time.Duration
	JoinTimeout   time.Duration
	ReadyTimeout  time.Duration
	CopyTimeout   time.Duration
	SizingTimeout time.Duration
}

func (d *JoinDeps) defaults() {
	if d.Secrets == nil {
		d.Secrets = func(context.Context, *v1alpha1.Appliance) (nodeconfig.Secrets, error) {
			return nodeconfig.Secrets{}, nil
		}
	}
	if d.FirstBoot == nil {
		d.FirstBoot = NewFirstBoot()
	}
	if d.Dial == nil {
		d.Dial = dialAPIServer
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Arch == "" {
		d.Arch = runtime.GOARCH
	}
	if d.Poll == 0 {
		d.Poll = defaultPoll
	}
	if d.JoinTimeout == 0 {
		d.JoinTimeout = JoinTimeout
	}
	if d.ReadyTimeout == 0 {
		d.ReadyTimeout = ReadyTimeout
	}
	if d.CopyTimeout == 0 {
		d.CopyTimeout = CopyTimeout
	}
	if d.SizingTimeout == 0 {
		d.SizingTimeout = SizingTimeout
	}
}

// NewNode is a node to add: where its first-boot service was probed, its setup code and confirmed fingerprint, and
// its identity in the cluster.
type NewNode struct {
	SetupAddress, Code, Fingerprint string
	HostName                        string
	// Address is the static node address in CIDR notation; empty keeps the address DHCP delivers.
	Address, Gateway string
	Tags             []string
}

// Probe is what a probed node presents: its certificate's fingerprint and what it reports of itself.
type Probe struct {
	Fingerprint string
	Info        setupapi.JoinInfo
}

// signIn is a sign-in at the first-boot service of a probed or joining node, with its setup code; both stay in
// memory and go with the leadership.
type signIn struct {
	session     SetupSession
	fingerprint string
	code        string
	// used is when the sign-in was last kept or looked up.
	used time.Time
}

// Joins adds nodes to the cluster, one addition at a time, each holding the shared admission of the long operations
// from its start to its end. Its progress is in status.cluster.join, from which a restarted manager resumes it.
type Joins struct {
	// job's lock also guards signIns.
	job
	deps JoinDeps
	// signIns are the sign-ins at the first-boot services, by setup address.
	signIns map[string]*signIn
}

// NewJoins returns Joins on deps.
func NewJoins(deps JoinDeps) *Joins {
	deps.defaults()
	return &Joins{job: newJob(), deps: deps, signIns: map[string]*signIn{}}
}

// forget forgets the sign-ins of the nodes of join with their codes once it ended, keeping those of other nodes.
func (j *Joins) forget(join *v1alpha1.NodeJoin) {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, n := range join.Nodes {
		delete(j.signIns, n.SetupAddress)
	}
}

// forgetIdle forgets, while no addition runs, the sign-ins with their codes left unused for longer than a setup
// session stays open.
func (j *Joins) forgetIdle() {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.running {
		return
	}
	now := j.deps.Now()
	maps.DeleteFunc(j.signIns, func(_ string, s *signIn) bool { return now.Sub(s.used) > auth.IdleTimeout })
}

// keep keeps s as the sign-in at address; while an addition runs, the sign-in it holds there is never replaced.
func (j *Joins) keep(address string, s *signIn) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.running && j.signIns[address] != nil {
		return
	}
	s.used = j.deps.Now()
	j.signIns[address] = s
}

func (j *Joins) signedIn(address string) *signIn {
	j.mu.Lock()
	defer j.mu.Unlock()
	s := j.signIns[address]
	if s != nil {
		s.used = j.deps.Now()
	}
	return s
}

// Fingerprint returns the fingerprint of the certificate the first-boot service at address presents, for the
// administrator to compare with the one on its console. It sends no setup code.
func (j *Joins) Fingerprint(ctx context.Context, address string) (string, error) {
	fingerprint, err := j.deps.FirstBoot.Fingerprint(ctx, address)
	if err != nil {
		return "", withNode(err, address)
	}
	j.deps.Log.Info("node reached", "address", address)
	return fingerprint, nil
}

// Probe signs in at the first-boot service at address with code, pinned to fingerprint, the one the administrator
// confirmed, and returns what the node reports. It refuses a node of another CPU architecture; the sign-in at any
// other is kept for the addition of the node.
func (j *Joins) Probe(ctx context.Context, address, code, fingerprint string) (Probe, error) {
	if fingerprint == "" {
		return Probe{}, &Error{Reason: ReasonFingerprintUnconfirmed, Node: address}
	}
	// A node probed again with its code keeps its sign-in: the node allows one at a time.
	if s := j.signedIn(address); s != nil && sameFingerprint(s.fingerprint, fingerprint) && setup.SameCode(s.code, code) {
		if info, err := s.session.Info(ctx); err == nil {
			return Probe{Fingerprint: s.fingerprint, Info: info}, nil
		}
	}
	session, err := j.deps.FirstBoot.Open(ctx, address, code, fingerprint)
	if err != nil {
		return Probe{}, withNode(err, address)
	}
	info, err := session.Info(ctx)
	if err != nil {
		return Probe{}, withNode(err, address)
	}
	if err := j.checkArch(info); err != nil {
		return Probe{}, withNode(err, address)
	}
	j.keep(address, &signIn{session: session, fingerprint: fingerprint, code: code})
	j.deps.Log.Info("node probed", "address", address, "release", info.Release, "arch", info.Arch, "installed", info.Installed)
	return Probe{Fingerprint: fingerprint, Info: info}, nil
}

// withNode names node in err, an *Error, unless it names one.
func withNode(err error, node string) error {
	var e *Error
	if errors.As(err, &e) && e.Node == "" {
		e.Node = node
	}
	return err
}

// Start adds nodes, started by user, one after the other in the background. It refuses with an *Error before setup
// is complete, while another long operation, an address change or an addition runs, without a cluster address, while
// the cluster is not healthy, and for a node that is taken, cannot be reached as confirmed or cannot install the
// cluster's release.
func (j *Joins) Start(ctx context.Context, nodes []NewNode, user string) error {
	if !j.begin() {
		return &Error{Reason: ReasonJoining}
	}
	release, err := j.deps.Admission.Hold()
	if err != nil {
		j.end()
		return &Error{Reason: ReasonBusy, err: err}
	}
	join, err := j.admit(ctx, nodes, user)
	if err != nil {
		release()
		j.end()
		return err
	}
	j.deps.Log.Info("nodes joining", "nodes", len(join.Nodes))
	j.start(ctx, join, release)
	return nil
}

// start runs join in the background until the manager stops leading.
func (j *Joins) start(ctx context.Context, join *v1alpha1.NodeJoin, release func()) {
	j.background(ctx, func(ctx context.Context) { j.run(ctx, join, release) })
}

// admit refuses an addition of nodes that may not start now and records it in the status.
func (j *Joins) admit(ctx context.Context, nodes []NewNode, user string) (*v1alpha1.NodeJoin, error) {
	a, err := appliance(ctx, j.deps.Client)
	if err != nil {
		return nil, err
	}
	if err := admissible(a, len(nodes)); err != nil {
		return nil, err
	}
	live := &corev1.NodeList{}
	if err := j.deps.Client.List(ctx, live); err != nil {
		return nil, fmt.Errorf("list the nodes: %w", err)
	}
	if err := checkNewNodes(a, live.Items, nodes); err != nil {
		return nil, err
	}
	if err := j.healthy(ctx, a); err != nil {
		return nil, err
	}
	cluster, err := j.facts(ctx)
	if err != nil {
		return nil, err
	}
	join := &v1alpha1.NodeJoin{StartedAt: metav1.NewTime(j.deps.Now()), StartedBy: user}
	for _, n := range nodes {
		if err := j.reach(ctx, n, cluster.installer); err != nil {
			return nil, withNode(err, n.HostName)
		}
		join.Nodes = append(join.Nodes, v1alpha1.JoiningNode{
			HostName: n.HostName, SetupAddress: n.SetupAddress, Fingerprint: n.Fingerprint, Address: n.Address,
			Gateway: n.Gateway, Tags: n.Tags,
		})
	}
	return join, j.record(ctx, join)
}

// admissible refuses an addition of count nodes to a while it may not start.
func admissible(a *v1alpha1.Appliance, count int) error {
	if err := idle(a); err != nil {
		return err
	}
	switch {
	case a.Status.Cluster == nil || a.Status.Cluster.AddressChange == nil || a.Status.Cluster.AddressChange.Step != v1alpha1.AddressStepDone:
		return &Error{Reason: ReasonNoClusterAddress}
	case len(a.Spec.Cluster.Nodes)+count > maxNodes:
		return &Error{Reason: ReasonTooManyNodes}
	}
	return nil
}

// checkNewNodes refuses a node whose host name or address is taken by a node of a, a live Kubernetes node, the
// cluster or console address or a node before it, and one whose fingerprint was not confirmed. Host names are
// compared by their first label, the name of their Kubernetes node.
func checkNewNodes(a *v1alpha1.Appliance, live []corev1.Node, nodes []NewNode) error {
	names := map[string]bool{}
	for _, n := range a.Spec.Cluster.Nodes {
		names[firstLabel(n.HostName)] = true
	}
	for i := range live {
		names[firstLabel(live[i].Name)] = true
	}
	taken := takenAddresses(a, live)
	for _, shared := range []string{a.Spec.Cluster.Address.Virtual, a.Spec.Cluster.Address.Console} {
		if addr, err := netip.ParseAddr(shared); err == nil {
			taken = append(taken, addr)
		}
	}
	for _, n := range nodes {
		if n.Fingerprint == "" {
			return &Error{Reason: ReasonFingerprintUnconfirmed, Node: n.HostName}
		}
		if names[firstLabel(n.HostName)] {
			return &Error{Reason: ReasonHostNameTaken, Node: n.HostName}
		}
		names[firstLabel(n.HostName)] = true
		if p, err := netip.ParsePrefix(n.Address); err == nil {
			if slices.Contains(taken, p.Addr()) {
				return &Error{Reason: ReasonAddressTaken, Node: n.HostName}
			}
			taken = append(taken, p.Addr())
		}
	}
	return nil
}

// firstLabel is the first label of a host name, the name of its Kubernetes node.
func firstLabel(host string) string {
	label, _, _ := strings.Cut(host, ".")
	return label
}

// healthy refuses a cluster whose voting nodes are not all ready or whose etcd members are not all healthy voters of
// voting nodes: a member that is no voting node would make the next voting node one voter too many.
func (j *Joins) healthy(ctx context.Context, a *v1alpha1.Appliance) error {
	list := &corev1.NodeList{}
	if err := j.deps.Client.List(ctx, list); err != nil {
		return fmt.Errorf("list the nodes: %w", err)
	}
	for _, n := range a.Spec.Cluster.Nodes {
		if kn := peer.KubeNode(list.Items, n); n.Voting() && (kn == nil || !nodeReady(kn)) {
			return &Error{Reason: ReasonClusterUnhealthy, Node: n.HostName}
		}
	}
	nodes, err := j.deps.Nodes(ctx)
	if err != nil {
		return &Error{Reason: ReasonClusterUnhealthy, err: err}
	}
	members, err := nodes.EtcdMembers(ctx)
	if err != nil {
		return &Error{Reason: ReasonClusterUnhealthy, err: err}
	}
	for _, m := range members {
		if !m.Healthy || m.Learner || !votingMember(a, m.HostName) {
			return &Error{Reason: ReasonClusterUnhealthy, Node: m.HostName}
		}
	}
	if len(members) == 0 {
		return &Error{Reason: ReasonClusterUnhealthy, err: errors.New("no etcd member")}
	}
	return nil
}

// votingMember reports whether the etcd member named host, as Talos names it, is a voting node of a.
func votingMember(a *v1alpha1.Appliance, host string) bool {
	return slices.ContainsFunc(a.Spec.Cluster.Nodes, func(n v1alpha1.ClusterNode) bool {
		return n.Voting() && MemberOf([]talos.EtcdMember{{HostName: host}}, n.HostName) != nil
	})
}

func nodeReady(n *corev1.Node) bool {
	return slices.ContainsFunc(n.Status.Conditions, func(c corev1.NodeCondition) bool {
		return c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue
	})
}

// reach signs in at the first-boot service of n pinned to its confirmed fingerprint, keeping the probe's sign-in when
// it was made with that fingerprint, and checks that n can install the cluster's installer.
func (j *Joins) reach(ctx context.Context, n NewNode, installer string) error {
	s := j.signedIn(n.SetupAddress)
	if s == nil || !sameFingerprint(s.fingerprint, n.Fingerprint) {
		session, err := j.deps.FirstBoot.Open(ctx, n.SetupAddress, n.Code, n.Fingerprint)
		if err != nil {
			return err
		}
		s = &signIn{session: session, fingerprint: n.Fingerprint, code: n.Code}
	}
	// The probe's sign-in proved its code; another one would only fail at the node later.
	if !setup.SameCode(s.code, n.Code) {
		return &Error{Reason: ReasonInvalidCode}
	}
	info, err := s.session.Info(ctx)
	if err != nil {
		return err
	}
	if err := j.checkArch(info); err != nil {
		return err
	}
	if err := j.checkRelease(ctx, info, installer); err != nil {
		return err
	}
	j.keep(n.SetupAddress, s)
	return nil
}

// checkArch refuses a node of another CPU architecture than the cluster's.
func (j *Joins) checkArch(info setupapi.JoinInfo) error {
	if info.Arch == j.deps.Arch {
		return nil
	}
	return &Error{Reason: ReasonArchMismatch, Arch: j.deps.Arch, err: fmt.Errorf("node architecture %q", info.Arch)}
}

// checkRelease refuses a node whose first-boot service does not add the encryption of its volumes, which would
// apply the cluster's configuration with plaintext volumes, and a node of another release unless it runs from the
// ISO, which installs the cluster's installer, zot holds that installer, and the node would seal its volumes to its
// TPM, if at all, under the PCR key of a node of the cluster: the cluster's installer could not unlock them under
// another. The manager never pushes an installer itself.
func (j *Joins) checkRelease(ctx context.Context, info setupapi.JoinInfo, installer string) error {
	if info.EncryptsVolumes == nil || !*info.EncryptsVolumes {
		return &Error{Reason: ReasonNodeTooOld, err: fmt.Errorf("release %s does not encrypt its volumes", info.Release)}
	}
	if info.Release == j.deps.Release {
		if info.Installed {
			return nil
		}
		return j.checkPCRKey(ctx, info, true)
	}
	if info.Installed {
		return &Error{Reason: ReasonReleaseMismatch, Release: j.deps.Release, err: fmt.Errorf("installed release %s", info.Release)}
	}
	if err := j.checkPCRKey(ctx, info, false); err != nil {
		return err
	}
	ok, err := j.deps.Installer(ctx, installer)
	switch {
	case err != nil:
		return fmt.Errorf("look for the installer in the registry: %w", err)
	case !ok:
		return &Error{Reason: ReasonReleaseMismatch, Release: j.deps.Release, err: fmt.Errorf("release %s and no installer of %s in the registry", info.Release, j.deps.Release)}
	}
	return nil
}

// checkPCRKey refuses a node running from the ISO that would seal its volumes to its TPM under a PCR key the
// cluster's installer may not sign its PCRs with: another than the key the cluster's release names, or, for a release
// that names none, than a node of the cluster reports. For a build of the cluster's own release, sameRelease, a cluster
// whose nodes report no key takes it.
func (j *Joins) checkPCRKey(ctx context.Context, info setupapi.JoinInfo, sameRelease bool) error {
	if info.PcrKeyFingerprint == nil || *info.PcrKeyFingerprint == "" {
		return nil
	}
	key := *info.PcrKeyFingerprint
	if j.deps.PCRKey != "" {
		if key == j.deps.PCRKey {
			return nil
		}
		return &Error{Reason: ReasonReleaseMismatch, Release: j.deps.Release, err: fmt.Errorf(
			"release %s would seal the volumes under PCR key %s, the cluster's release signs with %s", info.Release, key, j.deps.PCRKey)}
	}
	a, err := appliance(ctx, j.deps.Client)
	if err != nil {
		return err
	}
	reported := reportedPCRKeys(a)
	others := slices.ContainsFunc(reported, func(k string) bool { return k != key })
	if len(reported) > 0 && !others || sameRelease && len(reported) == 0 {
		return nil
	}
	return &Error{Reason: ReasonReleaseMismatch, Release: j.deps.Release, err: fmt.Errorf(
		"release %s would seal the volumes under PCR key %s, which not every node of the cluster reports", info.Release, key)}
}

// reportedPCRKeys returns the PCR signing keys the nodes of a's cluster report.
func reportedPCRKeys(a *v1alpha1.Appliance) []string {
	var keys []string
	if a.Status.Cluster == nil {
		return keys
	}
	for _, n := range a.Status.Cluster.Nodes {
		if n.PCRKeyFingerprint != "" {
			keys = append(keys, n.PCRKeyFingerprint)
		}
	}
	return keys
}

// Resume resumes the addition a restart cut off at the steps its status records, taking the shared admission again.
// Without such an addition, or while this manager runs one, it does nothing.
func (j *Joins) Resume(ctx context.Context) error {
	return j.resume(ctx, j.deps.Admission, func(ctx context.Context) (func(func()), error) {
		a, err := appliance(ctx, j.deps.Client)
		if err != nil || a.Status.Cluster == nil || !a.Status.Cluster.Join.Running() {
			return nil, client.IgnoreNotFound(err)
		}
		join := a.Status.Cluster.Join.DeepCopy()
		return func(release func()) {
			j.deps.Log.Info("nodes joining resumed")
			j.start(ctx, join, release)
		}, nil
	})
}

// KeepResuming resumes an addition left unfinished and forgets idle sign-ins every poll interval until ctx ends, the
// end of this manager's leadership, which stops an addition at its recorded steps. It runs once.
func (j *Joins) KeepResuming(ctx context.Context) error {
	for {
		if err := j.Resume(ctx); err != nil {
			j.deps.Log.Warn("could not resume the nodes joining", "reason", Reason(err), "error", err)
		}
		j.forgetIdle()
		select {
		case <-ctx.Done():
			close(j.stopped)
			return nil
		case <-time.After(j.deps.Poll):
		}
	}
}

// run joins the nodes of join one after the other and releases the admission at its end. A node that fails ends the
// addition; one cut off by the end of ctx is left for Resume.
func (j *Joins) run(ctx context.Context, join *v1alpha1.NodeJoin, release func()) {
	defer j.end()
	defer j.forget(join)
	defer release()
	for i := range join.Nodes {
		if err := j.runNode(ctx, join, &join.Nodes[i]); err != nil {
			j.stop(ctx, join, &join.Nodes[i], err)
			return
		}
	}
	j.deps.Log.Info("nodes joined", "nodes", len(join.Nodes))
}

// joinStep is a step of a joining node and what it does.
type joinStep struct {
	name string
	do   func(context.Context, *v1alpha1.NodeJoin, *v1alpha1.JoiningNode) error
}

// steps are the steps of a node of role in the order they run; a voting node ends waiting for the platform sizing.
func (j *Joins) steps(role v1alpha1.NodeRole) []joinStep {
	voting := role == v1alpha1.NodeRoleVoting
	steps := []joinStep{{v1alpha1.JoinStepConfigure, j.configure}, {v1alpha1.JoinStepInstall, j.install}}
	if voting {
		steps = append(steps, joinStep{v1alpha1.JoinStepEtcd, j.etcd})
	}
	steps = append(steps, joinStep{v1alpha1.JoinStepReady, j.ready})
	if voting {
		steps = append(steps, joinStep{v1alpha1.JoinStepCopies, j.copies}, joinStep{v1alpha1.JoinStepSizing, j.sizing})
	}
	return steps
}

// runNode runs the steps of n from its recorded one, recording each before it starts. A node whose turn comes gets
// its role then: voting while the cluster has fewer than three voting nodes.
func (j *Joins) runNode(ctx context.Context, join *v1alpha1.NodeJoin, n *v1alpha1.JoiningNode) error {
	if n.Step == v1alpha1.JoinStepDone {
		return nil
	}
	if n.Role == "" {
		role, err := j.role(ctx)
		if err != nil {
			return err
		}
		n.Role = role
	}
	steps := j.steps(n.Role)
	start := max(slices.IndexFunc(steps, func(s joinStep) bool { return s.name == n.Step }), 0)
	for _, s := range steps[start:] {
		n.Step = s.name
		if err := j.record(ctx, join); err != nil {
			return err
		}
		if err := s.do(ctx, join, n); err != nil {
			return err
		}
	}
	n.Step = v1alpha1.JoinStepDone
	if err := j.record(ctx, join); err != nil {
		return err
	}
	j.deps.Log.Info("node joined", "node", n.HostName, "role", n.Role)
	j.auditJoin(n, "")
	return nil
}

// role is the role of the next node: voting while the cluster has fewer than three voting nodes, else worker.
func (j *Joins) role(ctx context.Context) (v1alpha1.NodeRole, error) {
	a, err := appliance(ctx, j.deps.Client)
	if err != nil {
		return "", err
	}
	if votingCount(a) < votingNodes {
		return v1alpha1.NodeRoleVoting, nil
	}
	return v1alpha1.NodeRoleWorker, nil
}

// stop records the failure err of n, unless the end of ctx cut the step off.
func (j *Joins) stop(ctx context.Context, join *v1alpha1.NodeJoin, n *v1alpha1.JoiningNode, err error) {
	if ctx.Err() != nil {
		j.deps.Log.Warn("node joining interrupted; it resumes from its recorded step", "node", n.HostName, "step", n.Step, "error", err)
		return
	}
	j.deps.Log.Error("node failed to join", "node", n.HostName, "step", n.Step, "reason", Reason(err), "error", err)
	n.Failure = Reason(err)
	if err := j.record(ctx, join); err != nil {
		j.deps.Log.Warn("could not record the failed join", "error", err)
	}
	j.auditJoin(n, n.Failure)
}

// auditJoin records that n joined, or failed to for reason.
func (j *Joins) auditJoin(n *v1alpha1.JoiningNode, reason string) {
	e := audit.Entry{
		Time: j.deps.Now().UTC(), User: audit.SystemUser, Action: AuditNodeJoin, Result: "success",
		Details: map[string]string{"node": n.HostName, "role": string(n.Role)},
	}
	if reason != "" {
		e.Result, e.Details["step"], e.Details["reason"] = "failure", n.Step, reason
	}
	if err := j.deps.Audit.Write(e); err != nil {
		j.deps.Log.Error("could not record the join in the audit log", "node", n.HostName, "error", err)
	}
}

// record writes join to status.cluster.join.
func (j *Joins) record(ctx context.Context, join *v1alpha1.NodeJoin) error {
	c := join.DeepCopy()
	return updateStatus(ctx, j.deps.Client, func(s *v1alpha1.ApplianceStatus) { clusterStatus(s).Join = c })
}

// configure sends n its configuration over its pinned sign-in, once: a node sent its configuration before a restart
// goes on to install, one whose turn had not come is refused, as its setup code went with the old leader.
func (j *Joins) configure(ctx context.Context, join *v1alpha1.NodeJoin, n *v1alpha1.JoiningNode) error {
	if n.SentAt != nil {
		return nil
	}
	s := j.signedIn(n.SetupAddress)
	switch {
	case s == nil:
		return &Error{Reason: ReasonInterrupted, Node: n.HostName}
	case !sameFingerprint(s.fingerprint, n.Fingerprint):
		return &Error{Reason: ReasonFingerprintChanged, Node: n.HostName}
	}
	s, err := j.liveSignIn(ctx, n, s)
	if err != nil {
		return withNode(err, n.HostName)
	}
	// The cluster may have changed since the addition started or the node before joined.
	a, err := appliance(ctx, j.deps.Client)
	if err != nil {
		return err
	}
	if err := j.healthy(ctx, a); err != nil {
		return err
	}
	config, err := j.joinConfig(ctx, n, s)
	if err == nil {
		err = checkJoinSize(s.code, config)
	}
	if err != nil {
		return withNode(err, n.HostName)
	}
	// Recorded before it is sent: after a restart the node is waited for, as it may have it.
	sent := metav1.NewTime(j.deps.Now())
	n.SentAt = &sent
	if err := j.record(ctx, join); err != nil {
		return err
	}
	err = s.session.Join(ctx, s.code, config)
	if maybeSent(err) {
		// A lost answer may hide an accepted configuration: install waits for the node and undoes a join that stalls.
		j.deps.Log.Warn("the node's answer to its configuration was lost; waiting for it to join", "node", n.HostName, "error", err)
		return nil
	}
	return withNode(err, n.HostName)
}

// liveSignIn returns s, or a new sign-in with its code, pinned to n's confirmed fingerprint, once the node ended the
// setup session of s, which goes idle while the nodes before n join.
func (j *Joins) liveSignIn(ctx context.Context, n *v1alpha1.JoiningNode, s *signIn) (*signIn, error) {
	if _, err := s.session.Info(ctx); !errors.Is(err, errSessionEnded) {
		return s, err
	}
	session, err := j.deps.FirstBoot.Open(ctx, n.SetupAddress, s.code, n.Fingerprint)
	if err != nil {
		return nil, err
	}
	renewed := &signIn{session: session, fingerprint: n.Fingerprint, code: s.code, used: j.deps.Now()}
	j.mu.Lock()
	j.signIns[n.SetupAddress] = renewed
	j.mu.Unlock()
	j.deps.Log.Info("signed in again at the node whose setup session ended", "node", n.HostName)
	return renewed, nil
}

// maybeSent reports whether err leaves open that the node took its configuration: a failed connection or an answer
// other than a refusal.
func maybeSent(err error) bool {
	return err != nil && Reason(err) == ReasonNodeUnreachable
}

// install waits until n installed and runs: it registered in Kubernetes or, for a voting node, joined etcd. Its join
// is undone when it does not in time.
func (j *Joins) install(ctx context.Context, _ *v1alpha1.NodeJoin, n *v1alpha1.JoiningNode) error {
	return j.untilJoined(ctx, n, func(ctx context.Context) bool {
		if kn, err := j.kubeNode(ctx, n); err == nil && kn != nil {
			return true
		}
		m, err := j.member(ctx, n)
		return n.Role == v1alpha1.NodeRoleVoting && err == nil && m != nil
	})
}

// etcd waits until the etcd member of n is a healthy voter, undoing its join when it is not in time and still a
// learner.
func (j *Joins) etcd(ctx context.Context, _ *v1alpha1.NodeJoin, n *v1alpha1.JoiningNode) error {
	return j.untilJoined(ctx, n, func(ctx context.Context) bool {
		m, err := j.member(ctx, n)
		return err == nil && m != nil && !m.Learner && m.Healthy
	})
}

// untilJoined polls done until the join time-out from the configuration sent, and undoes the join of n at its end.
func (j *Joins) untilJoined(ctx context.Context, n *v1alpha1.JoiningNode, done func(context.Context) bool) error {
	left := j.deps.JoinTimeout
	if n.SentAt != nil {
		left = n.SentAt.Add(j.deps.JoinTimeout).Sub(j.deps.Now())
	}
	err := poll(ctx, j.deps.Poll, max(left, 0), done)
	if err == nil || ctx.Err() != nil {
		return err
	}
	return j.abort(ctx, n)
}

// abort undoes the join of n that did not complete in time: a learner member is removed, the node reset when
// Kubernetes knows it and its Kubernetes node deleted. A promoted member is never removed: with the second voting
// node down the cluster has no majority without it.
func (j *Joins) abort(ctx context.Context, n *v1alpha1.JoiningNode) error {
	nodes, err := j.deps.Nodes(ctx)
	if err != nil {
		return &Error{Reason: ReasonJoinTimedOut, Node: n.HostName, err: err}
	}
	if n.Role == v1alpha1.NodeRoleVoting {
		if err := j.removeLearner(ctx, nodes, n); err != nil {
			return err
		}
	}
	kn, err := j.kubeNode(ctx, n)
	if err == nil && kn != nil {
		if a, err := appliance(ctx, j.deps.Client); err != nil || !joiningNode(a, kn, n) {
			j.deps.Log.Error("the Kubernetes node found for the node whose join timed out is not it; it is left alone", "node", n.HostName, "kubeNode", kn.Name, "error", err)
			return &Error{Reason: ReasonJoinTimedOut, Node: n.HostName, err: err}
		}
		if err := nodes.Reset(ctx, kn.Name); err != nil {
			j.deps.Log.Warn("could not reset the node whose join was undone; it is reinstalled before a retry", "node", n.HostName, "error", err)
		}
		if err := j.deps.Client.Delete(ctx, kn); client.IgnoreNotFound(err) != nil {
			return &Error{Reason: ReasonJoinTimedOut, Node: n.HostName, err: err}
		}
	}
	j.deps.Log.Warn("node did not join in time; its join was undone", "node", n.HostName)
	return &Error{Reason: ReasonJoinTimedOut, Node: n.HostName}
}

// joiningNode reports whether kn is the Kubernetes node of the joining node n: named as n, and no node of a.
func joiningNode(a *v1alpha1.Appliance, kn *corev1.Node, n *v1alpha1.JoiningNode) bool {
	return (kn.Name == n.HostName || kn.Name == firstLabel(n.HostName)) && peer.NodeEntry(a, kn) == nil
}

// removeLearner removes the etcd member of n while it is a learner and refuses with ReasonJoinStalled when it is a
// voter or the members cannot be read.
func (j *Joins) removeLearner(ctx context.Context, nodes talos.Cluster, n *v1alpha1.JoiningNode) error {
	members, err := nodes.EtcdMembers(ctx)
	if err != nil {
		return &Error{Reason: ReasonJoinStalled, Node: n.HostName, err: err}
	}
	m := MemberOf(members, n.HostName)
	switch {
	case m == nil:
		return nil
	case !m.Learner:
		j.deps.Log.Error("node was promoted but did not get healthy; it is kept, bring it back or restore", "node", n.HostName)
		return &Error{Reason: ReasonJoinStalled, Node: n.HostName}
	}
	if err := nodes.RemoveEtcdMember(ctx, m.ID); err != nil {
		return &Error{Reason: ReasonJoinTimedOut, Node: n.HostName, err: err}
	}
	j.deps.Log.Warn("learner of a node that did not join in time removed", "node", n.HostName)
	return nil
}

// member returns the etcd member of n, nil while it has none.
func (j *Joins) member(ctx context.Context, n *v1alpha1.JoiningNode) (*talos.EtcdMember, error) {
	nodes, err := j.deps.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	members, err := nodes.EtcdMembers(ctx)
	if err != nil {
		return nil, err
	}
	return MemberOf(members, n.HostName), nil
}

// MemberOf returns the member of members named host or its first label, as Talos names it.
func MemberOf(members []talos.EtcdMember, host string) *talos.EtcdMember {
	for i := range members {
		if sameHost(members[i].HostName, host) {
			return &members[i]
		}
	}
	return nil
}

// kubeNode returns the Kubernetes node of n, nil while it has none.
func (j *Joins) kubeNode(ctx context.Context, n *v1alpha1.JoiningNode) (*corev1.Node, error) {
	live, err := kubeNodes(ctx, j.deps.Client)
	if err != nil {
		return nil, err
	}
	return peer.KubeNode(live, v1alpha1.ClusterNode{HostName: n.HostName, Address: n.Address}), nil
}

// ready waits until n is ready, and a voting node's API server answers, then records n among the cluster nodes. A
// voting node's links join the announcement of the virtual address, and its manager and zot get ready; a worker's
// Cilium agent gets ready.
func (j *Joins) ready(ctx context.Context, _ *v1alpha1.NodeJoin, n *v1alpha1.JoiningNode) error {
	voting := n.Role == v1alpha1.NodeRoleVoting
	err := poll(ctx, j.deps.Poll, j.deps.ReadyTimeout, func(ctx context.Context) bool {
		kn, err := j.kubeNode(ctx, n)
		return err == nil && kn != nil && nodeReady(kn) && (!voting || j.apiServerReady(ctx, kn))
	})
	if err != nil {
		return &Error{Reason: ReasonNotReady, Node: n.HostName, err: err}
	}
	if err := j.addEntry(ctx, n); err != nil {
		return err
	}
	pods := workerPods
	if voting {
		if err := j.deps.Announce(ctx); err != nil {
			return fmt.Errorf("refresh the announcement of the cluster address: %w", err)
		}
		pods = votingPods
	}
	err = poll(ctx, j.deps.Poll, j.deps.ReadyTimeout, func(ctx context.Context) bool {
		kn, err := j.kubeNode(ctx, n)
		return err == nil && kn != nil && j.podsReady(ctx, kn.Name, pods)
	})
	if err != nil {
		return &Error{Reason: ReasonNotReady, Node: n.HostName, err: err}
	}
	return nil
}

// apiServerReady reports whether the API server of the voting node kn runs ready and answers at the node: a node
// registers through the cluster address before its own API server serves.
func (j *Joins) apiServerReady(ctx context.Context, kn *corev1.Node) bool {
	pod := &corev1.Pod{}
	if err := j.deps.Client.Get(ctx, client.ObjectKey{Namespace: apiServerNamespace, Name: "kube-apiserver-" + kn.Name}, pod); err != nil || !podReady(pod) {
		return false
	}
	addr, ok := internalAddress(kn)
	return ok && j.deps.Dial(ctx, addr) == nil
}

// nodePod is an app a node runs, by its namespace and name label.
type nodePod struct{ namespace, app string }

var (
	// votingPods are the manager and zot every voting node runs.
	votingPods = []nodePod{{kube.SystemNamespace, "appliance-manager"}, {kube.SystemNamespace, "zot"}}
	// workerPods are the Cilium agent that networks a worker's pods.
	workerPods = []nodePod{{apiServerNamespace, "cilium-agent"}}
)

// podsReady reports whether each of apps runs ready on the node named node.
func (j *Joins) podsReady(ctx context.Context, node string, apps []nodePod) bool {
	for _, app := range apps {
		pods := &corev1.PodList{}
		if err := j.deps.Client.List(ctx, pods, client.InNamespace(app.namespace), client.MatchingLabels{"app.kubernetes.io/name": app.app}); err != nil {
			return false
		}
		if !slices.ContainsFunc(pods.Items, func(p corev1.Pod) bool { return p.Spec.NodeName == node && podReady(&p) }) {
			return false
		}
	}
	return true
}

func internalAddress(kn *corev1.Node) (string, bool) {
	for _, a := range kn.Status.Addresses {
		if a.Type == corev1.NodeInternalIP {
			return a.Address, true
		}
	}
	return "", false
}

// addEntry records n among the cluster nodes, unless it is there, with the signing key of the cluster's release, whose
// installer the node booted. A voting node takes the place of a replaced one.
func (j *Joins) addEntry(ctx context.Context, n *v1alpha1.JoiningNode) error {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		a, err := appliance(ctx, j.deps.Client)
		if err != nil || a.Spec.NodeNamed(n.HostName) != nil {
			return err
		}
		a.Spec.Cluster.Nodes = append(a.Spec.Cluster.Nodes, v1alpha1.ClusterNode{
			HostName: n.HostName, Address: n.Address, Gateway: n.Gateway, Role: n.Role, Tags: n.Tags,
		})
		return j.deps.Client.Update(ctx, a, client.FieldOwner(kube.ManagerFieldManager))
	})
	if err != nil {
		return fmt.Errorf("record node %s: %w", n.HostName, err)
	}
	if n.Role == v1alpha1.NodeRoleWorker && j.deps.SigningKey == "" {
		return nil
	}
	return updateStatus(ctx, j.deps.Client, func(s *v1alpha1.ApplianceStatus) {
		if j.deps.SigningKey != "" {
			recordSigningKey(clusterStatus(s), n.HostName, j.deps.SigningKey)
		}
		if n.Role != v1alpha1.NodeRoleWorker && s.Cluster != nil {
			s.Cluster.Replacing = ""
		}
	})
}

// recordSigningKey records key as the signing key of the node with host name node in st.
func recordSigningKey(st *v1alpha1.ClusterStatus, node, key string) {
	i := slices.IndexFunc(st.Nodes, func(n v1alpha1.NodeStatus) bool { return n.HostName == node })
	if i < 0 {
		st.Nodes = append(st.Nodes, v1alpha1.NodeStatus{HostName: node})
		i = len(st.Nodes) - 1
	}
	st.Nodes[i].SigningKeyFingerprint = key
}

// copies waits until the leader's files are copied to the voting node n.
func (j *Joins) copies(ctx context.Context, _ *v1alpha1.NodeJoin, n *v1alpha1.JoiningNode) error {
	kn, err := j.kubeNode(ctx, n)
	if err != nil || kn == nil {
		return fmt.Errorf("find node %s: %w", n.HostName, errors.Join(err, apierrors.NewNotFound(corev1.Resource("nodes"), n.HostName)))
	}
	addr, _ := internalAddress(kn)
	var last error
	err = poll(ctx, j.deps.Poll, j.deps.CopyTimeout, func(ctx context.Context) bool {
		behind, err := j.deps.Copies(ctx, addr)
		last = err
		return err == nil && !behind
	})
	if err != nil {
		return &Error{Reason: ReasonCopiesBehind, Node: n.HostName, err: errors.Join(err, last)}
	}
	return nil
}
