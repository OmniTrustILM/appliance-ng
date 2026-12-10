package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/hsm"
)

const (
	cmdHSM           = "hsm"
	hsmPath          = "/appliance/api/v1/hsm"
	hsmPreflightPath = hsmPath + "/preflight"
	registriesPath   = "/appliance/api/v1/registries/"
	// preflightTimeout bounds a pre-flight and a save that runs one: the API dials each HSM endpoint within a minute.
	preflightTimeout = 2 * time.Minute
	// minFileLine is the length from which a line of a vendor file counts as its content in an answer.
	minFileLine = 16
	// hsmProfilePrefix starts the name of the profile the boot test creates; the vendor ends it.
	hsmProfilePrefix = "boot-"
	// replugTimeout bounds each wait for the person at the host to unplug the device and to plug it in again.
	replugTimeout = 10 * time.Minute
	// tokenUp is the provider's status of a token its broker publishes.
	tokenUp = "UP"
)

// transientTestReasons are the answers of a test that can pass on a later try: the connector or its token is not
// there yet, or its Deployment still rolls out.
var transientTestReasons = []string{"not_running", "rolling_out", "unreachable", "token_down"}

type hsmStatus struct {
	Available     bool       `json:"available"`
	DevicePresent *bool      `json:"devicePresent"`
	Token         string     `json:"token"`
	LastRecovery  *time.Time `json:"lastRecovery"`
	Reason        string     `json:"reason"`
}

type hsmProfile struct {
	Name   string     `json:"name"`
	PinSet bool       `json:"pinSet"`
	Status *hsmStatus `json:"status"`
}

// hsmTestResult is the answer of a profile's test.
type hsmTestResult struct {
	OK     bool   `json:"ok"`
	Token  string `json:"token"`
	Reason string `json:"reason"`
}

// hsmPreflightResult is the answer of a profile's pre-flight.
type hsmPreflightResult struct {
	OK       bool     `json:"ok"`
	Field    string   `json:"field"`
	Name     string   `json:"name"`
	Reason   string   `json:"reason"`
	Warnings []string `json:"warnings"`
}

// hsmCommand runs the hsm command; see main.
func hsmCommand(ctx context.Context, o options) error {
	pin, err := readPIN(o.pinFile)
	if err != nil {
		return fmt.Errorf("read the PIN: %w", err)
	}
	if pin == "" {
		return errors.New("the PIN file is empty")
	}
	files, err := readVendorFiles(o.vendorFiles)
	if err != nil {
		return err
	}
	password, err := registryPassword(o)
	if err != nil {
		return err
	}
	secrets := hsmSecrets{pin: pin, files: files, password: password}
	c, err := managerClient(ctx, o)
	if err != nil {
		return err
	}
	if err := c.signIn(ctx, o); err != nil {
		return err
	}
	name := hsmProfilePrefix + o.vendor
	if !o.present {
		if err := c.saveNewHSMProfile(ctx, o, hsmProfileBody(o, name, pin, files), secrets); err != nil {
			return err
		}
	}
	if err := c.hsmTested(ctx, name, secrets); err != nil {
		return err
	}
	if o.replug {
		if err := c.replugged(ctx, name, secrets); err != nil {
			return err
		}
	}
	for _, path := range []string{hsmPath, "/appliance/api/v1/audit", "/appliance/api/v1/status"} {
		if _, err := c.answerWithoutSecrets(ctx, http.MethodGet, path, nil, secrets); err != nil {
			return err
		}
	}
	fmt.Println("drive: no answer holds the PIN, a vendor file or the registry password")
	return nil
}

// saveNewHSMProfile saves profile: for a vendor that takes an image from a registry with credentials it first adds
// that registry, and for a profile with vendor files it first runs the pre-flight, which must pass.
func (c *client) saveNewHSMProfile(ctx context.Context, o options, profile map[string]any, secrets hsmSecrets) error {
	if o.registryUser != "" {
		if err := c.addRegistry(ctx, o, secrets.password); err != nil {
			return err
		}
	}
	if len(secrets.files) > 0 {
		if err := c.preflight(ctx, profile, secrets); err != nil {
			return err
		}
	}
	return c.saveHSMProfile(ctx, profile, secrets)
}

// registryPassword reads the password in o.registryPasswordFile, which must not be empty; none without o.registryUser.
func registryPassword(o options) (string, error) {
	if o.registryUser == "" {
		return "", nil
	}
	password, err := readSecret(o.registryPasswordFile)
	if err != nil {
		return "", fmt.Errorf("read the registry password: %w", err)
	}
	if password == "" {
		return "", errors.New("the registry password file is empty")
	}
	return password, nil
}

// addRegistry adds the registry of o.image with the user o.registryUser and password.
func (c *client) addRegistry(ctx context.Context, o options, password string) error {
	host, ok := imageRegistry(o.image)
	if !ok {
		return fmt.Errorf("the image %s names no registry host", o.image)
	}
	step("add registry " + host)
	path := registriesPath + url.PathEscape(host)
	var data []byte
	err := c.call(ctx, http.MethodPut, path, map[string]string{"username": o.registryUser, "password": password}, &data)
	if apiErr, ok := errors.AsType[*apiError](err); ok {
		data = apiErr.body
	}
	if holdsPIN(data, password) {
		return fmt.Errorf("PUT %s: %w", path, errPasswordDisclosed)
	}
	return err
}

// preflight runs the pre-flight of profile, which must pass, and prints its warnings.
func (c *client) preflight(ctx context.Context, profile map[string]any, secrets hsmSecrets) error {
	step(fmt.Sprintf("pre-flight of HSM profile %s", profile["name"]))
	data, err := c.withTimeout(preflightTimeout).answerWithoutSecrets(ctx, http.MethodPost, hsmPreflightPath, profile, secrets)
	if err != nil {
		return err
	}
	var result hsmPreflightResult
	if err := json.Unmarshal(data, &result); err != nil {
		return fmt.Errorf("POST %s: decode the answer: %w", hsmPreflightPath, err)
	}
	for _, w := range result.Warnings {
		fmt.Printf("drive: pre-flight warning: %s\n", w)
	}
	if !result.OK {
		return fmt.Errorf("the pre-flight of %s failed: %s %s: %s", profile["name"], result.Field, result.Name, result.Reason)
	}
	return nil
}

// validateHSM checks the flags of drive hsm besides those of the sign-in.
func (o options) validateHSM() error {
	switch {
	case !slices.Contains([]string{v1alpha1.HsmVendorSoftHSM, v1alpha1.HsmVendorYubiHSM, v1alpha1.HsmVendorUtimaco}, o.vendor):
		return errors.New("--vendor is softhsm, yubihsm or utimaco")
	case o.pinFile == "":
		return errors.New("--pin-file is required")
	case o.vendor == v1alpha1.HsmVendorYubiHSM && o.name == "":
		return errors.New("--vendor yubihsm needs --name, the node the device is plugged into")
	case o.replug && o.vendor != v1alpha1.HsmVendorYubiHSM:
		return errors.New("--replug needs --vendor yubihsm")
	case o.vendor == v1alpha1.HsmVendorUtimaco && (o.image == "" || len(o.vendorFiles) == 0):
		return errors.New("--vendor utimaco needs --image and --vendor-file")
	case o.vendor == v1alpha1.HsmVendorUtimaco && !hasRegistry(o.image):
		return errors.New("--image names its registry host first, such as registry.example.com/repo@sha256:<digest>")
	case o.vendor != v1alpha1.HsmVendorUtimaco && (o.image != "" || len(o.vendorFiles) > 0 || o.registryUser != ""):
		return errors.New("--image, --vendor-file and --registry-user need --vendor utimaco")
	case (o.registryUser == "") != (o.registryPasswordFile == ""):
		return errors.New("--registry-user and --registry-password-file go together")
	}
	return nil
}

// hsmProfileBody returns the profile name of the vendor in o with the PIN: a usb profile on the node o.name, or a
// network profile on any node, which for utimaco runs the image o.image with the vendor files.
func hsmProfileBody(o options, name, pin string, files map[string][]byte) map[string]any {
	profile := map[string]any{"name": name, "vendor": o.vendor, "pin": pin, "kind": v1alpha1.HsmKindNetwork}
	switch o.vendor {
	case v1alpha1.HsmVendorYubiHSM:
		profile["kind"], profile["node"] = v1alpha1.HsmKindUSB, o.name
	case v1alpha1.HsmVendorUtimaco:
		// A []byte value is sent base64 encoded, as the API takes a vendor file.
		profile["image"], profile["files"] = o.image, files
	}
	return profile
}

// imageRegistry returns the registry host of image, its first path component when that is a host name with a dot or
// a port, or localhost; an image without one, which a runtime would pull from Docker Hub, has none.
func imageRegistry(image string) (string, bool) {
	host, rest, found := strings.Cut(image, "/")
	if !found || rest == "" || !strings.ContainsAny(host, ".:") && host != "localhost" {
		return "", false
	}
	return host, true
}

// hasRegistry tells whether image names its registry host.
func hasRegistry(image string) bool {
	_, ok := imageRegistry(image)
	return ok
}

// readVendorFiles reads the files at paths by their base names, which must differ.
func readVendorFiles(paths []string) (map[string][]byte, error) {
	files := make(map[string][]byte, len(paths))
	for _, path := range paths {
		name := filepath.Base(path)
		if _, ok := files[name]; ok {
			return nil, fmt.Errorf("two vendor files are named %s", name)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read the vendor file: %w", err)
		}
		files[name] = data
	}
	return files, nil
}

// saveHSMProfile replaces the HSM profiles, as of the version it reads, with the one profile, whose PIN and vendor
// files are those of secrets.
func (c *client) saveHSMProfile(ctx context.Context, profile map[string]any, secrets hsmSecrets) error {
	step(fmt.Sprintf("save HSM profile %s", profile["name"]))
	data, err := c.answerWithoutSecrets(ctx, http.MethodGet, hsmPath, nil, secrets)
	if err != nil {
		return err
	}
	var current struct{ Version string }
	if err := json.Unmarshal(data, &current); err != nil {
		return fmt.Errorf("GET %s: decode the answer: %w", hsmPath, err)
	}
	body := map[string]any{"items": []any{profile}, "version": current.Version}
	_, err = c.withTimeout(preflightTimeout).answerWithoutSecrets(ctx, http.MethodPut, hsmPath, body, secrets)
	return err
}

// hsmTested waits until the profile name is available with its token UP, then runs its self test. No answer may hold
// one of secrets.
func (c *client) hsmTested(ctx context.Context, name string, secrets hsmSecrets) error {
	step("waiting until HSM profile " + name + " is available")
	if err := waitUntil(ctx, registerTimeout, func() error {
		st, err := c.hsmProfileStatus(ctx, name, secrets)
		if err != nil {
			return err
		}
		if !st.Available || st.Token != tokenUp {
			return fmt.Errorf("HSM profile %s is not available: reason %q, token %q", name, st.Reason, st.Token)
		}
		return nil
	}); err != nil {
		return err
	}
	return c.selfTest(ctx, name, secrets)
}

// hsmProfileStatus reads the profile name, which must have its PIN set, and returns its status.
func (c *client) hsmProfileStatus(ctx context.Context, name string, secrets hsmSecrets) (hsmStatus, error) {
	data, err := c.answerWithoutSecrets(ctx, http.MethodGet, hsmPath, nil, secrets)
	if err != nil {
		return hsmStatus{}, err
	}
	var list struct{ Items []hsmProfile }
	if err := json.Unmarshal(data, &list); err != nil {
		return hsmStatus{}, fmt.Errorf("GET %s: decode the answer: %w", hsmPath, err)
	}
	i := slices.IndexFunc(list.Items, func(p hsmProfile) bool { return p.Name == name })
	switch {
	case i < 0:
		return hsmStatus{}, fmt.Errorf("there is no HSM profile %s", name)
	case !list.Items[i].PinSet:
		return hsmStatus{}, fmt.Errorf("HSM profile %s has no PIN set", name)
	case list.Items[i].Status == nil:
		return hsmStatus{}, fmt.Errorf("HSM profile %s has no status yet", name)
	}
	return *list.Items[i].Status, nil
}

// selfTest runs the self test of the profile name, generating a key pair on its token and signing with it, and
// retries while the connector or its token is not there yet.
func (c *client) selfTest(ctx context.Context, name string, secrets hsmSecrets) error {
	step("self test of HSM profile " + name)
	path := hsmPath + "/" + name + "/test"
	bounded := c.withTimeout(hsm.TestTimeout + time.Minute)
	var result hsmTestResult
	err := waitFor(ctx, func() error {
		data, err := bounded.answerWithoutSecrets(ctx, http.MethodPost, path, map[string]bool{"selfTest": true}, secrets)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(data, &result); err != nil {
			return fmt.Errorf("POST %s: decode the answer: %w", path, err)
		}
		if !result.OK && slices.Contains(transientTestReasons, result.Reason) {
			return fmt.Errorf("the self test of %s failed: %s", name, result.Reason)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !result.OK {
		return fmt.Errorf("the self test of %s failed: %s, token %q", name, result.Reason, result.Token)
	}
	fmt.Printf("drive: HSM profile %s generated a key pair and signed with it, token %s\n", name, result.Token)
	return nil
}

// replugged asks the person at the host to unplug the profile's device and to plug it in again, and checks that the
// manager recreated the connector's pod by itself and that the self test passes again.
func (c *client) replugged(ctx context.Context, name string, secrets hsmSecrets) error {
	fmt.Printf("drive: unplug the YubiHSM of HSM profile %s now\n", name)
	var before *time.Time
	if err := waitUntil(ctx, replugTimeout, func() error {
		st, err := c.hsmProfileStatus(ctx, name, secrets)
		if err != nil {
			return err
		}
		if st.DevicePresent == nil || *st.DevicePresent {
			return fmt.Errorf("the device of HSM profile %s is still present", name)
		}
		before = st.LastRecovery
		return nil
	}); err != nil {
		return err
	}
	fmt.Printf("drive: the device is absent; plug the YubiHSM of HSM profile %s in again now\n", name)
	if err := waitUntil(ctx, replugTimeout, func() error {
		st, err := c.hsmProfileStatus(ctx, name, secrets)
		if err != nil {
			return err
		}
		// The times are the node's, so they are compared with each other only, never with the host's clock.
		if st.LastRecovery == nil || (before != nil && !st.LastRecovery.After(*before)) {
			return fmt.Errorf("the manager has not recreated the pod of HSM profile %s since the device was unplugged", name)
		}
		if !st.Available || st.Token != tokenUp {
			return fmt.Errorf("HSM profile %s is not available: reason %q, token %q", name, st.Reason, st.Token)
		}
		fmt.Printf("drive: the manager recreated the pod of HSM profile %s at %s\n", name, st.LastRecovery.Format(time.RFC3339))
		return nil
	}); err != nil {
		return err
	}
	return c.selfTest(ctx, name, secrets)
}

// errPINDisclosed reports an answer that holds the PIN. A later answer cannot undo the disclosure, so no wait retries it.
var errPINDisclosed = errors.New("the answer holds the PIN")

// answerWithoutPIN sends the request like call and returns the answer, failing with errPINDisclosed when the answer
// holds the PIN.
func (c *client) answerWithoutPIN(ctx context.Context, method, path string, body any, pin string) ([]byte, error) {
	var data []byte
	if err := c.call(ctx, method, path, body, &data); err != nil {
		if apiErr, ok := errors.AsType[*apiError](err); ok && holdsPIN(apiErr.body, pin) {
			return nil, fmt.Errorf("%s %s: HTTP %d: %w", method, path, apiErr.status, errPINDisclosed)
		}
		return nil, err
	}
	if holdsPIN(data, pin) {
		return nil, fmt.Errorf("%s %s: %w", method, path, errPINDisclosed)
	}
	return data, nil
}

// errFileDisclosed reports an answer that holds the content of a vendor file. Like the PIN, no wait retries it.
var errFileDisclosed = errors.New("the answer holds the content of the vendor file")

// errPasswordDisclosed reports an answer that holds the registry password.
var errPasswordDisclosed = errors.New("the answer holds the registry password")

// hsmSecrets are what no answer may hold: the PIN, the content of the vendor files and the registry password, if any.
type hsmSecrets struct {
	pin      string
	files    map[string][]byte
	password string
}

// answerWithoutSecrets sends the request like answerWithoutPIN and also fails with errFileDisclosed when the answer
// holds the content of one of the vendor files, and with errPasswordDisclosed when it holds the registry password.
func (c *client) answerWithoutSecrets(ctx context.Context, method, path string, body any, secrets hsmSecrets) ([]byte, error) {
	data, err := c.answerWithoutPIN(ctx, method, path, body, secrets.pin)
	answer := data
	if apiErr, ok := errors.AsType[*apiError](err); ok {
		answer = apiErr.body
	}
	if secrets.password != "" && holdsPIN(answer, secrets.password) {
		return nil, fmt.Errorf("%s %s: %w", method, path, errPasswordDisclosed)
	}
	for name, content := range secrets.files {
		if holdsFile(answer, content) {
			return nil, fmt.Errorf("%s %s: %w %s", method, path, errFileDisclosed, name)
		}
	}
	return data, err
}

// holdsFile tells whether data holds content as it is, base64 encoded, or one of its lines of at least minFileLine
// characters, the content and its lines also as a JSON string escapes them.
func holdsFile(data, content []byte) bool {
	if len(content) == 0 {
		return false
	}
	if holdsPIN(data, string(content)) || bytes.Contains(data, []byte(base64.StdEncoding.EncodeToString(content))) {
		return true
	}
	for line := range bytes.Lines(content) {
		if line = bytes.TrimSpace(line); len(line) >= minFileLine && holdsPIN(data, string(line)) {
			return true
		}
	}
	return false
}

// holdsPIN tells whether data holds pin as it is or as a JSON string escapes it, as for a PIN with a double quote.
func holdsPIN(data []byte, pin string) bool {
	escaped, err := json.Marshal(pin)
	if err != nil {
		return true
	}
	return bytes.Contains(data, []byte(pin)) || bytes.Contains(data, escaped[1:len(escaped)-1])
}

// readPIN reads the PIN at path without its line ending: unlike other secrets a YubiHSM password may end in a space.
func readPIN(path string) (string, error) {
	data, err := os.ReadFile(path)
	return strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r"), err
}
