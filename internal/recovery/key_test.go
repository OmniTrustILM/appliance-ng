package recovery

import (
	"context"
	"errors"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/kube"
)

func recipientSecret(value string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: kube.SystemNamespace, Name: RecipientSecret},
		Data:       map[string][]byte{RecipientKey: []byte(value)},
	}
}

func TestStoredRecipient(t *testing.T) {
	ctx := context.Background()
	if _, err := StoredRecipient(ctx, fake.NewClientBuilder().Build()); !errors.Is(err, ErrNoRecipient) {
		t.Errorf("without the Secret: %v", err)
	}
	if _, err := StoredRecipient(ctx, fake.NewClientBuilder().WithObjects(recipientSecret("")).Build()); !errors.Is(err, ErrNoRecipient) {
		t.Errorf("with an empty Secret: %v", err)
	}
	got, err := StoredRecipient(ctx, fake.NewClientBuilder().WithObjects(recipientSecret("age1abc")).Build())
	if err != nil || got != "age1abc" {
		t.Errorf("got %q, %v", got, err)
	}
	failing := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return errors.New("connection refused")
		},
	}).Build()
	if _, err := StoredRecipient(ctx, failing); err == nil || errors.Is(err, ErrNoRecipient) {
		t.Errorf("with a failing client: %v", err)
	}
}

func TestStoredKitAndIssuance(t *testing.T) {
	first, err := NewIssuance()
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewIssuance()
	if err != nil || first == second || len(first) != 32 {
		t.Fatalf("issuances %q and %q, %v", first, second, err)
	}
	secret := recipientSecret("age1abc")
	secret.Data[IssuanceKey] = []byte(first)
	got, err := StoredKit(context.Background(), fake.NewClientBuilder().WithObjects(secret).Build())
	if err != nil || got != (Stored{Recipient: "age1abc", Issuance: first}) {
		t.Errorf("got %+v, %v", got, err)
	}
}

func TestHandedOut(t *testing.T) {
	stored := Stored{Recipient: "age1abc", Issuance: "one"}
	cases := map[string]struct {
		st   *v1alpha1.RecoveryKitStatus
		want bool
	}{
		"no status":           {nil, false},
		"same kit":            {&v1alpha1.RecoveryKitStatus{Recipient: "age1abc", Issuance: "one"}, true},
		"another issuance":    {&v1alpha1.RecoveryKitStatus{Recipient: "age1abc", Issuance: "two"}, false},
		"another recipient":   {&v1alpha1.RecoveryKitStatus{Recipient: "age1xyz", Issuance: "one"}, false},
		"confirmed elsewhere": {&v1alpha1.RecoveryKitStatus{Recipient: "age1xyz", Issuance: "two", Confirmed: true}, false},
	}
	for name, c := range cases {
		if got := HandedOut(c.st, stored); got != c.want {
			t.Errorf("%s: HandedOut = %v, want %v", name, got, c.want)
		}
	}
}

func TestUsable(t *testing.T) {
	stored := Stored{Recipient: "age1abc", Issuance: "one"}
	for st, want := range map[*v1alpha1.RecoveryKitStatus]bool{
		nil:                                     false,
		{Recipient: "age1abc", Issuance: "one"}: false,
		{Recipient: "age1abc", Issuance: "one", Confirmed: true}:   true,
		{Recipient: "age1xyz", Issuance: "one", Confirmed: true}:   false,
		{Recipient: "age1abc", Issuance: "other", Confirmed: true}: false,
	} {
		if got := Usable(st, stored); got != want {
			t.Errorf("Usable(%+v) = %v, want %v", st, got, want)
		}
	}
}

func TestKitReissueWarning(t *testing.T) {
	kit := &v1alpha1.RecoveryKitStatus{Server: "https://192.0.2.10:6443", TalosEndpoints: []string{"192.0.2.10", "192.0.2.11"}}
	for _, tc := range []struct {
		name      string
		st        *v1alpha1.RecoveryKitStatus
		server    string
		endpoints []string
		want      bool
	}{
		{"no kit", nil, "https://192.0.2.100:6443", []string{"192.0.2.10"}, false},
		{"unchanged", kit, "https://192.0.2.10:6443", []string{"192.0.2.11", "192.0.2.10"}, false},
		{"cluster address set", kit, "https://192.0.2.100:6443", []string{"192.0.2.10", "192.0.2.11"}, true},
		{"voting node added", kit, "https://192.0.2.10:6443", []string{"192.0.2.10", "192.0.2.11", "192.0.2.12"}, true},
		{"voting node removed", kit, "https://192.0.2.10:6443", []string{"192.0.2.10"}, true},
		{"kit without targets", &v1alpha1.RecoveryKitStatus{Recipient: "age1"}, "https://192.0.2.100:6443", []string{"192.0.2.10"}, false},
	} {
		if got := ReissueRecommended(tc.st, tc.server, tc.endpoints); got != tc.want {
			t.Errorf("%s: reissue recommended = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestKitOutOfDateAfterJoin(t *testing.T) {
	confirmed := func() *v1alpha1.RecoveryKitStatus {
		return &v1alpha1.RecoveryKitStatus{Recipient: "age1abc", Issuance: "one", Confirmed: true,
			Nodes: []string{"ilm1", "ilm2"}, ConfirmedNodes: []string{"ilm1", "ilm2"}}
	}
	for _, tc := range []struct {
		name  string
		st    *v1alpha1.RecoveryKitStatus
		nodes []string
		want  bool
	}{
		{"no kit", nil, []string{"ilm1"}, false},
		{"covers every node", confirmed(), []string{"ilm2", "ilm1"}, false},
		{"node removed", confirmed(), []string{"ilm1"}, false},
		{"node joined", confirmed(), []string{"ilm1", "ilm2", "ilm3"}, true},
		{"first kit not confirmed yet", &v1alpha1.RecoveryKitStatus{Recipient: "age1abc", Nodes: []string{"ilm1"}}, []string{"ilm1", "ilm2"}, false},
		{"kit from before the entries", &v1alpha1.RecoveryKitStatus{Recipient: "age1abc", Confirmed: true}, []string{"ilm1"}, true},
	} {
		if got := OutOfDate(tc.st, tc.nodes); got != tc.want {
			t.Errorf("%s: OutOfDate = %v, want %v", tc.name, got, tc.want)
		}
	}

	// A replaced node leaves the kit, so the node that takes its place, under the same name, is not covered.
	st := confirmed()
	if !Covers(st, "ilm2") || Covers(st, "ilm3") || Covers(nil, "ilm2") {
		t.Error("Covers is wrong")
	}
	ForgetNode(st, "ilm2")
	ForgetNode(nil, "ilm2")
	if !OutOfDate(st, []string{"ilm1", "ilm2"}) || slices.Contains(st.Nodes, "ilm2") || slices.Contains(st.ConfirmedNodes, "ilm2") {
		t.Errorf("after replacing ilm2: %+v", st)
	}
}

func TestKitConfirmationClearsOutOfDate(t *testing.T) {
	nodes := []string{"ilm1", "ilm2"}
	st := &v1alpha1.RecoveryKitStatus{Recipient: "age1abc", Issuance: "one", Confirmed: true, Nodes: []string{"ilm1"}, ConfirmedNodes: []string{"ilm1"}}
	if !OutOfDate(st, nodes) {
		t.Fatal("the kit is not out of date after ilm2 joined")
	}

	// A new kit covers ilm2, but the administrator holds the old one until confirming the new one.
	st = Issued(st, v1alpha1.RecoveryKitStatus{Recipient: "age1abc", Issuance: "two", Nodes: nodes})
	if st.Confirmed || !OutOfDate(st, nodes) {
		t.Errorf("a new kit not yet confirmed: %+v is not out of date", st)
	}

	Confirm(st)
	if !st.Confirmed || OutOfDate(st, nodes) {
		t.Errorf("the confirmed kit %+v is still out of date", st)
	}

	// Every node the confirmed kit covered was replaced: the kit issued since stays out of date until confirmed.
	st = &v1alpha1.RecoveryKitStatus{Confirmed: true, Nodes: []string{"ilm1"}, ConfirmedNodes: []string{"ilm1"}}
	ForgetNode(st, "ilm1")
	st = Issued(st, v1alpha1.RecoveryKitStatus{Nodes: []string{"ilm1"}})
	if !OutOfDate(st, []string{"ilm1"}) {
		t.Errorf("a kit issued after every confirmed node was replaced, %+v, is not out of date", st)
	}
	if st = Issued(st, v1alpha1.RecoveryKitStatus{Nodes: []string{"ilm1"}}); !OutOfDate(st, []string{"ilm1"}) {
		t.Errorf("a second kit issued before confirming, %+v, is not out of date", st)
	}
	Confirm(st)
	if OutOfDate(st, []string{"ilm1"}) {
		t.Errorf("the confirmed kit %+v is still out of date", st)
	}

	// The first kit takes no confirmed nodes from before.
	if first := Issued(nil, v1alpha1.RecoveryKitStatus{Nodes: nodes}); first.ConfirmedNodes != nil || first.ConfirmedBefore || OutOfDate(first, nodes) {
		t.Errorf("first kit %+v", first)
	}
}
