package backendsmoke

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/storage"
)

func TestFixtureDualBackend(t *testing.T) {
	resolution, err := ResolvePostgresDSN(os.LookupEnv)
	if err != nil {
		t.Fatalf("PostgreSQL is mandatory: %v", err)
	}
	for _, backend := range []storage.Backend{storage.BackendSQLite, storage.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			dsn := ""
			if backend == storage.BackendPostgreSQL {
				dsn = resolution.DSN
			}
			result, err := RunFixture(ctx, FixtureConfig{Backend: backend, DSN: dsn, Directory: t.TempDir()})
			if err != nil {
				t.Fatalf("shared fixture failed on real %s: %v", backend, err)
			}
			if result.Backend != backend.String() || result.Version == "" || !result.IdentityVerified {
				t.Fatalf("wrong real backend identity: %+v", result)
			}
			if result.Inserted != FixtureValueCount || result.ExactReads != FixtureValueCount {
				t.Fatalf("insert/read counts = %d/%d, want %d/%d", result.Inserted, result.ExactReads, FixtureValueCount, FixtureValueCount)
			}
			if result.Updated != FixtureValueCount || result.UpdatedExactReads != FixtureValueCount {
				t.Fatalf("update/read counts = %d/%d, want %d/%d", result.Updated, result.UpdatedExactReads, FixtureValueCount, FixtureValueCount)
			}
			t.Logf("real backend=%s version=%s inserted=%d exact_reads=%d updated=%d updated_reads=%d committed=%d/%d rollback=%d/%d cleanup=%t",
				result.Backend, result.Version, result.Inserted, result.ExactReads, result.Updated, result.UpdatedExactReads,
				result.CommittedRows, result.CommittedEvents, result.RollbackRows, result.RollbackEvents, result.CleanupVerified)
			if !result.MissingVsEmptyVerified {
				t.Fatal("NULL, empty, and absent rows were not distinguished")
			}
			if result.CommittedRows != 1 || result.CommittedEvents != 1 || result.SnapshotValue != "committed" || result.SnapshotPayload != "committed-event" {
				t.Fatalf("committed/snapshot state is wrong: %+v", result)
			}
			if result.RollbackRows != 0 || result.RollbackEvents != 0 {
				t.Fatalf("forced rollback left rows/events: %+v", result)
			}
			if !result.CleanupVerified {
				t.Fatal("isolated SQLite files or PostgreSQL schema were not cleaned")
			}
		})
	}
}

func TestPostgreSQLConfigurationFailsClosed(t *testing.T) {
	keys := []string{EnvPostgresDSN, EnvPostgresDSNAlias, EnvPostgresURLAlias, EnvLegacyPostgres}
	lookup := func(string) (string, bool) { return "", false }
	if _, err := ResolvePostgresDSN(lookup); err == nil || !strings.Contains(err.Error(), "postgres_dsn_required") {
		t.Fatalf("missing DSN error = %v", err)
	}
	values := map[string]string{EnvPostgresDSN: "postgresql://canonical:secret@example.invalid/db", EnvPostgresDSNAlias: "postgresql://alias:different@example.invalid/db"}
	lookup = func(key string) (string, bool) { value, ok := values[key]; return value, ok }
	if _, err := ResolvePostgresDSN(lookup); err == nil || !strings.Contains(err.Error(), "environment_alias_conflict") {
		t.Fatalf("conflicting alias error = %v", err)
	} else if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "different") {
		t.Fatalf("alias conflict leaked credentials: %v", err)
	}
	for _, key := range keys {
		values = map[string]string{key: "postgresql://user:password@example.invalid/db"}
		resolution, err := ResolvePostgresDSN(lookup)
		if err != nil || resolution.DSN != values[key] {
			t.Fatalf("alias %s did not resolve: resolution=%+v err=%v", key, resolution, err)
		}
		if key != EnvPostgresDSN && (len(resolution.Warnings) != 1 || resolution.Warnings[0].Code != "deprecated_environment_alias") {
			t.Fatalf("alias %s warnings = %+v", key, resolution.Warnings)
		}
	}
}

func TestBrokenPostgreSQLAndRedaction(t *testing.T) {
	const dsn = "://broken_user:broken_secret"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := RunFixture(ctx, FixtureConfig{Backend: storage.BackendPostgreSQL, DSN: dsn, Directory: t.TempDir()})
	if err == nil {
		t.Fatal("broken PostgreSQL DSN unexpectedly ran")
	}
	for _, leaked := range []string{dsn, "broken_user", "broken_secret"} {
		if strings.Contains(err.Error(), leaked) {
			t.Fatalf("broken DSN error leaked %q: %v", leaked, err)
		}
	}
	redacted := NewRedactor("postgresql://user:password@example.invalid/db?sslmode=disable").Text("failed postgresql://user:password@example.invalid/db?sslmode=disable password=password")
	if strings.Contains(redacted, "password=password") || strings.Contains(redacted, "user:password") {
		t.Fatalf("redaction left a credential: %s", redacted)
	}
	if strings.Contains(redacted, "postgresql://") {
		t.Fatalf("redaction left a DSN: %s", redacted)
	}
}
