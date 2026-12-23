// Package spa exposes the production web build to the Go server.
package spa

import (
	"embed"
	"io/fs"
	"net/http"

	"github.com/sempeters/i18n/internal/spaassets"
)

// embeddedFiles contains only generated Vite output. Run npm --prefix web run
// build:embedded to reproduce it; do not edit files under dist manually.
//
//go:embed all:dist
var embeddedFiles embed.FS

// Files returns the root of the generated production asset tree.
func Files() (fs.FS, error) {
	return fs.Sub(embeddedFiles, "dist")
}

// NewHandler validates the embedded entry point and returns the static asset
// and client-route fallback handler for cmd/server to mount.
func NewHandler() (http.Handler, error) {
	files, err := Files()
	if err != nil {
		return nil, err
	}
	return spaassets.NewHandler(files)
}
