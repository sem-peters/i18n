# ADR-0072: P8-005 within-major client/API compatibility certification

- Status: Decided (P8 implementing agent, 2026-12-25); plan-owner ratification pending
- Date: 2026-12-25
- Requirements: OPS-002, API-001, API-008, CLT-004
- Supersedes: none
- Superseded by: none

## Context

P8-005 requires `/v1` and versioned CLI JSON compatibility checks to pass for
current and previous minor CLI/server pairs within the major release,
including the API-008 idempotency contract (ULID replay, payload-mismatch
409, expiry 410). No prior release artifact exists in this repository, so
"the previous minor" cannot be realized as a real older binary; it must be
realized as the frozen stable-contract subset, which is exactly what any
within-major previous minor can rely on.

## Decision

Add `internal/compatibility`: a `Version` type, release-train constants
(`Current` 1.1.0, `PreviousMinor` 1.0.0 — bumped at release time), the
policy `Compatible(client, server)` (same major; /v1 and the versioned CLI
JSON output are frozen within a major and only a new major may break them),
the four-pair `CertificationPairs()` matrix, and `StableContract` — the
explicit list of frozen /v1 elements (canonical paths, bearer auth, canonical
Accept, ordinary-JSON Content-Type, Idempotency-Key/Idempotency-Replayed
headers, the mutation-result / idempotent-replay / error envelope minima, and
the 409/410 idempotency codes).

Add the `version_compatibility` e2e suite (five cases, both backends, kind
"e2e" via cmd/clisuite):

1. `pair_matrix_policy` — every certified within-major pair is compatible;
   cross-major pairs are refused; the stable contract is non-empty and
   duplicate-free.
2. `current_pair_replay_and_payload_mismatch` / 3.
   `current_pair_expiry_410_no_reexecution` — the current public client
   against the current real server, reusing the proven cli_write_idempotency
   case bodies (each case runs on its own fresh isolated target).
4. `previous_minor_client_pair` — a raw HTTP client using ONLY
   `StableContract` elements against the real current server: first
   execution, ULID replay (`Idempotency-Replayed: true` + idempotent-replay
   envelope), payload-mismatch 409 on the frozen error media type, expiry
   410 with no re-execution (stored value untouched at revision 1).
5. `previous_minor_server_pair` — the current public client against a
   `minimalEnvelopeShim` in front of the real handler that rewrites every
   envelope to the frozen minimal subset the client strictly requires
   (mutation-result: schemaVersion+kind; idempotent-replay: +originalStatus;
   error: +error.status/code/message), stripping everything a within-major
   addition could have introduced; replay detection, 409/410 classification,
   and exit-code mapping all keep working.

## Consequences

- The within-major compatibility policy is explicit, unit-tested, and
  continuously certified on both backends rather than assumed.
- The frozen stable contract is a named, reviewable list; additions within a
  major must be optional and this list never shrinks within a major.
- The previous minor is honestly realized as the frozen-contract subset
  (raw client + minimal-envelope shim), not as a fabricated older binary;
  when a real previous release artifact exists, the suite can additionally
  run against it without changing the policy.

## Evidence

- `internal/compatibility` unit tests (parse round-trip, matrix, contract
  list) pass.
- `make e2e SUITE=version_compatibility` — all 5 cases PASS on SQLite and
  PostgreSQL with a dispatcher-validated kind "e2e" envelope.
