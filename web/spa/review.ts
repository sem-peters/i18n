// The diff/copy/replace review state machine and pure helpers for the SPA
// review workspace (P4-008, requirements CLT-003, CLT-006, DFF-004, API-008).
// It mirrors web/spa/editing.ts: a pure reducer so the API-008 client
// behavior and the partial-values reassembly are unit-testable without a DOM.
//
// Wire vocabulary (contract item (c), ADR-0057): the SPA consumes the P4-003
// RECEIPT-BOUND preview family — namespaceSlug/translationKey/changeType/
// values + creations/deletions/modifications/unchanged — never the P4-002
// receipt-less presentation vocabulary (namespace/key/change/source/target).
// Server vocabularies are frozen; the divergence is recorded in ADR-0057.
//
// Partial-values reassembly (contract item (b), ADR-0057): on the paginated
// review routes a key whose value cells span a page boundary appears on EVERY
// page its cells touch, each occurrence carrying a PARTIAL values array.
// reassembleDetails/mergeDetailPage merge the occurrences by
// (namespaceSlug, translationKey), concatenating the partial values arrays
// (deduplicated by locale) so the review UI always renders complete per-key
// details.
//
// API-008 client rules (mirroring editing.ts):
//   - Every preview and apply carries a caller-generated ULID Idempotency-Key
//     (fresh per intentional request; copy/exact-replace cursor continuations
//     use a FRESH key because the query — and therefore the payload hash —
//     differs, and adopt the re-issued receipt).
//   - A network failure on apply (outcome unknown) retains the EXACT key and
//     payload: Retry resends the identical request so a landed apply replays
//     instead of duplicating.
//   - 409 receipt_stale / revision_conflict / receipt_expired /
//     receipt_hash_mismatch surface an explicit stale state whose only
//     resolution is a FRESH REVIEW (re-run the preview); 409
//     idempotency_payload_mismatch surfaces a mismatch state (the key was
//     already used with a different payload); 410 idempotency_key_expired
//     surfaces an expired state — expired keys are never silently
//     re-executed.
//   - A replayed apply shows the ORIGINAL recorded result (originalStatus +
//     bounded summary); a replayed preview carries no receipt token
//     (receiptRedacted) and cannot recover the review session — the UI offers
//     a fresh preview with a fresh ULID.
//
// Fresh ULIDs are supplied inside actions so the reducer stays pure and
// deterministic under test.

import { ApiError } from './api';

/** ChangeType is the registered DiffDetail/DiffValueChange enum (R-G). */
export type ChangeType = 'creation' | 'deletion' | 'modification' | 'unchanged';

/** DiffValueChangeWire is one locale cell of a DiffDetail (registered shape). */
export interface DiffValueChangeWire {
  locale: string;
  changeType: ChangeType;
  /** null is missing; '' is present empty (DOM-009 stays distinct). */
  sourceValue: string | null;
  targetValue: string | null;
  sourceValueRevision: string | null;
  targetValueRevision: string | null;
}

/** DiffDetailWire is one key-level detail group (registered DiffDetail). */
export interface DiffDetailWire {
  namespaceSlug: string;
  translationKey: string;
  changeType: ChangeType;
  values: DiffValueChangeWire[];
}

/** DiffSummaryWire is the registered DiffSummary counts object (R-G). */
export interface DiffSummaryWire {
  creations: number;
  deletions: number;
  modifications: number;
  unchanged: number;
}

/** DiffReviewKeySummaryWire is one registered review key summary (R-F). */
export interface DiffReviewKeySummaryWire {
  namespaceSlug: string;
  translationKey: string;
  changeType: ChangeType;
  createdValues: number;
  modifiedValues: number;
  deletedValues: number;
  missingValues: number;
  unchangedValues: number;
}

/** ReviewKind selects the preview/apply flow of the review workspace. */
export type ReviewKind = 'diff' | 'copy' | 'exact-replace';

/**
 * ReviewSession is one loaded review session: the receipt-bound snapshot the
 * preview issued plus every page loaded so far (reassembled).
 */
export interface ReviewSession {
  kind: ReviewKind;
  /** receipt is the CURRENT X-I18N-Receipt capability (copy/exact-replace
   *  continuations re-issue it; the SPA adopts the newest). */
  receipt: string;
  expiresAt: string;
  validitySeconds: number;
  summary: DiffSummaryWire;
  /** details are the reassembled per-key details of every loaded page. */
  details: DiffDetailWire[];
  nextCursor: string | null;
  /** keys/keyCursor are the diff family's key-summary pages (R-F routes). */
  keys: DiffReviewKeySummaryWire[];
  keysNextCursor: string | null;
  changeSetHash: string;
  sourceContentRevision: string | null;
  targetContentRevision: string;
  structureRevision: string;
  /** desiredPayload is the EXACT canonical desired-state bytes the
   *  exact-replace preview was issued over; the apply must reuse these
   *  bytes (the receipt binds their hash), never re-edited textarea text. */
  desiredPayload: string | null;
  /** sourceEnvironment/targetEnvironment name the reviewed pair (the copy
   *  source is the server-resolved immediate predecessor). */
  sourceEnvironment: string | null;
  targetEnvironment: string;
}

export type ReviewState =
  | { status: 'idle' }
  | { status: 'previewing' }
  | { status: 'reviewing'; session: ReviewSession; notice: string | null }
  | {
      status: 'applying';
      session: ReviewSession;
      idempotencyKey: string;
    }
  | {
      status: 'applied';
      session: ReviewSession;
      replayed: boolean;
      notice: string;
    }
  | {
      status: 'retryable';
      session: ReviewSession;
      idempotencyKey: string;
      message: string;
    }
  | {
      status: 'stale';
      session: ReviewSession;
      code: string;
      message: string;
    }
  | {
      status: 'mismatch';
      session: ReviewSession;
      message: string;
    }
  | {
      status: 'expired';
      session: ReviewSession;
      message: string;
    }
  | { status: 'error'; message: string };

export type ReviewAction =
  | { type: 'preview-started' }
  | { type: 'preview-succeeded'; session: ReviewSession }
  | {
      type: 'preview-failed';
      failure: { kind: 'replayed' | 'other'; message: string };
    }
  | {
      type: 'details-loaded';
      page: DiffDetailWire[];
      nextCursor: string | null;
      /** receipt renews the session capability (copy/exact continuations). */
      receipt?: string;
      expiresAt?: string;
    }
  | {
      type: 'keys-loaded';
      page: DiffReviewKeySummaryWire[];
      nextCursor: string | null;
    }
  | { type: 'apply-started'; freshKey: string }
  | { type: 'apply-succeeded'; replayed: boolean }
  | { type: 'apply-failed'; failure: ApplyFailure }
  | { type: 'retry-apply' }
  | { type: 'fresh-review' }
  | { type: 'dismiss' };

/** ApplyFailureKind classifies one apply rejection for the reducer. */
export type ApplyFailureKind =
  | 'network'
  | 'receipt_stale'
  | 'revision_conflict'
  | 'receipt_expired'
  | 'receipt_hash_mismatch'
  | 'idempotency_payload_mismatch'
  | 'idempotency_key_expired'
  | 'other';

export interface ApplyFailure {
  kind: ApplyFailureKind;
  message: string;
}

export const REVIEW_IDLE: ReviewState = { status: 'idle' };

/** detailKey is the reassembly identity of one DiffDetail occurrence. */
function detailKey(detail: DiffDetailWire): string {
  return `${detail.namespaceSlug}${detail.translationKey}`;
}

/**
 * mergeDetailPage merges one newly loaded page into the reassembled detail
 * list (contract item (b)): occurrences of the same (namespaceSlug,
 * translationKey) — including a key whose cells span a page boundary — are
 * merged into ONE entry whose values array is the concatenation of the
 * partial arrays, deduplicated by locale (first occurrence wins). The
 * changeType of the first occurrence is kept (every occurrence of one key
 * carries the same key-level changeType by construction).
 */
export function mergeDetailPage(
  existing: DiffDetailWire[],
  page: DiffDetailWire[],
): DiffDetailWire[] {
  const byKey = new Map<string, DiffDetailWire>();
  const order: string[] = [];
  for (const detail of [...existing, ...page]) {
    const key = detailKey(detail);
    const current = byKey.get(key);
    if (current === undefined) {
      byKey.set(key, {
        namespaceSlug: detail.namespaceSlug,
        translationKey: detail.translationKey,
        changeType: detail.changeType,
        values: [...detail.values],
      });
      order.push(key);
      continue;
    }
    const seen = new Set(current.values.map((value) => value.locale));
    for (const value of detail.values) {
      if (!seen.has(value.locale)) {
        seen.add(value.locale);
        current.values.push(value);
      }
    }
  }
  return order.map((key) => byKey.get(key) as DiffDetailWire);
}

/**
 * reassembleDetails reassembles a complete detail list from every loaded
 * page (contract item (b)) — the batch form of mergeDetailPage, exported for
 * unit tests and for export-document verification.
 */
export function reassembleDetails(pages: DiffDetailWire[][]): DiffDetailWire[] {
  let merged: DiffDetailWire[] = [];
  for (const page of pages) {
    merged = mergeDetailPage(merged, page);
  }
  return merged;
}

/**
 * classifyApplyFailure maps a caught apply error onto the reducer failure.
 * The mapping follows the registered error registry
 * (docs/contract/error-codes-v1.json): receipt rejections are 409
 * (receipt_stale / receipt_expired / receipt_hash_mismatch), basis drift is
 * 409 revision_conflict, payload mismatch is 409
 * idempotency_payload_mismatch, and key expiry is 410
 * idempotency_key_expired. A replayed recorded failure arrives through
 * decodeError as an ApiError carrying the ORIGINAL status and code with
 * replayed=true — it classifies identically to its first execution.
 */
export function classifyApplyFailure(error: unknown): ApplyFailure {
  if (error instanceof ApiError) {
    switch (error.code) {
      case 'receipt_stale':
      case 'revision_conflict':
      case 'receipt_expired':
      case 'receipt_hash_mismatch':
      case 'idempotency_payload_mismatch':
      case 'idempotency_key_expired':
        return { kind: error.code, message: error.message };
      default:
        return { kind: 'other', message: error.message };
    }
  }
  if (error instanceof Error) {
    // A fetch rejection, a request timeout, or any non-API failure: the
    // outcome is unknown, so the request is retryable with the same key.
    return { kind: 'network', message: error.message };
  }
  return {
    kind: 'network',
    message: 'the request failed before a response arrived',
  };
}

/**
 * staleKinds are the apply rejections whose ONLY resolution is a fresh
 * review (re-run the preview): the receipt or its bound basis no longer
 * matches the current state, so re-applying the same session can never
 * succeed (DFF-004: "Stale state returns 409 and requires a fresh preview").
 */
export function isStaleKind(kind: ApplyFailureKind): boolean {
  return (
    kind === 'receipt_stale' ||
    kind === 'revision_conflict' ||
    kind === 'receipt_expired' ||
    kind === 'receipt_hash_mismatch'
  );
}

export function reviewReducer(
  state: ReviewState,
  action: ReviewAction,
): ReviewState {
  switch (action.type) {
    case 'preview-started':
      return { status: 'previewing' };

    case 'preview-succeeded':
      return {
        status: 'reviewing',
        session: action.session,
        notice: null,
      };

    case 'preview-failed':
      if (action.failure.kind === 'replayed') {
        // A replayed preview carries no receipt token (receiptRedacted,
        // API-008): the review session cannot be recovered through the same
        // Idempotency-Key. Surface it explicitly; the only resolution is a
        // fresh preview with a fresh ULID.
        return { status: 'error', message: action.failure.message };
      }
      return { status: 'error', message: action.failure.message };

    case 'details-loaded': {
      if (state.status !== 'reviewing' && state.status !== 'applied') {
        return state;
      }
      const session: ReviewSession = {
        ...state.session,
        details: mergeDetailPage(state.session.details, action.page),
        nextCursor: action.nextCursor,
        receipt: action.receipt ?? state.session.receipt,
        expiresAt: action.expiresAt ?? state.session.expiresAt,
      };
      return state.status === 'reviewing'
        ? { status: 'reviewing', session, notice: state.notice }
        : { ...state, session };
    }

    case 'keys-loaded': {
      if (state.status !== 'reviewing' && state.status !== 'applied') {
        return state;
      }
      const session: ReviewSession = {
        ...state.session,
        keys: [...state.session.keys, ...action.page],
        keysNextCursor: action.nextCursor,
      };
      return state.status === 'reviewing'
        ? { status: 'reviewing', session, notice: state.notice }
        : { ...state, session };
    }

    case 'apply-started':
      // Double-submit prevention: an apply can only start from a settled
      // reviewing state — never while another apply is in flight, and never
      // from a stale/mismatch state (those require a fresh review). The
      // EXPIRED state also accepts a fresh key: the 410 idempotency_key_expired
      // rejection means the KEY's record expired, not the session — the
      // receipt is still valid, so the recovery is re-applying the SAME
      // session with a FRESH ULID (never a silent re-execution with the
      // expired key).
      if (state.status !== 'reviewing' && state.status !== 'expired') {
        return state;
      }
      return {
        status: 'applying',
        session: state.session,
        idempotencyKey: action.freshKey,
      };

    case 'apply-succeeded':
      if (state.status !== 'applying') {
        return state;
      }
      return {
        status: 'applied',
        session: state.session,
        replayed: action.replayed,
        notice: action.replayed
          ? 'Applied — the server replayed the recorded result; no duplicate apply occurred.'
          : 'Applied.',
      };

    case 'apply-failed': {
      if (state.status !== 'applying') {
        return state;
      }
      const failure = action.failure;
      if (failure.kind === 'network') {
        // Outcome unknown: retain the EXACT key (and the session, hence the
        // payload) so Retry resends the identical request and a landed
        // apply replays instead of duplicating (API-008 recovery).
        return {
          status: 'retryable',
          session: state.session,
          idempotencyKey: state.idempotencyKey,
          message: failure.message,
        };
      }
      if (isStaleKind(failure.kind)) {
        return {
          status: 'stale',
          session: state.session,
          code: failure.kind,
          message: failure.message,
        };
      }
      if (failure.kind === 'idempotency_payload_mismatch') {
        return {
          status: 'mismatch',
          session: state.session,
          message: failure.message,
        };
      }
      if (failure.kind === 'idempotency_key_expired') {
        return {
          status: 'expired',
          session: state.session,
          message: failure.message,
        };
      }
      return { status: 'error', message: failure.message };
    }

    case 'retry-apply':
      // Retry resends the IDENTICAL request: same key, same session payload.
      if (state.status !== 'retryable') {
        return state;
      }
      return {
        status: 'applying',
        session: state.session,
        idempotencyKey: state.idempotencyKey,
      };

    case 'fresh-review':
      // The only resolution of a stale/mismatch/expired apply (and of a
      // replayed preview): drop the session and every retained credential —
      // the next preview generates a fresh ULID and a fresh receipt.
      if (
        state.status === 'stale' ||
        state.status === 'mismatch' ||
        state.status === 'expired' ||
        state.status === 'error' ||
        state.status === 'applied'
      ) {
        return REVIEW_IDLE;
      }
      return state;

    case 'dismiss':
      if (state.status === 'applying') {
        // An in-flight apply's outcome must be reported, never orphaned.
        return state;
      }
      return REVIEW_IDLE;

    default:
      return state;
  }
}

// ---------------------------------------------------------------------------
// Desired-state assembly (exact-replace upload, DFF-007)
// ---------------------------------------------------------------------------

/** DesiredStateKeyValue is one key's values map (every locale present). */
export interface DesiredStateKey {
  key: string;
  values: Record<string, string | null>;
}

/** DesiredStateNamespace is one namespace of the desired-state document. */
export interface DesiredStateNamespace {
  slug: string;
  keys: DesiredStateKey[];
}

/** DesiredStateDocument is the registered desired-state-v1 shape. */
export interface DesiredStateDocument {
  schemaVersion: 1;
  kind: 'desired-state';
  target: { application: string; environment: string };
  expectedContentRevision: string;
  expectedStructureRevision: string;
  /** locales in application order; every values map contains exactly this set. */
  locales: string[];
  /** every application namespace, sorted by slug, including empty ones. */
  namespaces: DesiredStateNamespace[];
}

export interface DesiredStateInput {
  application: string;
  environment: string;
  expectedContentRevision: string;
  expectedStructureRevision: string;
  /** locales in application order (listLanguages sorted by position). */
  locales: string[];
  /** every application namespace slug (listNamespaces). */
  namespaceSlugs: string[];
  /** cells of the target environment: namespaceSlug/translationKey/locale/
   *  value (null is missing) — listCells output across every namespace. */
  cells: {
    namespaceSlug: string;
    translationKey: string;
    locale: string;
    value: string | null;
  }[];
}

/**
 * buildDesiredState assembles the complete canonical desired-state document
 * of one target environment from its current grid (DFF-007): every
 * application namespace present (sorted by slug, empty ones included), every
 * key sorted, and every key's values map containing EXACTLY the application
 * locale set (null for missing, '' for present empty — DOM-009 stays
 * distinct). Keys are sorted by UTF-16 code units to match the canonical
 * ordering the server's strict parser enforces on the key records.
 *
 * Known limitation (recorded in ADR-0057 and the task decisions log): a key
 * present with ALL values missing may not appear in listCells output; the
 * assembled document is user-reviewable in the textarea and the preview diff
 * shows any resulting deletions before apply — which is the review UI's
 * purpose.
 */
export function buildDesiredState(
  input: DesiredStateInput,
): DesiredStateDocument {
  const locales = [...input.locales];
  const localeSet = new Set(locales);
  const byNamespace = new Map<
    string,
    Map<string, Map<string, string | null>>
  >();
  for (const cell of input.cells) {
    if (!localeSet.has(cell.locale)) {
      continue;
    }
    let keys = byNamespace.get(cell.namespaceSlug);
    if (keys === undefined) {
      keys = new Map();
      byNamespace.set(cell.namespaceSlug, keys);
    }
    let values = keys.get(cell.translationKey);
    if (values === undefined) {
      values = new Map();
      keys.set(cell.translationKey, values);
    }
    values.set(cell.locale, cell.value);
  }
  const namespaces: DesiredStateNamespace[] = [...input.namespaceSlugs]
    .sort()
    .map((slug) => {
      const keys = byNamespace.get(slug);
      const keyNames = keys === undefined ? [] : [...keys.keys()].sort();
      return {
        slug,
        keys: keyNames.map((key) => {
          const values = keys?.get(key);
          const record: Record<string, string | null> = {};
          for (const locale of locales) {
            record[locale] = values?.get(locale) ?? null;
          }
          return { key, values: record };
        }),
      };
    });
  return {
    schemaVersion: 1,
    kind: 'desired-state',
    target: {
      application: input.application,
      environment: input.environment,
    },
    expectedContentRevision: input.expectedContentRevision,
    expectedStructureRevision: input.expectedStructureRevision,
    locales,
    namespaces,
  };
}

/** copyApplyBody assembles the registered copy-apply-v1 body of a session. */
export function copyApplyBody(session: ReviewSession): Record<string, unknown> {
  return {
    schemaVersion: 1,
    kind: 'copy-apply',
    sourceContentRevision: session.sourceContentRevision ?? '',
    targetContentRevision: session.targetContentRevision,
    structureRevision: session.structureRevision,
    changeSetHash: session.changeSetHash,
  };
}
