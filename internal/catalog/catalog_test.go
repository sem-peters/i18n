package catalog

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// TestEmbeddedCatalogMatchesNormativeDocument pins the embedded copy to the
// normative docs/contract/language-catalog-v1.json so the two can never drift
// silently. go:embed cannot reference files outside the package directory,
// which is why the copy exists; this test is the enforcement that the copy
// stays byte-identical to the normative document (ADR-0008).
func TestEmbeddedCatalogMatchesNormativeDocument(t *testing.T) {
	normative := readNormativeCatalog(t)
	if !bytes.Equal(embeddedJSON, normative) {
		t.Fatalf("embedded catalog drifted from docs/contract/language-catalog-v1.json "+
			"(embedded %d bytes, normative %d bytes); re-copy the normative document into internal/catalog",
			len(embeddedJSON), len(normative))
	}
}

// TestLanguageCatalogParses proves the embedded document parses into a valid
// domain.LanguageCatalog (the composition root relies on this at startup).
func TestLanguageCatalogParses(t *testing.T) {
	catalog, err := LanguageCatalog()
	if err != nil {
		t.Fatalf("LanguageCatalog: %v", err)
	}
	if catalog.Len() == 0 {
		t.Fatal("embedded catalog parsed to zero entries")
	}
	if catalog.Version() == "" {
		t.Fatal("embedded catalog has an empty catalog version")
	}
}

// readNormativeCatalog reads docs/contract/language-catalog-v1.json from the
// repository root, located by walking up from this file to go.mod (the same
// technique tests/architecture uses).
func readNormativeCatalog(t *testing.T) []byte {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate catalog test source")
	}
	directory := filepath.Dir(file)
	for {
		if info, err := os.Stat(filepath.Join(directory, "go.mod")); err == nil && !info.IsDir() {
			data, err := os.ReadFile(filepath.Join(directory, "docs", "contract", "language-catalog-v1.json"))
			if err != nil {
				t.Fatalf("read normative catalog: %v", err)
			}
			return data
		}
		parent := filepath.Dir(directory)
		if parent == directory {
			t.Fatal("could not locate repository go.mod")
		}
		directory = parent
	}
}
