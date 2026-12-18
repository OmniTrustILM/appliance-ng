package diagnostics

import (
	"bytes"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/OmniTrustILM/appliance-ng/internal/ilmclient"
	"github.com/OmniTrustILM/appliance-ng/internal/support"
)

// ilmConnected is the status ILM lists a connector under once it reaches and has approved it.
const ilmConnected = "connected"

// Listing is a connector as ILM last listed it, with the times the manager first saw it listed and connected, and
// first saw it in its status.
type Listing struct {
	UUID, URL, Status string
	FirstListed       *time.Time
	FirstConnected    *time.Time
	StatusSince       *time.Time
}

// Refusal is ILM's last answer to a failed create or reconnect of a connector. Answer is ILM's raw answer, neither
// scrubbed nor cut to MaxAnswer; ExtractAnswer prepares it for a reader.
type Refusal struct {
	Time       time.Time
	HTTPStatus int
	Reason     string
	Answer     []byte
}

// Registration is what the manager knows of a connector in ILM.
type Registration struct {
	Listing *Listing
	Refusal *Refusal
}

// Registrations keeps in memory what the registration passes learn from ILM: its list of connectors, by UUID, and
// its refusals, by connector name. A nil store records nothing and finds nothing.
type Registrations struct {
	started time.Time

	mu       sync.Mutex
	listings map[string]Listing
	refusals map[string]Refusal
}

// NewRegistrations returns an empty store whose records start at now.
func NewRegistrations(now time.Time) *Registrations {
	return &Registrations{started: now, listings: map[string]Listing{}, refusals: map[string]Refusal{}}
}

// Started returns the time the store started recording.
func (r *Registrations) Started() time.Time {
	if r == nil {
		return time.Time{}
	}
	return r.started
}

// Listed records ILM's list of connectors seen at now. The first times seen are kept, a changed status is seen since
// now, and connectors no longer listed are dropped.
func (r *Registrations) Listed(list []ilmclient.Connector, now time.Time) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	listings := make(map[string]Listing, len(list))
	for _, c := range list {
		l, ok := r.listings[c.UUID]
		if !ok {
			l.FirstListed = &now
		}
		if !ok || l.Status != c.Status {
			l.StatusSince = &now
		}
		l.UUID, l.URL, l.Status = c.UUID, c.URL, c.Status
		if c.Status == ilmConnected && l.FirstConnected == nil {
			l.FirstConnected = &now
		}
		listings[c.UUID] = l
	}
	r.listings = listings
}

// Failed records the failure of creating or reconnecting the connector name at now, when ILM refused it as
// ilmclient.IsRefusal tells, with ILM's answer when it is at most MaxStoredAnswer long: a longer one is not kept, since
// cutting it could leave part of a secret where the scrubber no longer finds it. Other failures, which pass, leave the
// last refusal in place.
func (r *Registrations) Failed(name string, err error, now time.Time) {
	var e *ilmclient.Error
	if r == nil || !ilmclient.IsRefusal(err) || !errors.As(err, &e) {
		return
	}
	var answer []byte
	if len(e.Answer) <= MaxStoredAnswer {
		answer = bytes.Clone(e.Answer)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refusals[name] = Refusal{Time: now, HTTPStatus: e.Status, Reason: e.Reason, Answer: answer}
}

// Forget clears the refusal of the connector name, which ILM now lists, whatever its status.
func (r *Registrations) Forget(name string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.refusals, name)
}

// ByURL returns a copy of the listing of the connector at url, or nil.
func (r *Registrations) ByURL(url string) *Listing {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, l := range r.listings {
		if l.URL == url {
			return &l
		}
	}
	return nil
}

// ByUUID returns a copy of the listing of the connector with uuid, or nil.
func (r *Registrations) ByUUID(uuid string) *Listing {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if l, ok := r.listings[uuid]; ok {
		return &l
	}
	return nil
}

// RefusalOf returns a copy of the last refusal of the connector name, or nil.
func (r *Registrations) RefusalOf(name string) *Refusal {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if f, ok := r.refusals[name]; ok {
		f.Answer = bytes.Clone(f.Answer)
		return &f
	}
	return nil
}

// ExtractAnswer returns ILM's answer raw for a reader: the message of ILM's JSON error when it has one, else the
// whole answer, scrubbed with s and cut to MaxAnswer. The bool tells whether it was cut.
func ExtractAnswer(raw []byte, s *support.Scrubber) (string, bool) {
	var e struct {
		Message *string `json:"message"`
	}
	text := raw
	if json.Unmarshal(raw, &e) == nil && e.Message != nil {
		text = []byte(*e.Message)
	}
	scrubbed, _ := s.Scrub(text)
	return Cut(string(scrubbed), MaxAnswer), len(scrubbed) > MaxAnswer
}
