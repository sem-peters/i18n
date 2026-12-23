package migrations

import (
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/storage/contract"
)

func TestParseMigrationFileName(t *testing.T) {
	t.Parallel()
	valid := []struct {
		file    string
		version int64
		name    string
	}{
		{file: "0001_identity.sql", version: 1, name: "identity"},
		{file: "0004_languages_namespaces.sql", version: 4, name: "languages_namespaces"},
		{file: "12_audit.sql", version: 12, name: "audit"},
	}
	for _, testCase := range valid {
		version, name, err := parseMigrationFileName(testCase.file)
		if err != nil {
			t.Errorf("parseMigrationFileName(%q): %v", testCase.file, err)
			continue
		}
		if version != testCase.version || name != testCase.name {
			t.Errorf("parseMigrationFileName(%q) = (%d, %q), want (%d, %q)",
				testCase.file, version, name, testCase.version, testCase.name)
		}
	}

	invalid := []string{
		"",
		"identity.sql",
		"0001.sql",
		"0001_.sql",
		"_identity.sql",
		"0001_identity.txt",
		"abc_identity.sql",
		"0_identity.sql",
		"-1_identity.sql",
		"0001_Identity.sql",
		"0001_ident ity.sql",
	}
	for _, file := range invalid {
		if _, _, err := parseMigrationFileName(file); err == nil {
			t.Errorf("parseMigrationFileName(%q) succeeded, want error", file)
		}
	}
}

func TestSplitStatements(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		script string
		want   int
	}{
		{name: "single_statement", script: "CREATE TABLE t (id TEXT PRIMARY KEY);", want: 1},
		{name: "single_statement_no_semicolon", script: "CREATE TABLE t (id TEXT PRIMARY KEY)", want: 1},
		{name: "two_statements", script: "CREATE TABLE a (id TEXT); CREATE TABLE b (id TEXT);", want: 2},
		{name: "empty_script", script: "", want: 0},
		{name: "only_semicolons", script: ";;", want: 0},
		{name: "comment_only", script: "-- nothing here\n/* and nothing here */", want: 0},
		{name: "leading_comment_stripped", script: "-- comment\nCREATE TABLE t (id TEXT);", want: 1},
		{name: "header_block_stripped", script: "-- Migration 0001: header\n-- more header\n\nCREATE TABLE t (id TEXT);\n\n-- between\nCREATE TABLE u (id TEXT);", want: 2},
		{name: "inline_comment_preserved", script: "CREATE TABLE t (id TEXT /* inline */);", want: 1},
		{name: "trailing_comment_dropped", script: "CREATE TABLE t (id TEXT); -- trailing", want: 1},
		{name: "semicolon_in_string", script: "INSERT INTO t VALUES ('a;b'); CREATE TABLE u (id TEXT);", want: 2},
		{name: "escaped_quote_in_string", script: "INSERT INTO t VALUES ('it''s;fine');", want: 1},
		{name: "semicolon_in_quoted_identifier", script: `CREATE TABLE "weird;name" (id TEXT);`, want: 1},
		{name: "semicolon_in_line_comment", script: "CREATE TABLE t (id TEXT); -- a;b\nCREATE TABLE u (id TEXT);", want: 2},
		{name: "semicolon_in_block_comment", script: "CREATE TABLE t (id TEXT) /* a;b */; CREATE TABLE u (id TEXT);", want: 2},
		{name: "nested_block_comment", script: "/* outer /* inner */ still outer */ CREATE TABLE t (id TEXT);", want: 1},
		{name: "dollar_quoted_body", script: "CREATE FUNCTION f() RETURNS void AS $$ BEGIN PERFORM 1; PERFORM 2; END; $$ LANGUAGE plpgsql; CREATE TABLE t (id TEXT);", want: 2},
		{name: "dollar_quoted_with_tag", script: "CREATE FUNCTION f() RETURNS void AS $body$ BEGIN PERFORM 1; END; $body$ LANGUAGE plpgsql;", want: 1},
		{name: "positional_parameter_is_not_dollar_quote", script: "SELECT $1; SELECT $2;", want: 2},
		{name: "statement_per_line", script: "CREATE TABLE a (id TEXT);\nCREATE TABLE b (id TEXT);\nCREATE INDEX c ON b (id);\n", want: 3},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			statements, err := splitStatements(testCase.script)
			if err != nil {
				t.Fatalf("splitStatements: %v", err)
			}
			if len(statements) != testCase.want {
				t.Fatalf("splitStatements produced %d statements, want %d: %q", len(statements), testCase.want, statements)
			}
			for _, statement := range statements {
				if strings.TrimSpace(statement) == "" {
					t.Fatal("splitStatements produced an empty statement")
				}
			}
		})
	}
}

func TestSplitStatementsStripsLeadingComments(t *testing.T) {
	t.Parallel()
	statements, err := splitStatements("-- Migration 0001: header\n-- more\n\nCREATE TABLE users (\n\tid TEXT PRIMARY KEY\n);\n")
	if err != nil {
		t.Fatalf("splitStatements: %v", err)
	}
	if len(statements) != 1 {
		t.Fatalf("got %d statements, want 1", len(statements))
	}
	if strings.Contains(statements[0], "header") || strings.HasPrefix(statements[0], "--") {
		t.Errorf("leading comment leaked into statement: %q", statements[0])
	}
	if !strings.HasPrefix(statements[0], "CREATE TABLE users (") {
		t.Errorf("statement does not start with the SQL: %q", statements[0])
	}

	// Comments inside a statement are preserved.
	inline, err := splitStatements("CREATE TABLE t (id TEXT /* keep me */);")
	if err != nil {
		t.Fatalf("splitStatements: %v", err)
	}
	if len(inline) != 1 || !strings.Contains(inline[0], "keep me") {
		t.Errorf("inline comment was not preserved: %q", inline)
	}
}

func TestSplitStatementsUnterminatedRegions(t *testing.T) {
	t.Parallel()
	for _, script := range []string{
		"INSERT INTO t VALUES ('unterminated;",
		`CREATE TABLE "unterminated (id TEXT);`,
		"/* unterminated comment",
		"CREATE FUNCTION f() AS $$ unterminated",
	} {
		if _, err := splitStatements(script); err == nil {
			t.Errorf("splitStatements(%q) succeeded, want unterminated-region error", script)
		}
	}
}

func TestSplitStatementsPreservesStatementText(t *testing.T) {
	t.Parallel()
	statements, err := splitStatements("CREATE TABLE t (\n\tid TEXT PRIMARY KEY\n);\nCREATE INDEX i ON t (id);")
	if err != nil {
		t.Fatalf("splitStatements: %v", err)
	}
	if len(statements) != 2 {
		t.Fatalf("got %d statements, want 2", len(statements))
	}
	if !strings.Contains(statements[0], "CREATE TABLE t (") || !strings.Contains(statements[0], "id TEXT PRIMARY KEY") {
		t.Errorf("first statement lost content: %q", statements[0])
	}
	if statements[1] != "CREATE INDEX i ON t (id)" {
		t.Errorf("second statement = %q", statements[1])
	}
}

func TestSortMigrationsRejectsDuplicates(t *testing.T) {
	t.Parallel()
	migrations, err := sortMigrations([]contract.Migration{
		{Version: 2, Name: "b", Statements: []string{"SELECT 2"}},
		{Version: 1, Name: "a", Statements: []string{"SELECT 1"}},
	})
	if err != nil {
		t.Fatalf("sortMigrations: %v", err)
	}
	if migrations[0].Version != 1 || migrations[1].Version != 2 {
		t.Fatalf("sortMigrations did not order by version: %+v", migrations)
	}
	if _, err := sortMigrations([]contract.Migration{
		{Version: 1, Name: "a", Statements: []string{"SELECT 1"}},
		{Version: 1, Name: "b", Statements: []string{"SELECT 1"}},
	}); err == nil {
		t.Fatal("sortMigrations accepted duplicate versions")
	}
}
