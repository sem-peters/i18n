package contract

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

const (
	VendorSQLite     = "SQLite"
	VendorPostgreSQL = "PostgreSQL"
)

var (
	// ErrBackendIdentityUnavailable reports that vendor or target evidence could
	// not be obtained. Callers must not migrate or write after this error.
	ErrBackendIdentityUnavailable = errors.New("backend identity unavailable")
	// ErrBackendIdentityMismatch reports that the server, target, or adapter
	// label does not match the independently verified identity.
	ErrBackendIdentityMismatch = errors.New("backend identity mismatch")
	// ErrUnsupportedBackendVendor rejects wire-compatible products that are not
	// the required database vendor.
	ErrUnsupportedBackendVendor = errors.New("unsupported database vendor")
	// ErrIsolatedDSNNotOwned rejects caller-owned targets in isolated evidence.
	ErrIsolatedDSNNotOwned = errors.New("isolated target requires an adapter-owned database")
)

// TargetIdentity contains nonsecret connection and server identity metadata.
// Passwords, passfiles, service files, certificates, and raw DSNs are
// deliberately excluded.
type TargetIdentity struct {
	Backend       Backend `json:"backend"`
	Vendor        string  `json:"vendor"`
	Host          string  `json:"host,omitempty"`
	Port          uint16  `json:"port,omitempty"`
	Database      string  `json:"database,omitempty"`
	User          string  `json:"user,omitempty"`
	SSLMode       string  `json:"sslMode,omitempty"`
	TLS           bool    `json:"tls"`
	ServerAddress string  `json:"serverAddress,omitempty"`
}

// Identity is independently queried from the server. ConfiguredTarget records
// the allowlisted client target; Target records the server-side identity.
type Identity struct {
	Target           TargetIdentity `json:"target"`
	ConfiguredTarget TargetIdentity `json:"configuredTarget"`
	Version          string         `json:"version"`
	VendorEvidence   string         `json:"vendorEvidence,omitempty"`
	Schema           string         `json:"schema,omitempty"`
}

// IdentityVerifier queries vendor-specific evidence. Implementations must not
// derive the answer from Handle.Backend or another caller-supplied label.
type IdentityVerifier func(context.Context, *sql.DB) (Identity, error)

// HandleOption configures neutral identity and ownership metadata.
type HandleOption func(*Handle)

// WithExpectedTarget records the allowlisted target that preflight must prove.
func WithExpectedTarget(target TargetIdentity) HandleOption {
	return func(h *Handle) {
		h.expectedTarget = target
		h.Target = target
		if target.Database != "" {
			h.Database = target.Database
		}
	}
}

// WithIdentityVerifier installs the vendor-specific preflight query.
func WithIdentityVerifier(verifier IdentityVerifier) HandleOption {
	return func(h *Handle) { h.identityVerifier = verifier }
}

// WithIsolatedOwnership records that the adapter created and owns the target.
// It does not assert that cleanup has completed.
func WithIsolatedOwnership(owned bool) HandleOption {
	return func(h *Handle) { h.isolationOwned = owned }
}

// VendorForBackend returns the only vendor accepted for a backend.
func VendorForBackend(backend Backend) (string, error) {
	switch backend {
	case BackendSQLite:
		return VendorSQLite, nil
	case BackendPostgreSQL:
		return VendorPostgreSQL, nil
	default:
		return "", fmt.Errorf("%w: unsupported backend %q", ErrBackendIdentityMismatch, backend)
	}
}

// PreflightIdentity queries the actual vendor and target and compares them
// with the allowlisted expectation. It is safe to call again immediately
// before migrations or writes; successful evidence is cached for reporting.
func (h *Handle) PreflightIdentity(ctx context.Context) (Identity, error) {
	if h == nil {
		return Identity{}, fmt.Errorf("%w: nil handle", ErrBackendIdentityUnavailable)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	h.closeMu.Lock()
	if h.dbClosed {
		h.closeMu.Unlock()
		return Identity{}, fmt.Errorf("%w: handle is closed", ErrBackendIdentityUnavailable)
	}
	db := h.DB
	label := h.Backend
	expected := h.expectedTarget
	verifier := h.identityVerifier
	schema := h.Schema
	h.closeMu.Unlock()

	if db == nil || verifier == nil {
		return Identity{}, fmt.Errorf("%w: no vendor verifier installed", ErrBackendIdentityUnavailable)
	}
	if expected.Backend == "" {
		return Identity{}, fmt.Errorf("%w: expected backend is empty", ErrBackendIdentityMismatch)
	}
	if label != expected.Backend {
		return Identity{}, fmt.Errorf("%w: handle label %q does not match expected %q", ErrBackendIdentityMismatch, label, expected.Backend)
	}
	expectedVendor, err := VendorForBackend(expected.Backend)
	if err != nil {
		return Identity{}, err
	}
	if expected.Vendor != "" && expected.Vendor != expectedVendor {
		return Identity{}, fmt.Errorf("%w: expected vendor %q for %s", ErrUnsupportedBackendVendor, expected.Vendor, expected.Backend)
	}
	if expected.Backend == BackendPostgreSQL && (expected.Database == "" || expected.User == "") {
		return Identity{}, fmt.Errorf("%w: PostgreSQL target database and user must be explicit", ErrBackendIdentityMismatch)
	}

	actual, err := verifier(ctx, db)
	if err != nil {
		return Identity{}, errors.Join(
			fmt.Errorf("%w: vendor or target query failed", ErrBackendIdentityUnavailable),
			err,
		)
	}
	if err := validateIdentity(expected, expectedVendor, schema, actual); err != nil {
		return Identity{}, err
	}
	actual.ConfiguredTarget = expected

	h.closeMu.Lock()
	defer h.closeMu.Unlock()
	if h.dbClosed {
		return Identity{}, fmt.Errorf("%w: handle closed during preflight", ErrBackendIdentityUnavailable)
	}
	h.identity = actual
	h.identityVerified = true
	h.Target = expected
	if h.Database == "" {
		h.Database = actual.Target.Database
	}
	return actual, nil
}

func validateIdentity(expected TargetIdentity, expectedVendor, expectedSchema string, actual Identity) error {
	if strings.TrimSpace(actual.Version) == "" || strings.TrimSpace(actual.VendorEvidence) == "" {
		return fmt.Errorf("%w: empty version or vendor evidence", ErrBackendIdentityUnavailable)
	}
	if actual.Target.Backend != expected.Backend || actual.Target.Vendor != expectedVendor {
		return errors.Join(
			fmt.Errorf("%w: got backend %q vendor %q, want backend %q vendor %q", ErrBackendIdentityMismatch, actual.Target.Backend, actual.Target.Vendor, expected.Backend, expectedVendor),
			ErrUnsupportedBackendVendor,
		)
	}
	if expected.Database != "" && actual.Target.Database != expected.Database {
		return fmt.Errorf("%w: database %q does not match expected target", ErrBackendIdentityMismatch, actual.Target.Database)
	}
	if expected.Backend == BackendPostgreSQL {
		if actual.Target.Database == "" || actual.Target.User == "" {
			return fmt.Errorf("%w: server returned an incomplete PostgreSQL target", ErrBackendIdentityUnavailable)
		}
		if actual.Target.User != expected.User {
			return fmt.Errorf("%w: user %q does not match expected target", ErrBackendIdentityMismatch, actual.Target.User)
		}
		if expected.Port != 0 && actual.Target.Port != expected.Port {
			return fmt.Errorf("%w: server port %d does not match expected target", ErrBackendIdentityMismatch, actual.Target.Port)
		}
		if actual.Target.TLS != expected.TLS {
			return fmt.Errorf("%w: transport security does not match expected target", ErrBackendIdentityMismatch)
		}
	}
	if expectedSchema != "" && actual.Schema != expectedSchema {
		return fmt.Errorf("%w: schema %q does not match expected target", ErrBackendIdentityMismatch, actual.Schema)
	}
	return nil
}

// VerifiedIdentity returns the last successful preflight evidence without
// performing another query.
func (h *Handle) VerifiedIdentity() (Identity, bool) {
	if h == nil {
		return Identity{}, false
	}
	h.closeMu.Lock()
	defer h.closeMu.Unlock()
	return h.identity, h.identityVerified
}

// IsolationOwned reports whether this handle represents an adapter-owned
// isolated target whose identity was verified. It is not a cleanup assertion.
func (h *Handle) IsolationOwned() bool {
	if h == nil {
		return false
	}
	h.closeMu.Lock()
	defer h.closeMu.Unlock()
	return h.isolationOwned && h.identityVerified
}

// CleanupVerified reports successful identity verification, main-pool close,
// and adapter-owned target cleanup. Non-isolated handles always return false.
func (h *Handle) CleanupVerified() bool {
	if h == nil {
		return false
	}
	h.closeMu.Lock()
	defer h.closeMu.Unlock()
	return h.cleaned && h.cleanupVerified && h.dbCloseErr == nil
}
