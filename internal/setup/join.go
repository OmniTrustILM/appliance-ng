package setup

import (
	"context"
	"fmt"
	"strings"

	"github.com/OmniTrustILM/appliance-ng/internal/api/setupapi"
	"github.com/OmniTrustILM/appliance-ng/internal/machineconfig"
	"github.com/OmniTrustILM/appliance-ng/internal/talos"
)

// NodeInfo is what the node reports to a cluster it is to join; nothing of it is secret.
type NodeInfo struct {
	// Release is the appliance release the node runs.
	Release string
	// Arch is the CPU architecture the node runs, as Go names it.
	Arch     string
	Hardware talos.Hardware
	Disks    []talos.Disk
	// Network is the network setup DHCP gave the node.
	Network talos.Network
	// PCRKeyFingerprint is the fingerprint of the PCR signing key the node would seal its volumes to its TPM under;
	// empty when it would not seal them to a TPM.
	PCRKeyFingerprint string
}

// GetSetupJoinInfo reports the node to the cluster that signed in with the setup code.
func (w *wizard) GetSetupJoinInfo(ctx context.Context, _ setupapi.GetSetupJoinInfoRequestObject) (setupapi.GetSetupJoinInfoResponseObject, error) {
	info, err := w.deps.Info(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the node for a join: %w", err)
	}
	data, dedicated := talos.DataDisk(info.Disks)
	out := setupapi.JoinInfo{
		Release: info.Release, Arch: info.Arch, Installed: info.Hardware.Installed, EncryptsVolumes: new(true), Cpus: info.Hardware.CPUs,
		MemoryBytes: int64(info.Hardware.MemoryBytes), Disks: make([]setupapi.JoinDisk, 0, len(info.Disks)),
		Network: dhcpSettings(info.Network),
	}
	if info.Network.Link != "" {
		out.Link = &info.Network.Link
	}
	if info.PCRKeyFingerprint != "" {
		out.PcrKeyFingerprint = &info.PCRKeyFingerprint
	}
	for _, d := range info.Disks {
		disk := setupapi.JoinDisk{
			DevPath: d.DevPath, SizeBytes: int64(d.SizeBytes), System: d.System, Empty: d.Empty,
			Data: (dedicated && d.ID != "" && d.ID == data.ID) || (!dedicated && d.System),
		}
		if d.ID != "" {
			disk.Id = &d.ID
		}
		out.Disks = append(out.Disks, disk)
	}
	return setupapi.GetSetupJoinInfo200JSONResponse(out), nil
}

// PostSetupJoin applies the configuration a cluster sent, with the join request, once: the setup code is checked
// again with the wizard's lock-out, and the wizard closes. Neither the configuration nor the code is logged.
func (w *wizard) PostSetupJoin(_ context.Context, req setupapi.PostSetupJoinRequestObject) (setupapi.PostSetupJoinResponseObject, error) {
	if req.Body == nil || strings.TrimSpace(deref(req.Body.Code)) == "" || deref(req.Body.Config) == "" {
		return setupapi.PostSetupJoin400JSONResponse{BadRequestJSONResponse: badRequest("config", "Send the setup code and the configuration.")}, nil
	}
	if w.currentStep() == setupapi.Applying {
		return setupapi.PostSetupJoin409JSONResponse(installing), nil
	}
	if refused := w.verifyCode(*req.Body.Code); refused != nil {
		return setupapi.PostSetupJoin401JSONResponse{LockedJSONResponse: *refused}, nil
	}
	config, role, err := machineconfig.WithJoinRequest([]byte(*req.Body.Config))
	if err != nil {
		w.deps.Log.Warn("join configuration refused", "reason", err.Error())
		return setupapi.PostSetupJoin400JSONResponse{BadRequestJSONResponse: badRequest("config", "The configuration is not one this node can join with.")}, nil
	}

	w.mu.Lock()
	if w.step == setupapi.Applying {
		w.mu.Unlock()
		return setupapi.PostSetupJoin409JSONResponse(installing), nil
	}
	w.step = setupapi.Applying
	w.mu.Unlock()

	w.deps.Log.Info("join request accepted", "role", role)
	w.deps.Apply(machineconfig.Input{Join: config})
	return setupapi.PostSetupJoin202Response{}, nil
}
