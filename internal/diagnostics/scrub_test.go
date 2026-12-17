package diagnostics

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestScrubbersRebuildAfterAMinute(t *testing.T) {
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	calls := 0
	s := &Scrubbers{
		Known: func(context.Context) ([][]byte, error) {
			calls++
			return [][]byte{[]byte("super-secret-value")}, nil
		},
		Now: func() time.Time { return now },
	}

	first, err := s.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(30 * time.Second)
	again, err := s.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || again != first {
		t.Fatalf("calls = %d, same scrubber = %v; want one build within the minute", calls, again == first)
	}

	now = now.Add(31 * time.Second)
	if _, err := s.Get(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2 after 61 seconds", calls)
	}
	out, _ := first.Scrub([]byte("the value is super-secret-value"))
	if string(out) == "the value is super-secret-value" {
		t.Fatal("known secret was not scrubbed")
	}
}

func TestScrubbersError(t *testing.T) {
	boom := errors.New("boom")
	s := &Scrubbers{Known: func(context.Context) ([][]byte, error) { return nil, boom }}

	got, err := s.Get(context.Background())
	if !errors.Is(err, boom) || got != nil {
		t.Fatalf("got %v, %v; want nil and the error", got, err)
	}
}

func TestScrubbersFallBackToTheClock(t *testing.T) {
	calls := 0
	s := &Scrubbers{Known: func(context.Context) ([][]byte, error) { calls++; return nil, nil }}
	for range 2 {
		if _, err := s.Get(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}
}
