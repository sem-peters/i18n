package httpadapter_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/benchmark/httpadapter"
	"github.com/sempeters/i18n/benchmark/runner"
)

func TestTargetStreamsHashAndRequiresIdentity(t *testing.T) {
	const payload = "{\"translations\":[]}"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Accept-Encoding"); got != "identity" {
			t.Errorf("Accept-Encoding = %q, want identity", got)
		}
		if got := r.Header.Get("Accept"); got != runner.CanonicalMediaType {
			t.Errorf("Accept = %q, want default %q", got, runner.CanonicalMediaType)
		}
		w.Header().Set("Content-Type", runner.CanonicalMediaType)
		_, _ = io.WriteString(w, payload)
	}))
	defer server.Close()

	timingCalled := false
	target := &httpadapter.Target{
		Client: server.Client(),
		Builder: requestBuilderFunc(func(ctx context.Context, request runner.Request) (*http.Request, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
			if err == nil {
				req.Header.Set("Accept-Encoding", "gzip")
			}
			return req, err
		}),
		Decoder: responseDecoderFunc(func(_ context.Context, request runner.Request, response *http.Response, body io.Reader) (runner.Result, error) {
			contents, err := io.ReadAll(body)
			if err != nil {
				return runner.Result{}, err
			}
			if string(contents) != payload {
				t.Errorf("decoder payload = %q", contents)
			}
			return runner.Result{Format: runner.FormatCanonicalJSON, ValueCount: request.ExpectedValueCount, AllPresentNonEmpty: true}, nil
		}),
		Timings: timingProviderFunc(func(_ context.Context, _ runner.Request, _ *http.Response) (runner.ServerTiming, error) {
			timingCalled = true
			now := time.Now()
			return runner.ServerTiming{Basis: runner.TimingSynthetic, HeadersParsedAt: now, FinalByteAt: now, Synthetic: true}, nil
		}),
	}
	result, err := target.Do(context.Background(), runner.Request{Operation: runner.OperationNamespaceRead, Format: runner.FormatCanonicalJSON, ContentEncoding: runner.EncodingIdentity, ExpectedValueCount: 0})
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	digest := sha256.Sum256([]byte(payload))
	if result.PayloadSHA256 != httpadapter.SHA256Prefix+hex.EncodeToString(digest[:]) || result.BytesReceived != int64(len(payload)) {
		t.Fatalf("stream evidence = %+v", result)
	}
	if result.ContentEncoding != runner.EncodingIdentity || result.StatusCode != http.StatusOK || !timingCalled {
		t.Fatalf("HTTP result = %+v, timingCalled=%t", result, timingCalled)
	}
	if result.ServerTiming.ValidForReference() {
		t.Fatal("synthetic timing became reference-acceptance evidence")
	}
}

func TestTargetPreservesCanonicalAcceptMediaTypeParameters(t *testing.T) {
	const accept = "application/vnd.i18n.canonical+json; schema=1; profile=\"https://example.test/cjson/v1\"; charset=utf-8"
	for _, operation := range []runner.Operation{runner.OperationNamespaceRead, runner.OperationFullEnvironmentRead} {
		t.Run(string(operation), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.Header.Get("Accept"); got != accept {
					t.Errorf("Accept = %q, want byte-for-byte value %q", got, accept)
				}
				if got := r.Header.Get("Accept-Encoding"); got != runner.EncodingIdentity {
					t.Errorf("Accept-Encoding = %q, want %q", got, runner.EncodingIdentity)
				}
				w.Header().Set("Content-Type", runner.CanonicalMediaType)
				_, _ = io.WriteString(w, "{}")
			}))
			defer server.Close()

			target := &httpadapter.Target{
				Client: server.Client(),
				Builder: requestBuilderFunc(func(ctx context.Context, _ runner.Request) (*http.Request, error) {
					req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
					if err == nil {
						req.Header.Set("Accept", accept)
						req.Header.Set("Accept-Encoding", "gzip")
					}
					return req, err
				}),
				Decoder: responseDecoderFunc(func(_ context.Context, _ runner.Request, _ *http.Response, body io.Reader) (runner.Result, error) {
					_, err := io.Copy(io.Discard, body)
					return runner.Result{Format: runner.FormatCanonicalJSON}, err
				}),
			}
			result, err := target.Do(context.Background(), runner.Request{Operation: operation, Format: runner.FormatCanonicalJSON, ContentEncoding: runner.EncodingIdentity})
			if err != nil {
				t.Fatalf("Do: %v", err)
			}
			if result.StatusCode != http.StatusOK {
				t.Fatalf("StatusCode = %d, want %d", result.StatusCode, http.StatusOK)
			}
		})
	}
}

func TestTargetReportsMissingTimingProviderSeparately(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "{}")
	}))
	defer server.Close()
	target := &httpadapter.Target{
		Client: server.Client(),
		Builder: requestBuilderFunc(func(_ context.Context, _ runner.Request) (*http.Request, error) {
			return http.NewRequest(http.MethodGet, server.URL, nil)
		}),
		Decoder: responseDecoderFunc(func(_ context.Context, _ runner.Request, _ *http.Response, body io.Reader) (runner.Result, error) {
			_, err := io.Copy(io.Discard, body)
			return runner.Result{Format: runner.FormatCanonicalJSON}, err
		}),
	}
	result, err := target.Do(context.Background(), runner.Request{Operation: runner.OperationMetadataRead})
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	if result.TimingError == "" || result.ServerTiming != nil {
		t.Fatalf("missing timing provider was hidden: %+v", result)
	}
}

func TestTargetRejectsTransparentlyDecodedWireEvidence(t *testing.T) {
	decoderCalled := false
	target := &httpadapter.Target{
		Client: &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			if got := request.Header.Get("Accept-Encoding"); got != runner.EncodingIdentity {
				t.Errorf("Accept-Encoding = %q, want identity", got)
			}
			return &http.Response{
				StatusCode: http.StatusOK, Header: make(http.Header), Request: request,
				Body: io.NopCloser(strings.NewReader("decoded bytes")), Uncompressed: true,
			}, nil
		})},
		Builder: requestBuilderFunc(func(_ context.Context, _ runner.Request) (*http.Request, error) {
			return http.NewRequest(http.MethodGet, "http://example.test/metadata", nil)
		}),
		Decoder: responseDecoderFunc(func(_ context.Context, _ runner.Request, _ *http.Response, _ io.Reader) (runner.Result, error) {
			decoderCalled = true
			return runner.Result{}, nil
		}),
	}
	result, err := target.Do(context.Background(), runner.Request{Operation: runner.OperationMetadataRead})
	if err == nil || !strings.Contains(err.Error(), "transparently decompressed") {
		t.Fatalf("Do error = %v, want transparent-decompression rejection", err)
	}
	if decoderCalled {
		t.Fatal("decoder received bytes that were not exact-wire evidence")
	}
	if result.StatusCode != http.StatusOK {
		t.Fatalf("StatusCode = %d, want preserved HTTP status 200", result.StatusCode)
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

type requestBuilderFunc func(context.Context, runner.Request) (*http.Request, error)

func (f requestBuilderFunc) BuildHTTPRequest(ctx context.Context, request runner.Request) (*http.Request, error) {
	return f(ctx, request)
}

type responseDecoderFunc func(context.Context, runner.Request, *http.Response, io.Reader) (runner.Result, error)

func (f responseDecoderFunc) DecodeResponse(ctx context.Context, request runner.Request, response *http.Response, body io.Reader) (runner.Result, error) {
	return f(ctx, request, response, body)
}

type timingProviderFunc func(context.Context, runner.Request, *http.Response) (runner.ServerTiming, error)

func (f timingProviderFunc) ServerTiming(ctx context.Context, request runner.Request, response *http.Response) (runner.ServerTiming, error) {
	return f(ctx, request, response)
}
