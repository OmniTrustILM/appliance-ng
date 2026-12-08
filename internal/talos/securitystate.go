package talos

import (
	"context"
	"fmt"

	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/siderolabs/talos/pkg/machinery/resources/runtime"
)

// SecurityState is what a node reports of its boot security.
type SecurityState struct {
	// SecureBoot tells whether the node booted with Secure Boot enforced.
	SecureBoot bool
	// BootedWithUKI tells whether the node booted a unified kernel image, whose PCR 11 measurements the TPM keys bind to.
	BootedWithUKI bool
	// PCRSigningKeyFingerprint identifies the key of the node's PCR signatures; empty when the node reports none.
	PCRSigningKeyFingerprint string
}

// SecurityState reads the node's security state.
func (n *node) SecurityState(ctx context.Context) (SecurityState, error) {
	r, err := safe.StateGetByID[*runtime.SecurityState](ctx, n.st, runtime.SecurityStateID)
	if err != nil {
		return SecurityState{}, fmt.Errorf("read the security state: %w", err)
	}
	spec := r.TypedSpec()
	return SecurityState{
		SecureBoot: spec.SecureBoot, BootedWithUKI: spec.BootedWithUKI, PCRSigningKeyFingerprint: spec.PCRSigningKeyFingerprint,
	}, nil
}
