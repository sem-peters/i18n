package config

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestMarshalEffectiveJSONRedactsEverySecret_SEC003 loads a configuration
// with secrets arriving through every supported channel — environment scalar,
// YAML scalar, and secret files, globally and per application — and proves
// the printed effective configuration contains no secret material.
func TestMarshalEffectiveJSONRedactsEverySecret_SEC003(t *testing.T) {
	dsnFile := writeSecretFile(t, "dsn", "postgresql://file:dsn-file-secret@db.example/i18n")
	globalCredFile := writeSecretFile(t, "google.json", `{"private_key":"global-file-secret"}`)
	appCredFile := writeSecretFile(t, "app-google.json", `{"private_key":"app-file-secret"}`)

	cfg := mustLoadWithYAML(t, `
provider:
  google:
    credentialsFile: `+globalCredFile+`
    applications:
      app-one:
        credentialsFile: `+appCredFile+`
      app-two:
        credentialsJson: '{"private_key":"app-inline-secret"}'
`,
		"I18N_DATABASE__DRIVER=postgres",
		"I18N_DATABASE__DSN_FILE="+dsnFile,
	)

	printed, err := cfg.MarshalEffectiveJSON()
	if err != nil {
		t.Fatalf("MarshalEffectiveJSON: %v", err)
	}
	output := string(printed)

	secrets := []string{
		"dsn-file-secret",
		"global-file-secret",
		"app-file-secret",
		"app-inline-secret",
		"postgresql://file",
	}
	for _, secret := range secrets {
		if strings.Contains(output, secret) {
			t.Errorf("printed configuration leaked %q:\n%s", secret, output)
		}
	}
	// Every configured secret must be visibly redacted, not silently dropped:
	// global DSN + global credentials + two app overrides = 4 placeholders.
	if count := strings.Count(output, RedactedPlaceholder); count != 4 {
		t.Errorf("placeholder count = %d, want 4:\n%s", count, output)
	}
	// File paths are not secret contents and stay visible for operators.
	for _, path := range []string{dsnFile, globalCredFile, appCredFile} {
		if !strings.Contains(output, path) {
			t.Errorf("printed configuration lost the file reference %q:\n%s", path, output)
		}
	}

	var decoded map[string]any
	if err := json.Unmarshal(printed, &decoded); err != nil {
		t.Fatalf("printed configuration is not valid JSON: %v", err)
	}
}

func TestMarshalEffectiveJSONRedactsEnvironmentAndYAMLScalars_SEC003(t *testing.T) {
	cfg := mustLoadWithYAML(t, `
provider:
  google:
    credentialsJson: '{"private_key":"yaml-inline-secret"}'
`,
		"I18N_DATABASE__DRIVER=postgres",
		"I18N_DATABASE__DSN=postgresql://env:env-dsn-secret@db.example/i18n",
	)
	printed, err := cfg.MarshalEffectiveJSON()
	if err != nil {
		t.Fatalf("MarshalEffectiveJSON: %v", err)
	}
	output := string(printed)
	for _, secret := range []string{"yaml-inline-secret", "env-dsn-secret", "postgresql://env"} {
		if strings.Contains(output, secret) {
			t.Errorf("printed configuration leaked %q:\n%s", secret, output)
		}
	}
	if count := strings.Count(output, RedactedPlaceholder); count != 2 {
		t.Errorf("placeholder count = %d, want 2:\n%s", count, output)
	}
}

func TestMarshalEffectiveJSONStructure_ARC005(t *testing.T) {
	cfg := mustLoad(t)
	printed, err := cfg.MarshalEffectiveJSON()
	if err != nil {
		t.Fatalf("MarshalEffectiveJSON: %v", err)
	}
	var decoded struct {
		HTTP struct {
			Addr                           string `json:"addr"`
			Mode                           string `json:"mode"`
			ReadHeaderTimeoutSeconds       uint64 `json:"readHeaderTimeoutSeconds"`
			GracefulShutdownTimeoutSeconds uint64 `json:"gracefulShutdownTimeoutSeconds"`
			TLS                            struct {
				Enabled bool `json:"enabled"`
			} `json:"tls"`
		} `json:"http"`
		Database struct {
			Driver string `json:"driver"`
			Path   string `json:"path"`
		} `json:"database"`
		Retention struct {
			IdempotencySeconds     uint64 `json:"idempotencySeconds"`
			JobResultSeconds       uint64 `json:"jobResultSeconds"`
			RealtimeReplaySeconds  uint64 `json:"realtimeReplaySeconds"`
			AuditSeconds           uint64 `json:"auditSeconds"`
			ReceiptValiditySeconds uint64 `json:"receiptValiditySeconds"`
			ReceiptValidityFixed   bool   `json:"receiptValidityFixed"`
		} `json:"retention"`
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal(printed, &decoded); err != nil {
		t.Fatalf("decode printed configuration: %v", err)
	}
	if decoded.HTTP.Addr != "127.0.0.1:8080" || decoded.HTTP.Mode != "loopback-http" {
		t.Errorf("http = %+v", decoded.HTTP)
	}
	if decoded.HTTP.ReadHeaderTimeoutSeconds != 10 || decoded.HTTP.GracefulShutdownTimeoutSeconds != 30 {
		t.Errorf("http timeouts = %+v, want integer seconds", decoded.HTTP)
	}
	if decoded.HTTP.TLS.Enabled {
		t.Error("tls.enabled = true, want false")
	}
	if decoded.Database.Driver != "sqlite" || decoded.Database.Path != "./data/i18n.db" {
		t.Errorf("database = %+v", decoded.Database)
	}
	if decoded.Retention.IdempotencySeconds != 34560000 ||
		decoded.Retention.JobResultSeconds != 2592000 ||
		decoded.Retention.RealtimeReplaySeconds != 604800 ||
		decoded.Retention.AuditSeconds != 34560000 {
		t.Errorf("retention = %+v, want defaults-v1.json values in seconds", decoded.Retention)
	}
	if decoded.Retention.ReceiptValiditySeconds != 900 || !decoded.Retention.ReceiptValidityFixed {
		t.Errorf("receipt validity = %+v, want fixed 900 seconds", decoded.Retention)
	}
	if decoded.Warnings == nil {
		t.Error("warnings = null, want an empty array")
	}
	// Durations must be printed as seconds, never as nanosecond integers.
	if strings.Contains(string(printed), "34560000000000000") {
		t.Error("printed configuration contains a nanosecond duration")
	}
}

func TestMarshalEffectiveJSONIncludesWarningCodes_ADR0018(t *testing.T) {
	cfg := mustLoad(t, "I18N_HTTP_ADDR=127.0.0.1:8181")
	printed, err := cfg.MarshalEffectiveJSON()
	if err != nil {
		t.Fatalf("MarshalEffectiveJSON: %v", err)
	}
	if !strings.Contains(string(printed), WarningDeprecatedEnvironmentAlias) {
		t.Fatalf("printed configuration is missing the warning code:\n%s", printed)
	}
}

func TestEffectiveRedactedDoesNotMutateOriginal_SEC003(t *testing.T) {
	cfg := mustLoad(t,
		"I18N_DATABASE__DRIVER=postgres",
		"I18N_DATABASE__DSN=postgresql://user:original-secret@db.example/i18n",
	)
	redacted := cfg.EffectiveRedacted()
	if redacted.Database.DSN != RedactedPlaceholder {
		t.Fatalf("redacted DSN = %q, want %q", redacted.Database.DSN, RedactedPlaceholder)
	}
	if cfg.Database.DSN != "postgresql://user:original-secret@db.example/i18n" {
		t.Fatal("EffectiveRedacted mutated the receiver")
	}
}

func TestEffectiveRedactedDeepCopiesApplications_SEC003(t *testing.T) {
	cfg := mustLoadWithYAML(t, `
provider:
  google:
    applications:
      app-one:
        credentialsJson: '{"private_key":"app-secret"}'
`)
	redacted := cfg.EffectiveRedacted()
	if redacted.Provider.Google.Applications["app-one"].CredentialsJSON != RedactedPlaceholder {
		t.Fatalf("redacted app credentials = %+v", redacted.Provider.Google.Applications)
	}
	if cfg.Provider.Google.Applications["app-one"].CredentialsJSON != `{"private_key":"app-secret"}` {
		t.Fatal("EffectiveRedacted mutated the receiver's application map")
	}
	// Mutating the redacted copy must not affect the original either.
	apps := redacted.Provider.Google.Applications
	apps["app-one"] = GoogleAppOverride{CredentialsJSON: "changed"}
	if cfg.Provider.Google.Applications["app-one"].CredentialsJSON != `{"private_key":"app-secret"}` {
		t.Fatal("EffectiveRedacted shared the application map with the original")
	}
}
