package commands

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/sempeters/i18n/benchmark/dataset"
	"github.com/sempeters/i18n/benchmark/datasetadapter"
)

type datasetValidationReport struct {
	Suite                         string                                       `json:"suite"`
	RequirementIDs                []string                                     `json:"requirement_ids"`
	Mode                          string                                       `json:"mode"`
	Status                        string                                       `json:"status"`
	StatusScope                   string                                       `json:"status_scope"`
	DatasetContentStatus          string                                       `json:"dataset_content_status"`
	ReferenceShapeConfirmed       bool                                         `json:"reference_shape_confirmed"`
	ReferenceSystemEvidenceStatus string                                       `json:"reference_system_evidence_status"`
	ProfileConformanceStatus      string                                       `json:"profile_conformance_status"`
	ProductSchemaStatus           string                                       `json:"product_schema_status"`
	AcceptanceStatus              string                                       `json:"acceptance_status"`
	AcceptanceEligible            bool                                         `json:"acceptance_eligible"`
	PerformanceStatus             string                                       `json:"performance_status"`
	Validation                    dataset.ValidationSummary                    `json:"validation"`
	IndependentProfile            *datasetadapter.ProfileVerification          `json:"independent_profile,omitempty"`
	WriteSequenceCoverage         *datasetadapter.WriteCoverage                `json:"write_sequence_coverage,omitempty"`
	SustainedReadView             dataset.NamespaceReadViewValidation          `json:"sustained_read_view"`
	NamespaceJSONFile             *fileEvidence                                `json:"namespace_json_file,omitempty"`
	CanonicalNamespaceFile        *fileEvidence                                `json:"canonical_namespace_file,omitempty"`
	CJSONStreamValidation         *datasetadapter.CJSONDatasetStreamValidation `json:"cjson_stream_validation,omitempty"`
	Reproduction                  reproductionCommand                          `json:"reproduction"`
	Warnings                      []string                                     `json:"warnings,omitempty"`
	Limitations                   []string                                     `json:"limitations,omitempty"`
}

type reproductionCommand struct {
	Command          string                  `json:"command"`
	Seed             string                  `json:"seed"`
	SeedHex          string                  `json:"seed_hex"`
	Profile          dataset.ProfileMetadata `json:"profile"`
	ApplicationIndex int                     `json:"application_index"`
	EnvironmentIndex int                     `json:"environment_index"`
	NamespaceIndex   int                     `json:"namespace_index"`
	Application      string                  `json:"application"`
	Environment      string                  `json:"environment"`
	Namespace        string                  `json:"namespace"`
	MediaType        string                  `json:"media_type"`
}

type fileEvidence struct {
	Path   string `json:"path"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
	Format string `json:"format,omitempty"`
}

func runDatasetValidation(ctx context.Context, args []string, stdout, stderr io.Writer) (int, error) {
	flags := flag.NewFlagSet("dataset_validation", flag.ContinueOnError)
	flags.SetOutput(stderr)
	smoke := flags.Bool("smoke", false, "validate the small smoke shape instead of the 20-million-value reference shape")
	seed := flags.String("seed", dataset.DefaultSeed, "complete dataset seed string")
	output := flags.String("output", "", "also write the JSON report to this path")
	namespaceJSON := flags.String("namespace-json", "", "optionally write the validated namespace artifact (legacy flag name): product CJSONv1 in reference mode, benchmark-owned JSON in smoke mode")
	cjsonStream := flags.Bool("cjson-stream", false, "additionally round-trip every namespace through bounded-memory canonical NDJSON stream validation")
	application := flags.Int("application", 0, "zero-based application index for the sustained-read view")
	environment := flags.Int("environment", 0, "zero-based environment index for the sustained-read view")
	namespace := flags.Int("namespace", 0, "zero-based namespace index for the sustained-read view")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0, nil
		}
		return 2, err
	}
	if flags.NArg() != 0 {
		return 2, fmt.Errorf("unexpected dataset_validation arguments: %v", flags.Args())
	}

	config := dataset.DefaultConfig()
	mode := runnerModeReference
	if *smoke {
		config = dataset.SmokeConfig()
		mode = runnerModeSmoke
	}
	config.Seed = *seed
	generator, err := dataset.New(config)
	if err != nil {
		return 1, err
	}
	validation, err := generator.Validate(ctx)
	if err != nil {
		return 1, err
	}
	var readView dataset.NamespaceReadViewValidation
	var productView datasetadapter.CJSONView
	if *smoke {
		readView, err = dataset.ValidateBenchmarkNamespaceReadView(ctx, generator, *application, *environment, *namespace)
	} else {
		readView, productView, err = datasetadapter.ValidateNamespaceCJSONReadView(ctx, generator, *application, *environment, *namespace, datasetadapter.CJSONSnapshotOptions{})
	}
	if err != nil {
		return 1, err
	}
	var independentProfile *datasetadapter.ProfileVerification
	var writeCoverage *datasetadapter.WriteCoverage
	if !*smoke {
		verification, err := datasetadapter.VerifyReferenceProfile(ctx, generator, &validation)
		if err != nil {
			return 1, err
		}
		independentProfile = &verification
		coverage, err := datasetadapter.AnalyzeWriteCoverage(ctx, generator, 36000)
		if err != nil {
			return 1, err
		}
		writeCoverage = &coverage
	}
	var streamValidation *datasetadapter.CJSONDatasetStreamValidation
	if *cjsonStream {
		stream, err := datasetadapter.ValidateCJSONDatasetNDJSONStream(ctx, generator, datasetadapter.CJSONStreamOptions{})
		if err != nil {
			return 1, err
		}
		streamValidation = &stream
	}
	command := fmt.Sprintf("go run ./cmd/benchmark dataset_validation -seed=%s", quoteCommandArgument(generator.Seed()))
	if *smoke {
		command += " -smoke"
	}
	if *cjsonStream {
		command += " -cjson-stream"
	}
	command += fmt.Sprintf(" -application=%d -environment=%d -namespace=%d", *application, *environment, *namespace)
	mediaType := readView.MediaType
	if mediaType == "" {
		mediaType = dataset.BenchmarkJSONFormat
	}
	report := datasetValidationReport{
		Suite: "dataset_validation", RequirementIDs: []string{"PERF-001", "PERF-005"},
		Mode: mode, StatusScope: "reference-acceptance-only-not-dataset-content",
		ReferenceShapeConfirmed:       config.Shape == dataset.ReferenceShape,
		ReferenceSystemEvidenceStatus: "not_evaluated_real_backend_product_hardware_and_performance_required",
		ProfileConformanceStatus:      "not_evaluated_independent_profile_verification_required",
		ProductSchemaStatus:           "not_confirmed", AcceptanceStatus: "not_evaluated",
		AcceptanceEligible: false, PerformanceStatus: "not_measured",
		Validation: validation, IndependentProfile: independentProfile, WriteSequenceCoverage: writeCoverage,
		SustainedReadView: readView, CJSONStreamValidation: streamValidation,
		Reproduction: reproductionCommand{
			Command: command, Seed: generator.Seed(), SeedHex: generator.SeedHex(), Profile: generator.Profile(),
			ApplicationIndex: *application, EnvironmentIndex: *environment, NamespaceIndex: *namespace,
			Application: readView.Application, Environment: readView.Environment, Namespace: readView.Namespace,
			MediaType: mediaType,
		},
		Warnings: append(append([]string(nil), readView.Blockers...), readView.Errors...),
		Limitations: []string{
			"Validation proves generated content and read-view integrity, not storage loading, server performance, backend/hardware identity, or real-system reference acceptance.",
		},
	}
	if *smoke {
		report.Limitations = append(report.Limitations, "Smoke mode uses benchmark-owned deterministic JSON, not product CJSONv1, and is not reference acceptance evidence.")
	} else {
		report.Limitations = append(report.Limitations, "Reference read-view evidence uses the product canonical codec on generated data; it is not an actual streamed product HTTP response or real backend/hardware/performance evidence.")
	}
	if streamValidation != nil {
		report.Warnings = append(report.Warnings, streamValidation.Errors...)
		report.Limitations = append(report.Limitations, "Optional CJSON stream validation is a bounded generated-codec round trip, not an independent real product response, backend run, hardware identity, or performance measurement.")
	}
	if independentProfile != nil {
		report.ProfileConformanceStatus = "invalid"
		if independentProfile.Valid && independentProfile.ManifestCountsMatch {
			report.ProfileConformanceStatus = "valid"
		}
		report.Warnings = append(report.Warnings, independentProfile.Warnings...)
		report.Warnings = append(report.Warnings, independentProfile.Errors...)
	}
	if readView.ProductCanonicalConfirmed {
		report.ProductSchemaStatus = "confirmed"
	}
	if *smoke {
		report.StatusScope = "smoke-mechanics-only-not-reference-acceptance"
		report.ProfileConformanceStatus = "not_evaluated_smoke_shape"
		report.Limitations = append(report.Limitations, "Smoke mode does not validate the 20-million-value reference shape and is not a substitute for reference evidence.")
	}
	if *namespaceJSON != "" {
		payload := productView.Body
		format := datasetadapter.CJSONFormatJSON
		if *smoke {
			payload, err = generator.NamespaceJSON(ctx, *application, *environment, *namespace)
			if err != nil {
				return 1, err
			}
			format = dataset.BenchmarkJSONFormat
		}
		if err := writeFilePrivate(*namespaceJSON, payload); err != nil {
			return 1, err
		}
		digest := sha256.Sum256(payload)
		artifact := &fileEvidence{Path: *namespaceJSON, Bytes: int64(len(payload)), SHA256: hex.EncodeToString(digest[:]), Format: format}
		report.NamespaceJSONFile = artifact
		if !*smoke {
			report.CanonicalNamespaceFile = artifact
		}
		if artifact.SHA256 != readView.PayloadSHA256 {
			return 1, fmt.Errorf("namespace artifact hash differs from validated read view")
		}
	}
	contentValid := validation.Complete && validation.Valid && readView.ContentValid
	if streamValidation != nil && (!streamValidation.Complete || !streamValidation.Valid || !streamValidation.ReferenceContentValid) {
		contentValid = false
	}
	if mode == runnerModeReference && report.ProfileConformanceStatus != "valid" {
		contentValid = false
	}
	// This command has no real product/backend/hardware/performance evidence
	// input, so reference mode cannot satisfy the final system boundary here.
	decision := resolveDatasetValidationStatus(mode, contentValid, report.ProfileConformanceStatus, readView, false, writeCoverage)
	report.Status = decision.status
	report.DatasetContentStatus = decision.datasetContentStatus
	report.AcceptanceStatus = decision.acceptanceStatus
	report.AcceptanceEligible = decision.acceptanceEligible
	if err := writeJSON(stdout, *output, report); err != nil {
		return 1, err
	}
	return decision.exitCode, nil
}

func quoteCommandArgument(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

const (
	runnerModeReference = "reference"
	runnerModeSmoke     = "smoke"
)
