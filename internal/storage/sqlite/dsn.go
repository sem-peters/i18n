package sqlite

import (
	"fmt"
	"net/url"
	"strings"
)

type sqliteTargetKind uint8

const (
	sqliteFileBacked sqliteTargetKind = iota
	sqliteMemoryPrivate
	sqliteMemoryShared
)

type sqliteTarget struct {
	dsn  string
	kind sqliteTargetKind
}

// normalizeSQLiteDSN adds connection-scoped invariants without opening a
// database. In particular, a leading '?' is rejected instead of being passed
// to SQLite as a filename in the process working directory.
func normalizeSQLiteDSN(raw string) (sqliteTarget, error) {
	if raw == "" {
		return sqliteTarget{}, fmt.Errorf("SQLite DSN must name a file-backed database or an explicit memory target")
	}
	if strings.HasPrefix(raw, "?") {
		return sqliteTarget{}, fmt.Errorf("invalid SQLite DSN: query separator must follow a database name")
	}

	base := raw
	rawQuery := ""
	if question := strings.IndexByte(raw, '?'); question >= 0 {
		base = raw[:question]
		rawQuery = raw[question+1:]
	}
	if base == "" {
		return sqliteTarget{}, fmt.Errorf("invalid SQLite DSN: empty database name")
	}
	query, err := url.ParseQuery(rawQuery)
	if err != nil {
		return sqliteTarget{}, fmt.Errorf("parse SQLite DSN query: %w", err)
	}

	kind := sqliteFileBacked
	if base == ":memory:" {
		kind = sqliteMemoryPrivate
	} else if strings.HasPrefix(base, "file:") {
		name := strings.TrimPrefix(base, "file:")
		modeMemory := strings.EqualFold(query.Get("mode"), "memory")
		shared := strings.EqualFold(query.Get("cache"), "shared")
		switch {
		case name == ":memory:" || modeMemory:
			kind = sqliteMemoryPrivate
			if shared {
				kind = sqliteMemoryShared
			}
		case name == "":
			// SQLite treats an empty file: name as a temporary database. It
			// cannot provide the required persistent WAL invariant.
			return sqliteTarget{}, fmt.Errorf("SQLite temporary databases do not support the required WAL invariant")
		}
	}
	if kind == sqliteMemoryPrivate && strings.EqualFold(query.Get("cache"), "shared") {
		kind = sqliteMemoryShared
	}

	// Set both the canonical keys and remove their aliases: modernc gives an
	// alias precedence over the primary key. Explicit shorthands are applied
	// after _pragma values, so conflicting supplied pragmas cannot silently
	// disable the required connection invariants.
	query.Set("_journal_mode", "WAL")
	query.Set("_foreign_keys", "1")
	query.Set("_busy_timeout", "5000")
	query.Set("_txlock", "immediate")
	query.Del("_journal")
	query.Del("_fk")
	query.Del("_timeout")

	return sqliteTarget{dsn: base + "?" + query.Encode(), kind: kind}, nil
}
