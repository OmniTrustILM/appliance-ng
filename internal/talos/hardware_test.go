package talos

import (
	"context"
	"testing"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/state"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	"github.com/siderolabs/talos/pkg/machinery/resources/block"
	"github.com/siderolabs/talos/pkg/machinery/resources/hardware"
	"google.golang.org/protobuf/types/known/emptypb"
)

func (f *fakeMachine) Memory(ctx context.Context, _ *emptypb.Empty) (*machineapi.MemoryResponse, error) {
	if err := authorize(ctx); err != nil {
		return nil, err
	}
	if f.memErr != nil {
		return nil, f.memErr
	}
	return &machineapi.MemoryResponse{Messages: []*machineapi.Memory{{Meminfo: &machineapi.MemInfo{Memtotal: f.memTotal}}}}, nil
}

func TestHardware(t *testing.T) {
	n := dialFake(t, &fakeMachine{memTotal: 8 * 1024 * 1024})
	n.st = newState(t)
	for i, cpus := range [][]uint32{{0, 1}, {2, 3}} {
		core := hardware.NewCPUCore(string(rune('a' + i)))
		core.TypedSpec().LogicalCPUs = cpus
		if err := n.st.Create(context.Background(), core); err != nil {
			t.Fatal(err)
		}
	}

	hw, err := n.Hardware(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if hw != (Hardware{CPUs: 4, MemoryBytes: 8 << 30}) {
		t.Errorf("hardware %+v, want 4 CPUs, 8 GiB, running from the ISO", hw)
	}

	if err := n.st.Create(context.Background(), block.NewSystemDisk(block.NamespaceName, block.SystemDiskID)); err != nil {
		t.Fatal(err)
	}
	if hw, err := n.Hardware(context.Background()); err != nil || !hw.Installed {
		t.Errorf("hardware %+v, %v; want installed", hw, err)
	}
}

// failingList fails every List.
type failingList struct{ state.State }

func (failingList) List(context.Context, resource.Kind, ...state.ListOption) (resource.List, error) {
	return resource.List{}, status.Error(codes.Unavailable, "machined unavailable")
}

func TestHardwareErrors(t *testing.T) {
	if _, err := (&node{st: failingList{newState(t)}}).Hardware(context.Background()); err == nil {
		t.Error("hardware without the CPU cores")
	}
	n := dialFake(t, &fakeMachine{memErr: status.Error(codes.Unavailable, "down")})
	n.st = newState(t)
	if _, err := n.Hardware(context.Background()); err == nil {
		t.Error("hardware without the memory")
	}
	n = dialFake(t, &fakeMachine{})
	n.st = failingState{newState(t)}
	if _, err := n.Hardware(context.Background()); err == nil {
		t.Error("hardware without the system disk")
	}
}

func TestMachineUUID(t *testing.T) {
	n := &node{st: newState(t)}
	if _, err := n.MachineUUID(context.Background()); err == nil {
		t.Fatal("no error without the resource")
	}
	r := hardware.NewSystemInformation(hardware.SystemInformationID)
	r.TypedSpec().UUID = "8c3a1f52-6b1e-4d7a-9e2f-0b5c4d3e2a19"
	if err := n.st.Create(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	if got, err := n.MachineUUID(context.Background()); err != nil || got != r.TypedSpec().UUID {
		t.Fatalf("got %q, %v", got, err)
	}
}
