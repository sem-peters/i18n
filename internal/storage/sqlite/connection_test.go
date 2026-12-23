package sqlite

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"testing"
)

type sqliteContextKey struct{}

type fakeSQLiteConn struct {
	statement driver.Stmt
}

func (c *fakeSQLiteConn) Prepare(string) (driver.Stmt, error) { return c.statement, nil }
func (c *fakeSQLiteConn) Close() error                        { return nil }
func (c *fakeSQLiteConn) Begin() (driver.Tx, error)           { return nil, errors.New("not implemented") }

type fakeSQLiteStatement struct {
	rows              driver.Rows
	execErr           error
	queryErr          error
	closeErr          error
	execContext       context.Context
	queryContext      context.Context
	execContextCalls  int
	queryContextCalls int
	legacyExecCalls   int
	legacyQueryCalls  int
	closeCalls        int
}

func (s *fakeSQLiteStatement) Close() error {
	s.closeCalls++
	return s.closeErr
}
func (s *fakeSQLiteStatement) NumInput() int { return 0 }
func (s *fakeSQLiteStatement) Exec([]driver.Value) (driver.Result, error) {
	s.legacyExecCalls++
	return nil, errors.New("legacy Exec called")
}
func (s *fakeSQLiteStatement) Query([]driver.Value) (driver.Rows, error) {
	s.legacyQueryCalls++
	return nil, errors.New("legacy Query called")
}
func (s *fakeSQLiteStatement) ExecContext(ctx context.Context, _ []driver.NamedValue) (driver.Result, error) {
	s.execContextCalls++
	s.execContext = ctx
	return driver.RowsAffected(0), s.execErr
}
func (s *fakeSQLiteStatement) QueryContext(ctx context.Context, _ []driver.NamedValue) (driver.Rows, error) {
	s.queryContextCalls++
	s.queryContext = ctx
	return s.rows, s.queryErr
}

type fakeSQLiteRows struct {
	value    driver.Value
	closeErr error
	read     bool
	closed   int
}

func (r *fakeSQLiteRows) Columns() []string { return []string{"value"} }
func (r *fakeSQLiteRows) Close() error {
	r.closed++
	return r.closeErr
}
func (r *fakeSQLiteRows) Next(dest []driver.Value) error {
	if r.read {
		return io.EOF
	}
	r.read = true
	if len(dest) != 1 {
		return errors.New("unexpected destination size")
	}
	dest[0] = r.value
	return nil
}

func TestExecSQLiteContextAndCloseErrors(t *testing.T) {
	execErr := errors.New("exec failed")
	closeErr := errors.New("statement close failed")
	statement := &fakeSQLiteStatement{execErr: execErr, closeErr: closeErr}
	connection := &fakeSQLiteConn{statement: statement}
	ctx := context.WithValue(context.Background(), sqliteContextKey{}, "forwarded")

	err := execSQLite(ctx, connection, "PRAGMA foreign_keys = ON")
	if !errors.Is(err, execErr) || !errors.Is(err, closeErr) {
		t.Fatalf("exec error = %v, want exec and close errors", err)
	}
	if statement.execContextCalls != 1 || statement.legacyExecCalls != 0 {
		t.Fatalf("ExecContext calls = %d, legacy calls = %d", statement.execContextCalls, statement.legacyExecCalls)
	}
	if statement.execContext == nil || statement.execContext.Value(sqliteContextKey{}) != "forwarded" {
		t.Fatal("ExecContext did not receive the caller context")
	}
	if statement.closeCalls != 1 {
		t.Fatalf("statement Close calls = %d, want 1", statement.closeCalls)
	}
}

func TestQuerySQLiteValueContextAndCloseErrors(t *testing.T) {
	statementCloseErr := errors.New("statement close failed")
	rowsCloseErr := errors.New("rows close failed")
	rows := &fakeSQLiteRows{value: int64(7), closeErr: rowsCloseErr}
	statement := &fakeSQLiteStatement{rows: rows, closeErr: statementCloseErr}
	connection := &fakeSQLiteConn{statement: statement}
	ctx := context.WithValue(context.Background(), sqliteContextKey{}, "forwarded")

	value, err := querySQLiteValue(ctx, connection, "PRAGMA foreign_keys")
	if value != int64(7) {
		t.Fatalf("value = %#v, want 7", value)
	}
	if !errors.Is(err, statementCloseErr) || !errors.Is(err, rowsCloseErr) {
		t.Fatalf("query error = %v, want statement and rows close errors", err)
	}
	if statement.queryContextCalls != 1 || statement.legacyQueryCalls != 0 {
		t.Fatalf("QueryContext calls = %d, legacy calls = %d", statement.queryContextCalls, statement.legacyQueryCalls)
	}
	if statement.queryContext == nil || statement.queryContext.Value(sqliteContextKey{}) != "forwarded" {
		t.Fatal("QueryContext did not receive the caller context")
	}
	if statement.closeCalls != 1 || rows.closed != 1 {
		t.Fatalf("close calls: statement=%d rows=%d, want one each", statement.closeCalls, rows.closed)
	}
}

func TestSQLiteHelpersReplaceNilContext(t *testing.T) {
	statement := &fakeSQLiteStatement{rows: &fakeSQLiteRows{value: int64(1)}}
	connection := &fakeSQLiteConn{statement: statement}
	//nolint:staticcheck // Intentionally verify the defensive nil-context fallback.
	if err := execSQLite(nil, connection, "PRAGMA foreign_keys = ON"); err != nil {
		t.Fatalf("exec with nil context: %v", err)
	}
	if statement.execContext == nil {
		t.Fatal("ExecContext received a nil context")
	}
	//nolint:staticcheck // Intentionally verify the defensive nil-context fallback.
	if _, err := querySQLiteValue(nil, connection, "PRAGMA foreign_keys"); err != nil {
		t.Fatalf("query with nil context: %v", err)
	}
	if statement.queryContext == nil {
		t.Fatal("QueryContext received a nil context")
	}
}
