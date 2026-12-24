// The SPA's API client for the i18n control plane (P2-010, requirements
// CLT-001, CLT-003, CLT-006, API-008). Every shape mirrors the published
// contract in api/openapi/v1/openapi.json — the same contract the Go public
// client (api/client) mirrors for the CLI. The client is fetch-based and
// same-origin: the production binary serves both the SPA assets and the /v1
// API from one origin (CLT-001), so session cookies ride along with
// credentials: 'same-origin' and mutations carry the session-bound CSRF
// token (X-I18N-CSRF, ADR-0018 section 3.2).
//
// API-008 handling lives here: every mutation supplies a caller-generated
// ULID Idempotency-Key, the replay signal is read from the
// Idempotency-Replayed response header, and structured error envelopes are
// classified into ApiError values carrying the contract status and code
// (409 revision_conflict / idempotency_payload_mismatch, 410
// idempotency_key_expired) so the UI can render them accessibly.
//
// Round-1 review dispositions (ADR-0041):
//   - MAJOR-2: decodeError decodes the idempotent-replay-v1 envelope
//     (originalStatus + failure.code) so a REPLAYED recorded failure
//     classifies identically to its first execution.
//   - MAJOR-3: a 403 permission_denied (the stale-CSRF rejection) clears the
//     cached token, refetches, and retries the identical request once —
//     mirroring the 401 path (multi-tab token staleness).
//   - MAJOR-4: definitive 401s on authenticated flows notify the
//     session-expired handler so the app can offer re-authentication.
//   - Minors: every request carries an AbortSignal timeout; the cursor loop
//     rejects a repeated cursor; reads that fail after a write are the
//     caller's to classify separately.

import { isValidULID } from './ulid';
import type {
  DiffDetailWire,
  DiffReviewKeySummaryWire,
  DiffSummaryWire,
} from './review';

export const CSRF_HEADER = 'X-I18N-CSRF';
export const IDEMPOTENCY_KEY_HEADER = 'Idempotency-Key';
export const IDEMPOTENCY_REPLAYED_HEADER = 'Idempotency-Replayed';
/** RECEIPT_HEADER carries the DFF-004 preview receipt (ADR-0016/ADR-0053). */
export const RECEIPT_HEADER = 'X-I18N-Receipt';

/** Canonical export/upsert media types (API-006, P3-007). */
export const CANONICAL_JSON_MEDIA_TYPE =
  'application/vnd.i18n.canonical+json; schema=1';
export const CANONICAL_NDJSON_MEDIA_TYPE =
  'application/vnd.i18n.canonical+ndjson; schema=1';

/** Default per-request timeout ( AbortSignal.timeout ), injectable in tests. */
export const DEFAULT_TIMEOUT_MS = 30_000;

export interface Application {
  applicationSlug: string;
  displayName: string;
  sourceLocale: string;
  structureRevision: string;
  createdAt: string;
  updatedAt: string;
}

export interface Environment {
  environmentSlug: string;
  displayName: string;
  position: number;
  contentRevision: string;
  structureRevision: string;
}

export interface Namespace {
  namespaceSlug: string;
  displayName: string;
  structureRevision: string;
}

export interface Language {
  locale: string;
  displayName: string | null;
  custom: boolean;
  autoTranslationSupported: boolean;
  position: number;
  warning: string | null;
}

/** Cell is one translation grid cell. value null + revision "0" is MISSING;
 *  value "" is a present, intentional empty string (DOM-009). */
export interface Cell {
  namespaceSlug: string;
  translationKey: string;
  locale: string;
  value: string | null;
  valueRevision: string;
}

export interface CellPage {
  schemaVersion: number;
  kind: string;
  items: Cell[];
  nextCursor: string | null;
}

interface ListPage<T> {
  items: T[];
  nextCursor: string | null;
}

/** CellFilters is the closed set of structured list filters (DOM-012). */
export interface CellFilters {
  locale?: string;
  valueState?: 'missing' | 'empty' | 'nonempty';
  keyPrefix?: string;
  exactKey?: string;
}

/** ApiError is one structured error-v1 response (or a transport failure). */
export class ApiError extends Error {
  readonly status: number;
  readonly code: string;
  readonly replayed: boolean;
  readonly requestId: string;

  constructor(
    status: number,
    code: string,
    message: string,
    options: { replayed?: boolean; requestId?: string } = {},
  ) {
    super(message);
    this.name = 'ApiError';
    this.status = status;
    this.code = code;
    this.replayed = options.replayed ?? false;
    this.requestId = options.requestId ?? '';
  }
}

/** PutValueResult is the outcome of one value write. */
export interface PutValueResult {
  /** replayed is true when the server replayed a recorded outcome (API-008). */
  replayed: boolean;
}

export interface PutValueOptions {
  /** baseVersion is the optimistic-concurrency precondition: 0 requires the
   *  value to be missing, n requires stored version n (DOM-011, P2-008). */
  baseVersion: number;
  /** idempotencyKey is the caller-supplied API-008 ULID key. */
  idempotencyKey: string;
}

/** ExportFormat selects the snapshot representation (P3-007, API-006/007). */
export type ExportFormat =
  'canonical-json' | 'canonical-ndjson' | 'locale-json';

/** ExportResult is one completed snapshot export (P3-007, CLT-003). */
export interface ExportResult {
  /** body is the exact response payload bytes decoded as text. */
  body: string;
  /** contentType is the response Content-Type header value. */
  contentType: string;
  /** contentRevision is the Content-Revision header. */
  contentRevision: string;
  /** structureRevision is the Structure-Revision header. */
  structureRevision: string;
  /** exportStructureHash is the Export-Structure-Hash header. */
  exportStructureHash: string;
  /** etag is the exact-byte ETag header. */
  etag: string;
}

/** BulkUpsertResult is the outcome of one atomic bulk upsert (P3-007).
 *  P3-007 round-1 (ux): surfaces the full mutation envelope — operation,
 *  idempotency metadata, and replay identity — not just a bare boolean, so
 *  callers can render machine-readable results without re-parsing headers. */
export interface BulkUpsertResult {
  /** replayed is true when the server replayed a recorded outcome (API-008). */
  replayed: boolean;
  /** kind is the response envelope kind ("mutation-result" or
   *  "idempotent-replay"). */
  kind: string;
  /** operation is the operation ID (e.g. "bulkUpsert"). */
  operation: string;
  /** idempotencyKey is the ULID key the server recorded. */
  idempotencyKey: string;
  /** payloadHash is the canonical payload hash the server recorded. */
  payloadHash: string;
  /** completedAt is the RFC 3339 completion instant of the recorded outcome. */
  completedAt: string;
  /** expiresAt is the RFC 3339 retention expiry of the idempotency record. */
  expiresAt: string;
  /** originalStatus is the recorded HTTP status (replay envelopes only). */
  originalStatus?: number;
}

/** BulkUpsertOptions carries the optional parameters of one bulk upsert. */
export interface BulkUpsertOptions {
  /** idempotencyKey is the caller-supplied API-008 ULID key. */
  idempotencyKey: string;
}

// ---------------------------------------------------------------------------
// P4-008 diff/copy/replace review client types (DFF-004, API-008, CLT-003).
// The SPA consumes the P4-003 RECEIPT-BOUND preview family for review
// sessions (receipts bind the snapshot); the P4-002 receipt-less presentation
// routes are the plain-read API and are not consumed here (ADR-0057 records
// the choice and the wire-vocabulary divergence, contract items (a)/(c)).
// ---------------------------------------------------------------------------

/** DiffPreviewRequestBody is the registered DiffPreviewRequest shape. */
export interface DiffPreviewRequestBody {
  sourceEnvironmentSlug: string;
  targetEnvironmentSlug: string;
  sourceContentRevision: string;
  targetContentRevision: string;
  structureRevision: string;
  namespaceSlug?: string;
}

/** CopyPreviewRequestBody is the registered CopyPreviewRequest shape. */
export interface CopyPreviewRequestBody {
  sourceContentRevision: string;
  targetContentRevision: string;
  structureRevision: string;
}

/** PreviewQuery carries the registered preview-route query parameters. */
export interface PreviewQuery {
  limit?: number;
  order?: 'asc' | 'desc';
  cursor?: string;
}

/** ReviewPageQuery carries the receipt-bound review-route query set (R-F). */
export interface ReviewPageQuery {
  source: string;
  target: string;
  namespaceSlug?: string;
  limit?: number;
  cursor?: string;
  order?: 'asc' | 'desc';
}

/**
 * PreviewOutcome is the parsed outcome of one preview issuance (diff,
 * copy-previous, or exact-replace). A first-execution success carries the
 * receipt and the first details page; a replayed success carries NO receipt
 * (receiptRedacted, API-008) — the review session cannot be recovered
 * through the same Idempotency-Key and the UI must offer a fresh preview.
 */
export interface PreviewOutcome {
  replayed: boolean;
  receipt: string | null;
  expiresAt: string;
  validitySeconds: number;
  summary: DiffSummaryWire | null;
  details: DiffDetailWire[];
  nextCursor: string | null;
  changeSetHash: string;
  sourceContentRevision: string | null;
  targetContentRevision: string;
  structureRevision: string;
  desiredPayloadHash: string | null;
  originalStatus: number | null;
}

/** ReviewValuePage is one receipt-bound page of value-level details (R-F). */
export interface ReviewValuePage {
  items: DiffDetailWire[];
  nextCursor: string | null;
  sourceContentRevision: string;
  targetContentRevision: string;
  structureRevision: string;
  changeSetHash: string;
}

/** ReviewKeyPage is one receipt-bound page of key summaries (R-F). */
export interface ReviewKeyPage {
  items: DiffReviewKeySummaryWire[];
  nextCursor: string | null;
  sourceContentRevision: string;
  targetContentRevision: string;
  structureRevision: string;
  changeSetHash: string;
}

/** ReviewExportDocument is the receipt-bound full diff export (R-F) — the
 *  registered DiffPreviewExport shape. */
export interface ReviewExportDocument {
  application: string;
  source: string;
  target: string;
  locales: string[];
  namespaces: string[];
  summary: DiffSummaryWire;
  details: DiffDetailWire[];
  keys: DiffReviewKeySummaryWire[];
  changeSetHash: string;
  sourceContentRevision: string;
  targetContentRevision: string;
  structureRevision: string;
}

/** ApplyOutcome is the parsed outcome of one copy/exact-replace apply. */
export interface ApplyOutcome {
  replayed: boolean;
  /** originalStatus is set on a replayed outcome (the recorded status). */
  originalStatus: number | null;
  operation: string;
}

/** ConditionalExport is the outcome of one conditional snapshot GET. */
export interface ConditionalExport {
  /** notModified is true when the server answered 304 (snapshot unchanged). */
  notModified: boolean;
  /** result is the fresh snapshot on a 200 (null on a 304). */
  result: ExportResult | null;
}

/** PreviewOptions carries the API-008 key and the optional continuation
 *  receipt of one preview issuance (DFF-004, API-008). */
export interface PreviewOptions {
  /** idempotencyKey is the caller-supplied API-008 ULID key. Cursor
   *  continuations MUST use a FRESH key: the query differs, so the payload
   *  hash differs and a reused key is a 409 payload mismatch. */
  idempotencyKey: string;
  /** receipt is the review-session capability, presented ONLY on cursor
   *  continuations (first-page requests must not present it). */
  receipt?: string;
}

/** ApplyOptions carries the API-008 key and the REQUIRED receipt of one
 *  copy/exact-replace apply. */
export interface ApplyOptions {
  idempotencyKey: string;
  /** receipt is the X-I18N-Receipt capability the preview issued; its exact
   *  value is hashed into the API-008 envelope. */
  receipt: string;
}

/** ReviewExportQuery is the closed query set of the receipt-bound full
 *  export route (source, target, optional namespace filter — no limit,
 *  cursor, or order: the export is complete and deterministically ordered). */
export interface ReviewExportQuery {
  source: string;
  target: string;
  namespaceSlug?: string;
}

export interface ApiClient {
  login(email: string, password: string): Promise<void>;
  /** csrfToken returns a valid session-bound CSRF token, fetching one when
   *  the client does not hold one. Throws ApiError 401 when anonymous. */
  csrfToken(): Promise<string>;
  /**
   * setOnSessionExpired registers the handler invoked when an
   * authenticated-flow request definitively fails with 401 (the session is
   * dead, not merely a stale CSRF token). The app uses it to offer
   * re-authentication. Null clears the handler.
   */
  setOnSessionExpired(handler: (() => void) | null): void;
  listApplications(): Promise<Application[]>;
  getApplication(application: string): Promise<Application>;
  listEnvironments(application: string): Promise<Environment[]>;
  listNamespaces(application: string): Promise<Namespace[]>;
  listLanguages(application: string): Promise<Language[]>;
  /** listCells follows cursor pagination to exhaustion (DOM-012). */
  listCells(
    application: string,
    environment: string,
    namespace: string,
    filters?: CellFilters,
  ): Promise<Cell[]>;
  getValue(
    application: string,
    environment: string,
    namespace: string,
    key: string,
    locale: string,
  ): Promise<Cell>;
  putValue(
    application: string,
    environment: string,
    namespace: string,
    key: string,
    locale: string,
    value: string,
    options: PutValueOptions,
  ): Promise<PutValueResult>;
  /** exportEnvironment downloads one atomic complete-environment snapshot
   *  (P3-007, API-002) with format selection (API-006). */
  exportEnvironment(
    application: string,
    environment: string,
    format: ExportFormat,
  ): Promise<ExportResult>;
  /** exportNamespace downloads one atomic single-namespace snapshot
   *  (P3-007, API-002) with format selection (API-006). */
  exportNamespace(
    application: string,
    environment: string,
    namespace: string,
    format: ExportFormat,
  ): Promise<ExportResult>;
  /** exportLocale downloads one locale's nested JSON projection across every
   *  namespace of the environment (P3-007, API-007). */
  exportLocale(
    application: string,
    environment: string,
    locale: string,
  ): Promise<ExportResult>;
  /** exportNamespaceLocale downloads one locale's nested JSON projection of a
   *  single namespace (P3-007, API-007). */
  exportNamespaceLocale(
    application: string,
    environment: string,
    namespace: string,
    locale: string,
  ): Promise<ExportResult>;
  /** bulkUpsert atomically upserts one bounded canonical batch (P3-007,
   *  API-004, API-006, API-008). Every call supplies a ULID idempotency key
   *  and handles replay, payload-mismatch 409, and expiry 410. */
  bulkUpsert(
    application: string,
    environment: string,
    body: string,
    contentType: string,
    options: BulkUpsertOptions,
  ): Promise<BulkUpsertResult>;
  // ---- P4-008 diff/copy/replace review (DFF-004, API-008, CLT-003) ----

  /** previewDiff issues a receipt-bound directional diff review session
   *  (P4-003). The first page carries the receipt; cursor continuations
   *  present it with a FRESH ULID key. */
  previewDiff(
    application: string,
    body: DiffPreviewRequestBody,
    query: PreviewQuery,
    options: PreviewOptions,
  ): Promise<PreviewOutcome>;
  /** previewPreviousCopy issues the immediate-predecessor full-mirror
   *  review session (P4-006). Continuations re-send the body with the
   *  cursor, the receipt, and a FRESH ULID key, and adopt the re-issued
   *  receipt. */
  previewPreviousCopy(
    application: string,
    environment: string,
    body: CopyPreviewRequestBody,
    query: PreviewQuery,
    options: PreviewOptions,
  ): Promise<PreviewOutcome>;
  /** previewExactReplace issues the desired-state review session (P4-007).
   *  body is the EXACT canonical desired-state bytes (CJSONv1) — the server
   *  hashes the wire bytes. */
  previewExactReplace(
    application: string,
    environment: string,
    body: string,
    query: PreviewQuery,
    options: PreviewOptions,
  ): Promise<PreviewOutcome>;
  /** reviewValuePage serves one receipt-bound page of value-level details
   *  of a diff review session (R-F). */
  reviewValuePage(
    application: string,
    query: ReviewPageQuery,
    receipt: string,
  ): Promise<ReviewValuePage>;
  /** reviewKeyPage serves one receipt-bound page of key summaries of a diff
   *  review session (R-F). */
  reviewKeyPage(
    application: string,
    query: ReviewPageQuery,
    receipt: string,
  ): Promise<ReviewKeyPage>;
  /** reviewExport serves the receipt-bound FULL diff export of a diff
   *  review session (R-F). */
  reviewExport(
    application: string,
    query: ReviewExportQuery,
    receipt: string,
  ): Promise<ReviewExportDocument>;
  /** applyPreviousCopy applies a reviewed copy session (P4-006). body is the
   *  EXACT canonical copy-apply-v1 bytes; the receipt and the ULID key are
   *  required headers. */
  applyPreviousCopy(
    application: string,
    environment: string,
    body: string,
    options: ApplyOptions,
  ): Promise<ApplyOutcome>;
  /** applyExactReplace applies a reviewed exact-replace session (P4-007).
   *  body is the EXACT canonical desired-state bytes the preview was issued
   *  over (the receipt binds their hash). */
  applyExactReplace(
    application: string,
    environment: string,
    body: string,
    options: ApplyOptions,
  ): Promise<ApplyOutcome>;
  /** exportEnvironmentConditional refreshes the authorized REST snapshot
   *  with a conditional GET (P3-001): If-None-Match with the held ETag —
   *  304 means unchanged, 200 replaces the local snapshot. */
  exportEnvironmentConditional(
    application: string,
    environment: string,
    format: ExportFormat,
    ifNoneMatch: string,
  ): Promise<ConditionalExport>;
}

export interface ApiClientOptions {
  /** baseUrl prefixes every request; empty means same origin. */
  baseUrl?: string;
  /** fetchFn is injectable for tests; defaults to the global fetch. */
  fetchFn?: typeof fetch;
  /** timeoutMs bounds every request via AbortSignal.timeout. */
  timeoutMs?: number;
}

interface ErrorEnvelope {
  schemaVersion?: number;
  kind?: string;
  originalStatus?: number;
  failure?: { code?: string; retryable?: boolean };
  error?: {
    status?: number;
    code?: string;
    message?: string;
    requestId?: string;
  };
}

function cellPath(
  application: string,
  environment: string,
  namespace: string,
  key: string,
): string {
  return (
    `/v1/applications/${encodeURIComponent(application)}` +
    `/environments/${encodeURIComponent(environment)}` +
    `/namespaces/${encodeURIComponent(namespace)}` +
    `/keys/${encodeURIComponent(key)}`
  );
}

async function decodeError(response: Response): Promise<ApiError> {
  const replayedHeader =
    response.headers.get(IDEMPOTENCY_REPLAYED_HEADER) === 'true';
  let envelope: ErrorEnvelope = {};
  try {
    envelope = (await response.json()) as ErrorEnvelope;
  } catch {
    // A non-JSON error body still maps to a status-classified ApiError.
  }
  // MAJOR-2: a replayed recorded failure renders as idempotent-replay-v1 with
  // originalStatus + failure.code and NO error object. Decode it so the
  // replay classifies identically to the first execution.
  if (envelope.kind === 'idempotent-replay') {
    const status = envelope.originalStatus ?? response.status;
    const code = envelope.failure?.code ?? `http_${status}`;
    return new ApiError(
      status,
      code,
      `the server replayed a recorded outcome (status ${status}, code ${code})`,
      { replayed: true },
    );
  }
  const body = envelope.error ?? {};
  return new ApiError(
    body.status ?? response.status,
    body.code ?? `http_${response.status}`,
    body.message ?? `request failed with status ${response.status}`,
    { replayed: replayedHeader, requestId: body.requestId ?? '' },
  );
}

export function createApiClient(options: ApiClientOptions = {}): ApiClient {
  const baseUrl = options.baseUrl ?? '';
  const fetchFn: typeof fetch =
    options.fetchFn ?? ((...args) => fetch(...args));
  const timeoutMs = options.timeoutMs ?? DEFAULT_TIMEOUT_MS;
  let csrf: string | null = null;
  let onSessionExpired: (() => void) | null = null;
  let sessionExpiredNotified = false;

  function notifySessionExpired(): void {
    if (!sessionExpiredNotified) {
      sessionExpiredNotified = true;
      onSessionExpired?.();
    }
  }

  async function request(
    method: string,
    path: string,
    init: { body?: string; headers?: Record<string, string> } = {},
  ): Promise<Response> {
    const headers: Record<string, string> = {
      Accept: 'application/json',
      ...init.headers,
    };
    // P3-007 round-1 CRITICAL BUG 1: only default Content-Type when the
    // caller has not supplied one. The previous unconditional assignment
    // clobbered the caller's Content-Type (e.g. the canonical upsert media
    // type on bulkUpsert), so every bulk upsert went out as
    // application/json and the server's strict API-006 gate answered 415
    // unsupported_media_type.
    if (init.body !== undefined && !headers['Content-Type']) {
      headers['Content-Type'] = 'application/json';
    }
    return fetchFn(baseUrl + path, {
      method,
      headers,
      body: init.body,
      credentials: 'same-origin',
      signal: AbortSignal.timeout(timeoutMs),
    });
  }

  async function getJson<T>(path: string): Promise<T> {
    const response = await request('GET', path);
    if (!response.ok) {
      const error = await decodeError(response);
      // A read carries no CSRF token: a 401 here means the session itself is
      // dead (MAJOR-4 re-auth path).
      if (error.status === 401) {
        notifySessionExpired();
      }
      throw error;
    }
    return (await response.json()) as T;
  }

  async function fetchCsrfToken(): Promise<string> {
    const response = await request('GET', '/v1/auth/csrf');
    if (!response.ok) {
      throw await decodeError(response);
    }
    const body = (await response.json()) as { token?: string };
    if (typeof body.token !== 'string' || body.token === '') {
      throw new ApiError(
        500,
        'invalid_csrf_response',
        'CSRF response carried no token',
      );
    }
    csrf = body.token;
    return body.token;
  }

  async function csrfToken(): Promise<string> {
    if (csrf !== null) {
      return csrf;
    }
    return fetchCsrfToken();
  }

  /**
   * mutationWithCSRFRefresh executes one CSRF-bound mutation with the
   * credential-refresh recovery shared by every mutation method (P3-007
   * round-1 quality: extracts the ~40-line block previously copy-pasted
   * between putValue and bulkUpsert).
   *
   * A 401 (dead session or stale token) or a 403 permission_denied (the
   * stale-CSRF rejection — the code is shared with authorization denials, so
   * one careful retry is the contract behavior for multi-tab staleness)
   * clears the cached token, refetches, and retries the IDENTICAL request
   * (same ULID key, same payload) exactly once. A valid retry can never
   * reapply or look stale (the server's completed lookup precedes
   * revision-staleness checks), and a genuinely denied write is still denied
   * on the retry.
   *
   * Returns the raw Response so each caller parses its own success envelope
   * (putValue reads only the replay header; bulkUpsert parses the full
   * mutation-result / idempotent-replay body).
   */
  async function mutationWithCSRFRefresh(
    method: string,
    path: string,
    body: string,
    extraHeaders: Record<string, string>,
  ): Promise<Response> {
    let token: string;
    try {
      token = await csrfToken();
    } catch (tokenError) {
      // No cached token and the fetch itself 401s: the session is dead, not
      // merely the token (MAJOR-4 re-auth path).
      if (tokenError instanceof ApiError && tokenError.status === 401) {
        notifySessionExpired();
      }
      throw tokenError;
    }
    for (let attempt = 0; attempt < 2; attempt += 1) {
      const response = await request(method, path, {
        body,
        headers: { ...extraHeaders, [CSRF_HEADER]: token },
      });
      if (response.ok) {
        return response;
      }
      const error = await decodeError(response);
      const staleCredential =
        error.status === 401 ||
        (error.status === 403 && error.code === 'permission_denied');
      if (staleCredential && attempt === 0) {
        csrf = null;
        try {
          token = await fetchCsrfToken();
        } catch (refreshError) {
          // The refetch itself 401s: the session is dead, not the token.
          if (refreshError instanceof ApiError && refreshError.status === 401) {
            notifySessionExpired();
          }
          throw refreshError;
        }
        continue;
      }
      if (error.status === 401) {
        notifySessionExpired();
      }
      throw error;
    }
    throw new ApiError(500, 'internal_error', 'mutation retry exhausted');
  }

  return {
    async login(email, password) {
      const response = await request('POST', '/v1/auth/login', {
        body: JSON.stringify({ email, password }),
      });
      if (!response.ok) {
        throw await decodeError(response);
      }
      // The session cookie is now set; bind a fresh CSRF token to it.
      csrf = null;
      sessionExpiredNotified = false;
      await fetchCsrfToken();
    },

    csrfToken,

    setOnSessionExpired(handler) {
      onSessionExpired = handler;
    },

    async listApplications() {
      const page = await getJson<ListPage<Application>>('/v1/applications');
      return page.items;
    },

    async getApplication(application) {
      return getJson<Application>(
        `/v1/applications/${encodeURIComponent(application)}`,
      );
    },

    async listEnvironments(application) {
      const page = await getJson<ListPage<Environment>>(
        `/v1/applications/${encodeURIComponent(application)}/environments`,
      );
      return page.items;
    },

    async listNamespaces(application) {
      const page = await getJson<ListPage<Namespace>>(
        `/v1/applications/${encodeURIComponent(application)}/namespaces`,
      );
      return page.items;
    },

    async listLanguages(application) {
      const page = await getJson<ListPage<Language>>(
        `/v1/applications/${encodeURIComponent(application)}/languages`,
      );
      return page.items;
    },

    async listCells(application, environment, namespace, filters = {}) {
      const cells: Cell[] = [];
      const seenCursors = new Set<string>();
      let cursor: string | null = null;
      do {
        const params = new URLSearchParams();
        params.set('limit', '1000');
        if (cursor !== null) {
          params.set('cursor', cursor);
        }
        if (filters.locale) {
          params.set('locale', filters.locale);
        }
        if (filters.valueState) {
          params.set('valueState', filters.valueState);
        }
        if (filters.keyPrefix) {
          params.set('keyPrefix', filters.keyPrefix);
        }
        if (filters.exactKey) {
          params.set('exactKey', filters.exactKey);
        }
        const page = await getJson<CellPage>(
          `/v1/applications/${encodeURIComponent(application)}` +
            `/environments/${encodeURIComponent(environment)}` +
            `/namespaces/${encodeURIComponent(namespace)}/keys?${params.toString()}`,
        );
        cells.push(...page.items);
        cursor = page.nextCursor;
        // A repeated cursor would loop forever: reject it as a server bug
        // rather than paginating without bound.
        if (cursor !== null && cursor !== '') {
          if (seenCursors.has(cursor)) {
            throw new ApiError(
              500,
              'invalid_cursor_loop',
              'the server returned a repeated pagination cursor',
            );
          }
          seenCursors.add(cursor);
        }
      } while (cursor !== null && cursor !== '');
      return cells;
    },

    async getValue(application, environment, namespace, key, locale) {
      const body = await getJson<{
        namespaceSlug: string;
        translationKey: string;
        locale: string;
        value: string | null;
        valueRevision: string;
      }>(
        `${cellPath(application, environment, namespace, key)}` +
          `/values/${encodeURIComponent(locale)}`,
      );
      return {
        namespaceSlug: body.namespaceSlug,
        translationKey: body.translationKey,
        locale: body.locale,
        value: body.value,
        valueRevision: body.valueRevision,
      };
    },

    async putValue(
      application,
      environment,
      namespace,
      key,
      locale,
      value,
      putOptions,
    ) {
      if (!isValidULID(putOptions.idempotencyKey)) {
        throw new ApiError(
          0,
          'invalid_idempotency_key',
          'the idempotency key is not a canonical ULID',
        );
      }
      const path =
        `${cellPath(application, environment, namespace, key)}` +
        `/values/${encodeURIComponent(locale)}`;
      const body = JSON.stringify({
        value,
        baseVersion: putOptions.baseVersion,
      });
      const response = await mutationWithCSRFRefresh('PUT', path, body, {
        [IDEMPOTENCY_KEY_HEADER]: putOptions.idempotencyKey,
      });
      return {
        replayed: response.headers.get(IDEMPOTENCY_REPLAYED_HEADER) === 'true',
      };
    },

    // ---- P3-007 bulk workflows: snapshot export + atomic bulk upsert ----

    async exportEnvironment(application, environment, format) {
      if (format === 'locale-json') {
        throw new ApiError(
          0,
          'invalid_argument',
          'the environment export format must be canonical-json or canonical-ndjson; use exportLocale for locale-json',
        );
      }
      const accept =
        format === 'canonical-ndjson'
          ? CANONICAL_NDJSON_MEDIA_TYPE
          : CANONICAL_JSON_MEDIA_TYPE;
      return exportRequest(
        `/v1/applications/${encodeURIComponent(application)}` +
          `/environments/${encodeURIComponent(environment)}/export`,
        accept,
      );
    },

    async exportNamespace(application, environment, namespace, format) {
      if (format === 'locale-json') {
        throw new ApiError(
          0,
          'invalid_argument',
          'the namespace export format must be canonical-json or canonical-ndjson; use exportNamespaceLocale for locale-json',
        );
      }
      const accept =
        format === 'canonical-ndjson'
          ? CANONICAL_NDJSON_MEDIA_TYPE
          : CANONICAL_JSON_MEDIA_TYPE;
      return exportRequest(
        `/v1/applications/${encodeURIComponent(application)}` +
          `/environments/${encodeURIComponent(environment)}` +
          `/namespaces/${encodeURIComponent(namespace)}/export`,
        accept,
      );
    },

    async exportLocale(application, environment, locale) {
      return exportRequest(
        `/v1/applications/${encodeURIComponent(application)}` +
          `/environments/${encodeURIComponent(environment)}` +
          `/locales/${encodeURIComponent(locale)}/export`,
        'application/json',
      );
    },

    async exportNamespaceLocale(application, environment, namespace, locale) {
      return exportRequest(
        `/v1/applications/${encodeURIComponent(application)}` +
          `/environments/${encodeURIComponent(environment)}` +
          `/namespaces/${encodeURIComponent(namespace)}` +
          `/locales/${encodeURIComponent(locale)}/export`,
        'application/json',
      );
    },

    async bulkUpsert(application, environment, body, contentType, bulkOptions) {
      if (!isValidULID(bulkOptions.idempotencyKey)) {
        throw new ApiError(
          0,
          'invalid_idempotency_key',
          'the idempotency key is not a canonical ULID',
        );
      }
      if (
        contentType !== CANONICAL_JSON_MEDIA_TYPE &&
        contentType !== CANONICAL_NDJSON_MEDIA_TYPE
      ) {
        throw new ApiError(
          0,
          'invalid_argument',
          'the bulk upsert content type must be the canonical JSON or canonical NDJSON media type',
        );
      }
      const path =
        `/v1/applications/${encodeURIComponent(application)}` +
        `/environments/${encodeURIComponent(environment)}/imports:upsert`;
      const response = await mutationWithCSRFRefresh('POST', path, body, {
        'Content-Type': contentType,
        Accept: CANONICAL_JSON_MEDIA_TYPE,
        [IDEMPOTENCY_KEY_HEADER]: bulkOptions.idempotencyKey,
      });
      // P3-007 round-1 (ux): parse the full mutation envelope so callers
      // get operation + idempotency metadata, not just a bare replayed flag.
      const envelope = (await response.json()) as {
        kind?: string;
        operation?: string;
        originalStatus?: number;
        idempotency?: {
          idempotencyKey?: string;
          payloadHash?: string;
          completedAt?: string;
          expiresAt?: string;
        };
        record?: {
          idempotencyKey?: string;
          payloadHash?: string;
          completedAt?: string;
          expiresAt?: string;
        };
      };
      const meta = envelope.idempotency ?? envelope.record ?? {};
      return {
        replayed: response.headers.get(IDEMPOTENCY_REPLAYED_HEADER) === 'true',
        kind: envelope.kind ?? '',
        operation: envelope.operation ?? '',
        idempotencyKey: meta.idempotencyKey ?? '',
        payloadHash: meta.payloadHash ?? '',
        completedAt: meta.completedAt ?? '',
        expiresAt: meta.expiresAt ?? '',
        originalStatus: envelope.originalStatus,
      };
    },

    // ---- P4-008 diff/copy/replace review (DFF-004, API-008, CLT-003) ----

    async previewDiff(application, body, query, previewOptions) {
      requireULID(previewOptions.idempotencyKey);
      const headers: Record<string, string> = {
        [IDEMPOTENCY_KEY_HEADER]: previewOptions.idempotencyKey,
      };
      if (previewOptions.receipt !== undefined) {
        headers[RECEIPT_HEADER] = previewOptions.receipt;
      }
      const response = await mutationWithCSRFRefresh(
        'POST',
        `/v1/applications/${encodeURIComponent(application)}/diffs:preview` +
          previewQueryString(query),
        JSON.stringify(body),
        headers,
      );
      return parsePreviewOutcome(response);
    },

    async previewPreviousCopy(
      application,
      environment,
      body,
      query,
      previewOptions,
    ) {
      requireULID(previewOptions.idempotencyKey);
      const headers: Record<string, string> = {
        [IDEMPOTENCY_KEY_HEADER]: previewOptions.idempotencyKey,
      };
      if (previewOptions.receipt !== undefined) {
        headers[RECEIPT_HEADER] = previewOptions.receipt;
      }
      const response = await mutationWithCSRFRefresh(
        'POST',
        `/v1/applications/${encodeURIComponent(application)}` +
          `/environments/${encodeURIComponent(environment)}/copy-previous:preview` +
          previewQueryString(query),
        JSON.stringify(body),
        headers,
      );
      return parsePreviewOutcome(response);
    },

    async previewExactReplace(
      application,
      environment,
      body,
      query,
      previewOptions,
    ) {
      requireULID(previewOptions.idempotencyKey);
      const headers: Record<string, string> = {
        'Content-Type': CANONICAL_JSON_MEDIA_TYPE,
        [IDEMPOTENCY_KEY_HEADER]: previewOptions.idempotencyKey,
      };
      if (previewOptions.receipt !== undefined) {
        headers[RECEIPT_HEADER] = previewOptions.receipt;
      }
      const response = await mutationWithCSRFRefresh(
        'POST',
        `/v1/applications/${encodeURIComponent(application)}` +
          `/environments/${encodeURIComponent(environment)}/exact-replace:preview` +
          previewQueryString(query),
        body,
        headers,
      );
      return parsePreviewOutcome(response);
    },

    async reviewValuePage(application, query, receipt) {
      const page = await reviewRead<ReviewValuePage>(
        `/v1/applications/${encodeURIComponent(application)}` +
          '/diffs:preview/values' +
          reviewQueryString(query, true),
        receipt,
      );
      return page;
    },

    async reviewKeyPage(application, query, receipt) {
      const page = await reviewRead<ReviewKeyPage>(
        `/v1/applications/${encodeURIComponent(application)}` +
          '/diffs:preview/keys' +
          reviewQueryString(query, true),
        receipt,
      );
      return page;
    },

    async reviewExport(application, query, receipt) {
      const document = await reviewRead<ReviewExportDocument>(
        `/v1/applications/${encodeURIComponent(application)}` +
          '/diffs:preview/export' +
          reviewQueryString(query, false),
        receipt,
      );
      return document;
    },

    async applyPreviousCopy(application, environment, body, applyOptions) {
      requireULID(applyOptions.idempotencyKey);
      if (applyOptions.receipt === '') {
        throw new ApiError(
          0,
          'invalid_receipt',
          'the apply requires the X-I18N-Receipt capability the preview issued',
        );
      }
      const response = await mutationWithCSRFRefresh(
        'POST',
        `/v1/applications/${encodeURIComponent(application)}` +
          `/environments/${encodeURIComponent(environment)}/copy-previous:apply`,
        body,
        {
          'Content-Type': CANONICAL_JSON_MEDIA_TYPE,
          [IDEMPOTENCY_KEY_HEADER]: applyOptions.idempotencyKey,
          [RECEIPT_HEADER]: applyOptions.receipt,
        },
      );
      return parseApplyOutcome(response);
    },

    async applyExactReplace(application, environment, body, applyOptions) {
      requireULID(applyOptions.idempotencyKey);
      if (applyOptions.receipt === '') {
        throw new ApiError(
          0,
          'invalid_receipt',
          'the apply requires the X-I18N-Receipt capability the preview issued',
        );
      }
      const response = await mutationWithCSRFRefresh(
        'POST',
        `/v1/applications/${encodeURIComponent(application)}` +
          `/environments/${encodeURIComponent(environment)}/exact-replace:apply`,
        body,
        {
          'Content-Type': CANONICAL_JSON_MEDIA_TYPE,
          [IDEMPOTENCY_KEY_HEADER]: applyOptions.idempotencyKey,
          [RECEIPT_HEADER]: applyOptions.receipt,
        },
      );
      return parseApplyOutcome(response);
    },

    async exportEnvironmentConditional(
      application,
      environment,
      format,
      ifNoneMatch,
    ) {
      if (format === 'locale-json') {
        throw new ApiError(
          0,
          'invalid_argument',
          'the environment export format must be canonical-json or canonical-ndjson; use exportLocale for locale-json',
        );
      }
      const accept =
        format === 'canonical-ndjson'
          ? CANONICAL_NDJSON_MEDIA_TYPE
          : CANONICAL_JSON_MEDIA_TYPE;
      const response = await request(
        'GET',
        `/v1/applications/${encodeURIComponent(application)}` +
          `/environments/${encodeURIComponent(environment)}/export`,
        {
          headers: { Accept: accept, 'If-None-Match': ifNoneMatch },
        },
      );
      if (response.status === 304) {
        return { notModified: true, result: null };
      }
      if (!response.ok) {
        const error = await decodeError(response);
        if (error.status === 401) {
          notifySessionExpired();
        }
        throw error;
      }
      const body = await response.text();
      return {
        notModified: false,
        result: {
          body,
          contentType: response.headers.get('Content-Type') ?? '',
          contentRevision: response.headers.get('Content-Revision') ?? '',
          structureRevision: response.headers.get('Structure-Revision') ?? '',
          exportStructureHash:
            response.headers.get('Export-Structure-Hash') ?? '',
          etag: response.headers.get('ETag') ?? '',
        },
      };
    },
  };

  // exportRequest executes one authenticated export GET and classifies the
  // response. Export reads never touch API-008 (no Idempotency-Key); a
  // non-200 is decoded through the standard error envelope.
  async function exportRequest(
    path: string,
    accept: string,
  ): Promise<ExportResult> {
    const response = await request('GET', path, {
      headers: { Accept: accept },
    });
    if (!response.ok) {
      const error = await decodeError(response);
      if (error.status === 401) {
        notifySessionExpired();
      }
      throw error;
    }
    const body = await response.text();
    return {
      body,
      contentType: response.headers.get('Content-Type') ?? '',
      contentRevision: response.headers.get('Content-Revision') ?? '',
      structureRevision: response.headers.get('Structure-Revision') ?? '',
      exportStructureHash: response.headers.get('Export-Structure-Hash') ?? '',
      etag: response.headers.get('ETag') ?? '',
    };
  }

  // ---- P4-008 review helpers ----

  /** previewQueryString renders the closed preview query set (limit, order,
   *  cursor) — only the parameters the caller set are sent (the server
   *  hashes exact wire spellings; presence matters). */
  function previewQueryString(query: PreviewQuery): string {
    const params = new URLSearchParams();
    if (query.limit !== undefined) {
      params.set('limit', String(query.limit));
    }
    if (query.order !== undefined) {
      params.set('order', query.order);
    }
    if (query.cursor !== undefined && query.cursor !== '') {
      params.set('cursor', query.cursor);
    }
    const rendered = params.toString();
    return rendered === '' ? '' : `?${rendered}`;
  }

  /** reviewQueryString renders the closed receipt-bound review query set.
   *  The paged routes accept limit/cursor/order; the full export route
   *  accepts only the ordered pair and the optional namespace filter. */
  function reviewQueryString(
    query: ReviewPageQuery | ReviewExportQuery,
    paged: boolean,
  ): string {
    const params = new URLSearchParams();
    params.set('source', query.source);
    params.set('target', query.target);
    if (query.namespaceSlug !== undefined && query.namespaceSlug !== '') {
      params.set('namespaceSlug', query.namespaceSlug);
    }
    if (paged) {
      const pageQuery = query as ReviewPageQuery;
      if (pageQuery.limit !== undefined) {
        params.set('limit', String(pageQuery.limit));
      }
      if (pageQuery.cursor !== undefined && pageQuery.cursor !== '') {
        params.set('cursor', pageQuery.cursor);
      }
      if (pageQuery.order !== undefined) {
        params.set('order', pageQuery.order);
      }
    }
    return `?${params.toString()}`;
  }

  /** requireULID validates one caller-supplied API-008 key (mirroring
   *  putValue/bulkUpsert). */
  function requireULID(idempotencyKey: string): void {
    if (!isValidULID(idempotencyKey)) {
      throw new ApiError(
        0,
        'invalid_idempotency_key',
        'the idempotency key is not a canonical ULID',
      );
    }
  }

  /** parsePreviewOutcome parses one preview issuance response: a committed
   *  first execution (the diff-preview / copy-preview / exact-replace-preview
   *  document with the receipt) or a completed replay (the
   *  idempotent-replay-v1 envelope — NO receipt token, receiptRedacted). */
  async function parsePreviewOutcome(
    response: Response,
  ): Promise<PreviewOutcome> {
    const replayed =
      response.headers.get(IDEMPOTENCY_REPLAYED_HEADER) === 'true';
    const envelope = (await response.json()) as {
      kind?: string;
      receipt?: string;
      expiresAt?: string;
      validitySeconds?: number;
      summary?: DiffSummaryWire;
      details?: DiffDetailWire[];
      nextCursor?: string | null;
      changeSetHash?: string;
      sourceContentRevision?: string;
      targetContentRevision?: string;
      structureRevision?: string;
      desiredPayloadHash?: string;
      originalStatus?: number;
    };
    if (replayed || envelope.kind === 'idempotent-replay') {
      // API-008: a replay never returns the raw receipt token — the review
      // session cannot be recovered through the same key.
      return {
        replayed: true,
        receipt: null,
        expiresAt: '',
        validitySeconds: 0,
        summary: null,
        details: [],
        nextCursor: null,
        changeSetHash: '',
        sourceContentRevision: null,
        targetContentRevision: '',
        structureRevision: '',
        desiredPayloadHash: null,
        originalStatus: envelope.originalStatus ?? response.status,
      };
    }
    return {
      replayed: false,
      receipt: envelope.receipt ?? null,
      expiresAt: envelope.expiresAt ?? '',
      validitySeconds: envelope.validitySeconds ?? 0,
      summary: envelope.summary ?? null,
      details: envelope.details ?? [],
      nextCursor: envelope.nextCursor ?? null,
      changeSetHash: envelope.changeSetHash ?? '',
      sourceContentRevision: envelope.sourceContentRevision ?? null,
      targetContentRevision: envelope.targetContentRevision ?? '',
      structureRevision: envelope.structureRevision ?? '',
      desiredPayloadHash: envelope.desiredPayloadHash ?? null,
      originalStatus: null,
    };
  }

  /** parseApplyOutcome parses one apply response: the mutation-result-v1
   *  first execution or the idempotent-replay-v1 replay (originalStatus +
   *  bounded summary). */
  async function parseApplyOutcome(response: Response): Promise<ApplyOutcome> {
    const replayed =
      response.headers.get(IDEMPOTENCY_REPLAYED_HEADER) === 'true';
    const envelope = (await response.json()) as {
      kind?: string;
      operation?: string;
      originalStatus?: number;
    };
    return {
      replayed: replayed || envelope.kind === 'idempotent-replay',
      originalStatus:
        envelope.kind === 'idempotent-replay'
          ? (envelope.originalStatus ?? response.status)
          : null,
      operation: envelope.operation ?? '',
    };
  }

  /** reviewRead executes one receipt-bound review GET (values/keys/export)
   *  and classifies the response. The receipt is validated read-only by the
   *  server; a 401 means the session itself is dead. */
  async function reviewRead<T>(path: string, receipt: string): Promise<T> {
    const response = await request('GET', path, {
      headers: {
        Accept: CANONICAL_JSON_MEDIA_TYPE,
        [RECEIPT_HEADER]: receipt,
      },
    });
    if (!response.ok) {
      const error = await decodeError(response);
      if (error.status === 401) {
        notifySessionExpired();
      }
      throw error;
    }
    return (await response.json()) as T;
  }
}
