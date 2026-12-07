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
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// ErrNotSigned is an installer image whose kernel image is not signed by an enrolled key.
var ErrNotSigned = errors.New("the installer image is not signed by an enrolled key")

// CheckStaged refuses with ErrNotSigned unless every kernel image (usr/install/<arch>/vmlinuz.efi) of the installer
// image installerRef is signed by a certificate whose SHA-256 fingerprint, as colon-separated upper-case hex, is
// among enrolled. Any other error says the image could not be read; the image is not accepted then either. opts
// reach the registry the image is pulled from.
func CheckStaged(ctx context.Context, installerRef string, enrolled []string, opts ...remote.Option) error {
	ref, err := name.ParseReference(installerRef)
	if err != nil {
		return fmt.Errorf("installer image reference: %w", err)
	}
	img, err := remote.Image(ref, append([]remote.Option{remote.WithContext(ctx)}, opts...)...)
	if err != nil {
		return fmt.Errorf("pull the installer image: %w", err)
	}
	layers, err := img.Layers()
	if err != nil {
		return fmt.Errorf("read the installer image: %w", err)
	}
	checked := 0
	for _, l := range layers {
		n, err := checkLayer(l, enrolled)
		if err != nil {
			return err
		}
		checked += n
	}
	if checked == 0 {
		return fmt.Errorf("%w: it carries no kernel image", ErrNotSigned)
	}
	return nil
}

// checkLayer checks the kernel images of l and returns how many it holds.
func checkLayer(l v1.Layer, enrolled []string) (int, error) {
	rc, err := l.Uncompressed()
	if err != nil {
		return 0, fmt.Errorf("read a layer of the installer image: %w", err)
	}
	defer func() { _ = rc.Close() }()
	checked := 0
	tr := tar.NewReader(rc)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return checked, nil
		}
		if err != nil {
			return checked, fmt.Errorf("read a layer of the installer image: %w", err)
		}
		if !isKernelImage(h.Name) {
			continue
		}
		if err := checkSignature(tr, enrolled); err != nil {
			return checked, fmt.Errorf("%s: %w", path.Clean(h.Name), err)
		}
		checked++
	}
}

// isKernelImage tells whether the layer file name is usr/install/<arch>/vmlinuz.efi.
func isKernelImage(file string) bool {
	parts := strings.Split(path.Clean(file), "/")
	return len(parts) == 4 && parts[0] == "usr" && parts[1] == "install" && parts[3] == "vmlinuz.efi"
}

// checkSignature refuses with ErrNotSigned unless the executable pe is signed by a certificate among enrolled. The
// signature is checked against the certificate with that fingerprint that the signature carries, over the whole file,
// so the file is kept on disk while it is hashed.
func checkSignature(pe io.Reader, enrolled []string) error {
	f, err := os.CreateTemp("", "kernel-image-*.efi")
	if err != nil {
		return fmt.Errorf("keep the kernel image: %w", err)
	}
	defer func() { _ = f.Close(); _ = os.Remove(f.Name()) }()
	if _, err := io.Copy(f, pe); err != nil {
		return fmt.Errorf("read the kernel image: %w", err)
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
