package support

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/OmniTrustILM/appliance-ng/internal/talos"
)

// fakeDiagnostics answers every read with a body that names the node and the item, or fails them all when down.
type fakeDiagnostics struct {
	node string
	down bool
	// longLog, when set, is the log of etcd, cut to its newest bytes as a node cuts it.
	longLog []byte
	asked   []int
	// failService makes the log of that service fail with an error that is not a connection error.
	failService string
	// down fails with the given error instead of a connection error.
	downErr error
}

func (f *fakeDiagnostics) unreachable() error {
	if f.downErr != nil {
		return f.downErr
	}
	return status.Error(codes.Unavailable, "connection refused")
}

func (f *fakeDiagnostics) ServiceLogs(_ context.Context, service string, maxBytes int) ([]byte, error) {
	f.asked = append(f.asked, maxBytes)
	if f.down {
		return nil, f.unreachable()
	}
	if service == f.failService {
		return nil, errors.New("service not running")
	}
	if f.longLog != nil && service == "etcd" {
		return f.longLog[max(0, len(f.longLog)-maxBytes):], nil
	}
	return []byte(f.node + " log of " + service + "\n"), nil
}

func (f *fakeDiagnostics) KernelLog(_ context.Context, maxBytes int) ([]byte, error) {
	f.asked = append(f.asked, maxBytes)
	if f.down {
		return nil, f.unreachable()
	}
	return []byte(f.node + " kernel\n"), nil
}

func (f *fakeDiagnostics) ResourcesYAML(_ context.Context, ns, typ string) ([]byte, error) {
	if f.down {
		return nil, f.unreachable()
	}
	return []byte(fmt.Sprintf("%s %s/%s\n", f.node, ns, typ)), nil
}

func (f *fakeDiagnostics) RedactedConfig(context.Context) ([]byte, error) {
	if f.down {
		return nil, f.unreachable()
	}
	return []byte("machine:\n  token: REDACTED\n  node: " + f.node + "\n"), nil
}

func collectTalos(t *testing.T, src TalosSource) (map[string]string, Manifest) {
	t.Helper()
	var buf bytes.Buffer
	a := NewArchive(&buf, "bundle", NewScrubber(nil))
	src.Collect(context.Background(), a)
	if err := a.Close(Manifest{}); err != nil {
		t.Fatal(err)
	}
	return readArchive(t, buf.Bytes())
}

func diagnosticsOf(nodes ...*fakeDiagnostics) TalosSource {
	return func(context.Context) ([]string, func(string) talos.Diagnostics, error) {
		names := make([]string, 0, len(nodes))
		for _, n := range nodes {
			names = append(names, n.node)
		}
		return names, func(name string) talos.Diagnostics {
			for _, n := range nodes {
				if n.node == name {
					return n
				}
			}
			return nil
		}, nil
	}
}

var talosNodeFiles = []string{
	"services.yaml", "machined.log", "apid.log", "trustd.log", "kubelet.log", "etcd.log", "containerd.log", "cri.log",
	"dmesg.log", "volumes.yaml", "addresses.yaml", "routes.yaml", "time.yaml", "machineconfig.yaml",
}

func TestTalosCollectsPerNode(t *testing.T) {
	files, m := collectTalos(t, diagnosticsOf(&fakeDiagnostics{node: "ilm"}, &fakeDiagnostics{node: "ilm2"}))

	for _, node := range []string{"ilm", "ilm2"} {
		for _, f := range talosNodeFiles {
			name := "bundle/talos/" + node + "/" + f
			if _, ok := files[name]; !ok {
				t.Errorf("%s is missing", name)
			}
		}
		if got := files["bundle/talos/"+node+"/etcd.log"]; got != node+" log of etcd\n" {
			t.Errorf("%s etcd.log = %q", node, got)
		}
		if got := files["bundle/talos/"+node+"/services.yaml"]; !strings.Contains(got, node+" runtime/Services.v1alpha1.talos.dev") {
			t.Errorf("%s services.yaml = %q", node, got)
		}
	}
	if len(m.Errors) != 0 {
		t.Errorf("errors = %q, want none", m.Errors)
	}
	if rec := record(t, m, "talos/ilm/etcd.log"); rec.Since != nil {
		t.Errorf("a Talos log records the window %v, want none", rec.Since)
	}
}

func TestTalosNodeDown(t *testing.T) {
	for name, err := range map[string]error{
		"unavailable": nil,
		"deadline":    status.Error(codes.DeadlineExceeded, "context deadline exceeded"),
		"wrapped":     fmt.Errorf("list services: %w", status.Error(codes.Unavailable, "connection refused")),
		"context":     context.DeadlineExceeded,
	} {
		t.Run(name, func(t *testing.T) {
			files, m := collectTalos(t, diagnosticsOf(&fakeDiagnostics{node: "ilm", down: true, downErr: err}, &fakeDiagnostics{node: "ilm2"}))

			for _, f := range talosNodeFiles {
				if _, ok := files["bundle/talos/ilm2/"+f]; !ok {
					t.Errorf("the healthy node lacks %s", f)
				}
				if _, ok := files["bundle/talos/ilm/"+f]; ok {
					t.Errorf("the node that is down has %s", f)
				}
			}
			if len(m.Errors) != 1 || !strings.HasPrefix(m.Errors[0], "talos/ilm: ") {
				t.Errorf("errors = %q, want one error that names the node", m.Errors)
			}
		})
	}
}

func TestTalosPartialFailureKeepsTheRest(t *testing.T) {
	files, m := collectTalos(t, diagnosticsOf(&fakeDiagnostics{node: "ilm", failService: "etcd"}))

	if len(m.Errors) != 1 || !strings.HasPrefix(m.Errors[0], "talos/ilm/etcd.log: ") {
		t.Errorf("errors = %q, want the one of etcd.log", m.Errors)
	}
	for _, f := range talosNodeFiles {
		if _, ok := files["bundle/talos/ilm/"+f]; !ok && f != "etcd.log" {
			t.Errorf("%s is missing although only etcd.log failed", f)
		}
	}
}

func TestTalosCallsAreBounded(t *testing.T) {
	var deadlines int
	d := &deadlineDiagnostics{fakeDiagnostics: fakeDiagnostics{node: "ilm"}, seen: &deadlines}
	collectTalos(t, diagnosticsOf2(d))
	if deadlines != len(talosNodeFiles) {
		t.Errorf("%d of %d calls carried a deadline", deadlines, len(talosNodeFiles))
	}
}

// deadlineDiagnostics counts the calls that carry a deadline.
type deadlineDiagnostics struct {
	fakeDiagnostics
	seen *int
}

func (d *deadlineDiagnostics) note(ctx context.Context) {
	if _, ok := ctx.Deadline(); ok {
		*d.seen++
	}
}

func (d *deadlineDiagnostics) ServiceLogs(ctx context.Context, s string, n int) ([]byte, error) {
	d.note(ctx)
	return d.fakeDiagnostics.ServiceLogs(ctx, s, n)
}

func (d *deadlineDiagnostics) KernelLog(ctx context.Context, n int) ([]byte, error) {
	d.note(ctx)
	return d.fakeDiagnostics.KernelLog(ctx, n)
}

func (d *deadlineDiagnostics) ResourcesYAML(ctx context.Context, ns, typ string) ([]byte, error) {
	d.note(ctx)
	return d.fakeDiagnostics.ResourcesYAML(ctx, ns, typ)
}

func (d *deadlineDiagnostics) RedactedConfig(ctx context.Context) ([]byte, error) {
	d.note(ctx)
	return d.fakeDiagnostics.RedactedConfig(ctx)
}

func diagnosticsOf2(d talos.Diagnostics) TalosSource {
	return func(context.Context) ([]string, func(string) talos.Diagnostics, error) {
		return []string{"ilm"}, func(string) talos.Diagnostics { return d }, nil
	}
}

func TestTalosResolveError(t *testing.T) {
	src := TalosSource(func(context.Context) ([]string, func(string) talos.Diagnostics, error) {
		return nil, nil, errors.New("no nodes")
	})
	files, m := collectTalos(t, src)

	if len(m.Errors) != 1 || !strings.Contains(m.Errors[0], "no nodes") {
		t.Errorf("errors = %q, want the one resolve error", m.Errors)
	}
	if len(m.Files) != 0 || len(files) != 1 {
		t.Errorf("files = %v, want only the manifest", files)
	}
}

func TestTalosLogsAreBoundedAndTrimmed(t *testing.T) {
	long := append([]byte("partial line cut by the node\n"), bytes.Repeat([]byte("x"), 100)...)
	fake := &fakeDiagnostics{node: "ilm", longLog: append(bytes.Repeat([]byte("y"), MaxFileBytes+1-len(long)), long...)}
	files, m := collectTalos(t, diagnosticsOf(fake))

	for _, asked := range fake.asked {
		if asked != MaxFileBytes+LogContextBytes+1 {
			t.Errorf("asked for %d bytes, want one more than a file keeps and its context (%d)", asked, MaxFileBytes+LogContextBytes+1)
		}
	}
	if rec := record(t, m, "talos/ilm/etcd.log"); !rec.Truncated {
		t.Error("a log that overran its limit is not marked truncated")
	}
	if got := files["bundle/talos/ilm/etcd.log"]; len(got) > MaxFileBytes || strings.HasPrefix(got, "y") {
		t.Errorf("the log keeps %d bytes and may start inside a line", len(got))
	}
}

func TestTalosLogOfOneCutLineIsDropped(t *testing.T) {
	cutComment := []byte("\n# comment\n\n- SECRETTAIL\nnext: kept\n")
	cutSequence := []byte("\n- SECRETTAIL\n  SECRETTAIL\n- SECRETTAIL\nnext: kept\n")
	for name, log := range map[string][]byte{
		"no newline":     append(bytes.Repeat([]byte("y"), MaxFileBytes-10), []byte("SECRETTAIL")...),
		"final newline":  append(bytes.Repeat([]byte("y"), MaxFileBytes-10), []byte("SECRETTAI\n")...),
		"sequence items": append(bytes.Repeat([]byte("y"), MaxFileBytes-len(cutSequence)), cutSequence...),
		"comment first":  append(bytes.Repeat([]byte("y"), MaxFileBytes-len(cutComment)), cutComment...),
	} {
		t.Run(name, func(t *testing.T) {
			fake := &fakeDiagnostics{node: "ilm", longLog: append([]byte("z"), log...)}
			files, m := collectTalos(t, diagnosticsOf(fake))
			if got := files["bundle/talos/ilm/etcd.log"]; strings.Contains(got, "SECRETTAI") {
				t.Errorf("the log keeps %d bytes of a line whose start was cut", len(got))
			}
			if rec := record(t, m, "talos/ilm/etcd.log"); !rec.Truncated {
				t.Error("the log is not marked truncated")
			}
		})
	}
}

func TestTalosLogCutInsideAnArrayKeepsNoneOfIt(t *testing.T) {
	fake := &fakeDiagnostics{node: "ilm", longLog: arrayAcrossTheCut()}
	files, _ := collectTalos(t, diagnosticsOf(fake))
	if got := files["bundle/talos/ilm/etcd.log"]; strings.Contains(got, "ARRAYSECRET") || len(got) > MaxFileBytes {
		t.Errorf("the log keeps an item of an array whose key was cut away (%d bytes)", len(got))
	}
}
