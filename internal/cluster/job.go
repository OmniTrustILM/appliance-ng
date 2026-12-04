package cluster

import (
	"context"
	"fmt"
	"sync"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
)

// job runs one long operation of its kind at a time in the background, until the manager stops leading.
type job struct {
	mu      sync.Mutex
	running bool
	// stopped is closed once KeepResuming ends, at the end of this manager's leadership; an operation stops at its
	// recorded step then.
	stopped chan struct{}
}

func newJob() job {
	return job{stopped: make(chan struct{})}
}

func (j *job) begin() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.running {
		return false
	}
	j.running = true
	return true
}

func (j *job) end() {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.running = false
}

func (j *job) busy() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.running
}

// background runs run in ctx without its end, which a request's end must not cut off, until the manager stops
// leading.
func (j *job) background(ctx context.Context, run func(context.Context)) {
	jobCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	go func() {
		select {
		case <-j.stopped:
			cancel()
		case <-jobCtx.Done():
		}
	}()
	go func() {
		defer cancel()
		run(jobCtx)
	}()
}

// resume runs the operation pending finds unfinished in the status, taking the shared admission, unless this manager
// runs one. pending returns nil without one, else what starts it with the admission's release.
func (j *job) resume(ctx context.Context, admission Admission, pending func(context.Context) (func(release func()), error)) error {
	// Read first, so that the periodic check never refuses an operation that starts meanwhile.
	if start, err := pending(ctx); start == nil || j.busy() {
		return err
	}
	if !j.begin() {
		return nil
	}
	start, err := pending(ctx)
	if start == nil {
		j.end()
		return err
	}
	release, err := admission.Hold()
	if err != nil {
		j.end()
		return &Error{Reason: ReasonBusy, err: err}
	}
	start(release)
	return nil
}

// idle refuses a long operation on the cluster of a before setup is complete and while a restore, an update, an
// address change, an addition of nodes or a node action runs.
func idle(a *v1alpha1.Appliance) error {
	switch {
	case a.Status.Setup != v1alpha1.SetupComplete:
		return &Error{Reason: ReasonNotBootstrapped}
	case a.Status.Restore.Unsettled() || a.Status.Update.Unfinished():
		return &Error{Reason: ReasonBusy}
	}
	return RunningJob(a)
}

// RunningJob refuses with an *Error while the status of a shows an address change, an addition of nodes or a node
// action that runs, also one a restart cut off before it took the shared admission again.
func RunningJob(a *v1alpha1.Appliance) error {
	st := a.Status.Cluster
	switch {
	case st == nil:
		return nil
	case st.AddressChange.Running():
		return &Error{Reason: ReasonAddressChanging}
	case st.Join.Running():
		return &Error{Reason: ReasonJoining}
	case st.Action.Running():
		return &Error{Reason: ReasonActing}
	}
	return nil
}

// kubeNodes lists the Kubernetes nodes with c.
func kubeNodes(ctx context.Context, c client.Reader) ([]corev1.Node, error) {
	list := &corev1.NodeList{}
	if err := c.List(ctx, list); err != nil {
		return nil, fmt.Errorf("list the nodes: %w", err)
	}
	return list.Items, nil
}
