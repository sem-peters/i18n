package dataset

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestSmokeValidationSummary(t *testing.T) {
	g := mustGenerator(t, SmokeShape, DefaultSeed)
	summary, err := g.Validate(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !summary.Complete || !summary.Valid || !summary.AllPresent || !summary.AllNonEmpty || !summary.AllInitialRevision {
		t.Fatalf("summary is not complete and valid: %+v", summary)
	}
	if summary.TotalValues != 72 || summary.LogicalKeys != 12 || summary.UniqueKeys != 12 ||
		summary.PresentValues != 72 || summary.NonEmptyValues != 72 || summary.InitialRevisionValues != 72 {
		t.Fatalf("wrong total/key/revision counts: %+v", summary)
	}
	if summary.InvalidKeys != 0 || summary.InvalidKeySuffixes != 0 || summary.DuplicateKeys != 0 ||
		summary.UnstableKeys != 0 || summary.InvalidUTF8Values != 0 || summary.InvalidRevisionValues != 0 {
		t.Fatalf("unexpected validation findings: %+v", summary)
	}
	if len(summary.PerApplicationEnvironment) != 4 || len(summary.PerNamespace) != 8 {
		t.Fatalf("wrong scope counts: %+v", summary)
	}
	if summary.ValueByteSizeHistogram.Count != 72 || summary.KeyLengthHistogram.Count != 12 ||
		summary.ValueByteSizeHistogram.PercentileMethod != NearestRankMethod || summary.KeyLengthHistogram.PercentileMethod != NearestRankMethod {
		t.Fatalf("wrong histogram metadata: %+v", summary)
	}
	fingerprint, err := g.Fingerprint(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if summary.ContentFingerprint != fingerprint {
		t.Fatalf("summary fingerprint = %q, Fingerprint = %q", summary.ContentFingerprint, fingerprint)
	}
	recordFingerprint, err := g.RecordFingerprint(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if summary.RecordFingerprint != recordFingerprint {
		t.Fatalf("summary record fingerprint = %q, RecordFingerprint = %q", summary.RecordFingerprint, recordFingerprint)
	}
	if summary.SchemaVersion != GeneratorSchemaVersion || summary.Seed != DefaultSeed || summary.Profile != DefaultProfile() ||
		summary.Profile.SchemaVersion != 1 || summary.Profile.ProfileVersion != "2026-12-22" || summary.InitialRevision != "1" {
		t.Fatalf("wrong manifest metadata: %+v", summary.Manifest)
	}
	encoded, err := json.Marshal(summary)
	if err != nil {
		t.Fatal(err)
	}
	for _, fragment := range []string{`"schema_version"`, `"profile"`, `"seed":"i18n-reference-v1|2026-12-21|0x5eedc0de"`, `"p50"`, `"p95"`, `"p99"`, `"initial_revision_values":72`} {
		if !strings.Contains(string(encoded), fragment) {
			t.Errorf("summary JSON missing %s", fragment)
		}
	}
}

func TestNearestRankBoundaries(t *testing.T) {
	for _, test := range []struct {
		count, percentile, want int64
	}{{1, 50, 1}, {1, 99, 1}, {20, 95, 19}, {100, 95, 95}, {101, 95, 96}, {200, 99, 198}} {
		if got := nearestRank(test.count, test.percentile); got != test.want {
			t.Errorf("nearestRank(%d,%d) = %d, want %d", test.count, test.percentile, got, test.want)
		}
	}
}

func TestValidationCancellationReturnsPartialSummary(t *testing.T) {
	g := mustGenerator(t, SmokeShape, DefaultSeed)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	summary, err := g.Validate(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Validate cancellation error = %v", err)
	}
	if summary.Complete || summary.Valid || summary.ContentFingerprint != "" || summary.RecordFingerprint != "" || summary.TotalValues != 0 {
		t.Fatalf("pre-canceled summary is not empty/partial: %+v", summary)
	}
}

func TestManifestCopiesAndPackageValidate(t *testing.T) {
	g := mustGenerator(t, SmokeShape, DefaultSeed)
	fingerprint, err := g.Fingerprint(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	manifest := g.ManifestWithFingerprint(fingerprint)
	manifest.ValueLengths[0].LengthMin = 999
	manifest.LocaleMappings[0].Locale = "changed"
	*manifest.LocaleMappings[0].GoogleTranslateCode = "changed"
	again := g.Manifest()
	if again.ValueLengths[0].LengthMin == 999 || again.LocaleMappings[0].Locale == "changed" || *again.LocaleMappings[0].GoogleTranslateCode == "changed" {
		t.Fatal("manifest exposed mutable generator storage")
	}
	summary, err := Validate(context.Background(), SmokeShape, DefaultSeed)
	if err != nil {
		t.Fatal(err)
	}
	if !summary.Valid || summary.ContentFingerprint != fingerprint {
		t.Fatalf("package Validate summary differs: %+v", summary)
	}
}
