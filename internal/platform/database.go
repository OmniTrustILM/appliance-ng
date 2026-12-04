package platform

import (
	"encoding/json"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// DatabaseCluster is the name of the CloudNativePG cluster the ILM operator makes for the managed database.
const DatabaseCluster = Name + "-db"

// SwitchoverPatch is the status patch that makes instance the target primary of the CloudNativePG cluster db at now,
// as the cnpg plugin's promote writes it, or nil when instance is the primary or its target already. It refuses a
// cluster whose instances are not all ready or that switches over to another instance. The patch carries db's
// resource version, so that it is refused once the cluster changed since db was read.
func SwitchoverPatch(db map[string]any, instance string, now time.Time) ([]byte, error) {
	current, _, _ := unstructured.NestedString(db, "status", "currentPrimary")
	target, _, _ := unstructured.NestedString(db, "status", "targetPrimary")
	switch {
	case target == instance:
		return nil, nil
	case target != "" && target != current:
		return nil, fmt.Errorf("the PostgreSQL cluster switches over to %s; no switchover", target)
	}
	ready, _, _ := unstructured.NestedInt64(db, "status", "readyInstances")
	instances, _, _ := unstructured.NestedInt64(db, "spec", "instances")
	if instances == 0 || ready != instances {
		return nil, fmt.Errorf("the PostgreSQL cluster has %d of %d instances ready; no switchover", ready, instances)
	}
	patch := map[string]any{"status": map[string]any{
		"targetPrimary": instance, "targetPrimaryTimestamp": now.Format(metav1.RFC3339Micro),
		"phase": "Switchover in progress", "phaseReason": "Switching over to " + instance,
	}}
	if version, _, _ := unstructured.NestedString(db, "metadata", "resourceVersion"); version != "" {
		patch["metadata"] = map[string]any{"resourceVersion": version}
	}
	return json.Marshal(patch)
}
