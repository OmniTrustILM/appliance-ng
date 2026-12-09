package talos

import (
	"context"
	"fmt"

	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/siderolabs/talos/pkg/machinery/resources/block"
	"github.com/siderolabs/talos/pkg/machinery/resources/hardware"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Hardware is what a node reports of its machine.
type Hardware struct {
	// CPUs is the number of logical CPUs.
	CPUs        int
	MemoryBytes uint64
	// Installed tells whether Talos runs from an installed disk; false while it runs from the ISO.
	Installed bool
}

// Hardware reports the logical CPUs and the memory of the node and whether it runs from an installed disk.
func (n *node) Hardware(ctx context.Context) (Hardware, error) {
	var hw Hardware
	cores, err := safe.StateListAll[*hardware.CPUCore](ctx, n.st)
	if err != nil {
		return hw, fmt.Errorf("list CPU cores: %w", err)
	}
	for c := range cores.All() {
		hw.CPUs += len(c.TypedSpec().LogicalCPUs)
	}
	mem, err := n.c.Memory(ctx)
	if err != nil {
		return hw, fmt.Errorf("read memory: %w", err)
	}
	for _, m := range mem.GetMessages() {
		hw.MemoryBytes = m.GetMeminfo().GetMemtotal() * 1024
	}
	_, err = safe.StateGetByID[*block.SystemDisk](ctx, n.st, block.SystemDiskID)
	switch {
	case err == nil:
		hw.Installed = true
	case !state.IsNotFoundError(err) && status.Code(err) != codes.NotFound:
		return hw, fmt.Errorf("read system disk: %w", err)
	}
	return hw, nil
}

// MachineUUID returns the SMBIOS UUID of the node, which Talos derives the node key of a volume from.
func (n *node) MachineUUID(ctx context.Context) (string, error) {
	r, err := safe.StateGetByID[*hardware.SystemInformation](ctx, n.st, hardware.SystemInformationID)
	if err != nil {
		return "", fmt.Errorf("read the system information: %w", err)
	}
	return r.TypedSpec().UUID, nil
}
