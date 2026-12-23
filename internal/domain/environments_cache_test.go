package domain

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// This file covers the P1-009 review-round-1 F2 projector changes in
// `make test`: the internal skip-check read paths (one existence check per
// integrated projection instead of three) and the optional revision-keyed
// descriptor cache (WithStructureRevisionSource), including cache hits,
// invalidation on structure-revision changes, display-name freshness (the
// order descriptor is never cached because display names do not move the
// revision), retry on revision churn, honest error propagation, and
// concurrent-use safety.

// skipCheckCountingLanguages wraps a real LanguageStore and counts which
// read path the projector used: the public port method (with its existence
// check) or the internal skip-check variant.
type skipCheckCountingLanguages struct {
	inner       *LanguageStore
	publicCalls int
	skipCalls   int
}

func (p *skipCheckCountingLanguages) OrderedLocales(ctx context.Context, applicationID string) (OrderedLocales, error) {
	p.publicCalls++
	return p.inner.OrderedLocales(ctx, applicationID)
}

func (p *skipCheckCountingLanguages) orderedLocalesForExistingApplication(ctx context.Context, applicationID string) (OrderedLocales, error) {
	p.skipCalls++
	return p.inner.orderedLocalesForExistingApplication(ctx, applicationID)
}

// skipCheckCountingNamespaces is the NamespacePort-side twin.
type skipCheckCountingNamespaces struct {
	inner       *NamespaceStore
	publicCalls int
	skipCalls   int
}

func (p *skipCheckCountingNamespaces) NamespaceSlugs(ctx context.Context, applicationID string) (NamespaceSlugs, error) {
	p.publicCalls++
	return p.inner.NamespaceSlugs(ctx, applicationID)
}

func (p *skipCheckCountingNamespaces) namespaceSlugsForExistingApplication(ctx context.Context, applicationID string) (NamespaceSlugs, error) {
	p.skipCalls++
	return p.inner.namespaceSlugsForExistingApplication(ctx, applicationID)
}

// revisionSourceAdapter adapts ApplicationStore.Revisions to a
// StructureRevisionSource, exactly as the composition root would.
func revisionSourceAdapter(applications *ApplicationStore) StructureRevisionSource {
	return func(ctx context.Context, applicationID string) (int64, error) {
		revisions, err := applications.Revisions(ctx, applicationID)
		if err != nil {
			return 0, err
		}
		return revisions.StructureRevision, nil
	}
}

// TestEnvironmentProjectorSkipCheckReadPaths proves on both backends that an
// integrated projection uses the stores' internal skip-check read paths for
// the two application-set descriptors (P1-009 review round 1, F2): the
// environment-order read performs the single load-bearing existence check,
// and the language/namespace reads skip their redundant ones. Foreign port
// implementations without the internal paths fall back to the public methods.
func TestEnvironmentProjectorSkipCheckReadPaths(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newEnvironmentFixture(t, handle)
		application := fixture.createApplication(t, "skip-check-app")
		if _, err := fixture.languages.Add(ctx, application.ID, "en", false); err != nil {
			t.Fatalf("Add en: %v", err)
		}
		if _, err := fixture.namespaces.Add(ctx, application.ID, "app", "App"); err != nil {
			t.Fatalf("Add app: %v", err)
		}
		if _, err := fixture.environments.Create(ctx, application.ID, "dev", "Development"); err != nil {
			t.Fatalf("Create dev: %v", err)
		}

		languages := &skipCheckCountingLanguages{inner: fixture.languages}
		namespaces := &skipCheckCountingNamespaces{inner: fixture.namespaces}
		projector := NewStructureProjector(fixture.environments, languages, namespaces)
		if _, err := projector.Project(ctx, application.ID, "dev", emptyKeyInputs(t)); err != nil {
			t.Fatalf("Project: %v", err)
		}
		if languages.publicCalls != 0 || languages.skipCalls != 1 {
			t.Errorf("language reads: public=%d skip=%d, want public=0 skip=1 (redundant existence check skipped)", languages.publicCalls, languages.skipCalls)
		}
		if namespaces.publicCalls != 0 || namespaces.skipCalls != 1 {
			t.Errorf("namespace reads: public=%d skip=%d, want public=0 skip=1 (redundant existence check skipped)", namespaces.publicCalls, namespaces.skipCalls)
		}

		// A foreign port implementation without the internal paths falls back
		// to the public methods and still projects correctly.
		fallback := NewStructureProjector(fixture.environments, stubLanguagePort{locales: mustOrderedLocales(t, []string{"en"}, "en")}, stubNamespacePort{slugs: mustNamespaceSlugs(t, []string{"app"})})
		projection, err := fallback.Project(ctx, application.ID, "dev", emptyKeyInputs(t))
		if err != nil {
			t.Fatalf("Project with stub ports: %v", err)
		}
		if got := projection.Locales.Locales(); len(got) != 1 || got[0] != "en" {
			t.Errorf("fallback projection locales = %v, want [en]", got)
		}
	})
}

// mustOrderedLocales builds an OrderedLocales descriptor or fails the test.
func mustOrderedLocales(t testingTB, locales []string, defaultSource string) OrderedLocales {
	t.Helper()
	descriptor, err := NewOrderedLocales(locales, defaultSource)
	if err != nil {
		t.Fatalf("NewOrderedLocales: %v", err)
	}
	return descriptor
}

// mustNamespaceSlugs builds a NamespaceSlugs descriptor or fails the test.
func mustNamespaceSlugs(t testingTB, slugs []string) NamespaceSlugs {
	t.Helper()
	descriptor, err := NewNamespaceSlugs(slugs)
	if err != nil {
		t.Fatalf("NewNamespaceSlugs: %v", err)
	}
	return descriptor
}

// TestEnvironmentProjectorCacheHitAndInvalidation proves on both backends
// that the optional revision-keyed cache (P1-009 review round 1, F2) serves
// unchanged application descriptors without re-reading them, re-reads them
// when the structure revision moves, and never serves a stale environment
// display name (the order descriptor is never cached because display names
// do not move the revision).
func TestEnvironmentProjectorCacheHitAndInvalidation(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newEnvironmentFixture(t, handle)
		application := fixture.createApplication(t, "cache-app")
		if _, err := fixture.languages.Add(ctx, application.ID, "en", false); err != nil {
			t.Fatalf("Add en: %v", err)
		}
		if _, err := fixture.namespaces.Add(ctx, application.ID, "app", "App"); err != nil {
			t.Fatalf("Add app: %v", err)
		}
		if _, err := fixture.environments.Create(ctx, application.ID, "dev", "Development"); err != nil {
			t.Fatalf("Create dev: %v", err)
		}

		languages := &skipCheckCountingLanguages{inner: fixture.languages}
		namespaces := &skipCheckCountingNamespaces{inner: fixture.namespaces}
		projector := NewStructureProjector(fixture.environments, languages, namespaces,
			WithStructureRevisionSource(revisionSourceAdapter(fixture.applications)))
		keys := emptyKeyInputs(t)

		// First projection: cache miss — both sets are read once.
		first, err := projector.Project(ctx, application.ID, "dev", keys)
		if err != nil {
			t.Fatalf("first Project: %v", err)
		}
		if languages.skipCalls != 1 || namespaces.skipCalls != 1 {
			t.Fatalf("after miss: language skip=%d namespace skip=%d, want 1/1", languages.skipCalls, namespaces.skipCalls)
		}
		if got := first.Namespaces.Slugs(); len(got) != 1 || got[0] != "app" {
			t.Fatalf("first projection namespaces = %v, want [app]", got)
		}

		// Second projection at the same revision: cache hit — no set reads.
		second, err := projector.Project(ctx, application.ID, "dev", keys)
		if err != nil {
			t.Fatalf("second Project: %v", err)
		}
		if languages.skipCalls != 1 || namespaces.skipCalls != 1 {
			t.Errorf("after hit: language skip=%d namespace skip=%d, want unchanged 1/1 (cache served the sets)", languages.skipCalls, namespaces.skipCalls)
		}
		if second.Namespaces.Len() != 1 {
			t.Errorf("second projection namespaces = %v, want [app]", second.Namespaces.Slugs())
		}

		// A namespace addition moves the structure revision: the next
		// projection must re-read the sets and see the new namespace.
		if _, err := fixture.namespaces.Add(ctx, application.ID, "billing", "Billing"); err != nil {
			t.Fatalf("Add billing: %v", err)
		}
		third, err := projector.Project(ctx, application.ID, "dev", keys)
		if err != nil {
			t.Fatalf("third Project: %v", err)
		}
		if namespaces.skipCalls != 2 {
			t.Errorf("after revision change: namespace skip=%d, want 2 (cache invalidated by the revision)", namespaces.skipCalls)
		}
		if got := third.Namespaces.Slugs(); len(got) != 2 || got[0] != "app" || got[1] != "billing" {
			t.Errorf("third projection namespaces = %v, want [app billing] (fresh after invalidation)", got)
		}

		// A display-name change does NOT move the structure revision: the
		// sets stay cached, but the order descriptor is read fresh, so the
		// projection shows the new display name immediately. This is the
		// soundness case for never caching the order descriptor.
		if _, err := fixture.environments.UpdateDisplayName(ctx, application.ID, "dev", "Renamed Development"); err != nil {
			t.Fatalf("UpdateDisplayName: %v", err)
		}
		fourth, err := projector.Project(ctx, application.ID, "dev", keys)
		if err != nil {
			t.Fatalf("fourth Project: %v", err)
		}
		if fourth.Environment.DisplayName != "Renamed Development" {
			t.Errorf("fourth projection display name = %q, want Renamed Development (order read fresh, never cached)", fourth.Environment.DisplayName)
		}
		if namespaces.skipCalls != 2 {
			t.Errorf("after display-name change: namespace skip=%d, want unchanged 2 (sets still cached)", namespaces.skipCalls)
		}
	})
}

// TestEnvironmentProjectorCacheRetryOnChurn proves the cache's
// revision-confirmation protocol (P1-009 review round 1, F2): when the
// structure revision moves between the descriptor reads and the confirmation
// read, the projector retries; when churn persists across every attempt, it
// returns the last-read descriptors WITHOUT caching them (the same
// consistency the uncached path provides) instead of caching a mixed state.
func TestEnvironmentProjectorCacheRetryOnChurn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	locales := mustOrderedLocales(t, []string{"en"}, "en")
	namespaces := mustNamespaceSlugs(t, []string{"app"})
	order, err := NewEnvironmentLinearOrder([]EnvironmentIdentity{
		{Slug: "dev", DisplayName: "Development", Position: 0},
	})
	if err != nil {
		t.Fatalf("NewEnvironmentLinearOrder: %v", err)
	}
	keys := emptyKeyInputs(t)

	// Scripted source: revision 1 for the lookup, 2 for the confirmation
	// (mismatch → retry), then 2 and 2 (stable → cache).
	sequence := []int64{1, 2, 2, 2}
	calls := 0
	source := func(ctx context.Context, applicationID string) (int64, error) {
		value := sequence[calls%len(sequence)]
		calls++
		return value, nil
	}
	projector := NewStructureProjector(
		stubEnvironmentPort{order: order},
		stubLanguagePort{locales: locales},
		stubNamespacePort{slugs: namespaces},
		WithStructureRevisionSource(source),
	)
	if _, err := projector.Project(ctx, "01JZZZ000000000000000000001", "dev", keys); err != nil {
		t.Fatalf("Project with churn then stability: %v", err)
	}
	if calls != 4 {
		t.Errorf("revision source calls = %d, want 4 (lookup, mismatching confirm, retry lookup, stable confirm)", calls)
	}
	projector.mu.Lock()
	cached := len(projector.cache)
	projector.mu.Unlock()
	if cached != 1 {
		t.Errorf("cache entries = %d, want 1 (the stable revision was cached after the retry)", cached)
	}

	// Ever-churning source: every confirmation mismatches, so nothing is ever
	// cached and the projection still succeeds with the last-read descriptors.
	churn := 0
	churningSource := func(ctx context.Context, applicationID string) (int64, error) {
		churn++
		return int64(churn), nil
	}
	churning := NewStructureProjector(
		stubEnvironmentPort{order: order},
		stubLanguagePort{locales: locales},
		stubNamespacePort{slugs: namespaces},
		WithStructureRevisionSource(churningSource),
	)
	projection, err := churning.Project(ctx, "01JZZZ000000000000000000001", "dev", keys)
	if err != nil {
		t.Fatalf("Project with persistent churn: %v", err)
	}
	if projection.Environment.Slug != "dev" {
		t.Errorf("churn projection environment = %+v, want dev", projection.Environment)
	}
	if churn != 2*maxDescriptorCacheAttempts {
		t.Errorf("churning source calls = %d, want %d (lookup+confirm per attempt)", churn, 2*maxDescriptorCacheAttempts)
	}
	churning.mu.Lock()
	churningCached := len(churning.cache)
	churning.mu.Unlock()
	if churningCached != 0 {
		t.Errorf("cache entries after persistent churn = %d, want 0 (a mixed-revision state is never cached)", churningCached)
	}
}

// TestEnvironmentProjectorCacheErrorPropagation proves the cache path
// propagates revision-source errors honestly (P1-009 review round 1, F2).
func TestEnvironmentProjectorCacheErrorPropagation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	locales := mustOrderedLocales(t, []string{"en"}, "en")
	namespaces := mustNamespaceSlugs(t, []string{"app"})
	order, err := NewEnvironmentLinearOrder([]EnvironmentIdentity{
		{Slug: "dev", DisplayName: "Development", Position: 0},
	})
	if err != nil {
		t.Fatalf("NewEnvironmentLinearOrder: %v", err)
	}
	injected := errors.New("injected revision source failure")
	projector := NewStructureProjector(
		stubEnvironmentPort{order: order},
		stubLanguagePort{locales: locales},
		stubNamespacePort{slugs: namespaces},
		WithStructureRevisionSource(func(ctx context.Context, applicationID string) (int64, error) {
			return 0, injected
		}),
	)
	if _, err := projector.Project(ctx, "01JZZZ000000000000000000001", "dev", emptyKeyInputs(t)); !errors.Is(err, injected) {
		t.Errorf("Project with failing revision source error = %v, want the injected failure", err)
	}

	// An unknown application fails at the environment-order read before the
	// revision source is ever consulted.
	unknownSource := func(ctx context.Context, applicationID string) (int64, error) {
		return 0, ErrApplicationNotFound
	}
	unknown := NewStructureProjector(
		stubEnvironmentPort{err: ErrApplicationNotFound},
		stubLanguagePort{locales: locales},
		stubNamespacePort{slugs: namespaces},
		WithStructureRevisionSource(unknownSource),
	)
	if _, err := unknown.Project(ctx, "01MISSING000000000000000001", "dev", emptyKeyInputs(t)); !errors.Is(err, ErrApplicationNotFound) {
		t.Errorf("Project unknown application error = %v, want ErrApplicationNotFound", err)
	}
}

// TestEnvironmentProjectorCacheConcurrentUse proves the cache is safe for
// concurrent use (P1-009 review round 1, F2): barrier-synchronized goroutines
// project through one cache-enabled projector over real stores on both
// backends; the race detector validates the mutex discipline and every
// projection succeeds with consistent content.
func TestEnvironmentProjectorCacheConcurrentUse(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newEnvironmentFixture(t, handle)
		application := fixture.createApplication(t, "cache-concurrent-app")
		if _, err := fixture.languages.Add(ctx, application.ID, "en", false); err != nil {
			t.Fatalf("Add en: %v", err)
		}
		if _, err := fixture.namespaces.Add(ctx, application.ID, "app", "App"); err != nil {
			t.Fatalf("Add app: %v", err)
		}
		if _, err := fixture.environments.Create(ctx, application.ID, "dev", "Development"); err != nil {
			t.Fatalf("Create dev: %v", err)
		}
		projector := NewStructureProjector(fixture.environments, fixture.languages, fixture.namespaces,
			WithStructureRevisionSource(revisionSourceAdapter(fixture.applications)))
		keys := emptyKeyInputs(t)

		const goroutines = 8
		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make([]error, goroutines)
		for index := 0; index < goroutines; index++ {
			wg.Add(1)
			go func(slot int) {
				defer wg.Done()
				<-start
				for iteration := 0; iteration < 25; iteration++ {
					projection, err := projector.Project(ctx, application.ID, "dev", keys)
					if err != nil {
						errs[slot] = err
						return
					}
					if projection.Environment.Slug != "dev" || projection.Namespaces.Len() != 1 || projection.Locales.Len() != 1 {
						errs[slot] = errors.New("inconsistent projection under concurrent cache use")
						return
					}
				}
			}(index)
		}
		close(start)
		wg.Wait()
		for index, err := range errs {
			if err != nil {
				t.Errorf("goroutine %d: %v", index, err)
			}
		}
	})
}
