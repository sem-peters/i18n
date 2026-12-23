package httpadapter_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sempeters/i18n/benchmark/httpadapter"
	"github.com/sempeters/i18n/benchmark/runner"
)

const (
	jsonFixtureRepresentationSHA256   = "sha256:ce0bd4387b162edbd4b4e3424451ca47eeb28ba9ae396437dc78e1d1fc482e1f"
	ndjsonFixtureRepresentationSHA256 = "sha256:b3830c7d585fbd8830bf724b4a4002238e106e9b0c1616ef17e742e3421e69f0"
	ndjsonFixturePayloadSHA256        = "sha256:7d18a6e9e8a9eccfb903b1539e921466aa348185ffddfacb9a1c19d4c7829e72"
)

type runtimeExchange struct {
	builderCalls   int
	transportCalls int
	builderRequest runner.Request
	decoderRequest runner.Request
	httpRequest    *http.Request
}

type runtimeResponse struct {
	status          int
	body            []byte
	contentType     string
	contentEncoding string
}

func newRuntimeTarget(response runtimeResponse, decoderFormat, accept string, decoder httpadapter.ResponseDecoder, exchange *runtimeExchange) *httpadapter.Target {
	if response.status == 0 {
		response.status = http.StatusOK
	}
	if decoder == nil {
		decoder = responseDecoderFunc(func(_ context.Context, request runner.Request, _ *http.Response, body io.Reader) (runner.Result, error) {
			exchange.decoderRequest = request
			_, err := io.Copy(io.Discard, body)
			return runner.Result{Format: decoderFormat}, err
		})
	}
	return &httpadapter.Target{
		Client: &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			exchange.transportCalls++
			exchange.httpRequest = request
			header := make(http.Header)
			if response.contentType != "" {
				header.Set("Content-Type", response.contentType)
			}
			if response.contentEncoding != "" {
				header.Set("Content-Encoding", response.contentEncoding)
			}
			return &http.Response{
				StatusCode: response.status,
				Header:     header,
				Request:    request,
				Body:       io.NopCloser(bytes.NewReader(response.body)),
			}, nil
		})},
		Builder: requestBuilderFunc(func(ctx context.Context, request runner.Request) (*http.Request, error) {
			exchange.builderCalls++
			exchange.builderRequest = request
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://example.test/read", nil)
			if err == nil && accept != "" {
				req.Header.Set("Accept", accept)
			}
			return req, err
		}),
		Decoder: decoder,
	}
}

func canonicalRequest(format, expectedHash string) runner.Request {
	return runner.Request{
		Operation:             runner.OperationNamespaceRead,
		Format:                format,
		ContentEncoding:       runner.EncodingIdentity,
		ExpectedPayloadSHA256: expectedHash,
	}
}

func fixtureBytes(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "contract", "fixtures", "canonical", name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func bareDigest(raw []byte) string {
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

// ndjsonPayloadDigest is an independent test implementation of the contract's
// uint32-be(length)||record algorithm. It deliberately does not call adapter or
// canonical production helpers.
func ndjsonPayloadDigest(raw []byte) (string, error) {
	if len(raw) == 0 {
		return "", errors.New("empty NDJSON test input")
	}
	hash := sha256.New()
	for len(raw) != 0 {
		lineEnd := bytes.IndexByte(raw, '\n')
		if lineEnd < 0 {
			return "", errors.New("NDJSON test input missing final LF")
		}
		record := raw[:lineEnd]
		if uint64(len(record)) > uint64(^uint32(0)) {
			return "", errors.New("NDJSON test record exceeds uint32")
		}
		var length [4]byte
		binary.BigEndian.PutUint32(length[:], uint32(len(record)))
		_, _ = hash.Write(length[:])
		_, _ = hash.Write(record)
		raw = raw[lineEnd+1:]
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

type payloadEvidenceDecoderFunc func(context.Context, runner.Request, *http.Response, io.Reader) (runner.Result, httpadapter.PayloadEvidence, error)

func (f payloadEvidenceDecoderFunc) DecodeResponse(ctx context.Context, request runner.Request, response *http.Response, body io.Reader) (runner.Result, error) {
	result, _, err := f(ctx, request, response, body)
	return result, err
}

func (f payloadEvidenceDecoderFunc) DecodeResponseWithPayloadEvidence(ctx context.Context, request runner.Request, response *http.Response, body io.Reader) (runner.Result, httpadapter.PayloadEvidence, error) {
	return f(ctx, request, response, body)
}

func newNDJSONDecoder(exchange *runtimeExchange) httpadapter.ResponseDecoder {
	return payloadEvidenceDecoderFunc(func(_ context.Context, request runner.Request, _ *http.Response, body io.Reader) (runner.Result, httpadapter.PayloadEvidence, error) {
		exchange.decoderRequest = request
		contents, err := io.ReadAll(body)
		if err != nil {
			return runner.Result{}, httpadapter.PayloadEvidence{}, err
		}
		payloadHash, err := ndjsonPayloadDigest(contents)
		if err != nil {
			return runner.Result{}, httpadapter.PayloadEvidence{}, err
		}
		return runner.Result{Format: httpadapter.FormatCanonicalNDJSON}, httpadapter.PayloadEvidence{
			PayloadSHA256: payloadHash,
			Domain:        httpadapter.PayloadHashDomainNDJSONLengthPrefixed,
		}, nil
	})
}

func TestTargetRuntimeJSONFixtureHashFormsAndTamper(t *testing.T) {
	raw := fixtureBytes(t, "snapshot-missing-empty-v1.json")
	if got := httpadapter.SHA256Prefix + bareDigest(raw); got != jsonFixtureRepresentationSHA256 {
		t.Fatalf("independent fixture digest = %q, want pinned %q", got, jsonFixtureRepresentationSHA256)
	}
	bare := strings.TrimPrefix(jsonFixtureRepresentationSHA256, httpadapter.SHA256Prefix)
	for _, test := range []struct {
		name     string
		expected string
		want     string
	}{
		{name: "bare runner compatibility", expected: bare, want: bare},
		{name: "prefixed product form", expected: jsonFixtureRepresentationSHA256, want: jsonFixtureRepresentationSHA256},
		{name: "empty expectation defaults prefixed", expected: "", want: jsonFixtureRepresentationSHA256},
	} {
		t.Run(test.name, func(t *testing.T) {
			exchange := &runtimeExchange{}
			target := newRuntimeTarget(runtimeResponse{body: raw, contentType: runner.CanonicalMediaType}, runner.FormatCanonicalJSON, "", nil, exchange)
			request := canonicalRequest(runner.FormatCanonicalJSON, test.expected)
			result, err := target.Do(context.Background(), request)
			if err != nil {
				t.Fatalf("Do: %v", err)
			}
			if result.PayloadSHA256 != test.want {
				t.Fatalf("PayloadSHA256 = %q, want actual digest in %q form", result.PayloadSHA256, test.name)
			}
			if test.expected != "" && result.PayloadSHA256 != request.ExpectedPayloadSHA256 {
				t.Fatal("actual digest does not satisfy the current runner's literal comparison")
			}
			if result.Evidence[httpadapter.EvidenceRepresentationSHA256] != jsonFixtureRepresentationSHA256 ||
				result.Evidence[httpadapter.EvidencePayloadSHA256] != jsonFixtureRepresentationSHA256 ||
				result.Evidence[httpadapter.EvidencePayloadHashDomain] != string(httpadapter.PayloadHashDomainJSONExactBytes) {
				t.Fatalf("canonical evidence = %+v", result.Evidence)
			}
			wantNormalized := test.expected
			if wantNormalized != "" {
				wantNormalized = jsonFixtureRepresentationSHA256
			}
			if exchange.builderRequest.ExpectedPayloadSHA256 != wantNormalized || exchange.decoderRequest.ExpectedPayloadSHA256 != wantNormalized {
				t.Fatalf("normalized requests = builder %q decoder %q, want %q", exchange.builderRequest.ExpectedPayloadSHA256, exchange.decoderRequest.ExpectedPayloadSHA256, wantNormalized)
			}
			if exchange.httpRequest.Header.Get("Accept") != runner.CanonicalMediaType || exchange.httpRequest.Header.Get("Accept-Encoding") != runner.EncodingIdentity {
				t.Fatalf("request headers = %+v", exchange.httpRequest.Header)
			}
			if strings.Contains(result.PayloadSHA256, "sha256:sha256:") {
				t.Fatalf("double-prefixed result %q", result.PayloadSHA256)
			}
		})
	}

	for _, form := range []string{"bare", "prefixed"} {
		t.Run("tamper "+form, func(t *testing.T) {
			tampered := append(append([]byte(nil), raw...), '\n')
			expected := jsonFixtureRepresentationSHA256
			if form == "bare" {
				expected = bare
			}
			exchange := &runtimeExchange{}
			target := newRuntimeTarget(runtimeResponse{body: tampered, contentType: runner.CanonicalMediaType}, runner.FormatCanonicalJSON, "", nil, exchange)
			result, err := target.Do(context.Background(), canonicalRequest(runner.FormatCanonicalJSON, expected))
			if err == nil || !strings.Contains(err.Error(), "does not match expected") {
				t.Fatalf("Do error = %v, want exact-byte tamper mismatch", err)
			}
			actual := httpadapter.SHA256Prefix + bareDigest(tampered)
			wantField := actual
			if form == "bare" {
				wantField = strings.TrimPrefix(actual, httpadapter.SHA256Prefix)
			}
			if result.PayloadSHA256 != wantField || result.PayloadSHA256 == expected {
				t.Fatalf("tamper result = %q, want independently computed actual %q", result.PayloadSHA256, wantField)
			}
			if result.Evidence[httpadapter.EvidenceRepresentationSHA256] != actual {
				t.Fatalf("tamper representation evidence = %q, want %q", result.Evidence[httpadapter.EvidenceRepresentationSHA256], actual)
			}
		})
	}
}

func TestTargetRuntimeRejectsMalformedExpectedHashesBeforeBuilder(t *testing.T) {
	valid := strings.TrimPrefix(jsonFixtureRepresentationSHA256, httpadapter.SHA256Prefix)
	for _, test := range []struct {
		name  string
		value string
	}{
		{name: "short", value: "abc"},
		{name: "bare uppercase", value: strings.ToUpper(valid)},
		{name: "prefixed uppercase digest", value: httpadapter.SHA256Prefix + strings.ToUpper(valid)},
		{name: "uppercase prefix", value: "SHA256:" + valid},
		{name: "double prefix", value: httpadapter.SHA256Prefix + httpadapter.SHA256Prefix + valid},
		{name: "whitespace", value: " " + valid},
		{name: "non hex", value: strings.Repeat("g", 64)},
	} {
		t.Run(test.name, func(t *testing.T) {
			exchange := &runtimeExchange{}
			target := newRuntimeTarget(runtimeResponse{body: []byte("{}"), contentType: runner.CanonicalMediaType}, runner.FormatCanonicalJSON, "", nil, exchange)
			_, err := target.Do(context.Background(), canonicalRequest(runner.FormatCanonicalJSON, test.value))
			if !errors.Is(err, httpadapter.ErrInvalidSHA256) {
				t.Fatalf("Do error = %v, want ErrInvalidSHA256", err)
			}
			if exchange.builderCalls != 0 || exchange.transportCalls != 0 {
				t.Fatalf("malformed hash reached builder/transport: %+v", exchange)
			}
		})
	}
}

func TestTargetRuntimeRequirePrefixedHashForm(t *testing.T) {
	exchange := &runtimeExchange{}
	target := newRuntimeTarget(runtimeResponse{body: []byte("{}"), contentType: runner.CanonicalMediaType}, runner.FormatCanonicalJSON, "", nil, exchange)
	target.RequirePrefixedSHA256 = true
	bare := strings.TrimPrefix(jsonFixtureRepresentationSHA256, httpadapter.SHA256Prefix)
	_, err := target.Do(context.Background(), canonicalRequest(runner.FormatCanonicalJSON, bare))
	if err == nil || !strings.Contains(err.Error(), "RequirePrefixedSHA256") {
		t.Fatalf("Do error = %v, want strict-prefix rejection", err)
	}
	if exchange.builderCalls != 0 {
		t.Fatal("strict-prefix rejection reached the builder")
	}
}

func TestTargetRuntimeCanonicalAcceptAndResponseMetadata(t *testing.T) {
	t.Run("wrong builder Accept", func(t *testing.T) {
		exchange := &runtimeExchange{}
		target := newRuntimeTarget(runtimeResponse{body: []byte("{}"), contentType: runner.CanonicalMediaType}, runner.FormatCanonicalJSON, "application/json", nil, exchange)
		_, err := target.Do(context.Background(), canonicalRequest(runner.FormatCanonicalJSON, ""))
		if err == nil || !strings.Contains(err.Error(), "Accept") {
			t.Fatalf("Do error = %v, want Accept rejection", err)
		}
		if exchange.transportCalls != 0 {
			t.Fatal("invalid Accept reached transport")
		}
	})

	for _, test := range []struct {
		name            string
		contentType     string
		contentEncoding string
		wantError       string
	}{
		{name: "missing response media type", wantError: "Content-Type"},
		{name: "wrong response media type", contentType: "application/json", wantError: "Content-Type"},
		{name: "wrong schema", contentType: "application/vnd.i18n.canonical+json; schema=2", wantError: "schema"},
		{name: "gzip response", contentType: runner.CanonicalMediaType, contentEncoding: "gzip", wantError: "encoding"},
	} {
		t.Run(test.name, func(t *testing.T) {
			exchange := &runtimeExchange{}
			target := newRuntimeTarget(runtimeResponse{body: []byte("{}"), contentType: test.contentType, contentEncoding: test.contentEncoding}, runner.FormatCanonicalJSON, "", nil, exchange)
			result, err := target.Do(context.Background(), canonicalRequest(runner.FormatCanonicalJSON, ""))
			if err == nil || !strings.Contains(err.Error(), test.wantError) {
				t.Fatalf("Do error = %v, want substring %q", err, test.wantError)
			}
			if result.PayloadSHA256 != "" || result.Evidence[httpadapter.EvidencePayloadSHA256] != "" {
				t.Fatalf("invalid canonical metadata produced payload attestation: %+v", result)
			}
		})
	}

	t.Run("identity is case insensitive", func(t *testing.T) {
		exchange := &runtimeExchange{}
		target := newRuntimeTarget(runtimeResponse{body: []byte("{}"), contentType: runner.CanonicalMediaType, contentEncoding: "Identity"}, runner.FormatCanonicalJSON, "", nil, exchange)
		result, err := target.Do(context.Background(), canonicalRequest(runner.FormatCanonicalJSON, ""))
		if err != nil || result.ContentEncoding != runner.EncodingIdentity {
			t.Fatalf("Do = %+v, %v; want normalized identity", result, err)
		}
	})

	t.Run("request gzip rejected before builder", func(t *testing.T) {
		exchange := &runtimeExchange{}
		target := newRuntimeTarget(runtimeResponse{body: []byte("{}"), contentType: runner.CanonicalMediaType}, runner.FormatCanonicalJSON, "", nil, exchange)
		request := canonicalRequest(runner.FormatCanonicalJSON, "")
		request.ContentEncoding = "gzip"
		_, err := target.Do(context.Background(), request)
		if err == nil || !strings.Contains(err.Error(), "request content encoding") || exchange.builderCalls != 0 {
			t.Fatalf("Do error = %v, builder calls = %d", err, exchange.builderCalls)
		}
	})
}

func TestTargetRuntimeNDJSONHashDomainsAndTamper(t *testing.T) {
	raw := fixtureBytes(t, "snapshot-missing-empty-v1.ndjson")
	payloadDigest, err := ndjsonPayloadDigest(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got := httpadapter.SHA256Prefix + bareDigest(raw); got != ndjsonFixtureRepresentationSHA256 {
		t.Fatalf("independent NDJSON representation digest = %q", got)
	}
	if got := httpadapter.SHA256Prefix + payloadDigest; got != ndjsonFixturePayloadSHA256 {
		t.Fatalf("independent NDJSON payload digest = %q, want %q", got, ndjsonFixturePayloadSHA256)
	}
	if ndjsonFixtureRepresentationSHA256 == ndjsonFixturePayloadSHA256 {
		t.Fatal("test pins do not distinguish representation and payload domains")
	}

	for _, form := range []string{"bare", "prefixed"} {
		t.Run(form, func(t *testing.T) {
			expected := ndjsonFixturePayloadSHA256
			wantField := ndjsonFixturePayloadSHA256
			if form == "bare" {
				expected = strings.TrimPrefix(expected, httpadapter.SHA256Prefix)
				wantField = expected
			}
			exchange := &runtimeExchange{}
			target := newRuntimeTarget(runtimeResponse{body: raw, contentType: httpadapter.CanonicalNDJSONMediaType}, httpadapter.FormatCanonicalNDJSON, "", newNDJSONDecoder(exchange), exchange)
			result, err := target.Do(context.Background(), canonicalRequest(httpadapter.FormatCanonicalNDJSON, expected))
			if err != nil {
				t.Fatalf("Do: %v", err)
			}
			if result.PayloadSHA256 != wantField || result.Evidence[httpadapter.EvidencePayloadSHA256] != ndjsonFixturePayloadSHA256 {
				t.Fatalf("NDJSON payload evidence = %+v", result)
			}
			if result.Evidence[httpadapter.EvidenceRepresentationSHA256] != ndjsonFixtureRepresentationSHA256 ||
				result.Evidence[httpadapter.EvidencePayloadHashDomain] != string(httpadapter.PayloadHashDomainNDJSONLengthPrefixed) {
				t.Fatalf("NDJSON representation/domain evidence = %+v", result.Evidence)
			}
			if exchange.httpRequest.Header.Get("Accept") != httpadapter.CanonicalNDJSONMediaType || exchange.httpRequest.Header.Get("Accept-Encoding") != runner.EncodingIdentity {
				t.Fatalf("NDJSON request headers = %+v", exchange.httpRequest.Header)
			}
		})
	}

	t.Run("tamper changes both actual domains", func(t *testing.T) {
		tampered := bytes.Replace(raw, []byte(`"Hello"`), []byte(`"Jello"`), 1)
		if bytes.Equal(tampered, raw) {
			t.Fatal("tamper fixture did not change bytes")
		}
		exchange := &runtimeExchange{}
		target := newRuntimeTarget(runtimeResponse{body: tampered, contentType: httpadapter.CanonicalNDJSONMediaType}, httpadapter.FormatCanonicalNDJSON, "", newNDJSONDecoder(exchange), exchange)
		result, err := target.Do(context.Background(), canonicalRequest(httpadapter.FormatCanonicalNDJSON, ndjsonFixturePayloadSHA256))
		if err == nil || !strings.Contains(err.Error(), "does not match expected") {
			t.Fatalf("Do error = %v, want NDJSON payload mismatch", err)
		}
		actualPayload, digestErr := ndjsonPayloadDigest(tampered)
		if digestErr != nil {
			t.Fatal(digestErr)
		}
		if result.PayloadSHA256 != httpadapter.SHA256Prefix+actualPayload || result.PayloadSHA256 == ndjsonFixturePayloadSHA256 {
			t.Fatalf("tamper payload = %q, want new actual payload", result.PayloadSHA256)
		}
		if result.Evidence[httpadapter.EvidenceRepresentationSHA256] != httpadapter.SHA256Prefix+bareDigest(tampered) {
			t.Fatalf("tamper representation = %+v", result.Evidence)
		}
	})

	t.Run("representation hash is not accepted as payload evidence", func(t *testing.T) {
		exchange := &runtimeExchange{}
		target := newRuntimeTarget(runtimeResponse{body: raw, contentType: httpadapter.CanonicalNDJSONMediaType}, httpadapter.FormatCanonicalNDJSON, "", nil, exchange)
		result, err := target.Do(context.Background(), canonicalRequest(httpadapter.FormatCanonicalNDJSON, ndjsonFixturePayloadSHA256))
		if err == nil || !strings.Contains(err.Error(), "length-prefixed payload domain") {
			t.Fatalf("Do error = %v, want missing payload-domain rejection", err)
		}
		if result.PayloadSHA256 != "" || result.Evidence[httpadapter.EvidencePayloadSHA256] != "" {
			t.Fatalf("representation hash was relabeled as payload: %+v", result)
		}
		if result.Evidence[httpadapter.EvidenceRepresentationSHA256] != ndjsonFixtureRepresentationSHA256 {
			t.Fatalf("exact representation evidence was lost: %+v", result.Evidence)
		}
	})
}

func TestTargetRuntimeRejectsPartialAndConditionalCanonicalReads(t *testing.T) {
	for _, status := range []int{http.StatusPartialContent, http.StatusNotModified} {
		t.Run(fmt.Sprintf("status %d", status), func(t *testing.T) {
			exchange := &runtimeExchange{}
			target := newRuntimeTarget(runtimeResponse{status: status, contentType: runner.CanonicalMediaType}, runner.FormatCanonicalJSON, "", nil, exchange)
			result, err := target.Do(context.Background(), canonicalRequest(runner.FormatCanonicalJSON, ""))
			if err == nil || !strings.Contains(err.Error(), "runner-owned") {
				t.Fatalf("Do error = %v, want explicit unsupported-state error", err)
			}
			if result.PayloadSHA256 != "" {
				t.Fatalf("partial/conditional response produced payload evidence: %+v", result)
			}
		})
	}
}

func TestNormalizeRequestPreservesWritePayloadDomain(t *testing.T) {
	payload := []byte(`{"value":"exact bytes"}`)
	request := runner.Request{
		Operation:             runner.OperationSingleValueWrite,
		Payload:               payload,
		ExpectedPayloadSHA256: strings.Repeat("a", 64),
		IdempotencyKey:        "write-idempotency-input",
	}
	normalized, err := httpadapter.NormalizeRequest(request)
	if err != nil {
		t.Fatal(err)
	}
	if normalized.ExpectedPayloadSHA256 != request.ExpectedPayloadSHA256 || normalized.IdempotencyKey != request.IdempotencyKey || !bytes.Equal(normalized.Payload, payload) {
		t.Fatalf("write/input domain changed: %+v", normalized)
	}
}

func TestTargetSyntheticIdentityRemainsNonAcceptance(t *testing.T) {
	target := &httpadapter.Target{Identity: runner.Identity{
		Backend:   "sqlite",
		Synthetic: true,
		Dataset: runner.DatasetIdentity{
			Schema:        "synthetic-test",
			Seed:          "synthetic-test",
			ContentSHA256: "synthetic-test",
		},
	}}
	identity, err := target.BenchmarkIdentity(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !identity.Synthetic {
		t.Fatal("synthetic identity was laundered")
	}
	if err := runner.ValidateReferenceIdentity(identity, nil); err == nil || !strings.Contains(err.Error(), "synthetic") {
		t.Fatalf("reference identity error = %v, want synthetic rejection", err)
	}
}
