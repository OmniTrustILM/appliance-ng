// Package secureboot reads whether a node enforces Secure Boot.
package secureboot

import (
	"context"
	"fmt"

	"github.com/OmniTrustILM/appliance-ng/internal/talos"
)

// The states a node's Secure Boot is shown in.
const (
	Enabled  = "enabled"
	Disabled = "disabled"
	Unknown  = "unknown"
)

// Node is the part of the Talos API of a node that reports its security state.
type Node interface {
	SecurityState(ctx context.Context) (talos.SecurityState, error)
}

// Status is the Secure Boot state of a node.
type Status struct {
	// Enabled tells whether the node booted with Secure Boot enforced.
	Enabled bool
	// KeyFingerprint is the SHA-256 fingerprint of the key the node's PCR signatures are made with.
	KeyFingerprint string
}

// State reads the Secure Boot state of node; it returns no state, never an enabled one, when it cannot be read.
func State(ctx context.Context, node Node) (Status, error) {
	s, err := node.SecurityState(ctx)
	if err != nil {
		return Status{}, fmt.Errorf("read the security state: %w", err)
	}
	return Status{Enabled: s.SecureBoot, KeyFingerprint: s.PCRSigningKeyFingerprint}, nil
}

// Label is the state to show for the result of State: unknown when it failed.
func Label(s Status, err error) string {
	switch {
	case err != nil:
		return Unknown
	case s.Enabled:
		return Enabled
	}
	return Disabled
}
