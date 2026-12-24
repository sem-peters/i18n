import {
  useEffect,
  useRef,
  useState,
  useSyncExternalStore,
  type MouseEvent,
  type RefObject,
} from 'react';
import type { ApiClient } from './api';
import { ApiError } from './api';
import { contentFixture } from './content';
import { LoginForm } from './components';
import {
  ApplicationStructurePage,
  ApplicationsPage,
  EnvironmentPage,
  EnvironmentReviewPage,
  TranslationsPage,
} from './pages';
import {
  resolveRoute,
  shouldHandleNavigation,
  type LocationStore,
  type ResolvedRoute,
} from './router';

type AuthState = 'checking' | 'anonymous' | 'authenticated';

interface AppProps {
  location: LocationStore;
  api: ApiClient;
  /** freshKey returns a new API-008 ULID (the entry point wires newULID). */
  freshKey: () => string;
  /** initialAuth overrides the startup auth probe (static-markup tests). */
  initialAuth?: AuthState;
}

interface PageProps {
  route: ResolvedRoute;
  headingRef: RefObject<HTMLHeadingElement | null>;
  navigate: (event: MouseEvent<HTMLAnchorElement>, pathname: string) => void;
  api: ApiClient;
  freshKey: () => string;
  auth: AuthState;
  onLogin: (email: string, password: string) => Promise<void>;
  loginError: string | null;
  loginBusy: boolean;
}

const navigation = [
  { pathname: '/', label: 'Home', route: 'home' },
  { pathname: '/health', label: 'Health', route: 'health' },
  {
    pathname: '/applications',
    label: 'Applications',
    route: 'applications',
  },
] as const;

/** routeRequiresAuth lists the routes that need an authenticated session. */
function routeRequiresAuth(route: ResolvedRoute): boolean {
  return (
    route.name === 'applications' ||
    route.name === 'application-structure' ||
    route.name === 'environment-detail' ||
    route.name === 'environment-review' ||
    route.name === 'translation-table'
  );
}

export function App({ location, api, freshKey, initialAuth }: AppProps) {
  const pathname = useSyncExternalStore(
    location.subscribe,
    location.getSnapshot,
    location.getSnapshot,
  );
  const route = resolveRoute(pathname);
  const headingRef = useRef<HTMLHeadingElement>(null);
  const previousPathname = useRef(pathname);
  const [auth, setAuth] = useState<AuthState>(initialAuth ?? 'checking');
  const [loginError, setLoginError] = useState<string | null>(null);
  const [loginBusy, setLoginBusy] = useState(false);
  const previousAuth = useRef(auth);

  // MAJOR-4: session expiry mid-session flips the app to the sign-in form so
  // the user can re-authenticate; the handler is registered once and cleared
  // on unmount.
  useEffect(() => {
    api.setOnSessionExpired(() => {
      setAuth('anonymous');
      setLoginError('Your session expired. Sign in again to continue.');
    });
    return () => {
      api.setOnSessionExpired(null);
    };
  }, [api]);

  // MAJOR-4 / R2 FIX-4: an auth-state change replaces the page content — move
  // focus to the page heading so keyboard and screen-reader users are never
  // dropped to the document body (after sign-in, after session expiry). The
  // INITIAL session probe (checking → anonymous/authenticated) resolves on
  // every fresh page load and must NOT move focus: the first Tab has to
  // reach the skip link.
  useEffect(() => {
    if (previousAuth.current !== auth) {
      const previous = previousAuth.current;
      previousAuth.current = auth;
      if (previous !== 'checking') {
        headingRef.current?.focus();
      }
    }
  }, [auth]);

  // Startup auth probe: a valid session answers the CSRF token request; an
  // anonymous browser is answered 401 and sees the sign-in form.
  useEffect(() => {
    if (initialAuth !== undefined) {
      return;
    }
    let cancelled = false;
    api
      .csrfToken()
      .then(() => {
        if (!cancelled) {
          setAuth('authenticated');
        }
      })
      .catch((error: unknown) => {
        if (cancelled) {
          return;
        }
        if (error instanceof ApiError && error.status === 401) {
          setAuth('anonymous');
          return;
        }
        setAuth('anonymous');
        setLoginError(
          error instanceof Error ? error.message : 'the session check failed',
        );
      });
    return () => {
      cancelled = true;
    };
  }, [api, initialAuth]);

  useEffect(() => {
    document.title =
      route.name === 'home'
        ? 'i18n control plane'
        : `${route.title} | i18n control plane`;
    if (previousPathname.current !== pathname) {
      headingRef.current?.focus();
      previousPathname.current = pathname;
    }
  }, [pathname, route.name, route.title]);

  const navigate = (
    event: MouseEvent<HTMLAnchorElement>,
    destination: string,
  ) => {
    if (!shouldHandleNavigation(event)) {
      return;
    }
    event.preventDefault();
    location.navigate(destination);
  };

  const onLogin = async (email: string, password: string) => {
    setLoginBusy(true);
    setLoginError(null);
    try {
      await api.login(email, password);
      setAuth('authenticated');
    } catch (error) {
      setLoginError(error instanceof Error ? error.message : 'sign-in failed');
    } finally {
      setLoginBusy(false);
    }
  };

  return (
    <>
      <a className="skip-link" href="#main-content">
        Skip to main content
      </a>
      <header>
        <p>i18n control plane</p>
        <nav aria-label="Primary">
          <ul>
            {navigation.map((item) => (
              <li key={item.pathname}>
                <a
                  href={item.pathname}
                  aria-current={route.name === item.route ? 'page' : undefined}
                  onClick={(event) => navigate(event, item.pathname)}
                >
                  {item.label}
                </a>
              </li>
            ))}
          </ul>
        </nav>
      </header>
      <main id="main-content" tabIndex={-1}>
        <Page
          route={route}
          headingRef={headingRef}
          navigate={navigate}
          api={api}
          freshKey={freshKey}
          auth={auth}
          onLogin={onLogin}
          loginError={loginError}
          loginBusy={loginBusy}
        />
      </main>
      <footer>
        <p>i18n control plane — translation workflows</p>
      </footer>
    </>
  );
}

function Page({
  route,
  headingRef,
  navigate,
  api,
  freshKey,
  auth,
  onLogin,
  loginError,
  loginBusy,
}: PageProps) {
  switch (route.name) {
    case 'home':
      return (
        <>
          <h1 className="page-title" ref={headingRef} tabIndex={-1}>
            i18n control plane
          </h1>
          <p>
            Manage application structure and translations from the{' '}
            <a
              href="/applications"
              onClick={(event) => navigate(event, '/applications')}
            >
              Applications
            </a>{' '}
            area.
          </p>
          <section
            className="content-fixture"
            aria-labelledby="content-fixture-heading"
          >
            <h2 id="content-fixture-heading">Content rendering check</h2>
            <p>{contentFixture.unicode}</p>
            <p lang={contentFixture.rtl.locale} dir="rtl">
              {contentFixture.rtl.text}
            </p>
          </section>
        </>
      );
    case 'health':
      return (
        <>
          <h1 className="page-title" ref={headingRef} tabIndex={-1}>
            Health
          </h1>
          <p>
            Client shell status: <strong>loaded</strong>.
          </p>
        </>
      );
    case 'not-found':
      return (
        <>
          <h1 className="page-title" ref={headingRef} tabIndex={-1}>
            Page not found
          </h1>
          <p>
            The requested page <code>{route.pathname}</code> does not exist.
          </p>
          <a href="/" onClick={(event) => navigate(event, '/')}>
            Return to home
          </a>
        </>
      );
    default:
      break;
  }

  // Auth-gated application routes.
  if (!routeRequiresAuth(route)) {
    return null;
  }
  if (auth === 'checking') {
    return (
      <>
        <h1 className="page-title" ref={headingRef} tabIndex={-1}>
          {route.title}
        </h1>
        <p role="status">Checking your session…</p>
      </>
    );
  }
  if (auth === 'anonymous') {
    return (
      <>
        <h1 className="page-title" ref={headingRef} tabIndex={-1}>
          {route.title}
        </h1>
        <p>Sign in to use the translation workflows.</p>
        <LoginForm
          onLogin={onLogin}
          errorMessage={loginError}
          busy={loginBusy}
        />
      </>
    );
  }

  const pageProps = { api, headingRef, navigate, freshKey };
  switch (route.name) {
    case 'applications':
      return <ApplicationsPage {...pageProps} />;
    case 'application-structure':
      return (
        <ApplicationStructurePage
          {...pageProps}
          application={route.params.application ?? ''}
        />
      );
    case 'environment-detail':
      return (
        <EnvironmentPage
          {...pageProps}
          application={route.params.application ?? ''}
          environment={route.params.environment ?? ''}
        />
      );
    case 'environment-review':
      return (
        <EnvironmentReviewPage
          // A different application/environment is a different review
          // workspace — remount so a review session can never carry over
          // into another data context (the R2 remount class).
          key={`${route.params.application ?? ''}/${route.params.environment ?? ''}`}
          {...pageProps}
          application={route.params.application ?? ''}
          environment={route.params.environment ?? ''}
        />
      );
    case 'translation-table':
      return (
        <TranslationsPage
          // R2 hardening: a different namespace/environment/application is a
          // different grid — remount so an edit session can never carry over
          // into another data context (same class as R2 FIX-3).
          key={`${route.params.application ?? ''}/${route.params.environment ?? ''}/${route.params.namespace ?? ''}`}
          {...pageProps}
          application={route.params.application ?? ''}
          environment={route.params.environment ?? ''}
          namespace={route.params.namespace ?? ''}
        />
      );
    default:
      return null;
  }
}
