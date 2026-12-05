package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// probeLog is a probe log around a hard loss at second 1000: ILM fails 1000-1061 and once more at 1080, the console
// 1000-1021, writes 1000-1065; the write of 995 was acknowledged but is lost, the one of 1001 timed out.
func probeLog() string {
	var b strings.Builder
	for at := 990; at <= 1100; at++ {
		ilm, console, write := 200, 200, 201
		if at >= 1000 && at <= 1061 || at == 1080 {
			ilm = 0
		}
		if at >= 1000 && at <= 1021 {
			console = 502
		}
		if at >= 1000 && at <= 1065 {
			write = 0
		}
		// Lines arrive as the answers do, not in the order the requests were sent.
		fmt.Fprintf(&b, "%d console %d\n%d ilm %d\n%d write %d probe-%d\n", at, console, at, ilm, at, write, at)
	}
	return b.String()
}

func TestProbeReport(t *testing.T) {
	samples, err := parseProbeLog(strings.NewReader(probeLog()))
	if err != nil {
		t.Fatal(err)
	}
	got := outages(samples, 1000, 0)
	want := map[string]outage{
		probeILM:     {BaselineTotal: 10, Longest: 62, Failing: 63, FirstBack: 62, Back: 81, Failed: true, Recovered: true},
		probeConsole: {BaselineTotal: 10, Longest: 22, Failing: 22, FirstBack: 22, Back: 22, Failed: true, Recovered: true},
		probeWrite:   {BaselineTotal: 10, Longest: 66, Failing: 66, FirstBack: 66, Back: 66, Failed: true, Recovered: true},
	}
	for target, w := range want {
		if got[target] != w {
			t.Errorf("%s: %+v, want %+v", target, got[target], w)
		}
	}
	var listed []string
	for at := 990; at <= 1100; at++ {
		if at != 995 && (at < 1000 || at > 1065) || at == 1001 {
			listed = append(listed, fmt.Sprintf("probe-%d", at))
		}
	}
	lost := lostWrites(samples, listed)
	if !slices.Equal(lost, []string{"probe-995"}) {
		t.Errorf("lost writes %v, want probe-995 only", lost)
	}
	var verdict error
	out := captureStdout(t, func() { verdict = probeVerdict(got, lost) })
	for _, line := range []string{
		"ilm: baseline 0 of 10 failing",
		"ilm: longest failing run 62s, failing 63s, first success 62s, back for good 81s after the event",
		"console: longest failing run 22s, failing 22s, first success 22s, back for good 22s after the event",
		"1 acknowledged write(s) lost",
	} {
		if !strings.Contains(out, line) {
			t.Errorf("report has no %q:\n%s", line, out)
		}
	}
	if verdict == nil || !strings.Contains(verdict.Error(), "ilm") || !strings.Contains(verdict.Error(), "write") ||
		strings.Contains(verdict.Error(), "console") || !strings.Contains(verdict.Error(), "lost") {
		t.Errorf("verdict = %v, want ILM and writes over 60 s and a lost write, the console within 30 s", verdict)
	}
}

func TestProbeReportWithinTheBar(t *testing.T) {
	log := "999 ilm 200\n999 console 200\n999 write 201 probe-999\n1000 ilm 0\n1000 console 0\n1000 write 0 probe-1000\n" +
		"1001 ilm 200\n1001 console 200\n1001 write 201 probe-1001\n"
	samples, err := parseProbeLog(strings.NewReader(log))
	if err != nil {
		t.Fatal(err)
	}
	got := outages(samples, 1000, 0)
	if got[probeILM] != (outage{BaselineTotal: 1, Longest: 1, Failing: 1, FirstBack: 1, Back: 1, Failed: true, Recovered: true}) {
		t.Errorf("ilm %+v, want one failing second", got[probeILM])
	}
	var verdict error
	_ = captureStdout(t, func() { verdict = probeVerdict(got, lostWrites(samples, []string{"probe-999", "probe-1001"})) })
	if verdict != nil {
		t.Errorf("verdict = %v, want within the bar", verdict)
	}
}

func TestProbeReportNeverBack(t *testing.T) {
	samples, err := parseProbeLog(strings.NewReader("999 ilm 200\n1000 ilm 0\n1001 ilm 0\n"))
	if err != nil {
		t.Fatal(err)
	}
	got := outages(samples, 1000, 0)[probeILM]
	if got.Recovered || got.Longest != 2 {
		t.Errorf("ilm %+v, want an outage of 2 s that never ended", got)
	}
	var verdict error
	out := captureStdout(t, func() { verdict = probeVerdict(map[string]outage{probeILM: got}, nil) })
	if verdict == nil || !strings.Contains(out, "not back at the end") {
		t.Errorf("verdict = %v, want a failure for an ILM that never answered again\n%s", verdict, out)
	}
}

func TestParseProbeLogRefusesAMalformedLine(t *testing.T) {
	if _, err := parseProbeLog(strings.NewReader("1000 ilm\n")); err == nil {
		t.Error("parseProbeLog accepted a line without a code")
	}
}

// flappingLog is ILM failing 1000-1039, answering once at 1040 and failing again 1041-1080, after a clean baseline.
func flappingLog() string {
	var b strings.Builder
	for at := 970; at <= 1090; at++ {
		code := 200
		if at >= 1000 && at <= 1080 && at != 1040 {
			code = 0
		}
		fmt.Fprintf(&b, "%d ilm %d\n", at, code)
	}
	return b.String()
}

func TestProbeReportJudgesTheTimeBackForGood(t *testing.T) {
	samples, err := parseProbeLog(strings.NewReader(flappingLog()))
	if err != nil {
		t.Fatal(err)
	}
	got := outages(samples, 1000, 0)[probeILM]
	if got.Longest != 40 || got.FirstBack != 40 || got.Back != 81 {
		t.Errorf("ilm %+v, want a longest run of 40 s, a first success at 40 s and back for good at 81 s", got)
	}
	var verdict error
	_ = captureStdout(t, func() { verdict = probeVerdict(map[string]outage{probeILM: got}, nil) })
	if verdict == nil || !strings.Contains(verdict.Error(), "ilm back after 81s") {
		t.Errorf("verdict = %v, want ILM over the bar although no run was longer than 60 s", verdict)
	}
}

func TestProbeReportRefusesANoisyBaseline(t *testing.T) {
	var b strings.Builder
	for at := 970; at <= 1010; at++ {
		code := 200
		if at == 975 || at == 985 {
			code = 0
		}
		fmt.Fprintf(&b, "%d ilm %d\n", at, code)
	}
	samples, err := parseProbeLog(strings.NewReader(b.String()))
	if err != nil {
		t.Fatal(err)
	}
	var verdict error
	_ = captureStdout(t, func() { verdict = probeVerdict(outages(samples, 1000, 0), nil) })
	if verdict == nil || !strings.Contains(verdict.Error(), "ilm baseline 2 of 30 failing") {
		t.Errorf("verdict = %v, want a baseline with 2 of 30 failing refused", verdict)
	}
}

// TestProbeBaselineStartsAfterThePlannedWork: failures during the switchover before --baseline-from are planned work,
// judged by the planned-work bar instead of the baseline; the clean baseline after it passes.
func TestProbeBaselineStartsAfterThePlannedWork(t *testing.T) {
	var b strings.Builder
	for at := 940; at <= 1010; at++ {
		code := 200
		if at >= 950 && at <= 957 || at >= 1000 && at <= 1004 {
			code = 0
		}
		fmt.Fprintf(&b, "%d ilm %d\n", at, code)
	}
	samples, err := parseProbeLog(strings.NewReader(b.String()))
	if err != nil {
		t.Fatal(err)
	}
	got := outages(samples, 1000, 970)[probeILM]
	if got.PlannedLongest != 8 || got.BaselineTotal != 30 || got.BaselineFailing != 0 || got.Back != 5 {
		t.Errorf("ilm %+v, want 8 s of planned work, a clean 30 s baseline and back after 5 s", got)
	}
	var verdict error
	out := captureStdout(t, func() { verdict = probeVerdict(map[string]outage{probeILM: got}, nil) })
	if verdict != nil || !strings.Contains(out, "planned work before the baseline, longest failing run 8s (bar 10s)") {
		t.Errorf("verdict = %v, want a pass that reports the planned work\n%s", verdict, out)
	}
	_ = captureStdout(t, func() { verdict = probeVerdict(outages(samples, 1000, 0), nil) })
	if verdict == nil {
		t.Error("the same log without --baseline-from passed, want its 8 failing seconds to fail the baseline")
	}
}

// TestProbeJudgesThePlannedWork: before --baseline-from, while the cluster grows, ILM's health and writes may fail for
// at most 10 s in a row; the console's failures there are reported only.
func TestProbeJudgesThePlannedWork(t *testing.T) {
	plannedLog := func(writeFailing int) string {
		var b strings.Builder
		for at := 900; at <= 1010; at++ {
			ilm, write, console := 200, 201, 200
			if at >= 920 && at < 930 {
				ilm = 502
			}
			if at >= 940 && at < 940+writeFailing {
				write = 401
			}
			if at >= 950 && at < 975 {
				console = 0
			}
			fmt.Fprintf(&b, "%d ilm %d\n%d write %d probe-%d\n%d console %d\n", at, ilm, at, write, at, at, console)
		}
		return b.String()
	}
	for _, tc := range []struct {
		writeFailing int
		over         bool
	}{{10, false}, {11, true}} {
		samples, err := parseProbeLog(strings.NewReader(plannedLog(tc.writeFailing)))
		if err != nil {
			t.Fatal(err)
		}
		var verdict error
		out := captureStdout(t, func() { verdict = probeVerdict(outages(samples, 1000, 980), nil) })
		if over := verdict != nil && strings.Contains(verdict.Error(), fmt.Sprintf("write failed %ds in a row during the planned work (bar 10s)", tc.writeFailing)); over != tc.over {
			t.Errorf("writes failing %ds: verdict = %v, want over the bar %v\n%s", tc.writeFailing, verdict, tc.over, out)
		}
		if verdict != nil && (strings.Contains(verdict.Error(), "ilm") || strings.Contains(verdict.Error(), "console")) {
			t.Errorf("writes failing %ds: verdict = %v, want ILM's 10 s within the bar and the console not judged", tc.writeFailing, verdict)
		}
		if !strings.Contains(out, "console: planned work before the baseline, longest failing run 25s (not judged)") {
			t.Errorf("writes failing %ds: report does not show the console's planned work as not judged:\n%s", tc.writeFailing, out)
		}
	}
}

// nodesLog is drive update's output for a rolling update started at 980: ilm2 is first seen at 1000 and done at
// 1040, ilm is first seen at 1050 and done at 1100.
const nodesLog = `drive: install the system bundle
drive: system update started at 980
drive: system from 0.0.0-test to 0.1.0 at step talos
drive: node ilm2 at step drain at 1000
drive: node ilm2 at step gate at 1010
drive: node ilm2 at step done at 1040
drive: waiting for the manager
drive: node ilm at step drain at 1050
drive: node ilm at step done at 1100
`

func TestNodeWindows(t *testing.T) {
	got, end, err := nodeWindows(strings.NewReader(nodesLog))
	if err != nil {
		t.Fatal(err)
	}
	want := []window{{"ilm2", 980, 1040}, {"ilm", 1041, 1100}}
	if !slices.Equal(got, want) || end != 1100 {
		t.Errorf("windows = %v, end %d, want the contiguous %v to the last node's done", got, end, want)
	}
	if _, end, err := nodeWindows(strings.NewReader(nodesLog + "drive: system update done at 1180\n")); err != nil || end != 1180 {
		t.Errorf("end %d, %v, want the update's done at 1180", end, err)
	}
	for log, reason := range map[string]string{
		"drive: system update started at 1\ndrive: node ilm at step drain at 5\n": "never reached done",
		"drive: system update started at 1\ndrive: system at step talos\n":        "no node step",
		"drive: node ilm at step done at 5\n":                                     "no update start",
	} {
		if _, _, err := nodeWindows(strings.NewReader(log)); err == nil || !strings.Contains(err.Error(), reason) {
			t.Errorf("nodeWindows(%q) = %v, want an error naming %q", log, err, reason)
		}
	}
}

func TestWindowVerdict(t *testing.T) {
	samples, err := parseProbeLog(strings.NewReader(probeLog()))
	if err != nil {
		t.Fatal(err)
	}
	windows, end, err := nodeWindows(strings.NewReader(nodesLog))
	if err != nil {
		t.Fatal(err)
	}
	var verdict error
	out := captureStdout(t, func() { verdict = windowVerdict(samples, windows, end) })
	for _, want := range []string{
		"probe ilm: node ilm2, 60s, failing 41s, longest failing run 41s",
		"probe ilm: node ilm, 59s, failing 22s, longest failing run 21s",
		"probe console: whole update, 120s, longest failing run 22s (bar 30s)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("windowVerdict printed no %q:\n%s", want, out)
		}
	}
	if verdict == nil {
		t.Fatal("windows with 41 s of ILM failures passed")
	}
	for _, want := range []string{"ilm failed 41s while node ilm2", "write failed 41s while node ilm2"} {
		if !strings.Contains(verdict.Error(), want) {
			t.Errorf("verdict %q does not name %q", verdict, want)
		}
	}
	for _, unwanted := range []string{"console", "while node ilm "} {
		if strings.Contains(verdict.Error(), unwanted) {
			t.Errorf("verdict %q names %q, which is within its bar", verdict, unwanted)
		}
	}
}

// TestWindowVerdictJudgesBetweenNodes fails ILM failures between one node's done and the next node's first step,
// which the next node's window covers.
func TestWindowVerdictJudgesBetweenNodes(t *testing.T) {
	samples, err := parseProbeLog(strings.NewReader(probeLog()))
	if err != nil {
		t.Fatal(err)
	}
	log := "drive: system update started at 990\ndrive: node ilm2 at step done at 995\n" +
		"drive: node ilm at step drain at 1070\ndrive: node ilm at step done at 1100\n"
	windows, end, err := nodeWindows(strings.NewReader(log))
	if err != nil {
		t.Fatal(err)
	}
	var verdict error
	_ = captureStdout(t, func() { verdict = windowVerdict(samples, windows, end) })
	if verdict == nil || !strings.Contains(verdict.Error(), "ilm failed 63s while node ilm ") {
		t.Errorf("verdict = %v, want ILM's 63 s before and in ilm's steps judged against ilm", verdict)
	}
}

// TestWindowVerdictJudgesTheConsoleOverTheUpdate fails a console gap of 35 s across two nodes' windows, though each
// window holds less than 30 s of it.
func TestWindowVerdictJudgesTheConsoleOverTheUpdate(t *testing.T) {
	var b strings.Builder
	for at := 1000; at <= 1100; at++ {
		console := 200
		if at >= 1041 && at <= 1075 {
			console = 0
		}
		fmt.Fprintf(&b, "%d console %d\n%d ilm 200\n%d write 201 probe-%d\n", at, console, at, at, at)
	}
	samples, err := parseProbeLog(strings.NewReader(b.String()))
	if err != nil {
		t.Fatal(err)
	}
	windows := []window{{"ilm2", 1000, 1060}, {"ilm", 1061, 1100}}
	var verdict error
	out := captureStdout(t, func() { verdict = windowVerdict(samples, windows, 1100) })
	if !strings.Contains(out, "probe console: node ilm2, 60s, failing 20s, longest failing run 20s") {
		t.Errorf("windowVerdict printed no console part of ilm2's window:\n%s", out)
	}
	if verdict == nil || verdict.Error() != "console failed 35s in a row during the update (bar 30s)" {
		t.Errorf("verdict = %v, want the console's 35 s gap over the update", verdict)
	}
}

// TestWindowVerdictJudgesTheConsoleToTheUpdatesEnd fails a console gap of 35 s after the last node's done, while the
// update moves Kubernetes and the add-ons.
func TestWindowVerdictJudgesTheConsoleToTheUpdatesEnd(t *testing.T) {
	var b strings.Builder
	for at := 1000; at <= 1150; at++ {
		console := 200
		if at >= 1110 && at <= 1144 {
			console = 0
		}
		fmt.Fprintf(&b, "%d console %d\n%d ilm 200\n%d write 201 probe-%d\n", at, console, at, at, at)
	}
	samples, err := parseProbeLog(strings.NewReader(b.String()))
	if err != nil {
		t.Fatal(err)
	}
	windows := []window{{"ilm2", 1000, 1060}, {"ilm", 1061, 1100}}
	var verdict error
	_ = captureStdout(t, func() { verdict = windowVerdict(samples, windows, 1150) })
	if verdict == nil || verdict.Error() != "console failed 35s in a row during the update (bar 30s)" {
		t.Errorf("verdict = %v, want the console's 35 s gap before the update's end", verdict)
	}
}

// TestWindowFailuresAcrossMissingSamples keeps a run of failures going over seconds without a sample, as when the
// probe's ticker drifts, until an answered request.
func TestWindowFailuresAcrossMissingSamples(t *testing.T) {
	samples, err := parseProbeLog(strings.NewReader("1000 console 0\n1002 console 0\n1002 console 0\n1005 console 0\n" +
		"1006 console 200\n1007 console 0\n"))
	if err != nil {
		t.Fatal(err)
	}
	failing, longest := windowFailures(samples, probeConsole, window{node: "ilm", from: 1000, to: 1010})
	if failing != 10 || longest != 6 {
		t.Errorf("failing %d, longest %d, want 10 failing seconds, the longest run 6 s", failing, longest)
	}
}

// TestWindowFailuresRunEnds measures a run of failures until the answered sample that ends it, or the window's end
// while none did, not only up to its last failing sample, clips a run in progress to the window's start, and counts
// the failing seconds of every run, however few samples caught it.
func TestWindowFailuresRunEnds(t *testing.T) {
	for _, tc := range []struct {
		name             string
		log              string
		from, to         int64
		failing, longest int64
	}{
		{"answered later", "1000 console 0\n1005 console 0\n1040 console 200\n", 1000, 1100, 40, 40},
		{"unanswered to the window's end", "1000 console 0\n", 1000, 1010, 11, 11},
		{"answered next second", "1000 console 0\n1001 console 200\n", 1000, 1010, 1, 1},
		{"failing when the window opens", "1030 console 0\n1080 console 200\n", 1041, 1100, 39, 39},
		{"answered before the window opens", "1030 console 0\n1035 console 200\n", 1041, 1100, 0, 0},
		{"sparse outages", "1000 console 0\n1006 console 200\n1012 console 0\n1018 console 200\n1024 console 0\n" +
			"1030 console 200\n1036 console 0\n1042 console 200\n1048 console 0\n1054 console 200\n1060 console 0\n" +
			"1066 console 200\n", 1000, 1100, 36, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			samples, err := parseProbeLog(strings.NewReader(tc.log))
			if err != nil {
				t.Fatal(err)
			}
			failing, longest := windowFailures(samples, probeConsole, window{node: "ilm", from: tc.from, to: tc.to})
			if failing != tc.failing || longest != tc.longest {
				t.Errorf("failing %d, longest %d, want %d and %d", failing, longest, tc.failing, tc.longest)
			}
		})
	}
}
