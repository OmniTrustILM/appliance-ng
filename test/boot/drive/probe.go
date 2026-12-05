package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	cmdProbe = "probe"
	// The probe's targets: ILM's health and a write to ILM through the cluster address, and the console's health
	// through the console address.
	probeILM     = "ilm"
	probeWrite   = "write"
	probeConsole = "console"
	// probeTimeout bounds one probe request; ILM answers a new TLS connection with a client certificate in 1-3 s.
	probeTimeout = 5 * time.Second
	// baselineFailureLimit is the share of failing requests before the event above which the probe measured nothing.
	baselineFailureLimit = 0.05
	probeLogName         = "probe.log"
	probePIDName         = "probe.pid"
	healthPath           = "/api/v1/health"
	// probeStagger delays the write after ILM's health check in each second: QEMU's user network, which forwards the
	// host ports, resets one of two connections opened at the same moment to one forwarded port.
	probeStagger = 500 * time.Millisecond
	// writePrefix names the ILM groups the probe creates, one per second.
	writePrefix = "probe-"
)

// The hard-loss bar: ILM back within 60 s, the console within 30 s.
var probeBars = map[string]int64{probeILM: 60, probeWrite: 60, probeConsole: 30}

// nodeBars is the planned-work bar of a rolling update: ILM and writes failing at most 30 s in all within each node's
// window, and the console never failing longer than 30 s in a row, as at a leader change.
var nodeBars = map[string]int64{probeILM: 30, probeWrite: 30, probeConsole: 30}

// plannedBars is the planned-work bar, before the baseline: no run of failed ILM requests longer than 10 s. The
// console's is not judged.
var plannedBars = map[string]int64{probeILM: 10, probeWrite: 10}

// probeCommand runs drive probe start|stop|report.
func probeCommand(ctx context.Context, o options) error {
	switch o.action {
	case "start":
		return probeStart(ctx, o)
	case "stop":
		return probeStop(o)
	}
	return probeReport(ctx, o)
}

// probeStart probes once a second until it is stopped: ILM's health and a new ILM group through the ILM at o.uiURL,
// reached at o.uiAddr with the administrator credential, and the console's /healthz at o.url. Each request runs on its
// own, so that one that hangs does not delay the next. Every answer is a line of probe.log in o.dir.
func probeStart(ctx context.Context, o options) error {
	cert, _, err := readCredential(o)
	if err != nil {
		return err
	}
	c, err := managerClient(ctx, o)
	if err != nil {
		return err
	}
	root, _, err := c.fetchRootCA(ctx)
	if err != nil {
		return err
	}
	roots := x509.NewCertPool()
	roots.AddCert(root)
	u, err := url.Parse(o.uiURL)
	if err != nil {
		return fmt.Errorf("--ui-url: %w", err)
	}
	ui := probeClient(&tls.Config{RootCAs: roots, ServerName: u.Hostname(), Certificates: []tls.Certificate{cert}}, o.uiAddr)
	console := probeClient(&tls.Config{RootCAs: roots, ServerName: o.hostName}, "")
	f, err := os.OpenFile(filepath.Join(o.dir, probeLogName), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if err := os.WriteFile(filepath.Join(o.dir, probePIDName), []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, os.Interrupt)
	defer stop()
	var mu sync.Mutex
	var running sync.WaitGroup
	record := func(at int64, target string, code int, extra string) {
		mu.Lock()
		defer mu.Unlock()
		_, _ = fmt.Fprintln(f, strings.TrimSpace(fmt.Sprintf("%d %s %d %s", at, target, code, extra)))
	}
	step("probing once a second")
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		at := time.Now().Unix()
		group := writePrefix + strconv.FormatInt(at, 10)
		running.Add(3)
		go func() { defer running.Done(); record(at, probeILM, probeGet(ui, o.uiURL+healthPath), "") }()
		go func() { defer running.Done(); record(at, probeConsole, probeGet(console, o.url+"/healthz"), "") }()
		go func() {
			defer running.Done()
			time.Sleep(probeStagger)
			record(at, probeWrite, probeCreate(ui, o.uiURL, group), group)
		}()
		select {
		case <-ctx.Done():
			running.Wait()
			step("probe stopped")
			return nil
		case <-tick.C:
		}
	}
}

// probeClient sends each request on a new connection, to addr when it is set, and gives up after probeTimeout.
func probeClient(cfg *tls.Config, addr string) *http.Client {
	cfg.MinVersion = tls.VersionTLS12
	dialer := &net.Dialer{Timeout: probeTimeout}
	return &http.Client{Timeout: probeTimeout, Transport: &http.Transport{
		DisableKeepAlives: true, TLSClientConfig: cfg,
		DialContext: func(ctx context.Context, network, target string) (net.Conn, error) {
			if addr != "" {
				target = addr
			}
			return dialer.DialContext(ctx, network, target)
		},
	}}
}

// probeGet returns the status of a GET of target, 0 without an answer.
func probeGet(hc *http.Client, target string) int {
	code, _, _ := ilmRequest(context.Background(), hc, http.MethodGet, target, "", nil)
	return code
}

// probeCreate creates the ILM group name and returns the status, 0 without an answer.
func probeCreate(hc *http.Client, base, name string) int {
	body := map[string]string{"name": name, "description": "written by the boot test's probe"}
	code, _, _ := ilmRequest(context.Background(), hc, http.MethodPost, base+groupsPath, "application/json", body)
	return code
}

// probeStop stops the probe that runs in o.dir and waits until it has ended.
func probeStop(o options) error {
	pidFile := filepath.Join(o.dir, probePIDName)
	data, err := os.ReadFile(pidFile)
	if err != nil {
		return err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return fmt.Errorf("%s holds no process ID", pidFile)
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	if err := p.Signal(syscall.SIGTERM); err != nil {
		return fmt.Errorf("stop the probe: %w", err)
	}
	for range 50 {
		if p.Signal(syscall.Signal(0)) != nil {
			step("probe stopped")
			return os.Remove(pidFile)
		}
		time.Sleep(100 * time.Millisecond)
	}
	return errors.New("the probe did not stop")
}

// probeReport reads the probe log in o.dir, reports each target's planned work before o.baselineFrom, its outage after
// the event at o.event and the acknowledged writes ILM does not list, and fails when they are outside the bars.
func probeReport(ctx context.Context, o options) error {
	f, err := os.Open(filepath.Join(o.dir, probeLogName))
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	samples, err := parseProbeLog(f)
	if err != nil {
		return err
	}
	cert, _, err := readCredential(o)
	if err != nil {
		return err
	}
	c, err := managerClient(ctx, o)
	if err != nil {
		return err
	}
	ui, err := uiClient(ctx, c, o, cert)
	if err != nil {
		return err
	}
	var listed []string
	if err := waitFor(ctx, func() error {
		var err error
		listed, err = listGroups(ctx, ui, o.uiURL)
		return err
	}); err != nil {
		return err
	}
	err = probeVerdict(outages(samples, o.event, o.baselineFrom), lostWrites(samples, listed))
	if o.nodesLog == "" {
		return err
	}
	nf, werr := os.Open(o.nodesLog)
	if werr != nil {
		return errors.Join(err, werr)
	}
	defer func() { _ = nf.Close() }()
	windows, end, werr := nodeWindows(nf)
	if werr == nil {
		werr = windowVerdict(samples, windows, end)
	}
	return errors.Join(err, werr)
}

// window is the part of a rolling update a node is judged by, in Unix seconds: from the second after the previous
// node's done, or the update's start for the first node, to the node's done.
type window struct {
	node     string
	from, to int64
}

// nodeWindows reads the update's start and the node steps drive update printed into contiguous windows, one for each
// node in the order the nodes were done, and the second the update was seen done at, the last node's done without
// it. A node that never reached done fails.
func nodeWindows(r io.Reader) ([]window, int64, error) {
	l := stepLog{start: -1, end: -1}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		l.add(sc.Text())
	}
	if err := sc.Err(); err != nil {
		return nil, 0, err
	}
	switch {
	case l.start < 0:
		return nil, 0, errors.New("the nodes log holds no update start")
	case len(l.started) == 0:
		return nil, 0, errors.New("the nodes log holds no node step")
	}
	for _, node := range l.started {
		if !slices.ContainsFunc(l.windows, func(w window) bool { return w.node == node }) {
			return nil, 0, fmt.Errorf("node %s never reached done", node)
		}
	}
	windows := l.windows
	for i := range windows {
		windows[i].from = l.start
		if i > 0 {
			windows[i].from = windows[i-1].to + 1
		}
	}
	return windows, max(l.end, windows[len(windows)-1].to), nil
}

// stepLog is what drive update printed of a system update: its start and end, the nodes in the order they started,
// and the windows of the nodes done, in the order they were, each up to its done.
type stepLog struct {
	start, end int64
	started    []string
	windows    []window
}

// add reads one line of drive update's output.
func (l *stepLog) add(line string) {
	var node, step string
	var at int64
	if n, _ := fmt.Sscanf(line, updateStartFormat, &at); n == 1 {
		l.start = at
		return
	}
	if n, _ := fmt.Sscanf(line, updateEndFormat, &at); n == 1 {
		l.end = at
		return
	}
	if n, _ := fmt.Sscanf(line, nodeStepFormat, &node, &step, &at); n != 3 {
		return
	}
	if !slices.Contains(l.started, node) {
		l.started = append(l.started, node)
	}
	if step == stepDone && !slices.ContainsFunc(l.windows, func(w window) bool { return w.node == node }) {
		l.windows = append(l.windows, window{node: node, to: at})
	}
}

// windowVerdict prints, for each node's window, every target's failing seconds and longest failing run, and fails for
// ILM or a write failing longer in all than its bar in nodeBars; it fails too for the console failing longer in a row
// than its bar anywhere from the first window's start to end, the end of the update past the nodes' windows.
func windowVerdict(samples []sample, windows []window, end int64) error {
	var over []string
	for _, w := range windows {
		for _, target := range []string{probeILM, probeWrite, probeConsole} {
			failing, longest := windowFailures(samples, target, w)
			fmt.Printf("drive: probe %s: node %s, %ds, failing %ds, longest failing run %ds\n", target, w.node,
				w.to-w.from, failing, longest)
			if target != probeConsole && failing > nodeBars[target] {
				over = append(over, fmt.Sprintf("%s failed %ds while node %s was updated (bar %ds)",
					target, failing, w.node, nodeBars[target]))
			}
		}
	}
	update := window{node: "update", from: windows[0].from, to: end}
	_, longest := windowFailures(samples, probeConsole, update)
	fmt.Printf("drive: probe %s: whole update, %ds, longest failing run %ds (bar %ds)\n", probeConsole,
		update.to-update.from, longest, nodeBars[probeConsole])
	if longest > nodeBars[probeConsole] {
		over = append(over, fmt.Sprintf("%s failed %ds in a row during the update (bar %ds)", probeConsole, longest,
			nodeBars[probeConsole]))
	}
	if len(over) > 0 {
		return errors.New(strings.Join(over, "; "))
	}
	return nil
}

// windowFailures is the number of failing seconds of target in w, the length of all its runs of failure, and its
// longest run: a run lasts from its first failing sample until the next answered one, or the end of w while none
// answered, whatever seconds no sample was taken at. A run already failing when w opens counts from w's start.
func windowFailures(samples []sample, target string, w window) (failing, longest int64) {
	runStart := int64(-1)
	for _, s := range samples {
		if s.target != target || s.at > w.to {
			continue
		}
		if s.at < w.from {
			runStart = failingSince(s, w.from)
			continue
		}
		if s.ok() {
			if runStart >= 0 {
				failing, longest = failing+s.at-runStart, max(longest, s.at-runStart)
			}
			runStart = -1
			continue
		}
		if runStart < 0 {
			runStart = s.at
		}
	}
	if runStart >= 0 {
		failing, longest = failing+w.to-runStart+1, max(longest, w.to-runStart+1)
	}
	return failing, longest
}

// failingSince is where a run of failure in progress before from starts in a window opening at from: from itself
// after a failing sample, none after an answered one.
func failingSince(s sample, from int64) int64 {
	if s.ok() {
		return -1
	}
	return from
}

// sample is one probe request: when it was sent, its target, its status (0 without an answer) and, for a write, the
// group it created.
type sample struct {
	at     int64
	target string
	code   int
	group  string
}

func (s sample) ok() bool { return s.code >= 200 && s.code <= 299 }

// parseProbeLog reads the lines "<unix second> <target> <status> [<group>]" of a probe log, sorted by second.
func parseProbeLog(r io.Reader) ([]sample, error) {
	var samples []sample
	sc := bufio.NewScanner(r)
	for line := 1; sc.Scan(); line++ {
		f := strings.Fields(sc.Text())
		if len(f) < 3 {
			return nil, fmt.Errorf("probe log line %d is not <second> <target> <status>", line)
		}
		at, err := strconv.ParseInt(f[0], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("probe log line %d: %w", line, err)
		}
		code, err := strconv.Atoi(f[2])
		if err != nil {
			return nil, fmt.Errorf("probe log line %d: %w", line, err)
		}
		s := sample{at: at, target: f[1], code: code}
		if len(f) > 3 {
			s.group = f[3]
		}
		samples = append(samples, s)
	}
	slices.SortStableFunc(samples, func(a, b sample) int { return int(a.at - b.at) })
	return samples, sc.Err()
}

// outage is what a target went through: before the baseline, the longest failing run of the planned work it spans;
// from the baseline to the event, its requests and failures; from the event on, the
// longest run of failing seconds, all failing seconds, the seconds to the first answer after its first failure and
// the seconds to the end of its last failing run, from which on it stayed back.
type outage struct {
	PlannedLongest                 int64
	BaselineTotal, BaselineFailing int64
	Longest, Failing, FirstBack    int64
	Back                           int64
	Failed, Recovered              bool
}

// outages is the outage of every target in samples around the second event, with the baseline from the second from
// on; samples before from are planned work, reported apart.
func outages(samples []sample, event, from int64) map[string]outage {
	sc := outageScan{
		result:   map[string]outage{},
		planned:  map[string]int64{},
		runStart: map[string]int64{},
		last:     map[string]int64{},
	}
	for _, s := range samples {
		switch {
		case s.at < from:
			sc.plannedWork(s)
		case s.at < event:
			sc.endPlanned(from)
			sc.baseline(s)
		default:
			sc.endPlanned(from)
			sc.afterEvent(s, event)
		}
	}
	for target, start := range sc.runStart {
		o := sc.result[target]
		o.Longest = max(o.Longest, sc.last[target]-start+1)
		sc.result[target] = o
	}
	return sc.result
}

// outageScan is the state of outages while it reads the samples in order: the outage of every target, the second
// each target's failing run of planned work or after the event began, and the second of its last sample after the event.
type outageScan struct {
	result            map[string]outage
	planned, runStart map[string]int64
	last              map[string]int64
}

// plannedWork follows the runs of failures before the baseline.
func (sc *outageScan) plannedWork(s sample) {
	o := sc.result[s.target]
	start, failing := sc.planned[s.target]
	switch {
	case !s.ok() && !failing:
		sc.planned[s.target] = s.at
	case s.ok() && failing:
		o.PlannedLongest = max(o.PlannedLongest, s.at-start)
		delete(sc.planned, s.target)
	}
	sc.result[s.target] = o
}

// endPlanned ends at the second from the planned work still failing at the start of the baseline.
func (sc *outageScan) endPlanned(from int64) {
	for target, start := range sc.planned {
		po := sc.result[target]
		po.PlannedLongest = max(po.PlannedLongest, from-start)
		sc.result[target] = po
		delete(sc.planned, target)
	}
}

// baseline counts the requests and failures between the baseline and the event.
func (sc *outageScan) baseline(s sample) {
	o := sc.result[s.target]
	o.BaselineTotal++
	if !s.ok() {
		o.BaselineFailing++
	}
	sc.result[s.target] = o
}

// afterEvent follows the failing runs from the event on.
func (sc *outageScan) afterEvent(s sample, event int64) {
	o := sc.result[s.target]
	start, failing := sc.runStart[s.target]
	switch {
	case !s.ok():
		o.Failing++
		o.Recovered = false
		if !failing {
			sc.runStart[s.target] = s.at
		}
		if !o.Failed {
			o.Failed, o.FirstBack = true, -1
		}
	case failing:
		o.Longest = max(o.Longest, s.at-start)
		delete(sc.runStart, s.target)
		o.Recovered, o.Back = true, s.at-event
		if o.FirstBack < 0 {
			o.FirstBack = s.at - event
		}
	}
	sc.result[s.target] = o
	sc.last[s.target] = s.at
}

// lostWrites are the groups of acknowledged writes in samples that listed lacks.
func lostWrites(samples []sample, listed []string) []string {
	var lost []string
	for _, s := range samples {
		if s.target == probeWrite && s.ok() && !slices.Contains(listed, s.group) {
			lost = append(lost, s.group)
		}
	}
	return lost
}

// probeVerdict prints every target's planned work, baseline and outage and the lost writes, and fails for a target
// whose planned work failed longer in a row than its planned-work bar, that failed more than baselineFailureLimit of its
// requests before the event, was not back for good within its bar, never answered again, or a lost write.
func probeVerdict(out map[string]outage, lost []string) error {
	var over []string
	for _, target := range []string{probeILM, probeWrite, probeConsole} {
		o, ok := out[target]
		if !ok {
			continue
		}
		for _, judge := range []func(string, outage) string{plannedVerdict, baselineVerdict, eventVerdict} {
			if reason := judge(target, o); reason != "" {
				over = append(over, reason)
			}
		}
	}
	fmt.Printf("drive: probe: %d acknowledged write(s) lost\n", len(lost))
	if len(lost) > 0 {
		over = append(over, fmt.Sprintf("%d acknowledged write(s) lost: %s", len(lost), strings.Join(lost, " ")))
	}
	if len(over) > 0 {
		return errors.New(strings.Join(over, "; "))
	}
	return nil
}

// plannedVerdict prints target's longest failing run of planned work and returns why it is over its planned-work bar,
// or "" within it or without one.
func plannedVerdict(target string, o outage) string {
	bar, judged := plannedBars[target]
	if !judged {
		fmt.Printf("drive: probe %s: planned work before the baseline, longest failing run %ds (not judged)\n", target, o.PlannedLongest)
		return ""
	}
	fmt.Printf("drive: probe %s: planned work before the baseline, longest failing run %ds (bar %ds)\n", target, o.PlannedLongest, bar)
	if o.PlannedLongest > bar {
		return fmt.Sprintf("%s failed %ds in a row during the planned work (bar %ds)", target, o.PlannedLongest, bar)
	}
	return ""
}

// baselineVerdict prints target's baseline and returns why it measured nothing, or "" for a clean baseline.
func baselineVerdict(target string, o outage) string {
	fmt.Printf("drive: probe %s: baseline %d of %d failing\n", target, o.BaselineFailing, o.BaselineTotal)
	if o.BaselineTotal == 0 || float64(o.BaselineFailing) > baselineFailureLimit*float64(o.BaselineTotal) {
		return fmt.Sprintf("%s baseline %d of %d failing (limit %.0f%%)", target, o.BaselineFailing,
			o.BaselineTotal, baselineFailureLimit*100)
	}
	return ""
}

// eventVerdict prints target's outage after the event and returns why it is over the hard-loss bar, or "" within it.
func eventVerdict(target string, o outage) string {
	switch {
	case !o.Failed:
		fmt.Printf("drive: probe %s: no failure after the event\n", target)
	case !o.Recovered:
		fmt.Printf("drive: probe %s: longest failing run %ds, failing %ds, not back at the end\n", target, o.Longest, o.Failing)
		return target + " not back"
	default:
		fmt.Printf("drive: probe %s: longest failing run %ds, failing %ds, first success %ds, back for good %ds after the event\n",
			target, o.Longest, o.Failing, o.FirstBack, o.Back)
		if o.Back > probeBars[target] {
			return fmt.Sprintf("%s back after %ds (bar %ds)", target, o.Back, probeBars[target])
		}
	}
	return ""
}
