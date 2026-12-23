package storage

import (
	"context"
	"database/sql"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// Migration contracts are aliases so existing suites can continue to declare
// backend-specific statements and failure-injection hooks without adapters.
type DBTX = contract.DBTX
type Migration = contract.Migration
type MigrationHooks = contract.MigrationHooks
type Migrator = contract.Migrator
type MigrationRecord = contract.MigrationRecord

// Migrate runs migrations with the default history table and no hooks.
func Migrate(ctx context.Context, db *sql.DB, backend Backend, migrations []Migration) error {
	return contract.Migrate(ctx, db, backend, migrations)
}
