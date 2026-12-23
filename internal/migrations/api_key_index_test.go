package migrations_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/storage/contract"
)

// TestAPIKeyFKIndexes_EXPLAIN verifies the migration 0015 indexes (P2-004
// review round 1, perf M2) are actually used by the api_key_id-scoped access
// path on both backends: after seeding a realistic number of child rows, the
// backend-native EXPLAIN of the key-delete cascade lookup shape
// (WHERE api_key_id = ?) must reference the new leading-api_key_id index
// instead of seq-scanning every child row of the application.
func TestAPIKeyFKIndexes_EXPLAIN(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		if err := migrations.Migrate(ctx, handle.DB, handle.Backend); err != nil {
			t.Fatalf("Migrate: %v", err)
		}
		const (
			grantsIndex    = "application_api_key_grants_key"
			assignmentsIdx = "application_api_key_role_assignments_key"
		)

		// Seed one application, 30 API keys, 30 roles, and 30 children per key
		// so the api_key_id lookup is selective enough to prefer the index.
		seedAPIKeyChildren(t, ctx, handle, "app-apikey-explain", 30, 30)

		// Both indexes must exist in the backend catalog.
		for _, name := range []string{grantsIndex, assignmentsIdx} {
			if !indexExists(t, ctx, handle, name) {
				t.Fatalf("index %q does not exist after migration 0015", name)
			}
		}

		// EXPLAIN the key-delete cascade lookup shape for each child table.
		grantsQuery := handle.Backend.Rebind(
			"SELECT application_id, api_key_id, scope FROM application_api_key_grants WHERE api_key_id = ?")
		if plan := explainPlan(t, ctx, handle, grantsQuery, "key-0005"); !strings.Contains(plan, grantsIndex) {
			t.Errorf("grants cascade EXPLAIN plan does not use index %q:\n%s", grantsIndex, plan)
		} else {
			t.Logf("backend=%s grants plan uses %s", handle.Backend, grantsIndex)
		}

		assignmentsQuery := handle.Backend.Rebind(
			"SELECT application_id, api_key_id, role_slug FROM application_api_key_role_assignments WHERE api_key_id = ?")
		if plan := explainPlan(t, ctx, handle, assignmentsQuery, "key-0005"); !strings.Contains(plan, assignmentsIdx) {
			t.Errorf("role-assignments cascade EXPLAIN plan does not use index %q:\n%s", assignmentsIdx, plan)
		} else {
			t.Logf("backend=%s role-assignments plan uses %s", handle.Backend, assignmentsIdx)
		}
	})
}

// seedAPIKeyChildren inserts one application, keyCount API keys, keyCount
// roles, and childPerKey grant rows and role-assignment rows per key directly
// via SQL inside one transaction (bulk fixture seeding, not store behavior
// under test).
func seedAPIKeyChildren(t *testing.T, ctx context.Context, handle *contract.Handle, appID string, keyCount, childPerKey int) {
	t.Helper()
	tx, err := handle.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin seed: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	rebind := handle.Backend.Rebind
	const ts = "2026-01-02T03:04:05Z"
	if _, err := tx.ExecContext(ctx, rebind(
		"INSERT INTO applications (id, slug, display_name, created_at, updated_at) VALUES (?, ?, ?, ?, ?)"),
		appID, appID, "API Key Explain App", ts, ts); err != nil {
		t.Fatalf("seed application: %v", err)
	}
	for k := 0; k < keyCount; k++ {
		keyID := fmt.Sprintf("key-%04d", k)
		if _, err := tx.ExecContext(ctx, rebind(
			"INSERT INTO application_api_keys (id, application_id, name, key_prefix, key_hash, state, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)"),
			keyID, appID, "Key", "prefix-"+keyID, "hash-"+keyID, "active", ts); err != nil {
			t.Fatalf("seed api key %d: %v", k, err)
		}
	}
	for r := 0; r < keyCount; r++ {
		slug := fmt.Sprintf("role-%d", r)
		if _, err := tx.ExecContext(ctx, rebind(
			"INSERT INTO application_roles (application_id, slug, display_name, created_at) VALUES (?, ?, ?, ?)"),
			appID, slug, "Role", ts); err != nil {
			t.Fatalf("seed role %d: %v", r, err)
		}
	}
	for k := 0; k < keyCount; k++ {
		keyID := fmt.Sprintf("key-%04d", k)
		for c := 0; c < childPerKey; c++ {
			if _, err := tx.ExecContext(ctx, rebind(
				"INSERT INTO application_api_key_grants (application_id, api_key_id, scope, created_at) VALUES (?, ?, ?, ?)"),
				appID, keyID, fmt.Sprintf("scope-%d", c), ts); err != nil {
				t.Fatalf("seed grant k%d c%d: %v", k, c, err)
			}
			if _, err := tx.ExecContext(ctx, rebind(
				"INSERT INTO application_api_key_role_assignments (application_id, api_key_id, role_slug, created_at) VALUES (?, ?, ?, ?)"),
				appID, keyID, fmt.Sprintf("role-%d", c), ts); err != nil {
				t.Fatalf("seed assignment k%d c%d: %v", k, c, err)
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
		for _, table := range []string{"application_api_key_grants", "application_api_key_role_assignments"} {
			if _, err := handle.DB.ExecContext(ctx, "ANALYZE "+table); err != nil {
				t.Fatalf("analyze %s: %v", table, err)
			}
		}
	}
}
