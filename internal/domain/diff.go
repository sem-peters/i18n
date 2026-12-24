package domain

import (
	"fmt"
	"sort"
)

// This file implements the pure directional diff computation of
// implementation plan P4-001 (requirements DFF-001, DFF-002). It is stdlib-
// only per ADR-0002: no SQL, no store methods, no authorization decisions.
// The storage reads that feed it are the P3-001 set-based snapshot reads
// (ListSnapshotKeys/ListSnapshotValues in translations.go, which own the
// persistence tables); this file owns only the taxonomy types and the pure
// comparison over already-read rows.
//
// # Direction and taxonomy (DFF-001, DFF-002)
//
// A diff is directional: source → target describes the operations that would
// make the TARGET match the SOURCE. The post-state of the comparison is
// therefore the source side.
//
//   - Key level: a source-only key is a target creation, a target-only key is
//     a target deletion, and a shared key is modified when at least one of
//     its value cells differs, otherwise unchanged.
//   - Value level (per application locale of a shared key): a value present
//     in source but missing in target is a creation (null → any string,
//     including the empty string), a value missing in source but present in
//     target is a deletion (string → null), and unequal present values are a
//     modification. Missing versus empty remains distinct (DOM-009): the
//     empty string is a PRESENT value, so source-missing versus target-empty
//     is a deletion and source-empty versus target-missing is a creation,
//     never an unchanged cell and never conflated with each other.
//   - Key creation/deletion includes its present cells in the value deltas;
//     an all-missing created key changes key presence but creates zero
//     values (the common-v1 changeCounts semantics).
//
// # Counts
//
// DiffResult carries the closed common-v1 changeCounts vocabulary plus
// unchanged counterparts for full-state completeness:
//
//   - CreatedKeys/DeletedKeys/ModifiedKeys/UnchangedKeys: key deltas.
//   - CreatedValues/ModifiedValues/DeletedValues: value deltas. Created and
//     deleted key presence includes its present cells (a created key
//     contributes its present source cells to CreatedValues; a deleted key
//     contributes its present target cells to DeletedValues).
//   - MissingValues: a STATE count, not a delta — the post-state (source)
//     missing cells across every key of the proposed target scope (every
//     source key). A string → null deletion therefore also increments
//     MissingValues: the delta and the post-state are different measurements
//     and deliberately overlap.
//   - UnchangedValues: present-and-equal cells of shared keys.
//
// # Output shape
//
// Values carries one entry per cell WITH a delta (created/modified/deleted),
// each entry carrying BOTH sides' full states so missing versus empty is
// explicit on the wire; unchanged cells are summarized per key in Keys
// (MissingValues/UnchangedValues) rather than repeated as detail rows — at
// DFF-006 scale a full-state detail list would be dominated by unchanged
// cells. Keys carries one summary per key present in EITHER environment
// (full-state key-level view), sorted by (namespace, key) ascending ASCII.
// Both lists are sorted deterministically in Go so both backends produce
// byte-identical results regardless of storage collation or input order.

// DiffChange classifies one key-level or value-level entry of the
// directional source → target taxonomy (DFF-002).
type DiffChange string

const (
	// DiffCreated marks a target creation: a source-only key, or a value
	// present in source but missing in target (null → string, including the
	// empty string).
	DiffCreated DiffChange = "created"
	// DiffModified marks a shared key with at least one value delta, or a
	// value present on both sides with unequal text.
	DiffModified DiffChange = "modified"
	// DiffDeleted marks a target deletion: a target-only key, or a value
	// missing in source but present in target (string → null).
	DiffDeleted DiffChange = "deleted"
	// DiffUnchanged marks a shared key whose every value cell is equal
	// (present-and-equal or missing on both sides). Value-level details
	// carry deltas only, so this classification appears at key level.
	DiffUnchanged DiffChange = "unchanged"
)

// DiffValueState is one side's state at a single (namespace, key, locale)
// cell. Present distinguishes a missing value (the DOM-009 absence of a
// stored row) from a present value — including the present empty string —
// so missing versus empty remains distinct (DFF-002).
type DiffValueState struct {
	Present bool
	Text    string
}

// DiffValueDetail is one value-level (cell) delta of the diff: the cell
// identity, its taxonomy classification, and both sides' exact states.
type DiffValueDetail struct {
	NamespaceSlug string
	Key           string
	Locale        string
	Change        DiffChange
	Source        DiffValueState
	Target        DiffValueState
}

// DiffKeySummary is the key-level rollup of one key present in either
// environment. Change is the key-level classification; the value counts
// break the key's cells down (CreatedValues/ModifiedValues/DeletedValues
// are deltas, MissingValues is the post-state source-side missing-cell
// state count, UnchangedValues counts present-and-equal cells). For a
// deleted key MissingValues is zero: the key is absent from the post-state
// scope, and its already-missing target cells required no operation.
type DiffKeySummary struct {
	NamespaceSlug   string
	Key             string
	Change          DiffChange
	CreatedValues   int
	ModifiedValues  int
	DeletedValues   int
	MissingValues   int
	UnchangedValues int
}

// DiffSide is one environment's complete contribution to the pure
// computation: the environment slug plus the set-based snapshot reads of
// its key-presence rows and present-value rows. Missing values are the
// absence of a row and are never synthesized. The rows are trusted as read
// (they were validated at write time); input order is irrelevant — the
// computation sorts its output deterministically.
type DiffSide struct {
	EnvironmentSlug string
	Keys            []TranslationKey
	Values          []TranslationValue
}

// DiffResult is the complete directional diff of one ordered environment
// pair (DFF-001, DFF-002): the value-level delta details, the full-state
// key-level summaries, and the aggregate counts.
type DiffResult struct {
	SourceEnvironment string
	TargetEnvironment string
	Locales           []string
	// Values holds the value-level deltas sorted by (namespace, key,
	// locale) ascending ASCII.
	Values []DiffValueDetail
	// Keys holds one summary per key present in either environment, sorted
	// by (namespace, key) ascending ASCII.
	Keys            []DiffKeySummary
	CreatedKeys     int
	ModifiedKeys    int
	DeletedKeys     int
	UnchangedKeys   int
	CreatedValues   int
	ModifiedValues  int
	DeletedValues   int
	MissingValues   int
	UnchangedValues int
}

// ComputeDiff computes the directional source → target diff over one
// application's ordered locale list (DFF-002). Both sides must belong to
// the same application — the locale list is application-scoped and shared
// by every environment of the application — and must be distinct
// environments (DFF-001). The computation is pure: it runs on already-read
// rows and holds no database state.
func ComputeDiff(locales []string, source, target DiffSide) (DiffResult, error) {
	return computeDiff(locales, source, target, true)
}

// ComputeExactReplaceDiff computes the directional desired → current diff of
// one exact-replace review (DFF-007 over the DFF-002 semantics): the DESIRED
// side is the complete canonical desired-state payload (not another
// environment — exact replace has no source environment), the CURRENT side is
// the target environment's stored snapshot, and the direction is the one that
// makes the target exactly equal the desired state — a desired-only key is a
// target creation, a current-only key is a target deletion, and per-cell
// deltas classify created/modified/deleted exactly like ComputeDiff. The
// distinctness rule of ComputeDiff does not apply (the desired side is not an
// environment); both sides carry the target environment slug as their label,
// so DiffResult.SourceEnvironment equals DiffResult.TargetEnvironment and
// callers must never render the source label on an exact-replace wire or hash
// path (the exact-replace change-set document carries no source — ADR-0056).
// The computation is pure and shares ComputeDiff's implementation, so the
// taxonomy, the counts (including the MissingValues post-state count), and
// the deterministic ordering are byte-identical by construction.
func ComputeExactReplaceDiff(locales []string, desired, current DiffSide) (DiffResult, error) {
	return computeDiff(locales, desired, current, false)
}

// computeDiff is the shared implementation; requireDistinct selects the
// DFF-001 distinct-environments rule (true for ComputeDiff, false for
// ComputeExactReplaceDiff).
func computeDiff(locales []string, source, target DiffSide, requireDistinct bool) (DiffResult, error) {
	if err := validateDiffLocales(locales); err != nil {
		return DiffResult{}, err
	}
	if err := ValidateSlug(source.EnvironmentSlug); err != nil {
		return DiffResult{}, fmt.Errorf("diff source environment: %w", err)
	}
	if err := ValidateSlug(target.EnvironmentSlug); err != nil {
		return DiffResult{}, fmt.Errorf("diff target environment: %w", err)
	}
	if requireDistinct && source.EnvironmentSlug == target.EnvironmentSlug {
		return DiffResult{}, fmt.Errorf("diff source and target environments must be distinct: %q", source.EnvironmentSlug)
	}

	sourceKeys := make(map[[2]string]struct{}, len(source.Keys))
	for _, key := range source.Keys {
		sourceKeys[[2]string{key.NamespaceSlug, key.Key}] = struct{}{}
	}
	targetKeys := make(map[[2]string]struct{}, len(target.Keys))
	for _, key := range target.Keys {
		targetKeys[[2]string{key.NamespaceSlug, key.Key}] = struct{}{}
	}
	sourceValues := make(map[[3]string]string, len(source.Values))
	for _, value := range source.Values {
		sourceValues[[3]string{value.NamespaceSlug, value.Key, value.Locale}] = value.Value
	}
	targetValues := make(map[[3]string]string, len(target.Values))
	for _, value := range target.Values {
		targetValues[[3]string{value.NamespaceSlug, value.Key, value.Locale}] = value.Value
	}

	// The full-state key universe: every key present in either environment,
	// sorted by (namespace, key) ascending ASCII.
	universe := make([][2]string, 0, len(sourceKeys)+len(targetKeys))
	for identity := range sourceKeys {
		universe = append(universe, identity)
	}
	for identity := range targetKeys {
		if _, ok := sourceKeys[identity]; !ok {
			universe = append(universe, identity)
		}
	}
	sort.Slice(universe, func(i, j int) bool {
		if universe[i][0] != universe[j][0] {
			return universe[i][0] < universe[j][0]
		}
		return universe[i][1] < universe[j][1]
	})

	result := DiffResult{
		SourceEnvironment: source.EnvironmentSlug,
		TargetEnvironment: target.EnvironmentSlug,
		Locales:           append([]string(nil), locales...),
		Values:            []DiffValueDetail{},
		Keys:              make([]DiffKeySummary, 0, len(universe)),
	}
	for _, identity := range universe {
		namespace, key := identity[0], identity[1]
		_, inSource := sourceKeys[identity]
		_, inTarget := targetKeys[identity]
		summary := DiffKeySummary{NamespaceSlug: namespace, Key: key}
		switch {
		case inSource && !inTarget:
			// Source-only key: a target creation. Its present source cells
			// are value creations; its missing source cells are post-state
			// missing cells (the key exists post-state with missing values).
			summary.Change = DiffCreated
			result.CreatedKeys++
			for _, locale := range locales {
				cell := [3]string{namespace, key, locale}
				if text, present := sourceValues[cell]; present {
					summary.CreatedValues++
					result.CreatedValues++
					result.Values = append(result.Values, DiffValueDetail{
						NamespaceSlug: namespace,
						Key:           key,
						Locale:        locale,
						Change:        DiffCreated,
						Source:        DiffValueState{Present: true, Text: text},
						Target:        DiffValueState{Present: false},
					})
				} else {
					summary.MissingValues++
					result.MissingValues++
				}
			}
		case !inSource && inTarget:
			// Target-only key: a target deletion. Its present target cells
			// are value deletions; its already-missing target cells required
			// no operation and the key is absent from the post-state scope,
			// so they count nowhere.
			summary.Change = DiffDeleted
			result.DeletedKeys++
			for _, locale := range locales {
				cell := [3]string{namespace, key, locale}
				if text, present := targetValues[cell]; present {
					summary.DeletedValues++
					result.DeletedValues++
					result.Values = append(result.Values, DiffValueDetail{
						NamespaceSlug: namespace,
						Key:           key,
						Locale:        locale,
						Change:        DiffDeleted,
						Source:        DiffValueState{Present: false},
						Target:        DiffValueState{Present: true, Text: text},
					})
				}
			}
		default:
			// Shared key: compare every application locale. Missing versus
			// empty stays distinct — the empty string is present.
			for _, locale := range locales {
				cell := [3]string{namespace, key, locale}
				sourceText, sourcePresent := sourceValues[cell]
				targetText, targetPresent := targetValues[cell]
				switch {
				case sourcePresent && !targetPresent:
					summary.CreatedValues++
					result.CreatedValues++
					result.Values = append(result.Values, DiffValueDetail{
						NamespaceSlug: namespace,
						Key:           key,
						Locale:        locale,
						Change:        DiffCreated,
						Source:        DiffValueState{Present: true, Text: sourceText},
						Target:        DiffValueState{Present: false},
					})
				case !sourcePresent && targetPresent:
					// String → null deletion. The cell is also a post-state
					// missing cell: the delta count and the state count
					// deliberately overlap (MissingValues is a state count,
					// not a delta).
					summary.DeletedValues++
					summary.MissingValues++
					result.DeletedValues++
					result.MissingValues++
					result.Values = append(result.Values, DiffValueDetail{
						NamespaceSlug: namespace,
						Key:           key,
						Locale:        locale,
						Change:        DiffDeleted,
						Source:        DiffValueState{Present: false},
						Target:        DiffValueState{Present: true, Text: targetText},
					})
				case sourcePresent && targetPresent && sourceText != targetText:
					summary.ModifiedValues++
					result.ModifiedValues++
					result.Values = append(result.Values, DiffValueDetail{
						NamespaceSlug: namespace,
						Key:           key,
						Locale:        locale,
						Change:        DiffModified,
						Source:        DiffValueState{Present: true, Text: sourceText},
						Target:        DiffValueState{Present: true, Text: targetText},
					})
				case sourcePresent && targetPresent:
					summary.UnchangedValues++
					result.UnchangedValues++
				default:
					// Missing on both sides: no delta; a post-state missing
					// cell of a key that exists post-state.
					summary.MissingValues++
					result.MissingValues++
				}
			}
			if summary.CreatedValues+summary.ModifiedValues+summary.DeletedValues > 0 {
				summary.Change = DiffModified
				result.ModifiedKeys++
			} else {
				summary.Change = DiffUnchanged
				result.UnchangedKeys++
			}
		}
		result.Keys = append(result.Keys, summary)
	}
	// Details were emitted per key in the application's DECLARED locale
	// order, which is not necessarily ASCII order (the default source locale
	// comes first). Sort them into the documented (namespace, key, locale)
	// ascending ASCII order so the output is deterministic on both backends.
	sort.Slice(result.Values, func(i, j int) bool {
		left, right := result.Values[i], result.Values[j]
		if left.NamespaceSlug != right.NamespaceSlug {
			return left.NamespaceSlug < right.NamespaceSlug
		}
		if left.Key != right.Key {
			return left.Key < right.Key
		}
		return left.Locale < right.Locale
	})
	return result, nil
}

// validateDiffLocales validates the shared ordered application locale list
// the comparison runs over: non-empty, every entry a valid locale, no
// duplicates.
func validateDiffLocales(locales []string) error {
	if len(locales) == 0 {
		return fmt.Errorf("diff requires at least one application locale")
	}
	seen := make(map[string]struct{}, len(locales))
	for _, locale := range locales {
		if err := ValidateLocale(locale); err != nil {
			return fmt.Errorf("diff locale: %w", err)
		}
		if _, duplicate := seen[locale]; duplicate {
			return fmt.Errorf("diff locale %q is duplicated", locale)
		}
		seen[locale] = struct{}{}
	}
	return nil
}
