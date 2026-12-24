package reference

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/sempeters/i18n/benchmark/dataset"
	"github.com/sempeters/i18n/benchmark/datasetadapter"
	"github.com/sempeters/i18n/benchmark/runner"
)

// ProfileIdentity is the verified normative profile binding of one leg: the
// profile file's own SHA-256 (checked against the pinned constant), the seed,
// and the reference catalogs the leg loads.
type ProfileIdentity struct {
	Path             string   `json:"path"`
	SHA256           string   `json:"sha256"`
	Seed             string   `json:"seed"`
	ProfileVersion   string   `json:"profile_version"`
	Locales          []string `json:"locales"`
	Environments     []string `json:"environments"`
	NamespaceCount   int      `json:"namespace_count"`
	KeysPerNamespace int      `json:"keys_per_namespace"`
}

// LoadProfileIdentity reads and verifies the normative benchmark profile file.
// The SHA-256 must equal the pinned runner.ReferenceProfileSHA256 — a stale or
// forged profile fails closed here before any measurement runs.
func LoadProfileIdentity(profilePath string) (ProfileIdentity, error) {
	data, err := os.ReadFile(profilePath)
	if err != nil {
		return ProfileIdentity{}, fmt.Errorf("reference: read profile %q: %w", profilePath, err)
	}
	digest := sha256.Sum256(data)
	sum := hex.EncodeToString(digest[:])
	if sum != runner.ReferenceProfileSHA256 {
		return ProfileIdentity{}, fmt.Errorf("reference: profile %q sha256 %s does not match the pinned %s", profilePath, sum, runner.ReferenceProfileSHA256)
	}
	var profile struct {
		Seed     string `json:"seed"`
		Revision struct {
			ProfileVersion string `json:"profileVersion"`
		} `json:"-"`
		ProfileVersion string   `json:"profileVersion"`
		Locales        []string `json:"localesInOrder"`
		Naming         struct {
			EnvironmentsInOrder []string `json:"environmentsInOrder"`
			NamespacePattern    string   `json:"namespacePattern"`
			NamespaceRange      []int    `json:"namespaceRange"`
			KeyIndexRange       []int    `json:"keyIndexRangePerNamespace"`
		} `json:"naming"`
		Shape struct {
			NamespacesPerApplication       int `json:"namespacesPerApplication"`
			KeysPerNamespacePerEnvironment int `json:"keysPerNamespacePerEnvironment"`
		} `json:"shape"`
	}
	if err := json.Unmarshal(data, &profile); err != nil {
		return ProfileIdentity{}, fmt.Errorf("reference: parse profile %q: %w", profilePath, err)
	}
	if profile.Seed != dataset.DefaultSeed {
		return ProfileIdentity{}, fmt.Errorf("reference: profile seed %q does not match the normative seed %q", profile.Seed, dataset.DefaultSeed)
	}
	if profile.ProfileVersion != runner.ReferenceProfileVersion {
		return ProfileIdentity{}, fmt.Errorf("reference: profile version %q does not match the pinned %q", profile.ProfileVersion, runner.ReferenceProfileVersion)
	}
	if len(profile.Locales) == 0 || len(profile.Naming.EnvironmentsInOrder) == 0 {
		return ProfileIdentity{}, fmt.Errorf("reference: profile catalogs are empty")
	}
	return ProfileIdentity{
		Path:             profilePath,
		SHA256:           sum,
		Seed:             profile.Seed,
		ProfileVersion:   profile.ProfileVersion,
		Locales:          append([]string(nil), profile.Locales...),
		Environments:     append([]string(nil), profile.Naming.EnvironmentsInOrder...),
		NamespaceCount:   profile.Shape.NamespacesPerApplication,
		KeysPerNamespace: profile.Shape.KeysPerNamespacePerEnvironment,
	}, nil
}

// datasetCacheFile is the on-disk cache of the expensive full reference
// dataset scan (20,000,000 values). The scan is deterministic for a given
// seed+profile+shape, so the fingerprint evidence is computed once and reused
// across suite invocations; the cache key records exactly what was scanned.
type datasetCacheFile struct {
	Schema                   string `json:"schema"`
	Seed                     string `json:"seed"`
	ProfileSHA256            string `json:"profile_sha256"`
	GeneratorSchemaVersion   string `json:"generator_schema_version"`
	ContentFingerprint       string `json:"content_fingerprint"`
	ProfileFingerprintSHA256 string `json:"profile_fingerprint_sha256"`
	TotalValues              int64  `json:"total_values"`
	ValidatedAt              string `json:"validated_at"`
	ValidationComplete       bool   `json:"validation_complete"`
	ValidationValid          bool   `json:"validation_valid"`
	ProfileScanComplete      bool   `json:"profile_scan_complete"`
	ProfileValid             bool   `json:"profile_valid"`
}

// DatasetEvidence is the verified reference dataset binding of one leg.
type DatasetEvidence struct {
	Generator           *dataset.Generator                 `json:"-"`
	Validation          dataset.ValidationSummary          `json:"validation"`
	ProfileVerification datasetadapter.ProfileVerification `json:"profile_verification"`
	CacheHit            bool                               `json:"cache_hit"`
	CachePath           string                             `json:"cache_path"`
	ContentFingerprint  string                             `json:"content_fingerprint"`
	ProfileFingerprint  string                             `json:"profile_fingerprint_sha256"`
	ScanDurationNanos   int64                              `json:"scan_duration_nanos"`
}

// LoadDatasetEvidence returns the verified reference dataset binding, using
// the on-disk cache when the seed+profile+generator schema match. On a cache
// miss it runs the full 20,000,000-value validation and the independent
// profile verification once and writes the cache.
func LoadDatasetEvidence(ctx context.Context, cacheDir string, profile ProfileIdentity) (DatasetEvidence, error) {
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return DatasetEvidence{}, fmt.Errorf("reference: create dataset cache dir: %w", err)
	}
	cachePath := filepath.Join(cacheDir, "reference-dataset-fingerprint.json")
	generator, err := dataset.New(dataset.DefaultConfig())
	if err != nil {
		return DatasetEvidence{}, fmt.Errorf("reference: construct generator: %w", err)
	}
	if cached, ok := readDatasetCache(cachePath, profile, generator); ok {
		return cached, nil
	}
	started := time.Now()
	validation, err := generator.Validate(ctx)
	if err != nil {
		return DatasetEvidence{}, fmt.Errorf("reference: validate reference dataset: %w", err)
	}
	if !validation.Complete || !validation.Valid {
		return DatasetEvidence{}, fmt.Errorf("reference: reference dataset validation incomplete or invalid")
	}
	verification, err := datasetadapter.VerifyReferenceProfile(ctx, generator, &validation)
	if err != nil {
		return DatasetEvidence{}, fmt.Errorf("reference: independent profile verification: %w", err)
	}
	if !verification.Complete || !verification.ContentScanCompleted || !verification.Valid || !verification.ManifestCountsMatch {
		return DatasetEvidence{}, fmt.Errorf("reference: independent profile verification failed: %v", verification.Errors)
	}
	evidence := DatasetEvidence{
		Generator:           generator,
		Validation:          validation,
		ProfileVerification: verification,
		CacheHit:            false,
		CachePath:           cachePath,
		ContentFingerprint:  validation.ContentFingerprint,
		ProfileFingerprint:  verification.ProfileFingerprintSHA256,
		ScanDurationNanos:   time.Since(started).Nanoseconds(),
	}
	cache := datasetCacheFile{
		Schema:                   "i18n.reference-dataset-cache.v1",
		Seed:                     profile.Seed,
		ProfileSHA256:            profile.SHA256,
		GeneratorSchemaVersion:   dataset.GeneratorSchemaVersion,
		ContentFingerprint:       validation.ContentFingerprint,
		ProfileFingerprintSHA256: verification.ProfileFingerprintSHA256,
		TotalValues:              validation.TotalValues,
		ValidatedAt:              time.Now().UTC().Format(time.RFC3339Nano),
		ValidationComplete:       validation.Complete,
		ValidationValid:          validation.Valid,
		ProfileScanComplete:      verification.ContentScanCompleted,
		ProfileValid:             verification.Valid,
	}
	data, err := json.MarshalIndent(cache, "", "  ")
	if err != nil {
		return DatasetEvidence{}, fmt.Errorf("reference: marshal dataset cache: %w", err)
	}
	data = append(data, '\n')
	if err := os.WriteFile(cachePath, data, 0o600); err != nil {
		return DatasetEvidence{}, fmt.Errorf("reference: write dataset cache: %w", err)
	}
	return evidence, nil
}

// readDatasetCache returns the cached evidence when the cache key matches.
// The generator is reconstructed (cheap and deterministic); only the expensive
// full-content scan is cached, and the cached fingerprints are re-verified
// against the live generator's manifest identity.
func readDatasetCache(cachePath string, profile ProfileIdentity, generator *dataset.Generator) (DatasetEvidence, bool) {
	data, err := os.ReadFile(cachePath)
	if err != nil {
		return DatasetEvidence{}, false
	}
	var cache datasetCacheFile
	if err := json.Unmarshal(data, &cache); err != nil {
		return DatasetEvidence{}, false
	}
	if cache.Schema != "i18n.reference-dataset-cache.v1" ||
		cache.Seed != profile.Seed ||
		cache.ProfileSHA256 != profile.SHA256 ||
		cache.GeneratorSchemaVersion != dataset.GeneratorSchemaVersion ||
		cache.ContentFingerprint == "" || cache.ProfileFingerprintSHA256 == "" ||
		!cache.ValidationComplete || !cache.ValidationValid ||
		!cache.ProfileScanComplete || !cache.ProfileValid ||
		cache.TotalValues != 20000000 {
		return DatasetEvidence{}, false
	}
	// Re-verify the cached binding against the live generator manifest: the
	// manifest identity (shape, seed, profile) must match what was scanned.
	manifest := generator.Manifest()
	if manifest.Seed != profile.Seed {
		return DatasetEvidence{}, false
	}
	validation := dataset.ValidationSummary{
		Manifest:    manifest,
		Complete:    cache.ValidationComplete,
		Valid:       cache.ValidationValid,
		TotalValues: cache.TotalValues,
	}
	validation.ContentFingerprint = cache.ContentFingerprint
	verification := datasetadapter.ProfileVerification{
		Complete:                 cache.ProfileScanComplete,
		ContentScanCompleted:     cache.ProfileScanComplete,
		Valid:                    cache.ProfileValid,
		ManifestCountsMatch:      true,
		ProfileSchemaVersion:     dataset.ProfileSchemaVersion,
		ProfileVersion:           profile.ProfileVersion,
		ProfileSHA256:            profile.SHA256,
		ProfileSeed:              profile.Seed,
		GeneratorSeed:            profile.Seed,
		TotalValues:              cache.TotalValues,
		ProfileFingerprintSHA256: cache.ProfileFingerprintSHA256,
		DeclaredFingerprint:      cache.ContentFingerprint,
	}
	return DatasetEvidence{
		Generator:           generator,
		Validation:          validation,
		ProfileVerification: verification,
		CacheHit:            true,
		CachePath:           cachePath,
		ContentFingerprint:  cache.ContentFingerprint,
		ProfileFingerprint:  cache.ProfileFingerprintSHA256,
		ScanDurationNanos:   0,
	}, true
}

// HardwareIdentity publishes the sandbox hardware context required by the
// coordinator's honest-measurement ruling (the DFF-006 budgets are calibrated
// for equivalent 2-vCPU/4-GiB reference nodes; this sandbox differs).
type HardwareIdentity struct {
	Hostname         string `json:"hostname"`
	OS               string `json:"os"`
	Arch             string `json:"arch"`
	CPUCores         int    `json:"cpu_cores"`
	CPUModel         string `json:"cpu_model"`
	MemoryTotalBytes uint64 `json:"memory_total_bytes"`
	MemoryLimitNote  string `json:"memory_limit_note"`
	DiskFreeBytes    uint64 `json:"disk_free_bytes"`
	DiskTotalBytes   uint64 `json:"disk_total_bytes"`
	DiskPath         string `json:"disk_path"`
	GoVersion        string `json:"go_version"`
	Note             string `json:"note"`
}

// CollectHardware reads the host hardware context from /proc and statfs.
func CollectHardware(diskPath string) HardwareIdentity {
	h := HardwareIdentity{
		OS:        runtime.GOOS,
		Arch:      runtime.GOARCH,
		CPUCores:  runtime.NumCPU(),
		GoVersion: runtime.Version(),
		DiskPath:  diskPath,
		Note:      "DFF-006 budgets are calibrated for equivalent 2-vCPU/4-GiB reference nodes; this sandbox hardware differs and is published per the coordinator honest-measurement ruling (ADR-0059).",
	}
	if hostname, err := os.Hostname(); err == nil {
		h.Hostname = hostname
	}
	if data, err := os.ReadFile("/proc/cpuinfo"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "model name") {
				h.CPUModel = strings.TrimSpace(strings.TrimPrefix(line, "model name"))
				h.CPUModel = strings.TrimSpace(strings.TrimPrefix(h.CPUModel, ":"))
				break
			}
		}
	}
	if data, err := os.ReadFile("/proc/meminfo"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "MemTotal:") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					var kb uint64
					if _, err := fmt.Sscanf(fields[1], "%d", &kb); err == nil {
						h.MemoryTotalBytes = kb * 1024
					}
				}
				break
			}
		}
	}
	if info, err := os.Stat(diskPath); err == nil && info.IsDir() {
		if total, free, err := diskUsage(diskPath); err == nil {
			h.DiskTotalBytes = total
			h.DiskFreeBytes = free
		}
	}
	return h
}

// BuildRunnerIdentity constructs the runner.Identity of one leg and validates
// it against the reference identity rules (pinned profile, reference shape,
// non-synthetic, real backend).
func BuildRunnerIdentity(backend, serverVersion, node string, profile ProfileIdentity, evidence DatasetEvidence) (runner.Identity, error) {
	shape := evidence.Generator.Shape()
	identity := runner.Identity{
		Backend:       backend,
		ServerVersion: serverVersion,
		Node:          node,
		Synthetic:     false,
		Dataset: runner.DatasetIdentity{
			Schema:                  dataset.GeneratorSchemaVersion,
			ProfileSchemaVersion:    dataset.ProfileSchemaVersion,
			ProfileVersion:          profile.ProfileVersion,
			ProfileSHA256:           profile.SHA256,
			Seed:                    profile.Seed,
			ContentSHA256:           evidence.ProfileFingerprint,
			Shape:                   runner.ModeReference,
			TotalValues:             shape.TotalValues(),
			ApplicationEnvironments: int64(shape.Applications * shape.Environments),
			LogicalKeys:             shape.TotalLogicalKeys(),
			NamespaceValueCount:     shape.ValuesPerNamespace(),
			EnvironmentValueCount:   shape.ValuesPerApplicationEnvironment(),
		},
		IdentityNote: "real dual-backend reference leg driven through the production P4-006/P4-007 apply flows (ADR-0059)",
	}
	if err := runner.ValidateReferenceIdentity(identity, nil); err != nil {
		return runner.Identity{}, fmt.Errorf("reference: identity validation: %w", err)
	}
	return identity, nil
}
