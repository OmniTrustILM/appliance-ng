// Package platform renders the ILM Platform and Connector objects from the Appliance
// and the connector catalogue of the release manifest.
package platform

import (
	"encoding/json"
	"fmt"
	"net"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	otilm "github.com/OmniTrustILM/operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/nodeconfig"
	"github.com/OmniTrustILM/appliance-ng/internal/release"
)

// Name and namespace of the Platform; connectors live in the same namespace.
const (
	Name      = "ilm"
	Namespace = "ilm"
)

// The managed database of the Platform, as operator v1.1.0 names it for a Platform
// called ilm with a managed PgBouncer pooler.
const (
	databaseHost = "ilm-db-pooler"
	databasePort = 5432
	databaseName = "ilm"
	usernameKey  = "username"
	passwordKey  = "password"
)

// DatabaseSecret is the name, in the platform namespace, of the Secret that holds the credentials of the managed
// database.
const DatabaseSecret = "ilm-db-app"

// TLSSecretName is the name, in the platform namespace, of the copy of the TLS Secret the Appliance references.
const TLSSecretName = "appliance-tls"

// CoreAPIURL is the in-cluster base URL of the Core API, /api included, that operator v1.1.0 registers connectors
// with: it renders Core as Service core on port 8080 in the Platform's namespace.
const CoreAPIURL = "http://core." + Namespace + ".svc.cluster.local:8080/api"

// TrustKey is the key of the trust Secret holding the CA bundle, the operator's default
// for trustedCertificates.
const TrustKey = "ca.crt"

// The debug levels of ILM and of the managed Keycloak; Keycloak's is scoped to its own categories.
const (
	ilmDebugLevel      = "DEBUG"
	keycloakDebugLevel = "info,org.keycloak:debug"
)

// TLSOptionName is the Traefik TLSOption of the edge's client-certificate login; the edge's Ingress selects it.
const TLSOptionName = "ilm-mtls"

// The Secrets holding the CA operator v1.1.0 issues the generated administrator certificate from: the edge's
// internal CA when the edge provisions it, a dedicated administrator CA otherwise.
const (
	EdgeCASecret  = "ca-keypair"
	AdminCASecret = "admin-ca-keypair"
)

// Other Secrets operator v1.1.0 writes for the Platform that a restore carries: the generated administrator
// certificate and password, the ILM client of the managed Keycloak and that Keycloak's administrator.
const (
	AdminCertificateSecret = "admin-certificate-secret"
	AdminPasswordSecret    = "admin-password"
	OIDCClientSecret       = Name + "-oidc-client"
	KeycloakAdminSecret    = Name + "-keycloak-initial-admin"
)

// AdminUser is the user name operator v1.1.0 registers the ILM administrator under.
const AdminUser = "admin"

// AdminCertificateRegisteredAnnotation holds, on AdminCertificateSecret, the fingerprint of the certificate that ILM's
// AdminUser was last found or made to hold: ILM's own registration never replaces the certificate of an existing user.
const AdminCertificateRegisteredAnnotation = "appliance.otilm.com/admin-certificate-registered"

// The Deployment of the ILM operator.
const (
	OperatorNamespace  = "ilm-operator-system"
	OperatorDeployment = "ilm-operator-controller-manager"
)

// SecretNames names the Secrets already written in the ilm namespace; empty means not present.
type SecretNames struct {
	TLS, Trust, PullSecret, Mail string
	// Database and Messaging hold the credentials of the external database and broker.
	Database, Messaging string
	// DatabaseCA holds the PEM CA of the external database under v1alpha1.CAKey, MessagingCA the broker's CA as a
	// PKCS#12 trust store under TrustStoreKey.
	DatabaseCA, MessagingCA string
}

// Where ILM's components find the CAs of an external database and broker: the Secrets are mounted as directories.
const (
	DatabaseCADir      = "/etc/ilm/db-ca"
	BrokerCADir        = "/etc/ilm/broker-ca"
	TrustStoreKey      = "truststore.p12"
	TrustStorePassword = "ilm-broker-trust-store" // NOSONAR: protects a trust store of public CA certificates, not a secret
)

// database is where ILM and the connectors find the platform database, the Secret with its credentials and how they
// connect: tlsMode is the sslmode, empty for the drivers' default, and caSecret the copy of the CA, empty for none.
type database struct {
	host     string
	port     int32
	name     string
	secret   string
	tlsMode  string
	caSecret string
}

// managedDatabase is the database the operator manages.
var managedDatabase = database{host: databaseHost, port: databasePort, name: databaseName, secret: DatabaseSecret}

// databaseOf is the database ps chooses; the copies of an external one's credentials and CA must exist.
func databaseOf(ps *v1alpha1.PlatformSpec, secrets SecretNames) (database, error) {
	if ps == nil || ps.Database == nil {
		return managedDatabase, nil
	}
	ext := ps.Database
	if secrets.Database == "" {
		return database{}, fmt.Errorf("the external database's credentials have not been copied to namespace %s yet", Namespace)
	}
	db := database{host: ext.Host, port: ext.Port, name: ext.Name, secret: secrets.Database, tlsMode: ext.TLSMode}
	if ext.CA != nil {
		if secrets.DatabaseCA == "" {
			return database{}, fmt.Errorf("the external database's CA has not been copied to namespace %s yet", Namespace)
		}
		db.caSecret = secrets.DatabaseCA
	}
	return db, nil
}

// jdbcURL is the pgjdbc URL of db with its TLS mode and CA file.
func (db database) jdbcURL() string {
	url := fmt.Sprintf("jdbc:postgresql://%s:%d/%s?characterEncoding=UTF-8", db.host, db.port, db.name)
	if db.tlsMode != "" {
		url += "&sslmode=" + db.tlsMode
	}
	if db.caSecret != "" {
		url += "&sslrootcert=" + db.caFile()
	}
	return url
}

func (db database) caFile() string {
	return DatabaseCADir + "/" + v1alpha1.CAKey
}

// caVolumes mounts the CA of db, none without one.
func (db database) caVolumes() []otilm.SecretRef {
	if db.caSecret == "" {
		return nil
	}
	return []otilm.SecretRef{volumeSecret(db.caSecret, DatabaseCADir)}
}

// volumeSecret mounts the Secret name as the directory path.
func volumeSecret(name, path string) otilm.SecretRef {
	return otilm.SecretRef{Name: name, Type: otilm.RefTypeVolume, MountPath: ptr(path)}
}

// Render returns the Platform, sized as sizing, and, in the order of the Appliance's components, the
// Connectors for a on the node at nodeIP, which the no-proxy list holds; empty when unknown.
func Render(a *v1alpha1.Appliance, m *release.Manifest, secrets SecretNames, nodeIP string, sizing Sizing) (*otilm.Platform, []otilm.Connector, error) {
	proxy := outboundProxy(a.Spec.Proxy, nodeIP)
	db, err := databaseOf(a.Spec.Platform, secrets)
	if err != nil {
		return nil, nil, err
	}
	p, err := renderPlatform(a, m, secrets, proxy, db, sizing)
	if err != nil {
		return nil, nil, err
	}
	var components []v1alpha1.ComponentSpec
	if ps := a.Spec.Platform; ps != nil {
		components = ps.Components
	}
	connectors := make([]otilm.Connector, 0, len(components))
	for _, component := range components {
		i := slices.IndexFunc(m.Connectors, func(c release.Connector) bool { return c.Name == component.Name })
		if i < 0 {
			return nil, nil, fmt.Errorf("component %s is not in the connector catalogue", component.Name)
		}
		c, err := renderConnector(m.Connectors[i], db, proxy, a.Spec.Mail, secrets)
		if err != nil {
			return nil, nil, err
		}
		if component.NodeTag != "" {
			c.Spec.NodeSelector = map[string]string{v1alpha1.TagLabel(component.NodeTag): "true"}
		}
		connectors = append(connectors, c)
	}
	return p, connectors, nil
}

// outboundProxy returns p with the no-proxy entries the node itself needs for the node at nodeIP, so that ILM never
// reaches the node, the cluster networks or in-cluster services through the proxy, or nil when p sets nothing.
func outboundProxy(p *v1alpha1.ProxySpec, nodeIP string) *v1alpha1.ProxySpec {
	px := nodeconfig.ProxyOf(p)
	if px == nil {
		return nil
	}
	return &v1alpha1.ProxySpec{HTTP: px.HTTP, HTTPS: px.HTTPS, NoProxy: nodeconfig.NoProxy(nodeIP, px.NoProxy)}
}

func renderPlatform(a *v1alpha1.Appliance, m *release.Manifest, secrets SecretNames, proxy *v1alpha1.ProxySpec, db database, sizing Sizing) (*otilm.Platform, error) {
	version, hostName := m.Platform.ILMVersion, firstSet(a.Spec.HostName(), m.Platform.HostName)
	if ps := a.Spec.Platform; ps != nil {
		version = firstSet(ps.ILMVersion, version)
		hostName = firstSet(ps.HostName, hostName)
	}
	tls, err := edgeTLS(a.Spec.TLS, secrets.TLS)
	if err != nil {
		return nil, err
	}

	p := defaultPlatform(version, hostName)
	Resize(p, sizing)
	p.Spec.Edge.TLS = tls
	if secrets.Trust != "" {
		p.Spec.Common.TrustedCertificates = otilm.TrustedCertificatesSpec{SecretRef: secrets.Trust, CAKey: TrustKey}
	}
	if proxy != nil {
		p.Spec.Common.Proxy = otilm.OutboundProxySpec{Enabled: true, HTTP: proxy.HTTP, HTTPS: proxy.HTTPS, NoProxy: proxy.NoProxy}
	}
	if secrets.PullSecret != "" {
		p.Spec.Common.Image.PullSecrets = []string{secrets.PullSecret}
	}
	if ps := a.Spec.Platform; ps != nil {
		if err := dependencies(&p.Spec, ps, secrets, db); err != nil {
			return nil, err
		}
	}
	debugLevels(&p.Spec, &a.Spec, time.Now())
	return p, nil
}

// debugLevels sets the debug level of ILM and of the managed Keycloak while the appliance asks for it at now.
func debugLevels(spec *otilm.PlatformSpec, a *v1alpha1.ApplianceSpec, now time.Time) {
	if a.DebugActive(v1alpha1.DebugILM, now) {
		spec.Common.Logging.Level = ilmDebugLevel
	}
	if kc := spec.Keycloak; kc != nil && kc.Managed != nil && a.DebugActive(v1alpha1.DebugKeycloak, now) {
		kc.Managed.LogLevel = keycloakDebugLevel
	}
}

// dependencies points spec at the external database db, broker and identity provider ps chooses, and switches utils
// on when ps asks for it. The credentials of the broker, and its trust store, must be copied into the platform
// namespace.
func dependencies(spec *otilm.PlatformSpec, ps *v1alpha1.PlatformSpec, secrets SecretNames, db database) error {
	if ps.Database != nil {
		spec.Database = otilm.DatabaseSpec{Mode: modeExternal, Host: db.host, Port: db.port, Name: db.name,
			Credentials: &otilm.CredentialsRef{SecretRef: db.secret}}
		// Core and scheduler read SPRING_DATASOURCE_URL before the operator's JDBC_URL, whose name the operator's
		// apply refuses to see twice.
		if db.tlsMode != "" || db.caSecret != "" {
			addToCoreAndScheduler(spec, otilm.EnvVar{Name: "SPRING_DATASOURCE_URL", Value: db.jdbcURL()}, db.caVolumes())
		}
	}
	if mq := ps.Messaging; mq != nil {
		if secrets.Messaging == "" {
			return fmt.Errorf("the external messaging's credentials have not been copied to namespace %s yet", Namespace)
		}
		spec.Messaging = otilm.MessagingSpec{Mode: modeExternal, BrokerType: brokerType, Host: mq.Host, Port: mq.Port,
			VirtualHost: mq.VirtualHost, Credentials: &otilm.CredentialsRef{SecretRef: secrets.Messaging}}
		if mq.TLS {
			if secrets.MessagingCA == "" {
				return fmt.Errorf("the external messaging's trust store has not been copied to namespace %s yet", Namespace)
			}
			addToCoreAndScheduler(spec, otilm.EnvVar{Name: "BROKER_URL", Value: brokerURL(mq)},
				[]otilm.SecretRef{volumeSecret(secrets.MessagingCA, BrokerCADir)})
		}
	}
	if ps.Identity != nil {
		// The manager writes the OAuth2 provider into ILM; the operator installs no Keycloak.
		spec.Keycloak = &otilm.KeycloakSpec{Mode: modeExternal}
		// The operator allows the password method only with the managed Keycloak.
		spec.RegisterAdmin.Password = nil
	}
	spec.Utils.Enabled = ps.Utils
	return nil
}

// addToCoreAndScheduler gives core and scheduler, the components that connect to the database and the broker, the
// variable v and the Secrets refs.
func addToCoreAndScheduler(spec *otilm.PlatformSpec, v otilm.EnvVar, refs []otilm.SecretRef) {
	for _, c := range []*otilm.ComponentSpec{&spec.Core.ComponentSpec, &spec.Scheduler.ComponentSpec} {
		c.Env = append(c.Env, v)
		c.SecretRefs = append(c.SecretRefs, refs...)
	}
}

// brokerURL is the AMQPS URL of mq with the mounted trust store; the virtual host is added from the operator's
// BROKER_VIRTUAL_HOST. Core logs the URL, so it holds nothing secret.
func brokerURL(mq *v1alpha1.ExternalMessaging) string {
	return "amqps://" + net.JoinHostPort(mq.Host, strconv.Itoa(int(mq.Port))) +
		"?transport.trustStoreLocation=" + BrokerCADir + "/" + TrustStoreKey + "&transport.trustStoreType=PKCS12" +
		"&transport.trustStorePassword=" + TrustStorePassword
}

// The operator's mode of a dependency the appliance does not run, and the broker the appliance's messaging is.
const (
	modeExternal = "external"
	brokerType   = "rabbitmq"
)

// Unstructured returns p for a server-side apply. Without a trust Secret the trustedCertificates field is left out,
// and without a pull Secret the image field, so that the apply gives up the field instead of setting it to null,
// which the Platform's schema refuses.
func Unstructured(p *otilm.Platform) (*unstructured.Unstructured, error) {
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(p)
	if err != nil {
		return nil, fmt.Errorf("convert the Platform: %w", err)
	}
	u := &unstructured.Unstructured{Object: content}
	if p.Spec.Common.TrustedCertificates == (otilm.TrustedCertificatesSpec{}) {
		unstructured.RemoveNestedField(u.Object, "spec", "common", "trustedCertificates")
	}
	if reflect.DeepEqual(p.Spec.Common.Image, otilm.ImageSpec{}) {
		unstructured.RemoveNestedField(u.Object, "spec", "common", "image")
	}
	return u, nil
}

// TLSOption returns the Traefik TLSOption that asks for an optional client certificate and verifies it against
// the CA the operator issues the generated administrator certificate of p from.
func TLSOption(p *otilm.Platform) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "traefik.io/v1alpha1",
		"kind":       "TLSOption",
		"metadata":   map[string]any{"name": TLSOptionName, "namespace": p.Namespace},
		"spec": map[string]any{"clientAuth": map[string]any{
			"clientAuthType": "VerifyClientCertIfGiven",
			"secretNames":    []any{adminCA(p.Spec.Edge)},
		}},
	}}
}

// adminCA mirrors the operator: the edge provisions the internal CA when it is enabled with tls.source internal,
// the default.
func adminCA(edge *otilm.EdgeSpec) string {
	if edge != nil && edge.Enabled && (edge.TLS == nil || edge.TLS.Source == "" || edge.TLS.Source == "internal") {
		return EdgeCASecret
	}
	return AdminCASecret
}

// edgeTLS serves the TLS Secret once one exists and the edge's internal certificate before.
func edgeTLS(spec v1alpha1.TLSSpec, secret string) (*otilm.EdgeTLSSpec, error) {
	if secret != "" {
		return &otilm.EdgeTLSSpec{Source: "secret", SecretRef: ptr(secret)}, nil
	}
	if spec.Source == v1alpha1.TLSSourceSecret {
		return nil, fmt.Errorf("tls source is secret but the TLS Secret has not been copied to namespace %s yet (expected %s)", Namespace, TLSSecretName)
	}
	return &otilm.EdgeTLSSpec{Source: "internal"}, nil
}

// Sizing is how many copies of the managed platform data and of the database's pooler run, and whether the operator's
// high-availability profile runs the stateless components twice.
type Sizing struct {
	HighAvailability                      bool
	Database, Messaging, Keycloak, Pooler int32
}

// Resize sizes the managed parts of p as s, and reports whether that changed them.
func Resize(p *otilm.Platform, s Sizing) bool {
	spec := &p.Spec
	if sizedAs(spec, s) {
		return false
	}
	spec.HighAvailability = nil
	if s.HighAvailability {
		spec.HighAvailability = &otilm.HighAvailabilitySpec{Enabled: true}
	}
	if db := spec.Database.Managed; db != nil {
		db.Instances, db.Overrides = s.Database, databaseOverrides(s.HighAvailability)
	}
	if pb := spec.Database.PgBouncer; pb != nil {
		pb.Instances = s.Pooler
	}
	if mq := spec.Messaging.Managed; mq != nil {
		mq.Replicas = s.Messaging
	}
	if kc := spec.Keycloak; kc != nil && kc.Managed != nil {
		kc.Managed.Instances = s.Keycloak
	}
	return true
}

// Applied reports whether p carries s in each of its managed parts and the operator made that generation available.
func Applied(p *otilm.Platform, s Sizing) bool {
	return sizedAs(&p.Spec, s) && p.Status.ObservedGeneration == p.Generation &&
		meta.IsStatusConditionTrue(p.Status.Conditions, "Available")
}

func sizedAs(spec *otilm.PlatformSpec, s Sizing) bool {
	ha := spec.HighAvailability != nil && spec.HighAvailability.Enabled
	db, pb, mq, kc := spec.Database.Managed, spec.Database.PgBouncer, spec.Messaging.Managed, spec.Keycloak
	return ha == s.HighAvailability &&
		(db == nil || db.Instances == s.Database) &&
		(pb == nil || pb.Instances == s.Pooler) &&
		(mq == nil || mq.Replicas == s.Messaging) &&
		(kc == nil || kc.Managed == nil || kc.Managed.Instances == s.Keycloak)
}

// Labels and the node selector the platform data is placed by.
const (
	controlPlaneLabel = "node-role.kubernetes.io/control-plane"
	hostnameLabel     = "kubernetes.io/hostname"
)

// The placement of the platform data holds at any size, so that growing changes only counts: each copy on a voting
// node, one per node, required for PostgreSQL and RabbitMQ and preferred for Keycloak. The operator merges overrides
// onto the whole rendered object, so they sit under spec.

// databaseOverrides is the placement of the CloudNativePG Cluster and, when synchronous, quorum synchronous
// replication: a commit waits for one of the standbys, so the standby promoted after a lost primary holds every
// acknowledged write. Preferred durability lets the primary commit alone while no standby streams, as while new
// copies catch up or a second node is down, instead of blocking writes.
func databaseOverrides(synchronous bool) *runtime.RawExtension {
	spec := map[string]any{"affinity": map[string]any{
		"enablePodAntiAffinity": true,
		"podAntiAffinityType":   "required",
		"topologyKey":           hostnameLabel,
		"nodeAffinity":          votingNodes(),
	}}
	if synchronous {
		spec["postgresql"] = map[string]any{"synchronous": map[string]any{
			"method": "any", "number": 1, "dataDurability": "preferred",
		}}
	}
	return specOverrides(spec)
}

// messagingPlacement is the placement of the RabbitmqCluster.
func messagingPlacement() *runtime.RawExtension {
	return specOverrides(map[string]any{"affinity": map[string]any{
		"nodeAffinity": votingNodes(),
		"podAntiAffinity": map[string]any{"requiredDuringSchedulingIgnoredDuringExecution": []any{
			onePerNode(map[string]any{"app.kubernetes.io/name": Name + "-messaging"}),
		}},
	}})
}

// keycloakPlacement is the placement of the Keycloak.
func keycloakPlacement() *runtime.RawExtension {
	return specOverrides(map[string]any{"scheduling": map[string]any{"affinity": map[string]any{
		"nodeAffinity": votingNodes(),
		"podAntiAffinity": map[string]any{"preferredDuringSchedulingIgnoredDuringExecution": []any{map[string]any{
			"weight":          100,
			"podAffinityTerm": onePerNode(map[string]any{"app": "keycloak", "app.kubernetes.io/instance": Name + "-keycloak"}),
		}}},
	}}})
}

// pooler is the database's PgBouncer pooler, one per voting node. A surge pod finds no free node, so it is replaced one
// pod at a time. A lost server is retried every second, and a connection to one gives up after 3 s.
func pooler() *otilm.PgBouncerSpec {
	zero, one := intstr.FromInt32(0), intstr.FromInt32(1)
	return &otilm.PgBouncerSpec{
		Managed:    true,
		Instances:  1,
		Parameters: map[string]string{"server_login_retry": "1", "server_connect_timeout": "3"},
		Affinity: &corev1.Affinity{
			NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{
					{Key: controlPlaneLabel, Operator: corev1.NodeSelectorOpExists},
				}}},
			}},
			PodAntiAffinity: &corev1.PodAntiAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
				TopologyKey:   hostnameLabel,
				LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"cnpg.io/poolerName": databaseHost}},
			}}},
		},
		Strategy: &otilm.DeploymentStrategySpec{Type: "RollingUpdate",
			RollingUpdate: &otilm.RollingUpdateSpec{MaxSurge: &zero, MaxUnavailable: &one}},
	}
}

// votingNodes requires a node of the control plane.
func votingNodes() map[string]any {
	return map[string]any{"requiredDuringSchedulingIgnoredDuringExecution": map[string]any{
		"nodeSelectorTerms": []any{map[string]any{"matchExpressions": []any{
			map[string]any{"key": controlPlaneLabel, "operator": "Exists"},
		}}},
	}}
}

// onePerNode is the pod affinity term of the pods labels select, by host.
func onePerNode(labels map[string]any) map[string]any {
	return map[string]any{"topologyKey": hostnameLabel, "labelSelector": map[string]any{"matchLabels": labels}}
}

// spread is the high-availability profile's placement of the stateless component, set at any size: the operator
// adds it only with the profile, and replaces Core and auth by stopping the old pod first, so a placement that
// changed when the cluster grows would stop ILM.
func spread(component string) otilm.ComponentSpec {
	return otilm.ComponentSpec{Affinity: &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
		PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{Weight: 100,
			PodAffinityTerm: corev1.PodAffinityTerm{TopologyKey: hostnameLabel,
				LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": component}}},
		}},
	}}}
}

// specOverrides is the merge patch that sets spec onto a rendered object.
func specOverrides(spec map[string]any) *runtime.RawExtension {
	raw, err := json.Marshal(map[string]any{"spec": spec})
	if err != nil {
		panic(err) // maps of strings, numbers and booleans always marshal
	}
	return &runtime.RawExtension{Raw: raw}
}

// defaultPlatform is the Platform of addons/platform.yaml, plus the password login method for the generated
// administrator password: everything managed, a generated administrator certificate and an Ingress edge on Traefik
// with client-certificate login.
func defaultPlatform(version, hostName string) *otilm.Platform {
	return &otilm.Platform{
		TypeMeta:   metav1.TypeMeta{APIVersion: otilm.GroupVersion.String(), Kind: "Platform"},
		ObjectMeta: metav1.ObjectMeta{Name: Name, Namespace: Namespace},
		Spec: otilm.PlatformSpec{
			Version: version,
			// One JSON object per line, with the severity and a stack trace in the same record; the operator sets it
			// only on the ILM versions that support it.
			Common:          otilm.CommonSpec{HostName: hostName, Logging: otilm.LoggingSpec{Format: "ecs"}},
			Core:            otilm.CoreSpec{ClientCertHeader: "X-Forwarded-Tls-Client-Cert", ComponentSpec: spread("core")},
			Auth:            otilm.AuthSpec{ComponentSpec: spread("auth")},
			Scheduler:       otilm.SchedulerSpec{ComponentSpec: spread("scheduler")},
			AuthOpaPolicies: otilm.AuthOpaPoliciesSpec{ComponentSpec: spread("auth-opa-policies")},
			FeAdministrator: otilm.FeAdministratorSpec{ComponentSpec: spread("fe-administrator")},
			Database: otilm.DatabaseSpec{
				Mode: "managed",
				Managed: &otilm.ManagedDatabaseSpec{Instances: 1, Version: "18", Storage: otilm.StorageSpec{Size: "8Gi"},
					Overrides: databaseOverrides(false)},
				PgBouncer: pooler(),
				// Frees Core's and the scheduler's connections stuck on a lost database or pooler node.
				SocketTimeoutSeconds: ptr(int32(30)),
			},
			Messaging: otilm.MessagingSpec{
				Mode:       "managed",
				BrokerType: brokerType,
				Managed: &otilm.ManagedMessagingSpec{Replicas: 1, Version: "4.3.1", Storage: otilm.StorageSpec{Size: "2Gi"},
					Overrides: messagingPlacement()},
			},
			Keycloak: &otilm.KeycloakSpec{Mode: "managed", Realm: "ilm",
				Managed: &otilm.ManagedKeycloakSpec{Instances: 1, Overrides: keycloakPlacement()}},
			RegisterAdmin: &otilm.RegisterAdminSpec{
				Enabled:     true,
				Username:    AdminUser,
				Name:        "Platform Administrator",
				LastName:    "Administrator",
				Email:       "admin@ilm.appliance.internal",
				Certificate: &otilm.AdminCertificateSpec{Source: "generated"},
				Password:    &otilm.AdminPasswordSpec{Enabled: true, SecretRef: AdminPasswordSecret},
			},
			NetworkPolicy: &otilm.NetworkPolicySpec{IngressNamespace: "traefik"},
			Edge: &otilm.EdgeSpec{
				Enabled:   true,
				Type:      "ingress",
				ClassName: ptr("traefik"),
				Annotations: map[string]string{
					"traefik.ingress.kubernetes.io/router.entrypoints": "websecure",
					"traefik.ingress.kubernetes.io/router.tls":         "true",
					"traefik.ingress.kubernetes.io/router.tls.options": "ilm-ilm-mtls@kubernetescrd",
					"traefik.ingress.kubernetes.io/router.middlewares": "ilm-clear-client-certificate@kubernetescrd,ilm-forward-client-certificate@kubernetescrd",
				},
			},
			// Talos' default pod network; Traefik and the node reach Kong from it.
			Gateway: otilm.GatewaySpec{TrustedIPs: []string{"10.244.0.0/16"}, ComponentSpec: spread("api-gateway")}, // NOSONAR: a private pod network range, not an address to connect to
		},
	}
}

func renderConnector(c release.Connector, db database, proxy *v1alpha1.ProxySpec, mail *v1alpha1.MailSpec, secrets SecretNames) (otilm.Connector, error) {
	image := otilm.ImageSpec{}
	image.Repository, image.Tag = SplitTag(c.Image)
	if c.Private {
		if secrets.PullSecret == "" {
			return otilm.Connector{}, fmt.Errorf("component %s is private and needs registry credentials", c.Name)
		}
		image.PullSecrets = []string{secrets.PullSecret}
		// Private images are not in the offline cache, so pin what is pulled; the operator ignores the tag.
		image.Digest = c.Digest
	}

	env := plainEnv(c.Env)
	var refs []otilm.SecretRef
	switch c.Database {
	case release.DatabaseJDBC:
		env = append(env, otilm.EnvVar{Name: "JDBC_URL", Value: db.jdbcURL()})
		if c.Schema != "" {
			env = append(env, otilm.EnvVar{Name: "DB_SCHEMA", Value: c.Schema})
		}
		refs = append(refs, envSecret(db.secret, usernameKey, "JDBC_USERNAME", passwordKey, "JDBC_PASSWORD"))
	case release.DatabaseEnv:
		env = append(env,
			otilm.EnvVar{Name: "DATABASE_HOST", Value: db.host},
			otilm.EnvVar{Name: "DATABASE_PORT", Value: strconv.Itoa(int(db.port))},
			otilm.EnvVar{Name: "DATABASE_NAME", Value: db.name},
			otilm.EnvVar{Name: "DATABASE_SCHEMA", Value: c.Schema},
		)
		// libpq reads its TLS settings from the environment.
		env = appendSet(env, "PGSSLMODE", db.tlsMode)
		if db.caSecret != "" {
			env = append(env, otilm.EnvVar{Name: "PGSSLROOTCERT", Value: db.caFile()})
		}
		refs = append(refs, envSecret(db.secret, usernameKey, "DATABASE_USER", passwordKey, "DATABASE_PASSWORD"))
	}
	if c.Database != "" {
		refs = append(refs, db.caVolumes()...)
	}
	settingsEnv, settingsRefs := settings(c, proxy, mail, secrets)
	env, refs = append(env, settingsEnv...), append(refs, settingsRefs...)
	if len(c.Keys) > 0 {
		pairs := make([]string, 0, 2*len(c.Keys))
		for _, key := range c.Keys {
			pairs = append(pairs, key, key)
		}
		refs = append(refs, envSecret(c.Name+"-keys", pairs...))
	}

	connector := otilm.Connector{
		TypeMeta:   metav1.TypeMeta{APIVersion: otilm.GroupVersion.String(), Kind: "Connector"},
		ObjectMeta: metav1.ObjectMeta{Name: c.Name, Namespace: Namespace},
		Spec: otilm.ConnectorSpec{
			Image:      image,
			Service:    otilm.ServiceSpec{Port: c.Port},
			Probes:     Probes(c.HealthPath),
			Env:        env,
			SecretRefs: refs,
			// The operator mounts the root file system read-only; Java connectors need a writable /tmp to start.
			Volumes: []otilm.VolumeSpec{{Name: "tmp", MountPath: "/tmp"}},
		},
	}
	if !c.V1Only() {
		connector.Spec.Registration = &otilm.RegistrationSpec{
			PlatformURL: CoreAPIURL,
			Name:        c.DisplayName,
			AuthType:    otilm.AuthTypeNone,
		}
	}
	return connector, nil
}

// ConnectorURL is the in-cluster base URL of the Service operator v1.1.0 creates for the connector c, which a
// connector that is not registered automatically is registered with in ILM.
func ConnectorURL(c release.Connector) string {
	return fmt.Sprintf("http://%s.%s.svc.cluster.local:%d", c.Name, Namespace, c.Port)
}

// settings returns the environment and Secret references of the Appliance areas the connector reads: the proxy,
// the trusted CAs and the mail server.
func settings(c release.Connector, proxy *v1alpha1.ProxySpec, mail *v1alpha1.MailSpec, secrets SecretNames) ([]otilm.EnvVar, []otilm.SecretRef) {
	var env []otilm.EnvVar
	var refs []otilm.SecretRef
	if proxy != nil && slices.Contains(c.Settings, release.SettingProxy) {
		env = appendSet(env, "HTTP_PROXY", proxy.HTTP)
		env = appendSet(env, "HTTPS_PROXY", proxy.HTTPS)
		env = appendSet(env, "NO_PROXY", proxy.NoProxy)
	}
	if secrets.Trust != "" && slices.Contains(c.Settings, release.SettingTrust) {
		refs = append(refs, envSecret(secrets.Trust, TrustKey, "TRUSTED_CERTIFICATES"))
	}
	// Without a mail server the connector gets no mail settings: an Appliance that chose it before the API asked for
	// one still reconciles; the API refuses to choose it anew without one.
	if mail != nil && slices.Contains(c.Settings, release.SettingMail) {
		env = append(env, mailEnv(mail, secrets.Mail != "")...)
		if secrets.Mail != "" {
			refs = append(refs, envSecret(secrets.Mail, usernameKey, "SMTP_USERNAME", passwordKey, "SMTP_PASSWORD"))
		}
	}
	return env, refs
}

// mailEnv is the mail server of the email notification provider's Spring Boot mail settings. SMTP_TLS switches
// STARTTLS on; implicit TLS is the JavaMail property mail.smtp.ssl.enable, which Spring Boot binds from
// sslEnableEnv. The sender address is a setting of each notification instance, not of the connector.
func mailEnv(m *v1alpha1.MailSpec, auth bool) []otilm.EnvVar {
	env := []otilm.EnvVar{
		{Name: "SMTP_HOST", Value: m.Host},
		{Name: "SMTP_PORT", Value: strconv.Itoa(int(m.Port))},
		{Name: "SMTP_AUTH", Value: strconv.FormatBool(auth)},
		{Name: "SMTP_TLS", Value: strconv.FormatBool(m.Security == v1alpha1.MailSecuritySTARTTLS)},
	}
	if m.Security == v1alpha1.MailSecurityTLS {
		env = append(env, otilm.EnvVar{Name: sslEnableEnv, Value: "true"})
	}
	return env
}

// sslEnableEnv sets the JavaMail property mail.smtp.ssl.enable through Spring Boot's spring.mail.properties.
const sslEnableEnv = "SPRING_MAIL_PROPERTIES_MAIL_SMTP_SSL_ENABLE"

// Probes uses the operator's default timings with the connector's health paths.
func Probes(liveness string) *otilm.ProbeSpec {
	readiness := liveness
	if base, ok := strings.CutSuffix(liveness, "/liveness"); ok {
		readiness = base + "/readiness"
	}
	return &otilm.ProbeSpec{
		Liveness:  &otilm.ProbeConfig{Path: liveness, InitialDelaySeconds: 15, PeriodSeconds: 10, FailureThreshold: 3},
		Readiness: &otilm.ProbeConfig{Path: readiness, InitialDelaySeconds: 5, PeriodSeconds: 10, FailureThreshold: 3},
		Startup:   &otilm.ProbeConfig{Path: liveness, PeriodSeconds: 10, FailureThreshold: 45},
	}
}

// envSecret maps Secret keys to environment variables; pairs alternate key and variable.
func envSecret(name string, pairs ...string) otilm.SecretRef {
	ref := otilm.SecretRef{Name: name, Type: otilm.RefTypeEnv}
	for i := 0; i+1 < len(pairs); i += 2 {
		ref.Keys = append(ref.Keys, otilm.RefKeyMapping{SecretKey: pairs[i], EnvVar: ptr(pairs[i+1])})
	}
	return ref
}

// plainEnv returns env sorted by name, so the rendered object is stable.
func plainEnv(env map[string]string) []otilm.EnvVar {
	names := make([]string, 0, len(env))
	for name := range env {
		names = append(names, name)
	}
	slices.Sort(names)
	vars := make([]otilm.EnvVar, 0, len(names))
	for _, name := range names {
		vars = append(vars, otilm.EnvVar{Name: name, Value: env[name]})
	}
	return vars
}

func appendSet(env []otilm.EnvVar, name, value string) []otilm.EnvVar {
	if value == "" {
		return env
	}
	return append(env, otilm.EnvVar{Name: name, Value: value})
}

// SplitTag splits an image reference into its repository and tag.
func SplitTag(ref string) (repository, tag string) {
	i := strings.LastIndex(ref, ":")
	if i < 0 || i < strings.LastIndex(ref, "/") {
		return ref, ""
	}
	return ref[:i], ref[i+1:]
}

func firstSet(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func ptr[T any](v T) *T { return &v }
