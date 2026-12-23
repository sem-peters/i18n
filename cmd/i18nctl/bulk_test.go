package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sempeters/i18n/api/client"
)

// bulk_test.go pins the P3-007 CLI cobra layer (cmd/i18nctl/bulk.go) through
// the existing newRootCommandWithDeps/executeCommand pattern. Round-1 and
// round-2 review fixes are mutation-pinned here: reverting any fix flips a
// test red.
//
// Covered behaviors (R3 review, found by 3 reviewers):
//   - Exact-bytes stdout (no trailing newline appended — round-2 ux fix)
//   - Format validation before network (exit 2 against unreachable server —
//     round-2 coherence fix)
//   - --file/--stdin mutual exclusivity
//   - 64 MiB + 1 over-limit detection via LimitReader (round-2 perf fix:
//     os.Open + LimitReader, not os.ReadFile)
//   - Sidecar JSON shape (--output-file)
//   - Deterministic exit codes

// bulkExportMockServer returns a mock server that serves a fixed export
// payload with revision-vector headers, and records the Accept header of each
// export request.
func bulkExportMockServer(t *testing.T, payload []byte) (*httptest.Server, *[]string) {
	t.Helper()
	accepts := &[]string{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/applications/app/environments/env/export", func(w http.ResponseWriter, r *http.Request) {
		*accepts = append(*accepts, r.Header.Get("Accept"))
		w.Header().Set("Content-Type", "application/vnd.i18n.canonical+json; schema=1")
		w.Header().Set("Content-Revision", "7")
		w.Header().Set("Structure-Revision", "3")
		w.Header().Set("Export-Structure-Hash", "hash-abc")
		w.Header().Set("ETag", `"v1-deadbeef"`)
		w.WriteHeader(200)
		_, _ = w.Write(payload)
	})
	mux.HandleFunc("GET /v1/applications/app/environments/env/namespaces/ns/export", func(w http.ResponseWriter, r *http.Request) {
		*accepts = append(*accepts, r.Header.Get("Accept"))
		w.Header().Set("Content-Type", "application/vnd.i18n.canonical+json; schema=1")
		w.Header().Set("Content-Revision", "7")
		w.Header().Set("Structure-Revision", "3")
		w.Header().Set("Export-Structure-Hash", "hash-abc")
		w.Header().Set("ETag", `"v1-deadbeef"`)
		w.WriteHeader(200)
		_, _ = w.Write(payload)
	})
	mux.HandleFunc("GET /v1/applications/app/environments/env/locales/de/export", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write(payload)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server, accepts
}

// bulkUpsertMockServer returns a mock server that answers the imports:upsert
// endpoint with a mutation-result envelope and records the Content-Type and
// Idempotency-Key of each request.
func bulkUpsertMockServer(t *testing.T) (*httptest.Server, *[]string, *[]string) {
	t.Helper()
	contentTypes := &[]string{}
	idemKeys := &[]string{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/applications/app/environments/env/imports:upsert", func(w http.ResponseWriter, r *http.Request) {
		*contentTypes = append(*contentTypes, r.Header.Get("Content-Type"))
		*idemKeys = append(*idemKeys, r.Header.Get("Idempotency-Key"))
		w.Header().Set("Content-Type", "application/vnd.i18n.canonical+json; schema=1")
		w.Header().Set("Idempotency-Replayed", "false")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"schemaVersion":1,"kind":"mutation-result","operation":"bulkUpsert","result":{"resourceType":"environment"},"idempotency":{"idempotencyKey":"01ARZ3NDEKTSV4RRFFQ69G5FAV","payloadHash":"sha256:abc","replayed":false,"completedAt":"2026-01-01T00:00:00Z","expiresAt":"2027-01-01T00:00:00Z"},"resultExpired":false}`))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server, contentTypes, idemKeys
}

// R3-1: exact-bytes stdout — the export payload is written byte-for-byte with
// NO trailing newline appended (round-2 ux fix: the round-1 code appended \n
// when absent, breaking ETag verification and CJSONv1 round-trip).
func TestExportStdoutExactBytesNoTrailingNewline(t *testing.T) {
	// Payload deliberately has NO trailing newline.
	payload := []byte(`{"schemaVersion":1,"kind":"snapshot"}`)
	server, _ := bulkExportMockServer(t, payload)
	deps, stdout, _ := depsWithServer(t, server.URL)
	_, _, err := executeCommand(deps, []string{"export", "--app", "app", "--env", "env"})
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	got := stdout.String()
	if got != string(payload) {
		t.Errorf("stdout = %q, want exact payload %q (no trailing newline)", got, string(payload))
	}
	if strings.HasSuffix(got, "\n") {
		t.Error("stdout has a trailing newline — the payload must be byte-exact")
	}
}

// R3-1: exact-bytes stdout when the payload DOES end with a newline — the
// newline is preserved as-is (not doubled, not stripped).
func TestExportStdoutPreservesExistingTrailingNewline(t *testing.T) {
	payload := []byte("{\"schemaVersion\":1}\n")
	server, _ := bulkExportMockServer(t, payload)
	deps, stdout, _ := depsWithServer(t, server.URL)
	_, _, err := executeCommand(deps, []string{"export", "--app", "app", "--env", "env"})
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	if stdout.String() != string(payload) {
		t.Errorf("stdout = %q, want %q", stdout.String(), string(payload))
	}
}

// R3-1: format validation happens BEFORE any network call (round-2 coherence
// fix: the round-1 code called buildClient first, so an invalid format was
// masked by a profile/server resolution failure). Against an unreachable
// server, an invalid --format must still exit 2 (usage), not a network error.
func TestExportInvalidFormatExits2BeforeNetwork(t *testing.T) {
	deps, _, _ := depsWithServer(t, "http://127.0.0.1:1") // unreachable
	_, stderr, code := executeWithExitCode(deps, []string{"export", "--app", "app", "--env", "env", "--format", "bogus"})
	if code != 2 {
		t.Errorf("invalid --format exit code = %d, want 2 (usage) — format validation must precede buildClient/network", code)
	}
	if !strings.Contains(stderr, "invalid --format") {
		t.Errorf("invalid --format stderr = %q, want it to mention 'invalid --format'", stderr)
	}
}

// R3-ux MAJOR-2: format validation must precede buildClient even when NO
// profile is configured. Under a mutant that moves validation after
// buildClient, the error becomes "a server URL is required" (masking the
// format error). Both are exit 2, so only the message assertion catches it.
func TestExportInvalidFormatNoProfileMessage(t *testing.T) {
	deps, _, _ := testDeps(t) // no profile saved — buildClient would fail with "server URL required"
	_, stderr, code := executeWithExitCode(deps, []string{"export", "--app", "app", "--env", "env", "--format", "bogus"})
	if code != 2 {
		t.Errorf("invalid --format (no profile) exit code = %d, want 2", code)
	}
	if !strings.Contains(stderr, "invalid --format") {
		t.Errorf("invalid --format (no profile) stderr = %q, want 'invalid --format' not 'server URL required' — format validation must precede buildClient", stderr)
	}
	if strings.Contains(stderr, "server URL") {
		t.Errorf("invalid --format (no profile) stderr = %q, got 'server URL required' — format validation was masked by buildClient", stderr)
	}
}

// R3-1: --format locale-json without --locale is a usage error before network.
func TestExportLocaleJSONWithoutLocaleExits2(t *testing.T) {
	deps, _, _ := depsWithServer(t, "http://127.0.0.1:1") // unreachable
	_, _, code := executeWithExitCode(deps, []string{"export", "--app", "app", "--env", "env", "--format", "locale-json"})
	if code != 2 {
		t.Errorf("locale-json without --locale exit code = %d, want 2", code)
	}
}

// R3-1: --locale without --format locale-json is a usage error (round-2
// coherence fix: the round-1 code silently ignored --format on the locale
// branch).
func TestExportLocaleWithoutLocaleJSONFormatExits2(t *testing.T) {
	deps, _, _ := depsWithServer(t, "http://127.0.0.1:1") // unreachable
	_, _, code := executeWithExitCode(deps, []string{"export", "--app", "app", "--env", "env", "--locale", "de"})
	if code != 2 {
		t.Errorf("--locale without locale-json exit code = %d, want 2", code)
	}
}

// R3-1: the export Accept header reflects the --format selection.
func TestExportFormatSelectionSetsAcceptHeader(t *testing.T) {
	payload := []byte(`{}`)
	server, accepts := bulkExportMockServer(t, payload)
	deps, _, _ := depsWithServer(t, server.URL)

	_, _, err := executeCommand(deps, []string{"export", "--app", "app", "--env", "env", "--format", "canonical-json"})
	if err != nil {
		t.Fatalf("export canonical-json: %v", err)
	}
	_, _, err = executeCommand(deps, []string{"export", "--app", "app", "--env", "env", "--format", "canonical-ndjson"})
	if err != nil {
		t.Fatalf("export canonical-ndjson: %v", err)
	}

	if len(*accepts) != 2 {
		t.Fatalf("accept headers recorded = %d, want 2", len(*accepts))
	}
	if (*accepts)[0] != "application/vnd.i18n.canonical+json; schema=1" {
		t.Errorf("canonical-json Accept = %q", (*accepts)[0])
	}
	if (*accepts)[1] != "application/vnd.i18n.canonical+ndjson; schema=1" {
		t.Errorf("canonical-ndjson Accept = %q", (*accepts)[1])
	}
}

// R3-1: --output-file writes the exact bytes to the file and emits a sidecar
// JSON document on stdout carrying the revision-vector headers.
func TestExportOutputFileSidecarShape(t *testing.T) {
	payload := []byte(`{"schemaVersion":1,"kind":"snapshot"}`)
	server, _ := bulkExportMockServer(t, payload)
	deps, stdout, _ := depsWithServer(t, server.URL)
	outputFile := filepath.Join(t.TempDir(), "snapshot.json")

	_, _, err := executeCommand(deps, []string{"export", "--app", "app", "--env", "env", "--output-file", outputFile})
	if err != nil {
		t.Fatalf("export --output-file: %v", err)
	}

	// The file carries the exact payload bytes.
	fileBytes, err := os.ReadFile(outputFile)
	if err != nil {
		t.Fatalf("read output file: %v", err)
	}
	if !bytes.Equal(fileBytes, payload) {
		t.Errorf("file bytes = %q, want %q", fileBytes, payload)
	}
	info, err := os.Stat(outputFile)
	if err != nil {
		t.Fatalf("stat output file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("file mode = %o, want 600", info.Mode().Perm())
	}

	// Stdout carries the sidecar JSON with the revision-vector headers.
	var sidecar map[string]any
	if err := json.Unmarshal([]byte(stdout.String()), &sidecar); err != nil {
		t.Fatalf("sidecar is not JSON: %v\n%s", err, stdout.String())
	}
	if sidecar["kind"] != "cli-export-result" {
		t.Errorf("sidecar kind = %v, want cli-export-result", sidecar["kind"])
	}
	if sidecar["schemaVersion"] != float64(1) {
		t.Errorf("sidecar schemaVersion = %v, want 1", sidecar["schemaVersion"])
	}
	if sidecar["contentRevision"] != "7" {
		t.Errorf("sidecar contentRevision = %v, want 7", sidecar["contentRevision"])
	}
	if sidecar["structureRevision"] != "3" {
		t.Errorf("sidecar structureRevision = %v, want 3", sidecar["structureRevision"])
	}
	if sidecar["etag"] != `"v1-deadbeef"` {
		t.Errorf("sidecar etag = %v, want \"v1-deadbeef\"", sidecar["etag"])
	}
	if sidecar["outputFile"] != outputFile {
		t.Errorf("sidecar outputFile = %v, want %v", sidecar["outputFile"], outputFile)
	}
}

// R3-1: --file and --stdin are mutually exclusive (usage error, exit 2).
func TestImportUpsertFileAndStdinMutuallyExclusive(t *testing.T) {
	deps, _, _ := depsWithServer(t, "http://127.0.0.1:1") // unreachable
	_, stderr, code := executeWithExitCode(deps, []string{"import", "upsert", "--app", "app", "--env", "env", "--file", "x.json", "--stdin"})
	if code != 2 {
		t.Errorf("--file + --stdin exit code = %d, want 2", code)
	}
	// Assert the specific error message, not just the exit code. Under a
	// mutant that removes the exclusivity check, the stdin branch wins and
	// the error becomes "the upsert payload is empty" (also exit 2) — the
	// message assertion catches that regression.
	if !strings.Contains(stderr, "mutually exclusive") {
		t.Errorf("--file + --stdin stderr = %q, want it to mention 'mutually exclusive'", stderr)
	}
}

// R3-1: exactly one of --file/--stdin is required.
func TestImportUpsertRequiresFileOrStdin(t *testing.T) {
	deps, _, _ := depsWithServer(t, "http://127.0.0.1:1") // unreachable
	_, stderr, code := executeWithExitCode(deps, []string{"import", "upsert", "--app", "app", "--env", "env"})
	if code != 2 {
		t.Errorf("neither --file nor --stdin exit code = %d, want 2", code)
	}
	if !strings.Contains(stderr, "--file") && !strings.Contains(stderr, "--stdin") {
		t.Errorf("neither --file nor --stdin stderr = %q, want it to mention --file or --stdin", stderr)
	}
}

// R3-1: import upsert format validation happens before network.
func TestImportUpsertInvalidFormatExits2BeforeNetwork(t *testing.T) {
	deps, _, _ := depsWithServer(t, "http://127.0.0.1:1") // unreachable
	_, _, code := executeWithExitCode(deps, []string{"import", "upsert", "--app", "app", "--env", "env", "--stdin", "--format", "bogus"})
	if code != 2 {
		t.Errorf("invalid --format exit code = %d, want 2", code)
	}
}

// R3-1: an empty payload is a usage error before network.
func TestImportUpsertEmptyPayloadExits2(t *testing.T) {
	deps, _, _ := depsWithServer(t, "http://127.0.0.1:1") // unreachable
	emptyFile := filepath.Join(t.TempDir(), "empty.json")
	if err := os.WriteFile(emptyFile, []byte{}, 0o600); err != nil {
		t.Fatalf("write empty file: %v", err)
	}
	_, stderr, code := executeWithExitCode(deps, []string{"import", "upsert", "--app", "app", "--env", "env", "--file", emptyFile})
	if code != 2 {
		t.Errorf("empty payload exit code = %d, want 2", code)
	}
	if !strings.Contains(stderr, "empty") {
		t.Errorf("empty payload stderr = %q, want it to mention 'empty'", stderr)
	}
}

// R3-1: the 64 MiB + 1 over-limit detection works via LimitReader (round-2
// perf fix: os.Open + LimitReader, not os.ReadFile — the file is never fully
// loaded into memory). We test with a sparse file just over the limit.
func TestImportUpsertOverLimitDetected(t *testing.T) {
	deps, _, _ := depsWithServer(t, "http://127.0.0.1:1") // unreachable

	// Create a sparse file of maxBulkUpsertInputBytes (64 MiB + 1) — one byte
	// over the 64 MiB wire limit. Truncate creates it instantly without
	// writing 64 MiB of actual data.
	overLimitFile := filepath.Join(t.TempDir(), "overlimit.json")
	f, err := os.Create(overLimitFile)
	if err != nil {
		t.Fatalf("create over-limit file: %v", err)
	}
	if err := f.Truncate(maxBulkUpsertInputBytes); err != nil {
		_ = f.Close()
		t.Fatalf("truncate over-limit file: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close over-limit file: %v", err)
	}

	_, _, code := executeWithExitCode(deps, []string{"import", "upsert", "--app", "app", "--env", "env", "--file", overLimitFile})
	if code != 2 {
		t.Errorf("over-limit payload exit code = %d, want 2 (usage)", code)
	}
}

// R3-tests M2: the bounded read (os.Open + io.LimitReader) is pinned against
// reverting to os.ReadFile. A 16 GiB sparse file would cause os.ReadFile to
// attempt a 16 GiB allocation (OOM/timeout on any reasonable host), while
// LimitReader reads at most 64 MiB+1 and exits 2 immediately. Sparse files
// consume no actual disk space — truncate is instant.
func TestImportUpsertBoundedReadNotUnbounded(t *testing.T) {
	deps, _, _ := depsWithServer(t, "http://127.0.0.1:1") // unreachable

	const hugeSize = 16 << 30 // 16 GiB — would OOM with os.ReadFile
	hugeFile := filepath.Join(t.TempDir(), "huge.json")
	f, err := os.Create(hugeFile)
	if err != nil {
		t.Fatalf("create huge file: %v", err)
	}
	if err := f.Truncate(hugeSize); err != nil {
		_ = f.Close()
		t.Fatalf("truncate huge file: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close huge file: %v", err)
	}

	// With LimitReader: reads 64 MiB+1, detects over-limit, exits 2 in ~0.1s.
	// With os.ReadFile (the round-1 defect): attempts 16 GiB allocation → OOM.
	_, stderr, code := executeWithExitCode(deps, []string{"import", "upsert", "--app", "app", "--env", "env", "--file", hugeFile})
	if code != 2 {
		t.Errorf("16 GiB sparse file exit code = %d, want 2 (bounded read must detect over-limit without loading the file)", code)
	}
	if !strings.Contains(stderr, "limit") && !strings.Contains(stderr, "exceed") {
		t.Errorf("16 GiB sparse file stderr = %q, want it to mention the size limit", stderr)
	}
}

// R3-1: a successful import upsert sends the canonical Content-Type and the
// caller-supplied ULID idempotency key, and renders the mutation-result.
func TestImportUpsertSuccessSendsCanonicalContentTypeAndULID(t *testing.T) {
	server, contentTypes, idemKeys := bulkUpsertMockServer(t)
	deps, stdout, _ := depsWithServer(t, server.URL)

	payload := []byte(`{"schemaVersion":1,"kind":"upsert"}`)
	payloadFile := filepath.Join(t.TempDir(), "batch.json")
	if err := os.WriteFile(payloadFile, payload, 0o600); err != nil {
		t.Fatalf("write payload file: %v", err)
	}

	const ulid = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	_, _, err := executeCommand(deps, []string{
		"import", "upsert", "--app", "app", "--env", "env",
		"--file", payloadFile, "--idempotency-key", ulid,
	})
	if err != nil {
		t.Fatalf("import upsert: %v", err)
	}

	if len(*contentTypes) != 1 {
		t.Fatalf("content types recorded = %d, want 1", len(*contentTypes))
	}
	if (*contentTypes)[0] != client.CanonicalJSONMediaType {
		t.Errorf("Content-Type = %q, want %q", (*contentTypes)[0], client.CanonicalJSONMediaType)
	}
	if len(*idemKeys) != 1 || (*idemKeys)[0] != ulid {
		t.Errorf("Idempotency-Key = %v, want [%q]", *idemKeys, ulid)
	}

	// The output is the mutation-result envelope.
	var document map[string]any
	if err := json.Unmarshal([]byte(stdout.String()), &document); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, stdout.String())
	}
	if document["kind"] != "mutation-result" {
		t.Errorf("kind = %v, want mutation-result", document["kind"])
	}
}

// R3-1: import upsert from stdin works and sends the NDJSON content type when
// --format canonical-ndjson is selected.
func TestImportUpsertStdinNDJSONContentType(t *testing.T) {
	server, contentTypes, _ := bulkUpsertMockServer(t)
	deps, _, _ := depsWithServer(t, server.URL)

	root := newRootCommandWithDeps("test", deps)
	root.SetOut(deps.out.stdout)
	root.SetErr(deps.out.stderr)
	root.SetArgs([]string{"import", "upsert", "--app", "app", "--env", "env", "--stdin", "--format", "canonical-ndjson"})
	root.SetIn(strings.NewReader("{\"schemaVersion\":1}\n"))
	if err := root.Execute(); err != nil {
		t.Fatalf("import upsert --stdin: %v", err)
	}

	if len(*contentTypes) != 1 {
		t.Fatalf("content types recorded = %d, want 1", len(*contentTypes))
	}
	if (*contentTypes)[0] != client.CanonicalNDJSONMediaType {
		t.Errorf("Content-Type = %q, want %q", (*contentTypes)[0], client.CanonicalNDJSONMediaType)
	}
}

// R3-1: an invalid caller-supplied ULID is a client-side usage error (exit 2)
// before any network call.
func TestImportUpsertInvalidULIDExits2BeforeNetwork(t *testing.T) {
	deps, _, _ := depsWithServer(t, "http://127.0.0.1:1") // unreachable
	payloadFile := filepath.Join(t.TempDir(), "batch.json")
	if err := os.WriteFile(payloadFile, []byte(`{}`), 0o600); err != nil {
		t.Fatalf("write payload file: %v", err)
	}
	_, _, code := executeWithExitCode(deps, []string{
		"import", "upsert", "--app", "app", "--env", "env",
		"--file", payloadFile, "--idempotency-key", "not-a-ulid",
	})
	if code != 2 {
		t.Errorf("invalid ULID exit code = %d, want 2 (usage)", code)
	}
}

// R3-1: export help lists the command (smoke test that the cobra wiring is
// registered).
func TestExportAndImportCommandsRegistered(t *testing.T) {
	deps, _, _ := testDeps(t)
	stdout, _, err := executeCommand(deps, []string{})
	if err != nil {
		t.Fatalf("root help: %v", err)
	}
	for _, expected := range []string{"export", "import"} {
		if !strings.Contains(stdout, expected) {
			t.Errorf("root help does not list %q", expected)
		}
	}
}
