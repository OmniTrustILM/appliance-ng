package cluster

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/kube"
	"github.com/OmniTrustILM/appliance-ng/internal/nodeconfig"
	"github.com/OmniTrustILM/appliance-ng/internal/peer"
)

// AddressName names the Cilium IP pool and announcement policy of the virtual and the console address, the
// Services on them, and the sharing key of the two Services that share the virtual address.
const AddressName = "appliance-cluster-address"

const (
	// addressLabel marks the Services the pool and the policy select.
	addressLabel = "appliance.otilm.com/cluster-address"
	// apiServerNamespace holds the API servers' Service, the Cilium agents and Cilium's announcement Leases.
	apiServerNamespace = "kube-system"
	apiServerPort      = "6443"
	consolePort        = "8443"
	// controlPlaneLabel marks the voting nodes, which announce the address.
	controlPlaneLabel = "node-role.kubernetes.io/control-plane"
)

// announcementLease is the name of the Lease Cilium takes to announce the Service AddressName in namespace.
func announcementLease(namespace string) string {
	return "cilium-l2announce-" + namespace + "-" + AddressName
}

// addressService is a Service on the virtual or the console address.
type addressService struct {
	namespace string
	selector  map[string]string
	ports     []corev1.ServicePort
	// local keeps traffic on the announcing node's own backend, on an address of the Service's own: Cilium shares an
	// address between local Services only when they select the same pods.
	local bool
}

// sharedServices share the virtual address: ILM's edge on 80 and 443 and the static API server pods on 6443.
var sharedServices = []addressService{
	{
		namespace: "traefik",
		selector:  map[string]string{"app.kubernetes.io/name": "traefik", "app.kubernetes.io/instance": "traefik-traefik"},
		ports: []corev1.ServicePort{
			{Name: "web", Port: 80, TargetPort: intstr.FromString("web"), Protocol: corev1.ProtocolTCP},
			{Name: "websecure", Port: 443, TargetPort: intstr.FromString("websecure"), Protocol: corev1.ProtocolTCP},
		},
	},
	{
		namespace: apiServerNamespace,
		selector:  map[string]string{"component": "kube-apiserver", "tier": "control-plane"},
		ports:     []corev1.ServicePort{{Name: "https", Port: 6443, TargetPort: intstr.FromInt32(6443), Protocol: corev1.ProtocolTCP}},
	},
}

// consoleService is the managers' console on 8443 at the console address, so that a lost node's manager is never
// its backend.
var consoleService = addressService{
	namespace: kube.SystemNamespace,
	selector:  map[string]string{"app.kubernetes.io/name": "appliance-manager"},
	ports:     []corev1.ServicePort{{Name: "console", Port: 8443, TargetPort: intstr.FromInt32(8443), Protocol: corev1.ProtocolTCP}},
	local:     true,
}

// Cilium's kinds of the pool and the policy, at the versions Cilium serves.
var (
	ipPoolKind = metav1.TypeMeta{APIVersion: "cilium.io/v2", Kind: "CiliumLoadBalancerIPPool"}
	policyKind = metav1.TypeMeta{APIVersion: "cilium.io/v2alpha1", Kind: "CiliumL2AnnouncementPolicy"}
)

// announce creates the Cilium objects of a virtual address and its console address, which make the voting nodes
// announce them on their segment links, or removes them for an external name.
func (j *Addresses) announce(ctx context.Context, a *v1alpha1.Appliance, address v1alpha1.ClusterAddress) error {
	if address.Virtual == "" {
		if err := j.removeAnnouncement(ctx); err != nil {
			return err
		}
		return j.observeHolder(ctx)
	}
	if address.Console == "" {
		return &Error{Reason: ReasonNoConsoleAddress, Console: true}
	}
	segments, err := j.segments(ctx, a)
	if err != nil {
		return err
	}
	links := make([]any, 0, len(segments))
	for _, s := range segments {
		if link := "^" + regexp.QuoteMeta(s.link) + "$"; !slices.Contains(links, any(link)) {
			links = append(links, link)
		}
	}
	selector := map[string]any{"matchLabels": map[string]any{addressLabel: "true"}}
	blocks := []any{
		map[string]any{"start": address.Virtual, "stop": address.Virtual},
		map[string]any{"start": address.Console, "stop": address.Console},
	}
	objects := []*unstructured.Unstructured{
		object(ipPoolKind, "", map[string]any{"blocks": blocks, "serviceSelector": selector}),
		object(policyKind, "", map[string]any{
			"serviceSelector": selector,
			"nodeSelector":    map[string]any{"matchExpressions": []any{map[string]any{"key": controlPlaneLabel, "operator": "Exists"}}},
			"interfaces":      links,
			"loadBalancerIPs": true,
			"externalIPs":     false,
		}),
	}
	services, err := addressServices(address)
	if err != nil {
		return err
	}
	if err := j.dropStale(ctx, services); err != nil {
		return err
	}
	for _, u := range append(objects, services...) {
		if err := j.deps.Client.Apply(ctx, client.ApplyConfigurationFromUnstructured(u), client.FieldOwner(kube.ManagerFieldManager), client.ForceOwnership); err != nil {
			return fmt.Errorf("apply %s %s: %w", u.GetKind(), client.ObjectKeyFromObject(u), err)
		}
	}
	j.deps.Log.Info("cluster address announced", "address", address.Virtual, "console", address.Console, "links", links)
	return nil
}

// addressServices returns the Services of address: the shared ones on the virtual address and the console's on the
// console address.
func addressServices(address v1alpha1.ClusterAddress) ([]*unstructured.Unstructured, error) {
	var out []*unstructured.Unstructured
	for _, s := range sharedServices {
		svc, err := s.object(address.Virtual)
		if err != nil {
			return nil, err
		}
		out = append(out, svc)
	}
	svc, err := consoleService.object(address.Console)
	if err != nil {
		return nil, err
	}
	return append(out, svc), nil
}

// lbAnnotations are the annotations that tie a Service to its address and the Services it shares it with.
var lbAnnotations = []string{"lbipam.cilium.io/ips", "lbipam.cilium.io/sharing-key", "lbipam.cilium.io/sharing-cross-namespace"}

// dropStale deletes each Service of wanted that runs on another address or sharing than wanted, such as a console
// Service left sharing the virtual address, so that it never holds an address or a sharing key the apply drops.
func (j *Addresses) dropStale(ctx context.Context, wanted []*unstructured.Unstructured) error {
	for _, u := range wanted {
		svc := &corev1.Service{}
		err := j.deps.Client.Get(ctx, client.ObjectKeyFromObject(u), svc)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read Service %s: %w", client.ObjectKeyFromObject(u), err)
		}
		if slices.ContainsFunc(lbAnnotations, func(k string) bool { return svc.Annotations[k] != u.GetAnnotations()[k] }) {
			j.deps.Log.Info("replacing a Service on another address", "service", client.ObjectKeyFromObject(u), "ips", svc.Annotations[lbAnnotations[0]])
			if err := j.deps.Client.Delete(ctx, svc); client.IgnoreNotFound(err) != nil {
				return fmt.Errorf("delete Service %s: %w", client.ObjectKeyFromObject(u), err)
			}
		}
	}
	return nil
}

// Reannounce applies the announcement of the virtual address again, so that its interfaces follow the voting nodes'
// links; without a virtual address it does nothing.
func (j *Addresses) Reannounce(ctx context.Context) error {
	a, err := j.appliance(ctx)
	if err != nil || a.Spec.Cluster.Address.Virtual == "" {
		return err
	}
	return j.announce(ctx, a, a.Spec.Cluster.Address)
}

// removeAnnouncement deletes the Cilium objects and the Services of a virtual and a console address.
func (j *Addresses) removeAnnouncement(ctx context.Context) error {
	objects := []client.Object{object(ipPoolKind, "", nil), object(policyKind, "", nil)}
	for _, s := range append(slices.Clone(sharedServices), consoleService) {
		objects = append(objects, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: s.namespace, Name: AddressName}})
	}
	for _, obj := range objects {
		// A kind Cilium's operator has not registered yet holds no object.
		if err := j.deps.Client.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
			return fmt.Errorf("delete %T %s: %w", obj, client.ObjectKeyFromObject(obj), err)
		}
	}
	return nil
}

// object is the object AddressName of kind in namespace with spec.
func object(kind metav1.TypeMeta, namespace string, spec map[string]any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{}}
	u.SetAPIVersion(kind.APIVersion)
	u.SetKind(kind.Kind)
	u.SetNamespace(namespace)
	u.SetName(AddressName)
	if spec != nil {
		u.Object["spec"] = spec
	}
	return u
}

// object returns s as a LoadBalancer Service on address. No node port is opened. A shared Service shares the
// address with the other shared Services across namespaces; Cilium shares it only between Services of one policy. A
// local Service leaves healthCheckNodePort unset, so that Kubernetes allocates it and the apply never takes it over.
func (s addressService) object(address string) (*unstructured.Unstructured, error) {
	noNodePorts := false
	annotations := map[string]string{"lbipam.cilium.io/ips": address}
	policy := corev1.ServiceExternalTrafficPolicyLocal
	if !s.local {
		policy = corev1.ServiceExternalTrafficPolicyCluster
		annotations["lbipam.cilium.io/sharing-key"] = AddressName
		annotations["lbipam.cilium.io/sharing-cross-namespace"] = "*"
	}
	svc := &corev1.Service{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: s.namespace, Name: AddressName, Labels: map[string]string{addressLabel: "true"}, Annotations: annotations,
		},
		Spec: corev1.ServiceSpec{
			Type: corev1.ServiceTypeLoadBalancer, AllocateLoadBalancerNodePorts: &noNodePorts,
			ExternalTrafficPolicy: policy, Selector: s.selector, Ports: s.ports,
		},
	}
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(svc)
	if err != nil {
		return nil, fmt.Errorf("encode Service %s/%s: %w", s.namespace, AddressName, err)
	}
	u := &unstructured.Unstructured{Object: content}
	unstructured.RemoveNestedField(u.Object, "metadata", "creationTimestamp")
	unstructured.RemoveNestedField(u.Object, "status")
	return u, nil
}

// segment is the link of a voting node that holds its address, with the address and its prefix length.
type segment struct {
	link   string
	prefix netip.Prefix
}

// segments returns the segment of every voting node of a, as its Talos API reports it.
func (j *Addresses) segments(ctx context.Context, a *v1alpha1.Appliance) ([]segment, error) {
	voters, err := peer.VotingNodes(ctx, j.deps.Client, a)
	if err != nil {
		return nil, err
	}
	nodes, err := j.deps.Nodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("reach the Talos API: %w", err)
	}
	out := make([]segment, 0, len(voters))
	for _, v := range voters {
		nw, err := nodes.Node(v.NodeName).Network(ctx, v.Address)
		if err != nil {
			return nil, fmt.Errorf("read the network of node %s: %w", v.NodeName, err)
		}
		if nw.Link == "" {
			return nil, fmt.Errorf("node %s holds no link with its address %s", v.NodeName, v.Address)
		}
		out = append(out, segment{link: nw.Link, prefix: nw.Address})
	}
	return out, nil
}

// checkAddresses refuses a virtual address without a console address, a virtual or console address that
// checkSegment refuses, and a console address that is the virtual one; a refusal of the console address is marked as
// such.
func (j *Addresses) checkAddresses(ctx context.Context, a *v1alpha1.Appliance, address v1alpha1.ClusterAddress) error {
	switch {
	case address.Virtual == "":
		return nil
	case address.Console == "":
		return &Error{Reason: ReasonNoConsoleAddress, Console: true}
	case address.Console == address.Virtual:
		return &Error{Reason: ReasonAddressTaken, Console: true}
	}
	if err := j.checkSegment(ctx, a, address.Virtual); err != nil {
		return err
	}
	err := j.checkSegment(ctx, a, address.Console)
	var e *Error
	if errors.As(err, &e) {
		e.Console = true
	}
	return err
}

// checkSegment refuses a virtual address that is a node's own address, static or that of a live Kubernetes node, or
// not a host address of every voting node's segment.
func (j *Addresses) checkSegment(ctx context.Context, a *v1alpha1.Appliance, virtual string) error {
	addr, err := netip.ParseAddr(virtual)
	if err != nil {
		return &Error{Reason: ReasonNotInSegment, err: err}
	}
	live := &corev1.NodeList{}
	if err := j.deps.Client.List(ctx, live); err != nil {
		return fmt.Errorf("list the nodes: %w", err)
	}
	if slices.Contains(takenAddresses(a, live.Items), addr) {
		return &Error{Reason: ReasonAddressTaken}
	}
	segments, err := j.segments(ctx, a)
	if err != nil {
		return err
	}
	if len(segments) == 0 {
		return &Error{Reason: ReasonNotInSegment, err: errors.New("no voting node with a known address")}
	}
	for _, s := range segments {
		if s.prefix.Addr() == addr {
			return &Error{Reason: ReasonAddressTaken}
		}
		p := s.prefix.Masked()
		if !p.Contains(addr) || addr == p.Addr() || addr == nodeconfig.LastAddr(p) {
			return &Error{Reason: ReasonNotInSegment}
		}
	}
	return nil
}
