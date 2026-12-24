package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sempeters/i18n/api/client"
)

// review_fixround_test.go pins the P4-009 fix-round rulings
// (.tmp/RULINGS-P4009-FIX.md):
//   - H-1: --all walks stream NDJSON per page (bounded memory, proven by the
//     scale test), JSON collections are bounded by maxCollectedWalkItems, and
//     a mid-walk failure emits the cli-walk-partial document plus the stderr
//     error envelope with a non-zero exit — never silence.
//   - H-2: the apply result document prints FIRST (always with the ULID key),
//     then the refresh runs; a refresh failure after a landed apply answers
//     the distinct exit 12 with retry-the-refresh guidance (proving tests).
//   - H-3: a transport failure during an apply send answers the distinct exit
//     13 with the ULID key and same-key-retry guidance (proving tests).
//   - H-5a: every new command's JSON+NDJSON output is pinned BYTE FOR BYTE
//     (field order, indentation, trailing newline) by the generated golden
//     literals in this file.
//   - H-6: multi-page pagination coverage for every walk plus repeated-cursor
//     guards.
//   - MINOR fixes: refresh flag pairing, recovery guidance on preview
//     commands too, mid-walk replay reclassified as a usage error, distinct
//     cli-diff-review / cli-diff-key-review kinds, diff preview registering
//     no --cursor/--receipt flags.
//
// H-7 (full-envelope client structs) is pinned at the wire layer in
// api/client/review_test.go; the cli-apply-result goldens here show the
// carried changeCounts, revisionVector, changeSetHash, and
// desiredPayloadHash fields in the CLI output.
//
// The golden literals are GENERATED from the real command output (a
// temporary dump test wrote them; they are never hand-transcribed). If a
// command's output changes intentionally, regenerate the literal and review
// the diff — do not weaken the assertion.

// Code-generated golden literals for TestFixRoundExactByteGoldens (H-5a).
// GENERATED from the real command output — do not hand-edit; regenerate and
// review the diff when a command output changes intentionally.

const goldenDiffPreviewExact = "{\n  \"schemaVersion\": 1,\n  \"kind\": \"diff-preview\",\n  \"receipt\": \"r1_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\",\n  \"issuedAt\": \"2026-01-01T00:00:00Z\",\n  \"expiresAt\": \"2026-01-01T00:15:00Z\",\n  \"validitySeconds\": 900,\n  \"sourceContentRevision\": \"3\",\n  \"targetContentRevision\": \"5\",\n  \"structureRevision\": \"2\",\n  \"changeSetHash\": \"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\",\n  \"summary\": {\n    \"creations\": 1,\n    \"deletions\": 0,\n    \"modifications\": 1,\n    \"unchanged\": 0\n  },\n  \"details\": [\n    {\n      \"namespaceSlug\": \"app\",\n      \"translationKey\": \"greeting\",\n      \"changeType\": \"modification\",\n      \"values\": [\n        {\n          \"locale\": \"en\",\n          \"changeType\": \"modification\",\n          \"sourceValue\": \"Hello\",\n          \"targetValue\": \"Hi\",\n          \"sourceValueRevision\": \"1\",\n          \"targetValueRevision\": \"2\"\n        }\n      ]\n    }\n  ],\n  \"nextCursor\": null\n}\n"

const goldenDiffPreviewReplayExact = "{\n  \"kind\": \"cli-preview-replay\",\n  \"replay\": {\n    \"schemaVersion\": 1,\n    \"kind\": \"idempotent-replay\",\n    \"operation\": \"previewDiff\",\n    \"originalStatus\": 200,\n    \"summary\": {\n      \"resourceType\": \"diff\",\n      \"resourceId\": \"diff/acme/dev/prod\",\n      \"state\": \"previewed\",\n      \"receiptRedacted\": true,\n      \"receiptExpiresAt\": \"2026-01-01T00:15:00.000Z\",\n      \"changeSetHash\": \"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\"\n    },\n    \"record\": {\n      \"idempotencyKey\": \"01ARZ3NDEKTSV4RRFFQ69G5FAV\",\n      \"payloadHash\": \"sha256:abc\",\n      \"completedAt\": \"2026-01-01T00:00:00Z\",\n      \"expiresAt\": \"2027-01-01T00:00:00Z\"\n    },\n    \"resultExpired\": false\n  },\n  \"replayed\": true,\n  \"schemaVersion\": 1\n}\n"

const goldenDiffReviewValuesExact = "{\n  \"schemaVersion\": 1,\n  \"kind\": \"diff-preview-value-page\",\n  \"application\": \"acme\",\n  \"source\": \"dev\",\n  \"target\": \"prod\",\n  \"items\": [\n    {\n      \"namespaceSlug\": \"app\",\n      \"translationKey\": \"greeting\",\n      \"changeType\": \"modification\",\n      \"values\": [\n        {\n          \"locale\": \"en\",\n          \"changeType\": \"modification\",\n          \"sourceValue\": \"Hello\",\n          \"targetValue\": \"Hi\",\n          \"sourceValueRevision\": \"1\",\n          \"targetValueRevision\": \"2\"\n        }\n      ]\n    }\n  ],\n  \"nextCursor\": null,\n  \"sourceContentRevision\": \"3\",\n  \"targetContentRevision\": \"5\",\n  \"structureRevision\": \"2\",\n  \"changeSetHash\": \"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\"\n}\n"

const goldenDiffReviewAllJSONExact = "{\n  \"items\": [\n    {\n      \"namespaceSlug\": \"app\",\n      \"translationKey\": \"greeting\",\n      \"changeType\": \"modification\",\n      \"values\": [\n        {\n          \"locale\": \"en\",\n          \"changeType\": \"modification\",\n          \"sourceValue\": \"Hello\",\n          \"targetValue\": \"Hi\",\n          \"sourceValueRevision\": \"1\",\n          \"targetValueRevision\": \"2\"\n        }\n      ]\n    }\n  ],\n  \"kind\": \"cli-diff-review\",\n  \"nextCursor\": null,\n  \"pages\": 1,\n  \"receipt\": \"r1_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\",\n  \"schemaVersion\": 1\n}\n"

const goldenDiffReviewAllNDJSONExact = "{\"namespaceSlug\":\"app\",\"translationKey\":\"greeting\",\"changeType\":\"modification\",\"values\":[{\"locale\":\"en\",\"changeType\":\"modification\",\"sourceValue\":\"Hello\",\"targetValue\":\"Hi\",\"sourceValueRevision\":\"1\",\"targetValueRevision\":\"2\"}]}\n{\"schemaVersion\":1,\"kind\":\"diff-detail-cursor\",\"nextCursor\":null}\n"

const goldenDiffReviewKeysExact = "{\n  \"schemaVersion\": 1,\n  \"kind\": \"diff-preview-key-page\",\n  \"application\": \"acme\",\n  \"source\": \"dev\",\n  \"target\": \"prod\",\n  \"items\": [\n    {\n      \"namespaceSlug\": \"app\",\n      \"translationKey\": \"greeting\",\n      \"changeType\": \"modification\",\n      \"createdValues\": 0,\n      \"modifiedValues\": 1,\n      \"deletedValues\": 0,\n      \"missingValues\": 0,\n      \"unchangedValues\": 0\n    }\n  ],\n  \"nextCursor\": null,\n  \"sourceContentRevision\": \"3\",\n  \"targetContentRevision\": \"5\",\n  \"structureRevision\": \"2\",\n  \"changeSetHash\": \"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\"\n}\n"

const goldenDiffReviewKeysAllExact = "{\n  \"items\": [\n    {\n      \"namespaceSlug\": \"app\",\n      \"translationKey\": \"greeting\",\n      \"changeType\": \"modification\",\n      \"createdValues\": 0,\n      \"modifiedValues\": 1,\n      \"deletedValues\": 0,\n      \"missingValues\": 0,\n      \"unchangedValues\": 0\n    }\n  ],\n  \"kind\": \"cli-diff-key-review\",\n  \"nextCursor\": null,\n  \"pages\": 1,\n  \"receipt\": \"r1_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\",\n  \"schemaVersion\": 1\n}\n"

const goldenDiffReviewExportExact = "{\n  \"schemaVersion\": 1,\n  \"kind\": \"diff-preview-export\",\n  \"application\": \"acme\",\n  \"source\": \"dev\",\n  \"target\": \"prod\",\n  \"locales\": [\n    \"en\"\n  ],\n  \"namespaces\": [\n    \"app\"\n  ],\n  \"summary\": {\n    \"creations\": 1,\n    \"deletions\": 0,\n    \"modifications\": 0,\n    \"unchanged\": 0\n  },\n  \"details\": [],\n  \"keys\": [],\n  \"sourceContentRevision\": \"3\",\n  \"targetContentRevision\": \"5\",\n  \"structureRevision\": \"2\",\n  \"changeSetHash\": \"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\"\n}\n"

const goldenCopyPreviewExact = "{\n  \"schemaVersion\": 1,\n  \"kind\": \"copy-preview\",\n  \"receipt\": \"r1_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\",\n  \"issuedAt\": \"2026-01-01T00:00:00Z\",\n  \"expiresAt\": \"2026-01-01T00:15:00Z\",\n  \"validitySeconds\": 900,\n  \"sourceContentRevision\": \"3\",\n  \"targetContentRevision\": \"5\",\n  \"structureRevision\": \"2\",\n  \"changeSetHash\": \"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\",\n  \"summary\": {\n    \"creations\": 1,\n    \"deletions\": 0,\n    \"modifications\": 1,\n    \"unchanged\": 0\n  },\n  \"details\": [\n    {\n      \"namespaceSlug\": \"app\",\n      \"translationKey\": \"greeting\",\n      \"changeType\": \"modification\",\n      \"values\": [\n        {\n          \"locale\": \"en\",\n          \"changeType\": \"modification\",\n          \"sourceValue\": \"Hello\",\n          \"targetValue\": \"Hi\",\n          \"sourceValueRevision\": \"1\",\n          \"targetValueRevision\": \"2\"\n        }\n      ]\n    }\n  ],\n  \"nextCursor\": null\n}\n"

const goldenCopyPreviewAllExact = "{\n  \"changeSetHash\": \"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\",\n  \"details\": [\n    {\n      \"namespaceSlug\": \"app\",\n      \"translationKey\": \"greeting\",\n      \"changeType\": \"modification\",\n      \"values\": [\n        {\n          \"locale\": \"en\",\n          \"changeType\": \"modification\",\n          \"sourceValue\": \"Hello\",\n          \"targetValue\": \"Hi\",\n          \"sourceValueRevision\": \"1\",\n          \"targetValueRevision\": \"2\"\n        }\n      ]\n    },\n    {\n      \"namespaceSlug\": \"app\",\n      \"translationKey\": \"greeting\",\n      \"changeType\": \"modification\",\n      \"values\": [\n        {\n          \"locale\": \"en\",\n          \"changeType\": \"modification\",\n          \"sourceValue\": \"Hello\",\n          \"targetValue\": \"Hi\",\n          \"sourceValueRevision\": \"1\",\n          \"targetValueRevision\": \"2\"\n        }\n      ]\n    }\n  ],\n  \"expiresAt\": \"2026-01-01T00:15:00Z\",\n  \"flow\": \"copy-previous\",\n  \"kind\": \"cli-preview-collection\",\n  \"pages\": 2,\n  \"receipt\": \"r1_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb\",\n  \"schemaVersion\": 1,\n  \"sourceContentRevision\": \"3\",\n  \"structureRevision\": \"2\",\n  \"summary\": {\n    \"creations\": 1,\n    \"deletions\": 0,\n    \"modifications\": 1,\n    \"unchanged\": 0\n  },\n  \"targetContentRevision\": \"5\"\n}\n"

const goldenCopyApplyExact = "{\n  \"idempotencyKey\": \"01ARZ3NDEKTSV4RRFFQ69G5FAV\",\n  \"kind\": \"cli-apply-result\",\n  \"replayed\": false,\n  \"result\": {\n    \"schemaVersion\": 1,\n    \"kind\": \"mutation-result\",\n    \"operation\": \"applyPreviousCopy\",\n    \"result\": {\n      \"resourceType\": \"environment\",\n      \"resourceId\": \"prod\",\n      \"state\": \"replaced\",\n      \"changeCounts\": {\n        \"createdKeys\": 0,\n        \"modifiedKeys\": 1,\n        \"deletedKeys\": 0,\n        \"createdValues\": 0,\n        \"modifiedValues\": 1,\n        \"deletedValues\": 0,\n        \"missingValues\": 0\n      },\n      \"revisionVector\": {\n        \"contentRevision\": \"6\",\n        \"structureRevision\": \"2\",\n        \"exportStructureHash\": \"sha256:abc\"\n      },\n      \"changeSetHash\": \"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\"\n    },\n    \"idempotency\": {\n      \"idempotencyKey\": \"01ARZ3NDEKTSV4RRFFQ69G5FAV\",\n      \"payloadHash\": \"sha256:abc\",\n      \"replayed\": false,\n      \"completedAt\": \"2026-01-01T00:00:00Z\",\n      \"expiresAt\": \"2027-01-01T00:00:00Z\"\n    },\n    \"resultExpired\": false\n  },\n  \"schemaVersion\": 1\n}\n"

const goldenCopyApplyReplayExact = "{\n  \"idempotencyKey\": \"01ARZ3NDEKTSV4RRFFQ69G5FAV\",\n  \"kind\": \"cli-apply-result\",\n  \"replayed\": true,\n  \"result\": {\n    \"schemaVersion\": 1,\n    \"kind\": \"idempotent-replay\",\n    \"operation\": \"applyPreviousCopy\",\n    \"originalStatus\": 200,\n    \"summary\": {\n      \"resourceType\": \"environment\",\n      \"state\": \"replaced\"\n    },\n    \"record\": {\n      \"idempotencyKey\": \"01ARZ3NDEKTSV4RRFFQ69G5FAV\",\n      \"payloadHash\": \"sha256:abc\",\n      \"completedAt\": \"2026-01-01T00:00:00Z\",\n      \"expiresAt\": \"2027-01-01T00:00:00Z\"\n    },\n    \"resultExpired\": false\n  },\n  \"schemaVersion\": 1\n}\n"

const goldenCopyApplyRefreshUpdatedExact = "{\n  \"idempotencyKey\": \"01ARZ3NDEKTSV4RRFFQ69G5FAV\",\n  \"kind\": \"cli-apply-result\",\n  \"replayed\": false,\n  \"result\": {\n    \"schemaVersion\": 1,\n    \"kind\": \"mutation-result\",\n    \"operation\": \"applyPreviousCopy\",\n    \"result\": {\n      \"resourceType\": \"environment\",\n      \"state\": \"replaced\"\n    },\n    \"idempotency\": {\n      \"idempotencyKey\": \"01ARZ3NDEKTSV4RRFFQ69G5FAV\",\n      \"payloadHash\": \"sha256:abc\",\n      \"replayed\": false,\n      \"completedAt\": \"2026-01-01T00:00:00Z\",\n      \"expiresAt\": \"2027-01-01T00:00:00Z\"\n    },\n    \"resultExpired\": false\n  },\n  \"schemaVersion\": 1\n}\n{\n  \"bytes\": 50,\n  \"contentRevision\": \"6\",\n  \"contentType\": \"application/vnd.i18n.canonical+json; schema=1\",\n  \"etag\": \"\\\"v1-cafebabe\\\"\",\n  \"file\": \"{{SNAPSHOT_FILE}}\",\n  \"format\": \"canonical-json\",\n  \"kind\": \"cli-snapshot-refresh\",\n  \"schemaVersion\": 1,\n  \"status\": \"updated\",\n  \"structureRevision\": \"2\"\n}\n"

const goldenCopyApplyRefreshUnchangedExact = "{\n  \"idempotencyKey\": \"01ARZ3NDEKTSV4RRFFQ69G5FAV\",\n  \"kind\": \"cli-apply-result\",\n  \"replayed\": false,\n  \"result\": {\n    \"schemaVersion\": 1,\n    \"kind\": \"mutation-result\",\n    \"operation\": \"applyPreviousCopy\",\n    \"result\": {\n      \"resourceType\": \"environment\",\n      \"state\": \"replaced\"\n    },\n    \"idempotency\": {\n      \"idempotencyKey\": \"01ARZ3NDEKTSV4RRFFQ69G5FAV\",\n      \"payloadHash\": \"sha256:abc\",\n      \"replayed\": false,\n      \"completedAt\": \"2026-01-01T00:00:00Z\",\n      \"expiresAt\": \"2027-01-01T00:00:00Z\"\n    },\n    \"resultExpired\": false\n  },\n  \"schemaVersion\": 1\n}\n{\n  \"file\": \"{{SNAPSHOT_FILE}}\",\n  \"format\": \"canonical-json\",\n  \"kind\": \"cli-snapshot-refresh\",\n  \"schemaVersion\": 1,\n  \"status\": \"unchanged\"\n}\n"

const goldenExactPreviewExact = "{\n  \"schemaVersion\": 1,\n  \"kind\": \"exact-replace-preview\",\n  \"receipt\": \"r1_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\",\n  \"issuedAt\": \"2026-01-01T00:00:00Z\",\n  \"expiresAt\": \"2026-01-01T00:15:00Z\",\n  \"validitySeconds\": 900,\n  \"targetContentRevision\": \"5\",\n  \"structureRevision\": \"2\",\n  \"desiredPayloadHash\": \"sha256:abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789\",\n  \"changeSetHash\": \"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\",\n  \"summary\": {\n    \"creations\": 1,\n    \"deletions\": 1,\n    \"modifications\": 0,\n    \"unchanged\": 0\n  },\n  \"details\": [],\n  \"nextCursor\": null\n}\n"

const goldenExactPreviewAllExact = "{\n  \"changeSetHash\": \"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\",\n  \"desiredPayloadHash\": \"sha256:abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789\",\n  \"details\": [],\n  \"expiresAt\": \"2026-01-01T00:15:00Z\",\n  \"flow\": \"exact-replace\",\n  \"kind\": \"cli-preview-collection\",\n  \"pages\": 2,\n  \"receipt\": \"r1_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb\",\n  \"schemaVersion\": 1,\n  \"structureRevision\": \"2\",\n  \"summary\": {\n    \"creations\": 1,\n    \"deletions\": 1,\n    \"modifications\": 0,\n    \"unchanged\": 0\n  },\n  \"targetContentRevision\": \"5\"\n}\n"

const goldenExactApplyExact = "{\n  \"idempotencyKey\": \"01ARZ3NDEKTSV4RRFFQ69G5FAV\",\n  \"kind\": \"cli-apply-result\",\n  \"replayed\": false,\n  \"result\": {\n    \"schemaVersion\": 1,\n    \"kind\": \"mutation-result\",\n    \"operation\": \"applyExactReplace\",\n    \"result\": {\n      \"resourceType\": \"environment\",\n      \"resourceId\": \"prod\",\n      \"state\": \"replaced\",\n      \"revisionVector\": {\n        \"contentRevision\": \"6\",\n        \"structureRevision\": \"2\",\n        \"exportStructureHash\": \"sha256:abc\"\n      },\n      \"desiredPayloadHash\": \"sha256:abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789\",\n      \"changeSetHash\": \"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\"\n    },\n    \"idempotency\": {\n      \"idempotencyKey\": \"01ARZ3NDEKTSV4RRFFQ69G5FAV\",\n      \"payloadHash\": \"sha256:abc\",\n      \"replayed\": false,\n      \"completedAt\": \"2026-01-01T00:00:00Z\",\n      \"expiresAt\": \"2027-01-01T00:00:00Z\"\n    },\n    \"resultExpired\": false\n  },\n  \"schemaVersion\": 1\n}\n"

const goldenDiffReviewAllPartialExact = "{\n  \"items\": [\n    {\n      \"namespaceSlug\": \"app\",\n      \"translationKey\": \"greeting\",\n      \"changeType\": \"modification\",\n      \"values\": [\n        {\n          \"locale\": \"en\",\n          \"changeType\": \"modification\",\n          \"sourceValue\": \"Hello\",\n          \"targetValue\": \"Hi\",\n          \"sourceValueRevision\": \"1\",\n          \"targetValueRevision\": \"2\"\n        }\n      ]\n    }\n  ],\n  \"kind\": \"cli-walk-partial\",\n  \"pages\": 1,\n  \"receipt\": \"r1_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\",\n  \"schemaVersion\": 1,\n  \"walk\": \"diff-review-values\",\n  \"walkError\": \"internal_error: boom (request 01ARZ3NDEKTSV4RRFFQ69G5FAW)\"\n}\n"

// goldenKeyPageDocument is the scripted key-page answer of the keys goldens.
const goldenKeyPageDocument = "{\n  \"schemaVersion\": 1,\n  \"kind\": \"diff-preview-key-page\",\n  \"application\": \"acme\",\n  \"source\": \"dev\",\n  \"target\": \"prod\",\n  \"items\": [{\"namespaceSlug\": \"app\", \"translationKey\": \"greeting\", \"changeType\": \"modification\", \"createdValues\": 0, \"modifiedValues\": 1, \"deletedValues\": 0, \"missingValues\": 0, \"unchangedValues\": 0}],\n  \"nextCursor\": null,\n  \"sourceContentRevision\": \"3\",\n  \"targetContentRevision\": \"5\",\n  \"structureRevision\": \"2\",\n  \"changeSetHash\": \"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\"\n}"

// goldenExportDocument is the scripted export answer of the export golden.
const goldenExportDocument = "{\n  \"schemaVersion\": 1,\n  \"kind\": \"diff-preview-export\",\n  \"application\": \"acme\",\n  \"source\": \"dev\",\n  \"target\": \"prod\",\n  \"locales\": [\"en\"],\n  \"namespaces\": [\"app\"],\n  \"summary\": {\"creations\": 1, \"deletions\": 0, \"modifications\": 0, \"unchanged\": 0},\n  \"details\": [],\n  \"keys\": [],\n  \"sourceContentRevision\": \"3\",\n  \"targetContentRevision\": \"5\",\n  \"structureRevision\": \"2\",\n  \"changeSetHash\": \"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\"\n}"

// goldenFullShapeApplyDocument is the scripted full-shape mutation-result
// answer of the copy-apply golden (H-7: every registered envelope field).
const goldenFullShapeApplyDocument = "{\"schemaVersion\":1,\"kind\":\"mutation-result\",\"operation\":\"applyPreviousCopy\",\"result\":{\"resourceType\":\"environment\",\"resourceId\":\"prod\",\"state\":\"replaced\",\"changeCounts\":{\"createdKeys\":0,\"modifiedKeys\":1,\"deletedKeys\":0,\"createdValues\":0,\"modifiedValues\":1,\"deletedValues\":0,\"missingValues\":0},\"revisionVector\":{\"contentRevision\":\"6\",\"structureRevision\":\"2\",\"exportStructureHash\":\"sha256:abc\"},\"changeSetHash\":\"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\"},\"idempotency\":{\"idempotencyKey\":\"01ARZ3NDEKTSV4RRFFQ69G5FAV\",\"payloadHash\":\"sha256:abc\",\"replayed\":false,\"completedAt\":\"2026-01-01T00:00:00Z\",\"expiresAt\":\"2027-01-01T00:00:00Z\"},\"resultExpired\":false}"

// goldenExactApplyDocument is the scripted exact-replace mutation-result
// answer of the exact-apply golden (carries desiredPayloadHash).
const goldenExactApplyDocument = "{\"schemaVersion\":1,\"kind\":\"mutation-result\",\"operation\":\"applyExactReplace\",\"result\":{\"resourceType\":\"environment\",\"resourceId\":\"prod\",\"state\":\"replaced\",\"desiredPayloadHash\":\"sha256:abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789\",\"changeSetHash\":\"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\",\"revisionVector\":{\"contentRevision\":\"6\",\"structureRevision\":\"2\",\"exportStructureHash\":\"sha256:abc\"}},\"idempotency\":{\"idempotencyKey\":\"01ARZ3NDEKTSV4RRFFQ69G5FAV\",\"payloadHash\":\"sha256:abc\",\"replayed\":false,\"completedAt\":\"2026-01-01T00:00:00Z\",\"expiresAt\":\"2027-01-01T00:00:00Z\"},\"resultExpired\":false}"

// ---------------------------------------------------------------------------
// Shared helpers for the fix-round tests.
// ---------------------------------------------------------------------------

// countingDiscardWriter discards written bytes while counting them and the
// newlines, so the H-1 scale test measures the CLI's memory without the test
// itself buffering the streamed output.
type countingDiscardWriter struct {
	bytes int
	lines int
}

func (w *countingDiscardWriter) Write(p []byte) (int, error) {
	w.bytes += len(p)
	w.lines += bytes.Count(p, []byte{'\n'})
	return len(p), nil
}

// closedServerURL returns the URL of an already-closed server: every request
// fails at the transport layer with no HTTP response (the H-3 uncertain
// outcome class).
func closedServerURL(t *testing.T) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := server.URL
	server.Close()
	return url
}

// assertExactOutput fails unless got is byte-identical to want, reporting the
// first differing byte offset with context (H-5a).
func assertExactOutput(t *testing.T, name, got, want string) {
	t.Helper()
	if got == want {
		return
	}
	limit := len(got)
	if len(want) < limit {
		limit = len(want)
	}
	offset := 0
	for offset < limit && got[offset] == want[offset] {
		offset++
	}
	t.Errorf("%s: output differs at byte %d (got %d bytes, want %d)\ngot  context: %q\nwant context: %q",
		name, offset, len(got), len(want), contextAround(got, offset), contextAround(want, offset))
}

// contextAround returns up to 40 bytes of context around offset.
func contextAround(s string, offset int) string {
	start := offset - 40
	if start < 0 {
		start = 0
	}
	end := offset + 40
	if end > len(s) {
		end = len(s)
	}
	return s[start:end]
}

// walkMock is a scripted mock server for the walk tests, recording every
// request like reviewMockMux does.
type walkMock struct {
	server   *httptest.Server
	requests []recordedCLIRequest
}

func (m *walkMock) record(r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	m.requests = append(m.requests, recordedCLIRequest{
		method:         r.Method,
		path:           r.URL.Path,
		rawQuery:       r.URL.RawQuery,
		contentType:    r.Header.Get("Content-Type"),
		idempotencyKey: r.Header.Get("Idempotency-Key"),
		receipt:        r.Header.Get("X-I18N-Receipt"),
		ifNoneMatch:    r.Header.Get("If-None-Match"),
		body:           string(body),
	})
}

// countPath returns how many recorded requests hit the given path.
func (m *walkMock) countPath(path string) int {
	count := 0
	for _, request := range m.requests {
		if request.path == path {
			count++
		}
	}
	return count
}

// walkRequests returns the recorded requests that hit the given path, in
// order.
func (m *walkMock) walkRequests(path string) []recordedCLIRequest {
	var out []recordedCLIRequest
	for _, request := range m.requests {
		if request.path == path {
			out = append(out, request)
		}
	}
	return out
}

// walkErrorBody is the fixed 500 internal_error envelope the scripted mocks
// answer on a failed page.
const walkErrorBody = `{"schemaVersion":1,"kind":"error","error":{"status":500,"code":"internal_error","message":"boom","requestId":"01ARZ3NDEKTSV4RRFFQ69G5FAW","retryable":false,"details":[]}}`

// writeWalkError answers one scripted page failure.
func writeWalkError(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/vnd.i18n.error+json; schema=1")
	w.WriteHeader(500)
	_, _ = w.Write([]byte(walkErrorBody))
}

// diffWalkServer serves one diff-review route (values, or keys when keys is
// true) with a scripted page sequence for the H-1/H-6 walk tests. Page 1 is
// requested without a cursor; a request with cursor "c-N" serves page N+1.
// failPage (1-based, 0 = never) answers that page with a 500; loopCursor
// makes every page answer nextCursor "loop" (the repeated-cursor guard);
// otherwise page k < pages answers nextCursor "c-k".
func diffWalkServer(t *testing.T, keys bool, pages, perPage, failPage int, loopCursor bool) *walkMock {
	t.Helper()
	mock := &walkMock{}
	mock.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mock.record(r)
		page := 1
		if cursor := r.URL.Query().Get("cursor"); cursor != "" {
			if loopCursor {
				page = 2
			} else {
				var n int
				fmt.Sscanf(cursor, "c-%d", &n)
				page = n + 1
			}
		}
		if failPage > 0 && page == failPage {
			writeWalkError(w)
			return
		}
		var body strings.Builder
		if keys {
			body.WriteString(`{"schemaVersion":1,"kind":"diff-preview-key-page","application":"acme","source":"dev","target":"prod","items":[`)
			for i := 0; i < perPage; i++ {
				if i > 0 {
					body.WriteString(",")
				}
				body.WriteString(`{"namespaceSlug":"app","translationKey":"key-`)
				body.WriteString(strconv.Itoa(page))
				body.WriteByte('-')
				body.WriteString(strconv.Itoa(i))
				body.WriteString(`","changeType":"modification","createdValues":0,"modifiedValues":1,"deletedValues":0,"missingValues":0,"unchangedValues":0}`)
			}
		} else {
			body.WriteString(`{"schemaVersion":1,"kind":"diff-preview-value-page","application":"acme","source":"dev","target":"prod","items":[`)
			for i := 0; i < perPage; i++ {
				if i > 0 {
					body.WriteString(",")
				}
				body.WriteString(`{"namespaceSlug":"app","translationKey":"key-`)
				body.WriteString(strconv.Itoa(page))
				body.WriteByte('-')
				body.WriteString(strconv.Itoa(i))
				body.WriteString(`","changeType":"modification","values":[{"locale":"en","changeType":"modification","sourceValue":"Hello","targetValue":"Hi","sourceValueRevision":"1","targetValueRevision":"2"}]}`)
			}
		}
		body.WriteString(`],"nextCursor":`)
		switch {
		case loopCursor:
			body.WriteString(`"loop"`)
		case page < pages:
			body.WriteString(`"c-`)
			body.WriteString(strconv.Itoa(page))
			body.WriteByte('"')
		default:
			body.WriteString(`null`)
		}
		body.WriteString(`,"sourceContentRevision":"3","targetContentRevision":"5","structureRevision":"2","changeSetHash":"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}`)
		w.Header().Set("Content-Type", "application/vnd.i18n.canonical+json; schema=1")
		_, _ = w.Write([]byte(body.String()))
	}))
	t.Cleanup(mock.server.Close)
	return mock
}

// copyPageDocument renders one copy-preview page document with one detail
// keyed key-<page>, the given receipt, and the given next cursor ("" = null).
func copyPageDocument(page int, receipt, nextCursor string) string {
	document := strings.Replace(goldenDiffPreviewDocument, `"kind": "diff-preview"`, `"kind": "copy-preview"`, 1)
	document = strings.Replace(document, goldenReceipt, receipt, 1)
	document = strings.Replace(document, `"translationKey": "greeting"`, `"translationKey": "key-`+fmt.Sprint(page)+`"`, 1)
	if nextCursor != "" {
		document = strings.Replace(document, `"nextCursor": null`, `"nextCursor": "`+nextCursor+`"`, 1)
	}
	return document
}

// exactPageDocument renders one exact-replace preview page document with one
// detail keyed key-<page>, the given receipt, and the given next cursor.
func exactPageDocument(page int, receipt, nextCursor string) string {
	detail := `{"namespaceSlug":"app","translationKey":"key-` + fmt.Sprint(page) + `","changeType":"modification","values":[{"locale":"en","changeType":"modification","sourceValue":"Hello","targetValue":"Hi","sourceValueRevision":"1","targetValueRevision":"2"}]}`
	document := strings.Replace(goldenExactReplacePreviewDocument, `"details": []`, `"details": [`+detail+`]`, 1)
	document = strings.Replace(document, goldenReceipt, receipt, 1)
	if nextCursor != "" {
		document = strings.Replace(document, `"nextCursor": null`, `"nextCursor": "`+nextCursor+`"`, 1)
	}
	return document
}

// receiptForPage returns the scripted re-issued receipt of walk page page
// (1-based): r1_ followed by 43 copies of a letter (a, b, c, ...).
func receiptForPage(page int) string {
	return "r1_" + strings.Repeat(string(rune('a'+page-1)), 43)
}

// copyWalkServer serves the environments read plus the copy-previous:preview
// route with a scripted page sequence (re-issued receipt per page). failPage
// answers that 1-based page with a 500; replayPage answers it with an
// idempotent replay (Idempotency-Replayed: true); loopCursor makes every page
// answer nextCursor "loop".
func copyWalkServer(t *testing.T, pages, failPage, replayPage int, loopCursor bool) *walkMock {
	t.Helper()
	mock := &walkMock{}
	mock.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mock.record(r)
		w.Header().Set("Content-Type", "application/vnd.i18n.canonical+json; schema=1")
		if r.URL.Path == "/v1/applications/acme/environments" {
			_, _ = w.Write([]byte(goldenEnvironmentsList))
			return
		}
		page := 1
		if cursor := r.URL.Query().Get("cursor"); cursor != "" {
			if loopCursor {
				page = 2
			} else {
				var n int
				fmt.Sscanf(cursor, "c-%d", &n)
				page = n + 1
			}
		}
		if failPage > 0 && page == failPage {
			writeWalkError(w)
			return
		}
		if replayPage > 0 && page == replayPage {
			w.Header().Set("Idempotency-Replayed", "true")
			_, _ = w.Write([]byte(`{"schemaVersion":1,"kind":"idempotent-replay","operation":"previewPreviousCopy","originalStatus":200,"summary":{"resourceType":"diff","state":"previewed","receiptRedacted":true},"record":{"idempotencyKey":"01ARZ3NDEKTSV4RRFFQ69G5FAV","payloadHash":"sha256:abc","completedAt":"2026-01-01T00:00:00Z","expiresAt":"2027-01-01T00:00:00Z"},"resultExpired":false}`))
			return
		}
		w.Header().Set("Idempotency-Replayed", "false")
		nextCursor := ""
		switch {
		case loopCursor:
			nextCursor = "loop"
		case page < pages:
			nextCursor = fmt.Sprintf("c-%d", page)
		}
		_, _ = w.Write([]byte(copyPageDocument(page, receiptForPage(page), nextCursor)))
	}))
	t.Cleanup(mock.server.Close)
	return mock
}

// exactWalkServer serves the exact-replace:preview route with a scripted page
// sequence (same scripting knobs as copyWalkServer, minus the environments
// read — exact replace declares no review basis).
func exactWalkServer(t *testing.T, pages, failPage, replayPage int, loopCursor bool) *walkMock {
	t.Helper()
	mock := &walkMock{}
	mock.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mock.record(r)
		w.Header().Set("Content-Type", "application/vnd.i18n.canonical+json; schema=1")
		page := 1
		if cursor := r.URL.Query().Get("cursor"); cursor != "" {
			if loopCursor {
				page = 2
			} else {
				var n int
				fmt.Sscanf(cursor, "c-%d", &n)
				page = n + 1
			}
		}
		if failPage > 0 && page == failPage {
			writeWalkError(w)
			return
		}
		if replayPage > 0 && page == replayPage {
			w.Header().Set("Idempotency-Replayed", "true")
			_, _ = w.Write([]byte(`{"schemaVersion":1,"kind":"idempotent-replay","operation":"previewExactReplace","originalStatus":200,"summary":{"resourceType":"diff","state":"previewed","receiptRedacted":true},"record":{"idempotencyKey":"01ARZ3NDEKTSV4RRFFQ69G5FAV","payloadHash":"sha256:abc","completedAt":"2026-01-01T00:00:00Z","expiresAt":"2027-01-01T00:00:00Z"},"resultExpired":false}`))
			return
		}
		w.Header().Set("Idempotency-Replayed", "false")
		nextCursor := ""
		switch {
		case loopCursor:
			nextCursor = "loop"
		case page < pages:
			nextCursor = fmt.Sprintf("c-%d", page)
		}
		_, _ = w.Write([]byte(exactPageDocument(page, receiptForPage(page), nextCursor)))
	}))
	t.Cleanup(mock.server.Close)
	return mock
}

// copyApplyArgs returns the valid copy-previous apply arguments against the
// scripted acme/prod mock.
func copyApplyArgs(extra ...string) []string {
	args := []string{
		"copy-previous", "apply", "--app", "acme", "--env", "prod", "--receipt", goldenReceipt,
		"--source-content-revision", "3", "--target-content-revision", "5",
		"--structure-revision", "2",
		"--change-set-hash", "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"--idempotency-key", "01ARZ3NDEKTSV4RRFFQ69G5FAV",
	}
	return append(args, extra...)
}

// ---------------------------------------------------------------------------
// H-2: print the apply result FIRST; a refresh failure after a landed apply
// answers the distinct exit 12 with retry-the-refresh guidance.
// ---------------------------------------------------------------------------

// TestCopyPreviousApplyRefreshFailureAfterApply is the H-2 proving test: the
// apply LANDS (200) and the post-apply refresh then fails (500). The apply
// result document must ALREADY be on stdout (carrying the ULID key) and the
// exit code must be the distinct 12 with retry-the-refresh guidance.
// Mutation check: under the pre-fix ordering (refresh first, print after)
// stdout would be empty and the exit code 10 — this test fails there.
func TestCopyPreviousApplyRefreshFailureAfterApply(t *testing.T) {
	mux := newReviewMockMux(t)
	mux.exportStatus = 500
	mux.exportHeaders = map[string]string{"Content-Type": "application/vnd.i18n.error+json; schema=1"}
	mux.exportBody = walkErrorBody
	deps, _, _ := depsWithServer(t, mux.server.URL)
	dir := t.TempDir()
	snapshotFile := filepath.Join(dir, "snapshot.json")
	if err := os.WriteFile(snapshotFile, []byte(`{"held":true}`), 0o600); err != nil {
		t.Fatalf("write held snapshot: %v", err)
	}
	stdout, stderr, code := executeWithExitCode(deps, copyApplyArgs("--refresh-snapshot", snapshotFile, "--if-none-match", `"v1-deadbeef"`))
	if code != client.ExitRefreshFailedAfterApply {
		t.Errorf("exit code = %d, want %d (refresh failed after a landed apply)", code, client.ExitRefreshFailedAfterApply)
	}
	// The apply result document is ALREADY on stdout, carrying the ULID key.
	documents := decodeJSONStream(t, stdout)
	if len(documents) != 1 || documents[0]["kind"] != "cli-apply-result" {
		t.Fatalf("stdout = %s, want exactly the cli-apply-result document (printed BEFORE the refresh)", stdout)
	}
	if documents[0]["idempotencyKey"] != "01ARZ3NDEKTSV4RRFFQ69G5FAV" {
		t.Errorf("idempotencyKey = %v, want the ULID key used", documents[0]["idempotencyKey"])
	}
	// The stderr guidance names the key and forbids a fresh-key re-apply.
	for _, want := range []string{
		"apply succeeded (key 01ARZ3NDEKTSV4RRFFQ69G5FAV)",
		"snapshot refresh failed",
		"do NOT re-apply with a fresh key",
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, stderr)
		}
	}
	var envelope map[string]any
	if err := json.Unmarshal([]byte(stderr), &envelope); err != nil {
		t.Fatalf("stderr is not the cli-error envelope: %v\n%s", err, stderr)
	}
	errorBody := envelope["error"].(map[string]any)
	if errorBody["code"] != "refresh_failed_after_apply" {
		t.Errorf("stderr code = %v, want refresh_failed_after_apply", errorBody["code"])
	}
	// The held snapshot file is untouched.
	held, err := os.ReadFile(snapshotFile)
	if err != nil || string(held) != `{"held":true}` {
		t.Errorf("held snapshot = %q (err %v), want it untouched", held, err)
	}
}

// TestExactReplaceApplyRefreshFailureAfterApply pins the same H-2 contract on
// the exact-replace apply (both apply commands share the ordering rule).
func TestExactReplaceApplyRefreshFailureAfterApply(t *testing.T) {
	mux := newReviewMockMux(t)
	mux.exportStatus = 500
	mux.exportHeaders = map[string]string{"Content-Type": "application/vnd.i18n.error+json; schema=1"}
	mux.exportBody = walkErrorBody
	deps, _, _ := depsWithServer(t, mux.server.URL)
	dir := t.TempDir()
	snapshotFile := filepath.Join(dir, "snapshot.json")
	if err := os.WriteFile(snapshotFile, []byte(`{"held":true}`), 0o600); err != nil {
		t.Fatalf("write held snapshot: %v", err)
	}
	payload := `{"schemaVersion":1,"kind":"desired-state"}`
	root := newRootCommandWithDeps("test", deps)
	root.SetOut(deps.out.stdout)
	root.SetErr(deps.out.stderr)
	root.SetArgs([]string{
		"exact-replace", "apply", "--app", "acme", "--env", "prod", "--receipt", goldenReceipt,
		"--stdin", "--idempotency-key", "01ARZ3NDEKTSV4RRFFQ69G5FAV",
		"--refresh-snapshot", snapshotFile,
	})
	root.SetIn(strings.NewReader(payload))
	err := root.Execute()
	if err == nil {
		t.Fatal("exact-replace apply with a failing refresh returned no error")
	}
	code := deps.out.writeError(err)
	if code != client.ExitRefreshFailedAfterApply {
		t.Errorf("exit code = %d, want %d", code, client.ExitRefreshFailedAfterApply)
	}
	var stdout string
	if buffer, ok := deps.out.stdout.(*bytes.Buffer); ok {
		stdout = buffer.String()
	}
	documents := decodeJSONStream(t, stdout)
	if len(documents) != 1 || documents[0]["kind"] != "cli-apply-result" || documents[0]["idempotencyKey"] != "01ARZ3NDEKTSV4RRFFQ69G5FAV" {
		t.Errorf("stdout = %s, want the cli-apply-result document with the ULID key printed FIRST", stdout)
	}
	var stderr string
	if buffer, ok := deps.out.stderr.(*bytes.Buffer); ok {
		stderr = buffer.String()
	}
	if !strings.Contains(stderr, "do NOT re-apply with a fresh key") {
		t.Errorf("stderr lacks the retry-the-refresh guidance:\n%s", stderr)
	}
}

// TestApplyRefreshFlagPairing pins the MINOR fix: --if-none-match and
// --refresh-format are rejected without --refresh-snapshot (never silently
// ignored), and --refresh-format selects the refresh representation.
func TestApplyRefreshFlagPairing(t *testing.T) {
	mux := newReviewMockMux(t)
	deps, _, _ := depsWithServer(t, mux.server.URL)
	for name, extra := range map[string][]string{
		"if-none-match without refresh-snapshot":  {"--if-none-match", `"v1-deadbeef"`},
		"refresh-format without refresh-snapshot": {"--refresh-format", "canonical-ndjson"},
	} {
		_, stderr, code := executeWithExitCode(deps, copyApplyArgs(extra...))
		if code != client.ExitUsage {
			t.Errorf("%s: exit code = %d, want %d", name, code, client.ExitUsage)
		}
		if !strings.Contains(stderr, "requires --refresh-snapshot") {
			t.Errorf("%s: stderr = %q, want the pairing guidance", name, stderr)
		}
	}
	if len(mux.requests) != 0 {
		t.Error("a flag-pairing failure reached the network")
	}
	// An invalid refresh format is a usage error too.
	dir := t.TempDir()
	snapshotFile := filepath.Join(dir, "snapshot.json")
	_, stderr, code := executeWithExitCode(deps, copyApplyArgs("--refresh-snapshot", snapshotFile, "--refresh-format", "bogus"))
	if code != client.ExitUsage || !strings.Contains(stderr, "invalid --refresh-format") {
		t.Errorf("bogus refresh format: exit %d stderr %q", code, stderr)
	}
	// A valid alternative format drives the refresh representation.
	mux2 := newReviewMockMux(t)
	deps2, stdout2, _ := depsWithServer(t, mux2.server.URL)
	stdout, _, code := executeWithExitCode(deps2, copyApplyArgs("--refresh-snapshot", snapshotFile, "--refresh-format", "canonical-ndjson"))
	if code != 0 {
		t.Fatalf("apply with --refresh-format canonical-ndjson: exit %d", code)
	}
	documents := decodeJSONStream(t, stdout)
	if len(documents) != 2 || documents[1]["format"] != "canonical-ndjson" {
		t.Errorf("stdout = %s, want the refresh document with format canonical-ndjson", stdout)
	}
	_ = stdout2
}

// ---------------------------------------------------------------------------
// H-3: a transport failure during an apply send answers the distinct exit 13
// with the ULID key and same-key-retry guidance.
// ---------------------------------------------------------------------------

// TestCopyPreviousApplyTransportFailureUncertainOutcome is the H-3 proving
// test with a SUPPLIED key: the server is unreachable (no HTTP response), so
// the apply outcome is unknown. The exit code must be the distinct 13, stdout
// empty, and the stderr guidance must name the SAME key to retry with.
// Mutation check: the pre-fix behavior mapped this to the generic network
// exit 11 without any key guidance — this test fails there.
func TestCopyPreviousApplyTransportFailureUncertainOutcome(t *testing.T) {
	deps, _, _ := depsWithServer(t, closedServerURL(t))
	stdout, stderr, code := executeWithExitCode(deps, copyApplyArgs())
	if code != client.ExitOutcomeUncertain {
		t.Errorf("exit code = %d, want %d (uncertain apply outcome)", code, client.ExitOutcomeUncertain)
	}
	if stdout != "" {
		t.Errorf("stdout = %q, want empty (the apply outcome is unknown)", stdout)
	}
	for _, want := range []string{
		"outcome unknown",
		"SAME --idempotency-key 01ARZ3NDEKTSV4RRFFQ69G5FAV",
		"do not use a fresh key",
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, stderr)
		}
	}
	var envelope map[string]any
	if err := json.Unmarshal([]byte(stderr), &envelope); err != nil {
		t.Fatalf("stderr is not the cli-error envelope: %v\n%s", err, stderr)
	}
	if envelope["error"].(map[string]any)["code"] != "outcome_uncertain" {
		t.Errorf("stderr code = %v, want outcome_uncertain", envelope["error"])
	}
}

// TestCopyPreviousApplyTransportFailureGeneratedKeyEchoed pins the H-3 rule
// for a GENERATED key: the CLI resolves the ULID before the send, so the
// uncertain-outcome guidance can echo it — an agent can retry with the same
// key even when it never passed one.
func TestCopyPreviousApplyTransportFailureGeneratedKeyEchoed(t *testing.T) {
	deps, _, _ := depsWithServer(t, closedServerURL(t))
	args := copyApplyArgs()
	// Drop the supplied --idempotency-key so the CLI generates one.
	filtered := args[:0]
	for i := 0; i < len(args); i++ {
		if args[i] == "--idempotency-key" {
			i++
			continue
		}
		filtered = append(filtered, args[i])
	}
	_, stderr, code := executeWithExitCode(deps, filtered)
	if code != client.ExitOutcomeUncertain {
		t.Errorf("exit code = %d, want %d", code, client.ExitOutcomeUncertain)
	}
	match := regexp.MustCompile(`SAME --idempotency-key ([0-9A-HJKMNP-TV-Z]{26})`).FindStringSubmatch(stderr)
	if match == nil {
		t.Fatalf("stderr does not echo a generated ULID key:\n%s", stderr)
	}
	if err := client.ValidateULID(match[1]); err != nil {
		t.Errorf("echoed key %q is not a canonical ULID: %v", match[1], err)
	}
}

// TestExactReplaceApplyTransportFailureUncertainOutcome pins the H-3 contract
// on the exact-replace apply.
func TestExactReplaceApplyTransportFailureUncertainOutcome(t *testing.T) {
	deps, _, _ := depsWithServer(t, closedServerURL(t))
	payload := `{"schemaVersion":1,"kind":"desired-state"}`
	root := newRootCommandWithDeps("test", deps)
	root.SetOut(deps.out.stdout)
	root.SetErr(deps.out.stderr)
	root.SetArgs([]string{
		"exact-replace", "apply", "--app", "acme", "--env", "prod", "--receipt", goldenReceipt,
		"--stdin", "--idempotency-key", "01ARZ3NDEKTSV4RRFFQ69G5FAV",
	})
	root.SetIn(strings.NewReader(payload))
	err := root.Execute()
	if err == nil {
		t.Fatal("exact-replace apply against a closed server returned no error")
	}
	if code := deps.out.writeError(err); code != client.ExitOutcomeUncertain {
		t.Errorf("exit code = %d, want %d", code, client.ExitOutcomeUncertain)
	}
	var stderr string
	if buffer, ok := deps.out.stderr.(*bytes.Buffer); ok {
		stderr = buffer.String()
	}
	if !strings.Contains(stderr, "SAME --idempotency-key 01ARZ3NDEKTSV4RRFFQ69G5FAV") {
		t.Errorf("stderr lacks the same-key guidance:\n%s", stderr)
	}
}

// ---------------------------------------------------------------------------
// H-1: streaming NDJSON walks, bounded JSON collections, and mid-walk
// failure partial documents.
// ---------------------------------------------------------------------------

// peakHeapSampler polls runtime heap usage from a separate goroutine while a
// walk runs and records the PEAK HeapAlloc (H-1: the bound must hold at the
// peak DURING the walk — a post-hoc measurement after the walk returns would
// miss a buffering implementation entirely, because its buffer is already
// dead by then; verified by mutation check).
type peakHeapSampler struct {
	stop chan struct{}
	done chan struct{}
	peak atomic.Uint64
}

func startPeakHeapSampler() *peakHeapSampler {
	s := &peakHeapSampler{stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(s.done)
		var stats runtime.MemStats
		for {
			select {
			case <-s.stop:
				return
			default:
			}
			runtime.ReadMemStats(&stats)
			if stats.HeapAlloc > s.peak.Load() {
				s.peak.Store(stats.HeapAlloc)
			}
			time.Sleep(time.Millisecond)
		}
	}()
	return s
}

func (s *peakHeapSampler) stopAndPeak() uint64 {
	close(s.stop)
	<-s.done
	return s.peak.Load()
}

// TestDiffReviewAllNDJSONStreamsBoundedMemory is the H-1 scale test: a
// 200-page x 1000-item walk (200,000 details, ~40 MB of NDJSON) streams with
// PEAK memory independent of the total result size. Mutation check (run
// during the fix round): buffering the walk instead of streaming holds the
// ~80 MB of decoded details live at the peak and FAILS the 64 MiB bound.
func TestDiffReviewAllNDJSONStreamsBoundedMemory(t *testing.T) {
	const pages = 200
	const perPage = 1000
	mock := diffWalkServer(t, false, pages, perPage, 0, false)
	deps, _, _ := depsWithServer(t, mock.server.URL)
	// A counting DISCARD writer: the measurement must not itself buffer the
	// streamed output (a bytes.Buffer would hold every line).
	counter := &countingDiscardWriter{}
	deps.out.stdout = counter

	runtime.GC()
	var baseline runtime.MemStats
	runtime.ReadMemStats(&baseline)
	sampler := startPeakHeapSampler()

	root := newRootCommandWithDeps("test", deps)
	root.SetOut(deps.out.stdout)
	root.SetErr(deps.out.stderr)
	root.SetArgs([]string{
		"diff", "review", "--app", "acme", "--source", "dev", "--target", "prod",
		"--receipt", goldenReceipt, "--all", "--output", "ndjson",
	})
	err := root.Execute()
	peak := sampler.stopAndPeak()
	if err != nil {
		t.Fatalf("diff review --all ndjson scale walk: %v", err)
	}

	var growth uint64
	if peak > baseline.HeapAlloc {
		growth = peak - baseline.HeapAlloc
	}
	t.Logf("peak heap growth during the %d-page streaming walk = %d bytes (bound 64 MiB; a buffering walk measured ~82 MiB and fails)", pages, growth)
	if growth > 64<<20 {
		t.Errorf("peak heap growth during the walk = %d bytes, want < 64 MiB: the NDJSON walk must stream per page, not buffer the result", growth)
	}
	if counter.lines != pages*perPage+1 {
		t.Errorf("streamed lines = %d, want %d (every detail plus exactly one trailer)", counter.lines, pages*perPage+1)
	}
	if counter.bytes == 0 {
		t.Error("no bytes streamed")
	}
	if mock.countPath("/v1/applications/acme/diffs:preview/values") != pages {
		t.Errorf("values requests = %d, want %d (one per page)", mock.countPath("/v1/applications/acme/diffs:preview/values"), pages)
	}
}

// TestDiffReviewAllJSONMidWalkFailureEmitsPartial pins the H-1 JSON rule: a
// mid-walk failure emits the cli-walk-partial document with the pages already
// walked, then the stderr error envelope with a non-zero exit.
func TestDiffReviewAllJSONMidWalkFailureEmitsPartial(t *testing.T) {
	mock := diffWalkServer(t, false, 3, 2, 2, false)
	deps, _, _ := depsWithServer(t, mock.server.URL)
	stdout, stderr, code := executeWithExitCode(deps, []string{
		"diff", "review", "--app", "acme", "--source", "dev", "--target", "prod",
		"--receipt", goldenReceipt, "--all",
	})
	if code == 0 {
		t.Fatal("a mid-walk failure returned exit 0")
	}
	var partial map[string]any
	if err := json.Unmarshal([]byte(stdout), &partial); err != nil {
		t.Fatalf("stdout is not the partial document: %v\n%s", err, stdout)
	}
	if partial["kind"] != "cli-walk-partial" || partial["walk"] != "diff-review-values" {
		t.Errorf("stdout = %v, want the cli-walk-partial document for diff-review-values", partial)
	}
	if partial["pages"] != float64(1) {
		t.Errorf("pages = %v, want 1 (only the first page was walked)", partial["pages"])
	}
	if items, ok := partial["items"].([]any); !ok || len(items) != 2 {
		t.Errorf("items = %v, want the 2 details of the walked page", partial["items"])
	}
	if partial["walkError"] == "" || partial["walkError"] == nil {
		t.Errorf("walkError = %v, want the causing error", partial["walkError"])
	}
	if !strings.Contains(stderr, "cli-error") {
		t.Errorf("stderr = %q, want the cli-error envelope", stderr)
	}
}

// TestDiffReviewAllNDJSONMidWalkFailureKeepsStreamedPages pins the H-1 NDJSON
// rule: the pages already streamed remain durable on stdout (WITHOUT a
// trailer — the stream is incomplete), and the failure answers the stderr
// envelope with a non-zero exit.
func TestDiffReviewAllNDJSONMidWalkFailureKeepsStreamedPages(t *testing.T) {
	mock := diffWalkServer(t, false, 3, 2, 2, false)
	deps, _, _ := depsWithServer(t, mock.server.URL)
	stdout, stderr, code := executeWithExitCode(deps, []string{
		"diff", "review", "--app", "acme", "--source", "dev", "--target", "prod",
		"--receipt", goldenReceipt, "--all", "--output", "ndjson",
	})
	if code == 0 {
		t.Fatal("a mid-walk failure returned exit 0")
	}
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	if len(lines) != 2 {
		t.Fatalf("stdout lines = %d, want the 2 streamed details of page 1 and NO trailer:\n%s", len(lines), stdout)
	}
	for _, line := range lines {
		if strings.Contains(line, "diff-detail-cursor") {
			t.Errorf("an incomplete stream carry a cursor trailer: %q", line)
		}
	}
	if !strings.Contains(stderr, "cli-error") {
		t.Errorf("stderr = %q, want the cli-error envelope", stderr)
	}
}

// TestDiffReviewKeysAllMidWalkFailureEmitsPartial pins the partial document
// on the keys walk (distinct walk name diff-review-keys).
func TestDiffReviewKeysAllMidWalkFailureEmitsPartial(t *testing.T) {
	mock := diffWalkServer(t, true, 3, 2, 2, false)
	deps, _, _ := depsWithServer(t, mock.server.URL)
	stdout, _, code := executeWithExitCode(deps, []string{
		"diff", "review", "--app", "acme", "--source", "dev", "--target", "prod",
		"--receipt", goldenReceipt, "--keys", "--all",
	})
	if code == 0 {
		t.Fatal("a mid-walk failure returned exit 0")
	}
	var partial map[string]any
	if err := json.Unmarshal([]byte(stdout), &partial); err != nil {
		t.Fatalf("stdout is not the partial document: %v\n%s", err, stdout)
	}
	if partial["kind"] != "cli-walk-partial" || partial["walk"] != "diff-review-keys" {
		t.Errorf("stdout = %v, want the cli-walk-partial document for diff-review-keys", partial)
	}
}

// TestCopyPreviousPreviewAllMidWalkFailureEmitsPartial pins the partial
// document on the copy walk, carrying the LATEST adopted receipt so the agent
// can resume or restart with the right capability.
func TestCopyPreviousPreviewAllMidWalkFailureEmitsPartial(t *testing.T) {
	mock := copyWalkServer(t, 3, 2, 0, false)
	deps, _, _ := depsWithServer(t, mock.server.URL)
	stdout, _, code := executeWithExitCode(deps, []string{"copy-previous", "preview", "--app", "acme", "--env", "prod", "--all"})
	if code == 0 {
		t.Fatal("a mid-walk failure returned exit 0")
	}
	var partial map[string]any
	if err := json.Unmarshal([]byte(stdout), &partial); err != nil {
		t.Fatalf("stdout is not the partial document: %v\n%s", err, stdout)
	}
	if partial["kind"] != "cli-walk-partial" || partial["walk"] != "copy-previous" {
		t.Errorf("stdout = %v, want the cli-walk-partial document for copy-previous", partial)
	}
	if partial["receipt"] != receiptForPage(1) {
		t.Errorf("receipt = %v, want the latest adopted receipt %q", partial["receipt"], receiptForPage(1))
	}
}

// TestExactReplacePreviewAllMidWalkFailureEmitsPartial pins the partial
// document on the exact-replace walk.
func TestExactReplacePreviewAllMidWalkFailureEmitsPartial(t *testing.T) {
	mock := exactWalkServer(t, 3, 2, 0, false)
	deps, _, _ := depsWithServer(t, mock.server.URL)
	payload := `{"schemaVersion":1,"kind":"desired-state"}`
	root := newRootCommandWithDeps("test", deps)
	root.SetOut(deps.out.stdout)
	root.SetErr(deps.out.stderr)
	root.SetArgs([]string{"exact-replace", "preview", "--app", "acme", "--env", "prod", "--stdin", "--all"})
	root.SetIn(strings.NewReader(payload))
	err := root.Execute()
	if err == nil {
		t.Fatal("a mid-walk failure returned no error")
	}
	deps.out.writeError(err)
	var stdout string
	if buffer, ok := deps.out.stdout.(*bytes.Buffer); ok {
		stdout = buffer.String()
	}
	var partial map[string]any
	if err := json.Unmarshal([]byte(stdout), &partial); err != nil {
		t.Fatalf("stdout is not the partial document: %v\n%s", err, stdout)
	}
	if partial["kind"] != "cli-walk-partial" || partial["walk"] != "exact-replace" {
		t.Errorf("stdout = %v, want the cli-walk-partial document for exact-replace", partial)
	}
	if partial["receipt"] != receiptForPage(1) {
		t.Errorf("receipt = %v, want the latest adopted receipt %q", partial["receipt"], receiptForPage(1))
	}
}

// TestDiffReviewAllJSONCollectionCapExceeded pins the H-1 bounded JSON
// envelope: a walk past maxCollectedWalkItems fails with the documented cap
// error (exit 2) after emitting the partial document.
func TestDiffReviewAllJSONCollectionCapExceeded(t *testing.T) {
	// 21 pages x 1000 items = 21,000 > the 20,000-item cap.
	mock := diffWalkServer(t, false, 21, 1000, 0, false)
	deps, _, _ := depsWithServer(t, mock.server.URL)
	stdout, stderr, code := executeWithExitCode(deps, []string{
		"diff", "review", "--app", "acme", "--source", "dev", "--target", "prod",
		"--receipt", goldenReceipt, "--all",
	})
	if code != client.ExitUsage {
		t.Errorf("exit code = %d, want %d (the documented collection cap)", code, client.ExitUsage)
	}
	if !strings.Contains(stderr, "20000-item JSON collection cap") {
		t.Errorf("stderr = %q, want the cap guidance", stderr)
	}
	var partial map[string]any
	if err := json.Unmarshal([]byte(stdout), &partial); err != nil {
		t.Fatalf("stdout is not the partial document: %v", err)
	}
	if partial["kind"] != "cli-walk-partial" {
		t.Errorf("stdout kind = %v, want cli-walk-partial", partial["kind"])
	}
}

// ---------------------------------------------------------------------------
// H-6: multi-page pagination coverage for every walk + repeated-cursor
// guards.
// ---------------------------------------------------------------------------

// TestExactReplacePreviewAllMultiPage pins the H-6 exact-replace walk: three
// pages re-send the EXACT same payload bytes, each continuation carries the
// current receipt and a FRESH distinct ULID key, and the collected document
// carries the FINAL receipt with the desiredPayloadHash and changeSetHash.
func TestExactReplacePreviewAllMultiPage(t *testing.T) {
	mock := exactWalkServer(t, 3, 0, 0, false)
	deps, _, _ := depsWithServer(t, mock.server.URL)
	payload := `{"schemaVersion":1,"kind":"desired-state","target":{"application":"acme","environment":"prod"}}`
	root := newRootCommandWithDeps("test", deps)
	root.SetOut(deps.out.stdout)
	root.SetErr(deps.out.stderr)
	root.SetArgs([]string{"exact-replace", "preview", "--app", "acme", "--env", "prod", "--stdin", "--all"})
	root.SetIn(strings.NewReader(payload))
	if err := root.Execute(); err != nil {
		t.Fatalf("exact-replace preview --all: %v", err)
	}
	requests := mock.walkRequests("/v1/applications/acme/environments/prod/exact-replace:preview")
	if len(requests) != 3 {
		t.Fatalf("preview requests = %d, want 3 (one per page)", len(requests))
	}
	// Byte-identical payload on every page.
	for i, request := range requests {
		if request.body != payload {
			t.Errorf("request %d body = %q, want the exact same payload bytes", i, request.body)
		}
	}
	// Fresh distinct ULID keys per page.
	seen := map[string]bool{}
	for i, request := range requests {
		if err := client.ValidateULID(request.idempotencyKey); err != nil {
			t.Errorf("request %d key %q is not a canonical ULID: %v", i, request.idempotencyKey, err)
		}
		if seen[request.idempotencyKey] {
			t.Errorf("request %d reused key %q — every continuation needs a fresh key", i, request.idempotencyKey)
		}
		seen[request.idempotencyKey] = true
	}
	// The receipt chain: the first request carries none, each continuation
	// carries the receipt the previous page re-issued.
	if requests[0].receipt != "" {
		t.Errorf("first request receipt = %q, want none", requests[0].receipt)
	}
	if requests[1].receipt != receiptForPage(1) || requests[2].receipt != receiptForPage(2) {
		t.Errorf("receipt chain = %q/%q, want %q/%q", requests[1].receipt, requests[2].receipt, receiptForPage(1), receiptForPage(2))
	}
	// The collected document carries the FINAL receipt and both hashes.
	var stdout string
	if buffer, ok := deps.out.stdout.(*bytes.Buffer); ok {
		stdout = buffer.String()
	}
	var document map[string]any
	if err := json.Unmarshal([]byte(stdout), &document); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, stdout)
	}
	if document["kind"] != "cli-preview-collection" || document["flow"] != "exact-replace" {
		t.Errorf("stdout = %v, want the cli-preview-collection wrapper for exact-replace", document)
	}
	if document["receipt"] != receiptForPage(3) {
		t.Errorf("receipt = %v, want the final re-issued receipt %q", document["receipt"], receiptForPage(3))
	}
	if document["pages"] != float64(3) {
		t.Errorf("pages = %v, want 3", document["pages"])
	}
	if document["desiredPayloadHash"] == nil || document["changeSetHash"] == nil {
		t.Errorf("the collection lacks desiredPayloadHash/changeSetHash: %v", document)
	}
	if details, ok := document["details"].([]any); !ok || len(details) != 3 {
		t.Errorf("details = %v, want the 3 collected page details", document["details"])
	}
}

// TestCopyPreviousPreviewAllMultiPage pins the H-6 copy walk over three
// pages: the receipt chain, fresh keys, and the collected details.
func TestCopyPreviousPreviewAllMultiPage(t *testing.T) {
	mock := copyWalkServer(t, 3, 0, 0, false)
	deps, _, _ := depsWithServer(t, mock.server.URL)
	stdout, _, err := executeCommand(deps, []string{"copy-previous", "preview", "--app", "acme", "--env", "prod", "--all"})
	if err != nil {
		t.Fatalf("copy-previous preview --all: %v", err)
	}
	requests := mock.walkRequests("/v1/applications/acme/environments/prod/copy-previous:preview")
	if len(requests) != 3 {
		t.Fatalf("preview requests = %d, want 3", len(requests))
	}
	if requests[1].receipt != receiptForPage(1) || requests[2].receipt != receiptForPage(2) {
		t.Errorf("receipt chain = %q/%q, want %q/%q", requests[1].receipt, requests[2].receipt, receiptForPage(1), receiptForPage(2))
	}
	seen := map[string]bool{}
	for i, request := range requests {
		if seen[request.idempotencyKey] {
			t.Errorf("request %d reused key %q", i, request.idempotencyKey)
		}
		seen[request.idempotencyKey] = true
	}
	var document map[string]any
	if err := json.Unmarshal([]byte(stdout), &document); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, stdout)
	}
	if document["receipt"] != receiptForPage(3) || document["pages"] != float64(3) {
		t.Errorf("stdout = %v, want the final receipt and 3 pages", document)
	}
	if details, ok := document["details"].([]any); !ok || len(details) != 3 {
		t.Errorf("details = %v, want the 3 collected page details", document["details"])
	}
}

// TestDiffReviewKeysAllMultiPage pins the H-6 keys walk over three pages with
// the distinct cli-diff-key-review kind.
func TestDiffReviewKeysAllMultiPage(t *testing.T) {
	mock := diffWalkServer(t, true, 3, 2, 0, false)
	deps, _, _ := depsWithServer(t, mock.server.URL)
	stdout, _, err := executeCommand(deps, []string{
		"diff", "review", "--app", "acme", "--source", "dev", "--target", "prod",
		"--receipt", goldenReceipt, "--keys", "--all",
	})
	if err != nil {
		t.Fatalf("diff review --keys --all: %v", err)
	}
	if mock.countPath("/v1/applications/acme/diffs:preview/keys") != 3 {
		t.Errorf("keys requests = %d, want 3", mock.countPath("/v1/applications/acme/diffs:preview/keys"))
	}
	var document map[string]any
	if err := json.Unmarshal([]byte(stdout), &document); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, stdout)
	}
	if document["kind"] != "cli-diff-key-review" {
		t.Errorf("kind = %v, want the distinct cli-diff-key-review kind", document["kind"])
	}
	if document["pages"] != float64(3) {
		t.Errorf("pages = %v, want 3", document["pages"])
	}
	if items, ok := document["items"].([]any); !ok || len(items) != 6 {
		t.Errorf("items = %v, want the 6 collected key summaries", document["items"])
	}
}

// TestDiffReviewAllValuesMultiPageJSON pins the H-6 values walk in JSON over
// three pages.
func TestDiffReviewAllValuesMultiPageJSON(t *testing.T) {
	mock := diffWalkServer(t, false, 3, 2, 0, false)
	deps, _, _ := depsWithServer(t, mock.server.URL)
	stdout, _, err := executeCommand(deps, []string{
		"diff", "review", "--app", "acme", "--source", "dev", "--target", "prod",
		"--receipt", goldenReceipt, "--all",
	})
	if err != nil {
		t.Fatalf("diff review --all: %v", err)
	}
	var document map[string]any
	if err := json.Unmarshal([]byte(stdout), &document); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, stdout)
	}
	if document["kind"] != "cli-diff-review" || document["pages"] != float64(3) {
		t.Errorf("stdout = %v, want cli-diff-review with 3 pages", document)
	}
	if items, ok := document["items"].([]any); !ok || len(items) != 6 {
		t.Errorf("items = %v, want the 6 collected details", document["items"])
	}
}

// TestDiffReviewAllValuesMultiPageNDJSON pins the H-6 values walk in NDJSON
// over three pages: every detail line plus exactly one trailer.
func TestDiffReviewAllValuesMultiPageNDJSON(t *testing.T) {
	mock := diffWalkServer(t, false, 3, 2, 0, false)
	deps, _, _ := depsWithServer(t, mock.server.URL)
	stdout, _, err := executeCommand(deps, []string{
		"diff", "review", "--app", "acme", "--source", "dev", "--target", "prod",
		"--receipt", goldenReceipt, "--all", "--output", "ndjson",
	})
	if err != nil {
		t.Fatalf("diff review --all ndjson: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	if len(lines) != 7 {
		t.Fatalf("lines = %d, want 6 details + 1 trailer:\n%s", len(lines), stdout)
	}
	var trailer client.DetailCursorTrailer
	if err := json.Unmarshal([]byte(lines[6]), &trailer); err != nil {
		t.Fatalf("trailer line is not JSON: %v", err)
	}
	if trailer.Kind != client.DetailCursorTrailerKind || trailer.NextCursor != nil {
		t.Errorf("trailer = %+v, want the cursor kind with a nil cursor at exhaustion", trailer)
	}
}

// TestWalkRepeatedCursorGuards pins the H-6 repeated-cursor guard on every
// walk: a server that keeps returning the same nextCursor fails the walk with
// invalid_response (exit 10) instead of looping forever. JSON walks emit the
// partial document; the NDJSON walk keeps its streamed lines (no trailer).
func TestWalkRepeatedCursorGuards(t *testing.T) {
	t.Run("values JSON", func(t *testing.T) {
		mock := diffWalkServer(t, false, 99, 1, 0, true)
		deps, _, _ := depsWithServer(t, mock.server.URL)
		stdout, _, code := executeWithExitCode(deps, []string{
			"diff", "review", "--app", "acme", "--source", "dev", "--target", "prod",
			"--receipt", goldenReceipt, "--all",
		})
		if code != client.ExitServerError {
			t.Errorf("exit code = %d, want %d (invalid_response)", code, client.ExitServerError)
		}
		var partial map[string]any
		if err := json.Unmarshal([]byte(stdout), &partial); err != nil || partial["kind"] != "cli-walk-partial" {
			t.Errorf("stdout = %s, want the cli-walk-partial document", stdout)
		}
	})
	t.Run("values NDJSON", func(t *testing.T) {
		mock := diffWalkServer(t, false, 99, 1, 0, true)
		deps, _, _ := depsWithServer(t, mock.server.URL)
		stdout, _, code := executeWithExitCode(deps, []string{
			"diff", "review", "--app", "acme", "--source", "dev", "--target", "prod",
			"--receipt", goldenReceipt, "--all", "--output", "ndjson",
		})
		if code != client.ExitServerError {
			t.Errorf("exit code = %d, want %d (invalid_response)", code, client.ExitServerError)
		}
		lines := strings.Split(strings.TrimSpace(stdout), "\n")
		if len(lines) != 2 {
			t.Errorf("stdout lines = %d, want the 2 streamed details and no trailer:\n%s", len(lines), stdout)
		}
		if strings.Contains(stdout, "diff-detail-cursor") {
			t.Errorf("an incomplete stream carry a trailer:\n%s", stdout)
		}
	})
	t.Run("keys JSON", func(t *testing.T) {
		mock := diffWalkServer(t, true, 99, 1, 0, true)
		deps, _, _ := depsWithServer(t, mock.server.URL)
		stdout, _, code := executeWithExitCode(deps, []string{
			"diff", "review", "--app", "acme", "--source", "dev", "--target", "prod",
			"--receipt", goldenReceipt, "--keys", "--all",
		})
		if code != client.ExitServerError {
			t.Errorf("exit code = %d, want %d (invalid_response)", code, client.ExitServerError)
		}
		var partial map[string]any
		if err := json.Unmarshal([]byte(stdout), &partial); err != nil || partial["walk"] != "diff-review-keys" {
			t.Errorf("stdout = %s, want the cli-walk-partial document for diff-review-keys", stdout)
		}
	})
	t.Run("copy preview all", func(t *testing.T) {
		mock := copyWalkServer(t, 99, 0, 0, true)
		deps, _, _ := depsWithServer(t, mock.server.URL)
		stdout, _, code := executeWithExitCode(deps, []string{"copy-previous", "preview", "--app", "acme", "--env", "prod", "--all"})
		if code != client.ExitServerError {
			t.Errorf("exit code = %d, want %d (invalid_response)", code, client.ExitServerError)
		}
		var partial map[string]any
		if err := json.Unmarshal([]byte(stdout), &partial); err != nil || partial["walk"] != "copy-previous" {
			t.Errorf("stdout = %s, want the cli-walk-partial document for copy-previous", stdout)
		}
	})
	t.Run("exact replace preview all", func(t *testing.T) {
		mock := exactWalkServer(t, 99, 0, 0, true)
		deps, _, _ := depsWithServer(t, mock.server.URL)
		payload := `{"schemaVersion":1,"kind":"desired-state"}`
		root := newRootCommandWithDeps("test", deps)
		root.SetOut(deps.out.stdout)
		root.SetErr(deps.out.stderr)
		root.SetArgs([]string{"exact-replace", "preview", "--app", "acme", "--env", "prod", "--stdin", "--all"})
		root.SetIn(strings.NewReader(payload))
		err := root.Execute()
		if err == nil {
			t.Fatal("a repeated cursor returned no error")
		}
		if code := deps.out.writeError(err); code != client.ExitServerError {
			t.Errorf("exit code = %d, want %d (invalid_response)", code, client.ExitServerError)
		}
		var stdout string
		if buffer, ok := deps.out.stdout.(*bytes.Buffer); ok {
			stdout = buffer.String()
		}
		var partial map[string]any
		if err := json.Unmarshal([]byte(stdout), &partial); err != nil || partial["walk"] != "exact-replace" {
			t.Errorf("stdout = %s, want the cli-walk-partial document for exact-replace", stdout)
		}
	})
}

// ---------------------------------------------------------------------------
// MINOR fixes.
// ---------------------------------------------------------------------------

// TestPreviewCommandsCarryRecoveryGuidance pins the MINOR fix that the
// recovery guidance applies on PREVIEW commands too, not only applies.
func TestPreviewCommandsCarryRecoveryGuidance(t *testing.T) {
	t.Run("diff preview 409 receipt_stale", func(t *testing.T) {
		mux := newReviewMockMux(t)
		mux.previewStatus = 409
		mux.previewHeaders = map[string]string{"Content-Type": "application/vnd.i18n.error+json; schema=1"}
		mux.previewDocument = `{"schemaVersion":1,"kind":"error","error":{"status":409,"code":"receipt_stale","message":"the receipt no longer matches the current state","requestId":"01ARZ3NDEKTSV4RRFFQ69G5FAW","retryable":false,"details":[]}}`
		deps, _, _ := depsWithServer(t, mux.server.URL)
		_, stderr, code := executeWithExitCode(deps, []string{"diff", "preview", "--app", "acme", "--source", "dev", "--target", "prod"})
		if code != client.ExitConflict {
			t.Errorf("exit code = %d, want %d (409)", code, client.ExitConflict)
		}
		if !strings.Contains(stderr, "fresh preview") {
			t.Errorf("stderr = %q, want the fresh-preview guidance on the preview command", stderr)
		}
	})
	t.Run("copy preview 410 idempotency_key_expired", func(t *testing.T) {
		mux := newReviewMockMux(t)
		mux.previewStatus = 410
		mux.previewHeaders = map[string]string{"Content-Type": "application/vnd.i18n.error+json; schema=1"}
		mux.previewDocument = `{"schemaVersion":1,"kind":"error","error":{"status":410,"code":"idempotency_key_expired","message":"the idempotency key expired","requestId":"01ARZ3NDEKTSV4RRFFQ69G5FAW","retryable":false,"details":[]}}`
		deps, _, _ := depsWithServer(t, mux.server.URL)
		_, stderr, code := executeWithExitCode(deps, []string{"copy-previous", "preview", "--app", "acme", "--env", "prod"})
		if code != client.ExitGone {
			t.Errorf("exit code = %d, want %d (410)", code, client.ExitGone)
		}
		if !strings.Contains(stderr, "fresh ULID") {
			t.Errorf("stderr = %q, want the fresh-ULID guidance on the preview command", stderr)
		}
	})
}

// TestMidWalkReplayIsUsageError pins the MINOR fix that a mid-walk replay
// (a burned idempotency key) is reclassified from invalid_response (exit 10)
// to a usage error (exit 2) with restart guidance — and still emits the
// partial document.
func TestMidWalkReplayIsUsageError(t *testing.T) {
	mock := copyWalkServer(t, 3, 0, 2, false)
	deps, _, _ := depsWithServer(t, mock.server.URL)
	stdout, stderr, code := executeWithExitCode(deps, []string{"copy-previous", "preview", "--app", "acme", "--env", "prod", "--all"})
	if code != client.ExitUsage {
		t.Errorf("exit code = %d, want %d (a burned key is a usage failure, not a server error)", code, client.ExitUsage)
	}
	if !strings.Contains(stderr, "restart the walk with a fresh --idempotency-key") {
		t.Errorf("stderr = %q, want the restart guidance", stderr)
	}
	var partial map[string]any
	if err := json.Unmarshal([]byte(stdout), &partial); err != nil || partial["kind"] != "cli-walk-partial" {
		t.Errorf("stdout = %s, want the cli-walk-partial document", stdout)
	}
}

// TestDiffPreviewRegistersNoCursorOrReceiptFlags pins the MINOR fix that diff
// preview registers no --cursor/--receipt flags at all: cobra rejects them as
// unknown (exit 2) instead of the CLI silently dropping them.
func TestDiffPreviewRegistersNoCursorOrReceiptFlags(t *testing.T) {
	mux := newReviewMockMux(t)
	deps, _, _ := depsWithServer(t, mux.server.URL)
	for _, flag := range []string{"--cursor", "--receipt"} {
		_, stderr, code := executeWithExitCode(deps, []string{"diff", "preview", "--app", "acme", "--source", "dev", "--target", "prod", flag, "x"})
		if code != client.ExitUsage {
			t.Errorf("%s: exit code = %d, want %d (unknown flag)", flag, code, client.ExitUsage)
		}
		if !strings.Contains(stderr, "unknown flag") {
			t.Errorf("%s: stderr = %q, want the cobra unknown-flag rejection", flag, stderr)
		}
	}
	if len(mux.requests) != 0 {
		t.Error("a rejected flag reached the network")
	}
}

// ---------------------------------------------------------------------------
// H-5a: exact-byte goldens for every new command's JSON + NDJSON output.
// ---------------------------------------------------------------------------

// TestFixRoundExactByteGoldens re-runs every new command variant through the
// real command handlers and compares stdout BYTE FOR BYTE with the generated
// golden literals — field order, indentation, and the trailing newline are
// all pinned (H-5a). The unmarshal-based shape checks live in review_test.go
// and are secondary to these byte-exact assertions.
func TestFixRoundExactByteGoldens(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T) (deps *commandDeps, args []string, stdin, want string)
	}{
		{"diff preview", func(t *testing.T) (*commandDeps, []string, string, string) {
			mux := newReviewMockMux(t)
			deps, _, _ := depsWithServer(t, mux.server.URL)
			return deps, []string{"diff", "preview", "--app", "acme", "--source", "dev", "--target", "prod"}, "", goldenDiffPreviewExact
		}},
		{"diff preview replay", func(t *testing.T) (*commandDeps, []string, string, string) {
			mux := newReviewMockMux(t)
			mux.previewDocument = `{"schemaVersion":1,"kind":"idempotent-replay","operation":"previewDiff","originalStatus":200,"summary":{"resourceType":"diff","resourceId":"diff/acme/dev/prod","state":"previewed","changeSetHash":"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","receiptRedacted":true,"receiptExpiresAt":"2026-01-01T00:15:00.000Z"},"record":{"idempotencyKey":"01ARZ3NDEKTSV4RRFFQ69G5FAV","payloadHash":"sha256:abc","completedAt":"2026-01-01T00:00:00Z","expiresAt":"2027-01-01T00:00:00Z"},"resultExpired":false}`
			mux.previewHeaders = map[string]string{"Idempotency-Replayed": "true"}
			deps, _, _ := depsWithServer(t, mux.server.URL)
			return deps, []string{"diff", "preview", "--app", "acme", "--source", "dev", "--target", "prod", "--source-content-revision", "3", "--target-content-revision", "5", "--structure-revision", "2", "--idempotency-key", "01ARZ3NDEKTSV4RRFFQ69G5FAV"}, "", goldenDiffPreviewReplayExact
		}},
		{"diff review values", func(t *testing.T) (*commandDeps, []string, string, string) {
			mux := newReviewMockMux(t)
			deps, _, _ := depsWithServer(t, mux.server.URL)
			return deps, []string{"diff", "review", "--app", "acme", "--source", "dev", "--target", "prod", "--receipt", goldenReceipt}, "", goldenDiffReviewValuesExact
		}},
		{"diff review all JSON", func(t *testing.T) (*commandDeps, []string, string, string) {
			mux := newReviewMockMux(t)
			deps, _, _ := depsWithServer(t, mux.server.URL)
			return deps, []string{"diff", "review", "--app", "acme", "--source", "dev", "--target", "prod", "--receipt", goldenReceipt, "--all"}, "", goldenDiffReviewAllJSONExact
		}},
		{"diff review all NDJSON", func(t *testing.T) (*commandDeps, []string, string, string) {
			mux := newReviewMockMux(t)
			deps, _, _ := depsWithServer(t, mux.server.URL)
			return deps, []string{"diff", "review", "--app", "acme", "--source", "dev", "--target", "prod", "--receipt", goldenReceipt, "--all", "--output", "ndjson"}, "", goldenDiffReviewAllNDJSONExact
		}},
		{"diff review keys", func(t *testing.T) (*commandDeps, []string, string, string) {
			mux := newReviewMockMux(t)
			mux.reviewPageDocument = goldenKeyPageDocument
			deps, _, _ := depsWithServer(t, mux.server.URL)
			return deps, []string{"diff", "review", "--app", "acme", "--source", "dev", "--target", "prod", "--receipt", goldenReceipt, "--keys"}, "", goldenDiffReviewKeysExact
		}},
		{"diff review keys all", func(t *testing.T) (*commandDeps, []string, string, string) {
			mux := newReviewMockMux(t)
			mux.reviewPageDocument = goldenKeyPageDocument
			deps, _, _ := depsWithServer(t, mux.server.URL)
			return deps, []string{"diff", "review", "--app", "acme", "--source", "dev", "--target", "prod", "--receipt", goldenReceipt, "--keys", "--all"}, "", goldenDiffReviewKeysAllExact
		}},
		{"diff review export", func(t *testing.T) (*commandDeps, []string, string, string) {
			mux := newReviewMockMux(t)
			mux.reviewPageDocument = goldenExportDocument
			deps, _, _ := depsWithServer(t, mux.server.URL)
			return deps, []string{"diff", "review", "--app", "acme", "--source", "dev", "--target", "prod", "--receipt", goldenReceipt, "--export"}, "", goldenDiffReviewExportExact
		}},
		{"copy preview", func(t *testing.T) (*commandDeps, []string, string, string) {
			mux := newReviewMockMux(t)
			deps, _, _ := depsWithServer(t, mux.server.URL)
			return deps, []string{"copy-previous", "preview", "--app", "acme", "--env", "prod"}, "", goldenCopyPreviewExact
		}},
		{"copy preview all", func(t *testing.T) (*commandDeps, []string, string, string) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/vnd.i18n.canonical+json; schema=1")
				w.Header().Set("Idempotency-Replayed", "false")
				if r.URL.Path == "/v1/applications/acme/environments" {
					_, _ = w.Write([]byte(goldenEnvironmentsList))
					return
				}
				if strings.Contains(r.URL.RawQuery, "cursor=page2") {
					_, _ = w.Write([]byte(strings.Replace(goldenDiffPreviewDocument, goldenReceipt, "r1_"+strings.Repeat("b", 43), 1)))
					return
				}
				_, _ = w.Write([]byte(strings.Replace(goldenDiffPreviewDocument, `"nextCursor": null`, `"nextCursor": "page2"`, 1)))
			}))
			t.Cleanup(server.Close)
			deps, _, _ := depsWithServer(t, server.URL)
			return deps, []string{"copy-previous", "preview", "--app", "acme", "--env", "prod", "--all"}, "", goldenCopyPreviewAllExact
		}},
		{"copy apply", func(t *testing.T) (*commandDeps, []string, string, string) {
			mux := newReviewMockMux(t)
			mux.applyDocument = goldenFullShapeApplyDocument
			deps, _, _ := depsWithServer(t, mux.server.URL)
			return deps, copyApplyArgs(), "", goldenCopyApplyExact
		}},
		{"copy apply replay", func(t *testing.T) (*commandDeps, []string, string, string) {
			mux := newReviewMockMux(t)
			mux.applyDocument = `{"schemaVersion":1,"kind":"idempotent-replay","operation":"applyPreviousCopy","originalStatus":200,"summary":{"resourceType":"environment","state":"replaced"},"record":{"idempotencyKey":"01ARZ3NDEKTSV4RRFFQ69G5FAV","payloadHash":"sha256:abc","completedAt":"2026-01-01T00:00:00Z","expiresAt":"2027-01-01T00:00:00Z"},"resultExpired":false}`
			mux.applyHeaders = map[string]string{"Idempotency-Replayed": "true"}
			deps, _, _ := depsWithServer(t, mux.server.URL)
			return deps, copyApplyArgs(), "", goldenCopyApplyReplayExact
		}},
		{"copy apply refresh updated", func(t *testing.T) (*commandDeps, []string, string, string) {
			mux := newReviewMockMux(t)
			mux.exportBody = `{"schemaVersion":1,"kind":"snapshot","fresh":true}`
			deps, _, _ := depsWithServer(t, mux.server.URL)
			dir := t.TempDir()
			snapshotFile := filepath.Join(dir, "snapshot.json")
			if err := os.WriteFile(snapshotFile, []byte(`{"held":true}`), 0o600); err != nil {
				t.Fatal(err)
			}
			want := strings.ReplaceAll(goldenCopyApplyRefreshUpdatedExact, "{{SNAPSHOT_FILE}}", snapshotFile)
			return deps, copyApplyArgs("--refresh-snapshot", snapshotFile, "--if-none-match", `"v1-deadbeef"`), "", want
		}},
		{"copy apply refresh unchanged", func(t *testing.T) (*commandDeps, []string, string, string) {
			mux := newReviewMockMux(t)
			mux.exportStatus = 304
			deps, _, _ := depsWithServer(t, mux.server.URL)
			dir := t.TempDir()
			snapshotFile := filepath.Join(dir, "snapshot.json")
			if err := os.WriteFile(snapshotFile, []byte(`{"held":true}`), 0o600); err != nil {
				t.Fatal(err)
			}
			want := strings.ReplaceAll(goldenCopyApplyRefreshUnchangedExact, "{{SNAPSHOT_FILE}}", snapshotFile)
			return deps, copyApplyArgs("--refresh-snapshot", snapshotFile), "", want
		}},
		{"exact preview", func(t *testing.T) (*commandDeps, []string, string, string) {
			mux := newReviewMockMux(t)
			deps, _, _ := depsWithServer(t, mux.server.URL)
			payload := `{"schemaVersion":1,"kind":"desired-state","target":{"application":"acme","environment":"prod"},"expectedContentRevision":"5","expectedStructureRevision":"2","locales":["en"],"namespaces":[{"slug":"app","keys":[]}]}`
			return deps, []string{"exact-replace", "preview", "--app", "acme", "--env", "prod", "--stdin"}, payload, goldenExactPreviewExact
		}},
		{"exact preview all", func(t *testing.T) (*commandDeps, []string, string, string) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/vnd.i18n.canonical+json; schema=1")
				w.Header().Set("Idempotency-Replayed", "false")
				if strings.Contains(r.URL.RawQuery, "cursor=page2") {
					_, _ = w.Write([]byte(strings.Replace(goldenExactReplacePreviewDocument, goldenReceipt, "r1_"+strings.Repeat("b", 43), 1)))
					return
				}
				_, _ = w.Write([]byte(strings.Replace(goldenExactReplacePreviewDocument, `"nextCursor": null`, `"nextCursor": "page2"`, 1)))
			}))
			t.Cleanup(server.Close)
			deps, _, _ := depsWithServer(t, server.URL)
			payload := `{"schemaVersion":1,"kind":"desired-state"}`
			return deps, []string{"exact-replace", "preview", "--app", "acme", "--env", "prod", "--stdin", "--all"}, payload, goldenExactPreviewAllExact
		}},
		{"exact apply", func(t *testing.T) (*commandDeps, []string, string, string) {
			mux := newReviewMockMux(t)
			mux.applyDocument = goldenExactApplyDocument
			deps, _, _ := depsWithServer(t, mux.server.URL)
			payload := `{"schemaVersion":1,"kind":"desired-state","target":{"application":"acme","environment":"prod"},"expectedContentRevision":"5","expectedStructureRevision":"2","locales":["en"],"namespaces":[{"slug":"app","keys":[]}]}`
			return deps, []string{"exact-replace", "apply", "--app", "acme", "--env", "prod", "--receipt", goldenReceipt, "--stdin", "--idempotency-key", "01ARZ3NDEKTSV4RRFFQ69G5FAV"}, payload, goldenExactApplyExact
		}},
		{"diff review all partial", func(t *testing.T) (*commandDeps, []string, string, string) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.RawQuery, "cursor=page2") {
					writeWalkError(w)
					return
				}
				w.Header().Set("Content-Type", "application/vnd.i18n.canonical+json; schema=1")
				_, _ = w.Write([]byte(strings.Replace(goldenReviewValuePage, `"nextCursor": null`, `"nextCursor": "page2"`, 1)))
			}))
			t.Cleanup(server.Close)
			deps, _, _ := depsWithServer(t, server.URL)
			// The walk fails, so run it through executeWithExitCode and compare
			// the partial document on stdout.
			stdout, _, code := executeWithExitCode(deps, []string{"diff", "review", "--app", "acme", "--source", "dev", "--target", "prod", "--receipt", goldenReceipt, "--all"})
			if code == 0 {
				t.Fatal("the scripted mid-walk failure returned exit 0")
			}
			assertExactOutput(t, "diff review all partial", stdout, goldenDiffReviewAllPartialExact)
			return nil, nil, "", ""
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			deps, args, stdin, want := test.setup(t)
			if deps == nil {
				// The setup already ran and asserted (error-path variants).
				return
			}
			root := newRootCommandWithDeps("test", deps)
			root.SetOut(deps.out.stdout)
			root.SetErr(deps.out.stderr)
			root.SetArgs(args)
			if stdin != "" {
				root.SetIn(strings.NewReader(stdin))
			}
			if err := root.Execute(); err != nil {
				t.Fatalf("%s: %v", test.name, err)
			}
			var got string
			if buffer, ok := deps.out.stdout.(*bytes.Buffer); ok {
				got = buffer.String()
			}
			assertExactOutput(t, test.name, got, want)
		})
	}
}
