package replica

import (
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OmniTrustILM/appliance-ng/internal/peer"
)

// TestPathTraversalRefused refuses to write, append to or remove anything but the copied files, whatever the path
// says or a symbolic link points to, and leaves the disk as it was.
func TestPathTraversalRefused(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "data")
	outside := filepath.Join(parent, "outside")
	write(t, outside, "secret", "kept")
	write(t, dir, "restore/upload.ilmbackup", "kept")
	if err := os.Symlink(outside, filepath.Join(dir, "bundles")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(dir, "audit.log.1")); err != nil {
		t.Fatal(err)
	}
	s := NewSet(dir)
	for _, rel := range []string{
		"", ".", "..", "../outside/secret", "/etc/passwd", "backups/../../outside/secret", "backups/../restore/upload.ilmbackup",
		"restore/upload.ilmbackup", "updates/system.bundle", "backups/nested/x.ilmbackup", "backups/x.ilmbackup.part",
		"backups/.replica-x", "bundles/.part-1/metadata.json", "bundles", "audit.log.10", "audit.log.01", "bundles/secret",
		"audit.log.1", "backups//x",
	} {
		if err := s.Replace(rel, strings.NewReader("x"), false, commitNow); !errors.Is(err, peer.ErrPath) {
			t.Errorf("replace %q: %v", rel, err)
		}
		if err := s.Append(rel, 0, strings.NewReader("x"), commitNow); !errors.Is(err, peer.ErrPath) {
			t.Errorf("append %q: %v", rel, err)
		}
		if err := s.Remove(rel, commitNow); !errors.Is(err, peer.ErrPath) {
			t.Errorf("remove %q: %v", rel, err)
		}
	}
	if err := s.Append(backupFile, 0, strings.NewReader("x"), commitNow); !errors.Is(err, peer.ErrPath) {
		t.Errorf("append to a write-once file: %v", err)
	}
	if got := contents(t, outside); len(got) != 0 {
		t.Errorf("listed outside: %v", got)
	}
	data, err := os.ReadFile(filepath.Join(outside, "secret"))
	if err != nil || string(data) != "kept" {
		t.Errorf("outside file %q, %v", data, err)
	}
	entries, err := os.ReadDir(outside)
	if err != nil || len(entries) != 1 {
		t.Errorf("outside holds %v, %v", entries, err)
	}
	files, err := s.List()
	if err != nil || len(files) != 0 {
		t.Errorf("listed %v, %v; links and other trees are not copied", files, err)
	}
}

// TestSetListsOnlyCopiedFiles lists the audit files, the backups and the bundle files, without partial files, copies
// being received or anything else on the data volume, and Clean removes the copies a restart cut off.
func TestSetListsOnlyCopiedFiles(t *testing.T) {
	dir := t.TempDir()
	for rel, content := range map[string]string{
		"audit.log": "a", "audit.log.9": "b", backupFile: "c", bundleFile: "d", "bundles/notes/system/0.4.0-arm64.md": "e",
		"backups/x.ilmbackup.part": "", "backups/.replica-1": "", "bundles/system/.part-1/metadata.json": "",
		"restore/upload.ilmbackup": "", "updates/system.bundle": "", "other": "", "bundles/system/.replica-2": "",
	} {
		write(t, dir, rel, content)
	}
	want := map[string]string{
		"audit.log": "a", "audit.log.9": "b", backupFile: "c", bundleFile: "d", "bundles/notes/system/0.4.0-arm64.md": "e",
	}
	if got := contents(t, dir); !maps.Equal(got, want) {
		t.Errorf("listed %v, want %v", got, want)
	}
	if err := NewSet(dir).Clean(); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"backups/.replica-1", "bundles/system/.replica-2"} {
		if _, err := os.Stat(filepath.Join(dir, rel)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s left: %v", rel, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "backups/x.ilmbackup.part")); err != nil {
		t.Errorf("a partial backup is the runner's to remove: %v", err)
	}
	if files, err := NewSet(filepath.Join(dir, "missing")).List(); err != nil || len(files) != 0 {
		t.Errorf("missing data directory: %v, %v", files, err)
	}
}

// TestSetReceivesCopies replaces and appends to files as the leader sends them, refusing an append that does not
// start where the file ends.
func TestSetReceivesCopies(t *testing.T) {
	dir := t.TempDir()
	s := NewSet(dir)
	if err := s.Replace(bundleFile, strings.NewReader("{}"), false, commitNow); err != nil {
		t.Fatal(err)
	}
	if err := s.Replace(bundleFile, strings.NewReader("{\"v\":1}"), true, commitNow); err != nil {
		t.Fatal(err)
	}
	if err := s.Append("audit.log", 0, strings.NewReader("a\n"), commitNow); err != nil {
		t.Fatal(err)
	}
	if err := s.Append("audit.log", 1, strings.NewReader("b\n"), commitNow); !errors.Is(err, peer.ErrOffset) {
		t.Errorf("append at a wrong offset: %v", err)
	}
	if err := s.Append("audit.log", 2, strings.NewReader("b\n"), commitNow); err != nil {
		t.Fatal(err)
	}
	if err := s.Replace(backupFile, failingReader{}, false, commitNow); err == nil {
		t.Error("a broken transfer replaced the file")
	}
	want := map[string]string{bundleFile: "{\"v\":1}", "audit.log": "a\nb\n"}
	if got := contents(t, dir); !maps.Equal(got, want) {
		t.Errorf("holds %v, want %v", got, want)
	}
	entries, err := os.ReadDir(filepath.Join(dir, "backups"))
	if err != nil || len(entries) != 0 {
		t.Errorf("a broken transfer left %v, %v", entries, err)
	}
	if err := s.Remove(backupFile, commitNow); err != nil {
		t.Errorf("removing a missing file: %v", err)
	}
}

// TestSetCommitsOnlyWhatItsCommitAllows changes nothing when the commit refuses: the received body never replaces,
// extends or removes a file, and no hidden copy is left.
func TestSetCommitsOnlyWhatItsCommitAllows(t *testing.T) {
	dir := t.TempDir()
	s := NewSet(dir)
	if err := s.Replace("audit.log", strings.NewReader("a\n"), false, commitNow); err != nil {
		t.Fatal(err)
	}
	refuse := func(func() error) error { return peer.ErrNotFollower }
	if err := s.Replace("audit.log", strings.NewReader("old\n"), true, refuse); !errors.Is(err, peer.ErrNotFollower) {
		t.Errorf("refused replace: %v", err)
	}
	if err := s.Append("audit.log", 2, strings.NewReader("b\n"), refuse); !errors.Is(err, peer.ErrNotFollower) {
		t.Errorf("refused append: %v", err)
	}
	if err := s.Remove("audit.log", refuse); !errors.Is(err, peer.ErrNotFollower) {
		t.Errorf("refused removal: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "audit.log" {
		t.Errorf("data directory holds %v, %v; want the audit log alone", entries, err)
	}
	if got := contents(t, dir); !maps.Equal(got, map[string]string{"audit.log": "a\n"}) {
		t.Errorf("holds %v, want the audit log unchanged", got)
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("connection reset") }

// TestWalkFailsOnADirectoryRemovedMeanwhile fails a listing that could not read a directory, as one pruned while the
// files are listed, rather than return it incomplete; a missing data directory holds no files.
func TestWalkFailsOnADirectoryRemovedMeanwhile(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, backupFile, "backup")
	write(t, dir, bundleFile, "{}")
	s := NewSet(dir)
	err := s.walk(func(rel string, _ fs.DirEntry) error {
		if rel == backupFile {
			return os.RemoveAll(filepath.Join(dir, "bundles"))
		}
		return nil
	})
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("walk with a directory removed meanwhile: %v, want it failed", err)
	}
	if files, err := NewSet(filepath.Join(dir, "missing")).List(); err != nil || len(files) != 0 {
		t.Errorf("missing data directory: %v, %v", files, err)
	}
}
