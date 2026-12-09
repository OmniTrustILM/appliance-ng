package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/auth"
	"github.com/OmniTrustILM/appliance-ng/internal/hsm"
)

const (
	// hsmPath is the path of the HSM profiles; each profile's test is below it.
	hsmPath = auth.APIBase + "/hsm"
	// pathHsmSpec is the JSON path of the HSM profiles, which every change of them records.
	pathHsmSpec = "spec.hsm"
	// tokenUp is the provider's status of a token its broker publishes.
	tokenUp = "UP"
	// hsmPINSuffix ends the name of the PIN Secret the API writes for a profile.
	hsmPINSuffix = "-pin"
	// hsmPINLabel marks the PIN Secrets the API wrote; only those are ever deleted by it.
	hsmPINLabel = "appliance.otilm.com/hsm-pin"
	// maxHsmProfiles is the number of HSM profiles the Appliance holds at most.
	maxHsmProfiles = 16
	// hsmSaveTimeout bounds the writes of a save and their undo, which run to the end once begun.
	hsmSaveTimeout = 30 * time.Second
)

var (
	// hsmProfileName is the pattern of a profile name, as the Appliance's schema has it.
	hsmProfileName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,38}[a-z0-9])?$`)

	hsmNotFound    = NotFoundJSONResponse{Code: codeNotFound, Message: "There is no HSM profile of that name."}
	hsmUnavailable = Error{Code: "hsm_unavailable", Message: "The manager cannot reach the HSM connectors."}
	hsmChanged     = ConflictJSONResponse{Code: "hsm_changed", Message: "The HSM profiles were changed meanwhile. Reload them and make the change again."}
	hsmUpdating    = ConflictJSONResponse{Code: "update_running", Message: "A system update is rebooting the nodes. Place a USB HSM on a node once it is done."}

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
	// SelfTest generates a throwaway key pair on profile's token in pod with pin, signs with it and destroys it; it
	// fails with an *hsm.SelfTestError.
	SelfTest(ctx context.Context, pod *corev1.Pod, profile, pin string) error
}

// hsmPINSecretName is the Secret in the HSM namespace that holds the PIN of the profile name.
func hsmPINSecretName(name string) string {
	return "hsm-" + name + hsmPINSuffix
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
	items := make([]HsmProfile, 0, len(a.Spec.Hsm))
	for _, p := range a.Spec.Hsm {
		pin, err := s.hsmPIN(ctx, p.SecretRef)
		if err != nil {
			return nil, err
		}
		item := HsmProfile{Name: p.Name, Kind: HsmKind(p.Kind), Vendor: HsmVendor(p.Vendor), Node: optional(p.Node), NodeTag: optional(p.NodeTag), PinSet: pin != ""}
		if i := slices.IndexFunc(a.Status.Hsm, func(st v1alpha1.HsmProfileStatus) bool { return st.Name == p.Name }); i >= 0 {
			item.Status = hsmStatus(a.Status.Hsm[i])
		}
		items = append(items, item)
	}
	return GetHsm200JSONResponse{Items: items, Version: hsmVersion(a.Spec.Hsm)}, nil
}

// hsmVersion identifies the stored profiles: a hash of them, which changes whenever they do.
func hsmVersion(profiles []v1alpha1.HsmProfile) string {
	if len(profiles) == 0 {
		profiles = nil
	}
	content, _ := json.Marshal(profiles)
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:16])
}

func hsmStatus(st v1alpha1.HsmProfileStatus) *HsmProfileStatus {
	out := &HsmProfileStatus{Available: st.Available, DevicePresent: st.DevicePresent, Token: optional(st.Token), Reason: optional(st.Reason)}
	if st.LastRecovery != nil {
		out.LastRecovery = &st.LastRecovery.Time
	}
	return out
}

// newUSBPlacement tells whether items place a usb profile on a node that previous does not place it on.
func newUSBPlacement(previous []v1alpha1.HsmProfile, items []HsmProfileUpdate) bool {
	for _, item := range items {
		if item.Kind != Usb || item.Node == nil {
			continue
		}
		if !slices.ContainsFunc(previous, func(p v1alpha1.HsmProfile) bool {
			return p.Name == item.Name && p.Kind == v1alpha1.HsmKindUSB && p.Node == *item.Node
		}) {
			return true
		}
	}
	return false
}

// refuseHsmSave answers a save of body that may not be made, checked before any PIN is written; nil when it may.
func (s *Server) refuseHsmSave(ctx context.Context, body HsmUpdate) (PutHsmResponseObject, error) {
	a, err := s.liveAppliance(ctx)
	if apierrors.IsNotFound(err) {
		return PutHsm409JSONResponse{ConflictJSONResponse: notSetUp()}, nil
	}
	if err != nil {
		return nil, err
	}
	if hsmVersion(a.Spec.Hsm) != body.Version {
		return PutHsm409JSONResponse{ConflictJSONResponse: hsmChanged}, nil
	}
	if systemUpdateRefuses(a, body.Items) {
		return PutHsm409JSONResponse{ConflictJSONResponse: hsmUpdating}, nil
	}
	// The profiles are checked before any PIN is written, and again against the Appliance they replace.
	if _, ferr := hsmProfiles(a.Spec, body.Items); ferr != nil {
		return PutHsm400JSONResponse{BadRequestJSONResponse: badRequestField(ferr.field, ferr.message)}, nil
	}
	ferr, err := s.softHsmPINChange(ctx, a.Spec.Hsm, body.Items)
	if err != nil || ferr == nil {
		return nil, err
	}
	return PutHsm400JSONResponse{BadRequestJSONResponse: badRequestField(ferr.field, ferr.message)}, nil
}

// PutHsm replaces the HSM profiles, when they are still those of the version the change was made from. A PIN goes to
// the profile's Secret in the HSM namespace, which the profile then references; a profile without one keeps the
// Secret it references. The PIN Secrets of removed profiles are deleted. Once the first PIN is written, the save and
// its undo run to the end even when the caller goes away.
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
	if refused, err := s.refuseHsmSave(ctx, *req.Body); refused != nil || err != nil {
		return refused, err
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hsmSaveTimeout)
	defer cancel()
	changed, written, err := s.writeHsmPINs(wctx, req.Body.Items)
	if err != nil {
		return nil, errors.Join(err, s.restoreHsmPINs(wctx, written))
	}
	res, err := s.saveHsmProfiles(wctx, *req.Body)
	switch {
	case err != nil:
		return nil, errors.Join(err, s.restoreHsmPINs(wctx, written))
	case res.stale || res.updating || res.invalid != nil:
		if err := s.restoreHsmPINs(wctx, written); err != nil {
			return nil, err
		}
		if res.stale {
			return PutHsm409JSONResponse{ConflictJSONResponse: hsmChanged}, nil
		}
		if res.updating {
			return PutHsm409JSONResponse{ConflictJSONResponse: hsmUpdating}, nil
		}
		return PutHsm400JSONResponse{BadRequestJSONResponse: badRequestField(res.invalid.field, res.invalid.message)}, nil
	}
	// The profiles are saved: a PIN Secret that stays behind is swept by the next save.
	if err := s.sweepHsmPINs(wctx, res.saved); err != nil {
		s.deps.Log.Warn("unreferenced hsm PIN Secrets not deleted", "error", err)
	}
	changed = changedHsmProfiles(changed, res.previous, req.Body.Items)
	if len(changed) > 0 {
		recordPaths(ctx, []string{pathHsmSpec})
		recordDetails(ctx, map[string]string{"profiles": strings.Join(changed, ",")})
	}
	s.deps.Log.Info("hsm profiles saved", "profiles", len(req.Body.Items), "changed", changed)
	return PutHsm202Response{}, nil
}

// hsmSave is the outcome of saveHsmProfiles: the profiles replaced and saved, or why none were.
type hsmSave struct {
	previous, saved []v1alpha1.HsmProfile
	stale, updating bool
	invalid         *fieldError
}

// liveAppliance reads the Appliance past the cache, so that a save sees the update an API call just started.
func (s *Server) liveAppliance(ctx context.Context) (*v1alpha1.Appliance, error) {
	a := &v1alpha1.Appliance{}
	if err := s.deps.Reader.Get(ctx, client.ObjectKey{Name: v1alpha1.ApplianceName}, a); err != nil {
		return nil, fmt.Errorf("read the Appliance: %w", err)
	}
	return a, nil
}

// systemUpdateRefuses reports whether a system update runs on a and items place a USB profile on a node it was not
// on: the update was admitted without a confirmation for the USB HSMs it did not see.
func systemUpdateRefuses(a *v1alpha1.Appliance, items []HsmProfileUpdate) bool {
	u := a.Status.Update
	return u.Unfinished() && u.Kind == v1alpha1.UpdateKindSystem && newUSBPlacement(a.Spec.Hsm, items)
}

// saveHsmProfiles replaces the Appliance's HSM profiles with those of body, unless they changed since its version, a
// system update refuses them or the Appliance they replace refuses them, retrying on conflicts. The Appliance is read
// past the cache, and a status write since the read fails the update with a conflict, so every try sees the update.
func (s *Server) saveHsmProfiles(ctx context.Context, body HsmUpdate) (hsmSave, error) {
	var res hsmSave
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		res = hsmSave{}
		a, err := s.liveAppliance(ctx)
		if err != nil {
			return err
		}
		if res.stale = hsmVersion(a.Spec.Hsm) != body.Version; res.stale {
			return nil
		}
		if res.updating = systemUpdateRefuses(a, body.Items); res.updating {
			return nil
		}
		next, invalid := hsmProfiles(a.Spec, body.Items)
		if res.invalid = invalid; invalid != nil {
			return nil
		}
		res.previous, res.saved = a.Spec.Hsm, next
		if slices.Equal(res.previous, next) {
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
			return &fieldError{field("vendor"), "Choose the vendor yubihsm or softhsm."}
		case p.Pin != nil && (*p.Pin == "" || !printable(*p.Pin)):
			return &fieldError{field("pin"), "Enter a PIN of printable characters."}
		}
	}
	return nil
}

// hsmProfiles returns the profiles of items for spec: a profile with a PIN references its PIN Secret, one without
// keeps the Secret its stored profile references. It refuses a new profile without a PIN and what hsm.Validate
// refuses.
func hsmProfiles(spec v1alpha1.ApplianceSpec, items []HsmProfileUpdate) ([]v1alpha1.HsmProfile, *fieldError) {
	next := make([]v1alpha1.HsmProfile, 0, len(items))
	for i, p := range items {
		profile := v1alpha1.HsmProfile{Name: p.Name, Kind: string(p.Kind), Vendor: string(p.Vendor), Node: deref(p.Node), NodeTag: deref(p.NodeTag)}
		if p.Pin != nil {
			profile.SecretRef = hsmPINSecretName(p.Name)
		} else if j := slices.IndexFunc(spec.Hsm, func(q v1alpha1.HsmProfile) bool { return q.Name == p.Name }); j >= 0 {
			profile.SecretRef = spec.Hsm[j].SecretRef
		}
		if profile.SecretRef == "" {
			return nil, &fieldError{fmt.Sprintf("items[%d].pin", i), "Enter the PIN of the new HSM profile."}
		}
		next = append(next, profile)
	}
	spec.Hsm = next
	var invalid *hsm.InvalidProfile
	if err := hsm.Validate(&spec); errors.As(err, &invalid) {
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

// sameHsmProfile tells whether the stored profile p is the one u describes, apart from the PIN.
func sameHsmProfile(p v1alpha1.HsmProfile, u HsmProfileUpdate) bool {
	return p.Kind == string(u.Kind) && p.Vendor == string(u.Vendor) && p.Node == deref(u.Node) && p.NodeTag == deref(u.NodeTag)
}

// writtenPIN is a PIN Secret a save wrote: previous is the Secret as it was, nil when the save created it, and uid and
// resourceVersion identify the write.
type writtenPIN struct {
	name            string
	previous        *corev1.Secret
	uid             types.UID
	resourceVersion string
}

// writeHsmPINs writes the PIN of each profile of items that carries one to its Secret, and returns the profiles whose
// PIN changed and the Secrets it wrote, also when it fails.
func (s *Server) writeHsmPINs(ctx context.Context, items []HsmProfileUpdate) ([]string, []writtenPIN, error) {
	var changed []string
	var written []writtenPIN
	for _, p := range items {
		if p.Pin == nil {
			continue
		}
		name := hsmPINSecretName(p.Name)
		secret, err := s.hsmSecret(ctx, name)
		if err != nil {
			return nil, written, err
		}
		if secret != nil && string(secret.Data[hsm.PINKey]) == *p.Pin {
			continue
		}
		w := writtenPIN{name: name}
		if secret == nil {
			secret = &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: hsm.Namespace, Name: name}, Type: corev1.SecretTypeOpaque}
		} else {
			w.previous = secret.DeepCopy()
		}
		secret.Data = map[string][]byte{hsm.PINKey: []byte(*p.Pin)}
		if secret.Labels == nil {
			secret.Labels = map[string]string{}
		}
		secret.Labels[hsmPINLabel] = "true"
		if secret.ResourceVersion == "" {
			err = s.deps.Client.Create(ctx, secret, client.FieldOwner(FieldManager))
		} else {
			err = s.deps.Client.Update(ctx, secret, client.FieldOwner(FieldManager))
		}
		if err != nil {
			return nil, written, fmt.Errorf("write secret %s/%s: %w", hsm.Namespace, name, err)
		}
		w.uid, w.resourceVersion = secret.UID, secret.ResourceVersion
		written = append(written, w)
		changed = append(changed, p.Name)
	}
	return changed, written, nil
}

// restoreHsmPINs undoes the writes of a save that was refused or failed: a Secret it replaced gets its previous data
// back, and is recreated with it when it was deleted meanwhile; one it created is deleted. A Secret written again
// since is left as it is.
func (s *Server) restoreHsmPINs(ctx context.Context, written []writtenPIN) error {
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
			s.deps.Log.Warn("hsm PIN Secret written again meanwhile, left as it is", "secret", w.name)
		case err != nil:
			errs = append(errs, fmt.Errorf("restore secret %s/%s: %w", hsm.Namespace, w.name, err))
		}
	}
	return errors.Join(errs...)
}

// sweepHsmPINs deletes the PIN Secrets the API wrote, marked with hsmPINLabel, that no profile of saved references.
func (s *Server) sweepHsmPINs(ctx context.Context, saved []v1alpha1.HsmProfile) error {
	list := &corev1.SecretList{}
	if err := s.deps.Reader.List(ctx, list, client.InNamespace(hsm.Namespace), client.MatchingLabels{hsmPINLabel: "true"}); err != nil {
		return fmt.Errorf("list secrets in %s: %w", hsm.Namespace, err)
	}
	var errs []error
	for i := range list.Items {
		name := list.Items[i].Name
		if slices.ContainsFunc(saved, func(p v1alpha1.HsmProfile) bool { return p.SecretRef == name }) {
			continue
		}
		if err := s.deps.Client.Delete(ctx, &list.Items[i]); client.IgnoreNotFound(err) != nil {
			errs = append(errs, fmt.Errorf("delete secret %s/%s: %w", hsm.Namespace, name, err))
		}
	}
	return errors.Join(errs...)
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
	err = s.deps.Hsm.SelfTest(ctx, pod, p.Name, pin)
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
