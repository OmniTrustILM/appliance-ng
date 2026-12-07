package secureboot

import (
	"context"
	"errors"
	"testing"

	"github.com/OmniTrustILM/appliance-ng/internal/talos"
)

type fakeNode struct {
	state talos.SecurityState
	err   error
}

func (f fakeNode) SecurityState(context.Context) (talos.SecurityState, error) { return f.state, f.err }

func TestStateEnabled(t *testing.T) {
	const fp = "1C:34:48:10"
	got, err := State(context.Background(), fakeNode{state: talos.SecurityState{SecureBoot: true, PCRSigningKeyFingerprint: fp}})
	if err != nil || !got.Enabled || got.KeyFingerprint != fp {
		t.Fatalf("got %+v, %v; want enabled with the key fingerprint", got, err)
	}
}

func TestStateDisabled(t *testing.T) {
	got, err := State(context.Background(), fakeNode{state: talos.SecurityState{PCRSigningKeyFingerprint: "1C:34"}})
	if err != nil || got.Enabled {
		t.Fatalf("got %+v, %v; want disabled", got, err)
	}
}

func TestStateUnknownWhenUnreadable(t *testing.T) {
	got, err := State(context.Background(), fakeNode{err: errors.New("down"), state: talos.SecurityState{SecureBoot: true}})
	if err == nil || got.Enabled || got.KeyFingerprint != "" {
		t.Fatalf("got %+v, %v; want an error and nothing enabled", got, err)
	}
}

func TestLabel(t *testing.T) {
	for _, tc := range []struct {
		status Status
		err    error
		want   string
	}{
		{Status{Enabled: true}, nil, Enabled},
		{Status{}, nil, Disabled},
		{Status{Enabled: true}, errors.New("down"), Unknown},
	} {
		if got := Label(tc.status, tc.err); got != tc.want {
			t.Errorf("Label(%+v, %v) = %q, want %q", tc.status, tc.err, got, tc.want)
		}
	}
}
