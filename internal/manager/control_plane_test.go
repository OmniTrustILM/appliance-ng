package manager

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/OmniTrustILM/appliance-ng/internal/talos"
)

// TestControlPlaneRestartRefusals: no change while an etcd member is unhealthy or a control plane pod is missing; a
// failed change is returned; a controller manager that does not restart in time fails the wait.
func TestControlPlaneRestartRefusals(t *testing.T) {
	controlPlanePods(t, "cp1", "old", true)
	healthy := []talos.EtcdMember{{ID: 1, HostName: "cp1", Healthy: true}}
	planes := func(members []talos.EtcdMember, nodes ...controlPlane) controlPlanes {
		return controlPlanes{pods: testClient, cluster: &fakeTalosCluster{members: members}, nodes: nodes}
	}
	cp1 := controlPlane{host: "cp1.example.com", node: "cp1"}
	changed := 0
	change := func() error { changed++; return nil }
	ctx := context.Background()

	if err := planes([]talos.EtcdMember{{ID: 1, HostName: "cp1", Learner: true, Healthy: true}}, cp1).restart(ctx, "cp1", change); err == nil {
		t.Error("restarted while the etcd member is a learner")
	}
	if err := planes(healthy, cp1, controlPlane{host: "cp2.example.com", node: "cp2"}).restart(ctx, "cp1", change); err == nil {
		t.Error("restarted while the etcd member of cp2 is missing")
	}
	if err := planes(append(healthy, talos.EtcdMember{ID: 2, HostName: "cp2", Healthy: true}), cp1, controlPlane{host: "cp2.example.com", node: "cp2"}).restart(ctx, "cp1", change); err == nil {
		t.Error("restarted while the pods of cp2 are missing")
	}
	if changed != 0 {
		t.Fatalf("changed %d times while a control plane was not ready", changed)
	}
	failed := errors.New("apply refused")
	if err := planes(healthy, cp1).restart(ctx, "cp1", func() error { return failed }); !errors.Is(err, failed) {
		t.Errorf("restart = %v, want the change's error", err)
	}
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := planes(healthy, cp1).restart(short, "cp1", change); err == nil || changed != 1 {
		t.Errorf("restart = %v after %d changes, want the wait for a restart that never comes to fail", err, changed)
	}
}
