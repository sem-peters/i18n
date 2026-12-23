import { createRoot } from 'react-dom/client';
import { App } from './App';
import { createApiClient } from './api';
import type { ApiClient } from './api';
import { createLocationStore } from './router';
import { newULID } from './ulid';
import './styles.css';

const rootElement = document.getElementById('root');
if (!rootElement) {
  throw new Error('The SPA root element is missing.');
}

const location = createLocationStore({
  getPathname: () => window.location.pathname,
  pushState: (pathname) => window.history.pushState(null, '', pathname),
  onPopState: (listener) => {
    window.addEventListener('popstate', listener);
    return () => window.removeEventListener('popstate', listener);
  },
});

const api = createApiClient();

// P3-007 round-1 (CRITICAL BUG 2): expose the production API client and ULID
// generator on window as an e2e test seam. The Playwright driver
// (web/e2e/driver.mjs) calls these exact client methods — the same code the
// UI uses — so the bulk workflow e2e scenarios exercise the production client
// rather than a hand-rolled fetch reimplementation. The __i18nE2E namespace
// is inert in production: nothing in the SPA reads it.
declare global {
  interface Window {
    __i18nE2E?: {
      api: ApiClient;
      newULID: () => string;
    };
  }
}
window.__i18nE2E = { api, newULID: () => newULID(Date.now()) };

createRoot(rootElement).render(
  <App location={location} api={api} freshKey={() => newULID(Date.now())} />,
);
