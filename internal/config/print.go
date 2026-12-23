package config

import "encoding/json"

// RedactedPlaceholder replaces every secret value in printed output
// (ADR-0003). Its presence shows operators that a secret is configured
// without revealing it.
const RedactedPlaceholder = "[REDACTED]"

// EffectiveRedacted returns a deep copy of c in which every secret value is
// replaced by RedactedPlaceholder: DSNs, provider credentials, tokens, and
// secret-file contents are never safe to print (ADR-0003). File *paths* are
// not secret contents and remain visible so operators can see which files
// were referenced. The receiver is never mutated.
func (c Config) EffectiveRedacted() Config {
	out := c
	if out.Database.DSN != "" {
		out.Database.DSN = RedactedPlaceholder
	}
	if out.Provider.Google.CredentialsJSON != "" {
		out.Provider.Google.CredentialsJSON = RedactedPlaceholder
	}
	if out.Auth.OIDC.ClientSecret != "" {
		out.Auth.OIDC.ClientSecret = RedactedPlaceholder
	}
	if c.Provider.Google.Applications != nil {
		apps := make(map[string]GoogleAppOverride, len(c.Provider.Google.Applications))
		for slug, override := range c.Provider.Google.Applications {
			if override.CredentialsJSON != "" {
				override.CredentialsJSON = RedactedPlaceholder
			}
			apps[slug] = override
		}
		out.Provider.Google.Applications = apps
	}
	out.Warnings = append([]string{}, c.Warnings...)
	return out
}

// MarshalEffectiveJSON returns the effective configuration as indented
// structured JSON with secrets redacted (ADR-0003). Durations are emitted as
// unsigned integer seconds, matching the machine configuration convention,
// and the fixed 900-second receipt validity is included for operator
// visibility. The output carries non-secret warning codes and never contains
// secret values, so it is safe to print exactly once at startup.
func (c Config) MarshalEffectiveJSON() ([]byte, error) {
	return json.MarshalIndent(newEffectiveView(c.EffectiveRedacted()), "", "  ")
}

// The effective* types define the printed JSON shape. Field names mirror the
// lowerCamelCase YAML schema so operators can map printed values back to
// configuration keys.
type effectiveView struct {
	HTTP      effectiveHTTP      `json:"http"`
	Database  effectiveDatabase  `json:"database"`
	Auth      effectiveAuth      `json:"auth"`
	Retention effectiveRetention `json:"retention"`
	Provider  effectiveProvider  `json:"provider"`
	Secrets   effectiveSecrets   `json:"secrets"`
	Overload  effectiveOverload  `json:"overload"`
	Warnings  []string           `json:"warnings"`
}

// effectiveOverload is the printed overload section (P3-008).
type effectiveOverload struct {
	Export            effectiveOverloadExport   `json:"export"`
	Write             effectiveOverloadWrite    `json:"write"`
	Snapshot          effectiveOverloadSnapshot `json:"snapshot"`
	RetryAfterSeconds uint64                    `json:"retryAfterSeconds"`
}

type effectiveOverloadExport struct {
	MaxConcurrent       int    `json:"maxConcurrent"`
	PerSubjectPerSecond int    `json:"perSubjectPerSecond"`
	PerSubjectBurst     int    `json:"perSubjectBurst"`
	TimeoutSeconds      uint64 `json:"timeoutSeconds"`
}

type effectiveOverloadWrite struct {
	MaxBodyBytes        int64  `json:"maxBodyBytes"`
	MaxDecodedBytes     int64  `json:"maxDecodedBytes"`
	MaxValues           int    `json:"maxValues"`
	PerSubjectPerSecond int    `json:"perSubjectPerSecond"`
	PerSubjectBurst     int    `json:"perSubjectBurst"`
	TimeoutSeconds      uint64 `json:"timeoutSeconds"`
}

type effectiveOverloadSnapshot struct {
	MaxFileBytes  int64 `json:"maxFileBytes"`
	MaxTotalBytes int64 `json:"maxTotalBytes"`
	MaxOpenFiles  int   `json:"maxOpenFiles"`
}

// effectiveSecrets is the printed secrets section. Only the KEK file path is
// printed; the key material itself is read by the secrets store at startup
// and never passes through configuration printing (ADR-0003 redaction).
type effectiveSecrets struct {
	MasterKeyFile string `json:"masterKeyFile"`
}

type effectiveHTTP struct {
	Addr                           string         `json:"addr"`
	Mode                           DeploymentMode `json:"mode"`
	ReadHeaderTimeoutSeconds       uint64         `json:"readHeaderTimeoutSeconds"`
	ReadBodyTimeoutSeconds         uint64         `json:"readBodyTimeoutSeconds"`
	IdleTimeoutSeconds             uint64         `json:"idleTimeoutSeconds"`
	GracefulShutdownTimeoutSeconds uint64         `json:"gracefulShutdownTimeoutSeconds"`
	TLS                            effectiveTLS   `json:"tls"`
}

type effectiveTLS struct {
	Enabled    bool   `json:"enabled"`
	CertFile   string `json:"certFile,omitempty"`
	KeyFile    string `json:"keyFile,omitempty"`
	MinVersion string `json:"minVersion,omitempty"`
}

type effectiveDatabase struct {
	Driver                 DatabaseDriver `json:"driver"`
	Path                   string         `json:"path,omitempty"`
	DSN                    string         `json:"dsn,omitempty"`
	DSNFile                string         `json:"dsnFile,omitempty"`
	MaxOpenConns           int            `json:"maxOpenConns"`
	MaxIdleConns           int            `json:"maxIdleConns"`
	ConnMaxLifetimeSeconds uint64         `json:"connMaxLifetimeSeconds"`
	ConnMaxIdleTimeSeconds uint64         `json:"connMaxIdleTimeSeconds"`
	StartupTimeoutSeconds  uint64         `json:"startupTimeoutSeconds"`
}

type effectiveAuth struct {
	Session        effectiveSession        `json:"session"`
	LoginRateLimit effectiveLoginRateLimit `json:"loginRateLimit"`
	OIDC           effectiveOIDC           `json:"oidc"`
}

// effectiveOIDC is the printed auth.oidc view. ClientSecret is already
// redacted by EffectiveRedacted before the view is built; the file *path* is
// not secret content and stays visible.
type effectiveOIDC struct {
	Enabled          bool                    `json:"enabled"`
	ProviderURL      string                  `json:"providerUrl,omitempty"`
	ClientID         string                  `json:"clientId,omitempty"`
	ClientSecret     string                  `json:"clientSecret,omitempty"`
	ClientSecretFile string                  `json:"clientSecretFile,omitempty"`
	RedirectURI      string                  `json:"redirectUri,omitempty"`
	StartRateLimit   effectiveOIDCStartLimit `json:"startRateLimit"`
}

// effectiveOIDCStartLimit is the printed auth.oidc.startRateLimit view.
type effectiveOIDCStartLimit struct {
	PerIPPerMinute int `json:"perIpPerMinute"`
	PerIPBurst     int `json:"perIpBurst"`
}

type effectiveSession struct {
	IdleTimeoutSeconds      uint64 `json:"idleTimeoutSeconds"`
	AbsoluteTimeoutSeconds  uint64 `json:"absoluteTimeoutSeconds"`
	RotationIntervalSeconds uint64 `json:"rotationIntervalSeconds"`
}

type effectiveLoginRateLimit struct {
	PerIPPerMinute      int `json:"perIpPerMinute"`
	PerIPBurst          int `json:"perIpBurst"`
	PerAccountPerMinute int `json:"perAccountPerMinute"`
	PerAccountBurst     int `json:"perAccountBurst"`
}

type effectiveRetention struct {
	IdempotencySeconds     uint64 `json:"idempotencySeconds"`
	JobResultSeconds       uint64 `json:"jobResultSeconds"`
	RealtimeReplaySeconds  uint64 `json:"realtimeReplaySeconds"`
	AuditSeconds           uint64 `json:"auditSeconds"`
	ReceiptValiditySeconds uint64 `json:"receiptValiditySeconds"`
	ReceiptValidityFixed   bool   `json:"receiptValidityFixed"`
}

type effectiveProvider struct {
	Google effectiveGoogle `json:"google"`
}

type effectiveGoogle struct {
	CredentialsJSON string                                `json:"credentialsJson,omitempty"`
	CredentialsFile string                                `json:"credentialsFile,omitempty"`
	Applications    map[string]effectiveGoogleAppOverride `json:"applications,omitempty"`
}

type effectiveGoogleAppOverride struct {
	CredentialsJSON string `json:"credentialsJson,omitempty"`
	CredentialsFile string `json:"credentialsFile,omitempty"`
}

// newEffectiveView builds the printed view from an already-redacted Config so
// secret values never reach the serialization layer.
func newEffectiveView(c Config) effectiveView {
	view := effectiveView{
		HTTP: effectiveHTTP{
			Addr:                           c.HTTP.Addr,
			Mode:                           c.HTTP.Mode,
			ReadHeaderTimeoutSeconds:       secondsOf(c.HTTP.ReadHeaderTimeout),
			ReadBodyTimeoutSeconds:         secondsOf(c.HTTP.ReadBodyTimeout),
			IdleTimeoutSeconds:             secondsOf(c.HTTP.IdleTimeout),
			GracefulShutdownTimeoutSeconds: secondsOf(c.HTTP.GracefulShutdownTimeout),
			TLS: effectiveTLS{
				Enabled:    c.HTTP.TLS.Enabled,
				CertFile:   c.HTTP.TLS.CertFile,
				KeyFile:    c.HTTP.TLS.KeyFile,
				MinVersion: c.HTTP.TLS.MinVersion,
			},
		},
		Database: effectiveDatabase{
			Driver:                 c.Database.Driver,
			Path:                   c.Database.Path,
			DSN:                    c.Database.DSN,
			DSNFile:                c.Database.DSNFile,
			MaxOpenConns:           c.Database.MaxOpenConns,
			MaxIdleConns:           c.Database.MaxIdleConns,
			ConnMaxLifetimeSeconds: secondsOf(c.Database.ConnMaxLifetime),
			ConnMaxIdleTimeSeconds: secondsOf(c.Database.ConnMaxIdleTime),
			StartupTimeoutSeconds:  secondsOf(c.Database.StartupTimeout),
		},
		Auth: effectiveAuth{
			Session: effectiveSession{
				IdleTimeoutSeconds:      secondsOf(c.Auth.Session.IdleTimeout),
				AbsoluteTimeoutSeconds:  secondsOf(c.Auth.Session.AbsoluteTimeout),
				RotationIntervalSeconds: secondsOf(c.Auth.Session.RotationInterval),
			},
			LoginRateLimit: effectiveLoginRateLimit{
				PerIPPerMinute:      c.Auth.LoginRateLimit.PerIPPerMinute,
				PerIPBurst:          c.Auth.LoginRateLimit.PerIPBurst,
				PerAccountPerMinute: c.Auth.LoginRateLimit.PerAccountPerMinute,
				PerAccountBurst:     c.Auth.LoginRateLimit.PerAccountBurst,
			},
			OIDC: effectiveOIDC{
				Enabled:          c.Auth.OIDC.Enabled,
				ProviderURL:      c.Auth.OIDC.ProviderURL,
				ClientID:         c.Auth.OIDC.ClientID,
				ClientSecret:     c.Auth.OIDC.ClientSecret,
				ClientSecretFile: c.Auth.OIDC.ClientSecretFile,
				RedirectURI:      c.Auth.OIDC.RedirectURI,
				StartRateLimit: effectiveOIDCStartLimit{
					PerIPPerMinute: c.Auth.OIDC.StartRateLimit.PerIPPerMinute,
					PerIPBurst:     c.Auth.OIDC.StartRateLimit.PerIPBurst,
				},
			},
		},
		Retention: effectiveRetention{
			IdempotencySeconds:     secondsOf(c.Retention.Idempotency),
			JobResultSeconds:       secondsOf(c.Retention.JobResult),
			RealtimeReplaySeconds:  secondsOf(c.Retention.RealtimeReplay),
			AuditSeconds:           secondsOf(c.Retention.Audit),
			ReceiptValiditySeconds: ReceiptValiditySeconds,
			ReceiptValidityFixed:   true,
		},
		Secrets: effectiveSecrets{
			MasterKeyFile: c.Secrets.MasterKeyFile,
		},
		Overload: effectiveOverload{
			Export: effectiveOverloadExport{
				MaxConcurrent:       c.Overload.Export.MaxConcurrent,
				PerSubjectPerSecond: c.Overload.Export.PerSubjectPerSecond,
				PerSubjectBurst:     c.Overload.Export.PerSubjectBurst,
				TimeoutSeconds:      secondsOf(c.Overload.Export.Timeout),
			},
			Write: effectiveOverloadWrite{
				MaxBodyBytes:        c.Overload.Write.MaxBodyBytes,
				MaxDecodedBytes:     c.Overload.Write.MaxDecodedBytes,
				MaxValues:           c.Overload.Write.MaxValues,
				PerSubjectPerSecond: c.Overload.Write.PerSubjectPerSecond,
				PerSubjectBurst:     c.Overload.Write.PerSubjectBurst,
				TimeoutSeconds:      secondsOf(c.Overload.Write.Timeout),
			},
			Snapshot: effectiveOverloadSnapshot{
				MaxFileBytes:  c.Overload.Snapshot.MaxFileBytes,
				MaxTotalBytes: c.Overload.Snapshot.MaxTotalBytes,
				MaxOpenFiles:  c.Overload.Snapshot.MaxOpenFiles,
			},
			RetryAfterSeconds: c.Overload.RetryAfterSeconds,
		},
		Warnings: c.Warnings,
	}
	if view.Warnings == nil {
		view.Warnings = []string{}
	}
	if len(c.Provider.Google.Applications) > 0 {
		apps := make(map[string]effectiveGoogleAppOverride, len(c.Provider.Google.Applications))
		for slug, override := range c.Provider.Google.Applications {
			apps[slug] = effectiveGoogleAppOverride{
				CredentialsJSON: override.CredentialsJSON,
				CredentialsFile: override.CredentialsFile,
			}
		}
		view.Provider.Google.Applications = apps
	}
	view.Provider.Google.CredentialsJSON = c.Provider.Google.CredentialsJSON
	view.Provider.Google.CredentialsFile = c.Provider.Google.CredentialsFile
	return view
}
