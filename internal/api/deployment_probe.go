package api

import (
	"context"
	"fmt"
	"net"
	"runtime/debug"
	"strconv"
	"sync"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/diagnostics"
)

// externalKinds are the dependency kinds of the nodes of the map that can be external services.
var externalKinds = map[string]string{
	diagnostics.NodePostgreSQL: v1alpha1.DependencyDatabase,
	diagnostics.NodeRabbitMQ:   v1alpha1.DependencyMessaging,
	diagnostics.NodeKeycloak:   v1alpha1.DependencyIdentity,
}

// probeResult is a check of an external service: whether it passed, the fixed reason when it failed, where the
// service was reached, and when the check was made.
type probeResult struct {
	ok     bool
	reason string
	host   string
	time   time.Time
}

// probeEntry keeps the last check of one external service and the check of it that runs.
type probeEntry struct {
	mu      sync.Mutex
	last    probeResult
	running *probeRun
}

// probeRun is a check that runs; done is closed once result is set.
type probeRun struct {
	done   chan struct{}
	result probeResult
}

// probeCache keeps the last check of each external service, so that the polls of the map do not dial the services.
type probeCache struct {
	mu      sync.Mutex
	entries map[string]*probeEntry
	// checks are the checks that run in the background.
	checks sync.WaitGroup
}

func (c *probeCache) entry(id string) *probeEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[string]*probeEntry{}
	}
	e, ok := c.entries[id]
	if !ok {
		e = &probeEntry{}
		c.entries[id] = e
	}
	return e
}

// cachedProbe is the probe of the map, which never waits for a check: the last check of a service, or waiting before
// the first. A check older than diagnostics.ProbeCacheFor, or none, starts a new one in the background.
func (s *Server) cachedProbe() diagnostics.ExternalProbe {
	return func(_ context.Context, id string) (string, string) {
		r := s.lastCheck(id)
		switch {
		case r.time.IsZero():
			return diagnostics.StateWaiting, ""
		case r.ok:
			return diagnostics.StateReady, ""
		}
		return diagnostics.StateFailed, r.reason
	}
}

// lastCheck returns the last check of the service of the node id, and starts a new one in the background when it is
// missing or older than diagnostics.ProbeCacheFor and none runs.
func (s *Server) lastCheck(id string) probeResult {
	e := s.probes.entry(id)
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.running == nil && !s.fresh(e.last) {
		s.startCheck(e, id)
	}
	return e.last
}

// fresh tells whether r was made within diagnostics.ProbeCacheFor.
func (s *Server) fresh(r probeResult) bool {
	return !r.time.IsZero() && s.deps.Now().Sub(r.time) < diagnostics.ProbeCacheFor
}

// probe returns a check of the external service of the node id that has not finished before the call: the check that
// runs, or a new one. It stops waiting when ctx ends; the check runs on and is kept for the map.
func (s *Server) probe(ctx context.Context, id string) (probeResult, error) {
	e := s.probes.entry(id)
	e.mu.Lock()
	run := e.running
	if run == nil {
		run = s.startCheck(e, id)
	}
	e.mu.Unlock()
	select {
	case <-run.done:
		return run.result, nil
	case <-ctx.Done():
		return probeResult{}, ctx.Err()
	}
}

// startCheck checks the service of the node id in the background and keeps the result in e. The caller holds e.mu.
func (s *Server) startCheck(e *probeEntry, id string) *probeRun {
	run := &probeRun{done: make(chan struct{})}
	e.running = run
	s.probes.checks.Go(func() {
		r := s.safeCheck(id)
		e.mu.Lock()
		defer e.mu.Unlock()
		run.result, e.last, e.running = r, r, nil
		close(run.done)
	})
	return run
}

// safeCheck is checkExternal, failed rather than stopping the manager when the check panics.
func (s *Server) safeCheck(id string) (r probeResult) {
	defer func() {
		if recover() != nil {
			s.deps.Log.Error("check of an external service stopped", "component", id, "stack", string(debug.Stack()))
			r = probeResult{reason: string(DependencyFailed), time: s.deps.Now()}
		}
	}()
	return s.checkExternal(context.Background(), id)
}

// checkExternal runs the dependency test of the external service of the node id with the saved settings and the
// stored credentials, both read past the cache between saves so that they are of the same save. A service that the
// saved settings no longer make external is not checked: the result has no time, as before a first check.
func (s *Server) checkExternal(ctx context.Context, id string) probeResult {
	ctx, cancel := context.WithTimeout(ctx, dependencyTestTimeout)
	defer cancel()
	kind := externalKinds[id]
	a, data, err := s.savedSettings(ctx, kind)
	r := probeResult{reason: string(DependencyFailed)}
	switch {
	case err != nil:
		s.deps.Log.Warn("settings of an external service not read", "component", id, "error", err)
	case !savedDependencyInput(kind, a).external():
		s.deps.Log.Debug("external service no longer external", "component", id)
		return probeResult{}
	default:
		r.host = probeHost(kind, a)
		if err := s.testDependency(ctx, a, savedDependencyInput(kind, a), data); err != nil {
			r.reason = string(dependencyReason(err))
		} else {
			r.ok, r.reason = true, ""
		}
	}
	r.time = s.deps.Now()
	s.deps.Log.Debug("external service checked", "component", id, "ok", r.ok, "reason", r.reason)
	return r
}

// savedSettings reads the Appliance and the stored credentials and CA of the dependency kind past the cache, between
// saves.
func (s *Server) savedSettings(ctx context.Context, kind string) (*v1alpha1.Appliance, map[string][]byte, error) {
	s.credentialsMu.Lock()
	defer s.credentialsMu.Unlock()
	a := &v1alpha1.Appliance{}
	if err := s.deps.Reader.Get(ctx, client.ObjectKey{Name: v1alpha1.ApplianceName}, a); err != nil {
		return nil, nil, fmt.Errorf("read the Appliance: %w", err)
	}
	data, err := s.savedSecrets(ctx, kind, a.Spec.Platform)
	return a, data, err
}

// savedSecrets reads the user name and password, and the CA, of the external dependency kind of p from the Secrets
// its saved settings name. The identity provider's check needs none.
func (s *Server) savedSecrets(ctx context.Context, kind string, p *v1alpha1.PlatformSpec) (map[string][]byte, error) {
	credentials, ca := savedSecretRefs(kind, p)
	if credentials == "" {
		return nil, nil
	}
	stored, err := s.systemSecret(ctx, credentials)
	if err != nil || stored == nil {
		return nil, err
	}
	data := map[string][]byte{
		v1alpha1.CredentialsUsernameKey: stored.Data[v1alpha1.CredentialsUsernameKey],
		v1alpha1.CredentialsPasswordKey: stored.Data[v1alpha1.CredentialsPasswordKey],
	}
	if ca == nil {
		return data, nil
	}
	bundle, err := s.systemSecret(ctx, ca.Name)
	if err != nil {
		return nil, err
	}
	if bundle == nil || len(bundle.Data[ca.Key]) == 0 {
		return nil, fmt.Errorf("the Secret %s has no CA under %s", ca.Name, ca.Key)
	}
	data[v1alpha1.CAKey] = bundle.Data[ca.Key]
	return data, nil
}

// savedSecretRefs names the credentials Secret and the CA of the external database or broker of p.
func savedSecretRefs(kind string, p *v1alpha1.PlatformSpec) (string, *v1alpha1.SecretKeyRef) {
	switch {
	case p == nil:
	case kind == v1alpha1.DependencyDatabase && p.Database != nil:
		return p.Database.CredentialsRef, p.Database.CA
	case kind == v1alpha1.DependencyMessaging && p.Messaging != nil:
		return p.Messaging.CredentialsRef, p.Messaging.CA
	}
	return "", nil
}

// savedDependencyInput is the saved external dependency kind of a as a test's input. It gives no credentials, so
// that the test uses the stored ones.
func savedDependencyInput(kind string, a *v1alpha1.Appliance) *dependenciesInput {
	in := &dependenciesInput{given: []string{kind}, credentials: map[string]dependencyCredentials{}}
	p := a.Spec.Platform
	if p == nil {
		return in
	}
	switch kind {
	case v1alpha1.DependencyDatabase:
		in.spec.Database = p.Database
	case v1alpha1.DependencyMessaging:
		in.spec.Messaging = p.Messaging
	default:
		in.spec.Identity = p.Identity
	}
	return in
}

// external tells whether in has the settings of an external service.
func (in *dependenciesInput) external() bool {
	return in.spec.Database != nil || in.spec.Messaging != nil || in.spec.Identity != nil
}

// probeHost is where the external dependency kind of a is reached: host and port, or the identity provider's
// issuer.
func probeHost(kind string, a *v1alpha1.Appliance) string {
	in := savedDependencyInput(kind, a)
	switch {
	case in.spec.Database != nil:
		return net.JoinHostPort(in.spec.Database.Host, strconv.Itoa(int(in.spec.Database.Port)))
	case in.spec.Messaging != nil:
		return net.JoinHostPort(in.spec.Messaging.Host, strconv.Itoa(int(in.spec.Messaging.Port)))
	case in.spec.Identity != nil:
		return in.spec.Identity.Issuer
	}
	return ""
}

// componentProbe is the details of a check of an external service.
func componentProbe(r probeResult) *ComponentProbe {
	out := &ComponentProbe{Host: r.host, Result: ComponentProbeResultReady, Time: r.time}
	if !r.ok {
		reason := ComponentProbeReason(r.reason)
		out.Result, out.Reason = ComponentProbeResultFailed, &reason
	}
	return out
}
