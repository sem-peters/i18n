package reference

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/sempeters/i18n/benchmark/runner"
	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/translations"
)

// runState carries one run's prepared input and measured evidence between the
// adapter methods the runner calls in sequence.
type runState struct {
	fixture      *Fixture
	previewToken string
	copyCommand  translations.CopyApplyCommand
	copyBody     idempotency.Body
	exactCommand translations.ExactReplaceApplyCommand
	expectedHash ContentHash
	stagedValues int64
	prepareNote  string

	// measured during Apply
	wallNanos      int64
	lockBegin      time.Time
	lockCommit     time.Time
	tempPeakBytes  int64
	tempDiskBytes  int64
	applyStatus    int
	applyCode      string
	applyNoop      bool
	outboxSequence int64

	// measured during Compact
	postCompactHash ContentHash
	postCompactOK   bool
}

// Adapter implements runner.LargeOperationAdapter over the REAL product apply
// flows. Each run restores the pristine snapshot, rebuilds the service stack on
// the restored working handle, issues a fresh preview receipt, applies through
// the real P4-006/P4-007 flow with fresh ULID idempotency keys, and measures
// honestly.
type Adapter struct {
	op       runner.LargeOperation
	leg      *LegContext
	profile  ProfileIdentity
	evidence DatasetEvidence

	mu          sync.Mutex
	runs        map[int]*runState
	freshHashes map[string]ContentHash
}

// LegContext carries the leg-wide dependencies the adapter needs.
type LegContext struct {
	Ops         BackendOps
	CatalogPath string
	TargetSlug  string
	SourceSlug  string
	Hooks       *lockHooks
	TempDirScan string // directory scanned for temporary files during apply
	Shape       LegShape
	payloads    *payloadCache
}

// lockHooks captures the apply write-transaction window via the additive
// translations ApplyTxHooks instrumentation (P4-010, ADR-0059).
type lockHooks struct {
	mu     sync.Mutex
	began  time.Time
	commit time.Time
	fires  int
}

// TxHooks returns the contract.TxHooks wiring for one apply.
func (h *lockHooks) TxHooks() contract.TxHooks {
	return contract.TxHookFuncs{
		AfterBeginFunc: func(context.Context) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.began = time.Now()
			h.fires++
			return nil
		},
		AfterCommitFunc: func(context.Context) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.commit = time.Now()
			return nil
		},
	}
}

// reset clears the captured window before one apply.
func (h *lockHooks) reset() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.began = time.Time{}
	h.commit = time.Time{}
	h.fires = 0
}

// window returns the captured begin→commit hold window.
func (h *lockHooks) window() (time.Duration, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.began.IsZero() || h.commit.IsZero() {
		return 0, h.fires
	}
	return h.commit.Sub(h.began), h.fires
}

// NewAdapter creates the product adapter for one operation of one leg.
func NewAdapter(op runner.LargeOperation, leg *LegContext, profile ProfileIdentity, evidence DatasetEvidence) *Adapter {
	return &Adapter{
		op:       op,
		leg:      leg,
		profile:  profile,
		evidence: evidence,
		runs:     make(map[int]*runState),
	}
}

// RequestFactory implements runner.LargeOperationRequestFactory with fresh
// real ULIDs per run.
type RequestFactory struct {
	Adapter  *Adapter
	ULIDs    *ULIDGenerator
	Identity runner.Identity
}

// NewLargeOperationRequest implements runner.LargeOperationRequestFactory.
func (f *RequestFactory) NewLargeOperationRequest(ctx context.Context, operation runner.LargeOperation, run int) (runner.LargeOperationRequest, error) {
	key, err := f.ULIDs.NewULIDString()
	if err != nil {
		return runner.LargeOperationRequest{}, err
	}
	target := f.Adapter.leg.TargetSlug
	return runner.LargeOperationRequest{
		Operation:      operation,
		Run:            run,
		Application:    f.Adapter.leg.Shape.AppSlug,
		Environment:    target,
		ExpectedValues: f.Adapter.leg.Shape.ValueCount,
		IdempotencyKey: key,
		Dataset:        f.Identity.Dataset,
	}, nil
}

// PrepareRun restores the pristine snapshot, rebuilds the service stack on the
// restored working handle, and stages the operation input through the real
// preview flow (fresh receipt, fresh ULID).
func (a *Adapter) PrepareRun(ctx context.Context, request runner.LargeOperationRequest) (runner.LargeOperationPrepareEvidence, error) {
	started := time.Now()
	evidence := runner.LargeOperationPrepareEvidence{StartedAt: started}
	state := &runState{}
	a.mu.Lock()
	a.runs[request.Run] = state
	a.mu.Unlock()

	if err := a.leg.Ops.Restore(ctx); err != nil {
		return evidence, fmt.Errorf("reference: restore run %d: %w", request.Run, err)
	}
	handle, err := a.leg.Ops.OpenWork(ctx)
	if err != nil {
		return evidence, err
	}
	fixture, err := NewFixture(handle, FixtureOptions{
		LanguageCatalogPath: a.leg.CatalogPath,
		ApplyTxHooks:        a.leg.Hooks.TxHooks(),
	})
	if err != nil {
		return evidence, err
	}
	if err := fixture.BindExisting(ctx, a.leg.Shape.AppSlug); err != nil {
		return evidence, err
	}
	state.fixture = fixture

	// Verify the restored initial state independently: the target environment
	// must be empty and the source environment must match the generated
	// reference content exactly.
	targetHash, err := HashStoredEnvironment(ctx, fixture.Translations, fixture.Application.ID, a.leg.TargetSlug)
	if err != nil {
		return evidence, err
	}
	if targetHash.KeyCount != 0 || targetHash.ValueCount != 0 {
		return evidence, fmt.Errorf("reference: restored target environment is not empty (keys=%d values=%d)", targetHash.KeyCount, targetHash.ValueCount)
	}
	var sourceHash ContentHash
	if a.op == runner.LargeOperationCopy {
		sourceHash, err = HashStoredEnvironment(ctx, fixture.Translations, fixture.Application.ID, a.leg.SourceSlug)
		if err != nil {
			return evidence, err
		}
		expectedSource, err := HashGeneratedEnvironment(ctx, a.leg.Shape.Generator, a.leg.Shape.AppIndex, a.leg.Shape.SourceEnvIndex)
		if err != nil {
			return evidence, err
		}
		if !sourceHash.Equal(expectedSource) {
			return evidence, fmt.Errorf("reference: restored source environment does not match the generated reference content")
		}
	}

	switch a.op {
	case runner.LargeOperationCopy:
		key, err := fixture.ULIDs.NewULIDString()
		if err != nil {
			return evidence, err
		}
		preview, err := fixture.Service.PreviewPreviousCopy(ctx, fixture.Actor, translations.CopyPreviewCommand{
			ApplicationSlug:       a.leg.Shape.AppSlug,
			TargetEnvironmentSlug: a.leg.TargetSlug,
			IdempotencyKey:        key,
		})
		if err != nil {
			return evidence, fmt.Errorf("reference: copy preview: %w", err)
		}
		if preview.Status != 200 {
			return evidence, fmt.Errorf("reference: copy preview status %d code %q", preview.Status, preview.Code)
		}
		plan := preview.Plan
		state.previewToken = preview.Receipt.Token
		state.copyCommand = translations.CopyApplyCommand{
			ApplicationSlug:       a.leg.Shape.AppSlug,
			TargetEnvironmentSlug: a.leg.TargetSlug,
			SourceContentRevision: plan.SourceVector.ContentRevision,
			TargetContentRevision: plan.TargetVector.ContentRevision,
			StructureRevision:     plan.TargetVector.StructureRevision,
			ChangeSetHash:         plan.ChangeSetHash,
		}
		state.copyBody, err = copyApplyBody(plan)
		if err != nil {
			return evidence, err
		}
		state.stagedValues = int64(plan.ChangeCounts.CreatedValues + plan.ChangeCounts.ModifiedValues + plan.ChangeCounts.DeletedValues)
		state.expectedHash, err = HashGeneratedEnvironment(ctx, a.leg.Shape.Generator, a.leg.Shape.AppIndex, a.leg.Shape.SourceEnvIndex)
		if err != nil {
			return evidence, err
		}
		state.prepareNote = fmt.Sprintf("copy preview issued receipt binding source=%s target=%s changeset=%s staged created=%d modified=%d deleted=%d values",
			plan.SourceEnvironment, plan.TargetEnvironment, plan.ChangeSetHash,
			plan.ChangeCounts.CreatedValues, plan.ChangeCounts.ModifiedValues, plan.ChangeCounts.DeletedValues)

	case runner.LargeOperationExactReplace:
		parsed, _, err := a.leg.payloads.desiredPayload(ctx, fixture, a.profile, a.leg.TargetSlug)
		if err != nil {
			return evidence, err
		}
		key, err := fixture.ULIDs.NewULIDString()
		if err != nil {
			return evidence, err
		}
		preview, err := fixture.Service.PreviewExactReplace(ctx, fixture.Actor, translations.ExactReplacePreviewCommand{
			ApplicationSlug:       a.leg.Shape.AppSlug,
			TargetEnvironmentSlug: a.leg.TargetSlug,
			Desired:               parsed.Desired,
			Body:                  parsed.Body,
			DesiredPayloadHash:    parsed.DesiredPayloadHash,
			IdempotencyKey:        key,
		})
		if err != nil {
			return evidence, fmt.Errorf("reference: exact-replace preview: %w", err)
		}
		if preview.Status != 200 {
			return evidence, fmt.Errorf("reference: exact-replace preview status %d code %q", preview.Status, preview.Code)
		}
		state.previewToken = preview.Receipt.Token
		state.exactCommand = translations.ExactReplaceApplyCommand{
			ApplicationSlug:       a.leg.Shape.AppSlug,
			TargetEnvironmentSlug: a.leg.TargetSlug,
			Desired:               parsed.Desired,
			Body:                  parsed.Body,
			DesiredPayloadHash:    parsed.DesiredPayloadHash,
		}
		plan := preview.Plan
		state.stagedValues = int64(plan.Diff.Result.CreatedValues + plan.Diff.Result.ModifiedValues + plan.Diff.Result.DeletedValues)
		state.expectedHash, err = HashGeneratedEnvironment(ctx, a.leg.Shape.Generator, a.leg.Shape.AppIndex, a.leg.Shape.TargetEnvIndex)
		if err != nil {
			return evidence, err
		}
		state.prepareNote = fmt.Sprintf("exact-replace preview issued receipt binding target=%s desiredPayloadHash=%s changeset=%s staged created=%d modified=%d deleted=%d values",
			a.leg.TargetSlug, parsed.DesiredPayloadHash, plan.Diff.ChangeSetHash,
			plan.Diff.Result.CreatedValues, plan.Diff.Result.ModifiedValues, plan.Diff.Result.DeletedValues)

	default:
		return evidence, fmt.Errorf("reference: unsupported operation %q", a.op)
	}

	if state.stagedValues != a.leg.Shape.ValueCount {
		return evidence, fmt.Errorf("reference: staged value count %d, want %d (the operation scope)", state.stagedValues, a.leg.Shape.ValueCount)
	}

	evidence.InitialStateRestored = true
	evidence.OperationInputStaged = true
	evidence.StagedValueCount = state.stagedValues
	evidence.Evidence = "snapshot restore verified by independent reads (target empty; source matches the generated reference content for copy) + real preview flow issued a fresh receipt binding the staged " + fmt.Sprintf("%d", state.stagedValues) + "-value operation input; " + state.prepareNote
	evidence.EndedAt = time.Now()
	return evidence, nil
}

// copyApplyBody builds the canonical copy-apply-v1 body representation of one
// plan (the same document the HTTP layer strict-decodes and hashes).
func copyApplyBody(plan translations.CopyPlan) (idempotency.Body, error) {
	raw, err := canonical.Marshal(canonical.Object{
		"schemaVersion":         1,
		"kind":                  "copy-apply",
		"sourceContentRevision": plan.SourceVector.ContentRevision,
		"targetContentRevision": plan.TargetVector.ContentRevision,
		"structureRevision":     plan.TargetVector.StructureRevision,
		"changeSetHash":         plan.ChangeSetHash,
	})
	if err != nil {
		return idempotency.Body{}, fmt.Errorf("reference: marshal copy-apply body: %w", err)
	}
	payloadSHA256, err := idempotency.HashCanonicalJSONBody(raw)
	if err != nil {
		return idempotency.Body{}, err
	}
	return idempotency.Body{
		MediaType:     idempotency.MediaTypeCanonicalJSON,
		SchemaVersion: 1,
		PayloadSHA256: payloadSHA256,
	}, nil
}

// Apply executes the real apply flow with a fresh ULID idempotency key and
// measures the apply wall, the write-lock hold window (via the ApplyTxHooks
// instrumentation), and the temporary-storage peak.
func (a *Adapter) Apply(ctx context.Context, request runner.LargeOperationRequest) (runner.LargeOperationApplyResult, error) {
	a.mu.Lock()
	state := a.runs[request.Run]
	a.mu.Unlock()
	if state == nil || state.fixture == nil {
		return runner.LargeOperationApplyResult{}, fmt.Errorf("reference: run %d not prepared", request.Run)
	}
	fixture := state.fixture
	result := runner.LargeOperationApplyResult{StartedAt: time.Now()}

	// Temporary-storage sampling: peak heap growth during the apply window
	// (the in-memory staged mirror materialization, ADR-0055 §16) plus a scan
	// of the leg directory for temporary files created by the apply.
	stopSampler := make(chan struct{})
	var samplerWG sync.WaitGroup
	var peakMu sync.Mutex
	var peakHeap uint64
	baseline := heapAlloc()
	samplerWG.Add(1)
	go func() {
		defer samplerWG.Done()
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopSampler:
				return
			case <-ticker.C:
				if current := heapAlloc(); current > peakHeap {
					peakMu.Lock()
					peakHeap = current
					peakMu.Unlock()
				}
			}
		}
	}()
	diskBefore := scanDirBytes(a.leg.TempDirScan)

	a.leg.Hooks.reset()
	wallStart := time.Now()
	var status int
	var code string
	var noop bool
	var outboxSeq int64
	var applyErr error

	switch a.op {
	case runner.LargeOperationCopy:
		cmd := state.copyCommand
		key, err := fixture.ULIDs.NewULIDString()
		if err != nil {
			applyErr = err
			break
		}
		cmd.IdempotencyKey = key
		cmd.ReceiptToken = state.previewToken
		cmd.Body = state.copyBody
		applyResult, err := fixture.Service.ApplyPreviousCopy(ctx, fixture.Actor, cmd)
		if err != nil {
			applyErr = err
			break
		}
		status, code = applyResult.Status, applyResult.Code
		noop = applyResult.Result.Noop
		outboxSeq = applyResult.Result.OutboxSequence

	case runner.LargeOperationExactReplace:
		cmd := state.exactCommand
		key, err := fixture.ULIDs.NewULIDString()
		if err != nil {
			applyErr = err
			break
		}
		cmd.IdempotencyKey = key
		cmd.ReceiptToken = state.previewToken
		applyResult, err := fixture.Service.ApplyExactReplace(ctx, fixture.Actor, cmd)
		if err != nil {
			applyErr = err
			break
		}
		status, code = applyResult.Status, applyResult.Code
		noop = applyResult.Result.Noop
		outboxSeq = applyResult.Result.OutboxSequence
	}
	wallEnd := time.Now()
	close(stopSampler)
	samplerWG.Wait()
	diskAfter := scanDirBytes(a.leg.TempDirScan)

	state.wallNanos = wallEnd.Sub(wallStart).Nanoseconds()
	state.applyStatus = status
	state.applyCode = code
	state.applyNoop = noop
	state.outboxSequence = outboxSeq
	lockWindow, fires := a.leg.Hooks.window()
	peakMu.Lock()
	peak := peakHeap
	peakMu.Unlock()
	var tempPeak int64
	if peak > baseline {
		tempPeak = int64(peak - baseline)
	}
	state.tempPeakBytes = tempPeak
	if diskAfter > diskBefore {
		state.tempDiskBytes = diskAfter - diskBefore
	}

	result.StartedAt = wallStart
	result.EndedAt = wallEnd
	if applyErr != nil {
		return result, applyErr
	}
	if status != 200 {
		return result, fmt.Errorf("reference: apply status %d code %q", status, code)
	}
	if fires != 1 {
		return result, fmt.Errorf("reference: apply tx hooks fired %d times, want exactly 1 (the apply write transaction)", fires)
	}
	if lockWindow <= 0 {
		return result, fmt.Errorf("reference: write-lock window not positive")
	}
	wall := state.wallNanos
	lock := lockWindow.Nanoseconds()
	temp := state.tempPeakBytes + state.tempDiskBytes
	result.Committed = true
	result.ApplyWallNanos = &wall
	result.ApplyWallBasis = "service apply call wall (the ApplyPreviousCopy/ApplyExactReplace service call: phase-A metadata read + phase-B one-snapshot read + O(K×L) compute outside any lock + phase-C write transaction); the preview receipt was issued in prepare, outside this window"
	result.WriteLockNanos = &lock
	result.WriteLockBasis = "contract.WithTx AfterBegin→AfterCommit timestamps of the apply's idempotency DoTx write transaction, captured via the additive translations.Config.ApplyTxHooks instrumentation (P4-010, ADR-0059); on SQLite BEGIN IMMEDIATE holds the database write lock for exactly this window; on PostgreSQL no database-wide write lock exists, so the window is the write transaction hold time including the application revision-row lock"
	result.TemporaryStoragePeakBytes = &temp
	result.TemporaryStorageBasis = fmt.Sprintf("peak process heap growth during the apply window (1ms runtime.MemStats HeapAlloc sampling, baseline-subtracted: %d bytes) — the in-memory staged mirror change-set materialization (ADR-0055 §16) — plus temporary files created under the leg directory during the apply (%d bytes)", state.tempPeakBytes, state.tempDiskBytes)
	return result, nil
}

// heapAlloc returns the current heap allocation in bytes.
func heapAlloc() uint64 {
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	return mem.HeapAlloc
}

// scanDirBytes returns the total bytes of regular files under dir.
func scanDirBytes(dir string) int64 {
	var total int64
	_ = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total
}

// VerifyAtomicity proves post-apply equality by independent reads: the target
// environment's complete content, read back through the store, must hash
// byte-exact equal to the expected generated state.
func (a *Adapter) VerifyAtomicity(ctx context.Context, request runner.LargeOperationRequest) (runner.AtomicityEvidence, error) {
	a.mu.Lock()
	state := a.runs[request.Run]
	a.mu.Unlock()
	if state == nil || state.fixture == nil {
		return runner.AtomicityEvidence{}, fmt.Errorf("reference: run %d not prepared", request.Run)
	}
	observed, err := HashStoredEnvironment(ctx, state.fixture.Translations, state.fixture.Application.ID, a.leg.TargetSlug)
	if err != nil {
		return runner.AtomicityEvidence{}, err
	}
	verified := observed.Equal(state.expectedHash)
	method := fmt.Sprintf("independent post-apply store reads (ListSnapshotKeys + ListSnapshotValues over target environment %q) hashed with the same sorted-tuple SHA-256 as the generated expected state; observed keys=%d/%s values=%d/%s expected keys=%d/%s values=%d/%s",
		a.leg.TargetSlug,
		observed.KeyCount, observed.KeysHash, observed.ValueCount, observed.ValuesHash,
		state.expectedHash.KeyCount, state.expectedHash.KeysHash, state.expectedHash.ValueCount, state.expectedHash.ValuesHash)
	if !verified {
		return runner.AtomicityEvidence{Verified: false, Method: method}, fmt.Errorf("reference: post-apply target content does not equal the expected state")
	}
	return runner.AtomicityEvidence{Verified: true, Method: method}, nil
}

// DurablePostCommitEventCount reads the outbox stream after the apply returned
// and counts the durable environment-replaced events of this run.
func (a *Adapter) DurablePostCommitEventCount(ctx context.Context, request runner.LargeOperationRequest) (runner.EventEvidence, error) {
	a.mu.Lock()
	state := a.runs[request.Run]
	a.mu.Unlock()
	if state == nil || state.fixture == nil {
		return runner.EventEvidence{}, fmt.Errorf("reference: run %d not prepared", request.Run)
	}
	records, err := state.fixture.OutboxRead.ReadStream(ctx, a.leg.Shape.AppSlug, 0, 1000)
	if err != nil {
		return runner.EventEvidence{}, fmt.Errorf("reference: read outbox stream: %w", err)
	}
	var count int64
	for _, record := range records {
		if record.Type == translations.EventTypeEnvironmentReplaced {
			count++
		}
	}
	method := fmt.Sprintf("outbox reader ReadStream(stream=%q, after=0) after the apply returned: %d durable environment-replaced event(s) committed in the apply transaction (apply outbox sequence %d)",
		a.leg.Shape.AppSlug, count, state.outboxSequence)
	return runner.EventEvidence{
		Count:      count,
		Durable:    true,
		PostCommit: true,
		Method:     method,
	}, nil
}

// Compact runs the backend compaction procedure over the quiesced working
// database, then re-verifies the post-compaction content by independent reads
// (compaction must never change content).
func (a *Adapter) Compact(ctx context.Context, request runner.LargeOperationRequest) (runner.CompactionEvidence, error) {
	a.mu.Lock()
	state := a.runs[request.Run]
	a.mu.Unlock()
	if state == nil || state.fixture == nil {
		return runner.CompactionEvidence{}, fmt.Errorf("reference: run %d not prepared", request.Run)
	}
	size, procedure, err := a.leg.Ops.Compact(ctx)
	if err != nil {
		return runner.CompactionEvidence{}, err
	}
	// Post-compaction content re-verification by independent reads.
	handle, err := a.leg.Ops.OpenWork(ctx)
	if err != nil {
		return runner.CompactionEvidence{}, err
	}
	fixture, err := NewFixture(handle, FixtureOptions{LanguageCatalogPath: a.leg.CatalogPath})
	if err != nil {
		return runner.CompactionEvidence{}, err
	}
	if err := fixture.BindExisting(ctx, a.leg.Shape.AppSlug); err != nil {
		_ = a.leg.Ops.CloseWork(context.Background())
		return runner.CompactionEvidence{}, err
	}
	observed, err := HashStoredEnvironment(ctx, fixture.Translations, fixture.Application.ID, a.leg.TargetSlug)
	if err != nil {
		_ = a.leg.Ops.CloseWork(context.Background())
		return runner.CompactionEvidence{}, err
	}
	state.postCompactHash = observed
	state.postCompactOK = observed.Equal(state.expectedHash)
	if err := a.leg.Ops.CloseWork(ctx); err != nil {
		return runner.CompactionEvidence{}, err
	}
	if !state.postCompactOK {
		return runner.CompactionEvidence{}, fmt.Errorf("reference: post-compaction content changed (compaction must never change content)")
	}
	return runner.CompactionEvidence{
		Completed:                       true,
		Procedure:                       procedure + "; post-compaction content re-verified by independent reads (unchanged)",
		PostCompactionDatabaseSizeBytes: &size,
	}, nil
}

// FreshDesiredStateDatabaseSize returns the current size of the equivalent
// freshly loaded desired-state database built once per leg, after verifying
// its logical content against the generated desired state by independent
// reads of both environments (ADR-0059 D-05: the size is re-measured at check
// time each run; postgres statistics drift is published, not failed on).
func (a *Adapter) FreshDesiredStateDatabaseSize(ctx context.Context, request runner.LargeOperationRequest) (runner.DatabaseSizeEvidence, error) {
	size, method, err := a.leg.Ops.FreshSize(ctx)
	if err != nil {
		return runner.DatabaseSizeEvidence{}, err
	}
	expected, err := a.freshExpectedHashes(ctx)
	if err != nil {
		return runner.DatabaseSizeEvidence{}, err
	}
	handle, err := a.leg.Ops.OpenFresh(ctx)
	if err != nil {
		return runner.DatabaseSizeEvidence{}, err
	}
	defer func() { _ = a.leg.Ops.CloseFresh(context.Background()) }()
	fixture, err := NewFixture(handle, FixtureOptions{LanguageCatalogPath: a.leg.CatalogPath})
	if err != nil {
		return runner.DatabaseSizeEvidence{}, err
	}
	if err := fixture.BindExisting(ctx, a.leg.Shape.AppSlug); err != nil {
		return runner.DatabaseSizeEvidence{}, err
	}
	for _, envSlug := range []string{a.leg.Shape.SourceSlug, a.leg.Shape.TargetSlug} {
		want, ok := expected[envSlug]
		if !ok {
			return runner.DatabaseSizeEvidence{}, fmt.Errorf("reference: no expected hash for fresh environment %q", envSlug)
		}
		observed, err := HashStoredEnvironment(ctx, fixture.Translations, fixture.Application.ID, envSlug)
		if err != nil {
			return runner.DatabaseSizeEvidence{}, err
		}
		if !observed.Equal(want) {
			return runner.DatabaseSizeEvidence{}, fmt.Errorf("reference: fresh database content changed since build (environment %q hash mismatch: keys %d/%d values %d/%d)",
				envSlug, observed.KeyCount, want.KeyCount, observed.ValueCount, want.ValueCount)
		}
	}
	return runner.DatabaseSizeEvidence{
		FreshlyLoaded:        true,
		DesiredStateVerified: true,
		SizeBytes:            &size,
		Method: method + "; per-run logical verification: both fresh environments (" +
			a.leg.Shape.SourceSlug + ", " + a.leg.Shape.TargetSlug + ") hash-identical to the generated desired state by independent reads",
	}, nil
}

// freshExpectedHashes returns the generated expected content hashes of the
// fresh desired-state database's two environments, computed once per leg and
// cached: the source environment always carries its generated content; the
// target environment carries the source content for a copy (the post-mirror
// state) or its own generated content for an exact replace.
func (a *Adapter) freshExpectedHashes(ctx context.Context) (map[string]ContentHash, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.freshHashes != nil {
		return a.freshHashes, nil
	}
	source, err := HashGeneratedEnvironment(ctx, a.leg.Shape.Generator, a.leg.Shape.AppIndex, a.leg.Shape.SourceEnvIndex)
	if err != nil {
		return nil, err
	}
	targetContentIndex := a.leg.Shape.TargetEnvIndex
	if a.op == runner.LargeOperationCopy {
		targetContentIndex = a.leg.Shape.SourceEnvIndex
	}
	target := source
	if targetContentIndex != a.leg.Shape.SourceEnvIndex {
		var err error
		target, err = HashGeneratedEnvironment(ctx, a.leg.Shape.Generator, a.leg.Shape.AppIndex, targetContentIndex)
		if err != nil {
			return nil, err
		}
	}
	a.freshHashes = map[string]ContentHash{
		a.leg.Shape.SourceSlug: source,
		a.leg.Shape.TargetSlug: target,
	}
	return a.freshHashes, nil
}
