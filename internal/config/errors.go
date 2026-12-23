package config

import "fmt"

// Error codes are part of the operator contract: logs, tests, and tooling
// match on Code, never on message text. Codes and messages must never contain
// secret values (ADR-0003).
//
// Categories, applied consistently by Load and Validate alike:
//   - invalid_value: one value is malformed or outside its allowed set — bad
//     enum (driver, mode, TLS minimum version), malformed listen address,
//     non-numeric or overflowing numbers.
//   - invalid_configuration: individually well-formed values that are unsafe
//     or contradictory — non-positive timeouts and limits, below-minimum
//     retention, retention ordering, mode/address/TLS consistency,
//     backend-specific settings, pool and session cross-field rules, and
//     missing required companions (DSN, TLS certificate/key).
//   - The remaining codes identify specific loading failures (unknown keys or
//     variables, alias conflicts, mutually exclusive secret forms, unsafe
//     secret files, unreadable configuration files).
const (
	// CodeUnknownEnvironmentVariable marks an I18N_* variable the production
	// loader does not recognize (ADR-0018 section 2).
	CodeUnknownEnvironmentVariable = "unknown_environment_variable"
	// CodeEnvironmentAliasConflict marks differing values for a canonical
	// variable and its deprecated alias (ADR-0018 section 2).
	CodeEnvironmentAliasConflict = "environment_alias_conflict"
	// CodeUnknownConfigKey marks a YAML key outside the closed schema.
	CodeUnknownConfigKey = "unknown_config_key"
	// CodeDuplicateConfigKey marks a YAML key defined more than once.
	CodeDuplicateConfigKey = "duplicate_config_key"
	// CodeInvalidValue marks a value that fails type, range, or enum checks.
	CodeInvalidValue = "invalid_value"
	// CodeMutuallyExclusive marks a scalar and its secret-file form specified
	// together at the same precedence layer (ADR-0003).
	CodeMutuallyExclusive = "mutually_exclusive_values"
	// CodeSecretFile marks an unreadable or unsafe secret file reference.
	CodeSecretFile = "secret_file_error"
	// CodeConfigFile marks an unreadable or invalid configuration file.
	CodeConfigFile = "config_file_error"
	// CodeInvalidConfiguration marks a cross-field validation failure.
	CodeInvalidConfiguration = "invalid_configuration"
)

// Warning codes carried in Config.Warnings and the effective-config print.
// Warnings never contain secret values (ADR-0018 section 2).
const (
	// WarningDeprecatedEnvironmentAlias marks use of a deprecated environment
	// alias whose value was accepted under the ADR-0018 conflict rule.
	WarningDeprecatedEnvironmentAlias = "deprecated_environment_alias"
	// WarningDerivedDeploymentMode marks a deployment mode that was derived
	// from explicit operator input (listen address or TLS material) rather
	// than selected explicitly with http.mode.
	WarningDerivedDeploymentMode = "derived_deployment_mode"
	// WarningOverloadLimitAboveCeiling marks a P3-008 write limit
	// (overload.write.maxValues or overload.write.maxDecodedBytes) configured
	// above the DOM-013 normative ceiling. The service clamps the effective
	// limit to the ceiling, so the printed config value overstates what is
	// enforced — the warning makes the clamp visible to operators.
	WarningOverloadLimitAboveCeiling = "overload_limit_above_ceiling"
)

// Error is a configuration failure with a stable machine-readable code. Key
// identifies the dotted configuration key, environment variable, or file path
// involved; it is never a secret value.
type Error struct {
	Code string
	Key  string
	Err  error
}

func (e *Error) Error() string {
	if e.Key != "" {
		return fmt.Sprintf("%s: %s: %v", e.Code, e.Key, e.Err)
	}
	return fmt.Sprintf("%s: %v", e.Code, e.Err)
}

func (e *Error) Unwrap() error { return e.Err }

func newError(code, key, format string, args ...any) *Error {
	return &Error{Code: code, Key: key, Err: fmt.Errorf(format, args...)}
}
