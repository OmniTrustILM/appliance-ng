package support

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/resources/block"
	"github.com/siderolabs/talos/pkg/machinery/resources/network"
	talostime "github.com/siderolabs/talos/pkg/machinery/resources/time"
	"github.com/siderolabs/talos/pkg/machinery/resources/v1alpha1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/OmniTrustILM/appliance-ng/internal/talos"
)

// TalosSource resolves the nodes and their diagnostics at the start of a bundle; an error is recorded as a manifest
// error.
type TalosSource func(ctx context.Context) (nodes []string, diag func(name string) talos.Diagnostics, err error)

// talosServices are the system services whose logs a bundle holds.
var talosServices = []string{"machined", "apid", "trustd", "kubelet", "etcd", "containerd", "cri"}

type talosResource struct {
	file, namespace, typ string
}

var talosResources = []talosResource{
	{"services.yaml", v1alpha1.NamespaceName, v1alpha1.ServiceType},
	{"volumes.yaml", block.NamespaceName, block.VolumeStatusType},
	{"addresses.yaml", network.NamespaceName, network.AddressStatusType},
	{"routes.yaml", network.NamespaceName, network.RouteStatusType},
	{"time.yaml", v1alpha1.NamespaceName, talostime.StatusType},
}

// Collect adds the logs, the state and the redacted configuration of every node to the archive. A node or a part
// of it that cannot be read is recorded as an error in the archive and does not stop the others.
func (t TalosSource) Collect(ctx context.Context, a *Archive) {
	nodes, diag, err := t(ctx)
	if err != nil {
		a.Error("talos", err)
		return
	}
	for _, node := range nodes {
		if ctx.Err() != nil {
			a.Error("talos", ctx.Err())
			return
		}
		collectTalosNode(ctx, a, node, diag(node))
	}
}

// callTimeout bounds every call to a node, and how long a log stream may send nothing, whether or not the caller's
// context has a deadline.
var callTimeout = 30 * time.Second

// unreachable reports whether err says that the node does not answer, so that the other calls would not either.
func unreachable(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	st, ok := status.FromError(err)
	return ok && (st.Code() == codes.Unavailable || st.Code() == codes.DeadlineExceeded)
}

// collectTalosNode reads the services first; a node that does not answer them is recorded as one error and its other
// parts are skipped.
func collectTalosNode(ctx context.Context, a *Archive, node string, d talos.Diagnostics) {
	file := func(name string) string { return "talos/" + node + "/" + name }
	call := func() (context.Context, context.CancelFunc) { return context.WithTimeout(ctx, callTimeout) }
	add := func(name string, data []byte, err error) {
		if err == nil {
			err = a.Add(name, data)
		}
		if err != nil {
			a.Error(name, err)
		}
	}
	for i, r := range talosResources {
		cctx, cancel := call()
		data, err := d.ResourcesYAML(cctx, r.namespace, r.typ)
		cancel()
		if i == 0 && err != nil && unreachable(err) {
			a.Error("talos/"+node, fmt.Errorf("the node does not answer: %w", err))
			return
		}
		add(file(r.file), data, err)
	}
	for _, service := range talosServices {
		cctx, cancel := call()
		data, err := d.ServiceLogs(cctx, service, MaxFileBytes+LogContextBytes+1)
		cancel()
		addTalosLog(a, file(service+".log"), data, err)
	}
	cctx, cancel := call()
	data, err := d.KernelLog(cctx, MaxFileBytes+LogContextBytes+1)
	cancel()
	addTalosLog(a, file("dmesg.log"), data, err)
	cctx, cancel = call()
	data, err = d.RedactedConfig(cctx)
	cancel()
	add(file("machineconfig.yaml"), data, err)
	slog.Debug("talos diagnostics collected", "node", node)
}

// addTalosLog adds a log read with a limit of one byte more than a file keeps and its context; a longer one was cut by
// the node. Talos logs have no time window.
func addTalosLog(a *Archive, name string, data []byte, err error) {
	if err != nil {
		a.Error(name, err)
		return
	}
	truncated := len(data) > MaxFileBytes+LogContextBytes
	if err := a.AddLog(name, data, nil, truncated); err != nil {
		a.Error(name, fmt.Errorf("add log: %w", err))
	}
}
