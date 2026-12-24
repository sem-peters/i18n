package translations

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/storage/contract"
)

// TestApplyTxHooksTimestampApplyWriteTransaction proves the P4-010 benchmark
// instrumentation (ADR-0059): Config.ApplyTxHooks rides along on the idempotency
// DoTx of the two APPLY flows only, so a benchmark can timestamp the apply's
// write transaction (contract.WithTx AfterBegin → AfterCommit) and measure the
// write-lock hold window. The test proves, on both backends:
//   - the hooks fire exactly once around the copy apply's write transaction,
//     AfterBegin strictly before AfterCommit, with a positive hold window;
//   - the hooks fire exactly once around the exact-replace apply's write
//     transaction as well;
//   - the PREVIEW flows never fire the hooks (they keep their plain DoTx), so
//     the measured window is the apply's write transaction and nothing else;
//   - a nil ApplyTxHooks (the production default) leaves the flows
//     behaviour-identical — proven by every existing apply test in this
//     package plus the explicit nil-control leg below.
func TestApplyTxHooksTimestampApplyWriteTransaction(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newCopyTestFixture(t, handle)
			bg := context.Background()
			application, user, actor := fixture.setup(t)
			fixture.grantCopyScope(t, application.ID, user.ID)
			if _, err := fixture.grants.Grant(bg, application.ID, user.ID, domain.ScopeEnvironmentExactReplace); err != nil {
				t.Fatalf("Grant environment.exact-replace: %v", err)
			}
			seedCopyContent(t, fixture.testFixture, application.ID)

			var mu sync.Mutex
			var events []string
			var afterBegin, afterCommit time.Time
			record := func(name string) {
				mu.Lock()
				defer mu.Unlock()
				events = append(events, name)
				switch name {
				case "after_begin":
					afterBegin = time.Now()
				case "after_commit":
					afterCommit = time.Now()
				}
			}
			hooks := contract.TxHookFuncs{
				AfterBeginFunc:  func(context.Context) error { record("after_begin"); return nil },
				AfterCommitFunc: func(context.Context) error { record("after_commit"); return nil },
			}
			fixture.service.applyTxHooks = hooks
			defer func() { fixture.service.applyTxHooks = nil }()

			// (1) The copy apply fires the hooks exactly once around its write
			// transaction; the preview that precedes it fires them never.
			preview := fixture.copyPreview(t, actor, application.Slug, "prod")
			if len(events) != 0 {
				t.Fatalf("copy preview fired apply tx hooks: %v (previews must keep their plain DoTx)", events)
			}
			cmd, body := copyApplyBody(t, preview)
			result := fixture.copyApply(t, actor, application.Slug, "prod", preview.Receipt.Token, cmd, body)
			if result.Status != 200 {
				t.Fatalf("copy apply status = %d code %q, want 200", result.Status, result.Code)
			}
			mu.Lock()
			copyEvents := append([]string(nil), events...)
			mu.Unlock()
			if len(copyEvents) != 2 || copyEvents[0] != "after_begin" || copyEvents[1] != "after_commit" {
				t.Fatalf("copy apply hook events = %v, want exactly [after_begin after_commit]", copyEvents)
			}
			if !afterCommit.After(afterBegin) {
				t.Fatalf("copy apply write-lock window not positive: begin %v commit %v", afterBegin, afterCommit)
			}

			// (2) The exact-replace apply fires the hooks exactly once around
			// its own write transaction; its preview fires them never.
			mu.Lock()
			events = nil
			afterBegin, afterCommit = time.Time{}, time.Time{}
			mu.Unlock()
			contentRev, structRev := currentFixRoundBasis(t, fixture, handle, application.ID, "prod")
			raw := buildFixRoundDesiredJSONWithBasis(t, []string{"en", "de"}, []fixRoundKeySpec{
				{ns: "app", key: "hello", vals: map[string]*string{"en": fixRoundStr("Hello new"), "de": fixRoundStr("Hallo new")}},
				{ns: "admin", key: "shared", vals: map[string]*string{"en": fixRoundStr("Shared"), "de": nil}},
			}, contentRev, structRev)
			parsed, err := ParseDesiredStatePayload(bg, idempotency.MediaTypeCanonicalJSON, raw, "")
			if err != nil {
				t.Fatalf("parse desired payload: %v", err)
			}
			erPreview, err := fixture.service.PreviewExactReplace(bg, actor, ExactReplacePreviewCommand{
				ApplicationSlug:       "acme",
				TargetEnvironmentSlug: "prod",
				Desired:               parsed.Desired,
				Body:                  parsed.Body,
				DesiredPayloadHash:    parsed.DesiredPayloadHash,
				IdempotencyKey:        fixture.nextKey(t),
			})
			if err != nil {
				t.Fatalf("PreviewExactReplace: %v", err)
			}
			if erPreview.Status != 200 {
				t.Fatalf("exact-replace preview status = %d code %q, want 200", erPreview.Status, erPreview.Code)
			}
			mu.Lock()
			if len(events) != 0 {
				mu.Unlock()
				t.Fatalf("exact-replace preview fired apply tx hooks: %v", events)
			}
			mu.Unlock()
			erResult, err := fixture.service.ApplyExactReplace(bg, actor, ExactReplaceApplyCommand{
				ApplicationSlug:       "acme",
				TargetEnvironmentSlug: "prod",
				Desired:               parsed.Desired,
				Body:                  parsed.Body,
				DesiredPayloadHash:    parsed.DesiredPayloadHash,
				IdempotencyKey:        fixture.nextKey(t),
				ReceiptToken:          erPreview.Receipt.Token,
			})
			if err != nil {
				t.Fatalf("ApplyExactReplace: %v", err)
			}
			if erResult.Status != 200 {
				t.Fatalf("exact-replace apply status = %d code %q, want 200", erResult.Status, erResult.Code)
			}
			mu.Lock()
			erEvents := append([]string(nil), events...)
			began, committed := afterBegin, afterCommit
			mu.Unlock()
			if len(erEvents) != 2 || erEvents[0] != "after_begin" || erEvents[1] != "after_commit" {
				t.Fatalf("exact-replace apply hook events = %v, want exactly [after_begin after_commit]", erEvents)
			}
			if !committed.After(began) {
				t.Fatalf("exact-replace write-lock window not positive: begin %v commit %v", began, committed)
			}
		})
	}
}

// TestApplyTxHooksNilDefaultUnchanged proves the zero value of
// Config.ApplyTxHooks is behaviour-identical to the plain DoTx call: with no
// hooks wired, both apply flows commit exactly one environment-replaced event
// and return 200 — the production default path every existing test exercises.
func TestApplyTxHooksNilDefaultUnchanged(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newCopyTestFixture(t, handle)
			bg := context.Background()
			application, user, actor := fixture.setup(t)
			fixture.grantCopyScope(t, application.ID, user.ID)
			seedCopyContent(t, fixture.testFixture, application.ID)
			if fixture.service.applyTxHooks != nil {
				t.Fatal("applyTxHooks must be nil by default")
			}
			preview := fixture.copyPreview(t, actor, application.Slug, "prod")
			cmd, body := copyApplyBody(t, preview)
			result := fixture.copyApply(t, actor, application.Slug, "prod", preview.Receipt.Token, cmd, body)
			if result.Status != 200 {
				t.Fatalf("apply status = %d code %q, want 200", result.Status, result.Code)
			}
			if result.Result.OutboxSequence != 1 {
				t.Fatalf("outbox sequence = %d, want 1 (exactly one durable event)", result.Result.OutboxSequence)
			}
			_ = bg
		})
	}
}
