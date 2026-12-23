package audit

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/storage/postgres"
	"github.com/sempeters/i18n/internal/storage/sqlite"
)

// testKeyMaterial is a fixed 32-byte HMAC key for tests.
var testKeyMaterial = []byte("0123456789abcdef0123456789abcdef")

// staticKeySource returns the same key material for every key ID.
func staticKeySource() KeyMaterialSource {
	return KeyMaterialSourceFunc(func(_ context.Context, _ string) ([]byte, error) {
		return testKeyMaterial, nil
	})
}

// openAuditTestDB opens an isolated database through the real adapter and
// applies the production migrations, so audit tests exercise the real schema.
func openAuditTestDB(t *testing.T, backend contract.Backend) *contract.Handle {
	t.Helper()
	ctx := context.Background()
	var handle *contract.Handle
	var err error
	switch backend {
	case contract.BackendSQLite:
		handle, err = sqlite.OpenIsolated(ctx, contract.Config{
			Backend:   contract.BackendSQLite,
			Directory: t.TempDir(),
		})
	case contract.BackendPostgreSQL:
		dsn := strings.TrimSpace(os.Getenv("I18N_CONFORMANCE_POSTGRES_DSN"))
		if dsn == "" {
			t.Skip("PostgreSQL DSN not configured; set I18N_CONFORMANCE_POSTGRES_DSN to run the PostgreSQL leg")
		}
		handle, err = postgres.OpenIsolated(ctx, contract.Config{
			Backend: contract.BackendPostgreSQL,
			DSN:     dsn,
		})
	default:
		t.Fatalf("unsupported backend %q", backend)
	}
	if err != nil {
		t.Fatalf("open isolated %s: %v", backend, err)
	}
	t.Cleanup(func() {
		if err := handle.Close(); err != nil {
			t.Errorf("close %s handle: %v", backend, err)
		}
	})
	if err := migrations.Migrate(ctx, handle.DB, handle.Backend); err != nil {
		t.Fatalf("migrate %s: %v", backend, err)
	}
	return handle
}

// forEachBackend runs the test body against SQLite always and PostgreSQL
// when a DSN is configured.
func forEachBackend(t *testing.T, body func(t *testing.T, handle *contract.Handle)) {
	t.Helper()
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			body(t, openAuditTestDB(t, backend))
		})
	}
}

// fixedClock returns a stable clock for deterministic timestamps.
func fixedClock() func() time.Time {
	return func() time.Time { return time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC) }
}

// newTestAppender builds an appender over handle with a fixed clock and the
// static key source.
func newTestAppender(t *testing.T, handle *contract.Handle) *Appender {
	t.Helper()
	appender, err := NewAppender(handle, handle.Backend, staticKeySource(), WithClock(fixedClock()))
	if err != nil {
		t.Fatalf("NewAppender: %v", err)
	}
	return appender
}

// testEvent builds a minimal valid instance-scoped event.
func testEvent(action string) Event {
	return Event{
		ActorType: ActorTypeUser,
		ActorID:   "user-1",
		ScopeType: ScopeTypeInstance,
		Action:    action,
	}
}

// TestAppendHashChain verifies the ADR-0014 hash chain: each event links to
// the previous event's HMAC, the genesis previous hash is 32 zero bytes, and
// every HMAC recomputes under the key.
func TestAppendHashChain(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		appender := newTestAppender(t, handle)
		if _, err := appender.EnsureActiveKey(ctx); err != nil {
			t.Fatalf("EnsureActiveKey: %v", err)
		}

		first, err := appender.Append(ctx, testEvent("identity.login.succeeded"))
		if err != nil {
			t.Fatalf("Append first: %v", err)
		}
		if first.Sequence != 1 {
			t.Errorf("first sequence = %d, want 1", first.Sequence)
		}
		if first.PreviousEventHash != genesisPreviousHash() {
			t.Errorf("first previous hash = %q, want genesis (32 zero bytes)", first.PreviousEventHash)
		}
		if !strings.HasPrefix(first.EventHMAC, hashPrefix) || len(first.EventHMAC) != len(hashPrefix)+64 {
			t.Errorf("first HMAC form = %q, want hmac-sha256:<64 hex>", first.EventHMAC)
		}

		second, err := appender.Append(ctx, testEvent("identity.login.failed"))
		if err != nil {
			t.Fatalf("Append second: %v", err)
		}
		if second.Sequence != 2 {
			t.Errorf("second sequence = %d, want 2", second.Sequence)
		}
		if second.PreviousEventHash != first.EventHMAC {
			t.Errorf("second previous hash does not link to first HMAC")
		}

		third, err := appender.Append(ctx, testEvent("identity.session.rotated"))
		if err != nil {
			t.Fatalf("Append third: %v", err)
		}
		if third.PreviousEventHash != second.EventHMAC {
			t.Errorf("third previous hash does not link to second HMAC")
		}

		// The full chain verifies.
		result, err := Verify(ctx, handle, handle.Backend, staticKeySource())
		if err != nil {
			t.Fatalf("Verify: %v", err)
		}
		if result.EventsVerified != 3 || result.HeadSequence != 3 || result.HeadHash != third.EventHMAC {
			t.Errorf("Verify result = %+v, want 3 events head=3", result)
		}
	})
}

// TestAppendAtomicity proves AppendTx commits or rolls back with the caller's
// transaction: a rolled-back triggering mutation leaves no audit event, and a
// committed mutation leaves exactly one durable event.
func TestAppendAtomicity(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		appender := newTestAppender(t, handle)
		if _, err := appender.EnsureActiveKey(ctx); err != nil {
			t.Fatalf("EnsureActiveKey: %v", err)
		}

		// Rolled-back transaction: the audit event must not persist.
		callbackErr := errors.New("triggering mutation failed")
		err := contract.WithTx(ctx, handle, contract.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
			if _, err := appender.AppendTx(txCtx, tx, testEvent("identity.bootstrap.completed")); err != nil {
				return err
			}
			return callbackErr
		})
		if !errors.Is(err, callbackErr) {
			t.Fatalf("tx error = %v, want callback error", err)
		}
		var count int
		if err := handle.QueryRowContext(ctx, "SELECT COUNT(*) FROM audit_events").Scan(&count); err != nil {
			t.Fatalf("count: %v", err)
		}
		if count != 0 {
			t.Errorf("audit_events holds %d rows after rollback, want 0 (atomic append)", count)
		}

		// Committed transaction: exactly one durable event.
		if err := contract.WithTx(ctx, handle, contract.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
			_, err := appender.AppendTx(txCtx, tx, testEvent("identity.bootstrap.completed"))
			return err
		}); err != nil {
			t.Fatalf("committed tx: %v", err)
		}
		if err := handle.QueryRowContext(ctx, "SELECT COUNT(*) FROM audit_events").Scan(&count); err != nil {
			t.Fatalf("count: %v", err)
		}
		if count != 1 {
			t.Errorf("audit_events holds %d rows after commit, want 1", count)
		}
	})
}

// TestAppendRequiredFields proves the required-field validation rejects
// events missing actor type, action, or a well-formed scope before any write.
func TestAppendRequiredFields(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		appender := newTestAppender(t, handle)
		if _, err := appender.EnsureActiveKey(ctx); err != nil {
			t.Fatalf("EnsureActiveKey: %v", err)
		}
		for name, event := range map[string]Event{
			"missing actor type": {ActorType: "", ActorID: "u", ScopeType: ScopeTypeInstance, Action: "a"},
			"missing action":     {ActorType: ActorTypeUser, ActorID: "u", ScopeType: ScopeTypeInstance, Action: ""},
			"missing scope type": {ActorType: ActorTypeUser, ActorID: "u", ScopeType: "", Action: "a"},
			"instance with scope id": {
				ActorType: ActorTypeUser, ActorID: "u", ScopeType: ScopeTypeInstance, ScopeID: "app", Action: "a",
			},
			"application without scope id": {
				ActorType: ActorTypeUser, ActorID: "u", ScopeType: ScopeTypeApplication, Action: "a",
			},
		} {
			if _, err := appender.Append(ctx, event); !errors.Is(err, ErrInvalidEvent) {
				t.Errorf("%s: error = %v, want ErrInvalidEvent", name, err)
			}
		}
		var count int
		if err := handle.QueryRowContext(ctx, "SELECT COUNT(*) FROM audit_events").Scan(&count); err != nil {
			t.Fatalf("count: %v", err)
		}
		if count != 0 {
			t.Errorf("audit_events holds %d rows after invalid appends, want 0", count)
		}
	})
}

// TestAppendWithoutActiveKey proves an append fails closed when no audit key
// is registered.
func TestAppendWithoutActiveKey(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		appender := newTestAppender(t, handle)
		// Deliberately no EnsureActiveKey call.
		if _, err := appender.Append(ctx, testEvent("identity.login.succeeded")); !errors.Is(err, ErrNoActiveKey) {
			t.Errorf("Append error = %v, want ErrNoActiveKey", err)
		}
	})
}

// TestVerifyDetectsTampering proves chain verification detects modification
// of a stored event's actor, a deleted middle record (sequence gap), and
// verification under the wrong key material. (Suffix truncation and
// checkpoint/compaction/rotation acceptance are P7-003 scope and are not
// claimed here.)
func TestVerifyDetectsTampering(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()

		// Tampered actor: recompute must diverge.
		t.Run("modified_actor", func(t *testing.T) {
			appender := newTestAppender(t, handle)
			if _, err := appender.EnsureActiveKey(ctx); err != nil {
				t.Fatalf("EnsureActiveKey: %v", err)
			}
			if _, err := appender.Append(ctx, testEvent("identity.login.succeeded")); err != nil {
				t.Fatalf("Append: %v", err)
			}
			if _, err := handle.ExecContext(ctx, "UPDATE audit_events SET actor_id = 'attacker' WHERE sequence = 1"); err != nil {
				t.Fatalf("tamper: %v", err)
			}
			if _, err := Verify(ctx, handle, handle.Backend, staticKeySource()); !errors.Is(err, ErrChainBroken) {
				t.Errorf("Verify error = %v, want ErrChainBroken", err)
			}
			if _, err := handle.ExecContext(ctx, "DELETE FROM audit_events"); err != nil {
				t.Fatalf("cleanup: %v", err)
			}
		})

		// Deleted middle record: the sequence gap is detected.
		t.Run("deleted_middle", func(t *testing.T) {
			appender := newTestAppender(t, handle)
			if _, err := appender.EnsureActiveKey(ctx); err != nil {
				t.Fatalf("EnsureActiveKey: %v", err)
			}
			for _, action := range []string{"a.one", "a.two", "a.three"} {
				if _, err := appender.Append(ctx, testEvent(action)); err != nil {
					t.Fatalf("Append: %v", err)
				}
			}
			if _, err := handle.ExecContext(ctx, "DELETE FROM audit_events WHERE sequence = 2"); err != nil {
				t.Fatalf("tamper: %v", err)
			}
			if _, err := Verify(ctx, handle, handle.Backend, staticKeySource()); !errors.Is(err, ErrChainBroken) {
				t.Errorf("Verify error = %v, want ErrChainBroken", err)
			}
			if _, err := handle.ExecContext(ctx, "DELETE FROM audit_events"); err != nil {
				t.Fatalf("cleanup: %v", err)
			}
		})

		// Wrong key material: the HMAC does not recompute.
		t.Run("wrong_key", func(t *testing.T) {
			appender := newTestAppender(t, handle)
			if _, err := appender.EnsureActiveKey(ctx); err != nil {
				t.Fatalf("EnsureActiveKey: %v", err)
			}
			if _, err := appender.Append(ctx, testEvent("identity.login.succeeded")); err != nil {
				t.Fatalf("Append: %v", err)
			}
			wrongKey := KeyMaterialSourceFunc(func(_ context.Context, _ string) ([]byte, error) {
				return []byte("ffffffffffabcdef0123456789abcdef"), nil
			})
			if _, err := Verify(ctx, handle, handle.Backend, wrongKey); !errors.Is(err, ErrChainBroken) {
				t.Errorf("Verify error = %v, want ErrChainBroken", err)
			}
			if _, err := handle.ExecContext(ctx, "DELETE FROM audit_events"); err != nil {
				t.Fatalf("cleanup: %v", err)
			}
		})
	})
}

// TestVerifyAuthenticatesStoredColumns proves verification authenticates the
// stored kind, schema_version, and key_id columns (review M1): tampering with
// any of them — which previously passed because the HMAC input used package
// constants and omitted key_id — now breaks the recomputed HMAC or fails the
// stored-value check. Runs on both backends.
func TestVerifyAuthenticatesStoredColumns(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		for _, tamper := range []struct {
			name  string
			query string
		}{
			{"kind", "UPDATE audit_events SET kind = 'evil' WHERE sequence = 1"},
			{"schema_version", "UPDATE audit_events SET schema_version = '99' WHERE sequence = 1"},
			{"action", "UPDATE audit_events SET action = 'identity.admin.granted' WHERE sequence = 1"},
			{"scope_type", "UPDATE audit_events SET scope_type = 'application' WHERE sequence = 1"},
			{"change_counts", "UPDATE audit_events SET change_counts = '{\"admin\":\"true\"}' WHERE sequence = 1"},
		} {
			t.Run(tamper.name, func(t *testing.T) {
				appender := newTestAppender(t, handle)
				if _, err := appender.EnsureActiveKey(ctx); err != nil {
					t.Fatalf("EnsureActiveKey: %v", err)
				}
				if _, err := appender.Append(ctx, testEvent("identity.login.succeeded")); err != nil {
					t.Fatalf("Append: %v", err)
				}
				// Sanity: the clean chain verifies before tampering.
				if _, err := Verify(ctx, handle, handle.Backend, staticKeySource()); err != nil {
					t.Fatalf("Verify clean chain: %v", err)
				}
				if _, err := handle.ExecContext(ctx, tamper.query); err != nil {
					t.Fatalf("tamper %s: %v", tamper.name, err)
				}
				if _, err := Verify(ctx, handle, handle.Backend, staticKeySource()); !errors.Is(err, ErrChainBroken) {
					t.Errorf("Verify after %s tamper error = %v, want ErrChainBroken", tamper.name, err)
				}
				if _, err := handle.ExecContext(ctx, "DELETE FROM audit_events"); err != nil {
					t.Fatalf("cleanup: %v", err)
				}
			})
		}

		// key_id is authenticated too, but the audit_events.key_id foreign key
		// references audit_keys, so the tamper first registers a second key row
		// and then repoints the event at it. The recomputed HMAC covers the
		// stored key_id, so the swap is detected even though the key source
		// returns material for the new id.
		t.Run("key_id", func(t *testing.T) {
			appender := newTestAppender(t, handle)
			if _, err := appender.EnsureActiveKey(ctx); err != nil {
				t.Fatalf("EnsureActiveKey: %v", err)
			}
			if _, err := appender.Append(ctx, testEvent("identity.login.succeeded")); err != nil {
				t.Fatalf("Append: %v", err)
			}
			if _, err := Verify(ctx, handle, handle.Backend, staticKeySource()); err != nil {
				t.Fatalf("Verify clean chain: %v", err)
			}
			now := time.Now().UTC().Format(time.RFC3339Nano)
			if _, err := handle.ExecContext(ctx, handle.Backend.Rebind(
				"INSERT INTO audit_keys (key_id, state, created_at) VALUES (?, 'active', ?)"),
				"01ARZ3NDEKTSV4RRFFQ69G5FAW", now); err != nil {
				t.Fatalf("register second key: %v", err)
			}
			if _, err := handle.ExecContext(ctx,
				"UPDATE audit_events SET key_id = '01ARZ3NDEKTSV4RRFFQ69G5FAW' WHERE sequence = 1"); err != nil {
				t.Fatalf("tamper key_id: %v", err)
			}
			if _, err := Verify(ctx, handle, handle.Backend, staticKeySource()); !errors.Is(err, ErrChainBroken) {
				t.Errorf("Verify after key_id tamper error = %v, want ErrChainBroken", err)
			}
			if _, err := handle.ExecContext(ctx, "DELETE FROM audit_events"); err != nil {
				t.Fatalf("cleanup events: %v", err)
			}
			if _, err := handle.ExecContext(ctx, "DELETE FROM audit_keys WHERE key_id = '01ARZ3NDEKTSV4RRFFQ69G5FAW'"); err != nil {
				t.Fatalf("cleanup key: %v", err)
			}
		})
	})
}

// TestEnsureActiveKeyIdempotent proves repeated EnsureActiveKey calls
// converge on one active key row.
func TestEnsureActiveKeyIdempotent(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		appender := newTestAppender(t, handle)
		first, err := appender.EnsureActiveKey(ctx)
		if err != nil {
			t.Fatalf("first EnsureActiveKey: %v", err)
		}
		second, err := appender.EnsureActiveKey(ctx)
		if err != nil {
			t.Fatalf("second EnsureActiveKey: %v", err)
		}
		if first != second {
			t.Errorf("key IDs differ: %q vs %q", first, second)
		}
		var count int
		if err := handle.QueryRowContext(ctx, "SELECT COUNT(*) FROM audit_keys").Scan(&count); err != nil {
			t.Fatalf("count: %v", err)
		}
		if count != 1 {
			t.Errorf("audit_keys holds %d rows, want 1", count)
		}
	})
}

// TestCanonicalJSONDeterministic proves the canonical encoder produces stable
// bytes for the same event (required for HMAC recomputation across processes).
func TestCanonicalJSONDeterministic(t *testing.T) {
	t.Parallel()
	event := Event{
		OccurredAt:   time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC),
		ActorType:    ActorTypeUser,
		ActorID:      "user-1",
		ScopeType:    ScopeTypeInstance,
		Action:       "identity.login.succeeded",
		ChangeCounts: map[string]string{"method": "local_password", "reason": "x"},
	}
	chain := chainFields{
		Sequence:          1,
		PreviousEventHash: genesisPreviousHash(),
		KeyID:             genesisKeyID,
		Kind:              Kind,
		SchemaVersion:     SchemaVersion,
	}
	first, err := event.canonicalHMACInput(chain)
	if err != nil {
		t.Fatalf("canonicalHMACInput: %v", err)
	}
	second, err := event.canonicalHMACInput(chain)
	if err != nil {
		t.Fatalf("canonicalHMACInput second: %v", err)
	}
	if string(first) != string(second) {
		t.Errorf("canonical bytes differ:\n%s\n%s", first, second)
	}
	// Object names are sorted (RFC 8785): "action" precedes "actorId".
	if !strings.Contains(string(first), `"action":"identity.login.succeeded","actorId":"user-1"`) {
		t.Errorf("canonical form does not sort object names: %s", first)
	}
	// The sequence is a decimal string per ADR-0009, never a JSON number.
	if !strings.Contains(string(first), `"sequence":"1"`) {
		t.Errorf("sequence is not a decimal string: %s", first)
	}
	// The key_id, kind, and schema_version are authenticated in the HMAC input
	// (review M1), so tampering with any of them is detected.
	for _, fragment := range []string{`"keyId":"` + genesisKeyID + `"`, `"kind":"audit-event"`, `"schemaVersion":1`} {
		if !strings.Contains(string(first), fragment) {
			t.Errorf("canonical form missing authenticated field %s: %s", fragment, first)
		}
	}
}

// TestGenesisHashForm pins the ADR-0014 genesis previous hash representation.
func TestGenesisHashForm(t *testing.T) {
	t.Parallel()
	genesis := genesisPreviousHash()
	if genesis != hashPrefix+strings.Repeat("00", 32) {
		t.Errorf("genesis = %q, want hmac-sha256: plus 64 zero hex chars", genesis)
	}
	if _, err := rawHashBytes(genesis); err != nil {
		t.Errorf("genesis does not decode to 32 bytes: %v", err)
	}
}

// TestReadEventRoundTrip proves an appended event reads back with its chain
// fields intact.
func TestReadEventRoundTrip(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		appender := newTestAppender(t, handle)
		if _, err := appender.EnsureActiveKey(ctx); err != nil {
			t.Fatalf("EnsureActiveKey: %v", err)
		}
		revision := int64(42)
		event := testEvent("identity.session.revoked")
		event.ChangeCounts = map[string]string{"reason": "recovery", "scope": "user"}
		event.ContentRevision = &revision
		result, err := appender.Append(ctx, event)
		if err != nil {
			t.Fatalf("Append: %v", err)
		}
		stored, err := ReadEvent(ctx, handle, handle.Backend, result.Sequence)
		if err != nil {
			t.Fatalf("ReadEvent: %v", err)
		}
		if stored.Action != "identity.session.revoked" || stored.ActorID != "user-1" {
			t.Errorf("stored event = %+v", stored.Event)
		}
		if stored.PreviousEventHash != result.PreviousEventHash || stored.EventHMAC != result.EventHMAC || stored.KeyID != result.KeyID {
			t.Errorf("chain fields mismatch: stored %+v vs result %+v", stored, result)
		}
		if stored.ChangeCounts["reason"] != "recovery" {
			t.Errorf("change counts = %v", stored.ChangeCounts)
		}
		if stored.ContentRevision == nil || *stored.ContentRevision != 42 {
			t.Errorf("content revision = %v, want 42", stored.ContentRevision)
		}
	})
}
