package contract

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"
)

const cleanupTimeout = 30 * time.Second

// ErrPostgreSQLUnavailable identifies a connection or server availability
// failure. Configuration and SQL errors are deliberately not converted to this
// error: a configured but broken PostgreSQL target must fail its suite.
var ErrPostgreSQLUnavailable = errors.New("postgresql unavailable")

// Config contains only infrastructure settings. DSN is intentionally not
// printed by this package because it commonly contains credentials.
type Config struct {
	Backend Backend
	DSN     string

	// DriverName is the database/sql driver name for SQLite. It defaults to
	// "sqlite". PostgreSQL uses pgx's stdlib connector so search_path can be
	// applied to every pooled connection.
	DriverName string

	// Schema is used by PostgreSQL. Open uses an existing schema. OpenIsolated
	// creates this schema and drops it on Close; an empty name generates a
	// unique schema. SQLite ignores Schema.
	Schema string

	// Directory is the parent for an isolated SQLite database when DSN is
	// empty. The operating system temporary directory is used when empty.
	Directory string

	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
	ConnMaxIdleTime time.Duration
}

// CleanupFunc releases resources owned by an adapter after the handle's main
// pool has closed. Adapters use it for private SQLite directories and owned
// PostgreSQL schemas without putting backend-specific cleanup SQL in contracts.
type CleanupFunc func(context.Context) error

// Handle is an open database and its isolation metadata. DB is exported so
// repositories can use database/sql directly without an adapter layer.
type Handle struct {
	DB      *sql.DB
	Backend Backend
	Schema  string

	// Target is the allowlisted target identity recorded by WithExpectedTarget
	// and refreshed by a successful PreflightIdentity. Database is the target
	// database name, filled in from the expectation or the verified server.
	Target   TargetIdentity
	Database string

	cleanup          CleanupFunc
	closeMu          sync.Mutex
	dbClosed         bool
	cleaned          bool
	dbCloseErr       error
	expectedTarget   TargetIdentity
	identityVerifier IdentityVerifier
	isolationOwned   bool
	identity         Identity
	identityVerified bool
	cleanupVerified  bool
}

// NewHandle constructs a handle for an adapter. Cleanup runs after DB.Close;
// a failed cleanup can be retried, while successful cleanup is idempotent.
func NewHandle(db *sql.DB, backend Backend, schema string, cleanup CleanupFunc) *Handle {
	return &Handle{DB: db, Backend: backend, Schema: schema, cleanup: cleanup}
}

// ExecContext delegates to the underlying pool so Handle satisfies DBTX.
func (h *Handle) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return h.DB.ExecContext(ctx, query, args...)
}

// QueryContext delegates to the underlying pool so Handle satisfies DBTX.
func (h *Handle) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return h.DB.QueryContext(ctx, query, args...)
}

// QueryRowContext delegates to the underlying pool so Handle satisfies DBTX.
func (h *Handle) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return h.DB.QueryRowContext(ctx, query, args...)
}

// BeginTx delegates to the underlying pool so Handle satisfies Beginner.
func (h *Handle) BeginTx(ctx context.Context, options *sql.TxOptions) (*sql.Tx, error) {
	return h.DB.BeginTx(ctx, options)
}

// PingContext verifies that the handle can still reach its database.
func (h *Handle) PingContext(ctx context.Context) error {
	if h == nil || h.DB == nil {
		return fmt.Errorf("database handle is nil")
	}
	return h.DB.PingContext(ctx)
}

// Close releases the pool and removes resources owned by OpenIsolated. A
// bounded context prevents an adapter cleanup from waiting indefinitely.
func (h *Handle) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	return h.CloseContext(ctx)
}

// CloseContext closes the pool and then runs the adapter's cleanup function.
// A schema supplied to Open (rather than OpenIsolated) is never dropped because
// only the adapter that created it installs a cleanup function. If cleanup
// fails, a later call with a fresh context retries it; success remains
// idempotent. A caller-provided earlier deadline is always preserved.
func (h *Handle) CloseContext(ctx context.Context) error {
	if h == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, cleanupTimeout)
		defer cancel()
	}

	h.closeMu.Lock()
	defer h.closeMu.Unlock()
	if h.cleaned {
		return h.dbCloseErr
	}
	if !h.dbClosed {
		h.dbClosed = true
		if h.DB != nil {
			h.dbCloseErr = h.DB.Close()
		}
	}
	if h.cleanup != nil {
		if err := h.cleanup(ctx); err != nil {
			return errors.Join(h.dbCloseErr, err)
		}
	}
	h.cleaned = true
	return h.dbCloseErr
}
