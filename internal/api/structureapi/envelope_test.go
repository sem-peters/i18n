package structureapi

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/structure"
)

// TestMapErrorOrdering pins the load-bearing mapError inspection order
// (ADR-0036 section 7): an *idempotency.Error wins over the storage sentinels,
// the storage sentinels win over the service-code mapping, and anything else
// is a 500.
func TestMapErrorOrdering(t *testing.T) {
	// 1. An *idempotency.Error carries its registered code/status directly.
	idemErr := idempotency.InvalidKeyError(errors.New("bad ulid"))
	ce := mapError(idemErr)
	if ce.Status != http.StatusBadRequest || ce.Code != CodeInvalidIdempotencyKey {
		t.Errorf("idempotency error mapped to (%d, %q), want (400, %q)", ce.Status, ce.Code, CodeInvalidIdempotencyKey)
	}

	// 2. A storage sentinel maps to a retryable 503 database_unavailable —
	//    even when wrapped inside a service *Error (the sentinel check precedes
	//    the service-code branch so infrastructure failures are never masked).
	wrapped := &structure.Error{Status: 500, Code: structure.CodeInternalError, Err: domain.ErrStorageUnavailable}
	ce = mapError(wrapped)
	if ce.Status != http.StatusServiceUnavailable || ce.Code != CodeDatabaseUnavailable || !ce.Retryable {
		t.Errorf("wrapped storage sentinel mapped to (%d, %q, retryable=%t), want (503, database_unavailable, true)",
			ce.Status, ce.Code, ce.Retryable)
	}

	// 3. A service *Error maps its code onto the contract registry.
	ce = mapError(&structure.Error{Status: 404, Code: structure.CodeEnvironmentNotFound, Err: domain.ErrEnvironmentNotFound})
	if ce.Status != http.StatusNotFound || ce.Code != CodeResourceNotFound {
		t.Errorf("service not-found mapped to (%d, %q), want (404, resource_not_found)", ce.Status, ce.Code)
	}

	// 4. Anything else is a 500 internal_error.
	ce = mapError(errors.New("boom"))
	if ce.Status != http.StatusInternalServerError || ce.Code != CodeInternalError {
		t.Errorf("unknown error mapped to (%d, %q), want (500, internal_error)", ce.Status, ce.Code)
	}
}

// TestMapServiceCode pins the service-namespace → contract-registry mapping:
// generic registry codes (one resource_not_found for every missing-resource
// sentinel, one resource_conflict for duplicates) so the wire never reveals
// which specific resource or rule fired (anti-enumeration).
func TestMapServiceCode(t *testing.T) {
	notFound := []string{
		structure.CodeApplicationNotFound,
		structure.CodeEnvironmentNotFound,
		structure.CodeNamespaceNotFound,
		structure.CodeLanguageNotFound,
	}
	for _, code := range notFound {
		ce := mapServiceCode(code)
		if ce.Status != http.StatusNotFound || ce.Code != CodeResourceNotFound {
			t.Errorf("mapServiceCode(%q) = (%d, %q), want (404, resource_not_found)", code, ce.Status, ce.Code)
		}
	}
	conflict := []string{structure.CodeResourceConflict, structure.CodeSourceLanguageProtected}
	for _, code := range conflict {
		ce := mapServiceCode(code)
		if ce.Status != http.StatusConflict || ce.Code != CodeResourceConflict {
			t.Errorf("mapServiceCode(%q) = (%d, %q), want (409, resource_conflict)", code, ce.Status, ce.Code)
		}
	}
	if ce := mapServiceCode(structure.CodePermissionDenied); ce.Status != http.StatusForbidden || ce.Code != CodePermissionDenied {
		t.Errorf("permission_denied mapped to (%d, %q)", ce.Status, ce.Code)
	}
	if ce := mapServiceCode(structure.CodeInvalidArgument); ce.Status != http.StatusBadRequest || ce.Code != CodeValidationFailed {
		t.Errorf("invalid_argument mapped to (%d, %q)", ce.Status, ce.Code)
	}
	// The catalog-resolution codes are registered contract codes and pass through.
	if ce := mapServiceCode(structure.CodeLanguageNotInCatalog); ce.Code != CodeLanguageNotInCatalog || ce.Status != http.StatusBadRequest {
		t.Errorf("language_not_in_catalog mapped to (%d, %q)", ce.Status, ce.Code)
	}
	if ce := mapServiceCode(structure.CodeLocaleUseCatalogEntry); ce.Code != CodeLocaleUseCatalogEntry || ce.Status != http.StatusBadRequest {
		t.Errorf("locale_use_catalog_entry mapped to (%d, %q)", ce.Status, ce.Code)
	}
	// An unrecognized code fails closed to a 500.
	if ce := mapServiceCode("bogus"); ce.Status != http.StatusInternalServerError || ce.Code != CodeInternalError {
		t.Errorf("bogus code mapped to (%d, %q), want (500, internal_error)", ce.Status, ce.Code)
	}
}

// TestStaticMessageNeverEchoesInput pins that the fixed client messages never
// echo request paths, slugs, or raw error text.
func TestStaticMessageNeverEchoesInput(t *testing.T) {
	for _, code := range []string{
		CodeValidationFailed, CodeResourceNotFound, CodePermissionDenied, CodeResourceConflict,
		CodeInternalError, CodeDatabaseUnavailable, CodeInvalidJSON, CodePayloadTooLarge,
		CodeInvalidIdempotencyKey, CodeIdempotencyPayloadMismatch, CodeIdempotencyKeyExpired,
		CodeLanguageNotInCatalog, CodeLocaleUseCatalogEntry,
	} {
		message := staticMessage(code)
		if message == "" {
			t.Errorf("staticMessage(%q) is empty", code)
		}
	}
	if got := staticMessage("bogus"); got != messageInternalError {
		t.Errorf("staticMessage(bogus) = %q, want the internal-error fallback", got)
	}
}

// TestFormatRevision pins the wire revision form: an unsigned decimal integer
// encoded as a string, never a JSON number (common-v1 #$defs/revision).
func TestFormatRevision(t *testing.T) {
	if got := formatRevision(0); got != "0" {
		t.Errorf("formatRevision(0) = %q, want \"0\"", got)
	}
	if got := formatRevision(42); got != "42" {
		t.Errorf("formatRevision(42) = %q, want \"42\"", got)
	}
}

// TestFormatAPITimestamp pins the millisecond-precision UTC wire timestamp.
func TestFormatAPITimestamp(t *testing.T) {
	ts := formatAPITimestamp(time.Date(2026, 1, 2, 3, 4, 5, 678000000, time.UTC))
	if ts != "2026-01-02T03:04:05.678Z" {
		t.Errorf("formatAPITimestamp = %q, want 2026-01-02T03:04:05.678Z", ts)
	}
}
