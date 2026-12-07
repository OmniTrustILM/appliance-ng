package secureboot

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"debug/pe"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/foxboron/go-uefi/authenticode"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// ErrNotSigned is an installer image whose boot binaries are not signed by an enrolled key.
var ErrNotSigned = errors.New("the installer image is not signed by an enrolled key")

// Option changes how CheckStaged reads the image.
type Option func(*checkOptions)

type checkOptions struct {
	remote  []remote.Option
	scratch string
}

// WithRegistry passes opts to the pull of the image, as the registry it comes from needs them.
func WithRegistry(opts ...remote.Option) Option {
	return func(o *checkOptions) { o.remote = append(o.remote, opts...) }
}

// WithScratchDir keeps the binary being checked in dir, which must be writable, instead of the temporary directory.
func WithScratchDir(dir string) Option {
	return func(o *checkOptions) { o.scratch = dir }
}

// installDir is where the installer image keeps the boot binaries of an architecture, as usr/install/<arch>.
const installDir = "usr/install"

// The boot binaries the firmware verifies: the kernel image the installer image must carry, and the boot loader.
const (
	kernelImage = "vmlinuz.efi"
	bootLoader  = "systemd-boot.efi"
)

// CheckStaged refuses with ErrNotSigned unless every boot binary (usr/install/<arch>/vmlinuz.efi and
// systemd-boot.efi) in the final file system of the installer image installerRef, as its layers leave it with their
// whiteouts and opaque directories applied, is signed by a certificate whose SHA-256 fingerprint, as colon-separated upper-case hex, is among enrolled, and the image carries the kernel image of
// its architecture. Any other error says the image could not be read; the image is not accepted then either.
func CheckStaged(ctx context.Context, installerRef string, enrolled []string, opts ...Option) error {
	var o checkOptions
	for _, opt := range opts {
		opt(&o)
	}
	ref, err := name.ParseReference(installerRef)
	if err != nil {
		return fmt.Errorf("installer image reference: %w", err)
	}
	img, err := remote.Image(ref, append([]remote.Option{remote.WithContext(ctx)}, o.remote...)...)
	if err != nil {
		return fmt.Errorf("pull the installer image: %w", err)
	}
	cfg, err := img.ConfigFile()
	if err != nil {
		return fmt.Errorf("read the installer image: %w", err)
	}
	layers, err := img.Layers()
	if err != nil {
		return fmt.Errorf("read the installer image: %w", err)
	}
	// final holds the boot binaries the layers so far leave in the file system, each with the outcome of its check.
	final := map[string]error{}
	for _, l := range layers {
		if err := scanLayer(l, final, enrolled, o.scratch); err != nil {
			return err
		}
	}
	kernels := map[string]bool{}
	for file, err := range final {
		if err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
		if arch, _ := bootBinary(file); path.Base(file) == kernelImage {
			kernels[arch] = true
		}
	}
	if !hasKernel(kernels, cfg.Architecture) {
		return fmt.Errorf("%w: it carries no kernel image for its architecture", ErrNotSigned)
	}
	return nil
}

// underNotDir tells whether a proper ancestor of file is one of notDirs.
func underNotDir(file string, notDirs map[string]bool) bool {
	for dir := path.Dir(file); dir != "." && dir != "/"; dir = path.Dir(dir) {
		if notDirs[dir] {
			return true
		}
	}
	return false
}

// opaque is the name of the marker that hides what the layers below hold in its directory.
const opaque = ".wh..wh..opq"

// scanLayer applies the layer l to final: the files it whites out, and the boot binaries in directories it makes
// opaque, are removed from what lower layers left, then the boot binaries it holds are checked and put in. What the
// layer adds survives its own markers whatever the order in the archive. A failure to read is returned; a boot binary
// that is not signed by an enrolled key is kept in final with ErrNotSigned, as a later layer may remove it.
func scanLayer(l v1.Layer, final map[string]error, enrolled []string, scratch string) (err error) {
	rc, err := l.Uncompressed()
	if err != nil {
		return fmt.Errorf("read a layer of the installer image: %w", err)
	}
	defer func() {
		if cerr := rc.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("read a layer of the installer image: %w", cerr)
		}
	}()
	var removed []func(file string) bool
	added := map[string]error{}
	// notDirs are the paths the layer makes anything but a directory: nothing below them is reachable any more.
	notDirs := map[string]bool{}
	tr := tar.NewReader(rc)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read a layer of the installer image: %w", err)
		}
		name := strings.TrimPrefix(path.Clean(h.Name), "/")
		dir, base := path.Split(name)
		dir = strings.TrimSuffix(dir, "/")
		switch {
		case base == opaque:
			removed = append(removed, func(file string) bool { return dir == "" || strings.HasPrefix(file, dir+"/") })
		case strings.HasPrefix(base, ".wh."):
			target := path.Join(dir, strings.TrimPrefix(base, ".wh."))
			removed = append(removed, func(file string) bool { return file == target || strings.HasPrefix(file, target+"/") })
		default:
			if h.Typeflag != tar.TypeDir {
				notDirs[name] = true
			}
			if _, ok := bootBinary(name); !ok {
				continue
			}
			if h.Typeflag != tar.TypeReg {
				added[name] = fmt.Errorf("%w: not a regular file", ErrNotSigned)
				continue
			}
			err := checkSignature(tr, enrolled, scratch)
			if err != nil && !errors.Is(err, ErrNotSigned) {
				return fmt.Errorf("%s: %w", name, err)
			}
			added[name] = err
		}
	}
	for file := range final {
		if slices.ContainsFunc(removed, func(gone func(string) bool) bool { return gone(file) }) || underNotDir(file, notDirs) {
			delete(final, file)
		}
	}
	maps.Copy(final, added)
	// Drain what the archive reader left, so that the layer's digest is verified.
	if _, err := io.Copy(io.Discard, rc); err != nil {
		return fmt.Errorf("read a layer of the installer image: %w", err)
	}
	return nil
}

// hasKernel tells whether kernels, by architecture, holds the kernel image of arch, or of any when arch is empty.
func hasKernel(kernels map[string]bool, arch string) bool {
	if arch != "" {
		return kernels[arch]
	}
	for _, found := range kernels {
		if found {
			return true
		}
	}
	return false
}

// bootBinary tells whether the file name in the image is usr/install/<arch>/vmlinuz.efi or systemd-boot.efi, and
// returns the architecture.
func bootBinary(file string) (string, bool) {
	rest, ok := strings.CutPrefix(path.Clean(file), installDir+"/")
	arch, base, found := strings.Cut(rest, "/")
	return arch, ok && found && (base == kernelImage || base == bootLoader)
}

// checkSignature refuses with ErrNotSigned unless the executable pe is signed by a certificate among enrolled. The
// signature is checked against the certificate with that fingerprint that the signature carries, over the whole file,
// so the file is kept on disk, in scratch or the temporary directory, while it is hashed. A file the parser chokes on
// is refused, not allowed to stop the process.
func checkSignature(pe io.Reader, enrolled []string, scratch string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%w: malformed executable: %v", ErrNotSigned, r)
		}
	}()
	f, err := os.CreateTemp(scratch, ".boot-binary-*")
	if err != nil {
		return fmt.Errorf("keep the boot binary: %w", err)
	}
	defer func() { _ = f.Close(); _ = os.Remove(f.Name()) }()
	if _, err := io.Copy(f, pe); err != nil {
		return fmt.Errorf("read the boot binary: %w", err)
	}
	if err := checkCertificateTable(f); err != nil {
		return fmt.Errorf("%w: %w", ErrNotSigned, err)
	}
	bin, err := authenticode.Parse(f)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNotSigned, err)
	}
	sigs, err := bin.Signatures()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNotSigned, err)
	}
	for _, sig := range sigs {
		auth, err := authenticode.ParseAuthenticode(sig.Certificate)
		if err != nil {
			continue
		}
		for _, cert := range auth.Pkcs.Certs {
			if !isEnrolled(cert, enrolled) {
				continue
			}
			if ok, err := bin.Verify(cert); ok && err == nil {
				return nil
			}
		}
	}
	return ErrNotSigned
}

// isEnrolled tells whether the SHA-256 fingerprint of cert is among enrolled.
func isEnrolled(cert *x509.Certificate, enrolled []string) bool {
	got := fingerprint(cert.Raw)
	for _, want := range enrolled {
		if strings.EqualFold(want, got) {
			return true
		}
	}
	return false
}

// fingerprint is the SHA-256 fingerprint of der as colon-separated upper-case hex, the form a release pins.
func fingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	parts := make([]string, len(sum))
	for i, b := range sum {
		parts[i] = fmt.Sprintf("%02X", b)
	}
	return strings.Join(parts, ":")
}

// winCertificateHeader is the size of the header of a certificate record: its length, revision and type.
const winCertificateHeader = 8

// checkCertificateTable refuses an executable whose certificate table is not a sequence of well-formed records,
// before the parser sizes a buffer from a record's length: each must hold its header, lie within the table and, but
// the last, end on an 8-byte boundary.
func checkCertificateTable(f *os.File) error {
	pf, err := pe.NewFile(f)
	if err != nil {
		return fmt.Errorf("read the executable: %w", err)
	}
	var dd pe.DataDirectory
	switch h := pf.OptionalHeader.(type) {
	case *pe.OptionalHeader64:
		dd = h.DataDirectory[pe.IMAGE_DIRECTORY_ENTRY_SECURITY]
	case *pe.OptionalHeader32:
		dd = h.DataDirectory[pe.IMAGE_DIRECTORY_ENTRY_SECURITY]
	default:
		return errors.New("the executable has no optional header")
	}
	if dd.Size == 0 {
		return nil
	}
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("read the executable: %w", err)
	}
	if int64(dd.VirtualAddress)+int64(dd.Size) > info.Size() {
		return errors.New("the certificate table lies beyond the end of the file")
	}
	table := make([]byte, dd.Size)
	if _, err := f.ReadAt(table, int64(dd.VirtualAddress)); err != nil {
		return fmt.Errorf("read the certificate table: %w", err)
	}
	for len(table) > 0 {
		if len(table) < winCertificateHeader {
			return errors.New("the certificate table ends inside a record")
		}
		length := binary.LittleEndian.Uint32(table)
		if length < winCertificateHeader || uint64(length) > uint64(len(table)) {
			return fmt.Errorf("a certificate record of %d bytes does not fit the certificate table", length)
		}
		step := min((uint64(length)+7)&^7, uint64(len(table)))
		table = table[step:]
	}
	return nil
}
