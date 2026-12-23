package translationapi

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/translations"
	moderncsqlite "modernc.org/sqlite"
)

// P3-001 round-1 MAJOR-1/MAJOR-2/MAJOR-4 verification: these tests count the
// SQL statements the export read path executes INSIDE its repeatable-read
// transaction, at the database/sql driver seam, over the full mounted HTTP
// stack (real migrated SQLite, real credentials, real grants, real engine).
//
// The count is taken at the driver's Prepare entry point because the
// modernc.org/sqlite connection implements neither driver.ExecerContext nor
// driver.QueryerContext, so database/sql reaches every logical statement —
// inside or outside a transaction — through exactly one Prepare call. The
// wrapper deliberately implements no Exec/Query fast path and no
// ConnPrepareContext, so Prepare remains the single count point; Begin,
// BeginTx, ResetSession, and Ping delegate to preserve the driver's exact
// interface behavior.
//
// The pinned counts (P3-001 round-2 read path):
//
//   - complete-environment export: 6 in-transaction statements (application
//     revisions, environment content revision, ordered locales, namespace
//     slugs, one set-based keys read, one set-based values read) — CONSTANT
//     in the namespace count, where round 1 paid 7+2N (MAJOR-1) with 3-6
//     redundant existence re-checks (MAJOR-2);
//   - single-namespace export: 7 (the same reads plus the per-namespace
//     content revision);
//   - conditional 304 short-circuit: 4 (environment) / 5 (namespace) — the
//     revision vector only, with ZERO content-table statements, where round
//     1 re-read and re-marshaled the entire body for a 304 (MAJOR-4).

// statementCounter accumulates driver-level statement counts. total counts
// every prepared statement; inTx counts only statements prepared while the
// connection is inside a transaction; contentInTx counts the in-transaction
// statements that read the translation_keys or translation_values tables.
type statementCounter struct {
	total       atomic.Int64
	inTx        atomic.Int64
	contentInTx atomic.Int64
}

func (c *statementCounter) reset() {
	c.total.Store(0)
	c.inTx.Store(0)
	c.contentInTx.Store(0)
}

// countingDriver delegates to a real modernc sqlite Driver and wraps every
// connection it opens.
type countingDriver struct {
	inner   driver.Driver
	counter *statementCounter
}

func (d *countingDriver) Open(name string) (driver.Conn, error) {
	conn, err := d.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return &countingConn{inner: conn, counter: d.counter}, nil
}

// countingConn wraps one driver connection. inTx tracks whether the
// connection is inside a transaction; database/sql never uses a connection
// concurrently, so the flag is exact.
type countingConn struct {
	inner   driver.Conn
	counter *statementCounter
	inTx    atomic.Bool
}

func (c *countingConn) count(query string) {
	c.counter.total.Add(1)
	if !c.inTx.Load() {
		return
	}
	c.counter.inTx.Add(1)
	if strings.Contains(query, "translation_keys") || strings.Contains(query, "translation_values") {
		c.counter.contentInTx.Add(1)
	}
}

// Prepare is the single statement count point (see the file comment).
func (c *countingConn) Prepare(query string) (driver.Stmt, error) {
	c.count(query)
	return c.inner.Prepare(query)
}

func (c *countingConn) Close() error { return c.inner.Close() }

func (c *countingConn) Begin() (driver.Tx, error) {
	tx, err := c.inner.Begin()
	if err != nil {
		return nil, err
	}
	c.inTx.Store(true)
	return &countingTx{inner: tx, conn: c}, nil
}

// BeginTx delegates to the inner connection's ConnBeginTx so isolation and
// read-only options behave exactly as they do on the unwrapped driver.
func (c *countingConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	beginner, ok := c.inner.(driver.ConnBeginTx)
	if !ok {
		return c.Begin()
	}
	tx, err := beginner.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	c.inTx.Store(true)
	return &countingTx{inner: tx, conn: c}, nil
}

// ResetSession preserves the inner connection's session-reset behavior on
// pool reuse.
func (c *countingConn) ResetSession(ctx context.Context) error {
	if resetter, ok := c.inner.(driver.SessionResetter); ok {
		return resetter.ResetSession(ctx)
	}
	return nil
}

// Ping preserves the inner connection's ping behavior (not counted: it is
// not a statement).
func (c *countingConn) Ping(ctx context.Context) error {
	if pinger, ok := c.inner.(driver.Pinger); ok {
		return pinger.Ping(ctx)
	}
	return nil
}

// countingTx clears the connection's in-transaction flag at the boundary.
type countingTx struct {
	inner driver.Tx
	conn  *countingConn
}

func (t *countingTx) Commit() error {
	t.conn.inTx.Store(false)
	return t.inner.Commit()
}

func (t *countingTx) Rollback() error {
	t.conn.inTx.Store(false)
	return t.inner.Rollback()
}

var (
	registerCountingDriverMu sync.Mutex
	registerCountingDriverN  int
)

// registerCountingDriver registers a fresh counting driver under a unique
// name and returns the name for contract.Config.DriverName.
func registerCountingDriver(t testing.TB, counter *statementCounter) string {
	t.Helper()
	registerCountingDriverMu.Lock()
	defer registerCountingDriverMu.Unlock()
	registerCountingDriverN++
	name := fmt.Sprintf("sqlite-statement-count-%d", registerCountingDriverN)
	sql.Register(name, &countingDriver{inner: &moderncsqlite.Driver{}, counter: counter})
	return name
}

// seedExportStatementContent writes one key with two values through the real
// service so the export has content rows to read.
func seedExportStatementContent(t testing.TB, fixture *routesFixture, namespace, key string) {
	t.Helper()
	bg := context.Background()
	for _, locale := range []string{"en", "de"} {
		_, err := fixture.service.PutValue(bg, fixture.actor, translations.PutValueCommand{
			ApplicationSlug: fixture.application.Slug,
			EnvironmentSlug: "dev",
			NamespaceSlug:   namespace,
			Key:             key,
			Locale:          locale,
			Value:           "value-" + locale,
			IdempotencyKey:  fixture.nextKey(),
		})
		if err != nil {
			t.Fatalf("seed value %s/%s/%s: %v", namespace, key, locale, err)
		}
	}
}

// TestExportStatementCounts pins the in-transaction statement counts of the
// P3-001 round-2 export read path (MAJOR-1 set-based reads, MAJOR-2
// skip-check existence reads, MAJOR-4 conditional short-circuit).
func TestExportStatementCounts(t *testing.T) {
	counter := &statementCounter{}
	fixture := newRoutesFixtureWithConfig(t, contract.Config{
		Backend:      contract.BackendSQLite,
		Directory:    t.TempDir(),
		DriverName:   registerCountingDriver(t, counter),
		MaxOpenConns: 1,
	})
	app := fixture.application.Slug
	envPath := "/v1/applications/" + app + "/environments/dev/export"
	nsPath := "/v1/applications/" + app + "/environments/dev/namespaces/app/export"

	// The routes fixture seeds only the "app" namespace — add a second
	// namespace with content so the environment export spans two namespaces.
	namespaces := domain.NewNamespaceStore(fixture.db, contract.BackendSQLite)
	if _, err := namespaces.Add(context.Background(), fixture.application.ID, "admin", "Name admin"); err != nil {
		t.Fatalf("add namespace admin: %v", err)
	}
	seedExportStatementContent(t, fixture, "app", "hello")
	seedExportStatementContent(t, fixture, "admin", "title")

	get := func(path string, headers map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, "https://example.test"+path, nil)
		request.RemoteAddr = "203.0.113.10:12345"
		request.Header.Set("Authorization", "Bearer "+fixture.secret)
		for name, value := range headers {
			request.Header.Set(name, value)
		}
		recorder := httptest.NewRecorder()
		fixture.handler.ServeHTTP(recorder, request)
		return recorder
	}

	// Warm every cache outside the measured requests (the engine decision
	// cache and the handler's export validator cache) so the measured
	// requests take their steady-state paths.
	if recorder := get(envPath, nil); recorder.Code != http.StatusOK {
		t.Fatalf("warm-up export: status %d (body %s)", recorder.Code, recorder.Body.String())
	}

	// 1. Complete-environment export over TWO namespaces: exactly 6
	//    in-transaction statements, 2 of them content reads. Round 1 paid
	//    7+2N here (11 for two namespaces) plus redundant existence checks.
	counter.reset()
	recorder := get(envPath, nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("environment export: status %d (body %s)", recorder.Code, recorder.Body.String())
	}
	if got := counter.inTx.Load(); got != 6 {
		t.Errorf("environment export in-tx statements = %d, want 6 (constant in the namespace count)", got)
	}
	if got := counter.contentInTx.Load(); got != 2 {
		t.Errorf("environment export in-tx content statements = %d, want 2 (one keys read + one values read)", got)
	}
	envTotal := counter.total.Load()

	// 2. Adding a third namespace with content must NOT move the count: the
	//    set-based reads are constant in N (MAJOR-1's N+1 is gone).
	if _, err := namespaces.Add(context.Background(), fixture.application.ID, "zeta", "Name zeta"); err != nil {
		t.Fatalf("add namespace zeta: %v", err)
	}
	seedExportStatementContent(t, fixture, "zeta", "extra")
	counter.reset()
	recorder = get(envPath, nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("environment export after namespace add: status %d (body %s)", recorder.Code, recorder.Body.String())
	}
	if got := counter.inTx.Load(); got != 6 {
		t.Errorf("environment export with 3 namespaces in-tx statements = %d, want 6 (no N+1)", got)
	}

	// 3. Single-namespace export: 7 in-transaction statements (the vector
	//    reads plus the per-namespace content revision plus the two
	//    set-based content reads).
	counter.reset()
	recorder = get(nsPath, nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("namespace export: status %d (body %s)", recorder.Code, recorder.Body.String())
	}
	if got := counter.inTx.Load(); got != 7 {
		t.Errorf("namespace export in-tx statements = %d, want 7", got)
	}
	if got := counter.contentInTx.Load(); got != 2 {
		t.Errorf("namespace export in-tx content statements = %d, want 2", got)
	}

	// 4. Conditional short-circuit (MAJOR-4): with the validator cache warm,
	//    a current If-None-Match answers 304 after reading ONLY the revision
	//    vector — 4 in-transaction statements and ZERO content-table reads —
	//    instead of re-reading and re-marshaling the whole body.
	warm := get(envPath, nil)
	if warm.Code != http.StatusOK {
		t.Fatalf("cache-warming export: status %d", warm.Code)
	}
	etag := warm.Header().Get("ETag")
	if etag == "" {
		t.Fatalf("cache-warming export emitted no ETag")
	}
	counter.reset()
	conditional := get(envPath, map[string]string{"If-None-Match": etag})
	if conditional.Code != http.StatusNotModified {
		t.Fatalf("conditional export: status %d, want 304 (body %s)", conditional.Code, conditional.Body.String())
	}
	if got := counter.inTx.Load(); got != 4 {
		t.Errorf("conditional 304 in-tx statements = %d, want 4 (revision vector only)", got)
	}
	if got := counter.contentInTx.Load(); got != 0 {
		t.Errorf("conditional 304 in-tx content statements = %d, want 0 (no content re-read)", got)
	}
	if got := counter.total.Load(); got >= envTotal {
		t.Errorf("conditional 304 total statements = %d, want fewer than the full export's %d", got, envTotal)
	}

	// 5. The namespace conditional short-circuit reads 5 vector statements
	//    (the vector plus the per-namespace content revision) and no content.
	nsWarm := get(nsPath, nil)
	if nsWarm.Code != http.StatusOK {
		t.Fatalf("namespace cache-warming export: status %d", nsWarm.Code)
	}
	counter.reset()
	nsConditional := get(nsPath, map[string]string{"If-None-Match": nsWarm.Header().Get("ETag")})
	if nsConditional.Code != http.StatusNotModified {
		t.Fatalf("namespace conditional export: status %d, want 304", nsConditional.Code)
	}
	if got := counter.inTx.Load(); got != 5 {
		t.Errorf("namespace conditional 304 in-tx statements = %d, want 5", got)
	}
	if got := counter.contentInTx.Load(); got != 0 {
		t.Errorf("namespace conditional 304 in-tx content statements = %d, want 0", got)
	}

	// 6. A STALE validator must still pay the full read and answer 200 with
	//    the new coherent body — the short-circuit never answers a stale
	//    validator from cache. The cost is the vector probe (4) plus the
	//    full read (6): the probe's cache hit establishes the vector is
	//    unchanged, but the 200 response still needs the body bytes, which
	//    only the full read produces.
	counter.reset()
	stale := get(envPath, map[string]string{"If-None-Match": `"v1-ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"`})
	if stale.Code != http.StatusOK {
		t.Fatalf("stale-validator export: status %d, want 200", stale.Code)
	}
	if got := counter.inTx.Load(); got != 10 {
		t.Errorf("stale-validator export in-tx statements = %d, want 10 (4 vector probe + 6 full read)", got)
	}
}
