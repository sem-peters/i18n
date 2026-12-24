package translations

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
)

// This file implements the P4-007 complete canonical exact replace
// (requirements API-005, API-008, AUTH-003, DFF-004, DFF-005, DFF-006,
// DFF-007, RT-003): the desired-state payload types and the SINGLE
// authoritative strict parser shared by the exact-replace preview flow
// (exact_replace_preview.go) and the exact-replace apply flow
// (exact_replace_apply.go), which reuse the P4-006 R-A three-phase pattern
// (ADR-0055 §16) and the standing environment-replaced event policy
// (ADR-0055 §8) on top of the generic P4-005 outbox primitive. The plan
// computation (snapshot reads, completeness validation, change-set document,
// mirror classification, receipt binding) lives in exact_replace_plan.go.
//
// # Desired-state payload (DFF-007)
//
// Both flows carry the COMPLETE canonical desired-state snapshot of the whole
// target environment — never another environment — in one of the two
// registered representations: canonical JSON (desired-state-v1.schema.json,
// media type application/vnd.i18n.canonical+json; schema=1) or canonical
// NDJSON (a desired-state-ndjson-header record followed by sorted unique
// desired-state-ndjson-key records, one LF per record including the final LF,
// media type application/vnd.i18n.canonical+ndjson; schema=1). DOM-013's
// small-upsert limit does NOT apply (DFF-007); memory stays bounded by the
// explicit configurable body-byte cap (MaxExactReplaceBodyBytes, default
// 64 MiB — sized to accommodate the DFF-006 200k-value certification scale at
// representative value sizes; larger bodies are rejected 413
// payload_too_large). NDJSON records are framed and validated one at a time
// through canonical.ReadNDJSON (record-at-a-time staging, per-record bound
// canonical.DefaultMaxRecordBytes) in a SINGLE pass that also computes both
// hash domains (M-3). Retained memory is the raw body (≤ cap, released after
// the parse) plus the staged DesiredState representation — bounded by the
// payload size × a small constant proven by the memory-instrumentation test
// (M-1), NOT "by the same cap"; the DFF-006 200k-value measured budgets
// remain P4-010 scope. The parsing approach is recorded in ADR-0056.
//
// The strict parser (ParseDesiredStatePayload) is the SINGLE authoritative
// parse path. Per the P4-007 fix-round ruling M-1, the HTTP layer authorizes
// the path-scoped target BEFORE reading the body, then reads with the ceiling
// enforced during the read and tees the exact wire bytes into the hasher, so
// the parse never runs pre-authorization and the wire hash is computed once;
// service-direct callers run the same parser themselves. The service
// re-validates only what the transaction requires (M-2): the cheap structural
// invariants plus the DFF-007 completeness rules against the application's
// live structure — the per-key locale-set scan runs ONCE, in this parser
// (validateDesiredStateStructure does not repeat it), with a fail-closed
// backstop at plan construction (desiredSideRows). Parse rejections carry the
// registered contract codes directly: unknown_field, duplicate_key,
// invalid_json, invalid_canonical_json, invalid_ndjson, validation_failed,
// translation_value_too_large (413), unsupported_media_type (415), and (at
// the service's completeness check) desired_state_incomplete.
//
// # Hash domains (recorded in ADR-0056)
//
//   - desiredPayloadHash (bound into the DFF-007 receipt and the change-set
//     document base) is the SHA-256 over the EXACT wire bytes of the desired
//     payload in either representation — it therefore binds the actual JSON
//     versus NDJSON representation (the registered openapi description), and
//     the P3-006 golden fixture pins it (sha256 of desired-v1.json).
//   - The API-008 envelope body representation follows the established
//     ADR-0011 conventions: canonical JSON carries payloadSha256 over the
//     exact bytes; canonical NDJSON carries the ReadNDJSON payload domain
//     (uint32-be length || record per record) plus the record count excluding
//     the header — the same convention the P3-005 bulk upsert NDJSON body
//     uses.
//   - changeSetHash is the SHA-256 over the canonical exact-replace-change-set
//     document (see exact_replace_plan.go): the base (desiredPayloadHash,
//     structureRevision, targetContentRevision), the target identity, and every
//     CHANGED key with its changed cells. The P3-006 golden fixture pins the
//     shape and the hash.

// Registered route templates (api/openapi/v1/openapi.json operationIds
// previewExactReplace / applyExactReplace). The environmentSlug path parameter
// is the exact-replace TARGET.
const (
	RouteExactReplacePreview = "/v1/applications/{applicationSlug}/environments/{environmentSlug}/exact-replace:preview"
	RouteExactReplaceApply   = "/v1/applications/{applicationSlug}/environments/{environmentSlug}/exact-replace:apply"
)

// MaxExactReplaceBodyBytes is the normative ceiling of one exact-replace
// desired-payload request body (DFF-007: DOM-013's small-upsert limit does not
// apply, but memory must stay bounded per DFF-006). The default accommodates
// the DFF-006 200k-value certification scale at representative value sizes
// with headroom; configuration may LOWER the HTTP transport cap
// (translationapi.WithMaxExactReplaceBodyBytes) but never raise it above the
// ceiling — this parser enforces the ceiling for EVERY caller. A larger body
// is rejected 413 payload_too_large (the registered code for a request body
// exceeding its configured size limit). The measured DFF-006 budgets remain
// P4-010 scope.
const MaxExactReplaceBodyBytes = 64 << 20 // 67,108,864 bytes

// Service-level codes the exact-replace flows emit directly; each is a
// REGISTERED contract code (docs/contract/error-codes-v1.json) and the HTTP
// layer's mapServiceCode passes them through with their registered status.
// P4-007 fix round (quality minor 5): this block is the SINGLE definition of
// these registered code strings — the HTTP layer (translationapi/envelope.go)
// aliases these constants rather than redefining them, so the two layers
// cannot diverge silently.
const (
	// CodeDesiredStateIncomplete is the DFF-007 completeness rejection: the
	// desired payload omitted a required application namespace or locale.
	CodeDesiredStateIncomplete = "desired_state_incomplete"
	// CodeUnknownField is the closed-schema rejection (additionalProperties:
	// false) of the desired-state schemas.
	CodeUnknownField = "unknown_field"
	// CodeDuplicateKey is the duplicate-identity rejection: a duplicate JSON
	// object name, namespace, key, locale, or NDJSON record identity.
	CodeDuplicateKey = "duplicate_key"
	// CodeInvalidJSON is the malformed-JSON rejection of the JSON
	// representation.
	CodeInvalidJSON = "invalid_json"
	// CodeInvalidCanonicalJSON is the valid-JSON-but-not-canonical-form
	// rejection (CJSONv1 byte rules) of the JSON representation.
	CodeInvalidCanonicalJSON = "invalid_canonical_json"
	// CodeInvalidNDJSON is the NDJSON framing/record rejection.
	CodeInvalidNDJSON = "invalid_ndjson"
	// CodeValidationFailed is the semantic request-validation rejection
	// (shape violations, target mismatch, unknown namespace/locale, wrong
	// order).
	CodeValidationFailed = "validation_failed"
	// CodeExactReplaceSnapshotChanged is the exact-replace staleness
	// rejection for a target CONTENT revision mismatch: the declared review
	// basis or a bound target/per-namespace content revision no longer
	// matches the planned exact-replace state, so the truthful recovery is a
	// FRESH EXACT-REPLACE PREVIEW. It is emitted by the preview (any bound
	// counter) and by the apply (target content revision mismatches only —
	// the registered golden apply matrix classifies a content revision
	// mismatch as revision_conflict and a structure revision mismatch as
	// receipt_stale). The HTTP layer maps it onto the ALREADY-REGISTERED
	// contract code revision_conflict (409); no new contract code is added
	// (the P4-006 ux-1 pattern, ADR-0055 §17).
	CodeExactReplaceSnapshotChanged = "exact_replace_snapshot_changed"
)

// DesiredStateKey is one key record of the parsed desired-state payload: the
// key identity and its complete values map (exactly the payload's locale set;
// canonical.Value distinguishes an explicit null — missing — from a present
// string including the empty string).
type DesiredStateKey struct {
	Namespace string
	Key       string
	Values    map[string]canonical.Value
}

// DesiredStateNamespace is one namespace of the parsed desired-state payload
// with its keys sorted ascending by key text.
type DesiredStateNamespace struct {
	Slug string
	Keys []DesiredStateKey
}

// DesiredState is the strict-parsed complete canonical desired-state payload
// (DFF-007): the target identity, the client-declared review basis, the
// complete application-ordered locale list, and every application namespace
// (including empty ones) with its keys.
type DesiredState struct {
	Target                    canonical.Target
	ExpectedContentRevision   string
	ExpectedStructureRevision string
	Locales                   []string
	Namespaces                []DesiredStateNamespace
}

// DesiredStatePayload is the complete result of one strict parse: the parsed
// desired state, the API-008 envelope body representation over the exact wire
// bytes, and the DFF-007 desiredPayloadHash (SHA-256 over the exact wire
// bytes).
type DesiredStatePayload struct {
	Desired            *DesiredState
	Body               idempotency.Body
	DesiredPayloadHash string
}

// classifyCanonicalParseError maps one canonical parser failure onto the
// registered contract code the exact-replace wire emits for it (ADR-0056):
// duplicate object names are duplicate_key, unknown closed-schema fields are
// unknown_field, NDJSON framing failures are invalid_ndjson, non-canonical
// CJSONv1 bytes are invalid_canonical_json, malformed JSON is invalid_json,
// and every other schema/codec failure is validation_failed.
func classifyCanonicalParseError(err error) *Error {
	switch {
	case errors.Is(err, canonical.ErrDuplicateName):
		return newError(400, CodeDuplicateKey, err)
	case errors.Is(err, canonical.ErrUnknownField):
		return newError(400, CodeUnknownField, err)
	case errors.Is(err, canonical.ErrInvalidNDJSON):
		return newError(400, CodeInvalidNDJSON, err)
	case errors.Is(err, canonical.ErrNonCanonical):
		return newError(400, CodeInvalidCanonicalJSON, err)
	case errors.Is(err, canonical.ErrInvalidJSON):
		return newError(400, CodeInvalidJSON, err)
	default:
		return newError(400, CodeValidationFailed, err)
	}
}

// desiredStateRevisionShape reports whether text carries the common-v1
// revision shape (an unsigned decimal without leading zeros, at most 20
// characters — the same shape the HTTP layer's revisionPattern enforces).
func desiredStateRevisionShape(text string) bool {
	if text == "" || len(text) > 20 {
		return false
	}
	if text[0] == '0' && len(text) != 1 {
		return false
	}
	for i := range text {
		if text[i] < '0' || text[i] > '9' {
			return false
		}
	}
	return true
}

// parseDesiredStateTarget strictly parses the closed target object of a
// desired-state document.
func parseDesiredStateTarget(value any) (canonical.Target, error) {
	object, ok := value.(canonical.Object)
	if !ok {
		return canonical.Target{}, newError(400, CodeValidationFailed, fmt.Errorf("target is not an object"))
	}
	for name := range object {
		if name != "application" && name != "environment" {
			return canonical.Target{}, newError(400, CodeUnknownField, fmt.Errorf("target: unknown field %q", name))
		}
	}
	application, appOK := object["application"].(string)
	environment, envOK := object["environment"].(string)
	if !appOK || !envOK {
		return canonical.Target{}, newError(400, CodeValidationFailed, fmt.Errorf("target slugs must be strings"))
	}
	if err := domain.ValidateSlug(application); err != nil {
		return canonical.Target{}, newError(400, CodeValidationFailed, fmt.Errorf("target application: %w", err))
	}
	if err := domain.ValidateSlug(environment); err != nil {
		return canonical.Target{}, newError(400, CodeValidationFailed, fmt.Errorf("target environment: %w", err))
	}
	return canonical.Target{Application: application, Environment: environment}, nil
}

// parseDesiredStateLocales strictly parses the locales array: non-empty,
// unique (duplicates are duplicate_key), every entry a valid common-v1 locale
// shape.
func parseDesiredStateLocales(value any) ([]string, error) {
	items, ok := value.([]any)
	if !ok {
		return nil, newError(400, CodeValidationFailed, fmt.Errorf("locales is not an array"))
	}
	if len(items) == 0 {
		return nil, newError(400, CodeValidationFailed, fmt.Errorf("locales must not be empty"))
	}
	locales := make([]string, len(items))
	seen := make(map[string]struct{}, len(items))
	for i, item := range items {
		text, ok := item.(string)
		if !ok {
			return nil, newError(400, CodeValidationFailed, fmt.Errorf("locales[%d] is not a string", i))
		}
		if !canonical.ValidLocale(text) {
			return nil, newError(400, CodeValidationFailed, fmt.Errorf("locales[%d] is not a valid locale", i))
		}
		if _, duplicate := seen[text]; duplicate {
			return nil, newError(400, CodeDuplicateKey, fmt.Errorf("duplicate locale %q", text))
		}
		seen[text] = struct{}{}
		locales[i] = text
	}
	return locales, nil
}

// parseDesiredStateValues strictly parses one key record's values map: every
// entry a string or null (canonical.Value), every locale a valid shape, every
// present value within the DOM-013 per-value byte bound (a larger value is
// 413 translation_value_too_large via CodeTranslationValueTooLarge).
func parseDesiredStateValues(value any) (map[string]canonical.Value, error) {
	object, ok := value.(canonical.Object)
	if !ok {
		return nil, newError(400, CodeValidationFailed, fmt.Errorf("values is not an object"))
	}
	values := make(map[string]canonical.Value, len(object))
	for locale, raw := range object {
		if !canonical.ValidLocale(locale) {
			return nil, newError(400, CodeValidationFailed, fmt.Errorf("values: invalid locale %q", locale))
		}
		switch typed := raw.(type) {
		case nil:
			values[locale] = canonical.Value{Present: false}
		case string:
			if err := domain.ValidateTranslationValue(typed); err != nil {
				if errors.Is(err, domain.ErrTranslationValueTooLarge) {
					return nil, newError(413, CodeTranslationValueTooLarge, err)
				}
				return nil, newError(400, CodeValidationFailed, err)
			}
			values[locale] = canonical.Value{Text: typed, Present: true}
		default:
			return nil, newError(400, CodeValidationFailed, fmt.Errorf("values[%q] must be string or null", locale))
		}
	}
	return values, nil
}

// checkDesiredStateKeyValues enforces the DFF-007 per-key completeness rule
// against the payload's own locale set (P4-007 fix-round ruling B-1): the
// values map must contain EXACTLY the locale set, compared as a SET and
// UNCONDITIONALLY — an equal-cardinality different-set map (e.g. locales
// [en,de] with values {"en":…,"fr":…}) is rejected, never silently accepted
// (the pre-fix length gate let it through and apply then deleted the omitted
// locale's target values: data-loss class). localeSet is built ONCE per parse
// (O(L)); each key pays O(V+L) hash lookups — no quadratic nested loop
// (ruling M-2). Classification (logged in ADR-0056): an unknown locale present
// in the key → 400 validation_failed (checked first — it names the client's
// typo); an application locale missing from the key → 400
// desired_state_incomplete. Both carry a structured wire detail naming the
// client's own payload position. An exact set — null, empty-string, or string
// cells alike — is accepted per DFF-007.
func checkDesiredStateKeyValues(namespace, key string, values map[string]canonical.Value, localeSet map[string]struct{}) error {
	field := "namespaces[" + namespace + "].keys[" + key + "].values"
	for locale := range values {
		if _, ok := localeSet[locale]; !ok {
			err := fmt.Errorf("key %q in namespace %q carries unknown locale %q", key, namespace, locale)
			return newDetailedError(400, CodeValidationFailed, field, "unknown_locale",
				fmt.Sprintf("key %q in namespace %q carries unknown locale %q", key, namespace, locale), err)
		}
	}
	for locale := range localeSet {
		if _, ok := values[locale]; !ok {
			err := fmt.Errorf("key %q in namespace %q omits locale %q", key, namespace, locale)
			return newDetailedError(400, CodeDesiredStateIncomplete, field, "omits_locale",
				fmt.Sprintf("key %q in namespace %q omits locale %q", key, namespace, locale), err)
		}
	}
	return nil
}

// desiredStateLocaleSet builds the payload's locale hash set once per parse
// (ruling M-2: the per-key completeness check is O(V+L) hash lookups against
// this set, never a nested loop).
func desiredStateLocaleSet(locales []string) map[string]struct{} {
	set := make(map[string]struct{}, len(locales))
	for _, locale := range locales {
		set[locale] = struct{}{}
	}
	return set
}

// parseDesiredStateJSON strictly parses the canonical JSON representation of
// the complete desired-state payload (desired-state-v1.schema.json): the
// CJSONv1 byte rules are enforced (canonical.Validate), the closed schema is
// enforced field by field, keys within a namespace are strictly sorted unique,
// and namespaces are strictly sorted unique by slug.
func parseDesiredStateJSON(raw []byte) (*DesiredState, error) {
	value, err := canonical.Validate(raw)
	if err != nil {
		return nil, classifyCanonicalParseError(err)
	}
	object, ok := value.(canonical.Object)
	if !ok {
		return nil, newError(400, CodeValidationFailed, fmt.Errorf("desired state is not an object"))
	}
	for name := range object {
		switch name {
		case "schemaVersion", "kind", "target", "expectedContentRevision",
			"expectedStructureRevision", "locales", "namespaces":
		default:
			return nil, newError(400, CodeUnknownField, fmt.Errorf("unknown field %q", name))
		}
	}
	for _, required := range []string{"schemaVersion", "kind", "target", "expectedContentRevision", "expectedStructureRevision", "locales", "namespaces"} {
		if _, present := object[required]; !present {
			return nil, newError(400, CodeValidationFailed, fmt.Errorf("missing required field %q", required))
		}
	}
	if version, ok := object["schemaVersion"].(canonical.Number); !ok || version != canonical.Number("1") {
		return nil, newError(400, CodeValidationFailed, fmt.Errorf("schemaVersion must be integer 1"))
	}
	if kind, ok := object["kind"].(string); !ok || kind != "desired-state" {
		return nil, newError(400, CodeValidationFailed, fmt.Errorf("kind must be %q", "desired-state"))
	}
	target, err := parseDesiredStateTarget(object["target"])
	if err != nil {
		return nil, err
	}
	expectedContent, ok := object["expectedContentRevision"].(string)
	if !ok || !desiredStateRevisionShape(expectedContent) {
		return nil, newError(400, CodeValidationFailed, fmt.Errorf("expectedContentRevision must be a revision string"))
	}
	expectedStructure, ok := object["expectedStructureRevision"].(string)
	if !ok || !desiredStateRevisionShape(expectedStructure) {
		return nil, newError(400, CodeValidationFailed, fmt.Errorf("expectedStructureRevision must be a revision string"))
	}
	locales, err := parseDesiredStateLocales(object["locales"])
	if err != nil {
		return nil, err
	}
	localeSet := desiredStateLocaleSet(locales)
	items, ok := object["namespaces"].([]any)
	if !ok {
		return nil, newError(400, CodeValidationFailed, fmt.Errorf("namespaces is not an array"))
	}
	desired := &DesiredState{
		Target:                    target,
		ExpectedContentRevision:   expectedContent,
		ExpectedStructureRevision: expectedStructure,
		Locales:                   locales,
		Namespaces:                make([]DesiredStateNamespace, 0, len(items)),
	}
	previousNamespace := ""
	for i, item := range items {
		namespaceObject, ok := item.(canonical.Object)
		if !ok {
			return nil, newError(400, CodeValidationFailed, fmt.Errorf("namespaces[%d] is not an object", i))
		}
		for name := range namespaceObject {
			if name != "slug" && name != "keys" {
				return nil, newError(400, CodeUnknownField, fmt.Errorf("namespaces[%d]: unknown field %q", i, name))
			}
		}
		slug, ok := namespaceObject["slug"].(string)
		if !ok {
			return nil, newError(400, CodeValidationFailed, fmt.Errorf("namespaces[%d].slug is not a string", i))
		}
		if err := domain.ValidateSlug(slug); err != nil {
			return nil, newError(400, CodeValidationFailed, fmt.Errorf("namespaces[%d].slug: %w", i, err))
		}
		if i != 0 && previousNamespace >= slug {
			// Fix-round minor: an unsorted-but-unique array is an ordering
			// violation, not a duplicate identity — the registered
			// duplicate_key covers true duplicates only. The JSON
			// representation's ordering violation is invalid_canonical_json
			// (the document is not the required canonical form), aligning
			// with NDJSON's invalid_ndjson record-order classification.
			if previousNamespace == slug {
				return nil, newError(400, CodeDuplicateKey, fmt.Errorf("duplicate namespace %q", slug))
			}
			return nil, newError(400, CodeInvalidCanonicalJSON, fmt.Errorf("namespaces are not strictly sorted at %q", slug))
		}
		previousNamespace = slug
		keyItems, ok := namespaceObject["keys"].([]any)
		if !ok {
			return nil, newError(400, CodeValidationFailed, fmt.Errorf("namespaces[%d].keys is not an array", i))
		}
		namespace := DesiredStateNamespace{Slug: slug, Keys: make([]DesiredStateKey, 0, len(keyItems))}
		previousKey := ""
		for j, keyItem := range keyItems {
			keyObject, ok := keyItem.(canonical.Object)
			if !ok {
				return nil, newError(400, CodeValidationFailed, fmt.Errorf("namespaces[%d].keys[%d] is not an object", i, j))
			}
			for name := range keyObject {
				if name != "key" && name != "values" {
					return nil, newError(400, CodeUnknownField, fmt.Errorf("namespaces[%d].keys[%d]: unknown field %q", i, j, name))
				}
			}
			keyText, ok := keyObject["key"].(string)
			if !ok {
				return nil, newError(400, CodeValidationFailed, fmt.Errorf("namespaces[%d].keys[%d].key is not a string", i, j))
			}
			if err := domain.ValidateTranslationKey(keyText); err != nil {
				return nil, newError(400, CodeValidationFailed, fmt.Errorf("namespaces[%d].keys[%d].key: %w", i, j, err))
			}
			if j != 0 && previousKey >= keyText {
				if previousKey == keyText {
					return nil, newError(400, CodeDuplicateKey, fmt.Errorf("duplicate key %q in namespace %q", keyText, slug))
				}
				return nil, newError(400, CodeInvalidCanonicalJSON, fmt.Errorf("keys are not strictly sorted in namespace %q at %q", slug, keyText))
			}
			previousKey = keyText
			values, err := parseDesiredStateValues(keyObject["values"])
			if err != nil {
				return nil, err
			}
			if err := checkDesiredStateKeyValues(slug, keyText, values, localeSet); err != nil {
				return nil, err
			}
			namespace.Keys = append(namespace.Keys, DesiredStateKey{Namespace: slug, Key: keyText, Values: values})
		}
		desired.Namespaces = append(desired.Namespaces, namespace)
	}
	return desired, nil
}

// parseDesiredStateNDJSON strictly parses the canonical NDJSON representation
// of the complete desired-state payload: the first record is the closed
// desired-state-ndjson-header (its namespaces array declares every application
// namespace sorted by slug, including namespaces with zero following key
// records), and every subsequent record is a closed desired-state-ndjson-key
// record, strictly sorted unique by (namespace, key), each naming a declared
// namespace. Records are framed and validated one at a time through
// canonical.ReadNDJSON (record-at-a-time staging; per-record bound
// canonical.DefaultMaxRecordBytes). Framing failures are invalid_ndjson; a
// duplicate key record identity is duplicate_key; an ordering violation is
// invalid_ndjson (the registry covers record order). It returns the parsed
// state, the count of key records (excluding the header), and the NDJSONHashes
// computed by that SAME single pass — the fix-round M-3 single-pass intake:
// RepresentationSHA256 is the SHA-256 over the exact wire bytes (the DFF-007
// desiredPayloadHash) and PayloadSHA256 is the API-008 envelope payload
// domain, so no second parse and no re-hash pass exists.
func parseDesiredStateNDJSON(ctx context.Context, raw []byte) (*DesiredState, int, canonical.NDJSONHashes, error) {
	var desired *DesiredState
	var headerSeen bool
	var localeSet map[string]struct{}
	namespaceIndex := make(map[string]int)
	lastNamespace, lastKey := "", ""
	keyRecords := 0
	hashes, err := canonical.ReadNDJSON(ctx, bytes.NewReader(raw), 0, func(_ context.Context, record uint64, _ []byte, object canonical.Object) error {
		if record == 1 {
			for name := range object {
				switch name {
				case "schemaVersion", "kind", "target", "expectedContentRevision",
					"expectedStructureRevision", "locales", "namespaces":
				default:
					return newError(400, CodeUnknownField, fmt.Errorf("header: unknown field %q", name))
				}
			}
			for _, required := range []string{"schemaVersion", "kind", "target", "expectedContentRevision", "expectedStructureRevision", "locales", "namespaces"} {
				if _, present := object[required]; !present {
					return newError(400, CodeValidationFailed, fmt.Errorf("header: missing required field %q", required))
				}
			}
			if version, ok := object["schemaVersion"].(canonical.Number); !ok || version != canonical.Number("1") {
				return newError(400, CodeValidationFailed, fmt.Errorf("header: schemaVersion must be integer 1"))
			}
			if kind, ok := object["kind"].(string); !ok || kind != "desired-state-ndjson-header" {
				return newError(400, CodeValidationFailed, fmt.Errorf("header: kind must be %q", "desired-state-ndjson-header"))
			}
			target, err := parseDesiredStateTarget(object["target"])
			if err != nil {
				return err
			}
			expectedContent, ok := object["expectedContentRevision"].(string)
			if !ok || !desiredStateRevisionShape(expectedContent) {
				return newError(400, CodeValidationFailed, fmt.Errorf("header: expectedContentRevision must be a revision string"))
			}
			expectedStructure, ok := object["expectedStructureRevision"].(string)
			if !ok || !desiredStateRevisionShape(expectedStructure) {
				return newError(400, CodeValidationFailed, fmt.Errorf("header: expectedStructureRevision must be a revision string"))
			}
			locales, err := parseDesiredStateLocales(object["locales"])
			if err != nil {
				return err
			}
			localeSet = desiredStateLocaleSet(locales)
			slugItems, ok := object["namespaces"].([]any)
			if !ok {
				return newError(400, CodeValidationFailed, fmt.Errorf("header: namespaces is not an array"))
			}
			desired = &DesiredState{
				Target:                    target,
				ExpectedContentRevision:   expectedContent,
				ExpectedStructureRevision: expectedStructure,
				Locales:                   locales,
				Namespaces:                make([]DesiredStateNamespace, 0, len(slugItems)),
			}
			previous := ""
			for i, item := range slugItems {
				slug, ok := item.(string)
				if !ok {
					return newError(400, CodeValidationFailed, fmt.Errorf("header: namespaces[%d] is not a string", i))
				}
				if err := domain.ValidateSlug(slug); err != nil {
					return newError(400, CodeValidationFailed, fmt.Errorf("header: namespaces[%d]: %w", i, err))
				}
				if i != 0 && previous >= slug {
					if previous == slug {
						return newError(400, CodeDuplicateKey, fmt.Errorf("header: duplicate namespace %q", slug))
					}
					return newError(400, CodeInvalidNDJSON, fmt.Errorf("header: namespaces are not strictly sorted at %q", slug))
				}
				previous = slug
				namespaceIndex[slug] = len(desired.Namespaces)
				desired.Namespaces = append(desired.Namespaces, DesiredStateNamespace{Slug: slug})
			}
			headerSeen = true
			return nil
		}
		if !headerSeen {
			return newError(400, CodeInvalidNDJSON, fmt.Errorf("key record precedes the header"))
		}
		for name := range object {
			switch name {
			case "schemaVersion", "kind", "namespace", "key", "values":
			default:
				return newError(400, CodeUnknownField, fmt.Errorf("key record: unknown field %q", name))
			}
		}
		for _, required := range []string{"schemaVersion", "kind", "namespace", "key", "values"} {
			if _, present := object[required]; !present {
				return newError(400, CodeValidationFailed, fmt.Errorf("key record: missing required field %q", required))
			}
		}
		if version, ok := object["schemaVersion"].(canonical.Number); !ok || version != canonical.Number("1") {
			return newError(400, CodeValidationFailed, fmt.Errorf("key record: schemaVersion must be integer 1"))
		}
		if kind, ok := object["kind"].(string); !ok || kind != "desired-state-ndjson-key" {
			return newError(400, CodeValidationFailed, fmt.Errorf("key record: kind must be %q", "desired-state-ndjson-key"))
		}
		namespace, ok := object["namespace"].(string)
		if !ok {
			return newError(400, CodeValidationFailed, fmt.Errorf("key record: namespace is not a string"))
		}
		index, declared := namespaceIndex[namespace]
		if !declared {
			return newError(400, CodeValidationFailed, fmt.Errorf("key record: undeclared namespace %q", namespace))
		}
		keyText, ok := object["key"].(string)
		if !ok {
			return newError(400, CodeValidationFailed, fmt.Errorf("key record: key is not a string"))
		}
		if err := domain.ValidateTranslationKey(keyText); err != nil {
			return newError(400, CodeValidationFailed, fmt.Errorf("key record: key: %w", err))
		}
		if namespace < lastNamespace || namespace == lastNamespace && keyText <= lastKey {
			if namespace == lastNamespace && keyText == lastKey {
				return newError(400, CodeDuplicateKey, fmt.Errorf("duplicate key record %q in namespace %q", keyText, namespace))
			}
			return newError(400, CodeInvalidNDJSON, fmt.Errorf("key records are not strictly sorted at %q/%q", namespace, keyText))
		}
		lastNamespace, lastKey = namespace, keyText
		values, err := parseDesiredStateValues(object["values"])
		if err != nil {
			return err
		}
		if err := checkDesiredStateKeyValues(namespace, keyText, values, localeSet); err != nil {
			return err
		}
		desired.Namespaces[index].Keys = append(desired.Namespaces[index].Keys,
			DesiredStateKey{Namespace: namespace, Key: keyText, Values: values})
		keyRecords++
		return nil
	})
	if err != nil {
		var svcErr *Error
		if errors.As(err, &svcErr) {
			return nil, 0, canonical.NDJSONHashes{}, svcErr
		}
		return nil, 0, canonical.NDJSONHashes{}, classifyCanonicalParseError(err)
	}
	if !headerSeen {
		return nil, 0, canonical.NDJSONHashes{}, newError(400, CodeInvalidNDJSON, fmt.Errorf("missing header record"))
	}
	return desired, keyRecords, hashes, nil
}

// ParseDesiredStatePayload is the SINGLE authoritative strict parse of one
// exact-replace desired-payload request body (DFF-007): it validates the
// CJSONv1 byte rules and the closed desired-state schemas, enforces the
// framing and ordering rules of the NDJSON representation, and returns the
// parsed desired state together with the API-008 envelope body representation
// and the DFF-007 desiredPayloadHash — both computed over the EXACT wire bytes
// (hash fidelity, lesson 9), each computed ONCE (fix-round rulings M-1/M-3).
// mediaType is the normalized base media type (idempotency.MediaTypeCanonicalJSON
// or idempotency.MediaTypeCanonicalNDJSON). wireHash is the SHA-256 over the
// exact wire bytes computed DURING the body read by the HTTP layer
// (io.TeeReader into the hasher, ruling M-1); when empty the parser computes
// it itself (service-direct callers). For NDJSON the single ReadNDJSON pass
// computes both hash domains regardless, and a non-empty wireHash is
// cross-checked against its RepresentationSHA256 (fail-closed on mismatch).
// Every rejection is a classified *Error carrying its registered contract
// code. Per the fix-round M-1 ordering the HTTP layer authorizes before
// reading the body and calls this after; service-direct callers run it before
// building their command.
func ParseDesiredStatePayload(ctx context.Context, mediaType string, raw []byte, wireHash string) (DesiredStatePayload, error) {
	// The normative body-byte ceiling is enforced here so every caller —
	// the HTTP layer (which additionally applies its configured, possibly
	// lower transport cap before reading) and service-direct callers —
	// gets the same bounded-memory guarantee (DFF-006; ADR-0056).
	if len(raw) > MaxExactReplaceBodyBytes {
		return DesiredStatePayload{}, newError(413, "payload_too_large",
			fmt.Errorf("desired-payload body exceeds the %d-byte limit", MaxExactReplaceBodyBytes))
	}
	switch mediaType {
	case idempotency.MediaTypeCanonicalJSON:
		desired, err := parseDesiredStateJSON(raw)
		if err != nil {
			return DesiredStatePayload{}, err
		}
		// The registered desired-payload algorithm is the SHA-256 over the
		// exact wire bytes (P3-006 golden-pinned); for canonical input the
		// wire bytes ARE the canonical re-encoding, so hashing them once is
		// the registered algorithm computed once (ruling M-1). The HTTP
		// layer's TeeReader hash is used as-is; service-direct callers pay
		// the single buffer pass here.
		payloadHash := wireHash
		if payloadHash == "" {
			payloadHash = canonical.SHA256(raw)
		}
		return DesiredStatePayload{
			Desired: desired,
			Body: idempotency.Body{
				MediaType:     idempotency.MediaTypeCanonicalJSON,
				SchemaVersion: 1,
				PayloadSHA256: payloadHash,
			},
			DesiredPayloadHash: payloadHash,
		}, nil
	case idempotency.MediaTypeCanonicalNDJSON:
		// SINGLE PASS (ruling M-3): parseDesiredStateNDJSON frames, validates,
		// and stages every record in one ReadNDJSON pass that also computes
		// both hash domains — the discarded first-pass hashes and the second
		// ValidateNDJSON pass and the third SHA256(raw) pass are deleted.
		desired, keyRecords, hashes, err := parseDesiredStateNDJSON(ctx, raw)
		if err != nil {
			return DesiredStatePayload{}, err
		}
		// RepresentationSHA256 is the SHA-256 over the exact wire bytes
		// including every LF — the DFF-007 desiredPayloadHash (golden-pinned:
		// sha256 of desired-v1.ndjson). PayloadSHA256 is the established
		// ADR-0011 NDJSON envelope domain (uint32-be length || record per
		// record) plus the record count EXCLUDING the header.
		payloadHash := hashes.RepresentationSHA256
		if wireHash != "" && wireHash != payloadHash {
			return DesiredStatePayload{}, newError(500, CodeInternalError,
				fmt.Errorf("desired-payload wire hash mismatch: read-time %q vs parse-time %q", wireHash, payloadHash))
		}
		recordCount := keyRecords
		return DesiredStatePayload{
			Desired: desired,
			Body: idempotency.Body{
				MediaType:     idempotency.MediaTypeCanonicalNDJSON,
				SchemaVersion: 1,
				RecordCount:   &recordCount,
				PayloadSHA256: hashes.PayloadSHA256,
			},
			DesiredPayloadHash: payloadHash,
		}, nil
	default:
		return DesiredStatePayload{}, newError(415, "unsupported_media_type",
			fmt.Errorf("unsupported desired-payload media type %q", mediaType))
	}
}

// validateDesiredStateStructure re-validates the parsed structure's cheap
// invariants (defense in depth for service-direct callers that hand-build a
// DesiredState instead of parsing): target slug shapes, revision shapes, the
// locale list's shape and uniqueness, and sorted-unique namespaces and keys.
// Per the fix-round ruling M-2 it does NOT repeat the per-key locale-set scan:
// that scan runs ONCE in the strict parser (checkDesiredStateKeyValues), the
// fail-closed backstop lives at plan construction (desiredSideRows rejects any
// unexpected or missing per-key locale), and the in-tx apply re-verification
// (validateDesiredStateCompleteness) covers the live-structure side. Recording
// what is re-validated where: parser = closed schema + framing + per-key locale
// set (once); this function = cheap structural invariants; plan construction =
// per-key exact-set backstop; apply phase C = completeness vs live structure.
// Ordering violations classify invalid_canonical_json (true duplicates stay
// duplicate_key), aligned with the parser (fix-round minor).
func validateDesiredStateStructure(desired *DesiredState) error {
	if desired == nil {
		return newError(400, CodeValidationFailed, fmt.Errorf("desired state is required"))
	}
	if err := domain.ValidateSlug(desired.Target.Application); err != nil {
		return newError(400, CodeValidationFailed, fmt.Errorf("target application: %w", err))
	}
	if err := domain.ValidateSlug(desired.Target.Environment); err != nil {
		return newError(400, CodeValidationFailed, fmt.Errorf("target environment: %w", err))
	}
	if !desiredStateRevisionShape(desired.ExpectedContentRevision) {
		return newError(400, CodeValidationFailed, fmt.Errorf("expectedContentRevision must be a revision string"))
	}
	if !desiredStateRevisionShape(desired.ExpectedStructureRevision) {
		return newError(400, CodeValidationFailed, fmt.Errorf("expectedStructureRevision must be a revision string"))
	}
	if len(desired.Locales) == 0 {
		return newError(400, CodeValidationFailed, fmt.Errorf("locales must not be empty"))
	}
	seenLocales := make(map[string]struct{}, len(desired.Locales))
	for _, locale := range desired.Locales {
		if !canonical.ValidLocale(locale) {
			return newError(400, CodeValidationFailed, fmt.Errorf("invalid locale %q", locale))
		}
		if _, duplicate := seenLocales[locale]; duplicate {
			return newError(400, CodeDuplicateKey, fmt.Errorf("duplicate locale %q", locale))
		}
		seenLocales[locale] = struct{}{}
	}
	previousNamespace := ""
	for i, namespace := range desired.Namespaces {
		if err := domain.ValidateSlug(namespace.Slug); err != nil {
			return newError(400, CodeValidationFailed, fmt.Errorf("namespaces[%d]: %w", i, err))
		}
		if i != 0 && previousNamespace >= namespace.Slug {
			if previousNamespace == namespace.Slug {
				return newError(400, CodeDuplicateKey, fmt.Errorf("duplicate namespace %q", namespace.Slug))
			}
			return newError(400, CodeInvalidCanonicalJSON, fmt.Errorf("namespaces are not strictly sorted at %q", namespace.Slug))
		}
		previousNamespace = namespace.Slug
		previousKey := ""
		for j, key := range namespace.Keys {
			if key.Namespace != namespace.Slug {
				return newError(400, CodeValidationFailed, fmt.Errorf("key %q carries namespace %q inside namespace %q", key.Key, key.Namespace, namespace.Slug))
			}
			if err := domain.ValidateTranslationKey(key.Key); err != nil {
				return newError(400, CodeValidationFailed, fmt.Errorf("key: %w", err))
			}
			if j != 0 && previousKey >= key.Key {
				if previousKey == key.Key {
					return newError(400, CodeDuplicateKey, fmt.Errorf("duplicate key %q in namespace %q", key.Key, namespace.Slug))
				}
				return newError(400, CodeInvalidCanonicalJSON, fmt.Errorf("keys are not strictly sorted in namespace %q at %q", namespace.Slug, key.Key))
			}
			previousKey = key.Key
		}
	}
	return nil
}
