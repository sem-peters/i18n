// Package dataset provides the reproducible, benchmark-owned reference data
// used by the i18n performance harness.
//
// # Normative profile and reproducibility
//
// ReferenceShape is the fixed PERF-001 shape: 25 applications, 4 environments,
// 50 namespaces, 200 keys per namespace, and 20 locales. It contains
// 20,000,000 present, non-empty values, 200,000 per application-environment,
// and 4,000 per namespace fetch. SmokeShape is a small prefix of the same
// catalogs. Generator is immutable after New and safe for concurrent readers.
//
// GeneratorSchemaVersion and DefaultSeed identify the current contract. The
// complete seed is the string "i18n-reference-v1|2026-12-21|0x5eedc0de".
// SeedHex is an additive compatibility encoding of that complete UTF-8 string,
// not the former numeric seed. ProfileMetadata (currently profileVersion
// 2026-12-22), ProfileSource, ProfileSHA256, LanguageCatalogSource, and
// LanguageCatalogSHA256 bind manifests to the normative JSON artifacts.
// Offered-load operation-order metadata is compatibility-checked independently
// and is not a dataset derivation input. ADR-0015 and benchmark-profile-v1.json
// define the exact coordinate-string SHA-256 algorithms; SplitMix64 and weighted
// custom distributions are not used.
//
// Applications are app00..app24, environments are development, staging, qa,
// production, namespaces are ns000..ns049, and locales preserve the normative
// order en, de, fr, es, it, pt-BR, nl, pl, sv, da, fi, nb, cs, tr, ar, he, hi,
// ja, ko, zh-CN. LocaleMappings also publish display names and exact Google
// mappings, including nb to no. Every value has revision "1".
//
// # Streaming and random access
//
// Stream emits records in application, namespace, environment, key-index, and
// locale-index order. It retains only the current record, so a Sink that does
// not retain records needs bounded memory. ForEach provides a callback-based
// alternative. Namespace and Environment return random-access views without a
// full dataset scan. Cancellation is cooperative and cannot interrupt a Sink
// or Writer that is itself blocked.
//
// # Benchmark-owned JSON, not CJSONv1
//
// WriteJSON emits deterministic, compact, uncompressed benchmark JSON with no
// trailing newline. NamespaceJSONSchemaVersion and EnvironmentJSONSchemaVersion
// are independent of the product API. Locales preserve profile order, keys are
// sorted literally, and records carry presence, revision, and exact value.
// BenchmarkJSONFormat and BenchmarkJSONCompliance explicitly state that this
// is not CJSONv1 or product canonical JSON.
//
// ValidateNamespaceReadView is fail-closed for reference acceptance.
// ValidateBenchmarkNamespaceReadView validates only non-product smoke content.
// ValidateNamespaceReadViewWithOptions separates ContentValid from
// ReferenceAcceptanceValid and requires product schema, reviewed codec, and
// actual read-view evidence before Valid can be true. The production CJSONv1
// codec remains an acceptance blocker until that evidence exists.
//
// # Fingerprints, distributions, and validation
//
// ContentFingerprint is lowercase hexadecimal SHA-256 over the versioned
// generator/profile identity and every record in Stream order, including
// revision. RecordFingerprint is the additive record-only fingerprint: it
// excludes profile revision dates, profile artifact hashes, and offered-load
// operation ordering so record stability can be proven across metadata-only
// amendments. Validate reports both fingerprints, scope counts,
// presence/revision evidence, exact length histograms, min/max/mean, and
// nearest-rank P50/P95/P99. Histogram percentiles use rank ceil(p*N), never
// averaging.
//
// The profile's digest-byte modulo algorithm is implemented exactly. In
// particular, byte%100 has residue multiplicity over 0..255, so observed bucket
// probabilities need not equal the nominal SharePercent labels. Validation
// publishes actual counts and probabilities rather than hiding that distinction
// or changing the approved algorithm.
package dataset
