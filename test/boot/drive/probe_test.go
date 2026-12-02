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
