package harness

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/sempeters/i18n/internal/testutil"
)

type canonicalHashVector struct {
	BodyFile            string                `json:"bodyFile"`
	BodyMediaType       string                `json:"bodyMediaType"`
	Envelope            canonicalEnvelopeJSON `json:"envelope"`
	ExpectedBodySHA256  string                `json:"expectedBodySha256"`
	ExpectedPayloadHash string                `json:"expectedPayloadHash"`
}

type canonicalEnvelopeJSON struct {
	Operation        string              `json:"operation"`
	ApplicationScope string              `json:"applicationScope"`
	Receipt          string              `json:"receipt"`
	Target           canonicalTargetJSON `json:"target"`
	Body             canonicalBodyJSON   `json:"body"`
}

type canonicalTargetJSON struct {
	Method string              `json:"method"`
	Route  string              `json:"route"`
	Path   map[string]string   `json:"path"`
	Query  map[string][]string `json:"query"`
}

type canonicalBodyJSON struct {
	MediaType     string `json:"mediaType"`
	SchemaVersion int    `json:"schemaVersion"`
	RecordCount   *int   `json:"recordCount"`
	PayloadSHA256 string `json:"payloadSha256"`
}

func TestCanonicalIdempotencyHashPinnedVectors_API_008(t *testing.T) {
	for _, name := range []string{"hash-json-v1.json", "hash-ndjson-v1.json"} {
		t.Run(name, func(t *testing.T) {
			vector, envelope := loadCanonicalHashVector(t, name)
			raw := readCanonicalFixture(t, filepath.Join("idempotency", vector.BodyFile))
			switch vector.BodyMediaType {
			case testutil.CanonicalJSONMediaType:
				hash, err := testutil.HashCanonicalJSONBody(raw)
				if err != nil || hash != vector.ExpectedBodySHA256 {
					t.Fatalf("JSON body hash = %q, %v; want %q", hash, err, vector.ExpectedBodySHA256)
				}
			case testutil.CanonicalNDJSONMediaType:
				hash, count, err := testutil.HashCanonicalNDJSONBody(raw)
				if err != nil || hash != vector.ExpectedBodySHA256 || envelope.Body.RecordCount == nil || count != *envelope.Body.RecordCount {
					t.Fatalf("NDJSON body hash/count = %q/%d, %v", hash, count, err)
				}
			default:
				t.Fatalf("unknown vector media type %q", vector.BodyMediaType)
			}
			hash, err := testutil.HashIdempotencyEnvelope(envelope)
			if err != nil || hash != vector.ExpectedPayloadHash {
				t.Fatalf("envelope hash = %q, %v; want %q", hash, err, vector.ExpectedPayloadHash)
			}
		})
	}
}

func TestCanonicalIdempotencyHashTargetFilterReceiptVectors_API_008(t *testing.T) {
	_, base := loadCanonicalHashVector(t, "hash-json-v1.json")
	tests := []struct {
		name   string
		mutate func(*testutil.IdempotencyEnvelope)
		want   string
	}{
		{name: "target", mutate: func(e *testutil.IdempotencyEnvelope) { e.Target.Path["environmentSlug"] = "other" }, want: "sha256:458645ad72692bb8098488a99bbc6025187b5cfee5ec4020d2a555ad83cc71bd"},
		{name: "filter", mutate: func(e *testutil.IdempotencyEnvelope) { e.Target.Query = map[string][]string{"locale": {"en"}} }, want: "sha256:be433dadc53d7ad6eb7eb7474ebb153af997b0afc891f1d26fdd6a2e819ca55c"},
		{name: "receipt", mutate: func(e *testutil.IdempotencyEnvelope) { e.Receipt = "r1_BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB" }, want: "sha256:5606ad5659c970f9fe9b2e7763a3a262f6ff58cfe8770728848fe420f783a712"},
		{name: "receipt_removed", mutate: func(e *testutil.IdempotencyEnvelope) { e.Receipt = "" }, want: "sha256:a2ed9b35e12624bf9daad189aa14d1fbe21b1964bb2bfcaacdff680b72459ae0"},
		{name: "sorted_duplicate_filters", mutate: func(e *testutil.IdempotencyEnvelope) {
			e.Target.Query = map[string][]string{"z": {"b", "a", "a"}, "a": {"2", "10"}}
		}, want: "sha256:8aa9511ebd9f6a003a7b748f6aa70c38f053e0198e7418ed159a3f5f3c8306ba"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			envelope := cloneCanonicalEnvelope(base)
			test.mutate(&envelope)
			hash, err := testutil.HashIdempotencyEnvelope(envelope)
			if err != nil || hash != test.want {
				t.Fatalf("hash = %q, %v; want %q", hash, err, test.want)
			}
		})
	}

	first := cloneCanonicalEnvelope(base)
	first.Target.Query = map[string][]string{"z": {"b", "a", "a"}, "a": {"2", "10"}}
	second := cloneCanonicalEnvelope(base)
	second.Target.Query = map[string][]string{"a": {"10", "2"}, "z": {"a", "b", "a"}}
	firstHash, err := testutil.HashIdempotencyEnvelope(first)
	if err != nil {
		t.Fatal(err)
	}
	secondHash, err := testutil.HashIdempotencyEnvelope(second)
	if err != nil || firstHash != secondHash {
		t.Fatalf("query ordering changed hash: %q != %q (%v)", firstHash, secondHash, err)
	}

	for _, invalid := range []string{"hash", "e954dbec7d5556dd77c806b9020037092510573b180f7f497767db16bcf76766", "sha256:E954DBEC7D5556DD77C806B9020037092510573B180F7F497767DB16BCF76766", "sha256:abc"} {
		if err := testutil.ValidateSHA256(invalid); !errors.Is(err, testutil.ErrInvalidPayloadHash) {
			t.Fatalf("strict hash accepted %q: %v", invalid, err)
		}
	}
}

func TestCanonicalJSONAndNDJSONRejectNoncanonicalInput_API_008(t *testing.T) {
	for _, raw := range []string{
		`{"a":1,"a":1}`,
		`{ "a":1}`,
		`{"a":1.0}`,
		`{"a":1e0}`,
		`{"a":-0}`,
		`{"a":9007199254740992}`,
	} {
		if _, err := testutil.ValidateCanonicalJSON([]byte(raw)); err == nil {
			t.Fatalf("noncanonical JSON accepted: %s", raw)
		}
	}
	for _, raw := range []string{"", "{}", "{}\n\n", "{}\r\n"} {
		if _, _, err := testutil.HashCanonicalNDJSONBody([]byte(raw)); err == nil {
			t.Fatalf("noncanonical NDJSON accepted: %q", raw)
		}
	}
}

func loadCanonicalHashVector(t *testing.T, name string) (canonicalHashVector, testutil.IdempotencyEnvelope) {
	t.Helper()
	raw := readCanonicalFixture(t, filepath.Join("idempotency", name))
	var vector canonicalHashVector
	if err := json.Unmarshal(raw, &vector); err != nil {
		t.Fatalf("decode %s: %v", name, err)
	}
	envelope := testutil.IdempotencyEnvelope{
		Operation: vector.Envelope.Operation, ApplicationScope: vector.Envelope.ApplicationScope, Receipt: vector.Envelope.Receipt,
		Target: testutil.IdempotencyTarget{
			Method: vector.Envelope.Target.Method, Route: vector.Envelope.Target.Route,
			Path: vector.Envelope.Target.Path, Query: vector.Envelope.Target.Query,
		},
		Body: testutil.IdempotencyBody{
			MediaType: vector.Envelope.Body.MediaType, SchemaVersion: vector.Envelope.Body.SchemaVersion,
			RecordCount: vector.Envelope.Body.RecordCount, PayloadSHA256: vector.Envelope.Body.PayloadSHA256,
		},
	}
	return vector, envelope
}

func readCanonicalFixture(t *testing.T, name string) []byte {
	t.Helper()
	path := filepath.Join("..", "..", "docs", "contract", "fixtures", name)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read contract fixture %s: %v", path, err)
	}
	return raw
}

func cloneCanonicalEnvelope(input testutil.IdempotencyEnvelope) testutil.IdempotencyEnvelope {
	output := input
	output.Target.Path = make(map[string]string, len(input.Target.Path))
	for key, value := range input.Target.Path {
		output.Target.Path[key] = value
	}
	output.Target.Query = make(map[string][]string, len(input.Target.Query))
	for key, values := range input.Target.Query {
		output.Target.Query[key] = append([]string(nil), values...)
	}
	if input.Body.RecordCount != nil {
		count := *input.Body.RecordCount
		output.Body.RecordCount = &count
	}
	return output
}
