package api

import (
	"context"
	"errors"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/auth"
)

// debugLoggingPath is the path of a component's debug logging.
const debugLoggingPath = auth.APIBase + "/logging/debug/{component}"

// componentMessage asks for a component that can log at debug level.
const componentMessage = "Choose the component manager, ilm or keycloak."

// debugComponents are the components that can log at debug level, in the console's order.
var debugComponents = []DebugComponentName{Manager, Ilm, Keycloak}

// debugDurations are the times a component can log at debug level for.
var debugDurations = map[DebugLoggingRequestDuration]time.Duration{
	DebugLoggingRequestDurationN15m: 15 * time.Minute,
	DebugLoggingRequestDurationN1h:  time.Hour,
	DebugLoggingRequestDurationN4h:  4 * time.Hour,
	DebugLoggingRequestDurationN24h: v1alpha1.MaxDebugDuration,
}

// errDebugUnavailable refuses debug logging for a component the appliance does not run.
var errDebugUnavailable = errors.New("the component cannot log at debug level")

// debugAvailable reports whether the component can log at debug level: ILM once the platform is chosen, Keycloak
// while it is the managed one.
func debugAvailable(spec *v1alpha1.ApplianceSpec, component DebugComponentName) bool {
	switch component {
	case Ilm:
		return spec.Platform != nil
	case Keycloak:
		return spec.Platform != nil && spec.Platform.Identity == nil
	default:
		return true
	}
}

// GetLogging lists the components with whether they can log at debug level and until when they do. It reads past
// the cache, so that the page shows a change it just made.
func (s *Server) GetLogging(ctx context.Context, _ GetLoggingRequestObject) (GetLoggingResponseObject, error) {
	a, err := s.liveAppliance(ctx)
	if apierrors.IsNotFound(err) {
		return GetLogging409JSONResponse{ConflictJSONResponse: notSetUp()}, nil
	}
	if err != nil {
		return nil, err
	}
	now := s.deps.Now()
	out := LoggingSettings{Components: make([]DebugComponent, 0, len(debugComponents))}
	for _, c := range debugComponents {
		item := DebugComponent{Component: c, Available: debugAvailable(&a.Spec, c)}
		for _, d := range a.Spec.ActiveDebug(now) {
			if d.Component == string(c) {
				until := d.Until.UTC()
				item.DebugUntil = &until
			}
		}
		out.Components = append(out.Components, item)
	}
	if out.Destinations, err = s.logDestinations(ctx, &a.Spec); err != nil {
		return nil, err
	}
	return GetLogging200JSONResponse(out), nil
}

// PutDebugLogging makes a component log at debug level from now for the chosen duration.
func (s *Server) PutDebugLogging(ctx context.Context, req PutDebugLoggingRequestObject) (PutDebugLoggingResponseObject, error) {
	if !req.Component.Valid() {
		return PutDebugLogging400JSONResponse{BadRequestJSONResponse: badRequestField("component", componentMessage)}, nil
	}
	if req.Body == nil || !req.Body.Duration.Valid() {
		return PutDebugLogging400JSONResponse{BadRequestJSONResponse: badRequestField("duration", "Choose 15m, 1h, 4h or 24h.")}, nil
	}
	until := s.deps.Now().Add(debugDurations[req.Body.Duration]).UTC().Truncate(time.Second)
	err := s.updateLogging(ctx, func(spec *v1alpha1.ApplianceSpec) (bool, error) {
		if !debugAvailable(spec, req.Component) {
			return false, errDebugUnavailable
		}
		spec.SetDebug(string(req.Component), until)
		return true, nil
	})
	switch {
	case apierrors.IsNotFound(err):
		return PutDebugLogging409JSONResponse{ConflictJSONResponse: notSetUp()}, nil
	case errors.Is(err, errDebugUnavailable):
		return PutDebugLogging409JSONResponse{ConflictJSONResponse: ConflictJSONResponse{
			Code: "component_unavailable", Message: "The appliance does not run this component.",
		}}, nil
	case err != nil:
		return nil, err
	}
	details := map[string]string{"component": string(req.Component), "until": until.Format(time.RFC3339)}
	recordDetails(ctx, details)
	recordPaths(ctx, []string{"spec.logging.debug"})
	s.deps.Log.Info("debug logging turned on", "component", req.Component, "until", details["until"])
	return PutDebugLogging202Response{}, nil
}

// DeleteDebugLogging returns a component to its normal level.
func (s *Server) DeleteDebugLogging(ctx context.Context, req DeleteDebugLoggingRequestObject) (DeleteDebugLoggingResponseObject, error) {
	if !req.Component.Valid() {
		return DeleteDebugLogging400JSONResponse{BadRequestJSONResponse: badRequestField("component", componentMessage)}, nil
	}
	var removed bool
	err := s.updateLogging(ctx, func(spec *v1alpha1.ApplianceSpec) (bool, error) {
		removed = spec.RemoveDebug(string(req.Component))
		return removed, nil
	})
	if apierrors.IsNotFound(err) {
		return DeleteDebugLogging409JSONResponse{ConflictJSONResponse: notSetUp()}, nil
	}
	if err != nil {
		return nil, err
	}
	recordDetails(ctx, map[string]string{"component": string(req.Component)})
	if removed {
		recordPaths(ctx, []string{"spec.logging.debug"})
		s.deps.Log.Info("debug logging turned off", "component", req.Component)
	}
	return DeleteDebugLogging202Response{}, nil
}

// updateLogging changes the Appliance's spec with change on a read past the cache, retried on a conflict; change
// reports whether it changed anything to write.
func (s *Server) updateLogging(ctx context.Context, change func(*v1alpha1.ApplianceSpec) (bool, error)) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		a, err := s.liveAppliance(ctx)
		if err != nil {
			return err
		}
		changed, err := change(&a.Spec)
		if err != nil || !changed {
			return err
		}
		return s.deps.Client.Update(ctx, a, client.FieldOwner(FieldManager))
	})
}

// statusDebug lists the components of spec that log at debug level at now.
func statusDebug(spec *v1alpha1.ApplianceSpec, now time.Time) *[]DebugLogging {
	active := spec.ActiveDebug(now)
	if len(active) == 0 {
		return nil
	}
	out := make([]DebugLogging, len(active))
	for i, d := range active {
		out[i] = DebugLogging{Component: DebugComponentName(d.Component), Until: d.Until.UTC()}
	}
	return &out
}
