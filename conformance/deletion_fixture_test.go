package conformance

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/storage"
)

// TestGenerateDeletionFixtureDDL regenerates the harness-only deletion
// fixture document from the current production DDL when
// I18N_GENERATE_DELETION_FIXTURE=1 is set. It is inert by default;
// regeneration is routine fixture maintenance (ADR-0017 section 2), not a
// reverse dependency of P1-002 on P1-010.
func TestGenerateDeletionFixtureDDL(t *testing.T) {
	if os.Getenv("I18N_GENERATE_DELETION_FIXTURE") != "1" {
		t.Skip("set I18N_GENERATE_DELETION_FIXTURE=1 to regenerate the deletion fixture")
	}
	document, err := ExtractDeletionFixtureDocument()
	if err != nil {
		t.Fatalf("extract deletion fixture: %v", err)
	}
	WriteDeletionFixtureDocument(t, document)
	t.Logf("regenerated deletion fixture: sqlite=%d tables, postgres=%d tables",
		len(document.Backends[storage.BackendSQLite.String()].Tables),
		len(document.Backends[storage.BackendPostgreSQL.String()].Tables))
}

// TestDeletionFixtureRevalidation completely revalidates the committed
// fixture document against a fresh extraction from the current production DDL
// on both backends before any fixture use. A drifted fixture fails here.
func TestDeletionFixtureRevalidation(t *testing.T) {
	document := LoadDeletionFixtureDocument(t)
	if err := RevalidateDeletionFixtureDocument(document); err != nil {
		t.Fatalf("deletion fixture revalidation: %v", err)
	}
}

// TestParseCreateTables unit-tests the production DDL parser against
// synthetic statements covering every pattern the production migrations use:
// column-level and table-level primary keys, unique constraints, foreign keys
// with and without ON DELETE CASCADE, DEFAULT and CHECK clauses, and
// multi-column keys.
func TestParseCreateTables(t *testing.T) {
	statements := []string{
		`CREATE TABLE applications (
			id TEXT PRIMARY KEY,
			slug TEXT NOT NULL UNIQUE,
			display_name TEXT NOT NULL,
			created_at TEXT NOT NULL
		)`,
		`CREATE TABLE application_languages (
			application_id TEXT NOT NULL REFERENCES applications (id) ON DELETE CASCADE,
			locale TEXT NOT NULL,
			position INTEGER NOT NULL,
			is_default_source INTEGER NOT NULL DEFAULT 0 CHECK (is_default_source IN (0, 1)),
			catalog_entry TEXT,
			PRIMARY KEY (application_id, locale),
			UNIQUE (application_id, position)
		)`,
		`CREATE TABLE application_role_assignments (
			application_id TEXT NOT NULL REFERENCES applications (id) ON DELETE CASCADE,
			user_id TEXT NOT NULL REFERENCES users (id) ON DELETE CASCADE,
			role_slug TEXT NOT NULL,
			PRIMARY KEY (application_id, user_id, role_slug),
			FOREIGN KEY (application_id, role_slug) REFERENCES application_roles (application_id, slug) ON DELETE CASCADE
		)`,
		`CREATE TABLE sessions (
			id_hash TEXT PRIMARY KEY,
			rotated_to_hash TEXT REFERENCES sessions (id_hash),
			state TEXT NOT NULL CHECK (state IN ('active', 'rotated'))
		)`,
		`CREATE INDEX sessions_user_id ON sessions (user_id)`,
	}
	tables, err := parseCreateTables(statements)
	if err != nil {
		t.Fatalf("parseCreateTables: %v", err)
	}
	if len(tables) != 4 {
		t.Fatalf("parsed %d tables, want 4 (index skipped)", len(tables))
	}

	applications := tables[0]
	if applications.Name != "applications" {
		t.Errorf("table name = %q, want applications", applications.Name)
	}
	if !reflect.DeepEqual(applications.PrimaryKey, []string{"id"}) {
		t.Errorf("applications primary key = %v, want [id]", applications.PrimaryKey)
	}
	if !reflect.DeepEqual(applications.Unique, [][]string{{"slug"}}) {
		t.Errorf("applications unique = %v, want [[slug]]", applications.Unique)
	}
	if len(applications.Columns) != 4 {
		t.Errorf("applications columns = %d, want 4", len(applications.Columns))
	}
	if applications.Columns[1].Name != "slug" || !applications.Columns[1].NotNull || applications.Columns[1].Type != "TEXT" {
		t.Errorf("applications.slug column = %+v", applications.Columns[1])
	}

	languages := tables[1]
	if !reflect.DeepEqual(languages.PrimaryKey, []string{"application_id", "locale"}) {
		t.Errorf("languages primary key = %v", languages.PrimaryKey)
	}
	if !reflect.DeepEqual(languages.Unique, [][]string{{"application_id", "position"}}) {
		t.Errorf("languages unique = %v", languages.Unique)
	}
	if len(languages.ForeignKeys) != 1 {
		t.Fatalf("languages foreign keys = %d, want 1", len(languages.ForeignKeys))
	}
	fk := languages.ForeignKeys[0]
	if !reflect.DeepEqual(fk.Columns, []string{"application_id"}) || fk.ReferencesTable != "applications" ||
		!reflect.DeepEqual(fk.ReferencesColumns, []string{"id"}) || fk.OnDelete != "CASCADE" {
		t.Errorf("languages foreign key = %+v", fk)
	}
	// The CHECK body with an inner comma must not split the column list.
	if len(languages.Columns) != 5 {
		t.Errorf("languages columns = %d, want 5 (CHECK body not split)", len(languages.Columns))
	}
	for _, column := range languages.Columns {
		if column.Name == "is_default_source" && (!column.NotNull || column.Type != "INTEGER") {
			t.Errorf("is_default_source column = %+v, want INTEGER NOT NULL", column)
		}
		if column.Name == "catalog_entry" && column.NotNull {
			t.Errorf("catalog_entry column = %+v, want nullable", column)
		}
	}

	assignments := tables[2]
	if !reflect.DeepEqual(assignments.PrimaryKey, []string{"application_id", "user_id", "role_slug"}) {
		t.Errorf("assignments primary key = %v", assignments.PrimaryKey)
	}
	if len(assignments.ForeignKeys) != 3 {
		t.Fatalf("assignments foreign keys = %d, want 3 (two column-level, one table-level)", len(assignments.ForeignKeys))
	}
	tableFK := assignments.ForeignKeys[2]
	if !reflect.DeepEqual(tableFK.Columns, []string{"application_id", "role_slug"}) ||
		tableFK.ReferencesTable != "application_roles" ||
		!reflect.DeepEqual(tableFK.ReferencesColumns, []string{"application_id", "slug"}) ||
		tableFK.OnDelete != "CASCADE" {
		t.Errorf("assignments table-level foreign key = %+v", tableFK)
	}

	sessions := tables[3]
	if len(sessions.ForeignKeys) != 1 {
		t.Fatalf("sessions foreign keys = %d, want 1", len(sessions.ForeignKeys))
	}
	if sessions.ForeignKeys[0].OnDelete != "" {
		t.Errorf("sessions.rotated_to_hash ON DELETE = %q, want empty (no action specified)", sessions.ForeignKeys[0].OnDelete)
	}
	if sessions.ForeignKeys[0].ReferencesTable != "sessions" {
		t.Errorf("sessions self-reference table = %q", sessions.ForeignKeys[0].ReferencesTable)
	}
}

// TestParseCreateTablesEdgeCases covers the parser robustness fixes from
// P1-010 review round 1: the quote-aware close-paren scan (Quality minor#3)
// and the UNIQUE bounds check (Quality minor#2).
func TestParseCreateTablesEdgeCases(t *testing.T) {
	// A single-quoted string inside a CHECK body that contains a parenthesis
	// must not unbalance the column-list scan.
	statements := []string{
		`CREATE TABLE widget_states (
			id TEXT PRIMARY KEY,
			state TEXT NOT NULL CHECK (state IN ('open)', 'closed(', 'mid)dle')),
			note TEXT DEFAULT 'a(b)c'
		)`,
	}
	tables, err := parseCreateTables(statements)
	if err != nil {
		t.Fatalf("parseCreateTables with paren-bearing string literals: %v", err)
	}
	if len(tables) != 1 || tables[0].Name != "widget_states" {
		t.Fatalf("tables = %+v, want one widget_states table", tables)
	}
	if len(tables[0].Columns) != 3 {
		t.Errorf("widget_states columns = %d, want 3 (string-literal parens not split)", len(tables[0].Columns))
	}
	if !reflect.DeepEqual(tables[0].PrimaryKey, []string{"id"}) {
		t.Errorf("primary key = %v, want [id]", tables[0].PrimaryKey)
	}

	// A malformed UNIQUE with no column list returns an error, never a panic
	// (review Quality minor#2).
	for _, malformed := range []string{
		`CREATE TABLE bad_unique (id TEXT PRIMARY KEY, UNIQUE)`,
		`CREATE TABLE bad_primary (id TEXT, PRIMARY KEY)`,
		`CREATE TABLE bad_foreign (id TEXT PRIMARY KEY, FOREIGN KEY)`,
		`CREATE TABLE unbalanced (id TEXT PRIMARY KEY, note TEXT DEFAULT 'x'`,
	} {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("parseCreateTables(%q) panicked: %v; want a clean error", malformed, r)
				}
			}()
			if _, err := parseCreateTables([]string{malformed}); err == nil {
				t.Errorf("parseCreateTables(%q) succeeded, want an error", malformed)
			}
		}()
	}
}

// TestExtractDeletionFixtureDocumentProhibitedTables proves the extraction
// never emits a prohibited shell table and that the prohibited catalog is
// exactly the P1-002 set (the P2-006 translation tables of migration 0010 are
// real content tables, not prohibited shells).
func TestExtractDeletionFixtureDocumentProhibitedTables(t *testing.T) {
	document, err := ExtractDeletionFixtureDocument()
	if err != nil {
		t.Fatalf("ExtractDeletionFixtureDocument: %v", err)
	}
	for backend, schema := range document.Backends {
		for _, table := range schema.Tables {
			for _, prohibited := range prohibitedDeletionTables {
				if table.Name == prohibited {
					t.Errorf("backend %s extraction contains prohibited table %q", backend, table.Name)
				}
			}
		}
	}
	// The structure tables the deletion primitives rely on must be present.
	for _, backend := range []string{storage.BackendSQLite.String(), storage.BackendPostgreSQL.String()} {
		names := sortedTableNames(document.Backends[backend])
		for _, required := range []string{"applications", "application_languages", "application_namespaces", "environments", "application_revisions", "application_memberships", "application_grants"} {
			found := false
			for _, name := range names {
				if name == required {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("backend %s extraction missing required table %q (have %v)", backend, required, names)
			}
		}
	}
	// Every application-owned structure table cascades on application delete.
	// The P2-006 translation tables (migration 0010) are included: their
	// direct ON DELETE CASCADE foreign keys to applications are the storage
	// effect later translation-aware deletion acceptance relies on.
	for _, backend := range []string{storage.BackendSQLite.String(), storage.BackendPostgreSQL.String()} {
		for _, table := range document.Backends[backend].Tables {
			applicationOwned := strings.HasPrefix(table.Name, "application_") ||
				table.Name == "environments" ||
				strings.HasPrefix(table.Name, "translation_")
			if applicationOwned {
				cascades := false
				for _, fk := range table.ForeignKeys {
					if fk.ReferencesTable == "applications" && fk.OnDelete == "CASCADE" {
						cascades = true
					}
				}
				if !cascades {
					t.Errorf("backend %s table %q has no ON DELETE CASCADE foreign key to applications", backend, table.Name)
				}
			}
		}
	}
}
