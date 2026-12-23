// Package architecture_test enforces the Phase 0 module boundaries against the
// actual Go import graph rather than against documentation alone.
package architecture_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
)

const modulePath = "github.com/sempeters/i18n"

const (
	storageRoot      = modulePath + "/internal/storage"
	storageContract  = storageRoot + "/contract"
	sqliteAdapter    = storageRoot + "/sqlite"
	postgresAdapter  = storageRoot + "/postgres"
	serverRoot       = modulePath + "/cmd/server"
	testutilRoot     = modulePath + "/internal/testutil"
	benchmarkRoot    = modulePath + "/benchmark"
	translationsRoot = modulePath + "/internal/translations"
	auditRoot        = modulePath + "/internal/audit"
	outboxRoot       = modulePath + "/internal/outbox"
)

type listedError struct {
	Err string
}

type listedPackage struct {
	ImportPath   string
	Imports      []string
	TestImports  []string
	XTestImports []string
	Error        *listedError
	DepsErrors   []listedError
}

type importEdge struct {
	from string
	to   string
}

type importGraph struct {
	packages map[string]listedPackage
	edges    []importEdge
}

func TestImportGraph_ARC_001_ARC_004(t *testing.T) {
	root := repositoryRoot(t)
	packages, output, err := listPackages(root, "./...")
	if err != nil {
		t.Fatalf("go list -e -json ./...: %v\n%s", err, output)
	}
	graph := makeGraph(packages)

	if violations := packageLoadViolations(packages); len(violations) != 0 {
		logAcceptedEdges(t, graph)
		for _, violation := range violations {
			t.Error(violation)
		}
	}

	for _, required := range []string{storageContract, sqliteAdapter, postgresAdapter} {
		if _, ok := graph.packages[required]; !ok {
			logAcceptedEdges(t, graph)
			t.Errorf("required architecture package %s is missing", required)
		}
	}

	violations := prohibitedEdgeViolations(graph)
	for _, required := range []struct {
		from string
		to   string
	}{
		{sqliteAdapter, "modernc.org/sqlite"},
		{postgresAdapter, "github.com/jackc/pgx/v5"},
	} {
		if !graph.hasEdge(required.from, required.to) {
			violations = append(violations, fmt.Sprintf("required adapter edge %s -> %s is missing", required.from, required.to))
		}
	}
	if len(violations) != 0 {
		logAcceptedEdges(t, graph)
		for _, violation := range violations {
			t.Error(violation)
		}
	}

	if cycle := findCycle(graph); len(cycle) != 0 {
		logAcceptedEdges(t, graph)
		t.Errorf("import cycle detected: %s", strings.Join(cycle, " -> "))
	}
}

func TestStorageContractHasNoDriverDependencies_ARC_002_ARC_004(t *testing.T) {
	root := repositoryRoot(t)
	packages, output, err := listPackages(root, "-deps", "./internal/storage/contract")
	if err != nil {
		t.Fatalf("go list -deps for storage contract: %v\n%s", err, output)
	}
	graph := makeGraph(packages)
	var violations []string
	for _, pkg := range packages {
		if pkg.ImportPath == sqliteAdapter || pkg.ImportPath == postgresAdapter || isConcreteDriver(pkg.ImportPath) {
			violations = append(violations, fmt.Sprintf("storage contract transitive dependency %s is prohibited", pkg.ImportPath))
		}
		if pkg.Error != nil {
			violations = append(violations, fmt.Sprintf("storage contract dependency %s: %s", pkg.ImportPath, pkg.Error.Err))
		}
	}
	if len(violations) != 0 {
		logAcceptedEdges(t, graph)
		for _, violation := range violations {
			t.Error(violation)
		}
	}
}

func TestServerCompositionRootHasNoDirectSQLDriverImports_ARC_004(t *testing.T) {
	root := repositoryRoot(t)
	packages, output, err := listPackages(root, "./cmd/server")
	if err != nil {
		t.Fatalf("go list ./cmd/server: %v\n%s", err, output)
	}
	graph := makeGraph(packages)
	var violations []string
	for _, edge := range graph.edges {
		if edge.from == serverRoot && (edge.to == "database/sql" || isConcreteDriver(edge.to)) {
			violations = append(violations, fmt.Sprintf("server composition root directly imports %s", edge.to))
		}
	}
	if len(violations) != 0 {
		logAcceptedEdges(t, graph)
		for _, violation := range violations {
			t.Error(violation)
		}
	}
}

// TestProhibitedEdge_TranslationsLayering pins the internal/translations
// layering rules (round-1 quality-m5) directly, so the ADR-0002 layering
// claims are CI-enforced and self-documenting rather than documentation-only.
func TestProhibitedEdge_TranslationsLayering(t *testing.T) {
	cases := []struct {
		name string
		from string
		to   string
		want string // "" means the edge is allowed
	}{
		// Allowed: the service composes domain/authz/idempotency/canonical and
		// uses database/sql only for transaction demarcation (the same pattern
		// as internal/access and internal/idempotency).
		{name: "domain", from: translationsRoot, to: modulePath + "/internal/domain", want: ""},
		{name: "authz", from: translationsRoot, to: modulePath + "/internal/authz", want: ""},
		{name: "idempotency", from: translationsRoot, to: modulePath + "/internal/idempotency", want: ""},
		{name: "canonical", from: translationsRoot, to: modulePath + "/internal/canonical", want: ""},
		{name: "database/sql tx demarcation", from: translationsRoot, to: "database/sql", want: ""},
		{name: "storage contract", from: translationsRoot, to: storageContract, want: ""},
		// Prohibited: concrete adapters and drivers.
		{name: "sqlite adapter", from: translationsRoot, to: sqliteAdapter, want: "driver and adapter neutral"},
		{name: "postgres adapter", from: translationsRoot, to: postgresAdapter, want: "driver and adapter neutral"},
		{name: "sqlite driver", from: translationsRoot, to: "modernc.org/sqlite", want: "driver and adapter neutral"},
		{name: "postgres driver", from: translationsRoot, to: "github.com/jackc/pgx/v5", want: "driver and adapter neutral"},
		// Prohibited: HTTP / jobs / realtime layers.
		{name: "api layer", from: translationsRoot, to: modulePath + "/internal/api", want: "must not import HTTP"},
		{name: "jobs layer", from: translationsRoot, to: modulePath + "/internal/jobs", want: "must not import HTTP"},
		{name: "realtime layer", from: translationsRoot, to: modulePath + "/internal/realtime", want: "must not import HTTP"},
		// Prohibited: the server root (caught by the pre-existing global
		// cycle-breaking rule, which fires before the translations rule).
		{name: "server root", from: translationsRoot, to: serverRoot, want: "cmd/server"},
		// Prohibited: the reverse audit dependency (audit implements the port).
		{name: "audit reverse dependency", from: translationsRoot, to: auditRoot, want: "never the reverse"},
	}
	for _, c := range cases {
		got := prohibitedEdge(c.from, c.to)
		if c.want == "" {
			if got != "" {
				t.Errorf("%s: prohibitedEdge(%s -> %s) = %q, want allowed", c.name, c.from, c.to, got)
			}
			continue
		}
		if !strings.Contains(got, c.want) {
			t.Errorf("%s: prohibitedEdge(%s -> %s) = %q, want a reason containing %q", c.name, c.from, c.to, got, c.want)
		}
	}
}

// TestProhibitedEdge_OutboxPrimitiveGenericity pins the P4-005 genericity
// rule (ADR-0050) directly against prohibitedEdge, so the claim "no
// copy-planning or environment-replaced policy is embedded in the primitive"
// is CI-enforced structurally rather than documentation-only: the outbox
// primitive may depend only on the standard library and the driver-neutral
// storage contract, never on adapters, drivers, or any feature package.
func TestProhibitedEdge_OutboxPrimitiveGenericity(t *testing.T) {
	cases := []struct {
		name string
		from string
		to   string
		want string // "" means the edge is allowed
	}{
		// Allowed: the primitive composes the driver-neutral contract and
		// uses database/sql only for transaction demarcation (the same
		// pattern as internal/audit's appender and internal/translations).
		{name: "storage contract", from: outboxRoot, to: storageContract, want: ""},
		{name: "database/sql tx demarcation", from: outboxRoot, to: "database/sql", want: ""},
		{name: "stdlib", from: outboxRoot, to: "time", want: ""},
		// Prohibited: concrete adapters and drivers.
		{name: "sqlite adapter", from: outboxRoot, to: sqliteAdapter, want: "driver and adapter neutral"},
		{name: "postgres adapter", from: outboxRoot, to: postgresAdapter, want: "driver and adapter neutral"},
		{name: "sqlite driver", from: outboxRoot, to: "modernc.org/sqlite", want: "driver and adapter neutral"},
		{name: "postgres driver", from: outboxRoot, to: "github.com/jackc/pgx/v5", want: "driver and adapter neutral"},
		// Prohibited: every feature package, present or future — the rule
		// allows only the storage contract inside the module.
		{name: "domain", from: outboxRoot, to: modulePath + "/internal/domain", want: "must not import feature packages"},
		{name: "translations", from: outboxRoot, to: translationsRoot, want: "must not import feature packages"},
		{name: "api layer", from: outboxRoot, to: modulePath + "/internal/api", want: "must not import feature packages"},
		{name: "realtime layer", from: outboxRoot, to: modulePath + "/internal/realtime", want: "must not import feature packages"},
		{name: "jobs layer", from: outboxRoot, to: modulePath + "/internal/jobs", want: "must not import feature packages"},
		{name: "audit", from: outboxRoot, to: auditRoot, want: "must not import feature packages"},
		{name: "storage facade", from: outboxRoot, to: storageRoot, want: "must not import feature packages"},
		{name: "future copy-planning package", from: outboxRoot, to: modulePath + "/internal/copy", want: "must not import feature packages"},
		{name: "future environment-replaced policy package", from: outboxRoot, to: modulePath + "/internal/environments", want: "must not import feature packages"},
		{name: "testutil", from: outboxRoot, to: testutilRoot, want: "must not import feature packages"},
		// Allowed: consumers may import the primitive (the rule restricts
		// only the primitive's own outgoing edges).
		{name: "conformance harness to outbox", from: modulePath + "/conformance", to: outboxRoot, want: ""},
	}
	for _, c := range cases {
		got := prohibitedEdge(c.from, c.to)
		if c.want == "" {
			if got != "" {
				t.Errorf("%s: prohibitedEdge(%s -> %s) = %q, want allowed", c.name, c.from, c.to, got)
			}
			continue
		}
		if !strings.Contains(got, c.want) {
			t.Errorf("%s: prohibitedEdge(%s -> %s) = %q, want a reason containing %q", c.name, c.from, c.to, got, c.want)
		}
	}
}

// TestProhibitedEdge_PublicClientBoundary proves the ADR-0002 public-client
// boundary rule (MAJOR-4, P2-011 round 1). The rule must cover BOTH the CLI
// command root and the api/client package, and must use within() semantics so
// future subpackages cannot escape it. The former rule compared only the
// exact cmd/i18nctl package with == and left api/client -> internal/
// unprohibited; these cases pin the corrected coverage directly against
// prohibitedEdge so a regression fails here rather than needing a manual
// mutation proof.
func TestProhibitedEdge_PublicClientBoundary(t *testing.T) {
	cases := []struct {
		name string
		from string
		to   string
		want string // "" means the edge is allowed
	}{
		// Prohibited: the CLI command root must not import server internals.
		{name: "cli to domain", from: modulePath + "/cmd/i18nctl", to: modulePath + "/internal/domain", want: "public client contracts"},
		{name: "cli to idempotency", from: modulePath + "/cmd/i18nctl", to: modulePath + "/internal/idempotency", want: "public client contracts"},
		{name: "cli to canonical", from: modulePath + "/cmd/i18nctl", to: modulePath + "/internal/canonical", want: "public client contracts"},
		// Prohibited: CLI subpackages are covered by within() (the former ==
		// comparison let them escape).
		{name: "cli subpackage to domain", from: modulePath + "/cmd/i18nctl/sub", to: modulePath + "/internal/domain", want: "public client contracts"},
		// Prohibited: the api/client package must not import server internals
		// (MAJOR-4: previously unprohibited).
		{name: "api/client to domain", from: modulePath + "/api/client", to: modulePath + "/internal/domain", want: "public client contracts"},
		{name: "api/client to idempotency", from: modulePath + "/api/client", to: modulePath + "/internal/idempotency", want: "public client contracts"},
		{name: "api/client to translations", from: modulePath + "/api/client", to: modulePath + "/internal/translations", want: "public client contracts"},
		// Prohibited: api/client subpackages are covered by within() too.
		{name: "api/client subpackage to domain", from: modulePath + "/api/client/gen", to: modulePath + "/internal/domain", want: "public client contracts"},
		// Allowed: the CLI depends on the public client and cobra.
		{name: "cli to api/client", from: modulePath + "/cmd/i18nctl", to: modulePath + "/api/client", want: ""},
		{name: "cli to cobra", from: modulePath + "/cmd/i18nctl", to: "github.com/spf13/cobra", want: ""},
		{name: "cli to stdlib", from: modulePath + "/cmd/i18nctl", to: "net/http", want: ""},
		// Allowed: the public client is standard-library only.
		{name: "api/client to stdlib", from: modulePath + "/api/client", to: "net/http", want: ""},
		{name: "api/client to encoding/json", from: modulePath + "/api/client", to: "encoding/json", want: ""},
		// Allowed: the conformance harness drives the public client against
		// the real server stack (test-only edge, excluded from the graph).
		{name: "conformance to api/client", from: modulePath + "/conformance", to: modulePath + "/api/client", want: ""},
	}
	for _, c := range cases {
		got := prohibitedEdge(c.from, c.to)
		if c.want == "" {
			if got != "" {
				t.Errorf("%s: prohibitedEdge(%s -> %s) = %q, want allowed", c.name, c.from, c.to, got)
			}
			continue
		}
		if !strings.Contains(got, c.want) {
			t.Errorf("%s: prohibitedEdge(%s -> %s) = %q, want a reason containing %q", c.name, c.from, c.to, got, c.want)
		}
	}
}

func packageLoadViolations(packages []listedPackage) []string {
	var violations []string
	for _, pkg := range packages {
		if pkg.Error != nil {
			violations = append(violations, fmt.Sprintf("package %s could not be loaded: %s", pkg.ImportPath, pkg.Error.Err))
		}
		for _, depErr := range pkg.DepsErrors {
			violations = append(violations, fmt.Sprintf("package %s has dependency error: %s", pkg.ImportPath, depErr.Err))
		}
	}
	return violations
}

func prohibitedEdgeViolations(graph importGraph) []string {
	var violations []string
	for _, edge := range graph.edges {
		if reason := prohibitedEdge(edge.from, edge.to); reason != "" {
			violations = append(violations, fmt.Sprintf("prohibited edge %s -> %s: %s", edge.from, edge.to, reason))
		}
	}
	return violations
}

func prohibitedEdge(from, to string) string {
	// Storage contracts and the neutral compatibility API must not select
	// concrete adapters. Selection belongs to conformance/application roots.
	if from == storageRoot && (isConcreteDriver(to) || isAdapter(to)) {
		return "root storage must remain driver and adapter neutral"
	}
	if from == storageContract && (to == storageRoot || isAdapter(to) || isConcreteDriver(to)) {
		return "driver-free storage contracts must not import adapters or drivers"
	}
	if within(from, storageRoot) && isAdapter(to) {
		return "storage packages must not import concrete adapters"
	}
	if from == sqliteAdapter && (to == postgresAdapter || isPostgreSQLDriver(to)) {
		return "SQLite adapter must not depend on PostgreSQL"
	}
	if from == postgresAdapter && (to == sqliteAdapter || isSQLiteDriver(to)) {
		return "PostgreSQL adapter must not depend on SQLite"
	}
	if from == serverRoot && (to == "database/sql" || isConcreteDriver(to)) {
		return "server composition root must delegate driver construction to adapters"
	}
	if to == serverRoot && from != serverRoot {
		return "no package may import cmd/server to break a cycle"
	}

	if within(from, modulePath+"/internal/domain") || within(from, modulePath+"/internal/port") {
		if within(to, storageRoot) || within(to, modulePath+"/internal/api") || within(to, modulePath+"/internal/jobs") ||
			within(to, modulePath+"/internal/realtime") || within(to, modulePath+"/internal/config") ||
			isAdapter(to) || isConcreteDriver(to) || within(to, modulePath+"/benchmark") {
			return "domain and port packages must remain independent of infrastructure"
		}
	}
	// Round-1 quality-m5: enforce the internal/translations layering claims
	// (package doc "Layering (ADR-0002)") in CI rather than by documentation
	// alone. The application service composes domain/authz/idempotency through
	// the driver-neutral contract; it imports no concrete adapter or driver and
	// no HTTP/jobs/realtime layer, and it defines the audit contract port that
	// internal/audit implements one-directionally (never the reverse).
	if within(from, translationsRoot) {
		if isAdapter(to) || isConcreteDriver(to) {
			return "application services must remain driver and adapter neutral"
		}
		if within(to, modulePath+"/internal/api") || within(to, modulePath+"/internal/jobs") ||
			within(to, modulePath+"/internal/realtime") {
			return "application services must not import HTTP, jobs, or realtime layers"
		}
		if within(to, auditRoot) {
			return "translations defines the audit contract port; internal/audit depends on it, never the reverse"
		}
	}
	// P4-005 (ADR-0050): the generic transactional outbox primitive must stay
	// driver and adapter neutral and must not import ANY feature package —
	// the only allowed in-module dependency is the driver-neutral storage
	// contract — so no copy-planning, environment-replaced, or other feature
	// policy can leak into the primitive through an import. Test-file imports
	// are excluded from the graph, so package tests may still use adapters.
	if within(from, outboxRoot) {
		if isAdapter(to) || isConcreteDriver(to) {
			return "the generic outbox primitive must remain driver and adapter neutral"
		}
		if within(to, modulePath+"/internal") && !within(to, storageContract) {
			return "the generic outbox primitive must not import feature packages; only the driver-neutral storage contract is allowed (ADR-0050)"
		}
	}
	if within(from, modulePath+"/internal/api") && (to == "database/sql" || isAdapter(to) || isConcreteDriver(to)) {
		return "API handlers must not import SQL drivers or concrete storage adapters"
	}
	if (within(from, modulePath+"/internal/jobs") || within(from, modulePath+"/internal/realtime")) &&
		(within(to, modulePath+"/internal/api") || isAdapter(to) || isConcreteDriver(to)) {
		return "jobs and realtime must use ports rather than API or concrete adapters"
	}
	// MAJOR-4 (P2-011 round 1): the public-client boundary covers BOTH the
	// CLI command root and the api/client package, and uses within() so future
	// subpackages (cmd/i18nctl/..., api/client/...) cannot escape the rule.
	// The former == comparison covered only the exact cmd/i18nctl package and
	// left api/client -> internal/ unprohibited.
	if (within(from, modulePath+"/cmd/i18nctl") || within(from, modulePath+"/api/client")) &&
		strings.HasPrefix(to, modulePath+"/internal/") {
		return "the CLI and the public client must use public client contracts, not server internals"
	}
	if within(from, modulePath+"/internal/testutil") && (isAdapter(to) || isConcreteDriver(to)) {
		return "test doubles must not import production adapters"
	}
	if reason := prohibitedHarnessDependencyEdge(from, to); reason != "" {
		return reason
	}
	if within(from, modulePath+"/benchmark") && (within(to, modulePath+"/internal/api") || to == modulePath+"/cmd/i18nctl" || to == serverRoot) {
		return "benchmarks must not obtain behavior from production handlers or the CLI"
	}
	return ""
}

// approvedHarnessRoots are the only module roots exempt from the production
// testutil/benchmark dependency prohibition. Every other module root is denied
// by default so a newly added production package cannot silently inherit an
// exemption. Test-only imports are excluded later by makeGraph.
var approvedHarnessRoots = []string{
	benchmarkRoot,
	modulePath + "/cmd/backendsmoke",
	modulePath + "/cmd/benchmark",
	modulePath + "/cmd/benchmarkreport",
	modulePath + "/cmd/conformance",
	modulePath + "/conformance",
	testutilRoot,
	modulePath + "/tests/architecture",
	modulePath + "/tests/harness",
}

func prohibitedHarnessDependencyEdge(from, to string) string {
	if !within(from, modulePath) || isApprovedHarnessRoot(from) {
		return ""
	}
	if within(to, testutilRoot) || within(to, benchmarkRoot) {
		return "production packages must not import benchmark or testutil packages"
	}
	return ""
}

func isApprovedHarnessRoot(path string) bool {
	for _, root := range approvedHarnessRoots {
		if within(path, root) {
			return true
		}
	}
	return false
}

func findCycle(graph importGraph) []string {
	const (
		unvisited = iota
		visiting
		visited
	)
	state := make(map[string]int)
	stack := make([]string, 0)
	positions := make(map[string]int)
	var visit func(string) []string
	visit = func(node string) []string {
		state[node] = visiting
		positions[node] = len(stack)
		stack = append(stack, node)
		for _, edge := range graph.edges {
			if edge.from != node {
				continue
			}
			next := edge.to
			if _, ok := graph.packages[next]; !ok {
				continue
			}
			switch state[next] {
			case unvisited:
				if cycle := visit(next); len(cycle) != 0 {
					return cycle
				}
			case visiting:
				start := positions[next]
				cycle := append([]string(nil), stack[start:]...)
				return append(cycle, next)
			}
		}
		stack = stack[:len(stack)-1]
		delete(positions, node)
		state[node] = visited
		return nil
	}

	nodes := make([]string, 0, len(graph.packages))
	for node := range graph.packages {
		if strings.HasPrefix(node, modulePath) {
			nodes = append(nodes, node)
		}
	}
	sort.Strings(nodes)
	for _, node := range nodes {
		if state[node] == unvisited {
			if cycle := visit(node); len(cycle) != 0 {
				return cycle
			}
		}
	}
	return nil
}

func makeGraph(packages []listedPackage) importGraph {
	graph := importGraph{packages: make(map[string]listedPackage, len(packages))}
	seen := make(map[importEdge]bool)
	for _, pkg := range packages {
		graph.packages[pkg.ImportPath] = pkg
		// go list separates test-only imports into TestImports and XTestImports.
		// Only Imports belongs to the production graph; test files may use the
		// explicitly approved harness packages without creating a false positive.
		for _, imported := range pkg.Imports {
			edge := importEdge{from: pkg.ImportPath, to: imported}
			if !seen[edge] {
				seen[edge] = true
				graph.edges = append(graph.edges, edge)
			}
		}
	}
	sort.Slice(graph.edges, func(i, j int) bool {
		if graph.edges[i].from == graph.edges[j].from {
			return graph.edges[i].to < graph.edges[j].to
		}
		return graph.edges[i].from < graph.edges[j].from
	})
	return graph
}

func (g importGraph) hasEdge(from, to string) bool {
	for _, edge := range g.edges {
		if edge.from == from && edge.to == to {
			return true
		}
	}
	return false
}

func logAcceptedEdges(t *testing.T, graph importGraph) {
	t.Helper()
	for _, edge := range graph.edges {
		if !strings.HasPrefix(edge.from, modulePath) || !strings.HasPrefix(edge.to, modulePath) {
			continue
		}
		if prohibitedEdge(edge.from, edge.to) == "" {
			t.Logf("accepted edge: %s -> %s", edge.from, edge.to)
		}
	}
}

func listPackages(root string, args ...string) ([]listedPackage, string, error) {
	commandArgs := append([]string{"list", "-e", "-json"}, args...)
	command := exec.Command("go", commandArgs...)
	command.Dir = root
	var stderr bytes.Buffer
	command.Stderr = &stderr
	output, err := command.Output()
	combined := append(append([]byte(nil), output...), stderr.Bytes()...)
	if err != nil {
		return nil, string(combined), err
	}
	decoder := json.NewDecoder(bytes.NewReader(output))
	var packages []listedPackage
	for {
		var pkg listedPackage
		decodeErr := decoder.Decode(&pkg)
		if decodeErr == io.EOF {
			break
		}
		if decodeErr != nil {
			return nil, string(combined), fmt.Errorf("decode go list output: %w", decodeErr)
		}
		packages = append(packages, pkg)
	}
	return packages, string(combined), nil
}

func repositoryRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate architecture test source")
	}
	directory := filepath.Dir(file)
	for {
		if info, err := os.Stat(filepath.Join(directory, "go.mod")); err == nil && !info.IsDir() {
			return directory
		}
		parent := filepath.Dir(directory)
		if parent == directory {
			t.Fatalf("could not locate repository go.mod from %s", filepath.Dir(file))
		}
		directory = parent
	}
}

func within(path, root string) bool {
	return path == root || strings.HasPrefix(path, root+"/")
}

func isAdapter(path string) bool {
	return path == sqliteAdapter || path == postgresAdapter
}

func isConcreteDriver(path string) bool {
	return isSQLiteDriver(path) || isPostgreSQLDriver(path)
}

func isSQLiteDriver(path string) bool {
	return within(path, "modernc.org/sqlite")
}

func isPostgreSQLDriver(path string) bool {
	return within(path, "github.com/jackc/pgx/v5")
}
