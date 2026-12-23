package summary

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
)

//go:embed requirements-catalog.json
var requirementCatalogJSON []byte

var (
	catalogRequirementPattern    = regexp.MustCompile(`^[A-Z][A-Z0-9]*-[0-9]{3}$`)
	taskShapedRequirementPattern = regexp.MustCompile(`^P[0-9]+-[0-9]{3}$`)
)

type requirementCatalog struct {
	SchemaVersion string   `json:"schemaVersion"`
	Source        string   `json:"source"`
	Requirements  []string `json:"requirements"`
}

var specificationRequirementIDs = loadRequirementCatalog()

func loadRequirementCatalog() map[string]struct{} {
	var catalog requirementCatalog
	if err := json.Unmarshal(requirementCatalogJSON, &catalog); err != nil {
		panic(fmt.Sprintf("decode embedded requirement catalog: %v", err))
	}
	if catalog.SchemaVersion != "i18n.specification-requirements.v1" || catalog.Source != "docs/specification.md" {
		panic("embedded requirement catalog has an invalid identity")
	}
	ids := make(map[string]struct{}, len(catalog.Requirements))
	for _, id := range catalog.Requirements {
		if !catalogRequirementPattern.MatchString(id) || taskShapedRequirementPattern.MatchString(id) {
			panic(fmt.Sprintf("embedded requirement catalog contains invalid ID %q", id))
		}
		if _, duplicate := ids[id]; duplicate {
			panic(fmt.Sprintf("embedded requirement catalog contains duplicate ID %q", id))
		}
		ids[id] = struct{}{}
	}
	if len(ids) == 0 {
		panic("embedded requirement catalog is empty")
	}
	return ids
}

// SpecificationRequirements returns the specification requirement catalog in
// stable lexical order. Task IDs are deliberately not requirement IDs.
func SpecificationRequirements() []string {
	ids := make([]string, 0, len(specificationRequirementIDs))
	for id := range specificationRequirementIDs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// ValidateRequirementIDs rejects malformed, task-shaped, duplicate, and
// unknown requirement IDs. REQ tags contribute evidence; they do not mark a
// requirement complete.
func ValidateRequirementIDs(requirements []string) error {
	seen := make(map[string]struct{}, len(requirements))
	for index, requirement := range requirements {
		if !catalogRequirementPattern.MatchString(requirement) {
			return fmt.Errorf("requirements[%d] = %q is not a requirement ID", index, requirement)
		}
		if taskShapedRequirementPattern.MatchString(requirement) {
			return fmt.Errorf("requirements[%d] = %q is a task ID, not a specification requirement ID", index, requirement)
		}
		if _, duplicate := seen[requirement]; duplicate {
			return fmt.Errorf("duplicate requirement ID %q", requirement)
		}
		if _, known := specificationRequirementIDs[requirement]; !known {
			return fmt.Errorf("requirements[%d] = %q is not in docs/specification.md", index, requirement)
		}
		seen[requirement] = struct{}{}
	}
	return nil
}
