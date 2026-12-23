# Server configuration

The i18n server is configured through layered, validated, externalized
configuration (ADR-0003, ADR-0018, ADR-0019; requirements ARC-002, ARC-005,
SEC-003). The server refuses to start when configuration is unsafe or
contradictory, and prints the effective configuration exactly once at startup
as JSON with every secret replaced by `"[REDACTED]"`.

## Quick start

Zero configuration works: the server listens on `127.0.0.1:8080` in
`loopback-http` mode and stores data in SQLite at `./data/i18n.db`.

```bash
./i18n-server                      # zero-configuration local start
./i18n-server --config i18n.yaml   # explicit YAML file
I18N_HTTP__ADDR=127.0.0.1:9000 ./i18n-server
```

See [`i18n.example.yaml`](../i18n.example.yaml) for a commented example.

## Sources and precedence

Layers apply from lowest to highest precedence:

1. **Documented defaults** (this document and `docs/contract/defaults-v1.json`).
2. **Optional YAML file**, selected by `--config`, then `I18N_CONFIG_FILE`,
   then the default search path `./i18n.yaml` followed by
   `/etc/i18n/i18n.yaml`. An explicitly selected file must exist; the default
   search silently skips missing candidates. Files are limited to 1 MiB and
   must contain exactly one YAML document (empty trailing `---` separators are
   allowed).
3. **Environment variables** beginning with `I18N_`.
4. **Secret-file references**: a `..._FILE` environment variable or a YAML
   `...File` property replaces the scalar value at the same key. A file
   reference from any layer beats a scalar from any layer; specifying both
   forms at the *same* layer is a startup error.

An **empty string means the source does not set the key** — lower-precedence
layers and defaults still apply. It never erases a value set by a lower layer.

Unknown YAML keys, duplicate YAML keys, unknown `I18N_*` variables, invalid
values, and contradictory settings are all fatal. The reserved
`I18N_CONFORMANCE_` and `I18N_DATASET_` prefixes and the documented
conformance-only names (`I18N_REQUIRE_POSTGRES`, `I18N_SUITE_SELECTOR`,
`I18N_SUMMARY_FILE`, `I18N_GO` — the deprecated aliases of the canonical
`I18N_CONFORMANCE_*` harness variables) are ignored by the production loader,
as are variables without the `I18N_` prefix.

## Key reference

YAML keys are lowerCamelCase. Environment names are the key's path segments in
UPPER_SNAKE_CASE joined by `__` under `I18N_` (for example
`retention.jobResultSeconds` → `I18N_RETENTION__JOB_RESULT_SECONDS`).
Durations and counts are **unsigned integer seconds**; human duration strings
such as `30d` are rejected.

### HTTP

| YAML key | Environment | Default | Notes |
|---|---|---|---|
| `http.addr` | `I18N_HTTP__ADDR` | `127.0.0.1:8080` | `host:port`; alias `I18N_HTTP_ADDR` (deprecated) |
| `http.mode` | `I18N_HTTP__MODE` | derived | `https`, `loopback-http`, `non-loopback-http` |
| `http.readHeaderTimeoutSeconds` | `I18N_HTTP__READ_HEADER_TIMEOUT_SECONDS` | `10` | must be positive |
| `http.readBodyTimeoutSeconds` | `I18N_HTTP__READ_BODY_TIMEOUT_SECONDS` | `30` | per-route wiring arrives with later tasks |
| `http.idleTimeoutSeconds` | `I18N_HTTP__IDLE_TIMEOUT_SECONDS` | `120` | must be positive |
| `http.gracefulShutdownTimeoutSeconds` | `I18N_HTTP__GRACEFUL_SHUTDOWN_TIMEOUT_SECONDS` | `30` | must be positive |
| `http.tls.certFile` | `I18N_HTTP__TLS__CERT_FILE` | — | required with `keyFile` in `https` mode |
| `http.tls.keyFile` | `I18N_HTTP__TLS__KEY_FILE` | — | path only; key material is read by the TLS stack |
| `http.tls.minVersion` | `I18N_HTTP__TLS__MIN_VERSION` | `1.2` | `1.2` or `1.3` only (SEC-003); https only |

**Deployment mode (SEC-003).** When `http.mode` is not set it is derived:
TLS material selects `https`; a loopback address selects `loopback-http`; a
**non-loopback address without TLS material is a startup error** — set
`http.mode: non-loopback-http` explicitly (the SEC-003 insecure opt-in, which
disables interactive cookie/SPA and CLI user/OIDC login) or configure TLS.
Deriving a mode from explicit input emits the `derived_deployment_mode`
warning; a pure zero-configuration start derives `loopback-http` silently.
Explicit modes are validated for consistency (for example `loopback-http`
requires a loopback address and rejects TLS settings).

### Database

| YAML key | Environment | Default | Notes |
|---|---|---|---|
| `database.driver` | `I18N_DATABASE__DRIVER` | `sqlite` | exactly `sqlite` or `postgres` |
| `database.path` | `I18N_DATABASE__PATH` | `./data/i18n.db` | SQLite only; rejected for postgres |
| `database.dsn` | `I18N_DATABASE__DSN` | — | **secret**, PostgreSQL only; aliases `I18N_POSTGRES_DSN`, `I18N_POSTGRES_URL` (deprecated) |
| `database.dsnFile` | `I18N_DATABASE__DSN_FILE` | — | secret-file form of `dsn`; mutually exclusive with it per layer |
| `database.maxOpenConns` | `I18N_DATABASE__MAX_OPEN_CONNS` | `0` | `0` defers to the storage adapter default |
| `database.maxIdleConns` | `I18N_DATABASE__MAX_IDLE_CONNS` | `0` | must not exceed `maxOpenConns` when set |
| `database.connMaxLifetimeSeconds` | `I18N_DATABASE__CONN_MAX_LIFETIME_SECONDS` | `1800` (30 min) | connections are recycled at this age; explicit `0` disables the limit |
| `database.connMaxIdleTimeSeconds` | `I18N_DATABASE__CONN_MAX_IDLE_TIME_SECONDS` | `600` (10 min) | idle connections are closed after this; explicit `0` disables the limit |
| `database.startupTimeoutSeconds` | `I18N_DATABASE__STARTUP_TIMEOUT_SECONDS` | `30` | bounds database open plus the production migration chain at startup; must be positive |

SQLite is the zero-configuration default (ARC-002). PostgreSQL requires a DSN
or DSN file; SQLite rejects DSN settings and PostgreSQL rejects `path`.
Startup (database open plus migrations) is bounded by
`database.startupTimeoutSeconds`; a startup that exceeds it fails loudly
rather than hanging. See [`operations.md`](operations.md) for health
endpoints, probe configuration, and migration troubleshooting, and
[`schema.md`](schema.md) for the production table layout.

### Auth

| YAML key | Environment | Default | Notes |
|---|---|---|---|
| `auth.session.idleTimeoutSeconds` | `I18N_AUTH__SESSION__IDLE_TIMEOUT_SECONDS` | `604800` (7 days) | ADR-0018; must be at least 60 (the fixed idle-refresh interval) and not exceed absolute |
| `auth.session.absoluteTimeoutSeconds` | `I18N_AUTH__SESSION__ABSOLUTE_TIMEOUT_SECONDS` | `2592000` (30 days) | must be positive |
| `auth.session.rotationIntervalSeconds` | `I18N_AUTH__SESSION__ROTATION_INTERVAL_SECONDS` | `86400` (24 hours) | must not exceed idle |
| `auth.loginRateLimit.perIpPerMinute` | `I18N_AUTH__LOGIN_RATE_LIMIT__PER_IP_PER_MINUTE` | `30` | must be positive |
| `auth.loginRateLimit.perIpBurst` | `I18N_AUTH__LOGIN_RATE_LIMIT__PER_IP_BURST` | `10` | must be positive |
| `auth.loginRateLimit.perAccountPerMinute` | `I18N_AUTH__LOGIN_RATE_LIMIT__PER_ACCOUNT_PER_MINUTE` | `10` | must be positive |
| `auth.loginRateLimit.perAccountBurst` | `I18N_AUTH__LOGIN_RATE_LIMIT__PER_ACCOUNT_BURST` | `5` | must be positive |
| `auth.oidc.enabled` | `I18N_AUTH__OIDC__ENABLED` | `false` | exact `true`/`false` only; enabling requires every other `auth.oidc.*` field and a mode with interactive authentication |
| `auth.oidc.providerUrl` | `I18N_AUTH__OIDC__PROVIDER_URL` | — | absolute `https` issuer URL; plain `http` only for a loopback host in `loopback-http` mode; no fragment or userinfo |
| `auth.oidc.clientId` | `I18N_AUTH__OIDC__CLIENT_ID` | — | relying-party client ID registered at the provider |
| `auth.oidc.clientSecret` | `I18N_AUTH__OIDC__CLIENT_SECRET` | — | secret; prefer `auth.oidc.clientSecretFile` / `I18N_AUTH__OIDC__CLIENT_SECRET_FILE`; always redacted from printed output |
| `auth.oidc.clientSecretFile` | `I18N_AUTH__OIDC__CLIENT_SECRET_FILE` | — | secret-file reference (ADR-0003 layer 4); mutually exclusive with the scalar at the same layer |
| `auth.oidc.redirectUri` | `I18N_AUTH__OIDC__REDIRECT_URI` | — | exact allowlisted callback URL; absolute `https` (or loopback `http` in `loopback-http` mode), no fragment or userinfo |
| `auth.oidc.startRateLimit.perIpPerMinute` | `I18N_AUTH__OIDC__START_RATE_LIMIT__PER_IP_PER_MINUTE` | `60` | must be positive; dedicated per-IP bucket for `POST /v1/auth/oidc/start` (defaults-v1.json `rateLimits.oidcStartPerIp`) |
| `auth.oidc.startRateLimit.perIpBurst` | `I18N_AUTH__OIDC__START_RATE_LIMIT__PER_IP_BURST` | `20` | must be positive; burst of the same dedicated start bucket |

OIDC is disabled by default (P1-004). A disabled configuration rejects any
`auth.oidc.*` provider setting, and an enabled configuration requires
`providerUrl`, `clientId`, the resolved `clientSecret`, and `redirectUri`.
`non-loopback-http` cannot enable OIDC because SEC-003 disables interactive
authentication there. The flow lifetimes are fixed by ADR-0018 section 5.1
rather than configurable: state and nonce are single-use and expire after 10
minutes, and ID token validation accepts at most 60 seconds of clock skew.
When enabled, provider discovery runs at startup, so an unreachable or
misconfigured provider fails before the listener opens. The start route
charges the dedicated `auth.oidc.startRateLimit` per-IP bucket; the callback
charges the shared `auth.loginRateLimit` per-IP bucket (ADR-0027 D3).

> **OIDC identity linking (P1-005).** There is no auto-provisioning: an
> external identity `(issuer, subject)` maps to a user only through an explicit
> link. The offline operator command `server bootstrap --oidc-issuer ... --oidc-subject ...`
> creates the initial OIDC administrator and links its external identity
> transactionally. An OIDC sign-in for an unlinked identity still fails closed
> with 403 `identity_not_linked` ("no user account is linked to this
> identity"). Link additional identities through the operator bootstrap
> primitives; no public self-service linking route exists in this phase.

Session cookie names and attributes are derived from the deployment mode
(ADR-0018) and are not configurable: `__Host-i18n_session` for `https`,
`i18n_session_dev` for `loopback-http`; `non-loopback-http` disables
interactive cookie authentication entirely.

Two further session behaviors are fixed internal defaults rather than
deployment knobs (P1-003):

- **CSRF token TTL** is 24 hours (`DefaultCSRFTokenTTL`, ADR-0018 section
  3.2). A session-bound CSRF token expires at most 24 hours after issuance.
- **Idle-refresh interval** is 60 seconds: the sliding `last_seen_at` /
  `idle_expires_at` refresh is persisted at most once per 60 seconds per
  session instead of on every authenticated request. Idle expiry is
  evaluated with up to one interval of grace so a throttled refresh never
  expires an active session early (it may expire up to 60 seconds late);
  the absolute expiry is a hard bound with no grace.

#### CSRF token contract (single token per session)

Each session holds exactly **one** live CSRF token (ADR-0018 section 3.2
singular model; `session_csrf_tokens` keyed by session). `GET
/v1/auth/csrf` issues a fresh token and **invalidates the previous one**.
A multi-tab SPA therefore shares one token per session: when tab B fetches
a new token, tab A's older token stops validating.

SPA retry flow: on a mutation rejected with 403 `permission_denied`
(stale or missing token), refetch `GET /v1/auth/csrf` once and retry the
mutation a single time with the new token. On 401 `token_expired` or 401
`authentication_failed`, re-authenticate instead of retrying. Clients
should coordinate token fetches across tabs (for example via a shared
worker or a `storage` event) to minimize invalidation churn.

### Retention

| YAML key | Environment | Default | Minimum |
|---|---|---|---|
| `retention.idempotencySeconds` | `I18N_RETENTION__IDEMPOTENCY_SECONDS` | `34560000` (400 days) | `34560000` |
| `retention.jobResultSeconds` | `I18N_RETENTION__JOB_RESULT_SECONDS` | `2592000` (30 days) | `2592000` |
| `retention.realtimeReplaySeconds` | `I18N_RETENTION__REALTIME_REPLAY_SECONDS` | `604800` (7 days) | `604800` |
| `retention.auditSeconds` | `I18N_RETENTION__AUDIT_SECONDS` | `34560000` (400 days) | `34560000` |

Rules (ADR-0019): `idempotencySeconds >= jobResultSeconds` is mandatory and
equality is valid; the minimums above are enforced; **there is no maximum** —
a 4000-day retention is valid. Preview-receipt validity is fixed at 900 seconds
and is not configurable.

### Provider

| YAML key | Environment | Default | Notes |
|---|---|---|---|
| `provider.google.credentialsJson` | `I18N_PROVIDER__GOOGLE__CREDENTIALS_JSON` | — | **secret**; inline Google credentials |
| `provider.google.credentialsFile` | `I18N_PROVIDER__GOOGLE__CREDENTIALS_FILE` | — | secret-file form; mutually exclusive per layer |
| `provider.google.applications.<slug>.credentialsJson` | — (YAML only) | — | **secret** app-level override |
| `provider.google.applications.<slug>.credentialsFile` | — (YAML only) | — | secret-file form of the override |

App-level override *precedence resolution* belongs to the auto-translation
task (P6-001); this task loads, validates, and redacts the values.

### Secrets

| YAML key | Environment | Default | Notes |
|---|---|---|---|
| `secrets.masterKeyFile` | `I18N_SECRETS__MASTER_KEY_FILE` | — | path of the mode-0600 file holding the 32-byte key-encryption key (64 lowercase hexadecimal characters) |

The durable key-management setting (P1-005). The password-hash pepper, the
OIDC PKCE derivation key, the audit HMAC key, and the bootstrap-credential
HMAC key are loaded from — or generated once and persisted to — the
`instance_secrets` table, so a restart sees the same key material. When
`secrets.masterKeyFile` is set, that material is encrypted at rest with
AES-256-GCM under the operator-provided key-encryption key (ADR-0014: plaintext
keys are never stored beside the database). The file follows the secret-file
rules below and must hold exactly 64 lowercase hexadecimal characters. When
unset, the material is stored encoded but unencrypted and a startup warning is
logged — SEC-003 permits an unencrypted database volume at the operator's
risk. Only the file *path* is printed in the effective configuration; the key
material is read at startup and never passes through configuration printing.

### Overload

| YAML key | Environment | Default | Notes |
|---|---|---|---|
| `overload.export.maxConcurrent` | `I18N_OVERLOAD__EXPORT__MAX_CONCURRENT` | `64` | concurrent export semaphore; saturation answers 503 `overloaded` + `Retry-After` |
| `overload.export.perSubjectPerSecond` | `I18N_OVERLOAD__EXPORT__PER_SUBJECT_PER_SECOND` | `100` | per-subject export token bucket rate; exhaustion answers 429 `rate_limited` + `Retry-After` |
| `overload.export.perSubjectBurst` | `I18N_OVERLOAD__EXPORT__PER_SUBJECT_BURST` | `200` | per-subject export token bucket burst ceiling |
| `overload.export.timeoutSeconds` | `I18N_OVERLOAD__EXPORT__TIMEOUT_SECONDS` | `600` | bounds one export handler invocation; must be positive |
| `overload.write.maxBodyBytes` | `I18N_OVERLOAD__WRITE__MAX_BODY_BYTES` | `67108864` (64 MiB) | bulk upsert wire body limit; beyond it answers 413 `payload_too_large` |
| `overload.write.maxDecodedBytes` | `I18N_OVERLOAD__WRITE__MAX_DECODED_BYTES` | `33554432` (32 MiB) | bulk upsert decoded batch limit; must not exceed `maxBodyBytes` |
| `overload.write.maxValues` | `I18N_OVERLOAD__WRITE__MAX_VALUES` | `10000` | bulk upsert value-count limit; clamped to the DOM-013 ceiling |
| `overload.write.perSubjectPerSecond` | `I18N_OVERLOAD__WRITE__PER_SUBJECT_PER_SECOND` | `10` | per-subject write token bucket rate; exhaustion answers 429 `rate_limited` + `Retry-After` |
| `overload.write.perSubjectBurst` | `I18N_OVERLOAD__WRITE__PER_SUBJECT_BURST` | `20` | per-subject write token bucket burst ceiling |
| `overload.write.timeoutSeconds` | `I18N_OVERLOAD__WRITE__TIMEOUT_SECONDS` | `600` | bounds one bulk upsert handler invocation; must be positive |
| `overload.snapshot.maxFileBytes` | `I18N_OVERLOAD__SNAPSHOT__MAX_FILE_BYTES` | `268435456` (256 MiB) | per-snapshot-file bound; beyond it answers 413 `payload_too_large` |
| `overload.snapshot.maxTotalBytes` | `I18N_OVERLOAD__SNAPSHOT__MAX_TOTAL_BYTES` | `2147483648` (2 GiB) | aggregate live snapshot bytes; saturation answers 503 `overloaded`; must be >= `maxFileBytes` |
| `overload.snapshot.maxOpenFiles` | `I18N_OVERLOAD__SNAPSHOT__MAX_OPEN_FILES` | `64` | concurrent live snapshot files; saturation answers 503 `overloaded` |
| `overload.retryAfterSeconds` | `I18N_OVERLOAD__RETRY_AFTER_SECONDS` | `30` | `Retry-After` hint on 429 `rate_limited` and 503 `overloaded` responses |

The P3-008 bulk overload controls (SEC-004, PERF-002). Every limit must be
positive — the controls cannot be disabled entirely. The defaults mirror
`docs/contract/defaults-v1.json` and permit PERF-002's sustained mixed load
(1,000 requests/second with 95% namespace reads). Operators may lower any
limit to shed load more aggressively; the bulk upsert value-count and
decoded-byte limits are clamped to the DOM-013 normative ceilings
(`domain.MaxBulkUpsertValues`, `domain.MaxBulkUpsertDecodedBytes`), so
configuration may lower but never weaken the normative bounds. The snapshot
bounds plumb the P3-002 `snapshotfile.Bounds` through configuration for the
first time (ADR-0044 explicitly deferred this plumbing to P3-008).

## Secret files

Secret-file references (`dsnFile`, `credentialsFile`, and their `..._FILE`
environment forms) must point to files that:

- are regular files and **not symlinks**,
- have mode **0600 or stricter** on POSIX (no group/other bits, no owner
  execute),
- are at most **64 KiB**,
- contain no NUL bytes.

One trailing LF and an optional preceding CR are removed. File contents never
appear in error messages, and secret values are always printed as
`"[REDACTED]"` — including in the startup effective-configuration print, which
also carries non-secret warning codes such as `deprecated_environment_alias`.

## Deprecated environment aliases

| Deprecated name | Canonical name | Rule |
|---|---|---|
| `I18N_HTTP_ADDR` | `I18N_HTTP__ADDR` | accepted when canonical is absent or identical |
| `I18N_POSTGRES_DSN` | `I18N_DATABASE__DSN` | same |
| `I18N_POSTGRES_URL` | `I18N_DATABASE__DSN` | same |

Identical values are accepted with a `deprecated_environment_alias` warning;
differing values fail startup with `environment_alias_conflict`. Conflict
errors never echo the values (DSN aliases carry credentials).

## Health endpoints

The server exposes `GET /healthz` (liveness) and `GET /readyz` (readiness);
both send `Cache-Control: no-store`. Liveness is dependency-free and always
returns `200` while the process runs. Readiness returns `200` only when the
database is reachable **and** the production migrations are fully applied, and
`503` otherwise, with stable machine-readable check results. Every evaluation
is bounded by a 5-second timeout, and a failed connectivity check
short-circuits the migration status check. Full response shapes, reason
codes, and Kubernetes probe examples are in
[`operations.md`](operations.md#health-endpoints).

## Error codes

Failures carry stable machine-readable codes: `unknown_environment_variable`,
`environment_alias_conflict`, `unknown_config_key`, `duplicate_config_key`,
`invalid_value` (malformed single values: bad enums, bad addresses,
non-numeric or overflowing numbers), `invalid_configuration` (cross-field
contradictions, missing companions, below-minimum retention, non-positive
limits), `mutually_exclusive_values`, `secret_file_error`, and
`config_file_error`. The same invalid value produces the same code through
`Load` and through direct `Validate` calls.

## Verification

- `go test ./internal/config/...` — unit and contract-fixture tests,
  including `docs/contract/fixtures/config/environment-aliases-v1.json` and a
  sync guard against `docs/contract/defaults-v1.json`.
- `make conformance SUITE=config` — the shared configuration suite
  (`conformance.ConfigSuite`) under every selected backend leg. Like every
  conformance suite, the PostgreSQL leg requires a real DSN. The harness
  resolves it canonical-name-first (ADR-0018 §2.2): canonical
  `I18N_CONFORMANCE_POSTGRES_DSN`, then the deprecated aliases
  `I18N_POSTGRES_DSN`, `I18N_POSTGRES_URL`, and `POSTGRES_DSN`. Aliases are
  accepted only when every set value is identical (identical values produce a
  `deprecated_environment_alias` warning); differing values fail the run with
  `environment_alias_conflict` — there is no silent first-value-wins. The
  require flag follows the same rule: canonical
  `I18N_CONFORMANCE_REQUIRE_POSTGRES`, deprecated alias
  `I18N_REQUIRE_POSTGRES`. Without a DSN, the PostgreSQL leg reports
  `postgres_dsn_required` and the run exits non-zero — an unavailable backend
  is never reported as a pass. The SQLite leg runs without any DSN. The same
  canonical-first alias rule applies to the harness invocation variables:
  suite selector (`I18N_CONFORMANCE_SUITE`, deprecated alias
  `I18N_SUITE_SELECTOR`), summary file (`I18N_CONFORMANCE_SUMMARY_FILE`,
  deprecated alias `I18N_SUMMARY_FILE`), and go binary
  (`I18N_CONFORMANCE_GO_BINARY`, deprecated alias `I18N_GO`).
- `sh docs/contract/tests/run.sh` — the independent Perl contract model,
  which evaluates the same alias fixture cases (ADR-0024 keeps the fixture,
  the Go loaders, and the Perl model in agreement).
