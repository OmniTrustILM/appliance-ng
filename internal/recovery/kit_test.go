package recovery

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/OmniTrustILM/appliance-ng/internal/diskkey"
)

const testPassphrase = "a recovery passphrase"

func testKit(t *testing.T) Kit {
	t.Helper()
	key, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return Kit{
		BackupKey:   key,
		Kubeconfig:  []byte("kind: Config\n"),
		Talosconfig: []byte("context: appliance\n"),
		Identity:    Identity{HostName: "appliance.example.com", Address: "192.0.2.10", ApplianceVersion: "v0.3.0", ILMHostName: "ilm.example.com"},
	}
}

func TestKitRoundTrip(t *testing.T) {
	k := testKit(t)
	data, err := Build(k, testPassphrase)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("AGE-SECRET-KEY-")) || bytes.Contains(data, k.Kubeconfig) {
		t.Fatal("the kit is not encrypted")
	}
	got, err := Open(data, testPassphrase)
	if err != nil {
		t.Fatal(err)
	}
	if got.BackupKey.String() != k.BackupKey.String() || !bytes.Equal(got.Kubeconfig, k.Kubeconfig) ||
		!bytes.Equal(got.Talosconfig, k.Talosconfig) || got.Identity != k.Identity {
		t.Errorf("opened %+v, want %+v", got, k)
	}

	// The age CLI decrypts it with the passphrase alone: an age file with a scrypt stanza holding a tar.
	id, err := age.NewScryptIdentity(testPassphrase)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := age.Decrypt(bytes.NewReader(data), id)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]string{}
	tr := tar.NewReader(plain)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Mode&0o077 != 0 {
			t.Errorf("%s is readable by others: %o", h.Name, h.Mode)
		}
		body, _ := io.ReadAll(tr)
		names[h.Name] = string(body)
	}
	for _, name := range []string{"backup.key", "kubeconfig", "talosconfig", "appliance.json", "README.txt"} {
		if _, ok := names[name]; !ok {
			t.Errorf("the kit has no %s", name)
		}
	}
	if !strings.Contains(names["README.txt"], "age -d") {
		t.Error("the README does not say how to decrypt the kit")
	}
	if !strings.Contains(names["backup.key"], k.BackupKey.String()) {
		t.Error("backup.key does not hold the key")
	}
}

func testEntry(t *testing.T, node string) Entry {
	t.Helper()
	p, err := diskkey.New()
	if err != nil {
		t.Fatal(err)
	}
	return Entry{Node: node, Passphrase: p, Check: p.Check()}
}

// openTar returns the files of the tar inside the kit data.
func openTar(t *testing.T, data []byte) map[string]string {
	t.Helper()
	id, err := age.NewScryptIdentity(testPassphrase)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := age.Decrypt(bytes.NewReader(data), id)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	tr := tar.NewReader(plain)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return files
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Mode != 0o600 {
			t.Errorf("%s has mode %o, want 0600", h.Name, h.Mode)
		}
		body, _ := io.ReadAll(tr)
		files[h.Name] = string(body)
	}
}

func TestKitHoldsOneEntryPerNode(t *testing.T) {
	k := testKit(t)
	k.Entries = []Entry{testEntry(t, "ilm1.example.com"), testEntry(t, "ilm2.example.com"), testEntry(t, "ilm3.example.com")}
	data, err := Build(k, testPassphrase)
	if err != nil {
		t.Fatal(err)
	}

	files := openTar(t, data)
	var written []struct{ Node, Passphrase, Check string }
	if err := json.Unmarshal([]byte(files["disk-passphrases.json"]), &written); err != nil {
		t.Fatalf("disk-passphrases.json: %v", err)
	}
	if len(written) != len(k.Entries) {
		t.Fatalf("%d entries written, want one per node", len(written))
	}
	for i, e := range k.Entries {
		if written[i].Node != e.Node || written[i].Passphrase != e.Passphrase.Reveal() || written[i].Check != e.Passphrase.Check() {
			t.Errorf("entry %d does not hold the node's passphrase and check", i)
		}
	}
	readme := files["README.txt"]
	for _, want := range []string{"disk-passphrases.json", "cryptsetup open", "--key-file=-", "read -rs", "EPHEMERAL", "data", "no trailing newline", "STATE", "fresh install"} {
		if !strings.Contains(readme, want) {
			t.Errorf("the README does not mention %q", want)
		}
	}
	if strings.Contains(readme, "> key") {
		t.Error("the README writes the passphrase to a key file")
	}

	got, err := Open(data, testPassphrase)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Entries) != len(k.Entries) {
		t.Fatalf("opened %d entries, want %d", len(got.Entries), len(k.Entries))
	}
	for i, e := range k.Entries {
		if got.Entries[i].Node != e.Node || got.Entries[i].Passphrase.Reveal() != e.Passphrase.Reveal() || got.Entries[i].Check != e.Check {
			t.Errorf("entry %d did not round-trip", i)
		}
	}
}

func TestOpenKitWithoutEntries(t *testing.T) {
	data, err := Build(testKit(t), testPassphrase)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := openTar(t, data)["disk-passphrases.json"]; ok {
		t.Error("a kit without entries has the passphrase file")
	}
	got, err := Open(data, testPassphrase)
	if err != nil || len(got.Entries) != 0 {
		t.Errorf("Open = %d entries, %v", len(got.Entries), err)
	}

	// A kit issued before the entries existed has no file and still opens.
	old := encrypt(t, tarOf(t, map[string]string{"backup.key": testKitKey(t), "kubeconfig": "x", "talosconfig": "y", "appliance.json": "{}"}))
	if _, err := Open(old, testPassphrase); err != nil {
		t.Errorf("an older kit does not open: %v", err)
	}
}

func TestOpenRejectsBadEntries(t *testing.T) {
	secret := "SECRT-SECRT-SECRT-SECRT-SECRT-SECR!"
	for name, entries := range map[string]string{
		"not json":       "[",
		"bad passphrase": `[{"node":"ilm1","passphrase":"` + secret + `","check":"00000000"}]`,
		"no node":        `[{"node":"","passphrase":"` + testEntry(t, "").Passphrase.Reveal() + `"}]`,
	} {
		data := encrypt(t, tarOf(t, map[string]string{
			"backup.key": testKitKey(t), "kubeconfig": "x", "talosconfig": "y", "appliance.json": "{}", "disk-passphrases.json": entries,
		}))
		_, err := Open(data, testPassphrase)
		if !errors.Is(err, ErrInvalidKit) || strings.Contains(err.Error(), secret) {
			t.Errorf("%s: %v, want ErrInvalidKit without the passphrase", name, err)
		}
	}
}

func TestKitEntriesNeverPrinted(t *testing.T) {
	k := testKit(t)
	k.Entries = []Entry{testEntry(t, "ilm1.example.com")}
	secret := k.Entries[0].Passphrase.Reveal()
	encoded, err := json.Marshal(k.Entries)
	if err != nil {
		t.Fatal(err)
	}
	for _, out := range []string{fmt.Sprintf("%v %+v %#v", k, k.Entries, k.Entries[0]), string(encoded)} {
		if strings.Contains(out, secret) {
			t.Errorf("printed entry shows the passphrase: %s", out)
		}
	}
}

func TestKitWrongPassphrase(t *testing.T) {
	data, err := Build(testKit(t), testPassphrase)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open(data, "another passphrase"); !errors.Is(err, ErrWrongPassphrase) {
		t.Errorf("Open with a wrong passphrase: %v", err)
	}
}

func TestOpenRejectsWhatIsNotAKit(t *testing.T) {
	for name, data := range map[string][]byte{
		"empty":   nil,
		"garbage": []byte("not an age file"),
		"no tar":  encrypt(t, []byte("plain text")),
		"no key":  encrypt(t, tarOf(t, map[string]string{"kubeconfig": "x", "talosconfig": "y", "appliance.json": "{}"})),
		"bad key": encrypt(t, tarOf(t, map[string]string{"backup.key": "AGE-SECRET-KEY-1BAD", "kubeconfig": "x", "talosconfig": "y", "appliance.json": "{}"})),
		"bad identity": encrypt(t, tarOf(t, map[string]string{
			"backup.key": testKitKey(t), "kubeconfig": "x", "talosconfig": "y", "appliance.json": "[",
		})),
	} {
		if _, err := Open(data, testPassphrase); !errors.Is(err, ErrInvalidKit) {
			t.Errorf("%s: %v, want ErrInvalidKit", name, err)
		}
	}
}

func TestOpenRejectsAFileForAKey(t *testing.T) {
	key, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	w, err := age.Encrypt(&buf, key.Recipient())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(tarOf(t, map[string]string{"backup.key": key.String()})); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(buf.Bytes(), testPassphrase); !errors.Is(err, ErrInvalidKit) {
		t.Errorf("Open of a file for a key: %v, want ErrInvalidKit", err)
	}
}

func TestBuildRejectsAKitWithoutKey(t *testing.T) {
	k := testKit(t)
	k.BackupKey = nil
	if _, err := Build(k, testPassphrase); err == nil {
		t.Error("built a kit without a key")
	}
}

func TestErrorsQuoteNoSecret(t *testing.T) {
	key := testKitKey(t)
	data := encrypt(t, tarOf(t, map[string]string{"backup.key": key + "x", "kubeconfig": "x", "talosconfig": "y", "appliance.json": "{}"}))
	_, err := Open(data, testPassphrase)
	if err == nil || strings.Contains(err.Error(), key) || strings.Contains(err.Error(), testPassphrase) {
		t.Errorf("error %v", err)
	}
}

func testKitKey(t *testing.T) string {
	t.Helper()
	key, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return key.String()
}

func tarOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func encrypt(t *testing.T, plain []byte) []byte {
	t.Helper()
	r, err := age.NewScryptRecipient(testPassphrase)
	if err != nil {
		t.Fatal(err)
	}
	r.SetWorkFactor(10)
	var buf bytes.Buffer
	w, err := age.Encrypt(&buf, r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(plain); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestOpenAndBuildLeaveNoScryptMemory checks that the 256 MiB scrypt takes is collected when Open and Build return:
// reissuing a kit opens one and builds another in a 512 MiB container.
func TestOpenAndBuildLeaveNoScryptMemory(t *testing.T) {
	key, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	const passphrase = "correct horse battery staple 1"
	heap := func() uint64 {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	data, err := Build(Kit{BackupKey: key, Kubeconfig: []byte("k"), Talosconfig: []byte("t")}, passphrase)
	if err != nil {
		t.Fatal(err)
	}
	if h := heap(); h > 64<<20 {
		t.Errorf("heap after Build = %d MiB, want the scrypt memory collected", h>>20)
	}
	if _, err := Open(data, passphrase); err != nil {
		t.Fatal(err)
	}
	if h := heap(); h > 64<<20 {
		t.Errorf("heap after Open = %d MiB, want the scrypt memory collected", h>>20)
	}
}
