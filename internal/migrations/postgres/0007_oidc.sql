-- Migration 0007: OIDC relying-party state (P1-004).
--
-- External identity links map the (issuer, subject) tuple to an existing
-- instance-wide user (AUTH-001, ADR-0018 section 5.1). Mapping is by the
-- tuple, never by email alone: email and profile claims are mutable provider
-- metadata. There is deliberately no auto-provisioning: a link row is
-- created only through the explicit linking primitive (bootstrap is P1-005),
-- and an unknown (issuer, subject) fails closed at login.
--
-- Pending authorization-flow state binds the browser redirect to the server:
-- only the SHA-256 hashes of the 256-bit state and nonce are stored
-- (ADR-0018 section 5.1: state/nonce/PKCE verifier values are hashed at rest
-- and never logged). The PKCE verifier itself is never stored at all: it is
-- derived deterministically from the raw state with a server-held key, so
-- the callback leg recomputes it and only its SHA-256 challenge ever leaves
-- the server in the authorization request. State is single-use (the row is
-- consumed on first presentation) and expires after the fixed 10-minute
-- flow lifetime. browser_binding_hash binds the flow to the initiating
-- browser: the start leg sets a short-lived HttpOnly SameSite=Lax cookie
-- carrying a random 256-bit value and only its SHA-256 hash is stored, and
-- the callback must present the same cookie (constant-time compared) before
-- any code exchange happens. This is the login-CSRF defense: a callback URL
-- captured by an attacker and replayed in a victim's browser carries no
-- valid binding cookie, so no session is issued for the attacker's identity
-- (ADR-0027). return_to is a validated same-origin relative redirect
-- target, not credential material.
--
-- Timestamps are TEXT in RFC3339Nano UTC on every backend, matching the
-- migration history table (ARC-003).

CREATE TABLE oidc_identities (
    issuer TEXT NOT NULL,
    subject TEXT NOT NULL,
    user_id TEXT NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (issuer, subject)
);

CREATE INDEX oidc_identities_user_id ON oidc_identities (user_id);

CREATE TABLE oidc_flow_states (
    state_hash TEXT PRIMARY KEY,
    nonce_hash TEXT NOT NULL,
    browser_binding_hash TEXT NOT NULL,
    return_to TEXT,
    created_at TEXT NOT NULL,
    expires_at TEXT NOT NULL
);

CREATE INDEX oidc_flow_states_expires_at ON oidc_flow_states (expires_at);
