package diskkey

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"testing"
)

var format = regexp.MustCompile(`^[0-9A-HJKMNP-TV-Z]{5}(-[0-9A-HJKMNP-TV-Z]{5}){5}$`)

func mustNew(t *testing.T) Passphrase {
	t.Helper()
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPassphraseUniquePerNode(t *testing.T) {
	seen := map[string]bool{}
	for range 1000 {
		p := mustNew(t)
		if !format.MatchString(p.Reveal()) {
			t.Fatalf("passphrase %q is not six groups of five Crockford base32 characters", p.Reveal())
		}
		if seen[p.Reveal()] {
			t.Fatal("a passphrase repeated")
		}
		seen[p.Reveal()] = true
	}
}

func TestPassphraseRedacted(t *testing.T) {
	p := mustNew(t)
	secret := p.Reveal()

	var logged bytes.Buffer
	for _, h := range []slog.Handler{slog.NewTextHandler(&logged, nil), slog.NewJSONHandler(&logged, nil)} {
		slog.New(h).Info("passphrase", "value", p, "struct", struct{ P Passphrase }{p})
	}
	encoded, err := json.Marshal(struct{ P Passphrase }{p})
	if err != nil {
		t.Fatal(err)
	}
	text, err := p.MarshalText()
	if err != nil {
		t.Fatal(err)
	}
	outputs := []string{
		logged.String(), string(encoded), string(text), p.String(), p.GoString(),
		fmt.Sprint(p), fmt.Sprintf("%v %+v %#v %s %q %x", p, p, p, p, p, p), fmt.Sprintf("%+v %#v", struct{ P Passphrase }{p}, &p),
	}
	for _, out := range outputs {
		if strings.Contains(out, secret) || !strings.Contains(out, redacted) {
			t.Errorf("output %q is not redacted", out)
		}
	}
	// fmt cannot call the methods of an unexported field, so such a field must not hold the value inline.
	hidden := struct{ p Passphrase }{p}
	logged.Reset()
	slog.New(slog.NewTextHandler(&logged, nil)).Info("passphrase", "struct", hidden)
	for _, out := range []string{fmt.Sprintf("%v %+v %#v", hidden, hidden, hidden), logged.String()} {
		if strings.Contains(out, secret) {
			t.Errorf("output %q of an unexported field shows the passphrase", out)
		}
	}
}

func TestPassphraseParse(t *testing.T) {
	p := mustNew(t)
	got, err := Parse(p.Reveal())
	if err != nil || got.Reveal() != p.Reveal() {
		t.Fatalf("Parse(Reveal()) = %v, %v", got, err)
	}
	for _, bad := range []string{"", "abc", strings.ToLower(p.Reveal()), p.Reveal() + "\n", "UUUUU-00000-00000-00000-00000-00000"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("Parse accepted a malformed passphrase")
		} else if bad != "" && strings.Contains(err.Error(), bad) {
			t.Errorf("Parse error quotes the input: %v", err)
		}
	}
	if !(Passphrase{}).IsZero() || p.IsZero() {
		t.Error("IsZero is wrong")
	}
}

func TestPassphraseCheck(t *testing.T) {
	p := mustNew(t)
	check := p.Check()
	if !regexp.MustCompile(`^[0-9a-f]{8}$`).MatchString(check) {
		t.Fatalf("check %q is not eight hex characters", check)
	}
	if check != p.Check() {
		t.Error("check is not stable")
	}
	if strings.Contains(strings.ToUpper(p.Reveal()), strings.ToUpper(check)) {
		t.Error("check is part of the passphrase")
	}
	if check == mustNew(t).Check() {
		t.Error("two passphrases share a check")
	}
	if (Passphrase{}).Check() != "" {
		t.Error("the zero passphrase has a check")
	}
}
