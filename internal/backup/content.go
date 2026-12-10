package backup

import (
	"context"
	"fmt"
	"slices"
	"strings"

	otilm "github.com/OmniTrustILM/operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/auth"
	"github.com/OmniTrustILM/appliance-ng/internal/certs"
	"github.com/OmniTrustILM/appliance-ng/internal/hsm"
	"github.com/OmniTrustILM/appliance-ng/internal/ilmclient"
	"github.com/OmniTrustILM/appliance-ng/internal/kube"
	"github.com/OmniTrustILM/appliance-ng/internal/platform"
	"github.com/OmniTrustILM/appliance-ng/internal/recovery"
)

// secretRef locates a Secret; required Secrets are an error when missing.
type secretRef struct {
	namespace, name string
	required        bool
}

// CollectSecrets returns the Secrets a restore needs, without the metadata of the cluster they came from, sorted by
// namespace and name: every Secret the Appliance references (a missing one is an error, the HSM PIN Secrets aside), the
// appliance's own account, key, recipient and ILM identity Secrets, the CA Secrets, and in the platform namespace the
// CA key pairs, the administrator certificate and password, the Keycloak client and administrator Secrets and the key
// Secret of every Connector and of every connector named in keyed. A removed connector's key Secret stays, and so does
// what the connector stored with it in the database. Other Secrets that do not exist are skipped.
func CollectSecrets(ctx context.Context, c client.Reader, a *v1alpha1.Appliance, keyed []string) ([]corev1.Secret, error) {
	refs := append(referenced(a), ownRefs()...)
	connectors := &otilm.ConnectorList{}
	if err := c.List(ctx, connectors, client.InNamespace(platform.Namespace)); err != nil {
		return nil, fmt.Errorf("list connectors: %w", err)
	}
	withKeys := slices.Clone(keyed)
	for _, connector := range connectors.Items {
		withKeys = append(withKeys, connector.Name)
	}
	for _, name := range withKeys {
		refs = append(refs, secretRef{namespace: platform.Namespace, name: name + keysSuffix})
	}

	slices.SortFunc(refs, func(x, y secretRef) int {
		return strings.Compare(x.namespace+"/"+x.name, y.namespace+"/"+y.name)
	})
	refs = dedupe(refs)

	var out []corev1.Secret
	for _, ref := range refs {
		s := &corev1.Secret{}
		err := c.Get(ctx, client.ObjectKey{Namespace: ref.namespace, Name: ref.name}, s)
		switch {
		case apierrors.IsNotFound(err) && !ref.required:
			continue
		case apierrors.IsNotFound(err):
			return nil, fmt.Errorf("referenced secret %s/%s not found", ref.namespace, ref.name)
		case err != nil:
			return nil, fmt.Errorf("read secret %s/%s: %w", ref.namespace, ref.name, err)
		}
		out = append(out, portable(s))
	}
	return out, nil
}

// keysSuffix ends the name of a connector's key Secret in the platform namespace.
const keysSuffix = "-keys"

// Restorable tells whether CollectSecrets collects the Secret namespace/name for the appliance a, a connector's key
// Secret for any connector.
func Restorable(a *v1alpha1.Appliance, namespace, name string) bool {
	if namespace == platform.Namespace && len(name) > len(keysSuffix) && strings.HasSuffix(name, keysSuffix) {
		return true
	}
	return slices.ContainsFunc(append(referenced(a), ownRefs()...), func(r secretRef) bool {
		return r.namespace == namespace && r.name == name
	})
}

// ownRefs are the Secrets of the appliance, cert-manager and the platform that a backup holds when they exist,
// connector keys aside.
func ownRefs() []secretRef {
	var refs []secretRef
	// The manager's ILM identity matches its user in the database the backup holds.
	for _, name := range []string{auth.UsersSecret, auth.UsersKeySecret, recovery.RecipientSecret, ilmclient.IdentitySecret} {
		refs = append(refs, secretRef{namespace: kube.SystemNamespace, name: name})
	}
	refs = append(refs, secretRef{namespace: certs.ClusterResourceNamespace, name: certs.RootCAName})
	platformSecrets := []string{
		platform.EdgeCASecret, platform.AdminCASecret, platform.AdminCertificateSecret, platform.AdminPasswordSecret, platform.OIDCClientSecret,
		platform.KeycloakAdminSecret,
	}
	for _, name := range platformSecrets {
		refs = append(refs, secretRef{namespace: platform.Namespace, name: name})
	}
	return refs
}

// dedupe merges references to the same Secret; one required reference makes it required.
func dedupe(refs []secretRef) []secretRef {
	var out []secretRef
	for _, ref := range refs {
		if n := len(out); n > 0 && out[n-1].namespace == ref.namespace && out[n-1].name == ref.name {
			out[n-1].required = out[n-1].required || ref.required
			continue
		}
		out = append(out, ref)
	}
	return out
}

// referenced lists the Secrets of the Appliance's spec, in the appliance namespace, the PIN and vendor files Secrets
// of its HSM profiles, in the HSM namespace, and the ACME account key of a custom directory. A missing PIN Secret
// leaves its profile without it, as it was; a missing files Secret is an error, since its profile cannot run without.
func referenced(a *v1alpha1.Appliance) []secretRef {
	var refs []secretRef
	for _, name := range referencedNames(a.Spec) {
		if name != "" {
			refs = append(refs, secretRef{namespace: kube.SystemNamespace, name: name, required: true})
		}
	}
	for _, p := range a.Spec.Hsm {
		if p.SecretRef != "" {
			refs = append(refs, secretRef{namespace: hsm.Namespace, name: p.SecretRef})
		}
		if p.FilesRef != "" {
			refs = append(refs, secretRef{namespace: hsm.Namespace, name: p.FilesRef, required: true})
		}
	}
	// A custom directory may take its binding once only, so its account key is kept once cert-manager registered.
	if acme := a.Spec.TLS.ACME; a.Spec.TLS.Source == v1alpha1.TLSSourceACME && acme != nil && acme.ILMProfile == nil {
		refs = append(refs, secretRef{namespace: certs.Namespace, name: certs.ACMEAccountSecretName})
	}
	return refs
}

// referencedNames lists the names of the Secrets spec references, empty for a reference it leaves out.
func referencedNames(spec v1alpha1.ApplianceSpec) []string {
	names := []string{spec.TLS.SecretRef, keyName(spec.Trust)}
	if spec.TLS.Source == v1alpha1.TLSSourceACME {
		names = append(names, acmeSecretNames(spec.TLS.ACME)...)
	}
	for _, r := range spec.Registries {
		names = append(names, r.CredentialsRef)
	}
	if spec.Mail != nil {
		names = append(names, spec.Mail.CredentialsRef)
	}
	names = append(names, platformSecretNames(spec.Platform)...)
	if spec.Backup != nil {
		for _, t := range spec.Backup.Targets {
			names = append(names, t.CredentialsRef)
			if t.S3 != nil {
				names = append(names, keyName(t.S3.CA))
			}
		}
	}
	return names
}

// acmeSecretNames lists the Secrets of a custom ACME directory: the binding's HMAC key and the DNS credentials. The
// ILM profile's binding is left out, as the manager generates a new one.
func acmeSecretNames(a *v1alpha1.ACMESpec) []string {
	if a == nil || a.ILMProfile != nil {
		return nil
	}
	var names []string
	if a.EABSecretRef != nil {
		names = append(names, a.EABSecretRef.Name)
	}
	if d := a.Solver.DNS01; d != nil && d.CredentialsSecretRef != nil {
		names = append(names, d.CredentialsSecretRef.Name)
	}
	return names
}

// platformSecretNames lists the names of the Secrets of the platform's external dependencies and CBOM store.
func platformSecretNames(p *v1alpha1.PlatformSpec) []string {
	if p == nil {
		return nil
	}
	var names []string
	if p.Database != nil {
		names = append(names, p.Database.CredentialsRef, keyName(p.Database.CA))
	}
	if p.Messaging != nil {
		names = append(names, p.Messaging.CredentialsRef, keyName(p.Messaging.CA))
	}
	if p.Identity != nil {
		names = append(names, p.Identity.CredentialsRef)
	}
	if c := p.CBOM; c != nil && c.Storage == v1alpha1.CBOMStorageS3 {
		names = append(names, c.CredentialsRef)
		if c.S3 != nil {
			names = append(names, keyName(c.S3.CA))
		}
	}
	return names
}

// keyName is the name of the Secret ref names, empty without ref.
func keyName(ref *v1alpha1.SecretKeyRef) string {
	if ref == nil {
		return ""
	}
	return ref.Name
}

// portable copies what a restore applies: name, namespace, labels, annotations, type and data. It drops the
// identity the source cluster gave the object, which the target cluster rejects or must set itself.
func portable(s *corev1.Secret) corev1.Secret {
	annotations := make(map[string]string, len(s.Annotations))
	for k, v := range s.Annotations {
		if k != corev1.LastAppliedConfigAnnotation {
			annotations[k] = v
		}
	}
	if len(annotations) == 0 {
		annotations = nil
	}
	return corev1.Secret{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: s.Name, Labels: s.Labels, Annotations: annotations},
		Immutable:  s.Immutable,
		Data:       s.Data,
		Type:       s.Type,
	}
}
