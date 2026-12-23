package migrations_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/storage/contract"
)

// TestRoleAssignmentIndex_EXPLAIN verifies the migration 0013 index
// (P2-002 review round 1, perf M1) is actually used by the role-scoped
// access paths on both backends: after seeding a realistic number of
// assignment rows, the backend-native EXPLAIN of the ListAssignmentsForRole
// lookup shape (application_id + role_slug) must reference
// application_role_assignments_app_role instead of seq-scanning.
func TestRoleAssignmentIndex_EXPLAIN(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		if err := migrations.Migrate(ctx, handle.DB, handle.Backend); err != nil {
			t.Fatalf("Migrate: %v", err)
		}
		const indexName = "application_role_assignments_app_role"

		// Seed one application, 100 users, 50 roles, and 5,000 assignments so
		// the role-scoped lookup is selective enough to prefer the index.
		seedRoleAssignments(t, ctx, handle, "app-explain", 100, 50)

		// The index must exist in the backend catalog.
		if !indexExists(t, ctx, handle, indexName) {
			t.Fatalf("index %q does not exist after migration 0013", indexName)
		}

		// EXPLAIN the ListAssignmentsForRole lookup shape.
		query := handle.Backend.Rebind(
			"SELECT application_id, user_id, role_slug, created_at FROM application_role_assignments WHERE application_id = ? AND role_slug = ? ORDER BY user_id ASC")
		plan := explainPlan(t, ctx, handle, query, "app-explain", "role-0")
		if !strings.Contains(plan, indexName) {
			t.Errorf("EXPLAIN plan does not use index %q:\n%s", indexName, plan)
		}
		t.Logf("backend=%s plan uses %s", handle.Backend, indexName)
	})
}

// seedRoleAssignments inserts one application, userCount users, roleCount
// roles, and userCount*roleCount assignment rows directly via SQL inside one
// transaction (bulk fixture seeding, not store behavior under test).
func seedRoleAssignments(t *testing.T, ctx context.Context, handle *contract.Handle, appID string, userCount, roleCount int) {
	t.Helper()
	tx, err := handle.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin seed: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	rebind := handle.Backend.Rebind
	if _, err := tx.ExecContext(ctx, rebind(
		"INSERT INTO applications (id, slug, display_name, created_at, updated_at) VALUES (?, ?, ?, ?, ?)"),
		appID, appID, "Explain App", "2026-01-02T03:04:05Z", "2026-01-02T03:04:05Z"); err != nil {
		t.Fatalf("seed application: %v", err)
	}
	for u := 0; u < userCount; u++ {
		id := fmt.Sprintf("user-%04d", u)
		if _, err := tx.ExecContext(ctx, rebind(
			"INSERT INTO users (id, email, display_name, created_at, updated_at) VALUES (?, ?, ?, ?, ?)"),
			id, id+"@example.test", "User", "2026-01-02T03:04:05Z", "2026-01-02T03:04:05Z"); err != nil {
			t.Fatalf("seed user %d: %v", u, err)
		}
	}
	for r := 0; r < roleCount; r++ {
		slug := fmt.Sprintf("role-%d", r)
		if _, err := tx.ExecContext(ctx, rebind(
			"INSERT INTO application_roles (application_id, slug, display_name, created_at) VALUES (?, ?, ?, ?)"),
			appID, slug, "Role", "2026-01-02T03:04:05Z"); err != nil {
			t.Fatalf("seed role %d: %v", r, err)
		}
	}
	for r := 0; r < roleCount; r++ {
		for u := 0; u < userCount; u++ {
			if _, err := tx.ExecContext(ctx, rebind(
				"INSERT INTO application_role_assignments (application_id, user_id, role_slug, created_at) VALUES (?, ?, ?, ?)"),
				appID, fmt.Sprintf("user-%04d", u), fmt.Sprintf("role-%d", r), "2026-01-02T03:04:05Z"); err != nil {
				t.Fatalf("seed assignment r%d u%d: %v", r, u, err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit seed: %v", err)
	}
	// Refresh planner statistics so PostgreSQL costing sees the real row
	// count (SQLite ignores this statement's absence; ANALYZE is valid there
	// too but unnecessary for equality lookups).
	if handle.Backend == contract.BackendPostgreSQL {
		if _, err := handle.DB.ExecContext(ctx, "ANALYZE application_role_assignments"); err != nil {
			t.Fatalf("analyze: %v", err)
		}
	}
}

// indexExists reports whether the named index is present in the backend
// catalog.
func indexExists(t *testing.T, ctx context.Context, handle *contract.Handle, name string) bool {
	t.Helper()
	var query string
	switch handle.Backend {
	case contract.BackendSQLite:
		query = "SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = " + quoteString(name)
	case contract.BackendPostgreSQL:
		query = "SELECT COUNT(*) FROM pg_indexes WHERE indexname = " + quoteString(name)
	default:
		t.Fatalf("unsupported backend %q", handle.Backend)
	}
	var count int
	if err := handle.DB.QueryRowContext(ctx, query).Scan(&count); err != nil {
		t.Fatalf("check index existence: %v", err)
	}
	return count > 0
}

// explainPlan runs the backend-native EXPLAIN for one query and returns the
// full plan text.
func explainPlan(t *testing.T, ctx context.Context, handle *contract.Handle, query string, args ...any) string {
	t.Helper()
	var explain string
	switch handle.Backend {
	case contract.BackendSQLite:
		explain = "EXPLAIN QUERY PLAN " + query
	case contract.BackendPostgreSQL:
		explain = "EXPLAIN " + query
	default:
		t.Fatalf("unsupported backend %q", handle.Backend)
	}
	rows, err := handle.DB.QueryContext(ctx, explain, args...)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatalf("explain columns: %v", err)
	}
	var plan strings.Builder
	for rows.Next() {
		values := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for index := range values {
			pointers[index] = &values[index]
		}
		if err := rows.Scan(pointers...); err != nil {
			t.Fatalf("explain scan: %v", err)
		}
		for _, value := range values {
			if text, ok := value.(string); ok {
				plan.WriteString(text)
				plan.WriteString("\n")
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("explain rows: %v", err)
	}
	return plan.String()
}

// quoteString quotes a string literal for backend-native catalog queries.
func quoteString(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}
