package manager

import (
	"context"
	"strings"
	"testing"
	"testing/fstest"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
)

// TestAddonPassCertifiesZotForVotingNodes applies zot's certificate with the address of every voting node that has a
// Kubernetes node, so that a re-apply keeps them.
func TestAddonPassCertifiesZotForVotingNodes(t *testing.T) {
	cleanCertificates(t)
	createAppliance(t, v1alpha1.ApplianceSpec{Cluster: v1alpha1.ClusterSpec{Nodes: []v1alpha1.ClusterNode{
		{HostName: "ilm.example.com", Address: "192.0.2.10/24", Role: v1alpha1.NodeRoleVoting},
		{HostName: "ilm2.example.com", Address: "192.0.2.11/24", Role: v1alpha1.NodeRoleVoting},
		{HostName: "worker.example.com", Address: "192.0.2.12/24", Role: v1alpha1.NodeRoleWorker},
	}}})
	ctx := context.Background()
	for _, name := range []string{"ilm", "ilm2", "worker"} {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
		if err := testClient.Create(ctx, node); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = testClient.Delete(ctx, node) })
	}
	cluster := &fakeCluster{}
	r, _ := newReconciler(testClient, cluster)
	r.Addons = fstest.MapFS{"a.yaml": {Data: []byte(`apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: zot-tls
  namespace: appliance-system
spec:
  ipAddresses: ["127.0.0.1"]
`)}}
	runReconcile(t, r)

	if len(cluster.applied) == 0 {
		t.Fatal("the add-on pass applied nothing")
	}
	want := "ipAddresses:\n  - 127.0.0.1\n  - 192.0.2.10\n  - 192.0.2.11\n"
	if got := cluster.applied[0]; !strings.Contains(got, want) {
		t.Errorf("applied %q, want the voting nodes' addresses %q", got, want)
	}
}

// TestAddonPassOffersTheDeviceOfEachSerial applies the generic device plugin with the device of each serial the USB
// profiles name.
func TestAddonPassOffersTheDeviceOfEachSerial(t *testing.T) {
	createAppliance(t, v1alpha1.ApplianceSpec{
		Cluster: v1alpha1.ClusterSpec{Nodes: []v1alpha1.ClusterNode{
			{HostName: "ilm.example.com", Address: "192.0.2.10/24", Role: v1alpha1.NodeRoleVoting},
		}},
		Hsm: []v1alpha1.HsmProfile{{Name: "yubi-1", Kind: v1alpha1.HsmKindUSB, Vendor: v1alpha1.HsmVendorYubiHSM,
			Node: "ilm.example.com", Serial: "0012345678"}},
	})
	cluster := &fakeCluster{}
	r, _ := newReconciler(testClient, cluster)
	r.Addons = fstest.MapFS{"a.yaml": {Data: []byte(`apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: generic-device-plugin
  namespace: kube-system
spec:
  template:
    spec:
      containers:
        - name: plugin
          args: [--device, "name: yubihsm"]
`)}}
	runReconcile(t, r)

	if len(cluster.applied) == 0 {
		t.Fatal("the add-on pass applied nothing")
	}
	if got := cluster.applied[0]; !strings.Contains(got, `"serial":"0012345678"`) || !strings.Contains(got, "- 'name: yubihsm'") {
		t.Errorf("applied %q, want the device of any YubiHSM and that of serial 0012345678", got)
	}
}
