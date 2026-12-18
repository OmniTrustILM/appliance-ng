package diagnostics

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/OmniTrustILM/appliance-ng/internal/support"
)

// logKube serves the log of pod p in namespace ns, and records the query of each request.
func logKube(t *testing.T, body []byte, queries *[]url.Values) kubernetes.Interface {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/namespaces/ns/pods/p/log" {
			http.NotFound(w, r)
			return
		}
		if queries != nil {
			*queries = append(*queries, r.URL.Query())
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	kube, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return kube
}

func TestReadLogTailsTheLines(t *testing.T) {
	body := "2026-12-17T14:00:01.000000001Z one\n2026-12-17T14:00:02Z two\n2026-12-17T14:00:03Z three\n"
	var queries []url.Values
	kube := logKube(t, []byte(body), &queries)
	log, err := ReadLog(context.Background(), kube, LogRequest{Namespace: "ns", Pod: "p", Container: "app", Previous: true, Lines: 2}, support.NewScrubber(nil))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(log.Lines, "|") != "two|three" || !log.Truncated {
		t.Errorf("lines = %q, truncated %v", log.Lines, log.Truncated)
	}
	if log.Since == nil || !log.Since.Equal(time.Date(2026, 12, 17, 14, 0, 2, 0, time.UTC)) {
		t.Errorf("since = %v", log.Since)
	}
	if log.Pod != "p" || log.Container != "app" || !log.Previous {
		t.Errorf("log = %+v", log)
	}
	q := queries[0]
	if q.Get("tailLines") != strconv.Itoa(LogTailLines) || q.Has("limitBytes") || q.Get("timestamps") != "true" ||
		q.Get("container") != "app" || q.Get("previous") != "true" {
		t.Errorf("query = %v", q)
	}

	whole, err := ReadLog(context.Background(), kube, LogRequest{Namespace: "ns", Pod: "p", Container: "app", Lines: 3}, support.NewScrubber(nil))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(whole.Lines, "|") != "one|two|three" || whole.Truncated {
		t.Errorf("lines = %q, truncated %v", whole.Lines, whole.Truncated)
	}
}

func TestReadLogKeepsLinesWithoutTimestamp(t *testing.T) {
	kube := logKube(t, []byte("no timestamp here\n\n"), nil)
	log, err := ReadLog(context.Background(), kube, LogRequest{Namespace: "ns", Pod: "p", Container: "app", Lines: 10}, support.NewScrubber(nil))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(log.Lines, "|") != "no timestamp here|" || log.Since != nil || log.Truncated {
		t.Errorf("log = %+v", log)
	}
}

func TestLogTailCutsLongLines(t *testing.T) {
	// Invalid UTF-8 with no newline, as a binary log would send it.
	binary := bytes.Repeat([]byte{'a', 0xff, 0xfe}, 1<<20/3)
	for name, tt := range map[string]struct {
		body  []byte
		lines int
	}{
		// A single line of 1 MB: only its cut end fits, and that is dropped.
		"one line of 1 MB": {append([]byte("2026-12-17T14:00:01Z "), binary...), 0},
		// A line that fits in what is read is shown up to MaxLineBytes.
		"a long line after it": {append(append(append([]byte("2026-12-17T14:00:01Z "), binary...),
			"\n2026-12-17T14:00:02Z INFO "...), binary[:LogLimitBytes/2]...), 1},
	} {
		t.Run(name, func(t *testing.T) {
			kube := logKube(t, tt.body, nil)
			log, err := ReadLog(context.Background(), kube, LogRequest{Namespace: "ns", Pod: "p", Container: "app", Lines: DefaultLogLines}, support.NewScrubber(nil))
			if err != nil {
				t.Fatal(err)
			}
			if !log.Truncated || len(log.Lines) != tt.lines {
				t.Fatalf("%d lines, truncated %v", len(log.Lines), log.Truncated)
			}
			for _, line := range log.Lines {
				if len(line) > MaxLineBytes+len("…") || !strings.HasSuffix(line, "…") || !utf8.ValidString(line) {
					t.Errorf("line of %d bytes, valid %v", len(line), utf8.ValidString(line))
				}
			}
			out, err := json.Marshal(log)
			if err != nil || !json.Valid(out) {
				t.Errorf("json: %v", err)
			}
		})
	}
}

// A line over MaxLineBytes is cut, and the log tells that something was left out.
func TestReadLogTellsALineWasCut(t *testing.T) {
	body := "2026-12-17T14:00:01Z short\n2026-12-17T14:00:02Z " + strings.Repeat("l", MaxLineBytes+1) + "\n"
	kube := logKube(t, []byte(body), nil)
	log, err := ReadLog(context.Background(), kube, LogRequest{Namespace: "ns", Pod: "p", Container: "app", Lines: 10}, support.NewScrubber(nil))
	if err != nil {
		t.Fatal(err)
	}
	if len(log.Lines) != 2 || !strings.HasSuffix(log.Lines[1], "…") || !log.Truncated {
		t.Errorf("%d lines, truncated %v", len(log.Lines), log.Truncated)
	}
}

// A log the API server tailed at LogTailLines may start inside a value whose key was not sent: the lines that may go
// on with that value are dropped, as when the log was cut at LogLimitBytes.
func TestReadLogDropsTheStartOfATailedLog(t *testing.T) {
	body := strings.Repeat("2026-12-17T14:00:00Z  pw\n", LogTailLines)
	if len(body) > LogLimitBytes {
		t.Fatalf("the log of %d bytes is cut", len(body))
	}
	kube := logKube(t, []byte(body), nil)
	log, err := ReadLog(context.Background(), kube, LogRequest{Namespace: "ns", Pod: "p", Container: "app", Lines: MaxLogLines}, support.NewScrubber(nil))
	if err != nil {
		t.Fatal(err)
	}
	if len(log.Lines) != 0 || !log.Truncated {
		t.Errorf("%d lines, truncated %v", len(log.Lines), log.Truncated)
	}
}

func TestReadLogKeepsTheNewestBytes(t *testing.T) {
	body := []byte("2026-12-17T14:00:00Z first\n")
	for range LogLimitBytes / 1024 * 2 {
		body = append(body, "2026-12-17T14:00:01Z INFO "+strings.Repeat("f", 1000)+"\n"...)
	}
	body = append(body, "2026-12-17T14:00:02Z INFO last\n"...)
	kube := logKube(t, body, nil)
	log, err := ReadLog(context.Background(), kube, LogRequest{Namespace: "ns", Pod: "p", Container: "app", Lines: MaxLogLines}, support.NewScrubber(nil))
	if err != nil {
		t.Fatal(err)
	}
	if !log.Truncated || len(log.Lines) == 0 || log.Lines[len(log.Lines)-1] != "INFO last" {
		t.Fatalf("%d lines, truncated %v", len(log.Lines), log.Truncated)
	}
	if slices.Contains(log.Lines, "first") || log.Since == nil || !log.Since.Equal(time.Date(2026, 12, 17, 14, 0, 1, 0, time.UTC)) {
		t.Errorf("the oldest line is kept or since is %v", log.Since)
	}
}

func TestReadLogScrubs(t *testing.T) {
	secret := "s3cr3t-value-of-the-db"
	body := "2026-12-17T14:00:01Z connecting with " + secret + "\n2026-12-17T14:00:02Z password=hunter2\n"
	kube := logKube(t, []byte(body), nil)
	log, err := ReadLog(context.Background(), kube, LogRequest{Namespace: "ns", Pod: "p", Container: "app", Lines: 10}, support.NewScrubber([][]byte{[]byte(secret)}))
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(log.Lines, "\n")
	if strings.Contains(joined, secret) || strings.Contains(joined, "hunter2") || len(log.Lines) != 2 {
		t.Errorf("lines = %q", log.Lines)
	}
}

func TestReadLogFails(t *testing.T) {
	kube := logKube(t, nil, nil)
	if _, err := ReadLog(context.Background(), kube, LogRequest{Namespace: "ns", Pod: "missing", Container: "app", Lines: 10}, support.NewScrubber(nil)); err == nil {
		t.Error("the log of a missing pod was read")
	}
}

func TestReadLogDropsTheLineWhoseStartWasCut(t *testing.T) {
	body := append(bytes.Repeat([]byte("x"), LogLimitBytes), "password=hunter2\nINFO last\n"...)
	kube := logKube(t, body, nil)
	log, err := ReadLog(context.Background(), kube, LogRequest{Namespace: "ns", Pod: "p", Container: "app", Lines: 10}, support.NewScrubber(nil))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(log.Lines, "|") != "INFO last" || !log.Truncated || log.Since != nil {
		t.Errorf("log = %+v", log)
	}
}

func TestReadLogScrubsAValueWhoseKeyIsBeforeTheLinesShown(t *testing.T) {
	var body bytes.Buffer
	body.WriteString(strings.Repeat("2026-12-17T14:00:00Z "+strings.Repeat("y", 99)+"\n", 100))
	body.WriteString("2026-12-17T14:00:01Z {\"credentials\": [\n")
	body.WriteString(strings.Repeat("2026-12-17T14:00:01Z \"ARRAYSECRET\",\n", 300))
	body.WriteString("2026-12-17T14:00:01Z \"LAST\"],\n2026-12-17T14:00:01Z \"user\": \"admin\"}\n")
	body.WriteString(strings.Repeat("2026-12-17T14:00:02Z "+strings.Repeat("z", 99)+"\n", 50))
	kube := logKube(t, body.Bytes(), nil)
	log, err := ReadLog(context.Background(), kube, LogRequest{Namespace: "ns", Pod: "p", Container: "app", Lines: DefaultLogLines}, support.NewScrubber(nil))
	if err != nil {
		t.Fatal(err)
	}
	// The newest DefaultLogLines lines start inside the array; scrubbed, the array is one redacted line.
	if len(log.Lines) == 0 || !strings.HasPrefix(log.Lines[len(log.Lines)-1], "zzz") || log.Since != nil {
		t.Fatalf("%d lines, since %v", len(log.Lines), log.Since)
	}
	if joined := strings.Join(log.Lines, "\n"); strings.Contains(joined, "ARRAYSECRET") || strings.Contains(joined, "LAST") {
		t.Errorf("the log keeps an item of an array whose key is before the lines shown")
	}
}

func TestReadLogDropsTheLinesOfAValueWhoseKeyWasCut(t *testing.T) {
	var body bytes.Buffer
	body.WriteString("2026-12-17T14:00:00Z password: |\n")
	for body.Len() < LogLimitBytes+100 {
		body.WriteString("2026-12-17T14:00:00Z   BLOCKSECRET\n")
	}
	body.WriteString("2026-12-17T14:00:00Z \n2026-12-17T14:00:00Z   # comment\n2026-12-17T14:00:00Z - item\n")
	body.WriteString("2026-12-17T14:00:01Z INFO user: admin\n2026-12-17T14:00:02Z   indented kept\n")
	kube := logKube(t, body.Bytes(), nil)
	log, err := ReadLog(context.Background(), kube, LogRequest{Namespace: "ns", Pod: "p", Container: "app", Lines: 10}, support.NewScrubber(nil))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(log.Lines, "|") != "INFO user: admin|  indented kept" || !log.Truncated {
		t.Errorf("lines = %q, truncated %v", log.Lines, log.Truncated)
	}
	if log.Since == nil || !log.Since.Equal(time.Date(2026, 12, 17, 14, 0, 1, 0, time.UTC)) {
		t.Errorf("since = %v, want the time of the first line kept", log.Since)
	}
}

func TestReadLogDropsTheItemsOfAnArrayWhoseKeyWasCut(t *testing.T) {
	var body bytes.Buffer
	body.WriteString("2026-12-17T14:00:00Z {\"credentials\": [\n")
	for body.Len() < LogLimitBytes+100 {
		body.WriteString("2026-12-17T14:00:00Z \"ARRAYSECRET\",\n")
	}
	body.WriteString("2026-12-17T14:00:00Z \"OTHER\",\n2026-12-17T14:00:00Z {\"value\": \"NESTEDSECRET\"},\n")
	body.WriteString("2026-12-17T14:00:00Z [\"NESTEDSECRET\"]\n2026-12-17T14:00:00Z ],\n2026-12-17T14:00:00Z \"user\": \"admin\"}\n")
	body.WriteString("2026-12-17T14:00:01Z {\"level\": \"info\", \"msg\": \"started\"}\n2026-12-17T14:00:02Z next kept\n")
	kube := logKube(t, body.Bytes(), nil)
	log, err := ReadLog(context.Background(), kube, LogRequest{Namespace: "ns", Pod: "p", Container: "app", Lines: 10}, support.NewScrubber(nil))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(log.Lines, "|") != `{"level": "info", "msg": "started"}|next kept` || !log.Truncated {
		t.Errorf("lines = %q, truncated %v", log.Lines, log.Truncated)
	}
	if log.Since == nil || !log.Since.Equal(time.Date(2026, 12, 17, 14, 0, 1, 0, time.UTC)) {
		t.Errorf("since = %v, want the time of the first line kept", log.Since)
	}
}
