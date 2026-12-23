package conformance

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/storage"
)

// This file implements the harness-only deletion fixture extraction and
// revalidation of implementation plan P1-010 (requirements DOM-010, OPS-004).
//
// Production migrations are the SOLE schema source (ADR-0019). The deletion
// fixture document (docs/contract/fixtures/deletion/fixture-ddl-v1.json) is a
// harness-only extraction of the deletion-relevant production DDL — tables,
// columns, primary keys, unique constraints, and foreign keys with their ON
// DELETE cascade actions — captured per backend. It is never embedded,
// registered, or treated as a production migration, and it never counts as
// production or completion evidence.
//
// Before any fixture use, the suite completely revalidates the committed
// document against a fresh extraction from the CURRENT production DDL on both
// SQLite and PostgreSQL (drift detection), proves the two backends carry the
// same logical deletion schema, and probes the live migrated database (table
// existence, prohibited-table absence, and actual ON DELETE CASCADE behavior
// inside a rolled-back transaction). A fixture that has not been completely
// revalidated against current production DDL is blocked.
//
// Regeneration is routine fixture maintenance, not a reverse dependency of
// P1-002 on P1-010: run
//
//	I18N_GENERATE_DELETION_FIXTURE=1 go test ./conformance/ -run TestGenerateDeletionFixtureDDL
//
// after a production DDL change, then review the regenerated document.

// DeletionFixtureKind is the fixture document kind.
const DeletionFixtureKind = "deletion-fixture-ddl-v1"

// DeletionFixtureSchemaVersion is the only fixture schema version v1 accepts.
const DeletionFixtureSchemaVersion = 1

// DeletionFixtureSource names the sole schema source of the extraction.
const DeletionFixtureSource = "internal/migrations (P1-002 production DDL)"

// DeletionFixtureDocument is the harness-only extraction of the
// deletion-relevant production DDL, captured per backend.
type DeletionFixtureDocument struct {
	SchemaVersion    int                                     `json:"schemaVersion"`
	Kind             string                                  `json:"kind"`
	HarnessOnly      bool                                    `json:"harnessOnly"`
	Source           string                                  `json:"source"`
	ProhibitedTables []string                                `json:"prohibitedTables"`
	Backends         map[string]DeletionFixtureBackendSchema `json:"backends"`
}

// DeletionFixtureBackendSchema is one backend's extracted table catalog.
type DeletionFixtureBackendSchema struct {
	Tables []DeletionFixtureTable `json:"tables"`
}

// DeletionFixtureTable is one extracted CREATE TABLE: its columns, primary
// key, unique constraints, and foreign keys with their ON DELETE actions.
type DeletionFixtureTable struct {
	Name        string                      `json:"name"`
	Columns     []DeletionFixtureColumn     `json:"columns"`
	PrimaryKey  []string                    `json:"primaryKey"`
	Unique      [][]string                  `json:"unique,omitempty"`
	ForeignKeys []DeletionFixtureForeignKey `json:"foreignKeys,omitempty"`
}

// DeletionFixtureColumn is one extracted column. The type is recorded as
// written in the backend's DDL (BOOLEAN on PostgreSQL versus checked INTEGER
// on SQLite); the logical cross-backend comparison ignores it.
type DeletionFixtureColumn struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	NotNull bool   `json:"notNull"`
}

// DeletionFixtureForeignKey is one extracted foreign key. OnDelete is the
// uppercased referential action ("CASCADE") or "" when the DDL specifies no
// ON DELETE action.
type DeletionFixtureForeignKey struct {
	Columns           []string `json:"columns"`
	ReferencesTable   string   `json:"referencesTable"`
	ReferencesColumns []string `json:"referencesColumns"`
	OnDelete          string   `json:"onDelete"`
}

// prohibitedDeletionTables are the tables that must NEVER exist in the
// production schema: the per-environment shell tables (P1-002/P1-009). The
// translation tables are no longer prohibited — production migration 0010
// (P2-006) added translation_keys, translation_values, and
// translation_namespace_revisions as environment-local content storage whose
// ON DELETE CASCADE foreign keys are part of the deletion-relevant schema this
// fixture documents.
var prohibitedDeletionTables = []string{
	"environment_languages",
	"environment_namespaces",
}

// ExtractDeletionFixtureDocument extracts the deletion-relevant schema from
// the current embedded production DDL for both backends. It reads only the
// production migrations; it never touches a live database.
func ExtractDeletionFixtureDocument() (*DeletionFixtureDocument, error) {
	document := &DeletionFixtureDocument{
		SchemaVersion:    DeletionFixtureSchemaVersion,
		Kind:             DeletionFixtureKind,
		HarnessOnly:      true,
		Source:           DeletionFixtureSource,
		ProhibitedTables: append([]string(nil), prohibitedDeletionTables...),
		Backends:         make(map[string]DeletionFixtureBackendSchema, 2),
	}
	for _, backend := range []storage.Backend{storage.BackendSQLite, storage.BackendPostgreSQL} {
		production := migrations.MustMigrations(backend)
		var statements []string
		for _, migration := range production {
			statements = append(statements, migration.Statements...)
		}
		tables, err := parseCreateTables(statements)
		if err != nil {
			return nil, fmt.Errorf("extract %s production DDL: %w", backend, err)
		}
		document.Backends[backend.String()] = DeletionFixtureBackendSchema{Tables: tables}
	}
	return document, nil
}

// RevalidateDeletionFixtureDocument completely revalidates a committed
// fixture document against a fresh extraction from the CURRENT production DDL
// on both backends, and proves the two backends carry the same logical
// deletion schema. It returns a descriptive error on any drift; a fixture
// that fails revalidation is blocked from use.
func RevalidateDeletionFixtureDocument(committed *DeletionFixtureDocument) error {
	if committed == nil {
		return fmt.Errorf("deletion fixture: nil document")
	}
	if committed.SchemaVersion != DeletionFixtureSchemaVersion {
		return fmt.Errorf("deletion fixture: schemaVersion = %d, want %d", committed.SchemaVersion, DeletionFixtureSchemaVersion)
	}
	if committed.Kind != DeletionFixtureKind {
		return fmt.Errorf("deletion fixture: kind = %q, want %q", committed.Kind, DeletionFixtureKind)
	}
	if !committed.HarnessOnly {
		return fmt.Errorf("deletion fixture: harnessOnly must be true; the fixture is never production evidence")
	}
	if !reflect.DeepEqual(committed.ProhibitedTables, prohibitedDeletionTables) {
		return fmt.Errorf("deletion fixture: prohibitedTables = %v, want %v", committed.ProhibitedTables, prohibitedDeletionTables)
	}
	fresh, err := ExtractDeletionFixtureDocument()
	if err != nil {
		return err
	}
	for _, backend := range []string{storage.BackendSQLite.String(), storage.BackendPostgreSQL.String()} {
		committedSchema, ok := committed.Backends[backend]
		if !ok {
			return fmt.Errorf("deletion fixture: missing backend %q extraction", backend)
		}
		freshSchema := fresh.Backends[backend]
		if !reflect.DeepEqual(committedSchema, freshSchema) {
			return fmt.Errorf("deletion fixture: %s extraction has drifted from current production DDL; regenerate the fixture", backend)
		}
	}
	// The two backends must carry the same LOGICAL deletion schema: identical
	// table names, primary keys, unique constraints, and foreign keys
	// (columns, referenced table/columns, and ON DELETE action). Column types
	// may legitimately differ (BOOLEAN versus checked INTEGER).
	return compareLogicalDeletionSchema(
		fresh.Backends[storage.BackendSQLite.String()],
		fresh.Backends[storage.BackendPostgreSQL.String()],
	)
}

// compareLogicalDeletionSchema proves two backend extractions carry the same
// logical deletion schema, ignoring column types (which differ by backend).
func compareLogicalDeletionSchema(sqlite, postgres DeletionFixtureBackendSchema) error {
	logical := func(schema DeletionFixtureBackendSchema) map[string]DeletionFixtureTable {
		byName := make(map[string]DeletionFixtureTable, len(schema.Tables))
		for _, table := range schema.Tables {
			// Normalize away the column types; keep names, nullability,
			// primary key, unique constraints, and foreign keys.
			normalized := table
			normalized.Columns = nil
			for _, column := range table.Columns {
				normalized.Columns = append(normalized.Columns, DeletionFixtureColumn{Name: column.Name, NotNull: column.NotNull})
			}
			byName[table.Name] = normalized
		}
		return byName
	}
	left := logical(sqlite)
	right := logical(postgres)
	if len(left) != len(right) {
		return fmt.Errorf("deletion fixture: backend table counts differ: sqlite %d, postgres %d", len(left), len(right))
	}
	for name, leftTable := range left {
		rightTable, ok := right[name]
		if !ok {
			return fmt.Errorf("deletion fixture: table %q exists on sqlite but not postgres", name)
		}
		if !reflect.DeepEqual(leftTable, rightTable) {
			return fmt.Errorf("deletion fixture: table %q logical schema differs between backends", name)
		}
	}
	return nil
}

// deletionFixtureCache caches the parsed fixture document so a suite run
// reads and decodes the file once instead of once per case (review Perf m2).
// The cached document is shared and must be treated as read-only by callers.
// WriteDeletionFixtureDocument invalidates the cache so a regeneration is
// reflected by the next load. Drift detection is NOT weakened by the cache:
// RevalidateDeletionFixtureDocument always re-extracts fresh from the current
// production DDL and compares against the loaded document.
var deletionFixtureCache struct {
	sync.Mutex
	document *DeletionFixtureDocument
	err      error
	loaded   bool
}

// LoadDeletionFixtureDocument reads and decodes the committed fixture
// document from disk, caching the result for the process (review Perf m2).
// The returned document is shared across calls and must be treated as
// read-only.
func LoadDeletionFixtureDocument(t *testing.T) *DeletionFixtureDocument {
	t.Helper()
	deletionFixtureCache.Lock()
	defer deletionFixtureCache.Unlock()
	if deletionFixtureCache.loaded {
		if deletionFixtureCache.err != nil {
			t.Fatalf("read deletion fixture: %v", deletionFixtureCache.err)
		}
		return deletionFixtureCache.document
	}
	document, err := loadDeletionFixtureDocumentUncached(t)
	deletionFixtureCache.loaded = true
	deletionFixtureCache.document = document
	deletionFixtureCache.err = err
	if err != nil {
		t.Fatalf("read deletion fixture: %v", err)
	}
	return document
}

// loadDeletionFixtureDocumentUncached performs the actual file read and
// decode. It returns a nil document and a non-nil error on failure rather than
// failing the test directly, so the caller can cache the outcome.
func loadDeletionFixtureDocumentUncached(t *testing.T) (*DeletionFixtureDocument, error) {
	t.Helper()
	path := contractFixturePath(t, "deletion", "fixture-ddl-v1.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var document DeletionFixtureDocument
	if err := json.Unmarshal(data, &document); err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	return &document, nil
}

// WriteDeletionFixtureDocument writes the document as canonical indented JSON
// to the committed fixture path. It is used only by the guarded regeneration
// test.
func WriteDeletionFixtureDocument(t *testing.T, document *DeletionFixtureDocument) {
	t.Helper()
	data, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		t.Fatalf("encode deletion fixture: %v", err)
	}
	data = append(data, '\n')
	path := contractFixturePath(t, "deletion", "fixture-ddl-v1.json")
	// 0644 matches the other committed contract fixtures (it is a public
	// harness document, not secret material).
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write deletion fixture %s: %v", path, err)
	}
	// Invalidate the load cache so the next LoadDeletionFixtureDocument
	// reflects the regenerated document.
	deletionFixtureCache.Lock()
	deletionFixtureCache.loaded = false
	deletionFixtureCache.document = nil
	deletionFixtureCache.err = nil
	deletionFixtureCache.Unlock()
}

// --- Production DDL parsing ---

// ddlConstraintKeywords are the uppercased words that terminate a column's
// type token sequence and begin its constraint clauses.
var ddlConstraintKeywords = map[string]bool{
	"PRIMARY": true, "NOT": true, "NULL": true, "UNIQUE": true,
	"REFERENCES": true, "DEFAULT": true, "CHECK": true, "COLLATE": true,
	"CONSTRAINT": true, "GENERATED": true, "AS": true,
}

// parseCreateTables extracts every CREATE TABLE statement from production DDL
// statements into the fixture table catalog, in statement order. Non-table
// statements (indexes, comments) are skipped.
func parseCreateTables(statements []string) ([]DeletionFixtureTable, error) {
	var tables []DeletionFixtureTable
	for _, statement := range statements {
		trimmed := strings.TrimSpace(statement)
		if trimmed == "" {
			continue
		}
		upper := strings.ToUpper(trimmed)
		if !strings.HasPrefix(upper, "CREATE TABLE") {
			continue
		}
		table, err := parseCreateTable(trimmed)
		if err != nil {
			return nil, err
		}
		tables = append(tables, table)
	}
	if len(tables) == 0 {
		return nil, fmt.Errorf("no CREATE TABLE statements found")
	}
	return tables, nil
}

// parseCreateTable parses one CREATE TABLE statement.
func parseCreateTable(statement string) (DeletionFixtureTable, error) {
	// Strip the "CREATE TABLE" prefix and any "IF NOT EXISTS".
	rest := strings.TrimSpace(statement[len("CREATE TABLE"):])
	if strings.HasPrefix(strings.ToUpper(rest), "IF NOT EXISTS") {
		rest = strings.TrimSpace(rest[len("IF NOT EXISTS"):])
	}
	open := strings.Index(rest, "(")
	if open < 0 {
		return DeletionFixtureTable{}, fmt.Errorf("CREATE TABLE has no column list: %q", statement)
	}
	name := strings.TrimSpace(rest[:open])
	name = strings.Trim(name, `"`+"`")
	if name == "" {
		return DeletionFixtureTable{}, fmt.Errorf("CREATE TABLE has no name: %q", statement)
	}
	// Find the matching close paren for the column list with the quote-aware
	// scanner, so a single-quoted string inside a CHECK body that contains a
	// parenthesis can never unbalance the scan (review Quality minor#3).
	// scanParenGroup returns the index just past the matching ')'.
	close := scanParenGroup(rest, open)
	if close < 2 || close > len(rest) || rest[close-1] != ')' {
		return DeletionFixtureTable{}, fmt.Errorf("CREATE TABLE %q has an unbalanced column list", name)
	}
	body := rest[open+1 : close-1]
	table := DeletionFixtureTable{Name: name}
	for _, item := range splitTopLevel(body) {
		if strings.TrimSpace(item) == "" {
			continue
		}
		if err := parseTableItem(&table, strings.TrimSpace(item)); err != nil {
			return DeletionFixtureTable{}, fmt.Errorf("CREATE TABLE %q: %w", name, err)
		}
	}
	if len(table.PrimaryKey) == 0 {
		return DeletionFixtureTable{}, fmt.Errorf("CREATE TABLE %q has no primary key", name)
	}
	return table, nil
}

// parseTableItem classifies one top-level comma-separated item of a CREATE
// TABLE body as a table constraint or a column definition and records it.
func parseTableItem(table *DeletionFixtureTable, item string) error {
	tokens := tokenizeDDL(item)
	if len(tokens) == 0 {
		return nil
	}
	first := strings.ToUpper(tokens[0])
	switch first {
	case "PRIMARY":
		if len(tokens) < 3 || strings.ToUpper(tokens[1]) != "KEY" {
			return fmt.Errorf("malformed PRIMARY KEY item %q", item)
		}
		columns, err := parseColumnList(tokens[2])
		if err != nil {
			return err
		}
		table.PrimaryKey = columns
		return nil
	case "UNIQUE":
		if len(tokens) < 2 {
			return fmt.Errorf("malformed UNIQUE item %q: missing column list", item)
		}
		columns, err := parseColumnList(tokens[1])
		if err != nil {
			return err
		}
		table.Unique = append(table.Unique, columns)
		return nil
	case "FOREIGN":
		if len(tokens) < 2 || strings.ToUpper(tokens[1]) != "KEY" {
			return fmt.Errorf("malformed FOREIGN KEY item %q", item)
		}
		foreignKey, err := parseForeignKey(tokens[2:])
		if err != nil {
			return err
		}
		table.ForeignKeys = append(table.ForeignKeys, foreignKey)
		return nil
	case "CONSTRAINT":
		// A named constraint: skip the name and reclassify the rest.
		if len(tokens) < 2 {
			return fmt.Errorf("malformed CONSTRAINT item %q", item)
		}
		return parseTableItem(table, strings.Join(tokens[1:], " "))
	default:
		return parseColumnDefinition(table, tokens)
	}
}

// parseColumnDefinition parses one column definition item: name, type, and
// column-level constraints (PRIMARY KEY, NOT NULL, UNIQUE, REFERENCES,
// DEFAULT, CHECK).
func parseColumnDefinition(table *DeletionFixtureTable, tokens []string) error {
	if len(tokens) < 2 {
		return fmt.Errorf("malformed column definition %q", strings.Join(tokens, " "))
	}
	column := DeletionFixtureColumn{Name: strings.Trim(tokens[0], `"`+"`")}
	// The type is the run of words before the first constraint keyword.
	index := 1
	var typeWords []string
	for index < len(tokens) && !ddlConstraintKeywords[strings.ToUpper(tokens[index])] {
		typeWords = append(typeWords, tokens[index])
		index++
	}
	column.Type = strings.ToUpper(strings.Join(typeWords, " "))
	if column.Type == "" {
		return fmt.Errorf("column %q has no type", column.Name)
	}
	// Parse the column-level constraints.
	for index < len(tokens) {
		keyword := strings.ToUpper(tokens[index])
		switch keyword {
		case "PRIMARY":
			if index+1 >= len(tokens) || strings.ToUpper(tokens[index+1]) != "KEY" {
				return fmt.Errorf("column %q: malformed PRIMARY KEY", column.Name)
			}
			table.PrimaryKey = []string{column.Name}
			index += 2
		case "NOT":
			if index+1 >= len(tokens) || strings.ToUpper(tokens[index+1]) != "NULL" {
				return fmt.Errorf("column %q: malformed NOT NULL", column.Name)
			}
			column.NotNull = true
			index += 2
		case "NULL":
			column.NotNull = false
			index++
		case "UNIQUE":
			table.Unique = append(table.Unique, []string{column.Name})
			index++
		case "DEFAULT":
			// Skip the default value token.
			index += 2
		case "CHECK":
			// Skip the CHECK keyword and its parenthesized body.
			index += 2
		case "COLLATE":
			index += 2
		case "REFERENCES":
			// parseColumnReferences expects the REFERENCES keyword at the
			// start of the token slice and returns the total consumed count.
			foreignKey, next, err := parseColumnReferences(column.Name, tokens[index:])
			if err != nil {
				return err
			}
			table.ForeignKeys = append(table.ForeignKeys, foreignKey)
			index += next
		default:
			return fmt.Errorf("column %q: unrecognized constraint %q", column.Name, tokens[index])
		}
	}
	table.Columns = append(table.Columns, column)
	return nil
}

// parseForeignKey parses a table-level FOREIGN KEY from the tokens after
// "FOREIGN KEY": (columns) REFERENCES table (columns) [ON DELETE action].
func parseForeignKey(tokens []string) (DeletionFixtureForeignKey, error) {
	if len(tokens) < 1 {
		return DeletionFixtureForeignKey{}, fmt.Errorf("FOREIGN KEY missing column list")
	}
	columns, err := parseColumnList(tokens[0])
	if err != nil {
		return DeletionFixtureForeignKey{}, err
	}
	foreignKey, _, err := parseColumnReferences("", tokens[1:])
	if err != nil {
		return DeletionFixtureForeignKey{}, err
	}
	foreignKey.Columns = columns
	return foreignKey, nil
}

// parseColumnReferences parses "REFERENCES table (columns) [ON DELETE
// action]" from tokens that follow a REFERENCES keyword (or a FOREIGN KEY
// column list). It returns the foreign key (with Columns unset for the
// column-level form, which the caller fills with the column name) and the
// number of tokens consumed.
func parseColumnReferences(columnName string, tokens []string) (DeletionFixtureForeignKey, int, error) {
	var foreignKey DeletionFixtureForeignKey
	if columnName != "" {
		foreignKey.Columns = []string{columnName}
	}
	if len(tokens) < 1 || strings.ToUpper(tokens[0]) != "REFERENCES" {
		return DeletionFixtureForeignKey{}, 0, fmt.Errorf("expected REFERENCES, got %q", strings.Join(tokens, " "))
	}
	consumed := 1
	if len(tokens) < consumed+1 {
		return DeletionFixtureForeignKey{}, 0, fmt.Errorf("REFERENCES missing table name")
	}
	foreignKey.ReferencesTable = strings.Trim(tokens[consumed], `"`+"`")
	consumed++
	if len(tokens) < consumed+1 {
		return DeletionFixtureForeignKey{}, 0, fmt.Errorf("REFERENCES %q missing column list", foreignKey.ReferencesTable)
	}
	columns, err := parseColumnList(tokens[consumed])
	if err != nil {
		return DeletionFixtureForeignKey{}, 0, err
	}
	foreignKey.ReferencesColumns = columns
	consumed++
	// Optional ON DELETE action.
	if len(tokens) >= consumed+2 && strings.ToUpper(tokens[consumed]) == "ON" && strings.ToUpper(tokens[consumed+1]) == "DELETE" {
		consumed += 2
		if len(tokens) < consumed+1 {
			return DeletionFixtureForeignKey{}, 0, fmt.Errorf("ON DELETE missing action")
		}
		action := strings.ToUpper(tokens[consumed])
		consumed++
		if action == "SET" && len(tokens) >= consumed+1 {
			action += " " + strings.ToUpper(tokens[consumed])
			consumed++
		}
		foreignKey.OnDelete = action
	}
	return foreignKey, consumed, nil
}

// parseColumnList parses a parenthesized column list token "(a, b, c)" into
// the column names.
func parseColumnList(token string) ([]string, error) {
	trimmed := strings.TrimSpace(token)
	if !strings.HasPrefix(trimmed, "(") || !strings.HasSuffix(trimmed, ")") {
		return nil, fmt.Errorf("expected a parenthesized column list, got %q", token)
	}
	inner := trimmed[1 : len(trimmed)-1]
	var columns []string
	for _, part := range splitTopLevel(inner) {
		name := strings.TrimSpace(part)
		name = strings.Trim(name, `"`+"`")
		if name == "" {
			return nil, fmt.Errorf("empty column name in list %q", token)
		}
		columns = append(columns, name)
	}
	if len(columns) == 0 {
		return nil, fmt.Errorf("empty column list %q", token)
	}
	return columns, nil
}

// splitTopLevel splits a DDL fragment by commas that sit at parenthesis depth
// zero, so commas inside CHECK (...) bodies or column lists never split.
func splitTopLevel(fragment string) []string {
	var parts []string
	depth := 0
	inQuote := false
	start := 0
	for index := 0; index < len(fragment); index++ {
		ch := fragment[index]
		switch {
		case inQuote:
			if ch == '\'' {
				inQuote = false
			}
		case ch == '\'':
			inQuote = true
		case ch == '(':
			depth++
		case ch == ')':
			depth--
		case ch == ',' && depth == 0:
			parts = append(parts, fragment[start:index])
			start = index + 1
		}
	}
	parts = append(parts, fragment[start:])
	return parts
}

// tokenizeDDL splits one DDL item into word tokens and parenthesized-group
// tokens. A balanced "(...)" group (respecting single-quoted strings) is a
// single token, so CHECK bodies and column lists stay intact.
func tokenizeDDL(item string) []string {
	var tokens []string
	index := 0
	for index < len(item) {
		ch := item[index]
		switch {
		case ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r':
			index++
		case ch == '(':
			end := scanParenGroup(item, index)
			tokens = append(tokens, item[index:end])
			index = end
		case ch == '\'':
			end := scanQuotedString(item, index)
			tokens = append(tokens, item[index:end])
			index = end
		default:
			start := index
			for index < len(item) && item[index] != ' ' && item[index] != '\t' && item[index] != '\n' && item[index] != '\r' && item[index] != '(' && item[index] != '\'' {
				index++
			}
			tokens = append(tokens, item[start:index])
		}
	}
	return tokens
}

// scanParenGroup returns the index just past the balanced parenthesized group
// that starts at item[start] (which must be '('), respecting single-quoted
// strings inside the group.
func scanParenGroup(item string, start int) int {
	depth := 0
	index := start
	for index < len(item) {
		switch item[index] {
		case '\'':
			index = scanQuotedString(item, index)
			continue
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return index + 1
			}
		}
		index++
	}
	return index
}

// scanQuotedString returns the index just past the single-quoted string that
// starts at item[start] (which must be a single quote).
func scanQuotedString(item string, start int) int {
	index := start + 1
	for index < len(item) {
		if item[index] == '\'' {
			// A doubled single quote is an escaped quote, not the end.
			if index+1 < len(item) && item[index+1] == '\'' {
				index += 2
				continue
			}
			return index + 1
		}
		index++
	}
	return index
}

// sortedTableNames returns the sorted table names of one extracted schema,
// for diagnostics.
func sortedTableNames(schema DeletionFixtureBackendSchema) []string {
	names := make([]string, 0, len(schema.Tables))
	for _, table := range schema.Tables {
		names = append(names, table.Name)
	}
	sort.Strings(names)
	return names
}
