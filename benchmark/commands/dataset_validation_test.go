package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sempeters/i18n/benchmark/dataset"
	"github.com/sempeters/i18n/benchmark/datasetadapter"
)

func TestDatasetValidationSmokeWithBoundedCJSONStream(t *testing.T) {
	artifact := filepath.Join(t.TempDir(), "namespace.json")
	var stdout, stderr bytes.Buffer
	exitCode, err := runDatasetValidation(context.Background(), []string{"-smoke", "-cjson-stream", "-namespace-json=" + artifact}, &stdout, &stderr)
	if err != nil || exitCode != 0 {
		t.Fatalf("smoke dataset validation exit=%d error=%v stderr=%s", exitCode, err, stderr.String())
	}
	var report datasetValidationReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.Status != "mechanics_valid" || report.DatasetContentStatus != "valid" ||
		report.AcceptanceStatus != "not_evaluated" || report.AcceptanceEligible || report.PerformanceStatus != "not_measured" ||
		report.ReferenceSystemEvidenceStatus == "" || report.Validation.TotalValues != 72 ||
		report.Validation.Profile != dataset.DefaultProfile() || report.SustainedReadView.Format != dataset.BenchmarkJSONFormat ||
		report.SustainedReadView.ProductCanonicalConfirmed {
		t.Fatalf("wrong smoke status/identity: %+v", report)
	}
	stream := report.CJSONStreamValidation
	if stream == nil || !stream.Complete || !stream.Valid || !stream.ReferenceContentValid ||
		stream.ObservedNamespaces != 8 || stream.ObservedValues != 72 || stream.EvidenceSHA256 == "" {
		t.Fatalf("missing bounded stream evidence: %+v", stream)
	}
	if !strings.Contains(report.Reproduction.Command, "-cjson-stream") {
		t.Fatalf("reproduction omits stream opt-in: %q", report.Reproduction.Command)
	}
	if report.NamespaceJSONFile == nil || report.NamespaceJSONFile.Format != dataset.BenchmarkJSONFormat || report.CanonicalNamespaceFile != nil {
		t.Fatalf("wrong smoke artifact identity: %+v", report)
	}
	contents, err := os.ReadFile(artifact)
	if err != nil {
		t.Fatal(err)
	}
	generator, err := dataset.NewSmokeGenerator()
	if err != nil {
		t.Fatal(err)
	}
	expected, err := generator.NamespaceJSON(context.Background(), 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(contents, expected) {
		t.Fatal("smoke artifact changed from benchmark-owned JSON")
	}
	if report.WriteSequenceCoverage != nil || report.IndependentProfile != nil {
		t.Fatal("smoke mode unexpectedly emitted reference-only evidence")
	}
	if stream.MaxNamespaceKeys != dataset.ReferenceKeysPerNamespace || stream.MaxRecordBytes <= 0 {
		t.Fatalf("stream bounds not reported: %+v", stream)
	}
	if stream.Format != datasetadapter.CJSONFormatNDJSON {
		t.Fatalf("wrong stream format: %q", stream.Format)
	}
}
