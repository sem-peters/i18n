package domain

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/testutil"
)

// This file holds the P2-002 role-assignment benchmark (R2, perf minor 2: the
// roles surface previously had no standing benchmark). It measures the
// role-scoped assignment read that migration 0013's index
// (application_role_assignments_app_role) exists to serve, so the index's
// benefit is durable, reproducible evidence rather than a one-off
// environment measurement quoted in the migration header. Following the
// package-level benchmark convention (namespaces_benchmark_test.go), the
// benchmark runs the SQLite leg over an isolated database with the production
// migrations applied; dual-backend correctness evidence lives in the
// conformance suite.
//
// Run:
//
//	go test ./internal/domain/ -run XXX -bench ListAssignmentsForRole -benchtime 100x

// benchmarkAssignmentsPerRole is the number of users seeded into EACH of the
// two benchmark roles. The role-scoped read therefore filters half of the
// application's assignment rows through the index, which is the access path
// migration 0013 added.
const benchmarkAssignmentsPerRole = 2000

// newRoleBenchmarkFixture builds the role store over the benchmark handle and
// seeds one application holding two roles ("target" and "other"), each
// assigned to benchmarkAssignmentsPerRole distinct users. Users and
// assignments are bulk-inserted directly inside one transaction: setup is not
// measured, and per-row store calls (each of which validates role and user
// existence) would dominate fixture construction. The measured loop below
// exercises only the read path.
func newRoleBenchmarkFixture(b *testing.B, handle *contract.Handle) (*RoleStore, string, string) {
	b.Helper()
	ctx := context.Background()
	clock := newManualClock()
	ulids := testutil.NewDeterministicULIDGenerator(clock, 1)
	newID := func() (string, error) { return ulids.NewULIDString() }
	options := []StoreOption{WithClock(clock.Now), WithIDGenerator(newID)}
	users := identity.NewUserStore(handle.DB, handle.Backend,
		identity.WithUserClock(clock.Now), identity.WithUserIDGenerator(newID))
	lookup := identityUserDirectory{store: users}
	applications := NewApplicationStore(handle.DB, handle.Backend, options...)
	roles := NewRoleStore(handle.DB, handle.Backend, lookup, options...)

	application, err := applications.Create(ctx, "bench-roles-app", "Benchmark Roles Application")
	if err != nil {
		b.Fatalf("create application: %v", err)
	}
	roleSlugs := []string{"target", "other"}
	for _, slug := range roleSlugs {
		if _, err := roles.Create(ctx, application.ID, slug, "Role "+slug); err != nil {
			b.Fatalf("create role %q: %v", slug, err)
		}
	}

	now := clock.Now().UTC().Format(time.RFC3339Nano)
	tx, err := handle.DB.BeginTx(ctx, nil)
	if err != nil {
		b.Fatalf("begin seed tx: %v", err)
	}
	insertUser := handle.Backend.Rebind(
		"INSERT INTO users (id, email, display_name, is_instance_administrator, disabled, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)")
	insertAssignment := handle.Backend.Rebind(
		"INSERT INTO application_role_assignments (application_id, user_id, role_slug, created_at) VALUES (?, ?, ?, ?)")
	for _, roleSlug := range roleSlugs {
		for i := 0; i < benchmarkAssignmentsPerRole; i++ {
			userID, err := newID()
			if err != nil {
				_ = tx.Rollback()
				b.Fatalf("new user id: %v", err)
			}
			email := fmt.Sprintf("bench-%s-%06d@example.test", roleSlug, i)
			if _, err := tx.ExecContext(ctx, insertUser, userID, email, "Bench User", false, false, now, now); err != nil {
				_ = tx.Rollback()
				b.Fatalf("seed user: %v", err)
			}
			if _, err := tx.ExecContext(ctx, insertAssignment, application.ID, userID, roleSlug, now); err != nil {
				_ = tx.Rollback()
				b.Fatalf("seed assignment: %v", err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatalf("commit seed tx: %v", err)
	}
	return roles, application.ID, "target"
}

// BenchmarkListAssignmentsForRole measures the role-scoped assignment read —
// ListAssignmentsForRole(applicationID, roleSlug) — against an application
// holding 2 x benchmarkAssignmentsPerRole assignment rows across two roles, so
// the (application_id, role_slug) lookup the migration 0013 index serves is
// the measured access path. Each iteration must return exactly the target
// role's rows, proving the read is correctly scoped as well as indexed.
//
// Run: go test ./internal/domain/ -run XXX -bench ListAssignmentsForRole -benchtime 100x
func BenchmarkListAssignmentsForRole(b *testing.B) {
	handle := openBenchmarkHandle(b)
	roles, applicationID, roleSlug := newRoleBenchmarkFixture(b, handle)
	ctx := context.Background()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		assignments, err := roles.ListAssignmentsForRole(ctx, applicationID, roleSlug)
		if err != nil {
			b.Fatalf("ListAssignmentsForRole: %v", err)
		}
		if len(assignments) != benchmarkAssignmentsPerRole {
			b.Fatalf("ListAssignmentsForRole returned %d assignments, want %d", len(assignments), benchmarkAssignmentsPerRole)
		}
	}
}
