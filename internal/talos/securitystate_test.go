package talos

import (
	"context"
	"testing"

	"github.com/siderolabs/talos/pkg/machinery/resources/runtime"
)

func TestSecurityState(t *testing.T) {
	n := &node{st: newState(t)}
	if _, err := n.SecurityState(context.Background()); err == nil {
		t.Fatal("no error without the resource")
	}
	r := runtime.NewSecurityStateSpec(runtime.NamespaceName)
	r.TypedSpec().SecureBoot = true
	r.TypedSpec().BootedWithUKI = true
	r.TypedSpec().PCRSigningKeyFingerprint = "1C:34"
	if err := n.st.Create(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	got, err := n.SecurityState(context.Background())
	if err != nil || got != (SecurityState{SecureBoot: true, BootedWithUKI: true, PCRSigningKeyFingerprint: "1C:34"}) {
		t.Fatalf("got %+v, %v", got, err)
	}
}
