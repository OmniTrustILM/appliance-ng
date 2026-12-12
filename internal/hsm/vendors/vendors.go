// Package vendors defines the network HSM vendors: the files and settings each takes, the sidecar it needs, and the
// pre-flight check of a profile before it is saved.
package vendors

import (
	"context"
	"fmt"
	"maps"
	"net"
	"regexp"
	"slices"
	"strings"
	"time"

	v1alpha1 "github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
)

// ModulePath is where every vendor sidecar image puts its PKCS#11 module.
const ModulePath = "/opt/pkcs11/module.so"

// MaxFilesSize bounds the total size of a profile's vendor files, so that they fit in one Secret.
const MaxFilesSize = 900 << 10

// DialTimeout bounds each reachability check of an HSM endpoint.
const DialTimeout = 3 * time.Second

// Fields a PreflightError names.
const (
	FieldFiles    = "files"
	FieldSettings = "settings"
)

var (
	hostPattern = `^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`
	portPattern = `^([1-9][0-9]{0,3}|[1-5][0-9]{4}|6[0-4][0-9]{3}|65[0-4][0-9]{2}|655[0-2][0-9]|6553[0-5])$`
	hostRegexp  = regexp.MustCompile(hostPattern)
	portRegexp  = regexp.MustCompile(portPattern)
)

// FileSpec is a file a vendor takes. Name is shown to the administrator; a spec with a Prefix matches every file
// whose name starts with it.
type FileSpec struct {
	Name        string `json:"name"`
	Prefix      string `json:"prefix,omitempty"`
	Required    bool   `json:"required"`
	Description string `json:"description"`
}

func (f FileSpec) matches(name string) bool {
	if f.Prefix != "" {
		return strings.HasPrefix(name, f.Prefix) && len(name) > len(f.Prefix)
	}
	return name == f.Name
}

// Setting is a connection setting a vendor takes, passed to its broker sidecar as the environment variable Env.
type Setting struct {
	Key         string `json:"key"`
	Env         string `json:"env"`
	Required    bool   `json:"required"`
	Default     string `json:"default,omitempty"`
	Pattern     string `json:"pattern"`
	Description string `json:"description"`
	pattern     *regexp.Regexp
}

// DialFunc opens a connection, like net.Dialer.DialContext.
type DialFunc func(ctx context.Context, network, address string) (net.Conn, error)

// Vendor is a network HSM vendor. Arch is the one architecture its sidecar ships for, or empty for any.
type Vendor struct {
	Name          string     `json:"name"`
	Files         []FileSpec `json:"files"`
	Settings      []Setting  `json:"settings"`
	ModulePath    string     `json:"modulePath"`
	ImageRequired bool       `json:"imageRequired"`
	Arch          string     `json:"arch,omitempty"`
	// Dial reaches the HSM endpoints during the pre-flight; nil dials TCP.
	Dial DialFunc `json:"-"`
	// endpoints checks the vendor's own rules on files and settings already found complete, and returns its HSMs.
	endpoints func(files map[string][]byte, settings map[string]string) ([]endpoint, error)
}

// endpoint is an HSM of a profile: its host:port address and how a warning names it, which never quotes the address
// an uploaded file holds.
type endpoint struct {
	address, label string
}

// PreflightError is the reason a pre-flight failed. Field is FieldFiles or FieldSettings and Name the file or setting
// at fault. Reason never carries file content.
type PreflightError struct {
	Field  string
	Name   string
	Reason string
}

func (e *PreflightError) Error() string { return e.Reason }

func fileError(name, format string, args ...any) *PreflightError {
	return &PreflightError{Field: FieldFiles, Name: name, Reason: name + ": " + fmt.Sprintf(format, args...)}
}

func settingError(key, format string, args ...any) *PreflightError {
	return &PreflightError{Field: FieldSettings, Name: key, Reason: "setting " + key + ": " + fmt.Sprintf(format, args...)}
}

var all = map[string]Vendor{
	v1alpha1.HsmVendorSoftHSM: softHSM,
	v1alpha1.HsmVendorUtimaco: utimaco,
	v1alpha1.HsmVendorNShield: nShield,
}

// Get returns the network vendor called name.
func Get(name string) (Vendor, error) {
	v, ok := all[name]
	if !ok {
		return Vendor{}, fmt.Errorf("%q is not a network HSM vendor", name)
	}
	return v, nil
}

// RequiredFiles returns the names of the files the vendor cannot run without.
func (v Vendor) RequiredFiles() []string {
	var names []string
	for _, f := range v.Files {
		if f.Required {
			names = append(names, f.Name)
		}
	}
	return names
}

// MissingFile returns the name of the first required file that files lacks, for a spec with a Prefix a file with
// it; empty when none is missing.
func (v Vendor) MissingFile(files map[string][]byte) string {
	for _, f := range v.Files {
		if f.Required && !slices.ContainsFunc(sortedKeys(files), f.matches) {
			return f.Name
		}
	}
	return ""
}

// Setting returns the setting with the key, if the vendor takes it.
func (v Vendor) Setting(key string) (Setting, bool) {
	i := slices.IndexFunc(v.Settings, func(s Setting) bool { return s.Key == key })
	if i < 0 {
		return Setting{}, false
	}
	return v.Settings[i], true
}

// CheckSettings returns a *PreflightError when settings holds a key the vendor does not take, a value its setting
// refuses, or lacks a required setting.
func (v Vendor) CheckSettings(settings map[string]string) error {
	for _, key := range sortedKeys(settings) {
		s, ok := v.Setting(key)
		if !ok {
			return settingError(key, "%s takes no such setting", v.Name)
		}
		if !s.pattern.MatchString(settings[key]) {
			return settingError(key, "%s", s.Description)
		}
	}
	for _, s := range v.Settings {
		if s.Required && settings[s.Key] == "" {
			return settingError(s.Key, "is required")
		}
	}
	return nil
}

// Check checks a profile before it is saved: files holds only files the vendor takes, every required one, within
// MaxFilesSize; the settings pass CheckSettings; and the files are well formed. It returns the first failure as a
// *PreflightError.
func (v Vendor) Check(files map[string][]byte, settings map[string]string) error {
	_, err := v.check(files, settings)
	return err
}

func (v Vendor) check(files map[string][]byte, settings map[string]string) ([]endpoint, error) {
	if err := v.checkFiles(files); err != nil {
		return nil, err
	}
	if err := v.CheckSettings(settings); err != nil {
		return nil, err
	}
	if v.endpoints == nil {
		return nil, nil
	}
	return v.endpoints(files, settings)
}

// Preflight runs Check, then dials each HSM endpoint within DialTimeout. An endpoint that accepts no TCP connection is
// a warning, not a failure: the manager's network path may differ from the broker's.
func (v Vendor) Preflight(ctx context.Context, files map[string][]byte, settings map[string]string) ([]string, error) {
	endpoints, err := v.check(files, settings)
	if err != nil {
		return nil, err
	}
	var warnings []string
	for _, e := range endpoints {
		if !v.reach(ctx, e.address) {
			warnings = append(warnings, fmt.Sprintf("The manager cannot reach %s; the broker may still reach it from its node.", e.label))
		}
	}
	return warnings, nil
}

func (v Vendor) checkFiles(files map[string][]byte) error {
	total := 0
	for _, name := range sortedKeys(files) {
		if !slices.ContainsFunc(v.Files, func(f FileSpec) bool { return f.matches(name) }) {
			return fileError(name, "%s takes no such file", v.Name)
		}
		total += len(files[name])
	}
	if total > MaxFilesSize {
		return &PreflightError{Field: FieldFiles, Name: FieldFiles,
			Reason: fmt.Sprintf("files: %d bytes in all, more than %d", total, MaxFilesSize)}
	}
	for _, f := range v.Files {
		if f.Required && f.Prefix == "" && len(files[f.Name]) == 0 {
			return fileError(f.Name, "is required")
		}
	}
	return nil
}

// reach tells whether address accepts a TCP connection within DialTimeout.
func (v Vendor) reach(ctx context.Context, address string) bool {
	dial := v.Dial
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	ctx, cancel := context.WithTimeout(ctx, DialTimeout)
	defer cancel()
	conn, err := dial(ctx, "tcp", address)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func setting(key, env string, required bool, pattern, description string) Setting {
	return Setting{Key: key, Env: env, Required: required, Pattern: pattern, Description: description,
		pattern: regexp.MustCompile(pattern)}
}

func sortedKeys[V any](m map[string]V) []string {
	return slices.Sorted(maps.Keys(m))
}
