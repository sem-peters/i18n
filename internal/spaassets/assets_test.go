package spaassets

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

const testIndex = "<!doctype html><html lang=\"en\"><body><div id=\"root\"></div></body></html>"

func testFiles() fstest.MapFS {
	return fstest.MapFS{
		"index.html":                 {Data: []byte(testIndex)},
		"assets/index-abcdefgh.js":   {Data: []byte("console.log('ok');")},
		"assets/site.css":            {Data: []byte("body { margin: 0; }")},
		"assets/placeholder.unknown": {Data: []byte("unknown")},
	}
}

func TestNewHandlerRequiresRegularIndex(t *testing.T) {
	if _, err := NewHandler(nil); err == nil {
		t.Fatal("NewHandler(nil) error = nil, want an error")
	}
	if _, err := NewHandler(fstest.MapFS{}); err == nil {
		t.Fatal("NewHandler without index error = nil, want an error")
	}
	if _, err := NewHandler(fstest.MapFS{"index.html": {Mode: fs.ModeDir}}); err == nil {
		t.Fatal("NewHandler with directory index error = nil, want an error")
	}
}

func TestServesFilesWithExplicitTypesAndCaching(t *testing.T) {
	handler, err := NewHandler(testFiles())
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	tests := []struct {
		name        string
		path        string
		contentType string
		cache       string
	}{
		{name: "entry", path: "/", contentType: "text/html; charset=utf-8", cache: "no-cache"},
		{name: "fingerprinted script", path: "/assets/index-abcdefgh.js", contentType: "text/javascript; charset=utf-8", cache: "public, max-age=31536000, immutable"},
		{name: "unfingerprinted style", path: "/assets/site.css", contentType: "text/css; charset=utf-8", cache: "no-cache"},
		{name: "unknown type", path: "/assets/placeholder.unknown", contentType: "application/octet-stream", cache: "no-cache"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, test.path, nil))
			if response.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body = %q", response.Code, response.Body.String())
			}
			if got := response.Header().Get("Content-Type"); got != test.contentType {
				t.Errorf("Content-Type = %q, want %q", got, test.contentType)
			}
			if got := response.Header().Get("Cache-Control"); got != test.cache {
				t.Errorf("Cache-Control = %q, want %q", got, test.cache)
			}
			if got := response.Header().Get("X-Content-Type-Options"); got != "nosniff" {
				t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
			}
			if got := response.Header().Get("Content-Security-Policy"); !strings.Contains(got, "default-src 'self'") {
				t.Errorf("Content-Security-Policy = %q", got)
			}
		})
	}
}

func TestClientRouteFallbackIsLimitedToSafePaths(t *testing.T) {
	handler, err := NewHandler(testFiles())
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	for _, requestPath := range []string{"/health", "/applications", "/applications/", "/not-a-route"} {
		t.Run("fallback "+requestPath, func(t *testing.T) {
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, requestPath, nil))
			if response.Code != http.StatusOK || response.Body.String() != testIndex {
				t.Fatalf("status = %d, body = %q; want embedded index", response.Code, response.Body.String())
			}
			if got := response.Header().Get("Cache-Control"); got != "no-cache" {
				t.Errorf("Cache-Control = %q, want no-cache", got)
			}
		})
	}
	for _, requestPath := range []string{"/assets/missing.js", "/missing.js", "/v1/applications", "/healthz", "/readyz", "/assets"} {
		t.Run("not found "+requestPath, func(t *testing.T) {
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, requestPath, nil))
			if response.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404; body = %q", response.Code, response.Body.String())
			}
			if strings.Contains(response.Body.String(), testIndex) {
				t.Fatal("non-client route received the HTML fallback")
			}
		})
	}
}

func TestRejectsTraversalAndUnsupportedMethods(t *testing.T) {
	handler, err := NewHandler(testFiles())
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	for _, requestPath := range []string{"/../index.html", "/../", "/assets/../index.html", "//example.test/"} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, requestPath, nil))
		if response.Code != http.StatusBadRequest {
			t.Errorf("GET %q status = %d, want 400", requestPath, response.Code)
		}
	}

	backslashRequest := httptest.NewRequest(http.MethodGet, "/", nil)
	backslashRequest.URL.Path = `/assets\index.js`
	backslashResponse := httptest.NewRecorder()
	handler.ServeHTTP(backslashResponse, backslashRequest)
	if backslashResponse.Code != http.StatusBadRequest {
		t.Errorf("GET path containing a backslash status = %d, want 400", backslashResponse.Code)
	}

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/", nil))
	if response.Code != http.StatusMethodNotAllowed || response.Header().Get("Allow") != "GET, HEAD" {
		t.Fatalf("POST status = %d, Allow = %q", response.Code, response.Header().Get("Allow"))
	}
}

func TestHeadHasHeadersWithoutBody(t *testing.T) {
	handler, err := NewHandler(testFiles())
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodHead, "/", nil))
	if response.Code != http.StatusOK || response.Body.Len() != 0 {
		t.Fatalf("HEAD status = %d, body length = %d", response.Code, response.Body.Len())
	}
	if got := response.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
		t.Errorf("Content-Type = %q", got)
	}
}
