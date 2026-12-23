// Package smoke provides explicitly synthetic, dataset-backed adapters for
// exercising benchmark mechanics. It is not a product server, storage engine,
// realtime implementation, or source of acceptance evidence.
package smoke

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/sempeters/i18n/benchmark/dataset"
	"github.com/sempeters/i18n/benchmark/runner"
)

// Target serves generated views directly in process.
type Target struct {
	generator *dataset.Generator
	identity  runner.Identity
	hub       *Hub
	cjson     CJSONAdapter
}

// NewTarget constructs a synthetic target with initial CJSON revisions.
// datasetIdentity must come from the same validated generator used by the
// request factory. Canonical requests require a factory configured with
// CJSONHasher; benchmark-json requests retain the explicit non-product path.
func NewTarget(generator *dataset.Generator, backend string, datasetIdentity runner.DatasetIdentity, hub *Hub) (*Target, error) {
	return NewTargetWithCJSONOptions(generator, backend, datasetIdentity, hub, CJSONSnapshotOptions{})
}

// NewTargetWithCJSONOptions constructs a synthetic target with an explicit
// coherent CJSON revision vector. Non-initial revisions must come from the
// same synthetic state as the generator and request factory.
func NewTargetWithCJSONOptions(generator *dataset.Generator, backend string, datasetIdentity runner.DatasetIdentity, hub *Hub, options CJSONSnapshotOptions) (*Target, error) {
	if generator == nil || hub == nil {
		return nil, errors.New("smoke: generator and WebSocket hub are required")
	}
	return &Target{
		generator: generator, hub: hub, cjson: CJSONAdapter{Options: options},
		identity: runner.Identity{
			Backend: backend, ServerVersion: "synthetic-smoke-double", Node: "in-process-not-reference-node",
			Dataset: datasetIdentity, Synthetic: true,
			IdentityNote: "dataset-backed in-process smoke double; not a product backend",
		},
	}, nil
}

// BenchmarkIdentity implements runner.IdentityProvider.
func (t *Target) BenchmarkIdentity(context.Context) (runner.Identity, error) { return t.identity, nil }

// Do executes a generated read or an in-memory write notification. Read bytes
// are dispatched by their explicit format; benchmark JSON is never relabeled
// as product canonical JSON.
func (t *Target) Do(ctx context.Context, request runner.Request) (runner.Result, error) {
	started := time.Now()
	result := runner.Result{StatusCode: 200}
	switch request.Operation {
	case runner.OperationNamespaceRead:
		if err := validateReadRequest(request); err != nil {
			return runner.Result{}, err
		}
		view, err := t.generator.NamespaceBySlug(request.Application, request.Environment, request.Namespace)
		if err != nil {
			return runner.Result{}, err
		}
		if request.Format == runner.FormatCanonicalJSON {
			read, err := t.cjson.NamespaceCJSONView(ctx, view)
			if err != nil {
				return runner.Result{}, err
			}
			return newCJSONResult(read, started), nil
		}
		application, environment, namespace := view.Indices()
		validation, err := dataset.ValidateBenchmarkNamespaceReadView(ctx, t.generator, application, environment, namespace)
		if err != nil {
			return runner.Result{}, err
		}
		if !validation.Valid {
			return runner.Result{}, fmt.Errorf("smoke: invalid namespace view: %v", validation.Errors)
		}
		if validation.Format != runner.FormatBenchmarkJSON || validation.AcceptanceMode != dataset.ReadViewBenchmarkOnly ||
			validation.ProductCanonicalJSON || validation.CJSONV1Compliant || validation.ContentEncoding != runner.EncodingIdentity {
			return runner.Result{}, errors.New("smoke: benchmark namespace validator returned ambiguous product/format evidence")
		}
		result.BytesReceived = int64(validation.PayloadBytes)
		result.PayloadSHA256 = validation.PayloadSHA256
		result.ValueCount = validation.ObservedValues
		result.AllPresentNonEmpty = validation.AllPresentNonEmpty
		result.Format = validation.Format
		result.ContentEncoding = validation.ContentEncoding
		result.Evidence = benchmarkReadEvidence(validation.PayloadSHA256)
		result.ServerTiming = syntheticTiming(started, time.Now())
	case runner.OperationFullEnvironmentRead:
		if err := validateReadRequest(request); err != nil {
			return runner.Result{}, err
		}
		view, err := t.environmentBySlug(request.Application, request.Environment)
		if err != nil {
			return runner.Result{}, err
		}
		if request.Format == runner.FormatCanonicalJSON {
			read, err := t.cjson.EnvironmentCJSONView(ctx, view)
			if err != nil {
				return runner.Result{}, err
			}
			return newCJSONResult(read, started), nil
		}
		hash := sha256.New()
		counter := &countingWriter{}
		if err := view.WriteJSON(ctx, io.MultiWriter(hash, counter)); err != nil {
			return runner.Result{}, err
		}
		var values, present, nonEmpty int64
		if err := view.ForEach(ctx, func(value dataset.Value) error {
			values++
			if value.Present {
				present++
				if value.Value != "" {
					nonEmpty++
				}
			}
			return nil
		}); err != nil {
			return runner.Result{}, err
		}
		result.BytesReceived = counter.n
		result.PayloadSHA256 = hex.EncodeToString(hash.Sum(nil))
		result.ValueCount = values
		result.AllPresentNonEmpty = values == view.Count() && present == values && nonEmpty == values
		result.Format = runner.FormatBenchmarkJSON
		result.ContentEncoding = runner.EncodingIdentity
		result.Evidence = benchmarkReadEvidence(result.PayloadSHA256)
		result.ServerTiming = syntheticTiming(started, time.Now())
	case runner.OperationMetadataRead:
		result.BytesReceived = 2
	case runner.OperationSingleValueWrite:
		sequence, recipients, err := t.hub.Publish(ctx)
		if err != nil {
			return runner.Result{}, err
		}
		result.EventCommitted = true
		result.EventSequence = sequence
		result.ExpectedWSRecipients = recipients
	default:
		return runner.Result{}, fmt.Errorf("smoke: unsupported operation %q", request.Operation)
	}
	return result, nil
}

func validateReadRequest(request runner.Request) error {
	if request.ContentEncoding != runner.EncodingIdentity {
		return fmt.Errorf("smoke: read content encoding = %q, want identity", request.ContentEncoding)
	}
	switch request.Format {
	case runner.FormatCanonicalJSON, runner.FormatBenchmarkJSON:
		return nil
	default:
		return fmt.Errorf("smoke: unsupported read format %q", request.Format)
	}
}

func benchmarkReadEvidence(payloadSHA256 string) map[string]string {
	return map[string]string{
		"media_type":             "application/json",
		"representation_sha256":  payloadSHA256,
		"acceptance_mode":        string(dataset.ReadViewBenchmarkOnly),
		"product_canonical_json": "false",
	}
}

func newCJSONResult(read CJSONReadView, started time.Time) runner.Result {
	revision := read.Snapshot.RevisionVector
	return runner.Result{
		StatusCode:         200,
		BytesReceived:      read.View.ByteCount,
		PayloadSHA256:      read.View.PayloadSHA256,
		ValueCount:         read.ObservedValues,
		AllPresentNonEmpty: read.AllPresentNonEmpty,
		Format:             runner.FormatCanonicalJSON,
		ContentEncoding:    read.View.ContentEncoding,
		ServerTiming:       syntheticTiming(started, time.Now()),
		Evidence: map[string]string{
			"media_type":                  read.View.MediaType,
			"representation_sha256":       read.View.RepresentationSHA256,
			"content_revision":            revision.ContentRevision,
			"structure_revision":          revision.StructureRevision,
			"export_structure_hash":       revision.ExportStructureHash,
			"etag":                        read.ETag.Strong,
			"all_initial_revision":        strconv.FormatBool(read.AllInitialRevision),
			"initial_revision_values":     strconv.FormatInt(read.InitialRevisionValues, 10),
			"non_initial_revision_values": strconv.FormatInt(read.NonInitialRevisionValues, 10),
			"present_values":              strconv.FormatInt(read.PresentValues, 10),
			"non_empty_values":            strconv.FormatInt(read.NonEmptyValues, 10),
			"read_view_confirmed":         strconv.FormatBool(read.View.Evidence.ReadViewConfirmed),
		},
	}
}

// ColdReset is deliberately a no-op with incomplete evidence. It must never be
// mistaken for the service/database restart required by PERF-003.
func (t *Target) ColdReset(context.Context) (runner.ColdResetEvidence, error) {
	now := time.Now()
	return runner.ColdResetEvidence{
		ServiceRestarted: false, DatabaseRestarted: false, ApplicationCachesEmptied: false,
		ServiceEvidence:  "not restarted: synthetic in-process target",
		DatabaseEvidence: "not restarted: no database exists in the smoke target",
		CacheEvidence:    "no product application cache exists in the smoke target",
		Procedure:        []string{"no-op synthetic reset; real service/database/cache integration required"},
		StartedAt:        now, EndedAt: now, Synthetic: true,
	}, nil
}

func (t *Target) environmentBySlug(application, environment string) (dataset.EnvironmentView, error) {
	shape := t.generator.Shape()
	for applicationIndex := 0; applicationIndex < shape.Applications; applicationIndex++ {
		if shape.ApplicationSlug(applicationIndex) != application {
			continue
		}
		for environmentIndex := 0; environmentIndex < shape.Environments; environmentIndex++ {
			if shape.EnvironmentSlug(environmentIndex) == environment {
				return t.generator.Environment(applicationIndex, environmentIndex)
			}
		}
	}
	return dataset.EnvironmentView{}, fmt.Errorf("smoke: environment scope %q/%q not found", application, environment)
}

func syntheticTiming(started, ended time.Time) *runner.ServerTiming {
	return &runner.ServerTiming{
		Basis: runner.TimingSynthetic, HeadersParsedAt: started, FinalByteAt: ended,
		DurationNanos: ended.Sub(started).Nanoseconds(), FinalByteHandedToKernel: false,
		HeadersParsedEvidence: "in-process smoke start; not a request-header parser",
		FinalByteEvidence:     "in-process smoke completion; no kernel write occurred",
		Synthetic:             true,
	}
}

type countingWriter struct{ n int64 }

func (w *countingWriter) Write(p []byte) (int, error) {
	w.n += int64(len(p))
	return len(p), nil
}
