package backup

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// Package backup implements the P8-001 consistent backend backups: a
// backend-agnostic LOGICAL backup format that produces restorable artifacts
// on both SQLite and PostgreSQL without stopping readers (every step is a
// read on the source), plus the matching restore into a fresh migrated
// database. ADR-0014 requires the latest audit checkpoint hash in backup
// manifests; the manifest carries it so operators can copy it to separate
// operational evidence.
//
// Format: a destination directory holding manifest.json plus
// tables/<name>.jsonl — one JSON object per row, mapping column name to a
// typed value (null, boolean, number, string, or {"$bytes":"<base64>"} for
// binary columns). Boolean columns are INTEGER with CHECK constraints on
// SQLite and BOOLEAN on PostgreSQL, so a backup restores to the SAME
// backend type; Restore refuses a cross-backend restore with a clear error
// rather than silently mistranslating column types.
//
// Restore semantics: the target database must already be migrated to at
// least the manifest's migration versions (Restore verifies this); data
// tables are then inserted in foreign-key-safe order inside ONE transaction
// and every table's row count is verified against the manifest. The
// migration history table itself is never restored — it is schema state,
// not data.

// ManifestSchemaVersion is the backup manifest schema identifier.
const ManifestSchemaVersion = "i18n-backup-manifest.v1"

// bytesKey is the JSON object key marking a binary value in the JSONL row
// encoding.
const bytesKey = "$bytes"

// Manifest describes one backup artifact set.
type Manifest struct {
	SchemaVersion       string       `json:"schemaVersion"`
	CreatedAt           string       `json:"createdAt"`
	Backend             string       `json:"backend"`
	MigrationVersions   []int64      `json:"migrationVersions"`
	AuditCheckpointHash string       `json:"auditCheckpointHash,omitempty"`
	Tables              []TableEntry `json:"tables"`
}

// TableEntry records one exported table.
type TableEntry struct {
	Name     string `json:"name"`
	RowCount int64  `json:"rowCount"`
	File     string `json:"file"`
}

// restoreOrder lists the production data tables in foreign-key-safe insert
// order (parents before children), computed from the production DDL
// REFERENCES clauses. The migration history table is deliberately absent:
// it is schema state, verified separately. TestRestoreOrderCoversCatalog
// pins this list against migrations.ExpectedTables.
var restoreOrder = []string{
	"applications",
	"audit_keys",
	"bootstrap_state",
	"idempotency_records",
	"instance_secrets",
	"logout_replay_records",
	"oidc_flow_states",
	"outbox_events",
	"outbox_streams",
	"receipt_records",
	"users",
	"application_api_keys",
	"application_grants",
	"application_languages",
	"application_memberships",
	"application_namespaces",
	"application_revisions",
	"application_roles",
	"audit_checkpoints",
	"audit_events",
	"bootstrap_credentials",
	"environments",
	"local_credentials",
	"oidc_identities",
	"sessions",
	"application_api_key_grants",
	"application_api_key_role_assignments",
	"application_role_assignments",
	"application_role_grants",
	"session_csrf_tokens",
	"translation_keys",
	"translation_namespace_revisions",
	"translation_values",
}

// tableSelectOrder returns the ORDER BY clause for exporting one table.
// sessions is the only self-referencing table (rotated_to_hash points at
// the successor session): exporting newest-first guarantees every row's
// referent is inserted before the row itself on restore, which keeps
// immediate foreign-key enforcement satisfied on both backends.
func tableSelectOrder(table string) string {
	if table == "sessions" {
		return " ORDER BY created_at DESC"
	}
	return ""
}

// Create writes a consistent logical backup of every production data table
// to destDir and returns the manifest. All source access is read-only, so
// readers are never stopped (P8-001, OPS-001). The manifest is written LAST
// so an interrupted backup never leaves a manifest describing incomplete
// table files.
func Create(ctx context.Context, db contract.DBTX, backend contract.Backend, destDir string, now time.Time) (Manifest, error) {
	tablesDir := filepath.Join(destDir, "tables")
	if err := os.MkdirAll(tablesDir, 0o700); err != nil {
		return Manifest{}, fmt.Errorf("backup: create tables dir: %w", err)
	}

	manifest := Manifest{
		SchemaVersion: ManifestSchemaVersion,
		CreatedAt:     now.UTC().Format(time.RFC3339Nano),
		Backend:       backend.String(),
	}

	versions, err := migrationVersions(ctx, db, backend)
	if err != nil {
		return Manifest{}, err
	}
	manifest.MigrationVersions = versions

	checkpointHash, err := latestAuditCheckpointHash(ctx, db, backend)
	if err != nil {
		return Manifest{}, err
	}
	manifest.AuditCheckpointHash = checkpointHash

	for _, table := range restoreOrder {
		entry, err := exportTable(ctx, db, backend, tablesDir, table)
		if err != nil {
			return Manifest{}, err
		}
		manifest.Tables = append(manifest.Tables, entry)
	}

	if err := writeManifest(destDir, manifest); err != nil {
		return Manifest{}, err
	}
	return manifest, nil
}

// Restore loads the backup at srcDir into db, which must already be migrated
// to at least the manifest's migration versions. All data tables are
// inserted in foreign-key-safe order inside one transaction, and every
// table's restored row count is verified against the manifest. It returns
// the verified manifest.
func Restore(ctx context.Context, db contract.DBTX, backend contract.Backend, srcDir string) (Manifest, error) {
	manifest, err := readManifest(srcDir)
	if err != nil {
		return Manifest{}, err
	}
	if manifest.Backend != backend.String() {
		return Manifest{}, fmt.Errorf("backup: manifest backend %q does not match target backend %q (boolean column types differ between backends; restore to the same backend type)",
			manifest.Backend, backend.String())
	}

	applied, err := migrationVersions(ctx, db, backend)
	if err != nil {
		return Manifest{}, err
	}
	appliedSet := make(map[int64]bool, len(applied))
	for _, version := range applied {
		appliedSet[version] = true
	}
	for _, version := range manifest.MigrationVersions {
		if !appliedSet[version] {
			return Manifest{}, fmt.Errorf("backup: target is missing migration version %d required by the backup", version)
		}
	}

	tx, err := beginTx(ctx, db)
	if err != nil {
		return Manifest{}, fmt.Errorf("backup: begin restore tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	for _, entry := range manifest.Tables {
		count, err := importTable(ctx, tx, backend, filepath.Join(srcDir, entry.File), entry.Name)
		if err != nil {
			return Manifest{}, err
		}
		if count != entry.RowCount {
			return Manifest{}, fmt.Errorf("backup: table %s restored %d rows, manifest says %d", entry.Name, count, entry.RowCount)
		}
	}

	if err := tx.Commit(); err != nil {
		return Manifest{}, fmt.Errorf("backup: commit restore: %w", err)
	}

	// Post-commit verification: every table's live row count matches the
	// manifest exactly.
	for _, entry := range manifest.Tables {
		var count int64
		if err := db.QueryRowContext(ctx, backend.Rebind("SELECT COUNT(*) FROM "+entry.Name)).Scan(&count); err != nil {
			return Manifest{}, fmt.Errorf("backup: verify table %s: %w", entry.Name, err)
		}
		if count != entry.RowCount {
			return Manifest{}, fmt.Errorf("backup: table %s has %d rows after restore, manifest says %d", entry.Name, count, entry.RowCount)
		}
	}
	return manifest, nil
}

// exportTable streams one table to tables/<name>.jsonl and returns its
// manifest entry.
func exportTable(ctx context.Context, db contract.DBTX, backend contract.Backend, tablesDir, table string) (TableEntry, error) {
	entry := TableEntry{
		Name: table,
		File: filepath.Join("tables", table+".jsonl"),
	}
	file, err := os.OpenFile(filepath.Join(tablesDir, table+".jsonl"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return TableEntry{}, fmt.Errorf("backup: create %s: %w", entry.File, err)
	}
	defer func() { _ = file.Close() }()

	rows, err := db.QueryContext(ctx, backend.Rebind("SELECT * FROM "+table+tableSelectOrder(table)))
	if err != nil {
		return TableEntry{}, fmt.Errorf("backup: read table %s: %w", table, err)
	}
	defer func() { _ = rows.Close() }()

	columns, err := rows.Columns()
	if err != nil {
		return TableEntry{}, fmt.Errorf("backup: columns of %s: %w", table, err)
	}

	writer := bufio.NewWriter(file)
	for rows.Next() {
		values := make([]any, len(columns))
		dest := make([]any, len(columns))
		for i := range values {
			dest[i] = &values[i]
		}
		if err := rows.Scan(dest...); err != nil {
			return TableEntry{}, fmt.Errorf("backup: scan %s: %w", table, err)
		}
		record := make(map[string]any, len(columns))
		for i, column := range columns {
			record[column] = encodeValue(values[i])
		}
		line, err := marshalSortedRecord(record)
		if err != nil {
			return TableEntry{}, fmt.Errorf("backup: encode %s row: %w", table, err)
		}
		if _, err := writer.Write(line); err != nil {
			return TableEntry{}, fmt.Errorf("backup: write %s: %w", entry.File, err)
		}
		if _, err := writer.WriteString("\n"); err != nil {
			return TableEntry{}, fmt.Errorf("backup: write %s: %w", entry.File, err)
		}
		entry.RowCount++
	}
	if err := rows.Err(); err != nil {
		return TableEntry{}, fmt.Errorf("backup: iterate %s: %w", table, err)
	}
	if err := writer.Flush(); err != nil {
		return TableEntry{}, fmt.Errorf("backup: flush %s: %w", entry.File, err)
	}
	return entry, nil
}

// importTable streams one JSONL file into its table inside tx and returns
// the number of inserted rows.
func importTable(ctx context.Context, tx *sql.Tx, backend contract.Backend, path, table string) (int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return 0, fmt.Errorf("backup: open %s: %w", path, err)
	}
	defer func() { _ = file.Close() }()

	var (
		insert  string
		columns []string
		count   int64
	)
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		record, err := decodeRecord(line)
		if err != nil {
			return 0, fmt.Errorf("backup: decode %s row %d: %w", table, count+1, err)
		}
		if insert == "" {
			columns = sortedKeys(record)
			placeholders := make([]string, len(columns))
			for i := range placeholders {
				placeholders[i] = "?"
			}
			insert = backend.Rebind("INSERT INTO " + table + " (" + strings.Join(columns, ", ") + ") VALUES (" + strings.Join(placeholders, ", ") + ")")
		} else if !sameKeys(columns, record) {
			return 0, fmt.Errorf("backup: table %s row %d has a different column set", table, count+1)
		}
		args := make([]any, len(columns))
		for i, column := range columns {
			args[i] = record[column]
		}
		if _, err := tx.ExecContext(ctx, insert, args...); err != nil {
			return 0, fmt.Errorf("backup: insert %s row %d: %w", table, count+1, err)
		}
		count++
	}
	if err := scanner.Err(); err != nil {
		return 0, fmt.Errorf("backup: read %s: %w", path, err)
	}
	return count, nil
}

// encodeValue converts one scanned driver value to its JSON encoding.
// Binary values become {"$bytes":"<base64>"} so they round-trip through
// JSON unambiguously.
func encodeValue(value any) any {
	switch typed := value.(type) {
	case nil:
		return nil
	case int64:
		return typed
	case float64:
		return typed
	case bool:
		return typed
	case string:
		return typed
	case []byte:
		return map[string]any{bytesKey: base64.StdEncoding.EncodeToString(typed)}
	case time.Time:
		return typed.UTC().Format(time.RFC3339Nano)
	default:
		return fmt.Sprintf("%v", typed)
	}
}

// decodeRecord parses one JSONL row, converting numbers back to int64 or
// float64 exactly and {"$bytes":...} objects back to []byte.
func decodeRecord(line string) (map[string]any, error) {
	decoder := json.NewDecoder(strings.NewReader(line))
	decoder.UseNumber()
	var raw map[string]any
	if err := decoder.Decode(&raw); err != nil {
		return nil, err
	}
	record := make(map[string]any, len(raw))
	for key, value := range raw {
		decoded, err := decodeValue(value)
		if err != nil {
			return nil, fmt.Errorf("column %s: %w", key, err)
		}
		record[key] = decoded
	}
	return record, nil
}

func decodeValue(value any) (any, error) {
	switch typed := value.(type) {
	case nil:
		return nil, nil
	case bool:
		return typed, nil
	case string:
		return typed, nil
	case json.Number:
		text := typed.String()
		if strings.ContainsAny(text, ".eE") {
			return typed.Float64()
		}
		return typed.Int64()
	case map[string]any:
		encoded, ok := typed[bytesKey]
		if !ok || len(typed) != 1 {
			return nil, fmt.Errorf("unsupported object value")
		}
		text, ok := encoded.(string)
		if !ok {
			return nil, fmt.Errorf("invalid %s value", bytesKey)
		}
		return base64.StdEncoding.DecodeString(text)
	default:
		return nil, fmt.Errorf("unsupported value type %T", value)
	}
}

// marshalSortedRecord encodes one row with sorted column names for
// deterministic output.
func marshalSortedRecord(record map[string]any) ([]byte, error) {
	keys := sortedKeys(record)
	var out strings.Builder
	out.WriteByte('{')
	for i, key := range keys {
		if i > 0 {
			out.WriteByte(',')
		}
		keyJSON, _ := json.Marshal(key)
		valueJSON, err := json.Marshal(record[key])
		if err != nil {
			return nil, err
		}
		out.Write(keyJSON)
		out.WriteByte(':')
		out.Write(valueJSON)
	}
	out.WriteByte('}')
	return []byte(out.String()), nil
}

func sortedKeys(record map[string]any) []string {
	keys := make([]string, 0, len(record))
	for key := range record {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func sameKeys(columns []string, record map[string]any) bool {
	if len(columns) != len(record) {
		return false
	}
	for _, column := range columns {
		if _, ok := record[column]; !ok {
			return false
		}
	}
	return true
}

// migrationVersions returns the applied migration versions in ascending
// order.
func migrationVersions(ctx context.Context, db contract.DBTX, backend contract.Backend) ([]int64, error) {
	rows, err := db.QueryContext(ctx, backend.Rebind("SELECT version FROM schema_migrations ORDER BY version ASC"))
	if err != nil {
		return nil, fmt.Errorf("backup: read migration history: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var versions []int64
	for rows.Next() {
		var version int64
		if err := rows.Scan(&version); err != nil {
			return nil, fmt.Errorf("backup: scan migration version: %w", err)
		}
		versions = append(versions, version)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("backup: iterate migration history: %w", err)
	}
	return versions, nil
}

// latestAuditCheckpointHash returns the newest audit checkpoint HMAC, or ""
// when no checkpoint exists (ADR-0014: the latest checkpoint hash belongs in
// backup manifests).
func latestAuditCheckpointHash(ctx context.Context, db contract.DBTX, backend contract.Backend) (string, error) {
	var hash string
	err := db.QueryRowContext(ctx, backend.Rebind(
		"SELECT checkpoint_hmac FROM audit_checkpoints ORDER BY sequence DESC LIMIT 1")).Scan(&hash)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("backup: read latest audit checkpoint: %w", err)
	}
	return hash, nil
}

func writeManifest(destDir string, manifest Manifest) error {
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return fmt.Errorf("backup: encode manifest: %w", err)
	}
	temp := filepath.Join(destDir, ".manifest.json.tmp")
	if err := os.WriteFile(temp, raw, 0o600); err != nil {
		return fmt.Errorf("backup: write manifest: %w", err)
	}
	if err := os.Rename(temp, filepath.Join(destDir, "manifest.json")); err != nil {
		return fmt.Errorf("backup: commit manifest: %w", err)
	}
	return nil
}

func readManifest(srcDir string) (Manifest, error) {
	raw, err := os.ReadFile(filepath.Join(srcDir, "manifest.json"))
	if err != nil {
		return Manifest{}, fmt.Errorf("backup: read manifest: %w", err)
	}
	var manifest Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return Manifest{}, fmt.Errorf("backup: decode manifest: %w", err)
	}
	if manifest.SchemaVersion != ManifestSchemaVersion {
		return Manifest{}, fmt.Errorf("backup: unsupported manifest schemaVersion %q", manifest.SchemaVersion)
	}
	return manifest, nil
}

// beginTx begins the restore transaction. contract.DBTX does not expose
// BeginTx, so the caller's handle must satisfy contract.Beginner; the
// backup package accepts the small interface it needs.
func beginTx(ctx context.Context, db contract.DBTX) (*sql.Tx, error) {
	beginner, ok := db.(contract.Beginner)
	if !ok {
		return nil, fmt.Errorf("backup: restore requires a database handle with BeginTx")
	}
	return beginner.BeginTx(ctx, nil)
}
