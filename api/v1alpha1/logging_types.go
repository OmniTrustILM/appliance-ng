package v1alpha1

import (
	"cmp"
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Components that can log at debug level.
const (
	DebugManager  = "manager"
	DebugILM      = "ilm"
	DebugKeycloak = "keycloak"
)

// MaxDebugDuration is the longest time a component logs at debug level.
const MaxDebugDuration = 24 * time.Hour

// LoggingSpec is how the appliance's components log.
type LoggingSpec struct {
	// Debug lists the components that log at debug level, each until a time.
	// +optional
	// +listType=map
	// +listMapKey=component
	// +kubebuilder:validation:MaxItems=3
	Debug []DebugLogging `json:"debug,omitempty"`
}

// DebugLogging is a component that logs at debug level until a time.
type DebugLogging struct {
	// +kubebuilder:validation:Enum=manager;ilm;keycloak
	Component string `json:"component"`
	// Until is when the component returns to its normal level.
	Until metav1.Time `json:"until"`
}

// ActiveDebug returns the components that log at debug level at now, the one that ends first first.
func (s *ApplianceSpec) ActiveDebug(now time.Time) []DebugLogging {
	if s.Logging == nil {
		return nil
	}
	var active []DebugLogging
	for _, d := range s.Logging.Debug {
		if d.Until.After(now) {
			active = append(active, d)
		}
	}
	slices.SortFunc(active, func(a, b DebugLogging) int {
		return cmp.Or(a.Until.Compare(b.Until.Time), cmp.Compare(a.Component, b.Component))
	})
	return active
}

// DebugActive reports whether component logs at debug level at now.
func (s *ApplianceSpec) DebugActive(component string, now time.Time) bool {
	return slices.ContainsFunc(s.ActiveDebug(now), func(d DebugLogging) bool { return d.Component == component })
}

// RemoveExpiredDebug removes the components whose debug level ended at now and returns them; spec.logging goes when
// nothing is left in it.
func (s *ApplianceSpec) RemoveExpiredDebug(now time.Time) []DebugLogging {
	if s.Logging == nil {
		return nil
	}
	var removed []DebugLogging
	s.Logging.Debug = slices.DeleteFunc(s.Logging.Debug, func(d DebugLogging) bool {
		if d.Until.After(now) {
			return false
		}
		removed = append(removed, d)
		return true
	})
	if len(s.Logging.Debug) == 0 {
		s.Logging = nil
	}
	return removed
}

// SetDebug makes component log at debug level until until, replacing an earlier time.
func (s *ApplianceSpec) SetDebug(component string, until time.Time) {
	if s.Logging == nil {
		s.Logging = &LoggingSpec{}
	}
	entry := DebugLogging{Component: component, Until: metav1.NewTime(until.UTC().Truncate(time.Second))}
	if i := slices.IndexFunc(s.Logging.Debug, func(d DebugLogging) bool { return d.Component == component }); i >= 0 {
		s.Logging.Debug[i] = entry
		return
	}
	s.Logging.Debug = append(s.Logging.Debug, entry)
}

// RemoveDebug returns component to its normal level and reports whether it logged at debug level.
func (s *ApplianceSpec) RemoveDebug(component string) bool {
	if s.Logging == nil {
		return false
	}
	n := len(s.Logging.Debug)
	s.Logging.Debug = slices.DeleteFunc(s.Logging.Debug, func(d DebugLogging) bool { return d.Component == component })
	removed := len(s.Logging.Debug) != n
	if len(s.Logging.Debug) == 0 {
		s.Logging = nil
	}
	return removed
}
