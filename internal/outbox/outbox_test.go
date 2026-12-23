package outbox

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/storage/postgres"
	"github.com/sempeters/i18n/internal/storage/sqlite"
)

// openTestDB opens an isolated database through the real adapter and applies
// the production migrations, so outbox tests exercise the real migration-
// 0016 schema on both backends.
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
func forEachBackend(t *testing.T, body func(t *testing.T, handle *contract.Handle)) {
	t.Helper()
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			body(t, openTestDB(t, backend))
		})
	}
}

// fixedClock returns a stable clock for deterministic timestamps.
func fixedClock() func() time.Time {
	return func() time.Time { return time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC) }
}

// newTestAppender builds an appender over handle with a fixed clock.
func newTestAppender(t *testing.T, handle *contract.Handle) *Appender {
	t.Helper()
	appender, err := NewAppender(handle, handle.Backend, WithClock(fixedClock()))
	if err != nil {
		t.Fatalf("NewAppender: %v", err)
	}
	return appender
}

// newTestReader builds a reader over handle.
func newTestReader(t *testing.T, handle *contract.Handle) *Reader {
	t.Helper()
	reader, err := NewReader(handle, handle.Backend)
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	return reader
}

// countRows returns the row count of one outbox table.
func countRows(t *testing.T, handle *contract.Handle, table string) int {
	t.Helper()
	var count int
	if err := handle.DB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM "+table).Scan(&count); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return count
}

func TestConstructorsRejectNilDatabase(t *testing.T) {
	t.Parallel()
	if _, err := NewAppender(nil, contract.BackendSQLite); err == nil {
		t.Error("NewAppender(nil) succeeded, want error")
	}
	if _, err := NewReader(nil, contract.BackendSQLite); err == nil {
		t.Error("NewReader(nil) succeeded, want error")
	}
}

func TestAppendTxValidation(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		appender := newTestAppender(t, handle)
		err := contract.WithTx(ctx, handle, contract.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
			_, err := appender.AppendTx(txCtx, tx, Event{Type: "fixture.mutated", Payload: "x"})
			return err
		})
		if !errors.Is(err, ErrInvalidEvent) {
			t.Errorf("empty stream id error = %v, want ErrInvalidEvent", err)
		}
		err = contract.WithTx(ctx, handle, contract.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
			_, err := appender.AppendTx(txCtx, tx, Event{StreamID: "fixture-app", Payload: "x"})
			return err
		})
		if !errors.Is(err, ErrInvalidEvent) {
			t.Errorf("empty event type error = %v, want ErrInvalidEvent", err)
		}
		err = contract.WithTx(ctx, handle, contract.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
			_, err := appender.AppendTx(txCtx, tx, Event{StreamID: "   ", Type: "fixture.mutated"})
			return err
		})
		if !errors.Is(err, ErrInvalidEvent) {
			t.Errorf("whitespace stream id error = %v, want ErrInvalidEvent", err)
		}
		// A rejected append writes nothing: no event and no stream row.
		if got := countRows(t, handle, "outbox_events"); got != 0 {
			t.Errorf("outbox_events rows = %d, want 0 after rejected appends", got)
		}
		if got := countRows(t, handle, "outbox_streams"); got != 0 {
			t.Errorf("outbox_streams rows = %d, want 0 after rejected appends", got)
		}
	})
}

// TestAppendAndReplayRoundTrip proves the fire-and-forget Append path
// assigns per-stream sequence 1 on a fresh stream, stamps OccurredAt from the
// injected clock, and leaves a durable replay record a fresh Reader reads
// back verbatim.
func TestAppendAndReplayRoundTrip(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		appender := newTestAppender(t, handle)
		sequence, err := appender.Append(ctx, Event{
			StreamID: "fixture-app",
			Type:     "fixture.mutated",
			Payload:  `{"fixture":"committed"}`,
		})
		if err != nil {
			t.Fatalf("Append: %v", err)
		}
		if sequence != 1 {
			t.Fatalf("first sequence = %d, want 1", sequence)
		}

		// A freshly constructed reader (no shared in-memory state) replays
		// the committed record verbatim.
		reader := newTestReader(t, handle)
		records, err := reader.ReadStream(ctx, "fixture-app", 0, 10)
		if err != nil {
			t.Fatalf("ReadStream: %v", err)
		}
		if len(records) != 1 {
			t.Fatalf("ReadStream returned %d records, want 1", len(records))
		}
		record := records[0]
		if record.StreamID != "fixture-app" || record.Sequence != 1 || record.Type != "fixture.mutated" ||
			record.Payload != `{"fixture":"committed"}` {
			t.Errorf("record = %+v, want the appended event verbatim", record)
		}
		if !record.OccurredAt.Equal(fixedClock()()) {
			t.Errorf("OccurredAt = %v, want the injected clock time %v", record.OccurredAt, fixedClock()())
		}
		latest, err := reader.LatestSequence(ctx, "fixture-app")
		if err != nil {
			t.Fatalf("LatestSequence: %v", err)
		}
		if latest != 1 {
			t.Errorf("LatestSequence = %d, want 1", latest)
		}
	})
}

// TestAppendTxRollsBackWithCallerTransaction proves the RT-003 atomicity
// invariant at the package level: a caller transaction that rolls back leaves
// no event, no stream row, and no consumed sequence, so the next committed
// append receives sequence 1 without a gap.
func TestAppendTxRollsBackWithCallerTransaction(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		appender := newTestAppender(t, handle)
		reader := newTestReader(t, handle)
		callbackErr := errors.New("fixture callback failed")

		err := contract.WithTx(ctx, handle, contract.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
			if _, err := appender.AppendTx(txCtx, tx, Event{StreamID: "fixture-app", Type: "fixture.mutated", Payload: "rolled back"}); err != nil {
				return err
			}
			return callbackErr
		})
		if !errors.Is(err, callbackErr) {
			t.Fatalf("caller transaction error = %v, want %v", err, callbackErr)
		}
		if got := countRows(t, handle, "outbox_events"); got != 0 {
			t.Errorf("outbox_events rows = %d, want 0 after rollback", got)
		}
		if got := countRows(t, handle, "outbox_streams"); got != 0 {
			t.Errorf("outbox_streams rows = %d, want 0 after rollback (lazy stream row must roll back too)", got)
		}
		if latest, err := reader.LatestSequence(ctx, "fixture-app"); err != nil || latest != 0 {
			t.Errorf("LatestSequence after rollback = %d, %v; want 0, nil", latest, err)
		}

		// The next committed append reuses sequence 1: the rolled-back
		// allocation left no gap and no event.
		sequence, err := appender.Append(ctx, Event{StreamID: "fixture-app", Type: "fixture.mutated", Payload: "committed"})
		if err != nil {
			t.Fatalf("Append after rollback: %v", err)
		}
		if sequence != 1 {
			t.Errorf("sequence after rolled-back append = %d, want 1 (no gap)", sequence)
		}
	})
}

// TestAppendTxKeepsExplicitOccurredAt proves an explicit event time is
// stored verbatim rather than overwritten by the clock.
func TestAppendTxKeepsExplicitOccurredAt(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		appender := newTestAppender(t, handle)
		explicit := time.Date(2025, time.June, 7, 8, 9, 10, 123456789, time.UTC)
		if _, err := appender.Append(ctx, Event{
			StreamID:   "fixture-app",
			Type:       "fixture.mutated",
			Payload:    "x",
			OccurredAt: explicit,
		}); err != nil {
			t.Fatalf("Append: %v", err)
		}
		records, err := newTestReader(t, handle).ReadStream(ctx, "fixture-app", 0, 10)
		if err != nil {
			t.Fatalf("ReadStream: %v", err)
		}
		if len(records) != 1 || !records[0].OccurredAt.Equal(explicit) {
			t.Errorf("records = %+v, want one record with OccurredAt %v", records, explicit)
		}
	})
}

func TestReaderValidation(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		reader := newTestReader(t, handle)
		if _, err := reader.ReadStream(ctx, "", 0, 10); !errors.Is(err, ErrInvalidStream) {
			t.Errorf("empty stream error = %v, want ErrInvalidStream", err)
		}
		if _, err := reader.ReadStream(ctx, "fixture-app", -1, 10); !errors.Is(err, ErrInvalidPosition) {
			t.Errorf("negative position error = %v, want ErrInvalidPosition", err)
		}
		for _, limit := range []int{0, -1, MaxPageSize + 1} {
			if _, err := reader.ReadStream(ctx, "fixture-app", 0, limit); !errors.Is(err, ErrInvalidLimit) {
				t.Errorf("limit %d error = %v, want ErrInvalidLimit", limit, err)
			}
		}
		if _, err := reader.LatestSequence(ctx, "  "); !errors.Is(err, ErrInvalidStream) {
			t.Errorf("LatestSequence empty stream error = %v, want ErrInvalidStream", err)
		}
	})
}

// TestReadStreamPagination proves bounded replay pages collect every
// committed event exactly once, in ascending sequence order, and that a
// caught-up reader receives an empty page.
func TestReadStreamPagination(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		appender := newTestAppender(t, handle)
		reader := newTestReader(t, handle)
		const total = 5
		for index := 1; index <= total; index++ {
			sequence, err := appender.Append(ctx, Event{
				StreamID: "fixture-app",
				Type:     "fixture.mutated",
				Payload:  fmt.Sprintf("payload-%d", index),
			})
			if err != nil {
				t.Fatalf("Append %d: %v", index, err)
			}
			if sequence != int64(index) {
				t.Fatalf("Append %d sequence = %d, want %d", index, sequence, index)
			}
		}

		var collected []Record
		after := int64(0)
		for {
			page, err := reader.ReadStream(ctx, "fixture-app", after, 2)
			if err != nil {
				t.Fatalf("ReadStream after %d: %v", after, err)
			}
			if len(page) == 0 {
				break
			}
			collected = append(collected, page...)
			after = page[len(page)-1].Sequence
		}
		if len(collected) != total {
			t.Fatalf("paginated replay collected %d records, want %d", len(collected), total)
		}
		for index, record := range collected {
			want := int64(index + 1)
			if record.Sequence != want || record.Payload != fmt.Sprintf("payload-%d", want) {
				t.Errorf("collected[%d] = %+v, want sequence %d with matching payload", index, record, want)
			}
		}
		// Replay from a mid-stream position returns only later events.
		page, err := reader.ReadStream(ctx, "fixture-app", 3, MaxPageSize)
		if err != nil {
			t.Fatalf("ReadStream from position 3: %v", err)
		}
		if len(page) != 2 || page[0].Sequence != 4 || page[1].Sequence != 5 {
			t.Errorf("replay from position 3 = %+v, want sequences [4 5]", page)
		}
	})
}

// TestPerStreamSequencesAreIndependent proves sequence high-water marks are
// per stream: interleaved appends to two streams each start at 1 and advance
// independently (the DOM-011 per-application monotonic sequence model with a
// caller-defined stream key).
func TestPerStreamSequencesAreIndependent(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		appender := newTestAppender(t, handle)
		reader := newTestReader(t, handle)
		appends := []struct {
			stream  string
			payload string
		}{
			{"alpha", "a1"},
			{"beta", "b1"},
			{"alpha", "a2"},
			{"alpha", "a3"},
			{"beta", "b2"},
		}
		wantSequence := map[string]int64{"alpha": 0, "beta": 0}
		for _, append_ := range appends {
			wantSequence[append_.stream]++
			sequence, err := appender.Append(ctx, Event{StreamID: append_.stream, Type: "fixture.mutated", Payload: append_.payload})
			if err != nil {
				t.Fatalf("Append %s/%s: %v", append_.stream, append_.payload, err)
			}
			if sequence != wantSequence[append_.stream] {
				t.Errorf("Append %s/%s sequence = %d, want %d", append_.stream, append_.payload, sequence, wantSequence[append_.stream])
			}
		}
		alpha, err := reader.ReadStream(ctx, "alpha", 0, 10)
		if err != nil {
			t.Fatalf("ReadStream alpha: %v", err)
		}
		if len(alpha) != 3 || alpha[0].Payload != "a1" || alpha[1].Payload != "a2" || alpha[2].Payload != "a3" {
			t.Errorf("alpha stream = %+v, want [a1 a2 a3] in order", alpha)
		}
		beta, err := reader.ReadStream(ctx, "beta", 0, 10)
		if err != nil {
			t.Fatalf("ReadStream beta: %v", err)
		}
		if len(beta) != 2 || beta[0].Sequence != 1 || beta[1].Sequence != 2 {
			t.Errorf("beta stream = %+v, want sequences [1 2]", beta)
		}
		if latest, err := reader.LatestSequence(ctx, "never-used"); err != nil || latest != 0 {
			t.Errorf("LatestSequence(never-used) = %d, %v; want 0, nil", latest, err)
		}
	})
}

// TestOpaquePayloadRoundTrip proves the primitive embeds no payload or
// event-type policy: arbitrary caller-defined types and payloads — including
// JSON-looking, non-JSON, empty, SQL-looking, and unicode content — are
// stored and replayed byte-exact with no interpretation and no side effects.
func TestOpaquePayloadRoundTrip(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		appender := newTestAppender(t, handle)
		reader := newTestReader(t, handle)
		events := []Event{
			{StreamID: "fixture-app", Type: "fixture.mutated", Payload: `{"canonical":[1,2,3]}`},
			{StreamID: "fixture-app", Type: "acme.custom.v9", Payload: "not json at all"},
			{StreamID: "fixture-app", Type: "x", Payload: ""},
			{StreamID: "fixture-app", Type: "fixture.mutated", Payload: "'); DROP TABLE outbox_events; --"},
			{StreamID: "fixture-app", Type: "fixture.mutated", Payload: "héllo wörld ✓"},
			{StreamID: "another-stream", Type: "fixture.mutated", Payload: "other stream payload"},
		}
		wantSequence := map[string]int64{}
		for index, event := range events {
			wantSequence[event.StreamID]++
			sequence, err := appender.Append(ctx, event)
			if err != nil {
				t.Fatalf("Append %d: %v", index, err)
			}
			if sequence != wantSequence[event.StreamID] {
				t.Errorf("Append %d sequence = %d, want %d for stream %q", index, sequence, wantSequence[event.StreamID], event.StreamID)
			}
		}
		records, err := reader.ReadStream(ctx, "fixture-app", 0, 10)
		if err != nil {
			t.Fatalf("ReadStream: %v", err)
		}
		if len(records) != 5 {
			t.Fatalf("ReadStream returned %d records, want 5", len(records))
		}
		for index, record := range records {
			want := events[index]
			if record.Type != want.Type || record.Payload != want.Payload {
				t.Errorf("record %d = type %q payload %q, want type %q payload %q (verbatim)",
					index, record.Type, record.Payload, want.Type, want.Payload)
			}
		}
		// The SQL-looking payload was stored as data, not executed.
		if got := countRows(t, handle, "outbox_events"); got != len(events) {
			t.Errorf("outbox_events rows = %d, want %d (payload must be inert data)", got, len(events))
		}
	})
}

// TestConcurrentAppendsAllocateUniqueSequences proves concurrent same-stream
// appenders allocate unique, contiguous, monotonic sequences on both backends
// (ADR-0017 section 7.1: concurrent allocation tests must prove uniqueness
// and monotonicity). On PostgreSQL the appenders serialize on the stream row
// lock; on SQLite the immediate transaction lock serializes writers.
func TestConcurrentAppendsAllocateUniqueSequences(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		appender := newTestAppender(t, handle)

		const appenders = 8
		start := make(chan struct{})
		sequences := make([]int64, appenders)
		errs := make([]error, appenders)
		var wg sync.WaitGroup
		for index := 0; index < appenders; index++ {
			wg.Add(1)
			go func(index int) {
				defer wg.Done()
				<-start
				sequence, err := appender.Append(ctx, Event{
					StreamID: "shared-stream",
					Type:     "fixture.mutated",
					Payload:  fmt.Sprintf("concurrent-%d", index),
				})
				sequences[index] = sequence
				errs[index] = err
			}(index)
		}
		close(start)
		wg.Wait()

		seen := make(map[int64]int, appenders)
		for index := 0; index < appenders; index++ {
			if errs[index] != nil {
				t.Fatalf("append %d: %v", index, errs[index])
			}
			seen[sequences[index]]++
		}
		for sequence := int64(1); sequence <= appenders; sequence++ {
			if seen[sequence] != 1 {
				t.Errorf("sequence %d allocated %d times, want exactly 1 (allocation: %v)", sequence, seen[sequence], seen)
			}
		}
		records, err := newTestReader(t, handle).ReadStream(ctx, "shared-stream", 0, MaxPageSize)
		if err != nil {
			t.Fatalf("ReadStream: %v", err)
		}
		if len(records) != appenders {
			t.Fatalf("durable records = %d, want %d", len(records), appenders)
		}
		for index, record := range records {
			if record.Sequence != int64(index+1) {
				t.Errorf("records[%d].Sequence = %d, want %d (ascending, gap-free)", index, record.Sequence, index+1)
			}
		}
	})
}
