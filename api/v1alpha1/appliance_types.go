package v1alpha1

import (
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ApplianceName is the only name the Appliance resource may have.
const ApplianceName = "appliance"

// Condition types reported in ApplianceStatus.Conditions.
const (
	ConditionNodeConfigured   = "NodeConfigured"
	ConditionAddonsReady      = "AddonsReady"
	ConditionPlatformReady    = "PlatformReady"
	ConditionCertificateReady = "CertificateReady"
	ConditionHandoverComplete = "HandoverComplete"
	ConditionConnectorsReady  = "ConnectorsReady"
	ConditionBackupHealthy    = "BackupHealthy"
	// ConditionILMSettingsApplied reports whether the settings the manager keeps in ILM, such as the external OIDC
	// provider, are written.
	ConditionILMSettingsApplied = "ILMSettingsApplied"
	// ConditionCBOMRepositoryApplied reports whether the CBOM repository and its store are applied; it is absent
	// while the repository was never chosen.
	ConditionCBOMRepositoryApplied = "CBOMRepositoryApplied"
	// ConditionLogShippingApplied reports whether the log collector is applied; it is absent while no log destination
	// exists.
	ConditionLogShippingApplied = "LogShippingApplied"
	// ConditionAdminCertificateRegistered reports whether ILM's administrator holds the certificate the console hands
	// out; it is absent while there is none or ILM has no administrator to give it to.
	ConditionAdminCertificateRegistered = "AdminCertificateRegistered"
	// ConditionClusterHealthy reports whether every node of the cluster is up and in step.
	ConditionClusterHealthy = "ClusterHealthy"
)

// Reasons of ClusterHealthy while it is false.
const (
	ReasonNodeDown       = "nodeDown"
	ReasonTwoVotingNodes = "twoVotingNodes"
	ReasonEtcdUnhealthy  = "etcdUnhealthy"
	ReasonCopyBehind     = "copyBehind"
	ReasonConfigPending  = "configPending"
)

// ReasonUpdateHeld is the reason of AddonsReady while a system update holds the add-on pass: the add-ons are
// checked, not applied.
const ReasonUpdateHeld = "UpdateHeld"

// Setup phases reported in ApplianceStatus.Setup.
const (
	SetupPart1    = "part1"
	SetupPart2    = "part2"
	SetupComplete = "complete"
	// SetupRestore is a new appliance that restores a backup instead of running wizard part 2.
	SetupRestore = "restore"
)

// TLS sources of TLSSpec.Source.
const (
	TLSSourceBuiltin = "builtin"
	TLSSourceSecret  = "secret"
	TLSSourceACME    = "acme"
)

// Mail transport security modes of MailSpec.Security.
const (
	MailSecurityNone     = "none"
	MailSecuritySTARTTLS = "starttls"
	MailSecurityTLS      = "tls"
)

// Backup target types of BackupTarget.Type.
const (
	BackupTypeS3   = "s3"
	BackupTypeSFTP = "sftp"
	BackupTypeNFS  = "nfs"
)

// Database states of BackupRecord.Database.
const (
	BackupDatabaseIncluded    = "included"
	BackupDatabaseNotIncluded = "notIncluded"
)

// ApplianceSpec is the desired configuration of the appliance.
type ApplianceSpec struct {
	Cluster ClusterSpec `json:"cluster"`
	// +optional
	DNS DNSSpec `json:"dns,omitempty"`
	// +optional
	NTP NTPSpec `json:"ntp,omitempty"`
	// +optional
	Proxy *ProxySpec `json:"proxy,omitempty"`
	// +optional
	TLS TLSSpec `json:"tls,omitempty"`
	// Trust references the Secret key holding the PEM bundle of additional trusted CAs.
	// +optional
	Trust *SecretKeyRef `json:"trust,omitempty"`
	// +optional
	Registries []RegistrySpec `json:"registries,omitempty"`
	// +optional
	Mail *MailSpec `json:"mail,omitempty"`
	// +optional
	Platform *PlatformSpec `json:"platform,omitempty"`
	// +optional
	Backup *BackupSpec `json:"backup,omitempty"`
	// Hsm lists the hardware security modules the PKCS#11 provider reaches.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=16
	Hsm []HsmProfile `json:"hsm,omitempty"`
	// Logging holds the components that log at debug level for a while.
	// +optional
	Logging *LoggingSpec `json:"logging,omitempty"`
}

// FirstNode returns the first node of the cluster, the appliance that was set up first, or nil when there is none.
func (s *ApplianceSpec) FirstNode() *ClusterNode {
	if len(s.Cluster.Nodes) == 0 {
		return nil
	}
	return &s.Cluster.Nodes[0]
}

// NodeNamed returns the node of the cluster with the host name name, or nil when there is none.
func (s *ApplianceSpec) NodeNamed(name string) *ClusterNode {
	for i := range s.Cluster.Nodes {
		if s.Cluster.Nodes[i].HostName == name {
			return &s.Cluster.Nodes[i]
		}
	}
	return nil
}

// HostName returns the host name of the first node, or "" when there is none.
func (s *ApplianceSpec) HostName() string {
	if n := s.FirstNode(); n != nil {
		return n.HostName
	}
	return ""
}

// ClusterSpec describes the nodes of the appliance and the address the cluster is reached at.
type ClusterSpec struct {
	// +optional
	Address ClusterAddress `json:"address,omitempty"`
	// Nodes are the nodes of the cluster, the first node first.
	// +listType=map
	// +listMapKey=hostName
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=7
	// +kubebuilder:validation:XValidation:rule="self.all(a, self.exists_one(b, b.hostName.split('.')[0] == a.hostName.split('.')[0]))",message="node host names must differ in their first label, which is the Kubernetes node name"
	Nodes []ClusterNode `json:"nodes"`
}

// ClusterAddress is the address the cluster is reached at: a virtual IPv4 address the nodes share, with a second one
// for the console, or a DNS name that resolves to the nodes. Neither set is the address of the first node.
// +kubebuilder:validation:XValidation:rule="!has(self.virtual) || size(self.virtual) == 0 || !has(self.external) || size(self.external) == 0",message="cluster.address takes virtual or external, not both"
// +kubebuilder:validation:XValidation:rule="!has(self.externalAddress) || size(self.externalAddress) == 0 || (has(self.external) && size(self.external) > 0)",message="cluster.address.externalAddress needs external"
// +kubebuilder:validation:XValidation:rule="!has(self.console) || size(self.console) == 0 || (has(self.virtual) && size(self.virtual) > 0 && self.console != self.virtual)",message="cluster.address.console needs virtual and must differ from it"
type ClusterAddress struct {
	// +optional
	// +kubebuilder:validation:MaxLength=15
	// +kubebuilder:validation:XValidation:rule="self == '' || (isIP(self) && ip(self).family() == 4)",message="cluster.address.virtual must be an IPv4 address"
	Virtual string `json:"virtual,omitempty"`
	// Console is the virtual IPv4 address of the console, announced apart from Virtual.
	// +optional
	// +kubebuilder:validation:MaxLength=15
	// +kubebuilder:validation:XValidation:rule="self == '' || (isIP(self) && ip(self).family() == 4)",message="cluster.address.console must be an IPv4 address"
	Console string `json:"console,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^([a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?(\.[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)+)?$`
	// +kubebuilder:validation:XValidation:rule="!isIP(self)",message="cluster.address.external must be a DNS name, not an IP address"
	External string `json:"external,omitempty"`
	// ExternalAddress is the address the nodes resolve the external name to; empty leaves the name to DNS.
	// +optional
	// +kubebuilder:validation:MaxLength=15
	// +kubebuilder:validation:XValidation:rule="self == '' || (isIP(self) && ip(self).family() == 4)",message="cluster.address.externalAddress must be an IPv4 address"
	ExternalAddress string `json:"externalAddress,omitempty"`
}

// Host returns the virtual address or the external name, "" when neither is set.
func (c ClusterAddress) Host() string {
	if c.Virtual != "" {
		return c.Virtual
	}
	return c.External
}

// NodeRole is the part a node plays in the cluster.
// +kubebuilder:validation:Enum=voting;worker
type NodeRole string

// Roles of ClusterNode.Role.
const (
	// NodeRoleVoting is a control-plane node with an etcd member that also runs workloads.
	NodeRoleVoting NodeRole = "voting"
	// NodeRoleWorker runs workloads only.
	NodeRoleWorker NodeRole = "worker"
)

// ClusterNode is the network identity, role and placement tags of one node. The host name names the entry; the
// address is fixed once set.
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.address) || size(oldSelf.address) == 0 || (has(self.address) && self.address == oldSelf.address)",message="a node's address cannot be changed once set"
type ClusterNode struct {
	// HostName is the fully qualified host name of the node. Talos registers the node in Kubernetes under the
	// first label of this name.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?(\.[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)+$`
	HostName string `json:"hostName"`
	// Address is the node address in CIDR notation; empty means DHCP.
	// +optional
	// +kubebuilder:validation:MaxLength=49
	// +kubebuilder:validation:XValidation:rule="self == '' || (isCIDR(self) && cidr(self).ip().family() == 4)",message="node address must be empty or an IPv4 CIDR"
	Address string `json:"address,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxLength=45
	// +kubebuilder:validation:XValidation:rule="self == '' || (isIP(self) && ip(self).family() == 4)",message="node gateway must be empty or an IPv4 address"
	Gateway string `json:"gateway,omitempty"`
	// Role is set by the manager when the node joins.
	// +optional
	Role NodeRole `json:"role,omitempty"`
	// Tags are short names that place connectors on the node.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([a-z0-9-]{0,29}[a-z0-9])?$`
	Tags []string `json:"tags,omitempty"`
	// Maintenance marks the node as taken out of service by the administrator.
	// +optional
	Maintenance bool `json:"maintenance,omitempty"`
}

// Voting reports whether the node is a voting node; a node without a role is the first node, set up before roles.
func (n ClusterNode) Voting() bool {
	return n.Role != NodeRoleWorker
}

// HSM kinds of HsmProfile.Kind.
const (
	// HsmKindUSB is a device plugged into a node.
	HsmKindUSB = "usb"
	// HsmKindNetwork is a module reached over the network, placed by tag or on any node.
	HsmKindNetwork = "network"
)

// HSM vendors of HsmProfile.Vendor.
const (
	HsmVendorYubiHSM = "yubihsm"
	HsmVendorSoftHSM = "softhsm"
	HsmVendorUtimaco = "utimaco"
	HsmVendorNShield = "nshield"
)

// HsmProfile is one hardware security module. A USB profile names the node the device is plugged into; a network
// profile may name a tag to place its connector on. The PIN is never part of the spec: SecretRef names the Secret
// that holds it. A network profile of a commercial vendor names the vendor's sidecar image by digest, its connection
// settings, and the Secret holding the vendor files the administrator uploaded.
type HsmProfile struct {
	// Name names the profile; its connector is hsm-<name>.
	// +kubebuilder:validation:MaxLength=40
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]{0,38}[a-z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="!(self in ['liveness', 'readiness'])",message="liveness and readiness are reserved by the provider"
	Name string `json:"name"`
	// +kubebuilder:validation:Enum=usb;network
	Kind string `json:"kind"`
	// +kubebuilder:validation:Enum=yubihsm;softhsm;utimaco;nshield
	Vendor string `json:"vendor"`
	// Node is the host name of the node a USB device is plugged into.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	Node string `json:"node,omitempty"`
	// Serial is the serial number of a USB device, which tells it from the other devices on its node.
	// +optional
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^[0-9]*$`
	Serial string `json:"serial,omitempty"`
	// NodeTag is a tag of a node the connector of a network profile runs on.
	// +optional
	// +kubebuilder:validation:MaxLength=31
	NodeTag string `json:"nodeTag,omitempty"`
	// SecretRef is the name of the Secret that holds the PIN.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^([a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)?$`
	SecretRef string `json:"secretRef,omitempty"`
	// Image is the vendor's sidecar image, pinned by digest: <repository>[:tag]@sha256:<digest>.
	// +optional
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern=`^([^@\s]+@sha256:[a-f0-9]{64})?$`
	Image string `json:"image,omitempty"`
	// Settings are the vendor's connection settings; they hold no secret.
	// +optional
	// +kubebuilder:validation:MaxProperties=8
	Settings map[string]string `json:"settings,omitempty"`
	// FilesRef is the name of the Secret that holds the uploaded vendor files.
	// +optional
	// +kubebuilder:validation:MaxLength=56
	// +kubebuilder:validation:Pattern=`^([a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)?$`
	FilesRef string `json:"filesRef,omitempty"`
}

// DNSSpec lists the DNS servers.
type DNSSpec struct {
	// +optional
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:MaxLength=45
	// +kubebuilder:validation:items:XValidation:rule="isIP(self)",message="dns.servers entries must be IP addresses"
	Servers []string `json:"servers,omitempty"`
}

// NTPSpec lists the NTP servers.
type NTPSpec struct {
	// +optional
	Servers []string `json:"servers,omitempty"`
}

// ProxySpec is the outbound HTTP proxy configuration.
type ProxySpec struct {
	// +optional
	HTTP string `json:"http,omitempty"`
	// +optional
	HTTPS string `json:"https,omitempty"`
	// +optional
	NoProxy string `json:"noProxy,omitempty"`
}

// TLSSpec selects the certificate served by the platform.
// +kubebuilder:validation:XValidation:rule="self.source != 'secret' || (has(self.secretRef) && size(self.secretRef) > 0)",message="tls.secretRef is required when tls.source is secret"
type TLSSpec struct {
	// +kubebuilder:validation:Enum=builtin;secret;acme
	// +kubebuilder:default=builtin
	// +optional
	Source string `json:"source,omitempty"`
	// SecretRef names the Secret holding the certificate when Source is secret.
	// +optional
	SecretRef string `json:"secretRef,omitempty"`
	// ACME configures the automatic certificate when Source is acme.
	// +optional
	ACME *ACMESpec `json:"acme,omitempty"`
}

// Solvers of ACMESolver.Type.
const (
	ACMESolverHTTP01 = "http01"
	ACMESolverDNS01  = "dns01"
)

// ACMESpec is the ACME server the platform certificate is requested from: the one at DirectoryURL, or ILM through
// ILMProfile. Exactly one of them is set.
type ACMESpec struct {
	// DirectoryURL is the https directory of a custom ACME server.
	// +optional
	DirectoryURL string `json:"directoryUrl,omitempty"`
	// Email is the contact of the ACME account.
	// +optional
	Email string `json:"email,omitempty"`
	// EABKeyID is the key ID of the external account binding.
	// +optional
	EABKeyID string `json:"eabKeyId,omitempty"`
	// EABSecretRef names the Secret that holds the binding's HMAC key under the key hmac.
	// +optional
	EABSecretRef *corev1.LocalObjectReference `json:"eabSecretRef,omitempty"`
	// CABundle is the PEM bundle that signs the ACME server's certificate.
	// +optional
	CABundle []byte `json:"caBundle,omitempty"`
	// Solver proves control of the host names; ILMProfile ignores it.
	// +optional
	Solver ACMESolver `json:"solver,omitempty"`
	// ILMProfile requests the certificate from the ACME profile of this appliance's ILM.
	// +optional
	ILMProfile *ILMACMEProfile `json:"ilmProfile,omitempty"`
}

// ACMESolver is the challenge that proves control of a host name.
type ACMESolver struct {
	// +kubebuilder:validation:Enum=http01;dns01
	// +kubebuilder:default=http01
	// +optional
	Type string `json:"type,omitempty"`
	// DNS01 configures the DNS provider when Type is dns01.
	// +optional
	DNS01 *DNS01Solver `json:"dns01,omitempty"`
}

// DNS01Solver is a DNS provider that answers the DNS-01 challenge.
type DNS01Solver struct {
	// Provider is one of cert-manager's DNS-01 providers: rfc2136, cloudflare, route53, azuredns, clouddns,
	// digitalocean, acmedns or akamai.
	Provider string `json:"provider"`
	// Config holds the provider's settings that are not secret.
	// +optional
	Config map[string]string `json:"config,omitempty"`
	// CredentialsSecretRef names the Secret that holds the provider's secret settings.
	// +optional
	CredentialsSecretRef *corev1.LocalObjectReference `json:"credentialsSecretRef,omitempty"`
}

// ILMACMEProfile is the ACME profile of ILM that issues the certificate.
type ILMACMEProfile struct {
	RAProfileUUID    string `json:"raProfileUuid"`
	VaultUUID        string `json:"vaultUuid"`
	VaultProfileUUID string `json:"vaultProfileUuid"`
	// ProfileName is the name of the ACME profile in ILM.
	// +kubebuilder:default=appliance
	// +optional
	ProfileName string `json:"profileName,omitempty"`
}

// SecretKeyRef references a key of a Secret.
type SecretKeyRef struct {
	Name string `json:"name"`
	Key  string `json:"key"`
}

// Keys of the credentials Secrets that RegistrySpec.CredentialsRef and MailSpec.CredentialsRef name.
const (
	CredentialsUsernameKey = "username"
	CredentialsPasswordKey = "password"
)

// RegistrySpec is a container registry with optional credentials.
type RegistrySpec struct {
	Host string `json:"host"`
	// CredentialsRef names the Secret holding the registry credentials.
	// +optional
	CredentialsRef string `json:"credentialsRef,omitempty"`
}

// MailSpec is the outbound SMTP configuration.
type MailSpec struct {
	Host string `json:"host"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`
	// +kubebuilder:validation:Enum=none;starttls;tls
	Security string `json:"security"`
	From     string `json:"from"`
	// CredentialsRef names the Secret holding the SMTP credentials.
	// +optional
	CredentialsRef string `json:"credentialsRef,omitempty"`
}

// PlatformSpec selects the ILM platform to install.
type PlatformSpec struct {
	// +optional
	ILMVersion string `json:"ilmVersion,omitempty"`
	// +optional
	HostName string `json:"hostName,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=name
	Components []ComponentSpec `json:"components,omitempty"`
	// Database is the external database ILM uses; unset is the managed one.
	// +optional
	Database *ExternalDatabase `json:"database,omitempty"`
	// Messaging is the external message broker ILM uses; unset is the managed one.
	// +optional
	Messaging *ExternalMessaging `json:"messaging,omitempty"`
	// Identity is the external OIDC provider ILM signs users in with; unset is the managed Keycloak.
	// +optional
	Identity *ExternalIdentity `json:"identity,omitempty"`
	// Utils installs the utils service.
	// +optional
	Utils bool `json:"utils,omitempty"`
	// CBOM installs the CBOM repository ILM keeps CBOMs in.
	// +optional
	CBOM *CBOMSpec `json:"cbom,omitempty"`
}

// ComponentSpec is a platform component the administrator chose.
type ComponentSpec struct {
	Name string `json:"name"`
	// NodeTag places a connector on the nodes with this tag; empty runs it on any node.
	// +optional
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9-]{0,29}[a-z0-9])?$`
	NodeTag string `json:"nodeTag,omitempty"`
}

// TagLabelPrefix starts the label that marks a Kubernetes node with one of its tags: the label TagLabelPrefix+<tag>
// is "true" on the nodes with the tag.
const TagLabelPrefix = "appliance.otilm.com/tag-"

// TagLabel is the node label of tag.
func TagLabel(tag string) string { return TagLabelPrefix + tag }

// ComponentNames returns the names of the chosen components, in order.
func (p *PlatformSpec) ComponentNames() []string {
	names := make([]string, len(p.Components))
	for i, c := range p.Components {
		names[i] = c.Name
	}
	return names
}

// Stores of CBOMSpec.Storage.
const (
	CBOMStorageAppliance = "appliance"
	CBOMStorageS3        = "s3"
)

// Keys of the credentials Secret that CBOMSpec.CredentialsRef names.
const (
	CredentialsAccessKey = "accessKey"
	CredentialsSecretKey = "secretKey"
)

// CBOMSpec is the CBOM repository. Turned off, the repository goes; the store on the appliance keeps running with the
// CBOMs stored before, which backups still hold.
// +kubebuilder:validation:XValidation:rule="self.storage == 's3' ? has(self.s3) && has(self.credentialsRef) && size(self.credentialsRef) > 0 : !has(self.s3) && (!has(self.credentialsRef) || size(self.credentialsRef) == 0)",message="cbom s3 and credentialsRef must be set exactly when storage is s3"
type CBOMSpec struct {
	// +optional
	Enabled bool `json:"enabled,omitempty"`
	// Storage is the S3 store of the CBOMs: one on the appliance's data volume, or an external one.
	// +kubebuilder:validation:Enum=appliance;s3
	Storage string `json:"storage"`
	// S3 is the external bucket; its Prefix is not used.
	// +optional
	S3 *S3Target `json:"s3,omitempty"`
	// CredentialsRef names the Secret in the appliance namespace holding accessKey and secretKey of the external
	// bucket.
	// +optional
	CredentialsRef string `json:"credentialsRef,omitempty"`
}

// CredentialsClientSecretKey is the key of the Secret that ExternalIdentity.CredentialsRef names; the Secrets of
// ExternalDatabase and ExternalMessaging use CredentialsUsernameKey and CredentialsPasswordKey.
const CredentialsClientSecretKey = "clientSecret"

// Keys of the Secret that ExternalIdentity.CredentialsRef names that hold the issuer and the client ID its client
// secret was given for; the manager sends the client secret to ILM only with that issuer and client ID.
const (
	CredentialsIssuerKey   = "issuer"
	CredentialsClientIDKey = "clientID"
)

// TLS modes of ExternalDatabase.TLSMode, as libpq and pgjdbc name them.
const (
	DatabaseTLSDisable    = "disable"
	DatabaseTLSRequire    = "require"
	DatabaseTLSVerifyFull = "verify-full"
)

// CAKey is the key of the PEM CA bundle in the Secret that ExternalDatabase.CA and ExternalMessaging.CA name.
const CAKey = "ca.crt"

// ExternalDatabase is a PostgreSQL database outside the appliance.
// +kubebuilder:validation:XValidation:rule="!has(self.tlsMode) || self.tlsMode != 'verify-full' || has(self.ca)",message="database.ca is required when tlsMode is verify-full"
type ExternalDatabase struct {
	// Host is a host name or an IPv4 address.
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9._-]{1,253}$`
	Host string `json:"host"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`
	// Name is the database; its characters are safe in a JDBC URL.
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_$.-]{1,63}$`
	Name string `json:"name"`
	// CredentialsRef names the Secret in the appliance namespace holding the user name and the password.
	// +kubebuilder:validation:MinLength=1
	CredentialsRef string `json:"credentialsRef"`
	// TLSMode is the sslmode of the connection; empty leaves the drivers' default, which uses TLS when the server
	// offers it without verifying the server.
	// +optional
	// +kubebuilder:validation:Enum=disable;require;verify-full
	TLSMode string `json:"tlsMode,omitempty"`
	// CA references the PEM CA bundle that signs the server's certificate; verify-full needs it.
	// +optional
	CA *SecretKeyRef `json:"ca,omitempty"`
}

// ExternalMessaging is a RabbitMQ broker outside the appliance.
// +kubebuilder:validation:XValidation:rule="(has(self.tls) && self.tls) == has(self.ca)",message="messaging.ca is required exactly when tls is set"
type ExternalMessaging struct {
	// Host is a host name or an IPv4 address.
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9._-]{1,253}$`
	Host string `json:"host"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`
	// +optional
	// +kubebuilder:validation:MaxLength=255
	VirtualHost string `json:"virtualHost,omitempty"`
	// CredentialsRef names the Secret in the appliance namespace holding the user name and the password.
	// +kubebuilder:validation:MinLength=1
	CredentialsRef string `json:"credentialsRef"`
	// TLS connects with AMQPS to Port, verifying the server against CA.
	// +optional
	TLS bool `json:"tls,omitempty"`
	// CA references the PEM CA bundle that signs the broker's certificate; TLS needs it.
	// +optional
	CA *SecretKeyRef `json:"ca,omitempty"`
}

// ExternalIdentity is an OIDC provider outside the appliance.
type ExternalIdentity struct {
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^https://`
	Issuer string `json:"issuer"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	ClientID string `json:"clientId"`
	// +optional
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=255
	Scopes []string `json:"scopes,omitempty"`
	// Audiences are the audiences ILM accepts in the provider's tokens; none accepts any token of the issuer.
	// +optional
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MaxLength=255
	Audiences []string `json:"audiences,omitempty"`
	// CredentialsRef names the Secret in the appliance namespace holding the client secret.
	// +kubebuilder:validation:MinLength=1
	CredentialsRef string `json:"credentialsRef"`
}

// BackupSpec configures the targets that receive copies of the backups.
type BackupSpec struct {
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=16
	Targets []BackupTarget `json:"targets,omitempty"`
}

// BackupTarget is a place that receives scheduled backups. Exactly the block matching Type is set.
// +kubebuilder:validation:XValidation:rule="self.type == 's3' ? has(self.s3) : !has(self.s3)",message="backup target s3 must be set exactly when type is s3"
// +kubebuilder:validation:XValidation:rule="self.type == 'sftp' ? has(self.sftp) : !has(self.sftp)",message="backup target sftp must be set exactly when type is sftp"
// +kubebuilder:validation:XValidation:rule="self.type == 'nfs' ? has(self.nfs) : !has(self.nfs)",message="backup target nfs must be set exactly when type is nfs"
type BackupTarget struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`
	// +kubebuilder:validation:Enum=s3;sftp;nfs
	Type string `json:"type"`
	// Schedule is a five-field cron expression; empty selects the default schedule.
	// +optional
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^(\s*\S+(\s+\S+){4}\s*)?$`
	Schedule string `json:"schedule,omitempty"`
	// TimeZone is the IANA time zone of Schedule; empty selects the default zone.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	TimeZone string `json:"timeZone,omitempty"`
	// Retention is the number of backups kept on the target.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=365
	Retention int32 `json:"retention"`
	// +optional
	S3 *S3Target `json:"s3,omitempty"`
	// +optional
	SFTP *SFTPTarget `json:"sftp,omitempty"`
	// +optional
	NFS *NFSTarget `json:"nfs,omitempty"`
	// CredentialsRef names the Secret in the appliance namespace holding the target credentials: accessKey and
	// secretKey for s3, password or privateKey for sftp.
	// +optional
	CredentialsRef string `json:"credentialsRef,omitempty"`
}

// S3Target is an S3 compatible bucket.
type S3Target struct {
	Endpoint string `json:"endpoint"`
	Bucket   string `json:"bucket"`
	// +optional
	Prefix string `json:"prefix,omitempty"`
	// +optional
	Region string `json:"region,omitempty"`
	// CA references the Secret key holding the PEM CA bundle that signs the endpoint certificate.
	// +optional
	CA *SecretKeyRef `json:"ca,omitempty"`
}

// SFTPTarget is a directory on an SFTP server.
type SFTPTarget struct {
	Host string `json:"host"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32  `json:"port"`
	Path string `json:"path"`
	User string `json:"user"`
	// HostKey is the SHA256 fingerprint of the server's host key, as printed by ssh-keygen -l.
	// +kubebuilder:validation:Pattern=`^SHA256:.+$`
	HostKey string `json:"hostKey"`
}

// NFSTarget is a directory on an NFS export.
type NFSTarget struct {
	Server string `json:"server"`
	Export string `json:"export"`
	// +optional
	Path string `json:"path,omitempty"`
	// +optional
	// +kubebuilder:validation:Enum="3";"4.1";"4.2"
	Version string `json:"version,omitempty"`
}

// Versions are the component versions running on the appliance.
type Versions struct {
	// +optional
	Appliance string `json:"appliance,omitempty"`
	// +optional
	Talos string `json:"talos,omitempty"`
	// +optional
	Kubernetes string `json:"kubernetes,omitempty"`
	// +optional
	Operator string `json:"operator,omitempty"`
	// +optional
	ILM string `json:"ilm,omitempty"`
	// PlatformBundle is the version of the platform bundle that is running.
	// +optional
	PlatformBundle string `json:"platformBundle,omitempty"`
	// RequiredManager is the version of the release a system update installed once it passed its point of no return.
	// The manager of any other version holds the add-on pass: its add-ons are not for the upgraded Kubernetes. It is
	// kept across later updates and restores in place.
	// +optional
	RequiredManager string `json:"requiredManager,omitempty"`
}

// ApplianceStatus is the observed state of the appliance.
type ApplianceStatus struct {
	// +kubebuilder:validation:Enum=part1;part2;complete;restore
	// +optional
	Setup string `json:"setup,omitempty"`
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// +optional
	Versions Versions `json:"versions,omitempty"`
	// +optional
	NodeAddress string `json:"nodeAddress,omitempty"`
	// +optional
	RebootRequired bool `json:"rebootRequired,omitempty"`
	// DataVolume is the size and free space of the data volume; unset while the manager cannot read it.
	// +optional
	DataVolume *VolumeStatus `json:"dataVolume,omitempty"`
	// RecoveryKit describes the latest recovery kit; unset until one is issued.
	// +optional
	RecoveryKit *RecoveryKitStatus `json:"recoveryKit,omitempty"`
	// Backup reports the local backups and the state of every target.
	// +optional
	Backup *BackupStatus `json:"backup,omitempty"`
	// LastRestoreTest is when a restore test last succeeded.
	// +optional
	LastRestoreTest *metav1.Time `json:"lastRestoreTest,omitempty"`
	// SetupStartedAt is when wizard part 1 was submitted.
	// +optional
	SetupStartedAt *metav1.Time `json:"setupStartedAt,omitempty"`
	// Restore is the latest restore of a backup; unset until one starts.
	// +optional
	Restore *RestoreStatus `json:"restore,omitempty"`
	// Connectors is the state of every chosen connector, with the problem of a failed one.
	// +listType=map
	// +listMapKey=name
	// +optional
	Connectors []ConnectorState `json:"connectors,omitempty"`
	// Updates lists the bundles that can be loaded and the ones loaded; unset until the first check or load.
	// +optional
	Updates *UpdatesStatus `json:"updates,omitempty"`
	// Update is the latest update or rollback; unset until one starts.
	// +optional
	Update *UpdateStatus `json:"update,omitempty"`
	// Cluster is the observed state of the nodes; unset until the manager first reads it.
	// +optional
	Cluster *ClusterStatus `json:"cluster,omitempty"`
	// Hsm is the state of every HSM profile.
	// +listType=map
	// +listMapKey=name
	// +optional
	Hsm []HsmProfileStatus `json:"hsm,omitempty"`
}

// HsmProfileStatus is the observed state of one HSM profile and its connector.
type HsmProfileStatus struct {
	// Name is the name of the HSM profile.
	Name string `json:"name"`
	// Available is set while the profile's node is in the cluster, its device is present and its connector is ready.
	Available bool `json:"available"`
	// DevicePresent tells whether the profile's node advertises a USB device; unset for a network profile.
	// +optional
	DevicePresent *bool `json:"devicePresent,omitempty"`
	// Token is the provider's status of the profile's token, such as UP or DOWN; empty while it is unknown.
	// +optional
	Token string `json:"token,omitempty"`
	// LastRecovery is when the manager last recreated the connector's pod.
	// +optional
	LastRecovery *metav1.Time `json:"lastRecovery,omitempty"`
	// Reason tells why the profile is not available; empty while it is.
	// +optional
	Reason string `json:"reason,omitempty"`
}

// ClusterStatus is the observed state of the cluster's nodes and of the nodes that hold its shared roles, each by host
// name.
type ClusterStatus struct {
	// +listType=map
	// +listMapKey=hostName
	// +optional
	Nodes []NodeStatus `json:"nodes,omitempty"`
	// AddressHolder is the node that holds the virtual address.
	// +optional
	AddressHolder string `json:"addressHolder,omitempty"`
	// ConsoleAddressHolder is the node that holds the console address.
	// +optional
	ConsoleAddressHolder string `json:"consoleAddressHolder,omitempty"`
	// AddressChange is the latest change of the cluster address; unset until one starts.
	// +optional
	AddressChange *AddressChange `json:"addressChange,omitempty"`
	// Join is the latest addition of nodes; unset until one starts.
	// +optional
	Join *NodeJoin `json:"join,omitempty"`
	// Action is the latest action on a node or on the whole cluster; unset until one starts.
	// +optional
	Action *NodeAction `json:"action,omitempty"`
	// Replacing is the host name of a voting node a replace took out of the cluster nodes, until a voting node joins
	// in its place; the platform keeps the sizing of the replaced node until then.
	// +optional
	Replacing string `json:"replacing,omitempty"`
	// Leader is the node that runs the leading manager.
	// +optional
	Leader string `json:"leader,omitempty"`
	// DatabasePrimary is the node that runs the PostgreSQL primary.
	// +optional
	DatabasePrimary string `json:"databasePrimary,omitempty"`
}

// AddressInUse returns the cluster address clients are given: the address of the latest change once it is done, until
// then the one in use when it started, unless that is a virtual address the change no longer announces; "" before any
// change is done and while no address in use answers.
func (s *ClusterStatus) AddressInUse() string {
	switch {
	case s == nil || s.AddressChange == nil:
		return ""
	case s.AddressChange.Step != AddressStepDone:
		return s.AddressChange.announcedInUse()
	}
	return s.AddressChange.Address.Host()
}

// announcedInUse returns InUse, or "" when it is the previous virtual address, whose announcement the change removes.
func (c *AddressChange) announcedInUse() string {
	if c.InUse == c.Previous.Virtual && c.InUse != c.Address.Virtual {
		return ""
	}
	return c.InUse
}

// Steps of an address change, in the order they run.
const (
	// AddressStepAnnounce creates the Cilium objects of a virtual address, or removes them for another address.
	AddressStepAnnounce = "announce"
	// AddressStepReachable waits until the virtual address answers on the API server's port and the console address on the
	// console's.
	AddressStepReachable = "reachable"
	// AddressStepEndpoint gives every node the address as its cluster endpoint and API server certificate name.
	AddressStepEndpoint = "endpoint"
	// AddressStepReady waits until the add-ons and the platform are ready again after the API servers restarted.
	AddressStepReady = "ready"
	AddressStepDone  = "done"
)

// AddressChange is a change of the cluster address, resumed from its step after a restart.
type AddressChange struct {
	// Address is the cluster address the change sets.
	Address ClusterAddress `json:"address"`
	// Previous is the cluster address before the change, which a change failing before its endpoint step restores.
	// +optional
	Previous ClusterAddress `json:"previous,omitempty"`
	// InUse is the cluster address clients were given when the change started, which they keep until it is done;
	// unset when none was.
	// +optional
	InUse string `json:"inUse,omitempty"`
	// +kubebuilder:validation:Enum=announce;reachable;endpoint;ready;done
	Step string `json:"step"`
	// Failure is a fixed reason the change stopped at its step; unset while it runs and once it is done.
	// +optional
	Failure   string      `json:"failure,omitempty"`
	StartedAt metav1.Time `json:"startedAt"`
	// +optional
	StartedBy string `json:"startedBy,omitempty"`
}

// Running reports whether the change has neither ended nor failed.
func (c *AddressChange) Running() bool {
	return c != nil && c.Step != AddressStepDone && c.Failure == ""
}

// Steps of a joining node, in the order they run; a worker has no etcd, copies and sizing steps.
const (
	// JoinStepConfigure sends the node its configuration through its first-boot service.
	JoinStepConfigure = "configure"
	// JoinStepInstall waits until the node installed and registered in Kubernetes.
	JoinStepInstall = "install"
	// JoinStepEtcd waits until the node's etcd member is a healthy voter.
	JoinStepEtcd = "etcd"
	// JoinStepReady waits until the node, its API server, manager and registry are ready, and records the node; a worker also waits for its Cilium agent pod to be Ready.
	JoinStepReady = "ready"
	// JoinStepCopies waits until the leader's files are copied to the node.
	JoinStepCopies = "copies"
	// JoinStepSizing waits, once the cluster has three voting nodes, until the Platform is sized for them.
	JoinStepSizing = "sizing"
	JoinStepDone   = "done"
)

// NodeJoin is an addition of nodes, which join one after the other; it is resumed from their steps after a restart.
type NodeJoin struct {
	Nodes     []JoiningNode `json:"nodes"`
	StartedAt metav1.Time   `json:"startedAt"`
	// +optional
	StartedBy string `json:"startedBy,omitempty"`
}

// JoiningNode is a node of an addition of nodes. It holds nothing secret: the setup code stays in memory.
type JoiningNode struct {
	HostName string `json:"hostName"`
	// SetupAddress is where the node's first-boot service was reached.
	SetupAddress string `json:"setupAddress"`
	// Fingerprint is the SHA-256 fingerprint of the first-boot service's certificate the administrator confirmed.
	Fingerprint string `json:"fingerprint"`
	// Address is the static node address in CIDR notation; empty keeps the address DHCP delivers.
	// +optional
	Address string `json:"address,omitempty"`
	// +optional
	Gateway string `json:"gateway,omitempty"`
	// +optional
	Tags []string `json:"tags,omitempty"`
	// Role is set when the node's turn comes.
	// +optional
	Role NodeRole `json:"role,omitempty"`
	// Step is the step that runs, or failed with Failure; unset while the node waits for its turn.
	// +optional
	// +kubebuilder:validation:Enum=configure;install;etcd;ready;copies;sizing;done
	Step string `json:"step,omitempty"`
	// Failure is a fixed reason the node stopped at its step.
	// +optional
	Failure string `json:"failure,omitempty"`
	// SentAt is when the configuration was sent; the time-outs of the install and the etcd steps run from it.
	// +optional
	SentAt *metav1.Time `json:"sentAt,omitempty"`
}

// Running reports whether the addition has neither ended nor failed.
func (j *NodeJoin) Running() bool {
	if j == nil {
		return false
	}
	done := true
	for _, n := range j.Nodes {
		if n.Failure != "" {
			return false
		}
		done = done && n.Step == JoinStepDone
	}
	return !done
}

// Actions on a node, and on the whole cluster.
const (
	// NodeActionDrain moves the database primary away, cordons the node and evicts its pods, for maintenance.
	NodeActionDrain = "drain"
	// NodeActionUndrain takes the node back into service.
	NodeActionUndrain = "undrain"
	// NodeActionReboot reboots the node, a voting node drained first and taken back into service once it is back.
	NodeActionReboot = "reboot"
	// NodeActionShutdown shuts the node down, a voting node drained first.
	NodeActionShutdown = "shutdown"
	// NodeActionRemove drains the node, removes it from etcd and the cluster and resets it to maintenance mode.
	NodeActionRemove = "remove"
	// NodeActionReplace removes a node that is down from etcd and the cluster without reaching it.
	NodeActionReplace = "replace"
	// NodeActionShutdownCluster shuts every node down: the workers, then the voting nodes, the leader's node last.
	NodeActionShutdownCluster = "shutdownCluster"
)

// Steps of a node action; each action runs some of them, in its order.
const (
	// ActionStepSwitchover makes a replica on another node the database primary when the node holds it.
	ActionStepSwitchover = "switchover"
	// ActionStepCordon marks the node as in maintenance and unschedulable.
	ActionStepCordon = "cordon"
	// ActionStepEvict evicts the node's pods, respecting their disruption budgets.
	ActionStepEvict = "evict"
	// ActionStepCopies moves the platform's copies of data off the node, shrinking the platform below three voting
	// nodes first.
	ActionStepCopies = "copies"
	// ActionStepEtcd removes the node's etcd member.
	ActionStepEtcd = "etcd"
	// ActionStepReset wipes the node and returns it to maintenance mode.
	ActionStepReset = "reset"
	// ActionStepReboot reboots the node and waits until it is back.
	ActionStepReboot = "reboot"
	// ActionStepShutdown shuts the node down.
	ActionStepShutdown = "shutdown"
	// ActionStepNode deletes the node's Kubernetes node and peer certificate and closes the connections to its manager.
	ActionStepNode = "node"
	// ActionStepEntry removes the node from the cluster nodes of the spec.
	ActionStepEntry = "entry"
	// ActionStepUncordon takes the node out of maintenance and makes it schedulable.
	ActionStepUncordon = "uncordon"
	// ActionStepWorkers shuts the workers down.
	ActionStepWorkers = "workers"
	// ActionStepVoting shuts the voting nodes down.
	ActionStepVoting = "voting"
	ActionStepDone   = "done"
)

// NodeAction is an action on a node or on the whole cluster, resumed from its step after a restart.
type NodeAction struct {
	// +kubebuilder:validation:Enum=drain;undrain;reboot;shutdown;remove;replace;shutdownCluster
	Action string `json:"action"`
	// Node is the host name of the node; unset for an action on the whole cluster.
	// +optional
	Node string `json:"node,omitempty"`
	// Role, Address, Gateway and Tags are those of the node when the action started, which Add node offers after a
	// replacement.
	// +optional
	Role NodeRole `json:"role,omitempty"`
	// +optional
	Address string `json:"address,omitempty"`
	// +optional
	Gateway string `json:"gateway,omitempty"`
	// +optional
	Tags []string `json:"tags,omitempty"`
	// Stray marks a node that is an etcd member or a Kubernetes node without an entry among the cluster nodes.
	// +optional
	Stray bool `json:"stray,omitempty"`
	// Drains marks a reboot or shutdown that drains the node first.
	// +optional
	Drains bool `json:"drains,omitempty"`
	// +kubebuilder:validation:Enum=switchover;cordon;evict;copies;etcd;reset;reboot;shutdown;node;entry;uncordon;workers;voting;done
	Step string `json:"step"`
	// Failure is a fixed reason the action stopped at its step; unset while it runs and once it is done.
	// +optional
	Failure string `json:"failure,omitempty"`
	// BootID is the node's boot ID before its reboot; the node is back once it boots with another.
	// +optional
	BootID string `json:"bootID,omitempty"`
	// RequestedAt is when the reboot, shutdown or reset of the step was requested; a resumed step does not request
	// it again.
	// +optional
	RequestedAt *metav1.Time `json:"requestedAt,omitempty"`
	StartedAt   metav1.Time  `json:"startedAt"`
	// +optional
	StartedBy string `json:"startedBy,omitempty"`
}

// Running reports whether the action has neither ended nor failed.
func (a *NodeAction) Running() bool {
	return a != nil && a.Step != ActionStepDone && a.Failure == ""
}

// NodeStatus is the observed state of one node.
type NodeStatus struct {
	HostName string `json:"hostName"`
	// +optional
	Role NodeRole `json:"role,omitempty"`
	// +optional
	Address string `json:"address,omitempty"`
	// Ready is the node's Kubernetes Ready condition.
	// +optional
	Ready bool `json:"ready,omitempty"`
	// EtcdHealthy tells whether the node's etcd member is healthy; a worker has none.
	// +optional
	EtcdHealthy bool `json:"etcdHealthy,omitempty"`
	// +optional
	Talos string `json:"talos,omitempty"`
	// +optional
	Kubernetes string `json:"kubernetes,omitempty"`
	// +optional
	CPUs int32 `json:"cpus,omitempty"`
	// +optional
	MemoryBytes int64 `json:"memoryBytes,omitempty"`
	// DataVolume is the size and free space of the node's data volume; unset while it cannot be read.
	// +optional
	DataVolume *VolumeStatus `json:"dataVolume,omitempty"`
	// SecureBoot tells whether the node booted with Secure Boot enforced; unknown while it cannot be read.
	// +kubebuilder:validation:Enum=enabled;disabled;unknown
	// +optional
	SecureBoot string `json:"secureBoot,omitempty"`
	// Encryption tells how the node's volumes are protected, from its applied configuration: sealed to the TPM, to a
	// key derived from the node's identity that a copy of the virtual disk does not protect against, or not at
	// all; unset while it cannot be read.
	// +kubebuilder:validation:Enum=tpm;node-key;none
	// +optional
	Encryption string `json:"encryption,omitempty"`
	// PCRKeyFingerprint is the SHA-256 fingerprint of the key the node's PCR signatures are made with, to which a
	// TPM-sealed node's volumes are bound; unset while it cannot be read or the node reports none.
	// +optional
	PCRKeyFingerprint string `json:"pcrKeyFingerprint,omitempty"`
	// SigningKeyFingerprint is the SHA-256 fingerprint of the Secure Boot signing key the node was installed or joined
	// with, which its firmware enrolled; unset while it is not recorded.
	// +optional
	SigningKeyFingerprint string `json:"signingKeyFingerprint,omitempty"`
	// +optional
	// +listType=set
	Tags []string `json:"tags,omitempty"`
	// CopyBehind tells whether the node lacks some of the leader's audit log, local backups or bundle files; it is
	// caught up once it answers.
	// +optional
	CopyBehind bool `json:"copyBehind,omitempty"`
	// ConfigPending tells whether the node does not run the cluster's configuration yet; it is applied again until
	// the node takes it.
	// +optional
	ConfigPending bool `json:"configPending,omitempty"`
}

// UpdatesStatus is the state of the update bundles.
type UpdatesStatus struct {
	// LastCheck is when the online source was last checked.
	// +optional
	LastCheck *metav1.Time `json:"lastCheck,omitempty"`
	// LastCheckError is a fixed reason, never an error text of the source; unset when the last check succeeded.
	// +optional
	LastCheckError string `json:"lastCheckError,omitempty"`
	// Available are the bundles found online that are newer than what runs.
	// +optional
	Available []BundleInfo `json:"available,omitempty"`
	// Loaded are the bundles on the data volume.
	// +optional
	Loaded []BundleInfo `json:"loaded,omitempty"`
}

// BundleInfo describes one update bundle.
type BundleInfo struct {
	// +kubebuilder:validation:Enum=system;platform
	Kind    string `json:"kind"`
	Version string `json:"version"`
	Arch    string `json:"arch"`
	// ILM, Operator and MinAppliance are set for a platform bundle.
	// +optional
	ILM string `json:"ilm,omitempty"`
	// +optional
	Operator string `json:"operator,omitempty"`
	// +optional
	MinAppliance string `json:"minAppliance,omitempty"`
	// OperatorRange is set for a system bundle.
	// +optional
	OperatorRange string `json:"operatorRange,omitempty"`
	// +optional
	SizeBytes int64 `json:"sizeBytes,omitempty"`
	// +optional
	LoadedAt *metav1.Time `json:"loadedAt,omitempty"`
	// Blocked is a fixed reason the bundle cannot be installed now; unset when it can.
	// +optional
	// +kubebuilder:validation:Enum=olderThanRunning;operatorOutOfRange;needsAppliance;wrongArch;sameVersion;invalidMetadata
	Blocked string `json:"blocked,omitempty"`
	// Needs is the version that must be installed first.
	// +optional
	Needs string `json:"needs,omitempty"`
}

// UpdateStatus is the progress and outcome of an update or rollback.
type UpdateStatus struct {
	// +kubebuilder:validation:Enum=platform;system;rollback
	Kind string `json:"kind"`
	From string `json:"from"`
	To   string `json:"to"`
	// FromBundle is the platform bundle that ran before the update; empty for the release's own platform.
	// +optional
	FromBundle string `json:"fromBundle,omitempty"`
	// FromILM is the ILM version that ran before a platform update, to which a rollback goes back; a rollback keeps
	// it. Unset in the status of an update recorded before it was kept.
	// +optional
	FromILM string `json:"fromILM,omitempty"`
	// Step is the step the update is at.
	// +optional
	Step string `json:"step,omitempty"`
	// Message is a fixed text, never an error text of a component.
	// +optional
	Message string `json:"message,omitempty"`
	// Backup is the name of the backup taken before the update.
	// +optional
	Backup    string      `json:"backup,omitempty"`
	StartedAt metav1.Time `json:"startedAt"`
	// PointOfNoReturn is set once the update has asked for the new ILM version, or the health check of a system update
	// passed; from then on only a rollback, or for a system update a restore onto a fresh appliance, undoes it.
	// +optional
	PointOfNoReturn bool `json:"pointOfNoReturn,omitempty"`
	// BootID is the boot ID of the node before the reboot a system update waits for: the reboot into the new Talos,
	// or back into the old one.
	// +optional
	BootID string `json:"bootID,omitempty"`
	// Deadline is when the wait at the recorded step of a system update gives up: for the manager of the new release
	// to take the update over, for the node to boot the new Talos and come back healthy, or to boot the old Talos
	// again after a rollback.
	// +optional
	Deadline *metav1.Time `json:"deadline,omitempty"`
	// Installed is set once a system update installed the new Talos as the boot entry the next boot boots.
	// +optional
	Installed bool `json:"installed,omitempty"`
	// PreviousManager is the manager image that ran before a system update applied the manager of the new release.
	// +optional
	PreviousManager string `json:"previousManager,omitempty"`
	// PreviousAddonSteps are the add-on steps of the release a system update started from, which its pass applied:
	// while the update holds the pass, they must stay ready.
	// +optional
	PreviousAddonSteps []string `json:"previousAddonSteps,omitempty"`
	// HandBack is the fixed reason of a system update that failed before the node booted the new Talos: the manager
	// of the new release runs the previous manager again, which records the update failed with it.
	// +optional
	HandBack string `json:"handBack,omitempty"`
	// Nodes are the nodes of a cluster that a system update updates one at a time, in the order it updates them:
	// workers, voting nodes, the leader's node last. Empty on a single node.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=7
	Nodes []NodeUpdate `json:"nodes,omitempty"`
}

// NodeUpdate is the progress of a system update on one node of a cluster.
type NodeUpdate struct {
	// Name is the host name of the node.
	Name string `json:"name"`
	// Step is the node's step: drain, install, reboot, gate and undrain, or rollback and rolledBack once a failed
	// health gate rolls the updated nodes back.
	// +optional
	Step string `json:"step,omitempty"`
	// Boot is the boot ID of the node before the reboot the update waits for: into the new Talos, or back into the
	// old one.
	// +optional
	Boot string `json:"boot,omitempty"`
	// Done is set once the node runs the new Talos, passed its health gate and is back in service.
	// +optional
	Done bool `json:"done,omitempty"`
	// Deadline is when the wait at the node's step gives up: for the cluster to be ready for its drain, for the node
	// to come back healthy on the new Talos, or on the old one after its rollback.
	// +optional
	Deadline *metav1.Time `json:"deadline,omitempty"`
	// Maintenance is set when the node was in maintenance before the update, which leaves it there.
	// +optional
	Maintenance bool `json:"maintenance,omitempty"`
}

// The system and rollback kinds of UpdateStatus, a rollback's progress being that of its restore; the step of a
// completed update; the step at which a system update releases the add-on pass; and the steps at which a system
// update waits for the manager of the new release to take it over.
const (
	UpdateKindSystem   = "system"
	UpdateKindRollback = "rollback"
	UpdateStepDone     = "done"
	UpdateStepAddons   = "addons"
	UpdateStepManager  = "manager"
	UpdateStepTalos    = "talos"
)

// Unfinished tells whether u is an update that neither completed nor failed; the progress of a rollback is that of its
// restore.
func (u *UpdateStatus) Unfinished() bool {
	return u != nil && u.Kind != UpdateKindRollback && u.Step != UpdateStepDone && u.Message == ""
}

// Pending tells whether u is a system update to version that the node with host name node, empty on a single node,
// has not completed: the node may still run the release the update started from. An update not completed on a single
// node, or on a cluster before the node's progress is recorded, is pending for every node.
func (u *UpdateStatus) Pending(node, version string) bool {
	if u == nil || u.Kind != UpdateKindSystem || u.To != version {
		return false
	}
	if i := slices.IndexFunc(u.Nodes, func(n NodeUpdate) bool { return n.Name == node }); i >= 0 {
		return !u.Nodes[i].Done
	}
	return u.Step != UpdateStepDone || u.Message != ""
}

// HoldsAddons tells whether u is a system update that holds the add-on pass: unfinished and not yet at its addons
// step, so that nothing changes the add-ons from its backup on; or, on a cluster, failed before its point of no return
// without being handed back, while its nodes may run different Talos versions.
func (u *UpdateStatus) HoldsAddons() bool {
	if u == nil || u.Kind != UpdateKindSystem {
		return false
	}
	failedMidway := len(u.Nodes) > 0 && !u.PointOfNoReturn && u.Message != "" && u.Message != u.HandBack
	return u.Unfinished() && u.Step != UpdateStepAddons || failedMidway
}

// HandOverOverdue tells whether u is a system update that, at now, is past the deadline by which the manager of the
// new release had to take it over: unfinished at its manager step, or at its talos step before the boot or the nodes
// were recorded, not handed back, with the previous manager recorded. The previous manager fails such an update.
func (u *UpdateStatus) HandOverOverdue(now time.Time) bool {
	return u.Unfinished() && u.Kind == UpdateKindSystem && u.PreviousManager != "" && u.HandBack == "" &&
		u.BootID == "" && len(u.Nodes) == 0 && (u.Step == UpdateStepManager || u.Step == UpdateStepTalos) && u.Deadline != nil &&
		!now.Before(u.Deadline.Time)
}

// HoldsAddonsFor tells whether s holds the add-on pass of the manager of version: while a system update holds it,
// and in a manager of another version than the one a system update made required past its point of no return.
func (s *ApplianceStatus) HoldsAddonsFor(version string) bool {
	return s.Update.HoldsAddons() || s.Versions.RequiredManager != "" && s.Versions.RequiredManager != version
}

// ConnectorState is the state of one chosen connector.
type ConnectorState struct {
	Name string `json:"name"`
	// +kubebuilder:validation:Enum=ready;waiting;failed
	State string `json:"state"`
	// Problem is a fixed text, never a message of the operator; set only for a failed connector.
	// +optional
	Problem string `json:"problem,omitempty"`
}

// BackupStatus is the observed state of the backups.
type BackupStatus struct {
	// +optional
	Running bool `json:"running,omitempty"`
	// Last is the most recent backup taken.
	// +optional
	Last *BackupRecord `json:"last,omitempty"`
	// Local lists the backup copies kept on the data volume.
	// +optional
	Local []BackupRecord `json:"local,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=name
	Targets []TargetStatus `json:"targets,omitempty"`
	// HostNames are the host names the backups were named after, the first node's at each backup; a target is pruned
	// of the backups of each.
	// +optional
	HostNames []string `json:"hostNames,omitempty"`
}

// BackupRecord is one backup file.
type BackupRecord struct {
	Name      string      `json:"name"`
	Time      metav1.Time `json:"time"`
	SizeBytes int64       `json:"sizeBytes"`
	// +kubebuilder:validation:Enum=included;notIncluded
	Database string `json:"database"`
	// Pinned is the kind of update the backup was taken for; the backup stays on the data volume until the next
	// update of that kind finishes.
	// +optional
	Pinned string `json:"pinned,omitempty"`
}

// TargetStatus is the state of a backup target.
type TargetStatus struct {
	Name string `json:"name"`
	// +optional
	LastSuccess *metav1.Time `json:"lastSuccess,omitempty"`
	// +optional
	LastAttempt *metav1.Time `json:"lastAttempt,omitempty"`
	// FirstAttempt is the first copy attempted to the target, from which a target without a success is overdue.
	// +optional
	FirstAttempt *metav1.Time `json:"firstAttempt,omitempty"`
	// LastError is a fixed reason, never an error text of the target.
	// +optional
	// +kubebuilder:validation:Enum=unreachable;authFailed;hostKeyMismatch;notFound;noSpace;timeout;failed
	LastError string `json:"lastError,omitempty"`
}

// RecoveryKitStatus describes the latest recovery kit, never its key or passphrase.
type RecoveryKitStatus struct {
	// +optional
	IssuedAt *metav1.Time `json:"issuedAt,omitempty"`
	// Confirmed is set once the administrator confirms that the latest kit is stored safely.
	// +optional
	Confirmed bool `json:"confirmed,omitempty"`
	// TalosconfigNotAfter is when the kit's talosconfig expires.
	// +optional
	TalosconfigNotAfter *metav1.Time `json:"talosconfigNotAfter,omitempty"`
	// Recipient is the public key the backups are encrypted to.
	// +optional
	Recipient string `json:"recipient,omitempty"`
	// Issuance identifies the kit among the kits issued with the recipient.
	// +optional
	Issuance string `json:"issuance,omitempty"`
	// Server is the API server URL the kit's kubeconfig points at.
	// +optional
	Server string `json:"server,omitempty"`
	// TalosEndpoints are the node addresses the kit's talosconfig lists.
	// +optional
	TalosEndpoints []string `json:"talosEndpoints,omitempty"`
	// Nodes are the host names of the nodes the kit was issued for, which it holds the disk passphrases of; a node
	// without one is among them. A node leaves them when it leaves the cluster.
	// +listType=set
	// +optional
	Nodes []string `json:"nodes,omitempty"`
	// ConfirmedNodes are the Nodes of the latest kit the administrator confirmed; they stay until a kit issued since is
	// confirmed.
	// +listType=set
	// +optional
	ConfirmedNodes []string `json:"confirmedNodes,omitempty"`
	// ConfirmedBefore is set once a kit was confirmed, and stays when a kit is issued since: it then covers only
	// ConfirmedNodes, which may be none after their nodes were replaced.
	// +optional
	ConfirmedBefore bool `json:"confirmedBefore,omitempty"`
}

// VolumeStatus is the size and free space of a volume, in bytes. FreeBytes is rounded down to coarse steps.
type VolumeStatus struct {
	SizeBytes int64 `json:"sizeBytes"`
	FreeBytes int64 `json:"freeBytes"`
	// LowSpace is set while less than a fifth of the volume is free, judged on the exact free space.
	// +optional
	LowSpace bool `json:"lowSpace,omitempty"`
}

// Appliance is the single cluster-scoped resource that describes the whole appliance.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:subresource:status
// +kubebuilder:validation:XValidation:rule="self.metadata.name == 'appliance'",message="the Appliance must be named appliance"
type Appliance struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ApplianceSpec   `json:"spec"`
	Status ApplianceStatus `json:"status,omitempty"`
}

// ApplianceList is a list of Appliance resources.
// +kubebuilder:object:root=true
type ApplianceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Appliance `json:"items"`
}
