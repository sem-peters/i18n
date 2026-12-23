package main

import (
	"context"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/sempeters/i18n/internal/audit"
	"github.com/sempeters/i18n/internal/config"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/receipts"
	"github.com/sempeters/i18n/internal/secrets"
	"github.com/sempeters/i18n/internal/storage/contract"
)

// identityStack bundles every identity, audit, and shared-write component
// the composition root constructs over the migrated database handle: the
// durable secret store, the durable audit appender and its identity bridge,
// the identity service, the offline bootstrap service, the shared API-008
// idempotency service (P2-001), the public logout handler (P2-001), and the
// combined HTTP handler. The serve path and the offline bootstrap command
// share this one construction so both use the same durable keys and the same
// audit chain.
type identityStack struct {
	secrets     *secrets.Store
	appender    *audit.Appender
	bridge      *audit.IdentityBridge
	service     *identity.Service
	bootstrap   *identity.BootstrapService
	idempotency *idempotency.Service
	// receipts is the P4-003 opaque preview-receipt primitive, constructed
	// here alongside the shared idempotency service so the API composition
	// root (newAPIStack) wires it into the translations service and the
	// retention janitor enforces receipt_records retention (P4-003 fix
	// round, finding 5: no production code constructed receipts.Service, so
	// the real server's preview/validate handlers returned 500 and
	// receipt_records had no retention enforcement).
	receipts *receipts.Service
	logout   *identity.LogoutHandler
	handler  http.Handler
	// identityHandler is the raw P1-003 *identity.Handler (before it is
	// combined with the logout route into handler). The P2-014 composition
	// root uses its RequireCSRF method to wrap cookie-authenticated API
	// mutations (ADR-0035 section 7); the combined handler does not expose it.
	identityHandler *identity.Handler
}

// newIdentityHandler builds the P1-003 identity HTTP layer (local login and
// the session-bound CSRF token endpoint) plus, when auth.oidc.enabled is set,
// the P1-004 OIDC browser routes (oidcStart/oidcCallback) over the migrated
// database handle. It is the serve-path view of newIdentityStack: the handler
// is all the HTTP server needs.
//
// The ctx parameter is the long-lived run context (NOT the startup context,
// which is canceled once the listener opens): when OIDC is enabled it drives
// the flow-state janitor goroutine for the lifetime of the process.
func newIdentityHandler(ctx context.Context, cfg config.Config, handle *contract.Handle) (http.Handler, error) {
	stack, err := newIdentityStack(ctx, cfg, handle)
	if err != nil {
		return nil, err
	}
	return stack.handler, nil
}

// newIdentityStack constructs the full identity and audit stack (P1-005).
//
// Durable key management: the Argon2id password-hash pepper (ADR-0018
// section 4), the OIDC PKCE derivation key (ADR-0018 section 5.1), the audit
// HMAC key (ADR-0014), and the bootstrap-credential HMAC key (ADR-0018
// section 6) are all loaded from — or generated once and persisted to — the
// instance_secrets table through the internal/secrets store. This replaces
// the ephemeral per-boot keys P1-003/P1-004 used: a restart now sees the same
// key material, so stored password hashes survive restarts and in-flight OIDC
// flows keep verifying. When secrets.masterKeyFile is configured, the
// material is encrypted at rest with AES-256-GCM under that
// operator-provided key-encryption key; without it the material is stored
// encoded and a warning is logged (SEC-003 operator risk).
//
// Durable audit: the identity service's AuditRecorder is the audit package's
// IdentityBridge over the durable Appender, replacing the P1-003
// NoopAuditRecorder. Login, session, and OIDC contract events append durable
// hash-chained rows; the bootstrap service uses the bridge's transactional
// port so the minimal bootstrap/recovery append commits atomically with the
// identity mutation (ADR-0018 section 6, ADR-0019 section 3).
//
// OIDC discovery runs at construction: an enabled but unreachable or
// misconfigured provider fails startup before the listener opens rather than
// surfacing as a runtime surprise on the first login attempt. The provider
// HTTP client carries an explicit 15-second timeout so a hung provider cannot
// hold callback goroutines indefinitely (P1-004 review, Perf minor 1).
func newIdentityStack(ctx context.Context, cfg config.Config, handle *contract.Handle) (*identityStack, error) {
	policy, err := identity.NewTransportPolicy(identity.TransportMode(cfg.HTTP.Mode))
	if err != nil {
		return nil, fmt.Errorf("identity transport policy: %w", err)
	}

	// Durable key loading is startup work, so it runs on a bounded background
	// context rather than the long-lived run ctx: the run context may already
	// be canceled during a shutdown race (and is canceled by construction in
	// several composition-root tests), while key material must still load so
	// startup either completes fully or fails with a real error. The OIDC
	// janitor below still uses the run ctx, because it is a lifetime
	// goroutine.
	keyCtx, cancelKeys := context.WithTimeout(context.Background(), cfg.Database.StartupTimeout)
	defer cancelKeys()

	// Durable secret store, optionally encrypted at rest under the
	// operator-provided KEK (secrets.masterKeyFile).
	secretOptions := []secrets.StoreOption{}
	if cfg.Secrets.MasterKeyFile != "" {
		kek, err := readKEKFile(cfg.Secrets.MasterKeyFile)
		if err != nil {
			return nil, fmt.Errorf("read secrets master key: %w", err)
		}
		secretOptions = append(secretOptions, secrets.WithKEK(kek))
	}
	secretStore, err := secrets.NewStore(handle, handle.Backend, secretOptions...)
	if err != nil {
		return nil, fmt.Errorf("construct secret store: %w", err)
	}
	if !secretStore.ReportsEncrypted() {
		slog.Warn("no secrets.masterKeyFile configured; durable key material (password pepper, OIDC PKCE key, audit HMAC key, bootstrap credential key) is stored encoded but unencrypted in the database — SEC-003 permits this at the operator's risk; configure secrets.masterKeyFile to encrypt it at rest")
	}

	// Durable password-hash pepper (replaces the P1-003 ephemeral per-boot
	// pepper).
	pepper, err := secretStore.LoadOrCreate(keyCtx, secrets.NamePasswordPepper, 32)
	if err != nil {
		return nil, fmt.Errorf("load durable password pepper: %w", err)
	}
	hasher, err := identity.NewHasher(identity.DefaultHashParams(), pepper)
	if err != nil {
		return nil, fmt.Errorf("construct password hasher: %w", err)
	}

	// Durable audit appender. The HMAC key material lives in the secrets
	// store under a name derived from the key_id (audit.KeySecretName), and
	// the key source looks it up per key — so a future P7-003 key rotation
	// registers a new key_id with its own material row instead of every key
	// silently sharing one closure (review M2). EnsureActiveKey registers the
	// audit_keys metadata row first; the material is then provisioned under
	// the returned key_id before any append can reference it.
	keySource := audit.KeyMaterialSourceFunc(func(ctx context.Context, keyID string) ([]byte, error) {
		return secretStore.Load(ctx, audit.KeySecretName(keyID))
	})
	appender, err := audit.NewAppender(handle, handle.Backend, keySource)
	if err != nil {
		return nil, fmt.Errorf("construct audit appender: %w", err)
	}
	auditKeyID, err := appender.EnsureActiveKey(keyCtx)
	if err != nil {
		return nil, fmt.Errorf("ensure audit key: %w", err)
	}
	if _, err := secretStore.LoadOrCreate(keyCtx, audit.KeySecretName(auditKeyID), 32); err != nil {
		return nil, fmt.Errorf("provision durable audit HMAC key: %w", err)
	}
	// P2-013 R3 MAJOR: warm the appender's key-material cache at startup so
	// direct AppendTx callers (IdentityBridge.AppendAuditTx in
	// bootstrap/recovery, AccessBridge.AppendAccessAuditTx in request-path
	// delegation mutations) never face a cold-cache pool read inside a
	// caller-opened transaction at MaxOpenConns(1). Warn on failure rather
	// than failing startup — the cache self-heals on the first successful
	// Append (which pre-loads before opening its own tx).
	if err := appender.WarmKeyCache(keyCtx); err != nil {
		slog.Warn("audit key cache warmup failed; first direct AppendTx may be slow", "error", err)
	}
	slog.Info("durable audit appender ready", "keyId", auditKeyID)
	bridge := audit.NewIdentityBridge(appender, func(err error) {
		slog.Error("durable audit append failed", "error", err)
	})

	// Durable bootstrap-credential HMAC key (ADR-0018 section 6: only a
	// keyed hash of the one-time credential is stored).
	bootstrapKey, err := secretStore.LoadOrCreate(keyCtx, secrets.NameBootstrapCredential, 32)
	if err != nil {
		return nil, fmt.Errorf("load durable bootstrap credential key: %w", err)
	}

	serviceOptions := []identity.ServiceOption{
		identity.WithAuditRecorder(bridge),
	}
	var oidcStore *identity.OIDCStore
	if cfg.Auth.OIDC.Enabled {
		// Durable OIDC PKCE derivation key (replaces the P1-004 ephemeral
		// per-boot key).
		pkceKey, err := secretStore.LoadOrCreate(keyCtx, secrets.NameOIDCPKCE, 32)
		if err != nil {
			return nil, fmt.Errorf("load durable OIDC PKCE key: %w", err)
		}
		discoveryCtx, cancelDiscovery := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancelDiscovery()
		oidcClient, err := identity.NewOIDCClient(discoveryCtx, identity.OIDCConfig{
			Issuer:       cfg.Auth.OIDC.ProviderURL,
			ClientID:     cfg.Auth.OIDC.ClientID,
			ClientSecret: cfg.Auth.OIDC.ClientSecret,
			RedirectURI:  cfg.Auth.OIDC.RedirectURI,
		},
			identity.WithOIDCPKCEKey(pkceKey),
			// Explicit production timeout: a hung provider must not hold
			// callback goroutines indefinitely (P1-004 review, F6).
			identity.WithOIDCHTTPClient(&http.Client{Timeout: 15 * time.Second}),
		)
		if err != nil {
			return nil, fmt.Errorf("construct OIDC client: %w", err)
		}
		serviceOptions = append(serviceOptions, identity.WithOIDCClient(oidcClient))
		slog.Info("OIDC sign-in enabled", "issuer", cfg.Auth.OIDC.ProviderURL, "clientId", cfg.Auth.OIDC.ClientID, "redirectUri", cfg.Auth.OIDC.RedirectURI)
	}
	service, err := identity.NewService(handle, handle.Backend, hasher, identity.SessionConfig{
		IdleTimeout:      cfg.Auth.Session.IdleTimeout,
		AbsoluteTimeout:  cfg.Auth.Session.AbsoluteTimeout,
		RotationInterval: cfg.Auth.Session.RotationInterval,
		CSRFTokenTTL:     identity.DefaultCSRFTokenTTL,
	}, serviceOptions...)
	if err != nil {
		return nil, fmt.Errorf("construct identity service: %w", err)
	}
	if cfg.Auth.OIDC.Enabled {
		// The bootstrap service shares the service's own OIDC store (same
		// clock, same table access) for the OIDC-administrator link.
		oidcStore = service.OIDCStore()
		// P1-004 review, F5: operators enabling OIDC per the configuration
		// docs would otherwise dead-end every sign-in with no explanation.
		// Identity linking is available through the offline bootstrap command.
		slog.Info("OIDC identity linking is available through the offline bootstrap command (server bootstrap --oidc-issuer ... --oidc-subject ...)")
		// P1-004 review, F3: abandoned flow rows are deleted only on consume,
		// so a periodic janitor bounds oidc_flow_states growth. It runs once
		// at boot and then on the fixed interval until ctx is canceled.
		go service.RunOIDCFlowStateJanitor(ctx, identity.DefaultOIDCFlowStateJanitorInterval, func(err error) {
			slog.Warn("OIDC flow-state janitor cleanup failed", "error", err)
		})
	}

	bootstrapService, err := identity.NewBootstrapService(
		handle, handle.Backend,
		service.Users(), service.Sessions(), service.Hasher(),
		oidcStore, bridge, bootstrapKey,
	)
	if err != nil {
		return nil, fmt.Errorf("construct bootstrap service: %w", err)
	}

	limiter, err := identity.NewLoginRateLimiter(identity.LoginRateLimitConfig{
		PerIPPerMinute:      cfg.Auth.LoginRateLimit.PerIPPerMinute,
		PerIPBurst:          cfg.Auth.LoginRateLimit.PerIPBurst,
		PerAccountPerMinute: cfg.Auth.LoginRateLimit.PerAccountPerMinute,
		PerAccountBurst:     cfg.Auth.LoginRateLimit.PerAccountBurst,
	}, nil)
	if err != nil {
		return nil, fmt.Errorf("construct login rate limiter: %w", err)
	}
	handlerOptions := []identity.HandlerOption{}
	if cfg.Auth.OIDC.Enabled {
		// The OIDC start route charges a dedicated per-IP bucket
		// (defaults-v1.json rateLimits.oidcStartPerIp) so anonymous redirect
		// generation cannot exhaust the shared login bucket (P1-004 review,
		// F2/defaults reconciliation).
		startLimiter, err := identity.NewIPRateLimiter(
			cfg.Auth.OIDC.StartRateLimit.PerIPPerMinute,
			cfg.Auth.OIDC.StartRateLimit.PerIPBurst,
			nil,
		)
		if err != nil {
			return nil, fmt.Errorf("construct OIDC start rate limiter: %w", err)
		}
		handlerOptions = append(handlerOptions, identity.WithOIDCStartRateLimiter(startLimiter))
	}
	handler, err := identity.NewHandler(service, policy, limiter, handlerOptions...)
	if err != nil {
		return nil, fmt.Errorf("construct identity handler: %w", err)
	}

	// P2-001 activates the public localLogout route on the production mux,
	// which requires the shared API-008 idempotency primitive to exist first.
	// The primitive is constructed here at the composition root with the
	// configured retentions (P1-001 retention.idempotencySeconds and
	// retention.jobResultSeconds): configuration validation already enforces
	// the 400/30-day minima and their ordering, and idempotency.Policy.Validate
	// re-checks them. The single-flight wait and summary bound stay at the
	// defaults-v1.json values. Later public write tasks (P2-002 onward) reuse
	// this one service.
	idemPolicy := idempotency.DefaultPolicy()
	idemPolicy.IdempotencyRetention = cfg.Retention.Idempotency
	idemPolicy.JobResultRetention = cfg.Retention.JobResult
	idemService, err := idempotency.NewService(handle, handle.Backend, idemPolicy)
	if err != nil {
		return nil, fmt.Errorf("construct idempotency service: %w", err)
	}
	// P4-003 fix round (finding 5): the production composition root must
	// construct the receipts primitive — the preview/validate handlers fail
	// closed with a coded 500 without it. The receipt validity is the fixed
	// 900 seconds (never configured); the record retention horizon comes from
	// the configured idempotency retention at cleanup time.
	receiptService, err := receipts.NewService(handle, handle.Backend)
	if err != nil {
		return nil, fmt.Errorf("construct receipts service: %w", err)
	}
	logoutHandler, err := identity.NewLogoutHandler(handle, handle.Backend, service, policy, idemService,
		identity.WithLogoutAuditRecorder(bridge))
	if err != nil {
		return nil, fmt.Errorf("construct logout handler: %w", err)
	}

	// P2-001 review round 1, F3: production retention enforcement. The
	// 400-day retention is decided at request time but was never enforced on
	// storage — idempotency_records and logout_replay_records grew without
	// bound. This janitor runs one cleanup at boot and then on every interval
	// tick, mirroring the OIDC flow-state janitor above. Cleanup failures are
	// logged and never stop the loop: a transient database error must not
	// permanently disable hygiene. Expiry decisions never depend on the row
	// being present (they derive from the ULID timestamp), so cleanup never
	// makes an expired key executable or replayable again. P4-003 fix round
	// (finding 5): the janitor also enforces receipt_records retention —
	// receipt metadata is retained for the configured idempotency retention
	// PAST its fixed 900-second validity (the cleanup horizon is now minus
	// the retention), and validity decisions never depend on row presence, so
	// cleanup never makes an expired receipt usable.
	go runIdempotencyRetentionJanitor(ctx, idemService, receiptService, logoutHandler, cfg.Retention.Idempotency, identity.DefaultIdempotencyJanitorInterval, func(err error) {
		slog.Warn("idempotency retention janitor cleanup failed", "error", err)
	})

	// The P1-003 identity handler deliberately never carried a logout route —
	// the P1-003/P1-004 suites assert that Phase-1 absence against
	// Handler.Routes() directly — so P2-001 mounts the logout handler
	// alongside it here at the composition root instead of inside
	// Handler.Routes(). The exact-path pattern wins over the subtree
	// fallthrough for every method, so /v1/auth/logout reaches the logout
	// handler (405 on wrong methods, matching the registered-path convention
	// the OIDC suite asserts) and every other /v1/auth/* request keeps its
	// P1-003/P1-004 behavior.
	authMux := http.NewServeMux()
	authMux.Handle(identity.LogoutRoute, logoutHandler.Routes())
	authMux.Handle("/", handler.Routes())
	return &identityStack{
		secrets:         secretStore,
		appender:        appender,
		bridge:          bridge,
		service:         service,
		bootstrap:       bootstrapService,
		idempotency:     idemService,
		receipts:        receiptService,
		logout:          logoutHandler,
		handler:         authMux,
		identityHandler: handler,
	}, nil
}

// runIdempotencyRetentionJanitor periodically deletes expired idempotency
// records, logout replay proofs, and expired receipt records until ctx is
// canceled (P2-001 review round 1, F3; P4-003 fix round, finding 5). It runs
// one cleanup immediately (boot time) and then on every interval tick,
// mirroring the OIDC flow-state janitor pattern. Cleanup failures are
// reported through onError (nil drops them) and never stop the loop. Expiry
// decisions never depend on row presence — they derive from the ULID
// timestamp (idempotency) or the stored issued_at/expires_at (receipts) — so
// cleanup never makes an expired key or receipt executable again.
//
// The receipt cleanup horizon is now minus the configured idempotency
// retention: receipt metadata is retained for that retention PAST its fixed
// 900-second validity (retention never extends validity), and the store's
// bounded-batch CleanupExpired does the deletion.
func runIdempotencyRetentionJanitor(ctx context.Context, idem *idempotency.Service, receiptService *receipts.Service, logout *identity.LogoutHandler, receiptRetention time.Duration, interval time.Duration, onError func(error)) {
	if interval <= 0 {
		return
	}
	run := func() {
		now := time.Now().UTC()
		if _, err := idem.Store().CleanupExpired(ctx, now); err != nil && onError != nil {
			onError(fmt.Errorf("idempotency_records cleanup: %w", err))
		}
		if _, err := logout.CleanupExpiredLogoutProofs(ctx, now); err != nil && onError != nil {
			onError(fmt.Errorf("logout_replay_records cleanup: %w", err))
		}
		if receiptService != nil {
			if _, err := receiptService.Store().CleanupExpired(ctx, now.Add(-receiptRetention)); err != nil && onError != nil {
				onError(fmt.Errorf("receipt_records cleanup: %w", err))
			}
		}
	}
	run()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run()
		}
	}
}

// readKEKFile reads and validates the secrets master key (KEK) file: it must
// be a regular file, must not be a symlink, and must have mode 0600 or
// stricter on POSIX (the ADR-0003 secret-file rules). The content is 64
// lowercase hexadecimal characters encoding the 32-byte AES-256 key, with one
// optional trailing LF/CRLF. The key material never appears in error messages.
func readKEKFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("cannot stat KEK file %q: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("KEK file %q must not be a symlink", path)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("KEK file %q must be a regular file", path)
	}
	if runtime.GOOS != "windows" {
		if perm := info.Mode().Perm(); perm&^0o600 != 0 {
			return nil, fmt.Errorf("KEK file %q has mode %04o; mode 0600 or stricter is required", path, perm)
		}
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("cannot read KEK file %q: %w", path, err)
	}
	text := strings.TrimSuffix(string(content), "\n")
	text = strings.TrimSuffix(text, "\r")
	if len(text) != 64 {
		return nil, fmt.Errorf("KEK file %q must hold exactly 64 hexadecimal characters (32 bytes)", path)
	}
	kek, err := hex.DecodeString(text)
	if err != nil {
		return nil, fmt.Errorf("KEK file %q is not valid lowercase hexadecimal", path)
	}
	if text != strings.ToLower(text) {
		return nil, fmt.Errorf("KEK file %q must use lowercase hexadecimal", path)
	}
	return kek, nil
}
