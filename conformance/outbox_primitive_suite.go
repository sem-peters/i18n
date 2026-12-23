package conformance

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/sempeters/i18n/internal/outbox"
	"github.com/sempeters/i18n/internal/storage"
	"github.com/sempeters/i18n/internal/testutil"
)

// OutboxPrimitiveSuite is the executable mapping for `make conformance
// SUITE=outbox_primitive` (implementation plan P4-005, REQ RT-003). It runs
// the generic transactional outbox primitive (internal/outbox) against the
// current production migrations — including migration 0016's outbox_streams
// and outbox_events tables — on every selected backend leg, with a
// suite-owned fixture table standing in for ANY feature mutation that must
// commit atomically with its event.
//
// Per the P4-005 done-when the suite proves, on both backends: an event
// record inserts in the same database transaction as a fixture mutation; a
// rolled-back fixture leaves no event (and consumes no sequence); a committed
// fixture leaves a durable replay record readable after the writing
// transaction closed; injected before-commit and after-commit failures leave
// neither uncommitted events nor committed changes without replay records
// (RT-003's verify clause, with DFF-005-style failure injection); replay is
// ordered per stream with bounded pages; concurrent fixture appenders
// allocate unique monotonic sequences; and the primitive embeds no
// copy-planning or environment-replaced policy — stream identity, event type,
// and payload are caller-defined and round-trip verbatim as opaque data. It
// claims NO hub wakeup, relay, compaction, or per-feature event emission
// (P5-003, OPS-005, P4-006/P5-001 own those).
func OutboxPrimitiveSuite() Suite {
	return Suite{
		Name:           "outbox_primitive",
		MigrationTable: "conformance_migrations",
		Migrations: []storage.Migration{
			{
				Version: 1,
				Name:    "create_outbox_fixture_records",
				Statements: []string{`CREATE TABLE outbox_fixture_records (
					id TEXT PRIMARY KEY,
					value TEXT NOT NULL
				)`},
			},
		},
		Cases: []Case{
			{Name: "committed_fixture_leaves_durable_replay_record", Requirements: []string{"RT-003"}, Run: outboxCommittedFixtureDurableRecord},
			{Name: "rolled_back_fixture_leaves_no_event", Requirements: []string{"RT-003"}, Run: outboxRolledBackFixtureNoEvent},
			{Name: "injected_before_commit_failure_leaves_no_event", Requirements: []string{"RT-003", "DFF-005"}, Run: outboxInjectedBeforeCommitNoEvent},
			{Name: "injected_after_commit_error_keeps_durable_event", Requirements: []string{"RT-003", "DFF-005"}, Run: outboxInjectedAfterCommitKeepsEvent},
			{Name: "ordered_per_stream_replay", Requirements: []string{"RT-003"}, Run: outboxOrderedPerStreamReplay},
			{Name: "opaque_type_and_payload_round_trip", Requirements: []string{"RT-003"}, Run: outboxOpaqueTypeAndPayloadRoundTrip},
			{Name: "concurrent_fixture_appenders_allocate_unique_sequences", Requirements: []string{"RT-003"}, Run: outboxConcurrentFixtureAppenders},
		},
	}
}

// outboxFixture bundles the primitive under test over one leg database: the
// production migrations (migration 0016's outbox tables), the suite-owned
// fixture table, and an appender/reader pair wired to the leg's manual clock.
type outboxFixture struct {
	appender *outbox.Appender
	reader   *outbox.Reader
}

// newOutboxFixture applies the production migrations and builds the
// appender/reader pair over the leg database.
func newOutboxFixture(t *testing.T, ctx *Context) *outboxFixture {
	t.Helper()
	migrateProduction(t, ctx)
	appender, err := outbox.NewAppender(ctx.Storage, ctx.Backend, outbox.WithClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("NewAppender: %v", err)
	}
	reader, err := outbox.NewReader(ctx.Storage, ctx.Backend)
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	return &outboxFixture{appender: appender, reader: reader}
}

// mutateFixture inserts one fixture row inside tx. It stands in for any
// feature's content mutation that must commit atomically with its outbox
// event — the primitive itself never sees this table.
func mutateFixture(txCtx context.Context, ctx *Context, tx *sql.Tx, id, value string) error {
	_, err := tx.ExecContext(txCtx, ctx.Rebind("INSERT INTO outbox_fixture_records (id, value) VALUES (?, ?)"), id, value)
	return err
}

// readStream replays one stream through the fixture reader.
func readStream(t *testing.T, fixture *outboxFixture, stream string, after int64, limit int) []outbox.Record {
	t.Helper()
	records, err := fixture.reader.ReadStream(context.Background(), stream, after, limit)
	if err != nil {
		t.Fatalf("ReadStream(%s, after=%d, limit=%d): %v", stream, after, limit, err)
	}
	return records
}

// requireSequences asserts the exact sequence list of one append batch.
func requireSequences(t *testing.T, got []int64, want ...int64) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("sequences = %v, want %v", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("sequences = %v, want %v", got, want)
		}
	}
}

// outboxCommittedFixtureDurableRecord proves the core RT-003 invariant: the
// event record inserts in the same database transaction as the fixture
// mutation, and the committed fixture leaves a durable replay record that a
// freshly constructed reader (no shared in-memory state) reads back after the
// writing transaction closed.
func outboxCommittedFixtureDurableRecord(t *testing.T, ctx *Context) {
	fixture := newOutboxFixture(t, ctx)
	bg := context.Background()
	fixtureID := ctx.NextULID().String()

	var sequence int64
	err := ctx.WithTx(bg, storage.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
		if err := mutateFixture(txCtx, ctx, tx, fixtureID, "committed"); err != nil {
			return err
		}
		var err error
		sequence, err = fixture.appender.AppendTx(txCtx, tx, outbox.Event{
			StreamID: "fixture-app",
			Type:     "fixture.mutated",
			Payload:  `{"fixture":"committed"}`,
		})
		return err
	})
	if err != nil {
		t.Fatalf("fixture transaction: %v", err)
	}
	if sequence != 1 {
		t.Fatalf("assigned sequence = %d, want 1", sequence)
	}
	if got := countTable(t, ctx, "outbox_fixture_records"); got != 1 {
		t.Fatalf("fixture rows = %d, want 1 (the mutation committed)", got)
	}

	// Durability: a brand-new reader over the same database replays the
	// committed record verbatim — the primitive holds no in-memory event
	// state, so this read proves the record is durable, not cached.
	freshReader, err := outbox.NewReader(ctx.Storage, ctx.Backend)
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	records, err := freshReader.ReadStream(bg, "fixture-app", 0, 10)
	if err != nil {
		t.Fatalf("ReadStream: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("replay returned %d records, want 1", len(records))
	}
	record := records[0]
	if record.StreamID != "fixture-app" || record.Sequence != 1 || record.Type != "fixture.mutated" ||
		record.Payload != `{"fixture":"committed"}` {
		t.Errorf("replayed record = %+v, want the appended event verbatim", record)
	}
	if !record.OccurredAt.Equal(ctx.Clock.Now()) {
		t.Errorf("OccurredAt = %v, want the fixture clock time %v", record.OccurredAt, ctx.Clock.Now())
	}
	if latest, err := freshReader.LatestSequence(bg, "fixture-app"); err != nil || latest != 1 {
		t.Errorf("LatestSequence = %d, %v; want 1, nil", latest, err)
	}
	if got := countTable(t, ctx, "outbox_events"); got != 1 {
		t.Errorf("outbox_events rows = %d, want exactly 1 durable row", got)
	}
}

// outboxRolledBackFixtureNoEvent proves a rolled-back fixture leaves no
// event, no stream row, and no consumed sequence: the next committed append
// receives sequence 1 without a gap.
func outboxRolledBackFixtureNoEvent(t *testing.T, ctx *Context) {
	fixture := newOutboxFixture(t, ctx)
	bg := context.Background()
	callbackErr := errors.New("fixture callback failed")

	err := ctx.WithTx(bg, storage.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
		if err := mutateFixture(txCtx, ctx, tx, ctx.NextULID().String(), "rolled back"); err != nil {
			return err
		}
		if _, err := fixture.appender.AppendTx(txCtx, tx, outbox.Event{
			StreamID: "fixture-app",
			Type:     "fixture.mutated",
			Payload:  "rolled back",
		}); err != nil {
			return err
		}
		return callbackErr
	})
	if !errors.Is(err, callbackErr) {
		t.Fatalf("fixture transaction error = %v, want %v", err, callbackErr)
	}
	if got := countTable(t, ctx, "outbox_fixture_records"); got != 0 {
		t.Errorf("fixture rows = %d, want 0 after rollback", got)
	}
	if got := countTable(t, ctx, "outbox_events"); got != 0 {
		t.Errorf("outbox_events rows = %d, want 0 after rollback (no uncommitted event)", got)
	}
	if got := countTable(t, ctx, "outbox_streams"); got != 0 {
		t.Errorf("outbox_streams rows = %d, want 0 after rollback (the lazy stream row rolls back too)", got)
	}
	if latest, err := fixture.reader.LatestSequence(bg, "fixture-app"); err != nil || latest != 0 {
		t.Errorf("LatestSequence after rollback = %d, %v; want 0, nil", latest, err)
	}

	// The next committed fixture leaves sequence 1: the rolled-back append
	// consumed no sequence and left no gap in the committed feed.
	var sequence int64
	err = ctx.WithTx(bg, storage.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
		if err := mutateFixture(txCtx, ctx, tx, ctx.NextULID().String(), "committed"); err != nil {
			return err
		}
		var err error
		sequence, err = fixture.appender.AppendTx(txCtx, tx, outbox.Event{
			StreamID: "fixture-app",
			Type:     "fixture.mutated",
			Payload:  "committed",
		})
		return err
	})
	if err != nil {
		t.Fatalf("committed fixture transaction: %v", err)
	}
	if sequence != 1 {
		t.Errorf("sequence after rolled-back append = %d, want 1 (no gap)", sequence)
	}
	if got := countTable(t, ctx, "outbox_fixture_records"); got != 1 {
		t.Errorf("fixture rows = %d, want 1", got)
	}
	if got := countTable(t, ctx, "outbox_events"); got != 1 {
		t.Errorf("outbox_events rows = %d, want 1", got)
	}
}

// outboxInjectedBeforeCommitNoEvent proves failure injection at the
// before-commit boundary rolls back fixture and event together: neither an
// uncommitted event nor a partial fixture survives (RT-003 verify clause).
func outboxInjectedBeforeCommitNoEvent(t *testing.T, ctx *Context) {
	fixture := newOutboxFixture(t, ctx)
	bg := context.Background()
	ctx.Failures.FailOnce(testutil.CrashBeforeCommit, testutil.ErrInjectedFailure)

	err := ctx.WithTx(bg, storage.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
		if err := mutateFixture(txCtx, ctx, tx, ctx.NextULID().String(), "injected"); err != nil {
			return err
		}
		_, err := fixture.appender.AppendTx(txCtx, tx, outbox.Event{
			StreamID: "fixture-app",
			Type:     "fixture.mutated",
			Payload:  "injected before commit",
		})
		return err
	})
	if !errors.Is(err, testutil.ErrInjectedFailure) {
		t.Fatalf("injected before-commit error = %v, want ErrInjectedFailure", err)
	}
	if got := countTable(t, ctx, "outbox_fixture_records"); got != 0 {
		t.Errorf("fixture rows = %d, want 0 after injected before-commit failure", got)
	}
	if got := countTable(t, ctx, "outbox_events"); got != 0 {
		t.Errorf("outbox_events rows = %d, want 0 (no uncommitted event)", got)
	}
	if got := countTable(t, ctx, "outbox_streams"); got != 0 {
		t.Errorf("outbox_streams rows = %d, want 0", got)
	}
	if latest, err := fixture.reader.LatestSequence(bg, "fixture-app"); err != nil || latest != 0 {
		t.Errorf("LatestSequence = %d, %v; want 0, nil", latest, err)
	}
	if hits := ctx.Failures.Hits(testutil.CrashBeforeCommit); hits != 1 {
		t.Errorf("before-commit crash-point hits = %d, want 1", hits)
	}
	if hits := ctx.Failures.Hits(testutil.CrashBeforeRollback); hits != 1 {
		t.Errorf("before-rollback crash-point hits = %d, want 1 (the injected failure rolled back)", hits)
	}
}

// outboxInjectedAfterCommitKeepsEvent proves the complementary RT-003
// invariant: when the commit completes but the post-commit boundary reports
// an error, the committed change still has its durable replay record — no
// committed change without a replay record, and no honest rollback claim.
func outboxInjectedAfterCommitKeepsEvent(t *testing.T, ctx *Context) {
	fixture := newOutboxFixture(t, ctx)
	bg := context.Background()
	ctx.Failures.FailOnce(testutil.CrashAfterCommit, testutil.ErrInjectedFailure)

	var sequence int64
	err := ctx.WithTx(bg, storage.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
		if err := mutateFixture(txCtx, ctx, tx, ctx.NextULID().String(), "committed before hook"); err != nil {
			return err
		}
		var err error
		sequence, err = fixture.appender.AppendTx(txCtx, tx, outbox.Event{
			StreamID: "fixture-app",
			Type:     "fixture.mutated",
			Payload:  "committed before hook",
		})
		return err
	})
	var postCommit *storage.PostCommitError
	if !errors.As(err, &postCommit) || !postCommit.CommitCompleted {
		t.Fatalf("after-commit error = %#v, want PostCommitError with CommitCompleted=true", err)
	}
	if sequence != 1 {
		t.Fatalf("assigned sequence = %d, want 1", sequence)
	}
	// The commit completed: fixture and event are both durable despite the
	// post-commit hook failure.
	if got := countTable(t, ctx, "outbox_fixture_records"); got != 1 {
		t.Errorf("fixture rows = %d, want 1 (the commit completed)", got)
	}
	records := readStream(t, fixture, "fixture-app", 0, 10)
	if len(records) != 1 || records[0].Sequence != 1 || records[0].Payload != "committed before hook" {
		t.Errorf("replay = %+v, want the one committed record (no committed change without its replay record)", records)
	}
	if got := countTable(t, ctx, "outbox_events"); got != 1 {
		t.Errorf("outbox_events rows = %d, want 1", got)
	}
}

// outboxOrderedPerStreamReplay proves the ordered change-feed semantics: each
// stream has an independent monotonic high-water mark, multiple events can
// commit in one fixture transaction with consecutive sequences, replay from a
// position returns only later events in ascending order, and bounded pages
// collect every event exactly once.
func outboxOrderedPerStreamReplay(t *testing.T, ctx *Context) {
	fixture := newOutboxFixture(t, ctx)
	bg := context.Background()

	// commit runs one fixture mutation plus the given events in a single
	// transaction and returns the assigned sequences.
	commit := func(stream string, payloads ...string) []int64 {
		sequences := make([]int64, 0, len(payloads))
		err := ctx.WithTx(bg, storage.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
			if err := mutateFixture(txCtx, ctx, tx, ctx.NextULID().String(), stream); err != nil {
				return err
			}
			for _, payload := range payloads {
				sequence, err := fixture.appender.AppendTx(txCtx, tx, outbox.Event{
					StreamID: stream,
					Type:     "fixture.mutated",
					Payload:  payload,
				})
				if err != nil {
					return err
				}
				sequences = append(sequences, sequence)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("fixture transaction for stream %s: %v", stream, err)
		}
		return sequences
	}

	requireSequences(t, commit("alpha", "a1"), 1)
	requireSequences(t, commit("beta", "b1"), 1)           // independent per-stream high-water mark
	requireSequences(t, commit("alpha", "a2", "a3"), 2, 3) // two events in ONE fixture transaction
	requireSequences(t, commit("alpha", "a4"), 4)

	alpha := readStream(t, fixture, "alpha", 0, 10)
	if len(alpha) != 4 {
		t.Fatalf("alpha replay = %+v, want 4 records", alpha)
	}
	for index, want := range []struct {
		sequence int64
		payload  string
	}{{1, "a1"}, {2, "a2"}, {3, "a3"}, {4, "a4"}} {
		if alpha[index].Sequence != want.sequence || alpha[index].Payload != want.payload {
			t.Errorf("alpha[%d] = %+v, want sequence %d payload %q", index, alpha[index], want.sequence, want.payload)
		}
	}
	beta := readStream(t, fixture, "beta", 0, 10)
	if len(beta) != 1 || beta[0].Sequence != 1 || beta[0].Payload != "b1" {
		t.Errorf("beta replay = %+v, want one record with sequence 1", beta)
	}

	// Replay from a position returns only later events; a caught-up stream
	// returns an empty page.
	fromPosition := readStream(t, fixture, "alpha", 2, 10)
	if len(fromPosition) != 2 || fromPosition[0].Sequence != 3 || fromPosition[1].Sequence != 4 {
		t.Errorf("replay from position 2 = %+v, want sequences [3 4]", fromPosition)
	}
	if caughtUp := readStream(t, fixture, "alpha", 4, 10); len(caughtUp) != 0 {
		t.Errorf("caught-up replay = %+v, want empty", caughtUp)
	}

	// Bounded pagination collects every event exactly once, in order.
	var paged []outbox.Record
	after := int64(0)
	for {
		page := readStream(t, fixture, "alpha", after, 2)
		if len(page) == 0 {
			break
		}
		paged = append(paged, page...)
		after = page[len(page)-1].Sequence
	}
	if len(paged) != 4 {
		t.Fatalf("paginated replay collected %d records, want 4", len(paged))
	}
	for index, record := range paged {
		if record.Sequence != int64(index+1) {
			t.Errorf("paged[%d].Sequence = %d, want %d", index, record.Sequence, index+1)
		}
	}

	if latest, err := fixture.reader.LatestSequence(bg, "alpha"); err != nil || latest != 4 {
		t.Errorf("LatestSequence(alpha) = %d, %v; want 4, nil", latest, err)
	}
	if latest, err := fixture.reader.LatestSequence(bg, "beta"); err != nil || latest != 1 {
		t.Errorf("LatestSequence(beta) = %d, %v; want 1, nil", latest, err)
	}
	if latest, err := fixture.reader.LatestSequence(bg, "never-used"); err != nil || latest != 0 {
		t.Errorf("LatestSequence(never-used) = %d, %v; want 0, nil", latest, err)
	}
	if got := countTable(t, ctx, "outbox_fixture_records"); got != 4 {
		t.Errorf("fixture rows = %d, want 4 (one per committed transaction)", got)
	}
}

// outboxOpaqueTypeAndPayloadRoundTrip proves the primitive embeds no
// copy-planning, environment-replaced, or other feature policy: stream
// identity, event type, and payload are caller-defined, accepted without a
// closed set, and replayed byte-exact as opaque data — including payloads
// that look like JSON, like SQL, or like nothing at all.
func outboxOpaqueTypeAndPayloadRoundTrip(t *testing.T, ctx *Context) {
	fixture := newOutboxFixture(t, ctx)
	bg := context.Background()

	events := []outbox.Event{
		{StreamID: "fixture-app", Type: "fixture.mutated", Payload: `{"canonical":[1,2,3]}`},
		{StreamID: "fixture-app", Type: "acme.custom.v9", Payload: "not json at all"},
		{StreamID: "fixture-app", Type: "x", Payload: ""},
		{StreamID: "fixture-app", Type: "fixture.mutated", Payload: "'); DROP TABLE outbox_events; --"},
		{StreamID: "fixture-app", Type: "fixture.mutated", Payload: "héllo wörld ✓"},
		{StreamID: "any-caller-stream", Type: "fixture.mutated", Payload: "other stream payload"},
	}
	for index, event := range events {
		err := ctx.WithTx(bg, storage.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
			if err := mutateFixture(txCtx, ctx, tx, ctx.NextULID().String(), event.Type); err != nil {
				return err
			}
			_, err := fixture.appender.AppendTx(txCtx, tx, event)
			return err
		})
		if err != nil {
			t.Fatalf("fixture transaction %d (type %q): %v", index, event.Type, err)
		}
	}

	records := readStream(t, fixture, "fixture-app", 0, 10)
	if len(records) != 5 {
		t.Fatalf("fixture-app replay returned %d records, want 5", len(records))
	}
	for index, record := range records {
		want := events[index]
		if record.Type != want.Type || record.Payload != want.Payload {
			t.Errorf("record %d = type %q payload %q, want verbatim type %q payload %q",
				index, record.Type, record.Payload, want.Type, want.Payload)
		}
	}
	other := readStream(t, fixture, "any-caller-stream", 0, 10)
	if len(other) != 1 || other[0].Payload != "other stream payload" {
		t.Errorf("any-caller-stream replay = %+v, want the one appended record", other)
	}
	// The SQL-looking payload was stored as inert data: the table and every
	// row survive.
	if got := countTable(t, ctx, "outbox_events"); got != len(events) {
		t.Errorf("outbox_events rows = %d, want %d (payloads must be inert data)", got, len(events))
	}
	if got := countTable(t, ctx, "outbox_fixture_records"); got != len(events) {
		t.Errorf("fixture rows = %d, want %d", got, len(events))
	}
}

// outboxConcurrentFixtureAppenders proves concurrent fixture transactions
// appending to one stream allocate unique, contiguous, monotonic sequences on
// both backends (ADR-0017 section 7.1): on PostgreSQL the appenders serialize
// on the stream row lock, on SQLite on the database writer lock.
func outboxConcurrentFixtureAppenders(t *testing.T, ctx *Context) {
	fixture := newOutboxFixture(t, ctx)
	bg := context.Background()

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
			fixtureID := fmt.Sprintf("concurrent-%d", index)
			err := ctx.WithTx(bg, storage.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
				if err := mutateFixture(txCtx, ctx, tx, fixtureID, "concurrent"); err != nil {
					return err
				}
				sequence, err := fixture.appender.AppendTx(txCtx, tx, outbox.Event{
					StreamID: "shared-stream",
					Type:     "fixture.mutated",
					Payload:  fixtureID,
				})
				if err != nil {
					return err
				}
				sequences[index] = sequence
				return nil
			})
			errs[index] = err
		}(index)
	}
	close(start)
	wg.Wait()

	seen := make(map[int64]int, appenders)
	for index := 0; index < appenders; index++ {
		if errs[index] != nil {
			t.Fatalf("concurrent fixture append %d: %v", index, errs[index])
		}
		seen[sequences[index]]++
	}
	for sequence := int64(1); sequence <= appenders; sequence++ {
		if seen[sequence] != 1 {
			t.Errorf("sequence %d allocated %d times, want exactly 1 (allocation: %v)", sequence, seen[sequence], seen)
		}
	}
	if got := countTable(t, ctx, "outbox_fixture_records"); got != appenders {
		t.Errorf("fixture rows = %d, want %d", got, appenders)
	}
	records := readStream(t, fixture, "shared-stream", 0, outbox.MaxPageSize)
	if len(records) != appenders {
		t.Fatalf("durable records = %d, want %d", len(records), appenders)
	}
	for index, record := range records {
		if record.Sequence != int64(index+1) {
			t.Errorf("records[%d].Sequence = %d, want %d (ascending, gap-free)", index, record.Sequence, index+1)
		}
	}
}
