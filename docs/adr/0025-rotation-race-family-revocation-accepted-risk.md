# ADR-0025: Rotation-Race Family Revocation Accepted Risk (P1-003)

## Status: Accepted (coordinator decision, P1-003 review round 1)
## Date: 2026-12-22

## Context
ADR-0018 section 3.1 makes rotated-ID reuse fail closed: presenting a
session ID that has already rotated revokes every active session in the
family (`rotation_family_reuse`). Session rotation happens at CSRF-token
issuance (`GET /v1/auth/csrf`), never mid-mutation, so a retried mutation
cannot look like reuse.

Review of P1-003 confirmed a race in that design: when rotation is due, a
request carrying the **pre-rotation** cookie that lands **after** a
concurrent rotation commits is indistinguishable from genuine old-ID reuse.
The server treats it as reuse and revokes the whole family. The affected
client is forced to re-authenticate even though it did nothing wrong. A
multi-tab SPA makes this more likely: tab A rotates while tab B still holds
the previous cookie.

## Decision
For P1-003 this false-positive family revocation is an **accepted known
risk**:

- The behavior **fails closed** — the worst outcome is a forced re-login,
  never a session continuation an attacker could exploit. Treating the race
  as reuse is the safe direction of the error.
- P1-003 exposes no cookie-authenticated mutation route of its own
  (`RequireCSRF` is a primitive for P2-001), so the blast radius today is
  limited to CSRF-token issuance.
- A **grace window** design (accept the immediately-preceded ID for a short
  bounded window instead of revoking on first sight) should be designed and
  reviewed **before P2-001** expands the cookie-authenticated mutation
  surface. That design must preserve the reuse-detection guarantee against
  genuine replay attacks; it is deliberately not attempted inside P1-003.

## Rationale
Security review consensus: fail-closed forced re-login is an availability
nuisance, not a confidentiality or integrity failure. Changing reuse
semantics under schedule pressure in the same task that introduces the
session fabric would risk weakening the anti-replay guarantee that the
whole family-revocation design rests on.

## Consequences
- SPAs must tolerate a forced re-login at rotation boundaries (401
  `authentication_failed` on the next request carrying the stale cookie).
- P2-001 planning must include the grace-window design review; until then
  the strict reuse-revokes-family rule stands.
- The single-session-cookie contract means multi-tab SPA clients share one
  cookie jar; browsers serialize cookie updates, which reduces (does not
  eliminate) the race window.

## Implementation notes (recorded at acceptance)
- Rotation occurs only inside `Service.IssueCSRFToken` (single pass:
  validate once, rotate if due, issue). `RequireCSRF` never rotates.
- `SessionStore.Validate` revokes the family with
  `ReasonRotationFamilyReuse` when a rotated ID is presented; this is the
  accepted-risk path above.
