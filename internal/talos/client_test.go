package talos

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"maps"
	"math/big"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/cosi-project/runtime/pkg/state/impl/namespaced"
	"github.com/siderolabs/talos/pkg/machinery/api/common"
	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	clientconfig "github.com/siderolabs/talos/pkg/machinery/client/config"
	"github.com/siderolabs/talos/pkg/machinery/config/container"
	"github.com/siderolabs/talos/pkg/machinery/config/types/v1alpha1"
	"github.com/siderolabs/talos/pkg/machinery/meta"
	"github.com/siderolabs/talos/pkg/machinery/resources/block"
	"github.com/siderolabs/talos/pkg/machinery/resources/config"
	"github.com/siderolabs/talos/pkg/machinery/resources/etcd"
	"github.com/siderolabs/talos/pkg/machinery/resources/k8s"
	"github.com/siderolabs/talos/pkg/machinery/resources/network"
	"github.com/siderolabs/talos/pkg/machinery/resources/runtime"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

const kubeconfigBody = "apiVersion: v1\nkind: Config\n"

type fakeMachine struct {
	machineapi.UnimplementedMachineServiceServer

	applied      []byte
	applyMode    machineapi.ApplyConfigurationRequest_Mode
	bootstrapErr error
	members      *machineapi.EtcdMemberListResponse
	membersErr   error
	membersHang  bool // EtcdMemberList never answers, as when etcd has no leader
	kubeHang     bool // Kubeconfig never answers
	services     []*machineapi.ServiceInfo
	resets       []*machineapi.ResetRequest
	resetErr     error
	deadline     time.Time // deadline of the last Bootstrap call
	meta         map[uint32]string
	metaErr      error
	applyErr     error
	applyCalls   int
	version      string
	reboots      int
	rebootMode   machineapi.RebootRequest_Mode
	upgrade      *machineapi.UpgradeRequest
	// images and lifecycle, when set, serve the ImageService and the LifecycleService.
	images       *fakeImages
	lifecycle    *fakeLifecycle
	rollbacks    int
	upgradeErr   error
	shutdowns    int
	clientReq    *machineapi.GenerateClientConfigurationRequest
	clientConfig []byte
	// rebootTargets and resetTargets are the nodes each reboot and reset was addressed to.
	rebootTargets []string
	resetTargets  []string
	// etcdStatus answers EtcdStatus by the node the call is addressed to.
	etcdStatus map[string]*machineapi.EtcdMemberStatus
	removed    []uint64
	removeErr  error
	// memTotal is the memory the node reports, in KiB.
	memTotal uint64
	memErr   error
	// mounts are the file systems the node reports.
	mounts []*machineapi.MountStat
	// logChunks are the chunks Logs and Dmesg send; logErr fails Logs.
	logChunks []string
	logErr    error
}

// authorize admits a caller with a verified client certificate, as apid does, or with the admin role metadata that
// apid adds before it forwards a call to machined.
func authorize(ctx context.Context) error {
	if p, ok := peer.FromContext(ctx); ok {
		if info, ok := p.AuthInfo.(credentials.TLSInfo); ok && len(info.State.VerifiedChains) > 0 {
			return nil
		}
	}
	md, _ := metadata.FromIncomingContext(ctx)
	if v := md.Get("talos-role"); len(v) != 1 || v[0] != "os:admin" {
		return status.Error(codes.PermissionDenied, "not authorized")
	}
	return nil
}

func (f *fakeMachine) ApplyConfiguration(ctx context.Context, req *machineapi.ApplyConfigurationRequest) (*machineapi.ApplyConfigurationResponse, error) {
	if err := authorize(ctx); err != nil {
		return nil, err
	}
	f.applyCalls++
	f.applied, f.applyMode = req.GetData(), req.GetMode()
	return &machineapi.ApplyConfigurationResponse{}, f.applyErr
}

func (f *fakeMachine) Version(ctx context.Context, _ *emptypb.Empty) (*machineapi.VersionResponse, error) {
	if err := authorize(ctx); err != nil {
		return nil, err
	}
	return &machineapi.VersionResponse{Messages: []*machineapi.Version{{Version: &machineapi.VersionInfo{Tag: f.version}}}}, nil
}

func (f *fakeMachine) Reboot(ctx context.Context, req *machineapi.RebootRequest) (*machineapi.RebootResponse, error) {
	if err := authorize(ctx); err != nil {
		return nil, err
	}
	f.reboots++
	f.rebootMode = req.GetMode()
	f.rebootTargets = append(f.rebootTargets, target(ctx))
	return &machineapi.RebootResponse{}, nil
}

func (f *fakeMachine) Upgrade(ctx context.Context, req *machineapi.UpgradeRequest) (*machineapi.UpgradeResponse, error) {
	if err := authorize(ctx); err != nil {
		return nil, err
	}
	f.upgrade = req
	return &machineapi.UpgradeResponse{}, f.upgradeErr
}

func (f *fakeMachine) Rollback(ctx context.Context, _ *machineapi.RollbackRequest) (*machineapi.RollbackResponse, error) {
	if err := authorize(ctx); err != nil {
		return nil, err
	}
	f.rollbacks++
	return &machineapi.RollbackResponse{}, f.upgradeErr
}

func (f *fakeMachine) Shutdown(ctx context.Context, _ *machineapi.ShutdownRequest) (*machineapi.ShutdownResponse, error) {
	if err := authorize(ctx); err != nil {
		return nil, err
	}
	f.shutdowns++
	return &machineapi.ShutdownResponse{}, nil
}

func (f *fakeMachine) GenerateClientConfiguration(ctx context.Context, req *machineapi.GenerateClientConfigurationRequest) (*machineapi.GenerateClientConfigurationResponse, error) {
	if err := authorize(ctx); err != nil {
		return nil, err
	}
	f.clientReq = req
	return &machineapi.GenerateClientConfigurationResponse{Messages: []*machineapi.GenerateClientConfiguration{{Talosconfig: f.clientConfig}}}, nil
}

func (f *fakeMachine) Bootstrap(ctx context.Context, _ *machineapi.BootstrapRequest) (*machineapi.BootstrapResponse, error) {
	if err := authorize(ctx); err != nil {
		return nil, err
	}
	f.deadline, _ = ctx.Deadline()
	return &machineapi.BootstrapResponse{}, f.bootstrapErr
}

func (f *fakeMachine) EtcdMemberList(ctx context.Context, _ *machineapi.EtcdMemberListRequest) (*machineapi.EtcdMemberListResponse, error) {
	if err := authorize(ctx); err != nil {
		return nil, err
	}
	if f.membersHang {
		<-ctx.Done()
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	return f.members, f.membersErr
}

func (f *fakeMachine) Kubeconfig(_ *emptypb.Empty, stream grpc.ServerStreamingServer[common.Data]) error {
	if err := authorize(stream.Context()); err != nil {
		return err
	}
	if f.kubeHang {
		<-stream.Context().Done()
		return stream.Context().Err()
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(&tar.Header{Name: "kubeconfig", Mode: 0o600, Size: int64(len(kubeconfigBody))})
	_, _ = tw.Write([]byte(kubeconfigBody))
	_ = tw.Close()
	_ = gz.Close()
	return stream.Send(&common.Data{Bytes: buf.Bytes()})
}

func (f *fakeMachine) ServiceList(ctx context.Context, _ *emptypb.Empty) (*machineapi.ServiceListResponse, error) {
	if err := authorize(ctx); err != nil {
		return nil, err
	}
	return &machineapi.ServiceListResponse{Messages: []*machineapi.ServiceList{{Services: f.services}}}, nil
}

func (f *fakeMachine) MetaWrite(ctx context.Context, req *machineapi.MetaWriteRequest) (*machineapi.MetaWriteResponse, error) {
	if err := authorize(ctx); err != nil {
		return nil, err
	}
	if f.metaErr != nil {
		return nil, f.metaErr
	}
	if f.meta == nil {
		f.meta = map[uint32]string{}
	}
	f.meta[req.GetKey()] = string(req.GetValue())
	return &machineapi.MetaWriteResponse{}, nil
}

func (f *fakeMachine) MetaDelete(ctx context.Context, req *machineapi.MetaDeleteRequest) (*machineapi.MetaDeleteResponse, error) {
	if err := authorize(ctx); err != nil {
		return nil, err
	}
	if f.metaErr != nil {
		return nil, f.metaErr
	}
	if _, ok := f.meta[req.GetKey()]; !ok {
		return nil, status.Error(codes.NotFound, "meta key not found")
	}
	delete(f.meta, req.GetKey())
	return &machineapi.MetaDeleteResponse{}, nil
}

func (f *fakeMachine) Reset(ctx context.Context, req *machineapi.ResetRequest) (*machineapi.ResetResponse, error) {
	if err := authorize(ctx); err != nil {
		return nil, err
	}
	f.resets = append(f.resets, req)
	f.resetTargets = append(f.resetTargets, target(ctx))
	return &machineapi.ResetResponse{}, f.resetErr
}

// dialFake starts the fake service on a Unix socket and returns a Node connected to it.
func dialFake(t *testing.T, fake *fakeMachine) *node {
	t.Helper()
	// Unix socket paths are limited to about 100 bytes, which t.TempDir() exceeds on macOS for subtests.
	dir, err := os.MkdirTemp("", "ts")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "m.sock")
	lis, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	machineapi.RegisterMachineServiceServer(srv, fake)
	if fake.images != nil {
		machineapi.RegisterImageServiceServer(srv, fake.images)
	}
	if fake.lifecycle != nil {
		machineapi.RegisterLifecycleServiceServer(srv, fake.lifecycle)
	}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	n, err := Dial(ctx, sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = n.(*node).Close() })
	return n.(*node)
}

func TestDialSendsRoleMetadata(t *testing.T) {
	fake := &fakeMachine{}
	n := dialFake(t, fake)
	ctx := context.Background()

	if err := n.ApplyConfig(ctx, []byte("cfg")); err != nil {
		t.Fatalf("ApplyConfig: %v", err)
	}
	if string(fake.applied) != "cfg" || fake.applyMode != machineapi.ApplyConfigurationRequest_AUTO {
		t.Fatalf("applied %q in mode %v", fake.applied, fake.applyMode)
	}
	if err := n.Bootstrap(ctx); err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}
	kc, err := n.Kubeconfig(ctx)
	if err != nil {
		t.Fatalf("Kubeconfig (stream): %v", err)
	}
	if string(kc) != kubeconfigBody {
		t.Fatalf("kubeconfig = %q", kc)
	}
}

func TestBootstrapAlreadyDoneReportsAlreadyBootstrapped(t *testing.T) {
	for name, code := range map[string]codes.Code{"AlreadyExists": codes.AlreadyExists, "Unknown": codes.Unknown} {
		t.Run(name, func(t *testing.T) {
			fake := &fakeMachine{bootstrapErr: status.Error(code, "etcd is already bootstrapped")}
			if err := dialFake(t, fake).Bootstrap(context.Background()); !errors.Is(err, ErrAlreadyBootstrapped) {
				t.Fatalf("Bootstrap: %v, want ErrAlreadyBootstrapped", err)
			}
		})
	}
}

func TestBootstrapOtherErrorIsReturned(t *testing.T) {
	fake := &fakeMachine{bootstrapErr: status.Error(codes.Internal, "boom")}
	if err := dialFake(t, fake).Bootstrap(context.Background()); err == nil {
		t.Fatal("expected error")
	}
}

func TestIsBootstrapped(t *testing.T) {
	tests := map[string]struct {
		members *machineapi.EtcdMemberListResponse
		err     error
		want    bool
		wantErr bool
	}{
		"member present": {
			members: &machineapi.EtcdMemberListResponse{Messages: []*machineapi.EtcdMembers{{Members: []*machineapi.EtcdMember{{Id: 1}}}}},
			want:    true,
		},
		"no members":       {members: &machineapi.EtcdMemberListResponse{Messages: []*machineapi.EtcdMembers{{}}}},
		"etcd not running": {err: status.Error(codes.Unknown, "etcd service is not running")},
		"not found":        {err: status.Error(codes.NotFound, "no such file")},
		"unexpected":       {err: status.Error(codes.Internal, "boom"), wantErr: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			n := dialFake(t, &fakeMachine{members: tc.members, membersErr: tc.err})
			got, err := n.IsBootstrapped(context.Background())
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Fatalf("got %v, %v; want %v, error=%v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func newState(t *testing.T) state.State {
	t.Helper()
	return state.WrapCore(namespaced.NewState(func(resource.Namespace) state.CoreState { return inmem.NewState() }))
}

func TestStage(t *testing.T) {
	tests := map[runtime.MachineStage]Stage{
		runtime.MachineStageMaintenance: StageMaintenance,
		runtime.MachineStageBooting:     StageBooting,
		runtime.MachineStageRunning:     StageRunning,
		runtime.MachineStageInstalling:  StageInstalling,
		runtime.MachineStageRebooting:   StageOther,
		runtime.MachineStageUpgrading:   StageOther,
		runtime.MachineStageResetting:   StageOther,
		runtime.MachineStageUnknown:     StageOther,
	}
	for in, want := range tests {
		t.Run(in.String(), func(t *testing.T) {
			st := newState(t)
			ms := runtime.NewMachineStatus()
			ms.TypedSpec().Stage = in
			if err := st.Create(context.Background(), ms); err != nil {
				t.Fatal(err)
			}
			got, err := (&node{st: st}).Stage(context.Background())
			if err != nil || got != want {
				t.Fatalf("got %q, %v; want %q", got, err, want)
			}
		})
	}
}

func TestStageMissingResource(t *testing.T) {
	if _, err := (&node{st: newState(t)}).Stage(context.Background()); err == nil {
		t.Fatal("expected error")
	}
}

func TestAddresses(t *testing.T) {
	st := newState(t)
	na := network.NewNodeAddress(network.NamespaceName, network.NodeAddressCurrentID)
	want := []netip.Prefix{netip.MustParsePrefix("10.0.0.5/24"), netip.MustParsePrefix("fd00::5/64")}
	na.TypedSpec().Addresses = want
	other := network.NewNodeAddress(network.NamespaceName, network.NodeAddressDefaultID)
	other.TypedSpec().Addresses = []netip.Prefix{netip.MustParsePrefix("192.0.2.1/32")}
	for _, r := range []resource.Resource{na, other} {
		if err := st.Create(context.Background(), r); err != nil {
			t.Fatal(err)
		}
	}
	got, err := (&node{st: st}).Addresses(context.Background())
	if err != nil || len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestAddressesMissingResource(t *testing.T) {
	if _, err := (&node{st: newState(t)}).Addresses(context.Background()); err == nil {
		t.Fatal("expected error")
	}
}

func TestConfigured(t *testing.T) {
	st := newState(t)
	n := &node{st: st}
	if got, err := n.Configured(context.Background()); err != nil || got {
		t.Fatalf("without a configuration: got %v, %v; want false, nil", got, err)
	}
	if err := st.Create(context.Background(), config.NewMachineConfig(container.NewV1Alpha1(&v1alpha1.Config{ConfigVersion: "v1alpha1"}))); err != nil {
		t.Fatal(err)
	}
	if got, err := n.Configured(context.Background()); err != nil || !got {
		t.Fatalf("with a configuration: got %v, %v; want true, nil", got, err)
	}
}

func TestConfiguredError(t *testing.T) {
	if _, err := (&node{st: failingState{newState(t)}}).Configured(context.Background()); err == nil {
		t.Fatal("expected error")
	}
}

// failingState fails every Get with an error other than NotFound.
type failingState struct{ state.State }

func (failingState) Get(context.Context, resource.Pointer, ...state.GetOption) (resource.Resource, error) {
	return nil, status.Error(codes.Unavailable, "machined unavailable")
}

const (
	etcdImage         = "registry.k8s.io/etcd:v3.7.3"
	kubeletImage      = "ghcr.io/siderolabs/kubelet:v1.37.1"
	execFormatFailure = `Error running Containerd(etcd), going to restart forever: task "etcd" failed: exit code 255 (last log "exec /usr/local/bin/etcd: exec format error")`
	ioFailure         = `Error running Containerd(kubelet), going to restart forever: task "kubelet" failed: exit code 255 (last log "exec /usr/local/bin/kubelet: input/output error")`
	appFailure        = `Error running Containerd(kubelet), going to restart forever: task "kubelet" failed: exit code 1 (last log "E1112 failed to run Kubelet: exec plugin: exit status 1")`
)

func service(id string, msgs ...string) *machineapi.ServiceInfo {
	events := make([]*machineapi.ServiceEvent, 0, len(msgs))
	for _, m := range msgs {
		events = append(events, &machineapi.ServiceEvent{Msg: m, State: "Waiting"})
	}
	return &machineapi.ServiceInfo{Id: id, State: "Waiting", Events: &machineapi.ServiceEvents{Events: events}}
}

// specState holds the etcd and kubelet specs that name the images the services run from.
func specState(t *testing.T) state.State {
	t.Helper()
	st := newState(t)
	es := etcd.NewSpec(etcd.NamespaceName, etcd.SpecID)
	es.TypedSpec().Image = etcdImage
	ks := k8s.NewKubeletSpec(k8s.NamespaceName, k8s.KubeletID)
	ks.TypedSpec().Image = kubeletImage
	for _, r := range []resource.Resource{es, ks} {
		if err := st.Create(context.Background(), r); err != nil {
			t.Fatal(err)
		}
	}
	return st
}

func TestBrokenSystemImages(t *testing.T) {
	fake := &fakeMachine{services: []*machineapi.ServiceInfo{
		service("apid", execFormatFailure),
		service("etcd", "Starting", "Started task etcd", execFormatFailure),
		service("kubelet", ioFailure, "Started task kubelet", "Health check successful"),
	}}
	n := dialFake(t, fake)
	n.st = specState(t)

	got, err := n.BrokenSystemImages(context.Background())
	if err != nil || !slices.Equal(got, []string{etcdImage}) {
		t.Fatalf("got %v, %v; want [%s]", got, err, etcdImage)
	}

	fake.services = append(fake.services, service("kubelet", appFailure))
	if got, err = n.BrokenSystemImages(context.Background()); err != nil || !slices.Equal(got, []string{etcdImage}) {
		t.Fatalf("got %v, %v; a failure of the program itself is not a broken image", got, err)
	}

	fake.services = append(fake.services, service("kubelet", ioFailure))
	got, err = n.BrokenSystemImages(context.Background())
	if err != nil || !slices.Equal(got, []string{etcdImage, kubeletImage}) {
		t.Fatalf("got %v, %v; want both images", got, err)
	}
}

func TestBrokenSystemImagesHealthy(t *testing.T) {
	n := dialFake(t, &fakeMachine{services: []*machineapi.ServiceInfo{service("etcd", execFormatFailure, "Started task etcd")}})
	n.st = newState(t)
	if got, err := n.BrokenSystemImages(context.Background()); err != nil || len(got) != 0 {
		t.Fatalf("got %v, %v; want none", got, err)
	}
}

func TestBrokenSystemImagesWithoutSpec(t *testing.T) {
	n := dialFake(t, &fakeMachine{services: []*machineapi.ServiceInfo{service("kubelet", execFormatFailure)}})
	n.st = newState(t)
	if _, err := n.BrokenSystemImages(context.Background()); err == nil {
		t.Fatal("expected error")
	}
}

func TestResetRecorded(t *testing.T) {
	n := dialFake(t, &fakeMachine{})
	n.st = newState(t)
	if got, err := n.ResetRecorded(context.Background()); err != nil || got {
		t.Fatalf("got %v, %v; want no record", got, err)
	}

	mk := runtime.NewMetaKey(runtime.NamespaceName, runtime.MetaKeyTagToID(meta.UserReserved1))
	mk.TypedSpec().Value = "reset"
	if err := n.st.Create(context.Background(), mk); err != nil {
		t.Fatal(err)
	}
	if got, err := n.ResetRecorded(context.Background()); err != nil || !got {
		t.Fatalf("got %v, %v; want the record", got, err)
	}
}

func TestResetRecordedError(t *testing.T) {
	n := dialFake(t, &fakeMachine{})
	n.st = failingState{newState(t)}
	if _, err := n.ResetRecorded(context.Background()); err == nil {
		t.Fatal("expected error")
	}
}

func TestRecordReset(t *testing.T) {
	fake := &fakeMachine{}
	if err := dialFake(t, fake).RecordReset(context.Background()); err != nil {
		t.Fatalf("RecordReset: %v", err)
	}
	if _, ok := fake.meta[uint32(meta.UserReserved1)]; !ok || len(fake.meta) != 1 {
		t.Fatalf("META %v, want the record under UserReserved1", fake.meta)
	}

	fake.metaErr = status.Error(codes.ResourceExhausted, "meta write failed")
	if err := dialFake(t, fake).RecordReset(context.Background()); err == nil {
		t.Fatal("expected error")
	}
}

func TestClearResetRecord(t *testing.T) {
	fake := &fakeMachine{meta: map[uint32]string{uint32(meta.UserReserved1): "reset"}}
	n := dialFake(t, fake)
	if err := n.ClearResetRecord(context.Background()); err != nil || len(fake.meta) != 0 {
		t.Fatalf("META %v, %v; want the key deleted", fake.meta, err)
	}
	if err := n.ClearResetRecord(context.Background()); err != nil {
		t.Fatalf("clearing a missing key: %v", err)
	}
	fake.metaErr = status.Error(codes.Unavailable, "machined unavailable")
	if err := n.ClearResetRecord(context.Background()); err == nil {
		t.Fatal("expected error")
	}
}

func TestWasReady(t *testing.T) {
	n := dialFake(t, &fakeMachine{})
	n.st = newState(t)
	if got, err := n.WasReady(context.Background()); err != nil || got {
		t.Fatalf("got %v, %v; want no marker", got, err)
	}

	mk := runtime.NewMetaKey(runtime.NamespaceName, runtime.MetaKeyTagToID(meta.UserReserved2))
	mk.TypedSpec().Value = "ready"
	if err := n.st.Create(context.Background(), mk); err != nil {
		t.Fatal(err)
	}
	if got, err := n.WasReady(context.Background()); err != nil || !got {
		t.Fatalf("got %v, %v; want the marker", got, err)
	}
}

func TestWasReadyError(t *testing.T) {
	n := dialFake(t, &fakeMachine{})
	n.st = failingState{newState(t)}
	if _, err := n.WasReady(context.Background()); err == nil {
		t.Fatal("expected error")
	}
}

func TestMarkReady(t *testing.T) {
	fake := &fakeMachine{}
	if err := dialFake(t, fake).MarkReady(context.Background()); err != nil {
		t.Fatalf("MarkReady: %v", err)
	}
	if _, ok := fake.meta[uint32(meta.UserReserved2)]; !ok || len(fake.meta) != 1 {
		t.Fatalf("META %v, want the marker under UserReserved2", fake.meta)
	}

	fake.metaErr = status.Error(codes.ResourceExhausted, "meta write failed")
	if err := dialFake(t, fake).MarkReady(context.Background()); err == nil {
		t.Fatal("expected error")
	}
}

func TestResetEphemeral(t *testing.T) {
	fake := &fakeMachine{}
	if err := dialFake(t, fake).ResetEphemeral(context.Background()); err != nil {
		t.Fatalf("ResetEphemeral: %v", err)
	}
	if len(fake.resets) != 1 {
		t.Fatalf("%d reset calls, want one", len(fake.resets))
	}
	req := fake.resets[0]
	if req.GetGraceful() || !req.GetReboot() || req.GetMode() != machineapi.ResetRequest_SYSTEM_DISK || len(req.GetUserDisksToWipe()) != 0 {
		t.Fatalf("request %v, want a forced reset of the system disk followed by a reboot", req)
	}
	parts := req.GetSystemPartitionsToWipe()
	if len(parts) != 1 || parts[0].GetLabel() != "EPHEMERAL" || !parts[0].GetWipe() {
		t.Fatalf("partitions %v, want EPHEMERAL only", parts)
	}
}

func TestResetEphemeralError(t *testing.T) {
	fake := &fakeMachine{resetErr: status.Error(codes.Internal, "boom")}
	if err := dialFake(t, fake).ResetEphemeral(context.Background()); err == nil {
		t.Fatal("expected error")
	}
}

// shortCallTimeout makes every call to the node give up after a short time for the duration of the test.
func shortCallTimeout(t *testing.T) {
	t.Helper()
	old := callTimeout
	callTimeout = 100 * time.Millisecond
	t.Cleanup(func() { callTimeout = old })
}

func TestCallsGiveUpWhenTheNodeDoesNotAnswer(t *testing.T) {
	shortCallTimeout(t)
	fake := &fakeMachine{membersHang: true}
	n := dialFake(t, fake)

	done := make(chan error, 1)
	go func() {
		_, err := n.IsBootstrapped(context.Background())
		done <- err
	}()
	select {
	case err := <-done:
		if status.Code(errors.Unwrap(err)) != codes.DeadlineExceeded {
			t.Fatalf("IsBootstrapped: %v, want a deadline error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("IsBootstrapped did not give up")
	}
	if err := n.Bootstrap(context.Background()); err != nil {
		t.Fatalf("Bootstrap after the failed check: %v", err)
	}
}

func TestCallsKeepALongerCallerDeadline(t *testing.T) {
	fake := &fakeMachine{}
	n := dialFake(t, fake)

	want := time.Now().Add(callTimeout + time.Minute)
	ctx, cancel := context.WithDeadline(context.Background(), want)
	defer cancel()
	if err := n.Bootstrap(ctx); err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}
	if got := fake.deadline; got.Before(want.Add(-time.Second)) {
		t.Fatalf("call deadline %v, want the caller's %v", got, want)
	}
}

func TestStreamsGiveUpWhenTheNodeDoesNotAnswer(t *testing.T) {
	shortCallTimeout(t)
	n := dialFake(t, &fakeMachine{kubeHang: true})

	done := make(chan error, 1)
	go func() {
		_, err := n.Kubeconfig(context.Background())
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Kubeconfig did not give up")
	}
}
func TestVersions(t *testing.T) {
	talosVersion, k8sVersion, err := dialConfigured(t, &fakeMachine{version: "v1.14.5"}).Versions(context.Background())
	if err != nil || talosVersion != "v1.14.5" || k8sVersion != "v1.37.1" {
		t.Fatalf("got %q, %q, %v; want v1.14.5, v1.37.1", talosVersion, k8sVersion, err)
	}
}

func TestVersionsWithoutTalosVersion(t *testing.T) {
	if _, _, err := dialConfigured(t, &fakeMachine{}).Versions(context.Background()); err == nil {
		t.Fatal("expected error")
	}
}

func TestVersionsWithoutRunningConfiguration(t *testing.T) {
	n := dialFake(t, &fakeMachine{version: "v1.14.5"})
	n.st = newState(t)
	if _, _, err := n.Versions(context.Background()); err == nil {
		t.Fatal("expected error")
	}
}

func TestImageTag(t *testing.T) {
	for ref, want := range map[string]string{
		"ghcr.io/siderolabs/kubelet:v1.37.1":                 "v1.37.1",
		"ghcr.io/siderolabs/kubelet:v1.37.1@sha256:0123abcd": "v1.37.1",
		"registry.local:5000/kubelet:v1.37.1":                "v1.37.1",
		"registry.local:5000/kubelet":                        "",
		"ghcr.io/siderolabs/kubelet@sha256:0123abcd":         "",
	} {
		if got := imageTag(ref); got != want {
			t.Errorf("imageTag(%q) = %q, want %q", ref, got, want)
		}
	}
}

func TestRebootAndShutdown(t *testing.T) {
	fake := &fakeMachine{}
	n := dialFake(t, fake)
	if err := n.Reboot(context.Background()); err != nil || fake.reboots != 1 {
		t.Fatalf("Reboot: %v, %d calls", err, fake.reboots)
	}
	if err := n.Shutdown(context.Background()); err != nil || fake.shutdowns != 1 {
		t.Fatalf("Shutdown: %v, %d calls", err, fake.shutdowns)
	}
}

func TestRebootAndShutdownErrors(t *testing.T) {
	n := dialFake(t, &fakeMachine{})
	_ = n.Close()
	if err := n.Reboot(context.Background()); err == nil {
		t.Error("Reboot: expected error")
	}
	if err := n.Shutdown(context.Background()); err == nil {
		t.Error("Shutdown: expected error")
	}
}

// pki is a CA with a certificate and key it issued, PEM encoded.
type pki struct {
	ca, crt, key []byte
}

// newPKI issues a certificate for 127.0.0.1 that serves both as a server and as a client certificate.
func newPKI(t *testing.T) pki {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCrt, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "os:admin"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCrt, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pki{
		ca:  pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		crt: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		key: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}),
	}
}

// serveTLS starts the fake service on 127.0.0.1 behind TLS that requires a client certificate issued by the CA
// of server, and returns its endpoint.
func serveTLS(t *testing.T, fake *fakeMachine, server pki) string {
	t.Helper()
	crt, err := tls.X509KeyPair(server.crt, server.key)
	if err != nil {
		t.Fatal(err)
	}
	clients := x509.NewCertPool()
	clients.AppendCertsFromPEM(server.ca)
	creds := credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{crt},
		ClientCAs:    clients,
		ClientAuth:   tls.RequireAndVerifyClientCert,
		MinVersion:   tls.VersionTLS13,
	})
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(grpc.Creds(creds))
	machineapi.RegisterMachineServiceServer(srv, fake)
	if fake.images != nil {
		machineapi.RegisterImageServiceServer(srv, fake.images)
	}
	if fake.lifecycle != nil {
		machineapi.RegisterLifecycleServiceServer(srv, fake.lifecycle)
	}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return lis.Addr().String()
}

// talosconfig returns a talosconfig that trusts ca and authenticates with the certificate and key of client.
func talosconfig(t *testing.T, ca []byte, client *pki) []byte {
	t.Helper()
	tc := &clientconfig.Context{Endpoints: []string{"talos.invalid"}, CA: base64.StdEncoding.EncodeToString(ca)}
	if client != nil {
		tc.Crt = base64.StdEncoding.EncodeToString(client.crt)
		tc.Key = base64.StdEncoding.EncodeToString(client.key)
	}
	out, err := (&clientconfig.Config{Context: "manager", Contexts: map[string]*clientconfig.Context{"manager": tc}}).Bytes()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestDialAPIRequiresClientCert(t *testing.T) {
	server := newPKI(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	t.Run("trusted client certificate", func(t *testing.T) {
		fake := &fakeMachine{}
		n, err := DialAPI(ctx, serveTLS(t, fake, server), talosconfig(t, server.ca, &server))
		if err != nil {
			t.Fatalf("DialAPI: %v", err)
		}
		t.Cleanup(func() { _ = n.(*node).Close() })
		if err := n.Reboot(ctx); err != nil || fake.reboots != 1 {
			t.Fatalf("Reboot over mutual TLS: %v, %d calls", err, fake.reboots)
		}
	})

	t.Run("untrusted client certificate", func(t *testing.T) {
		fake := &fakeMachine{}
		stranger := newPKI(t)
		n, err := DialAPI(ctx, serveTLS(t, fake, server), talosconfig(t, server.ca, &stranger))
		if err != nil {
			t.Fatalf("DialAPI: %v", err)
		}
		t.Cleanup(func() { _ = n.(*node).Close() })
		if err := n.Reboot(ctx); err == nil || fake.reboots != 0 {
			t.Fatalf("Reboot with an untrusted certificate: %v, %d calls", err, fake.reboots)
		}
	})

	t.Run("no client certificate", func(t *testing.T) {
		if _, err := DialAPI(ctx, serveTLS(t, &fakeMachine{}, server), talosconfig(t, server.ca, nil)); err == nil {
			t.Fatal("DialAPI accepted a talosconfig without a client certificate")
		}
	})

	t.Run("invalid talosconfig", func(t *testing.T) {
		for name, cfg := range map[string][]byte{
			"not yaml":   []byte("context: ["),
			"no context": []byte("context: manager\n"),
		} {
			if _, err := DialAPI(ctx, "127.0.0.1:50000", cfg); err == nil {
				t.Errorf("%s: expected error", name)
			}
		}
	})

	t.Run("error does not quote the talosconfig", func(t *testing.T) {
		_, err := DialAPI(ctx, "127.0.0.1:50000", []byte("contexts:\n  manager: KEY-MARKER\n"))
		if err == nil || strings.Contains(err.Error(), "KEY-MARKER") {
			t.Errorf("error %v, want one that does not quote the talosconfig", err)
		}
	})
}

func disks(t *testing.T, st state.State, volumes ...[2]string) {
	t.Helper()
	add := func(r resource.Resource) {
		if err := st.Create(context.Background(), r); err != nil {
			t.Fatal(err)
		}
	}

	sys := block.NewSystemDisk(block.NamespaceName, block.SystemDiskID)
	sys.TypedSpec().DiskID = "vda"
	add(sys)

	for _, d := range []struct {
		id, serial, wwid string
		size             uint64
	}{{"vda", "", "", 50e9}, {"vdb", "ilm-data", "", 20e9}, {"vdc", "", "naa.1", 30e9}, {"vdd", "", "", 40e9}, {"sdb", "usbserial", "", 60e9}} {
		r := block.NewDisk(block.NamespaceName, d.id)
		r.TypedSpec().DevPath, r.TypedSpec().Size = "/dev/"+d.id, d.size
		r.TypedSpec().Serial, r.TypedSpec().WWID = d.serial, d.wwid
		if d.id == "sdb" {
			r.TypedSpec().Transport = "usb"
		}
		add(r)
	}

	ro := block.NewDisk(block.NamespaceName, "loop0")
	ro.TypedSpec().DevPath, ro.TypedSpec().Size, ro.TypedSpec().Readonly = "/dev/loop0", 100e9, true
	add(ro)

	cd := block.NewDisk(block.NamespaceName, "sr0")
	cd.TypedSpec().DevPath, cd.TypedSpec().Size, cd.TypedSpec().CDROM = "/dev/sr0", 100e9, true
	add(cd)

	for _, v := range volumes { // {id, filesystem name}; the parent is the disk of a partition
		r := block.NewDiscoveredVolume(block.NamespaceName, v[0])
		r.TypedSpec().Name = v[1]
		if len(v[0]) > 3 {
			r.TypedSpec().Parent = v[0][:3]
		}
		add(r)
	}
}

func TestDisks(t *testing.T) {
	st := newState(t)
	disks(t, st,
		[2]string{"vda", "gpt"}, [2]string{"vda1", "vfat"},
		[2]string{"vdb", ""},
		[2]string{"vdc", ""}, [2]string{"vdc1", "xfs"},
		[2]string{"sdb", ""},
	)

	got, err := (&node{st: st}).Disks(context.Background(), installSelector)
	if err != nil {
		t.Fatal(err)
	}

	want := []Disk{
		{DevPath: "/dev/sdb", ID: "usbserial", SizeBytes: 60e9, Empty: true, Probed: true, USB: true},
		{DevPath: "/dev/vda", SizeBytes: 50e9, System: true, Probed: true},
		{DevPath: "/dev/vdb", ID: "ilm-data", SizeBytes: 20e9, Empty: true, Probed: true},
		{DevPath: "/dev/vdc", ID: "naa.1", SizeBytes: 30e9, Probed: true},
		{DevPath: "/dev/vdd", SizeBytes: 40e9},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

func TestDisksWithoutSystemDisk(t *testing.T) {
	if _, err := (&node{st: newState(t)}).Disks(context.Background(), installSelector); err != nil {
		t.Fatal(err)
	}
}

// installSelector is an install disk selector for the tests: any disk of at least 45 GB.
const installSelector = `disk.size >= 45u * GB`

// addDisk adds a probed, empty disk to st.
func addDisk(t *testing.T, st state.State, id, serial, wwid string, size uint64) {
	t.Helper()
	r := block.NewDisk(block.NamespaceName, id)
	r.TypedSpec().DevPath, r.TypedSpec().Size = "/dev/"+id, size
	r.TypedSpec().Serial, r.TypedSpec().WWID = serial, wwid
	if err := st.Create(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	if err := st.Create(context.Background(), block.NewDiscoveredVolume(block.NamespaceName, id)); err != nil {
		t.Fatal(err)
	}
}

func TestDisksBeforeInstallMarkTheInstallDisk(t *testing.T) {
	st := newState(t)
	addDisk(t, st, "vdc", "c", "", 100e9)
	addDisk(t, st, "vda", "a", "", 20e9)
	addDisk(t, st, "vdb", "b", "", 50e9)

	got, err := (&node{st: st}).Disks(context.Background(), installSelector)
	if err != nil {
		t.Fatal(err)
	}
	var system []string
	for _, d := range got {
		if d.System {
			system = append(system, d.DevPath)
		}
	}
	if !slices.Equal(system, []string{"/dev/vdb"}) {
		t.Errorf("system disks %v, want the first one the installer matches, /dev/vdb", system)
	}
}

func TestDisksInvalidInstallSelector(t *testing.T) {
	if _, err := (&node{st: newState(t)}).Disks(context.Background(), "disk.size >="); err == nil {
		t.Fatal("expected error")
	}
}

func TestDisksMarkSharedIDs(t *testing.T) {
	st := newState(t)
	addDisk(t, st, "vda", "same", "", 50e9)
	addDisk(t, st, "vdb", "same", "", 50e9)
	addDisk(t, st, "vdc", "", "naa.1", 50e9)
	addDisk(t, st, "vdd", "naa.1", "naa.2", 50e9)
	addDisk(t, st, "vde", "unique", "unique", 50e9)

	got, err := (&node{st: st}).Disks(context.Background(), installSelector)
	if err != nil {
		t.Fatal(err)
	}
	shared := map[string]bool{}
	for _, d := range got {
		shared[d.DevPath] = d.SharedID
	}
	want := map[string]bool{"/dev/vda": true, "/dev/vdb": true, "/dev/vdc": true, "/dev/vdd": true, "/dev/vde": false}
	if !maps.Equal(shared, want) {
		t.Errorf("shared IDs %v, want %v", shared, want)
	}
}

func TestDisksError(t *testing.T) {
	if _, err := (&node{st: failingState{newState(t)}}).Disks(context.Background(), installSelector); err == nil {
		t.Fatal("expected error")
	}
}

func TestClientConfigRoles(t *testing.T) {
	fake := &fakeMachine{clientConfig: []byte("context: appliance\n")}
	n := dialFake(t, fake)
	got, err := n.ClientConfig(context.Background(), []string{"os:reader"}, 8*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "context: appliance\n" {
		t.Errorf("talosconfig %q", got)
	}
	if roles := fake.clientReq.GetRoles(); !slices.Equal(roles, []string{"os:reader"}) {
		t.Errorf("roles %v, want [os:reader]", roles)
	}
	if ttl := fake.clientReq.GetCrtTtl().AsDuration(); ttl != 8*time.Hour {
		t.Errorf("TTL %v, want 8h", ttl)
	}
}

func TestClientConfigErrors(t *testing.T) {
	n := dialFake(t, &fakeMachine{})
	if _, err := n.ClientConfig(context.Background(), []string{"os:reader"}, time.Hour); err == nil {
		t.Error("an empty talosconfig: expected error")
	}
	_ = n.Close()
	if _, err := n.ClientConfig(context.Background(), []string{"os:reader"}, time.Hour); err == nil {
		t.Error("a closed connection: expected error")
	}
}

// fakeImages is the ImageService: it pulls every image under the name resolved.
type fakeImages struct {
	machineapi.UnimplementedImageServiceServer
	pulled *machineapi.ImageServicePullRequest
	// delay is how long a pull takes.
	delay time.Duration
}

const resolvedInstaller = "registry.local/siderolabs/installer@sha256:0123"

func (f *fakeImages) Pull(req *machineapi.ImageServicePullRequest, stream grpc.ServerStreamingServer[machineapi.ImageServicePullResponse]) error {
	if err := authorize(stream.Context()); err != nil {
		return err
	}
	f.pulled = req
	select {
	case <-time.After(f.delay):
	case <-stream.Context().Done():
		return stream.Context().Err()
	}
	return stream.Send(&machineapi.ImageServicePullResponse{Response: &machineapi.ImageServicePullResponse_Name{Name: resolvedInstaller}})
}

// fakeLifecycle is the LifecycleService: an upgrade reports a message and ends with exitCode.
type fakeLifecycle struct {
	machineapi.UnimplementedLifecycleServiceServer
	upgrade  *machineapi.LifecycleServiceUpgradeRequest
	exitCode int32
}

func (f *fakeLifecycle) Upgrade(req *machineapi.LifecycleServiceUpgradeRequest, stream grpc.ServerStreamingServer[machineapi.LifecycleServiceUpgradeResponse]) error {
	if err := authorize(stream.Context()); err != nil {
		return err
	}
	f.upgrade = req
	for _, p := range []*machineapi.LifecycleServiceInstallProgress{
		{Response: &machineapi.LifecycleServiceInstallProgress_Message{Message: "installing"}},
		{Response: &machineapi.LifecycleServiceInstallProgress_ExitCode{ExitCode: f.exitCode}},
	} {
		if err := stream.Send(&machineapi.LifecycleServiceUpgradeResponse{Progress: p}); err != nil {
			return err
		}
	}
	return nil
}

func TestUpgradePullsAndInstalls(t *testing.T) {
	fake := &fakeMachine{images: &fakeImages{}, lifecycle: &fakeLifecycle{}}
	const image = "127.0.0.1:5443/siderolabs/installer:v1.14.6"
	if err := dialFake(t, fake).Upgrade(context.Background(), image); err != nil {
		t.Fatalf("Upgrade: %v", err)
	}
	pull := fake.images.pulled
	if pull.GetImageRef() != image || pull.GetContainerd().GetNamespace() != common.ContainerdNamespace_NS_SYSTEM {
		t.Errorf("pulled %q into %v, want the installer into the system namespace", pull.GetImageRef(), pull.GetContainerd())
	}
	if got := fake.lifecycle.upgrade.GetSource().GetImageName(); got != resolvedInstaller {
		t.Errorf("installed %q, want the pulled image", got)
	}
	if fake.lifecycle.upgrade.GetContainerd().GetNamespace() != common.ContainerdNamespace_NS_SYSTEM {
		t.Errorf("installed from %v, want the system namespace", fake.lifecycle.upgrade.GetContainerd())
	}
	if fake.upgrade != nil || fake.reboots != 0 {
		t.Errorf("machine upgrade %v, reboots %d: the upgrade must neither drain nor reboot", fake.upgrade, fake.reboots)
	}
}

func TestUpgradeFails(t *testing.T) {
	fake := &fakeMachine{images: &fakeImages{}, lifecycle: &fakeLifecycle{exitCode: 1}}
	if err := dialFake(t, fake).Upgrade(context.Background(), "installer:v1"); err == nil || !strings.Contains(err.Error(), "exit code 1") {
		t.Errorf("error %v, want the installer's exit code", err)
	}
	fake = &fakeMachine{}
	if err := dialFake(t, fake).Upgrade(context.Background(), "installer:v1"); err == nil {
		t.Error("an upgrade without the image service passed")
	}
}

func TestPullSystemImage(t *testing.T) {
	// A pull outlasts the bound of a call.
	defer func(d time.Duration) { callTimeout = d }(callTimeout)
	callTimeout = 50 * time.Millisecond
	fake := &fakeMachine{images: &fakeImages{delay: 200 * time.Millisecond}}
	const image = "registry.k8s.io/etcd:v3.8.0@sha256:0123"
	if err := dialFake(t, fake).PullSystemImage(context.Background(), image); err != nil {
		t.Fatalf("PullSystemImage: %v", err)
	}
	if pull := fake.images.pulled; pull.GetImageRef() != image || pull.GetContainerd().GetNamespace() != common.ContainerdNamespace_NS_SYSTEM {
		t.Errorf("pulled %q into %v, want the image into the system namespace", pull.GetImageRef(), pull.GetContainerd())
	}
	if err := dialFake(t, &fakeMachine{}).PullSystemImage(context.Background(), image); err == nil {
		t.Error("a pull without the image service passed")
	}
}

func TestRebootPowercycle(t *testing.T) {
	fake := &fakeMachine{}
	if err := dialFake(t, fake).RebootPowercycle(context.Background()); err != nil || fake.reboots != 1 ||
		fake.rebootMode != machineapi.RebootRequest_POWERCYCLE {
		t.Errorf("reboot: %v, %d calls, mode %v", err, fake.reboots, fake.rebootMode)
	}
}

func TestRollback(t *testing.T) {
	fake := &fakeMachine{}
	if err := dialFake(t, fake).Rollback(context.Background()); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if fake.rollbacks != 1 {
		t.Errorf("rollbacks %d, want 1", fake.rollbacks)
	}
}

func TestRollbackError(t *testing.T) {
	err := dialFake(t, &fakeMachine{upgradeErr: status.Error(codes.Internal, "boom")}).Rollback(context.Background())
	if err == nil || !strings.Contains(err.Error(), "roll back") {
		t.Fatalf("error %v, want one naming the rollback", err)
	}
}

func (f *fakeMachine) Mounts(ctx context.Context, _ *emptypb.Empty) (*machineapi.MountsResponse, error) {
	if err := authorize(ctx); err != nil {
		return nil, err
	}
	return &machineapi.MountsResponse{Messages: []*machineapi.Mounts{{Stats: f.mounts}}}, nil
}

func TestDataVolume(t *testing.T) {
	fake := &fakeMachine{mounts: []*machineapi.MountStat{
		{MountedOn: "/var", Size: 10 << 30, Available: 5 << 30},
		{MountedOn: "/var/mnt/data", Size: 50 << 30, Available: 20 << 30},
	}}
	size, free, err := dialFake(t, fake).DataVolume(context.Background())
	if err != nil || size != 50<<30 || free != 20<<30 {
		t.Fatalf("got %d, %d, %v; want the size and free space of /var/mnt/data", size, free, err)
	}
	fake.mounts = fake.mounts[:1]
	if _, _, err := dialFake(t, fake).DataVolume(context.Background()); err == nil {
		t.Error("no error without a data volume")
	}
}
