package conformance

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/snapshotfile"
	"github.com/sempeters/i18n/internal/translations"
)

// SnapshotFilesSuite is the executable mapping for
// `make conformance SUITE=snapshot_files` (implementation plan P3-002, REQ
// API-003, SEC-004). It proves the disk-backed export snapshot management
// layered on top of P3-001: consistent reads materialize access-controlled,
// bounded temporary files; the database transaction is released before
// streaming; and temporary files are cleaned up on success, error, and client
// disconnect — on every selected backend leg.
//
// Each case injects an explicit snapshotfile.Manager (fresh private root,
// controlled bounds) into the real translations service through
// newP2_009Fixture, then drives the real production export endpoints over
// HTTP (and, where file inspection before cleanup is required, the service
// directly), so the evidence covers the actual materialization path rather
// than a double.
func SnapshotFilesSuite() Suite {
	return Suite{
		Name: "snapshot_files",
		Cases: []Case{
			{Name: "materialized_file_access_controlled", Requirements: []string{"API-003"}, Run: snapshotFileAccessControlled},
			{Name: "temp_storage_limits_enforced", Requirements: []string{"API-003", "SEC-004"}, Run: snapshotFileBoundsEnforced},
			{Name: "cleanup_on_success", Requirements: []string{"API-003"}, Run: snapshotFileCleanupOnSuccess},
			{Name: "cleanup_on_error", Requirements: []string{"API-003"}, Run: snapshotFileCleanupOnError},
			{Name: "cleanup_on_client_disconnect", Requirements: []string{"API-003"}, Run: snapshotFileCleanupOnDisconnect},
			{Name: "transaction_released_before_streaming", Requirements: []string{"API-003"}, Run: snapshotFileTransactionReleasedBeforeStreaming},
			{Name: "streamed_export_byte_coherent", Requirements: []string{"API-003", "API-002"}, Run: snapshotFileStreamedByteCoherent},
			{Name: "gzip_chunked_wire_and_content_length", Requirements: []string{"API-003", "API-002"}, Run: snapshotFileGzipChunkedWire},
		},
	}
}

// newSnapshotFilesFixture builds the standard export fixture with an explicit
// snapshot file manager rooted in a fresh private directory, so the case
// controls the bounds and can inspect the root and the live reservations. The
// appSlug must be unique within the case's database (nested subtests share
// one).
func newSnapshotFilesFixture(t *testing.T, ctx *Context, bounds snapshotfile.Bounds, appSlug string) (*p2_009Fixture, *snapshotfile.Manager, domain.Application, string, http.Handler) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "snapshots")
	manager, err := snapshotfile.NewManager(root, bounds)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	fixture := newP2_009Fixture(t, ctx, manager)
	application, secret, handler := fixture.setupExportApp(t, ctx, appSlug)
	return fixture, manager, application, secret, handler
}

// serviceReaderActor returns a service-level Actor holding content.read on the
// application, for the cases that call the export service directly (to inspect
// a materialized file before the HTTP layer would clean it up). The email is
// derived from the application slug so nested subtests sharing one database
// (which require unique application slugs) also get unique user emails.
func serviceReaderActor(t *testing.T, fixture *p2_009Fixture, application domain.Application) translations.Actor {
	t.Helper()
	user := fixture.createUser(t, "snapshot-reader-"+application.Slug+"@example.com", "correct-horse-battery-staple")
	fixture.grant(t, application.ID, user.ID, domain.ScopeContentRead)
	return translations.Actor{Subject: authz.Subject{Kind: authz.SubjectUser, ID: user.ID}}
}

// seedLargeExport writes enough content that the canonical export body exceeds
// typical kernel socket buffers (loopback buffers can autotune to several
// MiB), so a disconnecting or slow client applies real backpressure to the
// streaming handler and the handler is genuinely mid-stream on disconnect.
func seedLargeExport(t *testing.T, ctx *Context, fixture *p2_009Fixture, handler http.Handler, secret, app string) {
	t.Helper()
	// 24 keys x 1 MiB values ~= 24 MiB of payload (plain ASCII values, so the
	// canonical JSON body is approximately the same size) — comfortably beyond
	// loopback socket buffers.
	big := strings.Repeat("x", domain.MaxTranslationValueBytes)
	for index := 0; index < 24; index++ {
		key := fmt.Sprintf("bulk.key.%02d", index)
		fixture.seedValue(t, ctx, handler, secret, app, "dev", "app", key, "en", big)
	}
}

// waitForNoLiveFiles polls until the manager reports no live snapshot files
// (cleanup ran) or the timeout elapses.
func waitForNoLiveFiles(t *testing.T, manager *snapshotfile.Manager, timeout time.Duration, context string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if manager.LiveFiles() == 0 && manager.LiveBytes() == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s: snapshot files not cleaned up (live files %d, bytes %d)",
		context, manager.LiveFiles(), manager.LiveBytes())
}

// snapshotFileAccessControlled proves API-003's access-control rule on the real
// service path: the materialized snapshot file is mode 0600 inside the
// manager's mode-0700 private root (never world-readable), and Cleanup removes
// it and releases the manager's reservations.
func snapshotFileAccessControlled(t *testing.T, ctx *Context) {
	const app = "acme"
	fixture, manager, application, secret, handler := newSnapshotFilesFixture(t, ctx, snapshotfile.Bounds{}, app)
	fixture.seedDeterministicContent(t, ctx, handler, secret, app)
	actor := serviceReaderActor(t, fixture, application)

	materialized, err := fixture.service.ExportSnapshotFile(context.Background(), actor,
		translations.ExportCommand{ApplicationSlug: app, EnvironmentSlug: "dev"},
		translations.ExportFormatJSON)
	if err != nil {
		t.Fatalf("ExportSnapshotFile: %v", err)
	}
	path := materialized.Path()

	rootInfo, err := os.Stat(manager.Dir())
	if err != nil {
		t.Fatalf("stat manager root: %v", err)
	}
	if got := rootInfo.Mode().Perm(); got != 0o700 {
		t.Fatalf("manager root mode = %o, want 0700", got)
	}
	fileInfo, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat materialized file: %v", err)
	}
	if got := fileInfo.Mode().Perm(); got != 0o600 {
		t.Fatalf("materialized file mode = %o, want 0600 (not world-readable)", got)
	}
	if filepath.Dir(path) != manager.Dir() {
		t.Fatalf("materialized file %q escaped the private root %q", path, manager.Dir())
	}
	if manager.LiveFiles() != 1 {
		t.Fatalf("live files = %d, want 1 while the handle is held", manager.LiveFiles())
	}

	if err := materialized.Cleanup(); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("file still exists after Cleanup: %v", err)
	}
	if manager.LiveFiles() != 0 || manager.LiveBytes() != 0 {
		t.Fatalf("reservations not released: %d files / %d bytes", manager.LiveFiles(), manager.LiveBytes())
	}
}

// snapshotFileBoundsEnforced proves the configurable temporary-storage limits
// (SEC-004) are enforced on the real export path: a per-file bound answers 413
// payload_too_large, open-file saturation answers a retryable 503 overloaded
// with Retry-After, and failed materializations clean up after themselves.
func snapshotFileBoundsEnforced(t *testing.T, ctx *Context) {
	t.Run("per_file_bound_413", func(t *testing.T) {
		const app = "acme"
		_, manager, _, secret, handler := newSnapshotFilesFixture(t, ctx,
			snapshotfile.Bounds{MaxFileBytes: 8, MaxTotalBytes: 1 << 20, MaxOpenFiles: 4}, app)
		recorder := getExport(t, handler, secret, exportEnvPath(app, "dev"), nil)
		if recorder.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413 payload_too_large (body %s)", recorder.Code, recorder.Body.String())
		}
		if envelope := decodeAPIError(t, recorder); envelope.Error.Code != "payload_too_large" {
			t.Fatalf("error code = %q, want payload_too_large", envelope.Error.Code)
		}
		waitForNoLiveFiles(t, manager, 5*time.Second, "per-file bound rejection")
	})

	t.Run("open_file_bound_503", func(t *testing.T) {
		const app = "acmeb"
		fixture, manager, application, secret, handler := newSnapshotFilesFixture(t, ctx,
			snapshotfile.Bounds{MaxFileBytes: 1 << 20, MaxTotalBytes: 1 << 22, MaxOpenFiles: 1}, app)
		actor := serviceReaderActor(t, fixture, application)
		// Occupy the single open-file slot with a held materialization.
		held, err := fixture.service.ExportSnapshotFile(context.Background(), actor,
			translations.ExportCommand{ApplicationSlug: app, EnvironmentSlug: "dev"},
			translations.ExportFormatJSON)
		if err != nil {
			t.Fatalf("ExportSnapshotFile (hold slot): %v", err)
		}
		defer func() { _ = held.Cleanup() }()

		recorder := getExport(t, handler, secret, exportEnvPath(app, "dev"), nil)
		if recorder.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503 overloaded (body %s)", recorder.Code, recorder.Body.String())
		}
		if envelope := decodeAPIError(t, recorder); envelope.Error.Code != "overloaded" {
			t.Fatalf("error code = %q, want overloaded", envelope.Error.Code)
		}
		if got := recorder.Header().Get("Retry-After"); got == "" {
			t.Fatalf("503 overloaded missing Retry-After header")
		}
		// The refused export leaked nothing: only the deliberately held file
		// remains live.
		if manager.LiveFiles() != 1 {
			t.Fatalf("live files = %d, want exactly the 1 held file (refused export leaked)", manager.LiveFiles())
		}
	})

	// P3-002 round-1 tests F2: the AGGREGATE temporary-storage bound
	// (ErrStorageExceeded) end-to-end. A held materialization consumes most of
	// the budget; a second export whose payload would push the aggregate over
	// MaxTotalBytes is refused with 503 overloaded, and once the held file is
	// cleaned up the budget is released and the same export succeeds.
	t.Run("aggregate_bound_503", func(t *testing.T) {
		const app = "acmec"
		// MaxTotalBytes (3 MiB) sits between one payload (~2 MiB) and two, so a
		// single materialization fits but two concurrent ones exceed the aggregate.
		fixture, manager, application, secret, handler := newSnapshotFilesFixture(t, ctx,
			snapshotfile.Bounds{MaxFileBytes: 16 << 20, MaxTotalBytes: 3 << 20, MaxOpenFiles: 4}, app)
		big := strings.Repeat("x", domain.MaxTranslationValueBytes)
		for _, key := range []string{"agg.key.a", "agg.key.b"} {
			fixture.seedValue(t, ctx, handler, secret, app, "dev", "app", key, "en", big)
		}
		actor := serviceReaderActor(t, fixture, application)

		// Hold one materialization open, consuming most of the aggregate budget.
		held, err := fixture.service.ExportSnapshotFile(context.Background(), actor,
			translations.ExportCommand{ApplicationSlug: app, EnvironmentSlug: "dev"},
			translations.ExportFormatJSON)
		if err != nil {
			t.Fatalf("ExportSnapshotFile (hold budget): %v", err)
		}
		heldBytes := manager.LiveBytes()
		if heldBytes <= 0 || heldBytes >= manager.Bounds().MaxTotalBytes {
			t.Fatalf("held bytes = %d, want within (0, %d)", heldBytes, manager.Bounds().MaxTotalBytes)
		}

		// The next export would push held+payload over the aggregate -> 503.
		recorder := getExport(t, handler, secret, exportEnvPath(app, "dev"), nil)
		if recorder.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503 overloaded (body %s)", recorder.Code, recorder.Body.String())
		}
		if envelope := decodeAPIError(t, recorder); envelope.Error.Code != "overloaded" {
			t.Fatalf("error code = %q, want overloaded", envelope.Error.Code)
		}
		// The refused export leaked nothing beyond the held file.
		if manager.LiveFiles() != 1 || manager.LiveBytes() != heldBytes {
			t.Fatalf("after refusal: live files %d bytes %d, want 1 / %d (held only)",
				manager.LiveFiles(), manager.LiveBytes(), heldBytes)
		}

		// Releasing the held file frees the budget; the same export now fits.
		if err := held.Cleanup(); err != nil {
			t.Fatalf("cleanup held: %v", err)
		}
		recorder = getExport(t, handler, secret, exportEnvPath(app, "dev"), nil)
		if recorder.Code != http.StatusOK {
			t.Fatalf("after releasing budget: status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
		}
		waitForNoLiveFiles(t, manager, 5*time.Second, "aggregate-bound release")
	})
}

// snapshotFileCleanupOnSuccess proves a successful HTTP export cleans up its
// temporary file: after the response completes, the manager reports no live
// files and the private root is empty.
func snapshotFileCleanupOnSuccess(t *testing.T, ctx *Context) {
	const app = "acme"
	fixture, manager, _, secret, handler := newSnapshotFilesFixture(t, ctx, snapshotfile.Bounds{}, app)
	fixture.seedDeterministicContent(t, ctx, handler, secret, app)
	recorder := getExport(t, handler, secret, exportEnvPath(app, "dev"), nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("export status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	waitForNoLiveFiles(t, manager, 5*time.Second, "successful export")
	entries, err := os.ReadDir(manager.Dir())
	if err != nil {
		t.Fatalf("read manager root: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("manager root not empty after success: %d entries", len(entries))
	}
}

// snapshotFileCleanupOnError proves a failed materialization (bound exceeded)
// cleans up its temporary file: the export errors and the manager reports no
// live files afterward.
func snapshotFileCleanupOnError(t *testing.T, ctx *Context) {
	const app = "acme"
	fixture, manager, _, secret, handler := newSnapshotFilesFixture(t, ctx,
		snapshotfile.Bounds{MaxFileBytes: 8, MaxTotalBytes: 1 << 20, MaxOpenFiles: 4}, app)
	fixture.seedDeterministicContent(t, ctx, handler, secret, app)
	recorder := getExport(t, handler, secret, exportEnvPath(app, "dev"), nil)
	if recorder.Code == http.StatusOK {
		t.Fatalf("export unexpectedly succeeded under a tiny bound")
	}
	waitForNoLiveFiles(t, manager, 5*time.Second, "failed export")
}

// snapshotFileCleanupOnDisconnect proves a client that disconnects mid-stream
// still leads to cleanup: the streaming handler's write fails and the deferred
// Cleanup removes the temporary file and releases reservations.
func snapshotFileCleanupOnDisconnect(t *testing.T, ctx *Context) {
	const app = "acme"
	fixture, manager, _, secret, handler := newSnapshotFilesFixture(t, ctx, snapshotfile.Bounds{}, app)
	seedLargeExport(t, ctx, fixture, handler, secret, app)

	server := httptest.NewServer(handler)
	defer server.Close()

	request, err := http.NewRequest(http.MethodGet, server.URL+exportEnvPath(app, "dev"), nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	request.Header.Set("Authorization", "Bearer "+secret)
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatalf("export request: %v", err)
	}
	if response.StatusCode != http.StatusOK {
		t.Fatalf("export status = %d, want 200", response.StatusCode)
	}
	// Read only the first byte, then disconnect without draining the body.
	buffer := make([]byte, 1)
	if _, err := io.ReadFull(response.Body, buffer); err != nil {
		t.Fatalf("read first byte: %v", err)
	}
	// The materialized file must still be live here: the body is larger than
	// the kernel socket buffer, so the handler is genuinely mid-stream (not
	// already finished via the success path) when the client disconnects.
	if manager.LiveFiles() != 1 {
		t.Fatalf("live files = %d after the first byte, want 1 (handler must be mid-stream for a meaningful disconnect)", manager.LiveFiles())
	}
	_ = response.Body.Close()
	server.CloseClientConnections()

	waitForNoLiveFiles(t, manager, 10*time.Second, "client disconnect")
}

// snapshotFileTransactionReleasedBeforeStreaming proves API-003's central
// guarantee on the real HTTP path: while a slow client is still reading the
// export body, the database transaction is already released, so a concurrent
// write proceeds immediately instead of blocking on the export's snapshot.
func snapshotFileTransactionReleasedBeforeStreaming(t *testing.T, ctx *Context) {
	const app = "acme"
	fixture, manager, _, secret, handler := newSnapshotFilesFixture(t, ctx, snapshotfile.Bounds{}, app)
	seedLargeExport(t, ctx, fixture, handler, secret, app)

	// Constrain the pool to a SINGLE connection (P3-002 round-1 tests F1) so
	// this is a real detector, not a weak one: PostgreSQL MVCC never blocks a
	// writer on a reader, so without the constraint a held export transaction
	// would not actually block the concurrent write. With one connection, a
	// read transaction still held during streaming would make the write block
	// on acquiring the connection; because ExportSnapshotFile commits its read
	// transaction before streaming, the connection is free and the write
	// proceeds. Applied AFTER seeding so the seed writes use the normal pool.
	// Precedent: application_creation_suite.go appCreationPoolExhaustionNoDeadlock.
	ctx.DB.SetMaxOpenConns(1)
	ctx.DB.SetMaxIdleConns(1)

	server := httptest.NewServer(handler)
	defer server.Close()
	client := server.Client()

	request, err := http.NewRequest(http.MethodGet, server.URL+exportEnvPath(app, "dev"), nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	request.Header.Set("Authorization", "Bearer "+secret)
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("export request: %v", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("export status = %d, want 200", response.StatusCode)
	}

	// Read a first chunk so the server is demonstrably mid-stream, then keep
	// the body open (the client reads slowly) while a concurrent write runs.
	buffer := make([]byte, 1024)
	if _, err := io.ReadFull(response.Body, buffer); err != nil {
		t.Fatalf("read first chunk: %v", err)
	}

	writeDone := make(chan error, 1)
	go func() {
		// A context deadline bounds the write so a genuinely held transaction
		// fails fast instead of hanging the test (same posture as the
		// pool-exhaustion precedent).
		writeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		writeRequest, err := http.NewRequestWithContext(writeCtx, http.MethodPut,
			server.URL+valuePath(app, "dev", "app", "during.stream", "en"),
			strings.NewReader(valueBodyJSON(t, "written-during-stream", nil)))
		if err != nil {
			writeDone <- err
			return
		}
		writeRequest.Header.Set("Authorization", "Bearer "+secret)
		writeRequest.Header.Set("Content-Type", "application/json")
		writeRequest.Header.Set("Idempotency-Key", fixture.nextKey(t, ctx))
		writeResponse, err := client.Do(writeRequest)
		if err != nil {
			writeDone <- err
			return
		}
		defer func() { _ = writeResponse.Body.Close() }()
		if writeResponse.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(writeResponse.Body)
			writeDone <- fmt.Errorf("concurrent write status %d: %s", writeResponse.StatusCode, body)
			return
		}
		writeDone <- nil
	}()

	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatalf("concurrent write during slow streaming failed (single-connection pool): %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("concurrent write blocked for 15s while the export was streaming; the database transaction was not released")
	}

	// Drain the rest so the handler finishes cleanly, then confirm cleanup.
	_, _ = io.Copy(io.Discard, response.Body)
	waitForNoLiveFiles(t, manager, 10*time.Second, "slow-stream completion")
}

// snapshotFileStreamedByteCoherent proves the disk-backed path preserves the
// P3-001 wire contract: the streamed body parses under the closed codec, the
// revision headers match the embedded vector, and the ETag recomputes from the
// actual streamed bytes (the same assertions snapshot_reads makes, now through
// the materialized-file path).
func snapshotFileStreamedByteCoherent(t *testing.T, ctx *Context) {
	const app = "acme"
	fixture, manager, _, secret, handler := newSnapshotFilesFixture(t, ctx, snapshotfile.Bounds{}, app)
	fixture.seedDeterministicContent(t, ctx, handler, secret, app)
	for _, format := range []exportFormatWire{wireJSON, wireNDJSON} {
		headers := map[string]string{}
		if format == wireNDJSON {
			headers["Accept"] = canonical.NDJSONMediaType
		}
		recorder := getExport(t, handler, secret, exportEnvPath(app, "dev"), headers)
		requireCoherentExport(t, recorder, format)
	}
	waitForNoLiveFiles(t, manager, 5*time.Second, "byte-coherent exports")
}

// seedIncompressibleContent writes pseudo-random hex values (valid UTF-8, ~4
// bits of entropy per character) so the gzip representation stays large enough
// to force chunked transfer coding on a real server — Go's http.Server only
// auto-sets Content-Length for bodies up to 2 KiB, and this payload's gzip body
// is far larger.
func seedIncompressibleContent(t *testing.T, ctx *Context, fixture *p2_009Fixture, handler http.Handler, secret, app string) {
	t.Helper()
	for index := 0; index < 4; index++ {
		var builder strings.Builder
		for counter := 0; builder.Len() < 8*1024; counter++ {
			sum := sha256.Sum256([]byte(fmt.Sprintf("%s/%d/%d", app, index, counter)))
			builder.WriteString(hex.EncodeToString(sum[:]))
		}
		fixture.seedValue(t, ctx, handler, secret, app, "dev", "app", fmt.Sprintf("noise.key.%d", index), "en", builder.String()[:8*1024])
	}
}

// snapshotFileGzipChunkedWire proves the gzip disk-backed path and pins the
// P3-002 round-1 wire change (tests F3): the identity representation carries an
// exact Content-Length while the gzip representation is streamed WITHOUT a
// Content-Length (chunked transfer coding), because its compressed length is
// only known once streaming compression completes. It also proves the gzip body
// round-trips to the exact identity bytes with the corresponding weak ETag.
func snapshotFileGzipChunkedWire(t *testing.T, ctx *Context) {
	const app = "acme"
	fixture, manager, _, secret, handler := newSnapshotFilesFixture(t, ctx, snapshotfile.Bounds{}, app)
	seedIncompressibleContent(t, ctx, fixture, handler, secret, app)
	path := exportEnvPath(app, "dev")

	// Identity representation: exact Content-Length equal to the body length.
	identity := getExport(t, handler, secret, path, nil)
	identityResult := requireCoherentExport(t, identity, wireJSON)
	identityBody := identity.Body.Bytes()
	if got := identity.Header().Get("Content-Length"); got != strconv.Itoa(len(identityBody)) {
		t.Fatalf("identity Content-Length = %q, want %d (exact body length)", got, len(identityBody))
	}

	// Gzip representation through the disk path: the handler streams it and
	// does NOT set Content-Length (the chunked wire change).
	gz := getExport(t, handler, secret, path, map[string]string{"Accept-Encoding": "gzip"})
	if gz.Code != http.StatusOK {
		t.Fatalf("gzip status = %d, want 200 (body %s)", gz.Code, gz.Body.String())
	}
	if got := gz.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("gzip Content-Encoding = %q, want gzip", got)
	}
	if got := gz.Header().Get("Content-Length"); got != "" {
		t.Fatalf("gzip Content-Length = %q, want absent (streamed chunked)", got)
	}
	if got := gz.Header().Get("ETag"); got != identityResult.etag.Weak {
		t.Fatalf("gzip ETag = %q, want the corresponding weak tag %q", got, identityResult.etag.Weak)
	}
	gzReader, err := gzip.NewReader(bytes.NewReader(gz.Body.Bytes()))
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	gunzipped, err := io.ReadAll(gzReader)
	if err != nil {
		t.Fatalf("gunzip body: %v", err)
	}
	if !bytes.Equal(gunzipped, identityBody) {
		t.Fatalf("gunzipped gzip body differs from the identity representation")
	}

	// Real server: with compression transparently disabled on the client, the
	// large incompressible gzip body must arrive with chunked transfer coding
	// (unknown length) rather than a Content-Length, and gunzip to the exact
	// identity bytes.
	server := httptest.NewServer(handler)
	defer server.Close()
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	request, err := http.NewRequest(http.MethodGet, server.URL+path, nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	request.Header.Set("Authorization", "Bearer "+secret)
	request.Header.Set("Accept-Encoding", "gzip")
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("gzip request: %v", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("gzip status = %d, want 200", response.StatusCode)
	}
	if response.ContentLength != -1 {
		t.Fatalf("gzip ContentLength = %d, want -1 (chunked/unknown) for a streamed body larger than 2 KiB", response.ContentLength)
	}
	if got := response.Header.Get("Content-Length"); got != "" {
		t.Fatalf("gzip wire Content-Length header = %q, want absent (chunked)", got)
	}
	wireReader, err := gzip.NewReader(response.Body)
	if err != nil {
		t.Fatalf("wire gzip reader: %v", err)
	}
	wireGunzipped, err := io.ReadAll(wireReader)
	if err != nil {
		t.Fatalf("wire gunzip: %v", err)
	}
	if !bytes.Equal(wireGunzipped, identityBody) {
		t.Fatalf("wire gunzipped body differs from the identity representation")
	}

	waitForNoLiveFiles(t, manager, 5*time.Second, "gzip chunked wire")
}
