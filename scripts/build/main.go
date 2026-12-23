package main

import (
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
)

//go:embed release-matrix.json
var releaseMatrixJSON []byte

type supportPolicy struct {
	Support string `json:"support"`
	Release bool   `json:"release"`
}

type targetGroup struct {
	Support string   `json:"support"`
	Targets []string `json:"targets"`
}

type releaseMatrix struct {
	SchemaVersion   int           `json:"schemaVersion"`
	Module          string        `json:"module"`
	UnlistedTargets supportPolicy `json:"unlistedTargets"`
	Publication     string        `json:"publication"`
	Server          struct {
		Binaries   targetGroup `json:"binaries"`
		Containers targetGroup `json:"containers"`
	} `json:"server"`
	CLI struct {
		Binaries targetGroup `json:"binaries"`
	} `json:"cli"`
}

func main() {
	check := flag.Bool("check", false, "validate the embedded release matrix")
	list := flag.String("list", "", "list targets: server, cli, or containers")
	flag.Parse()

	if flag.NArg() != 0 || (*check && *list != "") || (!*check && *list == "") {
		flag.Usage()
		os.Exit(2)
	}
	matrix, err := parseReleaseMatrix(releaseMatrixJSON)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid release matrix: %v\n", err)
		os.Exit(1)
	}
	if *check {
		fmt.Printf(
			"release matrix: valid (%d server binaries, %d containers, %d CLI binaries); unlisted targets: %s\n",
			len(matrix.Server.Binaries.Targets),
			len(matrix.Server.Containers.Targets),
			len(matrix.CLI.Binaries.Targets),
			matrix.UnlistedTargets.Support,
		)
		return
	}
	targets, err := matrix.targets(*list)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	for _, target := range targets {
		fmt.Println(target)
	}
}

func parseReleaseMatrix(data []byte) (releaseMatrix, error) {
	var matrix releaseMatrix
	if err := json.Unmarshal(data, &matrix); err != nil {
		return releaseMatrix{}, err
	}
	if err := matrix.validate(); err != nil {
		return releaseMatrix{}, err
	}
	return matrix, nil
}

func (matrix releaseMatrix) validate() error {
	if matrix.SchemaVersion != 1 {
		return fmt.Errorf("schemaVersion = %d, want 1", matrix.SchemaVersion)
	}
	if matrix.Module != "github.com/sempeters/i18n" {
		return fmt.Errorf("module = %q, want github.com/sempeters/i18n", matrix.Module)
	}
	if matrix.UnlistedTargets.Support != "unsupported" || matrix.UnlistedTargets.Release {
		return fmt.Errorf("unlistedTargets must be labeled unsupported with release=false")
	}
	if !strings.Contains(matrix.Publication, "prohibited until the Phase 9 exit gate passes") {
		return fmt.Errorf("publication policy must prohibit publication before the Phase 9 exit gate")
	}
	for _, targetSet := range []struct {
		name  string
		group targetGroup
	}{
		{name: "server binaries", group: matrix.Server.Binaries},
		{name: "server containers", group: matrix.Server.Containers},
		{name: "CLI binaries", group: matrix.CLI.Binaries},
	} {
		if targetSet.group.Support != "supported" {
			return fmt.Errorf("%s support = %q, want supported", targetSet.name, targetSet.group.Support)
		}
		if err := validateTargets(targetSet.name, targetSet.group.Targets); err != nil {
			return err
		}
	}
	return nil
}

func validateTargets(name string, targets []string) error {
	if len(targets) == 0 {
		return fmt.Errorf("%s must not be empty", name)
	}
	seen := make(map[string]struct{}, len(targets))
	for _, target := range targets {
		parts := strings.Split(target, "/")
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return fmt.Errorf("%s contains invalid target %q; want GOOS/GOARCH", name, target)
		}
		if _, duplicate := seen[target]; duplicate {
			return fmt.Errorf("%s contains duplicate target %q", name, target)
		}
		seen[target] = struct{}{}
	}
	return nil
}

func (matrix releaseMatrix) targets(kind string) ([]string, error) {
	switch kind {
	case "server":
		return matrix.Server.Binaries.Targets, nil
	case "cli":
		return matrix.CLI.Binaries.Targets, nil
	case "containers":
		return matrix.Server.Containers.Targets, nil
	default:
		return nil, fmt.Errorf("unknown target kind %q; want server, cli, or containers", kind)
	}
}
