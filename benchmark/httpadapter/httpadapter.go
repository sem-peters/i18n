// Package httpadapter connects benchmark runners to a product HTTP API without
// prescribing unavailable route or canonical-schema details.
package httpadapter

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/sempeters/i18n/benchmark/runner"
)

// RequestBuilder creates the product-specific HTTP request, including
// authentication and a valid idempotency key for writes.
type RequestBuilder interface {
	BuildHTTPRequest(context.Context, runner.Request) (*http.Request, error)
}

// ResponseDecoder consumes the complete response stream and attests canonical
// format, value count, and all-present/non-empty state. The adapter separately
// hashes and counts the exact response bytes.
type ResponseDecoder interface {
	DecodeResponse(context.Context, runner.Request, *http.Response, io.Reader) (runner.Result, error)
}

// TimingProvider obtains server instrumentation correlated with this request.
// Client response headers or client timestamps are not sufficient evidence.
type TimingProvider interface {
	ServerTiming(context.Context, runner.Request, *http.Response) (runner.ServerTiming, error)
}

// Target is a streaming HTTP Target implementation.
type Target struct {
	Client        *http.Client
	Builder       RequestBuilder
	Decoder       ResponseDecoder
	Timings       TimingProvider
	TimingTimeout time.Duration
	Identity      runner.Identity

	// RequirePrefixedSHA256 rejects bare read expectations instead of using the
	// temporary runner-compatible bare-result bridge. The zero value retains
	// compatibility with the current runner/dataset factory. Product
	// integrations should enable this after those owners migrate both sides of
	// their comparison to NormalizeRequest's prefixed representation.
	RequirePrefixedSHA256 bool
}

// BenchmarkIdentity implements runner.IdentityProvider.
func (t *Target) BenchmarkIdentity(context.Context) (runner.Identity, error) {
	return t.Identity, nil
}

// Do executes one request. Every operation sends Accept-Encoding: identity.
// Canonical reads default to the JSON or NDJSON product media type selected by
// the request format, while a valid builder-supplied Accept is preserved
// byte-for-byte. Exact response bytes are streamed through SHA-256 once.
//
// The current runner compares expected and actual hash strings literally. For
// read compatibility, a validated bare expectation produces the actual digest
// in bare form and a prefixed expectation produces it in prefixed form; an empty
// expectation defaults to prefixed form. The Evidence map always carries the
// canonical prefixed representation hash for successful canonical reads. This
// bridge does not echo the expectation and is not the final product encoding.
//
// Canonical NDJSON payload hashes are length-prefixed record hashes supplied
// through PayloadEvidenceDecoder; the exact representation hash remains
// separate. Partial and conditional canonical responses are rejected because
// cached representation and revision state are runner-owned. Server-timing
// lookup failure remains separate from operation failure.
func (t *Target) Do(ctx context.Context, request runner.Request) (ret runner.Result, retErr error) {
	if t.Builder == nil || t.Decoder == nil {
		return runner.Result{}, errors.New("HTTP request builder and response decoder are required")
	}
	normalizedRequest, form, err := normalizeTargetRequest(request, t.RequirePrefixedSHA256)
	if err != nil {
		return runner.Result{}, err
	}
	contract, err := contractForRequest(normalizedRequest)
	if err != nil {
		return runner.Result{}, err
	}
	if err := validateRequestContract(normalizedRequest, contract); err != nil {
		return runner.Result{}, err
	}
	httpRequest, err := t.Builder.BuildHTTPRequest(ctx, normalizedRequest)
	if err != nil {
		return runner.Result{}, fmt.Errorf("build HTTP request: %w", err)
	}
	if httpRequest == nil {
		return runner.Result{}, errors.New("build HTTP request: builder returned a nil request")
	}
	// Explicit identity prevents net/http from transparently decoding a response
	// and presenting decoded bytes as exact-wire benchmark evidence.
	httpRequest.Header.Set("Accept-Encoding", runner.EncodingIdentity)
	if isReadOperation(normalizedRequest.Operation) {
		if err := validateAcceptHeader(httpRequest.Header, contract); err != nil {
			return runner.Result{}, err
		}
		if !headerPresent(httpRequest.Header, "Accept") {
			httpRequest.Header.Set("Accept", contract.accept)
		}
	}
	client := t.Client
	if client == nil {
		client = http.DefaultClient
	}
	response, err := client.Do(httpRequest)
	if err != nil {
		return runner.Result{}, err
	}
	if response.Uncompressed {
		return runner.Result{StatusCode: response.StatusCode}, errors.New("HTTP response was transparently decompressed; exact-wire evidence is unavailable")
	}
	if response.Body == nil {
		return runner.Result{StatusCode: response.StatusCode}, errors.New("HTTP response has a nil body")
	}
	defer func() { retErr = errors.Join(retErr, response.Body.Close()) }()

	hash := sha256.New()
	counter := &countingReader{r: io.TeeReader(response.Body, hash)}
	var result runner.Result
	var decodeErr error
	var payloadEvidence PayloadEvidence
	evidenceDecoder, hasPayloadEvidence := t.Decoder.(PayloadEvidenceDecoder)
	if hasPayloadEvidence {
		result, payloadEvidence, decodeErr = evidenceDecoder.DecodeResponseWithPayloadEvidence(ctx, normalizedRequest, response, counter)
	} else {
		result, decodeErr = t.Decoder.DecodeResponse(ctx, normalizedRequest, response, counter)
	}
	_, drainErr := io.Copy(io.Discard, counter)
	result.StatusCode = response.StatusCode
	result.BytesReceived = counter.n
	result.ContentEncoding = responseContentEncoding(response.Header)
	// Never retain a decoder's self-attested payload hash. The generic transport
	// computes representation evidence itself and only accepts the explicitly
	// separate payload domain below.
	result.PayloadSHA256 = ""
	representationSHA256 := prefixDigest(hash.Sum(nil))
	responseContractErr := validateResponseContract(response, result, contract)
	contractErr := responseContractErr
	if contract.canonical && response.StatusCode == http.StatusOK {
		result.Evidence = cloneEvidence(result.Evidence)
		result.Evidence[EvidenceRepresentationSHA256] = representationSHA256
	}

	var payloadSHA256 string
	var payloadDomain PayloadHashDomain
	if !contract.canonical || responseContractErr == nil {
		var payloadErr error
		payloadSHA256, payloadDomain, payloadErr = payloadHashForResponse(contract, response.StatusCode, representationSHA256, payloadEvidence, hasPayloadEvidence)
		contractErr = errors.Join(contractErr, payloadErr)
	}
	if payloadSHA256 != "" {
		if contract.canonical {
			result.Evidence[EvidencePayloadSHA256] = payloadSHA256
			result.Evidence[EvidencePayloadHashDomain] = string(payloadDomain)
		}
		result.PayloadSHA256 = formatNormalizedDigest(payloadSHA256, form)
		if isReadOperation(normalizedRequest.Operation) && normalizedRequest.ExpectedPayloadSHA256 != "" &&
			response.StatusCode >= 200 && response.StatusCode < 300 && payloadSHA256 != normalizedRequest.ExpectedPayloadSHA256 {
			contractErr = errors.Join(contractErr, fmt.Errorf("httpadapter: response payload SHA-256 %q does not match expected %q", payloadSHA256, normalizedRequest.ExpectedPayloadSHA256))
		}
	}

	if t.Timings == nil {
		result.TimingError = "no server timing provider is configured"
	} else {
		timeout := t.TimingTimeout
		if timeout <= 0 {
			timeout = 5 * time.Second
		}
		timingCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
		timing, timingErr := t.Timings.ServerTiming(timingCtx, normalizedRequest, response)
		cancel()
		if timingErr != nil {
			result.TimingError = timingErr.Error()
		} else {
			result.ServerTiming = &timing
		}
	}
	return result, errors.Join(decodeErr, drainErr, contractErr)
}

func payloadHashForResponse(contract readContract, statusCode int, representationSHA256 string, supplied PayloadEvidence, hasSupplier bool) (string, PayloadHashDomain, error) {
	if !contract.canonical {
		// Non-product and non-read operations retain the legacy exact-response
		// field, but are not labeled as product CJSON payload evidence.
		return representationSHA256, "", nil
	}
	if statusCode != http.StatusOK {
		return "", "", nil
	}
	switch contract.format {
	case runner.FormatCanonicalJSON:
		domain := PayloadHashDomainJSONExactBytes
		if hasSupplier && (supplied.Domain != "" || supplied.PayloadSHA256 != "") {
			if supplied.Domain != domain {
				return representationSHA256, domain, fmt.Errorf("httpadapter: JSON payload evidence domain = %q, want %q", supplied.Domain, domain)
			}
			normalized, err := NormalizeSHA256(supplied.PayloadSHA256)
			if err != nil {
				return representationSHA256, domain, fmt.Errorf("decoder JSON payload SHA-256: %w", err)
			}
			if normalized != representationSHA256 {
				return representationSHA256, domain, errors.New("httpadapter: decoder JSON payload hash differs from exact response bytes")
			}
		}
		return representationSHA256, domain, nil
	case FormatCanonicalNDJSON:
		domain := PayloadHashDomainNDJSONLengthPrefixed
		if !hasSupplier || supplied.Domain != domain || supplied.PayloadSHA256 == "" {
			return "", "", errors.New("httpadapter: canonical NDJSON requires PayloadEvidenceDecoder with the length-prefixed payload domain; representation hash is not a payload hash")
		}
		normalized, err := NormalizeSHA256(supplied.PayloadSHA256)
		if err != nil {
			return "", "", fmt.Errorf("decoder NDJSON payload SHA-256: %w", err)
		}
		return normalized, domain, nil
	default:
		return "", "", fmt.Errorf("httpadapter: no payload hash domain for canonical format %q", contract.format)
	}
}

type countingReader struct {
	r io.Reader
	n int64
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	r.n += int64(n)
	return n, err
}
