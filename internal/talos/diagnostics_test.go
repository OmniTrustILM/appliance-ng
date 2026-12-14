package talos

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/api/common"
	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	coreconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/generate"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/config/machine"
	"github.com/siderolabs/talos/pkg/machinery/constants"
	"github.com/siderolabs/talos/pkg/machinery/resources/config"
	"github.com/siderolabs/talos/pkg/machinery/resources/network"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// logsRequest is the last LogsRequest the fake machined received.
var logsRequest *machineapi.LogsRequest

func (f *fakeMachine) Logs(req *machineapi.LogsRequest, stream grpc.ServerStreamingServer[common.Data]) error {
	if err := authorize(stream.Context()); err != nil {
		return err
	}
	logsRequest = req
	if f.logErr != nil {
		return f.logErr
	}
	for _, chunk := range f.logChunks {
		if err := stream.Send(&common.Data{Bytes: []byte(chunk)}); err != nil {
			return err
		}
	}
	return nil
}

func (f *fakeMachine) Dmesg(_ *machineapi.DmesgRequest, stream grpc.ServerStreamingServer[common.Data]) error {
	if err := authorize(stream.Context()); err != nil {
		return err
	}
	for _, chunk := range f.logChunks {
		if err := stream.Send(&common.Data{Bytes: []byte(chunk)}); err != nil {
			return err
		}
	}
	return nil
}

func TestServiceLogsKeepNewestBytes(t *testing.T) {
	fake := &fakeMachine{logChunks: []string{"0123456789", "abcdefghij", "KLMNOPQRST"}}
	n := dialFake(t, fake)

	got, err := n.ServiceLogs(context.Background(), "etcd", 12)
	if err != nil {
		t.Fatalf("ServiceLogs: %v", err)
	}
	if string(got) != "ijKLMNOPQRST" {
		t.Errorf("log = %q, want the last 12 bytes", got)
	}
	if logsRequest.GetId() != "etcd" || logsRequest.GetNamespace() != "system" || logsRequest.GetFollow() {
		t.Errorf("request = %v, want the system log of etcd without following", logsRequest)
	}

	if got, err = n.ServiceLogs(context.Background(), "etcd", 1<<20); err != nil || string(got) != "0123456789abcdefghijKLMNOPQRST" {
		t.Errorf("a short log = %q, %v; want it whole", got, err)
	}
}

func TestServiceLogsError(t *testing.T) {
	n := dialFake(t, &fakeMachine{logErr: status.Error(codes.NotFound, "no such service")})
	if _, err := n.ServiceLogs(context.Background(), "etcd", 10); err == nil {
		t.Fatal("ServiceLogs returned no error")
	}
}

func TestKernelLog(t *testing.T) {
	n := dialFake(t, &fakeMachine{logChunks: []string{"[0.1] boot\n", "[0.2] up\n"}})
	got, err := n.KernelLog(context.Background(), 1<<20)
	if err != nil || string(got) != "[0.1] boot\n[0.2] up\n" {
		t.Fatalf("KernelLog = %q, %v", got, err)
	}
}

func TestResourcesYAML(t *testing.T) {
	st := newState(t)
	for _, id := range []string{"eth0/10.0.0.5/24", "lo/127.0.0.1/8"} {
		r := network.NewAddressStatus(network.NamespaceName, id)
		if err := st.Create(context.Background(), r); err != nil {
			t.Fatal(err)
		}
	}
	n := &node{st: st}

	got, err := n.ResourcesYAML(context.Background(), network.NamespaceName, network.AddressStatusType)
	if err != nil {
		t.Fatalf("ResourcesYAML: %v", err)
	}
	if strings.Count(string(got), "metadata:") != 2 || !strings.Contains(string(got), "eth0/10.0.0.5/24") {
		t.Errorf("YAML = %q, want both address statuses", got)
	}

	got, err = n.ResourcesYAML(context.Background(), network.NamespaceName, network.RouteStatusType)
	if err != nil || len(got) != 0 {
		t.Errorf("no resources: %q, %v; want empty and no error", got, err)
	}
	if _, err := (&node{st: failingList{st}}).ResourcesYAML(context.Background(), "ns", "T"); err == nil {
		t.Error("a failing list returned no error")
	}
}

func TestRedactedConfigHidesSecrets(t *testing.T) {
	ctx := context.Background()
	bundle, err := secrets.NewBundle(secrets.NewFixedClock(time.Now()), coreconfig.TalosVersionCurrent)
	if err != nil {
		t.Fatal(err)
	}
	input, err := generate.NewInput("ilm", "https://10.0.1.11:6443", constants.DefaultKubernetesVersion,
		generate.WithSecretsBundle(bundle))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := input.Config(machine.TypeControlPlane)
	if err != nil {
		t.Fatal(err)
	}
	n := &node{st: newState(t)}
	if _, err := n.RedactedConfig(ctx); err == nil {
		t.Error("RedactedConfig without a running configuration returned no error")
	}
	if err := n.st.Create(ctx, config.NewMachineConfig(cfg)); err != nil {
		t.Fatal(err)
	}

	got, err := n.RedactedConfig(ctx)
	if err != nil {
		t.Fatalf("RedactedConfig: %v", err)
	}
	secretValues := map[string]string{
		"machine token":       bundle.TrustdInfo.Token,
		"bootstrap token":     bundle.Secrets.BootstrapToken,
		"secretbox key":       bundle.Secrets.SecretboxEncryptionSecret,
		"OS CA key":           string(bundle.Certs.OS.Key),
		"etcd CA key":         string(bundle.Certs.Etcd.Key),
		"Kubernetes CA key":   string(bundle.Certs.K8s.Key),
		"service account key": string(bundle.Certs.K8sServiceAccount.Key),
		"aggregator CA key":   string(bundle.Certs.K8sAggregator.Key),
		"cluster secret":      bundle.Cluster.Secret,
	}
	for name, v := range secretValues {
		if v == "" {
			t.Fatalf("test bundle has no %s", name)
		}
		// Talos writes some keys base64-encoded and some as YAML block literals, which indent every PEM line; so
		// each line of a PEM key is checked as well.
		forms := []string{v, base64.StdEncoding.EncodeToString([]byte(v))}
		for _, line := range strings.Split(v, "\n") {
			if line = strings.TrimSpace(line); len(line) > 20 && !strings.HasPrefix(line, "-----") {
				forms = append(forms, line)
			}
		}
		for _, form := range forms {
			if strings.Contains(string(got), form) {
				t.Errorf("the redacted configuration holds the %s", name)
				break
			}
		}
	}
	if !strings.Contains(string(got), "ilm") {
		t.Errorf("the redacted configuration lost its content: %q", got)
	}
}

func TestClusterDiagnosticsReachesTheNode(t *testing.T) {
	c := newTestCluster(t, &fakeMachine{logChunks: []string{"boot\n"}})

	got, err := c.Diagnostics("ilm2").KernelLog(context.Background(), 100)
	if err != nil || string(got) != "boot\n" {
		t.Errorf("KernelLog of ilm2 = %q, %v", got, err)
	}
	if _, err := c.Diagnostics("missing").KernelLog(context.Background(), 100); err == nil {
		t.Error("KernelLog of an unknown node returned no error")
	}
}

func TestRedactedConfigHidesExtensionServiceConfigs(t *testing.T) {
	ctx := context.Background()
	n := &node{st: configState(t)}
	got, err := n.RedactedConfig(ctx)
	if err != nil {
		t.Fatalf("RedactedConfig: %v", err)
	}
	for _, secret := range []string{"content: code", "content: keep", "content: other", "MODE=setup"} {
		if strings.Contains(string(got), secret) {
			t.Errorf("the redacted configuration holds %q of an extension service configuration:\n%s", secret, got)
		}
	}
	for _, kept := range []string{"name: firstboot", "mountPath: /etc/firstboot/setup", "MODE=REDACTED"} {
		if !strings.Contains(string(got), kept) {
			t.Errorf("the redacted configuration lost %q:\n%s", kept, got)
		}
	}
}
