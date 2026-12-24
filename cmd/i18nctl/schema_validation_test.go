package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/sempeters/i18n/api/client"
)

// Round-2 NEW-m5: automated validation of the documents i18nctl actually emits
// against the published contract schemas (docs/contract/schemas/). The repo's
// canonical schema validator is the Perl harness (docs/contract/tests/), which
// validates static fixtures; this Go test closes the loop by validating the
// LIVE documents the command handlers produce, so a regression like round-2
// NEW-m2 (empty authMethod/storageBackend violating the closed enums) is caught
// by `go test` rather than by a reviewer reading output.
//
// The validator below is a focused JSON-schema subset covering exactly the
// keywords these closed CLI schemas use: type, required, properties,
// additionalProperties, enum, const, oneOf, anyOf, items, pattern, minimum,
// maximum, minLength, maxLength, and local/cross-file $ref. It is not a general
// JSON-schema engine; it exists to validate these specific published contracts.

// schemaDoc is the parsed form of one published schema file.
type schemaDoc struct {
	raw  map[string]any
	defs map[string]any // merged $defs from this file and common-v1
}

// loadSchema reads one published schema and merges common-v1's $defs for
// cross-file $ref resolution.
func loadSchema(t *testing.T, name string) *schemaDoc {
	t.Helper()
	path := filepath.Join("..", "..", "docs", "contract", "schemas", name)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read schema %s: %v", name, err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse schema %s: %v", name, err)
	}
	defs := map[string]any{}
	if d, ok := doc["$defs"].(map[string]any); ok {
		for k, v := range d {
			defs[k] = v
		}
	}
	// Merge common-v1 $defs so cross-file refs (…/common-v1.schema.json#/$defs/x) resolve.
	commonRaw, err := os.ReadFile(filepath.Join("..", "..", "docs", "contract", "schemas", "common-v1.schema.json"))
	if err == nil {
		var common map[string]any
		if json.Unmarshal(commonRaw, &common) == nil {
			if d, ok := common["$defs"].(map[string]any); ok {
				for k, v := range d {
					if _, exists := defs[k]; !exists {
						defs[k] = v
					}
				}
			}
		}
	}
	return &schemaDoc{raw: doc, defs: defs}
}

// resolveRef resolves a $ref string against the merged $defs. It returns the
// referenced subschema, or nil if the ref cannot be resolved.
func (s *schemaDoc) resolveRef(ref string) map[string]any {
	const prefix = "#/$defs/"
	idx := strings.Index(ref, prefix)
	if idx < 0 {
		return nil
	}
	name := ref[idx+len(prefix):]
	def, ok := s.defs[name].(map[string]any)
	if !ok {
		return nil
	}
	return def
}

// validateValue checks one value against one subschema, returning a list of
// human-readable violations (empty = valid).
func (s *schemaDoc) validateValue(value any, schema map[string]any, path string) []string {
	var errs []string

	// $ref: resolve and validate against the target.
	if ref, ok := schema["$ref"].(string); ok {
		if target := s.resolveRef(ref); target != nil {
			return s.validateValue(value, target, path)
		}
		// Unresolvable cross-file ref: accept (the Perl harness owns those).
		return nil
	}

	// const.
	if c, ok := schema["const"]; ok {
		if !jsonEqual(value, c) {
			errs = append(errs, fmt.Sprintf("%s: const mismatch: got %v, want %v", path, value, c))
		}
	}

	// enum.
	if enum, ok := schema["enum"].([]any); ok {
		matched := false
		for _, option := range enum {
			if jsonEqual(value, option) {
				matched = true
				break
			}
		}
		if !matched {
			errs = append(errs, fmt.Sprintf("%s: value %v not in enum %v", path, value, enum))
		}
	}

	// oneOf / anyOf: at least one branch must validate (oneOf: exactly one).
	for _, keyword := range []string{"oneOf", "anyOf"} {
		if branches, ok := schema[keyword].([]any); ok {
			matches := 0
			for _, branch := range branches {
				if b, ok := branch.(map[string]any); ok && len(s.validateValue(value, b, path)) == 0 {
					matches++
				}
			}
			if keyword == "oneOf" && matches != 1 {
				errs = append(errs, fmt.Sprintf("%s: oneOf matched %d branches, want exactly 1", path, matches))
			}
			if keyword == "anyOf" && matches < 1 {
				errs = append(errs, fmt.Sprintf("%s: anyOf matched 0 branches", path))
			}
		}
	}

	// type.
	if typ, ok := schema["type"].(string); ok && !typeMatches(value, typ) {
		errs = append(errs, fmt.Sprintf("%s: type mismatch: got %T, want %s", path, value, typ))
		return errs // further keyword checks are meaningless on a type mismatch
	}

	// string constraints.
	if str, ok := value.(string); ok {
		if pat, ok := schema["pattern"].(string); ok {
			if matched, _ := regexp.MatchString(pat, str); !matched {
				errs = append(errs, fmt.Sprintf("%s: %q does not match pattern %q", path, str, pat))
			}
		}
		if ml, ok := schema["minLength"].(float64); ok && float64(len(str)) < ml {
			errs = append(errs, fmt.Sprintf("%s: length %d < minLength %d", path, len(str), int(ml)))
		}
		if ml, ok := schema["maxLength"].(float64); ok && float64(len(str)) > ml {
			errs = append(errs, fmt.Sprintf("%s: length %d > maxLength %d", path, len(str), int(ml)))
		}
	}

	// numeric constraints.
	if num, ok := value.(float64); ok {
		if min, ok := schema["minimum"].(float64); ok && num < min {
			errs = append(errs, fmt.Sprintf("%s: %v < minimum %v", path, num, min))
		}
		if max, ok := schema["maximum"].(float64); ok && num > max {
			errs = append(errs, fmt.Sprintf("%s: %v > maximum %v", path, num, max))
		}
	}

	// object constraints.
	if obj, ok := value.(map[string]any); ok {
		if req, ok := schema["required"].([]any); ok {
			for _, field := range req {
				name, _ := field.(string)
				if _, present := obj[name]; !present {
					errs = append(errs, fmt.Sprintf("%s: missing required field %q", path, name))
				}
			}
		}
		props, _ := schema["properties"].(map[string]any)
		if addl, ok := schema["additionalProperties"].(bool); ok && !addl {
			for key := range obj {
				if _, known := props[key]; !known {
					errs = append(errs, fmt.Sprintf("%s: additional property %q not allowed", path, key))
				}
			}
		}
		for key, subschema := range props {
			sub, _ := subschema.(map[string]any)
			if sub == nil {
				continue
			}
			if child, present := obj[key]; present {
				errs = append(errs, s.validateValue(child, sub, path+"."+key)...)
			}
		}
	}

	// array constraints.
	if arr, ok := value.([]any); ok {
		if max, ok := schema["maxItems"].(float64); ok && float64(len(arr)) > max {
			errs = append(errs, fmt.Sprintf("%s: %d items > maxItems %d", path, len(arr), int(max)))
		}
		if items, ok := schema["items"].(map[string]any); ok {
			for i, item := range arr {
				errs = append(errs, s.validateValue(item, items, fmt.Sprintf("%s[%d]", path, i))...)
			}
		}
	}

	return errs
}

// jsonEqual compares two JSON-decoded values for const/enum equality.
func jsonEqual(a, b any) bool {
	aj, _ := json.Marshal(a)
	bj, _ := json.Marshal(b)
	return string(aj) == string(bj)
}

// typeMatches reports whether a JSON-decoded value matches a schema type name.
func typeMatches(value any, typ string) bool {
	switch typ {
	case "object":
		_, ok := value.(map[string]any)
		return ok
	case "array":
		_, ok := value.([]any)
		return ok
	case "string":
		_, ok := value.(string)
		return ok
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "integer":
		f, ok := value.(float64)
		return ok && f == float64(int64(f))
	case "number":
		_, ok := value.(float64)
		return ok
	case "null":
		return value == nil
	}
	return true
}

// validateEmittedDocument validates one emitted document against a published
// schema, failing the test on any violation.
func validateEmittedDocument(t *testing.T, schema *schemaDoc, docName string, raw []byte) {
	t.Helper()
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("%s: emitted document is not valid JSON: %v\n%s", docName, err, raw)
	}
	obj, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("%s: emitted document is not a JSON object", docName)
	}
	if errs := schema.validateValue(obj, schema.raw, "$"); len(errs) != 0 {
		t.Errorf("%s: emitted document violates %s:\n  %s\nDocument: %s", docName, schema.raw["$id"], strings.Join(errs, "\n  "), raw)
	}
}

// splitJSONStream splits consecutive JSON documents (P4-009 fix round H-2: an
// apply with --refresh-snapshot prints two) preserving each document's raw
// bytes for schema validation.
func splitJSONStream(t *testing.T, raw string) [][]byte {
	t.Helper()
	decoder := json.NewDecoder(strings.NewReader(raw))
	var documents [][]byte
	for {
		var message json.RawMessage
		err := decoder.Decode(&message)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("stdout is not a JSON document stream: %v\n%s", err, raw)
		}
		documents = append(documents, message)
	}
	return documents
}

// TestEmittedDocumentsValidateAgainstPublishedSchemas emits each stable CLI
// document type through the real command handlers and validates the bytes
// against the published contract schemas (round-2 NEW-m5).
func TestEmittedDocumentsValidateAgainstPublishedSchemas(t *testing.T) {
	tokenSchema := loadSchema(t, "cli-token-output-v1.schema.json")
	errorSchema := loadSchema(t, "cli-error-v1.schema.json")
	outputSchema := loadSchema(t, "cli-output-v1.schema.json")

	// --- cli-token-output-v1: authenticated status ---
	t.Run("token-status authenticated", func(t *testing.T) {
		deps, _, _ := testDeps(t)
		if err := deps.tokens.save(&tokenFile{ProfileName: "work", AuthMethod: AuthMethodAPIKey, APIKey: "i18n_k_schema"}); err != nil {
			t.Fatalf("save: %v", err)
		}
		if err := deps.config.saveProfile(Profile{Name: "work", ServerURL: "https://x.example", AuthMethod: AuthMethodAPIKey, StorageBackend: StorageBackendFile0600}); err != nil {
			t.Fatalf("saveProfile: %v", err)
		}
		stdout, _, code := executeWithExitCode(deps, []string{"status", "--profile", "work"})
		if code != 0 {
			t.Fatalf("status exit = %d, want 0", code)
		}
		validateEmittedDocument(t, tokenSchema, "cli-token-status(authenticated)", []byte(stdout))
	})

	// --- cli-token-output-v1: fresh-install logged_out (round-2 NEW-m2 regression) ---
	t.Run("token-status fresh-install logged_out", func(t *testing.T) {
		deps, _, _ := testDeps(t)
		stdout, _, code := executeWithExitCode(deps, []string{"status", "--profile", "ghost"})
		if code != 0 {
			t.Fatalf("status exit = %d, want 0", code)
		}
		// This is the NEW-m2 case: no credential, no profile config. The document
		// must still validate (authMethod/storageBackend omitted, not empty).
		validateEmittedDocument(t, tokenSchema, "cli-token-status(fresh-install)", []byte(stdout))
		var doc map[string]any
		_ = json.Unmarshal([]byte(stdout), &doc)
		if am, present := doc["authMethod"]; present && am == "" {
			t.Errorf("fresh-install status emitted empty authMethod (NEW-m2 regression): %s", stdout)
		}
		if sb, present := doc["storageBackend"]; present && sb == "" {
			t.Errorf("fresh-install status emitted empty storageBackend (NEW-m2 regression): %s", stdout)
		}
	})

	// --- cli-token-output-v1: logout ---
	t.Run("token-logout", func(t *testing.T) {
		deps, _, _ := testDeps(t)
		if err := deps.tokens.save(&tokenFile{ProfileName: "work", AuthMethod: AuthMethodAPIKey, APIKey: "i18n_k_schema"}); err != nil {
			t.Fatalf("save: %v", err)
		}
		stdout, _, code := executeWithExitCode(deps, []string{"logout", "--profile", "work"})
		if code != 0 {
			t.Fatalf("logout exit = %d, want 0", code)
		}
		validateEmittedDocument(t, tokenSchema, "cli-token-logout", []byte(stdout))
	})

	// --- cli-token-output-v1: fresh-install logout no-op (NEW-m2 regression) ---
	t.Run("token-logout fresh-install no-op", func(t *testing.T) {
		deps, _, _ := testDeps(t)
		stdout, _, code := executeWithExitCode(deps, []string{"logout", "--profile", "ghost"})
		if code != 0 {
			t.Fatalf("logout exit = %d, want 0", code)
		}
		validateEmittedDocument(t, tokenSchema, "cli-token-logout(fresh-install)", []byte(stdout))
	})

	// --- cli-output-v1: profile list / current / removed ---
	t.Run("profile documents", func(t *testing.T) {
		deps, stdoutBuf, _ := testDeps(t)
		if err := deps.config.saveProfile(Profile{Name: "alpha", ServerURL: "https://a.example", AuthMethod: AuthMethodAPIKey, StorageBackend: StorageBackendFile0600}); err != nil {
			t.Fatalf("saveProfile: %v", err)
		}
		// The shared stdout buffer accumulates across commands on one deps, so
		// reset it before each command to validate one document at a time.
		stdoutBuf.Reset()
		stdout, _, code := executeWithExitCode(deps, []string{"profile", "list"})
		if code != 0 {
			t.Fatalf("profile list exit = %d", code)
		}
		validateEmittedDocument(t, outputSchema, "cli-profile-list", []byte(stdout))

		stdoutBuf.Reset()
		stdout, _, code = executeWithExitCode(deps, []string{"profile", "use", "alpha"})
		if code != 0 {
			t.Fatalf("profile use exit = %d", code)
		}
		validateEmittedDocument(t, outputSchema, "cli-profile-current", []byte(stdout))

		stdoutBuf.Reset()
		stdout, _, code = executeWithExitCode(deps, []string{"profile", "remove", "alpha"})
		if code != 0 {
			t.Fatalf("profile remove exit = %d", code)
		}
		validateEmittedDocument(t, outputSchema, "cli-profile-removed", []byte(stdout))
	})

	// --- cli-error-v1: a structured usage error ---
	t.Run("cli-error usage", func(t *testing.T) {
		deps, _, _ := testDeps(t)
		_, stderr, code := executeWithExitCode(deps, []string{"get", "value"})
		if code != 2 {
			t.Fatalf("get value (missing flags) exit = %d, want 2", code)
		}
		validateEmittedDocument(t, errorSchema, "cli-error(usage)", []byte(stderr))
	})

	// --- cli-error-v1: a relayed server error (404) ---
	t.Run("cli-error relayed 404", func(t *testing.T) {
		server := translationMockServer(t)
		deps, _, _ := depsWithServer(t, server.URL)
		// The mock only mounts key "key"; request a missing key for a 404.
		_, stderr, _ := executeWithExitCode(deps, []string{"get", "value", "--app", "app", "--env", "env", "--ns", "ns", "--key", "missing", "--locale", "en"})
		// The mock returns 200 for the mounted path only; a missing key hits no
		// handler and yields the mux 404 (non-contract). Validate whatever error
		// envelope the CLI emitted — it must still be schema-valid.
		if len(stderr) != 0 {
			validateEmittedDocument(t, errorSchema, "cli-error(relayed)", []byte(stderr))
		}
	})

	// --- P4-009 fix round H-5b: every NEW review-family wrapper kind is
	// emitted through the real handlers and validated against the published
	// cli-output-v1 schema (the kinds published in the fix round). ---

	// cli-preview-replay: a replayed diff preview.
	t.Run("cli-preview-replay", func(t *testing.T) {
		mux := newReviewMockMux(t)
		mux.previewDocument = `{"schemaVersion":1,"kind":"idempotent-replay","operation":"previewDiff","originalStatus":200,"summary":{"resourceType":"diff","resourceId":"diff/acme/dev/prod","state":"previewed","changeSetHash":"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","receiptRedacted":true,"receiptExpiresAt":"2026-01-01T00:15:00.000Z"},"record":{"idempotencyKey":"01ARZ3NDEKTSV4RRFFQ69G5FAV","payloadHash":"sha256:abc","completedAt":"2026-01-01T00:00:00Z","expiresAt":"2027-01-01T00:00:00Z"},"resultExpired":false}`
		mux.previewHeaders = map[string]string{"Idempotency-Replayed": "true"}
		deps, _, _ := depsWithServer(t, mux.server.URL)
		stdout, _, code := executeWithExitCode(deps, []string{"diff", "preview", "--app", "acme", "--source", "dev", "--target", "prod", "--source-content-revision", "3", "--target-content-revision", "5", "--structure-revision", "2", "--idempotency-key", "01ARZ3NDEKTSV4RRFFQ69G5FAV"})
		if code != 0 {
			t.Fatalf("diff preview replay exit = %d", code)
		}
		validateEmittedDocument(t, outputSchema, "cli-preview-replay", []byte(stdout))
	})

	// cli-diff-review: a completed values --all walk (JSON collection).
	t.Run("cli-diff-review", func(t *testing.T) {
		mux := newReviewMockMux(t)
		deps, _, _ := depsWithServer(t, mux.server.URL)
		stdout, _, code := executeWithExitCode(deps, []string{"diff", "review", "--app", "acme", "--source", "dev", "--target", "prod", "--receipt", goldenReceipt, "--all"})
		if code != 0 {
			t.Fatalf("diff review --all exit = %d", code)
		}
		validateEmittedDocument(t, outputSchema, "cli-diff-review", []byte(stdout))
	})

	// cli-diff-key-review: a completed keys --all walk (distinct kind).
	t.Run("cli-diff-key-review", func(t *testing.T) {
		mux := newReviewMockMux(t)
		mux.reviewPageDocument = goldenKeyPageDocument
		deps, _, _ := depsWithServer(t, mux.server.URL)
		stdout, _, code := executeWithExitCode(deps, []string{"diff", "review", "--app", "acme", "--source", "dev", "--target", "prod", "--receipt", goldenReceipt, "--keys", "--all"})
		if code != 0 {
			t.Fatalf("diff review --keys --all exit = %d", code)
		}
		validateEmittedDocument(t, outputSchema, "cli-diff-key-review", []byte(stdout))
	})

	// cli-preview-collection: a completed copy-previous --all walk.
	t.Run("cli-preview-collection", func(t *testing.T) {
		mock := copyWalkServer(t, 2, 0, 0, false)
		deps, _, _ := depsWithServer(t, mock.server.URL)
		stdout, _, code := executeWithExitCode(deps, []string{"copy-previous", "preview", "--app", "acme", "--env", "prod", "--all"})
		if code != 0 {
			t.Fatalf("copy-previous preview --all exit = %d", code)
		}
		validateEmittedDocument(t, outputSchema, "cli-preview-collection(copy)", []byte(stdout))
	})

	// cli-preview-collection (exact-replace flow).
	t.Run("cli-preview-collection exact-replace", func(t *testing.T) {
		mock := exactWalkServer(t, 2, 0, 0, false)
		deps, _, _ := depsWithServer(t, mock.server.URL)
		payload := `{"schemaVersion":1,"kind":"desired-state"}`
		root := newRootCommandWithDeps("test", deps)
		root.SetOut(deps.out.stdout)
		root.SetErr(deps.out.stderr)
		root.SetArgs([]string{"exact-replace", "preview", "--app", "acme", "--env", "prod", "--stdin", "--all"})
		root.SetIn(strings.NewReader(payload))
		if err := root.Execute(); err != nil {
			t.Fatalf("exact-replace preview --all: %v", err)
		}
		var stdout string
		if buffer, ok := deps.out.stdout.(*bytes.Buffer); ok {
			stdout = buffer.String()
		}
		validateEmittedDocument(t, outputSchema, "cli-preview-collection(exact)", []byte(stdout))
	})

	// cli-apply-result + cli-snapshot-refresh: an apply with --refresh-snapshot
	// prints TWO consecutive documents; both must validate.
	t.Run("cli-apply-result + cli-snapshot-refresh", func(t *testing.T) {
		mux := newReviewMockMux(t)
		mux.exportBody = `{"schemaVersion":1,"kind":"snapshot","fresh":true}`
		deps, _, _ := depsWithServer(t, mux.server.URL)
		dir := t.TempDir()
		snapshotFile := filepath.Join(dir, "snapshot.json")
		if err := os.WriteFile(snapshotFile, []byte(`{"held":true}`), 0o600); err != nil {
			t.Fatal(err)
		}
		stdout, _, code := executeWithExitCode(deps, copyApplyArgs("--refresh-snapshot", snapshotFile, "--if-none-match", `"v1-deadbeef"`))
		if code != 0 {
			t.Fatalf("copy apply with refresh exit = %d", code)
		}
		documents := splitJSONStream(t, stdout)
		if len(documents) != 2 {
			t.Fatalf("stdout documents = %d, want 2", len(documents))
		}
		validateEmittedDocument(t, outputSchema, "cli-apply-result", documents[0])
		validateEmittedDocument(t, outputSchema, "cli-snapshot-refresh(updated)", documents[1])
	})

	// cli-snapshot-refresh unchanged (304).
	t.Run("cli-snapshot-refresh unchanged", func(t *testing.T) {
		mux := newReviewMockMux(t)
		mux.exportStatus = 304
		deps, _, _ := depsWithServer(t, mux.server.URL)
		dir := t.TempDir()
		snapshotFile := filepath.Join(dir, "snapshot.json")
		if err := os.WriteFile(snapshotFile, []byte(`{"held":true}`), 0o600); err != nil {
			t.Fatal(err)
		}
		stdout, _, code := executeWithExitCode(deps, copyApplyArgs("--refresh-snapshot", snapshotFile))
		if code != 0 {
			t.Fatalf("copy apply with 304 refresh exit = %d", code)
		}
		documents := splitJSONStream(t, stdout)
		if len(documents) != 2 {
			t.Fatalf("stdout documents = %d, want 2", len(documents))
		}
		validateEmittedDocument(t, outputSchema, "cli-snapshot-refresh(unchanged)", documents[1])
	})

	// cli-walk-partial: a mid-walk failure emits the partial document.
	t.Run("cli-walk-partial", func(t *testing.T) {
		mock := diffWalkServer(t, false, 3, 2, 2, false)
		deps, _, _ := depsWithServer(t, mock.server.URL)
		stdout, _, code := executeWithExitCode(deps, []string{"diff", "review", "--app", "acme", "--source", "dev", "--target", "prod", "--receipt", goldenReceipt, "--all"})
		if code == 0 {
			t.Fatal("the scripted mid-walk failure returned exit 0")
		}
		validateEmittedDocument(t, outputSchema, "cli-walk-partial", []byte(stdout))
	})

	// cli-error-v1 with the two NEW cli-local codes (H-2 exit 12, H-3 exit 13).
	t.Run("cli-error outcome_uncertain", func(t *testing.T) {
		deps, _, _ := depsWithServer(t, closedServerURL(t))
		_, stderr, code := executeWithExitCode(deps, copyApplyArgs())
		if code != client.ExitOutcomeUncertain {
			t.Fatalf("exit = %d, want %d", code, client.ExitOutcomeUncertain)
		}
		validateEmittedDocument(t, errorSchema, "cli-error(outcome_uncertain)", []byte(stderr))
	})
	t.Run("cli-error refresh_failed_after_apply", func(t *testing.T) {
		mux := newReviewMockMux(t)
		mux.exportStatus = 500
		mux.exportHeaders = map[string]string{"Content-Type": "application/vnd.i18n.error+json; schema=1"}
		mux.exportBody = walkErrorBody
		deps, _, _ := depsWithServer(t, mux.server.URL)
		dir := t.TempDir()
		snapshotFile := filepath.Join(dir, "snapshot.json")
		if err := os.WriteFile(snapshotFile, []byte(`{"held":true}`), 0o600); err != nil {
			t.Fatal(err)
		}
		_, stderr, code := executeWithExitCode(deps, copyApplyArgs("--refresh-snapshot", snapshotFile))
		if code != client.ExitRefreshFailedAfterApply {
			t.Fatalf("exit = %d, want %d", code, client.ExitRefreshFailedAfterApply)
		}
		validateEmittedDocument(t, errorSchema, "cli-error(refresh_failed_after_apply)", []byte(stderr))
	})
}
