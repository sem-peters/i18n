// Package memory collects and evaluates combined application and database
// cgroup v2 memory.current measurements. It publishes raw component and total
// samples and fails closed when evidence is synthetic, incomplete, or invalid.
package memory

import (
	"fmt"
	"path/filepath"
	"strings"
	"unicode"
)

const (
	// ComponentApplication and ComponentDatabase are the required named
	// boundaries for combined memory evidence.
	ComponentApplication = "application"
	ComponentDatabase    = "database"
)

// Boundary names one service cgroup. CgroupPath is the absolute, cleaned
// directory containing that cgroup's memory.current file; it is not the path to
// the file itself. memory.current includes descendants, so nested boundaries
// are rejected to prevent double counting.
type Boundary struct {
	Component  string `json:"component"`
	CgroupPath string `json:"cgroup_path"`
}

// NewBoundary validates and lexically cleans one named cgroup boundary.
func NewBoundary(component, cgroupPath string) (Boundary, error) {
	var boundary Boundary
	if err := validateComponentName(component); err != nil {
		return boundary, err
	}
	if cgroupPath == "" {
		return boundary, fmt.Errorf("memory: cgroup path for %q is empty", component)
	}
	if strings.IndexByte(cgroupPath, 0) >= 0 {
		return boundary, fmt.Errorf("memory: cgroup path for %q contains NUL", component)
	}
	if !filepath.IsAbs(cgroupPath) {
		return boundary, fmt.Errorf("memory: cgroup path %q for %q is not absolute", cgroupPath, component)
	}
	cleaned := filepath.Clean(cgroupPath)
	if cleaned == string(filepath.Separator) {
		return boundary, fmt.Errorf("memory: filesystem root is not a service-specific cgroup boundary")
	}
	return Boundary{Component: component, CgroupPath: cleaned}, nil
}

// ApplicationDatabaseBoundaries constructs the two explicit, disjoint
// boundaries required for combined application+database measurements.
func ApplicationDatabaseBoundaries(applicationPath, databasePath string) ([]Boundary, error) {
	application, err := NewBoundary(ComponentApplication, applicationPath)
	if err != nil {
		return nil, err
	}
	database, err := NewBoundary(ComponentDatabase, databasePath)
	if err != nil {
		return nil, err
	}
	boundaries := []Boundary{application, database}
	if err := validateApplicationDatabaseBoundaries(boundaries); err != nil {
		return nil, err
	}
	return boundaries, nil
}

// ValidateBoundaries rejects invalid names and paths, duplicate components or
// paths, and ancestor/descendant cgroup boundaries. The check is path-component
// aware: siblings such as /cgroup/app and /cgroup/app2 are not nested.
func ValidateBoundaries(boundaries []Boundary) error {
	if len(boundaries) == 0 {
		return fmt.Errorf("memory: at least one cgroup boundary is required")
	}
	cleaned := make([]Boundary, len(boundaries))
	for i, boundary := range boundaries {
		normalized, err := NewBoundary(boundary.Component, boundary.CgroupPath)
		if err != nil {
			return fmt.Errorf("memory: boundary %d: %w", i, err)
		}
		if normalized != boundary {
			return fmt.Errorf("memory: boundary %d path %q is not lexically clean", i, boundary.CgroupPath)
		}
		cleaned[i] = normalized
	}
	for i := range cleaned {
		for j := i + 1; j < len(cleaned); j++ {
			a, b := cleaned[i], cleaned[j]
			if a.Component == b.Component {
				return fmt.Errorf("memory: duplicate component name %q", a.Component)
			}
			if a.CgroupPath == b.CgroupPath {
				return fmt.Errorf("memory: components %q and %q use duplicate cgroup path %q", a.Component, b.Component, a.CgroupPath)
			}
			if pathWithin(a.CgroupPath, b.CgroupPath) || pathWithin(b.CgroupPath, a.CgroupPath) {
				return fmt.Errorf("memory: nested cgroup boundaries %q (%s) and %q (%s) would double count descendants", a.Component, a.CgroupPath, b.Component, b.CgroupPath)
			}
		}
	}
	return nil
}

func validateApplicationDatabaseBoundaries(boundaries []Boundary) error {
	if err := ValidateBoundaries(boundaries); err != nil {
		return err
	}
	if len(boundaries) != 2 {
		return fmt.Errorf("memory: exactly application and database boundaries are required, got %d", len(boundaries))
	}
	var application, database bool
	for _, boundary := range boundaries {
		switch boundary.Component {
		case ComponentApplication:
			application = true
		case ComponentDatabase:
			database = true
		default:
			return fmt.Errorf("memory: unexpected component %q; application and database are required", boundary.Component)
		}
	}
	if !application || !database {
		return fmt.Errorf("memory: exactly one application and one database boundary are required")
	}
	return nil
}

func validateComponentName(component string) error {
	if component == "" {
		return fmt.Errorf("memory: component name is empty")
	}
	if strings.TrimSpace(component) != component {
		return fmt.Errorf("memory: component name %q has leading or trailing whitespace", component)
	}
	for _, r := range component {
		if unicode.IsControl(r) {
			return fmt.Errorf("memory: component name %q contains a control character", component)
		}
	}
	return nil
}

func pathWithin(parent, child string) bool {
	relative, err := filepath.Rel(parent, child)
	if err != nil || filepath.IsAbs(relative) {
		return false
	}
	if relative == "." {
		return true
	}
	return relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func cloneBoundaries(boundaries []Boundary) []Boundary {
	return append([]Boundary(nil), boundaries...)
}
