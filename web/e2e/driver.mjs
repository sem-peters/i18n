// SPA end-to-end driver for the P2-010 verification suites
// (make e2e SUITE=spa_translation_slice / spa_write_idempotency).
//
// The driver launches headless Chromium through Playwright and exercises the
// REAL production SPA bundle served by the real Go HTTP stack (session-cookie
// login, CSRF-bound mutations, API-008 ULID idempotency) — the same artifact
// the single release binary embeds (CLT-001).
//
// Protocol (NDJSON on stdout, one JSON object per line):
//   {"event":"pause","name":...}   — the driver blocks until the harness
//                                     writes "continue\n" (or "abort\n") on
//                                     stdin; used when the Go case must act
//                                     between two browser steps.
//   {"event":"check","name","ok","detail"} — one asserted observation.
//   {"event":"result","ok",...}    — terminal summary with captures; the
//                                     process exit code is 0 iff ok.
//
// Wire-condition injection is deliberate and documented in ADR-0041: the
// server-side replay/409/410 semantics are proven by the P2-009 conformance
// suites; these scenarios prove the SPA SENDS ULID keys and HANDLES
// replay/409/410 responses accessibly. Playwright request interception
// supplies the exact wire conditions (a lost response after commit, a reused
// key, an expired key) that a browser cannot produce on demand.

import { chromium } from 'playwright';
import readline from 'node:readline';
import { readFileSync } from 'node:fs';
import { createRequire } from 'node:module';

const ULID_PATTERN = /^[0-7][0-9A-HJKMNP-TV-Z]{25}$/;

// axe-core (MPL-2.0) is verification tooling only — injected into the page at
// scan time, never part of the production bundle. It provides the automated
// WCAG 2.2 AA accessibility check CLT-006 requires, complementing the
// hand-rolled role/focus/label assertions.
const require = createRequire(import.meta.url);
const AXE_SOURCE = readFileSync(require.resolve('axe-core/axe.min.js'), 'utf8');

function parseArgs(argv) {
  const args = {};
  for (let index = 0; index < argv.length; index += 2) {
    args[argv[index].replace(/^--/, '')] = argv[index + 1];
  }
  return args;
}

const args = parseArgs(process.argv.slice(2));
const config = JSON.parse(args.config ?? '{}');
const baseUrl = args['base-url'];
const scenario = args.scenario;

if (!baseUrl || !scenario) {
  process.stderr.write(
    'usage: driver.mjs --scenario NAME --base-url URL --config JSON\n',
  );
  process.exit(2);
}

const checks = [];
const captures = {};

function emit(value) {
  process.stdout.write(`${JSON.stringify(value)}\n`);
}

function check(name, ok, detail = '') {
  const passed = Boolean(ok);
  // R3 tests minor: a failed check's detail must not read as a success
  // description — prefix failures explicitly.
  const entry = {
    name,
    ok: passed,
    detail: passed ? String(detail) : `assertion failed — ${String(detail)}`,
  };
  checks.push(entry);
  emit({ event: 'check', ...entry });
}

// Line-based stdin reader for the pause/continue rendezvous.
const stdinLines = readline.createInterface({ input: process.stdin });
const lineWaiters = [];
stdinLines.on('line', (line) => {
  const waiter = lineWaiters.shift();
  if (waiter) {
    waiter(line.trim());
  }
});

function waitForContinue(name) {
  emit({ event: 'pause', name });
  return new Promise((resolve) => {
    lineWaiters.push((line) => {
      if (line === 'abort') {
        emit({ event: 'result', ok: false, checks, captures, aborted: name });
        process.exit(2);
      }
      resolve();
    });
  });
}

const browser = await chromium.launch({ headless: true });
const context = await browser.newContext();
const page = await context.newPage();
page.setDefaultTimeout(20_000);

// axe-core is served SAME-ORIGIN through request interception so the
// production Content Security Policy (script-src 'self') stays fully
// enforced during the accessibility scan — inline injection would violate
// it, and weakening the scan browser's CSP would make the scan unrepresentative.
await page.route('**/axe-scan.js', (route) =>
  route.fulfill({ contentType: 'application/javascript', body: AXE_SOURCE }),
);

// Capture every translation-value write's idempotency key and body.
const putKeys = [];
const putBodies = [];
page.on('request', (request) => {
  if (request.method() === 'PUT' && request.url().includes('/values/')) {
    putKeys.push(request.headers()['idempotency-key'] ?? null);
    putBodies.push(request.postData() ?? null);
  }
});

async function login() {
  await page.goto(`${baseUrl}/applications`);
  const signInButton = page.getByRole('button', { name: 'Sign in' });
  await signInButton.waitFor({ state: 'visible' });
  check(
    'login_form_shown',
    true,
    'anonymous session probe rendered the sign-in form',
  );
  // R2 FIX-4: the initial session probe must not hijack focus — on a fresh
  // page load focus stays on the body so the first Tab reaches the skip link.
  const focusOnLoad = await page.evaluate(
    () => document.activeElement?.tagName ?? 'none',
  );
  check(
    'no_focus_hijack_on_load',
    focusOnLoad === 'BODY',
    `focus after the initial probe is on the body, not the heading (activeElement=${focusOnLoad})`,
  );
  await page.keyboard.press('Tab');
  const firstTab = await page.evaluate(() => {
    const element = document.activeElement;
    return element === null
      ? 'none'
      : `${element.tagName}.${element.className}`;
  });
  check(
    'skip_link_first_tab',
    firstTab.includes('skip-link'),
    `the first Tab reaches the skip link (activeElement=${firstTab})`,
  );
  await checkAxe('axe_login_form');
  await page.getByLabel('Email').fill(config.email);
  await page.getByLabel('Password').fill(config.password);
  await signInButton.click();
  await page
    .locator('table.structure-table')
    .or(page.locator('text=No applications are available'))
    .first()
    .waitFor({ state: 'visible' });
  // MAJOR-4: a successful sign-in replaces the page content; focus must move
  // to the page heading, never drop to the document body.
  const focusedTag = await page.evaluate(
    () => document.activeElement?.tagName ?? 'none',
  );
  check(
    'focus_after_login',
    focusedTag === 'H1',
    `focus after sign-in is on the page heading (activeElement=${focusedTag})`,
  );
}

async function gotoTable() {
  const path =
    `/applications/${encodeURIComponent(config.application)}` +
    `/environments/${encodeURIComponent(config.environment)}` +
    `/namespaces/${encodeURIComponent(config.namespace)}`;
  await page.goto(baseUrl + path);
  await page.locator('table.translation-table').waitFor({ state: 'visible' });
}

function editButton(key, locale) {
  return page.getByRole('button', {
    name: `Edit ${key} (${locale})`,
    exact: true,
  });
}

/** Applies the structured filters through the filter bar (DOM-012). */
async function applyFilters({ locale, valueState, keyPrefix }) {
  if (locale !== undefined) {
    await page
      .getByLabel('Locale')
      .selectOption(locale === '' ? { label: 'All locales' } : locale);
  }
  if (valueState !== undefined) {
    const labels = {
      '': 'All states',
      missing: 'Missing',
      empty: 'Empty',
      nonempty: 'Non-empty',
    };
    await page
      .getByLabel('Value state')
      .selectOption({ label: labels[valueState] });
  }
  if (keyPrefix !== undefined) {
    await page.getByLabel('Key prefix').fill(keyPrefix);
  }
  await page.getByRole('button', { name: 'Apply filters' }).click();
  // R3 FIX-2: wait out the filter flight — while a server-side reload is in
  // flight over stale data the grid announces the update and locks its Edit
  // buttons. Client-side-only changes (locale) produce no flight.
  const pending = page.locator('.grid-pending');
  try {
    await pending.waitFor({ state: 'visible', timeout: 1500 });
    await pending.waitFor({ state: 'detached', timeout: 20_000 });
  } catch {
    // No flight was observable — the grid was already settled.
  }
}

function conflictAlert() {
  return page.locator('.conflict-alert[role="alert"]');
}

/**
 * Runs an automated WCAG 2.0/2.1/2.2 A+AA axe-core scan over the current
 * page and returns the violation list (empty means no detectable violation).
 */
async function axeViolations() {
  await page.addScriptTag({ url: '/axe-scan.js' });
  const results = await page.evaluate(async () => {
    return await window.axe.run(document, {
      runOnly: {
        type: 'tag',
        values: ['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa', 'wcag22aa'],
      },
    });
  });
  return results.violations;
}

async function checkAxe(scanName) {
  const violations = await axeViolations();
  check(
    scanName,
    violations.length === 0,
    violations.length === 0
      ? 'axe-core reports zero WCAG 2.2 A/AA violations'
      : `axe-core violations: ${violations
          .map((v) => `${v.id}(${v.impact}): ${v.nodes.length} node(s)`)
          .join('; ')}`,
  );
}

async function activeElementDescription() {
  return page.evaluate(() => {
    const element = document.activeElement;
    if (!element) {
      return 'none';
    }
    // The id and a text snippet are included so the focus assertions can
    // distinguish same-tag targets (the setup heading from the result
    // heading, one status paragraph from another) — F-4 fix round.
    const text = (element.textContent ?? '').trim().slice(0, 60);
    return `${element.tagName}#${element.id}.${element.className}[role=${element.getAttribute('role')}]"${text}"`;
  });
}

// P3-007 bulk workflow helpers. The production API client and ULID generator
// (exposed on window.__i18nE2E by main.tsx) handle CSRF tokens and ULID
// generation internally, so the scenarios only need a canonical JSON encoder.
// R3 review: browserULID delegates to the PRODUCTION newULID (web/spa/ulid.ts)
// via window.__i18nE2E.newULID — the round-2 hand-rolled Crockford encoder is
// removed so the e2e scenarios exercise the same ULID code the SPA uses.
async function browserULID() {
  return page.evaluate(() => window.__i18nE2E.newULID());
}

// canonicalStringify renders one value as strict CJSONv1: object keys sorted
// by UTF-16 code units, no insignificant whitespace. The server's
// HashCanonicalJSONBody rejects non-canonical input, so the bulk upsert
// scenarios must produce canonical bytes exactly as the production canonical
// codec does.
function canonicalStringify(value) {
  if (value === null || typeof value !== 'object') {
    return JSON.stringify(value);
  }
  if (Array.isArray(value)) {
    return `[${value.map(canonicalStringify).join(',')}]`;
  }
  const keys = Object.keys(value).sort();
  const parts = keys.map(
    (key) => `${JSON.stringify(key)}:${canonicalStringify(value[key])}`,
  );
  return `{${parts.join(',')}}`;
}

// ---------------------------------------------------------------------------
// P4-008 review workspace helpers (spa_diff_copy / spa_diff_copy_idempotency,
// ADR-0057). The scenarios drive the receipt-bound preview family through the
// real bundle: preview issuance, paginated inspection with partial-values
// reassembly, the full export, apply with X-I18N-Receipt + ULID key, and the
// conditional snapshot refresh.
// ---------------------------------------------------------------------------

// Capture every review preview/apply request's security-relevant headers and
// exact body bytes (the API-008 key, the DFF-004 receipt, the canonical
// content type) — the scenarios assert the SPA sends them correctly.
// The array is cleared at each scenario boundary (the runner below): one
// driver process runs exactly one scenario today, and the explicit reset
// keeps a future multi-scenario process from leaking request bodies across
// scenarios (perf review minor — the per-scenario memory holding itself is
// recorded in ADR-0057).
const reviewRequests = [];
page.on('request', (request) => {
  const url = request.url();
  if (
    request.method() === 'POST' &&
    (url.includes(':preview') || url.includes(':apply'))
  ) {
    reviewRequests.push({
      url,
      kind: url.includes(':apply') ? 'apply' : 'preview',
      key: request.headers()['idempotency-key'] ?? null,
      receipt: request.headers()['x-i18n-receipt'] ?? null,
      contentType: request.headers()['content-type'] ?? null,
      body: request.postData() ?? null,
    });
  }
});

// Capture the preview/apply RESPONSES so the scenarios can read the receipt
// tokens the server issues — the copy/exact-replace cursor continuations
// RE-ISSUE the receipt, and the scenarios assert the SPA adopts the
// re-issued token on its next request (D-06).
const reviewResponses = [];
page.on('response', (response) => {
  const url = response.url();
  if (
    response.request().method() === 'POST' &&
    (url.includes(':preview') || url.includes(':apply'))
  ) {
    reviewResponses.push({
      url,
      kind: url.includes(':apply') ? 'apply' : 'preview',
      status: response.status(),
      response,
    });
  }
});

/** reviewResponseReceipts resolves the captured responses' JSON envelopes
 *  (receipt + nextCursor). Bodies that were aborted or non-JSON resolve to
 *  null fields rather than throwing. */
async function reviewResponseReceipts() {
  const resolved = [];
  for (const entry of reviewResponses) {
    let body = null;
    try {
      body = await entry.response.json();
    } catch {
      body = null;
    }
    resolved.push({
      url: entry.url,
      kind: entry.kind,
      status: entry.status,
      receipt: body?.receipt ?? null,
      nextCursor: body?.nextCursor ?? null,
    });
  }
  return resolved;
}

function applyRequests() {
  return reviewRequests.filter((entry) => entry.kind === 'apply');
}

const RECEIPT_PATTERN = /^r1_[A-Za-z0-9_-]{43}$/;
const CANONICAL_JSON_CONTENT_TYPE =
  'application/vnd.i18n.canonical+json; schema=1';

async function gotoReview() {
  const path =
    `/applications/${encodeURIComponent(config.application)}` +
    `/environments/${encodeURIComponent(config.environment)}/review`;
  await page.goto(baseUrl + path);
  await page
    .getByRole('heading', { name: `Review ${config.environment}`, level: 1 })
    .waitFor();
  // The setup section renders once the workspace data has loaded.
  await page.getByRole('heading', { name: 'Review setup' }).waitFor();
  check('review_workspace_shown', true, 'the review workspace loaded');
}

const REVIEW_KIND_LABELS = {
  diff: 'Diff review',
  copy: 'Copy from predecessor',
  'exact-replace': 'Exact replace',
};

async function selectReviewKind(kind) {
  await page.getByRole('radio', { name: REVIEW_KIND_LABELS[kind] }).check();
}

async function runPreviewAndWait() {
  await page.getByRole('button', { name: 'Run preview' }).click();
  await page.getByRole('heading', { name: 'Review result' }).waitFor();
}

function reviewAlert() {
  return page.locator('.review-alert[role="alert"]');
}

const scenarios = {
  // CLT-001/CLT-003: application-structure navigation through the routed SPA,
  // including a full reload on a deep client route.
  async structure_navigation() {
    await login();
    const appLink = page.getByRole('link', {
      name: config.application,
      exact: true,
    });
    await appLink.waitFor({ state: 'visible' });
    check(
      'applications_listed',
      true,
      `application ${config.application} listed`,
    );

    await appLink.click();
    await page.getByRole('heading', { name: 'Environments' }).waitFor();
    await page.getByRole('heading', { name: 'Namespaces' }).waitFor();
    await page.getByRole('heading', { name: 'Languages' }).waitFor();
    check(
      'structure_navigation',
      true,
      'structure page lists environments, namespaces, languages',
    );

    await page
      .getByRole('link', { name: config.environment, exact: true })
      .click();
    await page
      .getByRole('heading', { name: `Environment ${config.environment}` })
      .waitFor();
    check('environment_navigation', true, 'environment page reached');

    await page
      .getByRole('link', { name: config.namespace, exact: true })
      .click();
    await page.locator('table.translation-table').waitFor({ state: 'visible' });
    check(
      'translation_table_reached',
      true,
      'translation table reached by navigation',
    );

    // CLT-001: client routes work on reload — the server answers the deep
    // route with the SPA entry and the router re-renders the table.
    await page.reload();
    await page.locator('table.translation-table').waitFor({ state: 'visible' });
    check(
      'client_route_reload',
      true,
      'deep client route re-rendered after a full reload',
    );
  },

  // CLT-003/DOM-009/CLT-006: the translation table renders the grid with
  // distinct missing/empty text indicators and preserved Unicode/RTL content.
  async translation_table() {
    await login();
    await gotoTable();

    for (const locale of config.locales) {
      const header = page.locator('th[scope="col"]', { hasText: locale });
      check(
        `column_${locale}`,
        (await header.count()) > 0,
        `column header ${locale}`,
      );
    }

    const row = page.locator('tr', {
      has: page.locator(`th[scope="row"]:text-is("${config.key}")`),
    });
    check('row_present', (await row.count()) > 0, `row for key ${config.key}`);

    const missingCell = page.locator('td', { hasText: 'Missing' });
    check(
      'missing_indicator',
      (await missingCell.count()) > 0,
      'missing cell shows the text "Missing"',
    );

    const emptyCell = page.locator('td', { hasText: 'Empty' });
    check(
      'empty_indicator',
      (await emptyCell.count()) > 0,
      'empty cell shows the text "Empty"',
    );

    const valueCell = page.locator('td .cell-value', {
      hasText: config.presentValue,
    });
    check(
      'present_value_rendered',
      (await valueCell.count()) > 0,
      'present value rendered exactly',
    );

    const rtlValue = page.locator(`.cell-value[dir="auto"]`);
    check(
      'rtl_direction_preserved',
      (await rtlValue.count()) > 0,
      'values render with dir="auto" for RTL/Unicode content',
    );
    await checkAxe('axe_translation_table');

    // MAJOR-5: the source-locale column is labeled "(source)" and pinned.
    const sourceHeader = page.locator('th[scope="col"]', {
      hasText: `${config.sourceLocale} (source)`,
    });
    check(
      'source_column_labeled',
      (await sourceHeader.count()) > 0,
      `source column labeled "${config.sourceLocale} (source)"`,
    );

    // MAJOR-5: a server-side value-state filter leaves non-matching cells
    // explicitly marked ("Filtered out") with NO Edit action — never a blank
    // cell with a misleading Edit button.
    await applyFilters({ valueState: 'missing' });
    const filteredCell = page
      .locator('td', { hasText: 'Filtered out' })
      .first();
    await filteredCell.waitFor({ state: 'visible' });
    check(
      'filtered_placeholder_shown',
      true,
      'non-matching cells render the explicit "Filtered out" placeholder',
    );
    check(
      'filtered_cell_has_no_edit',
      (await filteredCell.locator('button').count()) === 0,
      'a filtered-out cell offers no Edit button',
    );
    await checkAxe('axe_filtered_grid');

    // MAJOR-5: the locale filter selects columns client-side and pins the
    // source column next to the chosen locale; other locales disappear.
    await applyFilters({ valueState: '', locale: config.filterLocale });
    const pinnedSource = page.locator('th[scope="col"]', {
      hasText: `${config.sourceLocale} (source)`,
    });
    await pinnedSource.waitFor({ state: 'visible' });
    const chosenColumn = page.locator('th[scope="col"]', {
      hasText: new RegExp(`^\\s*${config.filterLocale}\\s*$`),
    });
    const droppedColumn = page.locator('th[scope="col"]', {
      hasText: new RegExp(`^\\s*${config.droppedLocale}\\s*$`),
    });
    await droppedColumn.waitFor({ state: 'detached' });
    check(
      'locale_filter_pins_source',
      (await pinnedSource.count()) > 0 && (await chosenColumn.count()) > 0,
      `locale filter keeps ${config.sourceLocale} (source) + ${config.filterLocale} and drops ${config.droppedLocale}`,
    );

    // DOM-012 key-prefix filter (R2 spec minor) + R3 FIX-2: the listCells
    // response is delayed so the filter flight is observable — the stale grid
    // must lock its Edit buttons and announce the pending update.
    let releaseFlight = null;
    const flightGate = new Promise((resolve) => {
      releaseFlight = resolve;
    });
    let holdNextList = true;
    await page.route('**/namespaces/*/keys**', async (route) => {
      if (holdNextList && route.request().method() === 'GET') {
        holdNextList = false;
        await flightGate;
      }
      await route.continue();
    });
    // Apply manually (not via the settling applyFilters) so the flight stays
    // held while the lock is asserted.
    await page.getByLabel('Key prefix').fill(config.keyPrefix);
    await page.getByRole('button', { name: 'Apply filters' }).click();
    const pendingNote = page.locator('.grid-pending');
    await pendingNote.waitFor({ state: 'visible' });
    const firstEdit = page.locator('button.edit-button').first();
    check(
      'edit_disabled_during_filter_flight',
      (await firstEdit.count()) > 0 && (await firstEdit.isDisabled()),
      'Edit buttons are disabled while the filter reload is in flight over stale data',
    );
    check(
      'filter_flight_pending_announced',
      ((await pendingNote.textContent()) ?? '').includes('Updating results'),
      'the stale grid announces the pending update',
    );
    releaseFlight();
    await pendingNote.waitFor({ state: 'detached' });
    check(
      'edit_reenabled_after_filter_flight',
      !(await page.locator('button.edit-button').first().isDisabled()),
      'Edit buttons unlock when the filter reload lands',
    );

    const excludedRow = page.locator('tr', {
      has: page.locator(`th[scope="row"]:text-is("${config.excludedKey}")`),
    });
    await excludedRow.waitFor({ state: 'detached' });
    const prefixRow = page.locator('tr', {
      has: page.locator(`th[scope="row"]:text-is("${config.prefixKey}")`),
    });
    check(
      'key_prefix_filter_applied',
      (await prefixRow.count()) > 0 && (await excludedRow.count()) === 0,
      `key prefix "${config.keyPrefix}" keeps ${config.prefixKey} and drops ${config.excludedKey}`,
    );
  },

  // CLT-003/API-008/CLT-006: keyboard-only inline editing sends a ULID
  // idempotency key, the CSRF header, and the baseVersion precondition.
  // Phase 1 holds the save request at the wire to prove MAJOR-1 (no second
  // edit can interrupt an in-flight save); phase 2 proves MAJOR-4 (focus
  // never drops to the body when the post-save reload unmounts the edited
  // row under the active filter).
  async inline_edit() {
    await login();
    await gotoTable();

    // Hold the first PUT at the wire so the saving state is observable.
    let releaseSave = null;
    const saveGate = new Promise((resolve) => {
      releaseSave = resolve;
    });
    let holdNextPut = true;
    await page.route('**/values/*', async (route) => {
      if (holdNextPut) {
        holdNextPut = false;
        await saveGate;
      }
      await route.continue();
    });

    const button = editButton(config.key, config.locale);
    await button.focus();
    await page.keyboard.press('Enter');
    const input = page.getByLabel(`Value for ${config.key} (${config.locale})`);
    await input.waitFor({ state: 'visible' });
    const focused = await page.evaluate(() => document.activeElement?.tagName);
    check(
      'editor_focused_on_open',
      focused === 'INPUT',
      `focus moved into the editor (activeElement=${focused})`,
    );

    // R2 FIX-3: while an edit session is active the filter bar is locked with
    // an explicit explanation — a mid-edit filter change can no longer orphan
    // the session and silently lose the editor-local draft.
    const applyButton = page.getByRole('button', { name: 'Apply filters' });
    const filterNote = page.locator('.filter-disabled-note');
    check(
      'filters_disabled_during_edit',
      (await applyButton.isDisabled()) &&
        (await filterNote.isVisible()) &&
        (await filterNote.textContent()).includes('Filters are paused'),
      'the filter bar is locked with an explanation while the editor is open',
    );

    // Keyboard-only edit: select the pre-filled draft and type the replacement.
    await page.keyboard.press('Control+A');
    await page.keyboard.type(config.draftValue);
    // Keyboard-only save: Tab from the input reaches the Save button.
    await page.keyboard.press('Tab');
    await page.keyboard.press('Enter');

    // MAJOR-1: while the save is in flight, the active cell's controls are
    // disabled AND every other cell's Edit button is disabled — a second
    // edit can never interrupt the in-flight save. The wire gate above
    // guarantees the save cannot complete until releaseSave() runs.
    const savingButton = page.locator('.cell-editor button', {
      hasText: 'Saving…',
    });
    await savingButton.waitFor({ state: 'visible' });
    check(
      'save_button_disabled_during_save',
      await savingButton.isDisabled(),
      'the active cell Save button is disabled while saving',
    );
    const otherEdit = editButton(config.otherKey, config.otherLocale);
    check(
      'other_edit_buttons_disabled_during_save',
      (await otherEdit.count()) > 0 && (await otherEdit.isDisabled()),
      `Edit ${config.otherKey} (${config.otherLocale}) is disabled while a save is in flight`,
    );

    // R2 FIX-5 setup: move focus deliberately out of the grid (to the primary
    // navigation) while the save is still in flight. The save completion must
    // NOT yank focus back.
    const navLink = page.locator('nav a', { hasText: 'Applications' });
    await navLink.focus();
    releaseSave();

    await page.locator('.status-message').waitFor({ state: 'visible' });
    const notice = await page.locator('.status-message').textContent();
    check('saved_notice', notice.includes('Saved'), `notice: ${notice}`);

    // R2 FIX-5: the save completion left the reader's deliberate focus alone.
    const focusAfterSave = await page.evaluate(() => {
      const element = document.activeElement;
      return element === null
        ? 'none'
        : `${element.tagName}:${element.textContent ?? ''}`;
    });
    check(
      'focus_not_stolen_after_save',
      focusAfterSave === 'A:Applications',
      `focus stayed on the navigation link after the save (activeElement=${focusAfterSave})`,
    );

    // R2 FIX-3: with the session over, the filter bar unlocks.
    check(
      'filters_reenabled_after_edit',
      !(await applyButton.isDisabled()) &&
        (await page.locator('.filter-disabled-note').count()) === 0,
      'the filter bar unlocks when the edit session ends',
    );

    const updated = page.locator('td .cell-value', {
      hasText: config.draftValue,
    });
    await updated.first().waitFor({ state: 'visible' });
    check(
      'cell_updated',
      (await updated.count()) > 0,
      'table shows the saved value',
    );

    check(
      'ulid_idempotency_key_sent',
      putKeys.length > 0 && ULID_PATTERN.test(putKeys[0] ?? ''),
      `idempotency key: ${putKeys[0]}`,
    );
    captures.idempotencyKey = putKeys[0] ?? null;
    const body = JSON.parse(putBodies[0] ?? '{}');
    check(
      'base_version_sent',
      body.baseVersion === config.expectedBaseVersion,
      `baseVersion=${body.baseVersion}, want ${config.expectedBaseVersion}`,
    );
    check(
      'value_sent',
      body.value === config.draftValue,
      `value=${body.value}`,
    );

    // Phase 2 (MAJOR-4): under the missing-value filter, saving a value for
    // a previously-missing cell removes the row from the result set. The
    // post-save reload unmounts the edited row; focus must land on the page
    // heading, never on the document body.
    await applyFilters({ valueState: 'missing' });
    const filteredEdit = editButton(config.filteredKey, config.filteredLocale);
    await filteredEdit.waitFor({ state: 'visible' });
    await filteredEdit.click();
    const filteredInput = page.getByLabel(
      `Value for ${config.filteredKey} (${config.filteredLocale})`,
    );
    await filteredInput.waitFor({ state: 'visible' });
    await filteredInput.fill(config.filteredDraftValue);
    // Enter inside the editor input saves (the keyboard shortcut minor) —
    // phase 1 already covered Tab-to-the-Save-button operation.
    await filteredInput.press('Enter');
    await page.locator('.status-message').waitFor({ state: 'visible' });

    const removedRow = page.locator('tr', {
      has: page.locator(`th[scope="row"]:text-is("${config.filteredKey}")`),
    });
    await removedRow.waitFor({ state: 'detached' });
    check(
      'row_removed_under_filter',
      true,
      `the saved cell no longer matches the missing filter; row ${config.filteredKey} unmounted`,
    );
    let focusRescued = true;
    try {
      await page.waitForFunction(
        () => document.activeElement?.tagName === 'H1',
        null,
        { timeout: 5_000 },
      );
    } catch {
      focusRescued = false;
    }
    const activeAfter = await activeElementDescription();
    check(
      'focus_fallback_when_row_unmounted',
      focusRescued,
      `focus moved to the page heading after the row unmounted (activeElement=${activeAfter})`,
    );
  },

  // R4 item 3: cancelling an edit session (Escape or the Cancel button) ends
  // the session through the same session-end focus return as a save — focus
  // lands back on the edited cell's Edit button, never the body, and the
  // cancelled draft never reaches the server.
  async editor_cancel_focus() {
    await login();
    await gotoTable();

    const expectFocusOnEditButton = async (checkName) => {
      let focusReturned = true;
      try {
        await page.waitForFunction(
          (label) =>
            document.activeElement?.getAttribute('aria-label') === label,
          `Edit ${config.key} (${config.locale})`,
          { timeout: 5_000 },
        );
      } catch {
        focusReturned = false;
      }
      const active = await activeElementDescription();
      check(
        checkName,
        focusReturned,
        `focus returned to the edited cell's Edit button (activeElement=${active})`,
      );
    };

    // Escape cancels the edit.
    const button = editButton(config.key, config.locale);
    await button.click();
    const input = page.getByLabel(`Value for ${config.key} (${config.locale})`);
    await input.waitFor({ state: 'visible' });
    await input.fill(config.draftValue);
    await input.press('Escape');
    await page.locator('.cell-editor').waitFor({ state: 'detached' });
    await expectFocusOnEditButton('cancel_escape_returns_focus');

    // The Cancel button behaves the same.
    await button.click();
    const input2 = page.getByLabel(
      `Value for ${config.key} (${config.locale})`,
    );
    await input2.waitFor({ state: 'visible' });
    await input2.fill(config.draftValue);
    await page.getByRole('button', { name: 'Cancel', exact: true }).click();
    await page.locator('.cell-editor').waitFor({ state: 'detached' });
    await expectFocusOnEditButton('cancel_button_returns_focus');

    // The cancelled draft never reached the server: the original value stands.
    const unchanged = page.locator('td .cell-value', {
      hasText: config.originalValue,
    });
    check(
      'cancel_discards_draft',
      (await unchanged.count()) > 0,
      'the cancelled draft was not saved; the original value stands',
    );
  },

  // CLT-006/API-008: a stale-baseVersion save surfaces an accessible conflict
  // alert (role, focus, text) with deliberate resolution actions. The Go case
  // performs the conflicting write at the "before-save" pause.
  async conflict_display() {
    await login();
    await gotoTable();

    await editButton(config.key, config.locale).click();
    const input = page.getByLabel(`Value for ${config.key} (${config.locale})`);
    await input.waitFor({ state: 'visible' });
    await input.fill(config.draftValue);

    await waitForContinue('before-save');

    await page.getByRole('button', { name: 'Save', exact: true }).click();
    await conflictAlert().waitFor({ state: 'visible' });
    check('conflict_alert_shown', true, 'conflict alert visible');
    await checkAxe('axe_conflict_alert');

    const role = await conflictAlert().getAttribute('role');
    check('conflict_alert_role', role === 'alert', `role=${role}`);

    const active = await activeElementDescription();
    check(
      'conflict_alert_focused',
      active.includes('conflict-alert'),
      `focus moved to the alert (activeElement=${active})`,
    );

    const alertText = await conflictAlert().textContent();
    check(
      'conflict_text_not_color_only',
      alertText.includes('Edit conflict') &&
        alertText.includes(config.draftValue) === false,
      'heading and message carry the meaning as text',
    );
    check(
      'server_value_shown',
      alertText.includes(config.conflictingValue),
      'the current server value is shown for resolution',
    );

    await page.getByRole('button', { name: 'Reload latest' }).click();
    await conflictAlert().waitFor({ state: 'detached' });
    const reloaded = page.locator('td .cell-value', {
      hasText: config.conflictingValue,
    });
    await reloaded.first().waitFor({ state: 'visible' });
    check(
      'reload_latest_resolves',
      (await reloaded.count()) > 0,
      'cell shows the server value',
    );

    // R4 item 5: the conflict-resolution flows land focus deliberately.
    // Reload latest ends the session through the session-end focus return —
    // focus lands on the edited cell's Edit button, never the body.
    const expectFocusOnEditButton = async (checkName) => {
      let focusReturned = true;
      try {
        await page.waitForFunction(
          (label) =>
            document.activeElement?.getAttribute('aria-label') === label,
          `Edit ${config.key} (${config.locale})`,
          { timeout: 5_000 },
        );
      } catch {
        focusReturned = false;
      }
      const active = await activeElementDescription();
      check(
        checkName,
        focusReturned,
        `focus returned to the edited cell's Edit button (activeElement=${active})`,
      );
    };
    await expectFocusOnEditButton('reload_latest_returns_focus');

    // Second conflict round: edit again against the reloaded revision, the Go
    // case commits another conflicting write at the pause, and the alert's
    // Cancel returns focus to the Edit button.
    await editButton(config.key, config.locale).click();
    const input2 = page.getByLabel(
      `Value for ${config.key} (${config.locale})`,
    );
    await input2.waitFor({ state: 'visible' });
    await input2.fill(config.draftValue2);
    await waitForContinue('before-save-2');
    await page.getByRole('button', { name: 'Save', exact: true }).click();
    await conflictAlert().waitFor({ state: 'visible' });
    await page.getByRole('button', { name: 'Cancel', exact: true }).click();
    await conflictAlert().waitFor({ state: 'detached' });
    await expectFocusOnEditButton('conflict_cancel_returns_focus');
  },

  // API-008 replay handling: the first save commits but its response is lost
  // (intercept aborts after route.fetch); the SPA retains the key and payload
  // and Retry resends the identical request, which the server replays.
  async replay_after_network_retry() {
    await login();
    await gotoTable();

    let interceptActive = true;
    await page.route('**/values/*', async (route) => {
      if (!interceptActive) {
        await route.continue();
        return;
      }
      // Send the request to the real server (it commits), then abort the
      // response so the page observes a network failure with unknown outcome.
      await route.fetch();
      await route.abort('failed');
    });

    await editButton(config.key, config.locale).click();
    const input = page.getByLabel(`Value for ${config.key} (${config.locale})`);
    await input.waitFor({ state: 'visible' });
    await input.fill(config.draftValue);
    await page.getByRole('button', { name: 'Save', exact: true }).click();

    const retryButton = page.getByRole('button', { name: 'Retry' });
    await retryButton.waitFor({ state: 'visible' });
    check(
      'retry_offered_after_network_failure',
      true,
      'SPA offers Retry with the retained key',
    );
    // MAJOR-4: a failed save re-claims focus in the editor — the disabled
    // input lost focus while saving and must get it back, not the body.
    const refocusedTag = await page.evaluate(
      () => document.activeElement?.tagName ?? 'none',
    );
    check(
      'editor_refocused_after_failure',
      refocusedTag === 'INPUT',
      `focus returned to the editor input after the failed save (activeElement=${refocusedTag})`,
    );

    interceptActive = false;
    await retryButton.click();
    await page.locator('.status-message').waitFor({ state: 'visible' });
    const notice = await page.locator('.status-message').textContent();
    check(
      'replayed_notice_shown',
      notice.includes('replayed') && notice.includes('no duplicate write'),
      `notice: ${notice}`,
    );

    check(
      'same_key_retried',
      putKeys.length === 2 &&
        putKeys[0] === putKeys[1] &&
        ULID_PATTERN.test(putKeys[0] ?? ''),
      `keys: ${putKeys.join(', ')}`,
    );
    check(
      'same_payload_retried',
      putBodies.length === 2 && putBodies[0] === putBodies[1],
      'the retry payload is byte-identical',
    );
    captures.idempotencyKey = putKeys[0] ?? null;
  },

  // R4 item 6: the editor's post-failure re-claim guard must never steal
  // deliberate focus. The save is held at the wire and then FAILED (aborted)
  // on release — the saving→retryable transition is exactly when the re-claim
  // guard evaluates. Focus moved deliberately to the navigation mid-write must
  // survive the failed save (mutation proof: reverting the guard yanks focus
  // back into the input and fails editor_reclaim_focus_not_stolen).
  async editor_reclaim_not_stolen() {
    await login();
    await gotoTable();

    let releaseSave = null;
    const saveGate = new Promise((resolve) => {
      releaseSave = resolve;
    });
    let holdNextPut = true;
    await page.route('**/values/*', async (route) => {
      if (holdNextPut) {
        holdNextPut = false;
        await saveGate;
        // Fail the write at the wire: outcome unknown → retryable state.
        await route.abort('failed');
        return;
      }
      await route.continue();
    });

    await editButton(config.key, config.locale).click();
    const input = page.getByLabel(`Value for ${config.key} (${config.locale})`);
    await input.waitFor({ state: 'visible' });
    await input.fill(config.draftValue);
    await page.getByRole('button', { name: 'Save', exact: true }).click();

    // The saving status holds focus while the write is in flight.
    const savingStatus = page.locator('.cell-editor p[role="status"]');
    await savingStatus.waitFor({ state: 'visible' });

    // Move focus deliberately out of the grid while the save is in flight.
    const navLink = page.locator('nav a', { hasText: 'Applications' });
    await navLink.focus();
    releaseSave();

    // The failed save offers Retry — and must NOT yank focus back into the
    // editor (R3 FIX-3 element-state guard).
    const retryButton = page.getByRole('button', { name: 'Retry' });
    await retryButton.waitFor({ state: 'visible' });
    check(
      'reclaim_retry_offered',
      true,
      'the failed save offers Retry with the retained key',
    );
    const active = await page.evaluate(() => {
      const element = document.activeElement;
      return element === null
        ? 'none'
        : `${element.tagName}:${element.textContent ?? ''}`;
    });
    check(
      'editor_reclaim_focus_not_stolen',
      active === 'A:Applications',
      `deliberate focus survived the failed save (activeElement=${active})`,
    );
  },

  // API-008 payload-mismatch 409 handling: the driver rewrites the second
  // save's Idempotency-Key to the first save's (already-recorded) key while
  // the payload differs — the server answers 409 idempotency_payload_mismatch
  // and the SPA must display it accessibly.
  async payload_mismatch() {
    await login();
    await gotoTable();

    // First save records key K with payload V.
    await editButton(config.key, config.locale).click();
    let input = page.getByLabel(`Value for ${config.key} (${config.locale})`);
    await input.waitFor({ state: 'visible' });
    await input.fill(config.firstValue);
    await page.getByRole('button', { name: 'Save', exact: true }).click();
    await page.locator('.status-message').waitFor({ state: 'visible' });
    const firstKey = putKeys[0];
    check(
      'first_save_recorded',
      ULID_PATTERN.test(firstKey ?? ''),
      `key: ${firstKey}`,
    );
    captures.firstKey = firstKey ?? null;

    // Second save with a DIFFERENT value but the recorded key rewritten onto
    // the wire (simulating a stale-key client bug).
    await page.route('**/values/*', async (route) => {
      await route.continue({
        headers: { ...route.request().headers(), 'idempotency-key': firstKey },
      });
    });
    await editButton(config.key, config.locale).click();
    input = page.getByLabel(`Value for ${config.key} (${config.locale})`);
    await input.waitFor({ state: 'visible' });
    await input.fill(config.secondValue);
    await page.getByRole('button', { name: 'Save', exact: true }).click();

    await conflictAlert().waitFor({ state: 'visible' });
    const alertText = await conflictAlert().textContent();
    check(
      'payload_mismatch_alert_shown',
      alertText.includes('idempotency key reused'),
      `alert: ${alertText}`,
    );
    const active = await activeElementDescription();
    check(
      'payload_mismatch_alert_focused',
      active.includes('conflict-alert'),
      `activeElement=${active}`,
    );

    // R4 item 5: "Save as a new edit" reopens the editor with the draft
    // retained and focus in the input (the restart transition keeps the
    // draft but drops every retained credential — the next save generates a
    // fresh ULID).
    await page.getByRole('button', { name: 'Save as a new edit' }).click();
    const reopened = page.getByLabel(
      `Value for ${config.key} (${config.locale})`,
    );
    await reopened.waitFor({ state: 'visible' });
    const reopenedValue = await reopened.inputValue();
    const reopenedFocus = await page.evaluate(
      () => document.activeElement?.tagName ?? 'none',
    );
    check(
      'save_as_new_edit_reopens_draft',
      reopenedValue === config.secondValue && reopenedFocus === 'INPUT',
      `the editor reopened with the draft retained and focus in the input (value=${reopenedValue}, activeElement=${reopenedFocus})`,
    );
    await reopened.press('Escape');
  },

  // API-008 expiry 410, phase 1: save once and capture the SPA-generated key.
  async expiry_410_capture() {
    await login();
    await gotoTable();
    await editButton(config.key, config.locale).click();
    const input = page.getByLabel(`Value for ${config.key} (${config.locale})`);
    await input.waitFor({ state: 'visible' });
    await input.fill(config.draftValue);
    await page.getByRole('button', { name: 'Save', exact: true }).click();
    await page.locator('.status-message').waitFor({ state: 'visible' });
    check('edit_saved', putKeys.length === 1, `key: ${putKeys[0]}`);
    captures.idempotencyKey = putKeys[0] ?? null;
  },

  // API-008 expiry 410, phase 2 (after the Go case advanced the server clock
  // past the key's retention expiry): the rewritten expired key is rejected
  // 410 and the SPA displays it accessibly without re-executing the write.
  async expiry_410_verify() {
    await login();
    await gotoTable();
    await page.route('**/values/*', async (route) => {
      await route.continue({
        headers: {
          ...route.request().headers(),
          'idempotency-key': config.expiredKey,
        },
      });
    });
    await editButton(config.key, config.locale).click();
    const input = page.getByLabel(`Value for ${config.key} (${config.locale})`);
    await input.waitFor({ state: 'visible' });
    await input.fill(config.draftValue);
    await page.getByRole('button', { name: 'Save', exact: true }).click();

    await conflictAlert().waitFor({ state: 'visible' });
    const alertText = await conflictAlert().textContent();
    check(
      'expired_alert_shown',
      alertText.includes('idempotency key expired'),
      `alert: ${alertText}`,
    );
    check(
      'expired_never_reexecuted_text',
      alertText.includes('never silently re-executed') ||
        alertText.includes('never executed'),
      'the alert states the write was not applied',
    );
    const active = await activeElementDescription();
    check(
      'expired_alert_focused',
      active.includes('conflict-alert'),
      `activeElement=${active}`,
    );
  },

  // MAJOR-2: a REPLAYED recorded failure. The first save 409s (the Go case
  // commits a conflicting write at the pause) and the server RECORDS that
  // failure for the SPA's idempotency key; the driver aborts the first
  // response after route.fetch so the SPA sees an unknown outcome and
  // retains key+payload. The Retry resends the identical request and the
  // server replays the recorded failure as an idempotent-replay-v1 envelope
  // (originalStatus + failure.code, NO error object). The SPA must decode
  // failure.code and surface an accessible CONFLICT — not a generic error.
  async replayed_recorded_failure() {
    await login();
    await gotoTable();

    let interceptActive = true;
    await page.route('**/values/*', async (route) => {
      if (!interceptActive) {
        await route.continue();
        return;
      }
      // The server records the 409 failure; the SPA never sees the response.
      await route.fetch();
      await route.abort('failed');
    });

    await editButton(config.key, config.locale).click();
    const input = page.getByLabel(`Value for ${config.key} (${config.locale})`);
    await input.waitFor({ state: 'visible' });
    await input.fill(config.draftValue);

    await waitForContinue('before-save');

    await page.getByRole('button', { name: 'Save', exact: true }).click();
    const retryButton = page.getByRole('button', { name: 'Retry' });
    await retryButton.waitFor({ state: 'visible' });
    check(
      'retry_offered_after_network_failure',
      true,
      'the lost 409 response left the outcome unknown; the SPA retains key+payload',
    );

    interceptActive = false;
    await retryButton.click();

    // The replayed recorded failure must surface as an accessible conflict.
    await conflictAlert().waitFor({ state: 'visible' });
    const alertText = await conflictAlert().textContent();
    check(
      'replayed_failure_decoded_as_conflict',
      alertText.includes('Edit conflict'),
      `replayed failure decoded from failure.code (alert: ${alertText})`,
    );
    const active = await activeElementDescription();
    check(
      'replayed_conflict_alert_focused',
      active.includes('conflict-alert'),
      `activeElement=${active}`,
    );
    check(
      'server_value_shown',
      alertText.includes(config.conflictingValue),
      'the conflict read-back shows the current server value',
    );
    check(
      'same_key_retried',
      putKeys.length === 2 &&
        putKeys[0] === putKeys[1] &&
        ULID_PATTERN.test(putKeys[0] ?? ''),
      `keys: ${putKeys.join(', ')}`,
    );
    check(
      'same_payload_retried',
      putBodies.length === 2 && putBodies[0] === putBodies[1],
      'the retry payload is byte-identical',
    );
    captures.idempotencyKey = putKeys[0] ?? null;
  },

  // MAJOR-3: stale-CSRF recovery. The driver rewrites the FIRST PUT's
  // X-I18N-CSRF header to a garbage token — the server rejects it 403
  // permission_denied (the multi-tab stale-token rejection). The SPA must
  // refetch the session-bound token and retry the IDENTICAL request (same
  // idempotency key, same payload) exactly once.
  async csrf_stale_retry() {
    await login();
    await gotoTable();

    const putCsrfTokens = [];
    let staleNext = true;
    await page.route('**/values/*', async (route) => {
      const headers = { ...route.request().headers() };
      if (staleNext) {
        staleNext = false;
        headers['x-i18n-csrf'] = 'stale-garbage-token';
      }
      putCsrfTokens.push(headers['x-i18n-csrf'] ?? null);
      await route.continue({ headers });
    });

    await editButton(config.key, config.locale).click();
    const input = page.getByLabel(`Value for ${config.key} (${config.locale})`);
    await input.waitFor({ state: 'visible' });
    await input.fill(config.draftValue);
    await page.getByRole('button', { name: 'Save', exact: true }).click();

    await page.locator('.status-message').waitFor({ state: 'visible' });
    const notice = await page.locator('.status-message').textContent();
    check(
      'csrf_retry_succeeded',
      notice.includes('Saved'),
      `the refetched token retried the write successfully (notice: ${notice})`,
    );
    check(
      'two_puts_same_key',
      putKeys.length === 2 &&
        putKeys[0] === putKeys[1] &&
        ULID_PATTERN.test(putKeys[0] ?? ''),
      `keys: ${putKeys.join(', ')}`,
    );
    check(
      'same_payload_retried',
      putBodies.length === 2 && putBodies[0] === putBodies[1],
      'the retry payload is byte-identical',
    );
    check(
      'csrf_token_refetched',
      putCsrfTokens.length === 2 &&
        putCsrfTokens[0] === 'stale-garbage-token' &&
        typeof putCsrfTokens[1] === 'string' &&
        putCsrfTokens[1] !== '' &&
        putCsrfTokens[1] !== 'stale-garbage-token',
      `csrf tokens: ${putCsrfTokens.join(', ')}`,
    );
    captures.idempotencyKey = putKeys[0] ?? null;
  },

  // MAJOR-4: session expiry mid-edit. The Go case advances the server clock
  // past the session's absolute timeout at the pause; the save then 401s and
  // the CSRF refetch 401s too. The SPA must flip to the sign-in form with an
  // explicit message, move focus to the page heading (never the body), and
  // recover through re-authentication. The interrupted write never applies.
  async session_expiry_reauth() {
    await login();
    await gotoTable();

    await editButton(config.key, config.locale).click();
    const input = page.getByLabel(`Value for ${config.key} (${config.locale})`);
    await input.waitFor({ state: 'visible' });
    await input.fill(config.draftValue);

    await waitForContinue('before-save');

    await page.getByRole('button', { name: 'Save', exact: true }).click();

    const signInButton = page.getByRole('button', { name: 'Sign in' });
    await signInButton.waitFor({ state: 'visible' });
    check(
      'session_expiry_login_shown',
      true,
      'the SPA offers re-authentication after the session died mid-edit',
    );
    const errorText = await page.locator('.form-error').first().textContent();
    check(
      'session_expiry_message',
      (errorText ?? '').includes('session expired'),
      `explicit expiry message: ${errorText}`,
    );
    let focusOnHeading = true;
    try {
      await page.waitForFunction(
        () => document.activeElement?.tagName === 'H1',
        null,
        { timeout: 5_000 },
      );
    } catch {
      focusOnHeading = false;
    }
    const active = await activeElementDescription();
    check(
      'session_expiry_focus_heading',
      focusOnHeading,
      `focus moved to the page heading, not the body (activeElement=${active})`,
    );

    // Re-authenticate: the same client route reloads its data.
    await page.getByLabel('Email').fill(config.email);
    await page.getByLabel('Password').fill(config.password);
    await signInButton.click();
    await page.locator('table.translation-table').waitFor({ state: 'visible' });
    check(
      'reauth_restores_table',
      true,
      'the translation table is restored after re-authentication',
    );
    const originalCell = page.locator('td .cell-value', {
      hasText: config.originalValue,
    });
    check(
      'expired_write_not_applied',
      (await originalCell.count()) > 0,
      'the interrupted write never applied; the original value stands',
    );
  },

  // R2 FIX-1/FIX-2: pagination focus management on a result set larger than
  // one page. Proves: (1) exhausting Show more moves focus deliberately to
  // the status text instead of dropping it to the body when the button
  // disables under the reader's focus; (2) a post-save reload preserves the
  // reader's row window, so the edited row stays mounted and focus returns to
  // its Edit button.
  async pagination_focus() {
    await login();
    await gotoTable();

    const statusText = page.locator('.row-page-status p');
    await statusText.waitFor({ state: 'visible' });
    const firstPageText = await statusText.textContent();
    check(
      'pagination_region_shown',
      firstPageText.includes(
        `Showing ${config.pageSize} of ${config.totalKeys} keys`,
      ),
      `pagination status shows the first page (${firstPageText})`,
    );

    // Reveal every page; the final click disables the button under the
    // reader's focus.
    const clicks = Math.ceil(config.totalKeys / config.pageSize) - 1;
    for (let index = 0; index < clicks; index += 1) {
      await page.getByRole('button', { name: 'Show more rows' }).click();
    }
    const showMore = page.getByRole('button', { name: 'Show more rows' });
    await page.waitForFunction(
      () =>
        document.querySelector('.row-page-status button')?.disabled === true,
    );
    const exhaustedText = await statusText.textContent();
    check(
      'show_more_exhausts_with_disabled_button',
      exhaustedText.includes('All rows are shown') &&
        (await showMore.isDisabled()),
      `the region stays mounted with a disabled button (${exhaustedText})`,
    );

    // R2 FIX-1: focus moved deliberately to the status text — never the body.
    let focusOnStatus = true;
    try {
      await page.waitForFunction(
        () =>
          document.activeElement?.tagName === 'P' &&
          document.activeElement?.getAttribute('role') === 'status',
        null,
        { timeout: 5_000 },
      );
    } catch {
      focusOnStatus = false;
    }
    const activeAfterExhaust = await activeElementDescription();
    check(
      'show_more_exhaustion_focus',
      focusOnStatus,
      `focus moved to the pagination status text (activeElement=${activeAfterExhaust})`,
    );

    // R2 FIX-2: edit a row beyond the first page and save. The post-save
    // reload must preserve the row window (same filters), keep the row
    // mounted, and return focus to its Edit button.
    const deepEdit = editButton(config.deepKey, config.locale);
    await deepEdit.scrollIntoViewIfNeeded();
    await deepEdit.click();
    const input = page.getByLabel(
      `Value for ${config.deepKey} (${config.locale})`,
    );
    await input.waitFor({ state: 'visible' });
    await input.fill(config.draftValue);
    await input.press('Enter');
    await page.locator('.status-message').waitFor({ state: 'visible' });

    const windowPreserved = (await statusText.textContent()).includes(
      `Showing ${config.totalKeys} of ${config.totalKeys} keys`,
    );
    let focusReturned = true;
    try {
      await page.waitForFunction(
        (label) => document.activeElement?.getAttribute('aria-label') === label,
        `Edit ${config.deepKey} (${config.locale})`,
        { timeout: 5_000 },
      );
    } catch {
      focusReturned = false;
    }
    const activeAfterSave = await activeElementDescription();
    check(
      'pagination_preserved_after_save',
      windowPreserved &&
        focusReturned &&
        (await editButton(config.deepKey, config.locale).count()) > 0,
      `the row window survived the reload and focus returned to the edited cell (activeElement=${activeAfterSave})`,
    );

    // R3 FIX-3: deliberate IN-REGION focus (the pagination status text) must
    // not be yanked back on save completion either.
    let releaseSave2 = null;
    const saveGate2 = new Promise((resolve) => {
      releaseSave2 = resolve;
    });
    let holdNextPut2 = true;
    await page.route('**/values/*', async (route) => {
      if (holdNextPut2) {
        holdNextPut2 = false;
        await saveGate2;
      }
      await route.continue();
    });
    const secondEdit = editButton(config.secondKey, config.locale);
    await secondEdit.scrollIntoViewIfNeeded();
    await secondEdit.click();
    const input2 = page.getByLabel(
      `Value for ${config.secondKey} (${config.locale})`,
    );
    await input2.waitFor({ state: 'visible' });
    await input2.fill(config.secondDraftValue);
    await input2.press('Enter');
    await page.locator('.cell-editor p[role="status"]').waitFor({
      state: 'visible',
    });
    // Move focus deliberately to the pagination status text mid-write.
    await statusText.focus();
    releaseSave2();
    await page.locator('.status-message').waitFor({ state: 'visible' });
    const activeAfterSecond = await page.evaluate(() => {
      const element = document.activeElement;
      return element === null
        ? 'none'
        : `${element.tagName}.${element.className}`;
    });
    check(
      'in_region_focus_not_stolen',
      activeAfterSecond === 'P.row-page-status-text',
      `deliberate in-region focus survived the save completion (activeElement=${activeAfterSecond})`,
    );
    captures.deepKey = config.deepKey;
  },

  // R3 perf minor: the MAX_VISIBLE_ROWS cap path, on a result set larger
  // than the cap (seeded by the Go case between the two scenario runs).
  async pagination_cap() {
    await login();
    await gotoTable();

    const statusText = page.locator('.row-page-status-text');
    await statusText.waitFor({ state: 'visible' });
    const firstText = await statusText.textContent();
    check(
      'cap_grid_loaded',
      firstText.includes(`of ${config.totalKeys} keys`),
      `the grid loaded ${config.totalKeys} keys (${firstText})`,
    );

    // Click Show more until the cap disables the button, waiting for the
    // status text to update between clicks.
    for (let index = 0; index < config.capClicks; index += 1) {
      const before = await statusText.textContent();
      await page.getByRole('button', { name: 'Show more rows' }).click();
      await page.waitForFunction(
        (previous) =>
          document.querySelector('.row-page-status-text')?.textContent !==
          previous,
        before,
      );
    }
    const cappedText = await statusText.textContent();
    const showMore = page.getByRole('button', { name: 'Show more rows' });
    check(
      'cap_status_shown',
      cappedText.includes('Narrow the filters to see more') &&
        (await showMore.isDisabled()),
      `the cap status directs the reader to narrow filters (${cappedText})`,
    );
    let focusOnStatus = true;
    try {
      await page.waitForFunction(
        () =>
          document.activeElement?.classList.contains('row-page-status-text'),
        null,
        { timeout: 5_000 },
      );
    } catch {
      focusOnStatus = false;
    }
    const activeAtCap = await activeElementDescription();
    check(
      'cap_focus_on_status',
      focusOnStatus,
      `focus moved to the status text at the cap (activeElement=${activeAtCap})`,
    );
  },

  // R2 FIX-6: the conflict "Overwrite with my edit" flow keeps focus off the
  // body while the write is in flight. The alert unmounts and the editor
  // mounts directly into the saving state (disabled input), so the focusable
  // saving status takes focus.
  async overwrite_after_conflict() {
    await login();
    await gotoTable();

    await editButton(config.key, config.locale).click();
    const input = page.getByLabel(`Value for ${config.key} (${config.locale})`);
    await input.waitFor({ state: 'visible' });
    await input.fill(config.draftValue);

    await waitForContinue('before-save');

    await page.getByRole('button', { name: 'Save', exact: true }).click();
    await conflictAlert().waitFor({ state: 'visible' });
    check(
      'conflict_alert_shown',
      true,
      'the stale save surfaced the conflict alert with the overwrite action',
    );

    // Hold the overwrite PUT at the wire so the in-flight saving state is
    // observable.
    let releaseSave = null;
    const saveGate = new Promise((resolve) => {
      releaseSave = resolve;
    });
    let holdNextPut = true;
    await page.route('**/values/*', async (route) => {
      if (holdNextPut) {
        holdNextPut = false;
        await saveGate;
      }
      await route.continue();
    });

    await page.getByRole('button', { name: 'Overwrite with my edit' }).click();

    const savingStatus = page.locator('.cell-editor p[role="status"]');
    await savingStatus.waitFor({ state: 'visible' });
    const activeDuringSave = await activeElementDescription();
    check(
      'overwrite_save_focus_held',
      activeDuringSave.includes('editor-saving'),
      `focus held on the saving status during the overwrite write (activeElement=${activeDuringSave})`,
    );

    releaseSave();
    await page.locator('.status-message').waitFor({ state: 'visible' });
    const notice = await page.locator('.status-message').textContent();
    check(
      'overwrite_saved_notice',
      notice.includes('Saved'),
      `notice: ${notice}`,
    );
    const updated = page.locator('td .cell-value', {
      hasText: config.draftValue,
    });
    await updated.first().waitFor({ state: 'visible' });
    check(
      'overwrite_cell_updated',
      (await updated.count()) > 0,
      'the deliberate overwrite landed on top of the conflicting write',
    );
  },

  // R3 FIX-1 trigger 1: saving the LAST row matching the active filters
  // returns an empty result set — the whole table unmounts and the empty-state
  // message (role="status") takes focus instead of the body.
  async empty_result_focus() {
    await login();
    await gotoTable();

    // Isolate a single key with a single missing cell: the key prefix plus
    // the missing value-state filter leave exactly one editable cell.
    await applyFilters({ keyPrefix: config.keyPrefix, valueState: 'missing' });
    const edit = editButton(config.key, config.locale);
    await edit.waitFor({ state: 'visible' });
    await edit.click();
    const input = page.getByLabel(`Value for ${config.key} (${config.locale})`);
    await input.waitFor({ state: 'visible' });
    await input.fill(config.draftValue);
    await input.press('Enter');
    await page.locator('.status-message').waitFor({ state: 'visible' });

    const emptyState = page.locator('.grid-empty');
    await emptyState.waitFor({ state: 'visible' });
    check(
      'empty_state_shown',
      (await emptyState.getAttribute('role')) === 'status' &&
        ((await emptyState.textContent()) ?? '').includes(
          'No translation keys match',
        ),
      'the empty-result message renders as a focusable status region',
    );
    let focusOnEmpty = true;
    try {
      await page.waitForFunction(
        () => document.activeElement?.classList.contains('grid-empty'),
        null,
        { timeout: 5_000 },
      );
    } catch {
      focusOnEmpty = false;
    }
    const active = await activeElementDescription();
    check(
      'empty_state_focus',
      focusOnEmpty,
      `focus moved to the empty-state message when the table unmounted (activeElement=${active})`,
    );
  },

  // R3 FIX-1 trigger 2: the post-save reload FAILS — the table unmounts and
  // the error alert takes focus instead of the body. The save itself landed
  // before the reload failed (asserted server-side by the Go case).
  async reload_failure_focus() {
    await login();
    await gotoTable();

    await editButton(config.key, config.locale).click();
    const input = page.getByLabel(`Value for ${config.key} (${config.locale})`);
    await input.waitFor({ state: 'visible' });
    await input.fill(config.draftValue);

    // Abort the listCells reload that follows the save (PUTs pass through).
    let abortNextList = true;
    await page.route('**/namespaces/*/keys**', async (route) => {
      if (abortNextList && route.request().method() === 'GET') {
        abortNextList = false;
        await route.abort('failed');
        return;
      }
      await route.continue();
    });

    await input.press('Enter');
    const errorAlert = page.locator('.grid-region p[role="alert"]');
    await errorAlert.waitFor({ state: 'visible' });
    check(
      'reload_error_shown',
      ((await errorAlert.textContent()) ?? '').includes('Could not load'),
      'the failed reload renders the error alert inside the grid region',
    );
    let focusOnError = true;
    try {
      await page.waitForFunction(
        () =>
          document.activeElement?.getAttribute('role') === 'alert' &&
          document.activeElement?.classList.contains('form-error'),
        null,
        { timeout: 5_000 },
      );
    } catch {
      focusOnError = false;
    }
    const active = await activeElementDescription();
    check(
      'reload_error_focus',
      focusOnError,
      `focus moved to the error alert when the table unmounted (activeElement=${active})`,
    );

    // R4 item 8: the grid error state offers a Retry button — re-applying
    // unchanged filters would not retrigger the load, but Retry does. The
    // wire abort was one-shot, so the retry's reload succeeds and shows the
    // value the save landed before the reload failed.
    const retryButton = page.getByRole('button', { name: 'Retry' });
    await retryButton.waitFor({ state: 'visible' });
    await retryButton.click();
    await page.locator('table.translation-table').waitFor({ state: 'visible' });
    const recovered = page.locator('td .cell-value', {
      hasText: config.draftValue,
    });
    await recovered.first().waitFor({ state: 'visible' });
    check(
      'reload_retry_recovers',
      (await recovered.count()) > 0,
      'Retry reloads the grid and shows the saved value',
    );
  },

  // ---- P3-007 bulk workflow scenarios ----
  //
  // P3-007 round-1 (CRITICAL BUG 2): these scenarios call the PRODUCTION
  // API client (web/spa/api.ts) exposed on window.__i18nE2E by main.tsx —
  // the same createApiClient() instance the UI uses. They do NOT hand-roll
  // fetch calls. This proves the production client sends the correct
  // Content-Type, Accept, ULID idempotency key, and CSRF header, and
  // correctly classifies replay / 409 / 410 responses. The canonical upsert
  // body is built in Node with canonicalStringify (strict CJSONv1) and
  // passed to the client as a string, exactly as a real caller would.

  async bulk_snapshot_export() {
    await login();
    const result = await page.evaluate(
      async ({ app, env, format }) => {
        const { api } = window.__i18nE2E;
        const exported = await api.exportEnvironment(app, env, format);
        return {
          contentType: exported.contentType,
          contentRevision: exported.contentRevision,
          structureRevision: exported.structureRevision,
          etag: exported.etag,
          bodyLength: exported.body.length,
          bodyKind: (() => {
            try {
              return JSON.parse(exported.body).kind ?? '';
            } catch {
              return '';
            }
          })(),
        };
      },
      {
        app: config.application,
        env: config.environment,
        format: config.format ?? 'canonical-json',
      },
    );
    check(
      'bulk_export_completed',
      result.contentType !== '',
      `export contentType=${result.contentType}`,
    );
    check(
      'bulk_export_revision_headers',
      result.contentRevision !== '' &&
        result.structureRevision !== '' &&
        result.etag !== '',
      `contentRevision=${result.contentRevision} structureRevision=${result.structureRevision} etag=${result.etag}`,
    );
    check(
      'bulk_export_format_selected',
      result.contentType.includes(
        config.format === 'canonical-ndjson'
          ? 'canonical+ndjson'
          : 'canonical+json',
      ),
      `contentType=${result.contentType}`,
    );
    // Also prove the per-locale convenience export through the production
    // client.
    const localeResult = await page.evaluate(
      async ({ app, env }) => {
        const { api } = window.__i18nE2E;
        const exported = await api.exportLocale(app, env, 'en');
        return {
          contentType: exported.contentType,
          bodyLength: exported.body.length,
        };
      },
      { app: config.application, env: config.environment },
    );
    check(
      'bulk_locale_export_completed',
      localeResult.contentType.includes('application/json') &&
        localeResult.bodyLength > 0,
      `locale export contentType=${localeResult.contentType} bytes=${localeResult.bodyLength}`,
    );
  },

  async bulk_canonical_upsert() {
    await login();
    const idempotencyKey = await browserULID();
    const body = canonicalStringify({
      schemaVersion: 1,
      kind: 'upsert',
      target: {
        application: config.application,
        environment: config.environment,
      },
      expectedStructureRevision: '0',
      items: [
        {
          namespace: 'app',
          key: config.upsertKey,
          values: { en: config.upsertValue },
          baseRevisions: { en: '0' },
        },
      ],
    });
    const result = await page.evaluate(
      async ({ app, env, body, idemKey }) => {
        const { api } = window.__i18nE2E;
        const upserted = await api.bulkUpsert(
          app,
          env,
          body,
          'application/vnd.i18n.canonical+json; schema=1',
          { idempotencyKey: idemKey },
        );
        return {
          replayed: upserted.replayed,
          kind: upserted.kind,
          operation: upserted.operation,
          idempotencyKey: upserted.idempotencyKey,
          payloadHash: upserted.payloadHash,
        };
      },
      {
        app: config.application,
        env: config.environment,
        body,
        idemKey: idempotencyKey,
      },
    );
    check(
      'bulk_upsert_completed',
      result.kind === 'mutation-result',
      `kind=${result.kind}`,
    );
    check(
      'bulk_upsert_ulid_key_sent',
      /^[0-7][0-9A-HJKMNP-TV-Z]{25}$/.test(idempotencyKey) &&
        result.idempotencyKey === idempotencyKey,
      `client sent key ${result.idempotencyKey}, driver generated ${idempotencyKey}`,
    );
    check(
      'bulk_upsert_result_shown',
      result.operation !== '' && result.payloadHash !== '',
      `operation=${result.operation} payloadHash=${result.payloadHash}`,
    );
    captures.idempotencyKey = idempotencyKey;
  },

  async bulk_pagination() {
    await login();
    const result = await page.evaluate(
      async ({ app, env, keyPrefix }) => {
        const { api } = window.__i18nE2E;
        const cells = await api.listCells(app, env, 'app', {
          keyPrefix,
          locale: 'en',
        });
        return { count: cells.length, error: null };
      },
      {
        app: config.application,
        env: config.environment,
        keyPrefix: config.keyPrefix ?? '',
      },
    );
    check(
      'bulk_pagination_complete',
      result.error === null,
      result.error ?? 'pagination completed without errors',
    );
    check(
      'bulk_pagination_all_cells',
      result.count === (config.expectedCells ?? 0),
      `collected ${result.count} cells, want ${config.expectedCells ?? 0}`,
    );
  },

  async bulk_machine_readable() {
    await login();
    const idempotencyKey = await browserULID();
    const body = canonicalStringify({
      schemaVersion: 1,
      kind: 'upsert',
      target: {
        application: config.application,
        environment: config.environment,
      },
      expectedStructureRevision: '0',
      items: [
        {
          namespace: 'app',
          key: config.upsertKey,
          values: { en: config.upsertValue },
          baseRevisions: { en: '0' },
        },
      ],
    });
    const result = await page.evaluate(
      async ({ app, env, body, idemKey }) => {
        const { api } = window.__i18nE2E;
        const upserted = await api.bulkUpsert(
          app,
          env,
          body,
          'application/vnd.i18n.canonical+json; schema=1',
          { idempotencyKey: idemKey },
        );
        return {
          kind: upserted.kind,
          operation: upserted.operation,
          idempotencyKey: upserted.idempotencyKey,
          payloadHash: upserted.payloadHash,
          completedAt: upserted.completedAt,
          expiresAt: upserted.expiresAt,
        };
      },
      {
        app: config.application,
        env: config.environment,
        body,
        idemKey: idempotencyKey,
      },
    );
    check(
      'bulk_result_schema_version',
      result.kind === 'mutation-result',
      `kind=${result.kind}`,
    );
    check(
      'bulk_result_kind',
      result.operation === 'bulkUpsert',
      `operation=${result.operation}`,
    );
    check(
      'bulk_result_idempotency_key',
      result.idempotencyKey === idempotencyKey &&
        result.payloadHash !== '' &&
        result.completedAt !== '' &&
        result.expiresAt !== '',
      `idempotencyKey=${result.idempotencyKey} payloadHash=${result.payloadHash} completedAt=${result.completedAt} expiresAt=${result.expiresAt}`,
    );
  },

  async bulk_replay() {
    await login();
    const idempotencyKey = await browserULID();
    const body = canonicalStringify({
      schemaVersion: 1,
      kind: 'upsert',
      target: {
        application: config.application,
        environment: config.environment,
      },
      expectedStructureRevision: '0',
      items: [
        {
          namespace: 'app',
          key: config.upsertKey,
          values: { en: config.upsertValue },
          baseRevisions: { en: '0' },
        },
      ],
    });
    const callUpsert = async () =>
      page.evaluate(
        async ({ app, env, body, idemKey }) => {
          const { api } = window.__i18nE2E;
          const upserted = await api.bulkUpsert(
            app,
            env,
            body,
            'application/vnd.i18n.canonical+json; schema=1',
            { idempotencyKey: idemKey },
          );
          return {
            replayed: upserted.replayed,
            kind: upserted.kind,
          };
        },
        {
          app: config.application,
          env: config.environment,
          body,
          idemKey: idempotencyKey,
        },
      );

    const first = await callUpsert();
    const second = await callUpsert();
    check(
      'bulk_replay_detected',
      first.kind === 'mutation-result' &&
        !first.replayed &&
        second.kind === 'idempotent-replay' &&
        second.replayed,
      `first kind=${first.kind} replayed=${first.replayed}; second kind=${second.kind} replayed=${second.replayed}`,
    );
    check(
      'bulk_replay_same_key',
      second.kind === 'idempotent-replay',
      `second kind=${second.kind}`,
    );
    check(
      'bulk_replay_no_duplicate',
      first.kind === 'mutation-result' && second.kind === 'idempotent-replay',
      'first execution + replay, no duplicate write',
    );
  },

  async bulk_payload_mismatch() {
    await login();
    const idempotencyKey = await browserULID();
    const buildBody = (value) =>
      canonicalStringify({
        schemaVersion: 1,
        kind: 'upsert',
        target: {
          application: config.application,
          environment: config.environment,
        },
        expectedStructureRevision: '0',
        items: [
          {
            namespace: 'app',
            key: config.upsertKey,
            values: { en: value },
            baseRevisions: { en: '0' },
          },
        ],
      });
    const callUpsert = async (body) =>
      page.evaluate(
        async ({ app, env, body, idemKey }) => {
          const { api } = window.__i18nE2E;
          try {
            const upserted = await api.bulkUpsert(
              app,
              env,
              body,
              'application/vnd.i18n.canonical+json; schema=1',
              { idempotencyKey: idemKey },
            );
            return { ok: true, kind: upserted.kind, status: 200, code: '' };
          } catch (error) {
            return {
              ok: false,
              kind: '',
              status: error.status ?? 0,
              code: error.code ?? '',
            };
          }
        },
        {
          app: config.application,
          env: config.environment,
          body,
          idemKey: idempotencyKey,
        },
      );

    const first = await callUpsert(buildBody(config.firstValue));
    const second = await callUpsert(buildBody(config.secondValue));
    check(
      'bulk_mismatch_409_returned',
      first.ok &&
        !second.ok &&
        second.status === 409 &&
        second.code === 'idempotency_payload_mismatch',
      `first ok=${first.ok}; second status=${second.status} code=${second.code}`,
    );
    check(
      'bulk_mismatch_error_classified',
      second.code === 'idempotency_payload_mismatch',
      `code=${second.code} (ApiError classification)`,
    );
  },

  async bulk_expiry_capture() {
    await login();
    const idempotencyKey = await browserULID();
    const body = canonicalStringify({
      schemaVersion: 1,
      kind: 'upsert',
      target: {
        application: config.application,
        environment: config.environment,
      },
      expectedStructureRevision: '0',
      items: [
        {
          namespace: 'app',
          key: config.upsertKey,
          values: { en: config.upsertValue },
          baseRevisions: { en: '0' },
        },
      ],
    });
    const result = await page.evaluate(
      async ({ app, env, body, idemKey }) => {
        const { api } = window.__i18nE2E;
        const upserted = await api.bulkUpsert(
          app,
          env,
          body,
          'application/vnd.i18n.canonical+json; schema=1',
          { idempotencyKey: idemKey },
        );
        return { kind: upserted.kind, idempotencyKey: upserted.idempotencyKey };
      },
      {
        app: config.application,
        env: config.environment,
        body,
        idemKey: idempotencyKey,
      },
    );
    check(
      'bulk_upsert_completed',
      result.kind === 'mutation-result',
      `kind=${result.kind}`,
    );
    captures.idempotencyKey = idempotencyKey;
  },

  async bulk_expiry_verify() {
    await login();
    const body = canonicalStringify({
      schemaVersion: 1,
      kind: 'upsert',
      target: {
        application: config.application,
        environment: config.environment,
      },
      expectedStructureRevision: '0',
      items: [
        {
          namespace: 'app',
          key: config.upsertKey,
          values: { en: config.upsertValue },
          baseRevisions: { en: '0' },
        },
      ],
    });
    const result = await page.evaluate(
      async ({ app, env, body, expiredKey }) => {
        const { api } = window.__i18nE2E;
        try {
          await api.bulkUpsert(
            app,
            env,
            body,
            'application/vnd.i18n.canonical+json; schema=1',
            { idempotencyKey: expiredKey },
          );
          return { status: 200, code: '', replayed: false };
        } catch (error) {
          return {
            status: error.status ?? 0,
            code: error.code ?? '',
            replayed: error.replayed ?? false,
          };
        }
      },
      {
        app: config.application,
        env: config.environment,
        body,
        expiredKey: config.expiredKey,
      },
    );
    check(
      'bulk_expired_410_returned',
      result.status === 410 && result.code === 'idempotency_key_expired',
      `status=${result.status} code=${result.code}`,
    );
    check(
      'bulk_expired_never_reexecuted',
      !result.replayed,
      `replayed=${result.replayed} (must be false for a fresh 410)`,
    );
  },

  // P4-008 CLT-003/CLT-006/DFF-004: the full diff review inspection through
  // the real bundle — keyboard-operable preview, text (non-color) change
  // cues, paginated details with partial-values reassembly (contract item
  // (b)), key summaries, and the full export.
  async diff_review_inspection() {
    await login();
    await gotoReview();
    await selectReviewKind('diff');
    await page.getByLabel('Source environment').selectOption(config.source);
    await page.getByLabel('Target environment').selectOption(config.target);
    await page.getByLabel('Details page size').selectOption(config.pageSize);

    // CLT-006 keyboard operability: the preview runs from the keyboard —
    // focus the button and activate it with Enter.
    await page.getByRole('button', { name: 'Run preview' }).focus();
    await page.keyboard.press('Enter');
    await page.getByRole('heading', { name: 'Review result' }).waitFor();
    check(
      'preview_keyboard_operable',
      true,
      'Enter on the focused Run preview button issued the preview',
    );

    // Deliberate focus management: the completed preview moves focus to the
    // result heading, never the document body (WCAG 2.4.3).
    const focused = await activeElementDescription();
    check(
      'review_result_focused',
      focused.includes('review-result-heading'),
      `focus after the preview is on the result heading (activeElement=${focused})`,
    );

    // Summary counts as text.
    const summaryText = await page
      .locator('.review-summary-counts')
      .first()
      .textContent();
    check(
      'summary_counts_text',
      summaryText.includes(`+ creation: ${config.summaryCreations}`) &&
        summaryText.includes(`− deletion: ${config.summaryDeletions}`) &&
        summaryText.includes(
          `~ modification: ${config.summaryModifications}`,
        ) &&
        summaryText.includes(`= unchanged: ${config.summaryUnchanged}`),
      `summary: ${summaryText}`,
    );

    // Non-color cues: every rendered change badge carries its meaning as
    // visible text (the word + sign), never color alone (WCAG 1.4.1).
    const badgeTexts = await page.locator('.change-badge').allTextContents();
    check(
      'non_color_change_cues',
      badgeTexts.length > 0 &&
        badgeTexts.every((text) =>
          [
            '+ creation',
            '− deletion',
            '~ modification',
            '= unchanged',
          ].includes(text.trim()),
        ),
      `badges: ${badgeTexts.join(' | ')}`,
    );

    // The first details page (page size 2) shows the first two delta cells.
    const firstPageRows = await page.locator('.review-details > li').count();
    check(
      'details_first_page_shown',
      firstPageRows === 2,
      `first page rows: ${firstPageRows}`,
    );

    // Partial-values reassembly (contract item (b)): span.key's three cells
    // (de, en, fr) cross the page boundary at page size 2 — the key appears
    // on two pages with PARTIAL values arrays and the UI must merge the
    // occurrences into one complete row.
    const spanRow = page.locator('.review-details > li', {
      hasText: config.spanKey,
    });
    await page.getByRole('button', { name: 'Load more details' }).click();
    await spanRow.waitFor();
    await page.getByRole('button', { name: 'Load more details' }).click();
    await page
      .getByRole('button', { name: 'Load more details' })
      .waitFor({ state: 'detached' });
    // F-2 (fix round): STRICT single-match — the reassembly must render ONE
    // merged row for the key whose cells span pages. A multi-match locator
    // with aggregated allTextContents would pass on an append-instead-of-merge
    // regression (two partial rows), so the row count is asserted first and
    // gates the cell assertion.
    const spanRowCount = await spanRow.count();
    check(
      'partial_values_single_row',
      spanRowCount === 1,
      `span.key rows after reassembly: ${spanRowCount} (must be exactly 1 merged row)`,
    );
    const spanCells = await spanRow.locator('ul > li').allTextContents();
    check(
      'partial_values_reassembled',
      spanRowCount === 1 &&
        spanCells.length === config.spanLocales.length &&
        config.spanLocales.every((locale) =>
          spanCells.some((text) => text.includes(locale)),
        ),
      `span.key cells after reassembly: ${spanCells.join(' | ')}`,
    );
    // No duplicate rows anywhere: every loaded key renders exactly once
    // (an append-instead-of-merge regression inflates this count).
    const totalDetailRows = await page.locator('.review-details > li').count();
    check(
      'details_no_duplicate_rows',
      totalDetailRows === config.totalDetailRows,
      `detail rows after all pages: ${totalDetailRows} (want ${config.totalDetailRows})`,
    );

    // Key summaries paginate independently (5 keys at page size 2).
    await page.getByRole('button', { name: 'Load key summaries' }).click();
    await page.waitForFunction(
      () => document.querySelectorAll('.review-keys > li').length === 2,
    );
    await page.getByRole('button', { name: 'Load more key summaries' }).click();
    await page.waitForFunction(
      () => document.querySelectorAll('.review-keys > li').length === 4,
    );
    await page.getByRole('button', { name: 'Load more key summaries' }).click();
    await page.waitForFunction(
      (total) =>
        document.querySelectorAll('.review-keys > li').length === total,
      config.totalKeys,
    );
    check(
      'key_summaries_loaded',
      true,
      `${config.totalKeys} key summary rows loaded across pages`,
    );

    // The receipt-bound full export renders the complete document — F-3
    // (fix round): as INSPECTABLE CONTENT (the actual detail rows with
    // their per-locale values and the actual key summaries), not just a
    // counts line. These content assertions are the mutation-check target:
    // a counts-only export render fails them.
    await page.getByRole('button', { name: 'Load full export' }).click();
    await page.getByRole('heading', { name: 'Full diff export' }).waitFor();
    const exportText = await page.locator('.review-export').textContent();
    check(
      'full_export_loaded',
      exportText.includes(`${config.totalKeys} key summaries`),
      `export: ${exportText}`,
    );
    const exportDetailRows = await page
      .locator('.review-export .review-details > li')
      .count();
    const exportKeyRows = await page
      .locator('.review-export .review-keys > li')
      .count();
    check(
      'full_export_content_rows',
      exportDetailRows === config.totalDetailRows &&
        exportKeyRows === config.totalKeys,
      `export rows: ${exportDetailRows} detail / ${exportKeyRows} key (want ${config.totalDetailRows} / ${config.totalKeys})`,
    );
    check(
      'full_export_content_values',
      config.exportMustInclude.every((text) => exportText.includes(text)),
      `export content must include ${JSON.stringify(config.exportMustInclude)}`,
    );

    const resultText = await page
      .locator('section[aria-labelledby="review-result-heading"]')
      .textContent();
    check(
      'receipt_expiry_shown',
      resultText.includes('valid 900 seconds'),
      'the receipt expiry is surfaced as text',
    );

    await checkAxe('axe_review_result');
  },

  // P4-008 CLT-003/DFF-004/DFF-006/API-008: the copy preview of the target
  // from its immediate predecessor, the apply with the receipt + fresh ULID
  // key, and the P3-001 conditional snapshot refresh (200 after the apply,
  // 304 on an immediate second refresh).
  async copy_apply_snapshot_refresh() {
    await login();
    await gotoReview();
    await selectReviewKind('copy');
    const setupText = await page
      .locator('section[aria-labelledby="review-setup-heading"]')
      .textContent();
    check(
      'copy_predecessor_shown',
      setupText.includes(config.source),
      `setup text names the predecessor ${config.source}`,
    );
    // Page size 2 forces the copy preview's delta cells across a page
    // boundary so the cursor continuation leg below exercises the
    // copy-family continuation path (re-POST with cursor + fresh ULID +
    // receipt, adopting the re-issued receipt).
    await page.getByLabel('Details page size').selectOption(config.pageSize);
    await runPreviewAndWait();
    // Final-polish strict assertion (D-41): ReviewSummaryCounts renders all
    // four labels UNCONDITIONALLY, so a label-presence check cannot fail on
    // wrong counts — assert the EXACT per-count texts of the seeded
    // scenario (key-level summary per D-21: farewell = creation, greeting =
    // modification, nothing deleted or unchanged). Whitespace is normalized
    // on both sides (JSX text nuances), but the comparison is exact, so a
    // wrong-count regression — including 10 vs 1 — fails.
    const summaryItems = (
      await page
        .locator('.review-summary-counts')
        .first()
        .locator('li')
        .allTextContents()
    ).map((text) => text.replace(/\s+/g, ' ').trim());
    const expectedSummary = [
      `+ creation: ${config.summaryCreations}`,
      `− deletion: ${config.summaryDeletions}`,
      `~ modification: ${config.summaryModifications}`,
      `= unchanged: ${config.summaryUnchanged}`,
    ];
    check(
      'preview_summary_shown',
      JSON.stringify(summaryItems) === JSON.stringify(expectedSummary),
      `summary items: ${JSON.stringify(summaryItems)} (want exactly ${JSON.stringify(expectedSummary)})`,
    );

    // Fix-round ux minor: while detail pages remain unloaded, Apply is
    // disabled with an explanatory cue and the partial-rows cue is shown —
    // the review must cover the complete change set before it is applied.
    const applyButton = page.getByRole('button', {
      name: 'Apply',
      exact: true,
    });
    const gateCue = await page.locator('.review-apply-gate-cue').textContent();
    const partialCue = await page.locator('.review-partial-cue').textContent();
    check(
      'apply_gated_until_pages_loaded',
      (await applyButton.isDisabled()) &&
        gateCue.includes(
          'Apply is disabled until every detail page is loaded',
        ) &&
        partialCue.includes('Some loaded rows may be partial'),
      `apply disabled=${await applyButton.isDisabled()} gate cue: ${gateCue}`,
    );

    // ---- Copy cursor-continuation leg (D-06, fix-round minor) ----
    // Page 1 holds the first two delta cells; the continuation re-POSTs the
    // preview with the cursor, a FRESH ULID key, and the session receipt,
    // then the SPA adopts the re-issued receipt.
    const issuancePreview = reviewRequests[reviewRequests.length - 1];
    const issuanceReceipts = await reviewResponseReceipts();
    const issuanceReceipt =
      issuanceReceipts[issuanceReceipts.length - 1]?.receipt ?? null;
    check(
      'copy_preview_issuance_captured',
      issuancePreview !== undefined &&
        issuancePreview.kind === 'preview' &&
        ULID_PATTERN.test(issuancePreview.key ?? '') &&
        RECEIPT_PATTERN.test(issuanceReceipt ?? ''),
      `issuance key=${issuancePreview?.key} receipt=${issuanceReceipt}`,
    );

    await page.getByRole('button', { name: 'Load more details' }).click();
    await page
      .getByRole('button', { name: 'Load more details' })
      .waitFor({ state: 'detached' });

    const previews = reviewRequests.filter((entry) => entry.kind === 'preview');
    const continuation = previews[previews.length - 1];
    check(
      'copy_continuation_fresh_key',
      previews.length === 2 &&
        continuation !== undefined &&
        ULID_PATTERN.test(continuation.key ?? '') &&
        continuation.key !== issuancePreview.key,
      `continuation key=${continuation?.key} (issuance ${issuancePreview?.key})`,
    );
    check(
      'copy_continuation_receipt_presented',
      continuation !== undefined &&
        continuation.receipt === issuanceReceipt &&
        continuation.url.includes('cursor='),
      `continuation receipt=${continuation?.receipt} url=${continuation?.url}`,
    );
    check(
      'copy_continuation_body_identical',
      continuation !== undefined && continuation.body === issuancePreview.body,
      'the continuation re-sends the byte-identical preview body (only the cursor query differs)',
    );
    const continuationReceipts = await reviewResponseReceipts();
    const reissuedReceipt =
      continuationReceipts[continuationReceipts.length - 1]?.receipt ?? null;
    check(
      'copy_continuation_reissues_receipt',
      RECEIPT_PATTERN.test(reissuedReceipt ?? '') &&
        reissuedReceipt !== issuanceReceipt,
      `re-issued receipt=${reissuedReceipt} (issuance ${issuanceReceipt})`,
    );

    // The continuation page merges into the reassembled rows: the greeting
    // key's cells (de on page 1, en on page 2) render as ONE complete row.
    const greetingRow = page.locator('.review-details > li', {
      hasText: config.mergedKey,
    });
    const greetingRowCount = await greetingRow.count();
    const greetingCells = await greetingRow
      .locator('ul > li')
      .allTextContents();
    check(
      'copy_continuation_reassembles',
      greetingRowCount === 1 &&
        greetingCells.length === config.mergedLocales.length &&
        config.mergedLocales.every((locale) =>
          greetingCells.some((text) => text.includes(locale)),
        ),
      `greeting rows=${greetingRowCount} cells: ${greetingCells.join(' | ')}`,
    );
    // With every page loaded the gate lifts and the cues clear.
    check(
      'apply_enabled_after_all_pages',
      (await applyButton.isEnabled()) &&
        (await page.locator('.review-apply-gate-cue').count()) === 0 &&
        (await page.locator('.review-partial-cue').count()) === 0,
      'Apply enables and the partial-pages cues clear once every page is loaded',
    );

    // Hold the authorized REST snapshot before the apply.
    await page.getByRole('button', { name: 'Load snapshot' }).click();
    await page
      .locator('p[role="status"]', {
        hasText: 'Snapshot loaded at content revision',
      })
      .waitFor();
    check('snapshot_loaded', true, 'snapshot loaded with its ETag held');

    await page.getByRole('button', { name: 'Apply', exact: true }).click();
    await page.locator('p[role="status"]', { hasText: 'Applied' }).waitFor();
    const apply = applyRequests()[0];
    check(
      'apply_receipt_and_key_sent',
      apply !== undefined &&
        ULID_PATTERN.test(apply.key ?? '') &&
        RECEIPT_PATTERN.test(apply.receipt ?? '') &&
        apply.contentType === CANONICAL_JSON_CONTENT_TYPE,
      `apply headers: key=${apply?.key} receipt=${apply?.receipt} contentType=${apply?.contentType}`,
    );
    // D-06 adoption: the apply carries the RE-ISSUED receipt from the
    // continuation response, not the issuance receipt.
    check(
      'apply_adopts_reissued_receipt',
      apply !== undefined &&
        apply.receipt === reissuedReceipt &&
        apply.receipt !== issuanceReceipt,
      `apply receipt=${apply?.receipt} (re-issued ${reissuedReceipt}, issuance ${issuanceReceipt})`,
    );
    check('applied_notice_shown', true, 'the applied notice rendered');
    const focused = await activeElementDescription();
    check(
      'applied_notice_focused',
      focused.includes('[role=status]') && focused.includes('Applied'),
      `activeElement=${focused}`,
    );

    // D-8: the post-apply conditional refresh answers 200 (the apply
    // advanced the target revision) and replaces the held snapshot.
    await page
      .locator('p[role="status"]', {
        hasText: 'Snapshot updated to content revision',
      })
      .waitFor();
    check(
      'snapshot_refreshed_after_apply',
      true,
      'the post-apply refresh replaced the snapshot',
    );

    // An immediate second refresh with the new ETag answers 304.
    await page.getByRole('button', { name: 'Refresh snapshot' }).click();
    const unchanged = page.locator('p[role="status"]', {
      hasText: 'Snapshot unchanged',
    });
    await unchanged.waitFor();
    check(
      'snapshot_unchanged_304',
      (await unchanged.textContent()).includes('304'),
      `notice: ${await unchanged.textContent()}`,
    );

    await checkAxe('axe_review_result');
  },

  // P4-008 CLT-003/DFF-004/DFF-007/API-008: the exact-replace review —
  // assemble the desired state from the current grid, edit it canonically,
  // preview desired→current, and apply the EXACT bytes the preview was
  // issued over.
  async exact_replace_apply() {
    await login();
    await gotoReview();
    await selectReviewKind('exact-replace');
    // Page size 2 forces the exact-replace delta cells across a page
    // boundary so the cursor continuation leg below exercises the
    // exact-replace continuation path.
    await page.getByLabel('Details page size').selectOption(config.pageSize);
    await page.getByRole('button', { name: 'Assemble desired state' }).click();
    const textarea = page.getByLabel('Desired state (canonical JSON)');
    await page.waitForFunction(() => {
      const element = document.getElementById('desired-state');
      return (
        element !== null && element.value.includes('"kind":"desired-state"')
      );
    });
    const assembled = await textarea.inputValue();
    check(
      'desired_state_assembled',
      assembled.includes('"kind":"desired-state"') &&
        assembled.includes(config.modifiedKey),
      'the assembled canonical desired-state document fills the textarea',
    );

    // Edit the desired state: modify one value, delete one key, create one
    // key — keeping the canonical invariants (sorted keys, exact locale set).
    const desired = JSON.parse(assembled);
    const appNamespace = desired.namespaces.find((ns) => ns.slug === 'app');
    const greeting = appNamespace.keys.find(
      (entry) => entry.key === config.modifiedKey,
    );
    greeting.values.en = config.modifiedValue;
    appNamespace.keys = appNamespace.keys.filter(
      (entry) => entry.key !== config.deletedKey,
    );
    const created = { key: config.createdKey, values: {} };
    for (const locale of desired.locales) {
      created.values[locale] = locale === 'en' ? config.createdValue : null;
    }
    appNamespace.keys.push(created);
    appNamespace.keys.sort((a, b) =>
      a.key < b.key ? -1 : a.key > b.key ? 1 : 0,
    );
    const edited = canonicalStringify(desired);
    await textarea.fill(edited);
    check(
      'desired_state_edited',
      (await textarea.inputValue()) === edited,
      'the edited canonical document is in the textarea',
    );

    await runPreviewAndWait();
    const summaryText = await page
      .locator('.review-summary-counts')
      .first()
      .textContent();
    check(
      'preview_summary_shown',
      summaryText.includes('~ modification') &&
        summaryText.includes('− deletion') &&
        summaryText.includes('+ creation'),
      `summary: ${summaryText}`,
    );

    // ---- Exact-replace cursor-continuation leg (D-06, fix-round minor) ----
    const issuancePreview = reviewRequests[reviewRequests.length - 1];
    const issuanceReceipts = await reviewResponseReceipts();
    const issuanceReceipt =
      issuanceReceipts[issuanceReceipts.length - 1]?.receipt ?? null;
    await page.getByRole('button', { name: 'Load more details' }).click();
    await page
      .getByRole('button', { name: 'Load more details' })
      .waitFor({ state: 'detached' });
    const continuationPreviews = reviewRequests.filter(
      (entry) =>
        entry.kind === 'preview' && entry.url.includes('exact-replace'),
    );
    const continuation = continuationPreviews[continuationPreviews.length - 1];
    check(
      'exact_continuation_fresh_key',
      continuationPreviews.length === 2 &&
        continuation !== undefined &&
        ULID_PATTERN.test(continuation.key ?? '') &&
        continuation.key !== issuancePreview.key,
      `continuation key=${continuation?.key} (issuance ${issuancePreview?.key})`,
    );
    check(
      'exact_continuation_receipt_presented',
      continuation !== undefined &&
        continuation.receipt === issuanceReceipt &&
        continuation.url.includes('cursor='),
      `continuation receipt=${continuation?.receipt} url=${continuation?.url}`,
    );
    check(
      'exact_continuation_body_identical',
      continuation !== undefined && continuation.body === issuancePreview.body,
      'the continuation re-sends the byte-identical desired-state bytes',
    );
    const continuationReceipts = await reviewResponseReceipts();
    const reissuedReceipt =
      continuationReceipts[continuationReceipts.length - 1]?.receipt ?? null;
    check(
      'exact_continuation_reissues_receipt',
      RECEIPT_PATTERN.test(reissuedReceipt ?? '') &&
        reissuedReceipt !== issuanceReceipt,
      `re-issued receipt=${reissuedReceipt} (issuance ${issuanceReceipt})`,
    );

    await page.getByRole('button', { name: 'Apply', exact: true }).click();
    await page.locator('p[role="status"]', { hasText: 'Applied' }).waitFor();
    const applies = applyRequests().filter((entry) =>
      entry.url.includes('exact-replace'),
    );
    const previews = reviewRequests.filter(
      (entry) =>
        entry.kind === 'preview' && entry.url.includes('exact-replace'),
    );
    const apply = applies[applies.length - 1];
    const preview = previews[previews.length - 1];
    check(
      'apply_receipt_and_key_sent',
      apply !== undefined &&
        ULID_PATTERN.test(apply.key ?? '') &&
        RECEIPT_PATTERN.test(apply.receipt ?? '') &&
        apply.contentType === CANONICAL_JSON_CONTENT_TYPE &&
        preview !== undefined &&
        apply.body === preview.body,
      'the apply sends the EXACT canonical bytes the preview was issued over, with the receipt and a fresh ULID key',
    );
    // D-06 adoption: the apply carries the RE-ISSUED receipt from the
    // continuation response, not the issuance receipt.
    check(
      'apply_adopts_reissued_receipt',
      apply !== undefined &&
        apply.receipt === reissuedReceipt &&
        apply.receipt !== issuanceReceipt,
      `apply receipt=${apply?.receipt} (re-issued ${reissuedReceipt}, issuance ${issuanceReceipt})`,
    );
    check('applied_notice_shown', true, 'the applied notice rendered');
    await checkAxe('axe_review_result');
  },

  // P4-008 CLT-006/DFF-004/API-008: a concurrent write between preview and
  // apply makes the apply 409; the SPA surfaces an accessible stale alert
  // whose only resolution is a fresh review, which then recovers.
  async stale_409_fresh_review() {
    await login();
    await gotoReview();
    await selectReviewKind('copy');
    await runPreviewAndWait();
    await waitForContinue('before-apply');
    await page.getByRole('button', { name: 'Apply', exact: true }).click();
    const alert = reviewAlert();
    await alert.waitFor();
    const alertText = await alert.textContent();
    check(
      'stale_alert_shown',
      /The review is stale \(/.test(alertText),
      `alert: ${alertText}`,
    );
    check(
      'stale_alert_role',
      (await alert.getAttribute('role')) === 'alert',
      'role=alert',
    );
    const focused = await activeElementDescription();
    check(
      'stale_alert_focused',
      focused.includes('review-alert'),
      `activeElement=${focused}`,
    );
    check(
      'stale_code_text_not_color_only',
      /receipt_stale|revision_conflict|receipt_hash_mismatch|receipt_expired/.test(
        alertText,
      ),
      'the rejection code is carried as text',
    );
    await checkAxe('axe_stale_alert');
    const freshButton = page.getByRole('button', {
      name: 'Start a fresh review',
    });
    check(
      'fresh_review_offered',
      (await freshButton.count()) === 1,
      'the fresh-review resolution is offered',
    );
    await freshButton.click();
    await page
      .getByRole('heading', { name: 'Review result' })
      .waitFor({ state: 'detached' });
    // F-4 (fix round): the fresh-review transition unmounts the result
    // section and its alert — focus must move to the setup heading, never
    // the document body.
    const focusedAfterFresh = await activeElementDescription();
    check(
      'fresh_review_focus_rescued',
      focusedAfterFresh.includes('review-setup-heading'),
      `activeElement after the fresh-review click=${focusedAfterFresh}`,
    );
    await runPreviewAndWait();
    check(
      'fresh_review_recovers',
      true,
      'a fresh preview issued a new session',
    );
    await page.getByRole('button', { name: 'Apply', exact: true }).click();
    await page.locator('p[role="status"]', { hasText: 'Applied' }).waitFor();
    check('applied_after_fresh_review', true, 'the fresh review apply landed');
  },

  // P4-008 API-008: the apply commits but its response is lost; the SPA
  // retains the exact key and payload, and the retry replays the recorded
  // result instead of duplicating the apply.
  async apply_replay_original_result() {
    await login();
    await gotoReview();
    await selectReviewKind('copy');
    await runPreviewAndWait();

    let interceptActive = true;
    await page.route('**/copy-previous:apply', async (route) => {
      if (!interceptActive) {
        await route.continue();
        return;
      }
      // Send the request to the real server (it commits), then abort the
      // response so the page observes a network failure with unknown outcome.
      await route.fetch();
      await route.abort('failed');
    });

    await page.getByRole('button', { name: 'Apply', exact: true }).click();
    const alert = reviewAlert();
    await alert.waitFor();
    const alertText = await alert.textContent();
    check(
      'retry_offered_after_network_failure',
      alertText.includes('Apply outcome unknown'),
      `alert: ${alertText}`,
    );
    const focused = await activeElementDescription();
    check(
      'retry_alert_focused',
      focused.includes('review-alert'),
      `activeElement=${focused}`,
    );

    interceptActive = false;
    await page.getByRole('button', { name: 'Retry' }).click();
    const notice = page.locator('p[role="status"]', { hasText: 'replayed' });
    await notice.waitFor();
    const noticeText = await notice.textContent();
    check(
      'replayed_notice_shown',
      noticeText.includes('no duplicate apply'),
      `notice: ${noticeText}`,
    );
    // D-09 (fix round): the replay notice shows the ORIGINAL recorded
    // result — the original status and the operation — not a fixed
    // sentence (the case name apply_replay_original_result now proves what
    // it states).
    check(
      'replayed_original_result_shown',
      /original status \d+/.test(noticeText) &&
        /operation [A-Za-z]+/.test(noticeText),
      `notice: ${noticeText}`,
    );

    const applies = applyRequests();
    check(
      'same_key_retried',
      applies.length === 2 &&
        applies[0].key === applies[1].key &&
        ULID_PATTERN.test(applies[0].key ?? ''),
      `keys: ${applies.map((entry) => entry.key).join(', ')}`,
    );
    check(
      'same_payload_retried',
      applies.length === 2 && applies[0].body === applies[1].body,
      'the retry payload is byte-identical',
    );
    captures.applyKey = applies[0]?.key ?? null;
    await checkAxe('axe_review_result');
  },

  // P4-008 API-008: a second apply carrying the FIRST apply's recorded key
  // with different payload bytes is rejected 409 idempotency_payload_mismatch
  // and the SPA displays the mismatch accessibly.
  async payload_mismatch_409() {
    await login();
    await gotoReview();
    await selectReviewKind('copy');
    await runPreviewAndWait();
    await page.getByRole('button', { name: 'Apply', exact: true }).click();
    await page.locator('p[role="status"]', { hasText: 'Applied' }).waitFor();
    const firstKey = applyRequests()[0]?.key ?? null;
    check(
      'first_apply_recorded',
      ULID_PATTERN.test(firstKey ?? ''),
      `first apply key: ${firstKey}`,
    );
    captures.firstKey = firstKey;

    // A fresh review issues a new session (new receipt, current revisions).
    await page.getByRole('button', { name: 'Start a fresh review' }).click();
    await page
      .getByRole('heading', { name: 'Review result' })
      .waitFor({ state: 'detached' });
    await runPreviewAndWait();

    // Rewrite the second apply's Idempotency-Key to the recorded first key
    // while the payload differs (simulating a stale-key client bug).
    await page.route('**/copy-previous:apply', async (route) => {
      await route.continue({
        headers: {
          ...route.request().headers(),
          'idempotency-key': firstKey,
        },
      });
    });
    await page.getByRole('button', { name: 'Apply', exact: true }).click();
    const alert = reviewAlert();
    await alert.waitFor();
    const alertText = await alert.textContent();
    check(
      'mismatch_alert_shown',
      alertText.includes('Idempotency key reused with a different payload'),
      `alert: ${alertText}`,
    );
    const focused = await activeElementDescription();
    check(
      'mismatch_alert_focused',
      focused.includes('review-alert'),
      `activeElement=${focused}`,
    );
    check(
      'mismatch_text_not_color_only',
      alertText.includes('nothing was applied'),
      'the rejection meaning is carried as text',
    );
    check(
      'fresh_review_offered',
      (await page
        .getByRole('button', { name: 'Start a fresh review' })
        .count()) === 1,
      'the fresh-review resolution is offered',
    );
    await checkAxe('axe_mismatch_alert');
  },

  // P4-008 API-008 expiry, phase 1: preview + apply once and capture the
  // SPA-generated apply key.
  async expired_key_capture() {
    await login();
    await gotoReview();
    await selectReviewKind('copy');
    await runPreviewAndWait();
    await page.getByRole('button', { name: 'Apply', exact: true }).click();
    await page.locator('p[role="status"]', { hasText: 'Applied' }).waitFor();
    const key = applyRequests()[0]?.key ?? null;
    check(
      'first_apply_recorded',
      ULID_PATTERN.test(key ?? ''),
      `apply key: ${key}`,
    );
    check('applied_notice_shown', true, 'the phase-1 apply landed');
    captures.applyKey = key;
  },

  // P4-008 API-008 expiry, phase 2: at the advanced clock the apply carries
  // the EXPIRED phase-1 key (rewritten onto the wire) and is rejected 410;
  // the SPA displays the expiry accessibly and the fresh-key recovery
  // re-applies the same still-valid session with a fresh ULID.
  async expired_key_410_recovery() {
    await login();
    await gotoReview();
    await selectReviewKind('copy');
    await runPreviewAndWait();

    let rewriteActive = true;
    await page.route('**/copy-previous:apply', async (route) => {
      if (!rewriteActive) {
        await route.continue();
        return;
      }
      await route.continue({
        headers: {
          ...route.request().headers(),
          'idempotency-key': config.expiredKey,
        },
      });
    });
    await page.getByRole('button', { name: 'Apply', exact: true }).click();
    const alert = reviewAlert();
    await alert.waitFor();
    const alertText = await alert.textContent();
    check(
      'expired_alert_shown',
      alertText.includes('The idempotency key expired'),
      `alert: ${alertText}`,
    );
    const focused = await activeElementDescription();
    check(
      'expired_alert_focused',
      focused.includes('review-alert'),
      `activeElement=${focused}`,
    );
    check(
      'expired_never_reexecuted_text',
      alertText.includes('never silently re-executed'),
      'the no-re-execution meaning is carried as text',
    );
    const freshKeyButton = page.getByRole('button', {
      name: 'Apply with a fresh key',
    });
    check(
      'fresh_key_recovery_offered',
      (await freshKeyButton.count()) === 1,
      'the fresh-key recovery is offered',
    );
    await checkAxe('axe_expired_alert');

    // The recovery re-applies the SAME still-valid session with a fresh key.
    rewriteActive = false;
    await freshKeyButton.click();
    await page.locator('p[role="status"]', { hasText: 'Applied' }).waitFor();
    const applies = applyRequests();
    check(
      'fresh_key_apply_lands',
      applies.length === 2 &&
        applies[1].key !== config.expiredKey &&
        ULID_PATTERN.test(applies[1].key ?? ''),
      `keys: ${applies.map((entry) => entry.key).join(', ')}`,
    );
  },

  // P4-008 DFF-004/API-008: the fixed 900-second receipt window expires
  // between preview and apply; the apply is rejected 409 receipt_expired and
  // the fresh review (a new receipt at the advanced clock) recovers.
  async receipt_expiry_recovery() {
    await login();
    await gotoReview();
    await selectReviewKind('copy');
    await runPreviewAndWait();
    await waitForContinue('before-apply');
    await page.getByRole('button', { name: 'Apply', exact: true }).click();
    const alert = reviewAlert();
    await alert.waitFor();
    const alertText = await alert.textContent();
    check(
      'stale_alert_shown',
      /The review is stale \(/.test(alertText),
      `alert: ${alertText}`,
    );
    const focused = await activeElementDescription();
    check(
      'stale_alert_focused',
      focused.includes('review-alert'),
      `activeElement=${focused}`,
    );
    check(
      'receipt_expired_code_shown',
      alertText.includes('receipt_expired'),
      `alert: ${alertText}`,
    );
    const freshButton = page.getByRole('button', {
      name: 'Start a fresh review',
    });
    check(
      'fresh_review_offered',
      (await freshButton.count()) === 1,
      'the fresh-review resolution is offered',
    );
    await checkAxe('axe_stale_alert');
    await freshButton.click();
    await page
      .getByRole('heading', { name: 'Review result' })
      .waitFor({ state: 'detached' });
    await runPreviewAndWait();
    check(
      'fresh_review_recovers',
      true,
      'a fresh preview minted a new receipt at the advanced clock',
    );
    await page.getByRole('button', { name: 'Apply', exact: true }).click();
    await page.locator('p[role="status"]', { hasText: 'Applied' }).waitFor();
    check('applied_after_fresh_review', true, 'the fresh review apply landed');
  },

  // P4-008 API-008: double-submit prevention — while the apply is held at the
  // wire the UI shows the applying status with no enabled Apply control, and
  // exactly one apply request reaches the server.
  async double_submit_prevention() {
    await login();
    await gotoReview();
    await selectReviewKind('copy');
    await runPreviewAndWait();

    let releaseApply = null;
    const applyGate = new Promise((resolve) => {
      releaseApply = resolve;
    });
    let holdActive = true;
    await page.route('**/copy-previous:apply', async (route) => {
      if (holdActive) {
        holdActive = false;
        await applyGate;
      }
      await route.continue();
    });

    await page.getByRole('button', { name: 'Apply', exact: true }).click();
    await page
      .locator('p[role="status"]', { hasText: 'Applying the reviewed change' })
      .waitFor();
    check('applying_status_shown', true, 'the applying status rendered');
    // F-4 (fix round): the clicked Apply button unmounts on the
    // reviewing→applying transition — focus must move to the in-flight
    // status paragraph, not sit on the document body for the whole flight.
    const focusedInFlight = await activeElementDescription();
    check(
      'applying_status_focused',
      focusedInFlight.includes('[role=status]') &&
        focusedInFlight.includes('Applying'),
      `activeElement during the apply flight=${focusedInFlight}`,
    );
    const applyButtons = page.getByRole('button', {
      name: 'Apply',
      exact: true,
    });
    check(
      'apply_control_unavailable_in_flight',
      (await applyButtons.count()) === 0,
      `Apply buttons in flight: ${await applyButtons.count()}`,
    );
    check(
      'single_apply_request_in_flight',
      applyRequests().length === 1,
      `apply requests so far: ${applyRequests().length}`,
    );

    releaseApply();
    await page.locator('p[role="status"]', { hasText: 'Applied' }).waitFor();
    check('applied_notice_shown', true, 'the held apply landed');
    check(
      'single_apply_request_total',
      applyRequests().length === 1,
      `apply requests total: ${applyRequests().length}`,
    );
    await checkAxe('axe_review_result');
  },
};

const run = scenarios[scenario];
if (!run) {
  process.stderr.write(`unknown scenario ${scenario}\n`);
  await browser.close();
  process.exit(2);
}

let ok = false;
try {
  // Scenario boundary: clear the request/response captures so no request
  // body leaks across scenarios (see the reviewRequests comment above).
  reviewRequests.length = 0;
  reviewResponses.length = 0;
  await run();
  ok = checks.every((entry) => entry.ok);
} catch (error) {
  check(
    'scenario_completed',
    false,
    error instanceof Error ? error.message : String(error),
  );
} finally {
  emit({ event: 'result', ok, checks, captures });
  await browser.close();
}
process.exit(ok ? 0 : 1);
