package main

import (
	"context"
	"fmt"
	"net/http"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/changefeed"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/realtime"
	"github.com/sempeters/i18n/internal/reqscope"
)

// engineScopeResolver bridges the P2-001 authorization engine to the
// realtime hub's ScopeResolver port (P5-002, RT-002, AUTH-009). Every check
// goes through the engine's Authorize method with the content.read action, so
// WebSocket subscription and delivery filtering enforce exactly the same
// scope matrix as the REST API — no separate permission model that could
// drift. The resolver fails closed: any engine error denies delivery.
type engineScopeResolver struct {
	engine      *authz.Engine
	application *domain.ApplicationStore
}

// newEngineScopeResolver builds the scope resolver over the engine and the
// application store (the store resolves public slugs to internal IDs the
// engine's grant reader expects).
func newEngineScopeResolver(engine *authz.Engine, appStore *domain.ApplicationStore) *engineScopeResolver {
	return &engineScopeResolver{engine: engine, application: appStore}
}

// resolveApplicationID resolves a public application slug to the internal ID
// the engine's grant reader expects.
func (r *engineScopeResolver) resolveApplicationID(ctx context.Context, applicationSlug string) (string, error) {
	app, err := r.application.BySlug(ctx, applicationSlug)
	if err != nil {
		return "", err
	}
	return app.ID, nil
}

// CanReadApplication implements realtime.ScopeResolver.
func (r *engineScopeResolver) CanReadApplication(ctx context.Context, subjectID, applicationSlug string) (bool, error) {
	appID, err := r.resolveApplicationID(ctx, applicationSlug)
	if err != nil {
		return false, nil // fail closed: unknown application
	}
	subject := authz.Subject{Kind: authz.SubjectUser, ID: subjectID}
	decision, err := r.engine.Authorize(ctx, authz.Request{
		Subject:       subject,
		Action:        authz.ActionContentRead,
		ApplicationID: appID,
	})
	if err != nil {
		return false, nil // fail closed
	}
	return decision.Allowed, nil
}

// CanReadEnvironment implements realtime.ScopeResolver.
func (r *engineScopeResolver) CanReadEnvironment(ctx context.Context, subjectID, applicationSlug, environmentSlug string) (bool, error) {
	appID, err := r.resolveApplicationID(ctx, applicationSlug)
	if err != nil {
		return false, nil // fail closed
	}
	subject := authz.Subject{Kind: authz.SubjectUser, ID: subjectID}
	decision, err := r.engine.Authorize(ctx, authz.Request{
		Subject:       subject,
		Action:        authz.ActionContentRead,
		ApplicationID: appID,
		Environment:   environmentSlug,
	})
	if err != nil {
		return false, nil // fail closed
	}
	return decision.Allowed, nil
}

// realtimeHandler is the HTTP handler for the WebSocket subscription
// endpoint (P5-002). It authenticates the request through the reqscope
// Authenticator (the same middleware chain as the REST API), resolves the
// subscription parameters from the query string, and upgrades the connection
// through the realtime hub.
//
// Route: GET /v1/applications/{applicationSlug}/realtime/subscribe
//   ?environment={slug}  (optional; narrows to one environment)
//   &after={sequence}    (optional; replay position, default 0)
//
// The handler fails closed: unauthenticated requests receive 401 before the
// upgrade, and scope denials receive 403.
type realtimeHandler struct {
	hub          *realtime.Hub
	authenticator *reqscope.Authenticator
}

// newRealtimeHandler builds the WebSocket subscription handler.
func newRealtimeHandler(hub *realtime.Hub, authenticator *reqscope.Authenticator) (*realtimeHandler, error) {
	if hub == nil {
		return nil, fmt.Errorf("realtime handler requires a hub")
	}
	if authenticator == nil {
		return nil, fmt.Errorf("realtime handler requires an authenticator")
	}
	return &realtimeHandler{hub: hub, authenticator: authenticator}, nil
}

// RegisterRoutes registers the WebSocket subscription route on the mux.
func (h *realtimeHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/applications/{applicationSlug}/realtime/subscribe", h.handleSubscribe)
}

// handleSubscribe upgrades one authenticated request to a WebSocket
// subscription (P5-002, RT-002).
func (h *realtimeHandler) handleSubscribe(w http.ResponseWriter, r *http.Request) {
	// The reqscope Authenticator middleware has already bound the identity to
	// the request context; read it back here.
	identity, ok := reqscope.IdentityFromContext(r.Context())
	if !ok {
		writeRealtimeError(w, http.StatusUnauthorized, "authentication_required", "authentication required")
		return
	}

	applicationSlug := r.PathValue("applicationSlug")
	if applicationSlug == "" {
		writeRealtimeError(w, http.StatusBadRequest, "validation_failed", "application slug is required")
		return
	}

	environmentSlug := r.URL.Query().Get("environment")
	afterSequence := int64(0)
	if after := r.URL.Query().Get("after"); after != "" {
		if _, err := fmt.Sscanf(after, "%d", &afterSequence); err != nil || afterSequence < 0 {
			writeRealtimeError(w, http.StatusBadRequest, "validation_failed", "after must be a non-negative integer")
			return
		}
	}

	sub := realtime.Subscription{
		SubjectID:       identity.Subject.ID,
		ApplicationSlug: applicationSlug,
		EnvironmentSlug: environmentSlug,
		AfterSequence:   afterSequence,
	}

	if err := h.hub.ServeWS(r.Context(), w, r, sub); err != nil {
		// ServeWS only returns an error before the upgrade completes (scope
		// denial, hub closed); after the upgrade it blocks until disconnect.
		writeRealtimeError(w, http.StatusForbidden, "scope_denied", "subscription denied")
	}
}

// writeRealtimeError writes a structured error response for pre-upgrade
// failures. Post-upgrade errors are delivered as WebSocket close frames by
// the hub itself.
func writeRealtimeError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	fmt.Fprintf(w, `{"error":{"code":%q,"message":%q}}`, code, message)
}

// realtimeStack bundles the P5 realtime components constructed by the
// composition root: the durable change feed, the in-memory WebSocket hub, and
// the cancellation function for the hub's background relay loop. The HTTP
// subscription handler is constructed separately (it needs the reqscope
// Authenticator, which is created later in the composition root).
type realtimeStack struct {
	feed   *changefeed.Feed
	hub    *realtime.Hub
	cancel context.CancelFunc
}

// Close stops the hub's background relay loop and disconnects every
// connection (graceful shutdown).
func (s *realtimeStack) Close() {
	if s.cancel != nil {
		s.cancel()
	}
	if s.hub != nil {
		_ = s.hub.Close()
	}
}
