package identity

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/testutil"
)

// newSessionFixture builds a session store and a user to own sessions.
func newSessionFixture(t *testing.T, db DB, backend contract.Backend, clock *testutil.ManualClock, cfg SessionConfig) (*SessionStore, User) {
	t.Helper()
	ctx := context.Background()
	users := NewUserStore(db, backend, WithUserClock(clock.Now))
	hasher := newTestHasher(t)
	hash, err := hasher.Hash("correct-horse-42")
	if err != nil {
		t.Fatalf("Hash: %v", err)
	}
	user, err := users.Create(ctx, "session@example.test", "Session User", hash)
	if err != nil {
		t.Fatalf("Create user: %v", err)
	}
	return NewSessionStore(db, backend, cfg, WithSessionClock(clock.Now)), user
}

func TestSessionCreateAndValidate(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		clock := newManualClock()
		cfg := fastSessionConfig()
		store, user := newSessionFixture(t, db, backend, clock, cfg)

		session, rawID, err := store.Create(ctx, user.ID)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if len(rawID) != 43 {
			t.Errorf("raw session ID length = %d, want 43 (256 bits base64url)", len(rawID))
		}
		if session.State != StateActive {
			t.Errorf("state = %q, want active", session.State)
		}
		if session.IDHash == rawID || session.IDHash != hashToken(rawID) {
			t.Error("stored ID hash is not the SHA-256 hash of the raw ID")
		}
		if !session.IdleExpiresAt.Equal(clock.Now().Add(cfg.IdleTimeout)) {
			t.Errorf("IdleExpiresAt = %v, want now+idle", session.IdleExpiresAt)
		}
		if !session.AbsoluteExpiresAt.Equal(clock.Now().Add(cfg.AbsoluteTimeout)) {
			t.Errorf("AbsoluteExpiresAt = %v, want now+absolute", session.AbsoluteExpiresAt)
		}

		// Only the hash is stored: the raw ID must not appear in the row.
		var storedHash string
		if err := db.QueryRowContext(ctx, backend.Rebind("SELECT id_hash FROM sessions WHERE id_hash = ?"), hashToken(rawID)).Scan(&storedHash); err != nil {
			t.Fatalf("read stored session: %v", err)
		}

		validated, err := store.Validate(ctx, rawID)
		if err != nil {
			t.Fatalf("Validate: %v", err)
		}
		if validated.IDHash != session.IDHash || validated.UserID != user.ID {
			t.Errorf("Validate = %+v, want the created session", validated)
		}

		if _, err := store.Validate(ctx, "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"); !errors.Is(err, ErrSessionNotFound) {
			t.Errorf("Validate(unknown) error = %v, want ErrSessionNotFound", err)
		}
	})
}

func TestSessionValidateRefreshesIdleExpiry(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		clock := newManualClock()
		cfg := fastSessionConfig()
		store, user := newSessionFixture(t, db, backend, clock, cfg)
		_, rawID, err := store.Create(ctx, user.ID)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		// Advance half the idle window; validation refreshes it.
		clock.Set(clock.Now().Add(cfg.IdleTimeout / 2))
		if _, err := store.Validate(ctx, rawID); err != nil {
			t.Fatalf("Validate: %v", err)
		}
		var idleExpires string
		if err := db.QueryRowContext(ctx, backend.Rebind("SELECT idle_expires_at FROM sessions WHERE id_hash = ?"), hashToken(rawID)).Scan(&idleExpires); err != nil {
			t.Fatalf("read idle_expires_at: %v", err)
		}
		parsed, err := parseTimestamp(idleExpires)
		if err != nil {
			t.Fatalf("parse idle_expires_at: %v", err)
		}
		want := clock.Now().Add(cfg.IdleTimeout)
		if !parsed.Equal(want) {
			t.Errorf("idle_expires_at = %v, want %v after refresh", parsed, want)
		}
	})
}

func TestSessionIdleExpiry(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		clock := newManualClock()
		cfg := fastSessionConfig()
		store, user := newSessionFixture(t, db, backend, clock, cfg)
		_, rawID, err := store.Create(ctx, user.ID)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		// Advance past the idle window without activity.
		clock.Set(clock.Now().Add(cfg.IdleTimeout + time.Second))
		if _, err := store.Validate(ctx, rawID); !errors.Is(err, ErrSessionExpired) {
			t.Errorf("Validate past idle expiry error = %v, want ErrSessionExpired", err)
		}
		// The row is marked expired (terminal state).
		var state string
		if err := db.QueryRowContext(ctx, backend.Rebind("SELECT state FROM sessions WHERE id_hash = ?"), hashToken(rawID)).Scan(&state); err != nil {
			t.Fatalf("read state: %v", err)
		}
		if state != string(StateExpired) {
			t.Errorf("state = %q, want expired", state)
		}
		// A later validation still reports expired, not active.
		if _, err := store.Validate(ctx, rawID); !errors.Is(err, ErrSessionExpired) {
			t.Errorf("Validate(expired) error = %v, want ErrSessionExpired", err)
		}
	})
}

func TestSessionAbsoluteExpiry(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		clock := newManualClock()
		cfg := fastSessionConfig()
		store, user := newSessionFixture(t, db, backend, clock, cfg)
		_, rawID, err := store.Create(ctx, user.ID)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		// Stay active (validate within each idle window) until the absolute
		// expiry passes.
		for i := 0; i < 30; i++ {
			clock.Set(clock.Now().Add(cfg.IdleTimeout / 2))
			if _, err := store.Validate(ctx, rawID); err != nil {
				break
			}
		}
		clock.Set(clock.Now().Add(cfg.AbsoluteTimeout))
		if _, err := store.Validate(ctx, rawID); !errors.Is(err, ErrSessionExpired) {
			t.Errorf("Validate past absolute expiry error = %v, want ErrSessionExpired", err)
		}
	})
}

func TestSessionRotate(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		clock := newManualClock()
		cfg := fastSessionConfig()
		store, user := newSessionFixture(t, db, backend, clock, cfg)
		original, rawID, err := store.Create(ctx, user.ID)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}

		// F5: advance the clock PART of the absolute window before rotating.
		// With a frozen clock a mutation that recomputes the successor's
		// AbsoluteExpiresAt from "now" would pass unnoticed; here now+absolute
		// differs from the original expiry by a full half idle window.
		clock.Set(clock.Now().Add(cfg.IdleTimeout / 2))
		rotated, newRawID, err := store.Rotate(ctx, rawID)
		if err != nil {
			t.Fatalf("Rotate: %v", err)
		}
		if newRawID == rawID {
			t.Error("rotation returned the same raw ID")
		}
		if rotated.FamilyID != original.FamilyID {
			t.Error("rotation changed the family ID")
		}
		// The family absolute expiry is inherited, never extended.
		if !rotated.AbsoluteExpiresAt.Equal(original.AbsoluteExpiresAt) {
			t.Errorf("rotated AbsoluteExpiresAt = %v, want the original %v", rotated.AbsoluteExpiresAt, original.AbsoluteExpiresAt)
		}
		if rotated.AbsoluteExpiresAt.Equal(clock.Now().Add(cfg.AbsoluteTimeout)) {
			t.Error("rotated AbsoluteExpiresAt was recomputed from now; rotation must inherit the family expiry")
		}
		if rotated.IDHash == original.IDHash {
			t.Error("rotation reused the session ID hash")
		}

		// The old row is marked rotated and links to its successor.
		var state, rotatedTo string
		if err := db.QueryRowContext(ctx, backend.Rebind("SELECT state, rotated_to_hash FROM sessions WHERE id_hash = ?"), original.IDHash).Scan(&state, &rotatedTo); err != nil {
			t.Fatalf("read rotated row: %v", err)
		}
		if state != string(StateRotated) {
			t.Errorf("old state = %q, want rotated", state)
		}
		if rotatedTo != rotated.IDHash {
			t.Errorf("rotated_to_hash = %q, want the successor %q", rotatedTo, rotated.IDHash)
		}

		// The new ID validates.
		if _, err := store.Validate(ctx, newRawID); err != nil {
			t.Errorf("Validate(new ID): %v", err)
		}
	})
}

func TestSessionRotatedIDReuseRevokesFamily(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		clock := newManualClock()
		cfg := fastSessionConfig()
		store, user := newSessionFixture(t, db, backend, clock, cfg)
		_, rawID, err := store.Create(ctx, user.ID)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		rotated, newRawID, err := store.Rotate(ctx, rawID)
		if err != nil {
			t.Fatalf("Rotate: %v", err)
		}
		// A second active session in the same family proves family-wide
		// revocation, not just single-row rejection.
		second, secondRawID, err := store.Create(ctx, user.ID)
		if err != nil {
			t.Fatalf("Create second: %v", err)
		}
		_ = second
		// Move the second session into the rotated session's family.
		if _, err := db.ExecContext(ctx, backend.Rebind("UPDATE sessions SET family_id = ? WHERE id_hash = ?"), rotated.FamilyID, hashToken(secondRawID)); err != nil {
			t.Fatalf("move second session into family: %v", err)
		}

		// Presenting the old (rotated) ID is reuse: the family is revoked.
		if _, err := store.Validate(ctx, rawID); !errors.Is(err, ErrSessionRevoked) {
			t.Errorf("Validate(rotated ID) error = %v, want ErrSessionRevoked", err)
		}
		if _, err := store.Validate(ctx, newRawID); !errors.Is(err, ErrSessionRevoked) {
			t.Errorf("Validate(successor) error = %v, want ErrSessionRevoked after family revocation", err)
		}
		if _, err := store.Validate(ctx, secondRawID); !errors.Is(err, ErrSessionRevoked) {
			t.Errorf("Validate(family member) error = %v, want ErrSessionRevoked", err)
		}
		var reason string
		if err := db.QueryRowContext(ctx, backend.Rebind("SELECT revocation_reason FROM sessions WHERE id_hash = ?"), rotated.IDHash).Scan(&reason); err != nil {
			t.Fatalf("read revocation reason: %v", err)
		}
		if reason != string(ReasonRotationFamilyReuse) {
			t.Errorf("revocation_reason = %q, want %q", reason, ReasonRotationFamilyReuse)
		}
	})
}

func TestSessionRevoke(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		clock := newManualClock()
		cfg := fastSessionConfig()
		store, user := newSessionFixture(t, db, backend, clock, cfg)
		_, rawID, err := store.Create(ctx, user.ID)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		changed, err := store.Revoke(ctx, rawID, ReasonSelfLogout)
		if err != nil {
			t.Fatalf("Revoke: %v", err)
		}
		if !changed {
			t.Error("first Revoke reported no change; want changed=true")
		}
		if _, err := store.Validate(ctx, rawID); !errors.Is(err, ErrSessionRevoked) {
			t.Errorf("Validate(revoked) error = %v, want ErrSessionRevoked", err)
		}
		// Revocation is idempotent for terminal states: the second call
		// changes nothing and reports changed=false (round-2 F12).
		changed, err = store.Revoke(ctx, rawID, ReasonSelfLogout)
		if err != nil {
			t.Errorf("second Revoke: %v", err)
		}
		if changed {
			t.Error("second Revoke reported a change on a terminal session")
		}
		if _, err := store.Revoke(ctx, "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", ReasonSelfLogout); !errors.Is(err, ErrSessionNotFound) {
			t.Errorf("Revoke(unknown) error = %v, want ErrSessionNotFound", err)
		}
		var reason, revokedAt string
		if err := db.QueryRowContext(ctx, backend.Rebind("SELECT revocation_reason, revoked_at FROM sessions WHERE id_hash = ?"), hashToken(rawID)).Scan(&reason, &revokedAt); err != nil {
			t.Fatalf("read revocation: %v", err)
		}
		if reason != string(ReasonSelfLogout) || revokedAt == "" {
			t.Errorf("revocation record = (%q, %q), want reason self_logout with timestamp", reason, revokedAt)
		}
	})
}

func TestSessionRevokeFamily(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		clock := newManualClock()
		cfg := fastSessionConfig()
		store, user := newSessionFixture(t, db, backend, clock, cfg)
		first, firstRawID, err := store.Create(ctx, user.ID)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		// Rotate to create a second member of the same family.
		_, secondRawID, err := store.Rotate(ctx, firstRawID)
		if err != nil {
			t.Fatalf("Rotate: %v", err)
		}
		changed, err := store.RevokeFamily(ctx, secondRawID, ReasonSecurityRevocation)
		if err != nil {
			t.Fatalf("RevokeFamily: %v", err)
		}
		if !changed {
			t.Error("RevokeFamily reported no change; want changed=true")
		}
		if _, err := store.Validate(ctx, secondRawID); !errors.Is(err, ErrSessionRevoked) {
			t.Errorf("Validate(family member) error = %v, want ErrSessionRevoked", err)
		}
		var count int
		if err := db.QueryRowContext(ctx, backend.Rebind("SELECT COUNT(*) FROM sessions WHERE family_id = ? AND state = ?"), first.FamilyID, string(StateRevoked)).Scan(&count); err != nil {
			t.Fatalf("count revoked family members: %v", err)
		}
		if count != 1 {
			t.Errorf("revoked family members = %d, want 1 (the active successor; the rotated row keeps its state)", count)
		}
	})
}

func TestSessionRevokeAllForUser(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		clock := newManualClock()
		cfg := fastSessionConfig()
		store, user := newSessionFixture(t, db, backend, clock, cfg)
		_, firstRawID, err := store.Create(ctx, user.ID)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		_, secondRawID, err := store.Create(ctx, user.ID)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if err := store.RevokeAllForUser(ctx, user.ID, ReasonAdminDisable); err != nil {
			t.Fatalf("RevokeAllForUser: %v", err)
		}
		for _, rawID := range []string{firstRawID, secondRawID} {
			if _, err := store.Validate(ctx, rawID); !errors.Is(err, ErrSessionRevoked) {
				t.Errorf("Validate error = %v, want ErrSessionRevoked", err)
			}
		}
	})
}

func TestSessionValidateDisabledUser(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		clock := newManualClock()
		cfg := fastSessionConfig()
		store, user := newSessionFixture(t, db, backend, clock, cfg)
		_, rawID, err := store.Create(ctx, user.ID)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if _, err := db.ExecContext(ctx, backend.Rebind("UPDATE users SET disabled = ? WHERE id = ?"), true, user.ID); err != nil {
			t.Fatalf("disable user: %v", err)
		}
		// Disable takes effect immediately on the next validation.
		if _, err := store.Validate(ctx, rawID); !errors.Is(err, ErrUserDisabled) {
			t.Errorf("Validate(disabled user) error = %v, want ErrUserDisabled", err)
		}
	})
}

func TestSessionNeedsRotation(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	session := Session{CreatedAt: now}
	if session.NeedsRotation(now.Add(23*time.Hour), 24*time.Hour) {
		t.Error("NeedsRotation before the interval")
	}
	if !session.NeedsRotation(now.Add(24*time.Hour), 24*time.Hour) {
		t.Error("NeedsRotation at the interval boundary")
	}
}

func TestSessionConfigValidation(t *testing.T) {
	t.Parallel()
	valid := DefaultSessionConfig()
	if !valid.valid() {
		t.Error("default session config is invalid")
	}
	for name, cfg := range map[string]SessionConfig{
		"zero idle":       {IdleTimeout: 0, AbsoluteTimeout: time.Hour, RotationInterval: time.Minute, CSRFTokenTTL: time.Minute, IdleRefreshInterval: time.Second},
		"idle > absolute": {IdleTimeout: 2 * time.Hour, AbsoluteTimeout: time.Hour, RotationInterval: time.Minute, CSRFTokenTTL: time.Minute, IdleRefreshInterval: time.Second},
		"rotation > idle": {IdleTimeout: time.Hour, AbsoluteTimeout: 2 * time.Hour, RotationInterval: 2 * time.Hour, CSRFTokenTTL: time.Minute, IdleRefreshInterval: time.Second},
		"zero csrf ttl":   {IdleTimeout: time.Hour, AbsoluteTimeout: 2 * time.Hour, RotationInterval: time.Minute, CSRFTokenTTL: 0, IdleRefreshInterval: time.Second},
		"zero refresh":    {IdleTimeout: time.Hour, AbsoluteTimeout: 2 * time.Hour, RotationInterval: time.Minute, CSRFTokenTTL: time.Minute, IdleRefreshInterval: 0},
		"refresh > idle":  {IdleTimeout: time.Hour, AbsoluteTimeout: 2 * time.Hour, RotationInterval: time.Minute, CSRFTokenTTL: time.Minute, IdleRefreshInterval: 2 * time.Hour},
	} {
		if cfg.valid() {
			t.Errorf("%s config is valid, want invalid", name)
		}
	}
	// An unset IdleRefreshInterval is defaulted, not rejected.
	defaulted := SessionConfig{
		IdleTimeout:      time.Hour,
		AbsoluteTimeout:  2 * time.Hour,
		RotationInterval: time.Minute,
		CSRFTokenTTL:     time.Minute,
	}.withDefaults()
	if !defaulted.valid() {
		t.Error("config with defaulted IdleRefreshInterval is invalid")
	}
	if defaulted.IdleRefreshInterval != DefaultIdleRefreshInterval {
		t.Errorf("defaulted IdleRefreshInterval = %v, want %v", defaulted.IdleRefreshInterval, DefaultIdleRefreshInterval)
	}
}

func TestCSRFTokenLifecycle(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		clock := newManualClock()
		cfg := fastSessionConfig()
		store, user := newSessionFixture(t, db, backend, clock, cfg)
		_, rawID, err := store.Create(ctx, user.ID)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}

		// No token issued yet: validation fails as invalid.
		if err := store.ValidateCSRFToken(ctx, rawID, "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"); !errors.Is(err, ErrCSRFInvalid) {
			t.Errorf("ValidateCSRFToken before issue error = %v, want ErrCSRFInvalid", err)
		}

		token, expiresAt, err := store.IssueCSRFToken(ctx, rawID)
		if err != nil {
			t.Fatalf("IssueCSRFToken: %v", err)
		}
		if len(token) != 43 {
			t.Errorf("CSRF token length = %d, want 43", len(token))
		}
		if !expiresAt.Equal(clock.Now().Add(cfg.CSRFTokenTTL)) {
			t.Errorf("expiresAt = %v, want now+TTL", expiresAt)
		}
		if err := store.ValidateCSRFToken(ctx, rawID, token); err != nil {
			t.Errorf("ValidateCSRFToken: %v", err)
		}
		// Wrong token and wrong session are invalid.
		if err := store.ValidateCSRFToken(ctx, rawID, "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"); !errors.Is(err, ErrCSRFInvalid) {
			t.Errorf("ValidateCSRFToken(wrong token) error = %v, want ErrCSRFInvalid", err)
		}
		_, otherRawID, err := store.Create(ctx, user.ID)
		if err != nil {
			t.Fatalf("Create other: %v", err)
		}
		if err := store.ValidateCSRFToken(ctx, otherRawID, token); !errors.Is(err, ErrCSRFInvalid) {
			t.Errorf("ValidateCSRFToken(wrong session) error = %v, want ErrCSRFInvalid", err)
		}

		// Re-issuing rotates: the old token stops validating.
		newToken, _, err := store.IssueCSRFToken(ctx, rawID)
		if err != nil {
			t.Fatalf("IssueCSRFToken (rotate): %v", err)
		}
		if err := store.ValidateCSRFToken(ctx, rawID, token); !errors.Is(err, ErrCSRFInvalid) {
			t.Errorf("ValidateCSRFToken(old token after rotation) error = %v, want ErrCSRFInvalid", err)
		}
		if err := store.ValidateCSRFToken(ctx, rawID, newToken); err != nil {
			t.Errorf("ValidateCSRFToken(new token): %v", err)
		}

		// Expiry is enforced.
		clock.Set(clock.Now().Add(cfg.CSRFTokenTTL + time.Second))
		if err := store.ValidateCSRFToken(ctx, rawID, newToken); !errors.Is(err, ErrCSRFExpired) {
			t.Errorf("ValidateCSRFToken(expired) error = %v, want ErrCSRFExpired", err)
		}

		// Only the hash is stored.
		var storedHash string
		if err := db.QueryRowContext(ctx, backend.Rebind("SELECT token_hash FROM session_csrf_tokens WHERE session_id_hash = ?"), hashToken(rawID)).Scan(&storedHash); err != nil {
			t.Fatalf("read csrf row: %v", err)
		}
		if storedHash == newToken || storedHash != hashToken(newToken) {
			t.Error("stored CSRF token is not the SHA-256 hash of the raw token")
		}
	})
}

func TestCSRFTokenRequiresActiveSession(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		clock := newManualClock()
		cfg := fastSessionConfig()
		store, user := newSessionFixture(t, db, backend, clock, cfg)
		_, rawID, err := store.Create(ctx, user.ID)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		changed, err := store.Revoke(ctx, rawID, ReasonSelfLogout)
		if err != nil {
			t.Fatalf("Revoke: %v", err)
		}
		if !changed {
			t.Error("first Revoke reported no change; want changed=true")
		}
		if _, _, err := store.IssueCSRFToken(ctx, rawID); !errors.Is(err, ErrSessionNotActive) {
			t.Errorf("IssueCSRFToken(revoked) error = %v, want ErrSessionNotActive", err)
		}
		if _, _, err := store.IssueCSRFToken(ctx, "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"); !errors.Is(err, ErrSessionNotFound) {
			t.Errorf("IssueCSRFToken(unknown) error = %v, want ErrSessionNotFound", err)
		}
	})
}

// TestSessionConcurrentRotate proves the double-rotation guard under real
// goroutine contention (F8): N racers rotate the same session ID behind a
// start barrier; exactly one succeeds and exactly one active successor
// exists in the family afterwards. Losers fail with ErrSessionNotActive (or
// a SQLite busy error, which also rolls back) — never a second successor.
func TestSessionConcurrentRotate(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		clock := newManualClock()
		cfg := fastSessionConfig()
		store, user := newSessionFixture(t, db, backend, clock, cfg)
		original, rawID, err := store.Create(ctx, user.ID)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}

		const racers = 4
		start := make(chan struct{})
		var wg sync.WaitGroup
		type outcome struct {
			session Session
			err     error
		}
		results := make(chan outcome, racers)
		for i := 0; i < racers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				session, _, err := store.Rotate(ctx, rawID)
				results <- outcome{session: session, err: err}
			}()
		}
		close(start)
		wg.Wait()
		close(results)

		successes := 0
		for result := range results {
			if result.err == nil {
				successes++
				if result.session.FamilyID != original.FamilyID {
					t.Errorf("successor family = %q, want %q", result.session.FamilyID, original.FamilyID)
				}
			}
		}
		if successes != 1 {
			t.Errorf("successful rotations = %d, want exactly 1", successes)
		}

		// Exactly one active session remains in the family, and the family
		// holds exactly two rows (the rotated original + one successor).
		var active, total int
		if err := db.QueryRowContext(ctx, backend.Rebind("SELECT COUNT(*) FROM sessions WHERE family_id = ? AND state = ?"),
			original.FamilyID, string(StateActive)).Scan(&active); err != nil {
			t.Fatalf("count active: %v", err)
		}
		if err := db.QueryRowContext(ctx, backend.Rebind("SELECT COUNT(*) FROM sessions WHERE family_id = ?"),
			original.FamilyID).Scan(&total); err != nil {
			t.Fatalf("count family rows: %v", err)
		}
		if active != 1 {
			t.Errorf("active sessions in family = %d, want 1", active)
		}
		if total != 2 {
			t.Errorf("family rows = %d, want 2 (original + exactly one successor)", total)
		}
	})
}

// TestSessionValidateThrottlesIdleRefresh proves the F10 write throttle: a
// validation inside the IdleRefreshInterval refreshes the returned record in
// memory but does NOT write; once the interval has elapsed since the stored
// last_seen, the next validation persists.
func TestSessionValidateThrottlesIdleRefresh(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		clock := newManualClock()
		cfg := fastSessionConfig()
		store, user := newSessionFixture(t, db, backend, clock, cfg)
		created, rawID, err := store.Create(ctx, user.ID)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		readLastSeen := func() time.Time {
			t.Helper()
			var raw string
			if err := db.QueryRowContext(ctx, backend.Rebind("SELECT last_seen_at FROM sessions WHERE id_hash = ?"),
				hashToken(rawID)).Scan(&raw); err != nil {
				t.Fatalf("read last_seen_at: %v", err)
			}
			parsed, err := parseTimestamp(raw)
			if err != nil {
				t.Fatalf("parse last_seen_at: %v", err)
			}
			return parsed
		}

		// Inside the throttle window: in-memory refresh, no write.
		clock.Set(clock.Now().Add(cfg.IdleRefreshInterval / 2))
		validated, err := store.Validate(ctx, rawID)
		if err != nil {
			t.Fatalf("Validate: %v", err)
		}
		if !validated.LastSeenAt.Equal(clock.Now()) {
			t.Errorf("returned LastSeenAt = %v, want the in-memory refresh %v", validated.LastSeenAt, clock.Now())
		}
		if stored := readLastSeen(); !stored.Equal(created.LastSeenAt) {
			t.Errorf("stored last_seen_at = %v, want unchanged %v inside the throttle window", stored, created.LastSeenAt)
		}

		// Past the window since the STORED last_seen: the write happens.
		clock.Set(clock.Now().Add(cfg.IdleRefreshInterval))
		if _, err := store.Validate(ctx, rawID); err != nil {
			t.Fatalf("Validate after window: %v", err)
		}
		if stored := readLastSeen(); !stored.Equal(clock.Now()) {
			t.Errorf("stored last_seen_at = %v, want %v after the throttle window", stored, clock.Now())
		}
	})
}

// TestSessionIdleExpiryGraceProveNeverEarly proves the F10 grace direction:
// a session past its stored idle deadline but inside one IdleRefreshInterval
// of grace must NOT expire early (the stored deadline can lag actual
// activity), while a session past deadline + grace does expire.
func TestSessionIdleExpiryGraceNeverEarly(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		clock := newManualClock()
		cfg := fastSessionConfig()
		store, user := newSessionFixture(t, db, backend, clock, cfg)
		_, withinGraceRawID, err := store.Create(ctx, user.ID)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		_, beyondGraceRawID, err := store.Create(ctx, user.ID)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}

		// Past the stored idle deadline, inside the grace window.
		clock.Set(clock.Now().Add(cfg.IdleTimeout + cfg.IdleRefreshInterval/2))
		if _, err := store.Validate(ctx, withinGraceRawID); err != nil {
			t.Errorf("Validate inside grace window error = %v, want success (never expire early)", err)
		}

		// Past deadline + grace: the second session (never validated, so its
		// stored deadline did not move) expires.
		clock.Set(clock.Now().Add(cfg.IdleRefreshInterval))
		if _, err := store.Validate(ctx, beyondGraceRawID); !errors.Is(err, ErrSessionExpired) {
			t.Errorf("Validate past deadline+grace error = %v, want ErrSessionExpired", err)
		}
	})
}

// revokeOnStateRecheckDB simulates a concurrent revocation landing between
// Validate's initial load and its throttle-skip state re-check (round-2 F6):
// when the re-check query arrives, the wrapper first revokes the session
// through the underlying handle, so the re-check observes the new state.
type revokeOnStateRecheckDB struct {
	DB
	backend contract.Backend
	idHash  string
	armed   bool
}

func (w *revokeOnStateRecheckDB) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if w.armed && strings.HasPrefix(query, "SELECT state FROM sessions WHERE id_hash") {
		w.armed = false
		update := w.backend.Rebind("UPDATE sessions SET state = 'revoked' WHERE id_hash = ?")
		if _, err := w.DB.ExecContext(ctx, update, w.idHash); err != nil {
			panic("test wrapper revoke: " + err.Error())
		}
	}
	return w.DB.QueryRowContext(ctx, query, args...)
}

// TestSessionValidateThrottleSkipRechecksState proves round-2 F6: on the
// throttle-skip path (no write, so no UPDATE WHERE-state guard), Validate
// still re-checks the row state and refuses to report success for a session
// that was concurrently revoked after the initial load.
func TestSessionValidateThrottleSkipRechecksState(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		clock := newManualClock()
		cfg := fastSessionConfig()
		store, user := newSessionFixture(t, db, backend, clock, cfg)
		_, rawID, err := store.Create(ctx, user.ID)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}

		// Wrap the handle so the state re-check observes a concurrent
		// revocation. The store under test is rebuilt over the wrapper.
		wrapper := &revokeOnStateRecheckDB{DB: db, backend: backend, idHash: hashToken(rawID), armed: true}
		wrapped := NewSessionStore(wrapper, backend, cfg, WithSessionClock(clock.Now))

		// Advance inside the throttle window so Validate takes the skip path.
		clock.Set(clock.Now().Add(cfg.IdleRefreshInterval / 2))
		if _, err := wrapped.Validate(ctx, rawID); !errors.Is(err, ErrSessionNotActive) {
			t.Errorf("Validate on skip path with concurrent revocation error = %v, want ErrSessionNotActive", err)
		}
		if wrapper.armed {
			t.Error("state re-check query never ran; the skip path performed no re-check")
		}
	})
}
