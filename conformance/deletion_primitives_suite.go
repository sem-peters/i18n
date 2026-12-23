package conformance

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"testing"

	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/identity"
)

// DeletionPrimitivesSuite is the executable mapping for `make conformance
// SUITE=deletion_primitives` (implementation plan P1-010, REQ DOM-010,
// OPS-004). It runs the real dual-backend structure-only deletion behavior of
// the internal/domain primitives against the production migrations on every
// selected backend leg.
//
// Per the P1-010 plan text, the suite claims only real dual-backend
// structure-only / virtual-empty behavior: fixture extraction and complete
// current-production-DDL revalidation on both backends before fixture use,
// impact counting for each deletion type, environment re-linking,
// source-language protection, the internal confirmation hook contract, the
// audit-hook contract, and rollback checks. It claims NO translation-aware
// deletion, NO durable audit append, NO held confirmation token / generic
// route / incarnation / ABA artifact, and NO public DELETE activation; the
// pure impact/hook goldens and those structural route/absence checks live in
// `make test` (internal/domain tests).
func DeletionPrimitivesSuite() Suite {
	return Suite{
		Name: "deletion_primitives",
		Cases: []Case{
			{Name: "fixture_extraction_revalidation", Requirements: []string{"DOM-010", "OPS-004"}, Run: deletionFixtureExtractionRevalidation},
			{Name: "fixture_cascade_behavior", Requirements: []string{"DOM-010"}, Run: deletionFixtureCascadeBehavior},
			{Name: "impact_count_application_target", Requirements: []string{"DOM-010"}, Run: deletionImpactApplicationTarget},
			{Name: "impact_count_environment_target", Requirements: []string{"DOM-010"}, Run: deletionImpactEnvironmentTarget},
			{Name: "impact_count_namespace_target", Requirements: []string{"DOM-010"}, Run: deletionImpactNamespaceTarget},
			{Name: "impact_count_language_target", Requirements: []string{"DOM-010"}, Run: deletionImpactLanguageTarget},
			{Name: "impact_count_virtual_empty", Requirements: []string{"DOM-010"}, Run: deletionImpactVirtualEmpty},
			{Name: "source_language_protection", Requirements: []string{"DOM-010"}, Run: deletionSourceLanguageProtection},
			{Name: "environment_relink_primitive", Requirements: []string{"DOM-010", "DOM-006"}, Run: deletionEnvironmentRelinkPrimitive},
			{Name: "language_removal_primitive", Requirements: []string{"DOM-010"}, Run: deletionLanguageRemovalPrimitive},
			{Name: "internal_confirmation_hook_contract", Requirements: []string{"DOM-010"}, Run: deletionInternalConfirmationHookContract},
			{Name: "audit_hook_contract", Requirements: []string{"DOM-010", "OPS-004"}, Run: deletionAuditHookContract},
			{Name: "deletion_mutation_rollback", Requirements: []string{"DOM-010"}, Run: deletionMutationRollback},
			{Name: "cross_application_isolation", Requirements: []string{"DOM-010"}, Run: deletionCrossApplicationIsolation},
			{Name: "no_translation_aware_cascade", Requirements: []string{"DOM-010"}, Run: deletionNoTranslationAwareCascade},
		},
	}
}

// deletionSuiteFixture bundles the domain stores, the impact projector, and
// the real P1-003 user directory for one suite case on one backend leg. The
// impact projector wires the REAL P1-007/P1-008/P1-009 stores into the
// consumer ports, exactly as a later client would.
type deletionSuiteFixture struct {
	applications *domain.ApplicationStore
	environments *domain.EnvironmentStore
	languages    *domain.LanguageStore
	namespaces   *domain.NamespaceStore
	grants       *domain.GrantStore
	memberships  *domain.MembershipStore
	roles        *domain.RoleStore
	users        *identity.UserStore
	impact       *domain.DeletionImpactProjector
}

// newDeletionSuiteFixture applies the production migrations and builds every
// store over the leg database with the leg's manual clock, deterministic ULID
// generator, and the normative language catalog.
func newDeletionSuiteFixture(t *testing.T, ctx *Context) *deletionSuiteFixture {
	t.Helper()
	migrateProduction(t, ctx)
	newID := func() (string, error) { return ctx.ULIDs.NewULIDString() }
	options := []domain.StoreOption{
		domain.WithClock(ctx.Clock.Now),
		domain.WithIDGenerator(newID),
	}
	users := identity.NewUserStore(ctx.DB, ctx.Backend,
		identity.WithUserClock(ctx.Clock.Now),
		identity.WithUserIDGenerator(newID))
	lookup := suiteUserDirectory{store: users}
	applications := domain.NewApplicationStore(ctx.DB, ctx.Backend, options...)
	environments := domain.NewEnvironmentStore(ctx.DB, ctx.Backend, options...)
	languages := domain.NewLanguageStore(ctx.DB, ctx.Backend, loadSuiteCatalog(t), options...)
	namespaces := domain.NewNamespaceStore(ctx.DB, ctx.Backend, options...)
	grants := domain.NewGrantStore(ctx.DB, ctx.Backend, lookup, options...)
	memberships := domain.NewMembershipStore(ctx.DB, ctx.Backend, grants, lookup, options...)
	roles := domain.NewRoleStore(ctx.DB, ctx.Backend, lookup, options...)
	revisionSource := func(ctx context.Context, applicationID string) (int64, error) {
		revisions, err := applications.Revisions(ctx, applicationID)
		if err != nil {
			return 0, err
		}
		return revisions.StructureRevision, nil
	}
	return &deletionSuiteFixture{
		applications: applications,
		environments: environments,
		languages:    languages,
		namespaces:   namespaces,
		grants:       grants,
		memberships:  memberships,
		roles:        roles,
		users:        users,
		impact:       domain.NewDeletionImpactProjector(environments, languages, namespaces, revisionSource),
	}
}

// createApplication creates an application through the domain store.
func (f *deletionSuiteFixture) createApplication(t *testing.T, slug string) domain.Application {
	t.Helper()
	application, err := f.applications.Create(context.Background(), slug, "Suite Application")
	if err != nil {
		t.Fatalf("create application %s: %v", slug, err)
	}
	return application
}

// createUser registers a user through the real P1-003 directory.
func (f *deletionSuiteFixture) createUser(t *testing.T, email string) identity.User {
	t.Helper()
	user, err := f.users.Create(context.Background(), email, "Suite User", dummyPasswordHash)
	if err != nil {
		t.Fatalf("create user %s: %v", email, err)
	}
	return user
}

// structureRevision reads the application's current structure revision.
func (f *deletionSuiteFixture) structureRevision(t *testing.T, applicationID string) int64 {
	t.Helper()
	revisions, err := f.applications.Revisions(context.Background(), applicationID)
	if err != nil {
		t.Fatalf("Revisions: %v", err)
	}
	return revisions.StructureRevision
}

// orderSlugs returns the application's environment slugs in ascending linear
// order through the EnvironmentPort descriptor.
func (f *deletionSuiteFixture) orderSlugs(t *testing.T, applicationID string) []string {
	t.Helper()
	order, err := f.environments.EnvironmentOrder(context.Background(), applicationID)
	if err != nil {
		t.Fatalf("EnvironmentOrder: %v", err)
	}
	var slugs []string
	for _, environment := range order.Environments() {
		slugs = append(slugs, environment.Slug)
	}
	return slugs
}

// buildStructure adds a known structure to the application: three languages
// (en default), two namespaces, and three environments.
func (f *deletionSuiteFixture) buildStructure(t *testing.T, applicationID string) {
	t.Helper()
	background := context.Background()
	for _, locale := range []string{"en", "de", "fr"} {
		if _, err := f.languages.Add(background, applicationID, locale, false); err != nil {
			t.Fatalf("Add language %q: %v", locale, err)
		}
	}
	for _, slug := range []string{"app", "admin"} {
		if _, err := f.namespaces.Add(background, applicationID, slug, "Name "+slug); err != nil {
			t.Fatalf("Add namespace %q: %v", slug, err)
		}
	}
	for _, slug := range []string{"dev", "staging", "prod"} {
		if _, err := f.environments.Create(background, applicationID, slug, "Name "+slug); err != nil {
			t.Fatalf("Create environment %q: %v", slug, err)
		}
	}
}

// deletionFixtureExtractionRevalidation completely revalidates the committed
// harness-only fixture document against a fresh extraction from the CURRENT
// production DDL on both backends before any fixture use, and proves the live
// migrated database of this leg matches the fixture exactly (table and column
// catalog, prohibited-table absence). A drifted or stale fixture fails here.
func deletionFixtureExtractionRevalidation(t *testing.T, ctx *Context) {
	migrateProduction(t, ctx)
	document := LoadDeletionFixtureDocument(t)
	if err := RevalidateDeletionFixtureDocument(document); err != nil {
		t.Fatalf("fixture revalidation against current production DDL: %v", err)
	}

	// The live database of this leg must match the fixture's table and column
	// catalog for this backend exactly.
	schema, ok := document.Backends[ctx.Backend.String()]
	if !ok {
		t.Fatalf("fixture has no extraction for backend %q", ctx.Backend)
	}
	background := context.Background()
	for _, table := range schema.Tables {
		rows, err := ctx.DB.QueryContext(background, "SELECT * FROM "+table.Name+" WHERE 1=0")
		if err != nil {
			t.Errorf("fixture table %q missing on live %s database: %v", table.Name, ctx.Backend, err)
			continue
		}
		columns, err := rows.Columns()
		rows.Close()
		if err != nil {
			t.Errorf("read columns of %q: %v", table.Name, err)
			continue
		}
		var wantColumns []string
		for _, column := range table.Columns {
			wantColumns = append(wantColumns, column.Name)
		}
		if !reflect.DeepEqual(columns, wantColumns) {
			t.Errorf("live table %q columns = %v, want fixture columns %v", table.Name, columns, wantColumns)
		}
	}

	// The prohibited shell tables must not exist on the live database (the
	// P2-006 translation tables of migration 0010 exist but are content
	// tables, not prohibited shells).
	for _, prohibited := range document.ProhibitedTables {
		var count int
		if err := ctx.DB.QueryRowContext(background, "SELECT COUNT(*) FROM "+prohibited).Scan(&count); err == nil {
			t.Errorf("prohibited table %q exists on live %s database with %d rows", prohibited, ctx.Backend, count)
		}
	}
}

// deletionFixtureCascadeBehavior proves on the live backend that the
// production DDL ON DELETE CASCADE claims recorded in the fixture actually
// hold: deleting an application row inside a rolled-back transaction removes
// every child row the fixture records as cascading, and the rollback leaves
// the data intact. This is DDL behavior revalidation, not a deletion
// primitive — no domain deletion orchestration exists in P1-010.
func deletionFixtureCascadeBehavior(t *testing.T, ctx *Context) {
	fixture := newDeletionSuiteFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "cascade-app")
	fixture.buildStructure(t, application.ID)
	user := fixture.createUser(t, "cascade@example.test")
	if _, err := fixture.memberships.DesignateInitialOwner(background, application.ID, user.ID); err != nil {
		t.Fatalf("DesignateInitialOwner: %v", err)
	}
	// P2-002 review (coherence minor 2): seed role rows so the role-table
	// cascade assertions below are non-vacuous — without rows the probe would
	// assert "0 after delete" on tables that were already empty. A role, one
	// bundled grant, and one user assignment exercise all three role tables.
	if _, err := fixture.roles.CreateFromTemplate(background, application.ID, "viewer", "Viewer", domain.RoleTemplateViewer); err != nil {
		t.Fatalf("CreateFromTemplate: %v", err)
	}
	if _, err := fixture.roles.Assign(background, application.ID, user.ID, "viewer"); err != nil {
		t.Fatalf("Assign: %v", err)
	}
	for _, table := range []string{"application_roles", "application_role_grants", "application_role_assignments"} {
		var count int
		if err := ctx.DB.QueryRowContext(background, ctx.Rebind("SELECT COUNT(*) FROM "+table+" WHERE application_id = ?"), application.ID).Scan(&count); err != nil {
			t.Fatalf("count %s before probe: %v", table, err)
		}
		if count == 0 {
			t.Fatalf("table %q has 0 rows before the cascade probe; the role cascade coverage would be vacuous", table)
		}
	}

	// Every child table the fixture records as cascading from applications.
	document := LoadDeletionFixtureDocument(t)
	schema := document.Backends[ctx.Backend.String()]
	var cascadingTables []string
	for _, table := range schema.Tables {
		for _, foreignKey := range table.ForeignKeys {
			if foreignKey.ReferencesTable == "applications" && foreignKey.OnDelete == "CASCADE" {
				cascadingTables = append(cascadingTables, table.Name)
			}
		}
	}
	sort.Strings(cascadingTables)
	if len(cascadingTables) == 0 {
		t.Fatal("fixture records no ON DELETE CASCADE foreign keys to applications")
	}

	// Probe the cascade inside one transaction that is rolled back, so the
	// probe itself never durably deletes anything.
	tx, err := ctx.DB.BeginTx(background, nil)
	if err != nil {
		t.Fatalf("begin cascade probe: %v", err)
	}
	if _, err := tx.ExecContext(background, ctx.Rebind("DELETE FROM applications WHERE id = ?"), application.ID); err != nil {
		t.Fatalf("delete application inside probe: %v", err)
	}
	for _, table := range cascadingTables {
		var count int
		if err := tx.QueryRowContext(background, ctx.Rebind("SELECT COUNT(*) FROM "+table+" WHERE application_id = ?"), application.ID).Scan(&count); err != nil {
			t.Fatalf("count %s inside probe: %v", table, err)
		}
		if count != 0 {
			t.Errorf("table %q has %d rows after application delete inside probe, want 0 (ON DELETE CASCADE)", table, count)
		}
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("roll back cascade probe: %v", err)
	}

	// After the rollback the application and its children are intact, proving
	// the probe was not a durable deletion.
	if _, err := fixture.applications.ByID(background, application.ID); err != nil {
		t.Errorf("application missing after probe rollback: %v", err)
	}
	for _, table := range []string{"environments", "application_languages", "application_namespaces", "application_revisions", "application_memberships", "application_grants", "application_roles", "application_role_grants", "application_role_assignments"} {
		var count int
		if err := ctx.DB.QueryRowContext(background, ctx.Rebind("SELECT COUNT(*) FROM "+table+" WHERE application_id = ?"), application.ID).Scan(&count); err != nil {
			t.Fatalf("count %s after rollback: %v", table, err)
		}
		if count == 0 {
			t.Errorf("table %q has 0 rows after probe rollback, want the pre-probe rows intact", table)
		}
	}
}

// deletionImpactApplicationTarget proves real dual-backend impact counting
// for an application deletion target: the count covers the application plus
// its full current structure, with virtual-empty translation counts.
func deletionImpactApplicationTarget(t *testing.T, ctx *Context) {
	fixture := newDeletionSuiteFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "impact-app-app")
	fixture.buildStructure(t, application.ID)
	wantRevision := fixture.structureRevision(t, application.ID)

	target, err := domain.NewApplicationDeletionTarget(application.ID)
	if err != nil {
		t.Fatalf("NewApplicationDeletionTarget: %v", err)
	}
	impact, err := fixture.impact.Impact(background, target)
	if err != nil {
		t.Fatalf("Impact(application): %v", err)
	}
	want := domain.DeletionImpactCounts{Applications: 1, Environments: 3, Namespaces: 2, Languages: 3}
	if impact.Counts != want {
		t.Errorf("application impact counts = %+v, want %+v", impact.Counts, want)
	}
	if impact.StructureRevision != wantRevision {
		t.Errorf("impact structure revision = %d, want current %d", impact.StructureRevision, wantRevision)
	}

	// An unknown application is an honest error.
	missing, _ := domain.NewApplicationDeletionTarget("01MISSING000000000000000001")
	if _, err := fixture.impact.Impact(background, missing); !errors.Is(err, domain.ErrApplicationNotFound) {
		t.Errorf("unknown application impact error = %v, want ErrApplicationNotFound", err)
	}
}

// deletionImpactEnvironmentTarget proves real dual-backend impact counting
// for an environment deletion target: exactly one environment row, with
// honest missing-target and unknown-application errors.
func deletionImpactEnvironmentTarget(t *testing.T, ctx *Context) {
	fixture := newDeletionSuiteFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "impact-app-env")
	fixture.buildStructure(t, application.ID)

	target, err := domain.NewEnvironmentDeletionTarget(application.ID, "staging")
	if err != nil {
		t.Fatalf("NewEnvironmentDeletionTarget: %v", err)
	}
	impact, err := fixture.impact.Impact(background, target)
	if err != nil {
		t.Fatalf("Impact(environment): %v", err)
	}
	if impact.Counts != (domain.DeletionImpactCounts{Environments: 1}) {
		t.Errorf("environment impact counts = %+v, want one environment row", impact.Counts)
	}

	missing, _ := domain.NewEnvironmentDeletionTarget(application.ID, "missing")
	if _, err := fixture.impact.Impact(background, missing); !errors.Is(err, domain.ErrEnvironmentNotFound) {
		t.Errorf("missing environment impact error = %v, want ErrEnvironmentNotFound", err)
	}
}

// deletionImpactNamespaceTarget proves real dual-backend impact counting for
// a namespace deletion target: exactly one namespace row (the cascade across
// environments is virtual — no per-environment rows exist).
func deletionImpactNamespaceTarget(t *testing.T, ctx *Context) {
	fixture := newDeletionSuiteFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "impact-app-ns")
	fixture.buildStructure(t, application.ID)

	target, err := domain.NewNamespaceDeletionTarget(application.ID, "admin")
	if err != nil {
		t.Fatalf("NewNamespaceDeletionTarget: %v", err)
	}
	impact, err := fixture.impact.Impact(background, target)
	if err != nil {
		t.Fatalf("Impact(namespace): %v", err)
	}
	if impact.Counts != (domain.DeletionImpactCounts{Namespaces: 1}) {
		t.Errorf("namespace impact counts = %+v, want one namespace row", impact.Counts)
	}

	missing, _ := domain.NewNamespaceDeletionTarget(application.ID, "missing")
	if _, err := fixture.impact.Impact(background, missing); !errors.Is(err, domain.ErrNamespaceNotFound) {
		t.Errorf("missing namespace impact error = %v, want ErrNamespaceNotFound", err)
	}
}

// deletionImpactLanguageTarget proves real dual-backend impact counting for a
// language deletion target: exactly one language row for a non-default locale,
// and source-language protection for the default source.
func deletionImpactLanguageTarget(t *testing.T, ctx *Context) {
	fixture := newDeletionSuiteFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "impact-app-lang")
	fixture.buildStructure(t, application.ID)

	target, err := domain.NewLanguageDeletionTarget(application.ID, "de")
	if err != nil {
		t.Fatalf("NewLanguageDeletionTarget: %v", err)
	}
	impact, err := fixture.impact.Impact(background, target)
	if err != nil {
		t.Fatalf("Impact(language de): %v", err)
	}
	if impact.Counts != (domain.DeletionImpactCounts{Languages: 1}) {
		t.Errorf("language impact counts = %+v, want one language row", impact.Counts)
	}

	missing, _ := domain.NewLanguageDeletionTarget(application.ID, "es")
	if _, err := fixture.impact.Impact(background, missing); !errors.Is(err, domain.ErrLanguageNotFound) {
		t.Errorf("missing language impact error = %v, want ErrLanguageNotFound", err)
	}
}

// deletionImpactVirtualEmpty proves the P1-010 impact projector remains
// structure-only on both backends: its translation impact counts (keys,
// present values, missing values) are zero because the projector reads only
// the structure consumer ports and no translation tables — integrated
// translation-aware impact counting belongs to P7-006. The P2-006 translation
// tables (production migration 0010) exist but hold no rows in this
// structure-only fixture.
func deletionImpactVirtualEmpty(t *testing.T, ctx *Context) {
	fixture := newDeletionSuiteFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "impact-app-empty")
	fixture.buildStructure(t, application.ID)

	applicationTarget, err := domain.NewApplicationDeletionTarget(application.ID)
	if err != nil {
		t.Fatalf("application target: %v", err)
	}
	environmentTarget, err := domain.NewEnvironmentDeletionTarget(application.ID, "dev")
	if err != nil {
		t.Fatalf("environment target: %v", err)
	}
	namespaceTarget, err := domain.NewNamespaceDeletionTarget(application.ID, "app")
	if err != nil {
		t.Fatalf("namespace target: %v", err)
	}
	languageTarget, err := domain.NewLanguageDeletionTarget(application.ID, "de")
	if err != nil {
		t.Fatalf("language target: %v", err)
	}
	for _, target := range []domain.DeletionTarget{
		applicationTarget, environmentTarget, namespaceTarget, languageTarget,
	} {
		impact, err := fixture.impact.Impact(background, target)
		if err != nil {
			t.Fatalf("Impact(%s): %v", target.Kind, err)
		}
		if impact.Counts.Keys != 0 || impact.Counts.PresentValues != 0 || impact.Counts.MissingValues != 0 {
			t.Errorf("Impact(%s) translation counts = %+v, want virtual-empty zeros", target.Kind, impact.Counts)
		}
	}

	// The P2-006 translation tables (production migration 0010) exist on the
	// live database but hold no rows in this structure-only fixture.
	for _, table := range []string{"translation_keys", "translation_values", "translation_namespace_revisions"} {
		var count int
		if err := ctx.DB.QueryRowContext(background, "SELECT COUNT(*) FROM "+table).Scan(&count); err != nil {
			t.Errorf("translation table %q missing after migration 0010: %v", table, err)
			continue
		}
		if count != 0 {
			t.Errorf("translation table %q holds %d rows in a structure-only fixture, want 0", table, count)
		}
	}
}

// deletionSourceLanguageProtection proves real dual-backend source-language
// protection (DOM-010): the default source locale cannot be deleted until it
// is reassigned, at both impact-computation time and removal time, and the
// last remaining language is protected by the same rule.
func deletionSourceLanguageProtection(t *testing.T, ctx *Context) {
	fixture := newDeletionSuiteFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "source-protect-app")
	fixture.buildStructure(t, application.ID)

	// The default source is protected at impact-computation time.
	defaultTarget, _ := domain.NewLanguageDeletionTarget(application.ID, "en")
	if _, err := fixture.impact.Impact(background, defaultTarget); !errors.Is(err, domain.ErrSourceLanguageProtected) {
		t.Errorf("default source impact error = %v, want ErrSourceLanguageProtected", err)
	}
	// ... and at removal time through the reusable primitive.
	var remover domain.LanguageRemover = fixture.languages
	if err := remover.Remove(background, application.ID, "en"); !errors.Is(err, domain.ErrSourceLanguageProtected) {
		t.Errorf("default source Remove error = %v, want ErrSourceLanguageProtected", err)
	}

	// Reassigning the default source moves the protection.
	if err := fixture.languages.SetDefaultSource(background, application.ID, "de"); err != nil {
		t.Fatalf("SetDefaultSource(de): %v", err)
	}
	if _, err := fixture.impact.Impact(background, defaultTarget); err != nil {
		t.Errorf("previous default source impact after reassignment = %v, want nil", err)
	}
	newDefaultTarget, _ := domain.NewLanguageDeletionTarget(application.ID, "de")
	if _, err := fixture.impact.Impact(background, newDefaultTarget); !errors.Is(err, domain.ErrSourceLanguageProtected) {
		t.Errorf("new default source impact error = %v, want ErrSourceLanguageProtected", err)
	}

	// The last remaining language is necessarily the default source and is
	// protected by the same rule.
	if err := remover.Remove(background, application.ID, "en"); err != nil {
		t.Fatalf("Remove(en) after reassignment: %v", err)
	}
	if err := remover.Remove(background, application.ID, "fr"); err != nil {
		t.Fatalf("Remove(fr): %v", err)
	}
	lastTarget, _ := domain.NewLanguageDeletionTarget(application.ID, "de")
	if _, err := fixture.impact.Impact(background, lastTarget); !errors.Is(err, domain.ErrSourceLanguageProtected) {
		t.Errorf("last language impact error = %v, want ErrSourceLanguageProtected", err)
	}
	if err := remover.Remove(background, application.ID, "de"); !errors.Is(err, domain.ErrSourceLanguageProtected) {
		t.Errorf("last language Remove error = %v, want ErrSourceLanguageProtected", err)
	}
}

// deletionEnvironmentRelinkPrimitive proves the reusable environment
// re-linking primitive on both backends: removing a middle environment closes
// the linear-order position gap without copying, increments the structure
// revision exactly once, and a missing environment writes nothing.
func deletionEnvironmentRelinkPrimitive(t *testing.T, ctx *Context) {
	fixture := newDeletionSuiteFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "relink-app")
	for _, slug := range []string{"dev", "staging", "prod"} {
		if _, err := fixture.environments.Create(background, application.ID, slug, "Name "+slug); err != nil {
			t.Fatalf("Create(%q): %v", slug, err)
		}
	}
	beforeRevision := fixture.structureRevision(t, application.ID)

	var remover domain.EnvironmentRemover = fixture.environments
	if err := remover.Remove(background, application.ID, "staging"); err != nil {
		t.Fatalf("EnvironmentRemover.Remove: %v", err)
	}
	if got := fixture.orderSlugs(t, application.ID); !reflect.DeepEqual(got, []string{"dev", "prod"}) {
		t.Errorf("order after re-link = %v, want [dev prod]", got)
	}
	if got := fixture.structureRevision(t, application.ID); got != beforeRevision+1 {
		t.Errorf("structure revision after re-link = %d, want %d", got, beforeRevision+1)
	}
	// Predecessor resolution reflects the re-linked order immediately.
	if predecessor, ok, err := fixture.environments.Predecessor(background, application.ID, "prod"); err != nil || !ok || predecessor.Slug != "dev" {
		t.Errorf("Predecessor(prod) after re-link = %+v, %t, %v, want dev, true, nil", predecessor, ok, err)
	}

	if err := remover.Remove(background, application.ID, "staging"); !errors.Is(err, domain.ErrEnvironmentNotFound) {
		t.Errorf("second Remove error = %v, want ErrEnvironmentNotFound", err)
	}
	if got := fixture.structureRevision(t, application.ID); got != beforeRevision+1 {
		t.Errorf("structure revision after failed Remove = %d, want unchanged %d", got, beforeRevision+1)
	}
}

// deletionLanguageRemovalPrimitive proves the reusable language removal
// primitive on both backends: a non-default locale removes cleanly with
// contiguous renumbering and one structure-revision increment.
func deletionLanguageRemovalPrimitive(t *testing.T, ctx *Context) {
	fixture := newDeletionSuiteFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "lang-remove-app")
	fixture.buildStructure(t, application.ID)
	beforeRevision := fixture.structureRevision(t, application.ID)

	var remover domain.LanguageRemover = fixture.languages
	if err := remover.Remove(background, application.ID, "de"); err != nil {
		t.Fatalf("LanguageRemover.Remove(de): %v", err)
	}
	locales, err := fixture.languages.OrderedLocales(background, application.ID)
	if err != nil {
		t.Fatalf("OrderedLocales: %v", err)
	}
	if !reflect.DeepEqual(locales.Locales(), []string{"en", "fr"}) {
		t.Errorf("locales after removal = %v, want [en fr]", locales.Locales())
	}
	if got := fixture.structureRevision(t, application.ID); got != beforeRevision+1 {
		t.Errorf("structure revision after removal = %d, want %d", got, beforeRevision+1)
	}
	if err := remover.Remove(background, application.ID, "de"); !errors.Is(err, domain.ErrLanguageNotFound) {
		t.Errorf("second Remove error = %v, want ErrLanguageNotFound", err)
	}
}

// deletionInternalConfirmationHookContract proves the internal confirmation
// hook contract on both backends: an explicit confirmation of the reviewed
// impact is accepted, an unconfirmed request is rejected, and a request whose
// reviewed impact is for a different target is malformed. No token, route, or
// durable write is involved.
func deletionInternalConfirmationHookContract(t *testing.T, ctx *Context) {
	fixture := newDeletionSuiteFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "confirm-app")
	fixture.buildStructure(t, application.ID)

	target, err := domain.NewEnvironmentDeletionTarget(application.ID, "staging")
	if err != nil {
		t.Fatalf("target: %v", err)
	}
	impact, err := fixture.impact.Impact(background, target)
	if err != nil {
		t.Fatalf("Impact: %v", err)
	}
	hook := domain.RequireExplicitDeletionConfirmation()

	if err := hook.Confirm(background, domain.DeletionConfirmationRequest{Target: target, Impact: impact, Confirmed: false}); !errors.Is(err, domain.ErrDeletionNotConfirmed) {
		t.Errorf("unconfirmed error = %v, want ErrDeletionNotConfirmed", err)
	}
	if err := hook.Confirm(background, domain.DeletionConfirmationRequest{Target: target, Impact: impact, Confirmed: true}); err != nil {
		t.Errorf("confirmed error = %v, want nil", err)
	}
	otherTarget, _ := domain.NewEnvironmentDeletionTarget(application.ID, "prod")
	otherImpact, err := fixture.impact.Impact(background, otherTarget)
	if err != nil {
		t.Fatalf("Impact(other): %v", err)
	}
	mismatched := domain.DeletionConfirmationRequest{Target: target, Impact: otherImpact, Confirmed: true}
	if err := hook.Confirm(background, mismatched); !errors.Is(err, domain.ErrInvalidDescriptor) {
		t.Errorf("mismatched impact target error = %v, want ErrInvalidDescriptor", err)
	}

	// The confirmation hook performs no mutation: the structure is unchanged.
	if got := fixture.orderSlugs(t, application.ID); !reflect.DeepEqual(got, []string{"dev", "staging", "prod"}) {
		t.Errorf("order after confirmation evaluations = %v, want unchanged", got)
	}
}

// deletionAuditHookContract proves the audit-hook contract on both backends:
// well-formed deletion events for each action are recorded through the hook,
// and malformed events are rejected by the contract validation. No durable
// append happens — the audit tables remain empty.
func deletionAuditHookContract(t *testing.T, ctx *Context) {
	fixture := newDeletionSuiteFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "audit-hook-app")
	fixture.buildStructure(t, application.ID)

	target, err := domain.NewNamespaceDeletionTarget(application.ID, "admin")
	if err != nil {
		t.Fatalf("target: %v", err)
	}
	impact, err := fixture.impact.Impact(background, target)
	if err != nil {
		t.Fatalf("Impact: %v", err)
	}

	var recorded []domain.DeletionAuditEvent
	hook := domain.DeletionAuditHookFunc(func(_ context.Context, event domain.DeletionAuditEvent) error {
		if err := event.Validate(); err != nil {
			return err
		}
		recorded = append(recorded, event)
		return nil
	})
	for _, action := range []string{domain.DeletionAuditActionPrepared, domain.DeletionAuditActionApplied, domain.DeletionAuditActionRejected} {
		event := domain.DeletionAuditEvent{
			Action:            action,
			Target:            target,
			Counts:            impact.Counts,
			StructureRevision: impact.StructureRevision,
			ActorID:           "01SUITEUSER0000000000000001",
			RequestID:         "01SUITEREQUEST000000000001",
		}
		if action == domain.DeletionAuditActionRejected {
			event.ReasonCode = domain.DeletionRejectReasonNotConfirmed
		}
		if err := hook.RecordDeletionEvent(background, event); err != nil {
			t.Errorf("RecordDeletionEvent(%q): %v", action, err)
		}
	}
	if len(recorded) != 3 {
		t.Fatalf("recorded %d events, want 3", len(recorded))
	}

	// A malformed event is rejected by the contract validation.
	bad := domain.DeletionAuditEvent{Action: domain.DeletionAuditActionRejected, Target: target, ActorID: "01SUITEUSER0000000000000001"}
	if err := bad.Validate(); !errors.Is(err, domain.ErrInvalidDescriptor) {
		t.Errorf("rejection without reason code error = %v, want ErrInvalidDescriptor", err)
	}

	// No durable append happened: the audit tables remain empty.
	for _, table := range []string{"audit_events", "audit_keys", "audit_checkpoints"} {
		if got := countTable(t, ctx, table); got != 0 {
			t.Errorf("durable audit table %q has %d rows, want 0 (P1-010 defines the contract only)", table, got)
		}
	}
}

// deletionMutationRollback proves the removal primitives roll back atomically
// on both backends: an injected before-commit failure leaves the row and the
// structure revision unchanged.
func deletionMutationRollback(t *testing.T, ctx *Context) {
	fixture := newDeletionSuiteFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "rollback-app")
	fixture.buildStructure(t, application.ID)
	beforeRevision := fixture.structureRevision(t, application.ID)

	hooks := &beforeCommitFailureHooks{err: errors.New("injected before-commit failure")}
	hookedEnvironments := domain.NewEnvironmentStore(ctx.DB, ctx.Backend,
		domain.WithClock(ctx.Clock.Now), domain.WithTxHooks(hooks))
	hookedLanguages := domain.NewLanguageStore(ctx.DB, ctx.Backend, loadSuiteCatalog(t),
		domain.WithClock(ctx.Clock.Now), domain.WithTxHooks(hooks))
	hookedNamespaces := domain.NewNamespaceStore(ctx.DB, ctx.Backend,
		domain.WithClock(ctx.Clock.Now), domain.WithTxHooks(hooks))

	// Environment removal rolls back entirely: the row and order survive.
	if err := hookedEnvironments.Remove(background, application.ID, "staging"); err == nil {
		t.Fatal("environment Remove with injected before-commit failure succeeded, want error")
	}
	if got := fixture.orderSlugs(t, application.ID); !reflect.DeepEqual(got, []string{"dev", "staging", "prod"}) {
		t.Errorf("order after rolled-back Remove = %v, want unchanged", got)
	}
	if got := fixture.structureRevision(t, application.ID); got != beforeRevision {
		t.Errorf("structure revision after rolled-back environment Remove = %d, want unchanged %d", got, beforeRevision)
	}

	// Language removal rolls back entirely.
	if err := hookedLanguages.Remove(background, application.ID, "de"); err == nil {
		t.Fatal("language Remove with injected before-commit failure succeeded, want error")
	}
	locales, err := fixture.languages.OrderedLocales(background, application.ID)
	if err != nil {
		t.Fatalf("OrderedLocales: %v", err)
	}
	if !reflect.DeepEqual(locales.Locales(), []string{"en", "de", "fr"}) {
		t.Errorf("locales after rolled-back Remove = %v, want unchanged", locales.Locales())
	}
	if got := fixture.structureRevision(t, application.ID); got != beforeRevision {
		t.Errorf("structure revision after rolled-back language Remove = %d, want unchanged %d", got, beforeRevision)
	}

	// Namespace removal rolls back entirely (review Spec minor#2): the row
	// survives and the structure revision is unchanged.
	if err := hookedNamespaces.Remove(background, application.ID, "admin"); err == nil {
		t.Fatal("namespace Remove with injected before-commit failure succeeded, want error")
	}
	if _, err := fixture.namespaces.Get(background, application.ID, "admin"); err != nil {
		t.Errorf("namespace admin missing after rolled-back Remove: %v", err)
	}
	if got := fixture.structureRevision(t, application.ID); got != beforeRevision {
		t.Errorf("structure revision after rolled-back namespace Remove = %d, want unchanged %d", got, beforeRevision)
	}
}

// deletionCrossApplicationIsolation proves impact counting and removal are
// application-scoped on both backends: operating on one application never
// affects another's structure or revision.
func deletionCrossApplicationIsolation(t *testing.T, ctx *Context) {
	fixture := newDeletionSuiteFixture(t, ctx)
	background := context.Background()
	first := fixture.createApplication(t, "isolation-first")
	second := fixture.createApplication(t, "isolation-second")
	fixture.buildStructure(t, first.ID)
	fixture.buildStructure(t, second.ID)
	secondRevision := fixture.structureRevision(t, second.ID)

	// Impact counting on the first application reads only its own structure.
	target, _ := domain.NewApplicationDeletionTarget(first.ID)
	impact, err := fixture.impact.Impact(background, target)
	if err != nil {
		t.Fatalf("Impact(first): %v", err)
	}
	if impact.Counts.Environments != 3 || impact.Counts.Namespaces != 2 || impact.Counts.Languages != 3 {
		t.Errorf("first application impact = %+v, want its own structure", impact.Counts)
	}

	// Removing from the first application leaves the second untouched.
	var remover domain.EnvironmentRemover = fixture.environments
	if err := remover.Remove(background, first.ID, "staging"); err != nil {
		t.Fatalf("Remove(first staging): %v", err)
	}
	if got := fixture.orderSlugs(t, first.ID); !reflect.DeepEqual(got, []string{"dev", "prod"}) {
		t.Errorf("first order = %v, want [dev prod]", got)
	}
	if got := fixture.orderSlugs(t, second.ID); !reflect.DeepEqual(got, []string{"dev", "staging", "prod"}) {
		t.Errorf("second order = %v, want untouched", got)
	}
	if got := fixture.structureRevision(t, second.ID); got != secondRevision {
		t.Errorf("second structure revision = %d, want unchanged %d", got, secondRevision)
	}
}

// deletionNoTranslationAwareCascade proves the P1-010 removal primitives
// perform no translation-aware revision ORCHESTRATION on either backend: they
// move only structure rows, and translation-aware cascade orchestration
// (impact counts, confirmation, cross-environment revision effects) belongs to
// P7-006. The P2-006 translation tables (production migration 0010) exist but
// hold no rows in this structure-only fixture; the storage-level ON DELETE
// CASCADE foreign keys themselves are exercised with real translation data in
// the P2-006 translation_semantics suite, not here.
func deletionNoTranslationAwareCascade(t *testing.T, ctx *Context) {
	fixture := newDeletionSuiteFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "no-cascade-app")
	fixture.buildStructure(t, application.ID)

	// Exercise every removal primitive; the fixture holds no translation data,
	// so the primitives move only structure rows.
	var environmentRemover domain.EnvironmentRemover = fixture.environments
	if err := environmentRemover.Remove(background, application.ID, "staging"); err != nil {
		t.Fatalf("Remove environment: %v", err)
	}
	var languageRemover domain.LanguageRemover = fixture.languages
	if err := languageRemover.Remove(background, application.ID, "fr"); err != nil {
		t.Fatalf("Remove language: %v", err)
	}
	var namespaceRemover domain.NamespaceRemover = fixture.namespaces
	if err := namespaceRemover.Remove(background, application.ID, "admin"); err != nil {
		t.Fatalf("Remove namespace: %v", err)
	}

	// The prohibited per-environment shell tables do not exist; the P2-006
	// translation tables exist but hold no rows in this structure-only fixture.
	for _, table := range []string{"environment_languages", "environment_namespaces"} {
		var count int
		if err := ctx.DB.QueryRowContext(background, "SELECT COUNT(*) FROM "+table).Scan(&count); err == nil {
			t.Errorf("prohibited shell table %q exists with %d rows", table, count)
		}
	}
	for _, table := range []string{"translation_keys", "translation_values", "translation_namespace_revisions"} {
		var count int
		if err := ctx.DB.QueryRowContext(background, "SELECT COUNT(*) FROM "+table).Scan(&count); err != nil {
			t.Errorf("translation table %q missing after migration 0010: %v", table, err)
			continue
		}
		if count != 0 {
			t.Errorf("translation table %q holds %d rows in a structure-only fixture, want 0", table, count)
		}
	}
	// Only structure rows remain: two environments, two languages, one
	// namespace.
	if got := countTable(t, ctx, "environments"); got != 2 {
		t.Errorf("environments = %d, want 2 structure rows", got)
	}
	if got := countTable(t, ctx, "application_languages"); got != 2 {
		t.Errorf("application_languages = %d, want 2 structure rows", got)
	}
	if got := countTable(t, ctx, "application_namespaces"); got != 1 {
		t.Errorf("application_namespaces = %d, want 1 structure row", got)
	}
}
