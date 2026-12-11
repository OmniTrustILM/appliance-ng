package cluster

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/kube"
	"github.com/OmniTrustILM/appliance-ng/internal/peer"
	"github.com/OmniTrustILM/appliance-ng/internal/platform"
	"github.com/OmniTrustILM/appliance-ng/internal/talos"
)

// ciliumCRD is a CustomResourceDefinition of a cluster-scoped Cilium kind that takes any spec.
func ciliumCRD(kind, plural, version string) *apiextensionsv1.CustomResourceDefinition {
	preserve := true
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: plural + ".cilium.io"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "cilium.io", Scope: apiextensionsv1.ClusterScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Kind: kind, Plural: plural},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: version, Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
					Type: "object", XPreserveUnknownFields: &preserve,
				}},
			}},
		},
	}
}

// namespacedCRD is a CustomResourceDefinition of a namespaced kind with a status subresource that takes any spec.
func namespacedCRD(group, kind, plural string) *apiextensionsv1.CustomResourceDefinition {
	return versionedCRD(group, "v1", kind, plural)
}

// versionedCRD is namespacedCRD at version.
func versionedCRD(group, version, kind, plural string) *apiextensionsv1.CustomResourceDefinition {
	crd := ciliumCRD(kind, plural, version)
	crd.Name, crd.Spec.Group, crd.Spec.Scope = plural+"."+group, group, apiextensionsv1.NamespaceScoped
	crd.Spec.Versions[0].Subresources = &apiextensionsv1.CustomResourceSubresources{Status: &apiextensionsv1.CustomResourceSubresourceStatus{}}
	return crd
}

// managerRBAC creates the RBAC objects of the manager's manifest with c.
func managerRBAC(t *testing.T, c client.Client) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "addons", "manager.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	decoder := k8syaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	for {
		obj := &unstructured.Unstructured{}
		if err := decoder.Decode(&obj.Object); err != nil {
			if errors.Is(err, io.EOF) {
				return
			}
			t.Fatal(err)
		}
		if obj.GroupVersionKind().Group != rbacv1.GroupName || !slices.Contains([]string{"", kube.SystemNamespace, apiServerNamespace, platform.Namespace}, obj.GetNamespace()) {
			continue
		}
		if err := c.Create(context.Background(), obj); err != nil {
			t.Fatal(err)
		}
	}
}

// managerEnv starts an API server with the manager's RBAC and the Appliance a, and returns a client of the manager's
// ServiceAccount.
func managerEnv(t *testing.T, a *v1alpha1.Appliance, objs ...client.Object) client.Client {
	t.Helper()
	c, _ := managerEnvs(t, a, objs...)
	return c
}

// managerEnvs is managerEnv that also returns a client of the cluster's administrator.
func managerEnvs(t *testing.T, a *v1alpha1.Appliance, objs ...client.Object) (client.WithWatch, client.Client) {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Fatal("KUBEBUILDER_ASSETS is not set; run the tests with make test")
	}
	env := &envtest.Environment{
		CRDDirectoryPaths: []string{filepath.Join("..", "..", "config", "crd")}, ErrorIfCRDPathMissing: true,
		CRDs: []*apiextensionsv1.CustomResourceDefinition{
			ciliumCRD("CiliumLoadBalancerIPPool", "ciliumloadbalancerippools", "v2"),
			ciliumCRD("CiliumL2AnnouncementPolicy", "ciliuml2announcementpolicies", "v2alpha1"),
			namespacedCRD("postgresql.cnpg.io", "Cluster", "clusters"),
			namespacedCRD("cert-manager.io", "Certificate", "certificates"),
			versionedCRD("rabbitmq.com", "v1beta1", "RabbitmqCluster", "rabbitmqclusters"),
			versionedCRD("otilm.com", "v1alpha1", "Platform", "platforms"),
		},
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	// The tests poll every few milliseconds, and simulated operators read through the administrator's client as
	// often: client-go's rate limit would refuse reads near a wait's deadline.
	cfg.QPS = -1
	admin, err := client.New(cfg, client.Options{Scheme: newScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, ns := range []string{"traefik", kube.SystemNamespace, platform.Namespace, topologyNamespace} {
		if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
			t.Fatal(err)
		}
	}
	status := a.Status
	for _, obj := range append([]client.Object{a, kubeNode(), announcement("ilm", time.Now())}, objs...) {
		if err := admin.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	a.Status = status
	if err := admin.Status().Update(ctx, a); err != nil {
		t.Fatal(err)
	}
	managerRBAC(t, admin)
	as := rest.CopyConfig(cfg)
	as.Impersonate = rest.ImpersonationConfig{UserName: "system:serviceaccount:" + kube.SystemNamespace + ":appliance-manager"}
	c, err := client.NewWithWatch(as, client.Options{Scheme: newScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	return c, admin
}

func TestAddressRunsWithTheManagerRBAC(t *testing.T) {
	ctx := context.Background()
	a := newAppliance(v1alpha1.SetupComplete)
	a.Spec.Cluster.Address.Virtual, a.Spec.Cluster.Address.Console = virtual, console
	c := managerEnv(t, a)
	node := newFakeNode(t, nodeIP)
	j := NewAddresses(AddressDeps{
		Client: c, Admission: &fakeAdmission{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Nodes: func(context.Context) (talos.Cluster, error) {
			return &fakeCluster{nodes: map[string]*fakeNode{"ilm": node}}, nil
		},
	})

	if err := j.announce(ctx, a, a.Spec.Cluster.Address); err != nil {
		t.Errorf("announce the address as the manager: %v", err)
	}
	// Another console address replaces the console's Service.
	if err := j.announce(ctx, a, v1alpha1.ClusterAddress{Virtual: virtual, Console: "10.0.1.102"}); err != nil {
		t.Errorf("announce the address again as the manager: %v", err)
	}
	if err := j.observeHolder(ctx); err != nil {
		t.Errorf("read the announcement lease as the manager: %v", err)
	}
	if _, err := j.apiServerPod(ctx, "ilm"); err != nil {
		t.Errorf("read the API server pod as the manager: %v", err)
	}
	if err := j.removeAnnouncement(ctx); err != nil {
		t.Errorf("remove the announcement as the manager: %v", err)
	}
	if err := j.record(ctx, &v1alpha1.AddressChange{Address: a.Spec.Cluster.Address, Step: v1alpha1.AddressStepDone, StartedAt: metav1.Now()}); err != nil {
		t.Errorf("record the change as the manager: %v", err)
	}
}

func TestJoinRunsWithTheManagerRBAC(t *testing.T) {
	ctx := context.Background()
	c := managerEnv(t, joinedAppliance(), readyKubeNode("ilm2", "10.0.1.12", true))
	j := NewJoins(JoinDeps{Client: c, Admission: &fakeAdmission{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	n := &v1alpha1.JoiningNode{HostName: "ilm2.example.com", Address: "10.0.1.12/24", Role: v1alpha1.NodeRoleVoting}

	kn, err := j.kubeNode(ctx, n)
	if err != nil || kn == nil {
		t.Fatalf("find the joining node as the manager: %v, %v", kn, err)
	}
	if j.apiServerReady(ctx, kn) || j.podsReady(ctx, kn.Name, votingPods) || j.podsReady(ctx, kn.Name, workerPods) {
		t.Error("pods that do not exist are ready")
	}
	if err := j.record(ctx, &v1alpha1.NodeJoin{Nodes: []v1alpha1.JoiningNode{*n}, StartedAt: metav1.Now()}); err != nil {
		t.Errorf("record the join as the manager: %v", err)
	}
	if err := j.addEntry(ctx, n); err != nil {
		t.Errorf("record the node as the manager: %v", err)
	}
	if err := c.Delete(ctx, kn); err != nil {
		t.Errorf("delete the node of an undone join as the manager: %v", err)
	}
}

func TestActionsRunWithTheManagerRBAC(t *testing.T) {
	ctx := context.Background()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: platform.Namespace, Name: "core"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "core", Image: "core"}}},
	}
	c := managerEnv(t, actionAppliance(), bootedNode("ilm3", "10.0.1.13", true), dbCluster("ilm-db-2"), peerCertObject("ilm3"),
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: kube.SystemNamespace, Name: peer.SecretName("ilm3")}}, pod)
	j := NewActions(ActionDeps{
		Client: c, Admission: &fakeAdmission{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), DrainTimeout: time.Millisecond,
		Announce: func(context.Context) error { return nil },
	})
	act := &v1alpha1.NodeAction{
		Action: v1alpha1.NodeActionRemove, Node: "ilm3.example.com", Address: "10.0.1.13/24", Role: v1alpha1.NodeRoleVoting,
		Step: v1alpha1.ActionStepNode, StartedAt: metav1.Now(),
	}

	if _, err := j.evictable(ctx, "ilm3"); err != nil {
		t.Errorf("list the pods as the manager: %v", err)
	}
	if err := j.evictPod(ctx, pod); err != nil {
		t.Errorf("evict a pod as the manager: %v", err)
	}
	if err := j.cordon(ctx, act); err != nil {
		t.Errorf("cordon the node as the manager: %v", err)
	}
	// The API server drops the status of a new object; the database cluster reports its instances ready first.
	db := dbCluster("ilm-db-2")
	ready := client.RawPatch(types.MergePatchType, []byte(`{"status":{"currentPrimary":"ilm-db-2","readyInstances":3}}`))
	if err := c.Status().Patch(ctx, db, ready); err != nil {
		t.Fatalf("patch the database cluster's status as the manager: %v", err)
	}
	if err := j.promote(ctx, act, "ilm-db-3"); Reason(err) != ReasonSwitchoverFailed || apierrors.IsForbidden(err) {
		t.Errorf("switch the database primary over as the manager: %v", err)
	}
	if err := j.record(ctx, act); err != nil {
		t.Errorf("record the action as the manager: %v", err)
	}
	if err := j.node(ctx, act); err != nil {
		t.Errorf("delete the node and its peer certificate as the manager: %v", err)
	}
	if err := j.entry(ctx, act); err != nil {
		t.Errorf("remove the node from the spec as the manager: %v", err)
	}
}
