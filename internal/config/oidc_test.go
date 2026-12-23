package config

import (
	"strings"
	"testing"
)

// TestOIDCConfigDefaults proves OIDC is disabled by default and the zero
// configuration loads cleanly.
func TestOIDCConfigDefaults(t *testing.T) {
	t.Parallel()
	cfg := mustLoad(t)
	if cfg.Auth.OIDC.Enabled {
		t.Error("OIDC enabled by default, want disabled")
	}
	if cfg.Auth.OIDC.ProviderURL != "" || cfg.Auth.OIDC.ClientID != "" || cfg.Auth.OIDC.ClientSecret != "" || cfg.Auth.OIDC.RedirectURI != "" {
		t.Errorf("default OIDC config not empty: %+v", cfg.Auth.OIDC)
	}
}

// TestOIDCConfigFromEnvironment proves the canonical environment variables
// land on the resolved configuration.
func TestOIDCConfigFromEnvironment(t *testing.T) {
	t.Parallel()
	cfg := mustLoad(t,
		"I18N_HTTP__MODE=https",
		"I18N_HTTP__ADDR=127.0.0.1:8443",
		"I18N_HTTP__TLS__CERT_FILE=/run/secrets/tls.crt",
		"I18N_HTTP__TLS__KEY_FILE=/run/secrets/tls.key",
		"I18N_AUTH__OIDC__ENABLED=true",
		"I18N_AUTH__OIDC__PROVIDER_URL=https://idp.example.test",
		"I18N_AUTH__OIDC__CLIENT_ID=i18n-server",
		"I18N_AUTH__OIDC__CLIENT_SECRET=top-secret",
		"I18N_AUTH__OIDC__REDIRECT_URI=https://i18n.example.test/v1/auth/oidc/callback",
	)
	oidc := cfg.Auth.OIDC
	if !oidc.Enabled || oidc.ProviderURL != "https://idp.example.test" || oidc.ClientID != "i18n-server" ||
		oidc.ClientSecret != "top-secret" || oidc.RedirectURI != "https://i18n.example.test/v1/auth/oidc/callback" {
		t.Errorf("OIDC config = %+v", oidc)
	}
}

// TestOIDCConfigFromYAML proves the auth.oidc YAML schema, including the
// secret-file reference form.
func TestOIDCConfigFromYAML(t *testing.T) {
	t.Parallel()
	secretPath := writeSecretFile(t, "oidc-secret", "yaml-file-secret\n")
	cfg := mustLoadWithYAML(t, `
http:
  mode: https
  addr: 127.0.0.1:8443
  tls:
    certFile: /run/secrets/tls.crt
    keyFile: /run/secrets/tls.key
auth:
  oidc:
    enabled: true
    providerUrl: https://idp.example.test
    clientId: i18n-server
    clientSecretFile: `+secretPath+`
    redirectUri: https://i18n.example.test/v1/auth/oidc/callback
`)
	oidc := cfg.Auth.OIDC
	if !oidc.Enabled || oidc.ProviderURL != "https://idp.example.test" || oidc.ClientID != "i18n-server" {
		t.Errorf("OIDC config = %+v", oidc)
	}
	if oidc.ClientSecret != "yaml-file-secret" {
		t.Errorf("ClientSecret = %q, want the secret file content (trailing LF stripped)", oidc.ClientSecret)
	}
	if oidc.ClientSecretFile != secretPath {
		t.Errorf("ClientSecretFile = %q, want %q", oidc.ClientSecretFile, secretPath)
	}
}

// TestOIDCConfigStrictBool proves only exact true/false forms are accepted in
// both environment and YAML layers.
func TestOIDCConfigStrictBool(t *testing.T) {
	t.Parallel()
	for _, value := range []string{"yes", "1", "True", "TRUE", "on", "enabled"} {
		_, err := loadForTest(t, "I18N_AUTH__OIDC__ENABLED="+value)
		requireErrorCode(t, err, CodeInvalidValue)
	}
	for _, value := range []string{"yes", "1", "True", "\"true\""} {
		_, err := loadWithYAML(t, "auth:\n  oidc:\n    enabled: "+value+"\n")
		requireErrorCode(t, err, CodeInvalidValue)
	}
	// Explicit false is accepted and keeps OIDC disabled.
	cfg := mustLoad(t, "I18N_AUTH__OIDC__ENABLED=false")
	if cfg.Auth.OIDC.Enabled {
		t.Error("I18N_AUTH__OIDC__ENABLED=false enabled OIDC")
	}
}

// TestOIDCConfigValidation proves the enable/disable contract: a disabled
// configuration rejects provider settings, and an enabled configuration
// requires every field.
func TestOIDCConfigValidation(t *testing.T) {
	t.Parallel()
	httpsEnv := []string{
		"I18N_HTTP__MODE=https",
		"I18N_HTTP__ADDR=127.0.0.1:8443",
		"I18N_HTTP__TLS__CERT_FILE=/run/secrets/tls.crt",
		"I18N_HTTP__TLS__KEY_FILE=/run/secrets/tls.key",
	}

	// Disabled with provider settings is rejected field by field.
	for _, env := range [][]string{
		{"I18N_AUTH__OIDC__PROVIDER_URL=https://idp.example.test"},
		{"I18N_AUTH__OIDC__CLIENT_ID=i18n-server"},
		{"I18N_AUTH__OIDC__CLIENT_SECRET=secret"},
		{"I18N_AUTH__OIDC__REDIRECT_URI=https://i18n.example.test/v1/auth/oidc/callback"},
	} {
		_, err := loadForTest(t, append(append([]string{}, httpsEnv...), env...)...)
		requireErrorCode(t, err, CodeInvalidConfiguration)
	}

	// Enabled without each required field is rejected.
	complete := []string{
		"I18N_AUTH__OIDC__ENABLED=true",
		"I18N_AUTH__OIDC__PROVIDER_URL=https://idp.example.test",
		"I18N_AUTH__OIDC__CLIENT_ID=i18n-server",
		"I18N_AUTH__OIDC__CLIENT_SECRET=secret",
		"I18N_AUTH__OIDC__REDIRECT_URI=https://i18n.example.test/v1/auth/oidc/callback",
	}
	for _, missing := range []string{
		"I18N_AUTH__OIDC__PROVIDER_URL",
		"I18N_AUTH__OIDC__CLIENT_ID",
		"I18N_AUTH__OIDC__CLIENT_SECRET",
		"I18N_AUTH__OIDC__REDIRECT_URI",
	} {
		env := append([]string{}, httpsEnv...)
		for _, entry := range complete {
			if !strings.HasPrefix(entry, missing+"=") {
				env = append(env, entry)
			}
		}
		_, err := loadForTest(t, env...)
		requireErrorCode(t, err, CodeInvalidConfiguration)
	}
}

// TestOIDCConfigTransportRules proves the SEC-003 transport rules for the OIDC
// endpoints: https always works; plain http is accepted only for loopback
// hosts in the explicit loopback-http development mode; non-loopback plain
// HTTP cannot enable OIDC at all.
func TestOIDCConfigTransportRules(t *testing.T) {
	t.Parallel()
	httpsEnv := []string{
		"I18N_HTTP__MODE=https",
		"I18N_HTTP__ADDR=127.0.0.1:8443",
		"I18N_HTTP__TLS__CERT_FILE=/run/secrets/tls.crt",
		"I18N_HTTP__TLS__KEY_FILE=/run/secrets/tls.key",
	}
	oidcEnv := func(providerURL, redirectURI string) []string {
		return []string{
			"I18N_AUTH__OIDC__ENABLED=true",
			"I18N_AUTH__OIDC__PROVIDER_URL=" + providerURL,
			"I18N_AUTH__OIDC__CLIENT_ID=i18n-server",
			"I18N_AUTH__OIDC__CLIENT_SECRET=secret",
			"I18N_AUTH__OIDC__REDIRECT_URI=" + redirectURI,
		}
	}

	// Plain-http provider in https mode is rejected.
	_, err := loadForTest(t, append(append([]string{}, httpsEnv...),
		oidcEnv("http://idp.example.test", "https://i18n.example.test/v1/auth/oidc/callback")...)...)
	requireErrorCode(t, err, CodeInvalidConfiguration)

	// Plain-http loopback provider in https mode is rejected as well: the
	// development exception belongs to loopback-http mode only.
	_, err = loadForTest(t, append(append([]string{}, httpsEnv...),
		oidcEnv("http://127.0.0.1:9000", "https://i18n.example.test/v1/auth/oidc/callback")...)...)
	requireErrorCode(t, err, CodeInvalidConfiguration)

	// Non-https schemes are rejected.
	_, err = loadForTest(t, append(append([]string{}, httpsEnv...),
		oidcEnv("ftp://idp.example.test", "https://i18n.example.test/v1/auth/oidc/callback")...)...)
	requireErrorCode(t, err, CodeInvalidValue)

	// Non-absolute URLs are rejected.
	_, err = loadForTest(t, append(append([]string{}, httpsEnv...),
		oidcEnv("idp.example.test", "https://i18n.example.test/v1/auth/oidc/callback")...)...)
	requireErrorCode(t, err, CodeInvalidValue)

	// Redirect URI fragments and userinfo are rejected.
	_, err = loadForTest(t, append(append([]string{}, httpsEnv...),
		oidcEnv("https://idp.example.test", "https://i18n.example.test/v1/auth/oidc/callback#frag")...)...)
	requireErrorCode(t, err, CodeInvalidValue)
	_, err = loadForTest(t, append(append([]string{}, httpsEnv...),
		oidcEnv("https://idp.example.test", "https://user@i18n.example.test/v1/auth/oidc/callback")...)...)
	requireErrorCode(t, err, CodeInvalidValue)

	// Loopback-http development mode accepts a loopback fake provider and a
	// loopback redirect URI over plain http.
	cfg := mustLoad(t,
		"I18N_HTTP__MODE=loopback-http",
		"I18N_HTTP__ADDR=127.0.0.1:8080",
		"I18N_AUTH__OIDC__ENABLED=true",
		"I18N_AUTH__OIDC__PROVIDER_URL=http://127.0.0.1:9000",
		"I18N_AUTH__OIDC__CLIENT_ID=i18n-server",
		"I18N_AUTH__OIDC__CLIENT_SECRET=secret",
		"I18N_AUTH__OIDC__REDIRECT_URI=http://127.0.0.1:8080/v1/auth/oidc/callback",
	)
	if !cfg.Auth.OIDC.Enabled {
		t.Error("loopback-http OIDC config did not load")
	}

	// Loopback-http mode still rejects a non-loopback plain-http provider.
	_, err = loadForTest(t,
		"I18N_HTTP__MODE=loopback-http",
		"I18N_HTTP__ADDR=127.0.0.1:8080",
		"I18N_AUTH__OIDC__ENABLED=true",
		"I18N_AUTH__OIDC__PROVIDER_URL=http://idp.example.test",
		"I18N_AUTH__OIDC__CLIENT_ID=i18n-server",
		"I18N_AUTH__OIDC__CLIENT_SECRET=secret",
		"I18N_AUTH__OIDC__REDIRECT_URI=http://127.0.0.1:8080/v1/auth/oidc/callback",
	)
	requireErrorCode(t, err, CodeInvalidConfiguration)

	// Non-loopback plain HTTP cannot enable OIDC (SEC-003 disables
	// interactive authentication there).
	_, err = loadForTest(t,
		"I18N_HTTP__MODE=non-loopback-http",
		"I18N_HTTP__ADDR=0.0.0.0:8080",
		"I18N_AUTH__OIDC__ENABLED=true",
		"I18N_AUTH__OIDC__PROVIDER_URL=https://idp.example.test",
		"I18N_AUTH__OIDC__CLIENT_ID=i18n-server",
		"I18N_AUTH__OIDC__CLIENT_SECRET=secret",
		"I18N_AUTH__OIDC__REDIRECT_URI=https://i18n.example.test/v1/auth/oidc/callback",
	)
	requireErrorCode(t, err, CodeInvalidConfiguration)
}

// TestOIDCConfigSecretFileRules proves the client secret resolves through the
// ADR-0003 secret-file layer and that scalar-plus-file at one layer is
// rejected.
func TestOIDCConfigSecretFileRules(t *testing.T) {
	t.Parallel()
	httpsEnv := []string{
		"I18N_HTTP__MODE=https",
		"I18N_HTTP__ADDR=127.0.0.1:8443",
		"I18N_HTTP__TLS__CERT_FILE=/run/secrets/tls.crt",
		"I18N_HTTP__TLS__KEY_FILE=/run/secrets/tls.key",
		"I18N_AUTH__OIDC__ENABLED=true",
		"I18N_AUTH__OIDC__PROVIDER_URL=https://idp.example.test",
		"I18N_AUTH__OIDC__CLIENT_ID=i18n-server",
		"I18N_AUTH__OIDC__REDIRECT_URI=https://i18n.example.test/v1/auth/oidc/callback",
	}
	secretPath := writeSecretFile(t, "oidc-secret", "file-secret")
	cfg := mustLoad(t, append(append([]string{}, httpsEnv...), "I18N_AUTH__OIDC__CLIENT_SECRET_FILE="+secretPath)...)
	if cfg.Auth.OIDC.ClientSecret != "file-secret" || cfg.Auth.OIDC.ClientSecretFile != secretPath {
		t.Errorf("OIDC secret resolution = %+v", cfg.Auth.OIDC)
	}

	// Scalar and file at the same layer are mutually exclusive.
	_, err := loadForTest(t, append(append([]string{}, httpsEnv...),
		"I18N_AUTH__OIDC__CLIENT_SECRET=scalar",
		"I18N_AUTH__OIDC__CLIENT_SECRET_FILE="+secretPath)...)
	requireErrorCode(t, err, CodeMutuallyExclusive)
}

// TestOIDCConfigRedaction proves the client secret never appears in printed
// effective configuration while its file path stays visible.
func TestOIDCConfigRedaction(t *testing.T) {
	t.Parallel()
	cfg := mustLoad(t,
		"I18N_HTTP__MODE=https",
		"I18N_HTTP__ADDR=127.0.0.1:8443",
		"I18N_HTTP__TLS__CERT_FILE=/run/secrets/tls.crt",
		"I18N_HTTP__TLS__KEY_FILE=/run/secrets/tls.key",
		"I18N_AUTH__OIDC__ENABLED=true",
		"I18N_AUTH__OIDC__PROVIDER_URL=https://idp.example.test",
		"I18N_AUTH__OIDC__CLIENT_ID=i18n-server",
		"I18N_AUTH__OIDC__CLIENT_SECRET=super-secret-value",
		"I18N_AUTH__OIDC__REDIRECT_URI=https://i18n.example.test/v1/auth/oidc/callback",
	)
	redacted := cfg.EffectiveRedacted()
	if redacted.Auth.OIDC.ClientSecret != RedactedPlaceholder {
		t.Errorf("redacted ClientSecret = %q, want %q", redacted.Auth.OIDC.ClientSecret, RedactedPlaceholder)
	}
	if cfg.Auth.OIDC.ClientSecret != "super-secret-value" {
		t.Error("EffectiveRedacted mutated the receiver")
	}
	printed, err := cfg.MarshalEffectiveJSON()
	if err != nil {
		t.Fatalf("MarshalEffectiveJSON: %v", err)
	}
	if strings.Contains(string(printed), "super-secret-value") {
		t.Error("printed effective config leaks the OIDC client secret")
	}
	if !strings.Contains(string(printed), RedactedPlaceholder) {
		t.Error("printed effective config lacks the redaction placeholder")
	}
	if !strings.Contains(string(printed), `"oidc"`) {
		t.Error("printed effective config lacks the oidc section")
	}
}

// TestOIDCStartRateLimitDefaults proves the dedicated OIDC start bucket
// defaults match docs/contract/defaults-v1.json rateLimits.oidcStartPerIp
// (60/min, burst 20) even when OIDC is disabled, so the printed effective
// configuration is stable.
func TestOIDCStartRateLimitDefaults(t *testing.T) {
	t.Parallel()
	cfg := mustLoad(t)
	if cfg.Auth.OIDC.StartRateLimit.PerIPPerMinute != DefaultOIDCStartPerIPPerMinute ||
		cfg.Auth.OIDC.StartRateLimit.PerIPBurst != DefaultOIDCStartPerIPBurst {
		t.Errorf("default OIDC start rate limit = %+v, want %d/%d",
			cfg.Auth.OIDC.StartRateLimit, DefaultOIDCStartPerIPPerMinute, DefaultOIDCStartPerIPBurst)
	}
	if DefaultOIDCStartPerIPPerMinute != 60 || DefaultOIDCStartPerIPBurst != 20 {
		t.Errorf("OIDC start defaults = %d/%d, want 60/20 per defaults-v1.json",
			DefaultOIDCStartPerIPPerMinute, DefaultOIDCStartPerIPBurst)
	}
}

// TestOIDCStartRateLimitFromEnvironment proves the canonical environment
// bindings land on the resolved configuration.
func TestOIDCStartRateLimitFromEnvironment(t *testing.T) {
	t.Parallel()
	cfg := mustLoad(t,
		"I18N_AUTH__OIDC__START_RATE_LIMIT__PER_IP_PER_MINUTE=91",
		"I18N_AUTH__OIDC__START_RATE_LIMIT__PER_IP_BURST=31",
	)
	if cfg.Auth.OIDC.StartRateLimit.PerIPPerMinute != 91 || cfg.Auth.OIDC.StartRateLimit.PerIPBurst != 31 {
		t.Errorf("OIDC start rate limit = %+v, want 91/31", cfg.Auth.OIDC.StartRateLimit)
	}
}

// TestOIDCStartRateLimitFromYAML proves the auth.oidc.startRateLimit YAML
// schema decodes through the strict count path.
func TestOIDCStartRateLimitFromYAML(t *testing.T) {
	t.Parallel()
	cfg := mustLoadWithYAML(t, `
auth:
  oidc:
    startRateLimit:
      perIpPerMinute: 92
      perIpBurst: 32
`)
	if cfg.Auth.OIDC.StartRateLimit.PerIPPerMinute != 92 || cfg.Auth.OIDC.StartRateLimit.PerIPBurst != 32 {
		t.Errorf("OIDC start rate limit = %+v, want 92/32", cfg.Auth.OIDC.StartRateLimit)
	}

	// Non-integer forms are rejected at decode time.
	for _, yaml := range []string{
		"auth:\n  oidc:\n    startRateLimit:\n      perIpPerMinute: 1.5\n",
		"auth:\n  oidc:\n    startRateLimit:\n      perIpPerMinute: \"92\"\n",
		"auth:\n  oidc:\n    startRateLimit:\n      perIpPerMinute: -3\n",
	} {
		_, err := loadWithYAML(t, yaml)
		requireErrorCode(t, err, CodeInvalidValue)
	}

	// Zero parses as a count but fails the positive-value validation.
	_, err := loadWithYAML(t, "auth:\n  oidc:\n    startRateLimit:\n      perIpBurst: 0\n")
	requireErrorCode(t, err, CodeInvalidConfiguration)
}

// TestOIDCStartRateLimitValidation proves the bucket must be positive in both
// layers, whether OIDC is enabled or not (the bucket is always validated like
// the login buckets).
func TestOIDCStartRateLimitValidation(t *testing.T) {
	t.Parallel()
	// Unparseable values fail at decode time.
	for _, env := range [][]string{
		{"I18N_AUTH__OIDC__START_RATE_LIMIT__PER_IP_PER_MINUTE=-1"},
		{"I18N_AUTH__OIDC__START_RATE_LIMIT__PER_IP_BURST=-5"},
		{"I18N_AUTH__OIDC__START_RATE_LIMIT__PER_IP_PER_MINUTE=abc"},
	} {
		_, err := loadForTest(t, env...)
		requireErrorCode(t, err, CodeInvalidValue)
	}

	// Zero parses as a count but fails the positive-value validation, in both
	// layers and whether OIDC is enabled or not.
	for _, env := range [][]string{
		{"I18N_AUTH__OIDC__START_RATE_LIMIT__PER_IP_PER_MINUTE=0"},
		{"I18N_AUTH__OIDC__START_RATE_LIMIT__PER_IP_BURST=0"},
	} {
		_, err := loadForTest(t, env...)
		requireErrorCode(t, err, CodeInvalidConfiguration)
	}
	_, err := loadWithYAML(t, "auth:\n  oidc:\n    startRateLimit:\n      perIpPerMinute: 0\n")
	requireErrorCode(t, err, CodeInvalidConfiguration)

	// An enabled OIDC configuration with a zeroed bucket is rejected too.
	_, err = loadForTest(t,
		"I18N_HTTP__MODE=https",
		"I18N_HTTP__ADDR=127.0.0.1:8443",
		"I18N_HTTP__TLS__CERT_FILE=/run/secrets/tls.crt",
		"I18N_HTTP__TLS__KEY_FILE=/run/secrets/tls.key",
		"I18N_AUTH__OIDC__ENABLED=true",
		"I18N_AUTH__OIDC__PROVIDER_URL=https://idp.example.test",
		"I18N_AUTH__OIDC__CLIENT_ID=i18n-server",
		"I18N_AUTH__OIDC__CLIENT_SECRET=secret",
		"I18N_AUTH__OIDC__REDIRECT_URI=https://i18n.example.test/v1/auth/oidc/callback",
		"I18N_AUTH__OIDC__START_RATE_LIMIT__PER_IP_BURST=0",
	)
	requireErrorCode(t, err, CodeInvalidConfiguration)
}

// TestOIDCProviderURLFragmentUserinfoRules proves the provider URL refuses
// fragment and userinfo components exactly like the redirect URI (P1-004
// review, UX minor 3): both URLs are embedded in browser-facing redirects.
func TestOIDCProviderURLFragmentUserinfoRules(t *testing.T) {
	t.Parallel()
	base := []string{
		"I18N_HTTP__MODE=https",
		"I18N_HTTP__ADDR=127.0.0.1:8443",
		"I18N_HTTP__TLS__CERT_FILE=/run/secrets/tls.crt",
		"I18N_HTTP__TLS__KEY_FILE=/run/secrets/tls.key",
		"I18N_AUTH__OIDC__ENABLED=true",
		"I18N_AUTH__OIDC__CLIENT_ID=i18n-server",
		"I18N_AUTH__OIDC__CLIENT_SECRET=secret",
		"I18N_AUTH__OIDC__REDIRECT_URI=https://i18n.example.test/v1/auth/oidc/callback",
	}
	for _, providerURL := range []string{
		"https://idp.example.test#frag",
		"https://user@idp.example.test",
		"https://user:pass@idp.example.test",
	} {
		env := append(append([]string{}, base...), "I18N_AUTH__OIDC__PROVIDER_URL="+providerURL)
		_, err := loadForTest(t, env...)
		requireErrorCode(t, err, CodeInvalidValue)
	}

	// The same restrictions apply in loopback-http mode.
	for _, providerURL := range []string{
		"http://127.0.0.1:9000#frag",
		"http://user@127.0.0.1:9000",
	} {
		_, err := loadForTest(t,
			"I18N_HTTP__MODE=loopback-http",
			"I18N_HTTP__ADDR=127.0.0.1:8080",
			"I18N_AUTH__OIDC__ENABLED=true",
			"I18N_AUTH__OIDC__PROVIDER_URL="+providerURL,
			"I18N_AUTH__OIDC__CLIENT_ID=i18n-server",
			"I18N_AUTH__OIDC__CLIENT_SECRET=secret",
			"I18N_AUTH__OIDC__REDIRECT_URI=http://127.0.0.1:8080/v1/auth/oidc/callback",
		)
		requireErrorCode(t, err, CodeInvalidValue)
	}
}
