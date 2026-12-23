package smoke

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/sempeters/i18n/benchmark/dataset"
	"github.com/sempeters/i18n/benchmark/datasetadapter"
	"github.com/sempeters/i18n/internal/canonical"
)

// CJSONSnapshotOptions supplies the synthetic target's coherent revision
// vector. Empty content and structure revisions select the initial revision.
type CJSONSnapshotOptions = datasetadapter.CJSONSnapshotOptions

// CJSONReadView is an independently validated product-codec representation of
// synthetic generator data. Body and all metadata come from the same actual
// uncompressed bytes. It is smoke evidence, not a real backend response.
type CJSONReadView struct {
	View                     datasetadapter.CJSONView
	Snapshot                 canonical.Snapshot
	ETag                     canonical.ETag
	ExpectedValues           int64
	ObservedValues           int64
	PresentValues            int64
	NonEmptyValues           int64
	InitialRevisionValues    int64
	NonInitialRevisionValues int64
	AllPresentNonEmpty       bool
	AllInitialRevision       bool
}

// CJSONViewProvider exposes the complete read representation to request
// factories and consumers that need more than runner.Result's legacy fields.
type CJSONViewProvider interface {
	NamespaceCJSONView(context.Context, dataset.NamespaceView) (CJSONReadView, error)
	EnvironmentCJSONView(context.Context, dataset.EnvironmentView) (CJSONReadView, error)
}

// CJSONAdapter converts generated values with the exported product CJSON
// adapter. It retains value presence, empty strings, and every value revision.
// Environment conversion retains a smoke-sized snapshot; it is not a
// bounded-memory reference exporter. Input and timing remain synthetic and are
// not acceptance evidence.
type CJSONAdapter struct {
	Options CJSONSnapshotOptions
}

var _ CJSONViewProvider = CJSONAdapter{}

// NamespaceCJSONView builds and validates one canonical JSON namespace view.
func (a CJSONAdapter) NamespaceCJSONView(ctx context.Context, view dataset.NamespaceView) (CJSONReadView, error) {
	snapshot, err := datasetadapter.NamespaceCJSONSnapshot(ctx, view, a.Options)
	if err != nil {
		return CJSONReadView{}, fmt.Errorf("smoke: build namespace CJSON snapshot: %w", err)
	}
	read, err := EncodeCJSONReadView(ctx, snapshot, view.Count())
	if err != nil {
		return CJSONReadView{}, fmt.Errorf("smoke: encode namespace CJSON view: %w", err)
	}
	return read, nil
}

// EnvironmentCJSONView builds one whole-environment canonical JSON snapshot.
// Namespace slugs are sorted as required by CJSONv1; locale order remains the
// generator's normative first-appearance order.
func (a CJSONAdapter) EnvironmentCJSONView(ctx context.Context, view dataset.EnvironmentView) (CJSONReadView, error) {
	snapshot, err := a.environmentSnapshot(ctx, view)
	if err != nil {
		return CJSONReadView{}, err
	}
	read, err := EncodeCJSONReadView(ctx, snapshot, view.Count())
	if err != nil {
		return CJSONReadView{}, fmt.Errorf("smoke: encode environment CJSON view: %w", err)
	}
	return read, nil
}

// EncodeCJSONReadView uses the production CJSON JSON codec, independently
// validates the actual bytes and structured evidence, then derives value and
// revision observations from a fresh parse of those bytes.
func EncodeCJSONReadView(ctx context.Context, snapshot canonical.Snapshot, expectedValues int64) (CJSONReadView, error) {
	if expectedValues < 0 {
		return CJSONReadView{}, errors.New("smoke: negative expected CJSON value count")
	}
	encoded, _, err := datasetadapter.NewCJSONView(ctx, snapshot, datasetadapter.CJSONFormatJSON)
	if err != nil {
		return CJSONReadView{}, err
	}
	if encoded.MediaType != datasetadapter.CJSONViewMediaType || encoded.ContentEncoding != datasetadapter.CJSONViewEncoding {
		return CJSONReadView{}, fmt.Errorf("smoke: unexpected CJSON media type/encoding %q/%q", encoded.MediaType, encoded.ContentEncoding)
	}
	validation, err := datasetadapter.ValidateCJSONView(encoded, snapshot, encoded.Evidence)
	if err != nil {
		return CJSONReadView{}, err
	}
	if !validation.Valid {
		return CJSONReadView{}, errors.New("smoke: CJSON evidence validation failed: " + strings.Join(validation.Errors, "; "))
	}
	etag, parsed, err := datasetadapter.CJSONViewETag(encoded)
	if err != nil {
		return CJSONReadView{}, fmt.Errorf("smoke: compute CJSON ETag: %w", err)
	}
	read := CJSONReadView{
		View: encoded, Snapshot: parsed, ETag: etag, ExpectedValues: expectedValues,
	}
	for _, namespace := range parsed.Namespaces {
		for _, key := range namespace.Keys {
			for locale, value := range key.Values {
				read.ObservedValues++
				if value.Present {
					read.PresentValues++
					if value.Text != "" {
						read.NonEmptyValues++
					}
				}
				if key.Revisions[locale] == dataset.InitialValueRevision {
					read.InitialRevisionValues++
				} else {
					read.NonInitialRevisionValues++
				}
			}
		}
	}
	read.AllPresentNonEmpty = read.ObservedValues == expectedValues &&
		read.PresentValues == expectedValues && read.NonEmptyValues == expectedValues
	read.AllInitialRevision = read.ObservedValues == expectedValues &&
		read.InitialRevisionValues == expectedValues && read.NonInitialRevisionValues == 0
	return read, nil
}

// CJSONHasher adapts the complete CJSON read views to datasetadapter.Hasher so
// the existing request factory precomputes the same payload hash that Target
// returns. ProductAPISchemaEvidence remains empty: a synthetic codec adapter
// does not confirm a deployed product HTTP API schema.
type CJSONHasher struct {
	Adapter CJSONAdapter
}

var _ datasetadapter.Hasher = CJSONHasher{}
var _ CJSONViewProvider = CJSONHasher{}

// NamespaceSHA256 implements datasetadapter.Hasher.
func (h CJSONHasher) NamespaceSHA256(ctx context.Context, view dataset.NamespaceView) (string, error) {
	read, err := h.NamespaceCJSONView(ctx, view)
	if err != nil {
		return "", err
	}
	return read.View.PayloadSHA256, nil
}

// EnvironmentSHA256 implements datasetadapter.Hasher.
func (h CJSONHasher) EnvironmentSHA256(ctx context.Context, view dataset.EnvironmentView) (string, error) {
	read, err := h.EnvironmentCJSONView(ctx, view)
	if err != nil {
		return "", err
	}
	return read.View.PayloadSHA256, nil
}

// ProductAPISchemaEvidence implements datasetadapter.Hasher without making a
// product deployment or acceptance claim.
func (CJSONHasher) ProductAPISchemaEvidence() string { return "" }

// NamespaceCJSONView implements CJSONViewProvider.
func (h CJSONHasher) NamespaceCJSONView(ctx context.Context, view dataset.NamespaceView) (CJSONReadView, error) {
	return h.Adapter.NamespaceCJSONView(ctx, view)
}

// EnvironmentCJSONView implements CJSONViewProvider.
func (h CJSONHasher) EnvironmentCJSONView(ctx context.Context, view dataset.EnvironmentView) (CJSONReadView, error) {
	return h.Adapter.EnvironmentCJSONView(ctx, view)
}

type environmentNamespaceValues struct {
	slug   string
	values []dataset.Value
}

func (a CJSONAdapter) environmentSnapshot(ctx context.Context, view dataset.EnvironmentView) (canonical.Snapshot, error) {
	if ctx == nil {
		return canonical.Snapshot{}, errors.New("smoke: nil context")
	}
	var locales []string
	localeSet := make(map[string]struct{})
	namespaceIndexes := make(map[string]int)
	var namespaces []environmentNamespaceValues
	err := view.Stream(ctx, dataset.SinkFunc(func(_ context.Context, value dataset.Value) error {
		if _, exists := localeSet[value.Locale]; !exists {
			localeSet[value.Locale] = struct{}{}
			locales = append(locales, value.Locale)
		}
		index, exists := namespaceIndexes[value.Namespace]
		if !exists {
			index = len(namespaces)
			namespaceIndexes[value.Namespace] = index
			namespaces = append(namespaces, environmentNamespaceValues{slug: value.Namespace})
		}
		namespaces[index].values = append(namespaces[index].values, value)
		return nil
	}))
	if err != nil {
		return canonical.Snapshot{}, fmt.Errorf("smoke: stream environment for CJSON snapshot: %w", err)
	}
	if len(namespaces) == 0 {
		return canonical.Snapshot{}, errors.New("smoke: environment CJSON snapshot has no namespaces")
	}
	sort.Slice(namespaces, func(i, j int) bool { return namespaces[i].slug < namespaces[j].slug })

	namespaceOptions := a.Options
	expectedStructureHash := namespaceOptions.ExportStructureHash
	namespaceOptions.ExportStructureHash = ""
	snapshot := canonical.Snapshot{
		Target:  canonical.Target{Application: view.Application(), Environment: view.Environment()},
		Locales: append([]string(nil), locales...),
	}
	slugs := make([]string, 0, len(namespaces))
	for _, namespace := range namespaces {
		built, err := datasetadapter.BuildCJSONNamespaceSnapshot(
			view.Application(), view.Environment(), namespace.slug, locales, namespace.values, namespaceOptions,
		)
		if err != nil {
			return canonical.Snapshot{}, fmt.Errorf("smoke: build environment namespace %q CJSON snapshot: %w", namespace.slug, err)
		}
		if len(built.Namespaces) != 1 {
			return canonical.Snapshot{}, fmt.Errorf("smoke: namespace %q produced %d CJSON namespaces", namespace.slug, len(built.Namespaces))
		}
		if len(snapshot.Namespaces) == 0 {
			snapshot.RevisionVector.ContentRevision = built.RevisionVector.ContentRevision
			snapshot.RevisionVector.StructureRevision = built.RevisionVector.StructureRevision
		}
		snapshot.Namespaces = append(snapshot.Namespaces, built.Namespaces[0])
		slugs = append(slugs, namespace.slug)
	}
	structureHash, err := canonical.ExportStructureHash(locales, slugs)
	if err != nil {
		return canonical.Snapshot{}, fmt.Errorf("smoke: compute environment export structure hash: %w", err)
	}
	if expectedStructureHash != "" && expectedStructureHash != structureHash {
		return canonical.Snapshot{}, fmt.Errorf("smoke: export structure hash %q does not match computed %q", expectedStructureHash, structureHash)
	}
	snapshot.RevisionVector.ExportStructureHash = structureHash
	return snapshot, nil
}
