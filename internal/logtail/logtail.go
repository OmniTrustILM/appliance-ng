// Package logtail keeps the newest bytes of a log stream in bounded memory.
package logtail

import "slices"

// Buffer keeps the newest bytes written to it, at most its limit, in a ring that never grows past the limit.
type Buffer struct {
	limit int
	buf   []byte
	// oldest is where the oldest byte lies once buf is full.
	oldest    int
	truncated bool
}

// New returns a Buffer that keeps the newest limit bytes.
func New(limit int) *Buffer {
	return &Buffer{limit: limit}
}

// Write keeps the newest bytes of p and of what was written before; it never fails.
func (b *Buffer) Write(p []byte) (int, error) {
	n := len(p)
	if len(p) > b.limit {
		b.truncated = true
		p = p[len(p)-b.limit:]
	}
	if room := b.limit - len(b.buf); room > 0 {
		fill := min(room, len(p))
		if len(b.buf)+fill > cap(b.buf) {
			grown := make([]byte, len(b.buf), b.grownCap(len(b.buf)+fill))
			copy(grown, b.buf)
			b.buf = grown
		}
		b.buf = append(b.buf, p[:fill]...)
		p = p[fill:]
	}
	for len(p) > 0 {
		b.truncated = true
		k := copy(b.buf[b.oldest:], p)
		b.oldest = (b.oldest + k) % b.limit
		p = p[k:]
	}
	return n, nil
}

// grownCap returns the capacity to grow to for need bytes: double the current one, never less than need and never
// more than the limit. need is at most the limit, and doubling happens only below half the limit, so nothing overflows.
func (b *Buffer) grownCap(need int) int {
	c := cap(b.buf)
	if c > b.limit/2 {
		return b.limit
	}
	return max(2*c, need)
}

// Bytes returns the bytes kept, oldest first. It reorders the ring in place, so the Buffer is not written to after.
func (b *Buffer) Bytes() []byte {
	slices.Reverse(b.buf[:b.oldest])
	slices.Reverse(b.buf[b.oldest:])
	slices.Reverse(b.buf)
	b.oldest = 0
	return b.buf
}

// Truncated reports whether older bytes were dropped.
func (b *Buffer) Truncated() bool {
	return b.truncated
}
