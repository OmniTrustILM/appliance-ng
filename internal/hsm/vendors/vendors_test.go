package vendors_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OmniTrustILM/appliance-ng/internal/hsm/vendors"
)

var update = flag.Bool("update", false, "write the golden file of the console vendor table")

const (
	esn   = "1234-ABCD-5678"
	kneti = "0123456789abcdef0123456789abcdef01234567"
	// canary stands in for vendor file content, which no error may carry.
	canary = "CANARY-VENDOR-FILE-CONTENT"
)

const utimacoCfg = `# a comment ` + canary + `
[Global]
SlotCount = 10
CommandTimeout = 300000

[HSMCluster]
ClusterID = 0000
Devices = 3001@cs-a.example.internal 3001@10.0.0.2

[HSMCluster]
ClusterID = 0001
Devices = 288@cs-b.example.internal
`

// dialer records the addresses dialled and refuses those in down.
type dialer struct {
	dialled []string
	down    map[string]bool
}

func (d *dialer) dial(_ context.Context, network, address string) (net.Conn, error) {
	if network != "tcp" {
		return nil, errors.New("not tcp")
	}
	d.dialled = append(d.dialled, address)
	if d.down[address] {
		return nil, errors.New("connection refused")
	}
	client, server := net.Pipe()
	_ = server.Close()
	return client, nil
}

func vendor(t *testing.T, name string, d *dialer) vendors.Vendor {
	t.Helper()
	v, err := vendors.Get(name)
	if err != nil {
		t.Fatalf("Get(%s): %v", name, err)
	}
	v.Dial = d.dial
	return v
}

func nshieldFiles() map[string][]byte {
	return map[string][]byte{
		"world":               []byte(canary),
		"module_" + esn:       []byte(canary),
		"softcard_0a1b2c3d4e": []byte(canary),
	}
}

func nshieldSettings() map[string]string {
	return map[string]string{"host": "nshield.example.internal", "esn": esn, "knetiHash": kneti}
}

// preflightField runs the pre-flight, whose error must be a *vendors.PreflightError that names subject and leaks no
// file content, and returns the field of the error.
func preflightField(t *testing.T, v vendors.Vendor, files map[string][]byte, settings map[string]string, subject string) string {
	t.Helper()
	_, err := v.Preflight(context.Background(), files, settings)
	var failed *vendors.PreflightError
	if !errors.As(err, &failed) {
		t.Fatalf("want a *PreflightError, got %v", err)
	}
	if failed.Name != subject || !strings.Contains(err.Error(), subject) {
		t.Errorf("error %q (name %q) does not name %q", err, failed.Name, subject)
	}
	if strings.Contains(err.Error(), canary) {
		t.Errorf("error %q carries file content", err)
	}
	return failed.Field
}

func TestGetKnowsEveryNetworkVendor(t *testing.T) {
	for _, name := range []string{"softhsm", "utimaco", "nshield"} {
		v, err := vendors.Get(name)
		if err != nil || v.Name != name {
			t.Errorf("Get(%s) = %q, %v", name, v.Name, err)
		}
		if v.ModulePath != "/opt/pkcs11/module.so" {
			t.Errorf("%s: module path %q", name, v.ModulePath)
		}
	}
	if _, err := vendors.Get("yubihsm"); err == nil {
		t.Error("yubihsm is no network vendor")
	}
}

func TestVendorsListRequiredFilesAndSettings(t *testing.T) {
	for _, tc := range []struct {
		vendor   string
		files    []string
		settings []string
		image    bool
		arch     string
	}{
		{"softhsm", nil, nil, false, ""},
		{"utimaco", []string{"cs_pkcs11_R3.cfg"}, nil, true, "amd64"},
		{"nshield", []string{"world", "module_<ESN>"}, []string{"host", "esn", "knetiHash"}, true, "amd64"},
	} {
		v, _ := vendors.Get(tc.vendor)
		if got := v.RequiredFiles(); !slices.Equal(got, tc.files) {
			t.Errorf("%s: required files %v, want %v", tc.vendor, got, tc.files)
		}
		var required []string
		for _, s := range v.Settings {
			if s.Required {
				required = append(required, s.Key)
			}
		}
		if !slices.Equal(required, tc.settings) {
			t.Errorf("%s: required settings %v, want %v", tc.vendor, required, tc.settings)
		}
		if v.ImageRequired != tc.image || v.Arch != tc.arch {
			t.Errorf("%s: image required %t arch %q", tc.vendor, v.ImageRequired, v.Arch)
		}
		for _, f := range v.Files {
			if f.Description == "" {
				t.Errorf("%s: file %s has no description", tc.vendor, f.Name)
			}
		}
	}
}

func TestMissingFile(t *testing.T) {
	nshield, _ := vendors.Get("nshield")
	for _, tc := range []struct {
		files []string
		want  string
	}{
		{[]string{"world", "module_1234-ABCD-5678", "cardlist"}, ""},
		{[]string{"world", "module_0000-0000-0000"}, ""},
		{[]string{"module_1234-ABCD-5678", "cardlist"}, "world"},
		{[]string{"world", "cardlist", "module_"}, "module_<ESN>"},
	} {
		files := map[string][]byte{}
		for _, name := range tc.files {
			files[name] = []byte("x")
		}
		if got := nshield.MissingFile(files); got != tc.want {
			t.Errorf("%v: missing %q, want %q", tc.files, got, tc.want)
		}
	}
}

func TestNShieldSettingsMapToBrokerEnv(t *testing.T) {
	v, _ := vendors.Get("nshield")
	env := map[string]string{}
	for _, s := range v.Settings {
		env[s.Key] = s.Env
	}
	want := map[string]string{"host": "NSHIELD_HOST", "port": "NSHIELD_PORT", "esn": "NSHIELD_ESN", "knetiHash": "NSHIELD_KNETI_HASH"}
	if len(env) != len(want) {
		t.Errorf("settings %v, want %v", env, want)
	}
	for k, e := range want {
		if env[k] != e {
			t.Errorf("setting %s: env %q, want %q", k, env[k], e)
		}
	}
	port, _ := v.Setting("port")
	if port.Required || port.Default != "9004" {
		t.Errorf("port: required %t default %q", port.Required, port.Default)
	}
}

func TestUtimacoPreflightDialsEveryDevice(t *testing.T) {
	d := &dialer{}
	v := vendor(t, "utimaco", d)
	if _, err := v.Preflight(context.Background(), map[string][]byte{"cs_pkcs11_R3.cfg": []byte(utimacoCfg)}, nil); err != nil {
		t.Fatalf("pre-flight: %v", err)
	}
	want := []string{"cs-a.example.internal:3001", "10.0.0.2:3001", "cs-b.example.internal:288"}
	if !slices.Equal(d.dialled, want) {
		t.Errorf("dialled %v, want %v", d.dialled, want)
	}
}

func TestUtimacoPreflightFailures(t *testing.T) {
	cfg := func(s string) map[string][]byte { return map[string][]byte{"cs_pkcs11_R3.cfg": []byte(s)} }
	for _, tc := range []struct {
		name     string
		files    map[string][]byte
		settings map[string]string
		subject  string
	}{
		{"missing cfg", map[string][]byte{}, nil, "cs_pkcs11_R3.cfg"},
		{"empty cfg", cfg(""), nil, "cs_pkcs11_R3.cfg"},
		{"no cluster", cfg("[Global]\nDevices = 3001@" + canary + "\n"), nil, "cs_pkcs11_R3.cfg"},
		{"cluster without devices", cfg("[HSMCluster]\nClusterID = 0000\n"), nil, "cs_pkcs11_R3.cfg"},
		{"device without port", cfg("[HSMCluster]\nDevices = " + canary + "\n"), nil, "cs_pkcs11_R3.cfg"},
		{"device port out of range", cfg("[HSMCluster]\nDevices = 70000@host\n"), nil, "cs_pkcs11_R3.cfg"},
		{"device bad host", cfg("[HSMCluster]\nDevices = 3001@" + canary + "!\n"), nil, "cs_pkcs11_R3.cfg"},
		{"unknown file", map[string][]byte{"cs_pkcs11_R3.cfg": []byte(utimacoCfg), "other": []byte(canary)}, nil, "other"},
		{"unknown setting", cfg(utimacoCfg), map[string]string{"host": "x"}, "host"},
		{"too many devices", cfg("[HSMCluster]\nDevices =" + strings.Repeat(" 3001@host", 17) + "\n"), nil, "cs_pkcs11_R3.cfg"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &dialer{}
			preflightField(t, vendor(t, "utimaco", d), tc.files, tc.settings, tc.subject)
			if len(d.dialled) != 0 {
				t.Errorf("dialled %v before the files were found sound", d.dialled)
			}
		})
	}
}

func TestUtimacoPreflightReadsALongLine(t *testing.T) {
	d := &dialer{}
	cfg := "# " + strings.Repeat("x", 200<<10) + "\n" + utimacoCfg
	if _, err := vendor(t, "utimaco", d).Preflight(context.Background(), map[string][]byte{"cs_pkcs11_R3.cfg": []byte(cfg)}, nil); err != nil {
		t.Fatalf("pre-flight of a configuration with a long line: %v", err)
	}
}

// TestUtimacoPreflightWarnsOfAnUnreachableDevice: the manager's network path may differ from the broker's, so a
// device it cannot reach is a warning, which names the device by its place in the configuration, never by the address
// the uploaded file holds, nor with the network error.
func TestUtimacoPreflightWarnsOfAnUnreachableDevice(t *testing.T) {
	d := &dialer{down: map[string]bool{"10.0.0.2:3001": true, "cs-b.example.internal:288": true}}
	warnings, err := vendor(t, "utimaco", d).Preflight(context.Background(), map[string][]byte{"cs_pkcs11_R3.cfg": []byte(utimacoCfg)}, nil)
	if err != nil {
		t.Fatalf("pre-flight: %v, want warnings only", err)
	}
	want := []string{
		"The manager cannot reach device 2 of cluster 1 in cs_pkcs11_R3.cfg; the broker may still reach it from its node.",
		"The manager cannot reach device 1 of cluster 2 in cs_pkcs11_R3.cfg; the broker may still reach it from its node.",
	}
	if !slices.Equal(warnings, want) {
		t.Errorf("warnings %q, want %q", warnings, want)
	}
	for _, w := range warnings {
		if strings.Contains(w, "10.0.0.2") || strings.Contains(w, "cs-b") || strings.Contains(w, "refused") {
			t.Errorf("warning %q names the address or the network error", w)
		}
	}
	if len(d.dialled) != 3 {
		t.Errorf("dialled %v, want every device", d.dialled)
	}
}

func TestNShieldPreflightDialsTheAppliance(t *testing.T) {
	d := &dialer{}
	v := vendor(t, "nshield", d)
	if _, err := v.Preflight(context.Background(), nshieldFiles(), nshieldSettings()); err != nil {
		t.Fatalf("pre-flight: %v", err)
	}
	settings := nshieldSettings()
	settings["port"] = "9005"
	if _, err := v.Preflight(context.Background(), nshieldFiles(), settings); err != nil {
		t.Fatalf("pre-flight with a port: %v", err)
	}
	want := []string{"nshield.example.internal:9004", "nshield.example.internal:9005"}
	if !slices.Equal(d.dialled, want) {
		t.Errorf("dialled %v, want %v", d.dialled, want)
	}
}

func TestNShieldPreflightFailures(t *testing.T) {
	without := func(key string) map[string][]byte {
		f := nshieldFiles()
		delete(f, key)
		return f
	}
	with := func(key, value string) map[string]string {
		s := nshieldSettings()
		if value == "" {
			delete(s, key)
		} else {
			s[key] = value
		}
		return s
	}
	for _, tc := range []struct {
		name     string
		files    map[string][]byte
		settings map[string]string
		subject  string
		field    string
	}{
		{"missing world", without("world"), nshieldSettings(), "world", vendors.FieldFiles},
		{"empty world", map[string][]byte{"world": nil, "module_" + esn: []byte(canary)}, nshieldSettings(), "world", vendors.FieldFiles},
		{"missing module", without("module_" + esn), nshieldSettings(), "module_" + esn, vendors.FieldFiles},
		{"module of another ESN", map[string][]byte{"world": []byte(canary), "module_9999-9999-9999": []byte(canary)}, nshieldSettings(), "module_" + esn, vendors.FieldFiles},
		{"unknown file", map[string][]byte{"world": []byte(canary), "module_" + esn: []byte(canary), "hardserver.conf": []byte(canary)}, nshieldSettings(), "hardserver.conf", vendors.FieldFiles},
		{"missing host", nshieldFiles(), with("host", ""), "host", vendors.FieldSettings},
		{"bad host", nshieldFiles(), with("host", "bad host"), "host", vendors.FieldSettings},
		{"bad port", nshieldFiles(), with("port", "65536"), "port", vendors.FieldSettings},
		{"missing esn", nshieldFiles(), with("esn", ""), "esn", vendors.FieldSettings},
		{"bad esn", nshieldFiles(), with("esn", "1234"), "esn", vendors.FieldSettings},
		{"missing kneti", nshieldFiles(), with("knetiHash", ""), "knetiHash", vendors.FieldSettings},
		{"bad kneti", nshieldFiles(), with("knetiHash", "abc"), "knetiHash", vendors.FieldSettings},
		{"unknown setting", nshieldFiles(), with("seed", "/tmp"), "seed", vendors.FieldSettings},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &dialer{}
			if field := preflightField(t, vendor(t, "nshield", d), tc.files, tc.settings, tc.subject); field != tc.field {
				t.Errorf("field %q, want %q", field, tc.field)
			}
			if len(d.dialled) != 0 {
				t.Errorf("dialled %v before the files and settings were found sound", d.dialled)
			}
		})
	}
}

func TestNShieldPreflightWarnsOfAnUnreachableAppliance(t *testing.T) {
	d := &dialer{down: map[string]bool{"nshield.example.internal:9004": true}}
	warnings, err := vendor(t, "nshield", d).Preflight(context.Background(), nshieldFiles(), nshieldSettings())
	want := []string{"The manager cannot reach the nShield at the host and port settings; the broker may still reach it from its node."}
	if err != nil || !slices.Equal(warnings, want) {
		t.Errorf("pre-flight %q, %v, want the warning %q", warnings, err, want)
	}
}

func TestPreflightRefusesTooLargeFiles(t *testing.T) {
	files := nshieldFiles()
	files["softcard_big"] = make([]byte, vendors.MaxFilesSize)
	if field := preflightField(t, vendor(t, "nshield", &dialer{}), files, nshieldSettings(), "files"); field != vendors.FieldFiles {
		t.Errorf("field %q", field)
	}
}

func TestSoftHSMPreflightTakesNothing(t *testing.T) {
	d := &dialer{}
	v := vendor(t, "softhsm", d)
	if _, err := v.Preflight(context.Background(), nil, nil); err != nil {
		t.Fatalf("pre-flight: %v", err)
	}
	preflightField(t, v, map[string][]byte{"world": []byte(canary)}, nil, "world")
	preflightField(t, v, nil, map[string]string{"host": "x"}, "host")
	if len(d.dialled) != 0 {
		t.Errorf("dialled %v", d.dialled)
	}
}

func TestPreflightDialsWithATimeout(t *testing.T) {
	v, _ := vendors.Get("nshield")
	v.Dial = func(ctx context.Context, _, _ string) (net.Conn, error) {
		deadline, ok := ctx.Deadline()
		if !ok || deadline.IsZero() {
			return nil, errors.New("no deadline")
		}
		client, server := net.Pipe()
		_ = server.Close()
		return client, nil
	}
	if _, err := v.Preflight(context.Background(), nshieldFiles(), nshieldSettings()); err != nil {
		t.Fatalf("pre-flight: %v", err)
	}
}

func TestCheckSettings(t *testing.T) {
	v, _ := vendors.Get("nshield")
	if err := v.CheckSettings(nshieldSettings()); err != nil {
		t.Errorf("valid settings refused: %v", err)
	}
	var failed *vendors.PreflightError
	if err := v.CheckSettings(map[string]string{"host": "h"}); !errors.As(err, &failed) || failed.Name != "esn" {
		t.Errorf("missing esn: %v", err)
	}
}

func TestCheckDialsNothing(t *testing.T) {
	d := &dialer{}
	v := vendor(t, "utimaco", d)
	if err := v.Check(map[string][]byte{"cs_pkcs11_R3.cfg": []byte(utimacoCfg)}, nil); err != nil {
		t.Fatalf("check: %v", err)
	}
	var failed *vendors.PreflightError
	if err := v.Check(map[string][]byte{}, nil); !errors.As(err, &failed) || failed.Field != vendors.FieldFiles {
		t.Errorf("check without files: %v, want the files at fault", err)
	}
	if len(d.dialled) != 0 {
		t.Errorf("dialled %v", d.dialled)
	}
}

// TestConsoleVendorTable keeps the console's copy of the vendor table in step: the golden file holds the names, files
// and settings the console mirrors, for the vendors that take files or settings. Every other vendor takes neither, so
// the console does not list it.
func TestConsoleVendorTable(t *testing.T) {
	mirrored := []string{"utimaco", "nshield"}
	for _, name := range vendors.Names() {
		v, _ := vendors.Get(name)
		if !slices.Contains(mirrored, name) && (len(v.Files) > 0 || len(v.Settings) > 0) {
			t.Errorf("vendor %s takes files or settings but is not in the console vendor table", name)
		}
	}
	type file struct {
		Name     string `json:"name"`
		Prefix   string `json:"prefix,omitempty"`
		Required bool   `json:"required"`
	}
	type setting struct {
		Key      string `json:"key"`
		Required bool   `json:"required"`
	}
	type entry struct {
		Files    []file    `json:"files"`
		Settings []setting `json:"settings"`
	}
	table := map[string]entry{}
	for _, name := range mirrored {
		v, err := vendors.Get(name)
		if err != nil {
			t.Fatal(err)
		}
		e := entry{Files: []file{}, Settings: []setting{}}
		for _, f := range v.Files {
			e.Files = append(e.Files, file{Name: f.Name, Prefix: f.Prefix, Required: f.Required})
		}
		for _, s := range v.Settings {
			e.Settings = append(e.Settings, setting{Key: s.Key, Required: s.Required})
		}
		table[name] = e
	}
	// Map keys are marshalled in sorted order.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(table); err != nil {
		t.Fatal(err)
	}
	got := buf.Bytes()

	golden := filepath.Join("..", "..", "..", "web", "src", "console", "hsm", "vendors.golden.json")
	if *update {
		if err := os.WriteFile(golden, got, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("the vendor table differs from %s; run go test ./internal/hsm/vendors -update and mirror the change in hsmVendors.ts", golden)
	}
}
