# ADR-0073: P8-008 deployment encryption and authentication mode certification

- Status: Decided (P8 implementing agent, 2026-12-25); plan-owner ratification pending
- Date: 2026-12-25
- Requirements: SEC-001, SEC-003, CLT-005
- Supersedes: none
- Superseded by: none

## Context

P8-008 requires verifying the deployment encryption and authentication mode
matrix: HTTPS with TLS 1.2+ and Secure/HttpOnly/SameSite cookies plus CSRF;
explicit loopback HTTP development that may omit Secure but retains
HttpOnly/SameSite/CSRF; non-loopback plain HTTP that disables interactive
cookie/SPA authentication and CLI user/OIDC login and permits API-key access
only by explicit insecure opt-in. The implementation already existed
(`internal/identity/http.go` TransportPolicy, `internal/reqscope`
Authenticator with `WithAPIKeyNonLoopbackOptIn`, `internal/config` TLS
validation, `cmd/server` TLS listener); what was missing was the continuous
verification suite the plan names.

## Decision

Add the `deployment_encryption` security suite (five cases, both backends,
kind "security" via cmd/securitysuite) proving the complete matrix on the
real identity HTTP layer and configuration validation:

1. `https_mode_cookie_matrix` — HTTPS login issues the `__Host-`-prefixed
   session cookie with Secure, HttpOnly, SameSite=Lax, Path=/, and no Domain
   attribute.
2. `loopback_mode_cookie_matrix` — the loopback development cookie
   (`i18n_session_dev`) omits Secure but retains HttpOnly and SameSite=Lax;
   CSRF token issuance still demands the session cookie.
3. `non_loopback_disables_interactive_auth` — non-loopback plain HTTP
   refuses interactive login and CSRF issuance with 403 insecure_transport
   and issues no cookie; API-key bearer authentication is refused by default
   (403 insecure_transport) and works only with the ADDITIONAL explicit
   `reqscope.WithAPIKeyNonLoopbackOptIn()` (authenticated requests then
   reach the handler — a missing key is a plain 404).
4. `csrf_enforcement_retained_in_secure_modes` — in both HTTPS and loopback
   modes, cookie-authenticated mutations without a token, with a wrong
   token, or with a cross-origin Origin are refused (403); the valid
   session-bound token passes (200).
5. `tls_min_version_floor` — configuration validation rejects HTTPS TLS
   minimum versions below 1.2 ("1.0", "1.1", "0.9") with a message naming
   the TLS 1.2 floor, maps "1.2"/"1.3" onto `tls.VersionTLS12`/`
   tls.VersionTLS13` (the constants `cmd/server` puts on the listener), and
   refuses TLS settings outside HTTPS mode.

The API-key opt-in finding is notable: the authenticator refuses API keys on
non-loopback plain HTTP by DEFAULT, requiring a second explicit opt-in
beyond the mode itself — stricter than the plan text, and now pinned by
case 3.

## Consequences

- The SEC-003 mode matrix is continuously verified on both backends instead
  of resting on implementation-only claims.
- Credential encryption at rest (internal/secrets), backup encryption
  (internal/backup/encrypted.go, ADR-0068), and audit key rotation
  (internal/audit RotateKey, ADR-0063) remain covered by their own unit and
  conformance evidence referenced here.

## Evidence

- `make security SUITE=deployment_encryption` — all 5 cases PASS on SQLite
  and PostgreSQL with a dispatcher-validated kind "security" envelope.
