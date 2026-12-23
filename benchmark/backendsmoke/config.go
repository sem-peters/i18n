// Package backendsmoke runs one small storage-mechanics fixture unchanged on
// real isolated SQLite and PostgreSQL targets. It is not a performance test.
package backendsmoke

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

const (
	Profile         = "storage-runner-mechanics-v1"
	AcceptanceScope = "storage-runner-mechanics-only"
	Suite           = "benchmark_smoke"

	EnvPostgresDSN      = "I18N_CONFORMANCE_POSTGRES_DSN"
	EnvPostgresDSNAlias = "I18N_POSTGRES_DSN"
	EnvPostgresURLAlias = "I18N_POSTGRES_URL"
	EnvLegacyPostgres   = "POSTGRES_DSN"
)

var postgresEnvironment = []string{EnvPostgresDSN, EnvPostgresDSNAlias, EnvPostgresURLAlias, EnvLegacyPostgres}

// Warning records non-secret configuration diagnostics.
type Warning struct {
	Code      string `json:"code"`
	Canonical string `json:"canonical"`
	Alias     string `json:"alias,omitempty"`
}

// Resolution identifies the selected DSN without publishing its value.
type Resolution struct {
	DSN      string
	Source   string
	Warnings []Warning
}

// ConfigError is a safe, machine-readable configuration failure.
type ConfigError struct {
	Code    string
	Message string
}

func (e *ConfigError) Error() string { return e.Message }

// ResolvePostgresDSN applies ADR-0018 alias conflict rules. Every explicitly
// present value participates; differing values fail instead of using order as
// a silent precedence rule. Identical deprecated aliases produce warnings.
func ResolvePostgresDSN(lookup func(string) (string, bool)) (Resolution, error) {
	var resolution Resolution
	selected := ""
	selectedName := ""
	for index, name := range postgresEnvironment {
		raw, present := lookup(name)
		if !present {
			continue
		}
		value := strings.TrimSpace(raw)
		if selectedName == "" {
			selected, selectedName = value, name
			resolution.Source = name
			continue
		}
		if value != selected {
			return Resolution{}, &ConfigError{Code: "environment_alias_conflict", Message: fmt.Sprintf("environment_alias_conflict: %s and %s have differing values", selectedName, name)}
		}
		if index > 0 && name != EnvPostgresDSN {
			resolution.Warnings = append(resolution.Warnings, Warning{Code: "deprecated_environment_alias", Canonical: EnvPostgresDSN, Alias: name})
		}
	}
	if selectedName == "" || selected == "" {
		return Resolution{}, &ConfigError{Code: "postgres_dsn_required", Message: "postgres_dsn_required: set I18N_CONFORMANCE_POSTGRES_DSN (deprecated aliases: I18N_POSTGRES_DSN, I18N_POSTGRES_URL, POSTGRES_DSN)"}
	}
	if selectedName != EnvPostgresDSN {
		resolution.Warnings = append([]Warning{{Code: "deprecated_environment_alias", Canonical: EnvPostgresDSN, Alias: selectedName}}, resolution.Warnings...)
	}
	resolution.DSN = selected
	return resolution, nil
}

var (
	postgresURLPattern = regexp.MustCompile(`(?i)postgres(?:ql)?://[^\s\"']+`)
	secretAssignment   = regexp.MustCompile(`(?i)\b(password|passwd|pwd|dsn|secret|token|user|username)=([^\s&]+)`)
)

// Redactor removes complete DSNs and credentials from errors and evidence.
type Redactor struct {
	replacements []string
}

func NewRedactor(dsn string) *Redactor {
	r := &Redactor{}
	seen := map[string]bool{}
	add := func(value string) {
		if value == "" || seen[value] {
			return
		}
		seen[value] = true
		r.replacements = append(r.replacements, value)
	}
	add(dsn)
	add(strings.TrimSpace(dsn))
	// Parse userinfo manually as well as with net/url so malformed DSNs cannot
	// leak credentials through parser diagnostics.
	if scheme := strings.Index(dsn, "://"); scheme >= 0 {
		remainder := dsn[scheme+3:]
		userinfo := ""
		if at := strings.Index(remainder, "@"); at >= 0 {
			userinfo = remainder[:at]
		} else if !strings.ContainsAny(remainder, "/?&") {
			userinfo = remainder
		}
		if userinfo != "" {
			add(userinfo)
			parts := strings.SplitN(userinfo, ":", 2)
			add(parts[0])
			if len(parts) == 2 {
				add(parts[1])
			}
		}
	}
	for _, match := range secretAssignment.FindAllStringSubmatch(dsn, -1) {
		add(match[2])
	}
	if parsed, err := url.Parse(dsn); err == nil {
		add(parsed.String())
		if parsed.User != nil {
			add(parsed.User.String())
			add(parsed.User.Username())
			if password, ok := parsed.User.Password(); ok {
				add(password)
			}
		}
	}
	return r
}

func (r *Redactor) Text(value string) string {
	if r != nil {
		for _, secret := range r.replacements {
			// Replacing a one-character username globally would corrupt unrelated
			// diagnostics. Complete URL userinfo is still removed by the regexp.
			if len(secret) > 1 {
				value = strings.ReplaceAll(value, secret, "[REDACTED]")
			}
		}
	}
	value = postgresURLPattern.ReplaceAllString(value, "[REDACTED_POSTGRES_DSN]")
	value = secretAssignment.ReplaceAllString(value, "$1=[REDACTED]")
	return value
}
