package release

import (
	"strings"
	"testing"
)

// unlicensed ships two broker images and declares no licence for them.
func unlicensed() *Manifest {
	return &Manifest{Images: []Image{
		{Ref: "registry.example/ilm-private/pkcs11-sidecar-yubihsm:1@sha256:aa", Digest: "sha256:aa"},
		{Ref: "registry.example/ilm-private/pkcs11-sidecar-softhsm:1@sha256:bb", Digest: "sha256:bb"},
		{Ref: "registry.example/ilm/other:1", Digest: "sha256:cc"},
	}}
}

func TestCheckBrokerLicenceFailsWithoutDeclaration(t *testing.T) {
	err := CheckBrokerLicence(unlicensed())
	if err == nil {
		t.Fatal("want an error for the sidecar images without a licence")
	}
	for _, want := range []string{"pkcs11-sidecar-yubihsm", "pkcs11-sidecar-softhsm", "licence"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "other") {
		t.Errorf("error %q names an image without the broker", err)
	}
}

func TestCheckBrokerLicenceFailsOnABlankDeclaration(t *testing.T) {
	m := unlicensed()
	m.Hsm = &HsmImages{BrokerLicense: " \t\n"}
	if err := CheckBrokerLicence(m); err == nil {
		t.Fatal("a blank licence declaration counts as none, want an error")
	}
}

func TestCheckBrokerLicencePassesWhenDeclared(t *testing.T) {
	m := &Manifest{
		Images: []Image{{Ref: "registry.example/ilm-private/pkcs11-sidecar-softhsm:1@sha256:aa", Digest: "sha256:aa"}},
		Hsm:    &HsmImages{BrokerLicense: "LICENSE-otpki"},
	}
	if err := CheckBrokerLicence(m); err != nil {
		t.Fatal(err)
	}
}

func TestCheckBrokerLicencePassesWithoutBroker(t *testing.T) {
	m := &Manifest{Images: []Image{{Ref: "registry.example/ilm/other:1", Digest: "sha256:aa"}}}
	if err := CheckBrokerLicence(m); err != nil {
		t.Fatal(err)
	}
}
