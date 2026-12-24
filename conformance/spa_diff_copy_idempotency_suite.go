package conformance

import (
	"fmt"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/idempotency"
)

// spa_diff_copy_idempotency_suite.go implements the P4-008 SPA review
// idempotency verification (implementation plan P4-008, REQ API-008,
// CLT-003, CLT-006, DFF-004): the production SPA in real Chromium applies
// receipt-bound review sessions with ULID idempotency keys and handles the
// API-008 replay, payload-mismatch 409, key-expiry 410, and receipt-expiry
// responses accessibly — with no duplicate or silently re-executed applies.
//
// Wire-condition injection is deliberate (ADR-0041, extended by ADR-0057):
// the server-side replay/409/410 semantics are proven by the P4-003..P4-007
// conformance suites; these cases prove the SPA side — key generation,
// retention across an unknown-outcome retry, double-submit prevention, and
// accessible handling of each response class. Playwright interception
// supplies the exact wire conditions (a response lost after commit, a reused
// key, an expired key).
//
// The case names match the registered e2e policy for
// "spa_diff_copy_idempotency" (scripts/build/summary/policy.go) exactly.

// SPADiffCopyIdempotencySuite is the executable mapping for `make e2e
// SUITE=spa_diff_copy_idempotency`.
func SPADiffCopyIdempotencySuite() Suite {
	return Suite{
		Name: "spa_diff_copy_idempotency",
		Cases: []Case{
			{Name: "apply_replay_original_result", Requirements: []string{"API-008", "CLT-003", "DFF-004"}, Run: spaApplyReplayOriginalResult},
			{Name: "payload_mismatch_409", Requirements: []string{"API-008", "CLT-006"}, Run: spaApplyPayloadMismatch409},
			{Name: "expired_key_410_recovery", Requirements: []string{"API-008", "CLT-006"}, Run: spaExpiredKey410Recovery},
			{Name: "receipt_expiry_recovery", Requirements: []string{"API-008", "DFF-004", "CLT-006"}, Run: spaReceiptExpiryRecovery},
			{Name: "double_submit_prevention", Requirements: []string{"API-008", "CLT-003"}, Run: spaDoubleSubmitPrevention},
		},
	}
}

// spaApplyReplayOriginalResult proves API-008 replay handling through the
// SPA review apply: the first apply commits but its response is lost (the
// driver aborts the intercepted response after route.fetch), the SPA retains
// the exact key and payload and offers Retry, and the retry — byte-identical
// — replays the recorded result instead of duplicating the apply. The
// applied notice shows the replayed original result, and the stored state
// reflects exactly ONE execution.
func spaApplyReplayOriginalResult(t *testing.T, ctx *Context) {
	env := setupSPAReviewCase(t, ctx)
	env.putValue(t, ctx, "dev", "app", "greeting", "en", "Hello")

	config := env.baseConfig()
	config["source"] = "dev"
	result, err := env.driver.run(spaCaseContext(t), t, "apply_replay_original_result", env.server.URL, config, nil)
	if err != nil {
		t.Fatalf("apply_replay_original_result driver: %v", err)
	}
	requireSPAChecks(t, result,
		"focus_after_login",
		"axe_login_form",
		"no_focus_hijack_on_load",
		"skip_link_first_tab",
		"review_workspace_shown",
		"retry_offered_after_network_failure",
		"retry_alert_focused",
		"replayed_notice_shown",
		"replayed_original_result_shown",
		"same_key_retried",
		"same_payload_retried",
		"axe_review_result",
	)

	// No re-execution: exactly one apply landed (prod mirrors dev once).
	value, version, found := env.getValue(t, "prod", "app", "greeting", "en")
	if !found || value != "Hello" {
		t.Errorf("prod greeting/en = %q (found %t), want Hello", value, found)
	}
	if version != 1 {
		t.Errorf("prod greeting/en version = %d, want 1 (the replay must not re-execute the apply)", version)
	}
}

// spaApplyPayloadMismatch409 proves API-008 payload-mismatch handling through
// the SPA review apply: a first apply records key K; a fresh review then
// issues a new session whose apply carries K rewritten onto the wire with
// DIFFERENT payload bytes (the driver rewrites the header, simulating a
// stale-key client bug) — the server answers 409
// idempotency_payload_mismatch and the SPA displays the mismatch accessibly
// with the fresh-review resolution. The mismatched apply never lands.
func spaApplyPayloadMismatch409(t *testing.T, ctx *Context) {
	env := setupSPAReviewCase(t, ctx)
	env.putValue(t, ctx, "dev", "app", "greeting", "en", "Hello")

	config := env.baseConfig()
	config["source"] = "dev"
	result, err := env.driver.run(spaCaseContext(t), t, "payload_mismatch_409", env.server.URL, config, nil)
	if err != nil {
		t.Fatalf("payload_mismatch_409 driver: %v", err)
	}
	requireSPAChecks(t, result,
		"focus_after_login",
		"axe_login_form",
		"no_focus_hijack_on_load",
		"skip_link_first_tab",
		"review_workspace_shown",
		"first_apply_recorded",
		"mismatch_alert_shown",
		"mismatch_alert_focused",
		"mismatch_text_not_color_only",
		"fresh_review_offered",
		"axe_mismatch_alert",
	)

	// The mismatched apply was rejected: prod holds exactly the first
	// apply's mirror (one write per cell, no second apply).
	value, version, found := env.getValue(t, "prod", "app", "greeting", "en")
	if !found || value != "Hello" {
		t.Errorf("prod greeting/en = %q (found %t), want Hello", value, found)
	}
	if version != 1 {
		t.Errorf("prod greeting/en version = %d, want 1 (the payload-mismatched apply must not land)", version)
	}
}

// spaExpiredKey410Recovery proves the API-008 retention-expiry boundary
// through the SPA review apply in two driver phases. Phase 1 applies once
// and captures the SPA-generated ULID key; the case advances the leg's
// manual clock to the key's exact retention expiry (derived from the ULID
// timestamp and the real idempotency policy, as in the P2-010 suite). Phase
// 2 — a fresh browser and a fresh session at the advanced clock — runs a
// fresh preview and applies with the EXPIRED key rewritten onto the wire:
// the server rejects it 410 idempotency_key_expired and the SPA displays the
// expiry accessibly. The recovery — "Apply with a fresh key" — re-applies
// the SAME still-valid session with a fresh ULID and lands exactly once; the
// expired key is never silently re-executed.
func spaExpiredKey410Recovery(t *testing.T, ctx *Context) {
	env := setupSPAReviewCase(t, ctx)
	env.putValue(t, ctx, "dev", "app", "greeting", "en", "Hello")

	config := env.baseConfig()
	config["source"] = "dev"

	// Phase 1: the SPA previews and applies once; capture its apply key.
	phase1, err := env.driver.run(spaCaseContext(t), t, "expired_key_capture", env.server.URL, config, nil)
	if err != nil {
		t.Fatalf("expired_key_410 phase 1 driver: %v", err)
	}
	requireSPAChecks(t, phase1, "first_apply_recorded", "applied_notice_shown")
	keyText, ok := phase1.Captures["applyKey"].(string)
	if !ok || keyText == "" {
		t.Fatalf("phase 1 captured no apply key: %v", phase1.Captures)
	}

	// A new source value makes the phase-2 plan a real change (the phase-1
	// apply already mirrored prod == dev, so without this the phase-2 apply
	// would be a no-op and could not prove a single landing).
	env.putValue(t, ctx, "dev", "app", "second.key", "en", "second")

	// Advance the leg clock to the key's exact retention expiry.
	key, err := idempotency.ParseULID(keyText)
	if err != nil {
		t.Fatalf("ParseULID(%q): %v", keyText, err)
	}
	expiry := env.fixture.idem.Policy().ExpiryAt(key)
	ctx.Clock.Set(expiry)

	// Phase 2: a fresh browser logs in at the advanced clock, runs a fresh
	// preview, and applies with the expired key rewritten onto the wire.
	phase2Config := env.baseConfig()
	phase2Config["source"] = "dev"
	phase2Config["expiredKey"] = keyText
	phase2, err := env.driver.run(spaCaseContext(t), t, "expired_key_410_recovery", env.server.URL, phase2Config, nil)
	if err != nil {
		t.Fatalf("expired_key_410 phase 2 driver: %v", err)
	}
	requireSPAChecks(t, phase2,
		"focus_after_login",
		"axe_login_form",
		"no_focus_hijack_on_load",
		"skip_link_first_tab",
		"review_workspace_shown",
		"expired_alert_shown",
		"expired_alert_focused",
		"expired_never_reexecuted_text",
		"fresh_key_recovery_offered",
		"fresh_key_apply_lands",
		"axe_expired_alert",
	)

	// Exactly one phase-2 apply landed: the fresh-key recovery applied the
	// new source value once; the expired-key attempt never executed.
	value, version, found := env.getValue(t, "prod", "app", "second.key", "en")
	if !found || value != "second" {
		t.Errorf("prod second.key/en = %q (found %t), want second", value, found)
	}
	if version != 1 {
		t.Errorf("prod second.key/en version = %d, want 1 (exactly one phase-2 apply)", version)
	}
}

// spaReceiptExpiryRecovery proves the DFF-004 fixed 900-second receipt window
// through the SPA: the case advances the leg's manual clock past the
// receipt's expiry at the driver's before-apply pause, so the apply is
// rejected 409 receipt_expired. The SPA surfaces the stale alert accessibly
// (receipt_expired is a fresh-review-only rejection) and the fresh review —
// a new preview minting a new receipt at the advanced clock — recovers; its
// apply lands exactly once.
func spaReceiptExpiryRecovery(t *testing.T, ctx *Context) {
	env := setupSPAReviewCase(t, ctx)
	env.putValue(t, ctx, "dev", "app", "greeting", "en", "Hello")

	config := env.baseConfig()
	config["source"] = "dev"

	onPause := func(name string) error {
		if name != "before-apply" {
			return fmt.Errorf("unexpected pause %q", name)
		}
		// Advance the leg clock past the receipt's fixed 900-second window
		// (issuedAt + 900s <= now is the registered 409 receipt_expired
		// boundary). The browser's wall clock is unaffected (ULID future
		// skew only rejects keys too far in the FUTURE), so the fresh
		// preview and apply work at the advanced clock exactly as a
		// production clock jump would.
		ctx.Clock.Set(ctx.Clock.Now().Add(901 * time.Second))
		return nil
	}
	result, err := env.driver.run(spaCaseContext(t), t, "receipt_expiry_recovery", env.server.URL, config, onPause)
	if err != nil {
		t.Fatalf("receipt_expiry_recovery driver: %v", err)
	}
	requireSPAChecks(t, result,
		"focus_after_login",
		"axe_login_form",
		"no_focus_hijack_on_load",
		"skip_link_first_tab",
		"review_workspace_shown",
		"stale_alert_shown",
		"stale_alert_focused",
		"receipt_expired_code_shown",
		"fresh_review_offered",
		"fresh_review_recovers",
		"applied_after_fresh_review",
		"axe_stale_alert",
	)

	// The fresh review's apply landed exactly once: prod mirrors dev.
	value, version, found := env.getValue(t, "prod", "app", "greeting", "en")
	if !found || value != "Hello" {
		t.Errorf("prod greeting/en = %q (found %t), want Hello", value, found)
	}
	if version != 1 {
		t.Errorf("prod greeting/en version = %d, want 1 (exactly one apply)", version)
	}
}

// spaDoubleSubmitPrevention proves the API-008 double-submit guard through
// the SPA: the driver holds the apply request at the wire, and while it is
// in flight the UI shows the applying status with no enabled Apply control —
// a second submit is impossible from the settled state and the reducer
// rejects it (proven in web/spa/review.test.ts). Exactly ONE apply request
// reaches the server, and exactly one apply lands.
func spaDoubleSubmitPrevention(t *testing.T, ctx *Context) {
	env := setupSPAReviewCase(t, ctx)
	env.putValue(t, ctx, "dev", "app", "greeting", "en", "Hello")

	config := env.baseConfig()
	config["source"] = "dev"
	result, err := env.driver.run(spaCaseContext(t), t, "double_submit_prevention", env.server.URL, config, nil)
	if err != nil {
		t.Fatalf("double_submit_prevention driver: %v", err)
	}
	requireSPAChecks(t, result,
		"focus_after_login",
		"axe_login_form",
		"no_focus_hijack_on_load",
		"skip_link_first_tab",
		"review_workspace_shown",
		"applying_status_shown",
		"applying_status_focused",
		"apply_control_unavailable_in_flight",
		"single_apply_request_in_flight",
		"applied_notice_shown",
		"single_apply_request_total",
		"axe_review_result",
	)

	// Exactly one apply landed.
	value, version, found := env.getValue(t, "prod", "app", "greeting", "en")
	if !found || value != "Hello" {
		t.Errorf("prod greeting/en = %q (found %t), want Hello", value, found)
	}
	if version != 1 {
		t.Errorf("prod greeting/en version = %d, want 1 (exactly one apply)", version)
	}
}
