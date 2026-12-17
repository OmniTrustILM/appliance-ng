package diagnostics

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/OmniTrustILM/appliance-ng/internal/support"
)

// Scrubbers hands out a support.Scrubber that knows the secrets of the appliance, rebuilt once ScrubberCacheFor has
// passed so that rotated secrets are picked up. The zero value of Now means time.Now.
type Scrubbers struct {
	Known func(context.Context) ([][]byte, error)
	Now   func() time.Time

	mu    sync.Mutex
	built time.Time
	cur   *support.Scrubber
}

// Get returns the cached scrubber, or builds a new one when it is older than ScrubberCacheFor. A failure to read the
// known secrets is returned as an error; the caller never gets a scrubber that lacks them.
func (c *Scrubbers) Get(ctx context.Context) (*support.Scrubber, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	if c.cur != nil && now().Sub(c.built) < ScrubberCacheFor {
		return c.cur, nil
	}
	known, err := c.Known(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the known secrets: %w", err)
	}
	c.cur, c.built = support.NewScrubber(known), now()
	return c.cur, nil
}
