package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// newTestServer starts one httptest server running the given handler and
// returns a client bound to it plus a cleanup function.
func newTestClient(t *testing.T, handler http.Handler, token string) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	c, err := New(server.URL, token, WithClock(func() time.Time {
		return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	}))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

func TestNewValidatesBaseURL(t *testing.T) {
	for _, baseURL := range []string{"", "   ", "not-a-url", "ftp://example.com", "https://"} {
		if _, err := New(baseURL, "token"); err == nil {
			t.Errorf("New(%q) = nil error, want error", baseURL)
		}
	}
	// Trailing slashes are normalized.
	c, err := New("https://i18n.example.com/", "token")
	if err != nil {
		t.Fatalf("New with trailing slash: %v", err)
	}
	if c.baseURL != "https://i18n.example.com" {
		t.Errorf("baseURL = %q, want normalized", c.baseURL)
	}
}

// Round-1 (Quality minor 4): plain HTTP is rejected for non-loopback hosts
// (SEC-003) and accepted for loopback hosts (explicit development mode).
func TestNewRejectsNonLoopbackHTTP(t *testing.T) {
	for _, baseURL := range []string{"http://i18n.example.com", "http://192.168.1.10:8080", "http://10.0.0.5"} {
		if _, err := New(baseURL, "token"); err == nil {
			t.Errorf("New(%q) = nil error, want non-loopback http rejection", baseURL)
		}
	}
	for _, baseURL := range []string{"http://localhost:8080", "http://127.0.0.1:8080", "http://[::1]:8080", "https://i18n.example.com"} {
		if _, err := New(baseURL, "token"); err != nil {
			t.Errorf("New(%q) = %v, want nil (loopback http or https is allowed)", baseURL, err)
		}
	}
}

// VerifyCredential distinguishes a rejected credential (401) from an
// authenticated one (204, a contract-shaped 2xx with a known document kind, or
// a 404 carrying the resource_not_found allow-list code) and fails closed on
// everything else (round-3 MAJOR-1; round-4 ISSUE-1 allow-list; round-5 FIX-1;
// see TestVerifyCredentialFailsClosed for the full matrix).
func TestVerifyCredential(t *testing.T) {
	// 401 means the credential was rejected.
	rejected := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != verifyProbePath {
			t.Errorf("probe path = %q, want %q", r.URL.Path, verifyProbePath)
		}
		w.WriteHeader(401)
		_, _ = w.Write([]byte(`{"schemaVersion":1,"kind":"error","error":{"status":401,"code":"authentication_failed","message":"authentication failed","requestId":"01ARZ3NDEKTSV4RRFFQ69G5FAV","retryable":false,"details":[]}}`))
	}), "i18n_k_bad")
	ok, err := rejected.VerifyCredential(context.Background())
	if err != nil {
		t.Fatalf("VerifyCredential(rejected): %v", err)
	}
	if ok {
		t.Error("VerifyCredential(rejected) = true, want false")
	}

	// A 404 (nonexistent probe application) proves the credential
	// authenticated: authorization and resolution happen after authentication.
	// The production server renders this 404 with the contract error media type
	// (round-5 FIX-4 requires it), so the mock sets it too.
	authed := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", ErrorMediaType)
		w.WriteHeader(404)
		_, _ = w.Write([]byte(`{"schemaVersion":1,"kind":"error","error":{"status":404,"code":"resource_not_found","message":"the requested resource was not found","requestId":"01ARZ3NDEKTSV4RRFFQ69G5FAV","retryable":false,"details":[]}}`))
	}), "i18n_k_good")
	ok, err = authed.VerifyCredential(context.Background())
	if err != nil {
		t.Fatalf("VerifyCredential(authed): %v", err)
	}
	if !ok {
		t.Error("VerifyCredential(authed) = false, want true")
	}

	// A transport failure surfaces as an error (authenticity unknown).
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	server.Close()
	dead, err := New(server.URL, "token")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := dead.VerifyCredential(context.Background()); err == nil {
		t.Error("VerifyCredential(dead server) = nil error, want transport error")
	}
}

// Round-2 MAJOR-2 residual: VerifyCredential must only return authenticated=true
// for responses that prove the request passed authentication (204, a 2xx with
// an exact known media type and a known contract document kind, or a 404 with
// the error media type carrying resource_not_found). Every other status — 403, 5xx, an
// unparseable body, an SPA catch-all — must fail closed: authenticated=false and
// a classified error, never a false success.
func TestVerifyCredentialFailsClosed(t *testing.T) {
	envelope := func(status int, code string, retryable bool) string {
		return fmt.Sprintf(`{"schemaVersion":1,"kind":"error","error":{"status":%d,"code":%q,"message":"m","requestId":"01ARZ3NDEKTSV4RRFFQ69G5FAV","retryable":%t,"details":[]}}`, status, code, retryable)
	}
	// contractPage is a contract-shaped 2xx success body (canonical envelope).
	contractPage := `{"schemaVersion":1,"kind":"translation-cell-page","items":[],"nextCursor":null}`
	cases := []struct {
		name          string
		status        int
		body          string
		contentType   string
		redirectTo    string
		wantAuth      bool
		wantErr       bool
		wantErrStatus int
	}{
		// Affirmative (authenticated) vectors.
		{"204 No Content", 204, ``, "", "", true, false, 0},
		{"200 contract JSON body", 200, contractPage, CanonicalJSONMediaType, "", true, false, 0},
		{"200 contract JSON with charset parameter", 200, contractPage, "application/json; charset=utf-8", "", true, false, 0},
		{"404 contract envelope resource_not_found", 404, envelope(404, "resource_not_found", false), ErrorMediaType, "", true, false, 0},
		// Round-6: FIX-4 mutation pins — a 404 carrying a VALID resource_not_found
		// envelope but the WRONG or MISSING Content-Type must fail closed. These
		// catch deletion of the 404 error-media-type check (client.go): without
		// it, decodeErrorEnvelope accepts the valid envelope and the allow-list
		// returns authenticated=true (false success).
		{"404 valid envelope + text/html media type", 404, envelope(404, "resource_not_found", false), "text/html", "", false, true, 0},
		{"404 valid envelope + no Content-Type", 404, envelope(404, "resource_not_found", false), "", "", false, true, 0},
		// Definitive rejection.
		{"401 rejected", 401, envelope(401, "authentication_failed", false), ErrorMediaType, "", false, false, 0},
		// Round-3 MAJOR-1 residual false-success vectors — all must fail closed.
		{"200 text/html (SPA catch-all)", 200, `<html><body>app</body></html>`, "text/html; charset=utf-8", "", false, true, 0},
		{"200 non-contract JSON", 200, `{"hello":"world"}`, "application/json", "", false, true, 0},
		{"200 empty-object JSON no envelope fields", 200, `{}`, "application/json", "", false, true, 0},
		// Round-4 ISSUE-1: a 2xx carrying an error envelope is NOT affirmative
		// evidence (errors carry 4xx/5xx; a 200 error envelope is a misbehaving
		// intermediary). kind=="error" must fail closed.
		{"200 full error envelope (kind=error at 2xx)", 200, envelope(200, "internal_error", false), ErrorMediaType, "", false, true, 0},
		{"200 minimal kind=error doc", 200, `{"schemaVersion":1,"kind":"error"}`, "application/json", "", false, true, 0},
		// Round-4 minor: media-type match is boundary-exact — application/jsonp
		// must not match application/json.
		{"200 application/jsonp boundary", 200, contractPage, "application/jsonp", "", false, true, 0},
		// Round-5 FIX-5: the vendor prefix match also caught lookalikes —
		// application/vnd.i18n.jsonp and application/vnd.i18n.unknown+json must
		// NOT match the exact affirmative media-type set.
		{"200 application/vnd.i18n.jsonp boundary", 200, contractPage, "application/vnd.i18n.jsonp", "", false, true, 0},
		{"200 application/vnd.i18n.unknown+json boundary", 200, contractPage, "application/vnd.i18n.unknown+json", "", false, true, 0},
		// Round-5 FIX-1: kind is an ALLOW-list of known contract document kinds.
		// Arbitrary / case / whitespace variants must fail closed.
		{"200 kind=hello (unknown kind)", 200, `{"schemaVersion":1,"kind":"hello"}`, "application/json", "", false, true, 0},
		{"200 kind=Error (case variant)", 200, `{"schemaVersion":1,"kind":"Error"}`, "application/json", "", false, true, 0},
		{"200 kind='error ' (whitespace variant)", 200, `{"schemaVersion":1,"kind":"error "}`, "application/json", "", false, true, 0},
		{"200 kind=x (unknown kind)", 200, `{"schemaVersion":1,"kind":"x"}`, "application/json", "", false, true, 0},
		{"302 redirect to login (SSO fronting)", 302, ``, "", "/login", false, true, 0},
		{"307 redirect", 307, ``, "", "/elsewhere", false, true, 0},
		// Round-4 ISSUE-1: ALL SIX registry authn/authz refusal codes at 404 must
		// fail closed (allow-list: only resource_not_found proves auth). The
		// round-3 deny-list missed token_expired and scope_exceeded.
		{"404 envelope code authentication_failed", 404, envelope(404, "authentication_failed", false), ErrorMediaType, "", false, true, 404},
		{"404 envelope code authentication_required", 404, envelope(404, "authentication_required", false), ErrorMediaType, "", false, true, 404},
		{"404 envelope code token_expired", 404, envelope(404, "token_expired", false), ErrorMediaType, "", false, true, 404},
		{"404 envelope code permission_denied", 404, envelope(404, "permission_denied", false), ErrorMediaType, "", false, true, 404},
		{"404 envelope code scope_exceeded", 404, envelope(404, "scope_exceeded", false), ErrorMediaType, "", false, true, 404},
		{"404 envelope code insecure_transport", 404, envelope(404, "insecure_transport", false), ErrorMediaType, "", false, true, 404},
		// Round-2 vectors (regression).
		{"403 insecure_transport", 403, envelope(403, "insecure_transport", false), ErrorMediaType, "", false, true, 403},
		{"500 internal_error", 500, envelope(500, "internal_error", false), ErrorMediaType, "", false, true, 500},
		{"503 database_unavailable", 503, envelope(503, "database_unavailable", true), ErrorMediaType, "", false, true, 503},
		{"404 malformed body (SPA catch-all)", 404, `<html>not found</html>`, "text/html", "", false, true, 0},
		{"500 malformed body", 500, `not json`, "text/plain", "", false, true, 0},
		{"404 status contradiction", 404, envelope(401, "authentication_failed", false), ErrorMediaType, "", false, true, 0},
		{"404 envelope missing code (schema-strict)", 404, `{"schemaVersion":1,"kind":"error","error":{"status":404,"code":"","message":"m","requestId":"01ARZ3NDEKTSV4RRFFQ69G5FAV","retryable":false,"details":[]}}`, ErrorMediaType, "", false, true, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.contentType != "" {
					w.Header().Set("Content-Type", tc.contentType)
				}
				if tc.redirectTo != "" {
					w.Header().Set("Location", tc.redirectTo)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}), "i18n_k_probe")
			authed, err := c.VerifyCredential(context.Background())
			if authed != tc.wantAuth {
				t.Errorf("VerifyCredential() authenticated = %t, want %t", authed, tc.wantAuth)
			}
			if tc.wantErr && err == nil {
				t.Error("VerifyCredential() = nil error, want a classified error (fail closed)")
			}
			if !tc.wantErr && err != nil {
				t.Errorf("VerifyCredential() error = %v, want nil", err)
			}
			if tc.wantErrStatus != 0 {
				var clientErr *Error
				if !errors.As(err, &clientErr) {
					t.Fatalf("error type = %T, want *Error", err)
				}
				if clientErr.Status != tc.wantErrStatus {
					t.Errorf("error status = %d, want %d", clientErr.Status, tc.wantErrStatus)
				}
			}
			// The critical invariant: authenticated=true must NEVER coincide with
			// an error, and a false success must never occur for any refusal,
			// redirect, or non-contract response.
			if authed && err != nil {
				t.Error("VerifyCredential() returned authenticated=true WITH an error")
			}
		})
	}
}

// Round-4 ISSUE-2: redirect CHAIN tests. The cases inside
// TestVerifyCredentialFailsClosed answer the SAME 3xx for every path — a
// redirect LOOP. Go's default client abandons a loop after 10 hops with an
// error, so those cases fail closed even when CheckRedirect is reverted and
// cannot detect the revert. These chain tests use a mux with DISTINCT redirect
// targets whose response would be read as "authenticated" IF the client
// followed the redirect:
//   - 307 → 204: the 204 branch returns authenticated=true with no body check.
//   - 302 → 200 contract JSON: the 2xx contract branch returns authenticated=true.
//
// With CheckRedirect = http.ErrUseLastResponse the client sees the 3xx itself
// and fails closed. Reverting that enforcement makes the client follow the
// chain and report authenticated=true — a false success these tests catch.
func TestVerifyCredentialRedirectChainsFailClosed(t *testing.T) {
	contractPage := `{"schemaVersion":1,"kind":"translation-cell-page","items":[],"nextCursor":null}`
	cases := []struct {
		name              string
		redirectStatus    int
		targetPath        string
		targetStatus      int
		targetContentType string
		targetBody        string
	}{
		{"302 -> 200 HTML login page", 302, "/login", 200, "text/html; charset=utf-8", `<html><body>login</body></html>`},
		{"307 -> 204 No Content", 307, "/done", 204, "", ""},
		{"302 -> 200 contract JSON", 302, "/contract", 200, CanonicalJSONMediaType, contractPage},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			// The probe path answers the redirect; the target answers the
			// would-be-authenticated response.
			mux.HandleFunc(verifyProbePath, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", tc.targetPath)
				w.WriteHeader(tc.redirectStatus)
			})
			mux.HandleFunc(tc.targetPath, func(w http.ResponseWriter, r *http.Request) {
				if tc.targetContentType != "" {
					w.Header().Set("Content-Type", tc.targetContentType)
				}
				w.WriteHeader(tc.targetStatus)
				_, _ = w.Write([]byte(tc.targetBody))
			})
			c := newTestClient(t, mux, "i18n_k_probe")
			authed, err := c.VerifyCredential(context.Background())
			if authed {
				t.Errorf("VerifyCredential() authenticated=true on redirect chain %q — false success (redirect must not be followed)", tc.name)
			}
			if err == nil {
				t.Errorf("VerifyCredential() = nil error on redirect chain %q, want a classified error (fail closed)", tc.name)
			}
			if authed && err != nil {
				t.Errorf("VerifyCredential() returned authenticated=true WITH an error on %q", tc.name)
			}
		})
	}
}

// Round-5 FIX-3: the redirect-rejection enforcement must apply AFTER options
// are applied, so a WithHTTPClient-supplied client (whose own CheckRedirect is
// nil and would follow redirects by default) cannot bypass it. A mutation that
// moves the enforcement before the options loop lets WithHTTPClient replace the
// client with a redirect-following one and survives the rest of the suite; this
// test catches that ordering regression.
func TestVerifyCredentialWithHTTPClientStillRejectsRedirects(t *testing.T) {
	contractPage := `{"schemaVersion":1,"kind":"translation-cell-page","items":[],"nextCursor":null}`
	cases := []struct {
		name         string
		targetStatus int
		targetType   string
		targetBody   string
	}{
		{"307 -> 204", 204, "", ""},
		{"302 -> 200 contract JSON", 200, CanonicalJSONMediaType, contractPage},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc(verifyProbePath, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", "/done")
				if tc.targetStatus == 204 {
					w.WriteHeader(307)
				} else {
					w.WriteHeader(302)
				}
			})
			mux.HandleFunc("/done", func(w http.ResponseWriter, r *http.Request) {
				if tc.targetType != "" {
					w.Header().Set("Content-Type", tc.targetType)
				}
				w.WriteHeader(tc.targetStatus)
				_, _ = w.Write([]byte(tc.targetBody))
			})
			server := httptest.NewServer(mux)
			t.Cleanup(server.Close)
			// A bare http.Client has a nil CheckRedirect and follows redirects.
			c, err := New(server.URL, "i18n_k_probe", WithHTTPClient(&http.Client{}))
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			authed, err := c.VerifyCredential(context.Background())
			if authed {
				t.Errorf("authenticated=true with a WithHTTPClient bare client on %q — CheckRedirect enforcement bypassed (false success)", tc.name)
			}
			if err == nil {
				t.Errorf("expected a classified error (fail closed) with a WithHTTPClient bare client on %q", tc.name)
			}
		})
	}
}

func TestGetValueMissingIsSuccess(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/applications/app/environments/env/namespaces/ns/keys/key/values/en" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer i18n_k_testsecret" {
			t.Errorf("Authorization = %q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", CanonicalJSONMediaType)
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"schemaVersion":1,"kind":"translation-value","applicationSlug":"app","environmentSlug":"env","namespaceSlug":"ns","translationKey":"key","locale":"en","value":null,"valueRevision":"0"}` + "\n"))
	}), "i18n_k_testsecret")

	resource, err := c.GetValue(context.Background(), "app", "env", "ns", "key", "en")
	if err != nil {
		t.Fatalf("GetValue: %v", err)
	}
	if resource.Value != nil {
		t.Errorf("Value = %v, want nil (missing)", *resource.Value)
	}
	if resource.ValueRevision != "0" {
		t.Errorf("ValueRevision = %q, want %q", resource.ValueRevision, "0")
	}
}

func TestGetValuePresentEmptyString(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"schemaVersion":1,"kind":"translation-value","applicationSlug":"app","environmentSlug":"env","namespaceSlug":"ns","translationKey":"key","locale":"en","value":"","valueRevision":"3"}` + "\n"))
	}), "token")
	resource, err := c.GetValue(context.Background(), "app", "env", "ns", "key", "en")
	if err != nil {
		t.Fatalf("GetValue: %v", err)
	}
	if resource.Value == nil || *resource.Value != "" {
		t.Errorf("Value = %v, want present empty string", resource.Value)
	}
	if resource.ValueRevision != "3" {
		t.Errorf("ValueRevision = %q, want %q", resource.ValueRevision, "3")
	}
}

func TestGetKeyNotFound(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", ErrorMediaType)
		w.WriteHeader(404)
		_, _ = w.Write([]byte(`{"schemaVersion":1,"kind":"error","error":{"status":404,"code":"resource_not_found","message":"the requested resource was not found","requestId":"01ARZ3NDEKTSV4RRFFQ69G5FAV","retryable":false,"details":[]}}` + "\n"))
	}), "token")
	_, err := c.GetKey(context.Background(), "app", "env", "ns", "missing")
	if err == nil {
		t.Fatal("GetKey = nil error, want 404")
	}
	var clientErr *Error
	if !errors.As(err, &clientErr) {
		t.Fatalf("err type = %T, want *Error", err)
	}
	if clientErr.ExitCode() != ExitNotFound {
		t.Errorf("ExitCode() = %d, want %d", clientErr.ExitCode(), ExitNotFound)
	}
}

func TestListCellsQueryEncoding(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("locale") != "de" {
			t.Errorf("locale = %q, want de", query.Get("locale"))
		}
		if query.Get("valueState") != "missing" {
			t.Errorf("valueState = %q, want missing", query.Get("valueState"))
		}
		if query.Get("keyPrefix") != "hello" {
			t.Errorf("keyPrefix = %q, want hello", query.Get("keyPrefix"))
		}
		if query.Get("limit") != "50" {
			t.Errorf("limit = %q, want 50", query.Get("limit"))
		}
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"schemaVersion":1,"kind":"translation-cell-page","items":[{"namespaceSlug":"ns","translationKey":"hello.world","locale":"de","value":null,"valueRevision":"0"}],"nextCursor":null}` + "\n"))
	}), "token")
	page, err := c.ListCells(context.Background(), "app", "env", "ns", ListOptions{
		Locale:     "de",
		ValueState: "missing",
		KeyPrefix:  "hello",
		Limit:      50,
	})
	if err != nil {
		t.Fatalf("ListCells: %v", err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("len(Items) = %d, want 1", len(page.Items))
	}
	if page.NextCursor != nil {
		t.Errorf("NextCursor = %v, want nil", *page.NextCursor)
	}
}

func TestListAllFollowsPagination(t *testing.T) {
	var requests int
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		cursor := r.URL.Query().Get("cursor")
		w.WriteHeader(200)
		switch cursor {
		case "":
			_, _ = w.Write([]byte(`{"schemaVersion":1,"kind":"translation-cell-page","items":[{"namespaceSlug":"ns","translationKey":"a","locale":"en","value":"1","valueRevision":"1"}],"nextCursor":"cursor-1"}` + "\n"))
		case "cursor-1":
			_, _ = w.Write([]byte(`{"schemaVersion":1,"kind":"translation-cell-page","items":[{"namespaceSlug":"ns","translationKey":"b","locale":"en","value":"2","valueRevision":"1"}],"nextCursor":null}` + "\n"))
		default:
			t.Errorf("unexpected cursor %q", cursor)
		}
	}), "token")
	cells, err := c.ListAll(context.Background(), "app", "env", "ns", ListOptions{})
	if err != nil {
		t.Fatalf("ListAll: %v", err)
	}
	if requests != 2 {
		t.Errorf("requests = %d, want 2", requests)
	}
	if len(cells) != 2 {
		t.Fatalf("len(cells) = %d, want 2", len(cells))
	}
	if cells[0].TranslationKey != "a" || cells[1].TranslationKey != "b" {
		t.Errorf("cells = %v", cells)
	}
}

func TestListAllDetectsRepeatedCursor(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"schemaVersion":1,"kind":"translation-cell-page","items":[],"nextCursor":"stuck"}` + "\n"))
	}), "token")
	_, err := c.ListAll(context.Background(), "app", "env", "ns", ListOptions{})
	if err == nil {
		t.Fatal("ListAll = nil error, want repeated-cursor error")
	}
	if !strings.Contains(err.Error(), "repeated pagination cursor") {
		t.Errorf("err = %v, want repeated-cursor message", err)
	}
}

func TestPutValueSendsCanonicalBodyAndIdempotencyKey(t *testing.T) {
	var capturedBody map[string]any
	var capturedKey string
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			t.Errorf("method = %q, want PUT", r.Method)
		}
		capturedKey = r.Header.Get("Idempotency-Key")
		if err := json.NewDecoder(r.Body).Decode(&capturedBody); err != nil {
			t.Errorf("decode body: %v", err)
		}
		w.Header().Set("Idempotency-Replayed", "false")
		w.Header().Set("Idempotency-Payload-Hash", "sha256:abc")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"schemaVersion":1,"kind":"mutation-result","operation":"putTranslationValue","result":{"resourceType":"translation-value","state":"written"},"idempotency":{"idempotencyKey":"01ARZ3NDEKTSV4RRFFQ69G5FAV","payloadHash":"sha256:abc","replayed":false,"completedAt":"2026-01-01T00:00:00.000Z","expiresAt":"2027-01-01T00:00:00.000Z"},"resultExpired":false}` + "\n"))
	}), "token")

	baseVersion := int64(3)
	result, replayed, err := c.PutValue(context.Background(), "app", "env", "ns", "key", "en", "hello", PutValueOptions{
		BaseVersion:    &baseVersion,
		IdempotencyKey: "01ARZ3NDEKTSV4RRFFQ69G5FAV",
	})
	if err != nil {
		t.Fatalf("PutValue: %v", err)
	}
	if replayed {
		t.Error("replayed = true, want false")
	}
	if _, ok := result.(*MutationResultEnvelope); !ok {
		t.Fatalf("result type = %T, want *MutationResultEnvelope", result)
	}
	if capturedKey != "01ARZ3NDEKTSV4RRFFQ69G5FAV" {
		t.Errorf("Idempotency-Key = %q", capturedKey)
	}
	if capturedBody["value"] != "hello" {
		t.Errorf("body value = %v, want hello", capturedBody["value"])
	}
	if capturedBody["baseVersion"] != float64(3) {
		t.Errorf("body baseVersion = %v, want 3", capturedBody["baseVersion"])
	}
}

func TestPutValueGeneratesULIDWhenAbsent(t *testing.T) {
	var capturedKey string
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedKey = r.Header.Get("Idempotency-Key")
		w.Header().Set("Idempotency-Replayed", "false")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"schemaVersion":1,"kind":"mutation-result","operation":"putTranslationKey","result":{"resourceType":"translation-key","state":"present"},"idempotency":{"idempotencyKey":"x","payloadHash":"sha256:abc","replayed":false,"completedAt":"2026-01-01T00:00:00.000Z","expiresAt":"2027-01-01T00:00:00.000Z"},"resultExpired":false}` + "\n"))
	}), "token")
	_, _, err := c.PutKey(context.Background(), "app", "env", "ns", "key", MutationOptions{})
	if err != nil {
		t.Fatalf("PutKey: %v", err)
	}
	if err := ValidateULID(capturedKey); err != nil {
		t.Errorf("generated Idempotency-Key %q does not validate: %v", capturedKey, err)
	}
	// The fixed test clock must be encoded in the timestamp component.
	timestamp, err := ULIDTimestamp(capturedKey)
	if err != nil {
		t.Fatalf("ULIDTimestamp: %v", err)
	}
	if !timestamp.Equal(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("key timestamp = %v, want the injected clock", timestamp)
	}
}

func TestMutationRejectsInvalidCallerSuppliedULID(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("handler must not be reached for an invalid caller key")
	}), "token")
	_, _, err := c.PutKey(context.Background(), "app", "env", "ns", "key", MutationOptions{IdempotencyKey: "not-a-ulid"})
	if err == nil {
		t.Fatal("PutKey = nil error, want invalid-key error")
	}
	var clientErr *Error
	if !errors.As(err, &clientErr) {
		t.Fatalf("err type = %T, want *Error", err)
	}
	if clientErr.ExitCode() != ExitUsage {
		t.Errorf("ExitCode() = %d, want %d", clientErr.ExitCode(), ExitUsage)
	}
}

func TestDeleteValueSendsNoBody(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			t.Errorf("method = %q, want DELETE", r.Method)
		}
		if r.ContentLength > 0 {
			t.Errorf("ContentLength = %d, want no body", r.ContentLength)
		}
		if r.Header.Get("Idempotency-Key") == "" {
			t.Error("Idempotency-Key header missing")
		}
		w.Header().Set("Idempotency-Replayed", "false")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"schemaVersion":1,"kind":"mutation-result","operation":"deleteTranslationValue","result":{"resourceType":"translation-value","state":"missing"},"idempotency":{"idempotencyKey":"x","payloadHash":"sha256:abc","replayed":false,"completedAt":"2026-01-01T00:00:00.000Z","expiresAt":"2027-01-01T00:00:00.000Z"},"resultExpired":false}` + "\n"))
	}), "token")
	_, _, err := c.DeleteValue(context.Background(), "app", "env", "ns", "key", "en", MutationOptions{})
	if err != nil {
		t.Fatalf("DeleteValue: %v", err)
	}
}

func TestNetworkErrorClassification(t *testing.T) {
	// A client bound to a closed server surfaces a network error.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	server.Close() // close immediately
	c, err := New(server.URL, "token")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = c.GetValue(context.Background(), "app", "env", "ns", "key", "en")
	if err == nil {
		t.Fatal("GetValue = nil error, want network error")
	}
	var clientErr *Error
	if !errors.As(err, &clientErr) {
		t.Fatalf("err type = %T, want *Error", err)
	}
	if clientErr.Code != CodeLocalNetworkError {
		t.Errorf("Code = %q, want %q", clientErr.Code, CodeLocalNetworkError)
	}
	if clientErr.ExitCode() != ExitNetworkError {
		t.Errorf("ExitCode() = %d, want %d", clientErr.ExitCode(), ExitNetworkError)
	}
}

func TestNoTokenSendsNoAuthorizationHeader(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Errorf("Authorization = %q, want empty", r.Header.Get("Authorization"))
		}
		w.WriteHeader(401)
		_, _ = w.Write([]byte(`{"schemaVersion":1,"kind":"error","error":{"status":401,"code":"authentication_required","message":"authentication is required","requestId":"01ARZ3NDEKTSV4RRFFQ69G5FAV","retryable":false,"details":[]}}` + "\n"))
	}), "")
	_, err := c.GetKey(context.Background(), "app", "env", "ns", "key")
	var clientErr *Error
	if !errors.As(err, &clientErr) {
		t.Fatalf("err = %v, want *Error", err)
	}
	if clientErr.ExitCode() != ExitUnauthenticated {
		t.Errorf("ExitCode() = %d, want %d", clientErr.ExitCode(), ExitUnauthenticated)
	}
}
