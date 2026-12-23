package domain

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// This file proves the P2-004 round-1 F2 fix and documents the round-1 ux-m1
// rotation-cooldown decision on both backends.
//
// F2 (lost-update race): Rotate previously read the row with a plain SELECT
// and UPDATEd guarded only by (application_id, id), so two concurrent
// rotations both read hash H0 and the second overwrote the first's new hash —
// orphaning the first caller's just-issued one-time secret (the caller held a
// 200 + a secret that matched nothing). Rotate now guards the UPDATE with
// WHERE key_hash = <read hash> AND state = 'active' and checks RowsAffected:
// a concurrent modification affects 0 rows and returns a clean sentinel. The
// secret is generated to compute the new hash BEFORE that guarded UPDATE, so
// on a guard failure it is minted but discarded — never returned — and a
// rejected rotation never returns an orphaned secret.
// TestAPIKeyRotateConcurrent_AUTH008 barrier-synchronizes N rotations
// of one key and asserts the post-condition after every iteration: every
// returned secret authenticates, and every failure is a clean sentinel.
//
// ux-m1 (double rotation inside the overlap window): the rotation-overlap
// window doubles as a rotation cooldown. A second rotation while a previous
// secret is still inside its window is refused with
// ErrAPIKeyRotationOverlap rather than silently cutting the first secret
// early. TestAPIKeyRotateOverlapCooldown pins the semantics.
//
// The two backends serialize differently but satisfy the same invariant:
// SQLite begins every transaction IMMEDIATE (_txlock=immediate), so
// concurrent rotations serialize at BEGIN and losers read the committed
// post-rotation row (overlap cooldown); PostgreSQL reads under MVCC, so losers
// either re-read the post-rotation row (cooldown) or lose the optimistic
// WHERE key_hash guard (ErrAPIKeyConcurrentRotation). Both are clean
// rejections that discard the generated secret without returning it.

// TestAPIKeyRotateConcurrent_AUTH008 proves no concurrent rotation orphans a
// just-issued secret (P2-004 round-1 F2).
func TestAPIKeyRotateConcurrent_AUTH008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyFixture(t, handle)
		const rotations = 8
		const overlap = time.Minute

		for iteration := 0; iteration < 16; iteration++ {
			key, _, err := fixture.apiKeys.Create(ctx, fixture.app.ID, fmt.Sprintf("conc-%d", iteration), fixture.creator.ID, nil)
			if err != nil {
				t.Fatalf("iteration %d: Create: %v", iteration, err)
			}

			type outcome struct {
				secret string
				err    error
			}
			results := make([]outcome, rotations)
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i := 0; i < rotations; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					<-start
					_, secret, err := fixture.apiKeys.Rotate(ctx, fixture.app.ID, key.ID, overlap)
					results[i] = outcome{secret: secret, err: err}
				}(i)
			}
			close(start)
			wg.Wait()

			successes := 0
			for i, result := range results {
				if result.err == nil {
					successes++
					// A successful rotation MUST return a secret that
					// authenticates — never an orphaned one-time secret.
					if result.secret == "" {
						t.Fatalf("iteration %d rotation %d: success with empty secret", iteration, i)
					}
					if _, err := fixture.apiKeys.Authenticate(ctx, result.secret); err != nil {
						t.Fatalf("iteration %d rotation %d: returned secret does not authenticate (orphaned): %v", iteration, i, err)
					}
					continue
				}
				// A rejected rotation must be a clean sentinel and must not
				// return a secret alongside the error.
				if result.secret != "" {
					t.Fatalf("iteration %d rotation %d: error %v returned alongside secret %q", iteration, i, result.err, result.secret)
				}
				if !errors.Is(result.err, ErrAPIKeyConcurrentRotation) && !errors.Is(result.err, ErrAPIKeyRotationOverlap) {
					t.Fatalf("iteration %d rotation %d: unexpected error %v; want ErrAPIKeyConcurrentRotation or ErrAPIKeyRotationOverlap", iteration, i, result.err)
				}
			}
			if successes == 0 {
				t.Fatalf("iteration %d: zero of %d concurrent rotations succeeded; want at least one", iteration, rotations)
			}
		}
	})
}

// TestAPIKeyRotateOverlapCooldown pins the round-1 ux-m1 decision: the
// rotation-overlap window doubles as a rotation cooldown, so a second
// rotation inside the window is refused (ErrAPIKeyRotationOverlap) rather
// than silently cutting the first secret early; once the window closes a
// rotation succeeds and the oldest secret falls out of the overlap.
func TestAPIKeyRotateOverlapCooldown(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyFixture(t, handle)
		const overlap = time.Minute

		key, firstSecret, err := fixture.apiKeys.Create(ctx, fixture.app.ID, "cooldown", fixture.creator.ID, nil)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		mustAuthenticate := func(secret, stage string) {
			t.Helper()
			if _, err := fixture.apiKeys.Authenticate(ctx, secret); err != nil {
				t.Fatalf("%s: Authenticate: %v", stage, err)
			}
		}

		// First rotation succeeds; both the old and new secrets authenticate
		// during the overlap window.
		_, secondSecret, err := fixture.apiKeys.Rotate(ctx, fixture.app.ID, key.ID, overlap)
		if err != nil {
			t.Fatalf("first Rotate: %v", err)
		}
		mustAuthenticate(firstSecret, "first secret during overlap")
		mustAuthenticate(secondSecret, "second secret after first rotate")

		// An immediate second rotation is refused by the cooldown, and the
		// first secret is NOT cut early.
		if _, _, err := fixture.apiKeys.Rotate(ctx, fixture.app.ID, key.ID, overlap); !errors.Is(err, ErrAPIKeyRotationOverlap) {
			t.Fatalf("immediate second Rotate error = %v, want ErrAPIKeyRotationOverlap", err)
		}
		mustAuthenticate(firstSecret, "first secret after refused re-rotate (not cut early)")

		// Once the overlap window closes, the oldest secret expires and a new
		// rotation succeeds, moving the previous secret into the overlap slot.
		fixture.clock.Advance(2 * overlap)
		if _, err := fixture.apiKeys.Authenticate(ctx, firstSecret); !errors.Is(err, ErrAPIKeyExpired) && !errors.Is(err, ErrAPIKeyNotFound) {
			t.Fatalf("first secret after window close error = %v, want ErrAPIKeyExpired or ErrAPIKeyNotFound", err)
		}
		mustAuthenticate(secondSecret, "second secret still current after window close")
		_, thirdSecret, err := fixture.apiKeys.Rotate(ctx, fixture.app.ID, key.ID, overlap)
		if err != nil {
			t.Fatalf("Rotate after window close: %v", err)
		}
		mustAuthenticate(secondSecret, "second secret in new overlap slot")
		mustAuthenticate(thirdSecret, "third secret after rotate")
	})
}

// TestAPIKeyRotateVsStateChangeRace exercises the R2 TOCTOU hardening: a
// rotation racing a concurrent disable/revoke must never return a secret for a
// key that was non-active at UPDATE time. The UPDATE re-checks state='active'
// (domain Rotate), so when the state change wins the race the rotation fails
// with a clean sentinel; when the rotation wins, the secret was valid at
// issuance and a later disable is a separate, legitimate revocation. This
// stress test barrier-synchronizes one Rotate against one state change across
// many iterations and asserts clean behavior — a clean sentinel or a secret
// that authenticates on a still-active key, never an infrastructure error, a
// panic, or a secret returned alongside an error. The residual sub-millisecond
// window (the rotation commits, then a disable commits before the caller reads
// the secret) is inherent to credential issuance and documented as accepted
// risk in ADR-0034.
func TestAPIKeyRotateVsStateChangeRace(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyFixture(t, handle)
		const iterations = 24

		for iteration := 0; iteration < iterations; iteration++ {
			for _, op := range []string{"disable", "revoke"} {
				key, _, err := fixture.apiKeys.Create(ctx, fixture.app.ID, fmt.Sprintf("race-%s-%d", op, iteration), fixture.creator.ID, nil)
				if err != nil {
					t.Fatalf("iteration %d %s: Create: %v", iteration, op, err)
				}

				var rotSecret string
				var rotErr error
				var stateErr error
				start := make(chan struct{})
				var wg sync.WaitGroup
				wg.Add(2)
				go func() {
					defer wg.Done()
					<-start
					_, rotSecret, rotErr = fixture.apiKeys.Rotate(ctx, fixture.app.ID, key.ID, 0)
				}()
				go func() {
					defer wg.Done()
					<-start
					if op == "disable" {
						stateErr = fixture.apiKeys.Disable(ctx, fixture.app.ID, key.ID)
					} else {
						stateErr = fixture.apiKeys.Revoke(ctx, fixture.app.ID, key.ID)
					}
				}()
				close(start)
				wg.Wait()

				if stateErr != nil {
					t.Fatalf("iteration %d %s: state change error: %v", iteration, op, stateErr)
				}
				if rotErr != nil {
					// A rejected rotation: clean sentinel, no secret alongside.
					if rotSecret != "" {
						t.Fatalf("iteration %d %s: error %v returned alongside secret", iteration, op, rotErr)
					}
					if !errors.Is(rotErr, ErrAPIKeyConcurrentRotation) &&
						!errors.Is(rotErr, ErrAPIKeyDisabled) &&
						!errors.Is(rotErr, ErrAPIKeyRevoked) &&
						!errors.Is(rotErr, ErrAPIKeyRotationOverlap) &&
						!errors.Is(rotErr, ErrAPIKeyExpired) {
						t.Fatalf("iteration %d %s: unexpected rotate error %v", iteration, op, rotErr)
					}
					continue
				}
				// Rotation succeeded: it returned a secret that was valid at
				// issuance. If the key is still active, the secret must
				// authenticate; if the state change has since landed, the secret
				// is legitimately dead (post-issuance revocation).
				if rotSecret == "" {
					t.Fatalf("iteration %d %s: success with empty secret", iteration, op)
				}
				final, gerr := fixture.apiKeys.Get(ctx, fixture.app.ID, key.ID)
				if gerr != nil {
					t.Fatalf("iteration %d %s: Get: %v", iteration, op, gerr)
				}
				if final.State == APIKeyStateActive {
					if _, aerr := fixture.apiKeys.Authenticate(ctx, rotSecret); aerr != nil {
						t.Fatalf("iteration %d %s: rotate succeeded but secret does not authenticate on an active key: %v", iteration, op, aerr)
					}
				}
			}
		}
	})
}
