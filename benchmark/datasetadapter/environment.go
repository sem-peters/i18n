package datasetadapter

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/sempeters/i18n/benchmark/dataset"
	"github.com/sempeters/i18n/internal/canonical"
)

// BuildCJSONEnvironmentSnapshot converts an explicit whole-environment fixture.
// Declared namespaces are retained even when they have no keys. Every included
// key must contain every declared locale; explicit null and empty string remain
// distinct, and every value retains its own revision.
func BuildCJSONEnvironmentSnapshot(application, environment string, locales, namespaces []string, values []dataset.Value, options CJSONSnapshotOptions) (canonical.Snapshot, error) {
	if application == "" || environment == "" {
		return canonical.Snapshot{}, errors.New("datasetadapter: application and environment are required")
	}
	if len(locales) == 0 {
		return canonical.Snapshot{}, errors.New("datasetadapter: at least one locale is required")
	}
	localeSet := make(map[string]struct{}, len(locales))
	for _, locale := range locales {
		if _, exists := localeSet[locale]; exists {
			return canonical.Snapshot{}, fmt.Errorf("datasetadapter: duplicate locale %q", locale)
		}
		localeSet[locale] = struct{}{}
	}
	namespaceSet := make(map[string]struct{}, len(namespaces))
	for _, namespace := range namespaces {
		if _, exists := namespaceSet[namespace]; exists {
			return canonical.Snapshot{}, fmt.Errorf("datasetadapter: duplicate namespace %q", namespace)
		}
		namespaceSet[namespace] = struct{}{}
	}
	grouped := make(map[string][]dataset.Value, len(namespaces))
	for _, value := range values {
		if value.Application != application || value.Environment != environment {
			return canonical.Snapshot{}, fmt.Errorf("datasetadapter: value scope %q/%q does not match requested scope", value.Application, value.Environment)
		}
		if _, ok := namespaceSet[value.Namespace]; !ok {
			return canonical.Snapshot{}, fmt.Errorf("datasetadapter: undeclared namespace %q", value.Namespace)
		}
		if _, ok := localeSet[value.Locale]; !ok {
			return canonical.Snapshot{}, fmt.Errorf("datasetadapter: undeclared locale %q", value.Locale)
		}
		grouped[value.Namespace] = append(grouped[value.Namespace], value)
	}
	sortedNamespaces := append([]string(nil), namespaces...)
	sort.Strings(sortedNamespaces)
	contentRevision := options.ContentRevision
	if contentRevision == "" {
		contentRevision = "1"
	}
	structureRevision := options.StructureRevision
	if structureRevision == "" {
		structureRevision = "1"
	}
	canonicalNamespaces := make([]canonical.Namespace, 0, len(sortedNamespaces))
	for _, namespace := range sortedNamespaces {
		namespaceOptions := options
		namespaceOptions.ContentRevision = contentRevision
		namespaceOptions.StructureRevision = structureRevision
		namespaceOptions.ExportStructureHash = ""
		snapshot, err := BuildCJSONNamespaceSnapshot(application, environment, namespace, locales, grouped[namespace], namespaceOptions)
		if err != nil {
			return canonical.Snapshot{}, err
		}
		canonicalNamespaces = append(canonicalNamespaces, snapshot.Namespaces[0])
	}
	exportHash, err := canonical.ExportStructureHash(locales, sortedNamespaces)
	if err != nil {
		return canonical.Snapshot{}, err
	}
	if options.ExportStructureHash != "" && options.ExportStructureHash != exportHash {
		return canonical.Snapshot{}, fmt.Errorf("datasetadapter: export structure hash %q does not match computed %q", options.ExportStructureHash, exportHash)
	}
	result := canonical.Snapshot{
		Target:         canonical.Target{Application: application, Environment: environment},
		Namespace:      nil,
		RevisionVector: canonical.RevisionVector{ContentRevision: contentRevision, StructureRevision: structureRevision, ExportStructureHash: exportHash},
		Locales:        append([]string(nil), locales...),
		Namespaces:     canonicalNamespaces,
	}
	if err := canonical.ValidateSnapshot(result); err != nil {
		return canonical.Snapshot{}, err
	}
	return result, nil
}

// EnvironmentCJSONSnapshot converts one current generator environment view.
// It materializes one environment, not the full dataset. Use the opt-in
// namespace-bounded streaming validator when retaining an environment is too
// expensive.
func EnvironmentCJSONSnapshot(ctx context.Context, view dataset.EnvironmentView, options CJSONSnapshotOptions) (canonical.Snapshot, error) {
	if ctx == nil {
		return canonical.Snapshot{}, errors.New("datasetadapter: nil context")
	}
	var values []dataset.Value
	if err := view.Stream(ctx, dataset.SinkFunc(func(_ context.Context, value dataset.Value) error {
		values = append(values, value)
		return nil
	})); err != nil {
		return canonical.Snapshot{}, err
	}
	locales := make([]string, 0)
	localeSet := make(map[string]struct{})
	namespaceSet := make(map[string]struct{})
	for _, value := range values {
		if _, ok := localeSet[value.Locale]; !ok {
			localeSet[value.Locale] = struct{}{}
			locales = append(locales, value.Locale)
		}
		namespaceSet[value.Namespace] = struct{}{}
	}
	namespaces := make([]string, 0, len(namespaceSet))
	for namespace := range namespaceSet {
		namespaces = append(namespaces, namespace)
	}
	return BuildCJSONEnvironmentSnapshot(view.Application(), view.Environment(), locales, namespaces, values, options)
}
