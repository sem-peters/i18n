# ADR 0007: Canonical custom locale-tag grammar

- **Status:** Decided for the v1 contract baseline; domain validation tests are pending.
- **Date:** 2026-12-21
- **Requirements:** DOM-004, TR-002, TR-003, API-006; specification section 14 item 2

## Context

Locale tags become canonical JSON object names and provider-mapping keys. Accepting arbitrary case, underscores, or normalization would make two textual representations ambiguous and could change payload hashes.

## Decision

V1 accepts the following canonical, ASCII-only BCP-47 subset for application locale identifiers. It is deliberately smaller than all of BCP 47.

```abnf
locale     = private-use / core
core       = language [script] [region] *variant [private-use]
language   = 2*3LOWER                 ; except "und"
script     = UPPER 3LOWER
region     = 2UPPER / 3DIGIT
variant    = 5*8LOWERALNUM / DIGIT 3LOWERALNUM
private-use = "x" 1*("-" 1*8LOWERALNUM)
LOWERALNUM = lowercase ASCII letter / DIGIT
```

General BCP-47 extensions (for example `en-u-ca-gregory`), grandfathered tags, four-to-eight-letter primary language subtags, and the undefined tag `und` are rejected in v1. Private-use-only tags such as `x-acme` are valid. A private-use sequence may follow a core tag, as in `en-x-acme`.

The base regular expression is:

```regex
^(?:[a-z]{2,3}(?:-[A-Z][a-z]{3})?(?:-(?:[A-Z]{2}|[0-9]{3}))?(?:-(?:[a-z0-9]{5,8}|[0-9][a-z0-9]{3}))*(?:-x(?:-[a-z0-9]{1,8})+)?|x(?:-[a-z0-9]{1,8})+)$
```

Apply all of these additional rules:

1. Total length is 2–95 ASCII characters.
2. Case must already be canonical: language, variants, and private-use lowercase; script Titlecase; region uppercase. Reject rather than normalize noncanonical case.
3. Variant subtags must be unique within the tag.
4. `_`, whitespace, empty subtags, non-ASCII characters, duplicate variants, `und`, and general extension singleton subtags are invalid.
5. Valid examples include `en`, `fil`, `pt-BR`, `es-419`, `zh-Hant`, `sr-Latn`, `de-CH-1901`, `en-x-acme`, and `x-acme`.
6. Invalid examples include `EN`, `en_us`, `und`, `en-U-latn`, `en-u-ca-gregory`, `en-abcde-abcde`, and `x-`.

A custom tag exactly equal to a predefined catalog locale is rejected with `locale_use_catalog_entry`; clients must add the catalog entry instead. ADR 0019, as controlling handoff, requires the API-contract owner to register that error at HTTP 400 and to keep all custom mappings null; ADR 0017 is non-normative background. Other custom tags are allowed but always have `googleTranslateCode: null`, `autoTranslationSupported: false`, and a visible warning. Do not infer a Google mapping by stripping region/script/private-use subtags.

Locale identifiers are immutable after addition to an application. Display names are mutable. Application locale order is explicit and changes only display/export order plus the application structure revision as required by DOM-004/DOM-011.

## Consequences

- Canonical JSON object keys have one accepted spelling, so locale maps hash deterministically.
- Some valid BCP-47 tags outside the subset require a future grammar ADR; they are not silently accepted and rewritten.
- Custom locales remain fully usable for manual translation and export.

## Verification required later

Test every ABNF branch, length boundaries 2/95/96, canonical case, duplicate variants, private-use forms, catalog collisions, provider warning/skip behavior, canonical hashing, and application ordering/revision effects on both storage backends.
