package config

import (
	"bytes"
	"errors"
	"io"
	"math"
	"os"
	"regexp"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// maxConfigFileBytes bounds configuration file reads. Secret files have their
// own stricter 64 KiB limit (see secret.go).
const maxConfigFileBytes = 1 << 20 // 1 MiB

// The yaml* shadow structs define the closed YAML schema. Every field is a
// pointer so "key absent" is distinguishable from "key set to its zero value",
// which is what makes the defaults < YAML < environment precedence exact.
// The decoder runs with KnownFields(true), so unknown keys are fatal, and the
// YAML library rejects duplicate mapping keys on its own.
//
// Numeric fields decode into *yaml.Node rather than a numeric type: validation
// then happens in applyYAML, where the configuration key and line number are
// known, so type errors name the exact key instead of surfacing a bare library
// message. All duration and count fields are unsigned integer seconds
// (ADR-0003); human duration strings are deliberately not accepted.
type yamlConfig struct {
	HTTP      *yamlHTTP      `yaml:"http"`
	Database  *yamlDatabase  `yaml:"database"`
	Auth      *yamlAuth      `yaml:"auth"`
	Retention *yamlRetention `yaml:"retention"`
	Provider  *yamlProvider  `yaml:"provider"`
	Secrets   *yamlSecrets   `yaml:"secrets"`
	Overload  *yamlOverload  `yaml:"overload"`
}

// yamlOverload is the closed overload YAML schema (P3-008, SEC-004, PERF-002).
type yamlOverload struct {
	Export            *yamlOverloadExport   `yaml:"export"`
	Write             *yamlOverloadWrite    `yaml:"write"`
	Snapshot          *yamlOverloadSnapshot `yaml:"snapshot"`
	RetryAfterSeconds yaml.Node             `yaml:"retryAfterSeconds"`
}

type yamlOverloadExport struct {
	MaxConcurrent       yaml.Node `yaml:"maxConcurrent"`
	PerSubjectPerSecond yaml.Node `yaml:"perSubjectPerSecond"`
	PerSubjectBurst     yaml.Node `yaml:"perSubjectBurst"`
	TimeoutSeconds      yaml.Node `yaml:"timeoutSeconds"`
}

type yamlOverloadWrite struct {
	MaxBodyBytes        yaml.Node `yaml:"maxBodyBytes"`
	MaxDecodedBytes     yaml.Node `yaml:"maxDecodedBytes"`
	MaxValues           yaml.Node `yaml:"maxValues"`
	PerSubjectPerSecond yaml.Node `yaml:"perSubjectPerSecond"`
	PerSubjectBurst     yaml.Node `yaml:"perSubjectBurst"`
	TimeoutSeconds      yaml.Node `yaml:"timeoutSeconds"`
}

type yamlOverloadSnapshot struct {
	MaxFileBytes  yaml.Node `yaml:"maxFileBytes"`
	MaxTotalBytes yaml.Node `yaml:"maxTotalBytes"`
	MaxOpenFiles  yaml.Node `yaml:"maxOpenFiles"`
}

// yamlSecrets holds the durable key-management settings (P1-005).
type yamlSecrets struct {
	MasterKeyFile *string `yaml:"masterKeyFile"`
}

type yamlHTTP struct {
	Addr                           *string   `yaml:"addr"`
	Mode                           *string   `yaml:"mode"`
	ReadHeaderTimeoutSeconds       yaml.Node `yaml:"readHeaderTimeoutSeconds"`
	ReadBodyTimeoutSeconds         yaml.Node `yaml:"readBodyTimeoutSeconds"`
	IdleTimeoutSeconds             yaml.Node `yaml:"idleTimeoutSeconds"`
	GracefulShutdownTimeoutSeconds yaml.Node `yaml:"gracefulShutdownTimeoutSeconds"`
	TLS                            *yamlTLS  `yaml:"tls"`
}

type yamlTLS struct {
	CertFile   *string `yaml:"certFile"`
	KeyFile    *string `yaml:"keyFile"`
	MinVersion *string `yaml:"minVersion"`
}

type yamlDatabase struct {
	Driver                 *string   `yaml:"driver"`
	Path                   *string   `yaml:"path"`
	DSN                    *string   `yaml:"dsn"`
	DSNFile                *string   `yaml:"dsnFile"`
	MaxOpenConns           yaml.Node `yaml:"maxOpenConns"`
	MaxIdleConns           yaml.Node `yaml:"maxIdleConns"`
	ConnMaxLifetimeSeconds yaml.Node `yaml:"connMaxLifetimeSeconds"`
	ConnMaxIdleTimeSeconds yaml.Node `yaml:"connMaxIdleTimeSeconds"`
	StartupTimeoutSeconds  yaml.Node `yaml:"startupTimeoutSeconds"`
}

type yamlAuth struct {
	Session        *yamlSession        `yaml:"session"`
	LoginRateLimit *yamlLoginRateLimit `yaml:"loginRateLimit"`
	OIDC           *yamlOIDC           `yaml:"oidc"`
}

// yamlOIDC is the closed auth.oidc YAML schema (P1-004). Enabled decodes
// through yaml.Node so validation can reject non-boolean and non-strict forms
// with the configuration key and line number, matching the numeric fields.
type yamlOIDC struct {
	Enabled          yaml.Node               `yaml:"enabled"`
	ProviderURL      *string                 `yaml:"providerUrl"`
	ClientID         *string                 `yaml:"clientId"`
	ClientSecret     *string                 `yaml:"clientSecret"`
	ClientSecretFile *string                 `yaml:"clientSecretFile"`
	RedirectURI      *string                 `yaml:"redirectUri"`
	StartRateLimit   *yamlOIDCStartRateLimit `yaml:"startRateLimit"`
}

// yamlOIDCStartRateLimit is the closed auth.oidc.startRateLimit YAML schema.
type yamlOIDCStartRateLimit struct {
	PerIPPerMinute yaml.Node `yaml:"perIpPerMinute"`
	PerIPBurst     yaml.Node `yaml:"perIpBurst"`
}

type yamlSession struct {
	IdleTimeoutSeconds      yaml.Node `yaml:"idleTimeoutSeconds"`
	AbsoluteTimeoutSeconds  yaml.Node `yaml:"absoluteTimeoutSeconds"`
	RotationIntervalSeconds yaml.Node `yaml:"rotationIntervalSeconds"`
}

type yamlLoginRateLimit struct {
	PerIPPerMinute      yaml.Node `yaml:"perIpPerMinute"`
	PerIPBurst          yaml.Node `yaml:"perIpBurst"`
	PerAccountPerMinute yaml.Node `yaml:"perAccountPerMinute"`
	PerAccountBurst     yaml.Node `yaml:"perAccountBurst"`
}

type yamlRetention struct {
	IdempotencySeconds    yaml.Node `yaml:"idempotencySeconds"`
	JobResultSeconds      yaml.Node `yaml:"jobResultSeconds"`
	RealtimeReplaySeconds yaml.Node `yaml:"realtimeReplaySeconds"`
	AuditSeconds          yaml.Node `yaml:"auditSeconds"`
}

type yamlProvider struct {
	Google *yamlGoogle `yaml:"google"`
}

type yamlGoogle struct {
	CredentialsJSON *string                          `yaml:"credentialsJson"`
	CredentialsFile *string                          `yaml:"credentialsFile"`
	Applications    map[string]yamlGoogleAppOverride `yaml:"applications"`
}

type yamlGoogleAppOverride struct {
	CredentialsJSON *string `yaml:"credentialsJson"`
	CredentialsFile *string `yaml:"credentialsFile"`
}

// applyYAMLFile reads and applies one YAML configuration file (layer 2).
func (l *loader) applyYAMLFile(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return newError(CodeConfigFile, "", "cannot read configuration file %q: %v", path, err)
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxConfigFileBytes+1))
	if err != nil {
		return newError(CodeConfigFile, "", "cannot read configuration file %q: %v", path, err)
	}
	if len(data) > maxConfigFileBytes {
		return newError(CodeConfigFile, "", "configuration file %q exceeds the %d byte limit", path, maxConfigFileBytes)
	}
	doc, err := parseYAMLDocument(path, data)
	if err != nil {
		return err
	}
	return l.applyYAML(doc)
}

// parseYAMLDocument decodes exactly one strict YAML document. An empty file
// yields an empty document (all defaults). Additional documents are rejected,
// except empty trailing documents produced by a final "---" separator, which
// are skipped so common YAML idioms keep working.
func parseYAMLDocument(path string, data []byte) (*yamlConfig, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	var doc yamlConfig
	if err := decoder.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return &yamlConfig{}, nil
		}
		return nil, classifyYAMLError(path, err)
	}
	for {
		var extra yaml.Node
		err := decoder.Decode(&extra)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, classifyYAMLError(path, err)
		}
		if isEmptyYAMLDocument(&extra) {
			continue
		}
		return nil, newError(CodeInvalidValue, "", "configuration file %q contains multiple YAML documents; exactly one is allowed", path)
	}
	return &doc, nil
}

// isEmptyYAMLDocument reports whether a decoded document carries no content,
// which is what a trailing "---" separator produces.
func isEmptyYAMLDocument(node *yaml.Node) bool {
	if node == nil || len(node.Content) == 0 {
		return true
	}
	root := node.Content[0]
	return root.Tag == "!!null" && root.Value == ""
}

// unknownFieldPattern matches the YAML library's unknown-field message so the
// Go struct name can be replaced with operator-facing wording (the struct name
// is an implementation detail, not configuration vocabulary).
var unknownFieldPattern = regexp.MustCompile(`field ([^ ]+) not found in type \S+`)

// classifyYAMLError assigns stable codes to YAML decoding failures: duplicate
// keys, unknown fields, and everything else (type errors, syntax errors).
// Errors that already carry a code are returned unchanged so a code is never
// applied twice.
func classifyYAMLError(path string, err error) *Error {
	var configErr *Error
	if errors.As(err, &configErr) {
		return configErr
	}
	var typeError *yaml.TypeError
	if errors.As(err, &typeError) {
		for _, message := range typeError.Errors {
			switch {
			case strings.Contains(message, "already defined"):
				return newError(CodeDuplicateConfigKey, "", "configuration file %q: %s", path, message)
			case strings.Contains(message, "not found in type"):
				sanitized := unknownFieldPattern.ReplaceAllString(message, `unknown field "$1"`)
				return newError(CodeUnknownConfigKey, "", "configuration file %q: %s", path, sanitized)
			}
		}
		return newError(CodeInvalidValue, "", "configuration file %q: %s", path, strings.Join(typeError.Errors, "; "))
	}
	return newError(CodeInvalidValue, "", "configuration file %q: %v", path, err)
}

// applyYAML applies one decoded document to the working configuration. Empty
// strings and null nodes mean unset, matching the environment layer.
func (l *loader) applyYAML(doc *yamlConfig) error {
	if doc.HTTP != nil {
		h := doc.HTTP
		if setYAMLString(h.Addr, &l.cfg.HTTP.Addr) {
			l.markExplicit("http.addr")
		}
		if setYAMLString(h.Mode, &l.cfg.HTTP.Mode) {
			l.markExplicit("http.mode")
		}
		if err := setYAMLSeconds("http.readHeaderTimeoutSeconds", &h.ReadHeaderTimeoutSeconds, &l.cfg.HTTP.ReadHeaderTimeout); err != nil {
			return err
		}
		if err := setYAMLSeconds("http.readBodyTimeoutSeconds", &h.ReadBodyTimeoutSeconds, &l.cfg.HTTP.ReadBodyTimeout); err != nil {
			return err
		}
		if err := setYAMLSeconds("http.idleTimeoutSeconds", &h.IdleTimeoutSeconds, &l.cfg.HTTP.IdleTimeout); err != nil {
			return err
		}
		if err := setYAMLSeconds("http.gracefulShutdownTimeoutSeconds", &h.GracefulShutdownTimeoutSeconds, &l.cfg.HTTP.GracefulShutdownTimeout); err != nil {
			return err
		}
		if h.TLS != nil {
			if setYAMLString(h.TLS.CertFile, &l.cfg.HTTP.TLS.CertFile) {
				l.markExplicit("http.tls.certFile")
			}
			if setYAMLString(h.TLS.KeyFile, &l.cfg.HTTP.TLS.KeyFile) {
				l.markExplicit("http.tls.keyFile")
			}
			if setYAMLString(h.TLS.MinVersion, &l.cfg.HTTP.TLS.MinVersion) {
				l.markExplicit("http.tls.minVersion")
			}
		}
	}
	if doc.Database != nil {
		d := doc.Database
		setYAMLString(d.Driver, &l.cfg.Database.Driver)
		setYAMLString(d.Path, &l.cfg.Database.Path)
		if d.DSN != nil && *d.DSN != "" {
			l.dsn.yamlScalar = *d.DSN
		}
		if d.DSNFile != nil && *d.DSNFile != "" {
			l.dsn.yamlFile = *d.DSNFile
		}
		if err := setYAMLCount("database.maxOpenConns", &d.MaxOpenConns, &l.cfg.Database.MaxOpenConns); err != nil {
			return err
		}
		if err := setYAMLCount("database.maxIdleConns", &d.MaxIdleConns, &l.cfg.Database.MaxIdleConns); err != nil {
			return err
		}
		if err := setYAMLSeconds("database.connMaxLifetimeSeconds", &d.ConnMaxLifetimeSeconds, &l.cfg.Database.ConnMaxLifetime); err != nil {
			return err
		}
		if err := setYAMLSeconds("database.connMaxIdleTimeSeconds", &d.ConnMaxIdleTimeSeconds, &l.cfg.Database.ConnMaxIdleTime); err != nil {
			return err
		}
		if err := setYAMLSeconds("database.startupTimeoutSeconds", &d.StartupTimeoutSeconds, &l.cfg.Database.StartupTimeout); err != nil {
			return err
		}
	}
	if doc.Auth != nil {
		a := doc.Auth
		if a.Session != nil {
			s := a.Session
			if err := setYAMLSeconds("auth.session.idleTimeoutSeconds", &s.IdleTimeoutSeconds, &l.cfg.Auth.Session.IdleTimeout); err != nil {
				return err
			}
			if err := setYAMLSeconds("auth.session.absoluteTimeoutSeconds", &s.AbsoluteTimeoutSeconds, &l.cfg.Auth.Session.AbsoluteTimeout); err != nil {
				return err
			}
			if err := setYAMLSeconds("auth.session.rotationIntervalSeconds", &s.RotationIntervalSeconds, &l.cfg.Auth.Session.RotationInterval); err != nil {
				return err
			}
		}
		if a.LoginRateLimit != nil {
			r := a.LoginRateLimit
			if err := setYAMLCount("auth.loginRateLimit.perIpPerMinute", &r.PerIPPerMinute, &l.cfg.Auth.LoginRateLimit.PerIPPerMinute); err != nil {
				return err
			}
			if err := setYAMLCount("auth.loginRateLimit.perIpBurst", &r.PerIPBurst, &l.cfg.Auth.LoginRateLimit.PerIPBurst); err != nil {
				return err
			}
			if err := setYAMLCount("auth.loginRateLimit.perAccountPerMinute", &r.PerAccountPerMinute, &l.cfg.Auth.LoginRateLimit.PerAccountPerMinute); err != nil {
				return err
			}
			if err := setYAMLCount("auth.loginRateLimit.perAccountBurst", &r.PerAccountBurst, &l.cfg.Auth.LoginRateLimit.PerAccountBurst); err != nil {
				return err
			}
		}
		if a.OIDC != nil {
			o := a.OIDC
			if err := setYAMLBool("auth.oidc.enabled", &o.Enabled, &l.cfg.Auth.OIDC.Enabled); err != nil {
				return err
			}
			setYAMLString(o.ProviderURL, &l.cfg.Auth.OIDC.ProviderURL)
			setYAMLString(o.ClientID, &l.cfg.Auth.OIDC.ClientID)
			if o.ClientSecret != nil && *o.ClientSecret != "" {
				l.oidcSecret.yamlScalar = *o.ClientSecret
			}
			if o.ClientSecretFile != nil && *o.ClientSecretFile != "" {
				l.oidcSecret.yamlFile = *o.ClientSecretFile
			}
			setYAMLString(o.RedirectURI, &l.cfg.Auth.OIDC.RedirectURI)
			if o.StartRateLimit != nil {
				r := o.StartRateLimit
				if err := setYAMLCount("auth.oidc.startRateLimit.perIpPerMinute", &r.PerIPPerMinute, &l.cfg.Auth.OIDC.StartRateLimit.PerIPPerMinute); err != nil {
					return err
				}
				if err := setYAMLCount("auth.oidc.startRateLimit.perIpBurst", &r.PerIPBurst, &l.cfg.Auth.OIDC.StartRateLimit.PerIPBurst); err != nil {
					return err
				}
			}
		}
	}
	if doc.Retention != nil {
		r := doc.Retention
		if err := setYAMLSeconds("retention.idempotencySeconds", &r.IdempotencySeconds, &l.cfg.Retention.Idempotency); err != nil {
			return err
		}
		if err := setYAMLSeconds("retention.jobResultSeconds", &r.JobResultSeconds, &l.cfg.Retention.JobResult); err != nil {
			return err
		}
		if err := setYAMLSeconds("retention.realtimeReplaySeconds", &r.RealtimeReplaySeconds, &l.cfg.Retention.RealtimeReplay); err != nil {
			return err
		}
		if err := setYAMLSeconds("retention.auditSeconds", &r.AuditSeconds, &l.cfg.Retention.Audit); err != nil {
			return err
		}
	}
	if doc.Secrets != nil && doc.Secrets.MasterKeyFile != nil && *doc.Secrets.MasterKeyFile != "" {
		l.cfg.Secrets.MasterKeyFile = *doc.Secrets.MasterKeyFile
	}
	if doc.Overload != nil {
		o := doc.Overload
		if o.Export != nil {
			e := o.Export
			if err := setYAMLCount("overload.export.maxConcurrent", &e.MaxConcurrent, &l.cfg.Overload.Export.MaxConcurrent); err != nil {
				return err
			}
			if err := setYAMLCount("overload.export.perSubjectPerSecond", &e.PerSubjectPerSecond, &l.cfg.Overload.Export.PerSubjectPerSecond); err != nil {
				return err
			}
			if err := setYAMLCount("overload.export.perSubjectBurst", &e.PerSubjectBurst, &l.cfg.Overload.Export.PerSubjectBurst); err != nil {
				return err
			}
			if err := setYAMLSeconds("overload.export.timeoutSeconds", &e.TimeoutSeconds, &l.cfg.Overload.Export.Timeout); err != nil {
				return err
			}
		}
		if o.Write != nil {
			w := o.Write
			if err := setYAMLInt64("overload.write.maxBodyBytes", &w.MaxBodyBytes, &l.cfg.Overload.Write.MaxBodyBytes); err != nil {
				return err
			}
			if err := setYAMLInt64("overload.write.maxDecodedBytes", &w.MaxDecodedBytes, &l.cfg.Overload.Write.MaxDecodedBytes); err != nil {
				return err
			}
			if err := setYAMLCount("overload.write.maxValues", &w.MaxValues, &l.cfg.Overload.Write.MaxValues); err != nil {
				return err
			}
			if err := setYAMLCount("overload.write.perSubjectPerSecond", &w.PerSubjectPerSecond, &l.cfg.Overload.Write.PerSubjectPerSecond); err != nil {
				return err
			}
			if err := setYAMLCount("overload.write.perSubjectBurst", &w.PerSubjectBurst, &l.cfg.Overload.Write.PerSubjectBurst); err != nil {
				return err
			}
			if err := setYAMLSeconds("overload.write.timeoutSeconds", &w.TimeoutSeconds, &l.cfg.Overload.Write.Timeout); err != nil {
				return err
			}
		}
		if o.Snapshot != nil {
			s := o.Snapshot
			if err := setYAMLInt64("overload.snapshot.maxFileBytes", &s.MaxFileBytes, &l.cfg.Overload.Snapshot.MaxFileBytes); err != nil {
				return err
			}
			if err := setYAMLInt64("overload.snapshot.maxTotalBytes", &s.MaxTotalBytes, &l.cfg.Overload.Snapshot.MaxTotalBytes); err != nil {
				return err
			}
			if err := setYAMLCount("overload.snapshot.maxOpenFiles", &s.MaxOpenFiles, &l.cfg.Overload.Snapshot.MaxOpenFiles); err != nil {
				return err
			}
		}
		if err := setYAMLUint64("overload.retryAfterSeconds", &o.RetryAfterSeconds, &l.cfg.Overload.RetryAfterSeconds); err != nil {
			return err
		}
	}
	if doc.Provider != nil && doc.Provider.Google != nil {
		g := doc.Provider.Google
		if g.CredentialsJSON != nil && *g.CredentialsJSON != "" {
			l.googleCred.yamlScalar = *g.CredentialsJSON
		}
		if g.CredentialsFile != nil && *g.CredentialsFile != "" {
			l.googleCred.yamlFile = *g.CredentialsFile
		}
		for _, slug := range sortedKeys(g.Applications) {
			if slug == "" {
				return newError(CodeInvalidValue, "provider.google.applications", "application override keys must not be empty")
			}
			override := g.Applications[slug]
			slot := l.googleAppSlot(slug)
			if override.CredentialsJSON != nil && *override.CredentialsJSON != "" {
				slot.yamlScalar = *override.CredentialsJSON
			}
			if override.CredentialsFile != nil && *override.CredentialsFile != "" {
				slot.yamlFile = *override.CredentialsFile
			}
		}
	}
	return nil
}

func (l *loader) googleAppSlot(slug string) *secretInput {
	if l.googleAppCred == nil {
		l.googleAppCred = make(map[string]*secretInput)
	}
	slot, ok := l.googleAppCred[slug]
	if !ok {
		slot = &secretInput{}
		l.googleAppCred[slug] = slot
	}
	return slot
}

// setYAMLString applies a *string YAML field; nil and empty mean unset. It
// reports whether a value was applied so callers can track explicit input.
func setYAMLString[T ~string](value *string, target *T) bool {
	if value == nil || *value == "" {
		return false
	}
	*target = T(*value)
	return true
}

func setYAMLSeconds(key string, node *yaml.Node, target *time.Duration) error {
	seconds, set, err := yamlUintNode(key, node)
	if err != nil || !set {
		return err
	}
	duration, err := durationFromSeconds(key, seconds)
	if err != nil {
		return err
	}
	*target = duration
	return nil
}

func setYAMLCount(key string, node *yaml.Node, target *int) error {
	value, set, err := yamlUintNode(key, node)
	if err != nil || !set {
		return err
	}
	if value > math.MaxInt32 {
		return newError(CodeInvalidValue, key, "line %d: value %d exceeds the maximum supported count %d", node.Line, value, int64(math.MaxInt32))
	}
	*target = int(value)
	return nil
}

// setYAMLInt64 applies one numeric YAML node to an *int64 byte-size field.
func setYAMLInt64(key string, node *yaml.Node, target *int64) error {
	value, set, err := yamlUintNode(key, node)
	if err != nil || !set {
		return err
	}
	if value > math.MaxInt64 {
		return newError(CodeInvalidValue, key, "line %d: value %d exceeds the maximum supported byte count %d", node.Line, value, int64(math.MaxInt64))
	}
	*target = int64(value)
	return nil
}

// setYAMLUint64 applies one numeric YAML node to a *uint64 field (the
// Retry-After seconds hint). P3-008 round-1 UX D4: bounded to math.MaxInt32
// to match uint64Setter — the composition root converts the value to int.
func setYAMLUint64(key string, node *yaml.Node, target *uint64) error {
	value, set, err := yamlUintNode(key, node)
	if err != nil || !set {
		return err
	}
	if value > math.MaxInt32 {
		return newError(CodeInvalidValue, key, "line %d: value %d exceeds the maximum supported count %d", node.Line, value, int64(math.MaxInt32))
	}
	*target = value
	return nil
}

// setYAMLBool applies one strict boolean YAML node. Only a !!bool node whose
// value is exactly "true" or "false" is accepted; YAML 1.1 forms (yes, on,
// 1) and quoted strings are rejected so a typo can never silently toggle a
// security-relevant flow. Absent and null nodes mean unset.
func setYAMLBool(key string, node *yaml.Node, target *bool) error {
	if node == nil || node.IsZero() || node.Tag == "!!null" {
		return nil
	}
	if node.Tag != "!!bool" || (node.Value != "true" && node.Value != "false") {
		return newError(CodeInvalidValue, key,
			"line %d: must be exactly true or false", node.Line)
	}
	*target = node.Value == "true"
	return nil
}

// yamlUintNode validates one numeric YAML node. Zero (absent key) and null
// nodes mean unset. Anything that is not a YAML !!int — floats, strings,
// sequences — is rejected with the configuration key and line number, because
// the YAML library would otherwise silently coerce values such as 1.5 into 1.
func yamlUintNode(key string, node *yaml.Node) (value uint64, set bool, err error) {
	if node == nil || node.IsZero() || node.Tag == "!!null" {
		return 0, false, nil
	}
	if node.Tag != "!!int" {
		return 0, false, newError(CodeInvalidValue, key,
			"line %d: must be an unsigned integer number of seconds or count", node.Line)
	}
	if err := node.Decode(&value); err != nil {
		return 0, false, newError(CodeInvalidValue, key,
			"line %d: must be an unsigned integer: %v", node.Line, err)
	}
	return value, true, nil
}
