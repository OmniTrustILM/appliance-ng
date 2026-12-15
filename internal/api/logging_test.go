package api

import (
	"context"
	"net/http"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
)

const pathLogging = "/appliance/api/v1/logging"

func debugPath(component string) string { return pathLogging + "/debug/" + component }

func getLogging(t *testing.T, h *harness, s *session) map[DebugComponentName]DebugComponent {
	t.Helper()
	rec := h.request(http.MethodGet, pathLogging, nil, s)
	wantStatus(t, rec, http.StatusOK)
	var got LoggingSettings
	decode(t, rec, &got)
	out := map[DebugComponentName]DebugComponent{}
	for _, c := range got.Components {
		out[c.Component] = c
	}
	return out
}

func TestDebugLoggingOnAndOff(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	installedAppliance(t)

	got := getLogging(t, h, s)
	if len(got) != 3 || !got[Manager].Available || !got[Ilm].Available || !got[Keycloak].Available || got[Ilm].DebugUntil != nil {
		t.Fatalf("components %+v, want all three available and off", got)
	}

	wantStatus(t, h.request(http.MethodPut, debugPath("ilm"), DebugLoggingRequest{Duration: DebugLoggingRequestDurationN4h}, s), http.StatusAccepted)
	want := h.now.Add(4 * time.Hour).UTC().Truncate(time.Second)
	spec := getAppliance(t).Spec
	if spec.Logging == nil || len(spec.Logging.Debug) != 1 || !spec.Logging.Debug[0].Until.Time.Equal(want) {
		t.Fatalf("spec.logging = %+v, want ilm until %v", spec.Logging, want)
	}
	if until := getLogging(t, h, s)[Ilm].DebugUntil; until == nil || !until.Equal(want) {
		t.Errorf("GET debugUntil = %v, want %v", until, want)
	}
	e := h.entry(string(AuditEntryActionLoggingDebugOn))
	if e.Result != "success" || e.Details["component"] != "ilm" || e.Details["until"] != want.Format(time.RFC3339) || len(e.Paths) != 1 {
		t.Errorf("audit entry %+v, want the turn-on of ilm until %v", e, want)
	}

	// Turning it on again replaces the end.
	wantStatus(t, h.request(http.MethodPut, debugPath("ilm"), DebugLoggingRequest{Duration: DebugLoggingRequestDurationN15m}, s), http.StatusAccepted)
	if until := getLogging(t, h, s)[Ilm].DebugUntil; until == nil || !until.Equal(h.now.Add(15*time.Minute).UTC().Truncate(time.Second)) {
		t.Errorf("debugUntil = %v, want 15 minutes from now", until)
	}

	wantStatus(t, h.request(http.MethodDelete, debugPath("ilm"), nil, s), http.StatusAccepted)
	if getAppliance(t).Spec.Logging != nil {
		t.Error("spec.logging kept after the turn-off")
	}
	if e := h.entry(string(AuditEntryActionLoggingDebugOff)); e.Details["component"] != "ilm" || len(e.Paths) != 1 {
		t.Errorf("audit entry %+v, want the turn-off of ilm", e)
	}
	// Turning off a component that is not on changes nothing.
	wantStatus(t, h.request(http.MethodDelete, debugPath("manager"), nil, s), http.StatusAccepted)
	if e := h.entry(string(AuditEntryActionLoggingDebugOff)); e.Details["component"] != "manager" || len(e.Paths) != 0 {
		t.Errorf("audit entry %+v, want no changed path", e)
	}
}

func TestDebugLoggingEndsWithoutTheReconciler(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	installedAppliance(t)
	wantStatus(t, h.request(http.MethodPut, debugPath("manager"), DebugLoggingRequest{Duration: DebugLoggingRequestDurationN1h}, s), http.StatusAccepted)

	rec := h.request(http.MethodGet, "/appliance/api/v1/status", nil, s)
	wantStatus(t, rec, http.StatusOK)
	var st Status
	decode(t, rec, &st)
	if st.DebugLogging == nil || len(*st.DebugLogging) != 1 || (*st.DebugLogging)[0].Component != Manager {
		t.Fatalf("status debugLogging = %+v, want the manager", st.DebugLogging)
	}

	// The reconciler has not removed the ended entry yet.
	a := getAppliance(t)
	a.Spec.SetDebug(v1alpha1.DebugManager, h.now.Add(-time.Minute))
	if err := testClient.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if until := getLogging(t, h, s)[Manager].DebugUntil; until != nil {
		t.Errorf("debugUntil = %v after it ended", until)
	}
	rec = h.request(http.MethodGet, "/appliance/api/v1/status", nil, s)
	st = Status{}
	decode(t, rec, &st)
	if st.DebugLogging != nil {
		t.Errorf("status debugLogging = %+v after it ended", st.DebugLogging)
	}
}

func TestDebugLoggingRefusals(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	one := DebugLoggingRequest{Duration: DebugLoggingRequestDurationN1h}
	wantStatus(t, h.request(http.MethodGet, pathLogging, nil, s), http.StatusConflict)
	wantStatus(t, h.request(http.MethodPut, debugPath("manager"), one, s), http.StatusConflict)
	wantStatus(t, h.request(http.MethodDelete, debugPath("manager"), nil, s), http.StatusConflict)

	createAppliance(t, v1alpha1.SetupComplete)
	got := getLogging(t, h, s)
	if !got[Manager].Available || got[Ilm].Available || got[Keycloak].Available {
		t.Errorf("components %+v, want only the manager before the platform is chosen", got)
	}
	rec := h.request(http.MethodPut, debugPath("ilm"), one, s)
	wantStatus(t, rec, http.StatusConflict)
	var answer Error
	if decode(t, rec, &answer); answer.Code != "component_unavailable" {
		t.Errorf("code %q, want component_unavailable", answer.Code)
	}
	wantStatus(t, h.request(http.MethodPut, debugPath("kernel"), one, s), http.StatusBadRequest)
	wantStatus(t, h.request(http.MethodDelete, debugPath("kernel"), nil, s), http.StatusBadRequest)
	wantStatus(t, h.request(http.MethodPut, debugPath("manager"), map[string]string{"duration": "48h"}, s), http.StatusBadRequest)
	wantStatus(t, h.request(http.MethodPut, debugPath("manager"), map[string]string{}, s), http.StatusBadRequest)
}

func TestKeycloakDebugNeedsTheManagedKeycloak(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	installedAppliance(t)
	a := getAppliance(t)
	a.Spec.Platform.Identity = &v1alpha1.ExternalIdentity{Issuer: "https://idp.example.com", ClientID: "ilm", CredentialsRef: "oidc"}
	if err := testClient.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if got := getLogging(t, h, s); got[Keycloak].Available || !got[Ilm].Available {
		t.Errorf("components %+v, want keycloak unavailable with an external provider", got)
	}
	wantStatus(t, h.request(http.MethodPut, debugPath("keycloak"), DebugLoggingRequest{Duration: DebugLoggingRequestDurationN1h}, s), http.StatusConflict)
}

func TestDebugLoggingRetriesAConflict(t *testing.T) {
	conflicts := 1
	c := interceptor.NewClient(watchingClient(t), interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, ok := obj.(*v1alpha1.Appliance); ok && conflicts > 0 {
				conflicts--
				return apierrors.NewConflict(schema.GroupResource{Resource: "appliances"}, obj.GetName(), nil)
			}
			return c.Update(ctx, obj, opts...)
		},
	})
	h := newHarnessAs(t, c)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	wantStatus(t, h.request(http.MethodPut, debugPath("manager"), DebugLoggingRequest{Duration: DebugLoggingRequestDurationN24h}, s), http.StatusAccepted)
	if !getAppliance(t).Spec.DebugActive(v1alpha1.DebugManager, h.now) {
		t.Error("the turn-on was lost on the conflict")
	}
}
