package canonical

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

const MaxValueBytes = 1 << 20

var (
	slugPattern   = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
	keyPattern    = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9_.-]{0,253}[A-Za-z0-9])?$`)
	localePattern = regexp.MustCompile(`^(?:[a-z]{2,3}(?:-[A-Z][a-z]{3})?(?:-(?:[A-Z]{2}|[0-9]{3}))?(?:-(?:[a-z0-9]{5,8}|[0-9][a-z0-9]{3}))*(?:-x(?:-[a-z0-9]{1,8})+)?|x(?:-[a-z0-9]{1,8})+)$`)
	sha256Pattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// ValidSha256Digest reports whether value carries the common-v1 sha256 wire
// shape ("sha256:" plus exactly 64 lowercase hex characters). It is the single
// shared shape check for every layer that validates a sha256 wire value
// (service and HTTP layers alike — P4-006 fix round ruling quality-5, recorded
// in ADR-0055: the duplicated per-layer validators were unified here so a
// future tightening cannot diverge between layers).
func ValidSha256Digest(value string) bool {
	return sha256Pattern.MatchString(value)
}

// ValidLocale reports whether locale carries the common-v1 locale shape (the
// same validation ValidateSnapshot applies to every locale it checks). It is
// the single shared shape check for layers that validate locale wire values
// outside a snapshot pass (the P4-007 exact-replace desired-state parser —
// ADR-0056), so a future tightening cannot diverge between layers.
func ValidLocale(locale string) bool {
	return validateLocale(locale) == nil
}

// Value distinguishes an absent map property, an explicit null (Present=false),
// and a present string including "" (Present=true, Text="").
type Value struct {
	Text    string
	Present bool
}

type Target struct {
	Application string
	Environment string
}

type RevisionVector struct {
	ContentRevision     string
	StructureRevision   string
	ExportStructureHash string
}

type Key struct {
	Namespace string // populated by NDJSON records; empty in JSON namespace objects
	Key       string
	Values    map[string]Value
	Revisions map[string]string
}

type Namespace struct {
	Slug string
	Keys []Key
}

type Snapshot struct {
	Target         Target
	Namespace      *string // nil is explicit whole-environment null
	RevisionVector RevisionVector
	Locales        []string
	Namespaces     []Namespace
}

type ETagTarget struct {
	Application string
	Environment string
	Namespace   *string
}

type ETagInput struct {
	ExportSchemaVersion  int
	Target               ETagTarget
	Format               string
	ContentRevision      string
	ExportStructureHash  string
	RepresentationSHA256 string
}

type ETag struct {
	Base   string
	Strong string
	Weak   string
}

// ExportStructureHash computes the published CJSONv1 export-structure input.
// Locale order is significant; namespace slugs must already be sorted unique.
func ExportStructureHash(locales, namespaces []string) (string, error) {
	return exportStructureHash(locales, namespaces, newLocaleCache())
}

// exportStructureHash is the cache-threaded form of ExportStructureHash: one
// validation pass shares its locale-validity cache with the caller (P3-001
// round-1 MAJOR-3c), so ValidateSnapshot does not re-validate the header
// locales it already checked.
func exportStructureHash(locales, namespaces []string, cache *localeCache) (string, error) {
	if err := validateLocales(locales, cache); err != nil {
		return "", err
	}
	if err := validateNamespaceSlugs(namespaces); err != nil {
		return "", err
	}
	encoded, err := Marshal(Object{
		"schemaVersion": 1,
		"kind":          "export-structure",
		"locales":       append([]string(nil), locales...),
		"namespaces":    append([]string(nil), namespaces...),
	})
	if err != nil {
		return "", err
	}
	return SHA256(encoded), nil
}

// localeCache memoizes validateLocale results within ONE validation pass
// (P3-001 round-1 MAJOR-3c). ValidateSnapshot previously called validateLocale
// for every (key, locale) pair in both the values and revisions maps — 2·K·L
// regex evaluations over at most L distinct locale strings. The cache is
// per-pass (never package-level), so it is thread-safe by construction,
// bounded by the distinct locale count of one snapshot, and cannot retain
// hostile input across requests. Error results are cached too, preserving the
// exact first-error behavior of the uncached pass.
type localeCache struct {
	seen map[string]error
}

func newLocaleCache() *localeCache {
	return &localeCache{seen: make(map[string]error, 8)}
}

func (c *localeCache) validate(locale string) error {
	if err, ok := c.seen[locale]; ok {
		return err
	}
	err := validateLocale(locale)
	c.seen[locale] = err
	return err
}

// ComputeETag implements ADR-0019 strong exact-byte algorithm v1. The
// representation hash must cover the actual uncompressed bytes, including any
// embedded structureRevision and NDJSON LFs. Algorithm v1 is independent of the
// negotiated export schema version: every positive safe schema version is
// hashed into the validator, while snapshot codecs themselves remain closed to
// schema v1. No incarnation or ABA input is part of this algorithm.
func ComputeETag(input ETagInput) (ETag, error) {
	var zero ETag
	if input.ExportSchemaVersion <= 0 || int64(input.ExportSchemaVersion) > MaxSafeInteger {
		return zero, fmt.Errorf("%w: invalid export schema %d", ErrSchema, input.ExportSchemaVersion)
	}
	if input.Format != "canonical-json" && input.Format != "canonical-ndjson" && input.Format != "locale-json" {
		return zero, fmt.Errorf("%w: invalid export format %q", ErrSchema, input.Format)
	}
	if err := validateSlug(input.Target.Application); err != nil {
		return zero, err
	}
	if err := validateSlug(input.Target.Environment); err != nil {
		return zero, err
	}
	if input.Target.Namespace != nil {
		if err := validateSlug(*input.Target.Namespace); err != nil {
			return zero, err
		}
	}
	if err := validateRevision(input.ContentRevision); err != nil {
		return zero, err
	}
	if !sha256Pattern.MatchString(input.ExportStructureHash) || !sha256Pattern.MatchString(input.RepresentationSHA256) {
		return zero, fmt.Errorf("%w: malformed structure or representation hash", ErrSchema)
	}
	var namespace any
	if input.Target.Namespace != nil {
		namespace = *input.Target.Namespace
	}
	encoded, err := Marshal(Object{
		"schemaVersion":       1,
		"kind":                "export-etag",
		"exportSchemaVersion": input.ExportSchemaVersion,
		"target": Object{
			"application": input.Target.Application,
			"environment": input.Target.Environment,
			"namespace":   namespace,
		},
		"format":               input.Format,
		"contentRevision":      input.ContentRevision,
		"exportStructureHash":  input.ExportStructureHash,
		"representationSha256": input.RepresentationSHA256,
	})
	if err != nil {
		return zero, err
	}
	digest := SHA256(encoded)
	base := "v1-" + strings.TrimPrefix(digest, "sha256:")
	return ETag{Base: base, Strong: `"` + base + `"`, Weak: `W/"` + base + `"`}, nil
}

// ConditionalStatus applies HTTP weak If-None-Match comparison for GET and
// HEAD. It uses the strong validator when present and otherwise falls back to
// the weak validator. A stale tag returns 200 so the caller emits the new
// coherent body; a current tag may return 304. Neither validator means 200.
func ConditionalStatus(ifNoneMatch string, current ETag) int {
	validator := current.Strong
	if validator == "" {
		validator = current.Weak
	}
	if validator != "" && WeakETagMatch(ifNoneMatch, validator) {
		return 304
	}
	return 200
}

// MarshalSnapshot validates and encodes snapshot-v1 JSON without a final LF.
func MarshalSnapshot(snapshot Snapshot) ([]byte, error) {
	if err := ValidateSnapshot(snapshot); err != nil {
		return nil, err
	}
	return Marshal(snapshotObject(snapshot, "snapshot"))
}

// MarshalValidatedSnapshot encodes snapshot-v1 JSON without a final LF for a
// snapshot that has ALREADY passed ValidateSnapshot, skipping the redundant
// re-validation pass (P3-001 round-1 MAJOR-3b: the export service validates
// exactly once, after its read transaction commits, and the HTTP layer then
// marshals without re-validating — at 10k keys × 20 locales the duplicate
// pass cost more than the marshal itself).
//
// Contract: the caller MUST have validated the snapshot on the same value
// (the export service's ExportSnapshot guarantees this on every return). The
// marshal itself still enforces the canonical codec rules (UTF-8, restricted
// numbers, cycle and depth bounds); only the snapshot-schema semantics pass
// is skipped. MarshalSnapshot remains the validating default for untrusted
// input.
func MarshalValidatedSnapshot(snapshot Snapshot) ([]byte, error) {
	return Marshal(snapshotObject(snapshot, "snapshot"))
}

// ParseSnapshot strictly validates canonical bytes and the closed snapshot-v1
// schema, including semantic locale/key/revision and structure-hash checks.
func ParseSnapshot(raw []byte) (Snapshot, error) {
	value, err := Validate(raw)
	if err != nil {
		return Snapshot{}, err
	}
	object, ok := value.(Object)
	if !ok {
		return Snapshot{}, fmt.Errorf("%w: snapshot is not an object", ErrSchema)
	}
	snapshot, err := parseSnapshotObject(object)
	if err != nil {
		return Snapshot{}, err
	}
	if err := ValidateSnapshot(snapshot); err != nil {
		return Snapshot{}, err
	}
	return snapshot, nil
}

func snapshotObject(snapshot Snapshot, kind string) Object {
	var namespace any
	if snapshot.Namespace != nil {
		namespace = *snapshot.Namespace
	}
	namespaces := make([]any, len(snapshot.Namespaces))
	namespaceSlugs := make([]string, len(snapshot.Namespaces))
	for i, item := range snapshot.Namespaces {
		namespaceSlugs[i] = item.Slug
		keys := make([]any, len(item.Keys))
		for j, key := range item.Keys {
			keys[j] = keyObject(key, "")
		}
		namespaces[i] = Object{"slug": item.Slug, "keys": keys}
	}
	result := Object{
		"schemaVersion":  1,
		"kind":           kind,
		"target":         targetObject(snapshot.Target),
		"namespace":      namespace,
		"revisionVector": revisionObject(snapshot.RevisionVector),
		"locales":        append([]string(nil), snapshot.Locales...),
		"namespaces":     namespaces,
	}
	if kind == "snapshot-ndjson-header" {
		result["namespaces"] = namespaceSlugs
	}
	return result
}

func targetObject(target Target) Object {
	return Object{"application": target.Application, "environment": target.Environment}
}

func revisionObject(revision RevisionVector) Object {
	return Object{
		"contentRevision":     revision.ContentRevision,
		"structureRevision":   revision.StructureRevision,
		"exportStructureHash": revision.ExportStructureHash,
	}
}

func keyObject(key Key, kind string) Object {
	values := make(Object, len(key.Values))
	for locale, value := range key.Values {
		if value.Present {
			values[locale] = value.Text
		} else {
			values[locale] = nil
		}
	}
	revisions := make(Object, len(key.Revisions))
	for locale, revision := range key.Revisions {
		revisions[locale] = revision
	}
	result := Object{"key": key.Key, "values": values, "revisions": revisions}
	if kind != "" {
		result["schemaVersion"] = 1
		result["kind"] = kind
		result["namespace"] = key.Namespace
	}
	return result
}

// ValidateSnapshot enforces closed-schema semantics that JSON Schema alone
// does not cover: exact locale maps, unique and sorted keys/namespaces, scope,
// uint64 revisions, value limits, and the published export-structure hash.
func ValidateSnapshot(snapshot Snapshot) error {
	// One locale-validity cache per pass (P3-001 round-1 MAJOR-3c): every
	// validateLocale evaluation in this pass — the header list, every key's
	// values/revisions maps, and the final export-structure recomputation —
	// shares it, so each distinct locale string is validated at most once.
	cache := newLocaleCache()
	if err := validateSlug(snapshot.Target.Application); err != nil {
		return err
	}
	if err := validateSlug(snapshot.Target.Environment); err != nil {
		return err
	}
	if snapshot.Namespace != nil {
		if err := validateSlug(*snapshot.Namespace); err != nil {
			return err
		}
	}
	if err := validateRevision(snapshot.RevisionVector.ContentRevision); err != nil {
		return err
	}
	if err := validateRevision(snapshot.RevisionVector.StructureRevision); err != nil {
		return err
	}
	if !sha256Pattern.MatchString(snapshot.RevisionVector.ExportStructureHash) {
		return fmt.Errorf("%w: malformed exportStructureHash", ErrSchema)
	}
	if err := validateLocales(snapshot.Locales, cache); err != nil {
		return err
	}
	slugs := make([]string, len(snapshot.Namespaces))
	for i, namespace := range snapshot.Namespaces {
		slugs[i] = namespace.Slug
		if err := validateSlug(namespace.Slug); err != nil {
			return err
		}
		previous := ""
		for j, key := range namespace.Keys {
			if key.Namespace != "" {
				return fmt.Errorf("%w: JSON key has NDJSON namespace", ErrSchema)
			}
			if err := validateKey(key, cache); err != nil {
				return err
			}
			if j != 0 && previous >= key.Key {
				return fmt.Errorf("%w: keys are not strictly sorted in namespace %q", ErrSchema, namespace.Slug)
			}
			previous = key.Key
		}
	}
	if err := validateNamespaceSlugs(slugs); err != nil {
		return err
	}
	if snapshot.Namespace != nil && (len(snapshot.Namespaces) != 1 || snapshot.Namespaces[0].Slug != *snapshot.Namespace) {
		return fmt.Errorf("%w: namespace scope must contain exactly its declared namespace", ErrSchema)
	}
	if err := validateKeyLocales(snapshot); err != nil {
		return err
	}
	expected, err := exportStructureHash(snapshot.Locales, slugs, cache)
	if err != nil {
		return err
	}
	if snapshot.RevisionVector.ExportStructureHash != expected {
		return fmt.Errorf("%w: exportStructureHash %q, computed %q", ErrSchema, snapshot.RevisionVector.ExportStructureHash, expected)
	}
	return nil
}

func validateKey(key Key, cache *localeCache) error {
	if len(key.Key) == 0 || len(key.Key) > 255 || !keyPattern.MatchString(key.Key) {
		return fmt.Errorf("%w: invalid translation key %q", ErrSchema, key.Key)
	}
	if len(key.Values) != 0 && len(key.Values) != len(key.Revisions) {
		// Exact locale-set equality is checked against the header by the caller.
		return fmt.Errorf("%w: values/revisions counts differ for key %q", ErrSchema, key.Key)
	}
	for locale, value := range key.Values {
		if err := cache.validate(locale); err != nil {
			return err
		}
		if value.Present && !utf8.ValidString(value.Text) {
			return fmt.Errorf("%w: value for %q locale %q is not UTF-8", ErrInvalidUTF8, errorValue(key.Key), errorValue(locale))
		}
		if value.Present && len(value.Text) > MaxValueBytes {
			return fmt.Errorf("%w: value for %q exceeds %d bytes", ErrSchema, errorValue(key.Key), MaxValueBytes)
		}
	}
	for locale, revision := range key.Revisions {
		if err := cache.validate(locale); err != nil {
			return err
		}
		if err := validateRevision(revision); err != nil {
			return err
		}
	}
	return nil
}

func validateKeyLocales(snapshot Snapshot) error {
	for _, namespace := range snapshot.Namespaces {
		for _, key := range namespace.Keys {
			if len(key.Values) != len(snapshot.Locales) || len(key.Revisions) != len(snapshot.Locales) {
				return fmt.Errorf("%w: key %q does not have every locale in values/revisions", ErrSchema, key.Key)
			}
			for _, locale := range snapshot.Locales {
				if _, ok := key.Values[locale]; !ok {
					return fmt.Errorf("%w: key %q omits values[%q]", ErrSchema, key.Key, locale)
				}
				if _, ok := key.Revisions[locale]; !ok {
					return fmt.Errorf("%w: key %q omits revisions[%q]", ErrSchema, key.Key, locale)
				}
			}
		}
	}
	return nil
}

func validateLocales(locales []string, cache *localeCache) error {
	if len(locales) == 0 {
		return fmt.Errorf("%w: at least one locale is required", ErrSchema)
	}
	seen := make(map[string]struct{}, len(locales))
	for _, locale := range locales {
		if err := cache.validate(locale); err != nil {
			return err
		}
		if _, exists := seen[locale]; exists {
			return fmt.Errorf("%w: duplicate locale %q", ErrSchema, locale)
		}
		seen[locale] = struct{}{}
	}
	return nil
}

func validateLocale(locale string) error {
	if len(locale) < 2 || len(locale) > 95 || !localePattern.MatchString(locale) || locale == "und" || strings.HasPrefix(locale, "und-") {
		return fmt.Errorf("%w: invalid locale %q", ErrSchema, errorValue(locale))
	}

	// Variants are core subtags only. Private-use subtags follow x and are
	// deliberately not included in the duplicate-variant check.
	subtags := strings.Split(locale, "-")
	coreEnd := len(subtags)
	for i, subtag := range subtags {
		if subtag == "x" {
			coreEnd = i
			break
		}
	}
	seenVariants := make(map[string]struct{})
	for i := 1; i < coreEnd; i++ {
		subtag := subtags[i]
		if isLocaleScript(subtag) || !isLocaleVariant(subtag) {
			continue
		}
		if _, exists := seenVariants[subtag]; exists {
			return fmt.Errorf("%w: duplicate variant %q in locale %q", ErrSchema, errorValue(subtag), errorValue(locale))
		}
		seenVariants[subtag] = struct{}{}
	}
	return nil
}

func isLocaleScript(subtag string) bool {
	if len(subtag) != 4 || subtag[0] < 'A' || subtag[0] > 'Z' {
		return false
	}
	for i := 1; i < len(subtag); i++ {
		if subtag[i] < 'a' || subtag[i] > 'z' {
			return false
		}
	}
	return true
}

func isLocaleVariant(subtag string) bool {
	if len(subtag) >= 5 && len(subtag) <= 8 {
		for i := range subtag {
			if !isLocaleLowerAlnum(subtag[i]) {
				return false
			}
		}
		return true
	}
	if len(subtag) == 4 && subtag[0] >= '0' && subtag[0] <= '9' {
		for i := 1; i < len(subtag); i++ {
			if !isLocaleLowerAlnum(subtag[i]) {
				return false
			}
		}
		return true
	}
	return false
}

func isLocaleLowerAlnum(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= '0' && c <= '9'
}

func validateSlug(slug string) error {
	if len(slug) == 0 || len(slug) > 32 || !slugPattern.MatchString(slug) {
		return fmt.Errorf("%w: invalid slug %q", ErrSchema, slug)
	}
	return nil
}

func validateRevision(revision string) error {
	if revision == "" || len(revision) > 20 || revision == "0" && len(revision) != 1 {
		return fmt.Errorf("%w: invalid revision %q", ErrSchema, revision)
	}
	if revision[0] == '0' && len(revision) != 1 {
		return fmt.Errorf("%w: leading zero revision %q", ErrSchema, revision)
	}
	for i := range revision {
		if revision[i] < '0' || revision[i] > '9' {
			return fmt.Errorf("%w: invalid revision %q", ErrSchema, revision)
		}
	}
	if _, err := strconv.ParseUint(revision, 10, 64); err != nil {
		return fmt.Errorf("%w: revision %q: %v", ErrSchema, revision, err)
	}
	return nil
}

func validateNamespaceSlugs(namespaces []string) error {
	for i, namespace := range namespaces {
		if err := validateSlug(namespace); err != nil {
			return err
		}
		if i != 0 && namespaces[i-1] >= namespace {
			return fmt.Errorf("%w: namespaces are not strictly sorted unique", ErrSchema)
		}
	}
	return nil
}

func parseSnapshotObject(object Object) (Snapshot, error) {
	if err := closedFields(object, "schemaVersion", "kind", "target", "namespace", "revisionVector", "locales", "namespaces"); err != nil {
		return Snapshot{}, err
	}
	if err := versionKind(object, "snapshot"); err != nil {
		return Snapshot{}, err
	}
	target, err := parseTarget(object["target"])
	if err != nil {
		return Snapshot{}, err
	}
	namespace, err := parseNullableSlug(object["namespace"])
	if err != nil {
		return Snapshot{}, err
	}
	revision, err := parseRevisionVector(object["revisionVector"])
	if err != nil {
		return Snapshot{}, err
	}
	locales, err := parseStrings(object["locales"])
	if err != nil {
		return Snapshot{}, err
	}
	items, ok := object["namespaces"].([]any)
	if !ok {
		return Snapshot{}, fmt.Errorf("%w: namespaces is not an array", ErrSchema)
	}
	snapshot := Snapshot{Target: target, Namespace: namespace, RevisionVector: revision, Locales: locales, Namespaces: make([]Namespace, len(items))}
	for i, item := range items {
		namespaceObject, ok := item.(Object)
		if !ok {
			return Snapshot{}, fmt.Errorf("%w: namespace %d is not an object", ErrSchema, i)
		}
		if err := closedFields(namespaceObject, "slug", "keys"); err != nil {
			return Snapshot{}, err
		}
		slug, ok := namespaceObject["slug"].(string)
		if !ok {
			return Snapshot{}, fmt.Errorf("%w: namespace slug is not a string", ErrSchema)
		}
		keyItems, ok := namespaceObject["keys"].([]any)
		if !ok {
			return Snapshot{}, fmt.Errorf("%w: keys is not an array", ErrSchema)
		}
		snapshot.Namespaces[i].Slug = slug
		snapshot.Namespaces[i].Keys = make([]Key, len(keyItems))
		for j, keyItem := range keyItems {
			keyObject, ok := keyItem.(Object)
			if !ok {
				return Snapshot{}, fmt.Errorf("%w: key is not an object", ErrSchema)
			}
			key, err := parseKey(keyObject, "")
			if err != nil {
				return Snapshot{}, err
			}
			snapshot.Namespaces[i].Keys[j] = key
		}
	}
	if err := validateKeyLocales(snapshot); err != nil {
		return Snapshot{}, err
	}
	return snapshot, nil
}

func parseTarget(value any) (Target, error) {
	object, ok := value.(Object)
	if !ok {
		return Target{}, fmt.Errorf("%w: target is not an object", ErrSchema)
	}
	if err := closedFields(object, "application", "environment"); err != nil {
		return Target{}, err
	}
	application, appOK := object["application"].(string)
	environment, envOK := object["environment"].(string)
	if !appOK || !envOK {
		return Target{}, fmt.Errorf("%w: target slugs must be strings", ErrSchema)
	}
	return Target{Application: application, Environment: environment}, nil
}

func parseRevisionVector(value any) (RevisionVector, error) {
	object, ok := value.(Object)
	if !ok {
		return RevisionVector{}, fmt.Errorf("%w: revisionVector is not an object", ErrSchema)
	}
	if err := closedFields(object, "contentRevision", "structureRevision", "exportStructureHash"); err != nil {
		return RevisionVector{}, err
	}
	content, contentOK := object["contentRevision"].(string)
	structure, structureOK := object["structureRevision"].(string)
	exportHash, hashOK := object["exportStructureHash"].(string)
	if !contentOK || !structureOK || !hashOK {
		return RevisionVector{}, fmt.Errorf("%w: revisionVector fields must be strings", ErrSchema)
	}
	return RevisionVector{ContentRevision: content, StructureRevision: structure, ExportStructureHash: exportHash}, nil
}

func parseNullableSlug(value any) (*string, error) {
	if value == nil {
		return nil, nil
	}
	slug, ok := value.(string)
	if !ok {
		return nil, fmt.Errorf("%w: namespace must be null or a slug", ErrSchema)
	}
	return &slug, nil
}

func parseStrings(value any) ([]string, error) {
	items, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("%w: expected an array", ErrSchema)
	}
	result := make([]string, len(items))
	for i, item := range items {
		text, ok := item.(string)
		if !ok {
			return nil, fmt.Errorf("%w: array item %d is not a string", ErrSchema, i)
		}
		result[i] = text
	}
	return result, nil
}

func parseKey(object Object, kind string) (Key, error) {
	if kind == "" {
		if err := closedFields(object, "key", "values", "revisions"); err != nil {
			return Key{}, err
		}
	} else {
		if err := closedFields(object, "schemaVersion", "kind", "namespace", "key", "values", "revisions"); err != nil {
			return Key{}, err
		}
		if err := versionKind(object, kind); err != nil {
			return Key{}, err
		}
	}
	name, nameOK := object["key"].(string)
	valuesObject, valuesOK := object["values"].(Object)
	revisionsObject, revisionsOK := object["revisions"].(Object)
	if !nameOK || !valuesOK || !revisionsOK {
		return Key{}, fmt.Errorf("%w: malformed key record", ErrSchema)
	}
	key := Key{Key: name, Values: make(map[string]Value, len(valuesObject)), Revisions: make(map[string]string, len(revisionsObject))}
	if kind != "" {
		namespace, ok := object["namespace"].(string)
		if !ok {
			return Key{}, fmt.Errorf("%w: key namespace is not a string", ErrSchema)
		}
		key.Namespace = namespace
	}
	for locale, value := range valuesObject {
		switch typed := value.(type) {
		case nil:
			key.Values[locale] = Value{Present: false}
		case string:
			key.Values[locale] = Value{Text: typed, Present: true}
		default:
			return Key{}, fmt.Errorf("%w: values[%q] must be string or null", ErrSchema, locale)
		}
	}
	for locale, value := range revisionsObject {
		revision, ok := value.(string)
		if !ok {
			return Key{}, fmt.Errorf("%w: revisions[%q] must be a string", ErrSchema, locale)
		}
		key.Revisions[locale] = revision
	}
	return key, nil
}

func closedFields(object Object, names ...string) error {
	allowed := make(map[string]struct{}, len(names))
	for _, name := range names {
		allowed[name] = struct{}{}
		if _, present := object[name]; !present {
			return fmt.Errorf("%w %q", ErrMissingField, name)
		}
	}
	for name := range object {
		if _, ok := allowed[name]; !ok {
			return fmt.Errorf("%w %q", ErrUnknownField, name)
		}
	}
	return nil
}

func versionKind(object Object, kind string) error {
	version, ok := object["schemaVersion"].(Number)
	if !ok || version != Number("1") {
		return fmt.Errorf("%w: schemaVersion must be integer 1", ErrSchema)
	}
	actual, ok := object["kind"].(string)
	if !ok || actual != kind {
		return fmt.Errorf("%w: kind must be %q", ErrSchema, kind)
	}
	return nil
}

// WriteSnapshotNDJSON emits a versioned header followed by sorted key records,
// each with exactly one LF. Empty namespaces remain declared in the header.
// Every record is marshaled during preflight before the writer is called, so an
// invalid snapshot cannot leave a partial header or key prefix behind.
func WriteSnapshotNDJSON(ctx context.Context, writer interface{ Write([]byte) (int, error) }, snapshot Snapshot) error {
	if ctx == nil || writer == nil {
		return errors.New("canonical: nil NDJSON context or writer")
	}
	if err := ValidateSnapshot(snapshot); err != nil {
		return err
	}
	if err := validateKeyLocales(snapshot); err != nil {
		return err
	}
	if err := preflightSnapshotNDJSON(ctx, snapshot); err != nil {
		return err
	}
	if err := WriteNDJSONRecord(ctx, writer, snapshotObject(snapshot, "snapshot-ndjson-header")); err != nil {
		return err
	}
	for _, namespace := range snapshot.Namespaces {
		for _, key := range namespace.Keys {
			key.Namespace = namespace.Slug
			if err := WriteNDJSONRecord(ctx, writer, keyObject(key, "snapshot-ndjson-key")); err != nil {
				return err
			}
		}
	}
	return nil
}

// WriteValidatedSnapshotNDJSON emits the versioned header followed by sorted
// key records, each with exactly one LF, for a snapshot that has ALREADY
// passed ValidateSnapshot. P3-001 round-1 MAJOR-3b/d: it skips the redundant
// re-validation AND the preflight double-marshal — every record is marshaled
// exactly once (WriteSnapshotNDJSON marshaled everything twice: once in
// preflight to guarantee no partial write on invalid input, once to write).
// At 10k keys × 20 locales the duplicate pass cost more than the write
// itself.
//
// Contract: the caller MUST have validated the snapshot on the same value
// (the export service's ExportSnapshot guarantees this on every return), so
// the preflight's no-partial-write guarantee is already established — an
// invalid snapshot cannot reach this function from a conforming caller. Each
// record still goes through WriteNDJSONRecord, which enforces the
// object-only record contract, the canonical codec rules, and context
// cancellation between records. WriteSnapshotNDJSON remains the validating,
// preflighting default for untrusted input.
func WriteValidatedSnapshotNDJSON(ctx context.Context, writer interface{ Write([]byte) (int, error) }, snapshot Snapshot) error {
	if ctx == nil || writer == nil {
		return errors.New("canonical: nil NDJSON context or writer")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := WriteNDJSONRecord(ctx, writer, snapshotObject(snapshot, "snapshot-ndjson-header")); err != nil {
		return err
	}
	for _, namespace := range snapshot.Namespaces {
		for _, key := range namespace.Keys {
			key.Namespace = namespace.Slug
			if err := WriteNDJSONRecord(ctx, writer, keyObject(key, "snapshot-ndjson-key")); err != nil {
				return err
			}
		}
	}
	return nil
}

func preflightSnapshotNDJSON(ctx context.Context, snapshot Snapshot) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := marshalNDJSONRecord(snapshotObject(snapshot, "snapshot-ndjson-header")); err != nil {
		return err
	}
	for _, namespace := range snapshot.Namespaces {
		for _, key := range namespace.Keys {
			if err := ctx.Err(); err != nil {
				return err
			}
			key.Namespace = namespace.Slug
			if _, err := marshalNDJSONRecord(keyObject(key, "snapshot-ndjson-key")); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

// DecodeSnapshotNDJSON independently parses actual streamed bytes, validates
// every closed record and ordering rule, and returns both distinct hash domains.
func DecodeSnapshotNDJSON(ctx context.Context, reader interface{ Read([]byte) (int, error) }, maxRecordBytes int) (Snapshot, NDJSONHashes, error) {
	var snapshot Snapshot
	var hashes NDJSONHashes
	var headerSeen bool
	namespaceIndex := make(map[string]int)
	lastNamespace, lastKey := "", ""
	hashes, err := ReadNDJSON(ctx, reader, maxRecordBytes, func(_ context.Context, record uint64, _ []byte, object Object) error {
		if record == 1 {
			if err := closedFields(object, "schemaVersion", "kind", "target", "namespace", "revisionVector", "locales", "namespaces"); err != nil {
				return err
			}
			if err := versionKind(object, "snapshot-ndjson-header"); err != nil {
				return err
			}
			target, err := parseTarget(object["target"])
			if err != nil {
				return err
			}
			namespace, err := parseNullableSlug(object["namespace"])
			if err != nil {
				return err
			}
			revision, err := parseRevisionVector(object["revisionVector"])
			if err != nil {
				return err
			}
			locales, err := parseStrings(object["locales"])
			if err != nil {
				return err
			}
			slugs, err := parseStrings(object["namespaces"])
			if err != nil {
				return err
			}
			snapshot = Snapshot{Target: target, Namespace: namespace, RevisionVector: revision, Locales: locales, Namespaces: make([]Namespace, len(slugs))}
			for i, slug := range slugs {
				snapshot.Namespaces[i].Slug = slug
				namespaceIndex[slug] = i
			}
			headerSeen = true
			return nil
		}
		if !headerSeen {
			return fmt.Errorf("%w: key record precedes header", ErrSchema)
		}
		key, err := parseKey(object, "snapshot-ndjson-key")
		if err != nil {
			return err
		}
		index, ok := namespaceIndex[key.Namespace]
		if !ok {
			return fmt.Errorf("%w: undeclared key namespace %q", ErrSchema, key.Namespace)
		}
		if snapshot.Namespace != nil && key.Namespace != *snapshot.Namespace {
			return fmt.Errorf("%w: key outside requested namespace", ErrSchema)
		}
		if key.Namespace < lastNamespace || key.Namespace == lastNamespace && key.Key <= lastKey {
			return fmt.Errorf("%w: NDJSON keys are not strictly sorted", ErrSchema)
		}
		lastNamespace, lastKey = key.Namespace, key.Key
		key.Namespace = ""
		snapshot.Namespaces[index].Keys = append(snapshot.Namespaces[index].Keys, key)
		return nil
	})
	if err != nil {
		return Snapshot{}, NDJSONHashes{}, err
	}
	if !headerSeen {
		return Snapshot{}, NDJSONHashes{}, fmt.Errorf("%w: missing header", ErrSchema)
	}
	if err := validateKeyLocales(snapshot); err != nil {
		return Snapshot{}, NDJSONHashes{}, err
	}
	if err := ValidateSnapshot(snapshot); err != nil {
		return Snapshot{}, NDJSONHashes{}, err
	}
	return snapshot, hashes, nil
}

// ParseSnapshotNDJSON is the materializing byte-slice convenience form. It
// retains the complete input and decoded keys and applies DefaultMaxRecordBytes
// per record, consistently with ReadNDJSON's default streaming limit.
func ParseSnapshotNDJSON(raw []byte) (Snapshot, NDJSONHashes, error) {
	return DecodeSnapshotNDJSON(context.Background(), bytes.NewReader(raw), 0)
}

// ParseSnapshotNDJSONWithMaxRecordBytes is the materializing byte-slice form
// with an explicit per-record limit. Nonpositive limits select the default.
func ParseSnapshotNDJSONWithMaxRecordBytes(raw []byte, maxRecordBytes int) (Snapshot, NDJSONHashes, error) {
	return DecodeSnapshotNDJSON(context.Background(), bytes.NewReader(raw), maxRecordBytes)
}

// Equal reports exact semantic equality, including null versus empty string.
func Equal(left, right Snapshot) bool {
	leftJSON, leftErr := MarshalSnapshot(left)
	rightJSON, rightErr := MarshalSnapshot(right)
	return leftErr == nil && rightErr == nil && bytes.Equal(leftJSON, rightJSON)
}

// IsSchemaError allows adapters to reject all closed-schema/codec failures
// without matching error strings.
func IsSchemaError(err error) bool {
	return errors.Is(err, ErrSchema) || errors.Is(err, ErrUnknownField) || errors.Is(err, ErrMissingField) ||
		errors.Is(err, ErrNonCanonical) || errors.Is(err, ErrInvalidNumber) || errors.Is(err, ErrDuplicateName) ||
		errors.Is(err, ErrInvalidUTF8) || errors.Is(err, ErrInvalidNDJSON) || errors.Is(err, ErrInvalidJSON) ||
		errors.Is(err, ErrCycle) || errors.Is(err, ErrNestingTooDeep)
}
