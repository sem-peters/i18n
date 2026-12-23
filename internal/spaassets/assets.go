// Package spaassets serves an embedded single-page application without a
// production Node.js process.
package spaassets

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"path"
	"regexp"
	"strings"
	"time"
)

const securityPolicy = "default-src 'self'; base-uri 'none'; frame-ancestors 'none'; object-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; font-src 'self'; connect-src 'self'"

var fingerprintedAsset = regexp.MustCompile(`^[A-Za-z0-9._-]+-[A-Za-z0-9_-]{8,}\.[A-Za-z0-9]+$`)

var contentTypes = map[string]string{
	".css":         "text/css; charset=utf-8",
	".gif":         "image/gif",
	".html":        "text/html; charset=utf-8",
	".ico":         "image/x-icon",
	".jpeg":        "image/jpeg",
	".jpg":         "image/jpeg",
	".js":          "text/javascript; charset=utf-8",
	".json":        "application/json; charset=utf-8",
	".png":         "image/png",
	".svg":         "image/svg+xml",
	".txt":         "text/plain; charset=utf-8",
	".webmanifest": "application/manifest+json; charset=utf-8",
	".webp":        "image/webp",
	".woff":        "font/woff",
	".woff2":       "font/woff2",
}

// Handler serves static files and falls back to index.html only for extensionless
// client routes. API, health, and asset misses never receive the HTML fallback.
type Handler struct {
	files fs.FS
}

func NewHandler(files fs.FS) (*Handler, error) {
	if files == nil {
		return nil, errors.New("spaassets: nil file system")
	}
	info, err := fs.Stat(files, "index.html")
	if err != nil {
		return nil, fmt.Errorf("spaassets: stat index.html: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("spaassets: index.html is not a regular file")
	}
	return &Handler{files: files}, nil
}

func (handler *Handler) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	setSecurityHeaders(w.Header())
	if request.Method != http.MethodGet && request.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	requestPath, ok := cleanRequestPath(request.URL.Path)
	if !ok {
		http.Error(w, "Invalid request path", http.StatusBadRequest)
		return
	}

	if requestPath != "/" && !strings.HasSuffix(request.URL.Path, "/") {
		name := strings.TrimPrefix(requestPath, "/")
		info, err := fs.Stat(handler.files, name)
		switch {
		case err == nil && info.Mode().IsRegular():
			handler.serveFile(w, request, name)
			return
		case err == nil:
			http.NotFound(w, request)
			return
		case !errors.Is(err, fs.ErrNotExist):
			http.Error(w, "Unable to inspect SPA asset", http.StatusInternalServerError)
			return
		}
	}

	if shouldFallback(requestPath) {
		handler.serveFile(w, request, "index.html")
		return
	}
	http.NotFound(w, request)
}

func (handler *Handler) serveFile(w http.ResponseWriter, request *http.Request, name string) {
	contents, err := fs.ReadFile(handler.files, name)
	if err != nil {
		http.Error(w, "Unable to read SPA asset", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", contentType(name))
	w.Header().Set("Cache-Control", cacheControl(name))
	http.ServeContent(w, request, path.Base(name), time.Time{}, bytes.NewReader(contents))
}

func setSecurityHeaders(header http.Header) {
	header.Set("Content-Security-Policy", securityPolicy)
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Referrer-Policy", "no-referrer")
}

func cleanRequestPath(value string) (string, bool) {
	if value == "" || value[0] != '/' || strings.Contains(value, "\\") ||
		strings.Contains(value, "//") || strings.ContainsRune(value, '\x00') {
		return "", false
	}
	cleaned := path.Clean(value)
	if cleaned != value && (!strings.HasSuffix(value, "/") || cleaned+"/" != value) {
		return "", false
	}
	return cleaned, true
}

func shouldFallback(requestPath string) bool {
	if requestPath == "/" {
		return true
	}
	if requestPath == "/v1" || strings.HasPrefix(requestPath, "/v1/") ||
		requestPath == "/healthz" || requestPath == "/readyz" ||
		requestPath == "/assets" || strings.HasPrefix(requestPath, "/assets/") {
		return false
	}
	return !strings.Contains(path.Base(requestPath), ".")
}

func contentType(name string) string {
	if value, ok := contentTypes[strings.ToLower(path.Ext(name))]; ok {
		return value
	}
	return "application/octet-stream"
}

func cacheControl(name string) string {
	if strings.HasPrefix(name, "assets/") && fingerprintedAsset.MatchString(path.Base(name)) {
		return "public, max-age=31536000, immutable"
	}
	return "no-cache"
}
