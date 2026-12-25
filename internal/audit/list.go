package audit

import (
	"context"
	"fmt"
	"strings"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// ListFilter specifies the scope and pagination for an audit list query
// (P7-004, AUTH-003, OPS-004). The caller MUST have already authorized the
// scope through the authorization engine; this filter only narrows the SQL
// query and never widens access.
type ListFilter struct {
	// ScopeType narrows to instance or application scope. Empty means both.
	ScopeType string
	// ScopeID narrows to one application slug (application scope only).
	ScopeID string
	// Action narrows to one action name prefix (e.g. "translation.").
	ActionPrefix string
	// AfterSequence paginates: only events with sequence > AfterSequence.
	AfterSequence int64
	// Limit bounds the page size (1..MaxListPageSize).
	Limit int
}

// MaxListPageSize bounds one audit list page.
const MaxListPageSize = 500

// ListEvents returns up to filter.Limit audit events matching the filter,
// ordered by ascending sequence (P7-004, OPS-004). Scope filtering is
// enforced in SQL — the query never returns events outside the requested
// scope, so a scoped caller cannot read another application's audit records
// (AUTH-003: "Only records within the granted scope are returned").
func ListEvents(ctx context.Context, db contract.DBTX, backend contract.Backend, filter ListFilter) ([]StoredEvent, error) {
	if filter.Limit < 1 || filter.Limit > MaxListPageSize {
		return nil, fmt.Errorf("audit: limit %d outside [1, %d]", filter.Limit, MaxListPageSize)
	}
	if filter.AfterSequence < 0 {
		return nil, fmt.Errorf("audit: negative afterSequence %d", filter.AfterSequence)
	}

	var conditions []string
	var args []any

	// Build the WHERE clause with "?" placeholders; the complete query is
	// rebound once at the end (Backend.Rebind assigns $1, $2, ... in order
	// for PostgreSQL and leaves "?" unchanged for SQLite).
	conditions = append(conditions, "sequence > ?")
	args = append(args, filter.AfterSequence)

	if filter.ScopeType != "" {
		conditions = append(conditions, "scope_type = ?")
		args = append(args, filter.ScopeType)
	}
	if filter.ScopeID != "" {
		conditions = append(conditions, "scope_id = ?")
		args = append(args, filter.ScopeID)
	}
	if filter.ActionPrefix != "" {
		conditions = append(conditions, "action LIKE ?")
		args = append(args, filter.ActionPrefix+"%")
	}

	where := "WHERE " + strings.Join(conditions, " AND ")
	query := backend.Rebind("SELECT " + auditEventColumns + " FROM audit_events " + where +
		" ORDER BY sequence ASC LIMIT ?")
	args = append(args, filter.Limit)

	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("audit: list events: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var events []StoredEvent
	for rows.Next() {
		event, err := scanStoredEvent(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("audit: scan list event: %w", err)
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("audit: list events: %w", err)
	}
	return events, nil
}
