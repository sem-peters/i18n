package reference

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/storage/postgres"
	"github.com/sempeters/i18n/internal/storage/sqlite"
)

// BackendOps is the per-backend initial-load/snapshot/restore/compaction/
// fresh-size machinery of one leg. The compaction procedures implement
// docs/contract/benchmark-profile-v1.json databaseCompaction exactly:
//   - sqlite: PRAGMA wal_checkpoint(TRUNCATE), VACUUM, ANALYZE, PRAGMA optimize
//     over a quiesced, closed pool; bytes included are the main database, -wal
//     and -journal files (-shm, backups and temporary staging excluded).
//   - postgres: VACUUM (FULL, ANALYZE) every user table plus CHECKPOINT over a
//     quiesced pool (vacuum runs outside any transaction); the size function is
//     pg_database_size(targetDatabase).
//
// Reset between runs is always a snapshot RESTORE, never a regeneration.
type BackendOps interface {
	// Name is "sqlite" or "postgres".
	Name() string
	// PrepareInitial resets the initial-load database (drops stale state).
	PrepareInitial(ctx context.Context) error
	// OpenInitial opens the initial-load database and applies the production
	// migrations (first use only).
	OpenInitial(ctx context.Context) (*contract.Handle, error)
	// CloseInitial closes the initial-load pool.
	CloseInitial(ctx context.Context) error
	// Snapshot seals the pristine initial state (called once after the
	// initial load, with the initial pool still open).
	Snapshot(ctx context.Context) error
	// Restore resets the working database to the pristine snapshot (called
	// before every run — a restore, never a regeneration).
	Restore(ctx context.Context) error
	// OpenWork opens the restored working database (no migrations: the
	// restored state already carries them).
	OpenWork(ctx context.Context) (*contract.Handle, error)
	// CloseWork closes the working pool.
	CloseWork(ctx context.Context) error
	// WorkDB returns the working pool for administrative reads.
	WorkDB() *sql.DB
	// Compact runs the profile compaction procedure over the quiesced working
	// database and returns the post-compaction database size in bytes plus the
	// procedure string.
	Compact(ctx context.Context) (sizeBytes int64, procedure string, err error)
	// BuildFresh builds the equivalent freshly loaded desired-state database
	// (identical migrations, indexes and desired-state data via the same load
	// path), compacts it with the same procedure, and records its identity.
	BuildFresh(ctx context.Context, load func(ctx context.Context, handle *contract.Handle) error) error
	// FreshSize returns the fresh database's CURRENT size in bytes (re-measured
	// at call time — postgres internal statistics maintenance can drift
	// pg_database_size by a few bytes between runs, and the current size is the
	// honest comparison basis) plus the method string publishing the build-time
	// size, the current size and the drift. Backend-level stability checks
	// (sqlite: whole-file SHA-256; postgres: translation_values row count)
	// still fail closed on content changes.
	FreshSize(ctx context.Context) (sizeBytes int64, method string, err error)
	// OpenFresh opens a read handle on the fresh desired-state database so the
	// adapter can verify its logical content against the generated expected
	// state by independent reads (ADR-0059 D-05).
	OpenFresh(ctx context.Context) (*contract.Handle, error)
	// CloseFresh closes the fresh database handle.
	CloseFresh(ctx context.Context) error
}

// ---------------------------------------------------------------------------
// SQLite
// ---------------------------------------------------------------------------

// sqliteOps implements BackendOps over fixed database files under a leg
// directory: work.db (initial load target, then the measured working
// database), snapshot.db (the pristine initial state, immutable for the leg —
// the holder process keeps it open), fresh.db (the equivalent freshly loaded
// desired-state database).
type sqliteOps struct {
	dir       string
	workPath  string
	snapPath  string
	freshPath string
	initial   *contract.Handle
	work      *contract.Handle
	fresh     *contract.Handle
	freshSize int64
	freshHash string
}

// NewSQLiteOps creates the sqlite backend operations rooted at dir.
func NewSQLiteOps(dir string) *sqliteOps {
	return &sqliteOps{
		dir:       dir,
		workPath:  filepath.Join(dir, "work.db"),
		snapPath:  filepath.Join(dir, "snapshot.db"),
		freshPath: filepath.Join(dir, "fresh.db"),
	}
}

// SnapshotPath returns the immutable snapshot file path (the holder process
// keeps this file open for the leg duration).
func (o *sqliteOps) SnapshotPath() string { return o.snapPath }

func (o *sqliteOps) Name() string { return "sqlite" }

// openFile opens one sqlite file with the production driver.
func openFile(ctx context.Context, path string) (*contract.Handle, error) {
	handle, err := sqlite.Open(ctx, contract.Config{
		Backend: contract.BackendSQLite,
		DSN:     "file:" + filepath.ToSlash(path),
	})
	if err != nil {
		return nil, fmt.Errorf("reference: open sqlite %q: %w", path, err)
	}
	return handle, nil
}

func (o *sqliteOps) PrepareInitial(ctx context.Context) error {
	for _, path := range []string{o.workPath, o.snapPath, o.freshPath} {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		for _, suffix := range []string{"-wal", "-journal", "-shm"} {
			_ = os.Remove(path + suffix)
		}
	}
	return nil
}

func (o *sqliteOps) OpenInitial(ctx context.Context) (*contract.Handle, error) {
	if o.initial != nil {
		return o.initial, nil
	}
	handle, err := openFile(ctx, o.workPath)
	if err != nil {
		return nil, err
	}
	if err := migrations.Migrate(ctx, handle.DB, handle.Backend); err != nil {
		_ = handle.CloseContext(context.Background())
		return nil, fmt.Errorf("reference: initial migrate: %w", err)
	}
	o.initial = handle
	return handle, nil
}

func (o *sqliteOps) CloseInitial(ctx context.Context) error {
	if o.initial == nil {
		return nil
	}
	err := o.initial.CloseContext(ctx)
	o.initial = nil
	return err
}

// Snapshot checkpoints and closes the initial pool, then copies work.db to the
// immutable snapshot.db.
func (o *sqliteOps) Snapshot(ctx context.Context) error {
	if o.initial == nil {
		return fmt.Errorf("reference: snapshot requires an open initial pool")
	}
	if _, err := o.initial.DB.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		return fmt.Errorf("reference: snapshot checkpoint: %w", err)
	}
	if err := o.CloseInitial(ctx); err != nil {
		return fmt.Errorf("reference: snapshot close: %w", err)
	}
	if err := copyFile(o.workPath, o.snapPath); err != nil {
		return fmt.Errorf("reference: snapshot copy: %w", err)
	}
	for _, suffix := range []string{"-wal", "-journal", "-shm"} {
		_ = os.Remove(o.snapPath + suffix)
		_ = os.Remove(o.workPath + suffix)
	}
	return nil
}

// Restore replaces work.db with a fresh copy of snapshot.db (a restore, never
// a regeneration) and removes stale sidecars.
func (o *sqliteOps) Restore(ctx context.Context) error {
	if err := o.CloseWork(ctx); err != nil {
		return fmt.Errorf("reference: restore close: %w", err)
	}
	for _, suffix := range []string{"-wal", "-journal", "-shm"} {
		_ = os.Remove(o.workPath + suffix)
	}
	if err := copyFile(o.snapPath, o.workPath); err != nil {
		return fmt.Errorf("reference: restore copy: %w", err)
	}
	return nil
}

func (o *sqliteOps) OpenWork(ctx context.Context) (*contract.Handle, error) {
	if o.work != nil {
		return o.work, nil
	}
	handle, err := openFile(ctx, o.workPath)
	if err != nil {
		return nil, err
	}
	o.work = handle
	return handle, nil
}

func (o *sqliteOps) CloseWork(ctx context.Context) error {
	if o.work == nil {
		return nil
	}
	err := o.work.CloseContext(ctx)
	o.work = nil
	return err
}

func (o *sqliteOps) WorkDB() *sql.DB {
	if o.work == nil {
		return nil
	}
	return o.work.DB
}

// compactFile runs the profile sqlite procedure over one quiesced database
// file and returns the included byte count (main + -wal + -journal).
func compactFile(ctx context.Context, path string) (int64, error) {
	handle, err := openFile(ctx, path)
	if err != nil {
		return 0, err
	}
	statements := []string{
		"PRAGMA wal_checkpoint(TRUNCATE)",
		"VACUUM",
		"ANALYZE",
		"PRAGMA optimize",
	}
	for _, statement := range statements {
		if _, err := handle.DB.ExecContext(ctx, statement); err != nil {
			_ = handle.CloseContext(context.Background())
			return 0, fmt.Errorf("reference: compact %q: %w", statement, err)
		}
	}
	if err := handle.CloseContext(ctx); err != nil {
		return 0, fmt.Errorf("reference: compact close cleanly: %w", err)
	}
	var size int64
	for _, candidate := range []string{path, path + "-wal", path + "-journal"} {
		info, err := os.Stat(candidate)
		if err == nil {
			size += info.Size()
		} else if !os.IsNotExist(err) {
			return 0, fmt.Errorf("reference: stat %q: %w", candidate, err)
		}
	}
	return size, nil
}

// Compact runs the profile sqlite procedure over the quiesced working database.
func (o *sqliteOps) Compact(ctx context.Context) (int64, string, error) {
	if err := o.CloseWork(ctx); err != nil {
		return 0, "", fmt.Errorf("reference: compact close: %w", err)
	}
	size, err := compactFile(ctx, o.workPath)
	if err != nil {
		return 0, "", err
	}
	procedure := "PRAGMA wal_checkpoint(TRUNCATE); VACUUM; ANALYZE; PRAGMA optimize (quiesced closed pool); bytes = main database + -wal + -journal (-shm, backups, temporary staging excluded) per benchmark-profile-v1.json databaseCompaction.sqlite"
	return size, procedure, nil
}

// BuildFresh loads the desired state into a fresh database file (identical
// migrations and indexes via the same load path), compacts it with the same
// procedure, and records its size and content hash.
func (o *sqliteOps) BuildFresh(ctx context.Context, load func(ctx context.Context, handle *contract.Handle) error) error {
	for _, path := range []string{o.freshPath, o.freshPath + "-wal", o.freshPath + "-journal", o.freshPath + "-shm"} {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	handle, err := openFile(ctx, o.freshPath)
	if err != nil {
		return err
	}
	if err := migrations.Migrate(ctx, handle.DB, handle.Backend); err != nil {
		_ = handle.CloseContext(context.Background())
		return fmt.Errorf("reference: fresh migrate: %w", err)
	}
	if err := load(ctx, handle); err != nil {
		_ = handle.CloseContext(context.Background())
		return fmt.Errorf("reference: fresh load: %w", err)
	}
	if err := handle.CloseContext(ctx); err != nil {
		return fmt.Errorf("reference: fresh close: %w", err)
	}
	size, err := compactFile(ctx, o.freshPath)
	if err != nil {
		return fmt.Errorf("reference: fresh compact: %w", err)
	}
	hash, err := hashFile(o.freshPath)
	if err != nil {
		return err
	}
	o.freshSize = size
	o.freshHash = hash
	return nil
}

// FreshSize verifies the fresh database file is unchanged (whole-file SHA-256
// and size — a file cannot drift the way postgres statistics do) and returns
// its current size.
func (o *sqliteOps) FreshSize(ctx context.Context) (int64, string, error) {
	if o.freshSize <= 0 || o.freshHash == "" {
		return 0, "", fmt.Errorf("reference: fresh database not built")
	}
	hash, err := hashFile(o.freshPath)
	if err != nil {
		return 0, "", err
	}
	if hash != o.freshHash {
		return 0, "", fmt.Errorf("reference: fresh database changed since build (hash mismatch)")
	}
	var size int64
	for _, candidate := range []string{o.freshPath, o.freshPath + "-wal", o.freshPath + "-journal"} {
		info, err := os.Stat(candidate)
		if err == nil {
			size += info.Size()
		}
	}
	if size != o.freshSize {
		return 0, "", fmt.Errorf("reference: fresh database size changed since build (%d != %d)", size, o.freshSize)
	}
	method := "equivalent freshly loaded desired-state database built once per leg (identical migrations, indexes and desired-state data via the same bulk-load path), compacted with the same profile procedure; per-run verification re-hashes the fresh database file (SHA-256 unchanged) and re-measures its size at check time (build " +
		fmt.Sprintf("%d", o.freshSize) + " bytes, current " + fmt.Sprintf("%d", size) + " bytes, drift 0); logical content additionally verified per run by the adapter against the generated desired state (independent reads)"
	return size, method, nil
}

// OpenFresh opens a read handle on the fresh desired-state database file.
func (o *sqliteOps) OpenFresh(ctx context.Context) (*contract.Handle, error) {
	if o.fresh != nil {
		return o.fresh, nil
	}
	handle, err := openFile(ctx, o.freshPath)
	if err != nil {
		return nil, err
	}
	o.fresh = handle
	return handle, nil
}

// CloseFresh closes the fresh database handle.
func (o *sqliteOps) CloseFresh(ctx context.Context) error {
	if o.fresh == nil {
		return nil
	}
	err := o.fresh.CloseContext(ctx)
	o.fresh = nil
	return err
}

// ---------------------------------------------------------------------------
// PostgreSQL
// ---------------------------------------------------------------------------

// Postgres database names are fixed per leg (the leg's server is dedicated to
// the benchmark).
const (
	PostgresSnapDatabase  = "bench_snap"
	PostgresWorkDatabase  = "bench_run"
	PostgresFreshDatabase = "bench_fresh"
)

// postgresOps implements BackendOps over dedicated databases on the leg's
// PostgreSQL server: bench_snap (pristine initial state, sealed after load and
// used only as a CREATE DATABASE ... TEMPLATE source), bench_run (the measured
// working database, recreated from bench_snap before every run), bench_fresh
// (the equivalent freshly loaded desired-state database, built once).
type postgresOps struct {
	adminDSN   string
	workDSN    string
	initial    *contract.Handle
	work       *contract.Handle
	fresh      *contract.Handle
	admin      *sql.DB
	freshSize  int64
	freshCount int64
}

// NewPostgresOps creates the postgres backend operations. adminDSN must point
// at the server's administrative database with a role allowed to create and
// drop databases (the dedicated benchmark container's superuser).
func NewPostgresOps(adminDSN string) *postgresOps {
	base := strings.TrimRight(adminDSN, "/")
	return &postgresOps{
		adminDSN: adminDSN,
		workDSN:  replaceDSNDatabase(base, PostgresWorkDatabase),
	}
}

// replaceDSNDatabase swaps the database path component of a postgres DSN.
func replaceDSNDatabase(dsn, database string) string {
	if idx := strings.Index(dsn, "://"); idx >= 0 {
		rest := dsn[idx+3:]
		if slash := strings.Index(rest, "/"); slash >= 0 {
			tail := rest[slash+1:]
			if q := strings.Index(tail, "?"); q >= 0 {
				return dsn[:idx+3] + rest[:slash+1] + database + tail[q:]
			}
			return dsn[:idx+3] + rest[:slash+1] + database
		}
	}
	return dsn
}

func (o *postgresOps) Name() string { return "postgres" }

func (o *postgresOps) adminDB(ctx context.Context) (*sql.DB, error) {
	if o.admin != nil {
		return o.admin, nil
	}
	handle, err := postgres.Open(ctx, contract.Config{Backend: contract.BackendPostgreSQL, DSN: o.adminDSN})
	if err != nil {
		return nil, fmt.Errorf("reference: open postgres admin: %w", err)
	}
	o.admin = handle.DB
	return o.admin, nil
}

func (o *postgresOps) execAdmin(ctx context.Context, query string) error {
	db, err := o.adminDB(ctx)
	if err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, query); err != nil {
		return fmt.Errorf("reference: postgres admin %q: %w", query, err)
	}
	return nil
}

func (o *postgresOps) PrepareInitial(ctx context.Context) error {
	if err := o.execAdmin(ctx, "DROP DATABASE IF EXISTS "+PostgresSnapDatabase+" WITH (FORCE)"); err != nil {
		return err
	}
	if err := o.execAdmin(ctx, "DROP DATABASE IF EXISTS "+PostgresWorkDatabase+" WITH (FORCE)"); err != nil {
		return err
	}
	if err := o.execAdmin(ctx, "DROP DATABASE IF EXISTS "+PostgresFreshDatabase+" WITH (FORCE)"); err != nil {
		return err
	}
	return o.execAdmin(ctx, "CREATE DATABASE "+PostgresSnapDatabase)
}

func (o *postgresOps) OpenInitial(ctx context.Context) (*contract.Handle, error) {
	if o.initial != nil {
		return o.initial, nil
	}
	dsn := replaceDSNDatabase(strings.TrimRight(o.adminDSN, "/"), PostgresSnapDatabase)
	handle, err := postgres.Open(ctx, contract.Config{Backend: contract.BackendPostgreSQL, DSN: dsn})
	if err != nil {
		return nil, fmt.Errorf("reference: open postgres initial: %w", err)
	}
	if err := migrations.Migrate(ctx, handle.DB, handle.Backend); err != nil {
		_ = handle.CloseContext(context.Background())
		return nil, fmt.Errorf("reference: initial migrate: %w", err)
	}
	o.initial = handle
	return handle, nil
}

func (o *postgresOps) CloseInitial(ctx context.Context) error {
	if o.initial == nil {
		return nil
	}
	err := o.initial.CloseContext(ctx)
	o.initial = nil
	return err
}

// Snapshot seals bench_snap: the initial pool is closed and the database is
// henceforth used only as a CREATE DATABASE ... TEMPLATE source.
func (o *postgresOps) Snapshot(ctx context.Context) error {
	return o.CloseInitial(ctx)
}

// Restore recreates bench_run as a TEMPLATE copy of bench_snap (a restore,
// never a regeneration).
func (o *postgresOps) Restore(ctx context.Context) error {
	if err := o.CloseWork(ctx); err != nil {
		return fmt.Errorf("reference: restore close: %w", err)
	}
	if err := o.execAdmin(ctx, "DROP DATABASE IF EXISTS "+PostgresWorkDatabase+" WITH (FORCE)"); err != nil {
		return err
	}
	return o.execAdmin(ctx, "CREATE DATABASE "+PostgresWorkDatabase+" TEMPLATE "+PostgresSnapDatabase)
}

func (o *postgresOps) OpenWork(ctx context.Context) (*contract.Handle, error) {
	if o.work != nil {
		return o.work, nil
	}
	handle, err := postgres.Open(ctx, contract.Config{Backend: contract.BackendPostgreSQL, DSN: o.workDSN})
	if err != nil {
		return nil, fmt.Errorf("reference: open postgres work: %w", err)
	}
	o.work = handle
	return handle, nil
}

func (o *postgresOps) CloseWork(ctx context.Context) error {
	if o.work == nil {
		return nil
	}
	err := o.work.CloseContext(ctx)
	o.work = nil
	return err
}

func (o *postgresOps) WorkDB() *sql.DB {
	if o.work == nil {
		return nil
	}
	return o.work.DB
}

// vacuumDatabase runs the profile postgres compaction over one database and
// returns its pg_database_size.
func (o *postgresOps) vacuumDatabase(ctx context.Context, dsn, database string) (int64, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return 0, fmt.Errorf("reference: open vacuum connection: %w", err)
	}
	defer func() { _ = db.Close() }()
	rows, err := db.QueryContext(ctx, "SELECT tablename FROM pg_tables WHERE schemaname = 'public' ORDER BY tablename")
	if err != nil {
		return 0, fmt.Errorf("reference: list user tables: %w", err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return 0, err
		}
		tables = append(tables, name)
	}
	_ = rows.Close()
	if len(tables) == 0 {
		return 0, fmt.Errorf("reference: no user tables found in %s", database)
	}
	for _, table := range tables {
		quoted := `"` + strings.ReplaceAll(table, `"`, `""`) + `"`
		if _, err := db.ExecContext(ctx, "VACUUM (FULL, ANALYZE) "+quoted); err != nil {
			return 0, fmt.Errorf("reference: vacuum full %q: %w", table, err)
		}
	}
	if _, err := db.ExecContext(ctx, "CHECKPOINT"); err != nil {
		return 0, fmt.Errorf("reference: checkpoint: %w", err)
	}
	admin, err := o.adminDB(ctx)
	if err != nil {
		return 0, err
	}
	var size int64
	if err := admin.QueryRowContext(ctx, "SELECT pg_database_size($1)", database).Scan(&size); err != nil {
		return 0, fmt.Errorf("reference: pg_database_size: %w", err)
	}
	return size, nil
}

// Compact runs the profile postgres procedure over the quiesced working
// database.
func (o *postgresOps) Compact(ctx context.Context) (int64, string, error) {
	if err := o.CloseWork(ctx); err != nil {
		return 0, "", fmt.Errorf("reference: compact close: %w", err)
	}
	size, err := o.vacuumDatabase(ctx, o.workDSN, PostgresWorkDatabase)
	if err != nil {
		return 0, "", err
	}
	procedure := "VACUUM (FULL, ANALYZE) every user table (public schema, TOAST-backed included) outside any transaction over the quiesced pool; CHECKPOINT; size = pg_database_size(" + PostgresWorkDatabase + ") per benchmark-profile-v1.json databaseCompaction.postgresql"
	return size, procedure, nil
}

// BuildFresh creates bench_fresh, migrates and loads the desired state into it
// through the same load path, compacts it with the same procedure, and records
// its size and value row count.
func (o *postgresOps) BuildFresh(ctx context.Context, load func(ctx context.Context, handle *contract.Handle) error) error {
	if err := o.execAdmin(ctx, "DROP DATABASE IF EXISTS "+PostgresFreshDatabase+" WITH (FORCE)"); err != nil {
		return err
	}
	if err := o.execAdmin(ctx, "CREATE DATABASE "+PostgresFreshDatabase); err != nil {
		return err
	}
	freshDSN := replaceDSNDatabase(strings.TrimRight(o.adminDSN, "/"), PostgresFreshDatabase)
	handle, err := postgres.Open(ctx, contract.Config{Backend: contract.BackendPostgreSQL, DSN: freshDSN})
	if err != nil {
		return fmt.Errorf("reference: open fresh: %w", err)
	}
	if err := migrations.Migrate(ctx, handle.DB, handle.Backend); err != nil {
		_ = handle.CloseContext(context.Background())
		return fmt.Errorf("reference: fresh migrate: %w", err)
	}
	if err := load(ctx, handle); err != nil {
		_ = handle.CloseContext(context.Background())
		return fmt.Errorf("reference: fresh load: %w", err)
	}
	if err := handle.CloseContext(ctx); err != nil {
		return fmt.Errorf("reference: fresh close: %w", err)
	}
	size, err := o.vacuumDatabase(ctx, freshDSN, PostgresFreshDatabase)
	if err != nil {
		return fmt.Errorf("reference: fresh compact: %w", err)
	}
	freshAdmin, err := sql.Open("pgx", freshDSN)
	if err != nil {
		return err
	}
	defer func() { _ = freshAdmin.Close() }()
	var count int64
	if err := freshAdmin.QueryRowContext(ctx, "SELECT count(*) FROM translation_values").Scan(&count); err != nil {
		return fmt.Errorf("reference: fresh count: %w", err)
	}
	o.freshSize = size
	o.freshCount = count
	return nil
}

// FreshSize re-measures the fresh database's CURRENT size at call time and
// verifies its logical content is unchanged (translation_values row count).
// postgres internal statistics maintenance (autovacuum/autoanalyze) can drift
// pg_database_size by a few bytes between build and check — that drift is
// published in the method string (build size, current size, drift) and the
// CURRENT size is the honest ratio denominator; only logical content changes
// fail closed. The adapter additionally verifies both fresh environments'
// content hashes against the generated desired state on every run.
func (o *postgresOps) FreshSize(ctx context.Context) (int64, string, error) {
	if o.freshSize <= 0 {
		return 0, "", fmt.Errorf("reference: fresh database not built")
	}
	admin, err := o.adminDB(ctx)
	if err != nil {
		return 0, "", err
	}
	var size int64
	if err := admin.QueryRowContext(ctx, "SELECT pg_database_size($1)", PostgresFreshDatabase).Scan(&size); err != nil {
		return 0, "", err
	}
	freshDSN := replaceDSNDatabase(strings.TrimRight(o.adminDSN, "/"), PostgresFreshDatabase)
	freshAdmin, err := sql.Open("pgx", freshDSN)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = freshAdmin.Close() }()
	var count int64
	if err := freshAdmin.QueryRowContext(ctx, "SELECT count(*) FROM translation_values").Scan(&count); err != nil {
		return 0, "", err
	}
	if count != o.freshCount {
		return 0, "", fmt.Errorf("reference: fresh database content changed since build (%d != %d values)", count, o.freshCount)
	}
	drift := size - o.freshSize
	method := "equivalent freshly loaded desired-state database built once per leg (identical migrations, indexes and desired-state data via the same bulk-load path), compacted with the same profile procedure; size re-measured at check time via pg_database_size (build " +
		fmt.Sprintf("%d", o.freshSize) + " bytes, current " + fmt.Sprintf("%d", size) + " bytes, drift " + fmt.Sprintf("%+d", drift) +
		" bytes from postgres internal statistics maintenance; translation_values row count unchanged at " + fmt.Sprintf("%d", count) +
		"); logical content additionally verified per run by the adapter against the generated desired state (independent reads of both environments)"
	return size, method, nil
}

// OpenFresh opens a read handle on the fresh desired-state database.
func (o *postgresOps) OpenFresh(ctx context.Context) (*contract.Handle, error) {
	if o.fresh != nil {
		return o.fresh, nil
	}
	freshDSN := replaceDSNDatabase(strings.TrimRight(o.adminDSN, "/"), PostgresFreshDatabase)
	handle, err := postgres.Open(ctx, contract.Config{Backend: contract.BackendPostgreSQL, DSN: freshDSN})
	if err != nil {
		return nil, fmt.Errorf("reference: open fresh: %w", err)
	}
	o.fresh = handle
	return handle, nil
}

// CloseFresh closes the fresh database handle.
func (o *postgresOps) CloseFresh(ctx context.Context) error {
	if o.fresh == nil {
		return nil
	}
	err := o.fresh.CloseContext(ctx)
	o.fresh = nil
	return err
}

// ---------------------------------------------------------------------------
// shared file helpers
// ---------------------------------------------------------------------------

// copyFile copies src to dst (truncating).
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// hashFile returns the SHA-256 of one file.
func hashFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}
