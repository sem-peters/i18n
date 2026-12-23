// Package catalog exposes the normative ADR-0008 predefined language catalog
// embedded into the server binary, so the single release artifact (ARC-002)
// carries the catalog without a runtime file dependency.
//
// The embedded document is a byte-identical copy of the normative
// docs/contract/language-catalog-v1.json. The copy exists because go:embed
// cannot reference files outside the package directory; TestEmbeddedCatalogMatchesNormativeDocument
// pins the copy to the normative document so the two can never drift silently.
// When the normative catalog changes, re-copy it into this package and the
// drift test keeps the pairing honest.
package catalog

import (
	_ "embed"

	"github.com/sempeters/i18n/internal/domain"
)

// embeddedJSON holds the normative predefined language catalog document.
//
//go:embed language-catalog-v1.json
var embeddedJSON []byte

// LanguageCatalog parses the embedded normative catalog into the immutable
// domain.LanguageCatalog value the domain stores and services consume. The
// embedded document is validated at build time by the drift test and at
// startup by ParseLanguageCatalog, so a malformed catalog fails fast.
func LanguageCatalog() (*domain.LanguageCatalog, error) {
	return domain.ParseLanguageCatalog(embeddedJSON)
}

// MustLanguageCatalog returns the parsed embedded catalog and panics on a
// malformed document. The catalog is a fixed normative asset validated by
// tests, so a parse failure is a programmer/build error that should never
// reach production; the composition root uses the error-returning form.
func MustLanguageCatalog() *domain.LanguageCatalog {
	catalog, err := LanguageCatalog()
	if err != nil {
		panic("catalog: parse embedded language catalog: " + err.Error())
	}
	return catalog
}
