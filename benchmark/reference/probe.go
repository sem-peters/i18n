package reference

import (
	"context"
	"fmt"

	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/storage/postgres"
	"github.com/sempeters/i18n/internal/storage/sqlite"
)

// ProbeServerVersion returns the real storage-engine version string for the
// leg identity: the SQLite library version queried through an in-memory
// database opened with the production driver, or the PostgreSQL
// server_version queried through the leg's administrative DSN. The published
// identity must describe the real system under test, never a placeholder.
func ProbeServerVersion(ctx context.Context, backend, postgresAdminDSN string) (string, error) {
	switch backend {
	case "sqlite":
		handle, err := sqlite.Open(ctx, contract.Config{Backend: contract.BackendSQLite, DSN: ":memory:"})
		if err != nil {
			return "", fmt.Errorf("reference: probe sqlite version: %w", err)
		}
		defer func() { _ = handle.CloseContext(context.Background()) }()
		var version string
		if err := handle.DB.QueryRowContext(ctx, "select sqlite_version()").Scan(&version); err != nil {
			return "", fmt.Errorf("reference: query sqlite_version(): %w", err)
		}
		return "SQLite " + version + " (modernc.org/sqlite pure-Go driver, production storage stack)", nil
	case "postgres":
		if postgresAdminDSN == "" {
			return "", fmt.Errorf("reference: postgres admin DSN required to probe the server version")
		}
		handle, err := postgres.Open(ctx, contract.Config{Backend: contract.BackendPostgreSQL, DSN: postgresAdminDSN})
		if err != nil {
			return "", fmt.Errorf("reference: probe postgres version: %w", err)
		}
		defer func() { _ = handle.CloseContext(context.Background()) }()
		var version string
		if err := handle.DB.QueryRowContext(ctx, "show server_version").Scan(&version); err != nil {
			return "", fmt.Errorf("reference: query server_version: %w", err)
		}
		return "PostgreSQL " + version + " (dedicated benchmark server container)", nil
	default:
		return "", fmt.Errorf("reference: unsupported backend %q", backend)
	}
}
