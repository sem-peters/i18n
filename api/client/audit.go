package client

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
)

// Audit client methods (P7-004, requirements AUTH-003, OPS-004, CLT-003).
// These map onto the scoped audit reading endpoints mounted by
// cmd/server/audit.go:
//
//   GET /v1/applications/{app}/audit/events
//   GET /v1/audit/events (instance administrators only)

// AuditListOptions specifies the filter and pagination for an audit list.
type AuditListOptions struct {
	After        int64
	Limit        int
	ActionPrefix string
}

// AuditEventRecord is one audit event in a list response.
type AuditEventRecord struct {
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

// AuditListResult is the audit list response envelope.
type AuditListResult struct {
	Events     []AuditEventRecord `json:"events"`
	NextCursor string             `json:"nextCursor"`
}

// auditListQuery builds the query string from the options.
func auditListQuery(opts AuditListOptions) url.Values {
	q := url.Values{}
	if opts.After > 0 {
		q.Set("after", strconv.FormatInt(opts.After, 10))
	}
	if opts.Limit > 0 {
		q.Set("limit", strconv.Itoa(opts.Limit))
	}
	if opts.ActionPrefix != "" {
		q.Set("action", opts.ActionPrefix)
	}
	return q
}

// AuditListApplication lists audit events for one application (P7-004).
// Requires ActionAuditRead at the application scope.
func (c *Client) AuditListApplication(ctx context.Context, application string, opts AuditListOptions) (*AuditListResult, error) {
	path := fmt.Sprintf("/v1/applications/%s/audit/events", url.PathEscape(application))
	resp, respBody, err := c.execute(ctx, requestSpec{
		method:        http.MethodGet,
		path:          path,
		query:         auditListQuery(opts),
		responseBound: maxExportResponseBytes,
	})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, decodeErrorEnvelope(resp.StatusCode, respBody)
	}
	var result AuditListResult
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, NewLocalError(CodeLocalInvalidResponse, "could not decode the response", err)
	}
	return &result, nil
}

// AuditListInstance lists instance-scope audit events (P7-004). Requires
// instance-administrator authorization.
func (c *Client) AuditListInstance(ctx context.Context, opts AuditListOptions) (*AuditListResult, error) {
	resp, respBody, err := c.execute(ctx, requestSpec{
		method:        http.MethodGet,
		path:          "/v1/audit/events",
		query:         auditListQuery(opts),
		responseBound: maxExportResponseBytes,
	})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, decodeErrorEnvelope(resp.StatusCode, respBody)
	}
	var result AuditListResult
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, NewLocalError(CodeLocalInvalidResponse, "could not decode the response", err)
	}
	return &result, nil
}
