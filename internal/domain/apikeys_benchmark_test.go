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

// This file holds the P2-004 API-key benchmarks (round-1 perf m2: the API-key
// surface previously had no standing benchmark). It measures the two
// hot reads: Authenticate (the keyed-hash secret lookup every API request
// pays) and ListEffectiveScopesForAPIKey (the state-aware scope re-derivation
// the authorization engine runs on a cache miss, rewritten in round-1 F1 to
// filter on key lifecycle state). Following the package-level benchmark
// convention (roles_benchmark_test.go), the benchmarks run the SQLite leg
// over an isolated database with the production migrations applied;
// dual-backend correctness evidence lives in the conformance suite.
//
// Run:
//
//	go test ./internal/domain/ -run XXX -bench APIKey -benchtime 100x

// benchmarkAPIKeyScopes is the number of direct grants seeded on the
// benchmark key AND the number of grants seeded on its assigned role. The two
// sets use disjoint scope strings, so the effective-scope read returns exactly
// 2 x benchmarkAPIKeyScopes rows.
const benchmarkAPIKeyScopes = 100

// newAPIKeyBenchmarkFixture builds the API-key store over the benchmark
// handle and seeds one application, one role holding benchmarkAPIKeyScopes
// grants, and one API key holding benchmarkAPIKeyScopes direct grants plus an
// assignment to that role. Grants and the assignment are bulk-inserted
// directly inside one transaction: setup is not measured. It returns the
// store, the application ID, the key ID, and the key's raw secret (for the
// Authenticate benchmark).
func newAPIKeyBenchmarkFixture(b *testing.B, handle *contract.Handle) (*APIKeyStore, string, string, string) {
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
	apiKeys := NewAPIKeyStore(handle.DB, handle.Backend, apiKeyTestHMACKey, options...)

	application, err := applications.Create(ctx, "bench-apikeys-app", "Benchmark API Keys Application")
	if err != nil {
		b.Fatalf("create application: %v", err)
	}
	if _, err := roles.Create(ctx, application.ID, "bench-role", "Benchmark Role"); err != nil {
		b.Fatalf("create role: %v", err)
	}
	key, rawSecret, err := apiKeys.Create(ctx, application.ID, "bench-key", "", nil)
	if err != nil {
		b.Fatalf("create api key: %v", err)
	}

	now := clock.Now().UTC().Format(time.RFC3339Nano)
	tx, err := handle.DB.BeginTx(ctx, nil)
	if err != nil {
		b.Fatalf("begin seed tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	rebind := handle.Backend.Rebind
	for i := 0; i < benchmarkAPIKeyScopes; i++ {
		if _, err := tx.ExecContext(ctx, rebind(
			"INSERT INTO application_role_grants (application_id, role_slug, scope, created_at) VALUES (?, ?, ?, ?)"),
			application.ID, "bench-role", fmt.Sprintf("role.%06d", i), now); err != nil {
			b.Fatalf("seed role grant %d: %v", i, err)
		}
		if _, err := tx.ExecContext(ctx, rebind(
			"INSERT INTO application_api_key_grants (application_id, api_key_id, scope, created_at) VALUES (?, ?, ?, ?)"),
			application.ID, key.ID, fmt.Sprintf("direct.%06d", i), now); err != nil {
			b.Fatalf("seed direct grant %d: %v", i, err)
		}
	}
	if _, err := tx.ExecContext(ctx, rebind(
		"INSERT INTO application_api_key_role_assignments (application_id, api_key_id, role_slug, created_at) VALUES (?, ?, ?, ?)"),
		application.ID, key.ID, "bench-role", now); err != nil {
		b.Fatalf("seed role assignment: %v", err)
	}
	if err := tx.Commit(); err != nil {
		b.Fatalf("commit seed tx: %v", err)
	}
	return apiKeys, application.ID, key.ID, rawSecret
}

// BenchmarkAuthenticateAPIKey measures the secret-authentication read —
// Authenticate(rawSecret), the keyed-hash lookup every API request pays —
// against a key holding 2 x benchmarkAPIKeyScopes effective scopes. The
// last-used touch is throttled (LastUsedThrottle) and the benchmark clock is
// fixed, so after the first iteration the measured path is the steady-state
// read without the metadata write.
//
// Run: go test ./internal/domain/ -run XXX -bench AuthenticateAPIKey -benchtime 100x
func BenchmarkAuthenticateAPIKey(b *testing.B) {
	handle := openBenchmarkHandle(b)
	apiKeys, _, _, rawSecret := newAPIKeyBenchmarkFixture(b, handle)
	ctx := context.Background()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := apiKeys.Authenticate(ctx, rawSecret); err != nil {
			b.Fatalf("Authenticate: %v", err)
		}
	}
}

// BenchmarkListEffectiveScopesForAPIKey measures the state-aware effective-
// scope read — ListEffectiveScopesForAPIKey(applicationID, keyID), the query
// the authorization engine runs to re-derive an API-key subject's scopes on a
// cache miss — against a key holding 2 x benchmarkAPIKeyScopes effective
// scopes (direct grants unioned with role-expanded grants). Each iteration
// must return exactly that many scopes, proving the read is correctly scoped
// as well as served by the migration 0015 indexes.
//
// Run: go test ./internal/domain/ -run XXX -bench ListEffectiveScopesForAPIKey -benchtime 100x
func BenchmarkListEffectiveScopesForAPIKey(b *testing.B) {
	handle := openBenchmarkHandle(b)
	apiKeys, applicationID, keyID, _ := newAPIKeyBenchmarkFixture(b, handle)
	ctx := context.Background()
	want := 2 * benchmarkAPIKeyScopes

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		scopes, err := apiKeys.ListEffectiveScopesForAPIKey(ctx, applicationID, keyID)
		if err != nil {
			b.Fatalf("ListEffectiveScopesForAPIKey: %v", err)
		}
		if len(scopes) != want {
			b.Fatalf("ListEffectiveScopesForAPIKey returned %d scopes, want %d", len(scopes), want)
		}
	}
}

// BenchmarkRotateAPIKey measures the rotation write path —
// Rotate(applicationID, keyID, overlap), the SELECT + secret generation +
// guarded UPDATE every rotation pays (P2-004 R2 perf-m2). The overlap is zero
// so the rotation cooldown never refuses a back-to-back rotation under the
// fixed benchmark clock; the overlap duration is a timestamp computation and
// does not affect the measured write cost.
//
// Run: go test ./internal/domain/ -run XXX -bench RotateAPIKey -benchtime 100x
func BenchmarkRotateAPIKey(b *testing.B) {
	handle := openBenchmarkHandle(b)
	apiKeys, applicationID, keyID, _ := newAPIKeyBenchmarkFixture(b, handle)
	ctx := context.Background()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := apiKeys.Rotate(ctx, applicationID, keyID, 0); err != nil {
			b.Fatalf("Rotate: %v", err)
		}
	}
}
