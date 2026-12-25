# Operations guide

Operational reference for running the i18n server: health endpoints, probe
configuration, startup behavior, and migration troubleshooting. Configuration
keys are documented in [configuration.md](configuration.md); the production
table layout is documented in [schema.md](schema.md).

## Health endpoints

Both endpoints are unauthenticated (load balancers and kubelets must reach
them), send `Cache-Control: no-store`, and never echo internal error text —
responses carry stable machine-readable codes only (OPS-003 redaction rule).

### `GET /healthz` — liveness

Dependency-free: it reports process health only and never touches storage, so
a broken database cannot take down liveness and trigger restart loops.

- **200** while the process is running:

```json
{"status":"ok","version":"dev"}
```

### `GET /readyz` — readiness

Readiness returns **200** only when the database is reachable **and** the
production migrations are fully applied; otherwise **503**. Every evaluation
is bounded by a 5-second timeout (`health.ReadinessTimeout`), so a hung
database cannot hold a probe — or its pooled connection — indefinitely. When
the connectivity check fails, the migration status check is short-circuited:
it cannot produce a meaningful answer without connectivity, and skipping it
keeps outages from doubling hang time and log volume.

Ready response (**200**):

```json
{
  "status": "ready",
  "checks": [
    {"name": "database", "status": "ok"},
    {"name": "migrations", "status": "ok"}
  ]
}
```

Not-ready response (**503**) — one entry per evaluated check:

```json
{
  "status": "not_ready",
  "checks": [
    {"name": "database", "status": "ok"},
    {"name": "migrations", "status": "fail", "reason": "pending_migrations"}
  ]
}
```

When connectivity fails, the report carries only the connectivity failure:

```json
{
  "status": "not_ready",
  "checks": [
    {"name": "database", "status": "fail", "reason": "unreachable"}
  ]
}
```

### Check names and reason codes

| Check | `status` | `reason` | Meaning |
|---|---|---|---|
| `database` | `ok` | — | The database answered a ping within the timeout. |
| `database` | `fail` | `unreachable` | Ping failed or exceeded the 5-second budget. |
| `database` | `fail` | `not_configured` | No storage handle was wired (server misconfiguration). |
| `migrations` | `ok` | — | The history table matches the migrations embedded in this binary exactly. |
| `migrations` | `fail` | `pending_migrations` | The database has fewer migrations applied than this binary carries (startup in progress, or startup migration failed). |
| `migrations` | `fail` | `schema_newer_than_binary` | The database records migration versions this binary does not know: the binary is older than the schema (a downgrade). Readiness refuses downgrades (OPS-002 restricted downgrade paths). |
| `migrations` | `fail` | `status_unknown` | Connectivity is fine but the migration history could not be read (for example a corrupted history row). Readiness fails closed rather than guessing. |
| `migrations` | `fail` | `not_configured` | No storage handle was wired (server misconfiguration). |

The `migrations` check is omitted entirely when `database` fails with
`unreachable` (short-circuit).

### Migration status pinning

At startup the server verifies migration status once and pins it into the
readiness checker, so steady-state probes collapse to a single connectivity
ping. This is sound because the v1 topology is single-node (ARC-001) and
production migrations run exclusively at startup — the schema cannot change
underneath a running process. The unpinned per-check verification remains
available (and is what the conformance suite exercises on both backends) for
environments where the target database can be replaced while the process
runs.

### Logging behavior

Failed probes log **only on state transitions**, not per probe: an outage
produces one WARN line per transition (and one per changed reason), and a
recovery produces one INFO line. A probe fleet during a multi-hour outage
therefore cannot flood the log.

### Kubernetes probe example

```yaml
livenessProbe:
  httpGet:
    path: /healthz
    port: 8080
  periodSeconds: 10
  timeoutSeconds: 2        # liveness never touches the database
  failureThreshold: 3
readinessProbe:
  httpGet:
    path: /readyz
    port: 8080
  periodSeconds: 5
  timeoutSeconds: 6        # must exceed the server's 5s evaluation budget
  failureThreshold: 3
```

`timeoutSeconds` for readiness must exceed the server-side 5-second
evaluation budget so the server, not the kubelet, decides the outcome.

## Startup sequence

1. Configuration is loaded, validated, and printed once as redacted JSON.
2. The configured database is opened through its storage adapter. SQLite
   creates the parent directory of `database.path` automatically (mode 0750)
   so the zero-configuration default works on a clean node. The database file
   itself is created with the process umask (typically 0644); because it now
   holds durable key material (the password-hash pepper, OIDC PKCE key, audit
   HMAC key, and bootstrap-credential key — encrypted at rest only when
   `secrets.masterKeyFile` is configured), operators on multi-user hosts
   should restrict access to the database file and its directory (for example
   `chmod 0600` on the file or a 0700 parent directory), especially when no
   master key file is configured.
3. Production migrations run inside `database.startupTimeoutSeconds`
   (default 30s). A backend-native preflight query proves the connected
   server matches the configured backend family before any DDL runs; each
   migration commits atomically with its history row; re-running an
   already-migrated database is a no-op.
4. The startup log distinguishes a fresh migrate from a no-op restart and
   reports applied/pending counts, for example
   `msg="production migrations applied" applied=5 pending_before=5` versus
   `msg="production migrations already current" applied=5 pending_before=0`.
5. The HTTP listener opens; `/readyz` reports ready.

## Reverse proxies and client IP addresses

The login rate limiter keys its per-IP bucket on the **immediate TCP peer
address** (`RemoteAddr`). `X-Forwarded-For` and `Forwarded` headers are
deliberately **not trusted**: a client can spoof them, and trusting them
would let an attacker rotate fake addresses to bypass the per-IP login
throttle.

Deployments that terminate TLS or forward requests through a reverse proxy
therefore see every login arriving from the proxy's address, and the per-IP
bucket becomes per-proxy. Operators must compensate at the proxy layer:

- apply an equivalent per-client-IP login rate limit at the proxy (which
  does see the real client address), and/or
- keep the proxy on the same host (loopback) so the built-in per-account
  throttle remains the effective per-client control.

If a future task introduces trusted-proxy support, it must be an explicit,
configured allowlist of proxy addresses — never unconditional header
trust.

## Migration troubleshooting

Migration failures name the migration, quote the failing statement
(truncated), and carry resolution guidance, for example:

```text
run production migrations: migration 1 (identity) statement "CREATE TABLE users ( id TEXT PRIMARY KEY, email TEXT NOT NULL UNIQUE, ...": SQL logic error: table users already exists (1) (hint: if the target already contains schema objects, reconcile its "schema_migrations" history or restore a consistent backup; see docs/operations.md)
```

Common causes and resolutions:

| Symptom | Cause | Resolution |
|---|---|---|
| `table ... already exists` on migration 1 | The schema exists but the `schema_migrations` history table was lost or emptied (restored backup without history, manual DDL). | Restore a consistent backup that includes `schema_migrations`, or reconcile the history table deliberately so it matches the existing schema. Never delete history rows to force a re-run. |
| `schema_newer_than_binary` on `/readyz` | The database was migrated by a newer binary (downgrade). | Run the newer binary, or restore a backup taken with the older schema. Downgrades are refused by readiness (OPS-002). |
| `pending_migrations` on `/readyz` after startup | Startup migration failed; check the startup log for the named migration and statement. | Fix the reported cause (permissions, disk, locks) and restart; migrations resume from recorded history. |
| Startup exceeds `database.startupTimeoutSeconds` | Slow storage, lock contention, or a very large migration chain. | Raise `database.startupTimeoutSeconds`; investigate lock holders if the delay is lock-related. |
| `status_unknown` on `/readyz` | The history table exists but cannot be read (corrupted row, permissions). | Inspect `schema_migrations`; restore from backup if corrupted. |

Every migration and its history row commit atomically on both backends, so a
failed migration never leaves partial DDL behind; the next startup resumes
from the recorded history.

## Controlled upgrades (P8-004)

`internal/upgrade.Run` is the controlled-upgrade path (OPS-002). One run
executes, in order, and stops at the first failure with a phase-tagged
`*upgrade.Error` (`preflight`, `status`, `backup`, `migrate`, `health`):

1. **Preflight** — connectivity plus the backend-native identity query. Any
   failure stops before anything is written.
2. **Status** — applied/pending/unknown comparison against the effective
   migration list. Unknown applied versions mean the database is newer than
   the binary: the downgrade is **refused** (`upgrade.ErrDowngradeRestricted`)
   and nothing is written. Nothing pending is a no-op success that writes
   nothing (no backup).
3. **Pre-upgrade backup** — when the target already has an applied schema and
   the upgrade would change it, a logical backup (`internal/backup`) is taken
   BEFORE any DDL into `<BackupRoot>/pre-upgrade-<timestamp>`; the report
   records the directory and manifest. A fresh (never migrated) database skips
   the backup with a recorded reason. A missing `BackupRoot` on an existing
   schema fails the run at the `backup` phase before any DDL.
4. **Migrate** — pending migrations apply; each migration and its history row
   commit atomically on both backends (transactional DDL), so a failure leaves
   the database at the last committed migration.
5. **Post-health** — the status must be current and every configured health
   check must pass (the production default verifies all expected tables are
   present).

**Rollback policy:**

- `preflight`/`status`/`backup` failures wrote nothing: fix the cause and
  re-run; no rollback needed.
- `migrate` failures need no data rollback (atomic per-migration commits):
  fix the cause and re-run; the run resumes from recorded history. The
  pre-upgrade backup remains as evidence.
- `health` failures happen AFTER the DDL committed: roll back by restoring
  the pre-upgrade backup recorded in the report into a fresh node
  (`backup.Restore`, the same path the `make restore-drill BACKEND=<backend>`
  drills prove), then fix the cause before re-running.
- **Downgrades are restricted:** the only supported downgrade path is
  restoring a backup taken with the older schema. Never run an older binary
  against a newer schema; readiness and `upgrade.Run` both refuse it.

Failure-injection evidence for every phase lives in
`make conformance SUITE=upgrades` (both backends).

## OIDC sign-in operations (P1-004)

**Linking warning first:** OIDC identity linking arrives with P1-005. Until
then no production path links an external identity to a user account and
there is no auto-provisioning, so **every OIDC sign-in fails with 403
`identity_not_linked`**. The server logs a warning at startup when
`auth.oidc.enabled` is set. Treat an enabled OIDC configuration before P1-005
as a stub for integration testing only.

- **Flow-binding cookie (ADR-0027 D2).** `POST /v1/auth/oidc/start` answers
  302 to the provider and sets a short-lived flow-binding cookie
  (`__Host-i18n_oidc_flow` in HTTPS mode, `i18n_oidc_flow_dev` in
  loopback-http mode; HttpOnly, SameSite=Lax, Max-Age 600). The browser must
  present it to `GET /v1/auth/oidc/callback`; a callback without it — for
  example a captured callback URL replayed in another browser — fails with
  401 and issues no session (login-CSRF defense). The cookie is cleared on
  every callback response.
- **Rate limits (ADR-0027 D3).** The start route charges the dedicated
  `auth.oidc.startRateLimit` per-IP bucket (default 60/min, burst 20); the
  callback charges the shared `auth.loginRateLimit` per-IP bucket. Both
  charge before any other work, so anonymous callers are throttled before
  costing a database transaction. 429 responses carry `Retry-After`.
- **Flow-state janitor (ADR-0027 D4).** Abandoned flows are deleted by a
  janitor that runs once at boot and then every 5 minutes
  (`DELETE FROM oidc_flow_states WHERE expires_at <= now()`). Cleanup
  failures are logged as warnings and never stop the loop; the
  `oidc_flow_states` expiry index keeps the delete cheap.
- **Callback error responses (ADR-0027 D5).** Browser navigations (Accept:
  text/html) receive a minimal fixed-message HTML error page with a strict
  CSP; API clients receive the contract JSON error envelope with the same
  status and code. Messages never echo provider error descriptions. A 503
  `provider_unavailable` or `database_unavailable` means the flow state was
  already consumed: **the user must restart the sign-in flow**; retrying the
  same callback URL returns 401. `Retry-After` bounds automated retries.
- **Provider timeout (ADR-0027 D6).** Discovery, JWKS fetches, and the token
  exchange use an HTTP client with a 15-second timeout, so a hung provider
  surfaces as 503 `provider_unavailable` instead of holding callback
  goroutines.
- **Durable keys (P1-005).** The password-hash pepper, the OIDC PKCE
  derivation key, the audit HMAC key, and the bootstrap-credential HMAC key
  are durable: the server loads them from — or generates them once and
  persists them to — the `instance_secrets` table, so a restart sees the same
  key material and stored password hashes survive restarts. When
  `secrets.masterKeyFile` is configured, the material is encrypted at rest
  with AES-256-GCM under that operator-provided key-encryption key (a mode-0600
  file holding 64 lowercase hexadecimal characters); without it the material
  is stored encoded but unencrypted and a startup warning is logged (SEC-003
  permits an unencrypted database volume at the operator's risk). See
  `docs/configuration.md` for the `secrets.masterKeyFile` setting.

## Offline bootstrap and recovery (P1-005)

Bootstrap is an explicit offline command for an operator with deployment and
database access (SEC-002, ADR-0018 section 6). There is no default password
and no public first-user signup; no HTTP route exposes bootstrap, recovery,
or administration operations in this phase.

```bash
# Create the initial local email/password administrator. The password is read
# from a mode-0600 file, never from a command-line argument.
server bootstrap --email admin@example.test --display-name "Admin" \
  --password-file /run/secrets/admin-password

# Create the initial OIDC administrator, linking the external identity
# (issuer, subject) transactionally.
server bootstrap --email admin@example.test --display-name "Admin" \
  --oidc-issuer https://idp.example.test --oidc-subject subject-123

# Issue a fresh one-time recovery credential for the existing administrator
# (rotates the previous credential to a terminal state).
server bootstrap --recover --email admin@example.test

# Consume a one-time recovery credential from a mode-0600 file: revokes the
# administrator's active sessions, rotates recovery state, and prints a
# replacement credential.
server bootstrap --consume-recovery-file /run/secrets/recovery-credential
```

Each command prints the one-time recovery credential (`bs1_` plus 43
unpadded base64url characters, 15-minute validity, single-use) exactly once on
stdout; only its keyed HMAC-SHA-256 hash is persisted. Bootstrap is one-time:
a second bootstrap against an instance that already has an instance
administrator fails with `identity: bootstrap already completed`. Consumption,
recovery-state rotation, session revocation, and the minimal durable audit
append commit in one database transaction before success is returned — a
failure rolls back every state change and returns no credential (ADR-0019
section 3). The `identity.bootstrap.completed` and
`identity.bootstrap.recovery_rotated` audit events append to the durable
hash-chained audit stream (ADR-0014). The instance-administrator marker is
persisted as identity data only; enforcement is deferred to P2-001.

### What the recovery credential does — and does not — do in Phase 1

The recovery credential is an offline operator primitive in this phase, not a
self-service account-recovery flow:

- **No HTTP endpoint accepts the recovery credential yet.** Consumption
  happens only through the offline `server bootstrap --consume-recovery-file`
  command; there is no public "forgot password" or "recover account" route.
- **Consuming a credential does NOT reset a forgotten password.** It revokes
  the administrator's active sessions, moves the recovery state to a terminal
  or successor state, and prints a replacement credential. The local password
  hash is never changed by this flow.
- **Full account recovery** — exchanging a recovery credential for an
  authenticated session or a password reset — is P7-008 scope.

Failed consumption attempts are deliberately not written to the audit stream
in this phase: the `identity.bootstrap.*` action contract defines no failure
action, the keyed-hash lookup gives a failed attempt no actor identity to
record, and appending unauthenticated audit rows would let anyone who reaches
the offline command grow the audit table at will. (Failed local and OIDC
logins ARE audited — those contracts define explicit failure actions.)
Terminal-state failures are distinguishable for the operator: an
already-consumed credential, one rotated by a replacement, and one revoked by
a recovery each report a distinct error, all wrapping `identity: recovery
credential is not in the issued state`.

Operational notes:

- **stdout carries exactly one artifact**: the credential itself, one line,
  no human-readable framing, so it pipes directly into a file or variable
  (`credential=$(server bootstrap ...)`). Logs and human context go to stderr.
- **The credential is shown exactly once and cannot be re-derived** (only its
  keyed hash is stored). If the command commits but the printed credential is
  lost before it is recorded, run `server bootstrap --recover --email ...` to
  rotate in a fresh one; the lost credential is invalidated by the rotation.
  This post-commit credential-loss window is inherent to one-time display.
- **Fresh-install next steps**: record the printed credential in the
  operator secret store immediately; store the password file's contents there
  too and delete the file; keep the mode-0600 protections on any file that
  holds either value; and confirm the bootstrap audit event is present in the
  durable audit stream before handing the instance over.

## CLI operations (`i18nctl`, P2-011)

`i18nctl` is the native CLI client for the control plane, built from
`cmd/i18nctl` in the same Go module and release as the server (CLT-002). It
drives the public `api/client` package over the canonical `/v1` translation
endpoints and never imports server internals (ADR-0002, enforced by
`tests/architecture/import_graph_test.go`).

- **Authentication (CLT-005).** Agents authenticate with application API keys
  (P2-004) supplied through the `I18N_API_KEY` environment variable, a
  `--api-key-env VAR` indirection, or stdin (`--api-key-stdin`) — never as a
  command-line argument (CLT-004). Named profiles store credentials under the
  config directory; `i18nctl login/logout/status/profile` manage them.
- **Protected storage.** The config directory (default `$I18NCTL_CONFIG_DIR`
  or `~/.config/i18nctl`) is enforced mode 0700 and every token file mode
  0600, written atomically (temporary file + rename). `status` reports the
  on-disk permission state; treat any deviation as a credential-exposure
  incident and re-provision the key.
- **Secret handling.** The API-key secret travels only as an `Authorization:
  Bearer` header — never in a URL — and is never echoed in output or error
  messages (pinned by the `cli_auth` conformance suite's `protected_storage`
  case). Rotate any key that appears in a log or ticket.
- **User token flows are blocked-scope.** Local login, the OIDC device flow,
  and token expiry/refresh are gated: their server routes are P2-001-owned and
  contract-only until that task lands (ADR-0021, implementation-plan addendum
  §8). For `local`/`oidc-device` profiles the CLI emits the contracted
  `cli-token-logout-pending`/`cli-token-reauthentication` documents rather
  than claiming a server revocation that has not happened. API-key profiles
  are fully functional today.
- **Verification.** `make e2e SUITE=cli_translation_slice`,
  `make e2e SUITE=cli_write_idempotency`, and `make security SUITE=cli_auth`
  run the public client against the real handler stack on both database
  backends; `docs/contract/tests/run.sh` runs the contract-model validators.
