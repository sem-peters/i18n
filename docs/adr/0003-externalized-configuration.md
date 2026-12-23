# ADR 0003: Externalized, validated, redacted configuration

- **Status:** Decided for the v1 contract baseline; the server and CLI implementations are pending.
- **Date:** 2026-12-21
- **Requirements:** ARC-005, ARC-002, SEC-003, OPS-005

## Context

Operators need a zero-configuration local start and repeatable container/host deployment without baking secrets into images. Configuration must fail before serving traffic when values are unsafe or contradictory.

## Decision

### Sources and precedence

For the server, apply these layers from lowest to highest precedence:

1. Documented defaults in `docs/contract/defaults-v1.json`.
2. An optional YAML file selected by `--config` or `I18N_CONFIG_FILE` (default search: `./i18n.yaml`, then `/etc/i18n/i18n.yaml`).
3. Environment variables beginning with `I18N_`.
4. A secret-file value selected by the corresponding `..._FILE` variable or YAML `...File` property. A file reference replaces the scalar value at the same key; it is not permission to merge two different secrets.

Nested YAML keys use lowerCamelCase. Environment path segments use UPPER_SNAKE_CASE joined by `__`; for example, `database.driver` maps to `I18N_DATABASE__DRIVER`, and `retention.jobResultSeconds` maps to `I18N_RETENTION__JOB_RESULT_SECONDS`. A scalar environment variable and its `..._FILE` form are mutually exclusive at the highest-precedence layer; specifying both is a startup error.

Secret files must be regular files, must not be symlinks, and must have mode `0600` or stricter on POSIX. Read at most 64 KiB, remove one trailing LF and an optional preceding CR, and reject embedded NUL. Do not echo file contents in errors.

### Defaults and validation

- The default database is SQLite at `./data/i18n.db`; containers may set `I18N_DATABASE__PATH=/data/i18n.db`.
- `database.driver` is exactly `sqlite` or `postgres`. PostgreSQL requires a DSN or DSN file; SQLite and PostgreSQL-specific settings are rejected when inapplicable.
- Unknown YAML/environment keys, duplicate YAML keys, invalid durations, invalid sizes, unsafe permissions, and invalid enum values are fatal.
- Durations are unsigned integer seconds in machine configuration and API fixtures. Human YAML duration strings, if accepted, must have one unambiguous unit and are normalized before validation.
- `retention.idempotencySeconds >= retention.jobResultSeconds` is mandatory. Equal values are valid. Receipt validity is fixed at 900 seconds and is not configurable.
- Validate all rate, concurrency, timeout, temporary-storage, backup, and encryption settings as a complete cross-field configuration before opening listeners or running migrations.
- Print the effective configuration once at startup in structured JSON with secrets replaced by `"[REDACTED]"`. Redact DSNs, passwords, tokens, API keys, OIDC/Google credentials, encryption identities, audit HMAC keys, and secret-file contents. Do not log translation values.

### CLI profiles

`i18nctl` uses a separate file, defaulting to `~/.config/i18nctl/profiles.yaml`; `I18NCTL_CONFIG_FILE` may override it. Named profiles contain non-secret endpoint/profile metadata. Tokens and API-key secrets come from the OS keyring, a profile-specific `0600` file, or an environment variable. The CLI refuses group/other-accessible secret files and never requires secrets as command-line arguments.

## Consequences

- A small default works locally, while deployment configuration is explicit and reviewable.
- Cross-field retention and overload validation belongs in one reusable config package for server tests and operator tooling.
- Redaction is tested against the effective serialized output, not only individual log statements.

## Verification required later

Table-driven tests must cover every precedence layer, unknown keys, both secret-file forms, invalid retention ordering (including acceptance of equality), longer-than-former-ceiling retention acceptance, both database selections, file permissions, CLI profile isolation, and recursive secret redaction. These tests are not replaced by the contract-fixture validator.

## Canonical environment aliases and retention amendment

ADR 0018 is the normative source for `I18N_HTTP__ADDR`, `I18N_DATABASE__DSN`, their deprecated aliases, and the reserved `I18N_CONFORMANCE_`/`I18N_DATASET_` partitions. Strict loaders must implement alias-conflict handling before rejecting unknown variables; the older single-underscore examples in this ADR are not permission to accept colliding names silently. ADR 0019 withdraws every retention maximum: only documented minimums and `idempotencySeconds >= jobResultSeconds` remain unless the governing specification is amended.
