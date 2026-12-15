package logtail

import (
	"bytes"
	"strings"
	"testing"
)

func TestBufferKeepsTheNewestBytesWithinItsLimit(t *testing.T) {
	var all bytes.Buffer
	b := New(1000)
	for i := 0; i < 500; i++ {
		chunk := []byte(strings.Repeat(string(rune('a'+i%26)), i%37+1))
		all.Write(chunk)
		if _, err := b.Write(chunk); err != nil {
			t.Fatal(err)
		}
		if cap(b.buf) > 1000 {
			t.Fatalf("the ring holds %d bytes, more than its limit", cap(b.buf))
		}
	}
	want := all.Bytes()[all.Len()-1000:]
	if got := b.Bytes(); !bytes.Equal(got, want) || !b.Truncated() {
		t.Errorf("Bytes() = %q, %v; want %q, true", got, b.Truncated(), want)
	}
}

func TestBufferKeepsAShortStreamWhole(t *testing.T) {
	b := New(1000)
	_, _ = b.Write([]byte("abc"))
	_, _ = b.Write([]byte("def"))
	if got := string(b.Bytes()); got != "abcdef" || b.Truncated() {
		t.Errorf("Bytes() = %q, %v", got, b.Truncated())
	}
}

func TestBufferKeepsTheTailOfAWriteOverItsLimit(t *testing.T) {
	b := New(4)
	_, _ = b.Write([]byte("ab"))
	_, _ = b.Write([]byte("cdefgh"))
	if got := string(b.Bytes()); got != "efgh" || !b.Truncated() {
		t.Errorf("Bytes() = %q, %v", got, b.Truncated())
	}
}
