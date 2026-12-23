package summary

import (
	"os"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
)

func TestSpecificationRequirementCatalogMatchesSpecification(t *testing.T) {
	contents, err := os.ReadFile("../../../docs/specification.md")
	if err != nil {
		t.Fatalf("read specification: %v", err)
	}
	pattern := regexp.MustCompile(`(?m)^- \*\*([A-Z][A-Z0-9]*-[0-9]{3}) —`)
	matches := pattern.FindAllStringSubmatch(string(contents), -1)
	want := make([]string, 0, len(matches))
	for _, match := range matches {
		want = append(want, match[1])
	}
	sort.Strings(want)
	got := SpecificationRequirements()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("requirement catalog differs from specification\n got: %v\nwant: %v", got, want)
	}

	got[0] = "MUTATED-999"
	fresh := SpecificationRequirements()
	if reflect.DeepEqual(got, fresh) {
		t.Fatal("SpecificationRequirements returned mutable shared storage")
	}
}

func TestValidateRequirementIDs(t *testing.T) {
	if err := ValidateRequirementIDs([]string{"ARC-005", "API-008", "TR-009"}); err != nil {
		t.Fatalf("valid requirement IDs rejected: %v", err)
	}
	for _, test := range []struct {
		name         string
		requirements []string
		wantError    string
	}{
		{name: "duplicate", requirements: []string{"ARC-005", "ARC-005"}, wantError: "duplicate"},
		{name: "unknown", requirements: []string{"XXX-999"}, wantError: "not in docs/specification.md"},
		{name: "task shaped", requirements: []string{"P0-008"}, wantError: "task ID"},
		{name: "malformed", requirements: []string{"arc-005"}, wantError: "not a requirement ID"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := ValidateRequirementIDs(test.requirements)
			if err == nil || !strings.Contains(err.Error(), test.wantError) {
				t.Fatalf("validation error = %v, want text %q", err, test.wantError)
			}
		})
	}
}
