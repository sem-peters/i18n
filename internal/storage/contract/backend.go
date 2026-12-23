// Package contract contains the driver-neutral storage contracts shared by
// the application, adapters, and conformance harnesses. Concrete database
// drivers and adapters are deliberately outside this package's dependency
// graph.
package contract

import (
	"fmt"
	"strconv"
	"strings"
)

// Backend identifies a supported SQL database. The conformance suite uses the
// same tests for both values; product code should not branch on backend except
// for explicitly backend-specific SQL or administration operations.
type Backend string

const (
	BackendSQLite     Backend = "sqlite"
	BackendPostgreSQL Backend = "postgres"

	// Short aliases are kept for callers that prefer contract.SQLite and
	// contract.PostgreSQL in configuration and test tables.
	SQLite     = BackendSQLite
	PostgreSQL = BackendPostgreSQL
)

// ParseBackend accepts the names used by configuration files and environment
// variables. "postgresql" and "pgx" are accepted as PostgreSQL aliases.
func ParseBackend(value string) (Backend, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "sqlite", "sqlite3":
		return BackendSQLite, nil
	case "postgres", "postgresql", "pgx":
		return BackendPostgreSQL, nil
	default:
		return "", fmt.Errorf("unsupported database backend %q", value)
	}
}

func (b Backend) String() string { return string(b) }

// Placeholder returns the placeholder for a one-based argument position.
func (b Backend) Placeholder(position int) string {
	if b == BackendPostgreSQL {
		return fmt.Sprintf("$%d", position)
	}
	return "?"
}

// Rebind converts question-mark placeholders to PostgreSQL placeholders. The
// scanner leaves quoted text, comments, dollar-quoted strings, and JSONB
// operators untouched. JSONB existence operators between two operands are
// distinguished from value placeholders; backend-native SQL remains preferable
// for expressions whose intent is ambiguous.
func (b Backend) Rebind(query string) string {
	if b != BackendPostgreSQL {
		return query
	}
	tokens := scanRebindTokens(query)
	var out strings.Builder
	last := 0
	argument := 0
	for index, token := range tokens {
		if token.kind != rebindQuestion || isJSONBQuestion(query, tokens, index) {
			continue
		}
		argument++
		out.WriteString(query[last:token.start])
		out.WriteByte('$')
		out.WriteString(strconv.Itoa(argument))
		last = token.end
	}
	if argument == 0 {
		return query
	}
	out.WriteString(query[last:])
	return out.String()
}

// QuoteIdentifier quotes one SQL identifier. It does not accept a dotted
// name as a single identifier; callers must quote each part separately.
func QuoteIdentifier(identifier string) (string, error) {
	if identifier == "" {
		return "", fmt.Errorf("SQL identifier must not be empty")
	}
	if strings.ContainsRune(identifier, '\x00') {
		return "", fmt.Errorf("SQL identifier contains a NUL byte")
	}
	if strings.Contains(identifier, ".") {
		return "", fmt.Errorf("SQL identifier %q must be quoted one part at a time", identifier)
	}
	return `"` + strings.ReplaceAll(identifier, `"`, `""`) + `"`, nil
}

type rebindTokenKind uint8

const (
	rebindOperand rebindTokenKind = iota
	rebindKeyword
	rebindPunctuation
	rebindOperator
	rebindQuestion
)

type rebindToken struct {
	kind       rebindTokenKind
	start, end int
}

// scanRebindTokens is a deliberately small SQL lexer, not a validator. It
// identifies only the lexical regions that can contain a question mark and
// enough neighboring tokens to distinguish the PostgreSQL JSONB operators.
func scanRebindTokens(query string) []rebindToken {
	tokens := make([]rebindToken, 0, len(query)/4)
	for index := 0; index < len(query); {
		ch := query[index]
		if isSQLSpace(ch) {
			index++
			continue
		}
		if hasPrefixAt(query, index, "--") {
			index += 2
			for index < len(query) && query[index] != '\n' {
				index++
			}
			continue
		}
		if hasPrefixAt(query, index, "/*") {
			index = skipBlockComment(query, index)
			continue
		}
		switch ch {
		case '\'', '"', '`':
			end := scanQuoted(query, index, ch, ch == '\'' && hasEscapeStringPrefix(query, index))
			tokens = append(tokens, rebindToken{kind: rebindOperand, start: index, end: end})
			index = end
			continue
		case '$':
			if delimiter, ok := dollarQuoteDelimiter(query, index); ok {
				end := len(query)
				if closing := strings.Index(query[index+len(delimiter):], delimiter); closing >= 0 {
					end = index + len(delimiter) + closing + len(delimiter)
				}
				tokens = append(tokens, rebindToken{kind: rebindOperand, start: index, end: end})
				index = end
				continue
			}
			if index+1 < len(query) && isDigit(query[index+1]) {
				end := index + 2
				for end < len(query) && isDigit(query[end]) {
					end++
				}
				tokens = append(tokens, rebindToken{kind: rebindOperand, start: index, end: end})
				index = end
				continue
			}
		}
		if isIdentStart(ch) {
			end := index + 1
			for end < len(query) && isIdentPart(query[end]) {
				end++
			}
			kind := rebindOperand
			if isSQLKeyword(query[index:end]) {
				kind = rebindKeyword
			}
			tokens = append(tokens, rebindToken{kind: kind, start: index, end: end})
			index = end
			continue
		}
		if isDigit(ch) {
			end := index + 1
			for end < len(query) && (isDigit(query[end]) || query[end] == '.') {
				end++
			}
			tokens = append(tokens, rebindToken{kind: rebindOperand, start: index, end: end})
			index = end
			continue
		}
		if ch == '?' {
			if index+1 < len(query) && (query[index+1] == '|' || query[index+1] == '&') {
				tokens = append(tokens, rebindToken{kind: rebindOperator, start: index, end: index + 2})
				index += 2
			} else {
				tokens = append(tokens, rebindToken{kind: rebindQuestion, start: index, end: index + 1})
				index++
			}
			continue
		}
		if ch == ')' || ch == ']' {
			tokens = append(tokens, rebindToken{kind: rebindOperand, start: index, end: index + 1})
			index++
			continue
		}
		if isSQLPunctuation(ch) {
			tokens = append(tokens, rebindToken{kind: rebindPunctuation, start: index, end: index + 1})
			index++
			continue
		}
		if isSQLOperator(ch) {
			end := index + 1
			for end < len(query) && isSQLOperator(query[end]) {
				end++
			}
			tokens = append(tokens, rebindToken{kind: rebindOperator, start: index, end: end})
			index = end
			continue
		}
		tokens = append(tokens, rebindToken{kind: rebindPunctuation, start: index, end: index + 1})
		index++
	}
	return tokens
}

func isJSONBQuestion(query string, tokens []rebindToken, index int) bool {
	if index == 0 || index+1 >= len(tokens) {
		return false
	}
	previous := tokens[index-1]
	next := tokens[index+1]
	if !isRebindOperand(previous) {
		return false
	}
	// In "payload ? ?", the first question is the JSONB operator and
	// the second is the value placeholder. Other operand/operand pairs
	// are the ordinary existence-operator form, as in payload ? 'key'.
	return isRebindOperand(next) || next.kind == rebindQuestion
}

func isRebindOperand(token rebindToken) bool {
	return token.kind == rebindOperand
}

func skipBlockComment(query string, start int) int {
	depth := 1
	index := start + 2
	for index < len(query) && depth > 0 {
		switch {
		case hasPrefixAt(query, index, "/*"):
			depth++
			index += 2
		case hasPrefixAt(query, index, "*/"):
			depth--
			index += 2
		default:
			index++
		}
	}
	return index
}

func scanQuoted(query string, start int, quote byte, backslashEscapes bool) int {
	for index := start + 1; index < len(query); index++ {
		if backslashEscapes && query[index] == '\\' {
			index++
			continue
		}
		if query[index] != quote {
			continue
		}
		if index+1 < len(query) && query[index+1] == quote {
			index++
			continue
		}
		return index + 1
	}
	return len(query)
}

func hasEscapeStringPrefix(query string, quote int) bool {
	if quote > 0 && (query[quote-1] == 'E' || query[quote-1] == 'e') &&
		(quote == 1 || !isIdentPart(query[quote-2])) {
		return true
	}
	return quote >= 2 && query[quote-1] == '&' && (query[quote-2] == 'U' || query[quote-2] == 'u') &&
		(quote == 2 || !isIdentPart(query[quote-3]))
}

func dollarQuoteDelimiter(query string, start int) (string, bool) {
	if start >= len(query) || query[start] != '$' {
		return "", false
	}
	index := start + 1
	if index < len(query) && query[index] == '$' {
		return "$$", true
	}
	if index >= len(query) || !isIdentStart(query[index]) {
		return "", false
	}
	index++
	for index < len(query) && isTagPart(query[index]) {
		index++
	}
	if index < len(query) && query[index] == '$' {
		return query[start : index+1], true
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
	return ch == '_' || ch >= 0x80 || ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z'
}

func isIdentPart(ch byte) bool {
	return isIdentStart(ch) || isDigit(ch) || ch == '$'
}

func isTagPart(ch byte) bool {
	return isIdentStart(ch) || isDigit(ch)
}

func isDigit(ch byte) bool { return ch >= '0' && ch <= '9' }

func isSQLPunctuation(ch byte) bool {
	switch ch {
	case '(', '[', ',', ';', '.':
		return true
	default:
		return false
	}
}

func isSQLOperator(ch byte) bool {
	switch ch {
	case '+', '-', '*', '/', '%', '=', '<', '>', '!', '~', '^', '&', '|', '`', '#', ':':
		return true
	default:
		return false
	}
}

func isSQLKeyword(value string) bool {
	_, ok := sqlKeywords[strings.ToUpper(value)]
	return ok
}

var sqlKeywords = map[string]struct{}{
	"ALL": {}, "AND": {}, "ANY": {}, "AS": {}, "ASC": {}, "BEGIN": {},
	"BY": {}, "CASE": {}, "CAST": {}, "COLLATE": {}, "CONSTRAINT": {},
	"CREATE": {}, "CROSS": {}, "DEFAULT": {}, "DELETE": {}, "DESC": {},
	"DISTINCT": {}, "ELSE": {}, "END": {}, "EXCEPT": {}, "EXISTS": {},
	"FALSE": {}, "FOR": {}, "FOREIGN": {}, "FROM": {}, "FULL": {},
	"GROUP": {}, "HAVING": {}, "IN": {}, "INNER": {}, "INSERT": {},
	"INTERSECT": {}, "INTO": {}, "IS": {}, "JOIN": {}, "KEY": {},
	"LEFT": {}, "LIKE": {}, "LIMIT": {}, "NOT": {}, "NULL": {},
	"OFFSET": {}, "ON": {}, "OR": {}, "ORDER": {}, "OUTER": {},
	"PRIMARY": {}, "RECURSIVE": {}, "REFERENCES": {}, "RETURNING": {},
	"RIGHT": {}, "SELECT": {}, "SET": {}, "SOME": {}, "TABLE": {},
	"THEN": {}, "TRUE": {}, "UNION": {}, "UPDATE": {}, "USING": {},
	"VALUES": {}, "WHEN": {}, "WHERE": {}, "WITH": {},
}
