// Command manager runs the Appliance Manager: it reconciles the add-ons and the ILM Platform from the Appliance
// and serves the console over HTTPS.
package main

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"sync"
	"time"

	otilm "github.com/OmniTrustILM/operator/api/v1alpha1"
	"github.com/go-logr/logr"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/siderolabs/talos/pkg/machinery/constants"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crmanager "sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	appliance "github.com/OmniTrustILM/appliance-ng"
	"github.com/OmniTrustILM/appliance-ng/addons"
	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	addonpass "github.com/OmniTrustILM/appliance-ng/internal/addons"
	apiserver "github.com/OmniTrustILM/appliance-ng/internal/api"
	"github.com/OmniTrustILM/appliance-ng/internal/audit"
	"github.com/OmniTrustILM/appliance-ng/internal/auth"
	"github.com/OmniTrustILM/appliance-ng/internal/backup"
	"github.com/OmniTrustILM/appliance-ng/internal/backup/target"
	"github.com/OmniTrustILM/appliance-ng/internal/certs"
	"github.com/OmniTrustILM/appliance-ng/internal/cluster"
	"github.com/OmniTrustILM/appliance-ng/internal/console"
	"github.com/OmniTrustILM/appliance-ng/internal/diagnostics"
	"github.com/OmniTrustILM/appliance-ng/internal/hsm"
	"github.com/OmniTrustILM/appliance-ng/internal/ilmclient"
	"github.com/OmniTrustILM/appliance-ng/internal/kube"
	"github.com/OmniTrustILM/appliance-ng/internal/logship"
	"github.com/OmniTrustILM/appliance-ng/internal/manager"
	"github.com/OmniTrustILM/appliance-ng/internal/nodeconfig"
	"github.com/OmniTrustILM/appliance-ng/internal/peer"
	"github.com/OmniTrustILM/appliance-ng/internal/registry"
	"github.com/OmniTrustILM/appliance-ng/internal/release"
	"github.com/OmniTrustILM/appliance-ng/internal/replica"
	"github.com/OmniTrustILM/appliance-ng/internal/restore"
	"github.com/OmniTrustILM/appliance-ng/internal/talos"
	"github.com/OmniTrustILM/appliance-ng/internal/update"
)

// Set at build time with -ldflags "-X main.version=...".
var version = "dev"

const (
	// certificateRefresh is how often the console checks its TLS Secret, and the peer listener its peer Secret, for a
	// renewed or replaced certificate.
	certificateRefresh = 30 * time.Second
	// failedPodSweep is how often the manager deletes its own Failed pods.
	failedPodSweep = 10 * time.Minute
	// backupDir, under the data directory, keeps the local backups.
	backupDir = "backups"
	// restoreDir, under the data directory, keeps the backup uploaded or fetched for a restore.
	restoreDir = "restore"
	// bundlesDir, under the data directory, keeps the files of the loaded bundles; updatesDir the uploaded ones until
	// they are loaded.
	bundlesDir = "bundles"
	updatesDir = "updates"
	// postgresImage, cached offline, runs the dumps, loads and checks of an external database.
	postgresImage = "ghcr.io/cloudnative-pg/postgresql:18"
	// busyboxImage is the image of the NFS backup target's pod, as release.yaml lists it.
	busyboxImage = "docker.io/library/busybox:1.38.0"
	// logShippingInterval is how often the leader reads the log collectors' counters.
	logShippingInterval = 30 * time.Second
)

// logLevel is the level of the manager's log, raised to debug while the Appliance asks for it.
var logLevel = &slog.LevelVar{}

func main() {
	listen := flag.String("listen", ":8443", "HTTPS address of the console")
	peerListen := flag.String("peer-listen", ":"+strconv.Itoa(peer.Port), "HTTPS address the other managers forward the console's API requests to")
	data := flag.String("data", "/data", "directory for the manager's persistent data: the audit log and the local backups")
	talosEndpoint := flag.String("talos-endpoint", "127.0.0.1:50000", "Talos API endpoint")
	updateRepository := flag.String("update-repository", update.DefaultRepository,
		"repository holding the system and platform bundles in <repository>/system and <repository>/platform")
	flag.Parse()

	handler := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel})
	log := slog.New(handler)
	slog.SetDefault(log)
	ctrl.SetLogger(logr.FromSlogHandler(handler))

	log.Info("appliance manager starting", "version", version, "listen", *listen, "peerListen", *peerListen, "data", *data,
		"talosEndpoint", *talosEndpoint, "updateRepository", *updateRepository)
	addrs := listeners{console: *listen, peer: *peerListen}
	if err := run(ctrl.SetupSignalHandler(), log, addrs, *data, *talosEndpoint, *updateRepository); err != nil {
		log.Error("appliance manager failed", "error", err)
		os.Exit(1)
	}
}

// newScheme returns the scheme of the Kubernetes, Appliance and ILM operator types.
func newScheme() (*runtime.Scheme, error) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, v1alpha1.AddToScheme, otilm.AddToScheme} {
		if err := add(scheme); err != nil {
			return nil, fmt.Errorf("build the scheme: %w", err)
		}
	}
	return scheme, nil
}

// embedded reads what the manager is built with: its scheme, the release manifest and the add-on steps.
func embedded() (*runtime.Scheme, *release.Manifest, []kube.Step, error) {
	scheme, err := newScheme()
	if err != nil {
		return nil, nil, nil, err
	}
	rel, err := release.Parse(appliance.ReleaseManifest, "release.yaml")
	if err != nil {
		return nil, nil, nil, err
	}
	steps, err := kube.LoadSteps(addons.FS)
	if err != nil {
		return nil, nil, nil, err
	}
	return scheme, rel, steps, nil
}

// listeners are the addresses of the console and of the peer listener.
type listeners struct {
	console, peer string
}

// fencedConfig loads the Kubernetes configuration and this node's leader election Lease. Every Kubernetes write
// through the returned configuration goes through the Lease's fence: only the leader writes.
func fencedConfig(log *slog.Logger) (*rest.Config, *manager.Lease, error) {
	// KUBERNETES_SERVICE_HOST and _PORT point the in-cluster configuration at KubePrism.
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return nil, nil, fmt.Errorf("load the Kubernetes configuration: %w", err)
	}
	lease, err := manager.NewLease(cfg, os.Getenv(kube.NodeNameEnv), func() {
		log.Error("this manager no longer leads; it stops and starts again as a follower")
		os.Exit(1)
	})
	if err != nil {
		return nil, nil, err
	}
	return lease.Fence(cfg), lease, nil
}

func run(ctx context.Context, log *slog.Logger, addrs listeners, data, talosEndpoint, updateRepository string) error {
	listen := addrs.console
	scheme, rel, steps, err := embedded()
	if err != nil {
		return err
	}

	cfg, lease, err := fencedConfig(log)
	if err != nil {
		return err
	}
	mgr, err := newManager(cfg, scheme, lease)
	if err != nil {
		return err
	}
	opened, err := audit.Open(data)
	if err != nil {
		return fmt.Errorf("open the audit log: %w", err)
	}
	defer func() { _ = opened.Close() }()
	auditLog := manager.FencedAudit{Log: opened, Lease: lease}
	registrations := diagnostics.NewRegistrations(time.Now())
	reconciler, err := addReconciler(mgr, cfg, rel, steps, data, auditLog, registrations)
	if err != nil {
		return err
	}
	// The user store reads past the cache, so that a user written a moment ago is never missed.
	direct, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return fmt.Errorf("create the Kubernetes client: %w", err)
	}
	// A manager whose node is drained for maintenance leaves the lead to another, which resumes a node action.
	handOver := manager.NewHandOver(direct, os.Getenv(kube.NodeNameEnv))
	lease.YieldWhen(handOver.Yields)
	users := auth.NewSecretUserStore(direct, manager.SystemNamespace)
	// One Talos client for the controllers and the API.
	localTalos := manager.TalosAccess(filepath.Join(constants.ServiceAccountMountPath, constants.TalosconfigFilename),
		talosEndpoint, talos.DialAPI)
	talosAccess := lease.Talos(localTalos)
	// Every node is reached through the local node's apid at its Kubernetes node's internal address.
	nodesAccess := lease.Cluster(manager.ClusterAccess(localTalos, func(ctx context.Context, name string) (string, error) {
		return kube.InternalAddress(ctx, mgr.GetClient(), name)
	}))
	upstreams := manager.MirrorUpstreams(ctx, mgr.GetAPIReader(), rel, log)
	if err := setupNodeControllers(mgr, users, talosAccess, nodesAccess, reconciler, upstreams); err != nil {
		return err
	}
	if err := setupHsmController(mgr, cfg, rel); err != nil {
		return err
	}
	// The leader records the state of every node, read past the cache.
	var signingKey string
	if rel.SecureBoot != nil {
		signingKey = rel.SecureBoot.SigningKeyFingerprint
	}
	observer := &manager.ClusterObserver{Client: direct, Nodes: nodesAccess, SigningKey: signingKey, Version: version}
	if err := mgr.Add(manager.OnLeader(observer.Run)); err != nil {
		return fmt.Errorf("add the cluster status: %w", err)
	}
	level := &manager.LogLevel{Reader: mgr.GetClient(), Level: logLevel, Log: log}
	if err := mgr.Add(manager.OnEveryNode(level.Run)); err != nil {
		return fmt.Errorf("add the log level: %w", err)
	}

	kubeClient, clusterCA, err := clusterAccess(cfg)
	if err != nil {
		return err
	}

	postgres, err := rel.PinnedImage(postgresImage)
	if err != nil {
		return err
	}
	cert, err := console.NewCertificate(log, mgr.GetClient())
	if err != nil {
		return err
	}
	id := peer.NewIdentity(log, mgr.GetAPIReader(), os.Getenv(kube.NodeNameEnv))
	peers := peering{id: id, files: replica.NewSet(data), client: peer.NewFileClient(id), conns: peer.NewConnections()}
	copier, err := addCopier(mgr, log, lease, peers)
	if err != nil {
		return err
	}
	handOver.CopyWith(copier.Behind)
	s := services{
		mgr: mgr, direct: direct, audit: auditLog, log: log, lease: lease, upstreams: upstreams, external: backup.ExternalDumpers(direct, cfg, postgres),
		talos: talosAccess, nodes: nodesAccess, console: consoleCheck(direct, cert, listen),
		nodeConsole: nodeConsoleCheck(direct, cert, listen), replicas: copier, peers: peers, handOver: handOver,
	}
	ops, err := newOperations(s, rel, reconciler, data, updateRepository)
	if err != nil {
		return err
	}
	backups := ops.backups
	identity, err := setupILMController(mgr, reconciler, direct, cfg, backups)
	if err != nil {
		return err
	}

	collector, err := newSupport(s, rel, cfg, kubeClient, data)
	if err != nil {
		return err
	}

	// The leader reads the log collectors' counters and errors on every node; never through a proxy.
	shipping := &logship.Monitor{
		Reader: mgr.GetClient(), Kube: kubeClient, Log: log, Now: time.Now, Interval: logShippingInterval,
		HTTP: &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{}}, Dial: (&net.Dialer{}).DialContext,
	}
	if err := mgr.Add(manager.OnLeader(shipping.Run)); err != nil {
		return fmt.Errorf("add the log shipping status: %w", err)
	}

	api := apiserver.NewServer(apiserver.Deps{
		Client:     mgr.GetClient(),
		Reader:     mgr.GetAPIReader(),
		Kube:       kubeClient,
		ClusterCA:  clusterCA,
		Users:      users,
		Audit:      auditLog,
		Release:    rel,
		Log:        log,
		Talos:      talosAccess,
		Nodes:      nodesAccess,
		Backups:    backups,
		Restore:    ops.restorer,
		RestoreDir: filepath.Join(data, restoreDir),
		CheckDatabase: func(ctx context.Context, db backup.ExternalDatabase, username, password string, ca []byte) error {
			db.Image = postgres
			return backup.CheckExternal(ctx, direct, cfg, db, username, password, ca)
		},
		ILM:           manager.ILMClient(mgr.GetClient(), mgr.GetAPIReader(), identity),
		Updates:       ops.loader,
		Finder:        ops.finder,
		UpdatesDir:    filepath.Join(data, updatesDir),
		Platform:      ops.jobs,
		Address:       ops.addresses,
		Joins:         ops.joins,
		Actions:       ops.actions,
		Hsm:           hsm.Tester{Reader: mgr.GetAPIReader(), Forward: hsmForward(cfg)},
		AddonSteps:    stepNames(reconciler),
		Support:       collector,
		SupportKube:   supportKube(cfg, kubeClient),
		Known:         supportKnown(mgr.GetAPIReader(), log),
		Registrations: registrations,
		LogShipping:   shipping,
	})
	if err := addConsole(mgr, log, addrs, api.Handler(), cert, lease, peers); err != nil {
		return err
	}
	return mgr.Start(ctx)
}

// addReconciler adds to mgr the Appliance reconciler, which applies steps and the add-ons of rel through cfg, keeps its
// state in data and writes auditLog.
func addReconciler(mgr crmanager.Manager, cfg *rest.Config, rel *release.Manifest, steps []kube.Step, data string, auditLog manager.FencedAudit, registrations *diagnostics.Registrations) (*manager.ApplianceReconciler, error) {
	cluster, err := kube.NewConfigCluster(cfg, kube.ManagerFieldManager)
	if err != nil {
		return nil, err
	}
	reconciler := &manager.ApplianceReconciler{
		Client:        mgr.GetClient(),
		APIReader:     mgr.GetAPIReader(),
		Cluster:       cluster,
		Steps:         steps,
		Addons:        addonpass.Pinned(addons.FS, rel.ArchPins(goruntime.GOARCH)),
		Release:       rel,
		Recorder:      mgr.GetEventRecorder(kube.ManagerFieldManager),
		Version:       version,
		DataDir:       data,
		BundlesDir:    filepath.Join(data, bundlesDir),
		Audit:         auditLog,
		Registrations: registrations,
		// The add-on pass and the restore engine both write the ILM operator's replicas.
		OperatorLock: &sync.Mutex{},
	}
	if err := reconciler.SetupWithManager(mgr); err != nil {
		return nil, fmt.Errorf("set up the Appliance controller: %w", err)
	}
	return reconciler, nil
}

// newManager returns the controller manager on cfg. The managers of the voting nodes elect a leader with lease, which
// alone runs the controllers, jobs and schedules. Metrics are off; the console listener serves the health check. The
// issued cluster access is read past the cache, so that no informer watches every ServiceAccount and ConfigMap.
func newManager(cfg *rest.Config, scheme *runtime.Scheme, lease *manager.Lease) (crmanager.Manager, error) {
	mgr, err := ctrl.NewManager(cfg, manager.ElectionOptions(ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Cache:                  manager.CacheOptions(),
		Client: client.Options{Cache: &client.CacheOptions{
			DisableFor: []client.Object{&corev1.ServiceAccount{}, &corev1.ConfigMap{}, &rbacv1.ClusterRoleBinding{}},
		}},
	}, lease))
	if err != nil {
		return nil, fmt.Errorf("create the controller manager: %w", err)
	}
	if err := mgr.Add(manager.OnLeader(lease.Watch)); err != nil {
		return nil, fmt.Errorf("add the watch of the lease: %w", err)
	}
	return mgr, nil
}

// peering is what the managers reach each other with: the node's peer identity, the copied files, the client that
// copies them and the connections to the peer listener.
type peering struct {
	id     *peer.Identity
	files  *replica.Set
	client *peer.FileClient
	conns  *peer.Connections
}

// addCopier adds to mgr the copies of the files on the leader to the other voting nodes, reached with the peer
// identity id, after removing the copies a restart cut off on this node.
func addCopier(mgr crmanager.Manager, log *slog.Logger, lease *manager.Lease, peers peering) (*replica.Copier, error) {
	files := peers.files
	if err := files.Clean(); err != nil {
		log.Warn("could not remove the copies a restart cut off", "error", err)
	}
	copier := &replica.Copier{
		Files: files, Peer: peers.client, Nodes: peer.Voters(mgr.GetCache()), Self: os.Getenv(kube.NodeNameEnv),
		Fenced: lease.Fenced, Report: manager.RecordCopies(mgr.GetClient()), Log: log,
	}
	if err := mgr.Add(manager.OnLeader(copier.Run)); err != nil {
		return nil, fmt.Errorf("add the copies to the other voting nodes: %w", err)
	}
	return copier, nil
}

// addConsole adds to mgr the console on the console address, serving the API's handler on the leader and forwarding
// it to the leader elsewhere, the peer listener, which serves it to the other managers while this one leads and
// receives the leader's copies of files while it follows, and the refresh of their certificates. The leader and the
// voting nodes are read from the cache.
func addConsole(mgr crmanager.Manager, log *slog.Logger, addrs listeners, handler http.Handler, cert *console.Certificate, lease *manager.Lease, peers peering) error {
	id, files := peers.id, peers.files
	node, cache := os.Getenv(kube.NodeNameEnv), mgr.GetCache()
	leader := peer.LeaderAddress(cache, node)
	router := &peer.Router{
		API: handler, Leading: lease.Leading, Leader: leader, Forward: peer.NewForwarder(log, id).Forward,
		Recheck: manager.RetryPeriod, Log: log,
	}
	copies := peer.Files(log, files, lease.Leading, lease.Following, leader, peer.FreshLeaderAddress(mgr.GetAPIReader(), node, time.Now))
	peerMux := http.NewServeMux()
	peerMux.Handle(peer.FilesPath, copies)
	peerMux.Handle(peer.FilesPath+"/", copies)
	peerMux.Handle("/", peer.Accept(handler, lease.Leading))
	peerServer := console.NewPeerServer(log, addrs.peer, peerMux, id.ServerConfig(peer.VotingAddresses(cache)))
	peerServer.ConnState = peers.conns.Track
	for name, run := range map[string]func(context.Context) error{
		"the peer certificate": func(ctx context.Context) error { return id.Run(ctx, certificateRefresh) },
		"the peer listener":    func(ctx context.Context) error { return console.Serve(ctx, log, peerServer) },
	} {
		if err := mgr.Add(manager.OnEveryNode(run)); err != nil {
			return fmt.Errorf("add %s: %w", name, err)
		}
	}
	return addRunnables(mgr, log, cert, console.NewServer(log, addrs.console, console.Routes(router), cert))
}

// setupILMController sets up the controller of ILM's settings with mgr and returns its identity, kept through direct
// and renewed while backups runs none. The Appliance reconciler and the API reach ILM with the same identity.
func setupILMController(mgr crmanager.Manager, reconciler *manager.ApplianceReconciler, direct client.Client, cfg *rest.Config, backups *backup.Runner) (*ilmclient.Identity, error) {
	identity := &ilmclient.Identity{
		Client: direct, Forward: ilmclient.CoreForward(cfg, mgr.GetAPIReader()), Now: time.Now, Backups: backups,
	}
	reconciler.ILM = identity
	ilm := &manager.ILMReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), ILM: identity}
	if err := ilm.SetupWithManager(mgr); err != nil {
		return nil, fmt.Errorf("set up the ILM controller: %w", err)
	}
	return identity, nil
}

// services are what the long operations share.
type services struct {
	mgr crmanager.Manager
	// direct reads and writes past the cache.
	direct client.Client
	audit  manager.FencedAudit
	log    *slog.Logger
	// lease fences the leader's writes that leave the process past the fenced configuration.
	lease *manager.Lease
	// upstreams are the registries the registry mirror serves.
	upstreams []string
	external  func(v1alpha1.ExternalDatabase) backup.Dumper
	// talos reaches the node's Talos API and nodes that of every node; console checks that the console answers, and
	// nodeConsole that it answers on a node.
	talos       func(context.Context) (talos.Node, error)
	nodes       func(context.Context) (talos.Cluster, error)
	console     func(context.Context) error
	nodeConsole func(context.Context, string) error
	// replicas copies new backups and bundles to the other voting nodes.
	replicas *replica.Copier
	peers    peering
	// handOver decides when the leader gives up the lead.
	handOver *manager.HandOver
}

// operations are the long operations, which share the backup runner's admission.
type operations struct {
	backups   *backup.Runner
	restorer  *restore.Engine
	loader    *update.Loader
	finder    *update.Finder
	jobs      *update.Jobs
	addresses *cluster.Addresses
	joins     *cluster.Joins
	actions   *cluster.Actions
}

// newOperations returns the backup runner with its schedule, the restore engine, the bundle loader and finder of the
// bundles in repository, and the update jobs.
func newOperations(s services, rel *release.Manifest, reconciler *manager.ApplianceReconciler, data, repository string) (operations, error) {
	backups, restorer, err := newBackupAndRestore(s, rel, reconciler, data)
	if err != nil {
		return operations{}, err
	}
	loader, finder, err := newUpdates(s, rel, backups, data, repository)
	if err != nil {
		return operations{}, err
	}
	addresses, err := newAddresses(s, backups)
	if err != nil {
		return operations{}, err
	}
	joins, err := newJoins(s, rel, backups, addresses)
	if err != nil {
		return operations{}, err
	}
	actions, err := newActions(s, backups, addresses)
	if err != nil {
		return operations{}, err
	}
	ops := operations{
		backups: backups, restorer: restorer, loader: loader, finder: finder, addresses: addresses, joins: joins,
		actions: actions,
	}
	if ops.jobs, err = newJobs(s, rel, ops, reconciler, data); err != nil {
		return operations{}, err
	}
	return ops, nil
}

// newActions returns the actions on nodes, which share the admission of backups, reach every node through the fenced
// Talos API, refresh the announcement of addresses and close the peer connections of a node that leaves. Once the
// manager leads, they resume an action a leader change cut off.
func newActions(s services, backups *backup.Runner, addresses *cluster.Addresses) (*cluster.Actions, error) {
	actions := cluster.NewActions(cluster.ActionDeps{
		Client: s.direct, Admission: backups, Nodes: s.nodes, Copies: newCopies(s), Announce: addresses.Reannounce,
		ClosePeer: func(addr netip.Addr) {
			closed := s.peers.conns.Close(addr)
			s.peers.client.CloseIdleConnections()
			s.log.Info("closed the peer connections of a node that left", "address", addr, "connections", closed)
		},
		Audit: s.audit, Self: os.Getenv(kube.NodeNameEnv), HandsOver: s.handOver.HandsOver,
		CouldHandOver: s.handOver.CouldHandOver, HandOverAnyway: s.handOver.Anyway,
		Log: s.log,
	})
	if err := s.mgr.Add(manager.OnLeader(actions.KeepResuming)); err != nil {
		return nil, fmt.Errorf("add the actions on nodes: %w", err)
	}
	return actions, nil
}

// newCopies returns the platform's copies of data on the voting nodes, which run rabbitmqctl in the broker's pods. An
// exec connects with a GET, which the fenced configuration lets through, so each one is fenced by the lease itself.
func newCopies(s services) *cluster.Copies {
	cfg := s.mgr.GetConfig()
	return cluster.NewCopies(cluster.CopiesDeps{
		Client: s.direct, Log: s.log,
		Exec: func(ctx context.Context, c kube.Container, cmd []string) ([]byte, error) {
			var out bytes.Buffer
			err := s.lease.Fenced(func() error { return kube.Exec(ctx, cfg, c, cmd, nil, &out) })
			return out.Bytes(), err
		},
	})
}

// newJoins returns the additions of nodes, which share the admission of backups, reach every node through the fenced
// Talos API, look for the installer in the node's zot, copy files with the replicas and refresh the announcement of
// addresses. Once the manager leads, they resume an addition a restart cut off.
func newJoins(s services, rel *release.Manifest, backups *backup.Runner, addresses *cluster.Addresses) (*cluster.Joins, error) {
	reader := s.mgr.GetAPIReader()
	var pcrKey, signingKey string
	if rel.SecureBoot != nil {
		pcrKey, signingKey = rel.SecureBoot.PCRKeyFingerprint, rel.SecureBoot.SigningKeyFingerprint
	}
	joins := cluster.NewJoins(cluster.JoinDeps{
		Client: s.direct, Admission: backups, Nodes: s.nodes, Audit: s.audit, Log: s.log,
		Installer: func(ctx context.Context, image string) (bool, error) {
			zot, err := zotClient(ctx, reader)
			if err != nil {
				return false, err
			}
			return zot.HasImage(ctx, image)
		},
		Secrets: func(ctx context.Context, a *v1alpha1.Appliance) (nodeconfig.Secrets, error) {
			return manager.NodeSecrets(ctx, s.direct, a)
		},
		Copies:     s.replicas.Sync,
		Queues:     newCopies(s).GrowQueues,
		Announce:   addresses.Reannounce,
		Upstreams:  s.upstreams,
		Release:    version,
		PCRKey:     pcrKey,
		SigningKey: signingKey,
	})
	if err := s.mgr.Add(manager.OnLeader(joins.KeepResuming)); err != nil {
		return nil, fmt.Errorf("add the additions of nodes: %w", err)
	}
	return joins, nil
}

// newAddresses returns the changes of the cluster address, which share the admission of backups. Once the manager
// leads, they resume a change a restart cut off and report the node that holds a virtual address.
func newAddresses(s services, backups *backup.Runner) (*cluster.Addresses, error) {
	addresses := cluster.NewAddresses(cluster.AddressDeps{Client: s.direct, Admission: backups, Nodes: s.nodes, Log: s.log})
	if err := s.mgr.Add(manager.OnLeader(addresses.KeepResuming)); err != nil {
		return nil, fmt.Errorf("add the changes of the cluster address: %w", err)
	}
	return addresses, nil
}

// stepNames returns the names of the add-on steps of reconciler in apply order.
func stepNames(reconciler *manager.ApplianceReconciler) []string {
	names := make([]string, 0, len(reconciler.Steps))
	for _, step := range reconciler.Steps {
		names = append(names, step.Name)
	}
	return names
}

// newJobs returns the update jobs, which share the admission of the backups of ops, fetch a bundle not loaded with its
// loader, tag its images in zot, roll an update back with its restorer, apply the manager's manifest of a system bundle
// with the reconciler's cluster, share its add-on lock and steps, and drive Talos. Once the manager runs, they resume
// the update a restart cut off. On a cluster they reach every node, drain each with the actions of ops and check the
// console on it.
func newJobs(s services, rel *release.Manifest, ops operations, reconciler *manager.ApplianceReconciler, data string) (*update.Jobs, error) {
	reader := s.mgr.GetAPIReader()
	jobs := update.NewJobs(update.JobDeps{
		Client:     s.direct,
		Backups:    ops.backups,
		Restore:    ops.restorer,
		Registry:   func(ctx context.Context) (update.ImageTagger, error) { return zotClient(ctx, reader) },
		Fetcher:    ops.loader,
		Audit:      s.audit,
		Log:        s.log,
		Release:    rel,
		Dir:        filepath.Join(data, bundlesDir),
		Version:    version,
		Talos:      func(ctx context.Context) (update.TalosNode, error) { return s.talos(ctx) },
		Manifests:  reconciler.Cluster,
		Console:    s.console,
		Upstreams:  s.upstreams,
		AddonSteps: stepNames(reconciler),
		AddonLock:  reconciler.OperatorLock,
		Peers:      peerRegistries(reader, peer.Voters(s.mgr.GetCache()), os.Getenv(kube.NodeNameEnv)),
		Cluster: func(ctx context.Context) (update.ClusterNodes, error) {
			nodes, err := s.nodes(ctx)
			if err != nil {
				return nil, err
			}
			return update.TalosCluster(nodes), nil
		},
		Drains:      ops.actions,
		NodeConsole: s.nodeConsole,
		Self:        os.Getenv(kube.NodeNameEnv),
	})
	if err := s.mgr.Add(manager.OnLeader(jobs.KeepResuming)); err != nil {
		return nil, fmt.Errorf("add the resumption of an interrupted update: %w", err)
	}
	return jobs, nil
}

// newBackupAndRestore returns the backup runner on the data directory data, with its schedule, and the restore
// engine.
func newBackupAndRestore(s services, rel *release.Manifest, reconciler *manager.ApplianceReconciler, data string) (*backup.Runner, *restore.Engine, error) {
	backups, err := newBackupRunner(s, rel, filepath.Join(data, backupDir))
	if err != nil {
		return nil, nil, err
	}
	if err := addBackupSchedule(s.mgr, reconciler, backups); err != nil {
		return nil, nil, err
	}
	engine, err := newRestoreEngine(s, backups, reconciler.OperatorLock, data)
	if err != nil {
		return nil, nil, err
	}
	return backups, engine, nil
}

// newUpdates returns the bundle loader and the finder of the bundles in repository, which checks daily with mgr. The
// loader shares the admission of backups, pushes into zot with the push user's password, which never leaves the
// manager, and starts with no upload left from before a restart. On every manager it loads the bundles copied to its
// node into its node's zot, from the zot of another voting node, with the upstream tags the leader's zot holds.
func newUpdates(s services, rel *release.Manifest, backups *backup.Runner, data, repository string) (*update.Loader, *update.Finder, error) {
	repo, err := name.NewRepository(repository + "/" + release.BundleSystem)
	if err != nil {
		return nil, nil, fmt.Errorf("the update repository %q: %w", repository, err)
	}
	uploads := filepath.Join(data, updatesDir)
	if err := os.RemoveAll(uploads); err != nil {
		return nil, nil, fmt.Errorf("remove the uploads left from before: %w", err)
	}
	reader := s.mgr.GetAPIReader()
	online := update.Online{Repository: repository, Options: update.ApplianceOptions(reader, repo.RegistryStr())}
	loader := update.NewLoader(update.LoaderDeps{
		Client:    s.direct,
		Registry:  func(ctx context.Context) (update.Registry, error) { return zotClient(ctx, reader) },
		Admission: backups,
		Backups:   backups,
		Audit:     s.audit,
		Log:       s.log,
		Release:   rel,
		Upstreams: s.upstreams,
		Replicas:  s.replicas,
		Peers:     peerRegistries(reader, peer.Voters(s.mgr.GetCache()), os.Getenv(kube.NodeNameEnv)),
		Leader:    leaderRegistry(reader, peer.LeaderAddress(s.mgr.GetCache(), os.Getenv(kube.NodeNameEnv))),
		Dir:       filepath.Join(data, bundlesDir),
		Uploads:   uploads,
		Online:    online,
	})
	if err := s.mgr.Add(manager.OnEveryNode(loader.KeepLocal)); err != nil {
		return nil, nil, fmt.Errorf("add the loads of the copied bundles: %w", err)
	}
	finder := update.NewFinder(update.FinderDeps{
		Client: s.direct, Online: online, Release: rel, Dir: filepath.Join(data, bundlesDir), Uploads: uploads, Log: s.log,
	})
	if err := s.mgr.Add(manager.OnLeader(finder.Start)); err != nil {
		return nil, nil, fmt.Errorf("add the daily check for updates: %w", err)
	}
	return loader, finder, nil
}

// consoleCheck checks the console as a browser reaches it: on the node's internal address at the port of listen,
// trusting only the certificate the console serves.
func consoleCheck(reader client.Reader, cert *console.Certificate, listen string) func(context.Context) error {
	check := nodeConsoleCheck(reader, cert, listen)
	return func(ctx context.Context) error { return check(ctx, os.Getenv(kube.NodeNameEnv)) }
}

// nodeConsoleCheck checks the console as a browser reaches it on the Kubernetes node it is given: on that node's
// internal address at the port of listen, trusting only the certificate the console serves.
func nodeConsoleCheck(reader client.Reader, cert *console.Certificate, listen string) func(context.Context, string) error {
	return func(ctx context.Context, name string) error {
		_, port, err := net.SplitHostPort(listen)
		if err != nil {
			return fmt.Errorf("the console address %q: %w", listen, err)
		}
		node, err := kube.NodeByName(ctx, reader, name)
		if err != nil {
			return err
		}
		if node == nil {
			return errors.New("the node is not registered")
		}
		for _, a := range node.Status.Addresses {
			if a.Type == corev1.NodeInternalIP {
				return cert.Check(ctx, net.JoinHostPort(a.Address, port))
			}
		}
		return errors.New("the node reports no internal address")
	}
}

// builtInRoots returns the pool of the built-in CA, which issues zot's certificate.
func builtInRoots(ctx context.Context, reader client.Reader) (*x509.CertPool, error) {
	ca, err := certs.RootCA(ctx, reader)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("the built-in CA certificate does not parse")
	}
	return roots, nil
}

// peerRegistries returns a function that returns the zot of each voting node but self, read anonymously on its node
// address and trusting the built-in CA.
func peerRegistries(reader client.Reader, voters func(context.Context) ([]peer.Node, error), self string) func(context.Context) ([]update.Peer, error) {
	return func(ctx context.Context) ([]update.Peer, error) {
		nodes, err := voters(ctx)
		if err != nil {
			return nil, err
		}
		roots, err := builtInRoots(ctx, reader)
		if err != nil {
			return nil, err
		}
		var peers []update.Peer
		for _, n := range nodes {
			if n.NodeName != self {
				peers = append(peers, registry.New(net.JoinHostPort(n.Address.String(), strconv.Itoa(registry.Port)), roots, "", ""))
			}
		}
		return peers, nil
	}
}

// leaderRegistry returns a function that returns the leader's zot, read anonymously on its node address and trusting
// the built-in CA, or nil while no other manager leads.
func leaderRegistry(reader client.Reader, leader func(context.Context) (string, error)) func(context.Context) (update.Peer, error) {
	return func(ctx context.Context) (update.Peer, error) {
		addr, err := leader(ctx)
		if errors.Is(err, peer.ErrNoLeader) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		roots, err := builtInRoots(ctx, reader)
		if err != nil {
			return nil, err
		}
		return registry.New(net.JoinHostPort(addr, strconv.Itoa(registry.Port)), roots, "", ""), nil
	}
}

// zotClient returns a client that pushes into zot on the node's loopback address, trusting the built-in CA.
func zotClient(ctx context.Context, reader client.Reader) (*registry.Client, error) {
	roots, err := builtInRoots(ctx, reader)
	if err != nil {
		return nil, err
	}
	secret := &corev1.Secret{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: kube.SystemNamespace, Name: registry.SecretName}, secret); err != nil {
		return nil, fmt.Errorf("read the registry push password: %w", err)
	}
	endpoint := net.JoinHostPort("127.0.0.1", strconv.Itoa(registry.Port))
	return registry.New(endpoint, roots, registry.PushUser, string(secret.Data["password"])), nil
}

// setupNodeControllers sets up the hand-over and the node controllers with mgr; the node controller configures every
// node through nodesAccess, and tells from the add-on steps of reconciler whether zot is ready and mirrors upstreams.
func setupNodeControllers(mgr crmanager.Manager, users auth.UserStore, talosAccess func(context.Context) (talos.Node, error),
	nodesAccess func(context.Context) (talos.Cluster, error), reconciler *manager.ApplianceReconciler, upstreams []string) error {
	handover := &manager.HandoverReconciler{
		Client: mgr.GetClient(), Users: users, Recorder: mgr.GetEventRecorder(kube.ManagerFieldManager), Talos: talosAccess,
	}
	if err := handover.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("set up the hand-over controller: %w", err)
	}
	node := &manager.NodeReconciler{
		Client: mgr.GetClient(), Pods: mgr.GetAPIReader(), Recorder: mgr.GetEventRecorder(kube.ManagerFieldManager), Talos: talosAccess, Nodes: nodesAccess,
		Cluster: reconciler.Cluster, Steps: reconciler.Steps, Upstreams: upstreams,
	}
	if err := node.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("set up the node controller: %w", err)
	}
	return nil
}

// setupHsmController sets up with mgr the controller of the HSM connectors of rel's images, which reads their token
// status through port-forwards over cfg.
func setupHsmController(mgr crmanager.Manager, cfg *rest.Config, rel *release.Manifest) error {
	images, err := rel.PinnedHsmImages(goruntime.GOARCH)
	if err != nil {
		return fmt.Errorf("pin the HSM images: %w", err)
	}
	r := &hsm.Reconciler{
		Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Images: images, Now: time.Now,
		Tokens: hsm.HealthTokens{Forward: hsmForward(cfg)},
	}
	if err := r.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("set up the HSM controller: %w", err)
	}
	return nil
}

// hsmForward opens port-forwards over cfg to the pods of the HSM connectors.
func hsmForward(cfg *rest.Config) func(ctx context.Context, namespace, pod string, port int) (string, func(), error) {
	return func(ctx context.Context, namespace, pod string, port int) (string, func(), error) {
		return kube.PortForward(ctx, cfg, namespace, pod, port)
	}
}

// addBackupSchedule runs the backup schedule of backups with mgr; the reconciler keeps it in step with the targets.
func addBackupSchedule(mgr crmanager.Manager, reconciler *manager.ApplianceReconciler, backups *backup.Runner) error {
	schedule := backup.NewScheduler(backups, time.Now)
	reconciler.Schedule = schedule
	if err := mgr.Add(manager.OnLeader(schedule.Start)); err != nil {
		return fmt.Errorf("add the backup schedule: %w", err)
	}
	return nil
}

// newBackupRunner returns the backup runner on dir, after deleting the partial files a backup cut off by a crash or
// a restart left there. Once this manager leads, it clears the backup the status still shows running.
func newBackupRunner(s services, rel *release.Manifest, dir string) (*backup.Runner, error) {
	mgr, log := s.mgr, s.log
	if err := backup.RemoveStale(dir); err != nil {
		return nil, fmt.Errorf("remove the partial backups: %w", err)
	}
	busybox, err := rel.PinnedImage(busyboxImage)
	if err != nil {
		return nil, err
	}
	cfg := mgr.GetConfig()
	runner := backup.NewRunner(backup.RunnerDeps{
		Client:          mgr.GetClient(),
		Reader:          mgr.GetAPIReader(),
		Dumper:          backup.NewManagedDumper(mgr.GetAPIReader(), cfg),
		External:        s.external,
		Audit:           s.audit,
		Dir:             dir,
		Version:         version,
		KeyedConnectors: keyedConnectors(rel),
		Targets:         target.Deps{Client: s.direct, Config: cfg, Image: busybox, Namespace: kube.SystemNamespace},
		Replicas:        s.replicas,
		Log:             log,
	})
	err = mgr.Add(manager.OnLeader(func(ctx context.Context) error {
		if err := runner.ResetRunning(ctx); err != nil {
			log.Warn("could not clear the backup a restart cut off from the status", "failure", backup.Describe(err))
		}
		return nil
	}))
	if err != nil {
		return nil, fmt.Errorf("add the reset of a backup cut off: %w", err)
	}
	return runner, nil
}

// newRestoreEngine returns the restore engine. Once this manager leads, it marks a restore that a restart cut off as
// waiting for its recovery kit: the backup key it held lived only in memory. A fresh restore from a platform bundle
// loaded under data tags its images in zot.
func newRestoreEngine(s services, backups *backup.Runner, operatorLock sync.Locker, data string) (*restore.Engine, error) {
	reader := s.mgr.GetAPIReader()
	engine := restore.New(restore.Deps{
		Client:       s.direct,
		Dumper:       backup.NewManagedDumper(s.mgr.GetAPIReader(), s.mgr.GetConfig()),
		External:     s.external,
		Backups:      backups,
		Audit:        s.audit,
		Log:          s.log,
		OperatorLock: operatorLock,
		Images: func(ctx context.Context, version string) error {
			reg, err := zotClient(ctx, reader)
			if err != nil {
				return err
			}
			return update.TagPlatform(ctx, reg, filepath.Join(data, bundlesDir), version, goruntime.GOARCH)
		},
	})
	err := s.mgr.Add(manager.OnLeader(func(ctx context.Context) error {
		engine.KeepRecovering(ctx)
		return nil
	}))
	if err != nil {
		return nil, fmt.Errorf("add the recovery of a restore cut off: %w", err)
	}
	return engine, nil
}

// keyedConnectors names the catalogue's connectors that keep a key Secret.
func keyedConnectors(rel *release.Manifest) []string {
	var names []string
	for _, c := range rel.Connectors {
		if len(c.Keys) > 0 {
			names = append(names, c.Name)
		}
	}
	return names
}

// addRunnables adds the console certificate refresh and the console server, on every manager, and the failed pod
// sweep, on the leader, to mgr.
func addRunnables(mgr crmanager.Manager, log *slog.Logger, cert *console.Certificate, srv *http.Server) error {
	if err := mgr.Add(manager.OnEveryNode(func(ctx context.Context) error { return cert.Run(ctx, certificateRefresh) })); err != nil {
		return fmt.Errorf("add the console certificate: %w", err)
	}
	if err := mgr.Add(manager.OnEveryNode(func(ctx context.Context) error { return console.Serve(ctx, log, srv) })); err != nil {
		return fmt.Errorf("add the console server: %w", err)
	}
	if err := mgr.Add(manager.OnLeader(func(ctx context.Context) error {
		return manager.RemoveFailedPods(ctx, mgr.GetAPIReader(), mgr.GetClient(), failedPodSweep)
	})); err != nil {
		return fmt.Errorf("add the failed pod sweep: %w", err)
	}
	return nil
}

// clusterAccess returns the clientset the API issues cluster access with and the CA the issued kubeconfigs trust.
func clusterAccess(cfg *rest.Config) (kubernetes.Interface, []byte, error) {
	kubeClient, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("create the Kubernetes clientset: %w", err)
	}
	ca, err := clusterCA(cfg)
	if err != nil {
		return nil, nil, err
	}
	return kubeClient, ca, nil
}

// clusterCA returns the CA of the API server the configuration trusts: in the cluster, the CA of its ServiceAccount.
func clusterCA(cfg *rest.Config) ([]byte, error) {
	loaded := rest.CopyConfig(cfg)
	if err := rest.LoadTLSFiles(loaded); err != nil {
		return nil, fmt.Errorf("read the cluster CA: %w", err)
	}
	if len(loaded.CAData) == 0 {
		return nil, errors.New("the Kubernetes configuration names no cluster CA")
	}
	return loaded.CAData, nil
}
