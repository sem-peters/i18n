package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/api/client"
)

// testDeps builds one commandDeps over a temporary config directory with
// buffer sinks and an injected clock, so tests never touch the real home
// directory or the wall clock.
func testDeps(t *testing.T) (*commandDeps, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	// Round-4 minor + round-5 FIX-2 (hermetic tests): isolate command-level
	// tests from the ambient environment. resolveProfile falls back to
	// I18N_API_KEY / I18N_SERVER when a profile has no stored credential, and
	// the output/profile selectors read I18N_OUTPUT / I18N_PROFILE, so a
	// developer's exported variables would otherwise change behavior (e.g. turn
	// a "logged_out" status into "authenticated", or force ndjson output) and
	// make tests non-hermetic. Tests that need these set call t.Setenv
	// explicitly after testDeps, which overrides the empty baseline.
	t.Setenv("I18N_API_KEY", "")
	t.Setenv("I18N_SERVER", "")
	t.Setenv("I18N_OUTPUT", "")
	t.Setenv("I18N_PROFILE", "")
	dir := t.TempDir()
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	deps := &commandDeps{
		out:    &output{stdout: stdout, stderr: stderr, format: outputJSON},
		config: newConfigStore(dir),
		tokens: newTokenStore(dir),
		now:    func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) },
	}
	return deps, stdout, stderr
}

// executeCommand runs one command tree with the given arguments and returns
// the captured stdout, stderr, and error. Cobra's own help/usage writer is
// bound to the same buffers so help and version output is captured too.
func executeCommand(deps *commandDeps, arguments []string) (string, string, error) {
	root := newRootCommandWithDeps("test", deps)
	root.SetOut(deps.out.stdout)
	root.SetErr(deps.out.stderr)
	root.SetArgs(arguments)
	err := root.Execute()
	var stdout, stderr string
	if buffer, ok := deps.out.stdout.(*bytes.Buffer); ok {
		stdout = buffer.String()
	}
	if buffer, ok := deps.out.stderr.(*bytes.Buffer); ok {
		stderr = buffer.String()
	}
	return stdout, stderr, err
}

// executeWithExitCode runs one command and computes the process exit code the
// same way execute() does: success is 0, failure renders the error envelope to
// stderr and returns its mapped code. This is the seam the exit-code tests
// assert against (Tests minor 2: assert the specific code, not just err != nil).
func executeWithExitCode(deps *commandDeps, arguments []string) (string, string, int) {
	stdout, stderr, err := executeCommand(deps, arguments)
	if err == nil {
		return stdout, stderr, 0
	}
	// Re-render through a fresh stderr buffer so the envelope is captured.
	code := deps.out.writeError(err)
	if buffer, ok := deps.out.stderr.(*bytes.Buffer); ok {
		stderr = buffer.String()
	}
	return stdout, stderr, code
}

func TestRootHelp(t *testing.T) {
	deps, _, _ := testDeps(t)
	stdout, _, err := executeCommand(deps, []string{})
	if err != nil {
		t.Fatalf("root help returned an error: %v", err)
	}
	for _, expected := range []string{"Usage:", "agent-friendly", "get", "put", "list", "delete", "login", "logout", "status", "profile"} {
		if !strings.Contains(stdout, expected) {
			t.Errorf("help output %q does not contain %q", stdout, expected)
		}
	}
}

func TestVersion(t *testing.T) {
	deps, _, _ := testDeps(t)
	stdout, _, err := executeCommand(deps, []string{"--version"})
	if err != nil {
		t.Fatalf("version returned an error: %v", err)
	}
	if stdout != "i18nctl test\n" {
		t.Fatalf("version output = %q, want %q", stdout, "i18nctl test\\n")
	}
}

// MAJOR-1: cobra machinery errors are usage errors (exit 2) and preserve the
// original message text.
func TestUnknownCommandIsUsageError(t *testing.T) {
	deps, _, _ := testDeps(t)
	_, stderr, code := executeWithExitCode(deps, []string{"frobnicate"})
	if code != 2 {
		t.Errorf("unknown command exit code = %d, want 2 (usage)", code)
	}
	if !strings.Contains(stderr, "frobnicate") {
		t.Errorf("stderr %q does not preserve the unknown-command message", stderr)
	}
	var document map[string]any
	if err := json.Unmarshal([]byte(stderr), &document); err != nil {
		t.Fatalf("stderr is not JSON: %v\n%s", err, stderr)
	}
	if document["kind"] != "cli-error" {
		t.Errorf("kind = %v, want cli-error", document["kind"])
	}
	errorBody := document["error"].(map[string]any)
	if errorBody["code"] != "invalid_argument" {
		t.Errorf("code = %v, want invalid_argument", errorBody["code"])
	}
}

func TestUnknownFlagIsUsageError(t *testing.T) {
	deps, _, _ := testDeps(t)
	_, stderr, code := executeWithExitCode(deps, []string{"get", "value", "--bogus"})
	if code != 2 {
		t.Errorf("unknown flag exit code = %d, want 2 (usage)", code)
	}
	if !strings.Contains(stderr, "bogus") {
		t.Errorf("stderr %q does not preserve the unknown-flag message", stderr)
	}
}

func TestMissingRequiredFlagIsUsageError(t *testing.T) {
	deps, _, _ := testDeps(t)
	// --env/--ns/--key/--locale are required; omitting them is a usage error.
	_, _, code := executeWithExitCode(deps, []string{"get", "value", "--app", "app"})
	if code != 2 {
		t.Errorf("missing required flags exit code = %d, want 2 (usage)", code)
	}
}

func TestConfigStorePermissions(t *testing.T) {
	dir := t.TempDir()
	store := newConfigStore(dir)
	if err := store.saveProfile(Profile{
		Name:           "work",
		ServerURL:      "https://i18n.example.com",
		AuthMethod:     AuthMethodAPIKey,
		StorageBackend: StorageBackendFile0600,
	}); err != nil {
		t.Fatalf("saveProfile: %v", err)
	}
	// Tests minor 3: assert the literal permission bits, not the same
	// constants the implementation uses (a self-referential comparison would
	// pass even if both drifted).
	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat dir: %v", err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Errorf("config dir mode = %o, want literal 0700", dirInfo.Mode().Perm())
	}
	fileInfo, err := os.Stat(filepath.Join(dir, configFileName))
	if err != nil {
		t.Fatalf("stat config file: %v", err)
	}
	if fileInfo.Mode().Perm() != 0o600 {
		t.Errorf("config file mode = %o, want literal 0600", fileInfo.Mode().Perm())
	}
	// Round-trip.
	config, err := store.load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	profile, exists := config.Profiles["work"]
	if !exists {
		t.Fatal("profile work missing after round-trip")
	}
	if profile.ServerURL != "https://i18n.example.com" {
		t.Errorf("ServerURL = %q", profile.ServerURL)
	}
	if config.Current != "work" {
		t.Errorf("Current = %q, want work (first profile becomes current)", config.Current)
	}
}

func TestConfigStoreMissingFileIsEmpty(t *testing.T) {
	store := newConfigStore(t.TempDir())
	config, err := store.load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(config.Profiles) != 0 {
		t.Errorf("profiles = %v, want empty", config.Profiles)
	}
}

func TestValidateProfileName(t *testing.T) {
	valid := []string{"default", "work", "my-profile", "profile_2", "a"}
	for _, name := range valid {
		if err := ValidateProfileName(name); err != nil {
			t.Errorf("ValidateProfileName(%q) = %v, want nil", name, err)
		}
	}
	invalid := []string{"", "UPPER", "-leading", "has space", "a/b", strings.Repeat("a", 65)}
	for _, name := range invalid {
		if err := ValidateProfileName(name); err == nil {
			t.Errorf("ValidateProfileName(%q) = nil, want error", name)
		}
	}
}

func TestTokenStorePermissionsAndRoundTrip(t *testing.T) {
	dir := t.TempDir()
	store := newTokenStore(dir)
	if err := store.save(&tokenFile{
		ProfileName: "work",
		AuthMethod:  AuthMethodAPIKey,
		APIKey:      "i18n_k_testsecretvalue",
	}); err != nil {
		t.Fatalf("save: %v", err)
	}
	// Tests minor 3: literal permission bits.
	tokensDir := filepath.Join(dir, tokensDirName)
	dirInfo, err := os.Stat(tokensDir)
	if err != nil {
		t.Fatalf("stat token dir: %v", err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Errorf("token dir mode = %o, want literal 0700", dirInfo.Mode().Perm())
	}
	fileInfo, err := os.Stat(filepath.Join(tokensDir, "work.json"))
	if err != nil {
		t.Fatalf("stat token file: %v", err)
	}
	if fileInfo.Mode().Perm() != 0o600 {
		t.Errorf("token file mode = %o, want literal 0600", fileInfo.Mode().Perm())
	}
	// Round-trip.
	tokens, err := store.load("work")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if tokens == nil || tokens.APIKey != "i18n_k_testsecretvalue" {
		t.Fatalf("tokens = %+v", tokens)
	}
	// Erase is idempotent.
	if err := store.erase("work"); err != nil {
		t.Fatalf("erase: %v", err)
	}
	if err := store.erase("work"); err != nil {
		t.Fatalf("second erase: %v", err)
	}
	tokens, err = store.load("work")
	if err != nil {
		t.Fatalf("load after erase: %v", err)
	}
	if tokens != nil {
		t.Errorf("tokens after erase = %+v, want nil", tokens)
	}
}

// UX minor 10: a token file with insecure on-read permissions is refused.
func TestTokenStoreRefusesInsecurePermissions(t *testing.T) {
	dir := t.TempDir()
	store := newTokenStore(dir)
	if err := store.save(&tokenFile{ProfileName: "work", AuthMethod: AuthMethodAPIKey, APIKey: "i18n_k_secret"}); err != nil {
		t.Fatalf("save: %v", err)
	}
	// Widen the permissions behind the CLI's back, then confirm load refuses.
	path := filepath.Join(dir, tokensDirName, "work.json")
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	if _, err := store.load("work"); err == nil {
		t.Fatal("load with insecure permissions = nil error, want refusal")
	} else if !strings.Contains(err.Error(), "insecure permissions") {
		t.Errorf("load error = %v, want an insecure-permissions refusal", err)
	}
}

func TestTokenStoreMissingProfileIsNil(t *testing.T) {
	store := newTokenStore(t.TempDir())
	tokens, err := store.load("nonexistent")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if tokens != nil {
		t.Errorf("tokens = %+v, want nil", tokens)
	}
}

func TestResolveCredentialEnvironmentBackend(t *testing.T) {
	t.Setenv("I18N_API_KEY", "i18n_k_envsecret")
	store := newTokenStore(t.TempDir())
	credential, backend, err := store.resolveCredential(&Profile{
		Name:           "ephemeral",
		StorageBackend: StorageBackendEnvironment,
		EnvVar:         "I18N_API_KEY",
	})
	if err != nil {
		t.Fatalf("resolveCredential: %v", err)
	}
	if credential != "i18n_k_envsecret" {
		t.Errorf("credential = %q, want the environment value", credential)
	}
	if backend != StorageBackendEnvironment {
		t.Errorf("backend = %q, want environment", backend)
	}
}

func TestResolveCredentialFileBackend(t *testing.T) {
	dir := t.TempDir()
	store := newTokenStore(dir)
	if err := store.save(&tokenFile{ProfileName: "work", AuthMethod: AuthMethodAPIKey, APIKey: "i18n_k_stored"}); err != nil {
		t.Fatalf("save: %v", err)
	}
	credential, backend, err := store.resolveCredential(&Profile{Name: "work", StorageBackend: StorageBackendFile0600})
	if err != nil {
		t.Fatalf("resolveCredential: %v", err)
	}
	if credential != "i18n_k_stored" {
		t.Errorf("credential = %q, want the stored value", credential)
	}
	if backend != StorageBackendFile0600 {
		t.Errorf("backend = %q, want file-0600", backend)
	}
}

// UX minor 12: an environment-fallback credential is reported with the
// environment backend, never the profile's configured file-0600 backend.
func TestResolveCredentialEnvFallbackReportsEnvironmentBackend(t *testing.T) {
	t.Setenv("I18N_API_KEY", "i18n_k_fallback")
	store := newTokenStore(t.TempDir())
	// Profile claims file-0600 but has no token file; the env fallback kicks in.
	credential, backend, err := store.resolveCredential(&Profile{Name: "work", StorageBackend: StorageBackendFile0600})
	if err != nil {
		t.Fatalf("resolveCredential: %v", err)
	}
	if credential != "i18n_k_fallback" {
		t.Errorf("credential = %q, want the env fallback", credential)
	}
	if backend != StorageBackendEnvironment {
		t.Errorf("backend = %q, want environment (the actual source)", backend)
	}
}

// Round-4 minor (dedicated pin for the round-3 UX fix): when there is no stored
// credential AND I18N_API_KEY is unset, resolveCredential returns NO credential
// and NO backend — a fresh-install status must not dishonestly claim
// storageBackend:"environment" with no backing variable. This is the unset
// counterpart to TestResolveCredentialEnvFallbackReportsEnvironmentBackend.
func TestResolveCredentialEnvUnsetReturnsNoCredential(t *testing.T) {
	t.Setenv("I18N_API_KEY", "")
	store := newTokenStore(t.TempDir())
	credential, backend, err := store.resolveCredential(&Profile{Name: "work", StorageBackend: StorageBackendFile0600})
	if err != nil {
		t.Fatalf("resolveCredential: %v", err)
	}
	if credential != "" {
		t.Errorf("credential = %q, want empty (I18N_API_KEY unset, no stored credential)", credential)
	}
	if backend != "" {
		t.Errorf("backend = %q, want empty (no credential source to report)", backend)
	}
}

// loginVerificationServer returns a mock server whose probe response is
// controlled by the test: 401 rejects the credential, anything else accepts.
func loginVerificationServer(t *testing.T, probeStatus int) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Round-5 FIX-4: the production server renders every error with the
		// contract error media type, and the 404 branch now requires it — so the
		// mock must set it too (previously unset, sniffed as text/plain).
		w.Header().Set("Content-Type", client.ErrorMediaType)
		w.WriteHeader(probeStatus)
		if probeStatus == 401 {
			_, _ = w.Write([]byte(`{"schemaVersion":1,"kind":"error","error":{"status":401,"code":"authentication_failed","message":"authentication failed","requestId":"01ARZ3NDEKTSV4RRFFQ69G5FAV","retryable":false,"details":[]}}`))
			return
		}
		_, _ = w.Write([]byte(`{"schemaVersion":1,"kind":"error","error":{"status":404,"code":"resource_not_found","message":"the requested resource was not found","requestId":"01ARZ3NDEKTSV4RRFFQ69G5FAV","retryable":false,"details":[]}}`))
	}))
	t.Cleanup(server.Close)
	return server
}

// feedStdin substitutes os.Stdin for the duration of one command run.
func feedStdin(t *testing.T, content string) {
	t.Helper()
	readEnd, writeEnd, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	if _, err := writeEnd.WriteString(content); err != nil {
		t.Fatalf("write stdin: %v", err)
	}
	writeEnd.Close()
	originalStdin := os.Stdin
	os.Stdin = readEnd
	t.Cleanup(func() { os.Stdin = originalStdin })
}

// MAJOR-2: login verifies the credential against the server. A rejected
// credential (401) fails the login and stores nothing.
func TestLoginRejectedCredentialStoresNothing(t *testing.T) {
	server := loginVerificationServer(t, 401)
	deps, _, _ := testDeps(t)
	feedStdin(t, "i18n_k_badkey\n")
	_, _, code := executeWithExitCode(deps, []string{"login", "--api-key-stdin", "--server", server.URL, "--profile", "work"})
	if code != 3 {
		t.Errorf("login with rejected credential exit code = %d, want 3 (unauthenticated)", code)
	}
	tokens, err := deps.tokens.load("work")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if tokens != nil {
		t.Errorf("rejected login stored a credential: %+v", tokens)
	}
}

// MAJOR-2: login against a dead server fails and stores nothing (it never
// reports authenticated without a round-trip).
func TestLoginDeadServerStoresNothing(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	server.Close() // dead immediately
	deps, _, _ := testDeps(t)
	feedStdin(t, "i18n_k_somesecret\n")
	_, _, code := executeWithExitCode(deps, []string{"login", "--api-key-stdin", "--server", server.URL, "--profile", "work"})
	if code != 11 {
		t.Errorf("login against dead server exit code = %d, want 11 (network)", code)
	}
	tokens, err := deps.tokens.load("work")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if tokens != nil {
		t.Errorf("dead-server login stored a credential: %+v", tokens)
	}
}

func TestLoginAPIKeyStdinVerified(t *testing.T) {
	server := loginVerificationServer(t, 404) // probe reaches the handler = authenticated
	deps, _, _ := testDeps(t)
	feedStdin(t, "i18n_k_supersecret\n")
	stdout, _, code := executeWithExitCode(deps, []string{"login", "--api-key-stdin", "--server", server.URL, "--profile", "work"})
	if code != 0 {
		t.Fatalf("login exit code = %d, want 0", code)
	}
	if strings.Contains(stdout, "i18n_k_supersecret") {
		t.Fatal("login output leaked the secret")
	}
	var document map[string]any
	if err := json.Unmarshal([]byte(stdout), &document); err != nil {
		t.Fatalf("login output is not JSON: %v\n%s", err, stdout)
	}
	if document["kind"] != "cli-token-status" {
		t.Errorf("kind = %v, want cli-token-status", document["kind"])
	}
	if document["state"] != "authenticated" {
		t.Errorf("state = %v, want authenticated", document["state"])
	}
	if document["secretRedacted"] != true {
		t.Errorf("secretRedacted = %v, want true", document["secretRedacted"])
	}
	if document["authMethod"] != "api-key" {
		t.Errorf("authMethod = %v, want api-key", document["authMethod"])
	}
	if document["storageBackend"] != "file-0600" {
		t.Errorf("storageBackend = %v, want file-0600", document["storageBackend"])
	}
	// The credential must be stored.
	tokens, err := deps.tokens.load("work")
	if err != nil {
		t.Fatalf("load tokens: %v", err)
	}
	if tokens == nil || tokens.APIKey != "i18n_k_supersecret" {
		t.Fatalf("stored tokens = %+v", tokens)
	}
}

func TestLoginRejectsNonAPIKeyCredential(t *testing.T) {
	deps, _, _ := testDeps(t)
	feedStdin(t, "not-an-api-key\n")
	_, _, code := executeWithExitCode(deps, []string{"login", "--api-key-stdin", "--server", "https://i18n.example.com"})
	if code != 2 {
		t.Errorf("login with non-API-key credential exit code = %d, want 2 (usage)", code)
	}
}

func TestLoginRequiresCredentialSource(t *testing.T) {
	deps, _, _ := testDeps(t)
	_, _, code := executeWithExitCode(deps, []string{"login", "--server", "https://i18n.example.com"})
	if code != 2 {
		t.Errorf("login without a credential source exit code = %d, want 2 (usage)", code)
	}
}

// loginProbeServer returns a mock server whose probe answers one consistent
// HTTP status with a contract-shaped error-v1 envelope carrying the SAME
// status (so decodeErrorEnvelope's status cross-check passes). A negative
// status writes a malformed (non-JSON) body to exercise the fail-closed path.
func loginProbeServer(t *testing.T, status int, code string, retryable bool) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status < 0 {
			w.WriteHeader(-status)
			_, _ = w.Write([]byte(`this is not json`))
			return
		}
		w.WriteHeader(status)
		body := fmt.Sprintf(`{"schemaVersion":1,"kind":"error","error":{"status":%d,"code":%q,"message":"probe response","requestId":"01ARZ3NDEKTSV4RRFFQ69G5FAV","retryable":%t,"details":[]}}`, status, code, retryable)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server
}

// Round-2 MAJOR-2 residual: login must NEVER report authenticated or store the
// credential unless the probe provably passed authentication. A 403, a 5xx, or
// a malformed response previously returned authenticated=true and persisted the
// credential (the round-1 fix only handled 401 and dead servers). Each of these
// must now fail closed: non-zero exit, nothing stored, no authenticated claim.
func TestLoginFailsClosedOnNonAuthenticatingProbeResponses(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		code      string
		retryable bool
		wantExit  int
	}{
		{"403 insecure_transport", 403, "insecure_transport", false, 4},
		{"403 permission_denied", 403, "permission_denied", false, 4},
		{"500 internal_error", 500, "internal_error", false, 10},
		{"503 database_unavailable", 503, "database_unavailable", true, 10},
		{"malformed 500 body", -500, "", false, 10},
		{"malformed 404 body", -404, "", false, 10},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := loginProbeServer(t, tc.status, tc.code, tc.retryable)
			deps, _, _ := testDeps(t)
			feedStdin(t, "i18n_k_somesecret\n")
			stdout, stderr, code := executeWithExitCode(deps, []string{"login", "--api-key-stdin", "--server", server.URL, "--profile", "work"})
			if code != tc.wantExit {
				t.Errorf("login exit code = %d, want %d", code, tc.wantExit)
			}
			if strings.Contains(stdout, `"authenticated": true`) || strings.Contains(stdout, `"state": "authenticated"`) {
				t.Errorf("login claimed authenticated on a non-authenticating probe: %s", stdout)
			}
			// Round-3 UX minor (a): every non-authenticating login outcome must
			// state that nothing was stored, consistent with the 401 path.
			if !strings.Contains(stderr, "nothing was stored") {
				t.Errorf("login failure did not state 'nothing was stored': %s", stderr)
			}
			tokens, err := deps.tokens.load("work")
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if tokens != nil {
				t.Errorf("login stored a credential on a non-authenticating probe: %+v", tokens)
			}
		})
	}
}

// Round-2 MAJOR-2 residual (positive control): a 2xx probe proves the handler
// was reached, so login succeeds and stores the credential.
func TestLoginSucceedsOnAuthenticatingProbeResponses(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(204)
	}))
	t.Cleanup(server.Close)
	deps, _, _ := testDeps(t)
	feedStdin(t, "i18n_k_somesecret\n")
	_, _, code := executeWithExitCode(deps, []string{"login", "--api-key-stdin", "--server", server.URL, "--profile", "work"})
	if code != 0 {
		t.Errorf("login on 204 probe exit code = %d, want 0", code)
	}
	tokens, err := deps.tokens.load("work")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if tokens == nil {
		t.Error("login on 204 probe stored nothing, want the credential stored")
	}
}

// loginProbeRawServer returns a mock probe server with full control over
// status, Content-Type, body, and redirect target — for the round-3 MAJOR-1
// residual vectors (SPA catch-all 200, non-contract JSON, redirects, 404
// carrying an authn-refusal code).
func loginProbeRawServer(t *testing.T, status int, contentType, body, redirectTo string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		if redirectTo != "" {
			w.Header().Set("Location", redirectTo)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server
}

// Round-3 MAJOR-1 (login level): the residual false-success vectors must fail
// closed at the command level too — non-zero exit, nothing stored, no
// authenticated claim. These complement the api/client TestVerifyCredentialFailsClosed.
func TestLoginFailsClosedOnNonContractProbeResponses(t *testing.T) {
	contractErr := func(status int, code string) string {
		return fmt.Sprintf(`{"schemaVersion":1,"kind":"error","error":{"status":%d,"code":%q,"message":"m","requestId":"01ARZ3NDEKTSV4RRFFQ69G5FAV","retryable":false,"details":[]}}`, status, code)
	}
	cases := []struct {
		name        string
		status      int
		contentType string
		body        string
		redirectTo  string
		wantExit    int
	}{
		{"200 text/html SPA catch-all", 200, "text/html; charset=utf-8", `<html><body>app</body></html>`, "", 10},
		{"200 non-contract JSON", 200, "application/json", `{"hello":"world"}`, "", 10},
		{"302 redirect to login", 302, "", "", "/login", 10},
		{"307 redirect", 307, "", "", "/elsewhere", 10},
		// Round-4 ISSUE-1: a 200 carrying an error envelope is not affirmative
		// evidence (kind=="error"); it must fail closed with invalid_response→10.
		{"200 full error envelope (kind=error at 2xx)", 200, "application/vnd.i18n.error+json; schema=1", contractErr(200, "internal_error"), "", 10},
		// Round-5 FIX-1 (CLI level): kind is an allow-list of known contract
		// kinds; arbitrary / case / whitespace variants fail closed (→10).
		{"200 kind=hello (unknown kind)", 200, "application/json", `{"schemaVersion":1,"kind":"hello"}`, "", 10},
		{"200 kind=Error (case variant)", 200, "application/json", `{"schemaVersion":1,"kind":"Error"}`, "", 10},
		{"200 kind='error ' (whitespace variant)", 200, "application/json", `{"schemaVersion":1,"kind":"error "}`, "", 10},
		{"200 kind=x (unknown kind)", 200, "application/json", `{"schemaVersion":1,"kind":"x"}`, "", 10},
		// A 404 carrying an authn-refusal code surfaces the server's classified
		// error (status 404); ExitCode maps by status → 5. The point is fail-closed.
		{"404 envelope code authentication_failed", 404, "application/vnd.i18n.error+json; schema=1", contractErr(404, "authentication_failed"), "", 5},
		// Round-4 ISSUE-1: the round-3 deny-list missed token_expired and
		// scope_exceeded, so a 404 carrying either previously reported
		// "authenticated" and STORED the credential. The allow-list (only
		// resource_not_found proves auth) now fails these closed.
		{"404 envelope code token_expired", 404, "application/vnd.i18n.error+json; schema=1", contractErr(404, "token_expired"), "", 5},
		{"404 envelope code scope_exceeded", 404, "application/vnd.i18n.error+json; schema=1", contractErr(404, "scope_exceeded"), "", 5},
		// Round-6: FIX-4 mutation pins (CLI level) — a 404 carrying a VALID
		// resource_not_found envelope but the WRONG or MISSING Content-Type must
		// fail closed (invalid_response→10). Without the 404 error-media-type
		// check, login would accept the valid envelope, report authenticated, and
		// STORE the credential (exit 0) — which these cases catch.
		{"404 valid envelope + text/html media type", 404, "text/html", contractErr(404, "resource_not_found"), "", 10},
		{"404 valid envelope + no Content-Type", 404, "", contractErr(404, "resource_not_found"), "", 10},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := loginProbeRawServer(t, tc.status, tc.contentType, tc.body, tc.redirectTo)
			deps, _, _ := testDeps(t)
			feedStdin(t, "i18n_k_somesecret\n")
			stdout, _, code := executeWithExitCode(deps, []string{"login", "--api-key-stdin", "--server", server.URL, "--profile", "work"})
			if code != tc.wantExit {
				t.Errorf("login exit code = %d, want %d", code, tc.wantExit)
			}
			if strings.Contains(stdout, `"authenticated": true`) || strings.Contains(stdout, `"state": "authenticated"`) {
				t.Errorf("login claimed authenticated on a non-contract probe: %s", stdout)
			}
			tokens, err := deps.tokens.load("work")
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if tokens != nil {
				t.Errorf("login stored a credential on a non-contract probe: %+v", tokens)
			}
		})
	}
}

// Round-4 ISSUE-2 (CLI level): redirect CHAIN tests. The loop-based cases in
// TestLoginFailsClosedOnNonContractProbeResponses answer the same 3xx for every
// path, so they cannot detect a CheckRedirect revert (Go abandons a loop with
// an error). These chain tests use a mux whose redirect TARGET would be read as
// "authenticated" if followed (307→204, 302→200 contract JSON). With
// CheckRedirect enforced, login sees the 3xx and fails closed (exit 10,
// nothing stored); reverting it makes login follow the chain, report
// authenticated, and STORE the credential — which these tests catch.
func TestLoginRedirectChainsFailClosed(t *testing.T) {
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
		{"302 -> 200 contract JSON", 302, "/contract", 200, "application/vnd.i18n.canonical+json; schema=1", contractPage},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("/v1/applications/i18nctl-probe/environments/probe/namespaces/probe/keys", func(w http.ResponseWriter, r *http.Request) {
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
			server := httptest.NewServer(mux)
			t.Cleanup(server.Close)

			deps, _, _ := testDeps(t)
			feedStdin(t, "i18n_k_somesecret\n")
			stdout, _, code := executeWithExitCode(deps, []string{"login", "--api-key-stdin", "--server", server.URL, "--profile", "work"})
			if code == 0 {
				t.Errorf("login exit code = 0 on redirect chain %q — false success (redirect must not be followed)", tc.name)
			}
			if strings.Contains(stdout, `"authenticated": true`) || strings.Contains(stdout, `"state": "authenticated"`) {
				t.Errorf("login claimed authenticated on redirect chain %q: %s", tc.name, stdout)
			}
			tokens, err := deps.tokens.load("work")
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if tokens != nil {
				t.Errorf("login stored a credential on redirect chain %q: %+v", tc.name, tokens)
			}
		})
	}
}

// Round-2 config-load fix: a corrupt config file is a client-internal failure
// (exit 1), not a usage error (exit 2), and every command reports it
// consistently (previously status/get/etc. exited 2 while profile list exited 1
// for the same file).
func TestCorruptConfigIsInternalErrorNotUsage(t *testing.T) {
	deps, _, _ := testDeps(t)
	configPath := filepath.Join(deps.config.dir, configFileName)
	if err := os.MkdirAll(deps.config.dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(configPath, []byte(`{not valid json`), 0o600); err != nil {
		t.Fatalf("write corrupt config: %v", err)
	}
	// Every command that loads the config must exit 1 (internal), consistently.
	for _, args := range [][]string{
		{"status"},
		{"logout"},
		{"profile", "list"},
		{"get", "value", "--app", "a", "--env", "e", "--ns", "n", "--key", "k", "--locale", "en"},
		{"profile", "use", "work"},
		{"profile", "remove", "work"},
	} {
		_, _, code := executeWithExitCode(deps, args)
		if code != 1 {
			t.Errorf("%v exit code = %d, want 1 (internal) for a corrupt config", args, code)
		}
	}
}

func TestLogoutErasesAPIKeyProfile(t *testing.T) {
	deps, _, _ := testDeps(t)
	if err := deps.tokens.save(&tokenFile{ProfileName: "work", AuthMethod: AuthMethodAPIKey, APIKey: "i18n_k_stored"}); err != nil {
		t.Fatalf("save: %v", err)
	}
	stdout, _, err := executeCommand(deps, []string{"logout", "--profile", "work"})
	if err != nil {
		t.Fatalf("logout: %v", err)
	}
	if strings.Contains(stdout, "i18n_k_stored") {
		t.Fatal("logout output leaked the secret")
	}
	tokens, err := deps.tokens.load("work")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if tokens != nil {
		t.Errorf("tokens after logout = %+v, want nil", tokens)
	}
	var document map[string]any
	if err := json.Unmarshal([]byte(stdout), &document); err != nil {
		t.Fatalf("logout output is not JSON: %v", err)
	}
	if document["kind"] != "cli-token-logout" || document["state"] != "logged_out" || document["authenticated"] != false {
		t.Errorf("unexpected logout document: %v", document)
	}
}

func TestLogoutWithoutCredentialIsNoOp(t *testing.T) {
	deps, _, _ := testDeps(t)
	stdout, _, err := executeCommand(deps, []string{"logout", "--profile", "ghost"})
	if err != nil {
		t.Fatalf("logout: %v", err)
	}
	var document map[string]any
	if err := json.Unmarshal([]byte(stdout), &document); err != nil {
		t.Fatalf("logout output is not JSON: %v", err)
	}
	if document["state"] != "logged_out" {
		t.Errorf("state = %v, want logged_out", document["state"])
	}
}

func TestStatusAuthenticatedAndLoggedOut(t *testing.T) {
	deps, stdoutBuffer, _ := testDeps(t)
	// Logged out: no credential anywhere.
	stdout, _, err := executeCommand(deps, []string{"status", "--profile", "ghost"})
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	var document map[string]any
	if err := json.Unmarshal([]byte(stdout), &document); err != nil {
		t.Fatalf("status output is not JSON: %v", err)
	}
	if document["state"] != "logged_out" || document["authenticated"] != false {
		t.Errorf("unexpected logged-out document: %v", document)
	}

	// Authenticated: store a credential.
	if err := deps.tokens.save(&tokenFile{ProfileName: "work", AuthMethod: AuthMethodAPIKey, APIKey: "i18n_k_stored"}); err != nil {
		t.Fatalf("save: %v", err)
	}
	stdoutBuffer.Reset()
	stdout, _, err = executeCommand(deps, []string{"status", "--profile", "work"})
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if strings.Contains(stdout, "i18n_k_stored") {
		t.Fatal("status output leaked the secret")
	}
	if err := json.Unmarshal([]byte(stdout), &document); err != nil {
		t.Fatalf("status output is not JSON: %v", err)
	}
	if document["state"] != "authenticated" || document["authenticated"] != true {
		t.Errorf("unexpected authenticated document: %v", document)
	}
	if document["secretRedacted"] != true {
		t.Errorf("secretRedacted = %v, want true", document["secretRedacted"])
	}
	if document["storageBackend"] != "file-0600" {
		t.Errorf("storageBackend = %v, want file-0600", document["storageBackend"])
	}
}

func TestProfileListUseRemove(t *testing.T) {
	deps, _, _ := testDeps(t)
	if err := deps.config.saveProfile(Profile{Name: "alpha", ServerURL: "https://a.example.com", AuthMethod: AuthMethodAPIKey, StorageBackend: StorageBackendFile0600}); err != nil {
		t.Fatalf("saveProfile alpha: %v", err)
	}
	if err := deps.config.saveProfile(Profile{Name: "beta", ServerURL: "https://b.example.com", AuthMethod: AuthMethodAPIKey, StorageBackend: StorageBackendFile0600}); err != nil {
		t.Fatalf("saveProfile beta: %v", err)
	}

	// List.
	stdout, _, err := executeCommand(deps, []string{"profile", "list"})
	if err != nil {
		t.Fatalf("profile list: %v", err)
	}
	var listDoc map[string]any
	if err := json.Unmarshal([]byte(stdout), &listDoc); err != nil {
		t.Fatalf("list output is not JSON: %v", err)
	}
	profiles, ok := listDoc["profiles"].([]any)
	if !ok || len(profiles) != 2 {
		t.Fatalf("profiles = %v, want 2 entries", listDoc["profiles"])
	}

	// Use.
	_, _, err = executeCommand(deps, []string{"profile", "use", "beta"})
	if err != nil {
		t.Fatalf("profile use: %v", err)
	}
	config, err := deps.config.load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if config.Current != "beta" {
		t.Errorf("Current = %q, want beta", config.Current)
	}

	// Remove.
	_, _, err = executeCommand(deps, []string{"profile", "remove", "alpha"})
	if err != nil {
		t.Fatalf("profile remove: %v", err)
	}
	config, err = deps.config.load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if _, exists := config.Profiles["alpha"]; exists {
		t.Error("alpha still present after remove")
	}
}

// MAJOR-1 / UX minor 2: profile use/remove of a nonexistent profile is a usage
// error (exit 2) with the actual message.
func TestProfileUseNonexistentIsUsageError(t *testing.T) {
	deps, _, _ := testDeps(t)
	_, stderr, code := executeWithExitCode(deps, []string{"profile", "use", "ghost"})
	if code != 2 {
		t.Errorf("profile use ghost exit code = %d, want 2 (usage)", code)
	}
	if !strings.Contains(stderr, "ghost") {
		t.Errorf("stderr %q does not name the missing profile", stderr)
	}
}

func TestProfileRemoveNonexistentIsUsageError(t *testing.T) {
	deps, _, _ := testDeps(t)
	_, stderr, code := executeWithExitCode(deps, []string{"profile", "remove", "ghost"})
	if code != 2 {
		t.Errorf("profile remove ghost exit code = %d, want 2 (usage)", code)
	}
	if !strings.Contains(stderr, "ghost") {
		t.Errorf("stderr %q does not name the missing profile", stderr)
	}
}

// --- translation command tests over a mock server ---

// translationMockServer returns one httptest server that emulates the
// canonical P2-009 wire contract for the translation endpoints.
func translationMockServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/applications/app/environments/env/namespaces/ns/keys/key/values/en", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"schemaVersion":1,"kind":"error","error":{"status":401,"code":"authentication_required","message":"authentication is required","requestId":"01ARZ3NDEKTSV4RRFFQ69G5FAV","retryable":false,"details":[]}}`))
			return
		}
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"schemaVersion":1,"kind":"translation-value","applicationSlug":"app","environmentSlug":"env","namespaceSlug":"ns","translationKey":"key","locale":"en","value":"hello","valueRevision":"7"}`))
	})
	mux.HandleFunc("PUT /v1/applications/app/environments/env/namespaces/ns/keys/key/values/en", func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("Idempotency-Key")
		if key == "" {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"schemaVersion":1,"kind":"error","error":{"status":400,"code":"invalid_idempotency_key","message":"Idempotency-Key is required and must be a canonical uppercase ULID","requestId":"01ARZ3NDEKTSV4RRFFQ69G5FAV","retryable":false,"details":[]}}`))
			return
		}
		w.Header().Set("Idempotency-Replayed", "false")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"schemaVersion":1,"kind":"mutation-result","operation":"putTranslationValue","result":{"resourceType":"translation-value","state":"written"},"idempotency":{"idempotencyKey":"` + key + `","payloadHash":"sha256:abc","replayed":false,"completedAt":"2026-01-01T00:00:00.000Z","expiresAt":"2027-01-01T00:00:00.000Z"},"resultExpired":false}`))
	})
	mux.HandleFunc("GET /v1/applications/app/environments/env/namespaces/ns/keys", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"schemaVersion":1,"kind":"translation-cell-page","items":[{"namespaceSlug":"ns","translationKey":"key","locale":"en","value":"hello","valueRevision":"7"}],"nextCursor":null}`))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

// depsWithServer builds test deps whose default profile points at the mock
// server with a stored API-key credential.
func depsWithServer(t *testing.T, serverURL string) (*commandDeps, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	deps, stdout, stderr := testDeps(t)
	if err := deps.config.saveProfile(Profile{
		Name:           "default",
		ServerURL:      serverURL,
		AuthMethod:     AuthMethodAPIKey,
		StorageBackend: StorageBackendFile0600,
	}); err != nil {
		t.Fatalf("saveProfile: %v", err)
	}
	if err := deps.tokens.save(&tokenFile{ProfileName: "default", AuthMethod: AuthMethodAPIKey, APIKey: "i18n_k_test"}); err != nil {
		t.Fatalf("save token: %v", err)
	}
	return deps, stdout, stderr
}

func TestGetValueCommand(t *testing.T) {
	server := translationMockServer(t)
	deps, _, _ := depsWithServer(t, server.URL)
	stdout, _, err := executeCommand(deps, []string{"get", "value", "--app", "app", "--env", "env", "--ns", "ns", "--key", "key", "--locale", "en"})
	if err != nil {
		t.Fatalf("get value: %v", err)
	}
	var document map[string]any
	if err := json.Unmarshal([]byte(stdout), &document); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, stdout)
	}
	if document["kind"] != "translation-value" {
		t.Errorf("kind = %v, want translation-value", document["kind"])
	}
	if document["value"] != "hello" {
		t.Errorf("value = %v, want hello", document["value"])
	}
	if document["valueRevision"] != "7" {
		t.Errorf("valueRevision = %v, want 7", document["valueRevision"])
	}
}

// Tests minor 2: grammar validation fails client-side with exit code 2 and no
// HTTP request reaches the server (the handler would fail the test if reached).
func TestGetValueCommandValidatesInputBeforeNetwork(t *testing.T) {
	deps, _, _ := depsWithServer(t, "http://127.0.0.1:1") // unreachable; any request fails the test via exit code
	_, _, code := executeWithExitCode(deps, []string{"get", "value", "--app", "INVALID", "--env", "env", "--ns", "ns", "--key", "key", "--locale", "en"})
	if code != 2 {
		t.Errorf("invalid slug exit code = %d, want 2 (usage) — validation must precede any network call", code)
	}
}

// Round-4 minor (CLI-level pin for round-3 MAJOR-2): a STATUS-CARRYING
// invalid_response — decodeErrorEnvelope preserves the HTTP status for
// debugging when the body is unparseable/contradictory — must exit 10 per
// docs/contract/error-codes-v1.json, NOT the status-mapped code (400→8,
// 401→3, 404→5, 409→6, 429→9). This pins the code-first ExitCode check
// through a real command against a real mock server.
func TestGetValueStatusCarryingInvalidResponseExits10(t *testing.T) {
	cases := []struct {
		status       int
		statusMapped int // the exit code the HTTP status alone would produce
	}{
		{400, 8}, // ExitValidationFailed
		{401, 3}, // ExitUnauthenticated
		{404, 5}, // ExitNotFound
		{409, 6}, // ExitConflict
		{429, 9}, // ExitRateLimited
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("status_%d", tc.status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`<html>not a contract error envelope</html>`))
			}))
			t.Cleanup(server.Close)
			deps, _, _ := depsWithServer(t, server.URL)
			_, _, code := executeWithExitCode(deps, []string{"get", "value", "--app", "app", "--env", "env", "--ns", "ns", "--key", "key", "--locale", "en"})
			if code != 10 {
				t.Errorf("get value on status-%d malformed body exit code = %d, want 10 (invalid_response); the status alone would map to %d", tc.status, code, tc.statusMapped)
			}
			if code == tc.statusMapped {
				t.Errorf("get value on status-%d exited by HTTP status (%d) instead of invalid_response (10)", tc.status, code)
			}
		})
	}
}

func TestPutValueCommand(t *testing.T) {
	server := translationMockServer(t)
	deps, _, _ := depsWithServer(t, server.URL)
	stdout, _, err := executeCommand(deps, []string{"put", "value", "--app", "app", "--env", "env", "--ns", "ns", "--key", "key", "--locale", "en", "--value", "hello"})
	if err != nil {
		t.Fatalf("put value: %v", err)
	}
	var document map[string]any
	if err := json.Unmarshal([]byte(stdout), &document); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, stdout)
	}
	if document["kind"] != "mutation-result" {
		t.Errorf("kind = %v, want mutation-result", document["kind"])
	}
}

func TestPutValueCommandRequiresValue(t *testing.T) {
	deps, _, _ := testDeps(t)
	_, _, code := executeWithExitCode(deps, []string{"put", "value", "--app", "app", "--env", "env", "--ns", "ns", "--key", "key", "--locale", "en"})
	if code != 2 {
		t.Errorf("put value without --value exit code = %d, want 2 (usage)", code)
	}
}

// UX minor 5: --value and --value-stdin are mutually exclusive.
func TestPutValueCommandRejectsBothValueFlags(t *testing.T) {
	deps, _, _ := testDeps(t)
	feedStdin(t, "stdin-value")
	_, _, code := executeWithExitCode(deps, []string{"put", "value", "--app", "app", "--env", "env", "--ns", "ns", "--key", "key", "--locale", "en", "--value", "flag-value", "--value-stdin"})
	if code != 2 {
		t.Errorf("put value with both --value and --value-stdin exit code = %d, want 2 (usage)", code)
	}
}

func TestPutValueCommandRejectsInvalidIdempotencyKey(t *testing.T) {
	deps, _, _ := testDeps(t)
	_, _, code := executeWithExitCode(deps, []string{"put", "value", "--app", "app", "--env", "env", "--ns", "ns", "--key", "key", "--locale", "en", "--value", "v", "--idempotency-key", "not-a-ulid"})
	if code != 2 {
		t.Errorf("put value with invalid idempotency key exit code = %d, want 2 (usage)", code)
	}
}

func TestListCommand(t *testing.T) {
	server := translationMockServer(t)
	deps, _, _ := depsWithServer(t, server.URL)
	stdout, _, err := executeCommand(deps, []string{"list", "--app", "app", "--env", "env", "--ns", "ns"})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	var document map[string]any
	if err := json.Unmarshal([]byte(stdout), &document); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, stdout)
	}
	if document["kind"] != "translation-cell-page" {
		t.Errorf("kind = %v, want translation-cell-page", document["kind"])
	}
	items, ok := document["items"].([]any)
	if !ok || len(items) != 1 {
		t.Fatalf("items = %v, want 1 entry", document["items"])
	}
}

// Round-2 Perf minor 2: pin the --all -> limit=1000 wiring. When --all is passed
// without an explicit --limit, the walk must use the maximum page size (1000) to
// minimize round trips; an explicit --limit must be preserved.
func TestListAllDefaultsToMaxPageSize(t *testing.T) {
	var capturedLimit string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedLimit = r.URL.Query().Get("limit")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"schemaVersion":1,"kind":"translation-cell-page","items":[{"namespaceSlug":"ns","translationKey":"key","locale":"en","value":"hello","valueRevision":"7"}],"nextCursor":null}`))
	}))
	t.Cleanup(server.Close)

	// --all without --limit must send limit=1000.
	deps, _, _ := depsWithServer(t, server.URL)
	if _, _, code := executeWithExitCode(deps, []string{"list", "--app", "app", "--env", "env", "--ns", "ns", "--all"}); code != 0 {
		t.Fatalf("list --all exit code = %d, want 0", code)
	}
	if capturedLimit != "1000" {
		t.Errorf("list --all limit = %q, want %q (max page size)", capturedLimit, "1000")
	}

	// --all with an explicit --limit must preserve the caller's value.
	capturedLimit = ""
	deps2, _, _ := depsWithServer(t, server.URL)
	if _, _, code := executeWithExitCode(deps2, []string{"list", "--app", "app", "--env", "env", "--ns", "ns", "--all", "--limit", "50"}); code != 0 {
		t.Fatalf("list --all --limit 50 exit code = %d, want 0", code)
	}
	if capturedLimit != "50" {
		t.Errorf("list --all --limit 50 limit = %q, want %q (caller value preserved)", capturedLimit, "50")
	}

	// A plain list (no --all) without --limit must NOT force 1000 (server default).
	capturedLimit = ""
	deps3, _, _ := depsWithServer(t, server.URL)
	if _, _, code := executeWithExitCode(deps3, []string{"list", "--app", "app", "--env", "env", "--ns", "ns"}); code != 0 {
		t.Fatalf("list exit code = %d, want 0", code)
	}
	if capturedLimit == "1000" {
		t.Errorf("plain list without --all forced limit=1000; want the server default (no limit param)")
	}
}

// UX minor 8 / Spec minor m7: the NDJSON output carries real assertions —
// one cell line plus a cursor trailer line (UX minor 4: the cursor is never
// dropped).
func TestListCommandNDJSON(t *testing.T) {
	server := translationMockServer(t)
	deps, _, _ := depsWithServer(t, server.URL)
	stdout, _, code := executeWithExitCode(deps, []string{"list", "--app", "app", "--env", "env", "--ns", "ns", "--output", "ndjson"})
	if code != 0 {
		t.Fatalf("list --output ndjson exit code = %d, want 0", code)
	}
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	// One cell line + one cursor trailer line.
	if len(lines) != 2 {
		t.Fatalf("NDJSON lines = %d, want 2 (cell + cursor trailer): %q", len(lines), stdout)
	}
	var cell map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &cell); err != nil {
		t.Fatalf("NDJSON cell line is not JSON: %v", err)
	}
	if cell["translationKey"] != "key" {
		t.Errorf("translationKey = %v, want key", cell["translationKey"])
	}
	var trailer map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &trailer); err != nil {
		t.Fatalf("NDJSON trailer line is not JSON: %v", err)
	}
	if trailer["kind"] != "translation-cell-cursor" {
		t.Errorf("trailer kind = %v, want translation-cell-cursor", trailer["kind"])
	}
	if cursor, present := trailer["nextCursor"]; !present || cursor != nil {
		t.Errorf("trailer nextCursor = %v (present=%v), want explicit null", cursor, present)
	}
}

// MAJOR-3: --output ndjson is rejected on non-list commands.
func TestNDJSONRejectedOnNonListCommand(t *testing.T) {
	server := translationMockServer(t)
	deps, _, _ := depsWithServer(t, server.URL)
	_, _, code := executeWithExitCode(deps, []string{"get", "value", "--app", "app", "--env", "env", "--ns", "ns", "--key", "key", "--locale", "en", "--output", "ndjson"})
	if code != 2 {
		t.Errorf("get value --output ndjson exit code = %d, want 2 (usage)", code)
	}
}

// MAJOR-3: --output table is rejected (no renderer exists).
func TestOutputTableRejected(t *testing.T) {
	deps, _, _ := testDeps(t)
	_, _, code := executeWithExitCode(deps, []string{"status", "--output", "table"})
	if code != 2 {
		t.Errorf("--output table exit code = %d, want 2 (usage)", code)
	}
}

func TestListCommandRejectsConflictingFilters(t *testing.T) {
	deps, _, _ := testDeps(t)
	_, _, code := executeWithExitCode(deps, []string{"list", "--app", "app", "--env", "env", "--ns", "ns", "--exact-key", "a", "--key-prefix", "b"})
	if code != 2 {
		t.Errorf("list with conflicting filters exit code = %d, want 2 (usage)", code)
	}
}

func TestMissingServerURLIsUsageError(t *testing.T) {
	deps, _, _ := testDeps(t)
	_, _, code := executeWithExitCode(deps, []string{"get", "value", "--app", "app", "--env", "env", "--ns", "ns", "--key", "key", "--locale", "en"})
	if code != 2 {
		t.Errorf("get value without a server URL exit code = %d, want 2 (usage)", code)
	}
}

// MAJOR-6: the stderr envelope uses the distinct cli-error kind and is built
// from struct types.
func TestWriteErrorRendersCliErrorEnvelopeAndExitCode(t *testing.T) {
	deps, _, stderr := testDeps(t)
	code := deps.out.writeError(usageError(errors.New("bad flag")))
	if code != 2 {
		t.Errorf("exit code = %d, want 2 (usage)", code)
	}
	var document map[string]any
	if err := json.Unmarshal(stderr.Bytes(), &document); err != nil {
		t.Fatalf("stderr is not JSON: %v\n%s", err, stderr)
	}
	if document["kind"] != "cli-error" {
		t.Errorf("kind = %v, want cli-error", document["kind"])
	}
	if document["schemaVersion"] != float64(1) {
		t.Errorf("schemaVersion = %v, want 1", document["schemaVersion"])
	}
	errorBody, ok := document["error"].(map[string]any)
	if !ok {
		t.Fatalf("error body = %v", document["error"])
	}
	if errorBody["code"] != "invalid_argument" {
		t.Errorf("code = %v, want invalid_argument", errorBody["code"])
	}
	if errorBody["message"] != "bad flag" {
		t.Errorf("message = %v, want the preserved original text %q", errorBody["message"], "bad flag")
	}
}

func TestParseOutputFormat(t *testing.T) {
	for _, valid := range []string{"", "json", "ndjson"} {
		if _, err := parseOutputFormat(valid); err != nil {
			t.Errorf("parseOutputFormat(%q) = %v, want nil", valid, err)
		}
	}
	// MAJOR-3: table is rejected.
	for _, invalid := range []string{"yaml", "table"} {
		if _, err := parseOutputFormat(invalid); err == nil {
			t.Errorf("parseOutputFormat(%q) = nil, want error", invalid)
		}
	}
}

// Spec minor m6 / Coherence minor 2: the client-side locale validation mirrors
// the server's full rules, including length bounds and the semantic checks.
func TestValidateLocaleMirrorsServerRules(t *testing.T) {
	valid := []string{"en", "de", "en-US", "de-CH", "zh-Hans", "es-419", "en-x-private", "x-private"}
	for _, locale := range valid {
		if err := validateLocale(locale); err != nil {
			t.Errorf("validateLocale(%q) = %v, want nil", locale, err)
		}
	}
	invalid := []string{
		"",                      // empty (below min length)
		"e",                     // below min length 2
		"und",                   // the undefined tag
		"en-US-x",               // trailing private-use marker with no subtag
		"en_US",                 // underscore
		"EN",                    // uppercase language
		"en-ABC",                // bad region
		strings.Repeat("a", 96), // over max length 95
	}
	for _, locale := range invalid {
		if err := validateLocale(locale); err == nil {
			t.Errorf("validateLocale(%q) = nil, want error", locale)
		}
	}
}

func TestValidateSlugMirrorsServerRules(t *testing.T) {
	for _, slug := range []string{"a", "app", "my-app", "a1"} {
		if err := validateSlug("app", slug); err != nil {
			t.Errorf("validateSlug(%q) = %v, want nil", slug, err)
		}
	}
	for _, slug := range []string{"", "UPPER", "-lead", "trail-", "a--b", strings.Repeat("a", 33)} {
		if err := validateSlug("app", slug); err == nil {
			t.Errorf("validateSlug(%q) = nil, want error", slug)
		}
	}
}

func TestValidateTranslationKeyMirrorsServerRules(t *testing.T) {
	for _, key := range []string{"a", "hello.world", "key_1", "a-b.c_d"} {
		if err := validateTranslationKey(key); err != nil {
			t.Errorf("validateTranslationKey(%q) = %v, want nil", key, err)
		}
	}
	for _, key := range []string{"", ".lead", "trail.", strings.Repeat("a", 256)} {
		if err := validateTranslationKey(key); err == nil {
			t.Errorf("validateTranslationKey(%q) = nil, want error", key)
		}
	}
}

// UX minor 6: the stdin value bound is exactly the DOM-013 1 MiB limit.
func TestMaxTranslationValueBytesIsExactLimit(t *testing.T) {
	if MaxTranslationValueBytes != 1<<20 {
		t.Errorf("MaxTranslationValueBytes = %d, want exactly %d (1 MiB, no slack)", MaxTranslationValueBytes, 1<<20)
	}
}

// Ensure the client import is exercised (exit-code constants are asserted
// through the client package in the mapping tests).
var _ = client.ExitOK
