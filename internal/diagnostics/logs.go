package diagnostics

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/OmniTrustILM/appliance-ng/internal/support"
)

// Log is the newest lines of a container's log, scrubbed.
type Log struct {
	Pod       string   `json:"pod"`
	Container string   `json:"container"`
	Previous  bool     `json:"previous"`
	Lines     []string `json:"lines"`
	Truncated bool     `json:"truncated"`
	// Since is the time of the oldest line shown, when known.
	Since *time.Time `json:"since,omitempty"`
}

// LogRequest names the log of a container to read: the current one or, with Previous, the one of its previous run,
// and the number of its newest lines.
type LogRequest struct {
	Namespace, Pod, Container string
	Previous                  bool
	Lines                     int
}

// ReadLog returns the newest lines of the current or previous log of a container, scrubbed as one text so that a
// value whose key lies before the shown lines is still found. Lines are cut at MaxLineBytes; Truncated tells whether
// anything was left out, a line's end included.
func ReadLog(ctx context.Context, kube kubernetes.Interface, req LogRequest, s *support.Scrubber) (Log, error) {
	tail := int64(LogTailLines)
	opts := &corev1.PodLogOptions{Container: req.Container, Previous: req.Previous, Timestamps: true, TailLines: &tail}
	data, cut, err := support.ReadLogTail(ctx, kube, req.Namespace, req.Pod, opts, LogLimitBytes)
	if err != nil {
		return Log{}, fmt.Errorf("read the log of %s/%s: %w", req.Pod, req.Container, err)
	}
	log := Log{Pod: req.Pod, Container: req.Container, Previous: req.Previous, Lines: []string{}, Truncated: cut}
	if len(data) == 0 {
		return log, nil
	}
	raw := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	times := make([]*time.Time, len(raw))
	for i, line := range raw {
		times[i], raw[i] = splitTimestamp(line)
	}
	if cut || len(raw) >= LogTailLines {
		// The first line lost its start, or the lines before it were not sent, and with them what tells the scrubber
		// that a secret follows; the lines after it may go on with the value of a key that was cut away.
		kept := strings.Count(string(support.DropPartialFirstLine([]byte(strings.Join(raw, "\n")+"\n"))), "\n")
		raw, times, log.Truncated = raw[len(raw)-kept:], times[len(times)-kept:], true
	}
	scrubbed, _ := s.Scrub([]byte(strings.Join(raw, "\n")))
	window := strings.Split(string(scrubbed), "\n")
	if len(raw) == 0 {
		window = nil
	}
	log.Truncated = log.Truncated || len(window) > req.Lines
	first := max(len(window)-req.Lines, 0)
	if len(window) == len(raw) && first < len(raw) {
		// A redacted value that spanned lines leaves the lines and their times unaligned: then the time stays unknown.
		log.Since = times[first]
	}
	for _, line := range window[first:] {
		line = strings.ToValidUTF8(line, "\uFFFD")
		log.Truncated = log.Truncated || len(line) > MaxLineBytes
		log.Lines = append(log.Lines, Cut(line, MaxLineBytes))
	}
	return log, nil
}

// splitTimestamp splits the timestamp the kubelet puts before a line from it.
func splitTimestamp(line string) (*time.Time, string) {
	stamp, text, ok := strings.Cut(line, " ")
	if !ok {
		return nil, line
	}
	t, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		return nil, line
	}
	return &t, text
}
