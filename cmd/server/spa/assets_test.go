package spa

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestEmbeddedProductionShell(t *testing.T) {
	files, err := Files()
	if err != nil {
		t.Fatalf("Files: %v", err)
	}
	index, err := fs.ReadFile(files, "index.html")
	if err != nil {
		t.Fatalf("read embedded index.html: %v", err)
	}
	html := string(index)
	if !strings.Contains(html, `<div id="root"></div>`) || !strings.Contains(html, "/assets/") {
		t.Fatalf("embedded index is not a Vite SPA entry: %q", html)
	}
	if strings.Contains(html, "SPA placeholder") {
		t.Fatal("embedded production index still contains the explicit placeholder")
	}
	assets, err := fs.ReadDir(files, "assets")
	if err != nil {
		t.Fatalf("read embedded assets: %v", err)
	}
	var hasJavaScript bool
	for _, asset := range assets {
		if strings.HasSuffix(asset.Name(), ".js") {
			hasJavaScript = true
		}
	}
	if !hasJavaScript {
		t.Fatal("embedded assets contain no JavaScript entry")
	}
}

func TestEmbeddedHandlerServesClientRoutesOnReload(t *testing.T) {
	handler, err := NewHandler()
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	files, err := Files()
	if err != nil {
		t.Fatalf("Files: %v", err)
	}
	index, err := fs.ReadFile(files, "index.html")
	if err != nil {
		t.Fatalf("read index: %v", err)
	}
	for _, requestPath := range []string{"/", "/health", "/applications", "/not-a-route"} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, requestPath, nil))
		if response.Code != http.StatusOK || response.Body.String() != string(index) {
			t.Errorf("GET %q status = %d; want the embedded index", requestPath, response.Code)
		}
	}
}

// TestEmbeddedBundleContainsReviewWorkspace is the executing staleness pin
// (P4-008 fix-round coordinator ruling): cmd/server/spa/dist is a TRACKED
// source artifact — the go:embed input — so a stale committed bundle must
// fail the build's test run, not just the release-time fresh-build
// comparison in scripts/build/release-spa-check.sh. The markers are the
// review workspace's user-visible strings (they survive minification as
// string literals); their absence means the embedded bundle predates the
// P4-008 review UI and `go build` would ship a release binary without it.
func TestEmbeddedBundleContainsReviewWorkspace(t *testing.T) {
	files, err := Files()
	if err != nil {
		t.Fatalf("Files: %v", err)
	}
	assets, err := fs.ReadDir(files, "assets")
	if err != nil {
		t.Fatalf("read embedded assets: %v", err)
	}
	var bundle strings.Builder
	for _, asset := range assets {
		if !strings.HasSuffix(asset.Name(), ".js") {
			continue
		}
		content, err := fs.ReadFile(files, "assets/"+asset.Name())
		if err != nil {
			t.Fatalf("read embedded asset %s: %v", asset.Name(), err)
		}
		bundle.Write(content)
	}
	js := bundle.String()
	for _, marker := range []string{
		"Review setup",
		"Run preview",
		"Load more details",
		"Start a fresh review",
		"Full diff export",
		"Exported value details",
	} {
		if !strings.Contains(js, marker) {
			t.Errorf(
				"embedded SPA bundle is stale: marker %q (the P4-008 review workspace) is missing — regenerate cmd/server/spa/dist with `npm --prefix web run build:embedded` on the final code and commit it",
				marker,
			)
		}
	}
}
