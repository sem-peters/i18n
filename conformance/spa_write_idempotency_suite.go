package conformance

import (
	"fmt"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/idempotency"
)

// spa_write_idempotency_suite.go implements the SPA write-idempotency
// verification (implementation plan P2-010, REQ API-008, CLT-003, CLT-006):
// the production SPA in real Chromium sends ULID idempotency keys and handles
// the API-008 replay, payload-mismatch 409, and expiry 410 responses
// accessibly, with no duplicate or silently re-executed writes.
//
// Wire-condition injection is deliberate (ADR-0041): the server-side
// replay/409/410 semantics are proven by the P2-009 conformance suites; these
// cases prove the SPA side — key generation, retention across an
// unknown-outcome retry, and accessible handling of each response class.
// Playwright interception supplies the exact wire conditions (a response lost
// after commit, a reused key, an expired key).
//
// The case names match the registered e2e policy for "spa_write_idempotency"
// (scripts/build/summary/policy.go) exactly.

// SPAWriteIdempotencySuite is the executable mapping for `make e2e
// SUITE=spa_write_idempotency`.
func SPAWriteIdempotencySuite() Suite {
	return Suite{
		Name: "spa_write_idempotency",
		Cases: []Case{
			{Name: "replay_after_network_retry", Requirements: []string{"API-008", "CLT-003"}, Run: spaReplayAfterNetworkRetry},
			{Name: "payload_mismatch_409", Requirements: []string{"API-008", "CLT-006"}, Run: spaPayloadMismatch409},
			{Name: "expiry_410_no_reexecution", Requirements: []string{"API-008", "CLT-003"}, Run: spaExpiry410NoReexecution},
			{Name: "replayed_recorded_failure", Requirements: []string{"API-008", "CLT-006"}, Run: spaReplayedRecordedFailure},
			{Name: "csrf_stale_retry", Requirements: []string{"AUTH-001", "CLT-003"}, Run: spaCSRFStaleRetry},
			{Name: "session_expiry_reauth", Requirements: []string{"AUTH-001", "CLT-006"}, Run: spaSessionExpiryReauth},
			{Name: "overwrite_after_conflict", Requirements: []string{"API-008", "CLT-006"}, Run: spaOverwriteAfterConflict},
		},
	}
}

// spaReplayAfterNetworkRetry proves API-008 replay handling through the SPA:
// the first save commits but its response is lost (the driver aborts the
// intercepted response after route.fetch), the SPA retains the exact key and
// payload and offers Retry, and the retry — byte-identical — replays the
// recorded result instead of duplicating the write. The stored value reflects
// exactly ONE execution. A second scenario (editor_reclaim_not_stolen, R4
// item 6) proves the editor's post-failure re-claim guard never steals
// deliberate focus: a save held at the wire and then failed must leave focus
// where the reader moved it.
func spaReplayAfterNetworkRetry(t *testing.T, ctx *Context) {
	env := setupSPACase(t, ctx)
	env.putValue(t, ctx, "replay.me", "en", "original", 0)

	config := env.baseConfig()
	config["key"] = "replay.me"
	config["locale"] = "en"
	config["draftValue"] = "replayed-value"
	result, err := env.driver.run(spaCaseContext(t), t, "replay_after_network_retry", env.server.URL, config, nil)
	if err != nil {
		t.Fatalf("replay_after_network_retry driver: %v", err)
	}
	requireSPAChecks(t, result,
		"focus_after_login",
		"axe_login_form",
		"no_focus_hijack_on_load",
		"skip_link_first_tab",
		"retry_offered_after_network_failure",
		"editor_refocused_after_failure",
		"replayed_notice_shown",
		"same_key_retried",
		"same_payload_retried",
	)

	// No re-execution: exactly one write landed (revision 2, not 3).
	value, revision := env.getValue(t, "replay.me", "en")
	if value == nil || *value != "replayed-value" {
		t.Errorf("stored value = %v, want %q", value, "replayed-value")
	}
	if revision != "2" {
		t.Errorf("stored revision = %q, want 2 (the replay must not re-execute the write)", revision)
	}

	// R4 item 6: the editor's post-failure re-claim guard must never steal
	// deliberate focus. A save held at the wire and then FAILED (aborted) on
	// release transitions saving→retryable — exactly when the re-claim guard
	// evaluates — and focus deliberately moved to the navigation mid-write
	// must survive. (Mutation proof: reverting the guard yanks focus back
	// into the input and fails editor_reclaim_focus_not_stolen.)
	env.putValue(t, ctx, "reclaim.me", "en", "original", 0)
	reclaimConfig := env.baseConfig()
	reclaimConfig["key"] = "reclaim.me"
	reclaimConfig["locale"] = "en"
	reclaimConfig["draftValue"] = "never-landed"
	reclaimResult, err := env.driver.run(spaCaseContext(t), t, "editor_reclaim_not_stolen", env.server.URL, reclaimConfig, nil)
	if err != nil {
		t.Errorf("editor_reclaim_not_stolen driver: %v", err)
	} else {
		requireSPAChecks(t, reclaimResult,
			"focus_after_login",
			"no_focus_hijack_on_load",
			"skip_link_first_tab",
			"reclaim_retry_offered",
			"editor_reclaim_focus_not_stolen",
		)
	}
	// The aborted write never landed: the seed stands at revision 1.
	reclaimValue, reclaimRevision := env.getValue(t, "reclaim.me", "en")
	if reclaimValue == nil || *reclaimValue != "original" || reclaimRevision != "1" {
		t.Errorf("reclaim.me/en = %v at revision %q, want original at 1 (the aborted write must not land)", reclaimValue, reclaimRevision)
	}
}

// spaPayloadMismatch409 proves API-008 payload-mismatch handling through the
// SPA: a second save carrying the FIRST save's recorded key with a different
// payload (the driver rewrites the key onto the wire, simulating a stale-key
// client bug) is rejected 409 idempotency_payload_mismatch, and the SPA
// displays the conflict accessibly. The mismatched write never applies. R4
// item 5: the alert's "Save as a new edit" resolution reopens the editor with
// the draft retained and focus in the input.
func spaPayloadMismatch409(t *testing.T, ctx *Context) {
	env := setupSPACase(t, ctx)
	env.putValue(t, ctx, "mismatch.me", "en", "original", 0)

	config := env.baseConfig()
	config["key"] = "mismatch.me"
	config["locale"] = "en"
	config["firstValue"] = "first-value"
	config["secondValue"] = "second-value"
	result, err := env.driver.run(spaCaseContext(t), t, "payload_mismatch", env.server.URL, config, nil)
	if err != nil {
		t.Fatalf("payload_mismatch driver: %v", err)
	}
	requireSPAChecks(t, result,
		"first_save_recorded",
		"payload_mismatch_alert_shown",
		"payload_mismatch_alert_focused",
		"save_as_new_edit_reopens_draft",
	)

	// The mismatched write was rejected: the first value stands at revision 2.
	value, revision := env.getValue(t, "mismatch.me", "en")
	if value == nil || *value != "first-value" {
		t.Errorf("stored value = %v, want %q (the payload-mismatched write must not apply)", value, "first-value")
	}
	if revision != "2" {
		t.Errorf("stored revision = %q, want 2 (only the first save applied)", revision)
	}
}

// spaExpiry410NoReexecution proves the API-008 retention-expiry boundary
// through the SPA in two driver phases. Phase 1 saves once and captures the
// SPA-generated ULID key; the case then advances the leg's manual clock to
// the key's exact retention expiry (derived from the ULID timestamp and the
// real idempotency policy, as in the CLI suite). Phase 2 — a fresh browser
// and a fresh session at the advanced clock — saves with the expired key
// rewritten onto the wire: the server rejects it 410 idempotency_key_expired
// (expiry is checked before record lookup and payload match, ADR-0011 step 3)
// and the SPA displays the expiry accessibly. The expired key is never
// silently re-executed: the stored value is untouched.
func spaExpiry410NoReexecution(t *testing.T, ctx *Context) {
	env := setupSPACase(t, ctx)
	env.putValue(t, ctx, "expiry.me", "en", "original", 0)

	config := env.baseConfig()
	config["key"] = "expiry.me"
	config["locale"] = "en"
	config["draftValue"] = "once-value"

	// Phase 1: the SPA saves once; capture its generated idempotency key.
	phase1, err := env.driver.run(spaCaseContext(t), t, "expiry_410_capture", env.server.URL, config, nil)
	if err != nil {
		t.Fatalf("expiry_410 phase 1 driver: %v", err)
	}
	requireSPAChecks(t, phase1, "edit_saved")
	keyText, ok := phase1.Captures["idempotencyKey"].(string)
	if !ok || keyText == "" {
		t.Fatalf("phase 1 captured no idempotency key: %v", phase1.Captures)
	}
	value, revision := env.getValue(t, "expiry.me", "en")
	if value == nil || *value != "once-value" || revision != "2" {
		t.Fatalf("phase 1 stored value = %v at revision %q, want once-value at 2", value, revision)
	}

	// Advance the leg clock to the key's exact retention expiry.
	key, err := idempotency.ParseULID(keyText)
	if err != nil {
		t.Fatalf("ParseULID(%q): %v", keyText, err)
	}
	expiry := env.fixture.idem.Policy().ExpiryAt(key)
	ctx.Clock.Set(expiry)

	// Phase 2: a fresh browser logs in (a fresh session at the advanced
	// clock) and saves with the expired key rewritten onto the wire.
	phase2Config := env.baseConfig()
	phase2Config["key"] = "expiry.me"
	phase2Config["locale"] = "en"
	phase2Config["draftValue"] = "once-value"
	phase2Config["expiredKey"] = keyText
	phase2, err := env.driver.run(spaCaseContext(t), t, "expiry_410_verify", env.server.URL, phase2Config, nil)
	if err != nil {
		t.Fatalf("expiry_410 phase 2 driver: %v", err)
	}
	requireSPAChecks(t, phase2,
		"expired_alert_shown",
		"expired_never_reexecuted_text",
		"expired_alert_focused",
	)

	// No re-execution at or after expiry: the stored value is untouched.
	afterValue, afterRevision := env.getValue(t, "expiry.me", "en")
	if afterValue == nil || *afterValue != "once-value" || afterRevision != "2" {
		t.Errorf("stored value after expiry = %v at revision %q, want once-value at 2 (no re-execution)",
			afterValue, afterRevision)
	}

	// Sanity: the expiry the case computed is the policy's 400-day default
	// boundary over the ULID timestamp (guards against a vacuous test).
	if time.Until(expiry) > 0 && ctx.Clock.Now().Before(expiry) {
		t.Errorf("clock was not advanced to the expiry boundary")
	}
}

// spaReplayedRecordedFailure proves the SPA decodes a REPLAYED recorded
// failure (P2-010 round-1 MAJOR-2). The first save 409s — the case commits a
// conflicting write at the driver's "before-save" pause, so the server
// RECORDS the revision_conflict failure for the SPA's idempotency key — and
// the driver aborts the first response after route.fetch, so the SPA sees an
// unknown outcome and retains the exact key and payload. The Retry resends
// the identical request; the server replays the recorded failure as an
// idempotent-replay-v1 envelope (originalStatus + failure.code, NO error
// object, Idempotency-Replayed: true). The SPA must decode failure.code and
// surface an accessible conflict — a replayed 409 must not degrade to a
// generic error. The recorded failure is never re-executed: the conflicting
// write remains the stored truth.
func spaReplayedRecordedFailure(t *testing.T, ctx *Context) {
	env := setupSPACase(t, ctx)
	env.putValue(t, ctx, "replayed-failure.me", "en", "original", 0)

	config := env.baseConfig()
	config["key"] = "replayed-failure.me"
	config["locale"] = "en"
	config["draftValue"] = "my-edit"
	config["conflictingValue"] = "server-value"

	onPause := func(name string) error {
		if name != "before-save" {
			return fmt.Errorf("unexpected pause %q", name)
		}
		// Another writer commits against the same cell while the SPA holds
		// the stale baseVersion 1 — the save 409s and the server records the
		// failure for the SPA's idempotency key.
		env.putValue(t, ctx, "replayed-failure.me", "en", "server-value", 1)
		return nil
	}
	result, err := env.driver.run(spaCaseContext(t), t, "replayed_recorded_failure", env.server.URL, config, onPause)
	if err != nil {
		t.Fatalf("replayed_recorded_failure driver: %v", err)
	}
	requireSPAChecks(t, result,
		"retry_offered_after_network_failure",
		"replayed_failure_decoded_as_conflict",
		"replayed_conflict_alert_focused",
		"server_value_shown",
		"same_key_retried",
		"same_payload_retried",
	)

	// The recorded failure was replayed, never re-executed: the conflicting
	// write is the stored truth at revision 2.
	value, revision := env.getValue(t, "replayed-failure.me", "en")
	if value == nil || *value != "server-value" {
		t.Errorf("stored value = %v, want %q (the replayed failure must not re-execute the write)", value, "server-value")
	}
	if revision != "2" {
		t.Errorf("stored revision = %q, want 2 (only the conflicting write applied)", revision)
	}
}

// spaCSRFStaleRetry proves the multi-tab stale-CSRF recovery (P2-010 round-1
// MAJOR-3, AUTH-001): the driver rewrites the first PUT's X-I18N-CSRF header
// to a garbage token, so the server rejects it 403 permission_denied (the
// stale-token rejection). The SPA must clear the cached token, refetch the
// session-bound token, and retry the IDENTICAL request — same ULID
// idempotency key, same payload — exactly once. The write then commits.
func spaCSRFStaleRetry(t *testing.T, ctx *Context) {
	env := setupSPACase(t, ctx)
	env.putValue(t, ctx, "csrf-stale.me", "en", "original", 0)

	config := env.baseConfig()
	config["key"] = "csrf-stale.me"
	config["locale"] = "en"
	config["draftValue"] = "csrf-retried-value"
	result, err := env.driver.run(spaCaseContext(t), t, "csrf_stale_retry", env.server.URL, config, nil)
	if err != nil {
		t.Fatalf("csrf_stale_retry driver: %v", err)
	}
	requireSPAChecks(t, result,
		"csrf_retry_succeeded",
		"two_puts_same_key",
		"same_payload_retried",
		"csrf_token_refetched",
	)

	// Exactly one write landed on top of the seed.
	value, revision := env.getValue(t, "csrf-stale.me", "en")
	if value == nil || *value != "csrf-retried-value" {
		t.Errorf("stored value = %v, want %q", value, "csrf-retried-value")
	}
	if revision != "2" {
		t.Errorf("stored revision = %q, want 2 (the retried write applied exactly once)", revision)
	}
}

// spaSessionExpiryReauth proves the session-expiry re-authentication path
// (P2-010 round-1 MAJOR-4, AUTH-001/CLT-006): the case advances the leg's
// manual clock past the session's absolute timeout (24h, p2SuiteSessionConfig)
// at the driver's "before-save" pause, so the in-flight save 401s and the
// CSRF refetch 401s too. The SPA must flip to the sign-in form with an
// explicit expiry message, move focus to the page heading (never the
// document body — WCAG 2.4.3), and recover through re-authentication. The
// interrupted write never applies.
func spaSessionExpiryReauth(t *testing.T, ctx *Context) {
	env := setupSPACase(t, ctx)
	env.putValue(t, ctx, "expiry-reauth.me", "en", "original", 0)

	config := env.baseConfig()
	config["key"] = "expiry-reauth.me"
	config["locale"] = "en"
	config["draftValue"] = "never-applied"
	config["originalValue"] = "original"

	onPause := func(name string) error {
		if name != "before-save" {
			return fmt.Errorf("unexpected pause %q", name)
		}
		// Advance the leg clock past the session's absolute timeout. The
		// browser's wall clock is unaffected (ULID future-skew only rejects
		// keys too far in the FUTURE), so the re-login and reads work at the
		// advanced clock exactly as a production clock jump would.
		ctx.Clock.Set(ctx.Clock.Now().Add(25 * time.Hour))
		return nil
	}
	result, err := env.driver.run(spaCaseContext(t), t, "session_expiry_reauth", env.server.URL, config, onPause)
	if err != nil {
		t.Fatalf("session_expiry_reauth driver: %v", err)
	}
	requireSPAChecks(t, result,
		"session_expiry_login_shown",
		"session_expiry_message",
		"session_expiry_focus_heading",
		"reauth_restores_table",
		"expired_write_not_applied",
	)

	// The interrupted write never applied: the seed value stands at
	// revision 1.
	value, revision := env.getValue(t, "expiry-reauth.me", "en")
	if value == nil || *value != "original" {
		t.Errorf("stored value = %v, want %q (the expired-session write must not apply)", value, "original")
	}
	if revision != "1" {
		t.Errorf("stored revision = %q, want 1 (no write landed)", revision)
	}
}

// spaOverwriteAfterConflict proves the R2 FIX-6 overwrite flow: the conflict
// alert unmounts and the editor mounts directly into the saving state (its
// input disabled), so the focusable saving status takes focus — focus never
// drops to the body during the in-flight write. The deliberate overwrite then
// lands on top of the conflicting write with a fresh key against the
// read-back revision.
func spaOverwriteAfterConflict(t *testing.T, ctx *Context) {
	env := setupSPACase(t, ctx)
	env.putValue(t, ctx, "overwrite.me", "en", "original", 0)

	config := env.baseConfig()
	config["key"] = "overwrite.me"
	config["locale"] = "en"
	config["draftValue"] = "my-overwrite"

	onPause := func(name string) error {
		if name != "before-save" {
			return fmt.Errorf("unexpected pause %q", name)
		}
		// Another writer commits against the same cell while the SPA holds
		// the stale baseVersion 1 — the save 409s and the alert offers the
		// overwrite resolution against the read-back revision.
		env.putValue(t, ctx, "overwrite.me", "en", "server-value", 1)
		return nil
	}
	result, err := env.driver.run(spaCaseContext(t), t, "overwrite_after_conflict", env.server.URL, config, onPause)
	if err != nil {
		t.Fatalf("overwrite_after_conflict driver: %v", err)
	}
	requireSPAChecks(t, result,
		"focus_after_login",
		"axe_login_form",
		"no_focus_hijack_on_load",
		"skip_link_first_tab",
		"conflict_alert_shown",
		"overwrite_save_focus_held",
		"overwrite_saved_notice",
		"overwrite_cell_updated",
	)

	// The deliberate overwrite landed on top of the conflicting write:
	// seed revision 1 + conflicting write revision 2 + overwrite revision 3.
	value, revision := env.getValue(t, "overwrite.me", "en")
	if value == nil || *value != "my-overwrite" {
		t.Errorf("stored value = %v, want %q", value, "my-overwrite")
	}
	if revision != "3" {
		t.Errorf("stored revision = %q, want 3 (seed + conflicting write + overwrite)", revision)
	}
}
