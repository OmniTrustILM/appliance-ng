// Package diskkey generates the recovery passphrase of a node's encrypted volumes.
package diskkey

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
)

// Passphrase is a node's recovery passphrase. Every way of printing, encoding or logging it shows a redaction; only
// Reveal returns the value.
type Passphrase struct {
	// value is a pointer so that fmt, which cannot call the redacting methods of an unexported field, prints an
	// address for a Passphrase held in one.
	value *string
}

// Slot is the LUKS key slot of the recovery passphrase on the EPHEMERAL and data volumes.
const Slot = 7

// The passphrase is groups of Crockford base32 characters, which leave out the letters read as digits: 6 × 5 × 5 =
// 150 bits.
const (
	alphabet  = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	groups    = 6
	groupSize = 5
	separator = '-'
	redacted  = "[redacted]"
	// checkDomain separates the check value from any other hash of the passphrase.
	checkDomain = "appliance-ng disk passphrase check\x00"
)

// New returns a random passphrase.
func New() (Passphrase, error) {
	random := make([]byte, groups*groupSize)
	if _, err := rand.Read(random); err != nil {
		return Passphrase{}, fmt.Errorf("generate the disk passphrase: %w", err)
	}
	var b strings.Builder
	for i, r := range random {
		if i > 0 && i%groupSize == 0 {
			b.WriteByte(separator)
		}
		// 256 is a multiple of 32, so every character is equally likely.
		b.WriteByte(alphabet[r%byte(len(alphabet))])
	}
	value := b.String()
	return Passphrase{value: &value}, nil
}

// Parse returns the passphrase s, which must have the form New gives; the error never quotes s.
func Parse(s string) (Passphrase, error) {
	parts := strings.Split(s, string(separator))
	if len(parts) != groups {
		return Passphrase{}, errors.New("the disk passphrase is not in its format")
	}
	for _, part := range parts {
		if len(part) != groupSize || strings.Trim(part, alphabet) != "" {
			return Passphrase{}, errors.New("the disk passphrase is not in its format")
		}
	}
	return Passphrase{value: &s}, nil
}

// Reveal returns the passphrase itself.
func (p Passphrase) Reveal() string {
	if p.value == nil {
		return ""
	}
	return *p.value
}

// IsZero reports whether p holds no passphrase.
func (p Passphrase) IsZero() bool { return p.Reveal() == "" }

// Check returns a short value derived from the passphrase that tells whether a written-down copy is right; it does
// not reveal the passphrase. The zero Passphrase has none.
func (p Passphrase) Check() string {
	if p.IsZero() {
		return ""
	}
	sum := sha256.Sum256([]byte(checkDomain + p.Reveal()))
	return hex.EncodeToString(sum[:4])
}

// String redacts the passphrase.
func (Passphrase) String() string { return redacted }

// GoString redacts the passphrase.
func (Passphrase) GoString() string { return redacted }

// Format redacts the passphrase for every verb.
func (Passphrase) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(redacted)) }

// LogValue redacts the passphrase.
func (Passphrase) LogValue() slog.Value { return slog.StringValue(redacted) }

// MarshalJSON redacts the passphrase.
func (Passphrase) MarshalJSON() ([]byte, error) { return []byte(`"` + redacted + `"`), nil }

// MarshalText redacts the passphrase.
func (Passphrase) MarshalText() ([]byte, error) { return []byte(redacted), nil }
