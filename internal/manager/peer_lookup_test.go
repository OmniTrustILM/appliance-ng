package manager

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/peer"
)

// requestLog records the paths a manager reads from the API server, and those it watches.
type requestLog struct {
	mu      sync.Mutex
	reads   []string
	watches []string
}

func (l *requestLog) wrap(cfg *rest.Config) *rest.Config {
	cfg = rest.CopyConfig(cfg)
	cfg.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return roundTripper(func(r *http.Request) (*http.Response, error) {
			l.mu.Lock()
			switch {
			case r.Method != http.MethodGet:
			case r.URL.Query().Get("watch") == "true":
				l.watches = append(l.watches, r.URL.Path)
			default:
				l.reads = append(l.reads, r.URL.Path)
			}
			l.mu.Unlock()
			return next.RoundTrip(r)
		})
	})
	return cfg
}

// take returns the paths read and watched since the last take.
func (l *requestLog) take() (reads, watches []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	reads, watches = l.reads, l.watches
	l.reads, l.watches = nil, nil
	return reads, watches
}

// TestPeerLookupsUseCache finds the leader's address and the voting nodes' addresses from the manager's cache: once
// it is warm, no lookup reads the API server, a new holder of the Lease is seen, and the Lease is watched in the
// system namespace only, where the manager may read it.
func TestPeerLookupsUseCache(t *testing.T) {
	ctx := context.Background()
	createAppliance(t, v1alpha1.ApplianceSpec{Cluster: v1alpha1.ClusterSpec{Nodes: []v1alpha1.ClusterNode{
		{HostName: "lookup-a.example.com", Address: "10.0.9.11/24", Role: v1alpha1.NodeRoleVoting},
		{HostName: "lookup-b.example.com", Address: "10.0.9.12/24", Role: v1alpha1.NodeRoleVoting},
	}}})
	for name, ip := range map[string]string{"lookup-a": "10.0.9.11", "lookup-b": "10.0.9.12"} {
		n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
		if err := testClient.Create(ctx, n); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = testClient.Delete(ctx, n) })
		n.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: ip}}
		if err := testClient.Status().Update(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	setHolder(t, "lookup-a_1")

	log := &requestLog{}
	mgr, err := ctrl.NewManager(log.wrap(testConfig), ctrl.Options{
		Scheme:                 testClient.Scheme(),
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Cache:                  CacheOptions(),
	})
	if err != nil {
		t.Fatal(err)
	}
	mctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- mgr.Start(mctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	leader := peer.LeaderAddress(mgr.GetCache(), "lookup-b")
	voters := peer.VotingAddresses(mgr.GetCache())
	waitFor(t, "the cache to find the leader", func() bool {
		addr, err := leader(ctx)
		return err == nil && addr == "10.0.9.11"
	})
	reads, watches := log.take()
	warm := append(reads, watches...)
	if !slices.ContainsFunc(warm, func(p string) bool { return strings.Contains(p, "/namespaces/"+SystemNamespace+"/leases") }) ||
		slices.Contains(warm, "/apis/coordination.k8s.io/v1/leases") {
		t.Errorf("warming the cache read %v, want the Leases of the system namespace only", warm)
	}

	for range 20 {
		if addr, err := leader(ctx); err != nil || addr != "10.0.9.11" {
			t.Fatalf("leader %q, %v", addr, err)
		}
		if addrs, err := voters(ctx); err != nil || len(addrs) != 2 {
			t.Fatalf("voters %v, %v", addrs, err)
		}
	}
	if reads, _ := log.take(); len(reads) != 0 {
		t.Errorf("lookups read the API server: %v", reads)
	}

	setHolder(t, "lookup-b_2")
	fromA := peer.LeaderAddress(mgr.GetCache(), "lookup-a")
	waitFor(t, "the cache to see the new leader", func() bool {
		addr, err := fromA(ctx)
		return err == nil && addr == "10.0.9.12"
	})
}

// setHolder makes holder the holder of the leader election Lease, which is removed when the test ends.
func setHolder(t *testing.T, holder string) {
	t.Helper()
	ctx := context.Background()
	lease := &coordinationv1.Lease{}
	err := testClient.Get(ctx, client.ObjectKey{Namespace: SystemNamespace, Name: peer.LeaseName}, lease)
	if apierrors.IsNotFound(err) {
		lease = &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: SystemNamespace, Name: peer.LeaseName}}
		lease.Spec.HolderIdentity = ptr.To(holder)
		err = testClient.Create(ctx, lease)
		t.Cleanup(func() { _ = testClient.Delete(ctx, lease) })
	} else if err == nil {
		lease.Spec.HolderIdentity = ptr.To(holder)
		err = testClient.Update(ctx, lease)
	}
	if err != nil {
		t.Fatal(err)
	}
}
