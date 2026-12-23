# ADR 0041: P2-010 SPA translation vertical slice

- **Status:** Decided (P2-010 implementing agent, 2026-12-23).
- **Date:** 2026-12-23
- **Requirements:** CLT-001, CLT-003, CLT-006, API-008. Task reference only; no requirement is marked complete — completion remains with P9-009 traceability.
- **Tasks/Evidence:** P2-010. Depends on P2-009 (canonical translation endpoints), P2-014 (structure endpoints + composition root), P2-011 (CLI slice patterns) — all complete. Evidence: `make e2e SUITE=spa_translation_slice` (6 cases) and `make e2e SUITE=spa_write_idempotency` (7 cases), both passing on SQLite and PostgreSQL, plus 126 web unit tests (vitest), automated axe-core WCAG 2.2 A/AA scans with zero violations (sign-in form, grid, filtered grid, conflict alert), and the accessibility assertions within them. Round-1 through round-4 review dispositions are recorded below.

## Context

P2-010 delivers the first real SPA workflow slice on top of the P0 skeleton (`web/spa/`): embedded routed assets must support application-structure navigation, translation tables, filters, inline editing with ULID idempotency and replay/409/410 handling, missing/empty indicators, and an accessible conflict display (WCAG 2.2 AA). The SPA is served by the single Go binary (CLT-001) — production must not require a Node.js server — and must use the real P2-009 translation endpoints and P2-014 structure endpoints with the production browser identity flow (session cookie + session-bound CSRF token, ADR-0018 §3.2 / ADR-0035 §7).

Two constraints shaped the design. First, the repo's verification model: every `make e2e SUITE=<name>` maps to an executable `scripts/e2e/<name>.sh` wrapper that runs a suite registered in `conformance.SuiteManifest` through a Go adapter writing the common verification envelope; the passed-evidence policy registry (`scripts/build/summary/policy.go`) already declared `spa_translation_slice` with case names that the suite must match exactly. Second, the browser reality: the SPA generates API-008 ULID keys from the browser wall clock while conformance fixtures run a manual clock, and a browser cannot on demand produce a lost-response-after-commit, a reused key, or an expired key.

## Decisions

### 1. SPA architecture: fetch client + pure edit state machine + prop-driven components

- **`web/spa/ulid.ts`** — monotonic ULID generator (48-bit ms timestamp + 80-bit randomness as 16 Crockford-base32 digits, increment-with-carry at 32 within one millisecond), validator matching the contract pattern `^[0-7][0-9A-HJKMNP-TV-Z]{25}$`, and timestamp decoder. The clock is injectable; `main.tsx` wires `Date.now`.
- **`web/spa/api.ts`** — the SPA API client mirroring the published OpenAPI contract (the same shapes `api/client` mirrors for the CLI): session-cookie login (`POST /v1/auth/login`), CSRF token binding (`GET /v1/auth/csrf`, `X-I18N-CSRF` on mutations), structure lists, cursor-following `listCells` with the closed DOM-012 filters (`locale`, `valueState`, `keyPrefix`, `exactKey`), `getValue`, and `putValue` carrying the caller-generated ULID `Idempotency-Key` and the `baseVersion` precondition. Replay is read from the `Idempotency-Replayed` response header; error-v1 envelopes classify into `ApiError{status, code}`. A 401 refreshes the CSRF token once and retries the **identical** request (same key, same payload) exactly once — a valid retry can never reapply or look stale because the server's completed-lookup precedes revision-staleness checks (API-008).
- **`web/spa/editing.ts`** — a pure reducer encoding the API-008-correct client behavior, unit-tested without a DOM: a network failure (outcome unknown) **retains the exact key and payload** so Retry resends the identical request and a committed write replays instead of duplicating; **changing the draft discards the retained key** (a changed payload must never reuse the old key — that is the payload-mismatch 409); 409 `revision_conflict` and 409 `idempotency_payload_mismatch` surface an explicit conflict state with deliberate resolutions (reload latest / overwrite with a fresh key against the latest revision / save as a new edit); 410 `idempotency_key_expired` surfaces an expired state that has **no save transition** — expired keys are never silently re-executed.
- **Prop-driven presentational components** (`web/spa/components.tsx`) keep the WCAG 2.2 AA semantics statically testable: `CellValue` renders missing (`value === null`) and present-empty (`value === ''`) as distinct **text** indicators (never color-only, WCAG 1.4.1) and present values with `dir="auto"` (Unicode/RTL, CLT-006); `ConflictAlert` uses `role="alert"` + `tabIndex={-1}` + focus-on-mount, an `aria-hidden` glyph with the meaning carried as text, and native keyboard-operable buttons; `TranslationTable` uses native table semantics (caption, scoped headers), per-cell Edit buttons named `Edit <key> (<locale>)`, a labelled editor input with focus-on-open, and focus return to the Edit button when the session ends. Data-loading containers live in `web/spa/pages.tsx`; `App.tsx` keeps the P0 shell behaviors (skip link, landmarks, English-only navigation, route-heading focus, Unicode/RTL fixture) and gates only the application routes behind the session probe + login form.

### 2. Routes: hierarchical structure navigation

`web/spa/router.ts` extends the pure resolver with `/applications/:app` (structure overview: environments, namespaces, languages), `/applications/:app/environments/:env` (environment detail with namespace links), and `/applications/:app/environments/:env/namespaces/:ns` (translation table), with percent-decoding that rejects empty/structural segments. Deep client routes reload correctly because the production `internal/spaassets` handler falls back to `index.html` for extensionless routes — proven in the browser by `client_route_reload`.

### 3. Verification: real Chromium drives the real bundle against the real production surface

- **`web/e2e/`** is a separate, clearly-scoped verification-tooling package (own `package.json`/`package-lock.json`, playwright pinned to 1.66.1 — Apache-2.0, axe-core pinned to 4.10.3 — MPL-2.0; **not** part of the production bundle and not scanned by the production license report, which reads only `web/package-lock.json`). `web/e2e/driver.mjs` speaks an NDJSON protocol (`pause`/`check`/`result` on stdout, `continue`/`abort` on stdin) so a Go case can act between browser steps.
- **`conformance/p2_010_fixture.go`** mounts the exact production surface (cmd/server/http.go `newRouteMuxWithAPI` + cmd/server/api.go `newAPIStack`/`csrfForCookieMutations` mirrored): identity routes under `/v1/auth/`, the three API handlers on one `/v1` mux behind the reqscope Authenticator and the cookie-mutation CSRF gate (safe methods pass; confirmed API-key identities bypass; everything else fails closed through `RequireCSRF`), and the production `internal/spaassets` handler at `GET /`. The SPA bytes are served from the generated `cmd/server/spa/dist` via `os.DirFS` — the same files `go:embed` packages (pinned by `cmd/server/spa`'s own tests) — and the wrapper rebuilds them from `web/spa` sources before every run, so the driver always exercises the current bundle.
- **`conformance/spa_driver.go`** execs the driver, and **`cmd/spasuite`** mirrors `cmd/clisuite`'s leg mechanics (one `go test -json` subprocess per backend leg, raw-event capture, `ValidateRawCaseEvents` case-completeness, dual sqlite+postgres legs, common envelope). Suite runner tests skip **explicitly at the top level** when the driver prerequisites (node, playwright module, chromium build, generated bundle) are absent — the same honest-skip pattern the sibling suites use for an unavailable PostgreSQL leg; the e2e wrappers always provision and run.
- **Wrapper scripts** `scripts/e2e/spa_translation_slice.sh` and `scripts/e2e/spa_write_idempotency.sh` provision idempotently: `npm --prefix web ci` + `build:embedded`, `npm --prefix web/e2e ci` + `playwright install chromium` with `PLAYWRIGHT_BROWSERS_PATH` defaulting to the project `.tmp/ms-playwright` (host FS; caller-overridable), then build and run `cmd/spasuite`.
- **Policy registration:** `spa_write_idempotency` added to `scripts/build/summary/policy.go` (kind e2e, leg `spa`, cases `replay_after_network_retry`/`payload_mismatch_409`/`expiry_410_no_reexecution`/`replayed_recorded_failure`/`csrf_stale_retry`/`session_expiry_reauth`/`overwrite_after_conflict`, requirements API-008/AUTH-001/CLT-003/CLT-006); `spa_translation_slice` cases are `application_structure_navigation`/`translation_table`/`inline_edit`/`accessible_conflict_display`/`pagination_focus`/`grid_unmount_focus`, matched exactly by the suite.

### 4. Clock synchronization and wire-condition injection are deliberate and bounded

- Each SPA case sets the leg's manual clock to the real time at case start: the SPA generates ULIDs from the browser wall clock and the server rejects keys more than 300 s in the future (`idempotency_clock_skew`, ADR-0012) — the same synchronization a production deployment maintains between clients and server. The 410 case then advances the manual clock to the key's exact retention expiry (ULID timestamp + the real policy's 400-day default; expiry is checked before record lookup and payload match, ADR-0011 step 3) and phase 2 logs in with a fresh session at the advanced clock.
- The server-side replay/409/410 semantics are already proven by the P2-009 conformance suites; the SPA suites prove the **SPA side** — key generation, retention across an unknown-outcome retry, and accessible handling of each response class. Where a browser cannot produce a wire condition on demand, Playwright interception supplies exactly that condition and nothing more: a response aborted **after** `route.fetch()` committed (genuine lost-response replay — the retry is byte-identical and carries the same SPA-generated key, asserted on the wire), a reused key rewritten onto a different-payload save (payload-mismatch 409), and an expired key rewritten onto a post-expiry save (410). Every injection is asserted against server-side state afterward (stored value and revision prove exactly-one-execution / no-apply / no-reexecution), so an injection that failed to produce the intended server behavior cannot pass vacuously.

### 5. Accessibility evidence strategy

WCAG 2.2 AA evidence is layered: (a) vitest static-markup assertions pin the semantics (role="alert"/tabIndex/aria-labelledby on the conflict alert, text indicators for missing/empty, labelled controls, scoped table headers, named Edit buttons, dir="auto"); (b) the browser suites assert the dynamic behavior (focus moves into the editor on open, to the alert on conflict, back to the Edit button or the page heading when the session ends or the row unmounts, keyboard-only edit/save operation including Enter-to-save); (c) **axe-core 4.10.3** (MPL-2.0, verification tooling only — pinned in `web/e2e/package.json`, never in the production bundle) runs an automated WCAG 2.0/2.1/2.2 A+AA scan over the sign-in form, the translation grid, the filtered grid, and the open conflict alert, asserting zero violations; the scan is served same-origin through Playwright request interception so the production Content Security Policy (`script-src 'self'`) stays fully enforced during it; (d) visible focus indicators are styled for all interactive controls. Manual screen-reader acceptance remains a later-phase activity (CLT-006 final acceptance stays with P9-009).

## Round-1 review dispositions (2026-12-23)

Round 1 scored 0 PASS / 6 FAIL (quality, coherence, spec, ux, perf, tests). All eight majors are fixed and verified on both backends; each disposition follows.

### MAJOR-1 — unguarded 'begin' transition interrupted in-flight saves (quality M1) — FIXED

- `editing.ts`: `begin` is guarded to the `idle` state only (it can never interrupt an in-flight save, an open editor, or an unresolved conflict); `cancel` is refused from `saving` so a session's outcome is never orphaned. Unit-tested from every non-idle state.
- `components.tsx`: every Edit button is disabled while ANY edit session is active, not just the active cell's controls.
- `pages.tsx`: the save runs from the dispatch wrapper, not a `useEffect` keyed on the whole edit state; each attempt's outcome is applied only while that attempt is still current (`isCurrentAttempt` + `mountedRef`), so an in-flight PUT outcome is never swallowed by an effect cleanup, never misapplied to a newer session, and never orphaned by an unmount.
- E2E: `inline_edit` holds the save at the wire (Playwright route gate) and asserts the Save button and another cell's Edit button are both disabled while the save is in flight.

### MAJOR-2 — replayed-failure envelope not decoded (coherence M1) — FIXED

- `api.ts` `decodeError` decodes the `idempotent-replay-v1` envelope — `originalStatus` + `failure.code`, marked `replayed` from the `Idempotency-Replayed` header — so a replayed recorded 409 classifies as `revision_conflict` and a replayed 410 as `idempotency_key_expired` instead of degrading to `other`.
- Unit tests cover replayed 409 and 410 envelopes. The new e2e case `replayed_recorded_failure` proves the full loop in Chromium: the first save 409s (a conflicting write committed at the pause) and the server RECORDS the failure for the SPA's key; the driver aborts the first response after `route.fetch` (unknown outcome → the SPA retains key+payload and offers Retry); Retry resends the identical request; the server replays the recorded failure; the SPA surfaces an accessible conflict with the read-back server value. Server-side state afterward proves the recorded failure was never re-executed.

### MAJOR-3 — 403 stale-CSRF refetch/retry missing (spec MAJOR-1) — FIXED

- `putValue` retries once on 401 OR 403 `permission_denied`: the cached token is cleared, a fresh session-bound token is fetched, and the IDENTICAL request (same ULID key, same payload) is resent exactly once.
- Documented trade-off: the stale-CSRF rejection and authorization denials share the `permission_denied` code and are indistinguishable on the wire, so one careful retry is the contract behavior for multi-tab staleness — a genuinely denied write is still denied on the retry, and a valid retry can never reapply or look stale (the server's completed-lookup precedes revision-staleness checks, API-008).
- New e2e case `csrf_stale_retry`: the driver rewrites the first PUT's `X-I18N-CSRF` header to a garbage token (the server answers 403 `permission_denied`) and asserts two PUTs carrying the same ULID key, byte-identical payloads, and different CSRF tokens, then exactly one landed write (revision 2).

### MAJOR-4 — focus dropped to the body in five flows (ux M1, WCAG 2.4.3 Level A) — FIXED

- After sign-in and after session expiry: `App.tsx` moves focus to the page heading on user-initiated auth-state changes (R2 FIX-4 narrowed this: the initial session probe never moves focus); the api client's `setOnSessionExpired` handler (notify-once semantics; fired on definitive 401s from authenticated flows, never on a failed login) flips the app to the sign-in form with an explicit "Your session expired" message — the re-auth path.
- After a failed sign-in: `LoginForm` moves focus to the error alert (`role="alert"`, `tabIndex=-1`).
- After a failed save: `CellEditor` re-claims focus when the state returns from `saving` to `editing`/`retryable`; conflict/expired outcomes focus the `ConflictAlert` on mount.
- After a save whose reload unmounts the edited row (the saved cell no longer matches the active value-state filter): `TranslationTable` tracks the focused element inside the grid region and moves focus to the page heading when a re-render disconnects it while focus actually fell to the body — it never steals focus the user deliberately moved elsewhere. R2 generalized this rescue to run after every commit and to cover disabled elements and the pagination region (see the round-2 dispositions for the corrected guarantee).
- E2E: `focus_after_login` (asserted in every scenario), `editor_refocused_after_failure`, `focus_fallback_when_row_unmounted`, and the new `session_expiry_reauth` case — the leg clock is advanced past the 24 h absolute session timeout mid-edit, the save 401s and the CSRF refetch 401s, the SPA shows the sign-in form with the expiry message and heading focus, re-authentication restores the table, and the interrupted write never applies (stored revision unchanged).

### MAJOR-5 — filtered grids rendered non-matching cells as blank + Edit (ux M2) — FIXED

- Cells excluded by the active value-state filter render an explicit muted "Filtered out" text placeholder with NO Edit button (never a blank cell with a misleading action); the source-locale column is labeled "(source)" and pinned (sticky).
- The locale filter is now a client-side column selection that pins the source column next to the chosen locale (`selectVisibleColumns`, exported and unit-tested); value-state and key-prefix filters remain server-side.
- E2E: `translation_table` asserts the "(source)" label, the placeholder with no Edit button under the missing filter, and the locale filter dropping a third seeded locale while pinning the source column.

### MAJOR-6 — no virtualization/memoization (perf M1) — FIXED with a stated dataset SLO

- **Dataset SLO (P2-010):** (a) keystroke cost is O(1) in grid size — the draft lives in the editor's local component state, so typing never re-renders the grid (the round-1 ~110 ms/keystroke at 50k cells came from draft-in-reducer re-rendering the whole grid); (b) at most `ROW_PAGE_SIZE` = 100 rows are in the DOM per page, with a "Show more rows" control (capped at `MAX_VISIBLE_ROWS` = 1000) and a `role="status"` announcement; (c) pivot and column selection are `useMemo`-ized, rows are `React.memo`, and per-cell ref callbacks are stabilized — save-state transitions re-render only the active row (made true by construction in R4 item 1: `rowEditorState` gates editorState per row), while session start/end transitions re-render every visible row because each Edit button's disabled state must flip (R3 FIX-4 corrected wording); (d) result-set changes (load/filter/post-save reload) cost one O(cells) pivot — memoized so unrelated re-renders never re-pivot.
- Scope statement: row pagination is the chosen scaling mechanism for this slice; cell-level windowing is deferred to a later performance task if a dataset requires it. Loader reads run concurrently (`Promise.all`).

### MAJOR-7 — e2e wrappers unsafe under concurrent execution (tests M1) — FIXED

- Both SPA wrappers take an exclusive `flock` on the shared `.tmp/spa-e2e.lock` before provisioning and hold it through the run. `npm ci` deletes and reinstalls the shared `web/node_modules` and `web/e2e/node_modules`, and both wrappers write the same generated bundle outputs (`web/dist`, `cmd/server/spa/dist`), so concurrent wrappers corrupted each other — a real false failure was observed during review.

### MAJOR-8 — `make test` claim not reproducible (spec MAJOR-2) — CORRECTED + DOCUMENTED

- The round-0 claim that `make test` passes is corrected: `make test` exits 2 at `test-contract` because spectral (`--fail-severity=warn`) flags two PRE-EXISTING `oas3-unused-component` warnings in the published contract — `components/parameters/LocaleRequired` and `components/responses/ResourceNotModified` (`api/openapi/v1/openapi.json`). Both components are verifiably unreferenced (each appears exactly once repo-wide: its own definition) and pre-date P2-010, which changed no contract file.
- Disposition: DOCUMENT + flag to the API-contract owner. The published `openapi.json` is not edited unilaterally from a client task (contract changes belong to the contract owner, ADR-0040); removing the two dead components or wiring them is the owner's call. Corrected claim: `test-web` (format, lint, vitest) and `test-go` pass; `test-contract` currently fails only on the two pre-existing spectral warnings above, unrelated to P2-010.

### Minors — fixed

- Dead `retainedKey` field removed from the editing machine; the draft is editor-local state and the machine carries it only inside save actions and post-save states.
- Post-write read-back eliminated: a successful write is reported immediately and the grid reload refreshes the cell authoritatively; the conflict read-back is a separate request whose failure cannot misattribute the write outcome.
- `latestCell` is keyed to the edited cell `{key, locale, cell}` and only rendered when it matches the open conflict.
- Every request carries `AbortSignal.timeout` (30 s default, injectable via `ApiClientOptions.timeoutMs`).
- `listCells` guards against a repeated pagination cursor (`invalid_cursor_loop`) instead of looping forever.
- The ULID monotonic generator handles increment overflow (carry beyond the randomness rolls the timestamp forward).
- Enter saves in the editor (guarded against IME composition via `isComposing`); Escape cancels; the editor input carries `dir="auto"`.
- `pages.tsx` gained unit tests (`pages.test.tsx`: `pivotRows`, `selectVisibleColumns`, loading-state markup); `components.test.tsx` and `api.test.ts` were rewritten for the round-1 API with new MAJOR coverage.
- `cmd/spasuite` unit tests added for the pure helpers (`parseTestEvents`, `suiteRequirements`, `redact`, `marshalResult`, `configErrorCode`, `emitSimple`, `repositoryRoot`): statement coverage 22.3% → 47.4%; the remainder is the `main`/`run`/`executeLeg` integration path exercised by the e2e wrappers themselves.
- Sequential request waterfalls replaced with `Promise.all` (structure loader, grid loader); the locale filter no longer triggers a redundant refetch — the grid loader's deps name only the server-side filters.

## Round-2 review dispositions (2026-12-23)

Round 2 scored 4 PASS / 2 FAIL (coherence, tests, quality, perf PASS; spec, ux FAIL), with all eight round-1 majors confirmed resolved. The two FAILs converged on focus management in new flows. All six required fixes are implemented and verified on both backends.

**Corrected focus guarantee (R2 phrasing — SUPERSEDED by the R3 enumerated guarantee below):** focus is never dropped to the document body **by the grid's own re-renders** — a general rescue runs after every commit and moves focus to the page heading whenever the element that held focus inside the grid region (table + pagination) became unfocusable (unmounted or disabled) while focus actually fell to the body. Focus the reader **deliberately moved elsewhere is never stolen**: the session-end return and the editor re-claim both check whether focus is still inside the grid region (or lost to the body) before moving it. The initial session probe never moves focus at all, so the first Tab reaches the skip link on every fresh page load.

### FIX-1 — Show more rows self-unmount dropped focus to the body (spec MAJOR) — FIXED

- The pagination region now stays mounted while the result set spans multiple pages; the Show more button **disables** (never unmounts under the reader's focus) when the result set is exhausted or the cap is reached.
- A click that exhausts the result set moves focus **deliberately** to the status text (`role="status"`, `tabIndex=-1`), which announces the new window ("Showing 205 of 205 keys. All rows are shown.").
- The button now lives **outside** the live region (R2 coherence minor: no interactive control inside `role="status"`).
- E2E: new `pagination_focus` case with 205 seeded keys — `show_more_exhausts_with_disabled_button`, `show_more_exhaustion_focus` (activeElement is the status paragraph).

### FIX-2 — pagination reset after save dropped focus permanently (ux N1) — FIXED

- The row page now resets only when the **filter identity** changes (`filterResetKey`, derived during render so the reset commits with the new result set); a post-save reload with unchanged filters **preserves the reader's row window**, so the edited row stays mounted and the session-end focus return lands on its Edit button.
- The general rescue (every commit) additionally catches any residual unmount/disable.
- E2E: `pagination_focus` edits `bulk.0150` (beyond the first page) after exhausting Show more — `pagination_preserved_after_save` (window preserved, focus on the edited cell's Edit button).

### FIX-3 — filter during edit orphaned the session + silent draft loss (ux N2) — FIXED

- Chosen resolution (review option b): the **filter bar locks while any edit session is active** — every control and Apply disable, with an explicit `role="status"` explanation ("Filters are paused while an edit is in progress. Save or cancel the current edit to change filters."). A mid-edit filter change can no longer unmount the edited row, so the editor-local draft can never be silently lost.
- Hardening in the same class: `TranslationsPage` is keyed by application/environment/namespace, so an edit session can never carry across data contexts.
- E2E: `inline_edit` asserts `filters_disabled_during_edit` and `filters_reenabled_after_edit`.

### FIX-4 — initial-load focus hijack (ux N3) — FIXED

- The auth-change heading focus now fires only on **user-initiated** transitions; the initial probe resolution (`checking` → anonymous/authenticated) never moves focus, so the first Tab reaches the skip link on every fresh page load.
- E2E: `no_focus_hijack_on_load` (activeElement is BODY after the probe) and `skip_link_first_tab` (first Tab focuses `A.skip-link`), asserted in every scenario.

### FIX-5 — focus steal on save completion (ux N4) — FIXED

- The session-end focus return and the editor's post-failure re-claim both guard on focus location: they fire only when focus was lost to the body or is still inside the grid region/editor; focus deliberately moved to the navigation or filters is never yanked back.
- E2E: `inline_edit` holds the save at the wire, focuses the Applications nav link mid-write, and asserts `focus_not_stolen_after_save`.

### FIX-6 — overwrite flow body-drop during save (ux N5) — FIXED

- While a write is in flight the input is disabled (which drops focus), so the editor renders a **focusable saving status** (`role="status"`, `tabIndex=-1`, "Saving Value for <key> (<locale>)…") that takes focus on entering `saving` — including the overwrite flow where the editor mounts directly into `saving` as the alert unmounts.
- E2E: new `overwrite_after_conflict` case — `overwrite_save_focus_held` (activeElement is `P.editor-saving[role=status]` during the held overwrite PUT), then the deliberate overwrite lands (revision 3 = seed + conflicting write + overwrite).

### R2 minors — fixed

- **Sticky source column implemented properly**: the table sits in a horizontal scroll container (`.table-scroll`) and the source column is genuinely sticky on **both** header and body cells with an opaque background (was header-only with `background: inherit`).
- **React.memo partially restored** (R2 claim, CORRECTED by R3 FIX-4 — see the round-3 dispositions for the precise behavior): the editor state is passed only to the row containing the active cell, which renders `CellEditor` itself; save-state transitions re-render only the active row, while session start/end transitions re-render every visible row because each Edit button's disabled state must flip.
- **Show more capped**: `MAX_VISIBLE_ROWS` = 1000 (ten pages); beyond the cap the button disables and the status text directs the reader to narrow the filters.
- **refCallbacks cache evicts** on unmount (no unbounded growth).
- **latestCell cleared** when a new edit begins or a session ends (no stale read-back leaking into a later session).
- **keyPrefix filter exercised e2e**: `translation_table` applies a key prefix and asserts the matching row stays and a non-matching row drops (`key_prefix_filter_applied`).
- **flock scope documented** (see Consequences): the SPA wrappers serialize among themselves; running `make test-web`/`make build` concurrently with an SPA e2e run is unsupported because they share `web/node_modules` and the generated bundle outputs.

## Round-3 review dispositions (2026-12-23)

Round 3 scored 2 PASS / 4 FAIL (tests, perf PASS; quality, spec, coherence, ux FAIL), with all six round-2 fixes confirmed resolved. The FAILs converged on the whole-table unmount focus drop, a stale-grid race, and an in-region focus steal. **Coordinator decision (binding for this ADR): the focus guarantee is ENUMERATED below, not absolute** — new focus edge cases in untested flows are documentation gaps, not blocking code defects, unless they represent data loss or security issues.

### Focus guarantee (R3, coordinator-scoped) — enumerated, supersedes all earlier phrasings

**(a) Covered flows** (each with the named e2e evidence; all passing on both backends):

1. Sign-in success → focus moves to the page heading (`focus_after_login`).
2. Session expiry mid-session → sign-in form with expiry message + heading focus (`session_expiry_reauth`).
3. Editor open → focus moves into the input (`editor_focused_on_open`).
4. Write in flight → focus rests on the focusable saving status, never the body (`overwrite_save_focus_held`; saving-state checks in `inline_edit`).
5. Save success OR cancel (Escape / Cancel button), row still rendered → focus returns to the edited cell's Edit button — both paths end the session through the same session-end focus return (`pagination_preserved_after_save`; `cancel_escape_returns_focus`, `cancel_button_returns_focus`, `cancel_discards_draft`).
6. Save success, row unmounted by the reload → focus moves to the page heading (`focus_fallback_when_row_unmounted`).
7. Save network failure → focus re-claims the editor input (`editor_refocused_after_failure`).
8. Conflict/expired outcome → focus moves to the alert (`conflict_alert_focused`, `payload_mismatch_alert_focused`, `replayed_conflict_alert_focused`, `expired_alert_focused`).
9. Show more exhaustion or cap → focus moves deliberately to the pagination status text (`show_more_exhaustion_focus`, `cap_focus_on_status`).
10. Whole-table unmount, empty result set → focus moves to the empty-state message, `role="status"` (`empty_state_focus`).
11. Whole-table unmount, failed reload → focus moves to the error alert (`reload_error_focus`).
12. Initial page load → focus stays on the body; the first Tab reaches the skip link (`no_focus_hijack_on_load`, `skip_link_first_tab`).
13. Deliberate focus moves are never stolen by save completion or re-renders — outside the grid (`focus_not_stolen_after_save`) and inside it (`in_region_focus_not_stolen`).
14. Filter flight over stale data → Edit buttons lock and the update is announced, so no edit can begin on a row the incoming filter excludes (`edit_disabled_during_filter_flight`, `filter_flight_pending_announced`, `edit_reenabled_after_filter_flight`).
15. Conflict-resolution flows land focus deliberately (R4 item 5): Reload latest and the alert's Cancel return focus to the edited cell's Edit button (`reload_latest_returns_focus`, `conflict_cancel_returns_focus`); Save as a new edit reopens the editor input with the draft retained (`save_as_new_edit_reopens_draft`); Overwrite holds focus on the saving status during the write (`overwrite_save_focus_held`, flow 4).
16. Failed save with focus deliberately moved away → the editor's post-failure re-claim never steals it back (R4 item 6; `editor_reclaim_focus_not_stolen`, mutation-M4 proof).

**(b) Known limitations** (accepted and documented per the coordinator decision):

1. Navigating away mid-edit (client-side route change or page unload) silently loses the unsaved draft — accepted tradeoff: the draft is uncommitted form input, no server data is lost or corrupted.
2. The conflict alert's focus-on-mount is unguarded by design (assertive notification pattern): it takes focus even if the reader moved elsewhere while the write was in flight.
3. When focus was lost to the body, focus returns even if the reader clicked neutral space earlier in the same interaction — the tracked-element check cannot distinguish a deliberate body click from a re-render removal in every case.
4. Rows beyond `MAX_VISIBLE_ROWS` (1000) are unreachable without narrowing the filters — by design (the status text says so).
5. Sign-in failure focus (error alert): the behavior is verified (round-4 ux review) and pinned by static-markup unit tests; a dedicated e2e scenario is absent.
6. Post-save reload flights (same filter identity) deliberately do NOT lock the grid (R4 item 2): a re-edit begun during the post-save reload over previous data can still be orphaned if the landing reload removes the edited row (e.g., re-editing the just-saved row under a value-state filter). Accepted: the window is one reload round-trip, no server data is lost or corrupted, and the session is recoverable by reloading the page. Extending the lock to post-save flights was rejected because it would disable the very Edit button the session-end focus return targets (flow 5), dropping focus to the body — trading one defect for another.

**(c) Mechanism and scope:**

- The **page-level persistent grid region** (`TranslationsPage`) owns focus tracking (`onFocus`) and the general rescue, which runs after every commit: when the tracked element became unfocusable (unmounted or disabled) while focus fell to the body, focus moves to the contextual target — error alert → empty-state message → page heading. Because the region persists across loading/error/empty/table states, the rescue survives the whole table unmounting (R3 FIX-1).
- The **table** owns the session-end focus return, guarded element-state-wise (R3 FIX-3): focus returns only when it was lost to the body AND the tracked element was removed or disabled by the re-render; a connected, enabled, deliberately focused element is never stolen from. It also owns the pagination status handoff.
- The **editor** owns the saving-status focus target (R2 FIX-6) and the guarded post-failure re-claim (same element-state guard).
- **App** owns auth-transition heading focus, user-initiated transitions only (R2 FIX-4).
- The stale-grid lock (R3 FIX-2) closes the filter-change orphan path: while a server-side filter reload whose identity DIFFERS is in flight over previous data, Edit buttons are disabled and the update is announced. It does not claim to prevent the whole orphan class — post-save reload flights are deliberately unlocked (known limitation (b)(6), R4 item 2).

### FIX-1 — whole-table unmount focus drop (4 reviewers, convergent) — FIXED

- The general rescue and focus tracking moved from `TranslationTable` to `TranslationsPage`, inside a persistent grid region that survives the table unmounting. The empty-state message is now a focusable `role="status"` target; the error alert is a focusable target too. The rescue prefers the contextual target (error alert → empty-state message → page heading).
- New e2e case `grid_unmount_focus` covers BOTH triggers: `empty_result_focus` (saving the last row matching the active filters empties the result set → `empty_state_focus`) and `reload_failure_focus` (the post-save reload is aborted at the wire → `reload_error_focus`; the save itself is asserted server-side to have landed).

### FIX-2 — stale-grid race orphaned the edit session (ux) — FIXED

- The loader captures the server-side filter identity at load start (`TableData.filterKey`); while a reload is in flight over previous data whose identity differs from the current one, the grid is *stale*: Edit buttons lock (`interactionDisabled`) and a `role="status"` note announces "Updating results…". An edit can no longer begin on a row the incoming filter excludes.
- Post-save reloads are not stale flights (identity unchanged), so the session-end focus return is unaffected. They are also deliberately NOT interaction-locked — a re-edit during a post-save reload can still orphan the session if the landing reload removes the edited row; accepted as known limitation (b)(6) (R4 item 2: extending the lock would disable the Edit button the session-end focus return targets).
- E2E: `translation_table` delays the listCells response at the wire and asserts `edit_disabled_during_filter_flight`, `filter_flight_pending_announced`, `edit_reenabled_after_filter_flight`.

### FIX-3 — in-region focus steal (coherence) — FIXED

- The session-end return and the editor re-claim now guard on element state, not region containment: focus returns only when it was lost to the body AND the tracked element was removed or disabled by the re-render. A connected, enabled, deliberately focused element — inside or outside the grid — is never stolen from.
- E2E: `pagination_focus` focuses the pagination status text mid-write and asserts `in_region_focus_not_stolen`.

### FIX-4 — memo claim corrected (tests/perf/ux minors) — CORRECTED

- The round-2 claim "memo no longer defeated / unrelated rows never re-render" was inaccurate: `activeCellId` and `sessionActive` are broadcast to every row, so session start/end transitions (begin, cancel, save outcome) re-render every visible row — inherently, because each Edit button's disabled state must flip (round-1 MAJOR-1).
- Corrected precise behavior (now stated in the code header and here): keystrokes never re-render the grid (editor-local draft — the O(1) keystroke SLO holds); save-state transitions (editing↔saving↔retryable) re-render only the active row; session start/end transitions re-render every visible row, bounded by the visible window (≤ `MAX_VISIBLE_ROWS`). This erratum supersedes the round-2 minor bullet and the round-1 MAJOR-6 SLO wording about edit-state transitions. **R4 item 1 erratum on this erratum:** the save-state claim was still inaccurate when written (editorState was broadcast to every row); R4 made it TRUE BY CONSTRUCTION — `rowEditorState` gates the prop per row so only the row containing the active cell receives a non-null editorState (unit-tested).

### R3 minors — fixed or documented

- **Overwrite after failed read-back** (ux): the "Overwrite with my edit" action is offered only when the conflict read-back produced the current revision for this cell; otherwise the alert offers "Reload latest" / "Save as a new edit" and the detail explains that overwriting is unavailable — no more deterministic baseVersion-0 second 409.
- **Pinned column** (ux): the KEY column (row identity) is now the sticky one (header + body cells, opaque background, scroll container); the source column keeps its "(source)" label and its guaranteed presence in the column set. This supersedes the round-2 source-column pinning.
- **Filter-flight loading cue** (ux): the stale grid announces "Updating results…" (`role="status"`) — see FIX-2.
- **Navigating away mid-edit loses the draft** (ux/quality): documented as an accepted tradeoff in known limitation (b)(1).
- **ConflictAlert heading order** (ux): the alert title is now an `h2`, preserving the page's h1 → h2 order.
- **MAX_VISIBLE_ROWS cap path** (perf/coherence): `paginationWindow` is extracted and unit-tested (cap, exhaustion, mid-window, small-set), and the cap is exercised end to end by the `pagination_cap` scenario (1005 seeded keys, in-process bulk seeding): `cap_status_shown`, `cap_focus_on_status`.
- **ConflictAlert focus-on-mount unguarded** (perf observation): documented as deliberate in known limitation (b)(2).
- **Driver check details** (tests): failed checks now prefix their detail with "assertion failed —" so failure output never reads as a success description.

## Round-4 review dispositions (2026-12-23)

Round 4 scored 6 PASS / 6 PASS — all four round-3 fixes confirmed resolved with mutation proof. The remaining findings were documentation corrections and small test additions (no behavioral changes to the verified focus mechanisms); all eight are addressed below.

### Item 1 — memo claim made true by construction (quality/perf) — FIXED

- The R3 FIX-4 claim "save-state transitions re-render only the active row" was still inaccurate: `editorState` was broadcast to every row, so its identity change re-rendered all visible rows on every save-state transition.
- Fix (code, not just words): `rowEditorState` (exported, unit-tested) gates the prop per row — only the row containing the active cell receives a non-null `editorState`, so unrelated memoized rows keep identical props across save-state transitions and never re-render for them. Session start/end transitions still re-render every visible row (each Edit button's `disabled` must flip) — bounded by the window.
- The code header, the R3 FIX-4 section, and the MAJOR-6 SLO wording now carry erratum pointers to this fix.

### Item 2 — FIX-2 mechanism claim overstated (tests/quality/coherence) — DOCUMENTED

- Chosen resolution (review option b): documented as known limitation (b)(6) and the "prevents the orphan class at its root" phrasing corrected in the mechanism scope and the FIX-2 section. Post-save reload flights (same filter identity) deliberately do not lock the grid; extending the lock was rejected because it would disable the very Edit button the session-end focus return targets (enumerated flow 5), dropping focus to the body.

### Item 3 — enumerated guarantee item 5 named only save success (spec) — FIXED

- Item 5 now covers cancel (Escape / Cancel button) as well — both end the session through the same session-end focus return. New e2e evidence: the `editor_cancel_focus` scenario (`cancel_escape_returns_focus`, `cancel_button_returns_focus`, `cancel_discards_draft`; the cancelled draft is asserted server-side never to land).

### Item 4 — known limitation (b)(5) reworded (ux) — FIXED

- Now states the behavior is verified (round-4 ux review) and pinned by static-markup unit tests, with a dedicated e2e scenario absent.

### Item 5 — conflict-resolution focus flows added to the enumeration (ux) — FIXED

- New enumerated flow 15 with named e2e evidence: `reload_latest_returns_focus` and `conflict_cancel_returns_focus` (the `conflict_display` scenario gained a second conflict round — the Go case commits a second conflicting write at a `before-save-2` pause) and `save_as_new_edit_reopens_draft` (the `payload_mismatch` scenario clicks through "Save as a new edit" and asserts the editor reopens with the draft retained and focus in the input).

### Item 6 — editor re-claim never-steal guard had no e2e evidence (tests) — FIXED with mutation proof

- New scenario `editor_reclaim_not_stolen` (run inside the `replay_after_network_retry` case): the save is held at the wire and then FAILED (aborted) on release — the saving→retryable transition is exactly when the re-claim guard evaluates — while focus sits deliberately on the navigation link. `editor_reclaim_focus_not_stolen` asserts focus is not yanked back; the aborted write is asserted server-side never to land.
- Mutation proof: reverting the guard (M4) makes the check fail with `activeElement=INPUT` (focus yanked into the editor); restoring it passes. Verified on the real bundle.

### Item 7 — grid_unmount_focus aborted at first failure (tests) — FIXED

- Both driver invocations in `spaGridUnmountFocus` now report with `t.Errorf` (and skip their check requirements on driver error) instead of `t.Fatalf`, so the empty-result and reload-failure triggers report independently.

### Item 8 — LoadError had no Retry button (ux) — FIXED

- `LoadError` takes an optional `onRetry`; the grid error state wires it to the loader's `reload` (generation bump) — re-applying unchanged filters would not retrigger the load because the loader deps are unchanged. The button renders OUTSIDE the alert paragraph (no interactive control inside a live region). Other pages' `LoadError` uses are unchanged (no button).
- E2E: `reload_failure_focus` gained `reload_retry_recovers` — after the one-shot wire abort, Retry reloads the grid and shows the value the save landed before the reload failed. Unit tests pin the button's presence/absence and its position outside the live region.

## Consequences

- The SPA slice is genuinely end-to-end verified in a real browser against the real production HTTP surface on both required backends; no mock API and no jsdom substitute is claimed.
- `make test` in environments without the browser tooling skips the SPA suite runners explicitly (visible SKIP with the provisioning hint); `make e2e SUITE=spa_*` always provisions and runs them. `make test` runs `test-web` (which rebuilds the embedded bundle) before `test-go`, so a provisioned environment never tests stale assets. **Corrected claim (round-1 MAJOR-8):** `make test` currently exits 2 at `test-contract` on two pre-existing spectral `oas3-unused-component` warnings (`LocaleRequired`, `ResourceNotModified`) in the published contract — see the round-1 dispositions; `test-web` and `test-go` pass, and the contract warnings are flagged to the API-contract owner.
- `web/e2e` adds a second node package; its dependencies (playwright Apache-2.0, axe-core MPL-2.0) are verification tooling, not release-artifact content — neither is distributed in the single release binary. The production license report remains scoped to `web/package-lock.json`; extending it to cover `web/e2e/package-lock.json` is a release-owner follow-up.
- **Concurrency scope (R2)**: the SPA e2e wrappers serialize among themselves on `.tmp/spa-e2e.lock` (they share `web/node_modules`, `web/e2e/node_modules`, and the generated bundle outputs). `make test-web` and `make build` mutate the same shared state and are **not** covered by that lock — running them concurrently with an SPA e2e run is unsupported; operators must serialize such runs externally.
- The editing machine's key-retention rules are the client half of API-008 recovery; the bulk-workflow (P3-007) and diff-review (P4-008) SPA tasks should reuse `web/spa/editing.ts` and `web/spa/api.ts` rather than fork them.
- Held/out of scope for P2-010 (later tasks): key creation/deletion UI, bulk import/export, diff/copy review, live updates/presence, and non-translation admin workflows. Filter state lives in component state (not the URL); URL-synchronized filters are a possible later refinement.
