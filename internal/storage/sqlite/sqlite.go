// Package sqlite owns SQLite driver registration, connection construction,
// pool defaults, and private-file cleanup. It depends only on the shared
// storage contract and the SQLite driver, never on the PostgreSQL adapter.
package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// DriverName is the database/sql name registered by modernc.org/sqlite.
const DriverName = "sqlite"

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

// Open connects to an existing SQLite database.
func Open(ctx context.Context, cfg contract.Config) (*contract.Handle, error) {
	return open(ctx, cfg, false)
}

// OpenIsolated creates a private SQLite file when DSN is empty. A supplied DSN
// is used as-is and remains owned by the caller.
func OpenIsolated(ctx context.Context, cfg contract.Config) (*contract.Handle, error) {
	return open(ctx, cfg, true)
}

func open(ctx context.Context, cfg contract.Config, isolated bool) (*contract.Handle, error) {
	if err := validateBackend(cfg.Backend); err != nil {
		return nil, err
	}
	driverName := cfg.DriverName
	if driverName == "" {
		driverName = DriverName
	}

	dsn := cfg.DSN
	tempDir := ""
	if isolated && dsn == "" {
		parent := cfg.Directory
		if parent == "" {
			parent = os.TempDir()
		}
		var err error
		tempDir, err = os.MkdirTemp(parent, "i18n-sqlite-")
		if err != nil {
			return nil, fmt.Errorf("create isolated SQLite directory: %w", err)
		}
		dsn = "file:" + filepath.ToSlash(filepath.Join(tempDir, "conformance.db"))
	}

	target, err := normalizeSQLiteDSN(dsn)
	if err != nil {
		if tempDir != "" {
			_ = os.RemoveAll(tempDir)
		}
		return nil, fmt.Errorf("open SQLite: %w", err)
	}
	db, err := openSQLitePool(driverName, target)
	if err != nil {
		if tempDir != "" {
			_ = os.RemoveAll(tempDir)
		}
		return nil, fmt.Errorf("open SQLite: %w", err)
	}
	configurePool(db, cfg, 4)
	// Every private memory connection would otherwise see a different
	// database. Shared-cache memory and file-backed targets can use the pool,
	// with immediate write transactions providing writer serialization.
	if target.kind == sqliteMemoryPrivate {
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
	}
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		if tempDir != "" {
			_ = os.RemoveAll(tempDir)
		}
		return nil, fmt.Errorf("ping SQLite: %w", err)
	}

	var cleanup contract.CleanupFunc
	if tempDir != "" {
		cleanup = func(context.Context) error {
			return os.RemoveAll(tempDir)
		}
	}
	return contract.NewHandle(db, contract.BackendSQLite, "", cleanup), nil
}

func validateBackend(configured contract.Backend) error {
	if configured == "" {
		return nil
	}
	backend, err := contract.ParseBackend(configured.String())
	if err != nil {
		return err
	}
	if backend != contract.BackendSQLite {
		return fmt.Errorf("SQLite adapter cannot open %s backend", backend)
	}
	return nil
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
