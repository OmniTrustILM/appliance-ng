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
	// Destinations are where the appliance forwards its logs.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=2
	Destinations []LogDestination `json:"destinations,omitempty"`
}

// Protocols of a log destination.
const (
	LogProtocolSyslog   = "syslog"
	LogProtocolOTLPGRPC = "otlp-grpc"
	LogProtocolOTLPHTTP = "otlp-http"
)

// What a log destination receives.
const (
	LogContentEverything = "everything"
	LogContentAudit      = "audit"
)

// Authentication of an OTLP log destination.
const (
	LogAuthNone   = "none"
	LogAuthBearer = "bearer"
	LogAuthBasic  = "basic"
)

// Server CAs a log destination is verified against.
const (
	LogCAAppliance = "appliance"
	LogCACustom    = "custom"
)

// LogDestination is a system that receives the appliance's logs. Its CA, client certificate and credentials are in
// the Secret DestinationSecretName(name) in the appliance's namespace.
// +kubebuilder:validation:XValidation:rule="self.protocol != 'otlp-http' || self.endpoint.startsWith('https://')",message="an OTLP/HTTP endpoint is an https:// URL"
// +kubebuilder:validation:XValidation:rule="self.protocol == 'otlp-http' || !self.endpoint.contains('/')",message="a syslog or OTLP/gRPC endpoint is host:port"
// +kubebuilder:validation:XValidation:rule="self.protocol != 'syslog' || !has(self.auth) || self.auth == 'none'",message="a syslog destination has no credentials"
type LogDestination struct {
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]{0,30}[a-z0-9])?$`
	Name string `json:"name"`
	// +kubebuilder:validation:Enum=syslog;otlp-grpc;otlp-http
	Protocol string `json:"protocol"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	Endpoint string `json:"endpoint"`
	// +optional
	// +kubebuilder:validation:Enum=everything;audit
	// +kubebuilder:default=everything
	Content string `json:"content,omitempty"`
	// CA is the set of CAs the destination's server certificate is verified against.
	// +optional
	// +kubebuilder:validation:Enum=appliance;custom
	// +kubebuilder:default=appliance
	CA string `json:"ca,omitempty"`
	// ClientCertificate is set when the appliance presents a client certificate (mutual TLS).
	// +optional
	ClientCertificate bool `json:"clientCertificate,omitempty"`
	// +optional
	// +kubebuilder:validation:Enum=none;bearer;basic
	Auth string `json:"auth,omitempty"`
}

// Keys of a log destination's Secret.
const (
	LogSecretCA       = "ca.crt"
	LogSecretCert     = "tls.crt"
	LogSecretKey      = "tls.key"
	LogSecretToken    = "token"
	LogSecretUsername = "username"
	LogSecretPassword = "password"
	// LogSecretServer names the server the Secret's credentials are for, as Server gives it.
	LogSecretServer = "server"
)

// Server is the protocol and endpoint of d: its credentials are sent to this server only.
func (d LogDestination) Server() string {
	return d.Protocol + " " + d.Endpoint
}

// DestinationSecretName is the Secret, in the appliance's namespace, that holds destination name's CA, client
// certificate and credentials.
func DestinationSecretName(name string) string {
	return "log-destination-" + name
}

// ShipsLogs reports whether the appliance forwards its logs anywhere.
func (s *ApplianceSpec) ShipsLogs() bool {
	return s.Logging != nil && len(s.Logging.Destinations) > 0
}

// LogDestination returns the destination called name.
func (s *ApplianceSpec) LogDestination(name string) (LogDestination, bool) {
	if s.Logging == nil {
		return LogDestination{}, false
	}
	i := slices.IndexFunc(s.Logging.Destinations, func(d LogDestination) bool { return d.Name == name })
	if i < 0 {
		return LogDestination{}, false
	}
	return s.Logging.Destinations[i], true
}

// SetLogDestination adds d or replaces the destination of its name.
func (s *ApplianceSpec) SetLogDestination(d LogDestination) {
	if s.Logging == nil {
		s.Logging = &LoggingSpec{}
	}
	if i := slices.IndexFunc(s.Logging.Destinations, func(e LogDestination) bool { return e.Name == d.Name }); i >= 0 {
		s.Logging.Destinations[i] = d
		return
	}
	s.Logging.Destinations = append(s.Logging.Destinations, d)
}

// RemoveLogDestination removes the destination called name and reports whether there was one.
func (s *ApplianceSpec) RemoveLogDestination(name string) bool {
	if s.Logging == nil {
		return false
	}
	n := len(s.Logging.Destinations)
	s.Logging.Destinations = slices.DeleteFunc(s.Logging.Destinations, func(d LogDestination) bool { return d.Name == name })
	removed := len(s.Logging.Destinations) != n
	s.dropEmptyLogging()
	return removed
}

// dropEmptyLogging removes spec.logging when nothing is left in it.
func (s *ApplianceSpec) dropEmptyLogging() {
	if len(s.Logging.Debug) == 0 && len(s.Logging.Destinations) == 0 {
		s.Logging = nil
	}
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
	s.dropEmptyLogging()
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
	s.dropEmptyLogging()
	return removed
}
