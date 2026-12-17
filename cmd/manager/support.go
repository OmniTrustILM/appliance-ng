package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	appliance "github.com/OmniTrustILM/appliance-ng"
	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	apiserver "github.com/OmniTrustILM/appliance-ng/internal/api"
	"github.com/OmniTrustILM/appliance-ng/internal/cbom"
	"github.com/OmniTrustILM/appliance-ng/internal/hsm"
	"github.com/OmniTrustILM/appliance-ng/internal/manager"
	"github.com/OmniTrustILM/appliance-ng/internal/peer"
	"github.com/OmniTrustILM/appliance-ng/internal/platform"
	"github.com/OmniTrustILM/appliance-ng/internal/release"
	"github.com/OmniTrustILM/appliance-ng/internal/support"
	"github.com/OmniTrustILM/appliance-ng/internal/talos"
)

const (
	// supportDir, under the data directory, keeps the support bundle.
	supportDir = "support"
	// supportAccount is the view-only ServiceAccount, in the access namespace, that a bundle reads the cluster as.
	supportAccount   = "appliance-support"
	supportNamespace = "appliance-access"
	supportTokenTTL  = time.Hour
)

// The Secrets the platform's operator writes with the broker's password and the provisioning API key.
const (
	operatorMessagingSecret    = "messaging-secret"
	operatorProvisioningSecret = "provisioning-secret"
)

// supportSecrets are the Secrets, in the platform namespace, whose values a bundle removes from what it collects:
// the copies of the Secrets the Appliance references, the Secrets the platform's operators write and the credentials
// of the CBOM store. The user accounts, their key, the recovery kit and the disk keys are not read.
var supportSecrets = []string{
	manager.TLSSecretName, manager.TrustSecretName, manager.PullSecretName, manager.MailSecretName,
	manager.DatabaseSecretName, manager.MessagingSecretName, manager.DatabaseCASecretName, manager.MessagingCASecretName,
	platform.DatabaseSecret, platform.EdgeCASecret, platform.AdminCASecret, platform.AdminCertificateSecret,
	platform.AdminPasswordSecret, platform.OIDCClientSecret, platform.KeycloakAdminSecret,
	operatorMessagingSecret, operatorProvisioningSecret, cbom.StoreSecret, cbom.ExternalSecret,
}

// compositeSecretKeys are the Secret keys, not named as secrets, whose values embed a password or a private key.
var compositeSecretKeys = map[string]bool{
	"uri": true, "jdbc-uri": true, "fqdn-uri": true, "fqdn-jdbc-uri": true, "pgpass": true,
	corev1.DockerConfigJsonKey: true, corev1.TLSPrivateKeyKey: true,
}

// newSupport returns the collector of the support bundle, which keeps its file under data and runs on every
// manager, so that each removes the files of bundles that were cut off or expired.
func newSupport(s services, rel *release.Manifest, cfg *rest.Config, kubeClient kubernetes.Interface, data string) (*support.Collector, error) {
	dir := filepath.Join(data, supportDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create the support bundle directory: %w", err)
	}
	recipient, err := appliance.SupportRecipient()
	if err != nil {
		return nil, err
	}
	c, reader := s.mgr.GetClient(), s.mgr.GetAPIReader()
	deps := support.CollectorDeps{
		Dir:       dir,
		Log:       s.log,
		Name:      func(ctx context.Context) (string, error) { return apiserver.ApplianceFileName(ctx, c) },
		Appliance: func(ctx context.Context) (*v1alpha1.Appliance, error) { return readAppliance(ctx, reader) },
		Versions:  supportVersions(s.talos, rel),
		Known:     supportKnown(reader, s.log),
		Kube:      supportKube(cfg, kubeClient),
		Talos:     supportTalos(s.nodes, c, s.log),
		Audit:     s.audit,
		Recipient: recipient,
	}
	if err := deps.Validate(); err != nil {
		return nil, err
	}
	collector := support.NewCollector(deps)
	// Run adopts a bundle left on disk, so it starts before the console accepts requests.
	if err := s.mgr.Add(manager.OnEveryNode(collector.Run)); err != nil {
		return nil, fmt.Errorf("add the support bundle collector: %w", err)
	}
	return collector, nil
}

func readAppliance(ctx context.Context, c client.Reader) (*v1alpha1.Appliance, error) {
	a := &v1alpha1.Appliance{}
	if err := c.Get(ctx, client.ObjectKey{Name: v1alpha1.ApplianceName}, a); err != nil {
		return nil, fmt.Errorf("read the Appliance: %w", err)
	}
	return a, nil
}

// supportVersionsTimeout bounds the lookup of the node's versions, so that a node that does not answer leaves the
// rest of the bundle its time.
var supportVersionsTimeout = 30 * time.Second

// supportVersions returns the versions a bundle's manifest records: the manager's and the release's, and the
// Talos and Kubernetes versions of the local node while it answers within supportVersionsTimeout.
func supportVersions(node func(context.Context) (talos.Node, error), rel *release.Manifest) func(context.Context) (map[string]string, error) {
	return func(ctx context.Context) (map[string]string, error) {
		versions := map[string]string{"appliance": version, "release": rel.Version}
		ctx, cancel := context.WithTimeout(ctx, supportVersionsTimeout)
		defer cancel()
		n, err := node(ctx)
		if err != nil {
			return versions, fmt.Errorf("reach the Talos API: %w", err)
		}
		talosVersion, kubernetesVersion, err := n.Versions(ctx)
		if err != nil {
			return versions, err
		}
		versions["talos"], versions["kubernetes"] = talosVersion, kubernetesVersion
		return versions, nil
	}
}

// maxKnownSecretBytes bounds the size of a value a bundle removes as known, such as an HSM vendor file.
const maxKnownSecretBytes = 64 << 10

// knownSecrets returns the secret values of the Secrets of supportSecrets that exist and of the credentials Secrets the
// Appliance's external services name, and every value of the PIN and vendor-file Secrets of its HSM profiles. Host
// names, user names and certificates are left out, so that a bundle keeps them.
func knownSecrets(ctx context.Context, reader client.Reader, log *slog.Logger) ([][]byte, error) {
	var values [][]byte
	for _, name := range supportSecrets {
		secret, err := readSecret(ctx, reader, platform.Namespace, name)
		if err != nil {
			return nil, err
		}
		if secret == nil {
			continue
		}
		values = append(values, secretValues(secret)...)
	}
	a := &v1alpha1.Appliance{}
	err := reader.Get(ctx, client.ObjectKey{Name: v1alpha1.ApplianceName}, a)
	if apierrors.IsNotFound(err) {
		return values, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the Appliance: %w", err)
	}
	externalValues, err := externalSecrets(ctx, reader, a.Spec.Platform)
	if err != nil {
		return nil, err
	}
	hsmValues, err := hsmSecrets(ctx, reader, log, a)
	if err != nil {
		return nil, err
	}
	return append(append(values, externalValues...), hsmValues...), nil
}

// secretValues returns the values of secret whose keys name a secret or embed one.
func secretValues(secret *corev1.Secret) [][]byte {
	var values [][]byte
	for key, v := range secret.Data {
		if support.IsSecretKey(key) || compositeSecretKeys[key] {
			values = append(values, v)
		}
		if key == corev1.DockerConfigJsonKey {
			values = append(values, registryCredentials(v)...)
		}
	}
	return values
}

// externalSecrets returns the secret values of the credentials Secrets, in the system namespace, that the external
// database, broker and identity provider of p name. The identity provider's client secret has no copy among
// supportSecrets, and the others' copies lag behind a change of the settings.
func externalSecrets(ctx context.Context, reader client.Reader, p *v1alpha1.PlatformSpec) ([][]byte, error) {
	if p == nil {
		return nil, nil
	}
	var names []string
	if p.Database != nil {
		names = append(names, p.Database.CredentialsRef)
	}
	if p.Messaging != nil {
		names = append(names, p.Messaging.CredentialsRef)
	}
	if p.Identity != nil {
		names = append(names, p.Identity.CredentialsRef)
	}
	var values [][]byte
	for _, name := range names {
		secret, err := readSecret(ctx, reader, manager.SystemNamespace, name)
		if err != nil {
			return nil, err
		}
		if secret != nil {
			values = append(values, secretValues(secret)...)
		}
	}
	return values, nil
}

// supportKnown returns the function that gives the bundle and the console's component logs the secret values to remove.
func supportKnown(reader client.Reader, log *slog.Logger) func(context.Context) ([][]byte, error) {
	return func(ctx context.Context) ([][]byte, error) { return knownSecrets(ctx, reader, log) }
}

// hsmSecrets returns the values of the PIN and vendor-file Secrets the HSM profiles of a name.
func hsmSecrets(ctx context.Context, reader client.Reader, log *slog.Logger, a *v1alpha1.Appliance) ([][]byte, error) {
	var values [][]byte
	for _, p := range a.Spec.Hsm {
		for _, name := range []string{p.SecretRef, p.FilesRef} {
			if name == "" {
				continue
			}
			v, err := hsmSecretValues(ctx, reader, log, name)
			if err != nil {
				return nil, err
			}
			values = append(values, v...)
		}
	}
	return values, nil
}

// hsmSecretValues returns every value of the HSM Secret name, if it exists, but for one over maxKnownSecretBytes,
// which it logs by name.
func hsmSecretValues(ctx context.Context, reader client.Reader, log *slog.Logger, name string) ([][]byte, error) {
	secret, err := readSecret(ctx, reader, hsm.Namespace, name)
	if err != nil || secret == nil {
		return nil, err
	}
	var values [][]byte
	for key, v := range secret.Data {
		if len(v) > maxKnownSecretBytes {
			log.Warn("an HSM Secret value is too large to remove from a support bundle by value",
				"secret", name, "key", key, "bytes", len(v))
			continue
		}
		values = append(values, v)
	}
	return values, nil
}

// readSecret returns the Secret name in namespace, or nil when there is none.
func readSecret(ctx context.Context, reader client.Reader, namespace, name string) (*corev1.Secret, error) {
	secret := &corev1.Secret{}
	err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, secret)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the Secret %s/%s: %w", namespace, name, err)
	}
	return secret, nil
}

// registryCredentials returns the password and the auth value of every registry of a .dockerconfigjson, and the
// password the auth value encodes, so that each is removed where it shows apart from the whole file.
func registryCredentials(config []byte) [][]byte {
	var parsed struct {
		Auths map[string]struct {
			Password string `json:"password"`
			Auth     string `json:"auth"`
		} `json:"auths"`
	}
	if json.Unmarshal(config, &parsed) != nil {
		return nil
	}
	var values [][]byte
	for _, registry := range parsed.Auths {
		for _, v := range []string{registry.Password, registry.Auth} {
			if v != "" {
				values = append(values, []byte(v))
			}
		}
		if decoded, err := base64.StdEncoding.DecodeString(registry.Auth); err == nil {
			if _, password, ok := bytes.Cut(decoded, []byte(":")); ok && len(password) > 0 {
				values = append(values, password)
			}
		}
	}
	return values
}

// supportKube returns the function that gives each bundle its own view-only identity: a token of the support
// ServiceAccount, valid for supportTokenTTL, against the API server cfg names.
func supportKube(cfg *rest.Config, kubeClient kubernetes.Interface) func(context.Context) (support.KubeSource, error) {
	return func(ctx context.Context) (support.KubeSource, error) {
		seconds := int64(supportTokenTTL / time.Second)
		tr, err := kubeClient.CoreV1().ServiceAccounts(supportNamespace).CreateToken(ctx, supportAccount,
			&authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{ExpirationSeconds: &seconds}}, metav1.CreateOptions{})
		if err != nil {
			return support.KubeSource{}, fmt.Errorf("request a token for ServiceAccount %s/%s: %w", supportNamespace, supportAccount, err)
		}
		view := rest.AnonymousClientConfig(cfg)
		view.BearerToken = tr.Status.Token
		typed, err := kubernetes.NewForConfig(view)
		if err != nil {
			return support.KubeSource{}, fmt.Errorf("create the Kubernetes client of the bundle: %w", err)
		}
		dyn, err := dynamic.NewForConfig(view)
		if err != nil {
			return support.KubeSource{}, fmt.Errorf("create the dynamic client of the bundle: %w", err)
		}
		meta, err := metadata.NewForConfig(view)
		if err != nil {
			return support.KubeSource{}, fmt.Errorf("create the metadata client of the bundle: %w", err)
		}
		return support.KubeSource{Kube: typed, Dynamic: dyn, Metadata: meta}, nil
	}
}

// supportTalos returns the function that resolves, for each bundle, the nodes of the Appliance by their host names
// and the diagnostics of each through the Talos API of the cluster, which reaches a node by its Kubernetes node name.
func supportTalos(nodes func(context.Context) (talos.Cluster, error), c client.Reader, log *slog.Logger) support.TalosSource {
	return func(ctx context.Context) ([]string, func(string) talos.Diagnostics, error) {
		cluster, err := nodes(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("reach the Talos API: %w", err)
		}
		a, err := readAppliance(ctx, c)
		if err != nil {
			return nil, nil, err
		}
		if len(a.Spec.Cluster.Nodes) == 0 {
			return nil, nil, errors.New("the Appliance has no nodes")
		}
		// Without the Kubernetes nodes, each node is reached by its host name.
		kube := &corev1.NodeList{}
		if err := c.List(ctx, kube); err != nil {
			log.Warn("cannot list the Kubernetes nodes of the support bundle", "error", err)
		}
		names := make([]string, 0, len(a.Spec.Cluster.Nodes))
		kubeNames := map[string]string{}
		for _, n := range a.Spec.Cluster.Nodes {
			names = append(names, n.HostName)
			if kn := peer.KubeNode(kube.Items, n); kn != nil {
				kubeNames[n.HostName] = kn.Name
			}
		}
		diag := func(name string) talos.Diagnostics { return cluster.Diagnostics(cmp.Or(kubeNames[name], name)) }
		return names, diag, nil
	}
}
