package manager

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	configdoc "github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/types/block"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/platform"
	"github.com/OmniTrustILM/appliance-ng/internal/talos"
)

// volumeNode is a node that reports its data volume.
type volumeNode struct {
	talos.Node
	size, free uint64
	secureBoot bool
	// pcrKey is the fingerprint of the node's PCR signing key; empty when it reports none.
	pcrKey string
	// stateKey is the key the node's STATE volume is sealed with: the TPM, a node key or, when empty, none.
	stateKey string
	err      error
	// docsErr fails the read of the machine configuration alone.
	docsErr error
}

func (n *volumeNode) Documents(context.Context, ...string) ([]configdoc.Document, error) {
	if n.err != nil {
		return nil, n.err
	}
	if n.docsErr != nil {
		return nil, n.docsErr
	}
	state := block.NewVolumeConfigV1Alpha1()
	state.MetaName = "STATE"
	switch n.stateKey {
	case talos.EncryptionTPM:
		state.EncryptionSpec.EncryptionKeys = []block.EncryptionKey{{KeyTPM: &block.EncryptionKeyTPM{}}}
	case talos.EncryptionNodeKey:
		state.EncryptionSpec.EncryptionKeys = []block.EncryptionKey{{KeyNodeID: &block.EncryptionKeyNodeID{}}}
	}
	return []configdoc.Document{state}, nil
}

func (n *volumeNode) SecurityState(context.Context) (talos.SecurityState, error) {
	return talos.SecurityState{SecureBoot: n.secureBoot, PCRSigningKeyFingerprint: n.pcrKey}, n.err
}

func (n *volumeNode) DataVolume(context.Context) (uint64, uint64, error) {
	return n.size, n.free, n.err
}

// etcdCluster is a Talos cluster with etcd members and nodes by host name.
type etcdCluster struct {
	fakeTalosCluster
	members    []talos.EtcdMember
	membersErr error
}

func (c *etcdCluster) EtcdMembers(context.Context) ([]talos.EtcdMember, error) {
	return c.members, c.membersErr
}

// createReadyNode creates the Kubernetes node name at ip with its Ready condition, capacity and versions.
func createReadyNode(t *testing.T, name, ip string, ready bool) {
	t.Helper()
	ctx := context.Background()
	node := createKubeNode(t, name, ip, "boot-"+name)
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}}
	node.Status.Capacity = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourceMemory: resource.MustParse("16Gi")}
	node.Status.NodeInfo.OSImage = "Talos (v1.14.5)"
	node.Status.NodeInfo.KubeletVersion = "v1.37.1"
	if err := testClient.Status().Update(ctx, node); err != nil {
		t.Fatal(err)
	}
}

// createPrimaryPod creates the database primary's pod on the node named node.
func createPrimaryPod(t *testing.T, node string) {
	t.Helper()
	ctx := context.Background()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: platform.Namespace, Name: "ilm-db-1", Labels: map[string]string{
			"cnpg.io/cluster": platform.Name + "-db", "cnpg.io/instanceRole": "primary",
		}},
		Spec: corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: "postgres", Image: "postgres"}}},
	}
	if err := testClient.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testClient.Delete(ctx, pod) })
}

func threeNodeSpec() v1alpha1.ApplianceSpec {
	return v1alpha1.ApplianceSpec{Cluster: v1alpha1.ClusterSpec{Nodes: []v1alpha1.ClusterNode{
		{HostName: "ilm1.example.com", Address: "192.0.2.11/24", Gateway: "192.0.2.1", Tags: []string{"hsm"}},
		{HostName: "ilm2.example.com", Address: "192.0.2.12/24", Gateway: "192.0.2.1", Role: v1alpha1.NodeRoleVoting},
		{HostName: "ilm3.example.com", Address: "192.0.2.13/24", Gateway: "192.0.2.1", Role: v1alpha1.NodeRoleWorker},
	}}}
}

// setClusterStatus writes cluster as the status of the Appliance.
func setClusterStatus(t *testing.T, cluster *v1alpha1.ClusterStatus) {
	t.Helper()
	a := getAppliance(t)
	a.Status.Cluster = cluster
	if err := testClient.Status().Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
}

func newObserver(cluster talos.Cluster, leader string) *ClusterObserver {
	return &ClusterObserver{
		Client: testClient,
		Nodes:  func(context.Context) (talos.Cluster, error) { return cluster, nil },
		Leader: func(context.Context) (string, error) { return leader, nil },
	}
}

// TestClusterStatusPerNode records every node's role, readiness, versions, CPUs, memory, data volume and tags, the
// leader and the database primary by host name, in the order of the spec, keeps the copy and configuration flags of
// the other writers and drops the entries of nodes that left both the spec and Kubernetes.
func TestClusterStatusPerNode(t *testing.T) {
	createAppliance(t, threeNodeSpec())
	createReadyNode(t, "ilm1", "192.0.2.11", true)
	createReadyNode(t, "ilm2", "192.0.2.12", true)
	createReadyNode(t, "ilm3", "192.0.2.13", false)
	createReadyNode(t, "joining", "192.0.2.14", false)
	createPrimaryPod(t, "ilm2")
	setClusterStatus(t, &v1alpha1.ClusterStatus{AddressHolder: "ilm1.example.com", Nodes: []v1alpha1.NodeStatus{
		{HostName: "ilm2.example.com", CopyBehind: true, ConfigPending: true},
		{HostName: "gone.example.com", CopyBehind: true},
		{HostName: "joining.example.com", ConfigPending: true},
	}})
	cluster := &etcdCluster{
		// Talos reaches a node by its Kubernetes node name, the first label of its host name.
		fakeTalosCluster: fakeTalosCluster{nodes: map[string]talos.Node{
			"ilm1": &volumeNode{size: 100 << 30, free: 60 << 30, secureBoot: true, pcrKey: "AA:BB", stateKey: talos.EncryptionTPM},
			"ilm2": &volumeNode{size: 100 << 30, free: 10 << 30, stateKey: talos.EncryptionNodeKey},
		}, fallback: &volumeNode{err: errors.New("down")}},
		members: []talos.EtcdMember{{HostName: "ilm1", Healthy: true}, {HostName: "ilm2", Healthy: true}},
	}
	if err := newObserver(cluster, "ilm2").Observe(context.Background()); err != nil {
		t.Fatal(err)
	}

	got := getAppliance(t).Status.Cluster
	want := &v1alpha1.ClusterStatus{
		AddressHolder: "ilm1.example.com", Leader: "ilm2.example.com", DatabasePrimary: "ilm2.example.com",
		Nodes: []v1alpha1.NodeStatus{
			{
				HostName: "ilm1.example.com", Role: v1alpha1.NodeRoleVoting, Address: "192.0.2.11", Ready: true, EtcdHealthy: true,
				Talos: "v1.14.5", Kubernetes: "v1.37.1", CPUs: 4, MemoryBytes: 16 << 30, DataVolume: volumeStatus(100<<30, 60<<30),
				SecureBoot: "enabled", Encryption: "tpm", PCRKeyFingerprint: "AA:BB",
				Tags: []string{"hsm"},
			},
			{
				HostName: "ilm2.example.com", Role: v1alpha1.NodeRoleVoting, Address: "192.0.2.12", Ready: true, EtcdHealthy: true,
				Talos: "v1.14.5", Kubernetes: "v1.37.1", CPUs: 4, MemoryBytes: 16 << 30, DataVolume: volumeStatus(100<<30, 10<<30),
				CopyBehind: true, ConfigPending: true, SecureBoot: "disabled", Encryption: "node-key",
			},
			{
				HostName: "ilm3.example.com", Role: v1alpha1.NodeRoleWorker, Address: "192.0.2.13",
				Talos: "v1.14.5", Kubernetes: "v1.37.1", CPUs: 4, MemoryBytes: 16 << 30, SecureBoot: "unknown",
			},
			{HostName: "joining.example.com", ConfigPending: true},
		},
	}
	if !equality.Semantic.DeepEqual(got, want) {
		t.Errorf("cluster status\n %+v\nwant\n %+v", got, want)
	}
	c := condition(t, getAppliance(t), v1alpha1.ConditionClusterHealthy)
	if c.Status != metav1.ConditionFalse || c.Reason != v1alpha1.ReasonNodeDown || !strings.Contains(c.Message, "ilm3.example.com") {
		t.Errorf("ClusterHealthy %+v, want nodeDown naming ilm3.example.com", c)
	}
}

// TestClusterStatusReportsAnUnencryptedNode shows a node whose STATE volume has no encryption as unencrypted.
func TestClusterStatusReportsAnUnencryptedNode(t *testing.T) {
	spec := threeNodeSpec()
	spec.Cluster.Nodes = spec.Cluster.Nodes[:1]
	createAppliance(t, spec)
	createReadyNode(t, "ilm1", "192.0.2.11", true)
	cluster := &etcdCluster{fakeTalosCluster: fakeTalosCluster{fallback: &volumeNode{size: 1 << 30, free: 1 << 29}}}
	if err := newObserver(cluster, "ilm1").Observe(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := getAppliance(t).Status.Cluster.Nodes[0].Encryption; got != "none" {
		t.Errorf("encryption %q, want none", got)
	}
}

// TestClusterStatusDoesNotLogAConfigurationReadError: an error reading a node's configuration can quote its values,
// so only its category is logged, with the node.
func TestClusterStatusDoesNotLogAConfigurationReadError(t *testing.T) {
	spec := threeNodeSpec()
	spec.Cluster.Nodes = spec.Cluster.Nodes[:1]
	createAppliance(t, spec)
	createReadyNode(t, "ilm1", "192.0.2.11", true)
	const quoted = "secret-volume-value"
	node := &volumeNode{size: 1 << 30, free: 1 << 29, docsErr: errors.New(`yaml: unmarshal: unknown value "` + quoted + `"`)}
	cluster := &etcdCluster{fakeTalosCluster: fakeTalosCluster{fallback: node}}
	var logs strings.Builder
	ctx := log.IntoContext(context.Background(), funcr.New(func(prefix, args string) {
		logs.WriteString(prefix + args + "\n")
	}, funcr.Options{Verbosity: 10}))
	if err := newObserver(cluster, "ilm1").Observe(ctx); err != nil {
		t.Fatal(err)
	}
	if got := logs.String(); strings.Contains(got, quoted) || !strings.Contains(got, "ilm1.example.com") {
		t.Errorf("the log quotes the read error or does not name the node: %s", got)
	}
}

// TestClusterStatusKeepsEtcdHealthWhileUnread keeps the last known health of the etcd members while they cannot be
// listed, and a node's last known versions while it has no Kubernetes node.
func TestClusterStatusKeepsEtcdHealthWhileUnread(t *testing.T) {
	spec := threeNodeSpec()
	spec.Cluster.Nodes = spec.Cluster.Nodes[:1]
	createAppliance(t, spec)
	setClusterStatus(t, &v1alpha1.ClusterStatus{Nodes: []v1alpha1.NodeStatus{
		{HostName: "ilm1.example.com", Ready: true, EtcdHealthy: true, Talos: "v1.14.4", CPUs: 2},
	}})
	cluster := &etcdCluster{membersErr: errors.New("no etcd"), fakeTalosCluster: fakeTalosCluster{fallback: &volumeNode{err: errors.New("down")}}}
	o := newObserver(cluster, "")
	// The leader is read from the election Lease.
	o.Leader = nil
	if err := o.Observe(context.Background()); err != nil {
		t.Fatal(err)
	}
	n := getAppliance(t).Status.Cluster.Nodes[0]
	if !n.EtcdHealthy || n.Ready || n.Talos != "v1.14.4" || n.CPUs != 2 || n.DataVolume != nil {
		t.Errorf("node %+v, want the etcd health and the versions kept and the node not ready", n)
	}
}

// TestTwoVotingNodesCondition reports a healthy cluster of two voting nodes as not healthy with twoVotingNodes, one
// or three as healthy, and the copies or configuration of a node behind with their reasons.
func TestTwoVotingNodesCondition(t *testing.T) {
	createAppliance(t, threeNodeSpec())
	for _, n := range []string{"ilm1", "ilm2", "ilm3"} {
		createReadyNode(t, n, "192.0.2.1"+n[3:], true)
	}
	healthy := []talos.EtcdMember{{HostName: "ilm1", Healthy: true}, {HostName: "ilm2", Healthy: true}, {HostName: "ilm3", Healthy: true}}
	cluster := &etcdCluster{members: healthy, fakeTalosCluster: fakeTalosCluster{fallback: &volumeNode{size: 1 << 30, free: 1 << 29}}}
	observe := func() *metav1.Condition {
		t.Helper()
		if err := newObserver(cluster, "ilm1").Observe(context.Background()); err != nil {
			t.Fatal(err)
		}
		return condition(t, getAppliance(t), v1alpha1.ConditionClusterHealthy)
	}

	if c := observe(); c.Status != metav1.ConditionFalse || c.Reason != v1alpha1.ReasonTwoVotingNodes {
		t.Errorf("two voting nodes and a worker: %+v, want twoVotingNodes", c)
	}
	editSpec(t, func(s *v1alpha1.ApplianceSpec) { s.Cluster.Nodes[2].Role = v1alpha1.NodeRoleVoting })
	if c := observe(); c.Status != metav1.ConditionTrue {
		t.Errorf("three voting nodes: %+v, want healthy", c)
	}
	editSpec(t, func(s *v1alpha1.ApplianceSpec) { s.Cluster.Nodes = s.Cluster.Nodes[:1] })
	if c := observe(); c.Status != metav1.ConditionTrue {
		t.Errorf("one node: %+v, want healthy", c)
	}

	editSpec(t, func(s *v1alpha1.ApplianceSpec) { s.Cluster.Nodes = threeNodeSpec().Cluster.Nodes })
	cluster.members = healthy[:1]
	if c := observe(); c.Reason != v1alpha1.ReasonEtcdUnhealthy || !strings.Contains(c.Message, "ilm2.example.com") {
		t.Errorf("an etcd member missing: %+v, want etcdUnhealthy naming ilm2.example.com", c)
	}
	cluster.members = healthy
	for _, tc := range []struct {
		node   v1alpha1.NodeStatus
		reason string
	}{
		{v1alpha1.NodeStatus{HostName: "ilm3.example.com", CopyBehind: true}, v1alpha1.ReasonCopyBehind},
		{v1alpha1.NodeStatus{HostName: "ilm3.example.com", ConfigPending: true}, v1alpha1.ReasonConfigPending},
	} {
		setClusterStatus(t, &v1alpha1.ClusterStatus{Nodes: []v1alpha1.NodeStatus{tc.node}})
		if c := observe(); c.Reason != tc.reason || !strings.Contains(c.Message, "ilm3.example.com") || !strings.Contains(c.Message, "two voting nodes") {
			t.Errorf("%+v: %+v, want %s naming the node and the two voting nodes", tc.node, c, tc.reason)
		}
	}
}

// TestClusterObserverWithoutAppliance observes nothing before the Appliance exists.
func TestClusterObserverWithoutAppliance(t *testing.T) {
	if err := newObserver(&etcdCluster{}, "").Observe(context.Background()); err != nil {
		t.Errorf("observe without an Appliance: %v", err)
	}
}

// TestClusterObserverRunsUntilCancelled observes once at the start and stops with its context.
func TestClusterObserverRunsUntilCancelled(t *testing.T) {
	createAppliance(t, v1alpha1.ApplianceSpec{})
	o := newObserver(&etcdCluster{fakeTalosCluster: fakeTalosCluster{fallback: &volumeNode{err: errors.New("down")}}}, "")
	o.Nodes = func(context.Context) (talos.Cluster, error) { return nil, ErrNoTalosAccess }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- o.Run(ctx) }()
	waitFor(t, "the first observation", func() bool {
		st := getAppliance(t).Status.Cluster
		return st != nil && len(st.Nodes) == 1
	})
	cancel()
	if err := <-done; err != nil {
		t.Errorf("run: %v", err)
	}
}

// TestClusterStatusRecordsTheSigningKeyOfTheRelease records the signing key of the manager's release, and whether it is signed, for a node of the
// spec that has none recorded, as one the appliance installed or joined, keeps a recorded one, and records none
// while the release names none or the node may not run the release yet.
func TestClusterStatusRecordsTheSigningKeyOfTheRelease(t *testing.T) {
	const releaseKey, installedKey, version = "AA:BB", "CC:DD", "1.1.0"
	toVersion := func(step string, nodes ...v1alpha1.NodeUpdate) *v1alpha1.UpdateStatus {
		return &v1alpha1.UpdateStatus{Kind: v1alpha1.UpdateKindSystem, From: "1.0.0", To: version, Step: step, Nodes: nodes}
	}
	for name, tc := range map[string]struct {
		release, recorded, want string
		update                  *v1alpha1.UpdateStatus
		wasSigned               bool
	}{
		"unrecorded":               {releaseKey, "", releaseKey, nil, false},
		"recorded":                 {releaseKey, installedKey, installedKey, nil, false},
		"release names no key":     {"", "", "", nil, false},
		"recorded, no key used":    {"", installedKey, installedKey, nil, false},
		"release no longer signed": {"", installedKey, installedKey, nil, true},
		"updating to the release": {releaseKey, "", "", toVersion(v1alpha1.UpdateStepTalos,
			v1alpha1.NodeUpdate{Name: "ilm1.example.com", Step: "install"}), false},
		"updated to the release": {releaseKey, "", releaseKey, toVersion(v1alpha1.UpdateStepTalos,
			v1alpha1.NodeUpdate{Name: "ilm1.example.com", Done: true}), false},
		"update to the release done":    {releaseKey, "", releaseKey, toVersion(v1alpha1.UpdateStepDone), false},
		"update to another release":     {releaseKey, "", releaseKey, &v1alpha1.UpdateStatus{Kind: v1alpha1.UpdateKindSystem, To: "1.2.0", Step: v1alpha1.UpdateStepTalos}, false},
		"updating, progress unrecorded": {releaseKey, "", "", toVersion(v1alpha1.UpdateStepTalos), false},
	} {
		t.Run(name, func(t *testing.T) {
			spec := threeNodeSpec()
			spec.Cluster.Nodes = spec.Cluster.Nodes[:1]
			createAppliance(t, spec)
			createReadyNode(t, "ilm1", "192.0.2.11", true)
			a := getAppliance(t)
			if tc.update != nil {
				tc.update.StartedAt = metav1.Now()
			}
			a.Status.Update = tc.update
			a.Status.Cluster = &v1alpha1.ClusterStatus{SignedRelease: tc.wasSigned, Nodes: []v1alpha1.NodeStatus{
				{HostName: "ilm1.example.com", SigningKeyFingerprint: tc.recorded},
			}}
			if err := testClient.Status().Update(context.Background(), a); err != nil {
				t.Fatal(err)
			}
			o := newObserver(&etcdCluster{fakeTalosCluster: fakeTalosCluster{fallback: &volumeNode{size: 1 << 30, free: 1 << 29}}}, "ilm1")
			o.SigningKey, o.Version = tc.release, version
			if err := o.Observe(context.Background()); err != nil {
				t.Fatal(err)
			}
			st := getAppliance(t).Status.Cluster
			if got := st.Nodes[0].SigningKeyFingerprint; got != tc.want {
				t.Errorf("signing key %q, want %q", got, tc.want)
			}
			if want := tc.release != ""; st.SignedRelease != want {
				t.Errorf("signed release %v, want %v", st.SignedRelease, want)
			}
		})
	}
}
