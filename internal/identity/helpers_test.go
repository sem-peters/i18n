package identity

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/storage/postgres"
	"github.com/sempeters/i18n/internal/storage/sqlite"
	"github.com/sempeters/i18n/internal/testutil"
	"os"
)

// fastHashParams returns reduced Argon2id parameters so unit tests stay fast.
// The production defaults are pinned by TestDefaultHashParamsMatchADR0018.
func fastHashParams() HashParams {
	return HashParams{
		MemoryKiB:   1024,
		Iterations:  1,
		Parallelism: 1,
		SaltBytes:   16,
		KeyBytes:    32,
	}
}

// testPepper returns a fixed 32-byte pepper key for tests.
func testPepper() []byte {
	return []byte("0123456789abcdef0123456789abcdef")
}

// newTestHasher builds a fast hasher for tests.
func newTestHasher(t *testing.T) *Hasher {
	t.Helper()
	hasher, err := NewHasher(fastHashParams(), testPepper())
	if err != nil {
		t.Fatalf("NewHasher: %v", err)
	}
	return hasher
}

// openTestDB opens an isolated database through the real adapter and applies
// the production migrations, so identity tests exercise the real schema.
func openTestDB(t *testing.T, backend contract.Backend) *contract.Handle {
	t.Helper()
	ctx := context.Background()
	var handle *contract.Handle
	var err error
	switch backend {
	case contract.BackendSQLite:
		handle, err = sqlite.OpenIsolated(ctx, contract.Config{
			Backend:   contract.BackendSQLite,
			Directory: t.TempDir(),
		})
	case contract.BackendPostgreSQL:
		dsn := strings.TrimSpace(os.Getenv("I18N_CONFORMANCE_POSTGRES_DSN"))
		if dsn == "" {
			t.Skip("PostgreSQL DSN not configured; set I18N_CONFORMANCE_POSTGRES_DSN to run the PostgreSQL leg")
		}
		handle, err = postgres.OpenIsolated(ctx, contract.Config{
			Backend: contract.BackendPostgreSQL,
			DSN:     dsn,
		})
	default:
		t.Fatalf("unsupported backend %q", backend)
	}
	if err != nil {
		t.Fatalf("open isolated %s: %v", backend, err)
	}
	t.Cleanup(func() {
		if err := handle.Close(); err != nil {
			t.Errorf("close %s handle: %v", backend, err)
		}
	})
	if err := migrations.Migrate(ctx, handle.DB, handle.Backend); err != nil {
		t.Fatalf("migrate %s: %v", backend, err)
	}
	return handle
}

// forEachBackend runs the test body against SQLite always and PostgreSQL
// when a DSN is configured.
func forEachBackend(t *testing.T, body func(t *testing.T, db DB, backend contract.Backend)) {
	t.Helper()
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			body(t, handle.DB, handle.Backend)
		})
	}
}

// newManualClock returns a manual clock starting at a fixed instant.
func newManualClock() *testutil.ManualClock {
	return testutil.NewManualClock(time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC))
}

// fastSessionConfig returns short lifetimes for expiry tests. The CSRF TTL
// is deliberately shorter than the idle timeout so CSRF-expiry tests do not
// also idle-expire the session. IdleRefreshInterval is one second so the
// throttled-refresh grace (F10) stays negligible against the hour-scale
// windows these tests advance by.
func fastSessionConfig() SessionConfig {
	return SessionConfig{
		IdleTimeout:         2 * time.Hour,
		AbsoluteTimeout:     24 * time.Hour,
		RotationInterval:    30 * time.Minute,
		CSRFTokenTTL:        time.Hour,
		IdleRefreshInterval: time.Second,
	}
}

// mustVerify calls hasher.Verify and fails the test on an unexpected error,
// returning the match result.
func mustVerify(t *testing.T, hasher *Hasher, phc, password string) bool {
	t.Helper()
	ok, err := hasher.Verify(phc, password)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	return ok
}

// countingKDF is a DeriveFunc spy: it counts derivations and tracks the
// maximum concurrency, so tests assert derivation behavior structurally
// instead of through wall-clock timing (F4/F6). NewHasher precomputes the
// dummy hash through the KDF, so tests must call Reset after construction.
type countingKDF struct {
	mu            sync.Mutex
	count         int
	concurrent    int
	maxConcurrent int
	// block, when non-nil, makes every derivation wait on this channel
	// after entering; entered (when non-nil) is signaled on entry.
	block   <-chan struct{}
	entered *sync.WaitGroup
}

func (c *countingKDF) derive(password, salt []byte, iterations, memoryKiB uint32, parallelism uint8, keyBytes uint32) []byte {
	c.mu.Lock()
	c.count++
	c.concurrent++
	if c.concurrent > c.maxConcurrent {
		c.maxConcurrent = c.concurrent
	}
	c.mu.Unlock()
	if c.entered != nil {
		c.entered.Done()
	}
	if c.block != nil {
		<-c.block
	}
	defer func() {
		c.mu.Lock()
		c.concurrent--
		c.mu.Unlock()
	}()
	return defaultDeriveFunc(password, salt, iterations, memoryKiB, parallelism, keyBytes)
}

// Count returns the number of derivations since construction or Reset.
func (c *countingKDF) Count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.count
}

// MaxConcurrent returns the highest number of derivations observed in
// flight at once.
func (c *countingKDF) MaxConcurrent() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.maxConcurrent
}

// Reset zeroes the derivation count (not the concurrency high-water mark).
func (c *countingKDF) Reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.count = 0
}

// newCountingHasher builds a fast hasher whose derivations run through kdf.
func newCountingHasher(t *testing.T, kdf *countingKDF, options ...HasherOption) *Hasher {
	t.Helper()
	options = append([]HasherOption{WithDeriveFunc(kdf.derive)}, options...)
	hasher, err := NewHasher(fastHashParams(), testPepper(), options...)
	if err != nil {
		t.Fatalf("NewHasher: %v", err)
	}
	// Construction precomputes the dummy hash (one derivation); tests count
	// from a clean slate.
	kdf.Reset()
	return hasher
}

// recordingAudit recorder captures contract audit events.
type recordingAudit struct {
	events []AuditEvent
}

func (r *recordingAudit) RecordAudit(_ context.Context, event AuditEvent) {
	r.events = append(r.events, event)
}

func (r *recordingAudit) actions() []AuditAction {
	actions := make([]AuditAction, 0, len(r.events))
	for _, event := range r.events {
		actions = append(actions, event.Action)
	}
	return actions
}

// createTestUser creates a user with a known password through the service
// stores and returns the user plus the password.
func createTestUser(t *testing.T, service *Service, email, password string) User {
	t.Helper()
	hash, err := service.Hasher().Hash(password)
	if err != nil {
		t.Fatalf("hash password: %v", err)
	}
	user, err := service.Users().Create(context.Background(), email, "Test User", hash)
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	return user
}
