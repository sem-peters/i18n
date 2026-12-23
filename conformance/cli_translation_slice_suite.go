package conformance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/api/client"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/identity"
)

// CLITranslationSliceSuite is the executable mapping for the CLI translation
// slice (implementation plan P2-011, REQ CLT-002, CLT-003, CLT-004, CLT-005,
// API-008). It runs the public client package (api/client) — the same code
// cmd/i18nctl drives — against the real P2-009 canonical translation HTTP
// surface (internal/api/translationapi behind the P2-005 reqscope
// middleware) over real HTTP via httptest, with real API-key credentials
// (P2-004), real grants, and the real P2-001 engine and API-008 idempotency
// primitive, on every selected backend leg.
//
// The suite proves the public-contract-only boundary (ADR-0002): the client
// imports no internal/ server package and still interoperates with the real
// server byte for byte — canonical request shapes, structured errors, the
// missing-versus-empty distinction (DOM-009), cursor pagination (DOM-012),
// and the API-008 four-case rendering (first-execution success, recorded
// failure, replay, pre-record rejection) including payload-mismatch 409 and
// expiry 410.
//
// It claims NO cmd/server mounting (P2-014), NO browser CSRF flow (mutations
// use API-key bearer credentials), and NO user token flows (the P2-001
// server routes for local login / OIDC device / refresh / revocation are
// contract-only until that task lands; ADR-0021).
func CLITranslationSliceSuite() Suite {
	return Suite{
		Name: "cli_translation_slice",
		Cases: []Case{
			{Name: "native_identity", Requirements: []string{"CLT-005", "CLT-002"}, Run: cliNativeIdentity},
			{Name: "translation_commands", Requirements: []string{"CLT-003", "API-001", "DOM-009"}, Run: cliTranslationCommands},
			{Name: "write_idempotency", Requirements: []string{"API-008", "CLT-004"}, Run: cliWriteIdempotency},
			{Name: "expiry_410", Requirements: []string{"API-008", "CLT-004"}, Run: cliExpiry410},
			{Name: "stable_json_ndjson", Requirements: []string{"CLT-004", "API-001"}, Run: cliStableJSON},
			{Name: "structured_error_exit_mapping", Requirements: []string{"CLT-004", "API-001"}, Run: cliStructuredErrorExitMapping},
			{Name: "pagination_through_client", Requirements: []string{"CLT-004", "DOM-012"}, Run: cliPaginationThroughClient},
		},
	}
}

// newCLIClient builds one public client bound to the real mounted handler
// over httptest, authenticating with the given API-key secret. The client
// clock is bound to the leg's manual clock so the ULID idempotency keys it
// generates stay within the server's accepted clock skew (the same
// synchronization a production deployment maintains between a client and the
// server; ADR-0012 clock-skew bound).
func newCLIClient(t *testing.T, ctx *Context, handler http.Handler, secret string) *client.Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	apiClient, err := client.New(server.URL, secret, client.WithClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}
	return apiClient
}

// cliNativeIdentity proves the API-key authentication path end to end: a
// valid key authenticates, an unknown key is 401 authentication_failed, and
// no credential is 401 authentication_required — the exact credential
// resolution contract the CLI relies on (P2-004, P2-005).
func cliNativeIdentity(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "acme", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)

	// A valid API-key credential authenticates.
	apiClient := newCLIClient(t, ctx, handler, secret)
	if _, err := apiClient.GetKey(context.Background(), application.Slug, "dev", "app", "missing"); err == nil {
		t.Fatal("GetKey on a missing key = nil error, want 404")
	} else {
		var clientErr *client.Error
		if !errors.As(err, &clientErr) {
			t.Fatalf("err type = %T, want *client.Error", err)
		}
		if clientErr.Status != 404 {
			t.Fatalf("authenticated GetKey status = %d, want 404 (the credential worked; the key is absent)", clientErr.Status)
		}
	}

	// An unknown API-key secret is 401 authentication_failed (indistinguishable
	// from every other credential failure).
	badClient := newCLIClient(t, ctx, handler, "i18n_k_wrongsecretwrongsecretwrongsecret12")
	_, err := badClient.GetKey(context.Background(), application.Slug, "dev", "app", "missing")
	var clientErr *client.Error
	if !errors.As(err, &clientErr) {
		t.Fatalf("bad-credential err = %v, want *client.Error", err)
	}
	if clientErr.Status != 401 {
		t.Errorf("bad-credential status = %d, want 401", clientErr.Status)
	}
	if got := clientErr.ExitCode(); got != client.ExitUnauthenticated {
		t.Errorf("bad-credential exit code = %d, want %d", got, client.ExitUnauthenticated)
	}

	// No credential at all is 401 authentication_required.
	anonymousClient := newCLIClient(t, ctx, handler, "")
	_, err = anonymousClient.GetKey(context.Background(), application.Slug, "dev", "app", "missing")
	if !errors.As(err, &clientErr) {
		t.Fatalf("anonymous err = %v, want *client.Error", err)
	}
	if clientErr.Status != 401 {
		t.Errorf("anonymous status = %d, want 401", clientErr.Status)
	}
}

// cliTranslationCommands proves the full translation CRUD lifecycle through
// the public client against the real server: put key, put value, get value
// (present, empty, and missing), get key, list cells, delete value, delete
// key — with the DOM-009 missing-versus-empty distinction preserved.
func cliTranslationCommands(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "acme", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	apiClient := newCLIClient(t, ctx, handler, secret)
	bg := context.Background()
	app := application.Slug

	// PutKey creates presence.
	if _, _, err := apiClient.PutKey(bg, app, "dev", "app", "hello.world", client.MutationOptions{}); err != nil {
		t.Fatalf("PutKey: %v", err)
	}
	// GetKey reads presence back.
	keyResource, err := apiClient.GetKey(bg, app, "dev", "app", "hello.world")
	if err != nil {
		t.Fatalf("GetKey: %v", err)
	}
	if !keyResource.Present || keyResource.TranslationKey != "hello.world" {
		t.Errorf("GetKey = %+v, want present hello.world", keyResource)
	}

	// A missing value reads as value=null with valueRevision "0" (DOM-009).
	missing, err := apiClient.GetValue(bg, app, "dev", "app", "hello.world", "en")
	if err != nil {
		t.Fatalf("GetValue missing: %v", err)
	}
	if missing.Value != nil || missing.ValueRevision != "0" {
		t.Errorf("missing value = %+v, want value=null revision 0", missing)
	}

	// PutValue writes an exact value; GetValue reads it back byte-identical.
	if _, _, err := apiClient.PutValue(bg, app, "dev", "app", "hello.world", "en", "Hello, world!", client.PutValueOptions{}); err != nil {
		t.Fatalf("PutValue: %v", err)
	}
	present, err := apiClient.GetValue(bg, app, "dev", "app", "hello.world", "en")
	if err != nil {
		t.Fatalf("GetValue present: %v", err)
	}
	if present.Value == nil || *present.Value != "Hello, world!" {
		t.Errorf("present value = %+v, want %q", present.Value, "Hello, world!")
	}
	if present.ValueRevision == "0" {
		t.Error("present valueRevision = 0, want a positive version")
	}

	// A present empty string stays present and distinct from missing.
	if _, _, err := apiClient.PutValue(bg, app, "dev", "app", "hello.world", "de", "", client.PutValueOptions{}); err != nil {
		t.Fatalf("PutValue empty: %v", err)
	}
	empty, err := apiClient.GetValue(bg, app, "dev", "app", "hello.world", "de")
	if err != nil {
		t.Fatalf("GetValue empty: %v", err)
	}
	if empty.Value == nil || *empty.Value != "" {
		t.Errorf("empty value = %+v, want present empty string", empty.Value)
	}

	// ListCells returns the grid with both cells.
	page, err := apiClient.ListCells(bg, app, "dev", "app", client.ListOptions{})
	if err != nil {
		t.Fatalf("ListCells: %v", err)
	}
	if len(page.Items) == 0 {
		t.Fatal("ListCells returned zero items, want the grid cells")
	}

	// DeleteValue returns the value to missing while presence remains.
	if _, _, err := apiClient.DeleteValue(bg, app, "dev", "app", "hello.world", "en", client.MutationOptions{}); err != nil {
		t.Fatalf("DeleteValue: %v", err)
	}
	afterDelete, err := apiClient.GetValue(bg, app, "dev", "app", "hello.world", "en")
	if err != nil {
		t.Fatalf("GetValue after delete: %v", err)
	}
	if afterDelete.Value != nil || afterDelete.ValueRevision != "0" {
		t.Errorf("after DeleteValue = %+v, want missing", afterDelete)
	}
	if _, err := apiClient.GetKey(bg, app, "dev", "app", "hello.world"); err != nil {
		t.Errorf("GetKey after DeleteValue: %v (presence must remain)", err)
	}

	// DeleteKey removes presence; GetKey then answers 404.
	if _, _, err := apiClient.DeleteKey(bg, app, "dev", "app", "hello.world", client.MutationOptions{}); err != nil {
		t.Fatalf("DeleteKey: %v", err)
	}
	_, err = apiClient.GetKey(bg, app, "dev", "app", "hello.world")
	var clientErr *client.Error
	if !errors.As(err, &clientErr) || clientErr.Status != 404 {
		t.Errorf("GetKey after DeleteKey err = %v, want 404", err)
	}
}

// cliWriteIdempotency proves the API-008 wire behavior through the public
// client: same-key replay returns the original result with Replayed=true,
// same-key-different-payload returns 409 idempotency_payload_mismatch, and
// the client surfaces the four-case rendering distinctly.
func cliWriteIdempotency(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "acme", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	apiClient := newCLIClient(t, ctx, handler, secret)
	bg := context.Background()
	app := application.Slug

	// The caller supplies one canonical ULID; the first execution records it.
	// The key timestamp uses the leg's manual clock so it stays within the
	// server's accepted clock skew.
	key, err := client.NewULID(ctx.Clock.Now())
	if err != nil {
		t.Fatalf("NewULID: %v", err)
	}
	first, replayed, err := apiClient.PutValue(bg, app, "dev", "app", "idem.key", "en", "first-value", client.PutValueOptions{IdempotencyKey: key})
	if err != nil {
		t.Fatalf("first PutValue: %v", err)
	}
	if replayed {
		t.Fatal("first execution replayed = true, want false")
	}
	if _, ok := first.(*client.MutationResultEnvelope); !ok {
		t.Fatalf("first result type = %T, want *client.MutationResultEnvelope", first)
	}

	// The same key with the same payload replays the original result.
	second, replayed, err := apiClient.PutValue(bg, app, "dev", "app", "idem.key", "en", "first-value", client.PutValueOptions{IdempotencyKey: key})
	if err != nil {
		t.Fatalf("replay PutValue: %v", err)
	}
	if !replayed {
		t.Fatal("same-key same-payload replayed = false, want true")
	}
	if _, ok := second.(*client.IdempotentReplayEnvelope); !ok {
		t.Fatalf("replay result type = %T, want *client.IdempotentReplayEnvelope", second)
	}

	// The same key with a different payload is a 409 payload mismatch.
	_, _, err = apiClient.PutValue(bg, app, "dev", "app", "idem.key", "en", "different-value", client.PutValueOptions{IdempotencyKey: key})
	var clientErr *client.Error
	if !errors.As(err, &clientErr) {
		t.Fatalf("payload-mismatch err = %v, want *client.Error", err)
	}
	if clientErr.Status != 409 || clientErr.Code != client.CodeIdempotencyPayloadMismatch {
		t.Errorf("payload mismatch = status %d code %q, want 409 %q", clientErr.Status, clientErr.Code, client.CodeIdempotencyPayloadMismatch)
	}
	if got := clientErr.ExitCode(); got != client.ExitConflict {
		t.Errorf("payload-mismatch exit code = %d, want %d", got, client.ExitConflict)
	}

	// A malformed caller-supplied key fails client-side before any request.
	_, _, err = apiClient.PutValue(bg, app, "dev", "app", "idem.key", "en", "v", client.PutValueOptions{IdempotencyKey: "lowercase-ulid-invalid"})
	if !errors.As(err, &clientErr) {
		t.Fatalf("invalid-key err = %v, want *client.Error", err)
	}
	if got := clientErr.ExitCode(); got != client.ExitUsage {
		t.Errorf("invalid-key exit code = %d, want %d (client-side usage error)", got, client.ExitUsage)
	}

	// A base-version conflict records a 409 revision_conflict that replays.
	if _, _, err := apiClient.PutValue(bg, app, "dev", "app", "cas.key", "en", "v1", client.PutValueOptions{}); err != nil {
		t.Fatalf("PutValue cas.key: %v", err)
	}
	casKey, err := client.NewULID(ctx.Clock.Now())
	if err != nil {
		t.Fatalf("NewULID: %v", err)
	}
	stale := int64(0) // requires-missing, but the value now exists
	_, _, err = apiClient.PutValue(bg, app, "dev", "app", "cas.key", "en", "v2", client.PutValueOptions{BaseVersion: &stale, IdempotencyKey: casKey})
	if !errors.As(err, &clientErr) {
		t.Fatalf("cas conflict err = %v, want *client.Error", err)
	}
	if clientErr.Status != 409 {
		t.Errorf("cas conflict status = %d, want 409", clientErr.Status)
	}
	// The recorded conflict replays on a same-key retry.
	_, replayed, err = apiClient.PutValue(bg, app, "dev", "app", "cas.key", "en", "v2", client.PutValueOptions{BaseVersion: &stale, IdempotencyKey: casKey})
	if !errors.As(err, &clientErr) {
		t.Fatalf("cas replay err = %v, want *client.Error", err)
	}
	if !replayed || !clientErr.Replayed {
		t.Error("cas conflict retry must surface as a replay of the recorded 409")
	}
}

// cliStableJSON proves the stable output contract: success documents carry
// the canonical schemaVersion/kind shape and error documents carry the
// error-v1 envelope, so agents parse one stable schema per outcome class.
func cliStableJSON(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "acme", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	apiClient := newCLIClient(t, ctx, handler, secret)
	bg := context.Background()
	app := application.Slug

	// Success shape: the value resource carries the canonical envelope fields.
	if _, _, err := apiClient.PutValue(bg, app, "dev", "app", "stable.key", "en", "stable", client.PutValueOptions{}); err != nil {
		t.Fatalf("PutValue: %v", err)
	}
	resource, err := apiClient.GetValue(bg, app, "dev", "app", "stable.key", "en")
	if err != nil {
		t.Fatalf("GetValue: %v", err)
	}
	if resource.SchemaVersion != 1 || resource.Kind != "translation-value" {
		t.Errorf("value resource envelope = schemaVersion %d kind %q", resource.SchemaVersion, resource.Kind)
	}

	// Error shape: a missing key surfaces the error-v1 envelope fields.
	_, err = apiClient.GetKey(bg, app, "dev", "app", "absent.key")
	var clientErr *client.Error
	if !errors.As(err, &clientErr) {
		t.Fatalf("GetKey absent err = %v, want *client.Error", err)
	}
	if clientErr.Code != client.CodeResourceNotFound {
		t.Errorf("error code = %q, want %q", clientErr.Code, client.CodeResourceNotFound)
	}
	if clientErr.RequestID == "" {
		t.Error("error RequestID is empty; the server request correlation ID must survive")
	}
	if strings.Contains(clientErr.Message, "absent.key") {
		t.Error("error message echoes the request key; messages must be fixed text")
	}

	// NDJSON framing (round-1 UX minor 8 / Spec minor m7): the public client's
	// WriteCellNDJSON renders real server-fetched cells as NDJSON — one compact
	// JSON line per cell plus a cursor-trailer line — so the framing contract
	// has through-client evidence, not just CLI unit tests.
	page, err := apiClient.ListCells(bg, app, "dev", "app", client.ListOptions{})
	if err != nil {
		t.Fatalf("ListCells: %v", err)
	}
	var ndjson bytes.Buffer
	if err := client.WriteCellNDJSON(&ndjson, page.Items, page.NextCursor); err != nil {
		t.Fatalf("WriteCellNDJSON: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(ndjson.String()), "\n")
	if len(lines) != len(page.Items)+1 {
		t.Fatalf("NDJSON lines = %d, want %d cells + 1 cursor trailer", len(lines), len(page.Items))
	}
	for i, line := range lines[:len(page.Items)] {
		var cell client.Cell
		if err := json.Unmarshal([]byte(line), &cell); err != nil {
			t.Fatalf("NDJSON cell line %d is not valid JSON: %v", i, err)
		}
		if cell.TranslationKey != page.Items[i].TranslationKey {
			t.Errorf("NDJSON cell %d key = %q, want %q", i, cell.TranslationKey, page.Items[i].TranslationKey)
		}
	}
	// The trailer preserves the pagination cursor (UX minor 4).
	var trailer client.CellCursorTrailer
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &trailer); err != nil {
		t.Fatalf("NDJSON trailer is not valid JSON: %v", err)
	}
	if trailer.Kind != client.CellCursorTrailerKind {
		t.Errorf("trailer kind = %q, want %q", trailer.Kind, client.CellCursorTrailerKind)
	}
	if page.NextCursor == nil && trailer.NextCursor != nil {
		t.Errorf("exhausted page trailer nextCursor = %v, want nil", *trailer.NextCursor)
	}
}

// cliStructuredErrorExitMapping proves the deterministic exit-code mapping
// (CLT-004) across the contract status classes through the real server.
func cliStructuredErrorExitMapping(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "acme", domain.ScopeContentRead)
	// Note: content.read only — writes must fail with 403.
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	apiClient := newCLIClient(t, ctx, handler, secret)
	bg := context.Background()
	app := application.Slug

	// A write without content.write is a 403 permission_denied (AUTH-009
	// direct write fails wholly).
	_, _, err := apiClient.PutKey(bg, app, "dev", "app", "denied.key", client.MutationOptions{})
	var clientErr *client.Error
	if !errors.As(err, &clientErr) {
		t.Fatalf("denied write err = %v, want *client.Error", err)
	}
	if clientErr.Status != 403 {
		t.Errorf("denied write status = %d, want 403", clientErr.Status)
	}
	if got := clientErr.ExitCode(); got != client.ExitPermissionDenied {
		t.Errorf("denied write exit code = %d, want %d", got, client.ExitPermissionDenied)
	}

	// A read of a missing key is a 404 resource_not_found.
	_, err = apiClient.GetKey(bg, app, "dev", "app", "absent.key")
	if !errors.As(err, &clientErr) {
		t.Fatalf("missing key err = %v, want *client.Error", err)
	}
	if got := clientErr.ExitCode(); got != client.ExitNotFound {
		t.Errorf("missing key exit code = %d, want %d", got, client.ExitNotFound)
	}
}

// cliPaginationThroughClient proves automatic cursor pagination (CLT-004)
// through the public client against the real server's deterministic ordering.
func cliPaginationThroughClient(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "acme", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	apiClient := newCLIClient(t, ctx, handler, secret)
	bg := context.Background()
	app := application.Slug

	// Write three keys with values.
	for _, key := range []string{"page.a", "page.b", "page.c"} {
		if _, _, err := apiClient.PutValue(bg, app, "dev", "app", key, "en", "value-of-"+key, client.PutValueOptions{}); err != nil {
			t.Fatalf("PutValue %s: %v", key, err)
		}
	}

	// Page through with limit=1 and follow the cursor manually.
	var manual []string
	cursor := ""
	for {
		page, err := apiClient.ListCells(bg, app, "dev", "app", client.ListOptions{KeyPrefix: "page.", Limit: 1, Cursor: cursor})
		if err != nil {
			t.Fatalf("ListCells: %v", err)
		}
		for _, cell := range page.Items {
			manual = append(manual, cell.TranslationKey+"/"+cell.Locale)
		}
		if page.NextCursor == nil || *page.NextCursor == "" {
			break
		}
		cursor = *page.NextCursor
	}

	// ListAll must collect exactly the same cells automatically.
	automatic, err := apiClient.ListAll(bg, app, "dev", "app", client.ListOptions{KeyPrefix: "page.", Limit: 1})
	if err != nil {
		t.Fatalf("ListAll: %v", err)
	}
	var automaticNames []string
	for _, cell := range automatic {
		automaticNames = append(automaticNames, cell.TranslationKey+"/"+cell.Locale)
	}
	if len(manual) != len(automaticNames) {
		t.Fatalf("manual walk collected %d cells, ListAll collected %d", len(manual), len(automaticNames))
	}
	for i := range manual {
		if manual[i] != automaticNames[i] {
			t.Fatalf("cell %d: manual %q vs automatic %q", i, manual[i], automaticNames[i])
		}
	}
	if len(automatic) == 0 {
		t.Fatal("pagination collected zero cells")
	}
}

// cliExpiry410 proves the API-008 expiry boundary through the public client
// (round-1 Spec minor m3: the suite previously had no through-client 410
// evidence). A key used just before its retention expiry replays; at expiry
// the same key is rejected 410 idempotency_key_expired as a fresh structured
// error (no Idempotency-Replayed header) and the stored value is untouched —
// the expired key is never silently re-executed.
func cliExpiry410(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "acme", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	apiClient := newCLIClient(t, ctx, handler, secret)
	bg := context.Background()
	app := application.Slug

	// The caller supplies one canonical ULID generated at the leg's manual
	// clock instant, so the server computes its retention expiry from a
	// timestamp the test controls.
	key, err := client.NewULID(ctx.Clock.Now())
	if err != nil {
		t.Fatalf("NewULID: %v", err)
	}
	if _, _, err := apiClient.PutValue(bg, app, "dev", "app", "expiry.key", "en", "once", client.PutValueOptions{IdempotencyKey: key}); err != nil {
		t.Fatalf("first PutValue: %v", err)
	}
	keyULID, err := idempotency.ParseULID(key)
	if err != nil {
		t.Fatalf("ParseULID: %v", err)
	}
	expiry := fixture.idem.Policy().ExpiryAt(keyULID)

	// Just before expiry the same key replays the original result.
	ctx.Clock.Set(expiry.Add(-time.Millisecond))
	_, replayed, err := apiClient.PutValue(bg, app, "dev", "app", "expiry.key", "en", "once", client.PutValueOptions{IdempotencyKey: key})
	if err != nil {
		t.Fatalf("just-before-expiry PutValue: %v", err)
	}
	if !replayed {
		t.Error("just before expiry: replayed = false, want a replay")
	}

	// At expiry the same key is a fresh 410 structured error, never a replay
	// and never a re-execution.
	ctx.Clock.Set(expiry)
	_, _, err = apiClient.PutValue(bg, app, "dev", "app", "expiry.key", "en", "once", client.PutValueOptions{IdempotencyKey: key})
	var clientErr *client.Error
	if !errors.As(err, &clientErr) {
		t.Fatalf("at-expiry PutValue err = %v, want *client.Error", err)
	}
	if clientErr.Status != 410 || clientErr.Code != client.CodeIdempotencyKeyExpired {
		t.Errorf("at-expiry = status %d code %q, want 410 %q", clientErr.Status, clientErr.Code, client.CodeIdempotencyKeyExpired)
	}
	if clientErr.Replayed {
		t.Error("at-expiry error must not be marked as a replay")
	}
	if got := clientErr.ExitCode(); got != client.ExitGone {
		t.Errorf("at-expiry exit code = %d, want %d", got, client.ExitGone)
	}
	if !client.IsExpired(err) {
		t.Error("IsExpired(at-expiry) = false, want true")
	}

	// No re-execution: the stored value is untouched.
	resource, err := apiClient.GetValue(bg, app, "dev", "app", "expiry.key", "en")
	if err != nil {
		t.Fatalf("GetValue after expiry: %v", err)
	}
	if resource.Value == nil || *resource.Value != "once" || resource.ValueRevision != "1" {
		t.Errorf("stored value after expiry = %+v, want once at version 1 (no re-execution)", resource.Value)
	}
}
