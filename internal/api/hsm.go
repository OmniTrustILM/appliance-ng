package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/auth"
	"github.com/OmniTrustILM/appliance-ng/internal/cluster"
	"github.com/OmniTrustILM/appliance-ng/internal/hsm"
	"github.com/OmniTrustILM/appliance-ng/internal/hsm/vendors"
)

const (
	// hsmPath is the path of the HSM profiles; each profile's test is below it.
	hsmPath = auth.APIBase + "/hsm"
	// hsmPreflightPath checks a profile without saving it.
	hsmPreflightPath = hsmPath + "/preflight"
	// pathHsmSpec is the JSON path of the HSM profiles, which every change of them records.
	pathHsmSpec = "spec.hsm"
	// tokenUp is the provider's status of a token its broker publishes.
	tokenUp = "UP"
	// hsmPINSuffix ends the name of the PIN Secret the API writes for a profile.
	hsmPINSuffix = "-pin"
	// hsmFilesSuffix follows the profile name in the name of a vendor files Secret the API writes.
	hsmFilesSuffix = "-f"
	// hsmFilesHashLength is the length of the hash of the files that ends the name of a files Secret: with the longest
	// profile name, the operator's volume secret-<Secret name> stays a DNS-1123 label of at most 63 characters.
	hsmFilesHashLength = 8
	// hsmPreflightTimeout bounds the pre-flight of POST /hsm/preflight; each endpoint is dialled within
	// vendors.DialTimeout.
	hsmPreflightTimeout = time.Minute
	// maxHsmBody caps a request that uploads vendor files: one profile's files, base64 encoded, and the rest.
	maxHsmBody = 2 << 20
	// maxHsmProfiles is the number of HSM profiles the Appliance holds at most.
	maxHsmProfiles = 16
)

// hsmSaveTimeout bounds the writes of a save, and apart from them their undo; both run to the end once begun.
var hsmSaveTimeout = 30 * time.Second

var (
	// hsmProfileName is the pattern of a profile name, as the Appliance's schema has it.
	hsmProfileName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,38}[a-z0-9])?$`)
	// hsmFileName is the pattern of a vendor file name, which is a key of its Secret.
	hsmFileName = regexp.MustCompile(`^[-._a-zA-Z0-9]{1,253}$`)

	hsmNotFound    = NotFoundJSONResponse{Code: codeNotFound, Message: "There is no HSM profile of that name."}
	hsmUnavailable = Error{Code: "hsm_unavailable", Message: "The manager cannot reach the HSM connectors."}
	hsmChanged     = ConflictJSONResponse{Code: "hsm_changed", Message: "The HSM profiles were changed meanwhile. Reload them and make the change again."}
	hsmUpdating    = ConflictJSONResponse{Code: "update_running", Message: "A system update is rebooting the nodes. Place a USB HSM on a node once it is done."}
	hsmRestoring   = ConflictJSONResponse{Code: "restore_running", Message: "A restore is running; change the HSM profiles once it has ended."}

	// hsmTestReasons are the answers to a failed step of the self test.
	hsmTestReasons = map[string]HsmTestResultReason{
		hsm.StepToken:    HsmTestResultReasonNoToken,
		hsm.StepGenerate: HsmTestResultReasonGenerate,
		hsm.StepSign:     HsmTestResultReasonSign,
		hsm.StepDestroy:  HsmTestResultReasonDestroy,
	}
)

// HsmTester tests the HSM profiles through the pod of their connectors.
type HsmTester interface {
	// Pod returns the pod of p's connector that runs p's current placement and revision; hsm.ErrNotRunning while
	// there is none, hsm.ErrRollingOut while the connector still runs another.
	Pod(ctx context.Context, p v1alpha1.HsmProfile) (*corev1.Pod, error)
	// Token returns the provider's status of profile's token in pod.
	Token(ctx context.Context, pod *corev1.Pod, profile string) (string, error)
	// SelfTest generates a throwaway key pair on a token of profile in pod with pin, the first of several by name, signs
	// with it and destroys it. It returns the token it tested, once chosen, and fails with an *hsm.SelfTestError.
	SelfTest(ctx context.Context, pod *corev1.Pod, profile, pin string) (string, error)
}

// hsmPINSecretName is the Secret in the HSM namespace that holds the PIN of the profile name.
func hsmPINSecretName(name string) string {
	return "hsm-" + name + hsmPINSuffix
}

// hsmFilesSecretName is the Secret in the HSM namespace that holds files, the vendor files of the profile name: one
// per set of files, named after a hash of them, so that new files never overwrite those a running profile references.
func hsmFilesSecretName(name string, files map[string][]byte) string {
	sum := sha256.New()
	for _, file := range slices.Sorted(maps.Keys(files)) {
		_, _ = fmt.Fprintf(sum, "%s\x00%d\x00", file, len(files[file]))
		sum.Write(files[file])
	}
	return "hsm-" + name + hsmFilesSuffix + hex.EncodeToString(sum.Sum(nil))[:hsmFilesHashLength]
}

// hsmProfileIndex is the index of the profile name in profiles, or -1.
func hsmProfileIndex(profiles []v1alpha1.HsmProfile, name string) int {
	return slices.IndexFunc(profiles, func(p v1alpha1.HsmProfile) bool { return p.Name == name })
}

// takesVendorFiles tells whether a profile of vendor runs a customer image with uploaded vendor files.
func takesVendorFiles(vendor HsmVendor) bool {
	return vendor == Utimaco || vendor == Nshield
}

// GetHsm lists the HSM profiles with their observed state; the PIN only as set or not set.
func (s *Server) GetHsm(ctx context.Context, _ GetHsmRequestObject) (GetHsmResponseObject, error) {
	a, err := s.appliance(ctx)
	if apierrors.IsNotFound(err) {
		return GetHsm409JSONResponse{ConflictJSONResponse: notSetUp()}, nil
	}
	if err != nil {
		return nil, err
	}
	// The items and the version come from one read of each Secret, so that a save in between cannot pair them.
	read := s.hsmSecretsOnce()
	items := make([]HsmProfile, 0, len(a.Spec.Hsm))
	for _, p := range a.Spec.Hsm {
		pin, err := read(ctx, p.SecretRef)
		if err != nil {
			return nil, err
		}
		files, err := read(ctx, p.FilesRef)
		if err != nil {
			return nil, err
		}
		item := HsmProfile{Name: p.Name, Kind: HsmKind(p.Kind), Vendor: HsmVendor(p.Vendor), Node: optional(p.Node), Serial: optional(p.Serial),
			NodeTag: optional(p.NodeTag), Image: optional(p.Image), Files: hsmVendorFiles(files), PinSet: pin != nil && len(pin.Data[hsm.PINKey]) > 0}
		if len(p.Settings) > 0 {
			item.Settings = new(maps.Clone(p.Settings))
		}
		if i := slices.IndexFunc(a.Status.Hsm, func(st v1alpha1.HsmProfileStatus) bool { return st.Name == p.Name }); i >= 0 {
			item.Status = hsmStatus(a.Status.Hsm[i])
		}
		items = append(items, item)
	}
	version, err := hsmVersion(ctx, a.Spec.Hsm, read)
	if err != nil {
		return nil, err
	}
	return GetHsm200JSONResponse{Items: items, Version: version}, nil
}

// hsmSpecVersion identifies the stored profiles: a hash of them, which changes whenever they do.
func hsmSpecVersion(profiles []v1alpha1.HsmProfile) string {
	if len(profiles) == 0 {
		profiles = nil
	}
	content, _ := json.Marshal(profiles)
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:16])
}

// hsmVersion identifies the stored profiles together with the PIN and vendor file Secrets they reference: it changes
// whenever a profile or one of those Secrets does. A missing Secret counts as an empty resource version.
func hsmVersion(ctx context.Context, profiles []v1alpha1.HsmProfile, read secretReader) (string, error) {
	h := sha256.New()
	h.Write([]byte(hsmSpecVersion(profiles)))
	for _, p := range profiles {
		for _, ref := range []string{p.SecretRef, p.FilesRef} {
			if ref == "" {
				continue
			}
			secret, err := read(ctx, ref)
			if err != nil {
				return "", err
			}
			h.Write([]byte("\n" + ref + "="))
			if secret != nil {
				h.Write([]byte(secret.ResourceVersion))
			}
		}
	}
	return hex.EncodeToString(h.Sum(nil)[:16]), nil
}

func hsmStatus(st v1alpha1.HsmProfileStatus) *HsmProfileStatus {
	out := &HsmProfileStatus{Available: st.Available, DevicePresent: st.DevicePresent, Token: optional(st.Token), Reason: optional(st.Reason)}
	if st.LastRecovery != nil {
		out.LastRecovery = &st.LastRecovery.Time
	}
	return out
}

// newUSBPlacement tells whether items place a usb profile on a node, or on a device by its serial, that previous does
// not place it on: either asks for a device resource the device plugin may not advertise yet.
func newUSBPlacement(previous []v1alpha1.HsmProfile, items []HsmProfileUpdate) bool {
	for _, item := range items {
		if item.Kind != Usb || item.Node == nil {
			continue
		}
		if !slices.ContainsFunc(previous, func(p v1alpha1.HsmProfile) bool {
			return p.Name == item.Name && p.Kind == v1alpha1.HsmKindUSB && p.Node == *item.Node && p.Serial == deref(item.Serial)
		}) {
			return true
		}
	}
	return false
}

// hsmVendorFiles lists the names and sizes of the files secret holds, sorted by name; nil without the Secret.
func hsmVendorFiles(secret *corev1.Secret) *[]HsmVendorFile {
	if secret == nil {
		return nil
	}
	files := []HsmVendorFile{}
	for _, name := range slices.Sorted(maps.Keys(secret.Data)) {
		files = append(files, HsmVendorFile{Name: name, Size: len(secret.Data[name])})
	}
	return &files
}

// refuseHsmSave answers a save of body that may not be made, checked before any Secret is written; nil when it may.
// It merges the files of body's items onto the stored ones, as mergeHsmFiles does, and also returns the version of
// the stored profiles alone, which the save checks again once its Secrets are written.
func (s *Server) refuseHsmSave(ctx context.Context, body *HsmUpdate) (PutHsmResponseObject, string, error) {
	a, err := s.liveAppliance(ctx)
	if apierrors.IsNotFound(err) {
		return PutHsm409JSONResponse{ConflictJSONResponse: notSetUp()}, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	if a.Status.Restore.Active() {
		return PutHsm409JSONResponse{ConflictJSONResponse: hsmRestoring}, "", nil
	}
	version, err := hsmVersion(ctx, a.Spec.Hsm, s.hsmSecret)
	if err != nil {
		return nil, "", err
	}
	if version != body.Version {
		return PutHsm409JSONResponse{ConflictJSONResponse: hsmChanged}, "", nil
	}
	if systemUpdateRefuses(a, body.Items) {
		return PutHsm409JSONResponse{ConflictJSONResponse: hsmUpdating}, "", nil
	}
	items, ferr, err := s.mergeHsmFiles(ctx, a.Spec.Hsm, body.Items)
	if err != nil {
		return nil, "", err
	}
	if ferr != nil {
		return PutHsm400JSONResponse{BadRequestJSONResponse: badRequestField(ferr.field, ferr.message)}, "", nil
	}
	body.Items = items
	// The profiles are checked before any PIN is written, and again against the Appliance they replace.
	if _, ferr := hsmProfiles(a.Spec, body.Items); ferr != nil {
		return PutHsm400JSONResponse{BadRequestJSONResponse: badRequestField(ferr.field, ferr.message)}, "", nil
	}
	ferr, err = s.softHsmPINChange(ctx, a.Spec.Hsm, body.Items)
	if err == nil && ferr == nil {
		ferr, err = s.nShieldKeyDataMove(ctx, a.Spec, body.Items)
	}
	if err == nil && ferr == nil {
		ferr, err = s.preflightHsmSave(ctx, a.Spec.Hsm, body.Items)
	}
	if err != nil || ferr == nil {
		return nil, hsmSpecVersion(a.Spec.Hsm), err
	}
	return PutHsm400JSONResponse{BadRequestJSONResponse: badRequestField(ferr.field, ferr.message)}, "", nil
}

// nShieldKeyDataMove refuses a new node tag of an nshield profile that the node its key data claim is bound to does not
// carry: the claim stays on that node, so the broker could start nowhere else.
func (s *Server) nShieldKeyDataMove(ctx context.Context, spec v1alpha1.ApplianceSpec, items []HsmProfileUpdate) (*fieldError, error) {
	for i, u := range items {
		tag := deref(u.NodeTag)
		if u.Vendor != Nshield || tag == "" {
			continue
		}
		if j := hsmProfileIndex(spec.Hsm, u.Name); j >= 0 && spec.Hsm[j].NodeTag == tag {
			continue
		}
		node, err := s.keyDataNode(ctx, u.Name)
		if err != nil {
			return nil, err
		}
		k := slices.IndexFunc(spec.Cluster.Nodes, func(n v1alpha1.ClusterNode) bool { return hsm.NodeName(n.HostName) == node })
		if node == "" || k < 0 || slices.Contains(spec.Cluster.Nodes[k].Tags, tag) {
			continue
		}
		return &fieldError{fmt.Sprintf("items[%d].nodeTag", i), fmt.Sprintf(
			"HSM profile %s: its nShield key data stays on node %s, which does not carry the tag %s. Choose a tag that node carries, or none.",
			u.Name, spec.Cluster.Nodes[k].HostName, tag)}, nil
	}
	return nil, nil
}

// keyDataNode is the Kubernetes name of the node the key data claim of the nshield profile name is bound to; empty
// without the claim or while it is not bound.
func (s *Server) keyDataNode(ctx context.Context, name string) (string, error) {
	claim := &corev1.PersistentVolumeClaim{}
	err := s.deps.Reader.Get(ctx, client.ObjectKey{Namespace: hsm.Namespace, Name: hsm.KeyDataName(name)}, claim)
	switch {
	case apierrors.IsNotFound(err):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("read the key data claim of hsm profile %s: %w", name, err)
	}
	return claim.Annotations[cluster.SelectedNodeAnnotation], nil
}

// preflightHsmSave checks the files and settings of each utimaco or nshield profile of items that is new, changed from
// the stored profile of its name, or carries files, and returns the first failure. It dials no HSM: an unreachable one
// is a warning of POST /hsm/preflight only.
func (s *Server) preflightHsmSave(ctx context.Context, stored []v1alpha1.HsmProfile, items []HsmProfileUpdate) (*fieldError, error) {
	for i, u := range items {
		if !takesVendorFiles(u.Vendor) {
			continue
		}
		if j := hsmProfileIndex(stored, u.Name); j >= 0 && u.Files == nil && sameHsmProfile(stored[j], u) {
			continue
		}
		failed, _, err := s.preflightHsmProfile(ctx, stored, u, false)
		if err != nil {
			return nil, err
		}
		if failed != nil {
			return &fieldError{fmt.Sprintf("items[%d].%s", i, failed.Field), fmt.Sprintf("HSM profile %s: %s.", u.Name, failed.Reason)}, nil
		}
	}
	return nil, nil
}

// mergeHsmFiles returns items with the files of each utimaco or nshield profile that carries files or removeFiles
// merged onto the stored files of the profile of its name: the stored files without those removeFiles names, a name
// not stored being ignored, with files added, which replace stored files of the same name. It refuses a removal from
// stored files that leaves a file the vendor requires missing; the pre-flight refuses incomplete files otherwise.
func (s *Server) mergeHsmFiles(ctx context.Context, stored []v1alpha1.HsmProfile, items []HsmProfileUpdate) ([]HsmProfileUpdate, *fieldError, error) {
	merged := slices.Clone(items)
	for i, u := range merged {
		if !takesVendorFiles(u.Vendor) || (u.Files == nil && u.RemoveFiles == nil) {
			continue
		}
		m, failed, err := s.mergeHsmProfileFiles(ctx, stored, i, u)
		if err != nil || failed != nil {
			return nil, failed, err
		}
		merged[i] = m
	}
	return merged, nil, nil
}

// mergeHsmProfileFiles returns u, the item i, with its files merged as mergeHsmFiles describes.
func (s *Server) mergeHsmProfileFiles(ctx context.Context, stored []v1alpha1.HsmProfile, i int, u HsmProfileUpdate) (HsmProfileUpdate, *fieldError, error) {
	files, err := s.storedHsmFiles(ctx, stored, u)
	if err != nil {
		return u, nil, err
	}
	storedFiles := len(files) > 0
	if u.Files == nil && !storedFiles {
		u.RemoveFiles = nil
		return u, nil, nil
	}
	if u.RemoveFiles != nil {
		for _, name := range *u.RemoveFiles {
			delete(files, name)
		}
	}
	maps.Copy(files, derefMap(u.Files))
	v, err := vendors.Get(string(u.Vendor))
	if err != nil {
		return u, nil, err
	}
	if missing := v.MissingFile(files); missing != "" && u.RemoveFiles != nil && storedFiles {
		return u, &fieldError{fmt.Sprintf("items[%d].removeFiles", i), fmt.Sprintf(
			"HSM profile %s: %s is required. Upload a new one to remove the stored one.", u.Name, missing)}, nil
	}
	u.Files, u.RemoveFiles = &files, nil
	return u, nil, nil
}

// storedHsmFiles is a copy of the files of the stored profile of u's name; empty without the profile or its files
// Secret, or when u changes its vendor, whose files the new vendor does not take.
func (s *Server) storedHsmFiles(ctx context.Context, stored []v1alpha1.HsmProfile, u HsmProfileUpdate) (map[string][]byte, error) {
	files := map[string][]byte{}
	j := hsmProfileIndex(stored, u.Name)
	if j < 0 || stored[j].Vendor != string(u.Vendor) || stored[j].FilesRef == "" {
		return files, nil
	}
	secret, err := s.hsmSecret(ctx, stored[j].FilesRef)
	if err != nil || secret == nil {
		return files, err
	}
	maps.Copy(files, secret.Data)
	return files, nil
}

// preflightHsmProfile checks u with its files, or without them the stored files storedHsmFiles gives, and when
// dial is set dials its HSMs. It returns the failure, nil when the checks passed, and the warnings of the dials.
func (s *Server) preflightHsmProfile(ctx context.Context, stored []v1alpha1.HsmProfile, u HsmProfileUpdate, dial bool) (*vendors.PreflightError, []string, error) {
	v, err := vendors.Get(string(u.Vendor))
	if err != nil {
		return nil, nil, err
	}
	files := derefMap(u.Files)
	if u.Files == nil {
		if files, err = s.storedHsmFiles(ctx, stored, u); err != nil {
			return nil, nil, err
		}
	}
	var warnings []string
	if dial {
		warnings, err = v.Preflight(ctx, files, derefMap(u.Settings))
	} else {
		err = v.Check(files, derefMap(u.Settings))
	}
	var failed *vendors.PreflightError
	if errors.As(err, &failed) {
		return failed, nil, nil
	} else if err != nil {
		return nil, nil, fmt.Errorf("pre-flight of hsm profile %s: %w", u.Name, err)
	}
	return nil, warnings, nil
}

// PostHsmPreflight runs the pre-flight of one utimaco or nshield profile without saving anything, and warns when
// its image's registry is not among the registries.
func (s *Server) PostHsmPreflight(ctx context.Context, req PostHsmPreflightRequestObject) (PostHsmPreflightResponseObject, error) {
	if req.Body == nil {
		return PostHsmPreflight400JSONResponse{BadRequestJSONResponse: badRequestField("name", "Enter the HSM profile.")}, nil
	}
	u := *req.Body
	recordDetails(ctx, map[string]string{"name": u.Name})
	if ferr := parseHsmProfiles([]HsmProfileUpdate{u}); ferr != nil {
		return PostHsmPreflight400JSONResponse{BadRequestJSONResponse: badRequestField(strings.TrimPrefix(ferr.field, "items[0]."), ferr.message)}, nil
	}
	if !takesVendorFiles(u.Vendor) {
		return PostHsmPreflight400JSONResponse{BadRequestJSONResponse: badRequestField("vendor", "The pre-flight checks a utimaco or nshield profile.")}, nil
	}
	a, err := s.appliance(ctx)
	if apierrors.IsNotFound(err) {
		return PostHsmPreflight409JSONResponse{ConflictJSONResponse: notSetUp()}, nil
	}
	if err != nil {
		return nil, err
	}
	merged, ferr, err := s.mergeHsmFiles(ctx, a.Spec.Hsm, []HsmProfileUpdate{u})
	if err != nil {
		return nil, err
	}
	if ferr != nil {
		return PostHsmPreflight400JSONResponse{BadRequestJSONResponse: badRequestField(strings.TrimPrefix(ferr.field, "items[0]."), ferr.message)}, nil
	}
	u = merged[0]
	spec := a.Spec
	spec.Hsm = []v1alpha1.HsmProfile{hsmProfile(a.Spec.Hsm, u)}
	var invalid *hsm.InvalidProfile
	if err := hsm.Validate(&spec, a.Spec.Hsm); errors.As(err, &invalid) {
		return PostHsmPreflight400JSONResponse{BadRequestJSONResponse: badRequestField(invalid.Field, fmt.Sprintf("HSM profile %s: %s.", invalid.Name, invalid.Reason))}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, hsmPreflightTimeout)
	defer cancel()
	failed, unreachable, err := s.preflightHsmProfile(ctx, a.Spec.Hsm, u, true)
	if err != nil {
		return nil, err
	}
	out := HsmPreflightResult{Ok: failed == nil, Warnings: append(registryWarnings(a.Spec.Registries, deref(u.Image)), unreachable...)}
	if failed != nil {
		out.Field, out.Name, out.Reason = new(HsmPreflightResultField(failed.Field)), &failed.Name, &failed.Reason
	}
	result := "ok"
	if failed != nil {
		result = failed.Field
		requestFrom(ctx).result = Failure
	}
	recordDetails(ctx, map[string]string{"name": u.Name, "result": result})
	s.deps.Log.Info("hsm pre-flight", "profile", u.Name, "ok", out.Ok, "warnings", len(out.Warnings))
	return PostHsmPreflight200JSONResponse(out), nil
}

// registryWarnings warns when the registry image pulls from is not among registries, whose credentials the nodes
// pull with.
func registryWarnings(registries []v1alpha1.RegistrySpec, image string) []string {
	host := imageRegistryHost(image)
	if host == "" || slices.ContainsFunc(registries, func(r v1alpha1.RegistrySpec) bool { return pullsFrom(host, r.Host) }) {
		return []string{}
	}
	return []string{fmt.Sprintf("The registry %s is not on the Registries page, so the nodes pull the image without credentials.", host)}
}

// imageRegistryHost is the canonical host of the registry image pulls from, Docker Hub as docker.io; empty when image
// is not a reference.
func imageRegistryHost(image string) string {
	ref, err := name.NewDigest(image, name.StrictValidation)
	if err != nil {
		return ""
	}
	host, _ := parseRegistryHost(ref.Context().RegistryStr())
	return dockerHubAlias(host)
}

// pullsFrom tells whether an image whose imageRegistryHost is host pulls from the registry entered as registry.
func pullsFrom(host, registry string) bool {
	canonical, ok := parseRegistryHost(registry)
	return ok && host != "" && dockerHubAlias(canonical) == host
}

// dockerHubAlias names Docker Hub, which is also reached as index.docker.io, as docker.io.
func dockerHubAlias(host string) string {
	if host == "index.docker.io" {
		return "docker.io"
	}
	return host
}

// PutHsm replaces the HSM profiles, when they are still those of the version the change was made from. A PIN, and
// the vendor files of a utimaco or nshield profile merged onto its stored ones, go to the profile's Secrets in the
// HSM namespace, which the profile then references; a profile without them keeps the Secrets it references. The
// Secrets no profile references any more are marked, and the HSM controller deletes them once the connector pods that
// mount them have stopped. No save is made while a restore runs. Once the first Secret is written, the save and its
// undo run to the end even when the caller goes away.
func (s *Server) PutHsm(ctx context.Context, req PutHsmRequestObject) (PutHsmResponseObject, error) {
	switch {
	case req.Body == nil || req.Body.Items == nil:
		return PutHsm400JSONResponse{BadRequestJSONResponse: badRequestField("items", "Enter the HSM profiles.")}, nil
	case req.Body.Version == "":
		return PutHsm400JSONResponse{BadRequestJSONResponse: badRequestField("version", "Send the version of the HSM profiles the change was made from.")}, nil
	}
	if ferr := parseHsmProfiles(req.Body.Items); ferr != nil {
		return PutHsm400JSONResponse{BadRequestJSONResponse: badRequestField(ferr.field, ferr.message)}, nil
	}
	s.hsmMu.Lock()
	defer s.hsmMu.Unlock()
	refused, specVersion, err := s.refuseHsmSave(ctx, req.Body)
	if refused != nil || err != nil {
		return refused, err
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hsmSaveTimeout)
	defer cancel()
	// The undo has time of its own: the writes may have used up theirs.
	undo := func(saved []v1alpha1.HsmProfile, written []writtenSecret) error {
		uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hsmSaveTimeout)
		defer cancel()
		return s.undoHsmSecrets(uctx, saved, written)
	}
	changed, written, err := s.writeHsmSecrets(wctx, req.Body.Items)
	if err != nil {
		return nil, errors.Join(err, undo(nil, written))
	}
	res, err := s.saveHsmProfiles(wctx, *req.Body, specVersion)
	switch {
	case err != nil:
		return nil, errors.Join(err, undo(res.saved, written))
	case res.refused != nil:
		if err := undo(nil, written); err != nil {
			return nil, err
		}
		return res.refused, nil
	}
	// The profiles are saved: a Secret left unmarked is marked by the next save.
	if err := hsm.MarkUnreferenced(wctx, s.deps.Reader, s.deps.Client, res.saved, s.deps.Now()); err != nil {
		s.deps.Log.Warn("unreferenced hsm Secrets not marked", "error", err)
	}
	changed = changedHsmProfiles(changed, res.previous, req.Body.Items)
	if len(changed) > 0 {
		recordPaths(ctx, []string{pathHsmSpec})
		recordDetails(ctx, map[string]string{"profiles": strings.Join(changed, ",")})
	}
	s.deps.Log.Info("hsm profiles saved", "profiles", len(req.Body.Items), "changed", changed)
	return PutHsm202Response{}, nil
}

// hsmSave is the outcome of saveHsmProfiles: the profiles replaced and saved, or the answer that refuses them.
type hsmSave struct {
	previous, saved []v1alpha1.HsmProfile
	refused         PutHsmResponseObject
}

// liveAppliance reads the Appliance past the cache, so that a save sees the update an API call just started.
func (s *Server) liveAppliance(ctx context.Context) (*v1alpha1.Appliance, error) {
	a := &v1alpha1.Appliance{}
	if err := s.deps.Reader.Get(ctx, client.ObjectKey{Name: v1alpha1.ApplianceName}, a); err != nil {
		return nil, fmt.Errorf("read the Appliance: %w", err)
	}
	return a, nil
}

// systemUpdateRefuses reports whether a system update runs on a and items place a USB profile on a node or device it
// was not on: the update was admitted without a confirmation for the USB HSMs it did not see.
func systemUpdateRefuses(a *v1alpha1.Appliance, items []HsmProfileUpdate) bool {
	u := a.Status.Update
	return u.Unfinished() && u.Kind == v1alpha1.UpdateKindSystem && newUSBPlacement(a.Spec.Hsm, items)
}

// saveHsmProfiles replaces the Appliance's HSM profiles with those of body, unless they changed since specVersion, a
// restore runs, a system update refuses them or the Appliance they replace refuses them, retrying on conflicts. The
// Secrets are not compared again: they were checked against the version of body before this save wrote them, and
// hsmMu keeps other saves from writing them meanwhile. The Appliance is read past the cache, and a status write since
// the read fails the update with a conflict, so every try sees the update and the restore.
func (s *Server) saveHsmProfiles(ctx context.Context, body HsmUpdate, specVersion string) (hsmSave, error) {
	var res hsmSave
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		res = hsmSave{}
		a, err := s.liveAppliance(ctx)
		if err != nil {
			return err
		}
		switch {
		case hsmSpecVersion(a.Spec.Hsm) != specVersion:
			res.refused = PutHsm409JSONResponse{ConflictJSONResponse: hsmChanged}
		case a.Status.Restore.Active():
			res.refused = PutHsm409JSONResponse{ConflictJSONResponse: hsmRestoring}
		case systemUpdateRefuses(a, body.Items):
			res.refused = PutHsm409JSONResponse{ConflictJSONResponse: hsmUpdating}
		}
		if res.refused != nil {
			return nil
		}
		next, invalid := hsmProfiles(a.Spec, body.Items)
		if invalid != nil {
			res.refused = PutHsm400JSONResponse{BadRequestJSONResponse: badRequestField(invalid.field, invalid.message)}
			return nil
		}
		res.previous, res.saved = a.Spec.Hsm, next
		if equality.Semantic.DeepEqual(res.previous, next) {
			return nil
		}
		a.Spec.Hsm = next
		return s.deps.Client.Update(ctx, a, client.FieldOwner(FieldManager))
	})
	return res, err
}

// changedHsmProfiles adds to changed the names of the profiles items removes, adds or changes from previous, sorted
// and without repeats.
func changedHsmProfiles(changed []string, previous []v1alpha1.HsmProfile, items []HsmProfileUpdate) []string {
	for _, p := range previous {
		if !slices.ContainsFunc(items, func(u HsmProfileUpdate) bool { return u.Name == p.Name }) {
			changed = append(changed, p.Name)
		}
	}
	for _, p := range items {
		if i := slices.IndexFunc(previous, func(q v1alpha1.HsmProfile) bool { return q.Name == p.Name }); i < 0 || !sameHsmProfile(previous[i], p) {
			changed = append(changed, p.Name)
		}
	}
	slices.Sort(changed)
	return slices.Compact(changed)
}

// parseHsmProfiles refuses a profile whose name, kind, vendor or PIN is malformed, or a list that is too long.
func parseHsmProfiles(items []HsmProfileUpdate) *fieldError {
	if len(items) > maxHsmProfiles {
		return &fieldError{"items", fmt.Sprintf("Enter at most %d HSM profiles.", maxHsmProfiles)}
	}
	for i, p := range items {
		field := func(name string) string { return fmt.Sprintf("items[%d].%s", i, name) }
		switch {
		case !hsmProfileName.MatchString(p.Name):
			return &fieldError{field("name"), "Enter a name of up to 40 lowercase letters, digits and dashes, starting and ending with a letter or digit."}
		case !p.Kind.Valid():
			return &fieldError{field("kind"), "Choose the kind usb or network."}
		case !p.Vendor.Valid():
			return &fieldError{field("vendor"), "Choose the vendor yubihsm, softhsm, utimaco or nshield."}
		case p.Pin != nil && (*p.Pin == "" || !printable(*p.Pin)):
			return &fieldError{field("pin"), "Enter a PIN of printable characters."}
		}
		for name := range derefMap(p.Files) {
			if !hsmFileName.MatchString(name) {
				return &fieldError{field("files"), "Name each vendor file with letters, digits, dots, dashes and underscores."}
			}
		}
	}
	return nil
}

// hsmProfile returns the profile u describes: with a PIN it references its PIN Secret, without one the Secret the
// stored profile of its name references; with files it references its files Secret, without them the files Secret the
// stored profile references, for a vendor that takes files.
func hsmProfile(stored []v1alpha1.HsmProfile, u HsmProfileUpdate) v1alpha1.HsmProfile {
	p := v1alpha1.HsmProfile{Name: u.Name, Kind: string(u.Kind), Vendor: string(u.Vendor), Node: deref(u.Node), Serial: deref(u.Serial),
		NodeTag: deref(u.NodeTag), Image: deref(u.Image)}
	if settings := derefMap(u.Settings); len(settings) > 0 {
		p.Settings = maps.Clone(settings)
	}
	var previous v1alpha1.HsmProfile
	if j := hsmProfileIndex(stored, u.Name); j >= 0 {
		previous = stored[j]
	}
	p.SecretRef = previous.SecretRef
	if u.Pin != nil {
		p.SecretRef = hsmPINSecretName(u.Name)
	}
	if takesVendorFiles(u.Vendor) {
		p.FilesRef = previous.FilesRef
	}
	if u.Files != nil {
		p.FilesRef = hsmFilesSecretName(u.Name, *u.Files)
	}
	return p
}

// hsmProfiles returns the profiles of items for spec, as hsmProfile makes them. It refuses a new profile without a PIN,
// a new utimaco or nshield profile without files, and what hsm.Validate refuses.
func hsmProfiles(spec v1alpha1.ApplianceSpec, items []HsmProfileUpdate) ([]v1alpha1.HsmProfile, *fieldError) {
	next := make([]v1alpha1.HsmProfile, 0, len(items))
	for i, p := range items {
		profile := hsmProfile(spec.Hsm, p)
		if profile.SecretRef == "" {
			return nil, &fieldError{fmt.Sprintf("items[%d].pin", i), "Enter the PIN of the new HSM profile."}
		}
		if takesVendorFiles(p.Vendor) && profile.FilesRef == "" {
			return nil, &fieldError{fmt.Sprintf("items[%d].files", i), "Upload the vendor files of the new HSM profile."}
		}
		next = append(next, profile)
	}
	previous := spec.Hsm
	spec.Hsm = next
	var invalid *hsm.InvalidProfile
	if err := hsm.Validate(&spec, previous); errors.As(err, &invalid) {
		return nil, &fieldError{fmt.Sprintf("items[%d].%s", invalid.Index, invalid.Field), fmt.Sprintf("HSM profile %s: %s.", invalid.Name, invalid.Reason)}
	}
	return next, nil
}

// softHsmPINChange refuses a new PIN for a stored softhsm profile that kept its vendor: its running token keeps the PIN
// it was created with, so the profile has to be removed and added again, which creates a new token.
func (s *Server) softHsmPINChange(ctx context.Context, stored []v1alpha1.HsmProfile, items []HsmProfileUpdate) (*fieldError, error) {
	for i, p := range items {
		if p.Pin == nil || p.Vendor != Softhsm {
			continue
		}
		j := slices.IndexFunc(stored, func(q v1alpha1.HsmProfile) bool { return q.Name == p.Name })
		if j < 0 || stored[j].Vendor != v1alpha1.HsmVendorSoftHSM {
			continue
		}
		pin, err := s.hsmPIN(ctx, stored[j].SecretRef)
		if err != nil {
			return nil, err
		}
		if pin != "" && pin != *p.Pin {
			return &fieldError{fmt.Sprintf("items[%d].pin", i), "The PIN of a SoftHSM test token cannot change. Remove the profile and add it again with the new PIN; its token is created anew, without its keys."}, nil
		}
	}
	return nil, nil
}

// sameHsmProfile tells whether the stored profile p is the one u describes, apart from the PIN and the files.
func sameHsmProfile(p v1alpha1.HsmProfile, u HsmProfileUpdate) bool {
	return p.Kind == string(u.Kind) && p.Vendor == string(u.Vendor) && p.Node == deref(u.Node) && p.Serial == deref(u.Serial) &&
		p.NodeTag == deref(u.NodeTag) && p.Image == deref(u.Image) && maps.Equal(p.Settings, derefMap(u.Settings))
}

// writtenSecret is a PIN or vendor files Secret a save wrote: previous is the Secret as it was, nil when the save
// created it, and uid and resourceVersion identify the write.
type writtenSecret struct {
	name            string
	previous        *corev1.Secret
	uid             types.UID
	resourceVersion string
}

// hsmSecretWrite is the data a save writes to the Secret name, marked with label.
type hsmSecretWrite struct {
	name, label string
	data        map[string][]byte
}

// writeHsmSecrets writes the PIN and the vendor files of each profile of items that carries them to their Secrets, and
// returns the profiles whose PIN or files changed and the Secrets it wrote, also when it fails.
func (s *Server) writeHsmSecrets(ctx context.Context, items []HsmProfileUpdate) ([]string, []writtenSecret, error) {
	var changed []string
	var written []writtenSecret
	for _, p := range items {
		var writes []hsmSecretWrite
		if p.Pin != nil {
			writes = append(writes, hsmSecretWrite{hsmPINSecretName(p.Name), hsm.PINLabel, map[string][]byte{hsm.PINKey: []byte(*p.Pin)}})
		}
		if p.Files != nil {
			writes = append(writes, hsmSecretWrite{hsmFilesSecretName(p.Name, *p.Files), hsm.FilesLabel, *p.Files})
		}
		for _, w := range writes {
			done, err := s.writeHsmSecret(ctx, w.name, w.label, w.data)
			if err != nil {
				return nil, written, err
			}
			if done != nil {
				written = append(written, *done)
				changed = append(changed, p.Name)
			}
		}
	}
	return changed, written, nil
}

// writeHsmSecret writes data to the Secret name, marked with label, and returns the write; nil when the Secret holds
// data already. A Secret marked unreferenced loses its mark before a profile references it again, which keeps the HSM
// controller from deleting it; one the controller deleted before the write is created anew.
func (s *Server) writeHsmSecret(ctx context.Context, name, label string, data map[string][]byte) (*writtenSecret, error) {
	secret, err := s.hsmSecret(ctx, name)
	if err != nil {
		return nil, err
	}
	if secret != nil && maps.EqualFunc(secret.Data, data, bytes.Equal) && secret.Annotations[hsm.UnreferencedAnnotation] == "" {
		return nil, nil
	}
	w := writtenSecret{name: name}
	if secret == nil {
		secret = &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: hsm.Namespace, Name: name}, Type: corev1.SecretTypeOpaque}
	} else {
		w.previous = secret.DeepCopy()
	}
	secret.Data = data
	delete(secret.Annotations, hsm.UnreferencedAnnotation)
	if secret.Labels == nil {
		secret.Labels = map[string]string{}
	}
	secret.Labels[label] = "true"
	if secret.ResourceVersion == "" {
		err = s.deps.Client.Create(ctx, secret, client.FieldOwner(FieldManager))
	} else if err = s.deps.Client.Update(ctx, secret, client.FieldOwner(FieldManager)); apierrors.IsNotFound(err) {
		// The HSM controller deleted the marked Secret meanwhile: the save creates it, and its undo deletes it.
		secret = &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: hsm.Namespace, Name: name, Labels: secret.Labels}, Type: secret.Type, Data: data}
		w.previous = nil
		err = s.deps.Client.Create(ctx, secret, client.FieldOwner(FieldManager))
	}
	if err != nil {
		return nil, fmt.Errorf("write secret %s/%s: %w", hsm.Namespace, name, err)
	}
	w.uid, w.resourceVersion = secret.UID, secret.ResourceVersion
	return &w, nil
}

// undoHsmSecrets undoes the writes of a save that was refused or failed, unless the Appliance holds the profiles saved
// were to be, as after an update that went through although its answer was lost.
func (s *Server) undoHsmSecrets(ctx context.Context, saved []v1alpha1.HsmProfile, written []writtenSecret) error {
	if saved != nil {
		a, err := s.liveAppliance(ctx)
		if err != nil {
			return err
		}
		if equality.Semantic.DeepEqual(a.Spec.Hsm, saved) {
			s.deps.Log.Warn("hsm profiles saved although the update failed; their Secrets are kept")
			return nil
		}
	}
	return s.restoreHsmSecrets(ctx, written)
}

// restoreHsmSecrets undoes the writes of a save that was refused or failed: a Secret it replaced gets its previous
// data back, and is recreated with it when it was deleted meanwhile; one it created is deleted. A Secret written again
// since is left as it is.
func (s *Server) restoreHsmSecrets(ctx context.Context, written []writtenSecret) error {
	var errs []error
	for _, w := range written {
		var err error
		if w.previous == nil {
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: hsm.Namespace, Name: w.name}}
			err = client.IgnoreNotFound(s.deps.Client.Delete(ctx, secret, client.Preconditions{UID: &w.uid, ResourceVersion: &w.resourceVersion}))
		} else {
			secret := w.previous.DeepCopy()
			secret.UID, secret.ResourceVersion = w.uid, w.resourceVersion
			err = s.deps.Client.Update(ctx, secret, client.FieldOwner(FieldManager))
			if apierrors.IsNotFound(err) {
				secret = &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: hsm.Namespace, Name: w.name, Labels: w.previous.Labels}, Type: w.previous.Type, Data: w.previous.Data}
				err = s.deps.Client.Create(ctx, secret, client.FieldOwner(FieldManager))
			}
		}
		switch {
		case apierrors.IsConflict(err):
			s.deps.Log.Warn("hsm Secret written again meanwhile, left as it is", "secret", w.name)
		case err != nil:
			errs = append(errs, fmt.Errorf("restore secret %s/%s: %w", hsm.Namespace, w.name, err))
		}
	}
	return errors.Join(errs...)
}

// secretReader reads a Secret in the HSM namespace; nil when it does not exist.
type secretReader func(ctx context.Context, name string) (*corev1.Secret, error)

// hsmSecretsOnce returns a reader that reads each Secret once and answers again from that read; nil without a name.
func (s *Server) hsmSecretsOnce() secretReader {
	read := map[string]*corev1.Secret{}
	return func(ctx context.Context, name string) (*corev1.Secret, error) {
		if name == "" {
			return nil, nil
		}
		if secret, ok := read[name]; ok {
			return secret, nil
		}
		secret, err := s.hsmSecret(ctx, name)
		if err != nil {
			return nil, err
		}
		read[name] = secret
		return secret, nil
	}
}

// hsmSecret reads a Secret in the HSM namespace past the cache; nil when it does not exist.
func (s *Server) hsmSecret(ctx context.Context, name string) (*corev1.Secret, error) {
	secret := &corev1.Secret{}
	err := s.deps.Reader.Get(ctx, client.ObjectKey{Namespace: hsm.Namespace, Name: name}, secret)
	switch {
	case apierrors.IsNotFound(err):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("read secret %s/%s: %w", hsm.Namespace, name, err)
	}
	return secret, nil
}

// hsmPIN is the PIN the Secret ref holds; empty when ref is empty or the Secret or its PIN is missing.
func (s *Server) hsmPIN(ctx context.Context, ref string) (string, error) {
	if ref == "" {
		return "", nil
	}
	secret, err := s.hsmSecret(ctx, ref)
	if err != nil || secret == nil {
		return "", err
	}
	return string(secret.Data[hsm.PINKey]), nil
}

// PostHsmTest reads the token status of a profile and, when asked and the token is up, runs the self test with the
// stored PIN. A failure is answered with a fixed reason.
func (s *Server) PostHsmTest(ctx context.Context, req PostHsmTestRequestObject) (PostHsmTestResponseObject, error) {
	recordDetails(ctx, map[string]string{"name": req.Name})
	if s.deps.Hsm == nil {
		return PostHsmTest503JSONResponse(hsmUnavailable), nil
	}
	a, err := s.appliance(ctx)
	if apierrors.IsNotFound(err) {
		return PostHsmTest409JSONResponse{ConflictJSONResponse: notSetUp()}, nil
	}
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(a.Spec.Hsm, func(p v1alpha1.HsmProfile) bool { return p.Name == req.Name })
	if i < 0 {
		return PostHsmTest404JSONResponse{NotFoundJSONResponse: hsmNotFound}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, hsm.TestTimeout)
	defer cancel()
	out, err := s.testHsm(ctx, a.Spec.Hsm[i], req.Body != nil && req.Body.SelfTest != nil && *req.Body.SelfTest)
	if err != nil {
		return nil, err
	}
	result := "ok"
	if out.Reason != nil {
		result = string(*out.Reason)
		requestFrom(ctx).result = Failure
	}
	recordDetails(ctx, map[string]string{"name": req.Name, "result": result})
	return PostHsmTest200JSONResponse(out), nil
}

// testHsm tests profile p, with the self test when selfTest is set, against one pod of its connector; the error is a
// failure to read the pod or the PIN.
func (s *Server) testHsm(ctx context.Context, p v1alpha1.HsmProfile, selfTest bool) (HsmTestResult, error) {
	failed := func(out HsmTestResult, reason HsmTestResultReason) (HsmTestResult, error) {
		out.Reason = &reason
		return out, nil
	}
	pod, err := s.deps.Hsm.Pod(ctx, p)
	switch {
	case errors.Is(err, hsm.ErrNotRunning):
		return failed(HsmTestResult{}, HsmTestResultReasonNotRunning)
	case errors.Is(err, hsm.ErrRollingOut):
		return failed(HsmTestResult{}, HsmTestResultReasonRollingOut)
	case err != nil:
		return HsmTestResult{}, fmt.Errorf("the pod of hsm profile %s: %w", p.Name, err)
	}
	token, err := s.deps.Hsm.Token(ctx, pod, p.Name)
	out := HsmTestResult{Token: token}
	switch {
	case err != nil:
		s.deps.Log.Warn("hsm token status unreadable", "profile", p.Name, "error", err)
		return failed(out, HsmTestResultReasonUnreachable)
	case token != tokenUp:
		return failed(out, HsmTestResultReasonTokenDown)
	case !selfTest:
		out.Ok = true
		return out, nil
	}
	pin, err := s.hsmPIN(ctx, p.SecretRef)
	if err != nil {
		return out, err
	}
	if pin == "" {
		return failed(out, HsmTestResultReasonNoPin)
	}
	tested, err := s.deps.Hsm.SelfTest(ctx, pod, p.Name, pin)
	out.TestedToken = optional(tested)
	var stepFailed *hsm.SelfTestError
	switch {
	case errors.As(err, &stepFailed):
		s.deps.Log.Warn("hsm self test failed", "profile", p.Name, "step", stepFailed.Step, "error", err)
		return failed(out, hsmTestReasons[stepFailed.Step])
	case err != nil:
		return out, fmt.Errorf("hsm self test of %s: %w", p.Name, err)
	}
	s.deps.Log.Info("hsm self test passed", "profile", p.Name)
	out.Ok = true
	return out, nil
}
