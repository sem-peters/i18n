// Package health evaluates server liveness and readiness (implementation plan
// P1-002; requirement OPS-003). Liveness is dependency-free and served by the
// HTTP layer directly; readiness is evaluated by a Checker against the
// server's real dependencies: database connectivity and production migration
// status.
//
// Readiness reports carry stable machine-readable reason codes instead of raw
// error strings: the endpoint is unauthenticated (load balancers must reach
// it), so internal error detail is never echoed to the client and secret
// material cannot leak through it (OPS-003 redaction rule).
//
// Every evaluation is bounded by ReadinessTimeout so a hung database cannot
// hold a probe — and its pooled connection — indefinitely. When connectivity
// fails, the migration status check is skipped entirely: it could not produce
// a meaningful answer anyway, and running it would double the hang time and
// the log volume of an outage.
package health

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/storage/contract"
)

// ReadinessTimeout bounds one readiness evaluation. A probe that cannot
// complete within this budget reports not_ready rather than hanging.
const ReadinessTimeout = 5 * time.Second

// Report and check status values emitted by the readiness endpoint.
const (
	StatusReady    = "ready"
	StatusNotReady = "not_ready"

	CheckOK   = "ok"
	CheckFail = "fail"
)

// Readiness check names.
const (
	CheckDatabase   = "database"
	CheckMigrations = "migrations"
)

// Stable machine-readable failure reasons. They deliberately contain no
// error text, host names, or credentials.
const (
	ReasonNotConfigured         = "not_configured"
	ReasonUnreachable           = "unreachable"
	ReasonStatusUnknown         = "status_unknown"
	ReasonPendingMigrations     = "pending_migrations"
	ReasonSchemaNewerThanBinary = "schema_newer_than_binary"
)

// CheckResult is the outcome of one readiness dependency check.
type CheckResult struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

// Report is the complete readiness evaluation returned by the /readyz
// endpoint.
type Report struct {
	Status string        `json:"status"`
	Checks []CheckResult `json:"checks"`
}

// Ready reports whether every check passed.
func (r Report) Ready() bool { return r.Status == StatusReady }

// Checker evaluates the readiness of the server's dependencies.
type Checker interface {
	Check(ctx context.Context) Report
}

// DatabaseChecker checks database connectivity and production migration
// status against an open storage handle. It runs unchanged on both backends
// (ARC-003): connectivity uses the handle's own ping and migration status uses
// the production migration catalog.
//
// The zero value is not usable; construct one with NewDatabaseChecker.
type DatabaseChecker struct {
	Handle  *contract.Handle
	Backend contract.Backend

	// Logger receives transition logs; nil uses slog.Default(). Failures are
	// logged only when a check transitions into a new state, so an outage
	// produces one line per transition instead of one line per probe, and a
	// recovery is logged once at INFO level.
	Logger *slog.Logger

	mu           sync.Mutex
	pinnedStatus *migrations.Status
	lastLogged   map[string]string
}

// NewDatabaseChecker builds a readiness checker for one open storage handle.
// By default every Check re-verifies migration status against the database.
func NewDatabaseChecker(handle *contract.Handle, backend contract.Backend) *DatabaseChecker {
	return &DatabaseChecker{Handle: handle, Backend: backend}
}

// PinStatus records the migration status verified at startup so later checks
// skip the status query and collapse to a connectivity ping. This is sound
// only because the v1 topology is single-node (ARC-001) and production
// migrations run exclusively at startup: the schema cannot change underneath
// a running process. Environments where the target database can be replaced
// while the process runs (for example external failover) must not pin and
// should keep the default per-check verification.
//
// The status is deep-copied: the caller retains ownership of its slices and
// later mutations cannot alter what the checker reports.
func (c *DatabaseChecker) PinStatus(status migrations.Status) {
	c.mu.Lock()
	defer c.mu.Unlock()
	pinned := copyStatus(status)
	c.pinnedStatus = &pinned
}

// copyStatus deep-copies a migration status, including its version slices, so
// shared backing arrays cannot leak mutations across the pin boundary.
func copyStatus(status migrations.Status) migrations.Status {
	copied := status
	copied.PendingVersions = append([]int64(nil), status.PendingVersions...)
	copied.UnknownVersions = append([]int64(nil), status.UnknownVersions...)
	return copied
}

// Check evaluates database connectivity and migration status within
// ReadinessTimeout. A nil handle fails both checks as not_configured; an
// unreachable database fails the connectivity check and short-circuits — the
// migration status check is skipped because it cannot produce a meaningful
// answer without connectivity; a database whose schema is newer than this
// binary (a downgrade) is never ready (OPS-002 restricted downgrade paths).
func (c *DatabaseChecker) Check(ctx context.Context) Report {
	if c == nil || c.Handle == nil {
		return Report{
			Status: StatusNotReady,
			Checks: []CheckResult{
				{Name: CheckDatabase, Status: CheckFail, Reason: ReasonNotConfigured},
				{Name: CheckMigrations, Status: CheckFail, Reason: ReasonNotConfigured},
			},
		}
	}

	// Bound the whole evaluation so a hung database cannot hold the probe —
	// and its pooled connection — past the budget.
	ctx, cancel := context.WithTimeout(ctx, ReadinessTimeout)
	defer cancel()

	if err := c.Handle.PingContext(ctx); err != nil {
		// The raw error is deliberately neither logged nor returned:
		// connection errors can embed target details, and the endpoint is
		// unauthenticated (OPS-003 redaction rule).
		c.logTransition(CheckDatabase, CheckFail, ReasonUnreachable)
		// Short-circuit: without connectivity the migration status check
		// cannot answer, and running it would double the hang time and log
		// volume of the outage.
		return Report{
			Status: StatusNotReady,
			Checks: []CheckResult{{Name: CheckDatabase, Status: CheckFail, Reason: ReasonUnreachable}},
		}
	}
	c.logTransition(CheckDatabase, CheckOK, "")

	status, err := c.migrationStatus(ctx)
	switch {
	case err != nil:
		c.logTransition(CheckMigrations, CheckFail, ReasonStatusUnknown)
		return notReady(CheckResult{Name: CheckDatabase, Status: CheckOK},
			CheckResult{Name: CheckMigrations, Status: CheckFail, Reason: ReasonStatusUnknown})
	case len(status.UnknownVersions) > 0:
		c.logTransition(CheckMigrations, CheckFail, ReasonSchemaNewerThanBinary,
			"unknown_versions", status.UnknownVersions)
		return notReady(CheckResult{Name: CheckDatabase, Status: CheckOK},
			CheckResult{Name: CheckMigrations, Status: CheckFail, Reason: ReasonSchemaNewerThanBinary})
	case status.PendingCount > 0:
		c.logTransition(CheckMigrations, CheckFail, ReasonPendingMigrations,
			"pending_versions", status.PendingVersions)
		return notReady(CheckResult{Name: CheckDatabase, Status: CheckOK},
			CheckResult{Name: CheckMigrations, Status: CheckFail, Reason: ReasonPendingMigrations})
	default:
		c.logTransition(CheckMigrations, CheckOK, "")
		return Report{
			Status: StatusReady,
			Checks: []CheckResult{
				{Name: CheckDatabase, Status: CheckOK},
				{Name: CheckMigrations, Status: CheckOK},
			},
		}
	}
}

// migrationStatus returns an independent copy of the pinned status when one
// was recorded at startup, and otherwise queries the database. The copy keeps
// the pinned record immutable even if a caller mutates the returned slices.
func (c *DatabaseChecker) migrationStatus(ctx context.Context) (migrations.Status, error) {
	c.mu.Lock()
	pinned := c.pinnedStatus
	c.mu.Unlock()
	if pinned != nil {
		return copyStatus(*pinned), nil
	}
	return migrations.CheckStatus(ctx, c.Handle.DB, c.Backend)
}

// logTransition logs a check result only when it differs from the last logged
// state for that check: an outage produces one line per transition instead of
// one line per probe, a changed failure reason is logged once, and a recovery
// is logged once at INFO level. An initially healthy check logs nothing.
// Optional detail key-values (for example pending version lists) are attached
// to failure lines for operator diagnostics.
func (c *DatabaseChecker) logTransition(name, status, reason string, detail ...any) {
	state := status + "/" + reason
	c.mu.Lock()
	previous, seen := c.lastLogged[name]
	if seen && previous == state {
		c.mu.Unlock()
		return
	}
	if c.lastLogged == nil {
		c.lastLogged = make(map[string]string)
	}
	c.lastLogged[name] = state
	logger := c.Logger
	c.mu.Unlock()

	if logger == nil {
		logger = slog.Default()
	}
	wasFailing := seen && previous != CheckOK+"/"
	switch {
	case status == CheckOK && wasFailing:
		logger.Info("readiness check recovered", "check", name, "backend", c.Backend)
	case status == CheckOK:
		// An initially healthy check is not log-worthy.
	default:
		// A new failure, or a failure whose reason changed.
		fields := []any{"check", name, "backend", c.Backend, "reason", reason}
		fields = append(fields, detail...)
		logger.Warn("readiness check failing", fields...)
	}
}

// notReady builds a not-ready report from the given check results.
func notReady(checks ...CheckResult) Report {
	return Report{Status: StatusNotReady, Checks: checks}
}
