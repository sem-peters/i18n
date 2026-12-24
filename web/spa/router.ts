export type RouteName =
  | 'home'
  | 'health'
  | 'applications'
  | 'application-structure'
  | 'environment-detail'
  | 'environment-review'
  | 'translation-table'
  | 'not-found';

export interface ResolvedRoute {
  name: RouteName;
  pathname: string;
  title: string;
  /** params carries the path parameters of parameterized routes. */
  params: {
    application?: string;
    environment?: string;
    namespace?: string;
  };
}

export interface LocationStore {
  getSnapshot: () => string;
  subscribe: (listener: () => void) => () => void;
  navigate: (pathname: string) => void;
}

export interface LocationAdapter {
  getPathname: () => string;
  pushState: (pathname: string) => void;
  onPopState: (listener: () => void) => () => void;
}

export interface NavigationEvent {
  defaultPrevented: boolean;
  button: number;
  metaKey: boolean;
  ctrlKey: boolean;
  shiftKey: boolean;
  altKey: boolean;
}

export function normalizePathname(pathname: string): string {
  if (pathname.length > 1) {
    const withoutTrailingSlashes = pathname.replace(/\/+$/, '');
    return withoutTrailingSlashes || '/';
  }
  return pathname || '/';
}

function decodeSegment(segment: string): string | null {
  try {
    const decoded = decodeURIComponent(segment);
    // Reject empty segments and segments that would smuggle path structure.
    if (decoded === '' || decoded.includes('/') || decoded.includes('\\')) {
      return null;
    }
    return decoded;
  } catch {
    return null;
  }
}

/** applicationPath builds the structure-overview path for one application. */
export function applicationPath(application: string): string {
  return `/applications/${encodeURIComponent(application)}`;
}

/** environmentPath builds the environment-detail path. */
export function environmentPath(
  application: string,
  environment: string,
): string {
  return `${applicationPath(application)}/environments/${encodeURIComponent(environment)}`;
}

/** translationTablePath builds the translation-table path for one namespace. */
export function translationTablePath(
  application: string,
  environment: string,
  namespace: string,
): string {
  return `${environmentPath(application, environment)}/namespaces/${encodeURIComponent(namespace)}`;
}

/** environmentReviewPath builds the diff/copy/replace review workspace path
 *  of one environment (P4-008). */
export function environmentReviewPath(
  application: string,
  environment: string,
): string {
  return `${environmentPath(application, environment)}/review`;
}

export function resolveRoute(pathname: string): ResolvedRoute {
  const normalized = normalizePathname(pathname);
  const segments = normalized.split('/').filter((segment) => segment !== '');

  if (segments.length === 0) {
    return { name: 'home', pathname: normalized, title: 'Home', params: {} };
  }
  if (segments.length === 1 && segments[0] === 'health') {
    return {
      name: 'health',
      pathname: normalized,
      title: 'Health',
      params: {},
    };
  }
  if (segments[0] !== 'applications') {
    return {
      name: 'not-found',
      pathname: normalized,
      title: 'Page not found',
      params: {},
    };
  }
  if (segments.length === 1) {
    return {
      name: 'applications',
      pathname: normalized,
      title: 'Applications',
      params: {},
    };
  }

  const application = decodeSegment(segments[1] ?? '');
  if (application === null) {
    return {
      name: 'not-found',
      pathname: normalized,
      title: 'Page not found',
      params: {},
    };
  }
  if (segments.length === 2) {
    return {
      name: 'application-structure',
      pathname: normalized,
      title: `Application ${application}`,
      params: { application },
    };
  }

  if (segments.length === 4 && segments[2] === 'environments') {
    const environment = decodeSegment(segments[3] ?? '');
    if (environment !== null) {
      return {
        name: 'environment-detail',
        pathname: normalized,
        title: `Environment ${environment}`,
        params: { application, environment },
      };
    }
  }
  if (
    segments.length === 5 &&
    segments[2] === 'environments' &&
    segments[4] === 'review'
  ) {
    const environment = decodeSegment(segments[3] ?? '');
    if (environment !== null) {
      return {
        name: 'environment-review',
        pathname: normalized,
        title: `Review ${environment}`,
        params: { application, environment },
      };
    }
  }
  if (
    segments.length === 6 &&
    segments[2] === 'environments' &&
    segments[4] === 'namespaces'
  ) {
    const environment = decodeSegment(segments[3] ?? '');
    const namespace = decodeSegment(segments[5] ?? '');
    if (environment !== null && namespace !== null) {
      return {
        name: 'translation-table',
        pathname: normalized,
        title: `Translations ${namespace}`,
        params: { application, environment, namespace },
      };
    }
  }
  return {
    name: 'not-found',
    pathname: normalized,
    title: 'Page not found',
    params: {},
  };
}

export function shouldHandleNavigation(event: NavigationEvent): boolean {
  return (
    !event.defaultPrevented &&
    event.button === 0 &&
    !event.metaKey &&
    !event.ctrlKey &&
    !event.shiftKey &&
    !event.altKey
  );
}

export function createLocationStore(adapter: LocationAdapter): LocationStore {
  const listeners = new Set<() => void>();
  const emit = () => {
    for (const listener of listeners) {
      listener();
    }
  };

  adapter.onPopState(emit);

  return {
    getSnapshot: adapter.getPathname,
    subscribe: (listener) => {
      listeners.add(listener);
      return () => listeners.delete(listener);
    },
    navigate: (pathname) => {
      adapter.pushState(pathname);
      emit();
    },
  };
}
