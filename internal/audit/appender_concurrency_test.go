package audit

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// TestAppendConcurrentSequenceAllocation proves that concurrent appenders
// allocate unique, contiguous sequence numbers and still produce a verifiable
// hash chain on both backends (P1-005 round-1 M5). On PostgreSQL the
// appenders serialize on the active audit_keys row FOR UPDATE; on SQLite the
// immediate transaction lock serializes writers. Either way the chain-head
// read-modify-write must never allocate the same sequence twice or fork the
// chain.
func TestAppendConcurrentSequenceAllocation(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		appender := newTestAppender(t, handle)
		if _, err := appender.EnsureActiveKey(ctx); err != nil {
			t.Fatalf("EnsureActiveKey: %v", err)
		}

		const appenders = 8
		start := make(chan struct{})
		results := make([]AppendResult, appenders)
		errs := make([]error, appenders)
		var wg sync.WaitGroup
		for i := 0; i < appenders; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				result, err := appender.Append(ctx, testEvent(fmt.Sprintf("identity.login.succeeded.concurrent.%d", i)))
				results[i] = result
				errs[i] = err
			}(i)
		}
		close(start)
		wg.Wait()

		seen := make(map[int64]int, appenders)
		for i := 0; i < appenders; i++ {
			if errs[i] != nil {
				t.Fatalf("append %d: %v", i, errs[i])
			}
			seen[results[i].Sequence]++
		}
		for sequence := int64(1); sequence <= appenders; sequence++ {
			if seen[sequence] != 1 {
				t.Errorf("sequence %d allocated %d times, want exactly 1 (allocation: %v)", sequence, seen[sequence], seen)
			}
		}

		// The concurrently built chain must still verify end to end: unique
		// sequences are necessary but not sufficient — the hash links must
		// form one linear chain.
		if _, err := Verify(ctx, handle, handle.Backend, staticKeySource()); err != nil {
			t.Fatalf("Verify after concurrent appends: %v", err)
		}
	})
}

// poolReadingKeySource simulates the production secrets.Store.Load: it reads
// through the pool (s.db), NOT through any ambient transaction. The trivial
// SELECT 1 is sufficient to reproduce the MaxOpenConns(1) circular wait —
// when the pool's only connection is held by a caller-opened transaction,
// this read blocks until the context deadline.
type poolReadingKeySource struct {
	db       *sql.DB
	material []byte
}

func (s *poolReadingKeySource) KeyMaterial(ctx context.Context, _ string) ([]byte, error) {
	var one int
	if err := s.db.QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil {
		return nil, err
	}
	return s.material, nil
}

// TestAppendTxWarmCacheNoDeadlock proves the P2-013 R3 MAJOR fix: a direct
// AppendTx call inside a caller-opened transaction at MaxOpenConns(1) with a
// WARM key cache succeeds on both backends. Without WarmKeyCache (cold cache),
// the keyMaterial pool read inside the caller's tx would deadlock — the tx
// holds the only connection and the pool read blocks until the context
// deadline. This is the same bug class as the round-2 CONFIRMED MAJOR (which
// fixed Appender.Append), on the direct AppendTx path used by
// IdentityBridge.AppendAuditTx (bootstrap/recovery) and
// AccessBridge.AppendAccessAuditTx (request-path delegation mutations).
func TestAppendTxWarmCacheNoDeadlock(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()

		// Constrain the pool to a single connection — the deadlock condition.
		handle.DB.SetMaxOpenConns(1)
		handle.DB.SetMaxIdleConns(1)

		// Build an appender with a POOL-READING key source (not the static
		// test source) so a cache miss inside a tx would actually block on
		// the pool — reproducing the production secrets.Store.Load path.
		source := &poolReadingKeySource{db: handle.DB, material: testKeyMaterial}
		appender, err := NewAppender(handle, handle.Backend, source, WithClock(fixedClock()))
		if err != nil {
			t.Fatalf("NewAppender: %v", err)
		}
		if _, err := appender.EnsureActiveKey(ctx); err != nil {
			t.Fatalf("EnsureActiveKey: %v", err)
		}

		// Warm the cache OUTSIDE any transaction — the composition root does
		// this at startup after EnsureActiveKey + key provisioning.
		if err := appender.WarmKeyCache(ctx); err != nil {
			t.Fatalf("WarmKeyCache: %v", err)
		}

		// Now open a caller transaction (holding the only pool connection)
		// and call AppendTx directly inside it — the AccessBridge request-path
		// pattern. With a warm cache, keyMaterial returns from the cache
		// without a pool read, so no deadlock.
		opCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()

		tx, err := handle.DB.BeginTx(opCtx, nil)
		if err != nil {
			t.Fatalf("BeginTx: %v", err)
		}
		defer tx.Rollback()

		result, err := appender.AppendTx(opCtx, tx, testEvent("identity.login.succeeded"))
		if err != nil {
			t.Fatalf("AppendTx inside caller tx at MaxOpenConns(1) with warm cache: %v (deadlock would surface as context deadline exceeded)", err)
		}
		if result.Sequence != 1 {
			t.Errorf("Sequence = %d, want 1", result.Sequence)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("Commit: %v", err)
		}

		// Verify the event is durably persisted.
		var count int
		if err := handle.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM audit_events").Scan(&count); err != nil {
			t.Fatalf("count audit_events: %v", err)
		}
		if count != 1 {
			t.Errorf("audit_events = %d, want 1", count)
		}
	})
}
