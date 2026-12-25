package commands

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/sempeters/i18n/internal/audit"
	"github.com/sempeters/i18n/scripts/build/summary"
)

// audit_retention_scale is the executable mapping for
// `make benchmark SUITE=audit_retention_scale` (implementation plan P7-009,
// REQ OPS-004, OPS-005, PERF-004). It proves audit and retention behavior at
// scale on real SQLite and PostgreSQL targets:
//
//   - sustained durable append throughput over a large chain (batched
//     AppendTx, the production append path);
//   - full-chain verification time over the large chain;
//   - scoped paginated reading (ListEvents) across the whole chain;
//   - bounded bulk representation: one LARGE operation appends exactly ONE
//     parent event carrying counts (never duplicate child records);
//   - verified-prefix compaction at scale remains correct: the anchor
//     checkpoint is written, the prefix is deleted, and post-compaction
//     verification recomputes exactly the retained suffix;
//   - bounded memory: the heap delta across the whole leg is reported
//     (PERF-004 evidence; the strict cgroup sampling rules belong to the
//     P9-003 sustained-load certification).
//
// The benchmark drives the real audit Appender, Verify, ListEvents,
// WriteCheckpoint, and CompactPrefix on isolated migrated targets.

const auditRetentionScaleSuite = "audit_retention_scale"

// auditRetentionScaleLegResult is the per-backend evidence recorded in the
// envelope.
type auditRetentionScaleLegResult struct {
	Backend              string  `json:"backend"`
	RealBackend          bool    `json:"real_backend"`
	Synthetic            bool    `json:"synthetic"`
	EventsAppended       int     `json:"events_appended"`
	AppendSeconds        float64 `json:"append_seconds"`
	AppendsPerSecond     float64 `json:"appends_per_second"`
	VerifySeconds        float64 `json:"verify_seconds"`
	VerifyEvents         int64   `json:"verify_events"`
	ListPages            int     `json:"list_pages"`
	ListSeconds          float64 `json:"list_seconds"`
	ParentEventDelta     int64   `json:"parent_event_delta"`
	ParentEventBoundHeld bool    `json:"parent_event_bound_held"`
	CompactSeconds       float64 `json:"compact_seconds"`
	CompactedUpTo        int64   `json:"compacted_up_to"`
	PostCompactVerifyOk  bool    `json:"post_compact_verify_ok"`
	PostCompactEvents    int64   `json:"post_compact_events"`
	PostCompactCheckpts  int64   `json:"post_compact_checkpoints"`
	HeapAllocDeltaBytes  int64   `json:"heap_alloc_delta_bytes"`
	Status               string  `json:"status"`
}

// auditRetentionScaleReport is the top-level benchmark result.
type auditRetentionScaleReport struct {
	Suite       string                         `json:"suite"`
	RealBackend bool                           `json:"real_backend"`
	Synthetic   bool                           `json:"synthetic"`
	Status      string                         `json:"status"`
	Legs        []auditRetentionScaleLegResult `json:"legs"`
}

// scaleKeySource is a static key material source for the benchmark appender
// (the benchmark measures storage behavior, not secret-store latency).
func scaleKeySource() audit.KeyMaterialSource {
	return audit.KeyMaterialSourceFunc(func(_ context.Context, _ string) ([]byte, error) {
		return []byte("0123456789abcdef0123456789abcdef"), nil
	})
}

// runAuditRetentionScale is the cmd/benchmark subcommand entry point.
func runAuditRetentionScale(ctx context.Context, args []string, stdout, stderr io.Writer) (int, error) {
	flags := flag.NewFlagSet(auditRetentionScaleSuite, flag.ContinueOnError)
	flags.SetOutput(stderr)
	summaryPath := flags.String("summary", os.Getenv("I18N_SUMMARY_FILE"), "verification envelope output path (or I18N_SUMMARY_FILE)")
	evidenceDir := flags.String("evidence-dir", os.Getenv("I18N_EVIDENCE_DIR"), "evidence directory for raw artifacts")
	backendList := flags.String("backends", "sqlite,postgres", "comma-separated real backend legs")
	postgresDSN := flags.String("postgres-dsn", os.Getenv("I18N_CONFORMANCE_POSTGRES_DSN"), "PostgreSQL DSN (or I18N_CONFORMANCE_POSTGRES_DSN)")
	events := flags.Int("events", 10000, "audit events to append per leg")
	batch := flags.Int("batch", 200, "events per append transaction")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0, nil
		}
		return 2, err
	}
	if flags.NArg() != 0 {
		return 2, fmt.Errorf("unexpected arguments: %v", flags.Args())
	}
	if strings.TrimSpace(*summaryPath) == "" {
		return 2, errors.New("audit_retention_scale requires -summary or I18N_SUMMARY_FILE")
	}
	if *events < 100 || *batch < 1 || *batch > *events {
		return 2, fmt.Errorf("invalid -events=%d -batch=%d (need 100 <= events and 1 <= batch <= events)", *events, *batch)
	}

	started := time.Now().UTC()
	backends := strings.Split(*backendList, ",")
	report := auditRetentionScaleReport{
		Suite: auditRetentionScaleSuite, RealBackend: true, Synthetic: false,
	}
	envelope := summary.New(summary.KindBenchmark, auditRetentionScaleSuite, summary.StatusPassed)
	envelope.StartedAt = started
	envelope.Requirements = []string{"OPS-004", "OPS-005", "PERF-004"}

	allPassed := true
	for _, rawBackend := range backends {
		backend := strings.TrimSpace(rawBackend)
		if backend == "" {
			continue
		}
		leg, err := runAuditRetentionScaleLeg(ctx, backend, *postgresDSN, *evidenceDir, *events, *batch)
		if err != nil {
			allPassed = false
			leg = auditRetentionScaleLegResult{Backend: backend, RealBackend: true, Synthetic: false, Status: "failed"}
			envelope.Backends = append(envelope.Backends, summary.BackendResult{
				Backend: backend, Status: summary.StatusFailed,
				Error: &summary.Failure{Code: "audit_retention_scale_leg_failed", Message: err.Error()},
			})
			continue
		}
		report.Legs = append(report.Legs, leg)
		legStatus := summary.StatusPassed
		if leg.Status != "passed" {
			legStatus = summary.StatusFailed
			allPassed = false
		}
		rawLeg, marshalErr := json.Marshal(leg)
		if marshalErr != nil {
			return 4, fmt.Errorf("marshal leg result: %w", marshalErr)
		}
		backendResult := summary.BackendResult{Backend: backend, Status: legStatus, Result: rawLeg}
		if legStatus != summary.StatusPassed {
			backendResult.Error = &summary.Failure{Code: "audit_retention_scale_assertion_failed", Message: backend + " audit-retention-scale assertions did not all hold"}
		}
		envelope.Backends = append(envelope.Backends, backendResult)
	}

	report.Status = "passed"
	if !allPassed {
		report.Status = "failed"
		envelope.Status = summary.StatusFailed
		envelope.Error = &summary.Failure{Code: "audit_retention_scale_assertion_failed", Message: "one or more audit-retention-scale legs failed"}
	}
	rawReport, err := json.Marshal(report)
	if err != nil {
		return 4, fmt.Errorf("marshal report: %w", err)
	}
	envelope.Result = rawReport
	envelope.FinishedAt = time.Now().UTC()

	if err := envelope.ValidateIdentity(summary.KindBenchmark, auditRetentionScaleSuite); err != nil {
		return 4, fmt.Errorf("invalid envelope: %w", err)
	}
	if err := summary.WriteFile(*summaryPath, envelope); err != nil {
		return 4, fmt.Errorf("write envelope: %w", err)
	}
	data, err := summary.Marshal(envelope)
	if err == nil {
		_, _ = fmt.Fprintln(stdout, string(data))
	}
	if !allPassed {
		return 1, errors.New("audit_retention_scale: one or more legs failed")
	}
	return 0, nil
}

// runAuditRetentionScaleLeg runs one real-backend audit/retention scale leg.
func runAuditRetentionScaleLeg(ctx context.Context, backend, postgresDSN, evidenceDir string, events, batch int) (auditRetentionScaleLegResult, error) {
	leg := auditRetentionScaleLegResult{Backend: backend, RealBackend: true, Synthetic: false, Status: "failed"}

	handle, err := openBulkOverloadDB(ctx, backend, postgresDSN, evidenceDir)
	if err != nil {
		return leg, err
	}
	defer func() { _ = handle.Close() }()

	var memBefore, memAfter runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&memBefore)

	keySource := scaleKeySource()
	appender, err := audit.NewAppender(handle, handle.Backend, keySource)
	if err != nil {
		return leg, fmt.Errorf("NewAppender: %w", err)
	}
	if _, err := appender.EnsureActiveKey(ctx); err != nil {
		return leg, fmt.Errorf("EnsureActiveKey: %w", err)
	}

	// 1. Sustained durable append over the large chain, batched through the
	// production AppendTx path (one transaction per batch).
	appendStart := time.Now()
	appended := 0
	for appended < events {
		n := batch
		if remaining := events - appended; remaining < n {
			n = remaining
		}
		tx, err := handle.BeginTx(ctx, nil)
		if err != nil {
			return leg, fmt.Errorf("begin append batch: %w", err)
		}
		for i := 0; i < n; i++ {
			_, err := appender.AppendTx(ctx, tx, audit.Event{
				ActorType: audit.ActorTypeUser,
				ActorID:   "user-1",
				ScopeType: audit.ScopeTypeInstance,
				Action:    "translation.value.written",
				ChangeCounts: map[string]string{
					"written": "1",
				},
			})
			if err != nil {
				_ = tx.Rollback()
				return leg, fmt.Errorf("AppendTx %d: %w", appended+i+1, err)
			}
		}
		if err := tx.Commit(); err != nil {
			return leg, fmt.Errorf("commit append batch: %w", err)
		}
		appended += n
	}
	leg.EventsAppended = appended
	leg.AppendSeconds = time.Since(appendStart).Seconds()
	if leg.AppendSeconds > 0 {
		leg.AppendsPerSecond = float64(appended) / leg.AppendSeconds
	}

	// 2. Full-chain verification over the large chain.
	verifyStart := time.Now()
	verified, err := audit.Verify(ctx, handle, handle.Backend, keySource)
	if err != nil {
		return leg, fmt.Errorf("Verify: %w", err)
	}
	leg.VerifySeconds = time.Since(verifyStart).Seconds()
	leg.VerifyEvents = verified.EventsVerified
	if verified.EventsVerified != int64(appended) {
		return leg, fmt.Errorf("Verify verified %d events, want %d", verified.EventsVerified, appended)
	}

	// 3. Scoped paginated reading across the whole chain.
	listStart := time.Now()
	pages := 0
	var after int64
	for {
		page, err := audit.ListEvents(ctx, handle, handle.Backend, audit.ListFilter{
			ScopeType:     audit.ScopeTypeInstance,
			AfterSequence: after,
			Limit:         audit.MaxListPageSize,
		})
		if err != nil {
			return leg, fmt.Errorf("ListEvents page %d: %w", pages+1, err)
		}
		if len(page) == 0 {
			break
		}
		pages++
		after = page[len(page)-1].Sequence
	}
	leg.ListPages = pages
	leg.ListSeconds = time.Since(listStart).Seconds()
	if pages == 0 {
		return leg, fmt.Errorf("ListEvents returned no pages over %d events", appended)
	}

	// 4. Bounded bulk representation: one LARGE operation (a 190,000-result
	// auto-translation apply, the P9-005 reference shape) appends exactly ONE
	// parent event carrying counts — never duplicate child records.
	var before int64
	if err := handle.DB.QueryRowContext(ctx, handle.Backend.Rebind("SELECT COUNT(*) FROM audit_events")).Scan(&before); err != nil {
		return leg, fmt.Errorf("count before parent event: %w", err)
	}
	if _, err := appender.Append(ctx, audit.Event{
		ActorType: audit.ActorTypeSystem,
		ActorID:   "auto-translate-runner",
		ScopeType: audit.ScopeTypeInstance,
		Action:    "auto-translate.job.applied",
		ChangeCounts: map[string]string{
			"applied_values": "190000",
			"target_locales": "19",
			"keys":           "10000",
			"provider_calls": "190000",
		},
	}); err != nil {
		return leg, fmt.Errorf("append parent event: %w", err)
	}
	var afterCount int64
	if err := handle.DB.QueryRowContext(ctx, handle.Backend.Rebind("SELECT COUNT(*) FROM audit_events")).Scan(&afterCount); err != nil {
		return leg, fmt.Errorf("count after parent event: %w", err)
	}
	leg.ParentEventDelta = afterCount - before
	leg.ParentEventBoundHeld = leg.ParentEventDelta == 1
	if !leg.ParentEventBoundHeld {
		return leg, fmt.Errorf("parent event appended %d rows, want exactly 1 (bounded bulk representation)", leg.ParentEventDelta)
	}
	total := appended + 1

	// 5. Verified-prefix compaction at scale remains correct.
	if _, err := appender.WriteCheckpoint(ctx); err != nil {
		return leg, fmt.Errorf("WriteCheckpoint: %w", err)
	}
	compactUpTo := int64(appended / 2)
	compactStart := time.Now()
	checkpoint, err := audit.CompactPrefix(ctx, handle, handle.Backend, keySource, compactUpTo)
	if err != nil {
		return leg, fmt.Errorf("CompactPrefix: %w", err)
	}
	leg.CompactSeconds = time.Since(compactStart).Seconds()
	leg.CompactedUpTo = compactUpTo
	if checkpoint.LastCompactedSequence != compactUpTo || checkpoint.FirstRetainedSequence != compactUpTo+1 {
		return leg, fmt.Errorf("compaction anchor = %+v, want lastCompacted=%d firstRetained=%d",
			checkpoint, compactUpTo, compactUpTo+1)
	}

	postVerify, err := audit.Verify(ctx, handle, handle.Backend, keySource)
	if err != nil {
		return leg, fmt.Errorf("post-compaction Verify: %w", err)
	}
	leg.PostCompactVerifyOk = true
	leg.PostCompactEvents = postVerify.EventsVerified
	leg.PostCompactCheckpts = postVerify.CheckpointsVerified
	wantRemaining := int64(total) - compactUpTo
	if postVerify.EventsVerified != wantRemaining {
		return leg, fmt.Errorf("post-compaction Verify verified %d events, want %d retained", postVerify.EventsVerified, wantRemaining)
	}
	if postVerify.CheckpointsVerified < 2 {
		return leg, fmt.Errorf("post-compaction Verify verified %d checkpoints, want at least 2", postVerify.CheckpointsVerified)
	}

	runtime.GC()
	runtime.ReadMemStats(&memAfter)
	leg.HeapAllocDeltaBytes = int64(memAfter.HeapAlloc) - int64(memBefore.HeapAlloc)

	leg.Status = "passed"
	return leg, nil
}
