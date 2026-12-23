package domain

import (
	"context"
	"database/sql"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// This file proves the P1-006/P1-007/P1-008/P1-009/P1-010 boundary absences in
// `make test`:
//   - no public application-creation, structure, language, namespace, or
//     environment endpoint exists (P2-013/P2-014 scope),
//   - no full aggregate orchestration exists (P2-013 scope),
//   - no instance-administrator authorization decision exists (P2-001 scope),
//   - the domain package stays identity-agnostic (the user directory is
//     reached only through the declared port).
//
// Each structure table has exactly one owning task file: P1-007 owns
// application_languages (languages.go), P1-008 owns application_namespaces
// (namespaces.go), and P1-009 owns environments (environments.go). The checks
// are structural (package sources and exported API surface) plus one runtime
// check (no implicit structure rows after using the primitives).

// packageSourceFiles returns the non-test Go source files of this package.
func packageSourceFiles(t *testing.T) []string {
	t.Helper()
	directory, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatalf("read package directory: %v", err)
	}
	var files []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		files = append(files, filepath.Join(directory, name))
	}
	if len(files) == 0 {
		t.Fatal("no package source files found")
	}
	return files
}

// TestNoPublicEndpointSurface proves the domain package exposes no public
// endpoint: it imports no HTTP package, and no exported method or function
// has an HTTP handler signature or route-registration name. Public
// application-creation and structure endpoints belong to P2-013/P2-014.
func TestNoPublicEndpointSurface(t *testing.T) {
	t.Parallel()
	for _, file := range packageSourceFiles(t) {
		content, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		if strings.Contains(string(content), `"net/http"`) {
			t.Errorf("%s imports net/http; the domain package must expose no public endpoint", filepath.Base(file))
		}
	}

	for name, value := range map[string]any{
		"ApplicationStore":        &ApplicationStore{},
		"MembershipStore":         &MembershipStore{},
		"GrantStore":              &GrantStore{},
		"NamespaceStore":          &NamespaceStore{},
		"LanguageStore":           &LanguageStore{},
		"EnvironmentStore":        &EnvironmentStore{},
		"RoleStore":               &RoleStore{},
		"StructureProjector":      &StructureProjector{},
		"DeletionImpactProjector": &DeletionImpactProjector{},
	} {
		storeType := reflect.TypeOf(value)
		for index := 0; index < storeType.NumMethod(); index++ {
			method := storeType.Method(index)
			if !method.IsExported() {
				continue
			}
			methodType := method.Type
			for argument := 0; argument < methodType.NumIn(); argument++ {
				argumentType := methodType.In(argument)
				if argumentType == reflect.TypeOf((*http.ResponseWriter)(nil)).Elem() ||
					argumentType == reflect.TypeOf((*http.Request)(nil)) {
					t.Errorf("%s.%s takes an HTTP type; no public endpoint may exist in P1-006/P1-007/P1-008/P1-009/P1-010", name, method.Name)
				}
			}
			switch method.Name {
			case "Routes", "Handler", "ServeHTTP", "RegisterRoutes", "Mount":
				t.Errorf("%s.%s looks like route registration; no public endpoint may exist in P1-006/P1-007/P1-008/P1-009/P1-010", name, method.Name)
			}
		}
	}
}

// TestNoAggregateOrchestration proves P1-006/P1-007/P1-008/P1-009/P1-010 perform no
// full aggregate orchestration (P2-013 scope): the store method sets are
// exactly the primitive operations, and every structure table is referenced
// in SQL only by its owning task file. P1-007 owns application_languages
// (languages.go), P1-008 owns application_namespaces (namespaces.go), and
// P1-009 owns environments (environments.go).
func TestNoAggregateOrchestration(t *testing.T) {
	t.Parallel()

	// Exact exported method sets: any orchestration method added later must
	// deliberately update this allowlist, so silent scope growth fails here.
	wantMethods := map[string][]string{
		"ApplicationStore": {
			"AdvanceRealtimeSequence", "AdvanceStructureRevision", "ByID", "BySlug",
			"Create", "List", "Revisions", "Save", "UpdateDisplayName",
			// P2-014 round-1 MAJOR-4: RevisionsForApplications is a set-based
			// single-table batch READ over application_revisions (this file owns
			// the table). It is a fine-grained read primitive that collapses the
			// cross-application listing's per-application Revisions round-trips;
			// it orchestrates no aggregate and makes no authorization decision.
			"RevisionsForApplications",
		},
		"MembershipStore": {
			"Add", "DesignateInitialOwner", "DesignateInitialOwnerVerified", "Exists", "ListForApplication", "ListForUser", "Remove",
		},
		"GrantStore": {
			"Grant", "Has", "ListEffectiveScopesForUser", "ListForApplication", "ListForUser", "Revoke",
		},
		// P2-002 custom roles and direct grants (AUTH-004): role CRUD, role
		// grants, and user assignments. The effective-scopes union read lives
		// on GrantStore (ListEffectiveScopesForUser); this store owns only the
		// role tables. No authorization decision, no public endpoint.
		"RoleStore": {
			"AddGrant", "Assign", "Create", "CreateFromTemplate", "Delete", "Get",
			"List", "ListAssignmentsForRole", "ListAssignmentsForUser", "ListGrants",
			"RemoveGrant", "Unassign", "UpdateDisplayName",
		},
		"NamespaceStore": {
			"Add", "Get", "ListForApplication", "NamespaceSlugs", "Remove", "UpdateDisplayName",
		},
		"LanguageStore": {
			"Add", "ListForApplication", "OrderedLocales", "Remove", "Reorder", "SetDefaultSource",
			// P2-014 round-1 MAJOR-4: DefaultSourceLocalesForApplications is a
			// set-based single-table batch READ over application_languages (this
			// file owns the table). It collapses the cross-application listing's
			// per-application OrderedLocales round-trips and enforces the same
			// DOM-003 exactly-one-default-source invariant; it orchestrates no
			// aggregate and makes no authorization decision.
			"DefaultSourceLocalesForApplications",
		},
		"EnvironmentStore": {
			"Create", "EnvironmentOrder", "Get", "Insert", "ListForApplication",
			"Predecessor", "Remove", "Reorder", "UpdateDisplayName",
		},
		"DeletionImpactProjector": {
			"Impact",
		},
		// P2-006 translation storage semantics: environment-local key
		// presence, exact values, scoped content revisions, the DOM-013 bulk
		// limit, and the single-environment storage deletion effects later
		// deletion acceptance composes. No cascade orchestration, no
		// authorization decision, no public endpoint.
		"TranslationStore": {
			"BulkUpsert", "CompareAndPutValue", "EnvironmentContentRevision", "DeleteKey",
			"DeleteLocaleValues", "DeleteNamespaceContent", "DeleteValue", "GetKey",
			"GetValue", "ListEnvironmentKeyInputs", "ListKeys", "ListValues",
			"NamespaceContentRevision", "PutKey", "PutValue",
			// P3-001 round-1 MAJOR-1: ListSnapshotKeys/ListSnapshotValues are
			// set-based single-table batch READs over the translation tables
			// (this file owns them). They collapse the export snapshot's
			// per-namespace ListKeys/ListValues loop (2N round trips) into one
			// query per table over the (application_id, environment_slug)
			// prefix — the same collapse P2-014 round-1 MAJOR-4 applied to
			// RevisionsForApplications/DefaultSourceLocalesForApplications.
			// They orchestrate no aggregate and make no authorization decision;
			// their skip-check contract (caller proved scope existence on the
			// same handle) is documented on each method.
			"ListSnapshotKeys", "ListSnapshotValues",
			// P4-006 (DFF-006): ApplyMirrorTx is the staged SET-BASED
			// full-mirror write primitive of the atomic copy apply — chunked
			// multi-row inserts/updates/deletes over the translation tables
			// this file owns, reusing the P3-005 set-based helpers. It writes
			// only the ONE target environment the caller names, orchestrates no
			// aggregate (no cross-environment or cross-application cascade),
			// and makes no authorization decision; its caller contract (the
			// revision-row lock held and the change set computed through the
			// same transaction) is documented on the method.
			"ApplyMirrorTx",
		},
	}
	for name, value := range map[string]any{
		"ApplicationStore":        &ApplicationStore{},
		"MembershipStore":         &MembershipStore{},
		"GrantStore":              &GrantStore{},
		"RoleStore":               &RoleStore{},
		"NamespaceStore":          &NamespaceStore{},
		"LanguageStore":           &LanguageStore{},
		"EnvironmentStore":        &EnvironmentStore{},
		"DeletionImpactProjector": &DeletionImpactProjector{},
		"TranslationStore":        &TranslationStore{},
	} {
		storeType := reflect.TypeOf(value)
		var got []string
		for index := 0; index < storeType.NumMethod(); index++ {
			if method := storeType.Method(index); method.IsExported() {
				got = append(got, method.Name)
			}
		}
		want := wantMethods[name]
		if len(got) != len(want) {
			t.Errorf("%s exported methods = %v, want exactly %v", name, got, want)
			continue
		}
		remaining := append([]string(nil), want...)
		for _, method := range got {
			found := false
			for index, candidate := range remaining {
				if candidate == method {
					remaining = append(remaining[:index], remaining[index+1:]...)
					found = true
					break
				}
			}
			if !found {
				t.Errorf("%s exported method %q is outside the primitive allowlist %v", name, method, want)
			}
		}
	}

	// No production source may run SQL against a structure table except its
	// owning task file: aggregate orchestration across languages, namespaces,
	// and environments belongs to P2-013. Table names are matched in SQL
	// statement context so documentation that names the tables (for example
	// the port declarations) is not flagged.
	//
	// P2-006 adds the translation tables, owned by translations.go. The
	// translation store reaches the structure tables only through the
	// package-level helpers their owning files declare (requireEnvironmentRow,
	// advanceEnvironmentContentRevisionTx, environmentContentRevisionRow in
	// environments.go; requireNamespaceRow in namespaces.go; requireLanguageRow
	// in languages.go), so the structure-table SQL still lives exclusively in
	// the owning files and this ownership map is unchanged for them.
	tableOwners := map[string]string{
		"application_languages":  "languages.go",    // P1-007
		"application_namespaces": "namespaces.go",   // P1-008
		"environments":           "environments.go", // P1-009
		"translation_keys":       "translations.go", // P2-006
		"translation_values":     "translations.go", // P2-006
		// P2-006 per-(environment, namespace) content revisions.
		"translation_namespace_revisions": "translations.go", // P2-006
	}
	for _, file := range packageSourceFiles(t) {
		content, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		lower := strings.ToLower(string(content))
		for table, owner := range tableOwners {
			if filepath.Base(file) == owner {
				continue
			}
			for _, pattern := range []string{
				"from " + table, "into " + table, "update " + table,
				"join " + table, "table " + table, "\"" + table + "\"", "`" + table + "`",
			} {
				if strings.Contains(lower, pattern) {
					t.Errorf("%s runs SQL against table %q (%q); only %q may reference it (aggregate orchestration belongs to P2-013)", filepath.Base(file), table, pattern, owner)
				}
			}
		}
	}
}

// TestNoInstanceAdministratorAuthorization proves the package makes no
// instance-administrator authorization decision (P2-001 scope): no production
// source references the instance-administrator marker or imports the identity
// package, and no exported symbol names an authorization decision.
func TestNoInstanceAdministratorAuthorization(t *testing.T) {
	t.Parallel()
	for _, file := range packageSourceFiles(t) {
		content, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		text := string(content)
		if strings.Contains(text, "internal/identity") {
			t.Errorf("%s imports the identity package; the user directory is reached only through the ExistingUserLookup port", filepath.Base(file))
		}
		if strings.Contains(text, "IsInstanceAdministrator") || strings.Contains(text, "is_instance_administrator") {
			t.Errorf("%s references the instance-administrator marker; enforcement belongs to P2-001", filepath.Base(file))
		}
		fset := token.NewFileSet()
		parsed, err := parser.ParseFile(fset, file, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		for _, declaration := range parsed.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if !ok || !function.Name.IsExported() {
				continue
			}
			name := strings.ToLower(function.Name.Name)
			for _, forbidden := range []string{"authorize", "authorization", "isadmin", "administrator", "checkpermission", "cancreate"} {
				if strings.Contains(name, forbidden) {
					t.Errorf("%s declares exported function %s; P1-006 makes no authorization decision", filepath.Base(file), function.Name.Name)
				}
			}
		}
	}
}

// TestNoImplicitStructureRows is the runtime absence check: using the
// primitives to create an application and designate its initial Owner
// creates zero language, namespace, and environment rows (DOM-003: no
// implicit resources), and the prohibited shell tables do not exist.
func TestNoImplicitStructureRows(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, _, memberships, users, _ := newTestStores(t, handle)
		application := createTestApplication(t, applications, "no-implicit-app")
		user := createTestUser(t, users, "no-implicit@example.test")
		if _, err := memberships.DesignateInitialOwner(ctx, application.ID, user.ID); err != nil {
			t.Fatalf("DesignateInitialOwner: %v", err)
		}

		for _, table := range []string{"application_languages", "application_namespaces", "environments"} {
			if got := countRows(t, handle, table); got != 0 {
				t.Errorf("table %s has %d rows after primitive use, want 0 (no implicit resources)", table, got)
			}
		}
		// The prohibited per-environment shell tables must not exist at all.
		for _, table := range []string{"environment_languages", "environment_namespaces"} {
			var count int
			err := handle.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&count)
			if err == nil {
				t.Errorf("prohibited shell table %q exists", table)
			}
		}
		// Only the expected rows exist: one application, its revision row, one
		// membership, and the Owner's full grant set.
		if got := countRows(t, handle, "applications"); got != 1 {
			t.Errorf("applications = %d, want 1", got)
		}
		if got := countRows(t, handle, "application_revisions"); got != 1 {
			t.Errorf("application_revisions = %d, want 1", got)
		}
		if got := countRows(t, handle, "application_memberships"); got != 1 {
			t.Errorf("application_memberships = %d, want 1 (initial Owner only)", got)
		}
		if got := countRows(t, handle, "application_grants"); got != len(FullApplicationGrantScopes()) {
			t.Errorf("application_grants = %d, want the full set %d", got, len(FullApplicationGrantScopes()))
		}
	})
}

// TestStoreConstructorsRejectNilDependencies pins the constructor contract:
// nil required dependencies are programmer errors and panic at construction
// rather than failing later at runtime.
func TestStoreConstructorsRejectNilDependencies(t *testing.T) {
	t.Parallel()
	lookup := ExistingUserLookupFunc(func(ctx context.Context, id string) (ExistingUser, error) {
		return ExistingUser{ID: id}, nil
	})
	assertPanics := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Errorf("%s did not panic on nil dependency", name)
			}
		}()
		fn()
	}
	assertPanics("NewApplicationStore(nil db)", func() { NewApplicationStore(nil, contract.BackendSQLite) })
	assertPanics("NewApplicationStore(nil rebind)", func() {
		NewApplicationStore(&sqlDBStub{}, nil)
	})
	assertPanics("NewNamespaceStore(nil db)", func() { NewNamespaceStore(nil, contract.BackendSQLite) })
	assertPanics("NewNamespaceStore(nil rebind)", func() {
		NewNamespaceStore(&sqlDBStub{}, nil)
	})
	assertPanics("NewLanguageStore(nil db)", func() {
		NewLanguageStore(nil, contract.BackendSQLite, &LanguageCatalog{})
	})
	assertPanics("NewLanguageStore(nil rebind)", func() {
		NewLanguageStore(&sqlDBStub{}, nil, &LanguageCatalog{})
	})
	assertPanics("NewLanguageStore(nil catalog)", func() {
		NewLanguageStore(&sqlDBStub{}, contract.BackendSQLite, nil)
	})
	assertPanics("NewEnvironmentStore(nil db)", func() { NewEnvironmentStore(nil, contract.BackendSQLite) })
	assertPanics("NewEnvironmentStore(nil rebind)", func() {
		NewEnvironmentStore(&sqlDBStub{}, nil)
	})
	assertPanics("NewStructureProjector(nil environments)", func() {
		NewStructureProjector(nil, stubLanguagePort{}, stubNamespacePort{})
	})
	assertPanics("NewStructureProjector(nil languages)", func() {
		NewStructureProjector(stubEnvironmentPort{}, nil, stubNamespacePort{})
	})
	assertPanics("NewStructureProjector(nil namespaces)", func() {
		NewStructureProjector(stubEnvironmentPort{}, stubLanguagePort{}, nil)
	})
	assertPanics("NewGrantStore(nil users)", func() {
		NewGrantStore(&sqlDBStub{}, contract.BackendSQLite, nil)
	})
	assertPanics("NewMembershipStore(nil grants)", func() {
		NewMembershipStore(&sqlDBStub{}, contract.BackendSQLite, nil, lookup)
	})
	assertPanics("NewMembershipStore(nil users)", func() {
		grants := NewGrantStore(&sqlDBStub{}, contract.BackendSQLite, lookup)
		NewMembershipStore(&sqlDBStub{}, contract.BackendSQLite, grants, nil)
	})
	assertPanics("NewAPIKeyStore(nil db)", func() {
		NewAPIKeyStore(nil, contract.BackendSQLite, apiKeyTestHMACKey)
	})
	assertPanics("NewAPIKeyStore(nil rebind)", func() {
		NewAPIKeyStore(&sqlDBStub{}, nil, apiKeyTestHMACKey)
	})
	assertPanics("NewAPIKeyStore(short HMAC key)", func() {
		NewAPIKeyStore(&sqlDBStub{}, contract.BackendSQLite, make([]byte, MinAPIKeyHMACKeyBytes-1))
	})
}

// sqlDBStub is a minimal DBTX+Beginner stub for constructor tests; it never
// runs a statement.
type sqlDBStub struct{}

func (s *sqlDBStub) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return nil, errors.New("stub")
}
func (s *sqlDBStub) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return nil, errors.New("stub")
}
func (s *sqlDBStub) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return nil
}
func (s *sqlDBStub) BeginTx(ctx context.Context, options *sql.TxOptions) (*sql.Tx, error) {
	return nil, errors.New("stub")
}
