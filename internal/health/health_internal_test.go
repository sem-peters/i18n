package health

import (
	"context"
	"testing"

	"github.com/sempeters/i18n/internal/migrations"
)

// TestMigrationStatusReturnsIndependentCopies proves the pinned status cannot
// be mutated through the slices migrationStatus returns: each call hands out
// fresh backing arrays (round-3 hardening, consistent with cloneMigrations).
// This white-box test needs no database: a pinned checker never touches its
// handle on the status path.
func TestMigrationStatusReturnsIndependentCopies(t *testing.T) {
	checker := &DatabaseChecker{}
	checker.PinStatus(migrations.Status{
		Backend:         "sqlite",
		PendingCount:    1,
		PendingVersions: []int64{7},
		UnknownVersions: []int64{9},
	})

	first, err := checker.migrationStatus(context.Background())
	if err != nil {
		t.Fatalf("migrationStatus: %v", err)
	}
	first.PendingVersions[0] = 999
	first.UnknownVersions[0] = 999

	second, err := checker.migrationStatus(context.Background())
	if err != nil {
		t.Fatalf("migrationStatus: %v", err)
	}
	if second.PendingVersions[0] != 7 || second.UnknownVersions[0] != 9 {
		t.Fatalf("migrationStatus returned a shared backing array: %+v", second)
	}
}

// TestPinStatusCopiesOnTheWayIn proves the checker does not retain the
// caller's slice backing arrays (white-box complement of the black-box log
// test in health_test.go).
func TestPinStatusCopiesOnTheWayIn(t *testing.T) {
	checker := &DatabaseChecker{}
	caller := migrations.Status{PendingCount: 1, PendingVersions: []int64{7}}
	checker.PinStatus(caller)
	caller.PendingVersions[0] = 999

	got, err := checker.migrationStatus(context.Background())
	if err != nil {
		t.Fatalf("migrationStatus: %v", err)
	}
	if got.PendingVersions[0] != 7 {
		t.Fatalf("PinStatus retained the caller's backing array: %+v", got)
	}
}
