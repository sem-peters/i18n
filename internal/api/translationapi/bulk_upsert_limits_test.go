package translationapi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// TestMaxBulkUpsertBodyBytesMatchesContract pins the bulk upsert wire body
// limit against the published contract (P3-005 round-1 M1): the
// implementation constant must equal docs/contract/defaults-v1.json
// limitsBytes.bulkUpsertRawBody (64 MiB, ADR-0012). The original
// implementation used 6×32 MiB + 1 MiB (~193 MiB), drifting from the
// published 64 MiB contract value with no test detecting it.
func TestMaxBulkUpsertBodyBytesMatchesContract(t *testing.T) {
	path := filepath.Join("..", "..", "..", "docs", "contract", "defaults-v1.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read contract defaults %s: %v", path, err)
	}
	var defaults struct {
		LimitsBytes struct {
			BulkUpsertRawBody     uint64 `json:"bulkUpsertRawBody"`
			BulkUpsertDecodedJSON uint64 `json:"bulkUpsertDecodedJson"`
			BulkUpsertValues      uint64 `json:"bulkUpsertValues"`
		} `json:"limitsBytes"`
	}
	if err := json.Unmarshal(data, &defaults); err != nil {
		t.Fatalf("decode contract defaults: %v", err)
	}
	if uint64(maxBulkUpsertBodyBytes) != defaults.LimitsBytes.BulkUpsertRawBody {
		t.Errorf("maxBulkUpsertBodyBytes = %d, want %d (docs/contract/defaults-v1.json limitsBytes.bulkUpsertRawBody)",
			maxBulkUpsertBodyBytes, defaults.LimitsBytes.BulkUpsertRawBody)
	}
}
