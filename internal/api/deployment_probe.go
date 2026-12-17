package api

import (
	"context"
	"fmt"
	"net"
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

// probeEntry keeps the last check of one external service.
type probeEntry struct {
	// run is held by the check that runs, so that one runs at a time.
	run sync.Mutex

	mu         sync.Mutex
	last       probeResult
	refreshing bool
}

// probeCache keeps the last check of each external service, so that the polls of the map do not dial the services.
type probeCache struct {
	mu      sync.Mutex
	entries map[string]*probeEntry
	// refreshes are the checks that run in the background.
	refreshes sync.WaitGroup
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
// missing or older than diagnostics.ProbeCacheFor and none runs yet.
func (s *Server) lastCheck(id string) probeResult {
	e := s.probes.entry(id)
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.refreshing && !s.fresh(e.last) {
		e.refreshing = true
		s.probes.refreshes.Go(func() { s.refresh(e, id) })
	}
	return e.last
}

// refresh checks the service of the node id in the background, unless a check younger than
// diagnostics.ProbeCacheFor finished while it waited for its turn.
func (s *Server) refresh(e *probeEntry, id string) {
	e.run.Lock()
	defer e.run.Unlock()
	e.mu.Lock()
	fresh := s.fresh(e.last)
	e.mu.Unlock()
	var r probeResult
	if !fresh {
		r = s.checkExternal(context.Background(), id)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !fresh {
		e.last = r
	}
	e.refreshing = false
}

// fresh tells whether r was made within diagnostics.ProbeCacheFor.
func (s *Server) fresh(r probeResult) bool {
	return !r.time.IsZero() && s.deps.Now().Sub(r.time) < diagnostics.ProbeCacheFor
}

// probe checks the external service of the node id now, after any check of it that runs, and keeps the result for
// the map.
func (s *Server) probe(ctx context.Context, id string) probeResult {
	e := s.probes.entry(id)
	e.run.Lock()
	defer e.run.Unlock()
	r := s.checkExternal(ctx, id)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.last = r
	return r
}

// checkExternal runs the dependency test of the external service of the node id with the saved settings and the
// stored credentials, both read past the cache between saves so that they are of the same save. The check, the reads
// included, finishes, and so is kept, when the request that started it goes away.
func (s *Server) checkExternal(ctx context.Context, id string) probeResult {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dependencyTestTimeout)
	defer cancel()
	kind := externalKinds[id]
	a, data, err := s.savedSettings(ctx, kind)
	r := probeResult{reason: string(DependencyFailed)}
	switch {
	case err != nil:
		s.deps.Log.Warn("settings of an external service not read", "component", id, "error", err)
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

// savedSettings reads the Appliance and the stored credentials of the dependency kind past the cache, between saves.
func (s *Server) savedSettings(ctx context.Context, kind string) (*v1alpha1.Appliance, map[string][]byte, error) {
	s.credentialsMu.Lock()
	defer s.credentialsMu.Unlock()
	a := &v1alpha1.Appliance{}
	if err := s.deps.Reader.Get(ctx, client.ObjectKey{Name: v1alpha1.ApplianceName}, a); err != nil {
		return nil, nil, fmt.Errorf("read the Appliance: %w", err)
	}
	if kind == v1alpha1.DependencyIdentity {
		return a, nil, nil
	}
	name, _ := dependencySecret(kind)
	stored, err := s.systemSecret(ctx, name)
	if err != nil || stored == nil {
		return a, nil, err
	}
	return a, stored.Data, nil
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
