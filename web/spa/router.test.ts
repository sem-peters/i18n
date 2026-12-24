import { describe, expect, it, vi } from 'vitest';
import {
  applicationPath,
  createLocationStore,
  environmentPath,
  environmentReviewPath,
  normalizePathname,
  resolveRoute,
  shouldHandleNavigation,
  translationTablePath,
  type NavigationEvent,
} from './router';

const plainClick: NavigationEvent = {
  defaultPrevented: false,
  button: 0,
  metaKey: false,
  ctrlKey: false,
  shiftKey: false,
  altKey: false,
};

describe('route resolution', () => {
  it.each([
    ['/', 'home'],
    ['/health', 'health'],
    ['/applications', 'applications'],
    ['/applications/', 'applications'],
    ['/missing', 'not-found'],
  ])('resolves %s as %s', (pathname, route) => {
    expect(resolveRoute(pathname).name).toBe(route);
  });

  it('normalizes only trailing slashes', () => {
    expect(normalizePathname('/')).toBe('/');
    expect(normalizePathname('/health///')).toBe('/health');
    expect(normalizePathname('/applications/more')).toBe('/applications/more');
  });

  it('resolves the application structure route with its parameter', () => {
    const route = resolveRoute('/applications/acme');
    expect(route.name).toBe('application-structure');
    expect(route.params.application).toBe('acme');
  });

  it('resolves the environment detail route with its parameters', () => {
    const route = resolveRoute('/applications/acme/environments/dev');
    expect(route.name).toBe('environment-detail');
    expect(route.params.application).toBe('acme');
    expect(route.params.environment).toBe('dev');
  });

  it('resolves the translation table route with its parameters', () => {
    const route = resolveRoute(
      '/applications/acme/environments/dev/namespaces/app',
    );
    expect(route.name).toBe('translation-table');
    expect(route.params.application).toBe('acme');
    expect(route.params.environment).toBe('dev');
    expect(route.params.namespace).toBe('app');
  });

  it('resolves the environment review route with its parameters', () => {
    const route = resolveRoute('/applications/acme/environments/prod/review');
    expect(route.name).toBe('environment-review');
    expect(route.params.application).toBe('acme');
    expect(route.params.environment).toBe('prod');
    expect(route.title).toBe('Review prod');
  });

  it('builds the environment review path', () => {
    expect(environmentReviewPath('acme', 'prod')).toBe(
      '/applications/acme/environments/prod/review',
    );
  });

  it('decodes percent-encoded segments', () => {
    const route = resolveRoute(
      '/applications/acme/environments/dev/namespaces/my%20ns',
    );
    expect(route.name).toBe('translation-table');
    expect(route.params.namespace).toBe('my ns');
  });

  it.each([
    '/applications/acme/environments',
    '/applications/acme/unknown/dev',
    '/applications/acme/environments/dev/namespaces',
    '/applications/acme/environments/dev/namespaces/app/extra',
    '/applications/%2F%2F',
    '/applications/acme%2Fadmin',
  ])('resolves %s as not-found', (pathname) => {
    expect(resolveRoute(pathname).name).toBe('not-found');
  });

  it('builds paths that resolve back to the same parameters', () => {
    const tablePath = translationTablePath('acme', 'dev', 'app');
    expect(tablePath).toBe(
      '/applications/acme/environments/dev/namespaces/app',
    );
    const route = resolveRoute(tablePath);
    expect(route.name).toBe('translation-table');
    expect(route.params).toEqual({
      application: 'acme',
      environment: 'dev',
      namespace: 'app',
    });
    expect(resolveRoute(environmentPath('acme', 'dev')).name).toBe(
      'environment-detail',
    );
    expect(resolveRoute(applicationPath('acme')).name).toBe(
      'application-structure',
    );
  });
});

describe('navigation behavior', () => {
  it('handles an unmodified primary click', () => {
    expect(shouldHandleNavigation(plainClick)).toBe(true);
  });

  it.each([
    { button: 1 },
    { metaKey: true },
    { ctrlKey: true },
    { shiftKey: true },
    { altKey: true },
    { defaultPrevented: true },
  ])('leaves modified or non-primary clicks to the browser: %o', (override) => {
    expect(shouldHandleNavigation({ ...plainClick, ...override })).toBe(false);
  });

  it('updates History API state and notifies for navigation and popstate', () => {
    let pathname = '/';
    const popStateListeners = new Set<() => void>();
    const store = createLocationStore({
      getPathname: () => pathname,
      pushState: (nextPathname) => {
        pathname = nextPathname;
      },
      onPopState: (listener) => {
        popStateListeners.add(listener);
        return () => popStateListeners.delete(listener);
      },
    });
    const listener = vi.fn();
    const unsubscribe = store.subscribe(listener);

    store.navigate('/health');
    expect(pathname).toBe('/health');
    expect(store.getSnapshot()).toBe('/health');
    expect(listener).toHaveBeenCalledTimes(1);

    pathname = '/applications';
    for (const popStateListener of popStateListeners) {
      popStateListener();
    }
    expect(listener).toHaveBeenCalledTimes(2);

    unsubscribe();
    store.navigate('/');
    expect(listener).toHaveBeenCalledTimes(2);
  });
});
