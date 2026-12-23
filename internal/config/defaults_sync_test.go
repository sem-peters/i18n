package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// TestDefaultsMatchContractFile_ReviewSpecM6 guards the documented defaults in
// docs/contract/defaults-v1.json against drift from the Go constants. The
// contract file is the machine-readable default catalog (ADR-0012); every
// value this package mirrors from it must stay in sync, and this test fails
// loudly when one side changes without the other.
func TestDefaultsMatchContractFile_ReviewSpecM6(t *testing.T) {
	path := filepath.Join("..", "..", "docs", "contract", "defaults-v1.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read contract defaults %s: %v", path, err)
	}
	var defaults struct {
		Database struct {
			Driver string `json:"driver"`
			Path   string `json:"path"`
		} `json:"database"`
		Retention struct {
			IdempotencySeconds       uint64 `json:"idempotencySeconds"`
			IdempotencyMinSeconds    uint64 `json:"idempotencyMinSeconds"`
			JobResultSeconds         uint64 `json:"jobResultSeconds"`
			JobResultMinSeconds      uint64 `json:"jobResultMinSeconds"`
			ReceiptValiditySeconds   uint64 `json:"receiptValiditySeconds"`
			ReceiptValidityFixed     bool   `json:"receiptValidityFixed"`
			RealtimeReplaySeconds    uint64 `json:"realtimeReplaySeconds"`
			RealtimeReplayMinSeconds uint64 `json:"realtimeReplayMinSeconds"`
			AuditSeconds             uint64 `json:"auditSeconds"`
			AuditMinSeconds          uint64 `json:"auditMinSeconds"`
		} `json:"retention"`
		RateLimits struct {
			LoginPerIp struct {
				PerMinute uint64 `json:"perMinute"`
				Burst     uint64 `json:"burst"`
			} `json:"loginPerIp"`
			LoginPerAccount struct {
				PerMinute uint64 `json:"perMinute"`
				Burst     uint64 `json:"burst"`
			} `json:"loginPerAccount"`
			OIDCStartPerIp struct {
				PerMinute uint64 `json:"perMinute"`
				Burst     uint64 `json:"burst"`
			} `json:"oidcStartPerIp"`
			ExportPerSubject struct {
				PerSecond uint64 `json:"perSecond"`
				Burst     uint64 `json:"burst"`
			} `json:"exportPerSubject"`
			WritePerSubject struct {
				PerSecond uint64 `json:"perSecond"`
				Burst     uint64 `json:"burst"`
			} `json:"writePerSubject"`
		} `json:"rateLimits"`
		TimeoutsSeconds struct {
			ReadHeader        uint64 `json:"readHeader"`
			ReadBody          uint64 `json:"readBody"`
			IdleConnection    uint64 `json:"idleConnection"`
			GracefulShutdown  uint64 `json:"gracefulShutdown"`
			StartupTimeout    uint64 `json:"startupTimeout"`
			ConnMaxLifetime   uint64 `json:"connMaxLifetime"`
			ConnMaxIdleTime   uint64 `json:"connMaxIdleTime"`
			ExportHandler     uint64 `json:"exportHandler"`
			LargeApplyHandler uint64 `json:"largeApplyHandler"`
		} `json:"timeoutsSeconds"`
		Concurrency struct {
			GlobalExports int `json:"globalExports"`
		} `json:"concurrency"`
		LimitsBytes struct {
			BulkUpsertRawBody          uint64 `json:"bulkUpsertRawBody"`
			BulkUpsertDecodedJSON      uint64 `json:"bulkUpsertDecodedJson"`
			BulkUpsertValues           uint64 `json:"bulkUpsertValues"`
			SnapshotTemporaryPerExport uint64 `json:"snapshotTemporaryPerExport"`
			AggregateTemporary         uint64 `json:"aggregateTemporary"`
		} `json:"limitsBytes"`
		Overload struct {
			RetryAfterSeconds uint64 `json:"retryAfterSeconds"`
		} `json:"overload"`
	}
	if err := json.Unmarshal(data, &defaults); err != nil {
		t.Fatalf("decode contract defaults: %v", err)
	}

	checks := []struct {
		name     string
		contract uint64
		goValue  uint64
	}{
		{"retention.idempotencySeconds", defaults.Retention.IdempotencySeconds, DefaultIdempotencyRetentionSeconds},
		{"retention.idempotencyMinSeconds", defaults.Retention.IdempotencyMinSeconds, MinIdempotencyRetentionSeconds},
		{"retention.jobResultSeconds", defaults.Retention.JobResultSeconds, DefaultJobResultRetentionSeconds},
		{"retention.jobResultMinSeconds", defaults.Retention.JobResultMinSeconds, MinJobResultRetentionSeconds},
		{"retention.receiptValiditySeconds", defaults.Retention.ReceiptValiditySeconds, ReceiptValiditySeconds},
		{"retention.realtimeReplaySeconds", defaults.Retention.RealtimeReplaySeconds, DefaultRealtimeReplayRetentionSeconds},
		{"retention.realtimeReplayMinSeconds", defaults.Retention.RealtimeReplayMinSeconds, MinRealtimeReplayRetentionSeconds},
		{"retention.auditSeconds", defaults.Retention.AuditSeconds, DefaultAuditRetentionSeconds},
		{"retention.auditMinSeconds", defaults.Retention.AuditMinSeconds, MinAuditRetentionSeconds},
		{"rateLimits.loginPerIp.perMinute", defaults.RateLimits.LoginPerIp.PerMinute, DefaultLoginPerIPPerMinute},
		{"rateLimits.loginPerIp.burst", defaults.RateLimits.LoginPerIp.Burst, DefaultLoginPerIPBurst},
		{"rateLimits.loginPerAccount.perMinute", defaults.RateLimits.LoginPerAccount.PerMinute, DefaultLoginPerAccountPerMinute},
		{"rateLimits.loginPerAccount.burst", defaults.RateLimits.LoginPerAccount.Burst, DefaultLoginPerAccountBurst},
		{"rateLimits.oidcStartPerIp.perMinute", defaults.RateLimits.OIDCStartPerIp.PerMinute, DefaultOIDCStartPerIPPerMinute},
		{"rateLimits.oidcStartPerIp.burst", defaults.RateLimits.OIDCStartPerIp.Burst, DefaultOIDCStartPerIPBurst},
		{"timeoutsSeconds.readHeader", defaults.TimeoutsSeconds.ReadHeader, DefaultReadHeaderTimeoutSeconds},
		{"timeoutsSeconds.readBody", defaults.TimeoutsSeconds.ReadBody, DefaultReadBodyTimeoutSeconds},
		{"timeoutsSeconds.idleConnection", defaults.TimeoutsSeconds.IdleConnection, DefaultIdleTimeoutSeconds},
		{"timeoutsSeconds.gracefulShutdown", defaults.TimeoutsSeconds.GracefulShutdown, DefaultGracefulShutdownTimeoutSeconds},
		{"timeoutsSeconds.startupTimeout", defaults.TimeoutsSeconds.StartupTimeout, DefaultStartupTimeoutSeconds},
		{"timeoutsSeconds.connMaxLifetime", defaults.TimeoutsSeconds.ConnMaxLifetime, DefaultConnMaxLifetimeSeconds},
		{"timeoutsSeconds.connMaxIdleTime", defaults.TimeoutsSeconds.ConnMaxIdleTime, DefaultConnMaxIdleTimeSeconds},
		{"timeoutsSeconds.exportHandler", defaults.TimeoutsSeconds.ExportHandler, DefaultOverloadExportTimeoutSeconds},
		{"timeoutsSeconds.largeApplyHandler", defaults.TimeoutsSeconds.LargeApplyHandler, DefaultOverloadWriteTimeoutSeconds},
		{"rateLimits.exportPerSubject.perSecond", defaults.RateLimits.ExportPerSubject.PerSecond, DefaultOverloadExportPerSubjectPerSecond},
		{"rateLimits.exportPerSubject.burst", defaults.RateLimits.ExportPerSubject.Burst, DefaultOverloadExportPerSubjectBurst},
		{"rateLimits.writePerSubject.perSecond", defaults.RateLimits.WritePerSubject.PerSecond, DefaultOverloadWritePerSubjectPerSecond},
		{"rateLimits.writePerSubject.burst", defaults.RateLimits.WritePerSubject.Burst, DefaultOverloadWritePerSubjectBurst},
		{"concurrency.globalExports", uint64(defaults.Concurrency.GlobalExports), DefaultOverloadExportMaxConcurrent},
		{"concurrency.globalExports (snapshot.maxOpenFiles)", uint64(defaults.Concurrency.GlobalExports), DefaultOverloadSnapshotMaxOpenFiles},
		{"limitsBytes.bulkUpsertRawBody", defaults.LimitsBytes.BulkUpsertRawBody, DefaultOverloadWriteMaxBodyBytes},
		{"limitsBytes.bulkUpsertDecodedJson", defaults.LimitsBytes.BulkUpsertDecodedJSON, DefaultOverloadWriteMaxDecodedBytes},
		{"limitsBytes.bulkUpsertValues", defaults.LimitsBytes.BulkUpsertValues, DefaultOverloadWriteMaxValues},
		{"limitsBytes.snapshotTemporaryPerExport", defaults.LimitsBytes.SnapshotTemporaryPerExport, DefaultOverloadSnapshotMaxFileBytes},
		{"limitsBytes.aggregateTemporary", defaults.LimitsBytes.AggregateTemporary, DefaultOverloadSnapshotMaxTotalBytes},
		{"overload.retryAfterSeconds", defaults.Overload.RetryAfterSeconds, DefaultOverloadRetryAfterSeconds},
	}
	for _, check := range checks {
		if check.contract != check.goValue {
			t.Errorf("%s: contract = %d, Go constant = %d; update one side deliberately", check.name, check.contract, check.goValue)
		}
	}

	if defaults.Database.Driver != string(DriverSQLite) {
		t.Errorf("database.driver: contract = %q, Go default = %q", defaults.Database.Driver, DriverSQLite)
	}
	if defaults.Database.Path != DefaultSQLitePath {
		t.Errorf("database.path: contract = %q, Go default = %q", defaults.Database.Path, DefaultSQLitePath)
	}
	if !defaults.Retention.ReceiptValidityFixed {
		t.Error("retention.receiptValidityFixed: contract says configurable, Go treats it as fixed")
	}
}
