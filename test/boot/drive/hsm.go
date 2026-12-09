package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/hsm"
)

const (
	cmdHSM  = "hsm"
	hsmPath = "/appliance/api/v1/hsm"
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

// hsmCommand runs the hsm command; see main.
func hsmCommand(ctx context.Context, o options) error {
	pin, err := readPIN(o.pinFile)
	if err != nil {
		return fmt.Errorf("read the PIN: %w", err)
	}
	if pin == "" {
		return errors.New("the PIN file is empty")
	}
	c, err := managerClient(ctx, o)
	if err != nil {
		return err
	}
	if err := c.signIn(ctx, o); err != nil {
		return err
	}
	name := hsmProfilePrefix + o.vendor
	if !o.present {
		if err := c.saveHSMProfile(ctx, o, name, pin); err != nil {
			return err
		}
	}
	if err := c.hsmTested(ctx, name, pin); err != nil {
		return err
	}
	if o.replug {
		if err := c.replugged(ctx, name, pin); err != nil {
			return err
		}
	}
	for _, path := range []string{"/appliance/api/v1/audit", "/appliance/api/v1/status"} {
		if _, err := c.answerWithoutPIN(ctx, http.MethodGet, path, nil, pin); err != nil {
			return err
		}
	}
	fmt.Println("drive: no answer holds the PIN")
	return nil
}

// validateHSM checks the flags of drive hsm besides those of the sign-in.
func (o options) validateHSM() error {
	switch {
	case o.vendor != v1alpha1.HsmVendorSoftHSM && o.vendor != v1alpha1.HsmVendorYubiHSM:
		return errors.New("--vendor is softhsm or yubihsm")
	case o.pinFile == "":
		return errors.New("--pin-file is required")
	case o.vendor == v1alpha1.HsmVendorYubiHSM && o.name == "":
		return errors.New("--vendor yubihsm needs --name, the node the device is plugged into")
	case o.replug && o.vendor != v1alpha1.HsmVendorYubiHSM:
		return errors.New("--replug needs --vendor yubihsm")
	}
	return nil
}

// saveHSMProfile replaces the HSM profiles, as of the version it reads, with the one profile name of the vendor in o
// and the PIN: a usb profile on the node o.name, a network profile on any node.
func (c *client) saveHSMProfile(ctx context.Context, o options, name, pin string) error {
	step("save HSM profile " + name)
	data, err := c.answerWithoutPIN(ctx, http.MethodGet, hsmPath, nil, pin)
	if err != nil {
		return err
	}
	var current struct{ Version string }
	if err := json.Unmarshal(data, &current); err != nil {
		return fmt.Errorf("GET %s: decode the answer: %w", hsmPath, err)
	}
	profile := map[string]any{"name": name, "vendor": o.vendor, "pin": pin, "kind": v1alpha1.HsmKindNetwork}
	if o.vendor == v1alpha1.HsmVendorYubiHSM {
		profile["kind"], profile["node"] = v1alpha1.HsmKindUSB, o.name
	}
	_, err = c.answerWithoutPIN(ctx, http.MethodPut, hsmPath, map[string]any{"items": []any{profile}, "version": current.Version}, pin)
	return err
}

// hsmTested waits until the profile name is available with its token UP, then runs its self test.
func (c *client) hsmTested(ctx context.Context, name, pin string) error {
	step("waiting until HSM profile " + name + " is available")
	if err := waitUntil(ctx, registerTimeout, func() error {
		st, err := c.hsmProfileStatus(ctx, name, pin)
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
	return c.selfTest(ctx, name, pin)
}

// hsmProfileStatus reads the profile name, which must have its PIN set, and returns its status.
func (c *client) hsmProfileStatus(ctx context.Context, name, pin string) (hsmStatus, error) {
	data, err := c.answerWithoutPIN(ctx, http.MethodGet, hsmPath, nil, pin)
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
func (c *client) selfTest(ctx context.Context, name, pin string) error {
	step("self test of HSM profile " + name)
	path := hsmPath + "/" + name + "/test"
	bounded := c.withTimeout(hsm.TestTimeout + time.Minute)
	var result hsmTestResult
	err := waitFor(ctx, func() error {
		data, err := bounded.answerWithoutPIN(ctx, http.MethodPost, path, map[string]bool{"selfTest": true}, pin)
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
func (c *client) replugged(ctx context.Context, name, pin string) error {
	fmt.Printf("drive: unplug the YubiHSM of HSM profile %s now\n", name)
	var before *time.Time
	if err := waitUntil(ctx, replugTimeout, func() error {
		st, err := c.hsmProfileStatus(ctx, name, pin)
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
		st, err := c.hsmProfileStatus(ctx, name, pin)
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
	return c.selfTest(ctx, name, pin)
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
