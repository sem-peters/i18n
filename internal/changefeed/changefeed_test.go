package changefeed

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/storage/postgres"
	"github.com/sempeters/i18n/internal/storage/sqlite"
)

// openTestDB opens an isolated database through the real adapter and applies
// the production migrations, so changefeed tests exercise the real
// migration-0016 schema on both backends (ARC-003).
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

// forEachBackend runs the test body on SQLite and (when configured)
// PostgreSQL.
func forEachBackend(t *testing.T, body func(t *testing.T, handle *contract.Handle)) {
	t.Helper()
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		backend := backend
		t.Run(backend.String(), func(t *testing.T) {
			body(t, openTestDB(t, backend))
		})
	}
}

func TestStreamForApplication(t *testing.T) {
	t.Parallel()
	if _, err := StreamForApplication(""); !errors.Is(err, ErrInvalidStream) {
		t.Fatalf("empty slug: expected ErrInvalidStream, got %v", err)
	}
	if _, err := StreamForApplication("   "); !errors.Is(err, ErrInvalidStream) {
		t.Fatalf("blank slug: expected ErrInvalidStream, got %v", err)
	}
	stream, err := StreamForApplication("app00")
	if err != nil {
		t.Fatalf("valid slug: %v", err)
	}
	if stream != "app00" {
		t.Fatalf("stream = %q, want app00", stream)
	}
}

func TestAppendAndReadBack(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		feed, err := NewFeed(handle, handle.Backend)
		if err != nil {
			t.Fatalf("NewFeed: %v", err)
		}
		ctx := context.Background()

		tx, err := handle.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		seq, err := feed.AppendValueWritten(ctx, tx, "app00", ValueWrittenPayload{
			EnvironmentSlug:   "development",
			NamespaceSlug:     "ns000",
			TranslationKey:    "hello",
			Locale:            "en",
			ValueVersion:      1,
			ContentRevision:   "1",
			StructureRevision: "1",
		})
		if err != nil {
			t.Fatalf("AppendValueWritten: %v", err)
		}
		if seq != 1 {
			t.Fatalf("sequence = %d, want 1", seq)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit: %v", err)
		}

		latest, err := feed.LatestSequence(ctx, "app00")
		if err != nil {
			t.Fatalf("LatestSequence: %v", err)
		}
		if latest != 1 {
			t.Fatalf("latest = %d, want 1", latest)
		}

		events, err := feed.ReadFrom(ctx, "app00", 0, 100)
		if err != nil {
			t.Fatalf("ReadFrom: %v", err)
		}
		if len(events) != 1 {
			t.Fatalf("events = %d, want 1", len(events))
		}
		if events[0].Type != EventValueWritten {
			t.Fatalf("event type = %q, want %q", events[0].Type, EventValueWritten)
		}
		if events[0].Sequence != 1 {
			t.Fatalf("event sequence = %d, want 1", events[0].Sequence)
		}
	})
}

func TestRollbackLeavesNoEvent(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		feed, err := NewFeed(handle, handle.Backend)
		if err != nil {
			t.Fatalf("NewFeed: %v", err)
		}
		ctx := context.Background()

		tx, err := handle.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		if _, err := feed.AppendKeyCreated(ctx, tx, "app00", KeyCreatedPayload{
			EnvironmentSlug:   "development",
			NamespaceSlug:     "ns000",
			TranslationKey:    "hello",
			ContentRevision:   "1",
			StructureRevision: "1",
		}); err != nil {
			t.Fatalf("AppendKeyCreated: %v", err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatalf("rollback: %v", err)
		}

		latest, err := feed.LatestSequence(ctx, "app00")
		if err != nil {
			t.Fatalf("LatestSequence: %v", err)
		}
		if latest != 0 {
			t.Fatalf("latest = %d after rollback, want 0 (RT-003: rolled-back mutation leaves no event)", latest)
		}
		events, err := feed.ReadFrom(ctx, "app00", 0, 100)
		if err != nil {
			t.Fatalf("ReadFrom: %v", err)
		}
		if len(events) != 0 {
			t.Fatalf("events = %d after rollback, want 0", len(events))
		}
	})
}

func TestAllMutationEventTypes(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		feed, err := NewFeed(handle, handle.Backend)
		if err != nil {
			t.Fatalf("NewFeed: %v", err)
		}
		ctx := context.Background()

		tx, err := handle.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		appenders := []func() (int64, error){
			func() (int64, error) {
				return feed.AppendValueWritten(ctx, tx, "app00", ValueWrittenPayload{EnvironmentSlug: "development", NamespaceSlug: "ns000", TranslationKey: "k", Locale: "en", ValueVersion: 1, ContentRevision: "1", StructureRevision: "1"})
			},
			func() (int64, error) {
				return feed.AppendKeyCreated(ctx, tx, "app00", KeyCreatedPayload{EnvironmentSlug: "development", NamespaceSlug: "ns000", TranslationKey: "k", ContentRevision: "1", StructureRevision: "1"})
			},
			func() (int64, error) {
				return feed.AppendKeyDeleted(ctx, tx, "app00", KeyDeletedPayload{EnvironmentSlug: "development", NamespaceSlug: "ns000", TranslationKey: "k", ContentRevision: "2", StructureRevision: "1"})
			},
			func() (int64, error) {
				return feed.AppendBulkUpserted(ctx, tx, "app00", BulkUpsertedPayload{EnvironmentSlug: "development", CreatedValues: 3, ContentRevision: "3", StructureRevision: "1"})
			},
			func() (int64, error) {
				return feed.AppendEnvironmentReplaced(ctx, tx, "app00", EnvironmentReplacedPayload{TargetEnvironment: "qa", SourceEnvironment: "staging", ContentRevision: "4", StructureRevision: "1", ExportStructureHash: "abc", ChangeSetHash: "def"})
			},
		}
		for i, appendFn := range appenders {
			seq, err := appendFn()
			if err != nil {
				t.Fatalf("append %d: %v", i, err)
			}
			if seq != int64(i+1) {
				t.Fatalf("append %d: sequence = %d, want %d", i, seq, i+1)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit: %v", err)
		}

		events, err := feed.ReadFrom(ctx, "app00", 0, 100)
		if err != nil {
			t.Fatalf("ReadFrom: %v", err)
		}
		wantTypes := []string{
			EventValueWritten,
			EventKeyCreated,
			EventKeyDeleted,
			EventBulkUpserted,
			EventEnvironmentReplaced,
		}
		if len(events) != len(wantTypes) {
			t.Fatalf("events = %d, want %d", len(events), len(wantTypes))
		}
		for i, want := range wantTypes {
			if events[i].Type != want {
				t.Fatalf("event %d type = %q, want %q", i, events[i].Type, want)
			}
			if events[i].Sequence != int64(i+1) {
				t.Fatalf("event %d sequence = %d, want %d", i, events[i].Sequence, i+1)
			}
		}
	})
}

func TestPerApplicationStreamIsolation(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		feed, err := NewFeed(handle, handle.Backend)
		if err != nil {
			t.Fatalf("NewFeed: %v", err)
		}
		ctx := context.Background()

		// Two applications each have their own independent sequence (DOM-011:
		// unrelated applications must not invalidate an operation).
		for _, app := range []string{"app00", "app01"} {
			tx, err := handle.BeginTx(ctx, nil)
			if err != nil {
				t.Fatalf("begin %s: %v", app, err)
			}
			seq, err := feed.AppendKeyCreated(ctx, tx, app, KeyCreatedPayload{
				EnvironmentSlug: "development", NamespaceSlug: "ns000", TranslationKey: "k",
				ContentRevision: "1", StructureRevision: "1",
			})
			if err != nil {
				t.Fatalf("append %s: %v", app, err)
			}
			if seq != 1 {
				t.Fatalf("app %s first sequence = %d, want 1 (per-application streams are independent)", app, seq)
			}
			if err := tx.Commit(); err != nil {
				t.Fatalf("commit %s: %v", app, err)
			}
		}

		for _, app := range []string{"app00", "app01"} {
			latest, err := feed.LatestSequence(ctx, app)
			if err != nil {
				t.Fatalf("LatestSequence %s: %v", app, err)
			}
			if latest != 1 {
				t.Fatalf("app %s latest = %d, want 1", app, latest)
			}
		}
	})
}

func TestReadFromCompactionDetection(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		feed, err := NewFeed(handle, handle.Backend)
		if err != nil {
			t.Fatalf("NewFeed: %v", err)
		}
		ctx := context.Background()

		// Commit 5 events.
		tx, err := handle.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		for i := 0; i < 5; i++ {
			if _, err := feed.AppendKeyCreated(ctx, tx, "app00", KeyCreatedPayload{
				EnvironmentSlug: "development", NamespaceSlug: "ns000",
				TranslationKey: "k", ContentRevision: "1", StructureRevision: "1",
			}); err != nil {
				t.Fatalf("append %d: %v", i, err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit: %v", err)
		}

		// Simulate compaction: delete the two oldest events (OPS-005 retention
		// compaction), leaving sequences 3..5.
		if _, err := handle.ExecContext(ctx, handle.Backend.Rebind(
			"DELETE FROM outbox_events WHERE stream_id = ? AND sequence <= 2"), "app00"); err != nil {
			t.Fatalf("compact: %v", err)
		}

		// Replaying from position 1 (behind the oldest retained sequence 3) must
		// fail with ErrCompacted so the client resynchronizes from a snapshot
		// (RT-002).
		if _, err := feed.ReadFrom(ctx, "app00", 1, 100); !errors.Is(err, ErrCompacted) {
			t.Fatalf("ReadFrom(1) after compaction: expected ErrCompacted, got %v", err)
		}

		// Replaying from position 2 (exactly oldest-1) is still valid.
		events, err := feed.ReadFrom(ctx, "app00", 2, 100)
		if err != nil {
			t.Fatalf("ReadFrom(2) after compaction: %v", err)
		}
		if len(events) != 3 {
			t.Fatalf("ReadFrom(2) returned %d events, want 3", len(events))
		}

		// Replaying from 0 (fresh subscriber) always works.
		events, err = feed.ReadFrom(ctx, "app00", 0, 100)
		if err != nil {
			t.Fatalf("ReadFrom(0) after compaction: %v", err)
		}
		if len(events) != 3 {
			t.Fatalf("ReadFrom(0) returned %d events, want 3", len(events))
		}
	})
}

func TestReadFromPaging(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		feed, err := NewFeed(handle, handle.Backend)
		if err != nil {
			t.Fatalf("NewFeed: %v", err)
		}
		ctx := context.Background()

		tx, err := handle.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		for i := 0; i < 10; i++ {
			if _, err := feed.AppendKeyCreated(ctx, tx, "app00", KeyCreatedPayload{
				EnvironmentSlug: "development", NamespaceSlug: "ns000",
				TranslationKey: "k", ContentRevision: "1", StructureRevision: "1",
			}); err != nil {
				t.Fatalf("append %d: %v", i, err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit: %v", err)
		}

		// Page through with limit 3.
		var collected []Event
		position := int64(0)
		for {
			events, err := feed.ReadFrom(ctx, "app00", position, 3)
			if err != nil {
				t.Fatalf("ReadFrom(%d): %v", position, err)
			}
			if len(events) == 0 {
				break
			}
			collected = append(collected, events...)
			position = events[len(events)-1].Sequence
			if len(events) < 3 {
				break
			}
		}
		if len(collected) != 10 {
			t.Fatalf("paged %d events, want 10", len(collected))
		}
		for i, event := range collected {
			if event.Sequence != int64(i+1) {
				t.Fatalf("event %d sequence = %d, want %d (gap-free monotonic)", i, event.Sequence, i+1)
			}
		}
	})
}

func TestOccurredAtStamped(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		feed, err := NewFeed(handle, handle.Backend)
		if err != nil {
			t.Fatalf("NewFeed: %v", err)
		}
		ctx := context.Background()

		before := time.Now().UTC().Add(-time.Second)
		tx, err := handle.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		if _, err := feed.AppendKeyCreated(ctx, tx, "app00", KeyCreatedPayload{
			EnvironmentSlug: "development", NamespaceSlug: "ns000",
			TranslationKey: "k", ContentRevision: "1", StructureRevision: "1",
		}); err != nil {
			t.Fatalf("append: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit: %v", err)
		}
		after := time.Now().UTC().Add(time.Second)

		events, err := feed.ReadFrom(ctx, "app00", 0, 100)
		if err != nil {
			t.Fatalf("ReadFrom: %v", err)
		}
		if len(events) != 1 {
			t.Fatalf("events = %d, want 1", len(events))
		}
		if events[0].OccurredAt.Before(before) || events[0].OccurredAt.After(after) {
			t.Fatalf("OccurredAt %v outside [%v, %v]", events[0].OccurredAt, before, after)
		}
	})
}

// ensure sql import is used (handle.BeginTx returns *sql.Tx).
var _ *sql.Tx
