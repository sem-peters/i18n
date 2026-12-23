package domain

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// This file declares the shared pure descriptors owned by P1-006 and consumed
// by P1-007 (languages), P1-008 (namespaces), and P1-009 (environments).
//
// Every descriptor is a plain value with a validating constructor. Descriptors
// are virtual-only: they hold no database handle, run no SQL, and create no
// environment_languages/environment_namespaces rows, no physical missing-value
// shell rows, and no empty-shell key rows. Language and namespace availability
// in an environment is a virtual projection synthesized at read time from the
// application-owned rows plus the environment-local key input supplied by the
// caller; TestDescriptorPurity proves descriptor construction leaves every
// production table untouched on both backends.

// Locale grammar bounds from ADR-0007: 2-95 ASCII characters inclusive. The
// machine-readable pattern is docs/contract/schemas/common-v1.schema.json
// under $defs.locale, and TestLocalePatternMatchesContractSchema pins both
// together.
const (
	// MinLocaleLength is the shortest valid locale tag in bytes.
	MinLocaleLength = 2
	// MaxLocaleLength is the longest valid locale tag in bytes.
	MaxLocaleLength = 95
)

// localePattern is the ADR-0007 base regular expression for the canonical
// ASCII-only BCP-47 subset. Semantic checks in ValidateLocale additionally
// reject the undefined tag "und" and duplicate variant subtags.
var localePattern = regexp.MustCompile(`^(?:[a-z]{2,3}(?:-[A-Z][a-z]{3})?(?:-(?:[A-Z]{2}|[0-9]{3}))?(?:-(?:[a-z0-9]{5,8}|[0-9][a-z0-9]{3}))*(?:-x(?:-[a-z0-9]{1,8})+)?|x(?:-[a-z0-9]{1,8})+)$`)

// localeVariantPattern identifies variant subtags for the duplicate-variant
// semantic check. Script (Titlecase) and region (UPPERCASE) subtags can never
// match it, so only true variants are collected.
var localeVariantPattern = regexp.MustCompile(`^(?:[a-z0-9]{5,8}|[0-9][a-z0-9]{3})$`)

// ValidateLocale validates one locale tag against the ADR-0007 canonical
// ASCII BCP-47 subset, including the semantic rules: total length 2-95
// ASCII characters, canonical case already applied (reject rather than
// normalize), unique variant subtags, and rejection of the undefined tag
// "und", general extension singletons, underscores, whitespace, empty
// subtags, and non-ASCII characters. The value is used exactly as supplied.
func ValidateLocale(locale string) error {
	if len(locale) < MinLocaleLength || len(locale) > MaxLocaleLength {
		return fmt.Errorf("%w: length %d outside %d-%d bytes", ErrInvalidLocale, len(locale), MinLocaleLength, MaxLocaleLength)
	}
	if !localePattern.MatchString(locale) {
		return fmt.Errorf("%w: %q does not match the ADR-0007 grammar", ErrInvalidLocale, locale)
	}
	subtags := strings.Split(locale, "-")
	if subtags[0] == "und" {
		return fmt.Errorf("%w: %q is the undefined tag", ErrInvalidLocale, locale)
	}
	// Variant subtags must be unique within the tag. A private-use sequence
	// starts at the "x" subtag — which is the first subtag for private-use-
	// only tags — and its subtags are never variants.
	inPrivateUse := subtags[0] == "x"
	seenVariants := make(map[string]struct{})
	for _, subtag := range subtags[1:] {
		if subtag == "x" {
			inPrivateUse = true
			continue
		}
		if inPrivateUse {
			continue
		}
		if localeVariantPattern.MatchString(subtag) {
			if _, duplicate := seenVariants[subtag]; duplicate {
				return fmt.Errorf("%w: duplicate variant subtag %q in %q", ErrInvalidLocale, subtag, locale)
			}
			seenVariants[subtag] = struct{}{}
		}
	}
	return nil
}

// ApplicationIdentity is the pure application identity descriptor (DOM-002):
// the stable ID, the immutable instance-unique slug, and the separate mutable
// display name. It carries no revision or membership data.
type ApplicationIdentity struct {
	ID          string
	Slug        string
	DisplayName string
}

// NewApplicationIdentity validates and builds an application identity
// descriptor. It is a pure function: no database row is read or written.
func NewApplicationIdentity(id, slug, displayName string) (ApplicationIdentity, error) {
	if id == "" {
		return ApplicationIdentity{}, fmt.Errorf("%w: application identity: id must not be empty", ErrInvalidDescriptor)
	}
	if err := ValidateSlug(slug); err != nil {
		return ApplicationIdentity{}, fmt.Errorf("application identity: %w", err)
	}
	if err := ValidateDisplayName(displayName); err != nil {
		return ApplicationIdentity{}, fmt.Errorf("application identity: %w", err)
	}
	return ApplicationIdentity{ID: id, Slug: slug, DisplayName: displayName}, nil
}

// OrderedLocales is the pure ordered locale list descriptor with its default
// source locale (DOM-004). The order is the application's display/export
// order and is preserved exactly as supplied; the default source must be one
// of the listed locales. Domain-003 requires at least one locale.
type OrderedLocales struct {
	locales       []string
	defaultSource string
}

// NewOrderedLocales validates and builds an ordered locales descriptor. It
// rejects empty lists, invalid locale tags, duplicate locales, and a default
// source outside the list. The supplied slice is copied; later caller
// mutation cannot change the descriptor.
func NewOrderedLocales(locales []string, defaultSource string) (OrderedLocales, error) {
	if len(locales) == 0 {
		return OrderedLocales{}, fmt.Errorf("%w: ordered locales: at least one locale is required", ErrInvalidDescriptor)
	}
	seen := make(map[string]struct{}, len(locales))
	for index, locale := range locales {
		if err := ValidateLocale(locale); err != nil {
			return OrderedLocales{}, fmt.Errorf("ordered locales[%d]: %w", index, err)
		}
		if _, duplicate := seen[locale]; duplicate {
			return OrderedLocales{}, fmt.Errorf("%w: ordered locales: duplicate locale %q", ErrInvalidDescriptor, locale)
		}
		seen[locale] = struct{}{}
	}
	if _, ok := seen[defaultSource]; !ok {
		return OrderedLocales{}, fmt.Errorf("%w: ordered locales: default source %q is not in the locale list", ErrInvalidDescriptor, defaultSource)
	}
	return OrderedLocales{
		locales:       append([]string(nil), locales...),
		defaultSource: defaultSource,
	}, nil
}

// Locales returns the ordered locale list. The returned slice is a copy.
func (o OrderedLocales) Locales() []string {
	return append([]string(nil), o.locales...)
}

// DefaultSource returns the default source locale.
func (o OrderedLocales) DefaultSource() string {
	return o.defaultSource
}

// Len returns the number of ordered locales.
func (o OrderedLocales) Len() int {
	return len(o.locales)
}

// Position returns the zero-based position of locale in the order.
func (o OrderedLocales) Position(locale string) (int, bool) {
	for index, candidate := range o.locales {
		if candidate == locale {
			return index, true
		}
	}
	return 0, false
}

// NamespaceSlugs is the pure ASCII-sorted namespace slug set descriptor
// (DOM-005). Slugs are unique within the application and sorted ascending by
// ASCII byte order, which is the canonical namespace order for projections
// and export-structure hashes.
type NamespaceSlugs struct {
	slugs []string
}

// NewNamespaceSlugs validates and builds a namespace slug set descriptor.
// Each slug must satisfy the ADR-0006 grammar and be unique; the descriptor
// sorts them ascending by ASCII byte order. An empty set is valid: an
// application creates zero namespaces unless explicitly defined (DOM-003).
func NewNamespaceSlugs(slugs []string) (NamespaceSlugs, error) {
	seen := make(map[string]struct{}, len(slugs))
	sorted := append([]string(nil), slugs...)
	for _, slug := range sorted {
		if err := ValidateSlug(slug); err != nil {
			return NamespaceSlugs{}, fmt.Errorf("namespace slugs: %w", err)
		}
		if _, duplicate := seen[slug]; duplicate {
			return NamespaceSlugs{}, fmt.Errorf("%w: namespace slugs: duplicate slug %q", ErrInvalidDescriptor, slug)
		}
		seen[slug] = struct{}{}
	}
	sort.Strings(sorted)
	return NamespaceSlugs{slugs: sorted}, nil
}

// Slugs returns the ASCII-sorted namespace slugs. The returned slice is a
// copy.
func (n NamespaceSlugs) Slugs() []string {
	return append([]string(nil), n.slugs...)
}

// Len returns the number of namespace slugs.
func (n NamespaceSlugs) Len() int {
	return len(n.slugs)
}

// Contains reports whether slug is in the set.
func (n NamespaceSlugs) Contains(slug string) bool {
	index := sort.SearchStrings(n.slugs, slug)
	return index < len(n.slugs) && n.slugs[index] == slug
}

// EnvironmentIdentity is the pure environment identity descriptor (DOM-006):
// the immutable application-unique slug, the separate mutable display name,
// and the linear-order position within the application.
type EnvironmentIdentity struct {
	Slug        string
	DisplayName string
	Position    int
}

// EnvironmentLinearOrder is the pure linear environment order descriptor
// (DOM-006). Environments are held sorted by ascending position; positions
// must be unique and contiguous from 0, which makes predecessor resolution
// total. "Previous environment" means the immediate predecessor at execution
// time.
type EnvironmentLinearOrder struct {
	environments []EnvironmentIdentity
}

// NewEnvironmentLinearOrder validates and builds a linear environment order
// descriptor. Every environment must carry a valid slug and display name and
// a non-negative position; slugs and positions must be unique, and positions
// must form the contiguous range 0..n-1. An empty order is valid: an
// application creates zero environments unless explicitly defined (DOM-003).
func NewEnvironmentLinearOrder(environments []EnvironmentIdentity) (EnvironmentLinearOrder, error) {
	seenSlugs := make(map[string]struct{}, len(environments))
	seenPositions := make(map[int]struct{}, len(environments))
	ordered := append([]EnvironmentIdentity(nil), environments...)
	for index, environment := range ordered {
		if err := ValidateSlug(environment.Slug); err != nil {
			return EnvironmentLinearOrder{}, fmt.Errorf("environment order[%d]: %w", index, err)
		}
		if err := ValidateDisplayName(environment.DisplayName); err != nil {
			return EnvironmentLinearOrder{}, fmt.Errorf("environment order[%d]: %w", index, err)
		}
		if environment.Position < 0 {
			return EnvironmentLinearOrder{}, fmt.Errorf("%w: environment order[%d]: negative position %d", ErrInvalidDescriptor, index, environment.Position)
		}
		if _, duplicate := seenSlugs[environment.Slug]; duplicate {
			return EnvironmentLinearOrder{}, fmt.Errorf("%w: environment order: duplicate slug %q", ErrInvalidDescriptor, environment.Slug)
		}
		seenSlugs[environment.Slug] = struct{}{}
		if _, duplicate := seenPositions[environment.Position]; duplicate {
			return EnvironmentLinearOrder{}, fmt.Errorf("%w: environment order: duplicate position %d", ErrInvalidDescriptor, environment.Position)
		}
		seenPositions[environment.Position] = struct{}{}
	}
	for position := 0; position < len(ordered); position++ {
		if _, ok := seenPositions[position]; !ok {
			return EnvironmentLinearOrder{}, fmt.Errorf("%w: environment order: positions must be contiguous from 0 (missing %d)", ErrInvalidDescriptor, position)
		}
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Position < ordered[j].Position })
	return EnvironmentLinearOrder{environments: ordered}, nil
}

// Environments returns the environments in ascending linear order. The
// returned slice is a copy.
func (o EnvironmentLinearOrder) Environments() []EnvironmentIdentity {
	return append([]EnvironmentIdentity(nil), o.environments...)
}

// Len returns the number of environments in the order.
func (o EnvironmentLinearOrder) Len() int {
	return len(o.environments)
}

// BySlug returns the environment identity with this slug.
func (o EnvironmentLinearOrder) BySlug(slug string) (EnvironmentIdentity, bool) {
	for _, environment := range o.environments {
		if environment.Slug == slug {
			return environment, true
		}
	}
	return EnvironmentIdentity{}, false
}

// Predecessor returns the immediate predecessor of the environment with this
// slug in the linear order. The first environment and unknown slugs have no
// predecessor.
func (o EnvironmentLinearOrder) Predecessor(slug string) (EnvironmentIdentity, bool) {
	for index, environment := range o.environments {
		if environment.Slug == slug {
			if index == 0 {
				return EnvironmentIdentity{}, false
			}
			return o.environments[index-1], true
		}
	}
	return EnvironmentIdentity{}, false
}

// Successor returns the immediate successor of the environment with this
// slug in the linear order. The last environment and unknown slugs have no
// successor.
func (o EnvironmentLinearOrder) Successor(slug string) (EnvironmentIdentity, bool) {
	for index, environment := range o.environments {
		if environment.Slug == slug {
			if index+1 >= len(o.environments) {
				return EnvironmentIdentity{}, false
			}
			return o.environments[index+1], true
		}
	}
	return EnvironmentIdentity{}, false
}

// EnvironmentLocalKeyInput is one environment-local translation key supplied
// as input to the virtual-only structure projection (P1-008/P1-009). Key
// presence and values are environment-specific (DOM-007); the descriptor
// carries identity only — never values — and creates no key rows.
type EnvironmentLocalKeyInput struct {
	EnvironmentSlug string
	NamespaceSlug   string
	Key             string
}

// EnvironmentKeyInputs is the validated set of environment-local key inputs
// supplied to a projection. Input order is preserved exactly; the set rejects
// duplicate (environment, namespace, key) identities because
// (namespace, translationKey) is the logical key identity within an
// environment (DOM-007).
//
// The descriptor checks presence only: the DOM-007 key grammar, exact-value
// semantics, and missing/empty behavior belong to P2-006, so keys are carried
// verbatim with no trimming or normalization.
//
// NewEnvironmentKeyInputs is the SINGLE grammar-validation point for key
// inputs: it validates both slugs against the ADR-0006 grammar, rejects empty
// keys, and rejects duplicate identities once, at construction. The fields
// are unexported, so the only values in existence are constructor-validated
// ones and the zero value (the valid empty set); ProjectStructure therefore
// does not repeat regex grammar validation per call — it re-checks only what
// construction cannot know (namespace membership of the projected
// environment's inputs against the declared set) plus the cheap non-empty and
// duplicate invariants on those inputs. This keeps per-call projection cost
// proportional to the projected environment's keys, not to the total
// cross-environment input count (P1-009 review round 1, F2).
type EnvironmentKeyInputs struct {
	inputs []EnvironmentLocalKeyInput
	// byEnvironment indexes inputs by environment slug in input order, so
	// ForEnvironment is proportional to the requested environment's inputs
	// rather than to the total input count. It is built once at construction;
	// the zero value and bypassed in-package values have a nil index and fall
	// back to a linear scan in ForEnvironment.
	byEnvironment map[string][]EnvironmentLocalKeyInput
}

// NewEnvironmentKeyInputs validates and builds an environment-local key input
// set. Environment and namespace slugs must satisfy the ADR-0006 grammar and
// keys must be non-empty; duplicate (environment, namespace, key) triples are
// rejected. An empty set is valid: a new environment has zero keys (DOM-006).
// The supplied slice is copied; later caller mutation cannot change the
// descriptor.
func NewEnvironmentKeyInputs(inputs []EnvironmentLocalKeyInput) (EnvironmentKeyInputs, error) {
	seen := make(map[EnvironmentLocalKeyInput]struct{}, len(inputs))
	ordered := append([]EnvironmentLocalKeyInput(nil), inputs...)
	byEnvironment := make(map[string][]EnvironmentLocalKeyInput, len(inputs))
	for index, input := range ordered {
		if err := ValidateSlug(input.EnvironmentSlug); err != nil {
			return EnvironmentKeyInputs{}, fmt.Errorf("key inputs[%d]: environment: %w", index, err)
		}
		if err := ValidateSlug(input.NamespaceSlug); err != nil {
			return EnvironmentKeyInputs{}, fmt.Errorf("key inputs[%d]: namespace: %w", index, err)
		}
		if input.Key == "" {
			return EnvironmentKeyInputs{}, fmt.Errorf("%w: key inputs[%d]: key must not be empty", ErrInvalidDescriptor, index)
		}
		if _, duplicate := seen[input]; duplicate {
			return EnvironmentKeyInputs{}, fmt.Errorf("%w: key inputs: duplicate key %q in namespace %q of environment %q",
				ErrInvalidDescriptor, input.Key, input.NamespaceSlug, input.EnvironmentSlug)
		}
		seen[input] = struct{}{}
		byEnvironment[input.EnvironmentSlug] = append(byEnvironment[input.EnvironmentSlug], input)
	}
	return EnvironmentKeyInputs{inputs: ordered, byEnvironment: byEnvironment}, nil
}

// Inputs returns the key inputs in the order they were supplied. The
// returned slice is a copy.
func (k EnvironmentKeyInputs) Inputs() []EnvironmentLocalKeyInput {
	return append([]EnvironmentLocalKeyInput(nil), k.inputs...)
}

// Len returns the number of key inputs.
func (k EnvironmentKeyInputs) Len() int {
	return len(k.inputs)
}

// ForEnvironment returns the key inputs for one environment, preserving
// input order. The returned slice is a copy; mutating it cannot change the
// descriptor. The lookup is proportional to the requested environment's
// inputs through the construction-time index; the zero value and bypassed
// in-package values (nil index) fall back to a linear scan.
func (k EnvironmentKeyInputs) ForEnvironment(environmentSlug string) []EnvironmentLocalKeyInput {
	if k.byEnvironment != nil {
		return append([]EnvironmentLocalKeyInput(nil), k.byEnvironment[environmentSlug]...)
	}
	var selected []EnvironmentLocalKeyInput
	for _, input := range k.inputs {
		if input.EnvironmentSlug == environmentSlug {
			selected = append(selected, input)
		}
	}
	return selected
}
