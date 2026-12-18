package diagnostics

import (
	"context"
	"fmt"

	"github.com/OmniTrustILM/appliance-ng/internal/support"
)

// NewScrubber returns a support.Scrubber that knows the secrets of the appliance as known reads them now, so that a
// secret saved or rotated a moment ago is scrubbed too. A failure to read them is returned as an error; the caller
// never gets a scrubber that lacks them.
func NewScrubber(ctx context.Context, known func(context.Context) ([][]byte, error)) (*support.Scrubber, error) {
	values, err := known(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the known secrets: %w", err)
	}
	return support.NewScrubber(values), nil
}

// ScrubText returns text with the secrets s finds replaced, cut at maxBytes.
func ScrubText(s *support.Scrubber, text string, maxBytes int) string {
	scrubbed, _ := s.Scrub([]byte(text))
	return Cut(string(scrubbed), maxBytes)
}
