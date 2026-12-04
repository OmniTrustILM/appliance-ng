package manager

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/OmniTrustILM/appliance-ng/internal/cluster"
	"github.com/OmniTrustILM/appliance-ng/internal/talos"
)

// configHashAnnotation on a mirror pod is the hash of its static pod's manifest, which a change of it replaces.
const configHashAnnotation = "kubernetes.io/config.hash"

// controlPlanePoll is how often a restarted controller manager is looked at until its control plane is ready again.
const controlPlanePoll = 2 * time.Second

// controlPlaneNamespace holds the mirror pods of the control plane's static pods.
const controlPlaneNamespace = "kube-system"

// controlPlane is a voting node by its host name and the name of its Kubernetes node.
type controlPlane struct{ host, node string }

// controlPlanes restart the controller manager of one voting node at a time, so that the cluster always has the others.
type controlPlanes struct {
	// pods reads the mirror pods, which the cache does not hold.
	pods    client.Reader
	cluster talos.Cluster
	nodes   []controlPlane
}

// restart runs change, which restarts the controller manager of the Kubernetes node node, once the control plane of
// every voting node is ready, then waits until node's controller manager runs again and every control plane is ready.
// ctx bounds the wait.
func (c controlPlanes) restart(ctx context.Context, node string, change func() error) error {
	if err := c.ready(ctx); err != nil {
		log.FromContext(ctx).Info("the controller manager waits for the control plane of every voting node", "reason", err.Error())
		return err
	}
	before, err := c.managerHash(ctx, node)
	if err != nil {
		return err
	}
	if err := change(); err != nil {
		return err
	}
	var last error
	err = wait.PollUntilContextCancel(ctx, controlPlanePoll, true, func(ctx context.Context) (bool, error) {
		hash, err := c.managerHash(ctx, node)
		switch {
		case err != nil:
			last = err
		case hash == before:
			last = fmt.Errorf("the controller manager of node %s has not restarted", node)
		default:
			last = c.ready(ctx)
		}
		return last == nil, nil
	})
	if err != nil {
		return fmt.Errorf("wait for the control plane after the controller manager of node %s restarted: %w", node, errors.Join(err, last))
	}
	log.FromContext(ctx).Info("controller manager restarted with the node-loss detection timings")
	return nil
}

// ready reports why the control plane of a voting node is not ready: its API server or controller manager pod is not
// ready, or its etcd member is not a healthy voter; nil when every one is.
func (c controlPlanes) ready(ctx context.Context) error {
	members, err := c.cluster.EtcdMembers(ctx)
	if err != nil {
		return fmt.Errorf("list the etcd members: %w", err)
	}
	for _, n := range c.nodes {
		if m := cluster.MemberOf(members, n.host); m == nil || !m.Healthy || m.Learner {
			return fmt.Errorf("the etcd member of node %s is not healthy", n.host)
		}
		for _, app := range []string{"kube-apiserver", "kube-controller-manager"} {
			pod, err := c.pod(ctx, app, n.node)
			if err != nil {
				return err
			}
			if pod == nil || !podIsReady(pod) {
				return fmt.Errorf("%s of node %s is not ready", app, n.host)
			}
		}
	}
	return nil
}

// managerHash returns the config hash of the controller manager mirror pod of the Kubernetes node node; "" while it
// has none.
func (c controlPlanes) managerHash(ctx context.Context, node string) (string, error) {
	pod, err := c.pod(ctx, "kube-controller-manager", node)
	if err != nil || pod == nil {
		return "", err
	}
	return pod.Annotations[configHashAnnotation], nil
}

// pod returns the mirror pod of app on the Kubernetes node node, nil while there is none.
func (c controlPlanes) pod(ctx context.Context, app, node string) (*corev1.Pod, error) {
	pod := &corev1.Pod{}
	err := c.pods.Get(ctx, client.ObjectKey{Namespace: controlPlaneNamespace, Name: app + "-" + node}, pod)
	switch {
	case apierrors.IsNotFound(err):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("read the %s pod of node %s: %w", app, node, err)
	}
	return pod, nil
}
