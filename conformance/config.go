// Package conformance runs one domain-independent suite against isolated
// SQLite databases and PostgreSQL schemas. PostgreSQL is opt-in through a real
// DSN; an unavailable optional backend is reported as a skip, never a pass.
package conformance

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/sempeters/i18n/internal/storage"
)

const (
	EnvBackends = "I18N_CONFORMANCE_BACKENDS"

	// EnvConformancePostgresDSN is the canonical harness DSN variable
	// (ADR-0018 section 2.2). The names below are deprecated aliases accepted
	// under the ADR-0018 alias-conflict rule.
	EnvConformancePostgresDSN = "I18N_CONFORMANCE_POSTGRES_DSN"
	EnvPostgresDSN            = "I18N_POSTGRES_DSN"
	EnvPostgresURL            = "I18N_POSTGRES_URL"
	EnvLegacyPostgres         = "POSTGRES_DSN"

	// EnvConformanceRequirePostgres is the canonical require flag;
	// EnvRequirePostgres is its deprecated alias.
	EnvConformanceRequirePostgres = "I18N_CONFORMANCE_REQUIRE_POSTGRES"
	EnvRequirePostgres            = "I18N_REQUIRE_POSTGRES"

	// Suite selector, summary file, and go binary pairs follow the same
	// ADR-0018 section 2.2 rule: the canonical name wins, a deprecated alias
	// is accepted only for an identical value (with a warning), and differing
	// values are an environment_alias_conflict.
	EnvConformanceSuite       = "I18N_CONFORMANCE_SUITE"
	EnvSuiteSelector          = "I18N_SUITE_SELECTOR"
	EnvConformanceSummaryFile = "I18N_CONFORMANCE_SUMMARY_FILE"
	EnvSummaryFile            = "I18N_SUMMARY_FILE"
	EnvConformanceGoBinary    = "I18N_CONFORMANCE_GO_BINARY"
	EnvGo                     = "I18N_GO"
)

// postgresDSNEnvironment lists the DSN variable names in resolution order:
// canonical name first, then deprecated aliases.
var postgresDSNEnvironment = []string{
	EnvConformancePostgresDSN,
	EnvPostgresDSN,
	EnvPostgresURL,
	EnvLegacyPostgres,
}

// requirePostgresEnvironment lists the require-flag names in resolution order.
var requirePostgresEnvironment = []string{
	EnvConformanceRequirePostgres,
	EnvRequirePostgres,
}

// suiteSelectorEnvironment lists the suite selector names in resolution order.
var suiteSelectorEnvironment = []string{EnvConformanceSuite, EnvSuiteSelector}

// summaryFileEnvironment lists the summary file names in resolution order.
var summaryFileEnvironment = []string{EnvConformanceSummaryFile, EnvSummaryFile}

// goBinaryEnvironment lists the go binary names in resolution order.
var goBinaryEnvironment = []string{EnvConformanceGoBinary, EnvGo}

// Warning records a non-secret harness configuration diagnostic. It never
// contains credential material.
type Warning struct {
	Code      string
	Canonical string
	Alias     string
}

// Resolution identifies the selected harness variable value and source
// without publishing the value in diagnostics.
type Resolution struct {
	Value    string
	Source   string
	Warnings []Warning
}

// ConfigError is a safe, machine-readable harness configuration failure. The
// message never echoes DSN or credential values.
type ConfigError struct {
	Code    string
	Message string
}

func (e *ConfigError) Error() string { return e.Message }

// resolveAliasSet applies the ADR-0018 section 2.2 alias rule to an ordered
// name list (canonical first, then deprecated aliases), mirroring
// benchmark/backendsmoke.ResolvePostgresDSN: the first set, non-empty value
// wins; any later set, non-empty value must be identical to the selected one,
// otherwise the resolution fails with an environment_alias_conflict
// ConfigError (values are never echoed). Alias use produces
// deprecated_environment_alias warnings. Empty values are treated as unset,
// which matches the production config loader (a deviation from backendsmoke,
// which treats a present-but-empty variable as a selected value).
func resolveAliasSet(lookup func(string) (string, bool), names []string, canonical string) (Resolution, error) {
	var resolution Resolution
	selected, selectedName := "", ""
	for _, name := range names {
		raw, present := lookup(name)
		if !present {
			continue
		}
		value := strings.TrimSpace(raw)
		if value == "" {
			continue
		}
		if selectedName == "" {
			selected, selectedName = value, name
			resolution.Source = name
			continue
		}
		if value != selected {
			return Resolution{}, &ConfigError{
				Code:    "environment_alias_conflict",
				Message: fmt.Sprintf("environment_alias_conflict: %s and %s have differing values; values are not echoed", selectedName, name),
			}
		}
		resolution.Warnings = append(resolution.Warnings, Warning{Code: "deprecated_environment_alias", Canonical: canonical, Alias: name})
	}
	if selectedName != "" && selectedName != canonical {
		resolution.Warnings = append([]Warning{{Code: "deprecated_environment_alias", Canonical: canonical, Alias: selectedName}}, resolution.Warnings...)
	}
	resolution.Value = selected
	return resolution, nil
}

// ResolvePostgreSQLDSN resolves the harness DSN variables (canonical
// I18N_CONFORMANCE_POSTGRES_DSN, then the deprecated aliases I18N_POSTGRES_DSN,
// I18N_POSTGRES_URL, and POSTGRES_DSN) under the ADR-0018 alias rule. A missing
// DSN is NOT an error here; optionality is decided by the require flag and the
// suite runner.
func ResolvePostgreSQLDSN(lookup func(string) (string, bool)) (Resolution, error) {
	return resolveAliasSet(lookup, postgresDSNEnvironment, EnvConformancePostgresDSN)
}

// ResolveSuiteSelector resolves the suite selector (canonical
// I18N_CONFORMANCE_SUITE, deprecated alias I18N_SUITE_SELECTOR).
func ResolveSuiteSelector(lookup func(string) (string, bool)) (Resolution, error) {
	return resolveAliasSet(lookup, suiteSelectorEnvironment, EnvConformanceSuite)
}

// ResolveSummaryFile resolves the summary file path (canonical
// I18N_CONFORMANCE_SUMMARY_FILE, deprecated alias I18N_SUMMARY_FILE).
func ResolveSummaryFile(lookup func(string) (string, bool)) (Resolution, error) {
	return resolveAliasSet(lookup, summaryFileEnvironment, EnvConformanceSummaryFile)
}

// ResolveGoBinary resolves the go binary used to spawn verification legs
// (canonical I18N_CONFORMANCE_GO_BINARY, deprecated alias I18N_GO).
func ResolveGoBinary(lookup func(string) (string, bool)) (Resolution, error) {
	return resolveAliasSet(lookup, goBinaryEnvironment, EnvConformanceGoBinary)
}

// ResolveRequirePostgres resolves the require-PostgreSQL flag under the same
// canonical-first alias rule. An unset or empty flag resolves to false. The
// selected value must parse with strconv.ParseBool; a parse failure is an
// invalid_value ConfigError.
func ResolveRequirePostgres(lookup func(string) (string, bool)) (bool, []Warning, error) {
	resolution, err := resolveAliasSet(lookup, requirePostgresEnvironment, EnvConformanceRequirePostgres)
	if err != nil {
		return false, nil, err
	}
	if resolution.Value == "" {
		return false, resolution.Warnings, nil
	}
	parsed, err := strconv.ParseBool(resolution.Value)
	if err != nil {
		return false, nil, &ConfigError{
			Code:    "invalid_value",
			Message: fmt.Sprintf("invalid_value: %s must be a boolean: %v", resolution.Source, err),
		}
	}
	return parsed, resolution.Warnings, nil
}

// WriteWarnings emits resolver warnings to w in a stable, non-secret format.
// Write failures are joined and returned so callers can fail closed.
func WriteWarnings(w io.Writer, warnings []Warning) error {
	var result error
	for _, warning := range warnings {
		if _, err := fmt.Fprintf(w, "conformance warning: %s: %s is deprecated; use %s\n", warning.Code, warning.Alias, warning.Canonical); err != nil {
			result = errors.Join(result, fmt.Errorf("write warning: %w", err))
		}
	}
	return result
}

// BackendConfig is one backend leg of a suite. Required turns an unavailable
// PostgreSQL leg into a failure; it is intended for CI certification.
type BackendConfig struct {
	Backend  storage.Backend
	DSN      string
	Required bool
}

// BackendConfigsFromEnv reads I18N_CONFORMANCE_BACKENDS (default
// "sqlite,postgres"). PostgreSQL DSN resolution applies the ADR-0018 alias
// rule via ResolvePostgreSQLDSN: canonical I18N_CONFORMANCE_POSTGRES_DSN
// first, then the deprecated aliases I18N_POSTGRES_DSN, I18N_POSTGRES_URL,
// and POSTGRES_DSN; differing set values are an environment_alias_conflict
// error. The require flag resolves via ResolveRequirePostgres and makes a
// missing PostgreSQL DSN fatal. A DSN that is supplied but broken is fatal
// with or without that setting. Deprecation warnings from both resolutions
// are surfaced on stderr.
func BackendConfigsFromEnv() ([]BackendConfig, error) {
	backendList := strings.TrimSpace(os.Getenv(EnvBackends))
	if backendList == "" {
		backendList = "sqlite,postgres"
	}
	required, requireWarnings, err := ResolveRequirePostgres(os.LookupEnv)
	if err != nil {
		return nil, err
	}
	resolution, err := ResolvePostgreSQLDSN(os.LookupEnv)
	if err != nil {
		return nil, err
	}
	if err := WriteWarnings(os.Stderr, append(requireWarnings, resolution.Warnings...)); err != nil {
		return nil, fmt.Errorf("write configuration warnings: %w", err)
	}
	dsn := resolution.Value
	seen := make(map[storage.Backend]bool)
	var configs []BackendConfig
	for _, item := range strings.Split(backendList, ",") {
		backend, err := storage.ParseBackend(item)
		if err != nil {
			return nil, err
		}
		if seen[backend] {
			return nil, fmt.Errorf("duplicate conformance backend %q", backend)
		}
		seen[backend] = true
		config := BackendConfig{Backend: backend, Required: required && backend == storage.BackendPostgreSQL}
		if backend == storage.BackendPostgreSQL {
			config.DSN = dsn
		}
		configs = append(configs, config)
	}
	if len(configs) == 0 {
		return nil, fmt.Errorf("%s selected no backends", EnvBackends)
	}
	return configs, nil
}
