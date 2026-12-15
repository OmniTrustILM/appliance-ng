package v1alpha1

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func debugAt(component string, until time.Time) DebugLogging {
	return DebugLogging{Component: component, Until: metav1.NewTime(until)}
}

func TestActiveDebug(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	s := ApplianceSpec{Logging: &LoggingSpec{Debug: []DebugLogging{
		debugAt(DebugKeycloak, now.Add(time.Hour)),
		debugAt(DebugManager, now),
		debugAt(DebugILM, now.Add(time.Hour)),
	}}}
	got := s.ActiveDebug(now)
	if len(got) != 2 || got[0].Component != DebugILM || got[1].Component != DebugKeycloak {
		t.Fatalf("ActiveDebug = %v, want ilm then keycloak", got)
	}
	if s.DebugActive(DebugManager, now) || !s.DebugActive(DebugILM, now) {
		t.Fatal("an entry ending now is not active; one ending later is")
	}
	if (&ApplianceSpec{}).ActiveDebug(now) != nil || (&ApplianceSpec{}).DebugActive(DebugILM, now) {
		t.Fatal("no logging spec: nothing active")
	}
}

func TestActiveDebugOrdersByUntil(t *testing.T) {
	now := time.Now()
	s := ApplianceSpec{Logging: &LoggingSpec{Debug: []DebugLogging{
		debugAt(DebugILM, now.Add(2*time.Hour)), debugAt(DebugManager, now.Add(time.Hour)),
	}}}
	if got := s.ActiveDebug(now); got[0].Component != DebugManager {
		t.Fatalf("ActiveDebug = %v, want the one ending first first", got)
	}
}

func TestRemoveExpiredDebug(t *testing.T) {
	now := time.Now()
	s := ApplianceSpec{Logging: &LoggingSpec{Debug: []DebugLogging{
		debugAt(DebugILM, now.Add(-time.Minute)), debugAt(DebugManager, now.Add(time.Minute)),
	}}}
	removed := s.RemoveExpiredDebug(now)
	if len(removed) != 1 || removed[0].Component != DebugILM || len(s.Logging.Debug) != 1 {
		t.Fatalf("removed %v, left %v", removed, s.Logging)
	}
	if removed = s.RemoveExpiredDebug(now.Add(time.Hour)); len(removed) != 1 || s.Logging != nil {
		t.Fatalf("removed %v, left %v; want spec.logging gone", removed, s.Logging)
	}
	if s.RemoveExpiredDebug(now) != nil {
		t.Fatal("nothing to remove without spec.logging")
	}
}

func TestSetAndRemoveDebug(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 500, time.UTC)
	var s ApplianceSpec
	s.SetDebug(DebugILM, now.Add(time.Hour))
	s.SetDebug(DebugManager, now.Add(time.Hour))
	s.SetDebug(DebugILM, now.Add(4*time.Hour))
	if len(s.Logging.Debug) != 2 || !s.Logging.Debug[0].Until.Equal(&metav1.Time{Time: now.Add(4 * time.Hour).Truncate(time.Second)}) {
		t.Fatalf("Debug = %v, want ilm replaced in place", s.Logging.Debug)
	}
	if !s.RemoveDebug(DebugILM) || s.RemoveDebug(DebugILM) {
		t.Fatal("RemoveDebug reports whether the component was on")
	}
	if !s.RemoveDebug(DebugManager) || s.Logging != nil {
		t.Fatal("the last removal drops spec.logging")
	}
	if s.RemoveDebug(DebugKeycloak) {
		t.Fatal("nothing to remove without spec.logging")
	}
}

func TestLogDestinations(t *testing.T) {
	var s ApplianceSpec
	if s.ShipsLogs() || s.RemoveLogDestination("siem") {
		t.Fatal("no spec.logging: nothing shipped, nothing to remove")
	}
	if _, ok := s.LogDestination("siem"); ok {
		t.Fatal("no destination without spec.logging")
	}
	s.SetLogDestination(LogDestination{Name: "siem", Protocol: LogProtocolSyslog})
	s.SetLogDestination(LogDestination{Name: "otel", Protocol: LogProtocolOTLPGRPC})
	s.SetLogDestination(LogDestination{Name: "siem", Protocol: LogProtocolOTLPHTTP})
	if d, ok := s.LogDestination("siem"); !ok || d.Protocol != LogProtocolOTLPHTTP || len(s.Logging.Destinations) != 2 {
		t.Fatalf("destinations %v, want siem replaced in place", s.Logging.Destinations)
	}
	if _, ok := s.LogDestination("other"); ok {
		t.Fatal("unknown destination found")
	}
	s.SetDebug(DebugILM, time.Now().Add(time.Hour))
	if !s.RemoveLogDestination("siem") || !s.RemoveLogDestination("otel") || s.Logging == nil || s.ShipsLogs() {
		t.Fatalf("removing every destination keeps debug entries: %v", s.Logging)
	}
	s.SetLogDestination(LogDestination{Name: "siem"})
	if !s.RemoveDebug(DebugILM) || s.Logging == nil || !s.ShipsLogs() {
		t.Fatal("removing the last debug entry keeps the destinations")
	}
	if s.RemoveExpiredDebug(time.Now()); s.Logging == nil {
		t.Fatal("expiry keeps the destinations")
	}
	if !s.RemoveLogDestination("siem") || s.Logging != nil {
		t.Fatal("the last removal drops spec.logging")
	}
	if DestinationSecretName("siem") != "log-destination-siem" {
		t.Fatal("secret name")
	}
}
