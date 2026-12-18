package diagnostics

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/OmniTrustILM/appliance-ng/internal/support"
)

func TestNewScrubberReadsTheSecretsEachTime(t *testing.T) {
	value := "super-secret-value"
	known := func(context.Context) ([][]byte, error) { return [][]byte{[]byte(value)}, nil }
	first, err := NewScrubber(context.Background(), known)
	if err != nil {
		t.Fatal(err)
	}
	value = "rotated-secret-value"
	again, err := NewScrubber(context.Background(), known)
	if err != nil {
		t.Fatal(err)
	}
	if out, _ := first.Scrub([]byte("the value is super-secret-value")); string(out) == "the value is super-secret-value" {
		t.Error("known secret was not scrubbed")
	}
	if out, _ := again.Scrub([]byte("the value is rotated-secret-value")); string(out) == "the value is rotated-secret-value" {
		t.Error("a secret rotated after the first scrubber was not scrubbed")
	}
}

func TestNewScrubberError(t *testing.T) {
	boom := errors.New("boom")
	got, err := NewScrubber(context.Background(), func(context.Context) ([][]byte, error) { return nil, boom })
	if !errors.Is(err, boom) || got != nil {
		t.Fatalf("got %v, %v; want nil and the error", got, err)
	}
}

func TestScrubTextScrubsBeforeItCuts(t *testing.T) {
	s := support.NewScrubber([][]byte{[]byte("planted-secret-1")})
	if got := ScrubText(s, "Failed planted-secret-1", MaxLabel); got != "Failed <redacted>" {
		t.Errorf("ScrubText = %q", got)
	}
	got := ScrubText(s, strings.Repeat("r", MaxLabel)+"planted-secret-1", MaxLabel)
	if got != strings.Repeat("r", MaxLabel)+"…" {
		t.Errorf("ScrubText of a long text = %q", got)
	}
}
