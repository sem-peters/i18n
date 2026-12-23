# ADR 0006: Slug grammar and stable resource naming

- **Status:** Decided for the v1 contract baseline; domain validation tests are pending.
- **Date:** 2026-12-21
- **Requirements:** DOM-002, DOM-007, API-001; specification section 14 item 2

## Context

Application, environment, and namespace slugs appear in URLs, CLI commands, permission references, logs, and canonical hashes. An unspecified grammar would create routing and cross-client incompatibilities.

## Decision

### Slugs

All application, environment, and namespace slugs use the same grammar:

The normative validation rule is:

```regex
^[a-z0-9]+(?:-[a-z0-9]+)*$
```

with **1–32 ASCII characters inclusive**. Thus:

- Only lowercase ASCII letters, digits, and single separating hyphens are allowed.
- A slug must start and end with a letter or digit.
- Consecutive hyphens, leading/trailing hyphens, underscores, dots, spaces, non-ASCII characters, and percent-encoded separators are invalid.
- Examples of valid slugs: `a`, `app1`, `my-app`, `env-2026-12`.
- Examples of invalid slugs: ``, `-app`, `app-`, `my--app`, `MyApp`, `my_app`, `café`, `a/b`.

Do not trim, case-fold, Unicode-normalize, or silently rewrite a requested slug. Validation occurs before canonical hashing and persistence. Slugs are immutable in v1; display names are separate mutable data.

Uniqueness remains as specified: application slugs are instance-unique; environment and namespace slugs are unique within their application. The same environment and namespace text may therefore exist in different applications. No additional reserved-word list is imposed because route templates have fixed literal segments and path parameters occupy distinct positions.

### Translation keys

Translation keys are not slugs. Their approved grammar remains exactly:

```regex
^[A-Za-z0-9](?:[A-Za-z0-9_.-]{0,253}[A-Za-z0-9])?$
```

with 1–255 characters, case-sensitive and without trimming or normalization. In particular, dots are literal key characters, not a nested-object instruction.

### Canonical and URL representation

Slugs and locale tags are JSON strings and decoded path-parameter values in canonical request hashes. Translation keys use the same decoded value. Reject malformed percent encoding and encoded `/`, `\\`, NUL, or control characters before routing. Do not hash alternative raw percent-encodings of the same decoded target.

The machine-readable pattern is in `docs/contract/schemas/common-v1.schema.json` under `$defs.slug` and `$defs.translationKey`.

## Consequences

- Existing user-friendly names that do not match must be rejected with a field-specific structured error rather than transformed.
- Canonical hashes are stable across clients because equivalent URL encoding does not change the decoded target.
- A future grammar expansion requires a new ADR and compatibility analysis; narrowing is forbidden for existing resources.

## Verification required later

Boundary tests at lengths 1, 32, and 33; every allowed punctuation position; case and Unicode rejection; immutability; scope-specific uniqueness; URL/CLI round trips; canonical-hash equivalence; and the independent translation-key boundaries from DOM-007.
