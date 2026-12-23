# P0-005 dataset verification

Date: 2026-12-22  
Ownership: `benchmark/dataset/**` only. No ADR, API, root, script, adapter, command, or internal-storage file was edited.

## Final status

The dataset compiles and all owned tests pass with the final atomic profile:

- `profileVersion`: **2026-12-22**
- Profile SHA-256: **1c7624f513613b07bf3ee47b6d4e533e4eed15461b237d5809e50ee1bb1e0b34**
- Normative first-1000 operation-order SHA-256: **2a6603c448f0b9da4b647c41bd4998b421f2f862b13607fb4ead90d913da9cfc**

Dataset shape, seed, locales, key/value derivation, distributions, and performance targets are unchanged. No fingerprints or results were averaged.

**Product-schema acceptance remains blocked.** The production reviewed RFC 8785/CJSONv1 codec and product snapshot read-view adapter are pending. Benchmark-owned deterministic JSON is not CJSONv1. Reference `Valid` still requires truthful product schema, codec, and actual read-view evidence; no canonical compliance or P0-005 acceptance is claimed.

## Old/new identity and stability evidence

| Identity | Before final profile migration | After final profile migration | Meaning |
|---|---|---|---|
| Profile version | 2026-12-21 | **2026-12-22** | Offered-load metadata revision |
| Profile metadata SHA-256 | `e027147929c744f4ed3dca14f91d3b10fe654ad146cf9ca9c8537369b8603677` | **`1c7624f513613b07bf3ee47b6d4e533e4eed15461b237d5809e50ee1bb1e0b34`** | Hash of the complete profile artifact |
| Operation-order SHA-256 | Not pinned in the previous increment | **`2a6603c448f0b9da4b647c41bd4998b421f2f862b13607fb4ead90d913da9cfc`** | Hash of the normative first-1000 serialization |
| Profile-bound content fingerprint | `681219a19dd7ebd80dc804b4cadc573743b90b6132b18752fd292a71fa46882f` | **`70b724a328867363c9a8f1c4e0452ad815ef8225fb4a3b09231c30bd037005d4`** | Existing fingerprint domain, which includes profile identity |
| Record-only fingerprint | `587ed58f88c09ddbc1b8f1dca4667b54b044afc4d1c535bd0469df7f0a0295ea` | **`587ed58f88c09ddbc1b8f1dca4667b54b044afc4d1c535bd0469df7f0a0295ea`** | Additive fingerprint excluding profile/offered-load metadata; unchanged |
| Value histogram SHA-256 | `50a7b3a21ecc056cedaa6a4391650af879a753d8b7597fc51e125bf209e9f414` | **`50a7b3a21ecc056cedaa6a4391650af879a753d8b7597fc51e125bf209e9f414`** | Byte-identical histogram JSON |
| Key histogram SHA-256 | `06dbbe5fdee36cf5e7ccd1671b20c6c20648b2e2b79161913e0ba13b093b8389` | **`06dbbe5fdee36cf5e7ccd1671b20c6c20648b2e2b79161913e0ba13b093b8389`** | Byte-identical histogram JSON |
| Evidence JSON SHA-256 | `df2864cd4d4d372b4193625cac3bf59daf19c7cc8e76fe5b15926693036fd6cf` | **`cc095115a98f550a953a203c3103feb79c6f80f44705855f27cecad63bc9a526`** | Different because fingerprint metadata changed; histograms did not |

The earlier pre-record-fingerprint evidence hash `d1a66f12fde8a76547119a246c1caecc95ca1d806e86b6d16683786942bae342` is historical and not directly comparable with the newer evidence schema, which adds `record_fingerprint`.

### Why the content fingerprint changed but the dataset did not

`ContentFingerprint` retains its existing domain, including generator/profile identity and every record. Updating `ProfileVersion` and `ProfileSHA256` therefore changes it even when record bytes are identical.

`RecordFingerprint` is the additive record-only fingerprint introduced for this migration. Its domain excludes profile revision dates, profile artifact hashes, and offered-load operation ordering. It covers the generator schema, complete seed, shape, ordered locales and mappings, alphabets, initial revision, normative length descriptors, and every record's presence, application, environment, namespace, key, locale, revision, and value.

The before/after structural comparison reported:

- `record fingerprints` identical: **true**
- `values identical`: **true**
- `keys identical`: **true**

This is direct record-level stability evidence, not an average or an inference from similar summary statistics.

## Final full 20-million-value validation

Final command:

```bash
I18N_DATASET_FULL_VALIDATION=1 \
I18N_DATASET_EVIDENCE_OUTPUT=/tmp/opencode/dataset-final-evidence.json \
GOFLAGS=-mod=readonly \
PATH=/tmp/opencode/go-toolchain/go/bin:$PATH \
  go test -count=1 -run '^TestPERF001_ReferenceValidationOptIn$' -v ./benchmark/dataset
```

Result: **PASS** in 20.609 seconds.

- 20,000,000 present, non-empty values with revision `"1"`.
- 100 application-environment scopes of 200,000 values and 10,000 keys.
- 5,000 namespace scopes of 4,000 values and 200 keys.
- 250,000 logical and unique keys.
- Zero missing, empty, invalid-key, bad-suffix, duplicate, unstable, invalid-UTF-8, or invalid-revision findings.
- Final profile-bound content fingerprint: `70b724a328867363c9a8f1c4e0452ad815ef8225fb4a3b09231c30bd037005d4`.
- Stable record-only fingerprint: `587ed58f88c09ddbc1b8f1dca4667b54b044afc4d1c535bd0469df7f0a0295ea`.
- Final evidence JSON: `/tmp/opencode/dataset-final-evidence.json`.
- Final evidence JSON SHA-256: `cc095115a98f550a953a203c3103feb79c6f80f44705855f27cecad63bc9a526`.

The baseline full run used `/tmp/opencode/dataset-pre-final-evidence.json` and passed in 19.870 seconds. An intermediate migration run failed only because the test still pinned the old profile-bound content fingerprint. After updating that pin, the final run passed with no failures.

### Unchanged actual length summaries

| Measure | Min | Max | Mean | P50 | P95 | P99 |
|---|---:|---:|---:|---:|---:|---:|
| Value bytes | 32 | 1023 | 84.26279609999871 | 55 | 238 | 494 |
| Key characters | 8 | 96 | 16.720895999999943 | 13 | 46 | 75 |

Unchanged exact observed range counts:

- Values: 32–63 = 13,749,558; 64–127 = 3,905,844; 128–255 = 1,563,327; 256–511 = 624,139; 512–1023 = 157,132.
- Keys: 8–15 = 191,032; 16–31 = 39,181; 32–63 = 15,882; 64–96 = 3,905.

The required `digestByte % 100` algorithm is unchanged. Its residue multiplicity over 0–255 explains why observed probabilities differ from nominal `SharePercent` labels; no rejection sampling or alternate distribution was introduced.

## Operation-order and arithmetic compatibility

`TestCrossArtifactOperationOrderAndArithmetic` independently serializes the normative first 1,000 requests as UTF-8 lines:

```text
globalRequestOrdinal,subject,operation\n
```

Verified directly against the final profile:

- 1,000 lines and 28,430 bytes.
- SHA-256 `2a6603c448f0b9da4b647c41bd4998b421f2f862b13607fb4ead90d913da9cfc`.
- First line `0,0,canonicalNamespaceRead`.
- Line 950 `950,0,metadataRead`.
- Line 999 `999,9,singleValueWrite`.
- Every subject receives 95 namespace reads, 4 metadata reads, and 1 write per superblock.
- Every superblock totals 950 namespace reads, 40 metadata reads, and 10 writes.

The profile's corrected 3,600-superblock arithmetic is also checked:

- Overall: 3,420,000 namespace reads, 144,000 metadata reads, 36,000 writes; 3,600,000 requests total.
- Per subject: 342,000 namespace reads, 14,400 metadata reads, 3,600 writes; 360,000 requests total.

This is compatibility evidence only. It does not claim that a runner implemented or executed the offered load.

## Golden and cross-artifact coverage

The owned tests now verify:

- Independent literal key/value vectors for every normative length bucket, including exact digest inputs, digest bytes, and output bytes.
- Actual min/max/mean/P50/P95/P99 and nearest-rank edge cases.
- Final profile version/hash, shape, naming, locale order, generator identity, alphabets, and distributions against `docs/contract/benchmark-profile-v1.json` read-only.
- Operation-order serialization/digest and corrected arithmetic against the same artifact.
- Every benchmark locale/display name/Google mapping against `docs/contract/language-catalog-v1.json` read-only, including `nb -> no` and the unchanged catalog version 2026-12-21.
- Full string `Seed`/`SeedHex` on `Manifest` and `ValidationSummary`.
- Explicit non-CJSONv1 labels in benchmark JSON.
- Stable record fingerprint and byte-identical before/after histograms across the profile-only amendment.

Current language catalog SHA-256 remains `94d8f1fa9444f73525341ee36821a7109513dc36632b59cdadc8d785ce4bdf7f`.

## Final exported API and consumer notes

Existing seed/profile APIs remain:

- `Config.Seed`, `NewGenerator`, `Generate`, `Validate`, and `Generator.Seed()` use the complete string seed.
- `Manifest` and `ValidationSummary` expose string `Seed` and `SeedHex` fields.
- `SeedHex` is `0x` plus hex of the complete UTF-8 seed, not the former numeric seed.
- `ProfileMetadata.ProfileVersion` is now `2026-12-22`; `Manifest.ProfileSHA256` is the final hash above.

Additive migration API:

```go
func (g *Generator) RecordFingerprint(ctx context.Context) (string, error)

// Manifest / ValidationSummary:
RecordFingerprint string `json:"record_fingerprint,omitempty"`
```

`ContentFingerprint` behavior is unchanged. `RecordFingerprint` is additive and record-only. The operation-order digest is pinned in compatibility tests and this report; no runner API or operation scheduler was changed by the dataset package.

Consumer requirements:

- Adapter/command owners should carry `ProfileVersion=2026-12-22` and the final profile hash in raw metadata.
- Runner owners must independently implement and prove the normative superblock/order/ordinals; the operation digest alone is not an allocation rule.
- Use `ValidateBenchmarkNamespaceReadView` only for non-product smoke content. Reference acceptance requires the options API and truthful `ProductCJSONv1ReadViewEvidence`.
- Older numeric-seed/SplitMix artifacts and earlier profile-bound fingerprints are historical, not alternative valid results.

## Final compile, test, race, vet, and lint evidence

```bash
GOFLAGS=-mod=readonly go test -count=1 ./benchmark/dataset
GOFLAGS=-mod=readonly go test -race -count=1 ./benchmark/dataset
GOFLAGS=-mod=readonly go vet ./benchmark/dataset
.tmp/tools/golangci-lint run --config .github/golangci.yml ./benchmark/dataset/...
GOFLAGS=-mod=readonly go test -count=1 \
  -run '^(TestCrossArtifactBenchmarkProfileCompatibility|TestCrossArtifactOperationOrderAndArithmetic|TestCrossArtifactLanguageCatalogCompatibility|TestADR0015IndependentValueGoldenVectors|TestADR0015IndependentKeyGoldenVectors)$' \
  ./benchmark/dataset
```

Results:

- Dataset tests: **PASS**.
- Dataset race tests: **PASS** (1.698s).
- Dataset vet: **PASS**, no output.
- Targeted golangci: **0 issues**.
- Final cross-artifact, operation-order, catalog, and independent vector tests: **PASS**.
- Full 20-million-value validation: **PASS** (20.609s).

## Remaining blockers

1. Production reviewed RFC 8785/CJSONv1 codec and product snapshot read-view adapter are required before reference `Valid` can become true.
2. Runner/adapter owners must implement and execute the final superblock and operation ordinals, then publish actual attempted/completed coverage separately.
3. Real storage/server/backends, kernel-final-byte timing, and performance acceptance remain outside this dataset-only evidence.
4. Any future profile artifact change requires a new reviewed compatibility migration and fresh metadata/goldens; the cross-artifact tests intentionally block silent drift.
