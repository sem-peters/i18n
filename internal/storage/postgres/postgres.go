// Package postgres owns PostgreSQL driver registration, pgx connection
// construction, search_path isolation, schema cleanup, and pool defaults. It
// depends only on the shared storage contract and pgx, never on SQLite.
package postgres

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/sempeters/i18n/internal/storage/contract"
)

// DriverName is the database/sql name registered by pgx's stdlib package.
const DriverName = "pgx"

const cleanupTimeout = 30 * time.Second

// Default PostgreSQL runtime guards, sent on every new pooled connection
// through pgx RuntimeParams (unlike a one-shot SET, which a pool would not
// reliably replay — the same mechanism this adapter already uses for
// search_path). They bound how long a statement may wait on a lock and how
// long a statement may run, so a contention hotspot fails fast instead of
// holding handler goroutines unboundedly; the audit appender's FOR UPDATE on
// the single active audit_keys row is the canonical hotspot (P1-005). An
// operator override in the DSN (for example ?lock_timeout=10s) wins over
// these defaults because only absent parameters are defaulted.
const (
	defaultLockTimeout      = "5s"
	defaultStatementTimeout = "60s"
)

// applyRuntimeGuards defaults lock_timeout and statement_timeout on config
// when the DSN did not set them.
func applyRuntimeGuards(config *pgx.ConnConfig) {
	if config.RuntimeParams == nil {
		config.RuntimeParams = make(map[string]string, 2)
	}
	if _, ok := config.RuntimeParams["lock_timeout"]; !ok {
		config.RuntimeParams["lock_timeout"] = defaultLockTimeout
	}
	if _, ok := config.RuntimeParams["statement_timeout"]; !ok {
		config.RuntimeParams["statement_timeout"] = defaultStatementTimeout
	}
}

// CheckDriver verifies that this adapter's database/sql driver is linked.
func CheckDriver() error {
	for _, name := range sql.Drivers() {
		if name == DriverName {
			return nil
		}
	}
	return fmt.Errorf("required database/sql driver %q is not registered", DriverName)
}

// Opener exposes this adapter through the neutral storage.Opener interface.
type Opener struct{}

func (Opener) Open(ctx context.Context, cfg contract.Config) (*contract.Handle, error) {
	return Open(ctx, cfg)
}

func (Opener) OpenIsolated(ctx context.Context, cfg contract.Config) (*contract.Handle, error) {
	return OpenIsolated(ctx, cfg)
}

// Open connects to an existing PostgreSQL database. Config.Schema may select
// an existing schema; no schema is created or removed by this function.
func Open(ctx context.Context, cfg contract.Config) (*contract.Handle, error) {
	return open(ctx, cfg, false)
}

// OpenIsolated creates and owns a private PostgreSQL schema. CloseContext drops
// that schema with CASCADE after closing the application pool.
func OpenIsolated(ctx context.Context, cfg contract.Config) (*contract.Handle, error) {
	return open(ctx, cfg, true)
}

func open(ctx context.Context, cfg contract.Config, isolated bool) (*contract.Handle, error) {
	if err := validateBackend(cfg.Backend); err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.DSN) == "" {
		return nil, fmt.Errorf("%w: set I18N_POSTGRES_DSN", contract.ErrPostgreSQLUnavailable)
	}
	parsed, err := pgx.ParseConfig(cfg.DSN)
	if err != nil {
		return nil, fmt.Errorf("parse PostgreSQL DSN: %w", err)
	}
	baseConfig := *parsed
	baseConfig.RuntimeParams = cloneStrings(parsed.RuntimeParams)
	applyRuntimeGuards(&baseConfig)
	if !isolated && cfg.Schema == "" {
		db := stdlib.OpenDB(baseConfig)
		configurePool(db, cfg, 8)
		if err := db.PingContext(ctx); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("%w: %w", contract.ErrPostgreSQLUnavailable, err)
		}
		return contract.NewHandle(db, contract.BackendPostgreSQL, "", nil), nil
	}

	// The administrative connection deliberately has no test schema in its
	// search_path. It is retained only when this handle owns a schema.
	admin := stdlib.OpenDB(baseConfig)
	configurePool(admin, cfg, 2)
	if err := admin.PingContext(ctx); err != nil {
		_ = admin.Close()
		return nil, fmt.Errorf("%w: %w", contract.ErrPostgreSQLUnavailable, err)
	}

	schema := cfg.Schema
	ownedSchema := false
	if isolated {
		if schema == "" {
			schema, err = newSchemaName()
			if err != nil {
				_ = admin.Close()
				return nil, err
			}
		}
		quoted, quoteErr := contract.QuoteIdentifier(schema)
		if quoteErr != nil {
			_ = admin.Close()
			return nil, quoteErr
		}
		if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+quoted); err != nil {
			_ = admin.Close()
			return nil, fmt.Errorf("create isolated PostgreSQL schema %q: %w", schema, err)
		}
		ownedSchema = true
	}

	quotedSchema, err := contract.QuoteIdentifier(schema)
	if err != nil {
		_ = admin.Close()
		return nil, err
	}
	schemaConfig := baseConfig
	schemaConfig.RuntimeParams = cloneStrings(baseConfig.RuntimeParams)
	// pgx sends RuntimeParams on every new connection, unlike executing SET
	// once on a pooled connection. Quote the value for search_path syntax.
	schemaConfig.RuntimeParams["search_path"] = quotedSchema
	db := stdlib.OpenDB(schemaConfig)
	configurePool(db, cfg, 8)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		cleanupFailedOpen(admin, ownedSchema, quotedSchema)
		return nil, fmt.Errorf("%w: %w", contract.ErrPostgreSQLUnavailable, err)
	}
	var currentSchema string
	if err := db.QueryRowContext(ctx, "SELECT current_schema()").Scan(&currentSchema); err != nil {
		_ = db.Close()
		cleanupFailedOpen(admin, ownedSchema, quotedSchema)
		return nil, fmt.Errorf("verify PostgreSQL search_path: %w", err)
	}
	if currentSchema != schema {
		_ = db.Close()
		cleanupFailedOpen(admin, ownedSchema, quotedSchema)
		return nil, fmt.Errorf("PostgreSQL search_path selected %q instead of %q", currentSchema, schema)
	}

	var cleanup contract.CleanupFunc
	if ownedSchema {
		cleanup = ownedSchemaCleanup(admin, schema)
	} else {
		_ = admin.Close()
	}
	return contract.NewHandle(db, contract.BackendPostgreSQL, schema, cleanup), nil
}

func validateBackend(configured contract.Backend) error {
	if configured == "" {
		return nil
	}
	backend, err := contract.ParseBackend(configured.String())
	if err != nil {
		return err
	}
	if backend != contract.BackendPostgreSQL {
		return fmt.Errorf("PostgreSQL adapter cannot open %s backend", backend)
	}
	return nil
}

func cleanupFailedOpen(admin *sql.DB, ownedSchema bool, quotedSchema string) {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	if ownedSchema {
		_, _ = admin.ExecContext(ctx, "DROP SCHEMA IF EXISTS "+quotedSchema+" CASCADE")
	}
	_ = admin.Close()
}

func ownedSchemaCleanup(admin *sql.DB, schema string) contract.CleanupFunc {
	return func(ctx context.Context) error {
		quoted, err := contract.QuoteIdentifier(schema)
		if err != nil {
			return fmt.Errorf("quote PostgreSQL schema %q for cleanup: %w", schema, err)
		}
		// Keep the admin pool open after a failed drop so Handle.CloseContext
		// can retry with a fresh bounded context. DROP IF EXISTS also makes a
		// retry safe if the server applied the drop but the response was lost.
		if _, err = admin.ExecContext(ctx, "DROP SCHEMA IF EXISTS "+quoted+" CASCADE"); err != nil {
			return fmt.Errorf("drop PostgreSQL schema %q: %w", schema, err)
		}
		return admin.Close()
	}
}

func configurePool(db *sql.DB, cfg contract.Config, defaultMaxOpen int) {
	maxOpen := cfg.MaxOpenConns
	if maxOpen == 0 {
		maxOpen = defaultMaxOpen
	}
	if maxOpen < 0 {
		maxOpen = 0
	}
	maxIdle := cfg.MaxIdleConns
	if maxIdle == 0 {
		maxIdle = maxOpen
	}
	db.SetMaxOpenConns(maxOpen)
	db.SetMaxIdleConns(maxIdle)
	db.SetConnMaxLifetime(cfg.ConnMaxLifetime)
	db.SetConnMaxIdleTime(cfg.ConnMaxIdleTime)
}

func cloneStrings(input map[string]string) map[string]string {
	output := make(map[string]string, len(input)+1)
	for key, value := range input {
		output[key] = value
	}
	return output
}

func newSchemaName() (string, error) {
	var suffix [12]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return "", fmt.Errorf("generate PostgreSQL schema name: %w", err)
	}
	return "i18n_" + hex.EncodeToString(suffix[:]), nil
}
