package harness

import (
	"testing"

	"github.com/sempeters/i18n/internal/storage"
)

func TestBackendSQLHelpers_ARC_003(t *testing.T) {
	for _, input := range []string{"postgres", "postgresql", "pgx"} {
		backend, err := storage.ParseBackend(input)
		if err != nil || backend != storage.BackendPostgreSQL {
			t.Fatalf("ParseBackend(%q) = %q, %v", input, backend, err)
		}
	}
	query := `SELECT '?', "?", ` + "`?`" + `, ? , ?`
	want := `SELECT '?', "?", ` + "`?`" + `, $1 , $2`
	if got := storage.BackendPostgreSQL.Rebind(query); got != want {
		t.Fatalf("Rebind = %q, want %q", got, want)
	}
	if got := storage.BackendSQLite.Rebind(query); got != query {
		t.Fatalf("SQLite Rebind changed query: %q", got)
	}
	quoted, err := storage.QuoteIdentifier(`odd"schema`)
	if err != nil || quoted != `"odd""schema"` {
		t.Fatalf("QuoteIdentifier = %q, %v", quoted, err)
	}
	if _, err := storage.QuoteIdentifier("two.parts"); err == nil {
		t.Fatal("dotted identifier was accepted as one identifier")
	}
}
