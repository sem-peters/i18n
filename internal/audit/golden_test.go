package audit

import (
	"testing"
	"time"
)

// Golden pins for the ADR-0014 canonical HMAC input and event HMAC, captured
// from the P1-005 encoder before the round-1 PERF-m2 optimizations (ASCII key
// fast path, direct map[string]string encoding, strconv.Itoa). The stored
// hash chain authenticates these exact bytes: any byte-level drift in the
// canonical encoder would silently invalidate every existing chain, so these
// pins must never change without a schema-version bump and a migration story.
//
// Round-1 review note: no golden pin existed before P2-012 round 2; the
// existing tests recompute rather than pin, so an encoder regression could
// have passed unnoticed. These pins close that gap.

func TestCanonicalHMACInputGolden(t *testing.T) {
	revision := int64(7)
	event := Event{
		OccurredAt:      time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC),
		ActorType:       ActorTypeUser,
		ActorID:         "user-1",
		ScopeType:       ScopeTypeApplication,
		ScopeID:         "acme",
		Action:          "translation.value.written",
		RequestID:       "req-1",
		CorrelationID:   "corr-1",
		IdempotencyKey:  "01ARZ3NDEKTSV4RRFFQ69G5FAV",
		ContentRevision: &revision,
		ChangeCounts: map[string]string{
			"environment": "dev",
			"key":         "home.title",
			"locale":      "en",
			"namespace":   "app",
			"version":     "1",
		},
	}
	chain := chainFields{
		Sequence:          42,
		PreviousEventHash: genesisPreviousHash(),
		KeyID:             genesisKeyID,
		Kind:              Kind,
		SchemaVersion:     SchemaVersion,
	}
	canonical, err := event.canonicalHMACInput(chain)
	if err != nil {
		t.Fatalf("canonicalHMACInput: %v", err)
	}
	const wantCanonical = `{"action":"translation.value.written","actorId":"user-1","actorType":"user","changeCounts":{"environment":"dev","key":"home.title","locale":"en","namespace":"app","version":"1"},"contentRevision":"7","correlationId":"corr-1","idempotencyKey":"01ARZ3NDEKTSV4RRFFQ69G5FAV","keyId":"01ARZ3NDEKTSV4RRFFQ69G5FAV","kind":"audit-event","occurredAt":"2026-01-02T03:04:05Z","previousEventHash":"hmac-sha256:0000000000000000000000000000000000000000000000000000000000000000","requestId":"req-1","schemaVersion":1,"scopeId":"acme","scopeType":"application","sequence":"42","structureRevision":null}`
	if string(canonical) != wantCanonical {
		t.Errorf("canonical input drifted:\n got: %s\nwant: %s", string(canonical), wantCanonical)
	}
	hmacValue, err := computeEventHMAC(testKeyMaterial, chain.PreviousEventHash, canonical)
	if err != nil {
		t.Fatalf("computeEventHMAC: %v", err)
	}
	const wantHMAC = "hmac-sha256:1727952ef6c4f73342e077e5c59a83e7bafa7286994efd2280ef4b7bc682531e"
	if hmacValue != wantHMAC {
		t.Errorf("event HMAC drifted: got %q, want %q", hmacValue, wantHMAC)
	}
	changeCounts, err := event.canonicalChangeCounts()
	if err != nil {
		t.Fatalf("canonicalChangeCounts: %v", err)
	}
	const wantChangeCounts = `{"environment":"dev","key":"home.title","locale":"en","namespace":"app","version":"1"}`
	if changeCounts != wantChangeCounts {
		t.Errorf("change_counts drifted: got %q, want %q", changeCounts, wantChangeCounts)
	}
}

// TestCanonicalHMACInputGoldenMinimal pins the null-field and empty-map
// canonical forms (instance scope, no optional columns).
func TestCanonicalHMACInputGoldenMinimal(t *testing.T) {
	event := Event{
		OccurredAt: time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC),
		ActorType:  ActorTypeSystem,
		ActorID:    "identity",
		ScopeType:  ScopeTypeInstance,
		Action:     "identity.login.succeeded",
	}
	chain := chainFields{Sequence: 1, PreviousEventHash: genesisPreviousHash(), KeyID: genesisKeyID, Kind: Kind, SchemaVersion: SchemaVersion}
	canonical, err := event.canonicalHMACInput(chain)
	if err != nil {
		t.Fatalf("canonicalHMACInput: %v", err)
	}
	const wantCanonical = `{"action":"identity.login.succeeded","actorId":"identity","actorType":"system","changeCounts":{},"contentRevision":null,"correlationId":null,"idempotencyKey":null,"keyId":"01ARZ3NDEKTSV4RRFFQ69G5FAV","kind":"audit-event","occurredAt":"2026-01-02T03:04:05Z","previousEventHash":"hmac-sha256:0000000000000000000000000000000000000000000000000000000000000000","requestId":null,"schemaVersion":1,"scopeId":null,"scopeType":"instance","sequence":"1","structureRevision":null}`
	if string(canonical) != wantCanonical {
		t.Errorf("canonical input drifted:\n got: %s\nwant: %s", string(canonical), wantCanonical)
	}
	hmacValue, err := computeEventHMAC(testKeyMaterial, chain.PreviousEventHash, canonical)
	if err != nil {
		t.Fatalf("computeEventHMAC: %v", err)
	}
	const wantHMAC = "hmac-sha256:25dc598fe757efe2f616c026bfde13cc6c5e5b6afcc30f241f233a11772dabaa"
	if hmacValue != wantHMAC {
		t.Errorf("event HMAC drifted: got %q, want %q", hmacValue, wantHMAC)
	}
}

// TestMarshalCanonicalGoldenOrdering pins the RFC 8785 UTF-16 code-unit key
// ordering for non-ASCII names (the ASCII fast path must not change this
// path) and the map[string]string encoding form.
func TestMarshalCanonicalGoldenOrdering(t *testing.T) {
	raw, err := marshalCanonical(map[string]any{"é": "1", "z": "2", "a": "3", "€": "4"})
	if err != nil {
		t.Fatalf("marshalCanonical non-ascii: %v", err)
	}
	const wantNonASCII = `{"a":"3","z":"2","é":"1","€":"4"}`
	if string(raw) != wantNonASCII {
		t.Errorf("non-ASCII ordering drifted: got %q, want %q", string(raw), wantNonASCII)
	}
	rawStr, err := marshalCanonical(map[string]string{"b": "2", "a": "1"})
	if err != nil {
		t.Fatalf("marshalCanonical string map: %v", err)
	}
	const wantStringMap = `{"a":"1","b":"2"}`
	if string(rawStr) != wantStringMap {
		t.Errorf("string-map encoding drifted: got %q, want %q", string(rawStr), wantStringMap)
	}
}
