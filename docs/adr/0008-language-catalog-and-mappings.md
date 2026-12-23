# ADR 0008: Versioned predefined language catalog and Google mappings

- **Status:** Decided for the v1 contract baseline; application-language primitives are pending.
- **Date:** 2026-12-21
- **Requirements:** DOM-004, TR-001, TR-002, TR-003; specification section 14 item 3

## Context

Applications need predictable predefined choices and deterministic auto-translation eligibility. Google publishes more codes than any small curated list, and its list can change independently of this application.

## Decision

1. The normative v1 catalog is `docs/contract/language-catalog-v1.json`, with `catalogVersion: "2026-12-21"` and `schemaVersion: 1`. It is an explicit curated subset of Google Cloud Translation's published Neural Machine Translation mappings, checked against [Google's language support table](https://cloud.google.com/translate/docs/languages) on 2026-12-21.
2. Each entry has exactly `locale`, `displayName`, and `googleTranslateCode`. `locale` is the stable application identifier; `googleTranslateCode` is sent to Google. The two may differ for an explicit alias, such as application locale `nb` mapping to Google `no`.
3. The catalog is not represented as exhaustive of Google. A Google-supported language absent from this file may be added as a custom application locale, but it remains unsupported for auto-translation until a reviewed catalog update adds an exact mapping.
4. Every catalog entry is eligible in principle as a source or target, subject to authorization, missing/empty source rules, target eligibility, and the configured Google model's actual capabilities. A provider rejection is reported and aborts the atomic apply; the local catalog never hides provider errors.
5. Custom locales and custom variants always have a null mapping and an auto-translation warning. Never derive a mapping by removing a region, script, or private-use subtag.
6. Adding, removing, or reordering catalog entries requires a catalog-version change and an ADR compatibility note. Removing an entry does not silently rewrite existing application locales. Existing applications retain their locale identifiers and immutable catalog-versioned mapping snapshot. ADR 0019, as controlling handoff, clarifies that clients cannot supply mappings: catalog rebase changes `providerConfigHash` and aborts bound TR-005 jobs but does not independently change DOM-011 structure/content revisions or export-structure hash. ADR 0017 is non-normative background.
7. The reference benchmark locale list is a separate ordered subset in `docs/contract/benchmark-profile-v1.json`; it does not redefine the general catalog.

## Consequences

- Behavior is reproducible offline and golden tests can cover the complete approved catalog.
- Operators see a warning instead of an implicit fallback for unmapped languages.
- Catalog updates are deliberate application changes, not unpredictable runtime behavior.

## Verification required later

Validate unique locales, unique entry shape, grammar, nonempty Google codes, aliases, and every benchmark locale against the machine-readable catalog. Test add/remove/reorder/source reassignment, custom warnings, mapping changes, provider source/target rejection, and structure-revision behavior on both databases.
