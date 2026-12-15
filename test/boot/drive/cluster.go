package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/utils/ptr"

	appliance "github.com/OmniTrustILM/appliance-ng"
	"github.com/OmniTrustILM/appliance-ng/internal/platform"
	"github.com/OmniTrustILM/appliance-ng/internal/recovery"
	"github.com/OmniTrustILM/appliance-ng/internal/release"
	"github.com/OmniTrustILM/appliance-ng/internal/secureboot"
)

const (
	cmdCluster  = "cluster"
	clusterPath = "/appliance/api/v1/cluster"
	addressPath = clusterPath + "/address"
	nodesPath   = clusterPath + "/nodes"
	probePath   = nodesPath + "/probe"
	fpPath      = nodesPath + "/fingerprint"
	// addressTimeout bounds the address change, which restarts every API server.
	addressTimeout = 30 * time.Minute
	// joinTimeout bounds the join of the nodes of one call, one after the other, an installation from the ISO included.
	joinTimeout = 90 * time.Minute

	rabbitFormatter = "--formatter"
	rabbitQuiet     = "--quiet"
	// clusterWaitTimeout bounds the wait for every node to be ready and caught up.
	clusterWaitTimeout = 45 * time.Minute
	// switchoverTimeout bounds the switchover of the PostgreSQL primary.
	switchoverTimeout = 10 * time.Minute
	stepDone          = "done"
	conditionTrue     = "True"
	// reasonTwoVotingNodes is the reason the cluster is not healthy with two voting nodes, when nothing else is wrong.
	reasonTwoVotingNodes = "twoVotingNodes"
	// The ILM's PostgreSQL cluster and RabbitMQ pods.
	dbNamespace    = "ilm"
	dbCluster      = "ilm-db"
	messagingLabel = "app.kubernetes.io/name=ilm-messaging"
	rabbitmqName   = "rabbitmq"
	// execTimeout bounds one command in a RabbitMQ pod.
	execTimeout = time.Minute
	// votingNodes is how many members every quorum queue has once the cluster has three voting nodes.
	votingNodes = 3

	actionReplace = "replace"
	actionRemove  = "remove"
	actionReboot  = "reboot"
	actionProxy   = "proxy"
	// nodeUpTimeout bounds how long a replacement waits for Kubernetes to mark the powered-off node not ready.
	nodeUpTimeout = 5 * time.Minute
	// actionTimeout bounds a node action once started.
	actionTimeout = 30 * time.Minute
	// The web server pod proxy runs on a node, in a namespace of its own without network policies.
	proxyNamespace = "drive-proxy"
	proxyName      = "drive-proxy"
	proxyPort      = 8080
	proxyPage      = "reached"
	// proxyImage is the image the release pins by digest, which the appliance mirrors.
	proxyImage = "docker.io/library/busybox:1.38.0"
	// proxyTimeout bounds the start of the pod and each fetch through an API server.
	proxyTimeout = 5 * time.Minute

	actionEncryption = "encryption"
	// encryptionTimeout bounds the wait for the manager to read how a node's volumes are protected.
	encryptionTimeout = 10 * time.Minute

	actionSecureBoot = "secureboot"
	// secureBootTimeout bounds the wait for the manager to read the Secure Boot state of the nodes.
	secureBootTimeout = 10 * time.Minute
)

var cnpgClusters = schema.GroupVersionResource{Group: "postgresql.cnpg.io", Version: "v1", Resource: "clusters"}

// database reaches the ILM's RabbitMQ and PostgreSQL with the kit's kubeconfig.
type database interface {
	// workloads lists the ILM's Deployments and StatefulSets.
	workloads(ctx context.Context, kubeconfig []byte) ([]appsv1.Deployment, []appsv1.StatefulSet, error)
	// listQueues lists the queues of every virtual host.
	listQueues(ctx context.Context, kubeconfig []byte) ([]queue, error)
	// switchover makes the PostgreSQL instance on the node of host the target primary and returns its name.
	switchover(ctx context.Context, kubeconfig []byte, host string) (string, error)
	// primaryOn checks that instance is the primary and every instance is ready.
	primaryOn(ctx context.Context, kubeconfig []byte, instance string) error
}

// queue is a RabbitMQ queue; Members counts the members of a quorum queue.
type queue struct {
	VHost, Name, Type string
	Members           int
}

// clusterCommand runs drive cluster address|add|wait|primary|replace|remove|reboot|proxy|encryption|secureboot.
func clusterCommand(ctx context.Context, o options) error {
	var k *recovery.Kit
	if o.kitFile != "" {
		opened, err := openKit(o)
		if err != nil {
			return err
		}
		k = &opened
	}
	c, err := managerClient(ctx, o)
	if err != nil {
		return err
	}
	if err := c.signIn(ctx, o); err != nil {
		return err
	}
	db := o.forwarded()
	switch o.action {
	case "address":
		return c.setAddress(ctx, o)
	case "add":
		return c.addNodes(ctx, o)
	case "wait":
		return c.waitCluster(ctx, o, k, db)
	case actionReplace, actionRemove, actionReboot:
		return c.nodeAction(ctx, o)
	case actionProxy:
		return proxyThroughEach(ctx, o, k.Kubeconfig)
	case actionEncryption:
		return c.waitEncryption(ctx, o)
	case actionSecureBoot:
		return c.waitSecureBoot(ctx, o)
	default:
		return c.switchPrimary(ctx, o, *k, db)
	}
}

type clusterAddressState struct {
	Address map[string]string
	Change  *struct {
		Address       map[string]string
		Step, Failure string
	}
}

// setAddress sets the virtual cluster address o.virtual with the console address o.console and waits until the change
// is done.
func (c *client) setAddress(ctx context.Context, o options) error {
	step("set the cluster address")
	if err := c.call(ctx, http.MethodPut, addressPath, map[string]string{"virtual": o.virtual, "console": o.console}, nil); err != nil {
		return err
	}
	var failed *failure
	last := ""
	err := waitUntil(ctx, addressTimeout, func() error {
		var st clusterAddressState
		if err := c.call(ctx, http.MethodGet, addressPath, nil, &st); err != nil {
			c.reconnect(ctx, o, err)
			return err
		}
		ch := st.Change
		if ch == nil || ch.Address["virtual"] != o.virtual || ch.Address["console"] != o.console {
			return errors.New("the change is not recorded yet")
		}
		if ch.Step != last {
			fmt.Printf("drive: address change step %s\n", ch.Step)
			last = ch.Step
		}
		switch {
		case ch.Failure != "":
			failed = &failure{fmt.Errorf("the address change failed at %s: %s", ch.Step, ch.Failure)}
			return nil
		case ch.Step != stepDone:
			return fmt.Errorf("the address change is at %s", ch.Step)
		}
		return nil
	})
	if failed != nil {
		return failed
	}
	if err != nil {
		return err
	}
	fmt.Printf("drive: cluster address %s and console address %s are set\n", o.virtual, o.console)
	return nil
}

type nodeProbe struct {
	Fingerprint string
	Info        struct {
		Release     string
		Installed   bool
		CPUs        int `json:"cpus"`
		MemoryBytes int64
		Network     struct{ Address, Gateway string }
	}
}

// addNodes reads the fingerprint of every node of o, probes it pinned to that fingerprint with the setup code in its
// file, adds them all in one call, each with the address DHCP gave it as a static one, and waits until each joined.
func (c *client) addNodes(ctx context.Context, o options) error {
	var add []map[string]any
	for i, addr := range o.nodes {
		code, err := readSecret(o.codeFiles[i])
		if err != nil {
			return err
		}
		step("probe node " + addr)
		var p nodeProbe
		err = waitUntil(ctx, waitTimeout, func() error {
			var fp struct{ Fingerprint string }
			err := c.call(ctx, http.MethodPost, fpPath, map[string]string{"address": addr}, &fp)
			if err == nil {
				body := map[string]string{"address": addr, "code": code, "fingerprint": fp.Fingerprint}
				err = c.call(ctx, http.MethodPost, probePath, body, &p)
			}
			var apiErr *apiError
			if errors.As(err, &apiErr) && apiErr.Code != "unreachable" && apiErr.Code != "node_busy" {
				return &failure{err}
			}
			return err
		})
		if err != nil {
			return err
		}
		fmt.Printf("drive: node %s fingerprint %s release %s installed %t cpus %d memory %d MiB address %s\n", addr,
			p.Fingerprint, p.Info.Release, p.Info.Installed, p.Info.CPUs, p.Info.MemoryBytes>>20, p.Info.Network.Address)
		add = append(add, map[string]any{
			"address": addr, "code": code, "fingerprint": p.Fingerprint, "hostName": o.joinHosts[i],
			"staticAddress": p.Info.Network.Address, "gateway": p.Info.Network.Gateway,
		})
	}
	step(fmt.Sprintf("add %d node(s)", len(add)))
	if err := c.call(ctx, http.MethodPost, nodesPath, map[string]any{"nodes": add}, nil); err != nil {
		return err
	}
	return c.waitJoined(ctx, o)
}

type joiningNode struct{ HostName, Role, Step, Failure string }

type clusterState struct {
	Holder, ConsoleHolder, Leader, DatabasePrimary string
	Nodes                                          []clusterNode
	Join                                           *struct{ Nodes []joiningNode }
	Action                                         *nodeActionState
	Health                                         *condition
}

type nodeActionState struct{ Action, Node, Step, Failure string }

type clusterNode struct {
	HostName, Role, Talos, Kubernetes string
	Ready, EtcdHealthy                bool
	CopyBehind, ConfigPending         bool
	Encryption, SecureBoot            string
	CPUs                              int `json:"cpus"`
	MemoryBytes                       int64
	DataVolume                        *struct{ SizeBytes, FreeBytes int64 }
}

// waitJoined waits until every node of the latest join is done, printing each node's steps.
func (c *client) waitJoined(ctx context.Context, o options) error {
	var failed *failure
	seen := map[string]string{}
	err := waitUntil(ctx, joinTimeout, func() error {
		var st clusterState
		if err := c.call(ctx, http.MethodGet, clusterPath, nil, &st); err != nil {
			c.reconnect(ctx, o, err)
			return err
		}
		if st.Join == nil {
			return errors.New("no join is recorded yet")
		}
		f, pending := reportJoin(st.Join.Nodes, seen)
		if f != nil {
			failed = f
			return nil
		}
		if pending > 0 {
			return fmt.Errorf("%d node(s) still joining", pending)
		}
		return nil
	})
	if failed != nil {
		return failed
	}
	return err
}

// reportJoin prints the nodes whose step changed since seen and returns the first failure and the count of nodes not
// done before it.
func reportJoin(nodes []joiningNode, seen map[string]string) (*failure, int) {
	pending := 0
	for _, n := range nodes {
		if seen[n.HostName] != n.Step {
			fmt.Printf("drive: %s %s %s\n", n.HostName, n.Role, n.Step)
			seen[n.HostName] = n.Step
		}
		if n.Failure != "" {
			return &failure{fmt.Errorf("%s failed at %s: %s", n.HostName, n.Step, n.Failure)}, pending
		}
		if n.Step != stepDone {
			pending++
		}
	}
	return nil, pending
}

// waitCluster waits until the cluster has o.nodeCount nodes, each ready, a healthy etcd member, caught up and running
// the cluster's configuration, with its hardware and data volume read, and the cluster healthy; with the kit, until
// every quorum queue has its members, one on each voting node from three on. With o.out it writes the host name of
// the leader's node there.
func (c *client) waitCluster(ctx context.Context, o options, k *recovery.Kit, db database) error {
	step("wait for the cluster")
	var st clusterState
	last := ""
	err := waitUntil(ctx, clusterWaitTimeout, func() error {
		err := c.settled(ctx, o, &st, k, db)
		if err != nil && err.Error() != last {
			fmt.Printf("drive: waiting: %v\n", err)
			last = err.Error()
		}
		return err
	})
	if err != nil {
		return err
	}
	for _, n := range st.Nodes {
		fmt.Printf("drive: %s %s talos %s kubernetes %s cpus %d memory %d MiB data volume %d MiB\n", n.HostName, n.Role,
			n.Talos, n.Kubernetes, n.CPUs, n.MemoryBytes>>20, n.DataVolume.SizeBytes>>20)
	}
	fmt.Printf("drive: %d nodes ready; address holder %s, leader %s, database primary %s\n", len(st.Nodes), st.Holder,
		st.Leader, st.DatabasePrimary)
	if o.out == "" {
		return nil
	}
	return os.WriteFile(o.out, []byte(st.Leader+"\n"), 0o600)
}

// settled reads the cluster into st and checks it is settled and, with the kit, its quorum queues.
func (c *client) settled(ctx context.Context, o options, st *clusterState, k *recovery.Kit, db database) error {
	if err := c.call(ctx, http.MethodGet, clusterPath, nil, st); err != nil {
		c.reconnect(ctx, o, err)
		return err
	}
	if err := clusterSettled(*st, o.nodeCount); err != nil {
		return err
	}
	if k == nil {
		return nil
	}
	deps, sts, err := db.workloads(ctx, k.Kubeconfig)
	if err != nil {
		return err
	}
	if err := workloadsRolledOut(deps, sts); err != nil {
		return err
	}
	queues, err := db.listQueues(ctx, k.Kubeconfig)
	if err != nil {
		return err
	}
	ilm, err := c.ilmVersion(ctx)
	if err != nil {
		return err
	}
	return quorumMembership(queues, queueMembers(*st), ilm)
}

// ilmVersion is the version of ILM the platform runs, as the appliance's status reports it.
func (c *client) ilmVersion(ctx context.Context) (string, error) {
	var st struct{ Versions struct{ ILM string } }
	if err := c.call(ctx, http.MethodGet, "/appliance/api/v1/status", nil, &st); err != nil {
		return "", err
	}
	return st.Versions.ILM, nil
}

// queueMembers is how many members each quorum queue has on the cluster st: one on each voting node from three voting
// nodes on, else the broker's only one.
func queueMembers(st clusterState) int {
	voting := 0
	for _, n := range st.Nodes {
		if n.Role == "voting" {
			voting++
		}
	}
	if voting < votingNodes {
		return 1
	}
	return votingNodes
}

// clusterSettled checks that st has want nodes, all ready and caught up, and is healthy, or has two voting nodes as its
// only problem.
func clusterSettled(st clusterState, want int) error {
	if len(st.Nodes) != want {
		return fmt.Errorf("the cluster has %d node(s), want %d", len(st.Nodes), want)
	}
	for _, n := range st.Nodes {
		switch {
		case !n.Ready || n.Role == "voting" && !n.EtcdHealthy:
			return fmt.Errorf("%s is not ready (ready %t, etcd healthy %t)", n.HostName, n.Ready, n.EtcdHealthy)
		case n.CopyBehind || n.ConfigPending:
			return fmt.Errorf("%s is behind (copies %t, configuration %t)", n.HostName, n.CopyBehind, n.ConfigPending)
		case n.CPUs == 0 || n.MemoryBytes == 0 || n.DataVolume == nil || n.Talos == "" || n.Kubernetes == "":
			return fmt.Errorf("the manager has not read the hardware, versions and data volume of %s", n.HostName)
		}
	}
	if st.Health == nil || st.Health.Status != conditionTrue && st.Health.Reason != reasonTwoVotingNodes {
		return errors.New("the cluster is not healthy")
	}
	return nil
}

// workloadsRolledOut checks that every Deployment and StatefulSet observed its latest generation and runs it on all
// its replicas, ready: a rollout after the sizing is still part of growing.
func workloadsRolledOut(deps []appsv1.Deployment, sts []appsv1.StatefulSet) error {
	for _, d := range deps {
		want, st := ptr.Deref(d.Spec.Replicas, 1), d.Status
		if st.ObservedGeneration < d.Generation || st.Replicas != want || st.UpdatedReplicas != want ||
			st.AvailableReplicas != want {
			return fmt.Errorf("deployment %s rolls out (%d of %d updated, %d available, %d running)", d.Name,
				st.UpdatedReplicas, want, st.AvailableReplicas, st.Replicas)
		}
	}
	for _, s := range sts {
		want, st := ptr.Deref(s.Spec.Replicas, 1), s.Status
		if st.ObservedGeneration < s.Generation || st.UpdatedReplicas != want || st.ReadyReplicas != want ||
			st.CurrentRevision != st.UpdateRevision {
			return fmt.Errorf("statefulset %s rolls out (%d of %d updated, %d ready)", s.Name, st.UpdatedReplicas,
				want, st.ReadyReplicas)
		}
	}
	return nil
}

// quorumQueuesFrom is the first ILM version that declares quorum queues.
var quorumQueuesFrom = semver.MustParse("2.21.0")

// quorumMembership checks that there are queues and every quorum queue has want members. ILM 2.20.0 and older declare
// classic queues, which live on one member; they are skipped with a line each. ILM version ilm and later must declare
// a quorum queue.
func quorumMembership(queues []queue, want int, ilm string) error {
	if len(queues) == 0 {
		return errors.New("RabbitMQ lists no queue")
	}
	v, err := semver.NewVersion(ilm)
	if err != nil {
		return fmt.Errorf("the platform reports ILM version %q: %w", ilm, err)
	}
	if !v.LessThan(quorumQueuesFrom) && !slices.ContainsFunc(queues, func(q queue) bool { return q.Type == "quorum" }) {
		return fmt.Errorf("RabbitMQ lists no quorum queue, though ILM %s declares them", ilm)
	}
	for _, q := range queues {
		if q.Type == "quorum" && q.Members != want {
			return fmt.Errorf("quorum queue %s %s has %d member(s), want %d", q.VHost, q.Name, q.Members, want)
		}
	}
	for _, q := range queues {
		if q.Type != "quorum" {
			fmt.Printf("drive: queue %s %s is %s, not a quorum queue; its members are not checked\n", q.VHost, q.Name, q.Type)
			continue
		}
		fmt.Printf("drive: quorum queue %s %s has %d members\n", q.VHost, q.Name, q.Members)
	}
	return nil
}

// nodeAction starts the action o.action on the node o.name, retrying while Kubernetes still counts the node as up,
// and waits until the action is done, printing its steps.
func (c *client) nodeAction(ctx context.Context, o options) error {
	step(o.action + " " + o.name)
	path := nodesPath + "/" + url.PathEscape(o.name) + "/" + o.action
	var refused error
	err := waitUntil(ctx, nodeUpTimeout, func() error {
		err := c.call(ctx, http.MethodPost, path, map[string]bool{"confirm": true}, nil)
		var apiErr *apiError
		if errors.As(err, &apiErr) && apiErr.Code != "node_up" {
			refused = err
			return nil
		}
		return err
	})
	if refused != nil {
		return refused
	}
	if err != nil {
		return err
	}
	return c.waitAction(ctx, o)
}

// waitAction waits until the action o.action on the node o.name is done, printing each step.
func (c *client) waitAction(ctx context.Context, o options) error {
	var failed *failure
	last := ""
	err := waitUntil(ctx, actionTimeout, func() error {
		var st clusterState
		if err := c.call(ctx, http.MethodGet, clusterPath, nil, &st); err != nil {
			c.reconnect(ctx, o, err)
			return err
		}
		a := st.Action
		if a == nil || a.Action != o.action || a.Node != o.name {
			return errors.New("the action is not recorded yet")
		}
		if a.Step != last {
			fmt.Printf("drive: %s %s step %s\n", a.Action, a.Node, a.Step)
			last = a.Step
		}
		switch {
		case a.Failure != "":
			failed = &failure{fmt.Errorf("the %s of %s failed at %s: %s", a.Action, a.Node, a.Step, a.Failure)}
			return nil
		case a.Step != stepDone:
			return fmt.Errorf("the %s is at %s", a.Action, a.Step)
		}
		return nil
	})
	if failed != nil {
		return failed
	}
	if err != nil {
		return err
	}
	fmt.Printf("drive: %s of %s done\n", o.action, o.name)
	return nil
}

// waitEncryption waits until the cluster reports the volumes of the node o.name protected as o.encryption.
func (c *client) waitEncryption(ctx context.Context, o options) error {
	step("encryption of " + o.name)
	err := waitUntil(ctx, encryptionTimeout, func() error {
		var st clusterState
		if err := c.call(ctx, http.MethodGet, clusterPath, nil, &st); err != nil {
			c.reconnect(ctx, o, err)
			return err
		}
		return nodeEncryption(st, o.name, o.encryption)
	})
	if err != nil {
		return err
	}
	fmt.Printf("drive: %s encryption %s\n", o.name, o.encryption)
	return nil
}

// nodeEncryption checks that st reports the volumes of the node host protected as want.
func nodeEncryption(st clusterState, host, want string) error {
	i := slices.IndexFunc(st.Nodes, func(n clusterNode) bool { return n.HostName == host })
	switch {
	case i < 0:
		return fmt.Errorf("the cluster has no node %s", host)
	case st.Nodes[i].Encryption != want:
		return fmt.Errorf("%s reports encryption %q, want %q", host, st.Nodes[i].Encryption, want)
	}
	return nil
}

// waitSecureBoot waits until the cluster reports Secure Boot enabled on the node o.name, or on every node without
// --name. A node that reports it disabled fails at once; one that reports it unknown is read again.
func (c *client) waitSecureBoot(ctx context.Context, o options) error {
	step("secure boot of " + cmp.Or(o.name, "every node"))
	var disabled error
	err := waitUntil(ctx, secureBootTimeout, func() error {
		var st clusterState
		if err := c.call(ctx, http.MethodGet, clusterPath, nil, &st); err != nil {
			c.reconnect(ctx, o, err)
			return err
		}
		err := nodesSecureBoot(st, o.name)
		if errors.Is(err, errSecureBootDisabled) {
			disabled = err
			return nil
		}
		return err
	})
	if err = cmp.Or(disabled, err); err != nil {
		return err
	}
	fmt.Printf("drive: %s secure boot %s\n", cmp.Or(o.name, "every node"), secureboot.Enabled)
	return nil
}

var errSecureBootDisabled = errors.New("secure boot is disabled")

// nodesSecureBoot checks that st reports Secure Boot enabled on the node host, or on every node when host is empty.
func nodesSecureBoot(st clusterState, host string) error {
	nodes := st.Nodes
	if host != "" {
		i := slices.IndexFunc(nodes, func(n clusterNode) bool { return n.HostName == host })
		if i < 0 {
			return fmt.Errorf("the cluster has no node %s", host)
		}
		nodes = nodes[i : i+1]
	}
	if len(nodes) == 0 {
		return errors.New("the cluster reports no node")
	}
	// A disabled node fails the wait even while another one is still unknown.
	for _, n := range nodes {
		if n.SecureBoot == secureboot.Disabled {
			return fmt.Errorf("%s: %w", n.HostName, errSecureBootDisabled)
		}
	}
	for _, n := range nodes {
		if n.SecureBoot != secureboot.Enabled {
			return fmt.Errorf("%s reports secure boot %q, want %q", n.HostName, n.SecureBoot, secureboot.Enabled)
		}
	}
	return nil
}

// proxyThroughEach runs a web server pod on the node o.name and fetches its page through the API server at each of
// o.vias, which reaches the pod network of that node from the host network of its own.
func proxyThroughEach(ctx context.Context, o options, kubeconfig []byte) error {
	cs, err := o.forwardedTo(o.vias[0]).clientset(kubeconfig)
	if err != nil {
		return err
	}
	step("run a web server pod on " + o.name)
	// The namespace is this run's own: one left by another run is neither used nor deleted.
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: proxyNamespace}}
	if _, err := cs.CoreV1().Namespaces().Create(ctx, ns, metav1.CreateOptions{}); err != nil {
		return fmt.Errorf("create namespace %s: %w", proxyNamespace, err)
	}
	defer func() {
		if err := cs.CoreV1().Namespaces().Delete(context.WithoutCancel(ctx), proxyNamespace, metav1.DeleteOptions{}); err != nil {
			fmt.Printf("drive: could not delete namespace %s: %v\n", proxyNamespace, err)
		}
	}()
	if err := startProxyPod(ctx, cs, o.name); err != nil {
		return err
	}
	for _, via := range o.vias {
		through, err := o.forwardedTo(via).clientset(kubeconfig)
		if err != nil {
			return err
		}
		var page []byte
		err = waitUntil(ctx, proxyTimeout, func() error {
			page, err = through.CoreV1().Pods(proxyNamespace).ProxyGet("http", proxyName, strconv.Itoa(proxyPort), "/", nil).DoRaw(ctx)
			return err
		})
		if err != nil {
			return fmt.Errorf("reach the pod on %s through the API server at %s: %w", o.name, via, err)
		}
		if got := strings.TrimSpace(string(page)); got != proxyPage {
			return fmt.Errorf("the pod on %s answered %q through the API server at %s, want %q", o.name, got, via, proxyPage)
		}
		fmt.Printf("drive: the API server at %s reaches the pod on %s\n", via, o.name)
	}
	return nil
}

// startProxyPod creates the web server pod on the Kubernetes node of host in proxyNamespace and waits until it is
// ready.
func startProxyPod(ctx context.Context, cs kubernetes.Interface, host string) error {
	nodes, err := cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list the nodes: %w", err)
	}
	node := nodeOf(nodes.Items, host)
	if node == "" {
		return fmt.Errorf("no node is named for %s", host)
	}
	pod, err := proxyPod(node)
	if err != nil {
		return err
	}
	if _, err := cs.CoreV1().Pods(proxyNamespace).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		return fmt.Errorf("create pod %s: %w", proxyName, err)
	}
	return waitUntil(ctx, proxyTimeout, func() error {
		p, err := cs.CoreV1().Pods(proxyNamespace).Get(ctx, proxyName, metav1.GetOptions{})
		switch {
		case err != nil:
			return err
		case !podReady(p):
			return fmt.Errorf("pod %s is %s", proxyName, p.Status.Phase)
		}
		return nil
	})
}

// proxyPod is a pod pinned to node that serves proxyPage on proxyPort from the image the release pins, under the
// restricted Pod Security profile and without a service account token.
func proxyPod(node string) (*corev1.Pod, error) {
	rel, err := release.Parse(appliance.ReleaseManifest, "release.yaml")
	if err != nil {
		return nil, err
	}
	image, err := rel.PinnedImage(proxyImage)
	if err != nil {
		return nil, err
	}
	script := fmt.Sprintf("mkdir -p /tmp/www && echo %s >/tmp/www/index.html && exec httpd -f -p %d -h /tmp/www", proxyPage, proxyPort)
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: proxyName, Namespace: proxyNamespace},
		Spec: corev1.PodSpec{
			NodeName:                     node,
			AutomountServiceAccountToken: ptr.To(false),
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot: ptr.To(true), RunAsUser: ptr.To[int64](65534),
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			Containers: []corev1.Container{{
				Name: "web", Image: image, ImagePullPolicy: corev1.PullIfNotPresent,
				Command: []string{"sh", "-c", script},
				Ports:   []corev1.ContainerPort{{ContainerPort: proxyPort}},
				ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{
					TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(proxyPort)},
				}},
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: ptr.To(false),
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				},
			}},
		},
	}, nil
}

// podReady reports whether p is ready and not deleting.
func podReady(p *corev1.Pod) bool {
	return p.DeletionTimestamp == nil && slices.ContainsFunc(p.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	})
}

// switchPrimary switches the PostgreSQL primary over to the node of o.to, or else of the node that holds the console
// address, waits until it is the primary with every instance ready and writes that node's host name and the roles it
// holds, one line each, to o.out.
func (c *client) switchPrimary(ctx context.Context, o options, k recovery.Kit, db database) error {
	var st clusterState
	if err := c.call(ctx, http.MethodGet, clusterPath, nil, &st); err != nil {
		return err
	}
	host := o.to
	if host == "" {
		if st.ConsoleHolder == "" {
			return errors.New("no node holds the console address")
		}
		host = st.ConsoleHolder
	}
	step("switch the database primary over to " + host)
	instance, err := db.switchover(ctx, k.Kubeconfig, host)
	if err != nil {
		return err
	}
	if err := waitUntil(ctx, switchoverTimeout, func() error { return db.primaryOn(ctx, k.Kubeconfig, instance) }); err != nil {
		return err
	}
	fmt.Printf("drive: primary %s on %s\n", instance, host)
	held := roles(st, host)
	fmt.Printf("drive: lose %s: %s\n", host, held)
	if o.out == "" {
		return nil
	}
	return os.WriteFile(o.out, []byte(host+"\n"+held+"\n"), 0o600)
}

// roles names whether host holds the console address, the cluster address and the manager leadership in st; it holds
// the database primary once switchPrimary is done.
func roles(st clusterState, host string) string {
	yes := func(b bool) string {
		if b {
			return "yes"
		}
		return "no"
	}
	return fmt.Sprintf("console address %s, cluster address %s, manager leader %s, database primary yes",
		yes(st.ConsoleHolder == host), yes(st.Holder == host), yes(st.Leader == host))
}

func (f forwarded) workloads(ctx context.Context, kubeconfig []byte) ([]appsv1.Deployment, []appsv1.StatefulSet, error) {
	cs, err := f.clientset(kubeconfig)
	if err != nil {
		return nil, nil, err
	}
	deps, err := cs.AppsV1().Deployments(dbNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, nil, fmt.Errorf("list the ILM's Deployments: %w", err)
	}
	sts, err := cs.AppsV1().StatefulSets(dbNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, nil, fmt.Errorf("list the ILM's StatefulSets: %w", err)
	}
	return deps.Items, sts.Items, nil
}

func (f forwarded) listQueues(ctx context.Context, kubeconfig []byte) ([]queue, error) {
	cfg, cs, pod, err := f.messagingPod(ctx, kubeconfig)
	if err != nil {
		return nil, err
	}
	var vhosts []struct{ Name string }
	if err := execJSON(ctx, cfg, cs, pod, &vhosts, "rabbitmqctl", "list_vhosts", "name", rabbitFormatter, "json", rabbitQuiet); err != nil {
		return nil, err
	}
	var queues []queue
	for _, v := range vhosts {
		var list []struct{ Name, Type string }
		if err := execJSON(ctx, cfg, cs, pod, &list, "rabbitmqctl", "list_queues", "--vhost", v.Name, "name", "type",
			rabbitFormatter, "json", rabbitQuiet); err != nil {
			return nil, err
		}
		for _, q := range list {
			entry := queue{VHost: v.Name, Name: q.Name, Type: q.Type}
			if q.Type == "quorum" {
				var members []json.RawMessage
				if err := execJSON(ctx, cfg, cs, pod, &members, "rabbitmq-queues", "quorum_status", q.Name, "--vhost",
					v.Name, rabbitFormatter, "json", rabbitQuiet); err != nil {
					return nil, err
				}
				entry.Members = len(members)
			}
			queues = append(queues, entry)
		}
	}
	return queues, nil
}

// messagingPod returns a ready RabbitMQ pod with the client configuration that reaches it.
func (f forwarded) messagingPod(ctx context.Context, kubeconfig []byte) (*rest.Config, kubernetes.Interface, string, error) {
	cfg, err := f.restConfig(kubeconfig)
	if err != nil {
		return nil, nil, "", err
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, nil, "", errors.New("not a usable kubeconfig")
	}
	pods, err := cs.CoreV1().Pods(dbNamespace).List(ctx, metav1.ListOptions{LabelSelector: messagingLabel})
	if err != nil {
		return nil, nil, "", fmt.Errorf("list the RabbitMQ pods: %w", err)
	}
	for _, p := range pods.Items {
		if podReady(&p) {
			return cfg, cs, p.Name, nil
		}
	}
	return nil, nil, "", errors.New("no RabbitMQ pod is ready")
}

// execJSON runs command in the RabbitMQ container of pod and decodes its JSON output into out.
func execJSON(ctx context.Context, cfg *rest.Config, cs kubernetes.Interface, pod string, out any, command ...string) error {
	req := cs.CoreV1().RESTClient().Post().Resource("pods").Namespace(dbNamespace).Name(pod).SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{Container: rabbitmqName, Command: command, Stdout: true, Stderr: true},
			scheme.ParameterCodec)
	exec, err := remotecommand.NewSPDYExecutor(cfg, http.MethodPost, req.URL())
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, execTimeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	if err := exec.StreamWithContext(ctx, remotecommand.StreamOptions{Stdout: &stdout, Stderr: &stderr}); err != nil {
		return fmt.Errorf("%s in pod %s: %w: %s", strings.Join(command[:2], " "), pod, err, strings.TrimSpace(stderr.String()))
	}
	if err := json.Unmarshal(stdout.Bytes(), out); err != nil {
		return fmt.Errorf("%s in pod %s: decode the output: %w", strings.Join(command[:2], " "), pod, err)
	}
	return nil
}

func (f forwarded) switchover(ctx context.Context, kubeconfig []byte, host string) (string, error) {
	cfg, err := f.restConfig(kubeconfig)
	if err != nil {
		return "", err
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return "", errors.New("not a usable kubeconfig")
	}
	nodes, err := cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", fmt.Errorf("list the nodes: %w", err)
	}
	node := nodeOf(nodes.Items, host)
	if node == "" {
		return "", fmt.Errorf("no node is named for %s", host)
	}
	pods, err := cs.CoreV1().Pods(dbNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: "cnpg.io/cluster=" + dbCluster + ",cnpg.io/podRole=instance", FieldSelector: "spec.nodeName=" + node,
	})
	if err != nil {
		return "", fmt.Errorf("list the PostgreSQL instances: %w", err)
	}
	if len(pods.Items) != 1 {
		return "", fmt.Errorf("node %s runs %d PostgreSQL instance(s), want 1", node, len(pods.Items))
	}
	instance := pods.Items[0].Name
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return "", errors.New("not a usable kubeconfig")
	}
	db := dyn.Resource(cnpgClusters).Namespace(dbNamespace)
	current, err := db.Get(ctx, dbCluster, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("read the PostgreSQL cluster: %w", err)
	}
	patch, err := platform.SwitchoverPatch(current.Object, instance, time.Now())
	switch {
	case err != nil:
		return "", err
	case patch == nil:
		return instance, nil
	}
	if _, err := db.Patch(ctx, dbCluster, types.MergePatchType, patch, metav1.PatchOptions{}, "status"); err != nil {
		return "", fmt.Errorf("start the switchover: %w", err)
	}
	return instance, nil
}

func (f forwarded) primaryOn(ctx context.Context, kubeconfig []byte, instance string) error {
	cfg, err := f.restConfig(kubeconfig)
	if err != nil {
		return err
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return errors.New("not a usable kubeconfig")
	}
	db, err := dyn.Resource(cnpgClusters).Namespace(dbNamespace).Get(ctx, dbCluster, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read the PostgreSQL cluster: %w", err)
	}
	primary, _, _ := unstructured.NestedString(db.Object, "status", "currentPrimary")
	ready, _, _ := unstructured.NestedInt64(db.Object, "status", "readyInstances")
	instances, _, _ := unstructured.NestedInt64(db.Object, "spec", "instances")
	if primary != instance || ready != instances {
		return fmt.Errorf("the primary is %s with %d of %d instances ready", primary, ready, instances)
	}
	return nil
}

// nodeOf is the name of the Kubernetes node of host: its full name or its first label.
func nodeOf(nodes []corev1.Node, host string) string {
	label, _, _ := strings.Cut(host, ".")
	for _, name := range []string{host, label} {
		for _, n := range nodes {
			if n.Name == name {
				return n.Name
			}
		}
	}
	return ""
}
