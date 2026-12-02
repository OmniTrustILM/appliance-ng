package certs

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"time"
)

// ErrNoName is a certificate without a DNS or IP name to verify it against.
var ErrNoName = errors.New("the certificate names no DNS name or IP address")

// PinnedTLSConfig returns a TLS client configuration that trusts the leaf certificate der alone: it is the only root,
// verified against a name it carries at a time within its validity, so an expired certificate still passes.
func PinnedTLSConfig(der []byte) (*tls.Config, error) {
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("parse the certificate: %w", err)
	}
	var name string
	switch {
	case len(leaf.DNSNames) > 0:
		name = leaf.DNSNames[0]
	case len(leaf.IPAddresses) > 0:
		name = leaf.IPAddresses[0].String()
	default:
		return nil, ErrNoName
	}
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    roots,
		ServerName: name,
		Time:       func() time.Time { return leaf.NotBefore },
	}, nil
}
