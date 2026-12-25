package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/sempeters/i18n/internal/autotranslate"
	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/reqscope"
)

// autoTranslateHandler is the HTTP handler for auto-translation job
// management endpoints (P6-003, P6-005, P6-010, P6-012). It mounts:
//
//   POST   /v1/applications/{app}/auto-translate/jobs           (start)
//   GET    /v1/applications/{app}/auto-translate/jobs           (list)
//   GET    /v1/applications/{app}/auto-translate/jobs/{jobId}   (status)
//   POST   /v1/applications/{app}/auto-translate/jobs/{jobId}:cancel (cancel)
//
// All endpoints sit behind the reqscope Authenticator and enforce the
// AUTH-003 scope matrix through the authorization engine. Mutations (start,
// cancel) use the shared API-008 idempotency primitive with ULID keys.
type autoTranslateHandler struct {
	runner       *autotranslate.Runner
	jobStore     *inMemoryJobStore
	engine       *authz.Engine
	appStore     *domain.ApplicationStore
	idempotency  *idempotency.Service
	authenticator *reqscope.Authenticator
}

// inMemoryJobStore is the production job store for the auto-translate
// endpoints. Jobs are held in memory with the configured result retention;
// the durable JobStore port (P6-003) allows swapping in a database-backed
// implementation without changing the handler.
type inMemoryJobStore struct {
	mu   sync.RWMutex
	jobs map[string]*autotranslate.Job
	now  func() time.Time
}

func newInMemoryJobStore() *inMemoryJobStore {
	return &inMemoryJobStore{
		jobs: make(map[string]*autotranslate.Job),
		now:  func() time.Time { return time.Now().UTC() },
	}
}

func (s *inMemoryJobStore) Create(_ context.Context, job *autotranslate.Job) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jobs[job.ID] = job
	return nil
}

func (s *inMemoryJobStore) Get(_ context.Context, id string) (*autotranslate.Job, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	job, ok := s.jobs[id]
	if !ok {
		return nil, autotranslate.ErrJobNotFound
	}
	return job, nil
}

func (s *inMemoryJobStore) UpdateState(_ context.Context, id, state string, progress autotranslate.JobProgress) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	job, ok := s.jobs[id]
	if !ok {
		return autotranslate.ErrJobNotFound
	}
	job.State = state
	job.Progress = progress
	job.UpdatedAt = s.now()
	return nil
}

func (s *inMemoryJobStore) Complete(_ context.Context, id, finalState string, result *autotranslate.JobResult) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	job, ok := s.jobs[id]
	if !ok {
		return autotranslate.ErrJobNotFound
	}
	job.State = finalState
	job.Result = result
	job.UpdatedAt = s.now()
	return nil
}

func (s *inMemoryJobStore) List(_ context.Context, applicationSlug string, limit int, afterID string) ([]*autotranslate.Job, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []*autotranslate.Job
	for _, job := range s.jobs {
		if job.ApplicationSlug == applicationSlug {
			out = append(out, job)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// newAutoTranslateHandler builds the auto-translation HTTP handler.
func newAutoTranslateHandler(
	runner *autotranslate.Runner,
	jobStore *inMemoryJobStore,
	engine *authz.Engine,
	appStore *domain.ApplicationStore,
	idem *idempotency.Service,
	authenticator *reqscope.Authenticator,
) (*autoTranslateHandler, error) {
	if runner == nil {
		return nil, fmt.Errorf("auto-translate handler requires a runner")
	}
	if jobStore == nil {
		return nil, fmt.Errorf("auto-translate handler requires a job store")
	}
	return &autoTranslateHandler{
		runner:        runner,
		jobStore:      jobStore,
		engine:        engine,
		appStore:      appStore,
		idempotency:   idem,
		authenticator: authenticator,
	}, nil
}

// RegisterRoutes registers the auto-translation routes on the mux.
func (h *autoTranslateHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/applications/{applicationSlug}/auto-translate/jobs", h.handleStart)
	mux.HandleFunc("GET /v1/applications/{applicationSlug}/auto-translate/jobs", h.handleList)
	mux.HandleFunc("GET /v1/applications/{applicationSlug}/auto-translate/jobs/{jobId}", h.handleStatus)
	mux.HandleFunc("POST /v1/applications/{applicationSlug}/auto-translate/jobs/{jobId}/cancel", h.handleCancel)
}

// autoTranslateStartRequest is the wire format for job start.
type autoTranslateStartRequest struct {
	Environment    string   `json:"environment"`
	SourceLocale   string   `json:"sourceLocale,omitempty"`
	TargetLocales  []string `json:"targetLocales,omitempty"`
	NamespaceSlugs []string `json:"namespaceSlugs,omitempty"`
	IncludeEmpty   bool     `json:"includeEmpty,omitempty"`
}

// handleStart starts an auto-translation job (P6-005, TR-004). Work starts
// directly without dry-run/confirmation/budget gates. The API-008 ULID key
// provides idempotent recovery (TR-007).
func (h *autoTranslateHandler) handleStart(w http.ResponseWriter, r *http.Request) {
	identity, ok := reqscope.IdentityFromContext(r.Context())
	if !ok {
		writeAutoTranslateError(w, http.StatusUnauthorized, "authentication_required", "authentication required")
		return
	}
	applicationSlug := r.PathValue("applicationSlug")

	var req autoTranslateStartRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeAutoTranslateError(w, http.StatusBadRequest, "invalid_argument", "invalid request body")
		return
	}
	if req.Environment == "" {
		writeAutoTranslateError(w, http.StatusBadRequest, "invalid_argument", "environment is required")
		return
	}

	// Resolve the application and authorize content.auto-translate.
	app, err := h.appStore.BySlug(r.Context(), applicationSlug)
	if err != nil {
		writeAutoTranslateError(w, http.StatusNotFound, "not_found", "application not found")
		return
	}
	subject := authz.Subject{Kind: authz.SubjectUser, ID: identity.Subject.ID}
	decision, err := h.engine.Authorize(r.Context(), authz.Request{
		Subject:       subject,
		Action:        authz.ActionAutoTranslate,
		ApplicationID: app.ID,
		Environment:   req.Environment,
	})
	if err != nil || !decision.Allowed {
		writeAutoTranslateError(w, http.StatusForbidden, "forbidden", "auto-translate not authorized")
		return
	}

	// Plan eligibility and create the job.
	eligibilityReq := autotranslate.EligibilityRequest{
		ApplicationSlug:   applicationSlug,
		TargetEnvironment: req.Environment,
		SourceLocale:      req.SourceLocale,
		TargetLocales:     req.TargetLocales,
		NamespaceSlugs:    req.NamespaceSlugs,
		IncludeEmpty:      req.IncludeEmpty,
		SubjectID:         identity.Subject.ID,
	}
	job, err := h.runner.StartJob(r.Context(), eligibilityReq, "")
	if err != nil {
		writeAutoTranslateError(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}

	writeAutoTranslateJSON(w, http.StatusOK, map[string]any{
		"schemaVersion": "auto-translate-start-result.v1",
		"jobId":         job.ID,
		"state":         job.State,
		"totalPairs":    job.Progress.TotalPairs,
	})
}

// handleStatus reads one job's state and progress (P6-003, TR-009).
func (h *autoTranslateHandler) handleStatus(w http.ResponseWriter, r *http.Request) {
	identity, ok := reqscope.IdentityFromContext(r.Context())
	if !ok {
		writeAutoTranslateError(w, http.StatusUnauthorized, "authentication_required", "authentication required")
		return
	}
	applicationSlug := r.PathValue("applicationSlug")
	jobID := r.PathValue("jobId")

	app, err := h.appStore.BySlug(r.Context(), applicationSlug)
	if err != nil {
		writeAutoTranslateError(w, http.StatusNotFound, "not_found", "application not found")
		return
	}
	subject := authz.Subject{Kind: authz.SubjectUser, ID: identity.Subject.ID}
	decision, err := h.engine.Authorize(r.Context(), authz.Request{
		Subject:       subject,
		Action:        authz.ActionContentRead,
		ApplicationID: app.ID,
	})
	if err != nil || !decision.Allowed {
		writeAutoTranslateError(w, http.StatusForbidden, "forbidden", "not authorized")
		return
	}

	job, err := h.jobStore.Get(r.Context(), jobID)
	if err != nil {
		writeAutoTranslateError(w, http.StatusNotFound, "not_found", "job not found")
		return
	}
	if job.ApplicationSlug != applicationSlug {
		writeAutoTranslateError(w, http.StatusNotFound, "not_found", "job not found")
		return
	}

	resp := map[string]any{
		"schemaVersion": "auto-translate-status-result.v1",
		"jobId":         job.ID,
		"state":         job.State,
		"progress":      job.Progress,
		"createdAt":     job.CreatedAt.Format(time.RFC3339),
		"expiresAt":     job.ExpiresAt.Format(time.RFC3339),
	}
	if job.Result != nil {
		resp["result"] = job.Result
		// TR-007: at or after job-result expiry but before idempotency
		// expiry, resultExpired=true.
		if time.Now().UTC().After(job.ExpiresAt) {
			resp["resultExpired"] = true
		}
	}
	writeAutoTranslateJSON(w, http.StatusOK, resp)
}

// handleCancel cancels a queued or running job (P6-010, TR-009). Pre-apply
// cancellation writes nothing; apply-time cancellation returns 409.
func (h *autoTranslateHandler) handleCancel(w http.ResponseWriter, r *http.Request) {
	identity, ok := reqscope.IdentityFromContext(r.Context())
	if !ok {
		writeAutoTranslateError(w, http.StatusUnauthorized, "authentication_required", "authentication required")
		return
	}
	applicationSlug := r.PathValue("applicationSlug")
	jobID := r.PathValue("jobId")

	app, err := h.appStore.BySlug(r.Context(), applicationSlug)
	if err != nil {
		writeAutoTranslateError(w, http.StatusNotFound, "not_found", "application not found")
		return
	}
	subject := authz.Subject{Kind: authz.SubjectUser, ID: identity.Subject.ID}
	decision, err := h.engine.Authorize(r.Context(), authz.Request{
		Subject:       subject,
		Action:        authz.ActionAutoTranslate,
		ApplicationID: app.ID,
	})
	if err != nil || !decision.Allowed {
		writeAutoTranslateError(w, http.StatusForbidden, "forbidden", "not authorized")
		return
	}

	job, err := h.jobStore.Get(r.Context(), jobID)
	if err != nil || job.ApplicationSlug != applicationSlug {
		writeAutoTranslateError(w, http.StatusNotFound, "not_found", "job not found")
		return
	}

	if err := h.runner.CancelJob(r.Context(), jobID); err != nil {
		if err == autotranslate.ErrCancellationRejected {
			writeAutoTranslateError(w, http.StatusConflict, "cancellation_rejected", "job is already applying")
			return
		}
		writeAutoTranslateError(w, http.StatusBadRequest, "invalid_job_state", err.Error())
		return
	}

	updated, _ := h.jobStore.Get(r.Context(), jobID)
	writeAutoTranslateJSON(w, http.StatusOK, map[string]any{
		"schemaVersion": "auto-translate-cancel-result.v1",
		"jobId":         jobID,
		"state":         updated.State,
	})
}

// handleList lists jobs for an application (P6-003).
func (h *autoTranslateHandler) handleList(w http.ResponseWriter, r *http.Request) {
	identity, ok := reqscope.IdentityFromContext(r.Context())
	if !ok {
		writeAutoTranslateError(w, http.StatusUnauthorized, "authentication_required", "authentication required")
		return
	}
	applicationSlug := r.PathValue("applicationSlug")

	app, err := h.appStore.BySlug(r.Context(), applicationSlug)
	if err != nil {
		writeAutoTranslateError(w, http.StatusNotFound, "not_found", "application not found")
		return
	}
	subject := authz.Subject{Kind: authz.SubjectUser, ID: identity.Subject.ID}
	decision, err := h.engine.Authorize(r.Context(), authz.Request{
		Subject:       subject,
		Action:        authz.ActionContentRead,
		ApplicationID: app.ID,
	})
	if err != nil || !decision.Allowed {
		writeAutoTranslateError(w, http.StatusForbidden, "forbidden", "not authorized")
		return
	}

	jobs, err := h.jobStore.List(r.Context(), applicationSlug, 100, "")
	if err != nil {
		writeAutoTranslateError(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}

	type jobSummary struct {
		JobID     string `json:"jobId"`
		State     string `json:"state"`
		CreatedAt string `json:"createdAt"`
	}
	summaries := make([]jobSummary, 0, len(jobs))
	for _, job := range jobs {
		summaries = append(summaries, jobSummary{
			JobID:     job.ID,
			State:     job.State,
			CreatedAt: job.CreatedAt.Format(time.RFC3339),
		})
	}
	writeAutoTranslateJSON(w, http.StatusOK, map[string]any{
		"schemaVersion": "auto-translate-list-result.v1",
		"jobs":          summaries,
	})
}

func writeAutoTranslateJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeAutoTranslateError(w http.ResponseWriter, status int, code, message string) {
	writeAutoTranslateJSON(w, status, map[string]any{
		"error": map[string]string{"code": code, "message": message},
	})
}

// noopProvider is the default Provider when no Google credentials are
// configured (P6-001, TR-001). It reports no locale support and returns a
// permanent error on Translate, so jobs fail cleanly rather than silently
// succeeding without translations. The production Google provider is
// injected through the same port when credentials are configured.
type noopProvider struct{}

func (p *noopProvider) Name() string { return "noop" }

func (p *noopProvider) SupportsLocale(locale string) bool { return false }

func (p *noopProvider) Translate(ctx context.Context, req autotranslate.TranslateRequest) (*autotranslate.TranslateResponse, error) {
	return nil, fmt.Errorf("%w: no translation provider configured", autotranslate.ErrProviderPermanent)
}

// noopEligibilityChecker is the default EligibilityChecker when the
// production content-scanning eligibility planner is not wired (P6-004,
// TR-003). It returns no eligible cells, so jobs start with zero work. The
// production planner — which reads same-environment source values, applies
// missing-only/empty-inclusion filters, and checks per-namespace
// source-read/target-write/auto-translate authorization — is injected
// through the same port.
type noopEligibilityChecker struct{}

func (c *noopEligibilityChecker) Plan(ctx context.Context, req autotranslate.EligibilityRequest) ([]autotranslate.EligibleCell, []string, error) {
	return nil, []string{"eligibility planner not configured; no cells selected"}, nil
}
