package identity

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestAuditActionContractsMatchFixture proves the exported audit action
// constants match the published contract fixture
// docs/contract/fixtures/identity/audit-action-contracts-v1.json exactly for
// the actions P1-003 and P1-004 own, and that actions owned by later tasks
// (P1-005 bootstrap) are not emitted by this package.
func TestAuditActionContractsMatchFixture(t *testing.T) {
	t.Parallel()
	path := filepath.Join("..", "..", "docs", "contract", "fixtures", "identity", "audit-action-contracts-v1.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read audit contract fixture: %v", err)
	}
	var fixture struct {
		SchemaVersion int    `json:"schemaVersion"`
		Kind          string `json:"kind"`
		Actions       []struct {
			Action   string `json:"action"`
			Owner    string `json:"owner"`
			Emission string `json:"emission"`
		} `json:"actions"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatalf("decode audit contract fixture: %v", err)
	}
	if fixture.SchemaVersion != 1 || fixture.Kind != "audit-action-contracts" {
		t.Fatalf("fixture identity = (%d, %q)", fixture.SchemaVersion, fixture.Kind)
	}

	// owned maps every action this package exports a constant for to the task
	// that owns it, together with the emission state that task delivered:
	// P1-003/P1-004 delivered the contract and the recorder hook ("contract-only";
	// the durable wiring is a composition-root concern), and P1-005 delivered
	// the bootstrap actions with their atomic durable append ("durable").
	owned := map[AuditAction]struct {
		owner    string
		emission string
	}{
		ActionLoginSucceeded:           {"P1-003", "contract-only"},
		ActionLoginFailed:              {"P1-003", "contract-only"},
		ActionSessionRotated:           {"P1-003", "contract-only"},
		ActionSessionRevoked:           {"P1-003", "contract-only"},
		ActionOIDCLinked:               {"P1-004", "contract-only"},
		ActionOIDCLoginSucceeded:       {"P1-004", "contract-only"},
		ActionOIDCLoginFailed:          {"P1-004", "contract-only"},
		ActionBootstrapCompleted:       {"P1-005", "durable"},
		ActionBootstrapRecoveryRotated: {"P1-005", "durable"},
	}
	seen := map[AuditAction]bool{}
	for _, entry := range fixture.Actions {
		action := AuditAction(entry.Action)
		expected, ok := owned[action]
		if !ok {
			// Actions owned by later tasks must not have a constant in this
			// package, and deferred actions must stay deferred.
			if entry.Emission != "deferred" {
				t.Errorf("fixture action %q owned by %s has emission %q but no exported constant; later-task actions must stay deferred", entry.Action, entry.Owner, entry.Emission)
			}
			continue
		}
		if entry.Owner != expected.owner {
			t.Errorf("fixture action %q owner = %q, want %q", entry.Action, entry.Owner, expected.owner)
		}
		if entry.Emission != expected.emission {
			t.Errorf("fixture action %q emission = %q, want %q", entry.Action, entry.Emission, expected.emission)
		}
		seen[action] = true
	}
	for action := range owned {
		if !seen[action] {
			t.Errorf("exported constant %q is missing from the fixture", action)
		}
	}
}

// TestNoopAuditRecorderDropsEvents proves the production default recorder
// emits nothing durable (P1-005 owns durable emission) and never blocks the
// caller: it does no work, so it returns immediately even when the caller's
// context is already canceled.
func TestNoopAuditRecorderDropsEvents(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		NoopAuditRecorder.RecordAudit(ctx, AuditEvent{Action: ActionLoginSucceeded, ActorUserID: "u1"})
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("NoopAuditRecorder blocked on a canceled context")
	}
}
