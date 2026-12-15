package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/OmniTrustILM/appliance-ng/internal/cbom"
	"github.com/OmniTrustILM/appliance-ng/internal/platform"
	"github.com/OmniTrustILM/appliance-ng/internal/support"
)

// cmdSupport collects a support bundle and an audit export and checks that no secret drive knows is in either.
const cmdSupport = "support"

const (
	supportPath = "/appliance/api/v1/support/bundle"
	auditPath   = "/appliance/api/v1/audit/export"
	// supportWindow is how far back the bundle looks, and the audit export too.
	supportWindow = "24h"
	// supportManifest is the manifest's name below the bundle's root directory.
	supportManifest = "manifest.json"
	// adminPasswordKey is the key of the ILM administrator's password in its Secret.
	adminPasswordKey = "password"
	// auditExportName is the name the audit export is kept under.
	auditExportName = "appliance-audit.jsonl"
)

var (
	// supportTimeout bounds the wait for the bundle to be collected.
	supportTimeout = 10 * time.Minute
	// supportSizeLimit is the most the logs of a bundle hold together before compression; the other files are always
	// kept and come on top.
	supportSizeLimit int64 = support.MaxTotalBytes
	// supportDirs are the directories a bundle of a running appliance holds files in.
	supportDirs = []string{"kubernetes", "logs", "talos", "audit"}
)

// knownSecret is a value that must not be in any output, with the name that is printed instead of it.
type knownSecret struct{ label, value string }

// secretForms returns value as it is and as base64, hex URL- and JSON-escaped, whichever way a dump could have encoded it,
// by the name of the encoding.
func secretForms(value string) map[string]string {
	raw := []byte(value)
	return map[string]string{
		"plain":              value,
		"base64":             base64.StdEncoding.EncodeToString(raw),
		"unpadded base64":    base64.RawStdEncoding.EncodeToString(raw),
		"base64url":          base64.URLEncoding.EncodeToString(raw),
		"unpadded base64url": base64.RawURLEncoding.EncodeToString(raw),
		"hex":                hex.EncodeToString(raw),
		"upper-case hex":     strings.ToUpper(hex.EncodeToString(raw)),
		"URL query escaped":  url.QueryEscape(value),
		"URL path escaped":   url.PathEscape(value),
		"JSON escaped":       jsonEscaped(value),
	}
}

// leaksIn returns what data holds of secrets, as "<label> as <encoding>", in a stable order.
func leaksIn(data []byte, secrets []knownSecret) []string {
	var found []string
	for _, s := range secrets {
		if s.value == "" {
			continue
		}
		forms := secretForms(s.value)
		for _, encoding := range sortedForms(forms) {
			if bytes.Contains(data, []byte(forms[encoding])) {
				found = append(found, s.label+" as "+encoding)
				break
			}
		}
	}
	return found
}

func sortedForms(forms map[string]string) []string {
	names := make([]string, 0, len(forms))
	for name := range forms {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// supportCommand signs in and runs checkSupport with the secrets drive knows (knownSecrets).
func supportCommand(ctx context.Context, o options) error {
	c, err := managerClient(ctx, o)
	if err != nil {
		return err
	}
	if err := c.signIn(ctx, o); err != nil {
		return err
	}
	secrets, err := o.knownSecrets(ctx)
	if err != nil {
		return err
	}
	return c.checkSupport(ctx, o.dir, secrets)
}

// knownSecrets collects the secrets drive holds, which no bundle or export may show.
func (o options) knownSecrets(ctx context.Context) ([]knownSecret, error) {
	seed, _, err := readSeed(o.seedFile)
	if err != nil {
		return nil, fmt.Errorf("read the TOTP seed: %w", err)
	}
	kitPassphrase, err := readSecret(o.passphraseFile)
	if err != nil {
		return nil, fmt.Errorf("read the kit passphrase: %w", err)
	}
	secrets := []knownSecret{
		{"the administrator password", o.password}, {"the TOTP seed", seed}, {"the recovery kit passphrase", kitPassphrase},
	}
	if len(o.codeFiles) > 0 {
		code, err := readSecret(o.codeFiles[0])
		if err != nil {
			return nil, fmt.Errorf("read the setup code: %w", err)
		}
		secrets = append(secrets, knownSecret{"the setup code", code})
	}
	hsmValues, err := hsmKnownSecrets(o)
	if err != nil {
		return nil, err
	}
	secrets = append(secrets, hsmValues...)
	k, err := openKit(o)
	if err != nil {
		return nil, err
	}
	for _, held := range []struct{ what, name, key string }{
		{"the ILM administrator password", platform.AdminPasswordSecret, adminPasswordKey},
		{"the CBOM store secret key", cbom.StoreSecret, cbom.SecretKeyKey},
		{"the external CBOM store secret key", cbom.ExternalSecret, cbom.SecretKeyKey},
	} {
		step("read " + held.what)
		value, err := o.forwarded().secretValue(ctx, k.Kubeconfig, platform.Namespace, held.name, held.key)
		switch {
		case apierrors.IsNotFound(err):
			fmt.Printf("drive: %s is not in the cluster, so it is not searched for\n", held.what)
		case err != nil:
			return nil, err
		default:
			secrets = append(secrets, knownSecret{held.what, value})
		}
	}
	return secrets, nil
}

// hsmKnownSecrets returns the HSM PIN in --pin-file and the vendor files of --vendor-file, when they are given.
func hsmKnownSecrets(o options) ([]knownSecret, error) {
	var secrets []knownSecret
	if o.pinFile != "" {
		pin, err := readPIN(o.pinFile)
		if err != nil {
			return nil, fmt.Errorf("read the PIN: %w", err)
		}
		secrets = append(secrets, knownSecret{"the HSM PIN", pin})
	}
	files, err := readVendorFiles(o.vendorFiles)
	if err != nil {
		return nil, err
	}
	for name, data := range files {
		secrets = append(secrets, knownSecret{"the HSM vendor file " + name, string(data)})
	}
	return secrets, nil
}

// checkSupport collects a support bundle of the last day with the ILM logs, waits until it is ready, downloads it and
// checks it: the manifest parses, it holds files below each of supportDirs and its logs keep within supportSizeLimit.
// It then downloads the audit export of the last day as JSON lines and checks that. Each is kept in dir once it holds
// none of secrets.
func (c *client) checkSupport(ctx context.Context, dir string, secrets []knownSecret) error {
	step("collect a support bundle")
	if err := c.call(ctx, http.MethodPost, supportPath, map[string]any{"window": supportWindow, "includeIlmLogs": true}, nil); err != nil {
		return err
	}
	status, err := c.waitBundle(ctx)
	if err != nil {
		return err
	}
	step("download the support bundle")
	data, err := c.download(ctx, supportPath+"/file")
	if err != nil {
		return err
	}
	report, err := scanBundle(data, secrets)
	if err != nil {
		return fmt.Errorf("read the bundle: %w", err)
	}
	fmt.Printf("drive: support bundle %s, %d bytes, %d bytes of %d files (%d bytes of logs), %d collection error(s)\n",
		filepath.Base(status.FileName), len(data), report.size, report.files, report.logs, report.errors)
	for _, d := range supportDirs {
		fmt.Printf("drive: support bundle %s: %d file(s)\n", d, report.dirs[d])
	}
	if err := report.verdict(); err != nil {
		return err
	}
	if err := keepFile(dir, filepath.Base(status.FileName), data); err != nil {
		return err
	}
	return c.checkAuditExport(ctx, dir, secrets)
}

// checkAuditExport downloads the audit export of the last day as JSON lines, checks it and keeps it in dir.
func (c *client) checkAuditExport(ctx context.Context, dir string, secrets []knownSecret) error {
	step("download the audit export")
	now := time.Now().UTC()
	query := url.Values{
		"from":   {now.Add(-24 * time.Hour).Format(time.RFC3339)},
		"to":     {now.Format(time.RFC3339)},
		"format": {"jsonl"},
	}
	data, err := c.download(ctx, auditPath+"?"+query.Encode())
	if err != nil {
		return err
	}
	lines := 0
	for _, line := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		if !json.Valid(line) {
			return errors.New("the audit export is not JSON lines")
		}
		lines++
	}
	if lines == 0 {
		return errors.New("the audit export holds no entry")
	}
	fmt.Printf("drive: audit export, %d bytes, %d entries\n", len(data), lines)
	if found := leaksIn(data, secrets); len(found) > 0 {
		return fmt.Errorf("the audit export holds %s", strings.Join(found, ", "))
	}
	return keepFile(dir, auditExportName, data)
}

// bundleStatus is the part of the bundle's state drive reads.
type bundleStatus struct {
	State    string `json:"state"`
	Step     string `json:"step"`
	Progress int    `json:"progress"`
	FileName string `json:"fileName"`
	Error    string `json:"error"`
}

// waitBundle polls until the bundle is ready, which it must be within supportTimeout. A failed read is tried again.
func (c *client) waitBundle(ctx context.Context) (bundleStatus, error) {
	deadline := time.Now().Add(supportTimeout)
	var last bundleStatus
	var lastErr error
	for {
		var st bundleStatus
		if err := c.call(ctx, http.MethodGet, supportPath, nil, &st); err != nil {
			lastErr = err
		} else {
			last, lastErr = st, nil
			switch st.State {
			case "ready":
				return st, nil
			case "failed":
				return st, fmt.Errorf("the support bundle failed at step %s: %s", st.Step, st.Error)
			}
		}
		if time.Now().After(deadline) {
			return last, fmt.Errorf("the support bundle did not finish within %s: state %q, step %q, %d%%, last error: %v",
				supportTimeout, last.State, last.Step, last.Progress, lastErr)
		}
		if err := sleep(ctx, pollInterval); err != nil {
			return last, err
		}
	}
}

// bundleReport is what scanBundle found in a bundle.
type bundleReport struct {
	// size is what the files hold together, the manifest apart, logs what the logs among them hold, and files their
	// number.
	size  int64
	logs  int64
	files int
	// dirs counts the files below each directory of the bundle.
	dirs map[string]int
	// errors is the number of parts the manifest records as not collected.
	errors int
	// manifest is set when the bundle holds a manifest that parses.
	manifest bool
	// leaks are the secrets found, each with the file it was found in.
	leaks []string
}

// verdict is the error for a bundle that is not what a running appliance collects, or that holds a secret.
func (r bundleReport) verdict() error {
	var problems []string
	if !r.manifest {
		problems = append(problems, "it has no "+supportManifest+" that parses")
	}
	for _, d := range supportDirs {
		if r.dirs[d] == 0 {
			problems = append(problems, "it holds no file below "+d+"/")
		}
	}
	if len(r.leaks) > 0 {
		problems = append(problems, "it holds "+strings.Join(r.leaks, ", "))
	}
	if len(problems) > 0 {
		return errors.New("the support bundle is wrong: " + strings.Join(problems, "; "))
	}
	return nil
}

// scanBundle reads the gzip-compressed tar archive data, whose files all lie below one directory, and returns what is in it.
// A bundle whose logs hold more than supportSizeLimit is an error. Nothing it returns shows a secret's value.
func scanBundle(data []byte, secrets []knownSecret) (bundleReport, error) {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return bundleReport{}, err
	}
	report := bundleReport{dirs: map[string]int{}}
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return report, nil
		}
		if err != nil {
			return report, err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		// Every file is read whole, so that a secret anywhere in it is found.
		body, err := io.ReadAll(tr)
		if err != nil {
			return report, err
		}
		name := hdr.Name
		if _, rel, ok := strings.Cut(name, "/"); ok {
			name = rel
		}
		if err := report.add(name, body, secrets); err != nil {
			return report, err
		}
	}
}

// add records the file name of a bundle, whose content is body. Logs that hold more than supportSizeLimit together
// are an error.
func (r *bundleReport) add(name string, body []byte, secrets []knownSecret) error {
	if name == supportManifest {
		var m support.Manifest
		if json.Unmarshal(body, &m) == nil {
			r.manifest, r.errors = true, len(m.Errors)
		}
	} else {
		r.size += int64(len(body))
		r.files++
		r.dirs[strings.SplitN(path.Clean(name), "/", 2)[0]]++
		if strings.HasSuffix(name, ".log") {
			r.logs += int64(len(body))
		}
		if r.logs > supportSizeLimit {
			return fmt.Errorf("the logs of the bundle are larger than %d bytes", supportSizeLimit)
		}
	}
	for _, found := range leaksIn(body, secrets) {
		r.leaks = append(r.leaks, found+" in "+name)
	}
	return nil
}

// keepFile writes data to dir/name, readable by the owner only.
func keepFile(dir, name string, data []byte) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, name), data, 0o600)
}

// jsonEscaped returns s as the content of a JSON string, as an encoder that escapes <, > and & writes it.
func jsonEscaped(s string) string {
	b, _ := json.Marshal(s) // a string always encodes
	return string(b[1 : len(b)-1])
}
