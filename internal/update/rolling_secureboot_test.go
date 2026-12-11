package update_test

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/bundle"
	"github.com/OmniTrustILM/appliance-ng/internal/release"
	"github.com/OmniTrustILM/appliance-ng/internal/secureboot"
	"github.com/OmniTrustILM/appliance-ng/internal/talos"
	"github.com/OmniTrustILM/appliance-ng/internal/update"
)

const enrolledFingerprint = "AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99"

// pinSecureBoot makes the stored system bundle name fingerprint as the key its Secure Boot media are signed with.
func (e *systemEnv) pinSecureBoot(fingerprint string) {
	e.t.Helper()
	e.pinKeys(fingerprint, fingerprint)
}

// pinKeys makes the stored system bundle name signing as the key its kernel image is signed with, and pcr as the key
// its PCRs are signed with.
func (e *systemEnv) pinKeys(signing, pcr string) {
	e.t.Helper()
	file := filepath.Join(e.dir, release.BundleSystem, systemTo+"-"+testArch, "release.yaml")
	data, err := os.ReadFile(file)
	if err != nil {
		e.t.Fatal(err)
	}
	data = append(data, []byte("secureBoot:\n  signingKeyFingerprint: "+signing+"\n  pcrKeyFingerprint: "+pcr+"\n")...)
	if err := os.WriteFile(file, data, 0o600); err != nil {
		e.t.Fatal(err)
	}
}

// reportSecureBoot records the Secure Boot state of the nodes named in states, by name, as the manager observed it:
// a node with Secure Boot disabled encrypts with a node key, any other was installed with a release signed by
// enrolledFingerprint and seals its volumes to the TPM under the PCR key the release names.
func (e *systemEnv) reportSecureBoot(states map[string]string) {
	e.t.Helper()
	nodes := map[string]v1alpha1.NodeStatus{}
	for name, state := range states {
		nodes[name] = securedNode(state)
		if state == secureboot.Disabled {
			nodes[name] = v1alpha1.NodeStatus{SecureBoot: state, Encryption: talos.EncryptionNodeKey}
		}
	}
	e.reportNodes(nodes)
}

// securedNode is the status of a node in the Secure Boot state state that was installed with a release signed by
// enrolledFingerprint and seals its volumes to the TPM under the same PCR key.
func securedNode(state string) v1alpha1.NodeStatus {
	return v1alpha1.NodeStatus{SecureBoot: state, Encryption: talos.EncryptionTPM, PCRKeyFingerprint: enrolledFingerprint,
		SigningKeyFingerprint: enrolledFingerprint}
}

// reportNodes records the status of the nodes named in nodes, by name, as the manager observed it.
func (e *systemEnv) reportNodes(nodes map[string]v1alpha1.NodeStatus) {
	e.t.Helper()
	e.updateStatus(func(st *v1alpha1.ApplianceStatus) {
		st.Cluster = &v1alpha1.ClusterStatus{}
		for name, n := range nodes {
			n.HostName = name + domain
			st.Cluster.Nodes = append(st.Cluster.Nodes, n)
		}
	})
}

// TestRollingAbortsNodeOnUnsignedImage refuses an installer image that is not signed by the release's key before the
// first node is drained or installed: no node leaves its version and every node stays in service.
func TestRollingAbortsNodeOnUnsignedImage(t *testing.T) {
	for _, state := range []string{secureboot.Enabled, secureboot.Unknown, ""} {
		t.Run("node "+state, func(t *testing.T) {
			e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
			e.pinSecureBoot(enrolledFingerprint)
			e.reportSecureBoot(map[string]string{nodeWorker: state})
			e.tagger.stagedErr = errors.Join(secureboot.ErrNotSigned, errors.New("signed by another key"))
			u := e.update()
			if u.Message != update.UnsignedImage || u.PointOfNoReturn {
				t.Fatalf("update %+v, want failed with %s", u, update.UnsignedImage)
			}
			for _, name := range []string{nodeName, nodeB, nodeC, nodeWorker} {
				if got := c.of(name); len(got) != 0 {
					t.Errorf("calls of node %s %q, want none: it stays on its version in service", name, got)
				}
			}
			if got := e.tagger.stagedCalls(); len(got) != 1 || !slices.Equal(got[0], []string{enrolledFingerprint}) {
				t.Errorf("staged checks with %v, want one with the pinned fingerprint", got)
			}
			e.wantHoldFree()
		})
	}
}

// TestRollingChecksTheImageOfEachNode aborts at the second node, which is drained and installed no more than the
// first: the node updated before it is rolled back.
func TestRollingChecksTheImageOfEachNode(t *testing.T) {
	e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
	e.pinSecureBoot(enrolledFingerprint)
	e.reportSecureBoot(map[string]string{nodeName: secureboot.Enabled, nodeB: secureboot.Enabled, nodeC: secureboot.Enabled, nodeWorker: secureboot.Enabled})
	e.tagger.stagedErrFrom(2, secureboot.ErrNotSigned)
	u := e.update()
	if u.Message != update.UnsignedImage {
		t.Fatalf("update %+v, want failed with %s", u, update.UnsignedImage)
	}
	if got := c.order("rollback"); !slices.Equal(got, []string{nodeWorker}) {
		t.Errorf("rolled back %v, want the first node", got)
	}
	if got := c.of(nodeB); len(got) != 0 {
		t.Errorf("calls of the node whose image was refused %q, want none", got)
	}
}

// TestRollingSkipsTheCheckWithoutSecureBoot checks no image of a node that reports Secure Boot disabled, nor of a
// release that names no key.
func TestRollingSkipsTheCheckWithoutSecureBoot(t *testing.T) {
	t.Run("disabled", func(t *testing.T) {
		e, _ := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
		e.pinSecureBoot(enrolledFingerprint)
		e.tagger.stagedErr = secureboot.ErrNotSigned
		e.reportSecureBoot(map[string]string{
			nodeName: secureboot.Disabled, nodeB: secureboot.Disabled, nodeC: secureboot.Disabled,
			nodeWorker: secureboot.Disabled,
		})
		if u := e.update(); u.Step != update.StepDone {
			t.Errorf("update %+v, want done", u)
		}
		if got := e.tagger.stagedCalls(); len(got) != 0 {
			t.Errorf("staged checks %v, want none", got)
		}
	})
	t.Run("no pin", func(t *testing.T) {
		e, _ := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
		e.tagger.stagedErr = secureboot.ErrNotSigned
		if u := e.update(); u.Step != update.StepDone {
			t.Errorf("update %+v, want done", u)
		}
		if got := e.tagger.stagedCalls(); len(got) != 0 {
			t.Errorf("staged checks %v, want none", got)
		}
	})
}

// TestRollingReportsAnImageThatCannotBeChecked refuses an image that could not be read as it refuses an unsigned one.
func TestRollingReportsAnImageThatCannotBeChecked(t *testing.T) {
	e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
	e.pinSecureBoot(enrolledFingerprint)
	e.reportSecureBoot(map[string]string{nodeWorker: secureboot.Unknown})
	e.tagger.stagedErr = errors.New("registry unreachable")
	if u := e.update(); u.Message != update.UnsignedImage {
		t.Errorf("update %+v, want failed with %s", u, update.UnsignedImage)
	}
	if got := c.of(nodeWorker); len(got) != 0 {
		t.Errorf("calls of a node %q, want none", got)
	}
}

// stagedCalls are the fingerprints of each check of a staged image.
func (f *fakeTagger) stagedCalls() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.staged)
}

// stagedErrFrom refuses the checks from the n-th on with err.
func (f *fakeTagger) stagedErrFrom(n int, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stagedFrom, f.stagedErr = n, err
}

// CheckStaged records the check and refuses it as the test set up.
func (f *fakeTagger) CheckStaged(_ context.Context, _ bundle.ImageRef, enrolled []string, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.staged = append(f.staged, slices.Clone(enrolled))
	if len(f.staged) < f.stagedFrom {
		return nil
	}
	return f.stagedErr
}

// TestRollingRefusesAPinWithoutAFingerprint does not take a secureBoot block with no fingerprint for a release that
// names no key.
func TestRollingRefusesAPinWithoutAFingerprint(t *testing.T) {
	e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
	e.pinSecureBoot(`""`)
	if u := e.update(); u.Message != update.InvalidBundle {
		t.Errorf("update %+v, want failed with %s", u, update.InvalidBundle)
	}
	if got := c.of(nodeWorker); len(got) != 0 {
		t.Errorf("calls of a node %q, want none", got)
	}
}

// TestRollingRefusesAnUnsignedReleaseUnlessTheNodeIsKnownToBoot refuses a release that names no key on a node that
// enforces Secure Boot, which cannot boot it, and on one whose state is unknown or unrecorded.
func TestRollingRefusesAnUnsignedReleaseUnlessTheNodeIsKnownToBoot(t *testing.T) {
	for _, state := range []string{secureboot.Enabled, secureboot.Unknown, ""} {
		t.Run("node "+state, func(t *testing.T) {
			e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
			e.reportSecureBoot(map[string]string{nodeWorker: state})
			if u := e.update(); u.Message != update.UnsignedImage {
				t.Errorf("update %+v, want failed with %s", u, update.UnsignedImage)
			}
			if got := c.of(nodeWorker); len(got) != 0 {
				t.Errorf("calls of a node %q, want none", got)
			}
			if got := e.tagger.stagedCalls(); len(got) != 0 {
				t.Errorf("staged checks %v, want none: there is no key to compare with", got)
			}
		})
	}
}

// TestSingleNodeUpdateChecksTheStagedImage applies the same rules to the system update of a single node, before it
// installs anything.
func TestSingleNodeUpdateChecksTheStagedImage(t *testing.T) {
	run := func(t *testing.T, pinned bool, state string, stagedErr error) *systemEnv {
		t.Helper()
		e := newSystemEnv(t)
		if pinned {
			e.pinSecureBoot(enrolledFingerprint)
		}
		e.reportSecureBoot(map[string]string{"node": state})
		e.tagger.stagedErr = stagedErr
		old := e.oldManager()
		if err := old.StartSystem(t.Context(), systemTo, "admin"); err != nil {
			t.Fatal(err)
		}
		e.waitHandedOver()
		return e
	}
	refuse := func(t *testing.T, e *systemEnv) {
		t.Helper()
		jobs := e.newManager()
		if err := jobs.Resume(t.Context()); err != nil {
			t.Fatal(err)
		}
		e.handedBack(jobs, update.UnsignedImage)
		if e.node.count("upgrade") != 0 || e.node.count("set") != 0 {
			t.Errorf("Talos calls %q, want none: nothing is installed", e.node.called())
		}
	}
	t.Run("unsigned image", func(t *testing.T) {
		refuse(t, run(t, true, secureboot.Enabled, secureboot.ErrNotSigned))
	})
	t.Run("unknown state", func(t *testing.T) {
		refuse(t, run(t, true, secureboot.Unknown, secureboot.ErrNotSigned))
	})
	t.Run("unsigned release on a node that enforces", func(t *testing.T) {
		refuse(t, run(t, false, secureboot.Enabled, nil))
	})
	t.Run("unsigned release on a node of unknown state", func(t *testing.T) {
		refuse(t, run(t, false, secureboot.Unknown, nil))
	})
	t.Run("disabled", func(t *testing.T) {
		e := run(t, true, secureboot.Disabled, secureboot.ErrNotSigned)
		if u := e.takeOver(); u.Step != update.StepDone {
			t.Errorf("update %+v, want done", u)
		}
		if got := e.tagger.stagedCalls(); len(got) != 0 {
			t.Errorf("staged checks %v, want none", got)
		}
	})
}

// TestRollingRefusesANodeSealedToAnotherPCRKey refuses a node whose volumes may be sealed to its TPM under a PCR key
// the release does not sign with, before it is drained, and takes one that reports a node key or no encryption.
func TestRollingRefusesANodeSealedToAnotherPCRKey(t *testing.T) {
	const otherFingerprint = "11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00"
	for name, tc := range map[string]struct {
		node   v1alpha1.NodeStatus
		pcrKey string
		want   string
	}{
		"Secure Boot disabled, TPM, another key": {v1alpha1.NodeStatus{SecureBoot: secureboot.Disabled, Encryption: talos.EncryptionTPM, PCRKeyFingerprint: otherFingerprint}, enrolledFingerprint, update.PCRKeyMismatch},
		"Secure Boot disabled, TPM, no pin":      {v1alpha1.NodeStatus{SecureBoot: secureboot.Disabled, Encryption: talos.EncryptionTPM, PCRKeyFingerprint: enrolledFingerprint}, "none", update.PCRKeyMismatch},
		"no key in the release":                  {v1alpha1.NodeStatus{Encryption: talos.EncryptionTPM, PCRKeyFingerprint: enrolledFingerprint}, `""`, update.PCRKeyMismatch},
		"TPM, another key":                       {v1alpha1.NodeStatus{Encryption: talos.EncryptionTPM, PCRKeyFingerprint: otherFingerprint}, "", update.PCRKeyMismatch},
		"node key, another key":                  {v1alpha1.NodeStatus{Encryption: talos.EncryptionNodeKey, PCRKeyFingerprint: otherFingerprint}, "", ""},
		"no encryption, no key":                  {v1alpha1.NodeStatus{Encryption: talos.EncryptionNone}, "", ""},
		"TPM, the release's key":                 {v1alpha1.NodeStatus{Encryption: talos.EncryptionTPM, PCRKeyFingerprint: enrolledFingerprint}, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
			switch tc.pcrKey {
			case "":
				e.pinSecureBoot(enrolledFingerprint)
			case "none":
			default:
				e.pinKeys(enrolledFingerprint, tc.pcrKey)
			}
			nodes := map[string]v1alpha1.NodeStatus{}
			for _, n := range []string{nodeName, nodeB, nodeC, nodeWorker} {
				nodes[n] = securedNode(secureboot.Enabled)
			}
			tc.node.SecureBoot = cmp.Or(tc.node.SecureBoot, secureboot.Enabled)
			tc.node.SigningKeyFingerprint = enrolledFingerprint
			nodes[nodeWorker] = tc.node
			e.reportNodes(nodes)
			u := e.update()
			if tc.want == "" {
				if u.Step != update.StepDone {
					t.Errorf("update %+v, want done", u)
				}
				return
			}
			if u.Message != tc.want || u.PointOfNoReturn {
				t.Fatalf("update %+v, want failed with %s", u, tc.want)
			}
			if got := c.of(nodeWorker); len(got) != 0 {
				t.Errorf("calls of the node %q, want none: it stays on its version in service", got)
			}
		})
	}
}

// TestRollingWaitsForTheEncryptionOfANode neither refuses nor touches a node whose encryption, or the PCR key of its
// sealed volumes, is not recorded yet, as right after an update from a release that recorded neither; the update
// resumes once they are.
func TestRollingWaitsForTheEncryptionOfANode(t *testing.T) {
	for name, unrecorded := range map[string]v1alpha1.NodeStatus{
		"encryption":            {SecureBoot: secureboot.Enabled, SigningKeyFingerprint: enrolledFingerprint},
		"PCR key of a TPM node": {SecureBoot: secureboot.Enabled, Encryption: talos.EncryptionTPM, SigningKeyFingerprint: enrolledFingerprint},
	} {
		t.Run(name, func(t *testing.T) {
			e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
			e.releaseKey = enrolledFingerprint
			e.pinSecureBoot(enrolledFingerprint)
			recorded := map[string]v1alpha1.NodeStatus{}
			for _, n := range []string{nodeName, nodeB, nodeC, nodeWorker} {
				recorded[n] = securedNode(secureboot.Enabled)
			}
			waiting := maps.Clone(recorded)
			waiting[nodeWorker] = unrecorded
			e.reportNodes(waiting)
			if err := e.oldManager().StartSystem(t.Context(), systemTo, "admin"); err != nil {
				t.Fatal(err)
			}
			e.waitHandedOver()
			jobs := e.newManager()
			if err := jobs.Resume(t.Context()); err != nil {
				t.Fatal(err)
			}
			e.waitStopped(jobs)
			if u := e.waitFor("the status", func(*v1alpha1.UpdateStatus) bool { return true }); u.Message != "" || u.Step == update.StepDone {
				t.Fatalf("update %+v, want it waiting", u)
			}
			if got := c.of(nodeWorker); len(got) != 0 {
				t.Errorf("calls of the node %q, want none while its encryption is not recorded", got)
			}

			e.reportNodes(recorded)
			if u := e.takeOver(); u.Step != update.StepDone {
				t.Errorf("update %+v, want done once the encryption is recorded", u)
			}
		})
	}
}

// TestRollingRefusesANodeOfUnrecordedSigningKey refuses, before it is drained, a node whose installed signing key is
// not recorded, as one installed by a release that recorded none: no key is known to be enrolled in its firmware.
func TestRollingRefusesANodeOfUnrecordedSigningKey(t *testing.T) {
	for name, state := range map[string]string{"enabled": secureboot.Enabled, "unknown state": secureboot.Unknown} {
		t.Run(name, func(t *testing.T) {
			e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
			e.releaseKey = enrolledFingerprint
			e.pinSecureBoot(enrolledFingerprint)
			nodes := map[string]v1alpha1.NodeStatus{}
			for _, n := range []string{nodeName, nodeB, nodeC, nodeWorker} {
				nodes[n] = securedNode(secureboot.Enabled)
			}
			nodes[nodeWorker] = v1alpha1.NodeStatus{SecureBoot: state, Encryption: talos.EncryptionTPM, PCRKeyFingerprint: enrolledFingerprint}
			e.reportNodes(nodes)
			if u := e.update(); u.Message != update.UnsignedImage || u.PointOfNoReturn {
				t.Fatalf("update %+v, want failed with %s", u, update.UnsignedImage)
			}
			if got := c.of(nodeWorker); len(got) != 0 {
				t.Errorf("calls of the node %q, want none: it stays on its version in service", got)
			}
			if got := e.tagger.stagedCalls(); len(got) != 0 {
				t.Errorf("staged checks %v, want none", got)
			}
		})
	}
}

// newFingerprint is the key the release updated to signs with, another than the one the nodes were installed with.
const newFingerprint = "11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00"

// nodeKeys are the keys each node of the cluster was installed or joined with, by name, one for each node.
var nodeKeys = map[string]string{
	nodeName:   "01:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00",
	nodeB:      "02:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00",
	nodeC:      "03:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00",
	nodeWorker: "04:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00",
}

// signingKeys are the signing keys recorded for the nodes, by name.
func (e *systemEnv) signingKeys() map[string]string {
	e.t.Helper()
	keys := map[string]string{}
	for _, n := range e.appliance().Status.Cluster.Nodes {
		keys[strings.TrimSuffix(n.HostName, domain)] = n.SigningKeyFingerprint
	}
	return keys
}

// TestRollingChecksTheKeyInstalledOnTheNode checks the installer of a release that signs with a new key against the
// key each node was installed with, each node's own, and leaves the recorded keys as they are: an update does not
// change the key the firmware enrolled.
func TestRollingChecksTheKeyInstalledOnTheNode(t *testing.T) {
	e, _ := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
	e.releaseKey = enrolledFingerprint
	e.pinKeys(newFingerprint, enrolledFingerprint)
	nodes := map[string]v1alpha1.NodeStatus{}
	for name, key := range nodeKeys {
		n := securedNode(secureboot.Enabled)
		n.SigningKeyFingerprint = key
		nodes[name] = n
	}
	e.reportNodes(nodes)
	if u := e.update(); u.Step != update.StepDone {
		t.Fatalf("update %+v, want done", u)
	}
	var want [][]string
	for _, name := range []string{nodeWorker, nodeB, nodeC, nodeName} {
		want = append(want, []string{nodeKeys[name]})
	}
	if got := e.tagger.stagedCalls(); !slices.EqualFunc(got, want, slices.Equal) {
		t.Errorf("staged checks with %v, want %v: each node's own key, in the order of the update", got, want)
	}
	if got := e.signingKeys(); !maps.Equal(got, nodeKeys) {
		t.Errorf("signing keys %v, want those recorded before the update", got)
	}
}

// TestRollingChecksAgainstTheReleaseOfATestBuild checks the installer of a node whose key is not recorded against the
// key the bundle's release names when the manager's own release names none, as in a test build signed with a key
// only the bundle names.
func TestRollingChecksAgainstTheReleaseOfATestBuild(t *testing.T) {
	e, _ := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
	e.pinKeys(newFingerprint, enrolledFingerprint)
	nodes := map[string]v1alpha1.NodeStatus{}
	for name := range nodeKeys {
		n := securedNode(secureboot.Enabled)
		n.SigningKeyFingerprint = ""
		nodes[name] = n
	}
	e.reportNodes(nodes)
	if u := e.update(); u.Step != update.StepDone {
		t.Fatalf("update %+v, want done", u)
	}
	got := e.tagger.stagedCalls()
	if len(got) != 4 || slices.ContainsFunc(got, func(keys []string) bool { return !slices.Equal(keys, []string{newFingerprint}) }) {
		t.Errorf("staged checks with %v, want one per node with the key the bundle's release names", got)
	}
}

// TestSingleNodeUpdateChecksTheKeyInstalledOnTheNode checks the installer of a release that signs with a new key
// against the key the node was installed with, and leaves that key recorded.
func TestSingleNodeUpdateChecksTheKeyInstalledOnTheNode(t *testing.T) {
	e := newSystemEnv(t)
	e.releaseKey = enrolledFingerprint
	e.pinKeys(newFingerprint, enrolledFingerprint)
	e.reportSecureBoot(map[string]string{"node": secureboot.Enabled})
	if u := e.update(); u.Step != update.StepDone {
		t.Fatalf("update %+v, want done", u)
	}
	if got := e.tagger.stagedCalls(); len(got) != 1 || !slices.Equal(got[0], []string{enrolledFingerprint}) {
		t.Errorf("staged checks with %v, want one with the key installed on the node", got)
	}
	if got := e.signingKeys(); got["node"] != enrolledFingerprint {
		t.Errorf("signing keys %v, want the one recorded before the update", got)
	}
}

// TestSingleNodeUpdateRefusesAnUnrecordedKey refuses, before anything is installed, the update of a node that
// enforces Secure Boot while the key installed on it is not recorded and the manager's release names one, and hands
// the update back.
func TestSingleNodeUpdateRefusesAnUnrecordedKey(t *testing.T) {
	e := newSystemEnv(t)
	e.releaseKey = enrolledFingerprint
	e.pinSecureBoot(enrolledFingerprint)
	unrecorded := securedNode(secureboot.Enabled)
	unrecorded.SigningKeyFingerprint = ""
	e.reportNodes(map[string]v1alpha1.NodeStatus{"node": unrecorded})
	if err := e.oldManager().StartSystem(t.Context(), systemTo, "admin"); err != nil {
		t.Fatal(err)
	}
	e.waitHandedOver()
	jobs := e.newManager()
	if err := jobs.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.handedBack(jobs, update.UnsignedImage)
	if e.node.count("upgrade") != 0 || e.node.count("set") != 0 {
		t.Errorf("Talos calls %q, want none", e.node.called())
	}
	if got := e.tagger.stagedCalls(); len(got) != 0 {
		t.Errorf("staged checks %v, want none", got)
	}
}
