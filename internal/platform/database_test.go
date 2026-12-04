package platform

import (
	"encoding/json"
	"testing"
	"time"
)

func TestSwitchoverPatch(t *testing.T) {
	db := func(current, target string, ready int64) map[string]any {
		return map[string]any{
			"spec":   map[string]any{"instances": int64(3)},
			"status": map[string]any{"currentPrimary": current, "targetPrimary": target, "readyInstances": ready},
		}
	}
	now := time.Date(2026, 12, 1, 10, 0, 0, 123456000, time.UTC)
	patch, err := SwitchoverPatch(db("ilm-db-1", "ilm-db-1", 3), "ilm-db-2", now)
	if err != nil {
		t.Fatal(err)
	}
	var got struct{ Status map[string]string }
	if err := json.Unmarshal(patch, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status["targetPrimary"] != "ilm-db-2" || got.Status["targetPrimaryTimestamp"] != "2026-12-01T10:00:00.123456Z" ||
		got.Status["phase"] != "Switchover in progress" {
		t.Errorf("patch %s, want the target, the plugin's RFC 3339 microsecond timestamp and the switchover phase", patch)
	}
	if patch, err := SwitchoverPatch(db("ilm-db-2", "ilm-db-2", 3), "ilm-db-2", now); patch != nil || err != nil {
		t.Errorf("SwitchoverPatch = %s, %v for the primary itself, want nothing to do", patch, err)
	}
	if _, err := SwitchoverPatch(db("ilm-db-1", "ilm-db-1", 2), "ilm-db-2", now); err == nil {
		t.Error("SwitchoverPatch accepted a cluster with an instance not ready")
	}
	if _, err := SwitchoverPatch(db("ilm-db-1", "ilm-db-3", 3), "ilm-db-2", now); err == nil {
		t.Error("SwitchoverPatch redirected a switchover in progress")
	}
	if patch, err := SwitchoverPatch(db("ilm-db-1", "ilm-db-2", 3), "ilm-db-2", now); patch != nil || err != nil {
		t.Errorf("SwitchoverPatch = %s, %v for a switchover to the instance in progress, want nothing to do", patch, err)
	}
}

// TestSwitchoverPatchIsConditional: the patch carries the resource version it was made from, so that it is refused
// once the cluster changed since.
func TestSwitchoverPatchIsConditional(t *testing.T) {
	db := map[string]any{
		"metadata": map[string]any{"resourceVersion": "42"},
		"spec":     map[string]any{"instances": int64(3)},
		"status":   map[string]any{"currentPrimary": "ilm-db-1", "targetPrimary": "ilm-db-1", "readyInstances": int64(3)},
	}
	patch, err := SwitchoverPatch(db, "ilm-db-2", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Metadata map[string]string `json:"metadata"`
	}
	if err := json.Unmarshal(patch, &got); err != nil || got.Metadata["resourceVersion"] != "42" {
		t.Errorf("patch %s, want the resource version 42", patch)
	}
}
