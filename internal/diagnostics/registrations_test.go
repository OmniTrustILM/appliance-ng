package diagnostics

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/OmniTrustILM/appliance-ng/internal/ilmclient"
	"github.com/OmniTrustILM/appliance-ng/internal/support"
)

var regStart = time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)

func TestRegistrationsKeepFirstTimes(t *testing.T) {
	r := NewRegistrations(regStart)
	t1, t2, t3 := regStart.Add(time.Minute), regStart.Add(2*time.Minute), regStart.Add(3*time.Minute)

	r.Listed([]ilmclient.Connector{{UUID: "u1", URL: "http://a", Status: "waitingForApproval"}}, t1)
	r.Listed([]ilmclient.Connector{{UUID: "u1", URL: "http://a", Status: "connected"}}, t2)
	r.Listed([]ilmclient.Connector{{UUID: "u1", URL: "http://a", Status: "connected"}}, t3)

	l := r.ByUUID("u1")
	if l == nil || l.Status != "connected" || l.URL != "http://a" {
		t.Fatalf("ByUUID = %+v", l)
	}
	if l.FirstListed == nil || !l.FirstListed.Equal(t1) {
		t.Errorf("FirstListed = %v, want %v", l.FirstListed, t1)
	}
	if l.FirstConnected == nil || !l.FirstConnected.Equal(t2) {
		t.Errorf("FirstConnected = %v, want %v", l.FirstConnected, t2)
	}
	if got := r.ByURL("http://a"); got == nil || got.UUID != "u1" {
		t.Errorf("ByURL = %+v", got)
	}
	if r.Started() != regStart {
		t.Errorf("Started = %v", r.Started())
	}
}

func TestRegistrationsTrackTheLastStatusChange(t *testing.T) {
	r := NewRegistrations(regStart)
	t1, t2, t3, t4 := regStart.Add(time.Minute), regStart.Add(2*time.Minute), regStart.Add(3*time.Minute), regStart.Add(4*time.Minute)
	for _, step := range []struct {
		status string
		at     time.Time
	}{{"connected", t1}, {"connected", t2}, {"offline", t3}, {"offline", t4}} {
		r.Listed([]ilmclient.Connector{{UUID: "u1", URL: "http://a", Status: step.status}}, step.at)
	}
	l := r.ByUUID("u1")
	if l == nil || l.StatusSince == nil || !l.StatusSince.Equal(t3) {
		t.Fatalf("ByUUID = %+v, want offline since %v", l, t3)
	}
	if !l.FirstListed.Equal(t1) || !l.FirstConnected.Equal(t1) {
		t.Errorf("first times = %v, %v; want %v", l.FirstListed, l.FirstConnected, t1)
	}
}

func TestRegistrationsNotConnectedHasNoConnectedTime(t *testing.T) {
	r := NewRegistrations(regStart)
	r.Listed([]ilmclient.Connector{{UUID: "u1", URL: "http://a", Status: "offline"}}, regStart)
	if l := r.ByUUID("u1"); l == nil || l.FirstConnected != nil {
		t.Errorf("ByUUID = %+v, want no connected time", l)
	}
}

func TestRegistrationsDropUnlistedUUID(t *testing.T) {
	r := NewRegistrations(regStart)
	r.Listed([]ilmclient.Connector{{UUID: "u1", URL: "http://a"}, {UUID: "u2", URL: "http://b"}}, regStart)
	r.Listed([]ilmclient.Connector{{UUID: "u2", URL: "http://b"}}, regStart.Add(time.Minute))

	if l := r.ByUUID("u1"); l != nil {
		t.Errorf("ByUUID(u1) = %+v, want dropped", l)
	}
	if l := r.ByURL("http://a"); l != nil {
		t.Errorf("ByURL = %+v, want dropped", l)
	}
	if l := r.ByUUID("u2"); l == nil || !l.FirstListed.Equal(regStart) {
		t.Errorf("ByUUID(u2) = %+v", l)
	}
}

func TestRegistrationsRefusalClearedOnConnect(t *testing.T) {
	r := NewRegistrations(regStart)
	answer := []byte(`{"message":"no"}`)
	r.Failed("c", &ilmclient.Error{Op: "create", Status: 422, Reason: "refused", Answer: answer}, regStart)
	answer[0] = 'X'

	got := r.RefusalOf("c")
	if got == nil || got.HTTPStatus != 422 || got.Reason != "refused" || string(got.Answer) != `{"message":"no"}` || !got.Time.Equal(regStart) {
		t.Fatalf("RefusalOf = %+v", got)
	}
	r.Connected("c")
	if got := r.RefusalOf("c"); got != nil {
		t.Errorf("RefusalOf after Connected = %+v", got)
	}
}

func TestRegistrationsFailedKeepsOnlyRefusals(t *testing.T) {
	r := NewRegistrations(regStart)
	r.Failed("net", fmt.Errorf("wrapped: %w", &ilmclient.Error{Op: "create", Reason: "unreachable"}), regStart)
	r.Failed("other", errors.New("boom"), regStart)
	r.Failed("busy", &ilmclient.Error{Status: 503, Reason: "unavailable"}, regStart)
	if r.RefusalOf("net") != nil || r.RefusalOf("other") != nil || r.RefusalOf("busy") != nil {
		t.Error("a failure that is not a refusal was stored")
	}

	r.Failed("big", fmt.Errorf("wrapped: %w", &ilmclient.Error{Status: 400, Answer: make([]byte, 2*MaxStoredAnswer)}), regStart)
	r.Failed("big", &ilmclient.Error{Status: 503}, regStart)
	if got := r.RefusalOf("big"); got == nil || len(got.Answer) != MaxStoredAnswer {
		t.Errorf("RefusalOf(big) = %+v, want answer capped at %d", got, MaxStoredAnswer)
	}
}

func TestNilRegistrationsRecordNothing(t *testing.T) {
	var r *Registrations
	r.Listed([]ilmclient.Connector{{UUID: "u1"}}, regStart)
	r.Failed("c", &ilmclient.Error{Status: 422}, regStart)
	r.Connected("c")
	if r.ByUUID("u1") != nil || r.ByURL("") != nil || r.RefusalOf("c") != nil || !r.Started().IsZero() {
		t.Error("a nil store returned something")
	}
}

func TestExtractAnswer(t *testing.T) {
	s := support.NewScrubber([][]byte{[]byte("super-secret-value")})
	long := strings.Repeat("a", MaxAnswer+10)
	cases := []struct {
		name, raw, want string
		truncated       bool
	}{
		{"JSON message", `{"code":"x","message":"Connector with the same URL already exists"}`, "Connector with the same URL already exists", false},
		{"JSON without message", `["already exists"]`, `["already exists"]`, false},
		{"plain text", "Bad Gateway", "Bad Gateway", false},
		{"scrubbed", `{"message":"token super-secret-value"}`, "token <redacted>", false},
		{"over 1 KiB", long, long[:MaxAnswer] + "…", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, truncated := ExtractAnswer([]byte(tc.raw), s)
			if got != tc.want || truncated != tc.truncated {
				t.Errorf("ExtractAnswer = %q, %v; want %q, %v", got, truncated, tc.want, tc.truncated)
			}
		})
	}
}
