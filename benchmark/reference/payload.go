package reference

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"sync"

	"github.com/sempeters/i18n/benchmark/dataset"
	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/translations"
)

// currentBasis reads the target environment's current content revision and the
// application structure revision (the review basis the desired payload
// declares).
func currentBasis(ctx context.Context, fixture *Fixture, targetSlug string) (contentRevision, structureRevision string, err error) {
	content, err := domain.EnvironmentContentRevisionOn(ctx, fixture.Handle.DB, fixture.Backend, fixture.Application.ID, targetSlug)
	if err != nil {
		return "", "", fmt.Errorf("reference: target content revision: %w", err)
	}
	revisions, err := fixture.Applications.Revisions(ctx, fixture.Application.ID)
	if err != nil {
		return "", "", fmt.Errorf("reference: application revisions: %w", err)
	}
	return strconv.FormatInt(content, 10), strconv.FormatInt(revisions.StructureRevision, 10), nil
}

// buildDesiredPayload renders the complete canonical desired-state document
// for the target environment from the generated reference content: every
// application namespace present, every key carrying every application locale
// as a string (the reference shape is all-present/non-empty), namespaces
// ASCII-sorted, keys sorted ascending within each namespace, locales in
// application order — the same document shape the P4-007 conformance fixtures
// build and the production parser strict-parses. The catalogs come from the
// leg shape (the structure SetupStructure actually installed), never from the
// normative profile directly, so developer smoke shapes build consistent
// payloads too.
func buildDesiredPayload(ctx context.Context, generator *dataset.Generator, shape LegShape, applicationIndex, environmentIndex int, applicationSlug, environmentSlug, contentRevision, structureRevision string) ([]byte, error) {
	view, err := generator.Environment(applicationIndex, environmentIndex)
	if err != nil {
		return nil, fmt.Errorf("reference: environment view: %w", err)
	}
	// namespace -> key -> locale -> value
	type keyEntry struct {
		key    string
		values map[string]string
	}
	namespaces := make(map[string]map[string]*keyEntry)
	err = view.Stream(ctx, dataset.SinkFunc(func(_ context.Context, value dataset.Value) error {
		if !value.Present {
			return fmt.Errorf("reference: desired payload requires all-present values, got missing %s/%s/%s", value.Namespace, value.Key, value.Locale)
		}
		ns := namespaces[value.Namespace]
		if ns == nil {
			ns = make(map[string]*keyEntry)
			namespaces[value.Namespace] = ns
		}
		entry := ns[value.Key]
		if entry == nil {
			entry = &keyEntry{key: value.Key, values: make(map[string]string)}
			ns[value.Key] = entry
		}
		entry.values[value.Locale] = value.Value
		return nil
	}))
	if err != nil {
		return nil, err
	}
	nsSlugs := make([]string, 0, len(namespaces))
	for slug := range namespaces {
		nsSlugs = append(nsSlugs, slug)
	}
	sort.Strings(nsSlugs)
	if len(nsSlugs) != len(shape.NamespaceSlugs) {
		return nil, fmt.Errorf("reference: desired payload namespaces %d, want %d", len(nsSlugs), len(shape.NamespaceSlugs))
	}
	namespaceObjects := make([]any, 0, len(nsSlugs))
	for _, nsSlug := range nsSlugs {
		keys := namespaces[nsSlug]
		keySlugs := make([]string, 0, len(keys))
		for key := range keys {
			keySlugs = append(keySlugs, key)
		}
		sort.Strings(keySlugs)
		keyObjects := make([]any, 0, len(keySlugs))
		for _, keySlug := range keySlugs {
			entry := keys[keySlug]
			values := canonical.Object{}
			for _, locale := range shape.Locales {
				text, ok := entry.values[locale]
				if !ok {
					return nil, fmt.Errorf("reference: desired key %s/%s omits locale %q", nsSlug, keySlug, locale)
				}
				values[locale] = text
			}
			keyObjects = append(keyObjects, canonical.Object{"key": keySlug, "values": values})
		}
		namespaceObjects = append(namespaceObjects, canonical.Object{"slug": nsSlug, "keys": keyObjects})
	}
	raw, err := canonical.Marshal(canonical.Object{
		"schemaVersion":             1,
		"kind":                      "desired-state",
		"target":                    canonical.Object{"application": applicationSlug, "environment": environmentSlug},
		"expectedContentRevision":   contentRevision,
		"expectedStructureRevision": structureRevision,
		"locales":                   shape.Locales,
		"namespaces":                namespaceObjects,
	})
	if err != nil {
		return nil, fmt.Errorf("reference: marshal desired payload: %w", err)
	}
	if len(raw) > translations.MaxExactReplaceBodyBytes {
		return nil, fmt.Errorf("reference: desired payload %d bytes exceeds the normative ceiling %d", len(raw), translations.MaxExactReplaceBodyBytes)
	}
	return raw, nil
}

// payloadCache caches the parsed desired-state payload of one leg, keyed by
// the declared review basis (identical across runs after a restore).
type payloadCache struct {
	mu     sync.Mutex
	shape  LegShape
	basis  string
	parsed *translations.DesiredStatePayload
	raw    []byte
	rawSHA string
}

// desiredPayload returns the parsed desired-state payload for the target
// environment, rebuilding it when the declared basis changed.
func (c *payloadCache) desiredPayload(ctx context.Context, fixture *Fixture, profile ProfileIdentity, targetSlug string) (translations.DesiredStatePayload, []byte, error) {
	contentRev, structRev, err := currentBasis(ctx, fixture, targetSlug)
	if err != nil {
		return translations.DesiredStatePayload{}, nil, err
	}
	basis := contentRev + "/" + structRev
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.parsed != nil && c.basis == basis {
		return *c.parsed, c.raw, nil
	}
	raw, err := buildDesiredPayload(ctx, c.shape.Generator, c.shape, c.shape.AppIndex, c.shape.TargetEnvIndex, c.shape.AppSlug, targetSlug, contentRev, structRev)
	if err != nil {
		return translations.DesiredStatePayload{}, nil, err
	}
	parsed, err := translations.ParseDesiredStatePayload(ctx, idempotency.MediaTypeCanonicalJSON, raw, "")
	if err != nil {
		return translations.DesiredStatePayload{}, nil, fmt.Errorf("reference: parse desired payload: %w", err)
	}
	c.parsed = &parsed
	c.basis = basis
	c.raw = raw
	return parsed, raw, nil
}
