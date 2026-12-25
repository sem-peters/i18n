package client

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
)

// Auto-translation client methods (P6-012, requirements CLT-003, CLT-004,
// TR-009, API-008). These map onto the auto-translation job management
// endpoints mounted by cmd/server/autotranslate.go:
//
//   POST   /v1/applications/{app}/auto-translate/jobs
//   GET    /v1/applications/{app}/auto-translate/jobs
//   GET    /v1/applications/{app}/auto-translate/jobs/{jobId}
//   POST   /v1/applications/{app}/auto-translate/jobs/{jobId}/cancel

// AutoTranslateStartRequest is the wire request for starting a job.
type AutoTranslateStartRequest struct {
	Application     string
	Environment     string
	SourceLocale    string
	TargetLocales   []string
	NamespaceSlugs  []string
	IncludeEmpty    bool
	IdempotencyKey  string
}

// AutoTranslateJobResult is one job's status/result response.
type AutoTranslateJobResult struct {
	JobID         string          `json:"jobId"`
	State         string          `json:"state"`
	Progress      json.RawMessage `json:"progress,omitempty"`
	Result        json.RawMessage `json:"result,omitempty"`
	ResultExpired bool            `json:"resultExpired,omitempty"`
	CreatedAt     string          `json:"createdAt,omitempty"`
	ExpiresAt     string          `json:"expiresAt,omitempty"`
	TotalPairs    int             `json:"totalPairs,omitempty"`
	Replay        bool            `json:"replay,omitempty"`
	Warnings      []string        `json:"warnings,omitempty"`
}

// AutoTranslateStart starts an auto-translation job (P6-005, TR-004).
func (c *Client) AutoTranslateStart(ctx context.Context, req AutoTranslateStartRequest) (*AutoTranslateJobResult, error) {
	key, err := c.nextIdempotencyKey(req.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	body := map[string]any{
		"environment": req.Environment,
	}
	if req.SourceLocale != "" {
		body["sourceLocale"] = req.SourceLocale
	}
	if len(req.TargetLocales) > 0 {
		body["targetLocales"] = req.TargetLocales
	}
	if len(req.NamespaceSlugs) > 0 {
		body["namespaceSlugs"] = req.NamespaceSlugs
	}
	if req.IncludeEmpty {
		body["includeEmpty"] = true
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, NewLocalError(CodeLocalInvalidArgument, "could not encode the request", err)
	}
	path := fmt.Sprintf("/v1/applications/%s/auto-translate/jobs", url.PathEscape(req.Application))
	resp, respBody, err := c.execute(ctx, requestSpec{
		method:         http.MethodPost,
		path:           path,
		body:           raw,
		contentType:    "application/json",
		idempotencyKey: key,
		responseBound:  maxExportResponseBytes,
	})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, decodeErrorEnvelope(resp.StatusCode, respBody)
	}
	var result AutoTranslateJobResult
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, NewLocalError(CodeLocalInvalidResponse, "could not decode the response", err)
	}
	return &result, nil
}

// AutoTranslateStatus reads one job's state and progress (P6-003, TR-009).
func (c *Client) AutoTranslateStatus(ctx context.Context, application, jobID string) (*AutoTranslateJobResult, error) {
	path := fmt.Sprintf("/v1/applications/%s/auto-translate/jobs/%s", url.PathEscape(application), url.PathEscape(jobID))
	resp, respBody, err := c.execute(ctx, requestSpec{
		method:        http.MethodGet,
		path:          path,
		responseBound: maxExportResponseBytes,
	})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, decodeErrorEnvelope(resp.StatusCode, respBody)
	}
	var result AutoTranslateJobResult
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, NewLocalError(CodeLocalInvalidResponse, "could not decode the response", err)
	}
	return &result, nil
}

// AutoTranslateCancel cancels a queued or running job (P6-010, TR-009).
func (c *Client) AutoTranslateCancel(ctx context.Context, application, jobID, idempotencyKey string) (*AutoTranslateJobResult, error) {
	key, err := c.nextIdempotencyKey(idempotencyKey)
	if err != nil {
		return nil, err
	}
	path := fmt.Sprintf("/v1/applications/%s/auto-translate/jobs/%s/cancel", url.PathEscape(application), url.PathEscape(jobID))
	resp, respBody, err := c.execute(ctx, requestSpec{
		method:         http.MethodPost,
		path:           path,
		idempotencyKey: key,
		responseBound:  maxExportResponseBytes,
	})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, decodeErrorEnvelope(resp.StatusCode, respBody)
	}
	var result AutoTranslateJobResult
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, NewLocalError(CodeLocalInvalidResponse, "could not decode the response", err)
	}
	return &result, nil
}

// AutoTranslateJobSummary is one job in a list response.
type AutoTranslateJobSummary struct {
	JobID     string `json:"jobId"`
	State     string `json:"state"`
	CreatedAt string `json:"createdAt"`
}

// AutoTranslateList lists jobs for an application (P6-003).
func (c *Client) AutoTranslateList(ctx context.Context, application string, all bool) ([]AutoTranslateJobSummary, error) {
	path := fmt.Sprintf("/v1/applications/%s/auto-translate/jobs", url.PathEscape(application))
	resp, respBody, err := c.execute(ctx, requestSpec{
		method:        http.MethodGet,
		path:          path,
		responseBound: maxExportResponseBytes,
	})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, decodeErrorEnvelope(resp.StatusCode, respBody)
	}
	var envelope struct {
		Jobs []AutoTranslateJobSummary `json:"jobs"`
	}
	if err := json.Unmarshal(respBody, &envelope); err != nil {
		return nil, NewLocalError(CodeLocalInvalidResponse, "could not decode the response", err)
	}
	return envelope.Jobs, nil
}
