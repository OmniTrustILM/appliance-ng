// Package recovery builds and opens the recovery kit: the backup private key, break-glass credentials for the
// cluster and the node and the appliance identity, encrypted with a passphrase. The appliance keeps only the public
// key the backups are encrypted to.
package recovery

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"

	"filippo.io/age"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/kube"
)

// The Secret in kube.SystemNamespace that holds the public key the backups are encrypted to and the issuance of the
// latest kit.
const (
	RecipientSecret = "appliance-backup-recipient"
	RecipientKey    = "recipient"
	IssuanceKey     = "issuance"
)

// ErrNoRecipient is returned while no recovery kit was issued.
var ErrNoRecipient = errors.New("no recovery kit was issued")

// GenerateKey returns a new backup key pair.
func GenerateKey() (*age.X25519Identity, error) {
	key, err := age.GenerateX25519Identity() //nolint:staticcheck // backups and recovery keys use the X25519 format
	if err != nil {
		return nil, fmt.Errorf("generate the backup key: %w", err)
	}
	return key, nil
}

// NewIssuance returns a random identifier for a newly issued kit; it is not derived from the kit's key.
func NewIssuance() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate the kit issuance: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// Stored is what the appliance keeps of the latest kit: the public backup key and the kit's issuance.
type Stored struct {
	Recipient, Issuance string
}

// StoredRecipient reads the public backup key, or returns ErrNoRecipient.
func StoredRecipient(ctx context.Context, r client.Reader) (string, error) {
	stored, err := StoredKit(ctx, r)
	return stored.Recipient, err
}

// StoredKit reads the public backup key and the issuance of the latest kit, or returns ErrNoRecipient.
func StoredKit(ctx context.Context, r client.Reader) (Stored, error) {
	secret := &corev1.Secret{}
	err := r.Get(ctx, client.ObjectKey{Namespace: kube.SystemNamespace, Name: RecipientSecret}, secret)
	switch {
	case apierrors.IsNotFound(err):
		return Stored{}, ErrNoRecipient
	case err != nil:
		return Stored{}, fmt.Errorf("read Secret %s/%s: %w", kube.SystemNamespace, RecipientSecret, err)
	}
	stored := Stored{Recipient: string(secret.Data[RecipientKey]), Issuance: string(secret.Data[IssuanceKey])}
	if stored.Recipient == "" {
		return Stored{}, ErrNoRecipient
	}
	return stored, nil
}

// HandedOut tells whether st records the stored kit, which it does once that kit was handed out. Until then the
// stored recipient may be a key nobody holds, such as the key of a replacement whose kit never reached the
// administrator.
func HandedOut(st *v1alpha1.RecoveryKitStatus, stored Stored) bool {
	return st != nil && st.Recipient == stored.Recipient && st.Issuance == stored.Issuance
}

// Usable tells whether backups may be encrypted to the stored key: its kit was handed out and the administrator
// confirmed holding it.
func Usable(st *v1alpha1.RecoveryKitStatus, stored Stored) bool {
	return HandedOut(st, stored) && st.Confirmed
}

// ReissueRecommended tells whether the kit st records points elsewhere than server and talosEndpoints, the API server
// and the voting nodes a kit issued now points at, as after the cluster address or the voting nodes changed. A kit
// whose status records neither is not judged.
func ReissueRecommended(st *v1alpha1.RecoveryKitStatus, server string, talosEndpoints []string) bool {
	if st == nil || st.Server == "" {
		return false
	}
	recorded, current := slices.Sorted(slices.Values(st.TalosEndpoints)), slices.Sorted(slices.Values(talosEndpoints))
	return st.Server != server || !slices.Equal(recorded, current)
}

// OutOfDate tells whether the kit the administrator confirmed lacks the disk passphrase of one of nodes, the host
// names of the cluster's nodes, as after a node joined or replaced another. A kit never confirmed is not judged, as
// the administrator is asked to confirm it anyway; a confirmed kit from before the passphrases covers no node.
func OutOfDate(st *v1alpha1.RecoveryKitStatus, nodes []string) bool {
	if st == nil || (!st.Confirmed && !st.ConfirmedBefore && len(st.ConfirmedNodes) == 0) {
		return false
	}
	for _, n := range nodes {
		if !slices.Contains(st.ConfirmedNodes, n) {
			return true
		}
	}
	return false
}

// Issued returns the status of the newly issued kit next, which keeps the nodes of the kit confirmed before it, in
// prev, until it is confirmed itself.
func Issued(prev *v1alpha1.RecoveryKitStatus, next v1alpha1.RecoveryKitStatus) *v1alpha1.RecoveryKitStatus {
	next.Confirmed, next.ConfirmedNodes, next.ConfirmedBefore = false, nil, false
	if prev != nil {
		next.ConfirmedNodes = slices.Clone(prev.ConfirmedNodes)
		next.ConfirmedBefore = prev.Confirmed || prev.ConfirmedBefore
	}
	return &next
}

// Confirm records that the administrator stored the kit st describes: it covers its nodes.
func Confirm(st *v1alpha1.RecoveryKitStatus) {
	st.Confirmed, st.ConfirmedNodes = true, slices.Clone(st.Nodes)
}

// Covers tells whether a kit of st covers host.
func Covers(st *v1alpha1.RecoveryKitStatus, host string) bool {
	return st != nil && (slices.Contains(st.Nodes, host) || slices.Contains(st.ConfirmedNodes, host))
}

// ForgetNode drops host from the nodes the kits of st cover: a node that takes its place has a passphrase of its own.
func ForgetNode(st *v1alpha1.RecoveryKitStatus, host string) {
	if st == nil {
		return
	}
	leaving := func(n string) bool { return n == host }
	st.Nodes = slices.DeleteFunc(st.Nodes, leaving)
	st.ConfirmedNodes = slices.DeleteFunc(st.ConfirmedNodes, leaving)
}
