package migrations

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// Embedded migration files are named NNNN_name.sql, where NNNN is the
// positive migration version (zero-padding is conventional but optional) and
// name is a stable lowercase identifier. Each file holds one migration: a
// sequence of SQL statements terminated by top-level semicolons. The splitter
// understands quoted strings, quoted identifiers, line and block comments,
// and PostgreSQL dollar-quoted bodies, so a semicolon inside any of those
// never splits a statement. Comments that precede a statement's first code
// token (such as file header blocks) are dropped so every statement is pure
// SQL; comments inside a statement are preserved. Comment-only fragments are
// dropped.

// parseMigrationFile parses one embedded migration file name and content into
// a contract.Migration.
func parseMigrationFile(name, content string) (contract.Migration, error) {
	version, migrationName, err := parseMigrationFileName(name)
	if err != nil {
		return contract.Migration{}, err
	}
	statements, err := splitStatements(content)
	if err != nil {
		return contract.Migration{}, fmt.Errorf("migration file %s: %w", name, err)
	}
	if len(statements) == 0 {
		return contract.Migration{}, fmt.Errorf("migration file %s contains no statements", name)
	}
	return contract.Migration{Version: version, Name: migrationName, Statements: statements}, nil
}

// parseMigrationFileName extracts the version and name from a
// NNNN_name.sql migration file name.
func parseMigrationFileName(name string) (int64, string, error) {
	base := name
	if !strings.HasSuffix(base, ".sql") {
		return 0, "", fmt.Errorf("migration file %q does not end in .sql", name)
	}
	base = strings.TrimSuffix(base, ".sql")
	versionPart, migrationName, found := strings.Cut(base, "_")
	if !found || versionPart == "" || migrationName == "" {
		return 0, "", fmt.Errorf("migration file %q must be named NNNN_name.sql", name)
	}
	version, err := strconv.ParseInt(versionPart, 10, 64)
	if err != nil || version <= 0 {
		return 0, "", fmt.Errorf("migration file %q has an invalid version %q", name, versionPart)
	}
	if migrationName != strings.ToLower(migrationName) || strings.ContainsAny(migrationName, " \t\r\n") {
		return 0, "", fmt.Errorf("migration file %q has an invalid name %q", name, migrationName)
	}
	return version, migrationName, nil
}

type scanState uint8

const (
	scanNormal scanState = iota
	scanSingleQuote
	scanDoubleQuote
	scanLineComment
	scanBlockComment
	scanDollarQuote
)

// splitStatements splits a migration script into individual SQL statements at
// top-level semicolons. It returns an error only for unterminated quoted
// regions, which indicate a malformed migration file.
func splitStatements(script string) ([]string, error) {
	var statements []string
	var current strings.Builder
	state := scanNormal
	blockDepth := 0
	dollarDelimiter := ""
	hasCode := false

	flush := func() {
		if hasCode {
			statements = append(statements, strings.TrimSpace(current.String()))
		}
		current.Reset()
		hasCode = false
	}

	for index := 0; index < len(script); {
		ch := script[index]
		switch state {
		case scanNormal:
			switch {
			case hasPrefixAt(script, index, "--"):
				state = scanLineComment
				if hasCode {
					current.WriteString("--")
				}
				index += 2
			case hasPrefixAt(script, index, "/*"):
				state = scanBlockComment
				blockDepth = 1
				if hasCode {
					current.WriteString("/*")
				}
				index += 2
			case ch == '\'':
				state = scanSingleQuote
				current.WriteByte(ch)
				hasCode = true
				index++
			case ch == '"':
				state = scanDoubleQuote
				current.WriteByte(ch)
				hasCode = true
				index++
			case ch == '$':
				if delimiter, ok := dollarQuoteAt(script, index); ok {
					state = scanDollarQuote
					dollarDelimiter = delimiter
					current.WriteString(delimiter)
					hasCode = true
					index += len(delimiter)
				} else {
					current.WriteByte(ch)
					hasCode = true
					index++
				}
			case ch == ';':
				flush()
				index++
			default:
				current.WriteByte(ch)
				if !isSQLSpace(ch) {
					hasCode = true
				}
				index++
			}
		case scanSingleQuote:
			current.WriteByte(ch)
			index++
			if ch == '\'' {
				if index < len(script) && script[index] == '\'' {
					current.WriteByte(script[index])
					index++
				} else {
					state = scanNormal
				}
			}
		case scanDoubleQuote:
			current.WriteByte(ch)
			index++
			if ch == '"' {
				if index < len(script) && script[index] == '"' {
					current.WriteByte(script[index])
					index++
				} else {
					state = scanNormal
				}
			}
		case scanLineComment:
			if hasCode {
				current.WriteByte(ch)
			}
			index++
			if ch == '\n' {
				state = scanNormal
			}
		case scanBlockComment:
			switch {
			case hasPrefixAt(script, index, "/*"):
				blockDepth++
				if hasCode {
					current.WriteString("/*")
				}
				index += 2
			case hasPrefixAt(script, index, "*/"):
				blockDepth--
				if hasCode {
					current.WriteString("*/")
				}
				index += 2
				if blockDepth == 0 {
					state = scanNormal
				}
			default:
				if hasCode {
					current.WriteByte(ch)
				}
				index++
			}
		case scanDollarQuote:
			if hasPrefixAt(script, index, dollarDelimiter) {
				current.WriteString(dollarDelimiter)
				index += len(dollarDelimiter)
				state = scanNormal
			} else {
				current.WriteByte(ch)
				index++
			}
		}
	}

	switch state {
	case scanSingleQuote, scanDoubleQuote, scanBlockComment, scanDollarQuote:
		return nil, fmt.Errorf("unterminated quoted or comment region at end of script")
	default:
	}
	flush()
	return statements, nil
}

// dollarQuoteAt returns the PostgreSQL dollar-quote delimiter starting at
// index when one is present: $$ or $tag$ with an identifier-like tag. A $
// followed by a digit is a positional parameter, not a delimiter.
func dollarQuoteAt(script string, index int) (string, bool) {
	if index >= len(script) || script[index] != '$' {
		return "", false
	}
	if index+1 < len(script) && script[index+1] == '$' {
		return "$$", true
	}
	end := index + 1
	if end >= len(script) || !isIdentStart(script[end]) {
		return "", false
	}
	end++
	for end < len(script) && isIdentPart(script[end]) {
		end++
	}
	if end < len(script) && script[end] == '$' {
		return script[index : end+1], true
	}
	return "", false
}

func hasPrefixAt(value string, index int, prefix string) bool {
	return index >= 0 && index+len(prefix) <= len(value) && value[index:index+len(prefix)] == prefix
}

func isSQLSpace(ch byte) bool {
	switch ch {
	case ' ', '\t', '\n', '\r', '\f':
		return true
	default:
		return false
	}
}

func isIdentStart(ch byte) bool {
	return ch == '_' || ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z'
}

func isIdentPart(ch byte) bool {
	return isIdentStart(ch) || ch >= '0' && ch <= '9'
}

// sortMigrations orders migrations by version and rejects duplicate versions
// with a file-oriented error message.
func sortMigrations(migrations []contract.Migration) ([]contract.Migration, error) {
	ordered := append([]contract.Migration(nil), migrations...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Version < ordered[j].Version })
	for index := 1; index < len(ordered); index++ {
		if ordered[index-1].Version == ordered[index].Version {
			return nil, fmt.Errorf("duplicate migration version %d (%q and %q)",
				ordered[index].Version, ordered[index-1].Name, ordered[index].Name)
		}
	}
	return ordered, nil
}
