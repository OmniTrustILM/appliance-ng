package secureboot_test

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"debug/pe"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"math/big"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/foxboron/go-uefi/authenticode"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/types"

	ggcr "github.com/google/go-containerregistry/pkg/registry"

	"github.com/OmniTrustILM/appliance-ng/internal/secureboot"
)

// signer is a signing key with a self-signed certificate, as talosctl makes for the kernel image.
type signer struct {
	key  *rsa.PrivateKey
	cert *x509.Certificate
}

func newSigner(t *testing.T) signer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test signing key"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return signer{key: key, cert: cert}
}

// fingerprint is the SHA-256 fingerprint of the certificate as colon-separated upper-case hex.
func (s signer) fingerprint() string {
	sum := sha256.Sum256(s.cert.Raw)
	parts := make([]string, len(sum))
	for i, b := range sum {
		parts[i] = fmt.Sprintf("%02X", b)
	}
	return strings.Join(parts, ":")
}

// sign returns the test executable signed by s.
func (s signer) sign(t *testing.T) []byte {
	t.Helper()
	f, err := os.Open("testdata/unsigned.efi")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	pe, err := authenticode.Parse(f)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pe.Sign(s.key, s.cert); err != nil {
		t.Fatal(err)
	}
	return pe.Bytes()
}

// installer pushes an installer image for amd64 whose layer holds files, by name, and returns its reference.
func installer(t *testing.T, files map[string][]byte) string {
	t.Helper()
	return installerLayers(t, "amd64", files)
}

// installerLayers pushes an installer image of architecture arch with one layer for each of layers, in order, each
// holding its files by name, and returns its reference.
func installerLayers(t *testing.T, arch string, layers ...map[string][]byte) string {
	t.Helper()
	entries := make([][]tarEntry, len(layers))
	for i, files := range layers {
		for _, name := range slices.Sorted(maps.Keys(files)) {
			entries[i] = append(entries[i], tarEntry{hdr: tar.Header{Name: name, Mode: 0o644, Size: int64(len(files[name]))}, data: files[name]})
		}
	}
	return installerEntries(t, arch, entries...)
}

// tarEntry is an entry of a layer: a regular file unless its header says otherwise.
type tarEntry struct {
	hdr  tar.Header
	data []byte
}

// installerEntries pushes an installer image of architecture arch with one layer for each of layers, in order, and
// returns its reference.
func installerEntries(t *testing.T, arch string, layers ...[]tarEntry) string {
	t.Helper()
	img := empty.Image
	for _, entries := range layers {
		var err error
		if img, err = mutate.AppendLayers(img, static.NewLayer(archive(t, entries), types.OCIUncompressedLayer)); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := img.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Architecture = arch
	if img, err = mutate.ConfigFile(img, cfg); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(ggcr.New(ggcr.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(srv.Close)
	ref, err := name.ParseReference(strings.TrimPrefix(srv.URL, "http://") + "/installer:1.0.0-" + arch)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(ref, img); err != nil {
		t.Fatal(err)
	}
	return ref.String()
}

// archive is the tar archive of entries.
func archive(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var layer bytes.Buffer
	tw := tar.NewWriter(&layer)
	for _, e := range entries {
		if err := tw.WriteHeader(&e.hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(e.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return layer.Bytes()
}

func TestCheckStagedSignedByEnrolledKey(t *testing.T) {
	enrolled, other := newSigner(t), newSigner(t)
	ref := installer(t, map[string][]byte{"usr/install/amd64/vmlinuz.efi": enrolled.sign(t), "etc/other": []byte("x")})
	if err := secureboot.CheckStaged(context.Background(), ref, []string{other.fingerprint(), enrolled.fingerprint()}); err != nil {
		t.Errorf("an image signed by an enrolled key: %v", err)
	}
}

func TestCheckStagedRefusesOtherKey(t *testing.T) {
	enrolled, signedWith := newSigner(t), newSigner(t)
	unsigned, err := os.ReadFile("testdata/unsigned.efi")
	if err != nil {
		t.Fatal(err)
	}
	for name, files := range map[string]map[string][]byte{
		"signed by another key": {"usr/install/amd64/vmlinuz.efi": signedWith.sign(t)},
		"unsigned":              {"usr/install/amd64/vmlinuz.efi": unsigned},
		"not an executable":     {"usr/install/amd64/vmlinuz.efi": []byte("not a PE file")},
		"no kernel image":       {"usr/install/amd64/other": []byte("x")},
		"one of two unsigned": {
			"usr/install/amd64/vmlinuz.efi": enrolled.sign(t), "usr/install/arm64/vmlinuz.efi": signedWith.sign(t),
		},
	} {
		t.Run(name, func(t *testing.T) {
			ref := installer(t, files)
			err := secureboot.CheckStaged(context.Background(), ref, []string{enrolled.fingerprint()})
			if !errors.Is(err, secureboot.ErrNotSigned) {
				t.Errorf("err %v, want ErrNotSigned", err)
			}
		})
	}
}

func TestCheckStagedRefusesWithoutEnrolledKeys(t *testing.T) {
	s := newSigner(t)
	ref := installer(t, map[string][]byte{"usr/install/amd64/vmlinuz.efi": s.sign(t)})
	if err := secureboot.CheckStaged(context.Background(), ref, nil); !errors.Is(err, secureboot.ErrNotSigned) {
		t.Errorf("err %v, want ErrNotSigned", err)
	}
}

func TestCheckStagedReportsAnImageThatCannotBeRead(t *testing.T) {
	err := secureboot.CheckStaged(context.Background(), "127.0.0.1:1/installer:1.0.0-amd64", []string{newSigner(t).fingerprint()})
	if err == nil || errors.Is(err, secureboot.ErrNotSigned) {
		t.Errorf("err %v, want a read failure that is not ErrNotSigned", err)
	}
	if err := secureboot.CheckStaged(context.Background(), "not a reference", nil); err == nil {
		t.Error("an invalid reference was accepted")
	}
}

const (
	kernel = "usr/install/amd64/vmlinuz.efi"
	loader = "usr/install/amd64/systemd-boot.efi"
)

func TestCheckStagedChecksTheBootLoaderToo(t *testing.T) {
	enrolled, other := newSigner(t), newSigner(t)
	fingerprints := []string{enrolled.fingerprint()}
	both := installer(t, map[string][]byte{kernel: enrolled.sign(t), loader: enrolled.sign(t)})
	if err := secureboot.CheckStaged(context.Background(), both, fingerprints); err != nil {
		t.Errorf("both binaries signed by the enrolled key: %v", err)
	}
	mixed := installer(t, map[string][]byte{kernel: enrolled.sign(t), loader: other.sign(t)})
	if err := secureboot.CheckStaged(context.Background(), mixed, fingerprints); !errors.Is(err, secureboot.ErrNotSigned) {
		t.Errorf("a boot loader signed by another key: err %v, want ErrNotSigned", err)
	}
}

func TestCheckStagedReadsTheFinalFileSystem(t *testing.T) {
	enrolled, other := newSigner(t), newSigner(t)
	fingerprints := []string{enrolled.fingerprint()}
	t.Run("a later layer removes the kernel image", func(t *testing.T) {
		ref := installerLayers(t, "amd64", map[string][]byte{kernel: enrolled.sign(t)},
			map[string][]byte{"usr/install/amd64/.wh.vmlinuz.efi": nil})
		if err := secureboot.CheckStaged(context.Background(), ref, fingerprints); !errors.Is(err, secureboot.ErrNotSigned) {
			t.Errorf("err %v, want ErrNotSigned", err)
		}
	})
	t.Run("a later layer replaces the kernel image with another key's", func(t *testing.T) {
		ref := installerLayers(t, "amd64", map[string][]byte{kernel: enrolled.sign(t)}, map[string][]byte{kernel: other.sign(t)})
		if err := secureboot.CheckStaged(context.Background(), ref, fingerprints); !errors.Is(err, secureboot.ErrNotSigned) {
			t.Errorf("err %v, want ErrNotSigned", err)
		}
	})
	t.Run("a later layer replaces an unsigned kernel image with the enrolled key's", func(t *testing.T) {
		ref := installerLayers(t, "amd64", map[string][]byte{kernel: other.sign(t)}, map[string][]byte{kernel: enrolled.sign(t)})
		if err := secureboot.CheckStaged(context.Background(), ref, fingerprints); err != nil {
			t.Errorf("err %v", err)
		}
	})
	t.Run("the kernel image is for another architecture", func(t *testing.T) {
		ref := installerLayers(t, "amd64", map[string][]byte{"usr/install/arm64/vmlinuz.efi": enrolled.sign(t)})
		if err := secureboot.CheckStaged(context.Background(), ref, fingerprints); !errors.Is(err, secureboot.ErrNotSigned) {
			t.Errorf("err %v, want ErrNotSigned", err)
		}
	})
}

func TestCheckStagedKeepsTheBinaryInTheScratchDir(t *testing.T) {
	s := newSigner(t)
	ref := installer(t, map[string][]byte{kernel: s.sign(t)})
	dir := t.TempDir()
	if err := secureboot.CheckStaged(context.Background(), ref, []string{s.fingerprint()}, secureboot.WithScratchDir(dir)); err != nil {
		t.Fatal(err)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("%d files left in the scratch dir", len(left))
	}
	missing := filepath.Join(dir, "missing")
	err := secureboot.CheckStaged(context.Background(), ref, []string{s.fingerprint()}, secureboot.WithScratchDir(missing))
	if err == nil || errors.Is(err, secureboot.ErrNotSigned) {
		t.Errorf("err %v, want a failure to keep the binary", err)
	}
}

// TestCheckSignatureRefusesCorruptedExecutables corrupts each word of the headers of a signed executable: none may
// stop the process, and each is refused or still verifies.
func TestCheckSignatureRefusesCorruptedExecutables(t *testing.T) {
	s := newSigner(t)
	signed := s.sign(t)
	for off := 0; off < 512; off += 2 {
		for _, word := range [][]byte{{0xFF, 0xFF}, {0x00, 0x00}} {
			bad := slices.Clone(signed)
			copy(bad[off:], word)
			if bytes.Equal(bad, signed) {
				continue
			}
			err := secureboot.CheckSignature(bytes.NewReader(bad), []string{s.fingerprint()}, "")
			if err != nil && !errors.Is(err, secureboot.ErrNotSigned) {
				t.Fatalf("offset %d: %v", off, err)
			}
		}
	}
}

// TestCheckStagedRefusesAChangedCodeSection flips one byte inside a section of an executable signed with the enrolled
// key, leaving its headers and certificate as they are: the signature no longer covers the file.
func TestCheckStagedRefusesAChangedCodeSection(t *testing.T) {
	s := newSigner(t)
	signed := s.sign(t)
	f, err := pe.NewFile(bytes.NewReader(signed))
	if err != nil {
		t.Fatal(err)
	}
	var section *pe.Section
	for _, sec := range f.Sections {
		if sec.Size > 0 {
			section = sec
			break
		}
	}
	if section == nil {
		t.Fatal("the test executable has no section with content")
	}
	changed := slices.Clone(signed)
	changed[section.Offset+section.Size/2] ^= 0xFF
	ref := installer(t, map[string][]byte{kernel: signed})
	if err := secureboot.CheckStaged(context.Background(), ref, []string{s.fingerprint()}); err != nil {
		t.Fatalf("the unchanged executable: %v", err)
	}
	ref = installer(t, map[string][]byte{kernel: changed})
	if err := secureboot.CheckStaged(context.Background(), ref, []string{s.fingerprint()}); !errors.Is(err, secureboot.ErrNotSigned) {
		t.Errorf("err %v, want ErrNotSigned", err)
	}
}

// TestCheckStagedHonoursOpaqueDirectories treats the opaque marker of a directory, which may be an ancestor of the
// kernel image's or the root, as hiding what earlier layers hold below it, but not what its own layer adds.
func TestCheckStagedHonoursOpaqueDirectories(t *testing.T) {
	s := newSigner(t)
	fingerprints := []string{s.fingerprint()}
	for _, dir := range []string{"usr/install/amd64", "usr/install", "usr", ""} {
		marker := path.Join(dir, ".wh..wh..opq")
		t.Run("hidden by "+marker, func(t *testing.T) {
			ref := installerLayers(t, "amd64", map[string][]byte{kernel: s.sign(t)}, map[string][]byte{marker: nil})
			if err := secureboot.CheckStaged(context.Background(), ref, fingerprints); !errors.Is(err, secureboot.ErrNotSigned) {
				t.Errorf("err %v, want ErrNotSigned", err)
			}
		})
		t.Run("added beside "+marker, func(t *testing.T) {
			ref := installerLayers(t, "amd64", map[string][]byte{marker: nil, kernel: s.sign(t)})
			if err := secureboot.CheckStaged(context.Background(), ref, fingerprints); err != nil {
				t.Errorf("err %v", err)
			}
		})
	}
	t.Run("a directory whiteout above the kernel image", func(t *testing.T) {
		ref := installerLayers(t, "amd64", map[string][]byte{kernel: s.sign(t)}, map[string][]byte{"usr/.wh.install": nil})
		if err := secureboot.CheckStaged(context.Background(), ref, fingerprints); !errors.Is(err, secureboot.ErrNotSigned) {
			t.Errorf("err %v, want ErrNotSigned", err)
		}
	})
	t.Run("an unsigned kernel image that a later layer removed", func(t *testing.T) {
		other := newSigner(t)
		ref := installerLayers(t, "amd64", map[string][]byte{kernel: other.sign(t)},
			map[string][]byte{"usr/install/amd64/.wh.vmlinuz.efi": nil}, map[string][]byte{kernel: s.sign(t)})
		if err := secureboot.CheckStaged(context.Background(), ref, fingerprints); err != nil {
			t.Errorf("err %v", err)
		}
	})
}

// TestCheckSignatureRefusesACertificateRecordWithoutALength refuses an executable whose certificate table holds a
// record of length 0, which the parser would take for a request of about 4 GiB, without allocating it.
func TestCheckSignatureRefusesACertificateRecordWithoutALength(t *testing.T) {
	s := newSigner(t)
	bad := s.sign(t)
	f, err := pe.NewFile(bytes.NewReader(bad))
	if err != nil {
		t.Fatal(err)
	}
	var table uint32
	switch h := f.OptionalHeader.(type) {
	case *pe.OptionalHeader64:
		table = h.DataDirectory[pe.IMAGE_DIRECTORY_ENTRY_SECURITY].VirtualAddress
	case *pe.OptionalHeader32:
		table = h.DataDirectory[pe.IMAGE_DIRECTORY_ENTRY_SECURITY].VirtualAddress
	}
	if table == 0 {
		t.Fatal("the signed executable has no certificate table")
	}
	copy(bad[table:], []byte{0, 0, 0, 0}) // the record's length; its revision stays 0x0200
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	err = secureboot.CheckSignature(bytes.NewReader(bad), []string{s.fingerprint()}, "")
	runtime.ReadMemStats(&after)
	if !errors.Is(err, secureboot.ErrNotSigned) {
		t.Errorf("err %v, want ErrNotSigned", err)
	}
	if got := after.TotalAlloc - before.TotalAlloc; got > 64<<20 {
		t.Errorf("%d bytes allocated for a refused executable", got)
	}
}

// brokenLayer serves its archive, then fails as a layer whose blob is unavailable or whose digest does not match
// fails once its stream is read to the end; closeErr fails the close.
type brokenLayer struct {
	v1.Layer
	archive  []byte
	readErr  error
	closeErr error
}

func (b brokenLayer) Uncompressed() (io.ReadCloser, error) {
	return &brokenReader{Reader: io.MultiReader(bytes.NewReader(b.archive), errReader{b.readErr}), err: b.closeErr}, nil
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) {
	if e.err == nil {
		return 0, io.EOF
	}
	return 0, e.err
}

type brokenReader struct {
	io.Reader
	err error
}

func (r *brokenReader) Close() error { return r.err }

// TestScanLayerRefusesALayerThatFailsAfterItsArchive reads each layer to its end: a failure past the end-of-archive
// marker, as a layer digest that does not match, or a failed close, is an error even when a signed kernel image was
// read before it.
func TestScanLayerRefusesALayerThatFailsAfterItsArchive(t *testing.T) {
	s := newSigner(t)
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	signed := s.sign(t)
	if err := tw.WriteHeader(&tar.Header{Name: kernel, Mode: 0o644, Size: int64(len(signed))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(signed); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	fingerprints := []string{s.fingerprint()}
	ok := brokenLayer{archive: archive.Bytes()}
	if err := secureboot.ScanLayer(ok, map[string]error{}, fingerprints, ""); err != nil {
		t.Fatalf("a sound layer: %v", err)
	}
	digest := errors.New("layer digest mismatch")
	if err := secureboot.ScanLayer(brokenLayer{archive: archive.Bytes(), readErr: digest}, map[string]error{}, fingerprints, ""); !errors.Is(err, digest) {
		t.Errorf("a layer that fails after its archive: err %v, want the digest error", err)
	}
	closing := errors.New("close failed")
	if err := secureboot.ScanLayer(brokenLayer{archive: archive.Bytes(), closeErr: closing}, map[string]error{}, fingerprints, ""); !errors.Is(err, closing) {
		t.Errorf("a layer that fails to close: err %v, want the close error", err)
	}
}

// TestCheckStagedRefusesWhatAnAncestorThatIsNoDirectoryHides takes a kernel image that a later layer put beyond a regular
// file or a symbolic link in place of one of its directories for gone, and a link in place of the kernel image itself
// for unverified; a sibling directory is not affected.
func TestCheckStagedRefusesWhatAnAncestorThatIsNoDirectoryHides(t *testing.T) {
	s := newSigner(t)
	fingerprints := []string{s.fingerprint()}
	signed := tarEntry{hdr: tar.Header{Name: kernel, Mode: 0o644, Size: int64(len(s.sign(t)))}, data: s.sign(t)}
	file := func(name string) tarEntry {
		return tarEntry{hdr: tar.Header{Name: name, Mode: 0o644, Size: 1}, data: []byte("x")}
	}
	link := func(name string, flag byte) tarEntry {
		return tarEntry{hdr: tar.Header{Name: name, Typeflag: flag, Linkname: "elsewhere", Mode: 0o777}}
	}
	for name, replacement := range map[string]tarEntry{
		"usr/install/amd64 as a file":     file("usr/install/amd64"),
		"usr/install as a file":           file("usr/install"),
		"usr as a symbolic link":          link("usr", tar.TypeSymlink),
		"usr/install as a symbolic link":  link("usr/install", tar.TypeSymlink),
		"usr/install/amd64 as a hardlink": link("usr/install/amd64", tar.TypeLink),
	} {
		t.Run(name, func(t *testing.T) {
			ref := installerEntries(t, "amd64", []tarEntry{signed}, []tarEntry{replacement})
			if err := secureboot.CheckStaged(context.Background(), ref, fingerprints); !errors.Is(err, secureboot.ErrNotSigned) {
				t.Errorf("err %v, want ErrNotSigned", err)
			}
		})
	}
	for _, flag := range []byte{tar.TypeSymlink, tar.TypeLink} {
		t.Run("the kernel image as a link", func(t *testing.T) {
			ref := installerEntries(t, "amd64", []tarEntry{link(kernel, flag)})
			if err := secureboot.CheckStaged(context.Background(), ref, fingerprints); !errors.Is(err, secureboot.ErrNotSigned) {
				t.Errorf("err %v, want ErrNotSigned", err)
			}
		})
	}
	t.Run("a sibling directory replaced by a file", func(t *testing.T) {
		ref := installerEntries(t, "amd64", []tarEntry{signed}, []tarEntry{file("usr/install/arm64"), file("usr/installer")})
		if err := secureboot.CheckStaged(context.Background(), ref, fingerprints); err != nil {
			t.Errorf("err %v", err)
		}
	})
}

// TestCheckSignatureRefusesACertificateRecordFirmwareCannotUse changes only the revision or the type of the certificate
// record of an executable signed with the enrolled key: the signature still verifies, but firmware does not accept
// the record.
func TestCheckSignatureRefusesACertificateRecordFirmwareCannotUse(t *testing.T) {
	s := newSigner(t)
	signed := s.sign(t)
	table := certificateTable(t, signed)
	if err := secureboot.CheckSignature(bytes.NewReader(signed), []string{s.fingerprint()}, ""); err != nil {
		t.Fatalf("the signed executable: %v", err)
	}
	for name, change := range map[string]struct {
		offset int
		value  []byte
	}{
		"revision":         {4, []byte{0x00, 0x01}},
		"type":             {6, []byte{0xF1, 0x0E}},
		"type of no value": {6, []byte{0x00, 0x00}},
	} {
		t.Run(name, func(t *testing.T) {
			bad := slices.Clone(signed)
			copy(bad[int(table)+change.offset:], change.value)
			if err := secureboot.CheckSignature(bytes.NewReader(bad), []string{s.fingerprint()}, ""); !errors.Is(err, secureboot.ErrNotSigned) {
				t.Errorf("err %v, want ErrNotSigned", err)
			}
		})
	}
}

// certificateTable is the file offset of the certificate table of the executable.
func certificateTable(t *testing.T, executable []byte) uint32 {
	t.Helper()
	f, err := pe.NewFile(bytes.NewReader(executable))
	if err != nil {
		t.Fatal(err)
	}
	switch h := f.OptionalHeader.(type) {
	case *pe.OptionalHeader64:
		return h.DataDirectory[pe.IMAGE_DIRECTORY_ENTRY_SECURITY].VirtualAddress
	case *pe.OptionalHeader32:
		return h.DataDirectory[pe.IMAGE_DIRECTORY_ENTRY_SECURITY].VirtualAddress
	}
	t.Fatal("the executable has no optional header")
	return 0
}

// TestCheckStagedMasksWithinTheLayerAndKeepsMetadataDirectories hides a kernel image behind an ancestor that its own
// layer makes a file or a link, in either order, keeps it behind directory entries that only carry metadata, and drops
// it where a later layer puts a directory on its path.
func TestCheckStagedMasksWithinTheLayerAndKeepsMetadataDirectories(t *testing.T) {
	s := newSigner(t)
	fingerprints := []string{s.fingerprint()}
	signed := tarEntry{hdr: tar.Header{Name: kernel, Mode: 0o644, Size: int64(len(s.sign(t)))}, data: s.sign(t)}
	symlink := tarEntry{hdr: tar.Header{Name: "usr/install/amd64", Typeflag: tar.TypeSymlink, Linkname: "elsewhere", Mode: 0o777}}
	file := tarEntry{hdr: tar.Header{Name: "usr/install", Mode: 0o644, Size: 1}, data: []byte("x")}
	dir := func(name string) tarEntry {
		return tarEntry{hdr: tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0o755}}
	}
	refused := map[string][]tarEntry{
		"the kernel image, then a link to its directory": {signed, symlink},
		"a link to its directory, then the kernel image": {symlink, signed},
		"the kernel image, then a file for usr/install":  {signed, file},
		"a file for usr/install, then the kernel image":  {file, signed},
	}
	for name, entries := range refused {
		t.Run(name, func(t *testing.T) {
			ref := installerEntries(t, "amd64", entries)
			if err := secureboot.CheckStaged(context.Background(), ref, fingerprints); !errors.Is(err, secureboot.ErrNotSigned) {
				t.Errorf("err %v, want ErrNotSigned", err)
			}
		})
	}
	t.Run("directory entries that only carry metadata", func(t *testing.T) {
		ref := installerEntries(t, "amd64", []tarEntry{signed},
			[]tarEntry{dir("usr"), dir("usr/install"), dir("usr/install/amd64")}, []tarEntry{dir("usr/install/amd64/")})
		if err := secureboot.CheckStaged(context.Background(), ref, fingerprints); err != nil {
			t.Errorf("err %v", err)
		}
	})
	t.Run("a directory on the kernel image's path", func(t *testing.T) {
		ref := installerEntries(t, "amd64", []tarEntry{signed}, []tarEntry{dir(kernel)})
		if err := secureboot.CheckStaged(context.Background(), ref, fingerprints); !errors.Is(err, secureboot.ErrNotSigned) {
			t.Errorf("err %v, want ErrNotSigned", err)
		}
	})
}
