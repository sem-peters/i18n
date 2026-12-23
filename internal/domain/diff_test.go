package domain

import (
	"strings"
	"testing"
)

// diffTestKey builds one key-presence row for the pure computation tests.
func diffTestKey(namespace, key string) TranslationKey {
	return TranslationKey{NamespaceSlug: namespace, Key: key}
}

// diffTestValue builds one present-value row for the pure computation tests.
func diffTestValue(namespace, key, locale, value string) TranslationValue {
	return TranslationValue{NamespaceSlug: namespace, Key: key, Locale: locale, Value: value}
}

// TestComputeDiffGoldenMatrix covers every creation, modification, deletion,
// missing, and empty case of the DFF-002 taxonomy in one ordered pair,
// asserting the complete result: every value-level detail with both sides'
// states, every key-level summary, and every aggregate count.
func TestComputeDiffGoldenMatrix(t *testing.T) {
	t.Parallel()
	locales := []string{"en", "de"}

	// Source (dev) state:
	//   app/created-key        en="Hello" de="World"   (source-only key, present cells)
	//   app/created-empty      en="" de missing        (source-only key, present empty + missing)
	//   app/created-all-missing (both missing)         (source-only key, zero value creations)
	//   app/shared-same        en="Same" de="Gleich"   (identical on both sides)
	//   app/shared-created     en="New" de missing     (target misses en)
	//   app/shared-deleted     en missing de="Alt"     (target has de)
	//   app/shared-modified    en="Source" de="Quelle" (target differs)
	//   app/shared-miss-empty  en missing de missing   (target has en="" -> deletion)
	//   app/shared-empty-miss  en="" de=""             (target misses en -> creation; de equal empty)
	//   app/shared-both-missing en missing de missing  (both missing -> no delta)
	//   admin/shared-admin     en="Admin" de missing   (second namespace, target equal)
	// Target (prod) state:
	//   app/deleted-key        en="Bye" de="Tschuess"  (target-only key, present cells)
	//   app/deleted-all-missing (both missing)         (target-only key, zero value deletions)
	//   app/shared-same        en="Same" de="Gleich"
	//   app/shared-created     en missing de missing
	//   app/shared-deleted     en="Old" de="Alt"
	//   app/shared-modified    en="Target" de="Quelle"
	//   app/shared-miss-empty  en="" de missing
	//   app/shared-empty-miss  en missing de=""
	//   app/shared-both-missing en missing de missing
	//   admin/shared-admin     en="Admin" de missing
	source := DiffSide{
		EnvironmentSlug: "dev",
		Keys: []TranslationKey{
			diffTestKey("app", "created-key"),
			diffTestKey("app", "created-empty"),
			diffTestKey("app", "created-all-missing"),
			diffTestKey("app", "shared-same"),
			diffTestKey("app", "shared-created"),
			diffTestKey("app", "shared-deleted"),
			diffTestKey("app", "shared-modified"),
			diffTestKey("app", "shared-miss-empty"),
			diffTestKey("app", "shared-empty-miss"),
			diffTestKey("app", "shared-both-missing"),
			diffTestKey("admin", "shared-admin"),
		},
		Values: []TranslationValue{
			diffTestValue("app", "created-key", "en", "Hello"),
			diffTestValue("app", "created-key", "de", "World"),
			diffTestValue("app", "created-empty", "en", ""),
			diffTestValue("app", "shared-same", "en", "Same"),
			diffTestValue("app", "shared-same", "de", "Gleich"),
			diffTestValue("app", "shared-created", "en", "New"),
			diffTestValue("app", "shared-deleted", "de", "Alt"),
			diffTestValue("app", "shared-modified", "en", "Source"),
			diffTestValue("app", "shared-modified", "de", "Quelle"),
			diffTestValue("app", "shared-empty-miss", "en", ""),
			diffTestValue("app", "shared-empty-miss", "de", ""),
			diffTestValue("admin", "shared-admin", "en", "Admin"),
		},
	}
	target := DiffSide{
		EnvironmentSlug: "prod",
		Keys: []TranslationKey{
			diffTestKey("app", "deleted-key"),
			diffTestKey("app", "deleted-all-missing"),
			diffTestKey("app", "shared-same"),
			diffTestKey("app", "shared-created"),
			diffTestKey("app", "shared-deleted"),
			diffTestKey("app", "shared-modified"),
			diffTestKey("app", "shared-miss-empty"),
			diffTestKey("app", "shared-empty-miss"),
			diffTestKey("app", "shared-both-missing"),
			diffTestKey("admin", "shared-admin"),
		},
		Values: []TranslationValue{
			diffTestValue("app", "deleted-key", "en", "Bye"),
			diffTestValue("app", "deleted-key", "de", "Tschuess"),
			diffTestValue("app", "shared-same", "en", "Same"),
			diffTestValue("app", "shared-same", "de", "Gleich"),
			diffTestValue("app", "shared-deleted", "en", "Old"),
			diffTestValue("app", "shared-deleted", "de", "Alt"),
			diffTestValue("app", "shared-modified", "en", "Target"),
			diffTestValue("app", "shared-modified", "de", "Quelle"),
			diffTestValue("app", "shared-miss-empty", "en", ""),
			diffTestValue("app", "shared-empty-miss", "de", ""),
			diffTestValue("admin", "shared-admin", "en", "Admin"),
		},
	}

	result, err := ComputeDiff(locales, source, target)
	if err != nil {
		t.Fatalf("ComputeDiff: %v", err)
	}
	if result.SourceEnvironment != "dev" || result.TargetEnvironment != "prod" {
		t.Fatalf("direction = %s->%s, want dev->prod", result.SourceEnvironment, result.TargetEnvironment)
	}

	// ---- value-level details: exact sorted delta list with both states ----
	// Unchanged cells (present-and-equal or missing on both sides) produce no
	// detail; they are asserted through the key summaries and state counts.
	type wantDetail struct {
		ns, key, locale string
		change          DiffChange
		sourcePresent   bool
		sourceText      string
		targetPresent   bool
		targetText      string
	}
	want := []wantDetail{
		{"app", "created-empty", "en", DiffCreated, true, "", false, ""},
		{"app", "created-key", "de", DiffCreated, true, "World", false, ""},
		{"app", "created-key", "en", DiffCreated, true, "Hello", false, ""},
		{"app", "deleted-key", "de", DiffDeleted, false, "", true, "Tschuess"},
		{"app", "deleted-key", "en", DiffDeleted, false, "", true, "Bye"},
		{"app", "shared-created", "en", DiffCreated, true, "New", false, ""},
		{"app", "shared-deleted", "en", DiffDeleted, false, "", true, "Old"},
		{"app", "shared-empty-miss", "en", DiffCreated, true, "", false, ""},
		{"app", "shared-miss-empty", "en", DiffDeleted, false, "", true, ""},
		{"app", "shared-modified", "en", DiffModified, true, "Source", true, "Target"},
	}
	if len(result.Values) != len(want) {
		t.Fatalf("value details = %d, want %d\n%v", len(result.Values), len(want), result.Values)
	}
	for i, w := range want {
		got := result.Values[i]
		if got.NamespaceSlug != w.ns || got.Key != w.key || got.Locale != w.locale || got.Change != w.change {
			t.Errorf("detail %d identity = %s/%s/%s %s, want %s/%s/%s %s",
				i, got.NamespaceSlug, got.Key, got.Locale, got.Change, w.ns, w.key, w.locale, w.change)
		}
		if got.Source.Present != w.sourcePresent || got.Source.Text != w.sourceText {
			t.Errorf("detail %d source state = %+v, want present=%t text=%q", i, got.Source, w.sourcePresent, w.sourceText)
		}
		if got.Target.Present != w.targetPresent || got.Target.Text != w.targetText {
			t.Errorf("detail %d target state = %+v, want present=%t text=%q", i, got.Target, w.targetPresent, w.targetText)
		}
	}

	// ---- key-level summaries: full-state, sorted by (namespace, key) ----
	type wantKey struct {
		ns, key   string
		change    DiffChange
		created   int
		modified  int
		deleted   int
		missing   int
		unchanged int
	}
	wantKeys := []wantKey{
		{"admin", "shared-admin", DiffUnchanged, 0, 0, 0, 1, 1},
		{"app", "created-all-missing", DiffCreated, 0, 0, 0, 2, 0},
		{"app", "created-empty", DiffCreated, 1, 0, 0, 1, 0},
		{"app", "created-key", DiffCreated, 2, 0, 0, 0, 0},
		{"app", "deleted-all-missing", DiffDeleted, 0, 0, 0, 0, 0},
		{"app", "deleted-key", DiffDeleted, 0, 0, 2, 0, 0},
		{"app", "shared-both-missing", DiffUnchanged, 0, 0, 0, 2, 0},
		{"app", "shared-created", DiffModified, 1, 0, 0, 1, 0},
		{"app", "shared-deleted", DiffModified, 0, 0, 1, 1, 1},
		{"app", "shared-empty-miss", DiffModified, 1, 0, 0, 0, 1},
		{"app", "shared-miss-empty", DiffModified, 0, 0, 1, 2, 0},
		{"app", "shared-modified", DiffModified, 0, 1, 0, 0, 1},
		{"app", "shared-same", DiffUnchanged, 0, 0, 0, 0, 2},
	}
	if len(result.Keys) != len(wantKeys) {
		t.Fatalf("key summaries = %d, want %d\n%v", len(result.Keys), len(wantKeys), result.Keys)
	}
	for i, w := range wantKeys {
		got := result.Keys[i]
		if got.NamespaceSlug != w.ns || got.Key != w.key || got.Change != w.change ||
			got.CreatedValues != w.created || got.ModifiedValues != w.modified ||
			got.DeletedValues != w.deleted || got.MissingValues != w.missing ||
			got.UnchangedValues != w.unchanged {
			t.Errorf("key summary %d = %+v, want %+v", i, got, w)
		}
	}

	// ---- aggregate counts ----
	// Keys: 3 created (created-key, created-empty, created-all-missing),
	// 2 deleted (deleted-key, deleted-all-missing), 6 modified (shared-created,
	// shared-deleted, shared-empty-miss, shared-miss-empty, shared-modified —
	// that is 5... plus none), 3 unchanged (shared-same, shared-both-missing,
	// shared-admin).
	if result.CreatedKeys != 3 || result.DeletedKeys != 2 || result.ModifiedKeys != 5 || result.UnchangedKeys != 3 {
		t.Errorf("key counts = created %d deleted %d modified %d unchanged %d, want 3/2/5/3",
			result.CreatedKeys, result.DeletedKeys, result.ModifiedKeys, result.UnchangedKeys)
	}
	// Value deltas: created = created-key(2) + created-empty(1) + shared-created(1)
	// + shared-empty-miss(1) = 5; deleted = deleted-key(2) + shared-deleted(1)
	// + shared-miss-empty(1) = 4; modified = shared-modified(1) = 1.
	if result.CreatedValues != 5 || result.DeletedValues != 4 || result.ModifiedValues != 1 {
		t.Errorf("value delta counts = created %d deleted %d modified %d, want 5/4/1",
			result.CreatedValues, result.DeletedValues, result.ModifiedValues)
	}
	// MissingValues (post-state = source state count): created-all-missing(2)
	// + created-empty de(1) + shared-created de(1) + shared-deleted en(1)
	// + shared-miss-empty en+de(2) + shared-both-missing(2) + shared-admin de(1)
	// = 10. UnchangedValues: shared-same(2) + shared-deleted de(1)
	// + shared-empty-miss de(1) + shared-modified de(1) + shared-admin en(1) = 6.
	if result.MissingValues != 10 || result.UnchangedValues != 6 {
		t.Errorf("state counts = missing %d unchanged %d, want 10/6",
			result.MissingValues, result.UnchangedValues)
	}
}

// TestComputeDiffDirectionReverseMirrors proves DFF-001's either-direction
// guarantee: reversing the ordered pair mirrors the taxonomy — creations
// become deletions and vice versa, modifications keep their classification
// with swapped side states, and the aggregate delta counts swap.
func TestComputeDiffDirectionReverseMirrors(t *testing.T) {
	t.Parallel()
	locales := []string{"en", "de"}
	source := DiffSide{
		EnvironmentSlug: "dev",
		Keys: []TranslationKey{
			diffTestKey("app", "a-created"),
			diffTestKey("app", "b-shared"),
			diffTestKey("app", "c-shared"),
		},
		Values: []TranslationValue{
			diffTestValue("app", "a-created", "en", "A"),
			diffTestValue("app", "b-shared", "en", "one"),
			diffTestValue("app", "b-shared", "de", "zwei"),
			diffTestValue("app", "c-shared", "en", "same"),
		},
	}
	target := DiffSide{
		EnvironmentSlug: "prod",
		Keys: []TranslationKey{
			diffTestKey("app", "b-shared"),
			diffTestKey("app", "c-shared"),
			diffTestKey("app", "d-deleted"),
		},
		Values: []TranslationValue{
			diffTestValue("app", "b-shared", "en", "ONE"),
			diffTestValue("app", "b-shared", "de", "zwei"),
			diffTestValue("app", "c-shared", "en", "same"),
			diffTestValue("app", "d-deleted", "de", "D"),
		},
	}
	forward, err := ComputeDiff(locales, source, target)
	if err != nil {
		t.Fatalf("forward ComputeDiff: %v", err)
	}
	reverse, err := ComputeDiff(locales, target, source)
	if err != nil {
		t.Fatalf("reverse ComputeDiff: %v", err)
	}

	if forward.CreatedKeys != reverse.DeletedKeys || forward.DeletedKeys != reverse.CreatedKeys {
		t.Errorf("key creation/deletion do not mirror: forward %d/%d reverse %d/%d",
			forward.CreatedKeys, forward.DeletedKeys, reverse.CreatedKeys, reverse.DeletedKeys)
	}
	if forward.CreatedValues != reverse.DeletedValues || forward.DeletedValues != reverse.CreatedValues {
		t.Errorf("value creation/deletion do not mirror: forward %d/%d reverse %d/%d",
			forward.CreatedValues, forward.DeletedValues, reverse.CreatedValues, reverse.DeletedValues)
	}
	if forward.ModifiedKeys != reverse.ModifiedKeys || forward.ModifiedValues != reverse.ModifiedValues {
		t.Errorf("modifications do not mirror: forward %d/%d reverse %d/%d",
			forward.ModifiedKeys, forward.ModifiedValues, reverse.ModifiedKeys, reverse.ModifiedValues)
	}
	if forward.MissingValues != countSideMissing(locales, source) || reverse.MissingValues != countSideMissing(locales, target) {
		t.Errorf("missingValues is not the post-state (source-side) state count: forward %d reverse %d",
			forward.MissingValues, reverse.MissingValues)
	}
	if len(forward.Values) != len(reverse.Values) {
		t.Fatalf("detail counts differ: forward %d reverse %d", len(forward.Values), len(reverse.Values))
	}
	// Every forward detail has a mirrored reverse detail at the same cell with
	// swapped change (created<->deleted, modified stays) and swapped states.
	reverseByCell := make(map[[3]string]DiffValueDetail, len(reverse.Values))
	for _, detail := range reverse.Values {
		reverseByCell[[3]string{detail.NamespaceSlug, detail.Key, detail.Locale}] = detail
	}
	for _, detail := range forward.Values {
		mirror, ok := reverseByCell[[3]string{detail.NamespaceSlug, detail.Key, detail.Locale}]
		if !ok {
			t.Errorf("forward detail %s/%s/%s has no reverse mirror", detail.NamespaceSlug, detail.Key, detail.Locale)
			continue
		}
		wantChange := map[DiffChange]DiffChange{DiffCreated: DiffDeleted, DiffDeleted: DiffCreated, DiffModified: DiffModified}[detail.Change]
		if mirror.Change != wantChange {
			t.Errorf("cell %s/%s/%s reverse change = %s, want %s", detail.NamespaceSlug, detail.Key, detail.Locale, mirror.Change, wantChange)
		}
		if mirror.Source != detail.Target || mirror.Target != detail.Source {
			t.Errorf("cell %s/%s/%s states not swapped: forward %+v/%+v reverse %+v/%+v",
				detail.NamespaceSlug, detail.Key, detail.Locale, detail.Source, detail.Target, mirror.Source, mirror.Target)
		}
	}
}

// countSideMissing counts the missing cells of one side across its own keys —
// the post-state missing-cell state count MissingValues must equal.
func countSideMissing(locales []string, side DiffSide) int {
	present := make(map[[3]string]struct{}, len(side.Values))
	for _, value := range side.Values {
		present[[3]string{value.NamespaceSlug, value.Key, value.Locale}] = struct{}{}
	}
	missing := 0
	for _, key := range side.Keys {
		for _, locale := range locales {
			if _, ok := present[[3]string{key.NamespaceSlug, key.Key, locale}]; !ok {
				missing++
			}
		}
	}
	return missing
}

// TestComputeDiffMissingVsEmptyDistinct pins the DOM-009/DFF-002 distinction:
// the empty string is a present value, so missing versus empty classifies as
// a deletion or a creation — never as unchanged, never conflated.
func TestComputeDiffMissingVsEmptyDistinct(t *testing.T) {
	t.Parallel()
	locales := []string{"en"}
	cases := []struct {
		name          string
		sourceValue   *string // nil = missing
		targetValue   *string
		wantChange    DiffChange // "" = no detail expected
		wantMissing   int
		wantCreated   int
		wantDeleted   int
		wantModified  int
		wantUnchanged int
	}{
		{name: "missing_vs_missing", sourceValue: nil, targetValue: nil, wantChange: "", wantMissing: 1},
		{name: "empty_vs_empty", sourceValue: strPtr(""), targetValue: strPtr(""), wantChange: "", wantUnchanged: 1},
		{name: "missing_vs_empty_is_deletion", sourceValue: nil, targetValue: strPtr(""), wantChange: DiffDeleted, wantMissing: 1, wantDeleted: 1},
		{name: "empty_vs_missing_is_creation", sourceValue: strPtr(""), targetValue: nil, wantChange: DiffCreated, wantCreated: 1},
		{name: "missing_vs_text_is_deletion", sourceValue: nil, targetValue: strPtr("x"), wantChange: DiffDeleted, wantMissing: 1, wantDeleted: 1},
		{name: "text_vs_missing_is_creation", sourceValue: strPtr("x"), targetValue: nil, wantChange: DiffCreated, wantCreated: 1},
		{name: "empty_vs_text_is_modification", sourceValue: strPtr(""), targetValue: strPtr("x"), wantChange: DiffModified, wantModified: 1},
		{name: "text_vs_empty_is_modification", sourceValue: strPtr("x"), targetValue: strPtr(""), wantChange: DiffModified, wantModified: 1},
		{name: "equal_text_unchanged", sourceValue: strPtr("x"), targetValue: strPtr("x"), wantChange: "", wantUnchanged: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			source := DiffSide{EnvironmentSlug: "dev", Keys: []TranslationKey{diffTestKey("app", "k")}}
			target := DiffSide{EnvironmentSlug: "prod", Keys: []TranslationKey{diffTestKey("app", "k")}}
			if tc.sourceValue != nil {
				source.Values = []TranslationValue{diffTestValue("app", "k", "en", *tc.sourceValue)}
			}
			if tc.targetValue != nil {
				target.Values = []TranslationValue{diffTestValue("app", "k", "en", *tc.targetValue)}
			}
			result, err := ComputeDiff(locales, source, target)
			if err != nil {
				t.Fatalf("ComputeDiff: %v", err)
			}
			if tc.wantChange == "" {
				if len(result.Values) != 0 {
					t.Fatalf("details = %v, want none", result.Values)
				}
			} else {
				if len(result.Values) != 1 || result.Values[0].Change != tc.wantChange {
					t.Fatalf("details = %v, want one %s", result.Values, tc.wantChange)
				}
				detail := result.Values[0]
				if detail.Source.Present != (tc.sourceValue != nil) || detail.Target.Present != (tc.targetValue != nil) {
					t.Errorf("detail states = source %+v target %+v", detail.Source, detail.Target)
				}
				if tc.sourceValue != nil && detail.Source.Text != *tc.sourceValue {
					t.Errorf("source text = %q, want %q", detail.Source.Text, *tc.sourceValue)
				}
				if tc.targetValue != nil && detail.Target.Text != *tc.targetValue {
					t.Errorf("target text = %q, want %q", detail.Target.Text, *tc.targetValue)
				}
			}
			if result.MissingValues != tc.wantMissing || result.CreatedValues != tc.wantCreated ||
				result.DeletedValues != tc.wantDeleted || result.ModifiedValues != tc.wantModified ||
				result.UnchangedValues != tc.wantUnchanged {
				t.Errorf("counts = missing %d created %d deleted %d modified %d unchanged %d, want %d/%d/%d/%d/%d",
					result.MissingValues, result.CreatedValues, result.DeletedValues, result.ModifiedValues, result.UnchangedValues,
					tc.wantMissing, tc.wantCreated, tc.wantDeleted, tc.wantModified, tc.wantUnchanged)
			}
			wantKeyChange := DiffUnchanged
			if tc.wantChange != "" {
				wantKeyChange = DiffModified
			}
			if len(result.Keys) != 1 || result.Keys[0].Change != wantKeyChange {
				t.Errorf("key summaries = %v, want one %s", result.Keys, wantKeyChange)
			}
		})
	}
}

func strPtr(s string) *string { return &s }

// TestComputeDiffEmptySides proves two never-written environments produce a
// complete empty diff: no details, no key summaries, every count zero.
func TestComputeDiffEmptySides(t *testing.T) {
	t.Parallel()
	result, err := ComputeDiff([]string{"en"},
		DiffSide{EnvironmentSlug: "dev"},
		DiffSide{EnvironmentSlug: "prod"})
	if err != nil {
		t.Fatalf("ComputeDiff: %v", err)
	}
	if len(result.Values) != 0 || len(result.Keys) != 0 {
		t.Errorf("empty diff carries details %v keys %v", result.Values, result.Keys)
	}
	if result.CreatedKeys != 0 || result.ModifiedKeys != 0 || result.DeletedKeys != 0 || result.UnchangedKeys != 0 ||
		result.CreatedValues != 0 || result.ModifiedValues != 0 || result.DeletedValues != 0 ||
		result.MissingValues != 0 || result.UnchangedValues != 0 {
		t.Errorf("empty diff counts are not all zero: %+v", result)
	}
}

// TestComputeDiffInputValidation pins the pure function's input contract.
func TestComputeDiffInputValidation(t *testing.T) {
	t.Parallel()
	valid := DiffSide{EnvironmentSlug: "dev"}
	other := DiffSide{EnvironmentSlug: "prod"}
	for _, tc := range []struct {
		name    string
		locales []string
		source  DiffSide
		target  DiffSide
		wantErr string
	}{
		{name: "no_locales", locales: nil, source: valid, target: other, wantErr: "at least one application locale"},
		{name: "invalid_locale", locales: []string{"EN"}, source: valid, target: other, wantErr: "diff locale"},
		{name: "duplicate_locale", locales: []string{"en", "en"}, source: valid, target: other, wantErr: "duplicated"},
		{name: "invalid_source_slug", locales: []string{"en"}, source: DiffSide{EnvironmentSlug: "Dev"}, target: other, wantErr: "source environment"},
		{name: "invalid_target_slug", locales: []string{"en"}, source: valid, target: DiffSide{EnvironmentSlug: ""}, wantErr: "target environment"},
		{name: "identical_environments", locales: []string{"en"}, source: valid, target: DiffSide{EnvironmentSlug: "dev"}, wantErr: "distinct"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := ComputeDiff(tc.locales, tc.source, tc.target); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("ComputeDiff error = %v, want containing %q", err, tc.wantErr)
			}
		})
	}
}

// TestComputeDiffOutputOrderIndependent proves the deterministic output
// contract: shuffled input rows produce byte-identical results, so both
// backends agree regardless of storage collation or read order.
func TestComputeDiffOutputOrderIndependent(t *testing.T) {
	t.Parallel()
	locales := []string{"en", "de"}
	source := DiffSide{
		EnvironmentSlug: "dev",
		Keys: []TranslationKey{
			diffTestKey("app", "b"), diffTestKey("admin", "a"), diffTestKey("app", "a"),
		},
		Values: []TranslationValue{
			diffTestValue("app", "b", "de", "1"), diffTestValue("app", "a", "en", "2"),
			diffTestValue("admin", "a", "en", "3"), diffTestValue("app", "b", "en", "4"),
		},
	}
	target := DiffSide{
		EnvironmentSlug: "prod",
		Keys: []TranslationKey{
			diffTestKey("app", "a"), diffTestKey("app", "c"), diffTestKey("admin", "a"),
		},
		Values: []TranslationValue{
			diffTestValue("app", "c", "en", "5"), diffTestValue("admin", "a", "en", "3"),
			diffTestValue("app", "a", "en", "2"),
		},
	}
	reference, err := ComputeDiff(locales, source, target)
	if err != nil {
		t.Fatalf("ComputeDiff: %v", err)
	}
	// Reverse every input slice; the result must be identical.
	reversed := func(side DiffSide) DiffSide {
		out := DiffSide{EnvironmentSlug: side.EnvironmentSlug}
		for i := len(side.Keys) - 1; i >= 0; i-- {
			out.Keys = append(out.Keys, side.Keys[i])
		}
		for i := len(side.Values) - 1; i >= 0; i-- {
			out.Values = append(out.Values, side.Values[i])
		}
		return out
	}
	shuffled, err := ComputeDiff(locales, reversed(source), reversed(target))
	if err != nil {
		t.Fatalf("ComputeDiff shuffled: %v", err)
	}
	if len(reference.Values) != len(shuffled.Values) || len(reference.Keys) != len(shuffled.Keys) {
		t.Fatalf("shuffled result differs in length: %+v vs %+v", reference, shuffled)
	}
	for i := range reference.Values {
		if reference.Values[i] != shuffled.Values[i] {
			t.Errorf("detail %d differs: %+v vs %+v", i, reference.Values[i], shuffled.Values[i])
		}
	}
	for i := range reference.Keys {
		if reference.Keys[i] != shuffled.Keys[i] {
			t.Errorf("key summary %d differs: %+v vs %+v", i, reference.Keys[i], shuffled.Keys[i])
		}
	}
	if reference.CreatedKeys != shuffled.CreatedKeys || reference.MissingValues != shuffled.MissingValues ||
		reference.UnchangedValues != shuffled.UnchangedValues {
		t.Errorf("shuffled counts differ: %+v vs %+v", reference, shuffled)
	}
	// The emitted order is (namespace, key[, locale]) ascending ASCII.
	for i := 1; i < len(reference.Keys); i++ {
		prev, cur := reference.Keys[i-1], reference.Keys[i]
		if prev.NamespaceSlug > cur.NamespaceSlug ||
			prev.NamespaceSlug == cur.NamespaceSlug && prev.Key >= cur.Key {
			t.Errorf("key summaries not sorted at %d: %+v then %+v", i, prev, cur)
		}
	}
	for i := 1; i < len(reference.Values); i++ {
		prev, cur := reference.Values[i-1], reference.Values[i]
		if prev.NamespaceSlug > cur.NamespaceSlug ||
			prev.NamespaceSlug == cur.NamespaceSlug && prev.Key > cur.Key ||
			prev.NamespaceSlug == cur.NamespaceSlug && prev.Key == cur.Key && prev.Locale >= cur.Locale {
			t.Errorf("value details not sorted at %d: %+v then %+v", i, prev, cur)
		}
	}
}
