package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// This file implements the P8-002 (OPS-001, SEC-003, OPS-005) encrypted
// backup layer over the P8-001 logical format (ADR-0065): the backup
// directory is tarred and encrypted at rest with chunked AES-256-GCM under
// a key provisioned through the secrets store, an outer plaintext manifest
// records the key IDENTITY (never the key), the plaintext hash, and the
// latest audit checkpoint hash (ADR-0014: the checkpoint hash belongs in
// encrypted backup manifests), and retention pruning keeps the newest N
// artifacts. A schedule helper drives periodic execution with an injectable
// clock.
//
// Chunked GCM (rather than one GCM over the whole stream) keeps encryption
// streaming-friendly for large datasets: the payload is split into fixed-
// size chunks, each encrypted independently with its own random nonce, so
// memory stays bounded regardless of backup size and any chunk can be
// verified independently.

// EncryptedManifestSchemaVersion is the outer manifest schema identifier.
const EncryptedManifestSchemaVersion = "i18n-encrypted-backup-manifest.v1"

// CipherSuite identifies the chunked AES-256-GCM construction.
const CipherSuite = "aes-256-gcm-chunked-v1"

// chunkSize is the plaintext chunk size for chunked encryption (1 MiB).
const chunkSize = 1 << 20

// nonceSize is the AES-GCM standard nonce size.
const nonceSize = 12

// KeyProvider supplies the encryption key material for a key ID. The
// production implementation is the internal/secrets durable store; the key
// itself is never written into any backup artifact.
type KeyProvider interface {
	Key(ctx context.Context, keyID string) ([]byte, error)
}

// KeyProviderFunc adapts a function to KeyProvider.
type KeyProviderFunc func(ctx context.Context, keyID string) ([]byte, error)

// Key implements KeyProvider.
func (f KeyProviderFunc) Key(ctx context.Context, keyID string) ([]byte, error) {
	return f(ctx, keyID)
}

// EncryptedManifest is the plaintext outer manifest written beside the
// encrypted payload. It records the key IDENTITY and integrity metadata —
// never key material — plus the latest audit checkpoint hash required by
// ADR-0014 for encrypted backup manifests.
type EncryptedManifest struct {
	SchemaVersion       string  `json:"schemaVersion"`
	CreatedAt           string  `json:"createdAt"`
	Backend             string  `json:"backend"`
	KeyID               string  `json:"keyId"`
	Cipher              string  `json:"cipher"`
	ChunkSize           int     `json:"chunkSize"`
	ChunkCount          int     `json:"chunkCount"`
	PlaintextSha256     string  `json:"plaintextSha256"`
	PayloadSha256       string  `json:"payloadSha256"`
	SizeBytes           int64   `json:"sizeBytes"`
	AuditCheckpointHash string  `json:"auditCheckpointHash,omitempty"`
	MigrationVersions   []int64 `json:"migrationVersions"`
}

// encryptedArtifactName is the payload file name inside a backup directory.
const encryptedPayloadName = "backup.tar.enc"

// encryptedManifestName is the outer manifest file name.
const encryptedManifestName = "manifest.encrypted.json"

// EncryptCreate takes a logical backup with Create, then encrypts it into
// destDir as backup.tar.enc plus manifest.encrypted.json. The inner
// (plaintext) backup directory is removed after successful encryption so no
// unencrypted copy remains (SEC-003). It returns the outer manifest.
func EncryptCreate(ctx context.Context, db contract.DBTX, backend contract.Backend, destDir, keyID string, keys KeyProvider, now time.Time) (EncryptedManifest, error) {
	if strings.TrimSpace(keyID) == "" {
		return EncryptedManifest{}, fmt.Errorf("backup: encryption key id is required")
	}
	key, err := keys.Key(ctx, keyID)
	if err != nil {
		return EncryptedManifest{}, fmt.Errorf("backup: load encryption key %q: %w", keyID, err)
	}
	if len(key) != 32 {
		return EncryptedManifest{}, fmt.Errorf("backup: encryption key %q must be 32 bytes, got %d", keyID, len(key))
	}

	plainDir := filepath.Join(destDir, ".plaintext")
	if err := os.MkdirAll(plainDir, 0o700); err != nil {
		return EncryptedManifest{}, fmt.Errorf("backup: create plaintext dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(plainDir) }()

	inner, err := Create(ctx, db, backend, plainDir, now)
	if err != nil {
		return EncryptedManifest{}, err
	}

	if err := os.MkdirAll(destDir, 0o700); err != nil {
		return EncryptedManifest{}, fmt.Errorf("backup: create dest dir: %w", err)
	}
	payloadPath := filepath.Join(destDir, encryptedPayloadName)
	manifest, err := encryptDir(plainDir, payloadPath, keyID, key, inner)
	if err != nil {
		return EncryptedManifest{}, err
	}
	manifest.CreatedAt = now.UTC().Format(time.RFC3339Nano)
	manifest.Backend = backend.String()
	manifest.AuditCheckpointHash = inner.AuditCheckpointHash
	manifest.MigrationVersions = inner.MigrationVersions

	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return EncryptedManifest{}, fmt.Errorf("backup: encode encrypted manifest: %w", err)
	}
	if err := os.WriteFile(filepath.Join(destDir, encryptedManifestName), raw, 0o600); err != nil {
		return EncryptedManifest{}, fmt.Errorf("backup: write encrypted manifest: %w", err)
	}
	return manifest, nil
}

// encryptDir tars srcDir and encrypts the tar stream into destPath with
// chunked AES-256-GCM, returning the outer manifest (without the
// caller-supplied fields).
func encryptDir(srcDir, destPath, keyID string, key []byte, inner Manifest) (EncryptedManifest, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return EncryptedManifest{}, fmt.Errorf("backup: aes cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return EncryptedManifest{}, fmt.Errorf("backup: gcm: %w", err)
	}

	out, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return EncryptedManifest{}, fmt.Errorf("backup: create payload: %w", err)
	}
	defer func() { _ = out.Close() }()

	plainHash := sha256.New()
	payloadHash := sha256.New()
	payloadWriter := io.MultiWriter(out, payloadHash)

	tarReader, tarWriter := io.Pipe()
	defer func() { _ = tarReader.Close() }() // unblocks the writer goroutine on error paths
	go func() {
		// writeTar flushes the tar trailer through its own Close; the pipe
		// writer must then be closed explicitly so the reader sees EOF —
		// otherwise io.ReadFull blocks forever after the last chunk.
		_ = writeTar(tarWriter, srcDir)
		_ = tarWriter.Close()
	}()

	manifest := EncryptedManifest{
		SchemaVersion: EncryptedManifestSchemaVersion,
		KeyID:         keyID,
		Cipher:        CipherSuite,
		ChunkSize:     chunkSize,
	}
	buf := make([]byte, chunkSize)
	for {
		n, readErr := io.ReadFull(tarReader, buf)
		if n > 0 {
			chunk := buf[:n]
			plainHash.Write(chunk)
			nonce := make([]byte, nonceSize)
			if _, err := rand.Read(nonce); err != nil {
				return EncryptedManifest{}, fmt.Errorf("backup: nonce: %w", err)
			}
			sealed := gcm.Seal(nil, nonce, chunk, nil)
			if _, err := payloadWriter.Write(nonce); err != nil {
				return EncryptedManifest{}, fmt.Errorf("backup: write nonce: %w", err)
			}
			if _, err := payloadWriter.Write(sealed); err != nil {
				return EncryptedManifest{}, fmt.Errorf("backup: write chunk: %w", err)
			}
			manifest.ChunkCount++
			manifest.SizeBytes += int64(len(nonce) + len(sealed))
		}
		if readErr == io.EOF || readErr == io.ErrUnexpectedEOF {
			break
		}
		if readErr != nil {
			return EncryptedManifest{}, fmt.Errorf("backup: read tar stream: %w", readErr)
		}
	}
	manifest.PlaintextSha256 = hex.EncodeToString(plainHash.Sum(nil))
	manifest.PayloadSha256 = hex.EncodeToString(payloadHash.Sum(nil))
	_ = inner // inner fields are copied by the caller into the outer manifest
	return manifest, nil
}

// writeTar writes srcDir as a tar stream (regular files only, relative
// paths, deterministic order).
func writeTar(w io.Writer, srcDir string) error {
	tw := tar.NewWriter(w)
	defer func() { _ = tw.Close() }()
	var files []string
	err := filepath.Walk(srcDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			rel, err := filepath.Rel(srcDir, path)
			if err != nil {
				return err
			}
			files = append(files, rel)
		}
		return nil
	})
	if err != nil {
		return err
	}
	sort.Strings(files)
	for _, rel := range files {
		full := filepath.Join(srcDir, rel)
		info, err := os.Stat(full)
		if err != nil {
			return err
		}
		header, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		header.Name = filepath.ToSlash(rel)
		if err := tw.WriteHeader(header); err != nil {
			return err
		}
		file, err := os.Open(full)
		if err != nil {
			return err
		}
		if _, err := io.Copy(tw, file); err != nil {
			_ = file.Close()
			return err
		}
		_ = file.Close()
	}
	return nil
}

// DecryptRestore decrypts an encrypted backup from srcDir into a temporary
// plaintext directory, verifies the payload and plaintext hashes, restores
// it into db with Restore, and removes the plaintext copy. It returns the
// verified inner manifest.
func DecryptRestore(ctx context.Context, db contract.DBTX, backend contract.Backend, srcDir, keyID string, keys KeyProvider) (Manifest, error) {
	raw, err := os.ReadFile(filepath.Join(srcDir, encryptedManifestName))
	if err != nil {
		return Manifest{}, fmt.Errorf("backup: read encrypted manifest: %w", err)
	}
	var outer EncryptedManifest
	if err := json.Unmarshal(raw, &outer); err != nil {
		return Manifest{}, fmt.Errorf("backup: decode encrypted manifest: %w", err)
	}
	if outer.SchemaVersion != EncryptedManifestSchemaVersion {
		return Manifest{}, fmt.Errorf("backup: unsupported encrypted manifest schemaVersion %q", outer.SchemaVersion)
	}
	if outer.Cipher != CipherSuite {
		return Manifest{}, fmt.Errorf("backup: unsupported cipher %q", outer.Cipher)
	}
	if outer.KeyID != keyID {
		return Manifest{}, fmt.Errorf("backup: manifest key id %q does not match requested key %q", outer.KeyID, keyID)
	}
	key, err := keys.Key(ctx, keyID)
	if err != nil {
		return Manifest{}, fmt.Errorf("backup: load decryption key %q: %w", keyID, err)
	}
	if len(key) != 32 {
		return Manifest{}, fmt.Errorf("backup: decryption key %q must be 32 bytes, got %d", keyID, len(key))
	}

	plainDir, err := os.MkdirTemp("", "i18n-backup-decrypt-")
	if err != nil {
		return Manifest{}, fmt.Errorf("backup: create temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(plainDir) }()

	if err := decryptPayload(filepath.Join(srcDir, encryptedPayloadName), plainDir, key, outer); err != nil {
		return Manifest{}, err
	}
	return Restore(ctx, db, backend, plainDir)
}

// decryptPayload verifies the payload hash, decrypts every chunk,
// verifies the plaintext hash, and extracts the tar into destDir.
func decryptPayload(payloadPath, destDir string, key []byte, outer EncryptedManifest) error {
	payload, err := os.ReadFile(payloadPath)
	if err != nil {
		return fmt.Errorf("backup: read payload: %w", err)
	}
	payloadHash := sha256.Sum256(payload)
	if hex.EncodeToString(payloadHash[:]) != outer.PayloadSha256 {
		return fmt.Errorf("backup: payload hash mismatch (artifact corrupt or tampered)")
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return fmt.Errorf("backup: aes cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return fmt.Errorf("backup: gcm: %w", err)
	}

	plainHash := sha256.New()
	tarBytes := make([]byte, 0, outer.ChunkCount*chunkSize)
	offset := 0
	for i := 0; i < outer.ChunkCount; i++ {
		if offset+nonceSize > len(payload) {
			return fmt.Errorf("backup: payload truncated at chunk %d", i)
		}
		nonce := payload[offset : offset+nonceSize]
		offset += nonceSize
		// Every chunk except possibly the last carries exactly chunkSize
		// plaintext plus the GCM tag; the last carries the remainder.
		sealedLen := chunkSize + gcm.Overhead()
		if offset+sealedLen > len(payload) {
			sealedLen = len(payload) - offset
		}
		sealed := payload[offset : offset+sealedLen]
		plain, err := gcm.Open(nil, nonce, sealed, nil)
		if err != nil {
			return fmt.Errorf("backup: decrypt chunk %d: %w (wrong key or tampered artifact)", i, err)
		}
		offset += len(sealed)
		plainHash.Write(plain)
		tarBytes = append(tarBytes, plain...)
	}
	if hex.EncodeToString(plainHash.Sum(nil)) != outer.PlaintextSha256 {
		return fmt.Errorf("backup: plaintext hash mismatch (artifact corrupt or tampered)")
	}
	return extractTar(tarBytes, destDir)
}

// extractTar extracts a tar stream into destDir, rejecting path traversal.
func extractTar(data []byte, destDir string) error {
	tr := tar.NewReader(bytes.NewReader(data))
	for {
		header, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("backup: read tar: %w", err)
		}
		clean := filepath.Clean(header.Name)
		if strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
			return fmt.Errorf("backup: tar entry %q escapes the destination", header.Name)
		}
		target := filepath.Join(destDir, clean)
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		file, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		if _, err := io.Copy(file, tr); err != nil {
			_ = file.Close()
			return err
		}
		if err := file.Close(); err != nil {
			return err
		}
	}
}

// PruneEncrypted removes the oldest encrypted backup artifacts from dir,
// keeping the newest keep (by manifest CreatedAt). It returns the number of
// artifact sets removed. Artifact sets are <name>/ directories each holding
// backup.tar.enc + manifest.encrypted.json.
func PruneEncrypted(dir string, keep int) (int, error) {
	if keep < 1 {
		return 0, fmt.Errorf("backup: retention keep must be at least 1, got %d", keep)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, fmt.Errorf("backup: read retention dir: %w", err)
	}
	type artifact struct {
		name      string
		createdAt string
	}
	var artifacts []artifact
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name(), encryptedManifestName))
		if err != nil {
			continue // not an encrypted backup artifact set
		}
		var outer EncryptedManifest
		if err := json.Unmarshal(raw, &outer); err != nil {
			continue
		}
		artifacts = append(artifacts, artifact{name: entry.Name(), createdAt: outer.CreatedAt})
	}
	sort.Slice(artifacts, func(i, j int) bool { return artifacts[i].createdAt < artifacts[j].createdAt })
	removed := 0
	for len(artifacts) > keep {
		oldest := artifacts[0]
		if err := os.RemoveAll(filepath.Join(dir, oldest.name)); err != nil {
			return removed, fmt.Errorf("backup: prune %q: %w", oldest.name, err)
		}
		artifacts = artifacts[1:]
		removed++
	}
	return removed, nil
}

// Schedule describes a periodic encrypted-backup schedule (P8-002). Due
// reports whether a run is owed at now given the last successful run; a zero
// lastRun means a run is always due (first run).
type Schedule struct {
	Interval time.Duration
}

// Due reports whether a backup run is owed at now.
func (s Schedule) Due(lastRun, now time.Time) bool {
	if s.Interval <= 0 {
		return false
	}
	if lastRun.IsZero() {
		return true
	}
	return !now.Before(lastRun.Add(s.Interval))
}
