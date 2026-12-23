// Package storage is the Phase 0 compatibility facade for the original
// storage API. Driver-neutral contracts live in internal/storage/contract;
// concrete construction lives in the sqlite and postgres adapters.
package storage

import "github.com/sempeters/i18n/internal/storage/contract"

// Backend identifies a supported SQL database.
type Backend = contract.Backend

const (
	BackendSQLite     = contract.BackendSQLite
	BackendPostgreSQL = contract.BackendPostgreSQL

	// Short aliases are kept for callers that prefer storage.SQLite and
	// storage.PostgreSQL in configuration and test tables.
	SQLite     = BackendSQLite
	PostgreSQL = BackendPostgreSQL
)

// ParseBackend accepts the names used by configuration files and environment
// variables. "postgresql" and "pgx" are accepted as PostgreSQL aliases.
func ParseBackend(value string) (Backend, error) {
	return contract.ParseBackend(value)
}

// QuoteIdentifier quotes one SQL identifier. It does not accept a dotted name
// as a single identifier; callers must quote each part separately.
func QuoteIdentifier(identifier string) (string, error) {
	return contract.QuoteIdentifier(identifier)
}
