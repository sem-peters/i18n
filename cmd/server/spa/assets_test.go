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
