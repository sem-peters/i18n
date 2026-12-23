# ADR-0024: P1-001 Contract Fixture Amendment Ratification

## Status: Accepted (coordinator ratification)
## Date: 2026-12-22

## Context
P1-001 implementation correctly enforces SEC-003 explicit opt-in for non-loopback HTTP mode.
The existing contract fixture `environment-aliases-v1.json` had three cases using `:8080`
without explicit mode, which is now correctly rejected. The implementer amended the fixture
to add `I18N_HTTP__MODE=non-loopback-http` to those cases.

## Decision
The amendment is ratified. The fixture's `productionCanonical` registry must also include
`I18N_HTTP__MODE → http.mode` so all three consumers (Go unit test, Go conformance suite,
Perl contract validator) agree.

## Rationale
SEC-003 requires explicit opt-in for non-loopback plain HTTP. The original fixture cases
encoded behavior that the spec prohibits. The amendment preserves the alias semantics
under test while aligning with the spec.

## Consequences
- `make test-contract` must pass
- A new fixture case should be added asserting non-loopback-without-mode → invalid_configuration

## Implementation notes (recorded at ratification)
- `productionCanonical` registers `I18N_HTTP__MODE → http.mode`; the three amended cases
  also list `http.mode` in `expected.effective` so the Perl contract model, the Go unit
  fixture runner, and the Go conformance suite compare the same effective map.
- The new `non-loopback-without-mode-rejected` case asserts `invalid_configuration`;
  `docs/contract/tests/validate-contract.pl` models the same SEC-003 rule
  (`model_loopback_addr` + the mode check in `environment_alias_actual`).
- Pre-existing metadata drift fixed in the same amendment: `I18N_DATABASE__DSN_FILE` maps
  to `database.dsnFile` (lowerCamelCase per ADR-0003), and `I18N_CONFIG_FILE` moved from
  `productionCanonical` to a new `productionSelectors` map because it selects the YAML
  file during load and is not an effective configuration key; the Perl model skips
  declared selectors.
- `docs/adr/0004-default-stack-and-versions.md` marks `go.yaml.in/yaml/v3 v3.0.6` as
  adopted in `go.mod` (P1-001).
