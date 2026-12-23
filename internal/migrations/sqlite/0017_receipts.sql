-- Migration 0017: opaque preview receipts (P4-003, DFF-004, DOM-011,
-- ADR-0016).
--
-- receipt_records stores the server-side state of one opaque preview
-- receipt. The raw r1_ token is NEVER stored: only its SHA-256 hash, so a
-- database read never yields a reusable capability. Token comparison uses a
-- constant-time hash/equality path.
--
-- A receipt binds: the operation (the closed set of receipt-bound
-- operationIds registered in api/openapi/v1/openapi.json — applyExactReplace,
-- applyPreviousCopy, previewDiff; P4-003 fix-round ruling 1: the OpenAPI
-- registry wins. The preview request operationIds previewExactReplace and
-- previewPreviousCopy scope the preview REQUEST under API-008 and are never
-- bound into a receipt), the application and target environment, the
-- optional source environment (copy/diff receipts only — exact-replace
-- receipts have NO source), the complete namespace/locale scope, the
-- relevant content revisions (target content revision, optional source
-- content revision, per-namespace content revisions), the application
-- structure revision, the optional canonical desired-payload SHA-256
-- (exact-replace only), the change-set SHA-256, the issue/expiry timestamps
-- (exactly 900 seconds apart — fixed 15-minute validity, never extended by
-- record retention), and bounded change counts.
--
-- Bounded receipt metadata may remain stored for the API-008 retention
-- window (400 days default), but that retention NEVER extends the 15-minute
-- validity: a first-time apply at or after expires_at returns 409
-- receipt_expired regardless of how long the metadata row survives.
--
-- Timestamps are TEXT in RFC3339Nano UTC on every backend (ARC-003).

CREATE TABLE receipt_records (
    token_hash TEXT NOT NULL PRIMARY KEY,
    operation TEXT NOT NULL,
    application_slug TEXT NOT NULL,
    target_environment TEXT NOT NULL,
    source_environment TEXT,
    scope_namespaces TEXT NOT NULL,
    scope_locales TEXT NOT NULL,
    target_content_revision TEXT NOT NULL,
    source_content_revision TEXT,
    namespace_content_revisions TEXT NOT NULL,
    structure_revision TEXT NOT NULL,
    desired_payload_hash TEXT,
    change_set_hash TEXT NOT NULL,
    change_counts TEXT NOT NULL,
    issued_at TEXT NOT NULL,
    expires_at TEXT NOT NULL,
    consumed_at TEXT
);

CREATE INDEX receipt_records_expiry ON receipt_records (expires_at);
CREATE INDEX receipt_records_application ON receipt_records (application_slug, target_environment);
