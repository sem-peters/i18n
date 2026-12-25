package conformance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/sempeters/i18n/api/client"
	"github.com/sempeters/i18n/internal/compatibility"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/identity"
)

// VersionCompatibilitySuite is the executable mapping for `make e2e
// SUITE=version_compatibility` (P8-005, REQ OPS-002, API-001, API-008,
// CLT-004). It certifies the within-major CLI/server pair matrix
// (internal/compatibility): the /v1 contract and the versioned CLI JSON
// output are frozen within one major, so the current and previous minor on
// each side must interoperate, including the API-008 idempotency contract
// (ULID replay, payload-mismatch 409, expiry 410 with no re-execution).
//
// No prior release artifact exists in this repository, so the previous minor
// is realized honestly as the frozen stable-contract subset:
//   - the previous-minor CLIENT is a raw HTTP client using only the frozen
//     stable-contract elements (compatibility.StableContract) against the
//     real current server;
//   - the previous-minor SERVER is a shim in front of the real handler that
//     rewrites every envelope to the frozen minimal subset the current
//     client strictly requires, proving the current client tolerates a
//     server that emits nothing beyond the frozen contract.
func VersionCompatibilitySuite() Suite {
	return Suite{
		Name: "version_compatibility",
		Cases: []Case{
			{Name: "pair_matrix_policy", Requirements: []string{"OPS-002", "API-001"}, Run: versionPairMatrixPolicy},
			{Name: "current_pair_replay_and_payload_mismatch", Requirements: []string{"API-008", "CLT-004", "API-001"}, Run: cliWriteIdempotency},
			{Name: "current_pair_expiry_410_no_reexecution", Requirements: []string{"API-008", "CLT-004", "API-001"}, Run: cliExpiry410},
			{Name: "previous_minor_client_pair", Requirements: []string{"API-001", "API-008", "CLT-004"}, Run: versionPreviousMinorClient},
			{Name: "previous_minor_server_pair", Requirements: []string{"API-001", "CLT-004", "API-008"}, Run: versionPreviousMinorServer},
		},
	}
}

// versionPairMatrixPolicy asserts the compatibility policy matrix: every
// certified within-major pair is compatible, cross-major pairs are refused,
// and the frozen stable contract is non-empty and duplicate-free.
func versionPairMatrixPolicy(t *testing.T, ctx *Context) {
	pairs := compatibility.CertificationPairs()
	if len(pairs) != 4 {
		t.Fatalf("CertificationPairs = %d, want 4 (current/previous minor on each side)", len(pairs))
	}
	for _, pair := range pairs {
		if !compatibility.Compatible(pair.Client, pair.Server) {
			t.Errorf("certified pair %s (%s client -> %s server) is not compatible", pair.Name, pair.Client, pair.Server)
		}
	}
	if compatibility.Compatible(compatibility.Version{Major: compatibility.Current.Major + 1}, compatibility.Current) {
		t.Error("a next-major client must be refused by the current server")
	}
	if compatibility.Compatible(compatibility.Current, compatibility.Version{Major: compatibility.Current.Major + 1}) {
		t.Error("the current client must refuse a next-major server")
	}
	if len(compatibility.StableContract) == 0 {
		t.Fatal("StableContract names no frozen /v1 elements")
	}
	seen := map[string]bool{}
	for _, element := range compatibility.StableContract {
		if seen[element] {
			t.Errorf("StableContract repeats %q", element)
		}
		seen[element] = true
	}
	if compatibility.Current.Major != compatibility.PreviousMinor.Major {
		t.Fatal("Current and PreviousMinor must share the major")
	}
}

// versionCurrentPairContract is realized by reusing the proven
// cli_write_idempotency case bodies directly as this suite's current-pair
// cases (cliWriteIdempotency and cliExpiry410 above): each conformance case
// runs on its own fresh isolated target, so the shared fixture slug cannot
// collide between them.

// rawStableClient is the previous-minor client: it uses ONLY the frozen
// stable-contract elements (canonical paths, bearer API-key auth, canonical
// Accept, ordinary-JSON Content-Type, the Idempotency-Key header) — nothing
// a within-major previous minor could not have sent.
type rawStableClient struct {
	baseURL string
	secret  string
	http    *http.Client
}

func newRawStableClient(t *testing.T, handler http.Handler, secret string) *rawStableClient {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return &rawStableClient{baseURL: server.URL, secret: secret, http: server.Client()}
}

func (c *rawStableClient) putValue(t *testing.T, bg context.Context, app, key, locale, value, idemKey string) (int, http.Header, []byte) {
	t.Helper()
	path := fmt.Sprintf("/v1/applications/%s/environments/dev/namespaces/app/keys/%s/values/%s",
		url.PathEscape(app), url.PathEscape(key), url.PathEscape(locale))
	req, err := http.NewRequestWithContext(bg, http.MethodPut, c.baseURL+path, strings.NewReader(fmt.Sprintf(`{"value":%q}`, value)))
	if err != nil {
		t.Fatalf("build raw PUT: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.secret)
	req.Header.Set("Accept", client.CanonicalJSONMediaType)
	req.Header.Set("Content-Type", "application/json")
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		t.Fatalf("raw PUT %s: %v", path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		t.Fatalf("read raw PUT response: %v", err)
	}
	return resp.StatusCode, resp.Header, body
}

// versionPreviousMinorClient proves the current server honors the frozen
// stable request contract for a previous-minor client, including the full
// API-008 rendering: first execution, ULID replay, payload-mismatch 409, and
// expiry 410 with no re-execution.
func versionPreviousMinorClient(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "acme", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	raw := newRawStableClient(t, handler, secret)
	bg := context.Background()
	app := application.Slug

	key, err := client.NewULID(ctx.Clock.Now())
	if err != nil {
		t.Fatalf("NewULID: %v", err)
	}

	// First execution: 2xx mutation-result envelope, not marked as a replay.
	status, header, body := raw.putValue(t, bg, app, "compat.key", "en", "once", key)
	if status < 200 || status >= 300 {
		t.Fatalf("first raw PUT status = %d, body: %s", status, body)
	}
	if header.Get("Idempotency-Replayed") == "true" {
		t.Fatal("first execution must not carry Idempotency-Replayed: true")
	}
	if !strings.Contains(string(body), `"kind":"mutation-result"`) {
		t.Fatalf("first execution body is not a mutation-result envelope: %s", body)
	}

	// ULID replay: same key and payload replays the recorded result.
	status, header, body = raw.putValue(t, bg, app, "compat.key", "en", "once", key)
	if status < 200 || status >= 300 {
		t.Fatalf("replay raw PUT status = %d, body: %s", status, body)
	}
	if header.Get("Idempotency-Replayed") != "true" {
		t.Fatal("replay must carry Idempotency-Replayed: true")
	}
	if !strings.Contains(string(body), `"kind":"idempotent-replay"`) {
		t.Fatalf("replay body is not an idempotent-replay envelope: %s", body)
	}

	// Payload mismatch: one key with a different payload is 409
	// idempotency_payload_mismatch on the frozen error media type.
	status, header, body = raw.putValue(t, bg, app, "compat.key", "en", "changed", key)
	if status != http.StatusConflict {
		t.Fatalf("payload-mismatch status = %d, want 409; body: %s", status, body)
	}
	if !strings.Contains(string(body), "idempotency_payload_mismatch") {
		t.Fatalf("payload-mismatch body missing the frozen code: %s", body)
	}
	if mt := header.Get("Content-Type"); !strings.HasPrefix(mt, "application/vnd.i18n.error+json") {
		t.Fatalf("payload-mismatch Content-Type = %q, want the frozen error media type", mt)
	}

	// Expiry: at the retention boundary the same key is 410
	// idempotency_key_expired and never re-executes.
	keyULID, err := idempotency.ParseULID(key)
	if err != nil {
		t.Fatalf("ParseULID: %v", err)
	}
	expiry := fixture.idem.Policy().ExpiryAt(keyULID)
	ctx.Clock.Set(expiry)
	status, _, body = raw.putValue(t, bg, app, "compat.key", "en", "once", key)
	if status != http.StatusGone {
		t.Fatalf("at-expiry status = %d, want 410; body: %s", status, body)
	}
	if !strings.Contains(string(body), "idempotency_key_expired") {
		t.Fatalf("at-expiry body missing the frozen code: %s", body)
	}

	// No re-execution: the stored value is untouched at revision 1.
	apiClient := newCLIClient(t, ctx, handler, secret)
	resource, err := apiClient.GetValue(bg, app, "dev", "app", "compat.key", "en")
	if err != nil {
		t.Fatalf("GetValue after expiry: %v", err)
	}
	if resource.Value == nil || *resource.Value != "once" || resource.ValueRevision != "1" {
		t.Errorf("stored value after expiry = %+v, want once at revision 1 (no re-execution)", resource.Value)
	}
}

// minimalEnvelopeShim emulates the previous-minor server in front of the
// real handler: it forwards the request unchanged and rewrites every JSON
// envelope in the response to the frozen minimal subset the current client
// strictly requires (mutation-result: schemaVersion+kind; idempotent-replay:
// +originalStatus; error: +error.status/code/message). Everything a within-
// major addition could have introduced (requestId, retryable,
// retryAfterSeconds, details, result blocks, idempotency metadata) is
// stripped, proving the current client keeps working against a server that
// emits nothing beyond the frozen contract.
func minimalEnvelopeShim(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder := httptest.NewRecorder()
		next.ServeHTTP(recorder, r)
		resp := recorder.Result()
		body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			http.Error(w, "shim read failure", http.StatusInternalServerError)
			return
		}
		filtered := filterToStableEnvelope(body)
		for name, values := range resp.Header {
			for _, value := range values {
				w.Header().Add(name, value)
			}
		}
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(filtered)))
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(filtered)
	})
}

// filterToStableEnvelope rewrites one JSON envelope body to the frozen
// minimal subset. Non-JSON bodies pass through unchanged.
func filterToStableEnvelope(body []byte) []byte {
	var envelope map[string]any
	if err := json.Unmarshal(body, &envelope); err != nil {
		return body
	}
	kind, _ := envelope["kind"].(string)
	keep := map[string]any{}
	for _, field := range []string{"schemaVersion", "kind"} {
		if value, ok := envelope[field]; ok {
			keep[field] = value
		}
	}
	switch kind {
	case "mutation-result":
	case "idempotent-replay":
		if value, ok := envelope["originalStatus"]; ok {
			keep["originalStatus"] = value
		}
	case "error":
		inner, _ := envelope["error"].(map[string]any)
		minimal := map[string]any{}
		for _, field := range []string{"status", "code", "message"} {
			if value, ok := inner[field]; ok {
				minimal[field] = value
			}
		}
		keep["error"] = minimal
	default:
		return body
	}
	filtered, err := json.Marshal(keep)
	if err != nil {
		return body
	}
	return filtered
}

// versionPreviousMinorServer proves the current public client keeps working
// against a previous-minor server that emits only the frozen minimal
// envelope subset: first execution, ULID replay, payload-mismatch 409, and
// expiry 410 all still classify correctly (exit-code mapping included).
func versionPreviousMinorServer(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "acme", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := minimalEnvelopeShim(fixture.api(t, ctx, identity.ModeLoopbackHTTP, false))
	apiClient := newCLIClient(t, ctx, handler, secret)
	bg := context.Background()
	app := application.Slug

	key, err := client.NewULID(ctx.Clock.Now())
	if err != nil {
		t.Fatalf("NewULID: %v", err)
	}

	// First execution succeeds against the minimal mutation-result envelope.
	if _, replayed, err := apiClient.PutValue(bg, app, "dev", "app", "shim.key", "en", "once", client.PutValueOptions{IdempotencyKey: key}); err != nil {
		t.Fatalf("first PutValue against the minimal-envelope server: %v", err)
	} else if replayed {
		t.Fatal("first execution reported as a replay")
	}

	// ULID replay is still detected through the frozen header + envelope.
	if _, replayed, err := apiClient.PutValue(bg, app, "dev", "app", "shim.key", "en", "once", client.PutValueOptions{IdempotencyKey: key}); err != nil {
		t.Fatalf("replay PutValue against the minimal-envelope server: %v", err)
	} else if !replayed {
		t.Fatal("replay was not detected against the minimal-envelope server")
	}

	// Payload mismatch still maps to 409 idempotency_payload_mismatch with
	// the frozen exit-code mapping.
	_, _, err = apiClient.PutValue(bg, app, "dev", "app", "shim.key", "en", "changed", client.PutValueOptions{IdempotencyKey: key})
	var clientErr *client.Error
	if !errors.As(err, &clientErr) {
		t.Fatalf("payload-mismatch err = %v, want *client.Error", err)
	}
	if clientErr.Status != http.StatusConflict || clientErr.Code != client.CodeIdempotencyPayloadMismatch {
		t.Errorf("payload mismatch = status %d code %q, want 409 %q", clientErr.Status, clientErr.Code, client.CodeIdempotencyPayloadMismatch)
	}
	if !client.IsConflict(err) {
		t.Error("IsConflict(payload mismatch) = false, want true")
	}

	// Expiry still maps to 410 idempotency_key_expired, never a re-execution.
	keyULID, err := idempotency.ParseULID(key)
	if err != nil {
		t.Fatalf("ParseULID: %v", err)
	}
	ctx.Clock.Set(fixture.idem.Policy().ExpiryAt(keyULID))
	_, _, err = apiClient.PutValue(bg, app, "dev", "app", "shim.key", "en", "once", client.PutValueOptions{IdempotencyKey: key})
	if !errors.As(err, &clientErr) {
		t.Fatalf("at-expiry err = %v, want *client.Error", err)
	}
	if clientErr.Status != http.StatusGone || clientErr.Code != client.CodeIdempotencyKeyExpired {
		t.Errorf("at expiry = status %d code %q, want 410 %q", clientErr.Status, clientErr.Code, client.CodeIdempotencyKeyExpired)
	}
	if !client.IsExpired(err) {
		t.Error("IsExpired(at-expiry) = false, want true")
	}
	if got := clientErr.ExitCode(); got != client.ExitGone {
		t.Errorf("at-expiry exit code = %d, want %d", got, client.ExitGone)
	}

	// The write genuinely executed only once: revision 1 holds the value.
	resource, err := apiClient.GetValue(bg, app, "dev", "app", "shim.key", "en")
	if err != nil {
		t.Fatalf("GetValue against the minimal-envelope server: %v", err)
	}
	if resource.Value == nil || *resource.Value != "once" || resource.ValueRevision != "1" {
		t.Errorf("stored value = %+v, want once at revision 1", resource.Value)
	}
}
