package api

import (
	"context"
	"fmt"
	"net/http"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/talos"
)

const (
	codeUnavailable    = "talos_unavailable"
	messageUnavailable = "The node cannot be reached at the moment; try again shortly."
)

// PostSystemReboot reboots the node once the request confirms it.
func (s *Server) PostSystemReboot(ctx context.Context, req PostSystemRebootRequestObject) (PostSystemRebootResponseObject, error) {
	status, refusal, err := s.power(ctx, req.Body, "reboot", talos.Node.Reboot)
	switch status {
	case http.StatusBadRequest:
		return PostSystemReboot400JSONResponse{BadRequestJSONResponse: BadRequestJSONResponse(refusal)}, nil
	case http.StatusNotFound:
		return PostSystemReboot404JSONResponse{NotFoundJSONResponse: NotFoundJSONResponse(refusal)}, nil
	case http.StatusConflict:
		return PostSystemReboot409JSONResponse{ConflictJSONResponse: ConflictJSONResponse(refusal)}, nil
	case http.StatusServiceUnavailable:
		return PostSystemReboot503JSONResponse{ServiceUnavailableJSONResponse: ServiceUnavailableJSONResponse(refusal)}, nil
	}
	if err != nil {
		return nil, err
	}
	return PostSystemReboot202Response{}, nil
}

// PostSystemShutdown shuts the node down once the request confirms it.
func (s *Server) PostSystemShutdown(ctx context.Context, req PostSystemShutdownRequestObject) (PostSystemShutdownResponseObject, error) {
	status, refusal, err := s.power(ctx, req.Body, "shutdown", talos.Node.Shutdown)
	switch status {
	case http.StatusBadRequest:
		return PostSystemShutdown400JSONResponse{BadRequestJSONResponse: BadRequestJSONResponse(refusal)}, nil
	case http.StatusNotFound:
		return PostSystemShutdown404JSONResponse{NotFoundJSONResponse: NotFoundJSONResponse(refusal)}, nil
	case http.StatusConflict:
		return PostSystemShutdown409JSONResponse{ConflictJSONResponse: ConflictJSONResponse(refusal)}, nil
	case http.StatusServiceUnavailable:
		return PostSystemShutdown503JSONResponse{ServiceUnavailableJSONResponse: ServiceUnavailableJSONResponse(refusal)}, nil
	}
	if err != nil {
		return nil, err
	}
	return PostSystemShutdown202Response{}, nil
}

// power runs action, reboot or shutdown, once body confirms it, and returns the status of the answer with the error
// to answer a refusal with. On a cluster of several nodes it runs as the node action on the node body names, or on
// the only voting node when it names none; else act runs on this node.
func (s *Server) power(ctx context.Context, body *SystemPower, action string, act func(talos.Node, context.Context) error) (int, Error, error) {
	if body == nil || !body.Confirm {
		return http.StatusBadRequest, Error(badRequestField("confirm", "Confirm the "+action+".")), nil
	}
	node := deref(body.Node)
	a, err := s.appliance(ctx)
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return 0, Error{}, err
	case len(a.Spec.Cluster.Nodes) > 1 && node == "":
		voting := soleVoting(a)
		if voting == "" {
			return http.StatusBadRequest, Error(badRequestField("node", "Choose the node to "+action+".")), nil
		}
		return s.startAction(ctx, action, voting)
	case len(a.Spec.Cluster.Nodes) > 1:
		return s.startAction(ctx, action, node)
	case node != "" && a.Spec.NodeNamed(node) == nil:
		return http.StatusNotFound, Error{Code: "unknown_node", Message: "The cluster has no such node."}, nil
	}
	return s.powerLocal(ctx, action, act)
}

// soleVoting is the host name of the only voting node of a; empty when a has several.
func soleVoting(a *v1alpha1.Appliance) string {
	voting := ""
	for _, n := range a.Spec.Cluster.Nodes {
		if !n.Voting() {
			continue
		}
		if voting != "" {
			return ""
		}
		voting = n.HostName
	}
	return voting
}

// powerLocal runs act on this node. The audit entry is written first: once the node goes down, the answer and the
// entry the audited handler writes after it may never come.
func (s *Server) powerLocal(ctx context.Context, action string, act func(talos.Node, context.Context) error) (int, Error, error) {
	unavailable := Error{Code: codeUnavailable, Message: messageUnavailable}
	if s.deps.Talos == nil {
		return http.StatusServiceUnavailable, unavailable, nil
	}
	node, err := s.deps.Talos(ctx)
	if err != nil {
		s.deps.Log.Warn("no access to the Talos API", "action", action, "error", err)
		return http.StatusServiceUnavailable, unavailable, nil
	}
	if err := s.writeAudit(ctx, Success); err != nil {
		return 0, Error{}, fmt.Errorf("write the audit entry of the %s: %w", action, err)
	}
	if err := act(node, ctx); err != nil {
		// The Talos error names no secret: the request carries none.
		s.deps.Log.Error("the node refused the request or could not be reached", "action", action, "error", err)
		return http.StatusServiceUnavailable, unavailable, nil
	}
	s.deps.Log.Info("node "+action+" requested", "user", requestFrom(ctx).user)
	return http.StatusAccepted, Error{}, nil
}
