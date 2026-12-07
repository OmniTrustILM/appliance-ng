package secureboot

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"

	"github.com/foxboron/go-uefi/authenticode"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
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
// systemd-boot.efi) in the final file system of the installer image installerRef is signed by a certificate whose
// SHA-256 fingerprint, as colon-separated upper-case hex, is among enrolled, and the image carries the kernel image of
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
	rc := mutate.Extract(img)
	defer func() { _ = rc.Close() }()
	kernels := map[string]bool{}
	tr := tar.NewReader(rc)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read the installer image: %w", err)
		}
		arch, ok := bootBinary(h.Name)
		if !ok {
			continue
		}
		if err := checkSignature(tr, enrolled, o.scratch); err != nil {
			return fmt.Errorf("%s: %w", path.Clean(h.Name), err)
		}
		kernels[arch] = kernels[arch] || path.Base(h.Name) == kernelImage
	}
	if !hasKernel(kernels, cfg.Architecture) {
		return fmt.Errorf("%w: it carries no kernel image for its architecture", ErrNotSigned)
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
