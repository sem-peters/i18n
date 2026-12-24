package reference

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"

	"github.com/sempeters/i18n/benchmark/dataset"
	"github.com/sempeters/i18n/internal/domain"
)

// bulkUpsertChunkValues caps one loader BulkUpsert call well below the
// domain's normative ceilings (domain.MaxBulkUpsertValues = 10,000 values,
// domain.MaxBulkUpsertDecodedBytes = 32 MiB) so every call stays atomic and
// bounded.
const bulkUpsertChunkValues = 5000

// LoadEnvironment streams one generated reference environment into the domain
// store through the P3-005 atomic bulk upsert (chunked, set-based — the same
// write primitive the product uses), returning the loaded value count. The
// content of environment contentEnvIndex is written into environment
// contentEnvIndex itself.
func LoadEnvironment(ctx context.Context, store *domain.TranslationStore, generator *dataset.Generator, applicationID string, applicationIndex, environmentIndex int) (int64, error) {
	return LoadEnvironmentInto(ctx, store, generator, applicationID, applicationIndex, environmentIndex, environmentIndex)
}

// LoadEnvironmentInto streams the generated content of environment
// contentEnvIndex into the domain store under environment targetEnvIndex
// (chunked, set-based bulk upsert), returning the loaded value count. The two
// indices differ when the desired post-operation state places one
// environment's content into another environment — a copy's desired target
// state is the source environment's content mirrored into the target
// environment.
func LoadEnvironmentInto(ctx context.Context, store *domain.TranslationStore, generator *dataset.Generator, applicationID string, applicationIndex, contentEnvIndex, targetEnvIndex int) (int64, error) {
	view, err := generator.Environment(applicationIndex, contentEnvIndex)
	if err != nil {
		return 0, fmt.Errorf("reference: environment view: %w", err)
	}
	targetView, err := generator.Environment(applicationIndex, targetEnvIndex)
	if err != nil {
		return 0, fmt.Errorf("reference: target environment view: %w", err)
	}
	targetSlug := targetView.Environment()
	var count int64
	chunk := make([]domain.BulkUpsertItem, 0, bulkUpsertChunkValues)
	flush := func() error {
		if len(chunk) == 0 {
			return nil
		}
		if _, err := store.BulkUpsert(ctx, applicationID, targetSlug, chunk); err != nil {
			return fmt.Errorf("reference: bulk upsert chunk at %d values: %w", count, err)
		}
		chunk = chunk[:0]
		return nil
	}
	err = view.Stream(ctx, dataset.SinkFunc(func(_ context.Context, value dataset.Value) error {
		if !value.Present {
			return fmt.Errorf("reference: reference shape must be all-present, got missing %s/%s/%s", value.Namespace, value.Key, value.Locale)
		}
		chunk = append(chunk, domain.BulkUpsertItem{
			NamespaceSlug: value.Namespace,
			Key:           value.Key,
			Locale:        value.Locale,
			Value:         value.Value,
		})
		count++
		if len(chunk) >= bulkUpsertChunkValues {
			return flush()
		}
		return nil
	}))
	if err != nil {
		return count, err
	}
	if err := flush(); err != nil {
		return count, err
	}
	return count, nil
}

// ContentHash is the independent verification hash of one environment's
// complete content: the SHA-256 over the sorted key-presence tuples and the
// sorted value tuples. Both the expected side (generated view) and the
// observed side (independent store reads) are hashed with this exact function,
// so equality proves byte-exact content equality including key presence.
type ContentHash struct {
	KeysHash   string `json:"keys_hash"`
	ValuesHash string `json:"values_hash"`
	KeyCount   int64  `json:"key_count"`
	ValueCount int64  `json:"value_count"`
}

// HashGeneratedEnvironment hashes one generated environment view (the expected
// side of the atomicity proof). The view streams one item per value
// (namespace+key+locale), so key tuples are deduplicated to the distinct
// namespace+key set — exactly what the stored side's ListSnapshotKeys returns.
func HashGeneratedEnvironment(ctx context.Context, generator *dataset.Generator, applicationIndex, environmentIndex int) (ContentHash, error) {
	view, err := generator.Environment(applicationIndex, environmentIndex)
	if err != nil {
		return ContentHash{}, fmt.Errorf("reference: environment view: %w", err)
	}
	keySet := make(map[string]struct{})
	var valueTuples []string
	err = view.Stream(ctx, dataset.SinkFunc(func(_ context.Context, value dataset.Value) error {
		keySet[value.Namespace+"\x00"+value.Key] = struct{}{}
		if value.Present {
			valueTuples = append(valueTuples, value.Namespace+"\x00"+value.Key+"\x00"+value.Locale+"\x00"+value.Value)
		}
		return nil
	}))
	if err != nil {
		return ContentHash{}, err
	}
	keyTuples := make([]string, 0, len(keySet))
	for tuple := range keySet {
		keyTuples = append(keyTuples, tuple)
	}
	return hashTuples(keyTuples, valueTuples), nil
}

// HashStoredEnvironment hashes one environment's content read back through
// independent store reads (the observed side of the atomicity proof).
func HashStoredEnvironment(ctx context.Context, store *domain.TranslationStore, applicationID, environmentSlug string) (ContentHash, error) {
	keys, err := store.ListSnapshotKeys(ctx, applicationID, environmentSlug, nil)
	if err != nil {
		return ContentHash{}, fmt.Errorf("reference: list snapshot keys: %w", err)
	}
	values, err := store.ListSnapshotValues(ctx, applicationID, environmentSlug, nil)
	if err != nil {
		return ContentHash{}, fmt.Errorf("reference: list snapshot values: %w", err)
	}
	keyTuples := make([]string, 0, len(keys))
	for _, key := range keys {
		keyTuples = append(keyTuples, key.NamespaceSlug+"\x00"+key.Key)
	}
	valueTuples := make([]string, 0, len(values))
	for _, value := range values {
		valueTuples = append(valueTuples, value.NamespaceSlug+"\x00"+value.Key+"\x00"+value.Locale+"\x00"+value.Value)
	}
	return hashTuples(keyTuples, valueTuples), nil
}

// hashTuples sorts and hashes the key and value tuple sets.
func hashTuples(keyTuples, valueTuples []string) ContentHash {
	sort.Strings(keyTuples)
	sort.Strings(valueTuples)
	separator := []byte{0x01}
	keyHash := sha256.New()
	for _, tuple := range keyTuples {
		keyHash.Write([]byte(tuple))
		keyHash.Write(separator)
	}
	valueHash := sha256.New()
	for _, tuple := range valueTuples {
		valueHash.Write([]byte(tuple))
		valueHash.Write(separator)
	}
	return ContentHash{
		KeysHash:   hex.EncodeToString(keyHash.Sum(nil)),
		ValuesHash: hex.EncodeToString(valueHash.Sum(nil)),
		KeyCount:   int64(len(keyTuples)),
		ValueCount: int64(len(valueTuples)),
	}
}

// Equal reports full content equality (key presence and values).
func (h ContentHash) Equal(other ContentHash) bool {
	return h.KeysHash == other.KeysHash && h.ValuesHash == other.ValuesHash &&
		h.KeyCount == other.KeyCount && h.ValueCount == other.ValueCount
}
