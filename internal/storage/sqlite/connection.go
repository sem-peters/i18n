package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	moderncsqlite "modernc.org/sqlite"
)

const (
	sqliteBusyTimeoutMS = 5000
	sqliteJournalWAL    = "wal"
	sqliteJournalMemory = "memory"
)

// openSQLitePool wraps every physical connection with invariant verification.
// The DSN shorthands apply the settings before the connection is returned;
// the explicit PRAGMAs also protect custom database/sql drivers that do not
// implement those shorthands.
func openSQLitePool(driverName string, target sqliteTarget) (*sql.DB, error) {
	var (
		base driver.Connector
		err  error
	)
	if driverName == DriverName {
		base, err = moderncsqlite.NewConnector(target.dsn)
	} else {
		// database/sql does not expose a driver registry lookup. Opening a
		// pool without using it obtains the registered driver without creating
		// a physical connection; Close releases that empty pool immediately.
		var registered *sql.DB
		registered, err = sql.Open(driverName, target.dsn)
		if err == nil {
			registeredDriver := registered.Driver()
			_ = registered.Close()
			if contextDriver, ok := registeredDriver.(driver.DriverContext); ok {
				base, err = contextDriver.OpenConnector(target.dsn)
			} else {
				base = &plainSQLiteConnector{driver: registeredDriver, dsn: target.dsn}
			}
		}
	}
	if err != nil {
		return nil, err
	}
	return sql.OpenDB(&verifySQLiteConnector{
		base:   base,
		memory: target.kind != sqliteFileBacked,
	}), nil
}

type plainSQLiteConnector struct {
	driver driver.Driver
	dsn    string
}

func (c *plainSQLiteConnector) Connect(ctx context.Context) (driver.Conn, error) {
	ctx = nonNilSQLiteContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	connection, err := c.driver.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		_ = connection.Close()
		return nil, err
	}
	return connection, nil
}

func (c *plainSQLiteConnector) Driver() driver.Driver { return c.driver }

type verifySQLiteConnector struct {
	base   driver.Connector
	memory bool
}

func (c *verifySQLiteConnector) Connect(ctx context.Context) (driver.Conn, error) {
	ctx = nonNilSQLiteContext(ctx)
	connection, err := c.base.Connect(ctx)
	if err != nil {
		return nil, err
	}
	if err := verifySQLiteConnection(ctx, connection, c.memory); err != nil {
		_ = connection.Close()
		return nil, fmt.Errorf("verify SQLite connection invariants: %w", err)
	}
	return connection, nil
}

func (c *verifySQLiteConnector) Driver() driver.Driver { return c.base.Driver() }

func verifySQLiteConnection(ctx context.Context, connection driver.Conn, memory bool) error {
	ctx = nonNilSQLiteContext(ctx)
	if err := execSQLite(ctx, connection, fmt.Sprintf("PRAGMA busy_timeout = %d", sqliteBusyTimeoutMS)); err != nil {
		return fmt.Errorf("enable busy_timeout: %w", err)
	}
	if err := execSQLite(ctx, connection, "PRAGMA foreign_keys = ON"); err != nil {
		return fmt.Errorf("enable foreign_keys: %w", err)
	}
	// WAL is persistent for file-backed databases. SQLite reports "memory"
	// for an in-memory target instead; that explicit, verified exception is
	// never accepted for a file-backed target.
	if err := execSQLite(ctx, connection, "PRAGMA journal_mode = WAL"); err != nil {
		return fmt.Errorf("enable WAL journal mode: %w", err)
	}
	journalMode, err := querySQLiteValue(ctx, connection, "PRAGMA journal_mode")
	if err != nil {
		return fmt.Errorf("read journal_mode: %w", err)
	}
	expectedJournal := sqliteJournalWAL
	if memory {
		expectedJournal = sqliteJournalMemory
	}
	if !strings.EqualFold(sqliteValueString(journalMode), expectedJournal) {
		return fmt.Errorf("journal_mode = %q, want %q", sqliteValueString(journalMode), expectedJournal)
	}
	foreignKeys, err := querySQLiteValue(ctx, connection, "PRAGMA foreign_keys")
	if err != nil {
		return fmt.Errorf("read foreign_keys: %w", err)
	}
	if sqliteValueString(foreignKeys) != "1" {
		return fmt.Errorf("foreign_keys = %q, want 1", sqliteValueString(foreignKeys))
	}
	busyTimeout, err := querySQLiteValue(ctx, connection, "PRAGMA busy_timeout")
	if err != nil {
		return fmt.Errorf("read busy_timeout: %w", err)
	}
	busyMS, err := strconv.Atoi(sqliteValueString(busyTimeout))
	if err != nil || busyMS != sqliteBusyTimeoutMS {
		return fmt.Errorf("busy_timeout = %q, want %d", sqliteValueString(busyTimeout), sqliteBusyTimeoutMS)
	}
	return nil
}

func execSQLite(ctx context.Context, connection driver.Conn, query string) (returnErr error) {
	ctx = nonNilSQLiteContext(ctx)
	if execer, ok := connection.(driver.ExecerContext); ok {
		_, err := execer.ExecContext(ctx, query, nil)
		return err
	}
	statement, err := prepareSQLiteStatement(ctx, connection, query)
	if err != nil {
		return err
	}
	defer func() {
		returnErr = errors.Join(returnErr, statement.Close())
	}()
	if contextStatement, ok := statement.(driver.StmtExecContext); ok {
		_, err = contextStatement.ExecContext(ctx, nil)
		return err
	}
	_, err = execSQLiteLegacy(statement)
	return err
}

func prepareSQLiteStatement(ctx context.Context, connection driver.Conn, query string) (driver.Stmt, error) {
	if preparer, ok := connection.(driver.ConnPrepareContext); ok {
		return preparer.PrepareContext(ctx, query)
	}
	return connection.Prepare(query)
}

func execSQLiteLegacy(statement driver.Stmt) (driver.Result, error) {
	//nolint:staticcheck // Keep compatibility with drivers that only implement driver.Stmt.
	return statement.Exec(nil)
}

func querySQLiteValue(ctx context.Context, connection driver.Conn, query string) (result driver.Value, returnErr error) {
	ctx = nonNilSQLiteContext(ctx)
	var (
		rows driver.Rows
		err  error
	)
	if queryer, ok := connection.(driver.QueryerContext); ok {
		rows, err = queryer.QueryContext(ctx, query, nil)
	} else {
		var statement driver.Stmt
		statement, err = prepareSQLiteStatement(ctx, connection, query)
		if err == nil {
			defer func() {
				returnErr = errors.Join(returnErr, statement.Close())
			}()
			rows, err = querySQLiteStatement(ctx, statement)
		}
	}
	if err != nil {
		return nil, err
	}
	if rows == nil {
		return nil, fmt.Errorf("query returned nil rows")
	}
	defer func() {
		returnErr = errors.Join(returnErr, rows.Close())
	}()
	if columns := rows.Columns(); len(columns) != 1 {
		return nil, fmt.Errorf("query returned %d columns, want 1", len(columns))
	}
	values := make([]driver.Value, 1)
	if err := rows.Next(values); err != nil {
		if err == io.EOF {
			return nil, fmt.Errorf("query returned no rows")
		}
		return nil, err
	}
	return values[0], nil
}

func querySQLiteStatement(ctx context.Context, statement driver.Stmt) (driver.Rows, error) {
	if contextStatement, ok := statement.(driver.StmtQueryContext); ok {
		return contextStatement.QueryContext(ctx, nil)
	}
	return querySQLiteLegacy(statement)
}

func querySQLiteLegacy(statement driver.Stmt) (driver.Rows, error) {
	//nolint:staticcheck // Keep compatibility with drivers that only implement driver.Stmt.
	return statement.Query(nil)
}

func nonNilSQLiteContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func sqliteValueString(value driver.Value) string {
	switch typed := value.(type) {
	case string:
		return typed
	case []byte:
		return string(typed)
	case int64:
		return strconv.FormatInt(typed, 10)
	case int:
		return strconv.Itoa(typed)
	case bool:
		if typed {
			return "1"
		}
		return "0"
	case nil:
		return ""
	default:
		return fmt.Sprint(typed)
	}
}
