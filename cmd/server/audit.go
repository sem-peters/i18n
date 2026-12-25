package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"

	"github.com/sempeters/i18n/internal/audit"
	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/reqscope"
	"github.com/sempeters/i18n/internal/storage/contract"
)

// auditHandler is the HTTP handler for scoped audit reading (P7-004,
// AUTH-003, OPS-004). It mounts:
//
//   GET /v1/applications/{app}/audit/events
//   GET /v1/audit/events (instance scope — instance administrators only)
//
// Scope filtering is enforced through the authorization engine AND in SQL:
// the engine gates the request (ActionAuditRead at the requested scope), and
// the ListEvents query narrows rows to the authorized scope, so a scoped
// caller cannot read another application's audit records.
type auditHandler struct {
	db            contract.DBTX
	backend       contract.Backend
	engine        *authz.Engine
	appStore      *domain.ApplicationStore
	authenticator *reqscope.Authenticator
}

func newAuditHandler(
	db contract.DBTX,
	backend contract.Backend,
	engine *authz.Engine,
	appStore *domain.ApplicationStore,
	authenticator *reqscope.Authenticator,
) (*auditHandler, error) {
	if db == nil {
		return nil, fmt.Errorf("audit handler requires a database")
	}
	return &auditHandler{
		db:            db,
		backend:       backend,
		engine:        engine,
		appStore:      appStore,
		authenticator: authenticator,
	}, nil
}

func (h *auditHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/applications/{applicationSlug}/audit/events", h.handleListApplication)
	mux.HandleFunc("GET /v1/audit/events", h.handleListInstance)
}

// handleListApplication lists audit events for one application (P7-004).
// Requires ActionAuditRead at the application scope.
func (h *auditHandler) handleListApplication(w http.ResponseWriter, r *http.Request) {
	identity, ok := reqscope.IdentityFromContext(r.Context())
	if !ok {
		writeAuditError(w, http.StatusUnauthorized, "authentication_required", "authentication required")
		return
	}
	applicationSlug := r.PathValue("applicationSlug")

	app, err := h.appStore.BySlug(r.Context(), applicationSlug)
	if err != nil {
		writeAuditError(w, http.StatusNotFound, "not_found", "application not found")
		return
	}
	subject := authz.Subject{Kind: authz.SubjectUser, ID: identity.Subject.ID}
	decision, err := h.engine.Authorize(r.Context(), authz.Request{
		Subject:       subject,
		Action:        authz.ActionAuditRead,
		ApplicationID: app.ID,
	})
	if err != nil || !decision.Allowed {
		writeAuditError(w, http.StatusForbidden, "forbidden", "audit read not authorized")
		return
	}

	filter := parseAuditListFilter(r)
	filter.ScopeType = audit.ScopeTypeApplication
	filter.ScopeID = applicationSlug

	h.serveList(w, r, filter)
}

// handleListInstance lists instance-scope audit events (P7-004). Requires
// instance-administrator authorization (ActionAuditRead at instance scope).
func (h *auditHandler) handleListInstance(w http.ResponseWriter, r *http.Request) {
	identity, ok := reqscope.IdentityFromContext(r.Context())
	if !ok {
		writeAuditError(w, http.StatusUnauthorized, "authentication_required", "authentication required")
		return
	}
	subject := authz.Subject{Kind: authz.SubjectUser, ID: identity.Subject.ID}
	decision, err := h.engine.Authorize(r.Context(), authz.Request{
		Subject:  subject,
		Action:   authz.ActionAuditRead,
		Instance: true,
	})
	if err != nil || !decision.Allowed {
		writeAuditError(w, http.StatusForbidden, "forbidden", "instance audit read not authorized")
		return
	}

	filter := parseAuditListFilter(r)
	filter.ScopeType = audit.ScopeTypeInstance

	h.serveList(w, r, filter)
}

// serveList executes the audit list query and writes the response.
func (h *auditHandler) serveList(w http.ResponseWriter, r *http.Request, filter audit.ListFilter) {
	events, err := audit.ListEvents(r.Context(), h.db, h.backend, filter)
	if err != nil {
		writeAuditError(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}

	type eventResponse struct {
		Sequence          int64             `json:"sequence"`
		OccurredAt        string            `json:"occurredAt"`
		ActorType         string            `json:"actorType"`
		ActorID           string            `json:"actorId"`
		ScopeType         string            `json:"scopeType"`
		ScopeID           string            `json:"scopeId,omitempty"`
		Action            string            `json:"action"`
		RequestID         string            `json:"requestId,omitempty"`
		CorrelationID     string            `json:"correlationId,omitempty"`
		IdempotencyKey    string            `json:"idempotencyKey,omitempty"`
		ContentRevision   *int64            `json:"contentRevision,omitempty"`
		StructureRevision *int64            `json:"structureRevision,omitempty"`
		ChangeCounts      map[string]string `json:"changeCounts,omitempty"`
	}
	resp := make([]eventResponse, 0, len(events))
	for _, event := range events {
		resp = append(resp, eventResponse{
			Sequence:          event.Sequence,
			OccurredAt:        event.OccurredAt.Format("2006-01-02T15:04:05.999999999Z07:00"),
			ActorType:         event.ActorType,
			ActorID:           event.ActorID,
			ScopeType:         event.ScopeType,
			ScopeID:           event.ScopeID,
			Action:            event.Action,
			RequestID:         event.RequestID,
			CorrelationID:     event.CorrelationID,
			IdempotencyKey:    event.IdempotencyKey,
			ContentRevision:   event.ContentRevision,
			StructureRevision: event.StructureRevision,
			ChangeCounts:      event.ChangeCounts,
		})
	}

	nextCursor := ""
	if len(events) == filter.Limit && len(events) > 0 {
		nextCursor = strconv.FormatInt(events[len(events)-1].Sequence, 10)
	}
	writeAuditJSON(w, http.StatusOK, map[string]any{
		"schemaVersion": "audit-list-result.v1",
		"events":        resp,
		"nextCursor":    nextCursor,
	})
}

// parseAuditListFilter extracts the list filter from query parameters.
func parseAuditListFilter(r *http.Request) audit.ListFilter {
	filter := audit.ListFilter{Limit: 100}
	q := r.URL.Query()
	if after := q.Get("after"); after != "" {
		if seq, err := strconv.ParseInt(after, 10, 64); err == nil && seq >= 0 {
			filter.AfterSequence = seq
		}
	}
	if limit := q.Get("limit"); limit != "" {
		if n, err := strconv.Atoi(limit); err == nil && n >= 1 && n <= audit.MaxListPageSize {
			filter.Limit = n
		}
	}
	if prefix := q.Get("action"); prefix != "" {
		filter.ActionPrefix = prefix
	}
	return filter
}

func writeAuditJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeAuditError(w http.ResponseWriter, status int, code, message string) {
	writeAuditJSON(w, status, map[string]any{
		"error": map[string]string{"code": code, "message": message},
	})
}

// ensure context import is used.
var _ = context.Background
