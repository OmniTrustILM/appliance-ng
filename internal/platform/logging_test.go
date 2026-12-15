package platform

import (
	"testing"
	"time"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
)

func TestRenderLogging(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name          string
		debug         map[string]time.Duration
		external      bool
		ilm, keycloak string
	}{
		{name: "normal levels"},
		{name: "ilm debug", debug: map[string]time.Duration{v1alpha1.DebugILM: time.Hour}, ilm: ilmDebugLevel},
		{name: "ilm debug ended", debug: map[string]time.Duration{v1alpha1.DebugILM: -time.Minute}},
		{name: "keycloak debug", debug: map[string]time.Duration{v1alpha1.DebugKeycloak: time.Hour}, keycloak: keycloakDebugLevel},
		{name: "keycloak debug with an external provider", debug: map[string]time.Duration{v1alpha1.DebugKeycloak: time.Hour}, external: true},
		{name: "manager debug only", debug: map[string]time.Duration{v1alpha1.DebugManager: time.Hour}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := defaultAppliance()
			for component, d := range tt.debug {
				a.Spec.SetDebug(component, now.Add(d))
			}
			if tt.external {
				a.Spec.Platform.Identity = externalAppliance().Spec.Platform.Identity
			}
			p, _, err := Render(a, loadManifest(t), SecretNames{}, testNodeIP, single)
			if err != nil {
				t.Fatal(err)
			}
			if got := p.Spec.Common.Logging; got.Format != "ecs" || got.Level != tt.ilm {
				t.Errorf("logging = %+v, want format ecs and level %q", got, tt.ilm)
			}
			keycloak := ""
			if kc := p.Spec.Keycloak; kc != nil && kc.Managed != nil {
				keycloak = kc.Managed.LogLevel
			}
			if keycloak != tt.keycloak {
				t.Errorf("keycloak log level = %q, want %q", keycloak, tt.keycloak)
			}
		})
	}
}

func TestUnstructuredLeavesOutTheNormalLevel(t *testing.T) {
	p, _, err := Render(defaultAppliance(), loadManifest(t), SecretNames{}, testNodeIP, single)
	if err != nil {
		t.Fatal(err)
	}
	u, err := Unstructured(p)
	if err != nil {
		t.Fatal(err)
	}
	logging, _ := u.Object["spec"].(map[string]any)["common"].(map[string]any)["logging"].(map[string]any)
	if _, set := logging["level"]; set || logging["format"] != "ecs" {
		t.Fatalf("logging = %v, want only format ecs, so the apply gives the level up", logging)
	}
}
