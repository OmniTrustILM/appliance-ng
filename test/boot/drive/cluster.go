package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/utils/ptr"

	"github.com/OmniTrustILM/appliance-ng/internal/recovery"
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
	// The ILM's PostgreSQL cluster and RabbitMQ pods.
	dbNamespace    = "ilm"
	dbCluster      = "ilm-db"
	messagingLabel = "app.kubernetes.io/name=ilm-messaging"
	rabbitmqName   = "rabbitmq"
	// execTimeout bounds one command in a RabbitMQ pod.
	execTimeout = time.Minute
	// votingNodes is how many members every quorum queue has once the cluster has three voting nodes.
	votingNodes = 3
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

// clusterCommand runs drive cluster address|add|wait|primary.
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
	db := forwarded{o.kubeAddr, o.apid}
	switch o.action {
	case "address":
		return c.setAddress(ctx, o)
	case "add":
		return c.addNodes(ctx, o)
	case "wait":
		return c.waitCluster(ctx, o, k, db)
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
	Health                                         *condition
}

type clusterNode struct {
	HostName, Role, Talos, Kubernetes string
	Ready, EtcdHealthy                bool
	CopyBehind, ConfigPending         bool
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
// every quorum queue has a member on every voting node.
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
	return nil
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
	return quorumMembership(queues, votingNodes)
}

// clusterSettled checks that st has want nodes, all ready and caught up, and is healthy.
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
	if st.Health == nil || st.Health.Status != conditionTrue {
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

// quorumMembership checks that there are queues and every one is a quorum queue with want members.
func quorumMembership(queues []queue, want int) error {
	if len(queues) == 0 {
		return errors.New("RabbitMQ lists no queue")
	}
	for _, q := range queues {
		if q.Type != "quorum" {
			return fmt.Errorf("queue %s %s is %s, want a quorum queue", q.VHost, q.Name, q.Type)
		}
		if q.Members != want {
			return fmt.Errorf("quorum queue %s %s has %d member(s), want %d", q.VHost, q.Name, q.Members, want)
		}
	}
	for _, q := range queues {
		fmt.Printf("drive: quorum queue %s %s has %d members\n", q.VHost, q.Name, q.Members)
	}
	return nil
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
		ready := slices.ContainsFunc(p.Status.Conditions, func(c corev1.PodCondition) bool {
			return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
		})
		if ready && p.DeletionTimestamp == nil {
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
	patch, err := switchoverPatch(current.Object, instance, time.Now())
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

// switchoverPatch is the status patch that makes instance the target primary of the PostgreSQL cluster db at now, as
// the cnpg plugin's promote writes it, or nil when instance is the primary already. It refuses a cluster whose
// instances are not all ready.
func switchoverPatch(db map[string]any, instance string, now time.Time) ([]byte, error) {
	current, _, _ := unstructured.NestedString(db, "status", "currentPrimary")
	target, _, _ := unstructured.NestedString(db, "status", "targetPrimary")
	if current == instance && target == instance {
		return nil, nil
	}
	ready, _, _ := unstructured.NestedInt64(db, "status", "readyInstances")
	instances, _, _ := unstructured.NestedInt64(db, "spec", "instances")
	if instances == 0 || ready != instances {
		return nil, fmt.Errorf("the PostgreSQL cluster has %d of %d instances ready; no switchover", ready, instances)
	}
	return json.Marshal(map[string]any{"status": map[string]any{
		"targetPrimary": instance, "targetPrimaryTimestamp": now.Format(metav1.RFC3339Micro),
		"phase": "Switchover in progress", "phaseReason": "Switching over to " + instance,
	}})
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
