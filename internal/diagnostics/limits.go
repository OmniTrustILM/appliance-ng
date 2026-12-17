package diagnostics

import (
	"time"
	"unicode/utf8"
)

// Limits on what the details of a component hold.
const (
	DefaultLogLines = 200
	MaxLogLines     = 1000
	// LogTailLines bounds the lines of a log the API server sends, so that a long log is not read from its start;
	// it is well above MaxLogLines and usually fills LogLimitBytes.
	LogTailLines    = 10 * MaxLogLines
	MinLogLines     = 1
	LogLimitBytes   = 256 << 10
	MaxLineBytes    = 2 << 10
	MaxEventGroups  = 20
	EventWindow     = time.Hour
	MaxEventMessage = 512
	// MaxLabel bounds a reason, type or status that another resource or ILM sets.
	MaxLabel        = 256
	MaxAnswer       = 1 << 10
	MaxPods         = 10
	MaxStoredAnswer = 4 << 10
	ProbeCacheFor   = 60 * time.Second
	NotReadyAfter   = 10 * time.Minute
)

// cutMark ends a text that was cut.
const cutMark = "…"

// Cut returns s when it is at most maxBytes long, else its first maxBytes, without splitting a character, followed
// by "…".
func Cut(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end] + cutMark
}
