package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/sempeters/i18n/api/client"
)

// Sync command for i18nctl (P5-007, requirements CLT-003, CLT-004, RT-002,
// API-002). On-demand `i18nctl sync` uses conditional canonical snapshot
// requests with If-None-Match and the returned revision vector/ETag, treats
// 304 as unchanged, and atomically replaces the local snapshot on 200.
// Compacted replay also falls back to this snapshot. No background detection
// is required (RT-002, CLT-003); the command is invoked explicitly.
//
//   i18nctl sync --app A --env E [--format canonical-json|canonical-ndjson]
//                [--snapshot-dir DIR]
//
// The local snapshot state lives under the snapshot directory (default:
// <config>/snapshots/<app>/<env>/), carrying the canonical payload bytes and
// a sidecar state file with the held ETag and revision vector. The replace
// on 200 is atomic: the new payload is written to a temporary file in the
// same directory and renamed over the old one, so a crash mid-write never
// leaves a torn snapshot (CLT-003: "atomically replaces the local snapshot
// on 200").

// syncState is the sidecar state file persisted beside the snapshot payload.
type syncState struct {
	SchemaVersion       string `json:"schemaVersion"`
	Application         string `json:"application"`
	Environment         string `json:"environment"`
	Format              string `json:"format"`
	ETag                string `json:"etag"`
	ContentRevision     string `json:"contentRevision"`
	StructureRevision   string `json:"structureRevision"`
	ExportStructureHash string `json:"exportStructureHash"`
	PayloadSHA256       string `json:"payloadSha256"`
}

const syncStateSchemaVersion = "i18nctl.sync-state.v1"

// newSyncCommand builds the "sync" command over the conditional snapshot
// export endpoint (P5-007).
func newSyncCommand(deps *commandDeps) *cobra.Command {
	var flags translateFlags
	var format string
	var snapshotDir string
	command := &cobra.Command{
		Use:   "sync",
		Short: "Synchronize the local snapshot via a conditional canonical export",
		Args:  cobra.NoArgs,
		Example: `  # Sync the local snapshot for one environment:
  i18nctl sync --app shop --env prod

  # Sync with an explicit snapshot directory and NDJSON format:
  i18nctl sync --app shop --env prod --format canonical-ndjson --snapshot-dir ./snapshots`,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := validateSlug("app", flags.app); err != nil {
				return usageError(err)
			}
			if err := validateSlug("env", flags.environment); err != nil {
				return usageError(err)
			}
			exportFormat, err := parseExportFormat(format)
			if err != nil {
				return usageError(err)
			}
			if exportFormat != client.ExportFormatCanonicalJSON && exportFormat != client.ExportFormatCanonicalNDJSON {
				return usageError(fmt.Errorf("sync supports canonical-json or canonical-ndjson, got %q", format))
			}

			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}

			dir := snapshotDir
			if dir == "" {
				dir = filepath.Join(deps.config.dir, "snapshots", flags.app, flags.environment)
			}
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return client.NewLocalError(client.CodeLocalInternalError, "could not create the snapshot directory", err)
			}

			formatName := string(exportFormat)
			payloadPath := filepath.Join(dir, "snapshot."+formatName)
			statePath := filepath.Join(dir, "state."+formatName+".json")

			// Load the held state (if any) to build the conditional request.
			held, err := loadSyncState(statePath)
			if err != nil {
				return err
			}
			var ifNoneMatch string
			if held != nil {
				ifNoneMatch = held.ETag
			}

			result, err := apiClient.ExportEnvironmentConditional(
				context.Background(), flags.app, flags.environment, exportFormat, ifNoneMatch,
			)
			if err != nil {
				return err
			}

			if result.NotModified {
				// 304: the local snapshot is unchanged (CLT-003).
				return deps.out.writeJSON(map[string]any{
					"schemaVersion":     "i18nctl.sync-result.v1",
					"application":       flags.app,
					"environment":       flags.environment,
					"format":            formatName,
					"unchanged":         true,
					"etag":              ifNoneMatch,
					"contentRevision":   held.ContentRevision,
					"structureRevision": held.StructureRevision,
				})
			}

			// 200: atomically replace the local snapshot (CLT-003).
			fresh := result.Result
			sum := sha256.Sum256(fresh.Body)
			newState := syncState{
				SchemaVersion:       syncStateSchemaVersion,
				Application:         flags.app,
				Environment:         flags.environment,
				Format:              formatName,
				ETag:                fresh.ETag,
				ContentRevision:     fresh.ContentRevision,
				StructureRevision:   fresh.StructureRevision,
				ExportStructureHash: fresh.ExportStructureHash,
				PayloadSHA256:       hex.EncodeToString(sum[:]),
			}
			if err := atomicWriteFile(payloadPath, fresh.Body, 0o600); err != nil {
				return client.NewLocalError(client.CodeLocalInternalError, "could not write the snapshot payload", err)
			}
			stateBytes, err := json.MarshalIndent(newState, "", "  ")
			if err != nil {
				return client.NewLocalError(client.CodeLocalInternalError, "could not encode the sync state", err)
			}
			if err := atomicWriteFile(statePath, append(stateBytes, '\n'), 0o600); err != nil {
				return client.NewLocalError(client.CodeLocalInternalError, "could not write the sync state", err)
			}

			return deps.out.writeJSON(map[string]any{
				"schemaVersion":       "i18nctl.sync-result.v1",
				"application":         flags.app,
				"environment":         flags.environment,
				"format":              formatName,
				"unchanged":           false,
				"etag":                fresh.ETag,
				"contentRevision":     fresh.ContentRevision,
				"structureRevision":   fresh.StructureRevision,
				"exportStructureHash": fresh.ExportStructureHash,
				"payloadSha256":       newState.PayloadSHA256,
				"payloadBytes":        len(fresh.Body),
				"snapshotPath":        payloadPath,
			})
		},
	}
	command.Flags().StringVar(&flags.app, "app", "", "application slug (required)")
	command.Flags().StringVar(&flags.environment, "env", "", "environment slug (required)")
	command.Flags().StringVar(&format, "format", "canonical-json", "snapshot format: canonical-json or canonical-ndjson")
	command.Flags().StringVar(&snapshotDir, "snapshot-dir", "", "snapshot directory (default: <config>/snapshots/<app>/<env>)")
	_ = command.MarkFlagRequired("app")
	_ = command.MarkFlagRequired("env")
	return command
}

// loadSyncState reads the sidecar state file, returning nil when it does not
// exist yet (first sync).
func loadSyncState(path string) (*syncState, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, client.NewLocalError(client.CodeLocalInternalError, "could not read the sync state", err)
	}
	var state syncState
	if err := json.Unmarshal(raw, &state); err != nil {
		return nil, client.NewLocalError(client.CodeLocalInvalidArgument, "the sync state file is corrupt; delete it and re-run sync", err)
	}
	if state.SchemaVersion != syncStateSchemaVersion {
		return nil, client.NewLocalError(client.CodeLocalInvalidArgument, "the sync state schema version is unsupported; delete it and re-run sync", nil)
	}
	return &state, nil
}

// atomicWriteFile writes data to path atomically: a temporary file in the
// same directory is written, synced, and renamed over the target, so a crash
// mid-write never leaves a torn file (CLT-003 atomic snapshot replace).
func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-sync-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, perm); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
