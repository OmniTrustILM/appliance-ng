package firstboot

import (
	"errors"
	"net/netip"
	"strings"
	"testing"

	"github.com/OmniTrustILM/appliance-ng/internal/machineconfig"
	"github.com/OmniTrustILM/appliance-ng/internal/talos"
)

const gb = 1000 * 1000 * 1000

func TestRunListsDisksWithTheInstallSelector(t *testing.T) {
	node := &fakeNode{stage: talos.StageMaintenance, addrs: [][]netip.Prefix{globalAddr}}
	h := newHarness(node, nil)
	h.start(t)

	eventually(t, "apply", func() bool { return len(node.snapshot().applied) == 1 })
	if got := node.snapshot().installSelector; got != machineconfig.InstallDiskSelector {
		t.Errorf("disks listed with install selector %q, want %q", got, machineconfig.InstallDiskSelector)
	}
}

func TestRunConfiguresTheDataDisk(t *testing.T) {
	node := &fakeNode{stage: talos.StageMaintenance, addrs: [][]netip.Prefix{globalAddr}, disks: []talos.Disk{
		{ID: "sys", DevPath: "/dev/vda", SizeBytes: 50 * gb, System: true},
		{ID: "ilm-data", DevPath: "/dev/vdb", SizeBytes: 20 * gb, Empty: true},
	}}
	h := newHarness(node, nil)
	h.start(t)

	eventually(t, "apply", func() bool { return len(node.snapshot().applied) == 1 })
	if got := h.inputs[0].DataDisk; got != "ilm-data" {
		t.Errorf("DataDisk = %q, want ilm-data", got)
	}
	logs := h.log.String()
	if strings.Contains(logs, "ilm-data") {
		t.Errorf("the log names the disk ID:\n%s", logs)
	}
	if !strings.Contains(logs, "/dev/vdb") {
		t.Errorf("the log does not name the chosen device:\n%s", logs)
	}
}

func TestRunKeepsDataOnTheSystemDiskWithoutASecondDisk(t *testing.T) {
	node := &fakeNode{stage: talos.StageMaintenance, addrs: [][]netip.Prefix{globalAddr}}
	h := newHarness(node, nil)
	node.disks = []talos.Disk{{ID: "sys", DevPath: "/dev/vda", SizeBytes: 50 * gb, System: true, Probed: true},
		{DevPath: "/dev/vdb", SizeBytes: 30 * gb}}
	h.start(t)

	eventually(t, "apply", func() bool { return len(node.snapshot().applied) == 1 })
	logs := h.log.String()
	if !strings.Contains(logs, "not probed yet") || !strings.Contains(logs, "/dev/vdb") ||
		!strings.Contains(logs, "system disk\" device=/dev/vda") {
		t.Errorf("the log does not explain the fallback:\n%s", logs)
	}
	if got := h.inputs[0].DataDisk; got != "" {
		t.Errorf("DataDisk = %q, want the system disk", got)
	}
}

func TestRunNeedsTheDiskList(t *testing.T) {
	node := &fakeNode{stage: talos.StageMaintenance, addrs: [][]netip.Prefix{globalAddr}, disksErr: errors.New("machined unavailable")}
	h := newHarness(node, nil)
	h.start(t)

	eventually(t, "error status", func() bool { return strings.Contains(h.store.Get().Message, "machined unavailable") })
	if s := node.snapshot(); len(s.applied) != 0 {
		t.Errorf("applied %d configurations without the disk list", len(s.applied))
	}
}
