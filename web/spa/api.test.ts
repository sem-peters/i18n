import { describe, expect, it } from 'vitest';
import { createApiClient, ApiError } from './api';

const KEY = '01ARZ3NDEKTSV4RRFFQ69G5FAV';

interface RecordedCall {
  url: string;
  method: string;
  headers: Record<string, string>;
  body: string | undefined;
}

function jsonResponse(
  status: number,
  body: unknown,
  headers: Record<string, string> = {},
): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json', ...headers },
  });
}

function errorBody(status: number, code: string): unknown {
  return {
    schemaVersion: 1,
    kind: 'error',
    error: { status, code, message: `${code} message`, requestId: 'req-1' },
  };
}

function mockFetch(
  handler: (call: RecordedCall) => Response | Promise<Response>,
): { fetchFn: typeof fetch; calls: RecordedCall[] } {
  const calls: RecordedCall[] = [];
  const fetchFn = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const headers: Record<string, string> = {};
    new Headers(init?.headers).forEach((value, key) => {
      headers[key] = value;
    });
    const call: RecordedCall = {
      url: String(input),
      method: init?.method ?? 'GET',
      headers,
      body: typeof init?.body === 'string' ? init.body : undefined,
    };
    calls.push(call);
    return handler(call);
  }) as typeof fetch;
  return { fetchFn, calls };
}

const CSRF_OK = (call: RecordedCall): boolean =>
  call.url.endsWith('/v1/auth/csrf');

describe('api client', () => {
  it('encodes the structured list filters and follows cursor pagination', async () => {
    const { fetchFn, calls } = mockFetch((call) => {
      const url = new URL(call.url, 'http://test');
      if (url.searchParams.get('cursor') === null) {
        return jsonResponse(200, {
          schemaVersion: 1,
          kind: 'translation-cell-page',
          items: [
            {
              namespaceSlug: 'app',
              translationKey: 'a',
              locale: 'en',
              value: null,
              valueRevision: '0',
            },
          ],
          nextCursor: 'cursor-1',
        });
      }
      return jsonResponse(200, {
        schemaVersion: 1,
        kind: 'translation-cell-page',
        items: [
          {
            namespaceSlug: 'app',
            translationKey: 'b',
            locale: 'en',
            value: '',
            valueRevision: '2',
          },
        ],
        nextCursor: null,
      });
    });
    const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
    const cells = await api.listCells('acme', 'dev', 'app', {
      locale: 'en',
      valueState: 'missing',
      keyPrefix: 'prefix.',
    });
    expect(cells).toHaveLength(2);
    expect(cells[0]?.value).toBeNull();
    expect(cells[1]?.value).toBe('');

    const firstUrl = new URL(calls[0]?.url ?? '');
    expect(firstUrl.pathname).toBe(
      '/v1/applications/acme/environments/dev/namespaces/app/keys',
    );
    expect(firstUrl.searchParams.get('locale')).toBe('en');
    expect(firstUrl.searchParams.get('valueState')).toBe('missing');
    expect(firstUrl.searchParams.get('keyPrefix')).toBe('prefix.');
    expect(firstUrl.searchParams.get('limit')).toBe('1000');
    const secondUrl = new URL(calls[1]?.url ?? '');
    expect(secondUrl.searchParams.get('cursor')).toBe('cursor-1');
  });

  it('rejects a repeated pagination cursor instead of looping forever', async () => {
    const { fetchFn } = mockFetch(() =>
      jsonResponse(200, {
        schemaVersion: 1,
        kind: 'translation-cell-page',
        items: [],
        nextCursor: 'stuck-cursor',
      }),
    );
    const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
    const error = await api
      .listCells('acme', 'dev', 'app')
      .catch((caught: unknown) => caught);
    expect(error).toBeInstanceOf(ApiError);
    expect((error as ApiError).code).toBe('invalid_cursor_loop');
  });

  it('sends the ULID idempotency key, CSRF header, and baseVersion on writes', async () => {
    const { fetchFn, calls } = mockFetch((call) => {
      if (CSRF_OK(call)) {
        return jsonResponse(200, {
          schemaVersion: 1,
          kind: 'csrf-token',
          token: 'csrf-token-1',
          expiresAt: '2026-01-01T00:00:00Z',
        });
      }
      return jsonResponse(
        200,
        {
          schemaVersion: 1,
          kind: 'mutation-result',
          operation: 'putTranslationValue',
        },
        { 'Idempotency-Replayed': 'false' },
      );
    });
    const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
    const result = await api.putValue(
      'acme',
      'dev',
      'app',
      'hello.world',
      'en',
      'Hello',
      { baseVersion: 3, idempotencyKey: KEY },
    );
    expect(result.replayed).toBe(false);

    const put = calls.find((call) => call.method === 'PUT');
    expect(put).toBeDefined();
    expect(put?.url).toBe(
      'http://test/v1/applications/acme/environments/dev/namespaces/app/keys/hello.world/values/en',
    );
    expect(put?.headers['idempotency-key']).toBe(KEY);
    expect(put?.headers['x-i18n-csrf']).toBe('csrf-token-1');
    expect(JSON.parse(put?.body ?? '{}')).toEqual({
      value: 'Hello',
      baseVersion: 3,
    });
  });

  it('reads the replay signal from the Idempotency-Replayed header', async () => {
    const { fetchFn } = mockFetch((call) => {
      if (CSRF_OK(call)) {
        return jsonResponse(200, { token: 'csrf-token-1' });
      }
      return jsonResponse(
        200,
        { schemaVersion: 1, kind: 'idempotent-replay', originalStatus: 200 },
        { 'Idempotency-Replayed': 'true' },
      );
    });
    const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
    const result = await api.putValue('acme', 'dev', 'app', 'k', 'en', 'v', {
      baseVersion: 0,
      idempotencyKey: KEY,
    });
    expect(result.replayed).toBe(true);
  });

  it('classifies structured 409 and 410 error envelopes', async () => {
    const { fetchFn } = mockFetch((call) => {
      if (CSRF_OK(call)) {
        return jsonResponse(200, { token: 'csrf-token-1' });
      }
      if (call.url.includes('conflict')) {
        return jsonResponse(409, errorBody(409, 'revision_conflict'));
      }
      return jsonResponse(410, errorBody(410, 'idempotency_key_expired'));
    });
    const api = createApiClient({ fetchFn, baseUrl: 'http://test' });

    const conflict = await api
      .putValue('acme', 'dev', 'app', 'conflict', 'en', 'v', {
        baseVersion: 1,
        idempotencyKey: KEY,
      })
      .catch((error: unknown) => error);
    expect(conflict).toBeInstanceOf(ApiError);
    expect((conflict as ApiError).status).toBe(409);
    expect((conflict as ApiError).code).toBe('revision_conflict');

    const expired = await api
      .putValue('acme', 'dev', 'app', 'other', 'en', 'v', {
        baseVersion: 1,
        idempotencyKey: KEY,
      })
      .catch((error: unknown) => error);
    expect((expired as ApiError).status).toBe(410);
    expect((expired as ApiError).code).toBe('idempotency_key_expired');
  });

  describe('MAJOR-2: replayed recorded-failure envelopes', () => {
    it('decodes originalStatus and failure.code from idempotent-replay-v1', async () => {
      const { fetchFn } = mockFetch((call) => {
        if (CSRF_OK(call)) {
          return jsonResponse(200, { token: 'csrf-token-1' });
        }
        // The server renders a replayed recorded 409 WITHOUT an error object.
        return jsonResponse(
          409,
          {
            schemaVersion: 1,
            kind: 'idempotent-replay',
            operation: 'putTranslationValue',
            originalStatus: 409,
            summary: { resourceType: 'translation-value', state: 'conflict' },
            failure: { code: 'revision_conflict', retryable: false },
            record: {
              idempotencyKey: KEY,
              payloadHash: 'abc',
              completedAt: '2026-01-01T00:00:00Z',
              expiresAt: '2027-01-01T00:00:00Z',
            },
            resultExpired: false,
          },
          { 'Idempotency-Replayed': 'true' },
        );
      });
      const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
      const error = await api
        .putValue('acme', 'dev', 'app', 'k', 'en', 'v', {
          baseVersion: 1,
          idempotencyKey: KEY,
        })
        .catch((caught: unknown) => caught);
      expect(error).toBeInstanceOf(ApiError);
      const apiError = error as ApiError;
      expect(apiError.status).toBe(409);
      expect(apiError.code).toBe('revision_conflict');
      expect(apiError.replayed).toBe(true);
    });

    it('decodes a replayed recorded 410 as idempotency_key_expired', async () => {
      const { fetchFn } = mockFetch((call) => {
        if (CSRF_OK(call)) {
          return jsonResponse(200, { token: 'csrf-token-1' });
        }
        return jsonResponse(
          410,
          {
            schemaVersion: 1,
            kind: 'idempotent-replay',
            originalStatus: 410,
            failure: { code: 'idempotency_key_expired', retryable: false },
          },
          { 'Idempotency-Replayed': 'true' },
        );
      });
      const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
      const error = await api
        .putValue('acme', 'dev', 'app', 'k', 'en', 'v', {
          baseVersion: 1,
          idempotencyKey: KEY,
        })
        .catch((caught: unknown) => caught);
      expect((error as ApiError).status).toBe(410);
      expect((error as ApiError).code).toBe('idempotency_key_expired');
      expect((error as ApiError).replayed).toBe(true);
    });
  });

  it('rejects a non-ULID idempotency key client-side before any request', async () => {
    const { fetchFn, calls } = mockFetch(() => jsonResponse(200, {}));
    const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
    const error = await api
      .putValue('acme', 'dev', 'app', 'k', 'en', 'v', {
        baseVersion: 0,
        idempotencyKey: 'lowercase-ulid-invalid',
      })
      .catch((caught: unknown) => caught);
    expect(error).toBeInstanceOf(ApiError);
    expect((error as ApiError).code).toBe('invalid_idempotency_key');
    expect(calls).toHaveLength(0);
  });

  it('refreshes the CSRF token once on a 401 and retries the identical request', async () => {
    let csrfCalls = 0;
    let putCalls = 0;
    const putBodies: (string | undefined)[] = [];
    const putKeys: (string | undefined)[] = [];
    const { fetchFn } = mockFetch((call) => {
      if (CSRF_OK(call)) {
        csrfCalls += 1;
        return jsonResponse(200, { token: `csrf-token-${csrfCalls}` });
      }
      putCalls += 1;
      putBodies.push(call.body);
      putKeys.push(call.headers['idempotency-key']);
      if (putCalls === 1) {
        return jsonResponse(401, errorBody(401, 'authentication_failed'));
      }
      return jsonResponse(
        200,
        { schemaVersion: 1, kind: 'mutation-result' },
        { 'Idempotency-Replayed': 'false' },
      );
    });
    const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
    const result = await api.putValue('acme', 'dev', 'app', 'k', 'en', 'v', {
      baseVersion: 0,
      idempotencyKey: KEY,
    });
    expect(result.replayed).toBe(false);
    expect(csrfCalls).toBe(2);
    expect(putCalls).toBe(2);
    // The retry is byte-identical: same key, same payload.
    expect(putKeys[0]).toBe(KEY);
    expect(putKeys[1]).toBe(KEY);
    expect(putBodies[0]).toBe(putBodies[1]);
  });

  describe('MAJOR-3: stale-CSRF 403 refetch and retry', () => {
    it('refetches the token and retries once on a 403 permission_denied', async () => {
      let csrfCalls = 0;
      const putTokens: (string | undefined)[] = [];
      const putKeys: (string | undefined)[] = [];
      const { fetchFn } = mockFetch((call) => {
        if (CSRF_OK(call)) {
          csrfCalls += 1;
          return jsonResponse(200, { token: `csrf-token-${csrfCalls}` });
        }
        putTokens.push(call.headers['x-i18n-csrf']);
        putKeys.push(call.headers['idempotency-key']);
        if (putTokens.length === 1) {
          // The stale-token rejection (multi-tab staleness).
          return jsonResponse(403, errorBody(403, 'permission_denied'));
        }
        return jsonResponse(
          200,
          { schemaVersion: 1, kind: 'mutation-result' },
          { 'Idempotency-Replayed': 'false' },
        );
      });
      const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
      const result = await api.putValue('acme', 'dev', 'app', 'k', 'en', 'v', {
        baseVersion: 0,
        idempotencyKey: KEY,
      });
      expect(result.replayed).toBe(false);
      expect(csrfCalls).toBe(2);
      expect(putTokens).toHaveLength(2);
      expect(putTokens[0]).toBe('csrf-token-1');
      expect(putTokens[1]).toBe('csrf-token-2');
      // The retry carries the SAME idempotency key (identical request).
      expect(putKeys[0]).toBe(KEY);
      expect(putKeys[1]).toBe(KEY);
    });

    it('throws after a second 403 without looping', async () => {
      let putCalls = 0;
      const { fetchFn } = mockFetch((call) => {
        if (CSRF_OK(call)) {
          return jsonResponse(200, { token: 'csrf-token-1' });
        }
        putCalls += 1;
        return jsonResponse(403, errorBody(403, 'permission_denied'));
      });
      const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
      const error = await api
        .putValue('acme', 'dev', 'app', 'k', 'en', 'v', {
          baseVersion: 0,
          idempotencyKey: KEY,
        })
        .catch((caught: unknown) => caught);
      expect((error as ApiError).status).toBe(403);
      expect((error as ApiError).code).toBe('permission_denied');
      expect(putCalls).toBe(2);
    });
  });

  describe('MAJOR-4: session-expiry notification', () => {
    it('notifies on a definitive 401 from an authenticated read', async () => {
      const { fetchFn } = mockFetch(() =>
        jsonResponse(401, errorBody(401, 'authentication_required')),
      );
      const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
      let notified = 0;
      api.setOnSessionExpired(() => {
        notified += 1;
      });
      await api.listApplications().catch(() => undefined);
      await api.listApplications().catch(() => undefined);
      // Notified once per expiry, not on every subsequent request.
      expect(notified).toBe(1);
    });

    it('notifies when the CSRF refetch after a 401 also fails with 401', async () => {
      let csrfCalls = 0;
      let putCalls = 0;
      const { fetchFn } = mockFetch((call) => {
        if (CSRF_OK(call)) {
          csrfCalls += 1;
          if (csrfCalls === 1) {
            // The login-time fetch succeeds and caches a token.
            return jsonResponse(200, { token: 'csrf-token-1' });
          }
          // The refetch after the 401 fails: the session itself is dead.
          return jsonResponse(401, errorBody(401, 'authentication_required'));
        }
        putCalls += 1;
        return jsonResponse(401, errorBody(401, 'authentication_required'));
      });
      const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
      let notified = 0;
      api.setOnSessionExpired(() => {
        notified += 1;
      });
      const error = await api
        .putValue('acme', 'dev', 'app', 'k', 'en', 'v', {
          baseVersion: 0,
          idempotencyKey: KEY,
        })
        .catch((caught: unknown) => caught);
      expect((error as ApiError).status).toBe(401);
      expect(putCalls).toBe(1);
      expect(csrfCalls).toBe(2);
      expect(notified).toBe(1);
    });

    it('notifies when the initial CSRF fetch inside a write 401s', async () => {
      const { fetchFn } = mockFetch((call) => {
        if (CSRF_OK(call)) {
          return jsonResponse(401, errorBody(401, 'authentication_required'));
        }
        return jsonResponse(200, { schemaVersion: 1, kind: 'mutation-result' });
      });
      const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
      let notified = 0;
      api.setOnSessionExpired(() => {
        notified += 1;
      });
      const error = await api
        .putValue('acme', 'dev', 'app', 'k', 'en', 'v', {
          baseVersion: 0,
          idempotencyKey: KEY,
        })
        .catch((caught: unknown) => caught);
      expect((error as ApiError).status).toBe(401);
      expect(notified).toBe(1);
    });

    it('does not notify for a failed login (bad credentials)', async () => {
      const { fetchFn } = mockFetch(() =>
        jsonResponse(401, errorBody(401, 'authentication_failed')),
      );
      const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
      let notified = 0;
      api.setOnSessionExpired(() => {
        notified += 1;
      });
      await api.login('u@example.com', 'wrong').catch(() => undefined);
      expect(notified).toBe(0);
    });
  });

  it('logs in and binds a fresh CSRF token to the session', async () => {
    const { fetchFn, calls } = mockFetch((call) => {
      if (call.url.endsWith('/v1/auth/login')) {
        return jsonResponse(200, {
          userId: 'u1',
          email: 'u@example.com',
          displayName: 'User',
          sessionExpiresAt: '2026-01-02T00:00:00Z',
        });
      }
      return jsonResponse(200, { token: 'csrf-after-login' });
    });
    const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
    await api.login('u@example.com', 'password');
    expect(calls[0]?.method).toBe('POST');
    expect(JSON.parse(calls[0]?.body ?? '{}')).toEqual({
      email: 'u@example.com',
      password: 'password',
    });
    expect(calls[1]?.url).toContain('/v1/auth/csrf');
    await expect(api.csrfToken()).resolves.toBe('csrf-after-login');
    // The token is cached: no third request.
    expect(calls).toHaveLength(2);
  });

  it('fetches a single application for the source locale', async () => {
    const { fetchFn, calls } = mockFetch(() =>
      jsonResponse(200, {
        applicationSlug: 'acme',
        displayName: 'Acme',
        sourceLocale: 'en',
        structureRevision: '1',
        createdAt: '2026-01-01T00:00:00Z',
        updatedAt: '2026-01-01T00:00:00Z',
      }),
    );
    const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
    const application = await api.getApplication('acme');
    expect(application.sourceLocale).toBe('en');
    expect(calls[0]?.url).toBe('http://test/v1/applications/acme');
  });

  // ---- P3-007 round-1 (CRITICAL BUG 2): vitest coverage for the five bulk
  // workflow methods. The e2e driver scenarios call these same production
  // methods via window.__i18nE2E; these unit tests pin the wire-level
  // details (Accept negotiation, Content-Type, ULID validation, CSRF-refresh
  // retry, replay header handling, envelope parsing) that the e2e scenarios
  // assert at the behavior level. */

  it('exportEnvironment negotiates canonical JSON via Accept and returns revision headers', async () => {
    const { fetchFn, calls } = mockFetch(
      () =>
        new Response('{"schemaVersion":1,"kind":"snapshot"}', {
          status: 200,
          headers: {
            'Content-Type': 'application/vnd.i18n.canonical+json; schema=1',
            'Content-Revision': '7',
            'Structure-Revision': '3',
            'Export-Structure-Hash': 'abc123',
            ETag: '"v1-deadbeef"',
          },
        }),
    );
    const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
    const result = await api.exportEnvironment('acme', 'dev', 'canonical-json');
    expect(calls).toHaveLength(1);
    expect(calls[0]?.url).toBe(
      'http://test/v1/applications/acme/environments/dev/export',
    );
    expect(calls[0]?.headers['accept']).toBe(
      'application/vnd.i18n.canonical+json; schema=1',
    );
    expect(result.contentRevision).toBe('7');
    expect(result.structureRevision).toBe('3');
    expect(result.exportStructureHash).toBe('abc123');
    expect(result.etag).toBe('"v1-deadbeef"');
  });

  it('exportEnvironment negotiates canonical NDJSON via Accept', async () => {
    const { fetchFn, calls } = mockFetch(
      () =>
        new Response('{"schemaVersion":1}\n', {
          status: 200,
          headers: {
            'Content-Type': 'application/vnd.i18n.canonical+ndjson; schema=1',
          },
        }),
    );
    const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
    await api.exportEnvironment('acme', 'dev', 'canonical-ndjson');
    expect(calls[0]?.headers['accept']).toBe(
      'application/vnd.i18n.canonical+ndjson; schema=1',
    );
  });

  it('exportEnvironment rejects locale-json client-side', async () => {
    const { fetchFn, calls } = mockFetch(() => jsonResponse(200, {}));
    const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
    await expect(
      api.exportEnvironment('acme', 'dev', 'locale-json'),
    ).rejects.toThrow(ApiError);
    expect(calls).toHaveLength(0);
  });

  it('exportNamespace builds the namespace export path', async () => {
    const { fetchFn, calls } = mockFetch(
      () =>
        new Response('{}', {
          status: 200,
          headers: {
            'Content-Type': 'application/vnd.i18n.canonical+json; schema=1',
          },
        }),
    );
    const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
    await api.exportNamespace('acme', 'dev', 'app', 'canonical-json');
    expect(calls[0]?.url).toBe(
      'http://test/v1/applications/acme/environments/dev/namespaces/app/export',
    );
  });

  it('exportLocale uses the per-locale path with plain application/json Accept', async () => {
    const { fetchFn, calls } = mockFetch(
      () =>
        new Response('{}', {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        }),
    );
    const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
    await api.exportLocale('acme', 'dev', 'de');
    expect(calls[0]?.url).toBe(
      'http://test/v1/applications/acme/environments/dev/locales/de/export',
    );
    expect(calls[0]?.headers['accept']).toBe('application/json');
  });

  it('exportNamespaceLocale builds the namespace+locale export path', async () => {
    const { fetchFn, calls } = mockFetch(
      () =>
        new Response('{}', {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        }),
    );
    const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
    await api.exportNamespaceLocale('acme', 'dev', 'app', 'de');
    expect(calls[0]?.url).toBe(
      'http://test/v1/applications/acme/environments/dev/namespaces/app/locales/de/export',
    );
  });

  it('bulkUpsert rejects an invalid ULID client-side', async () => {
    const { fetchFn, calls } = mockFetch(() => jsonResponse(200, {}));
    const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
    await expect(
      api.bulkUpsert(
        'acme',
        'dev',
        '{}',
        'application/vnd.i18n.canonical+json; schema=1',
        { idempotencyKey: 'not-a-ulid' },
      ),
    ).rejects.toThrow(ApiError);
    expect(calls).toHaveLength(0);
  });

  it('bulkUpsert rejects a non-canonical content type client-side', async () => {
    const { fetchFn, calls } = mockFetch(() => jsonResponse(200, {}));
    const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
    await expect(
      api.bulkUpsert('acme', 'dev', '{}', 'application/json', {
        idempotencyKey: KEY,
      }),
    ).rejects.toThrow(ApiError);
    expect(calls).toHaveLength(0);
  });

  it('bulkUpsert sends the canonical Content-Type — NOT clobbered to application/json (round-1 CRITICAL BUG 1 regression)', async () => {
    const { fetchFn, calls } = mockFetch((call) => {
      if (CSRF_OK(call)) {
        return jsonResponse(200, { token: 'csrf-token' });
      }
      return jsonResponse(
        200,
        {
          schemaVersion: 1,
          kind: 'mutation-result',
          operation: 'bulkUpsert',
          idempotency: {
            idempotencyKey: KEY,
            payloadHash: 'sha256:abc',
            completedAt: '2026-01-01T00:00:00Z',
            expiresAt: '2027-01-01T00:00:00Z',
          },
        },
        { 'Idempotency-Replayed': 'false' },
      );
    });
    const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
    const result = await api.bulkUpsert(
      'acme',
      'dev',
      '{"schemaVersion":1}',
      'application/vnd.i18n.canonical+json; schema=1',
      { idempotencyKey: KEY },
    );
    const upsertCall = calls.find((call) =>
      call.url.includes('/imports:upsert'),
    );
    expect(upsertCall).toBeDefined();
    // CRITICAL BUG 1 regression: the Content-Type must be the canonical
    // media type, not the application/json default.
    expect(upsertCall?.headers['content-type']).toBe(
      'application/vnd.i18n.canonical+json; schema=1',
    );
    expect(upsertCall?.headers['idempotency-key']).toBe(KEY);
    expect(upsertCall?.headers['x-i18n-csrf']).toBe('csrf-token');
    expect(result.replayed).toBe(false);
    expect(result.kind).toBe('mutation-result');
    expect(result.operation).toBe('bulkUpsert');
    expect(result.idempotencyKey).toBe(KEY);
    expect(result.payloadHash).toBe('sha256:abc');
  });

  it('bulkUpsert parses the idempotent-replay envelope on replay', async () => {
    const { fetchFn } = mockFetch((call) => {
      if (CSRF_OK(call)) {
        return jsonResponse(200, { token: 'csrf-token' });
      }
      return jsonResponse(
        200,
        {
          schemaVersion: 1,
          kind: 'idempotent-replay',
          operation: 'bulkUpsert',
          originalStatus: 200,
          record: {
            idempotencyKey: KEY,
            payloadHash: 'sha256:abc',
            completedAt: '2026-01-01T00:00:00Z',
            expiresAt: '2027-01-01T00:00:00Z',
          },
        },
        { 'Idempotency-Replayed': 'true' },
      );
    });
    const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
    const result = await api.bulkUpsert(
      'acme',
      'dev',
      '{}',
      'application/vnd.i18n.canonical+json; schema=1',
      { idempotencyKey: KEY },
    );
    expect(result.replayed).toBe(true);
    expect(result.kind).toBe('idempotent-replay');
    expect(result.originalStatus).toBe(200);
    expect(result.idempotencyKey).toBe(KEY);
  });

  it('bulkUpsert retries once on stale-CSRF 403 with the identical request', async () => {
    let upsertCalls = 0;
    const { fetchFn, calls } = mockFetch((call) => {
      if (CSRF_OK(call)) {
        return jsonResponse(200, { token: `csrf-${calls.length}` });
      }
      upsertCalls += 1;
      if (upsertCalls === 1) {
        return jsonResponse(403, errorBody(403, 'permission_denied'));
      }
      return jsonResponse(
        200,
        {
          schemaVersion: 1,
          kind: 'mutation-result',
          operation: 'bulkUpsert',
          idempotency: { idempotencyKey: KEY, payloadHash: 'h' },
        },
        { 'Idempotency-Replayed': 'false' },
      );
    });
    const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
    const result = await api.bulkUpsert(
      'acme',
      'dev',
      '{}',
      'application/vnd.i18n.canonical+json; schema=1',
      { idempotencyKey: KEY },
    );
    expect(result.kind).toBe('mutation-result');
    const upsertCallsList = calls.filter((call) =>
      call.url.includes('/imports:upsert'),
    );
    expect(upsertCallsList).toHaveLength(2);
    // The retry carries the SAME idempotency key and body.
    expect(upsertCallsList[0]?.headers['idempotency-key']).toBe(KEY);
    expect(upsertCallsList[1]?.headers['idempotency-key']).toBe(KEY);
    expect(upsertCallsList[0]?.body).toBe(upsertCallsList[1]?.body);
  });

  it('bulkUpsert classifies a 409 payload mismatch as ApiError', async () => {
    const { fetchFn } = mockFetch((call) => {
      if (CSRF_OK(call)) {
        return jsonResponse(200, { token: 'csrf-token' });
      }
      return jsonResponse(409, errorBody(409, 'idempotency_payload_mismatch'));
    });
    const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
    try {
      await api.bulkUpsert(
        'acme',
        'dev',
        '{}',
        'application/vnd.i18n.canonical+json; schema=1',
        { idempotencyKey: KEY },
      );
      expect.unreachable('should have thrown');
    } catch (error) {
      expect(error).toBeInstanceOf(ApiError);
      expect((error as ApiError).status).toBe(409);
      expect((error as ApiError).code).toBe('idempotency_payload_mismatch');
    }
  });

  it('bulkUpsert classifies a 410 expiry as ApiError', async () => {
    const { fetchFn } = mockFetch((call) => {
      if (CSRF_OK(call)) {
        return jsonResponse(200, { token: 'csrf-token' });
      }
      return jsonResponse(410, errorBody(410, 'idempotency_key_expired'));
    });
    const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
    try {
      await api.bulkUpsert(
        'acme',
        'dev',
        '{}',
        'application/vnd.i18n.canonical+json; schema=1',
        { idempotencyKey: KEY },
      );
      expect.unreachable('should have thrown');
    } catch (error) {
      expect(error).toBeInstanceOf(ApiError);
      expect((error as ApiError).status).toBe(410);
      expect((error as ApiError).code).toBe('idempotency_key_expired');
    }
  });
});

describe('P4-008 review client (DFF-004, API-008)', () => {
  const RECEIPT = `r1_${'A'.repeat(43)}`;
  const PREVIEW_BODY = {
    schemaVersion: 1,
    kind: 'diff-preview',
    receipt: RECEIPT,
    issuedAt: '2026-12-24T05:00:00.000Z',
    expiresAt: '2026-12-24T05:15:00.000Z',
    validitySeconds: 900,
    sourceContentRevision: '1',
    targetContentRevision: '2',
    structureRevision: '3',
    changeSetHash: 'sha256:abc',
    summary: { creations: 1, deletions: 0, modifications: 1, unchanged: 0 },
    details: [
      {
        namespaceSlug: 'app',
        translationKey: 'a.key',
        changeType: 'creation',
        values: [
          {
            locale: 'en',
            changeType: 'creation',
            sourceValue: 'Hello',
            targetValue: null,
            sourceValueRevision: '1',
            targetValueRevision: null,
          },
        ],
      },
    ],
    nextCursor: 'cursor-1',
  };

  it('previewDiff posts the declared basis with a fresh ULID key and parses the receipt session', async () => {
    const { fetchFn, calls } = mockFetch((call) => {
      if (CSRF_OK(call)) {
        return jsonResponse(200, { token: 'csrf-token' });
      }
      return jsonResponse(200, PREVIEW_BODY);
    });
    const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
    const outcome = await api.previewDiff(
      'acme',
      {
        sourceEnvironmentSlug: 'dev',
        targetEnvironmentSlug: 'prod',
        sourceContentRevision: '1',
        targetContentRevision: '2',
        structureRevision: '3',
      },
      { limit: 2 },
      { idempotencyKey: KEY },
    );
    expect(outcome.replayed).toBe(false);
    expect(outcome.receipt).toBe(RECEIPT);
    expect(outcome.summary?.creations).toBe(1);
    expect(outcome.details).toHaveLength(1);
    expect(outcome.nextCursor).toBe('cursor-1');
    const call = calls[1];
    expect(call?.method).toBe('POST');
    const url = new URL(call?.url ?? '');
    expect(url.pathname).toBe('/v1/applications/acme/diffs:preview');
    expect(url.searchParams.get('limit')).toBe('2');
    expect(call?.headers['idempotency-key']).toBe(KEY);
    expect(call?.headers['x-i18n-csrf']).toBe('csrf-token');
    expect(call?.headers['x-i18n-receipt']).toBeUndefined();
    expect(JSON.parse(call?.body ?? '')).toEqual({
      sourceEnvironmentSlug: 'dev',
      targetEnvironmentSlug: 'prod',
      sourceContentRevision: '1',
      targetContentRevision: '2',
      structureRevision: '3',
    });
  });

  it('a cursor continuation presents the receipt with a FRESH key', async () => {
    const { fetchFn, calls } = mockFetch((call) => {
      if (CSRF_OK(call)) {
        return jsonResponse(200, { token: 'csrf-token' });
      }
      return jsonResponse(200, { ...PREVIEW_BODY, kind: 'copy-preview' });
    });
    const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
    await api.previewPreviousCopy(
      'acme',
      'prod',
      {
        sourceContentRevision: '1',
        targetContentRevision: '2',
        structureRevision: '3',
      },
      { limit: 2, cursor: 'cursor-1' },
      { idempotencyKey: KEY, receipt: RECEIPT },
    );
    const call = calls[1];
    const url = new URL(call?.url ?? '');
    expect(url.pathname).toBe(
      '/v1/applications/acme/environments/prod/copy-previous:preview',
    );
    expect(url.searchParams.get('cursor')).toBe('cursor-1');
    expect(call?.headers['x-i18n-receipt']).toBe(RECEIPT);
    expect(call?.headers['idempotency-key']).toBe(KEY);
  });

  it('previewExactReplace sends the exact canonical bytes with the canonical media type', async () => {
    const { fetchFn, calls } = mockFetch((call) => {
      if (CSRF_OK(call)) {
        return jsonResponse(200, { token: 'csrf-token' });
      }
      return jsonResponse(200, {
        ...PREVIEW_BODY,
        kind: 'exact-replace-preview',
        desiredPayloadHash: 'sha256:def',
        sourceContentRevision: undefined,
      });
    });
    const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
    const bytes = '{"kind":"desired-state","schemaVersion":1}';
    const outcome = await api.previewExactReplace(
      'acme',
      'prod',
      bytes,
      {},
      { idempotencyKey: KEY },
    );
    expect(outcome.desiredPayloadHash).toBe('sha256:def');
    expect(outcome.sourceContentRevision).toBeNull();
    const call = calls[1];
    const url = new URL(call?.url ?? '');
    expect(url.pathname).toBe(
      '/v1/applications/acme/environments/prod/exact-replace:preview',
    );
    expect(call?.headers['content-type']).toBe(
      'application/vnd.i18n.canonical+json; schema=1',
    );
    expect(call?.body).toBe(bytes);
  });

  it('parses a replayed preview as receipt-less (receiptRedacted)', async () => {
    const { fetchFn } = mockFetch((call) => {
      if (CSRF_OK(call)) {
        return jsonResponse(200, { token: 'csrf-token' });
      }
      return jsonResponse(
        200,
        {
          schemaVersion: 1,
          kind: 'idempotent-replay',
          operation: 'previewDiff',
          originalStatus: 200,
          summary: {},
          record: {},
          resultExpired: false,
        },
        { 'Idempotency-Replayed': 'true' },
      );
    });
    const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
    const outcome = await api.previewDiff(
      'acme',
      {
        sourceEnvironmentSlug: 'dev',
        targetEnvironmentSlug: 'prod',
        sourceContentRevision: '1',
        targetContentRevision: '2',
        structureRevision: '3',
      },
      {},
      { idempotencyKey: KEY },
    );
    expect(outcome.replayed).toBe(true);
    expect(outcome.receipt).toBeNull();
    expect(outcome.originalStatus).toBe(200);
  });

  it('rejects a non-ULID preview key before any request', async () => {
    const { fetchFn, calls } = mockFetch((call) => {
      if (CSRF_OK(call)) {
        return jsonResponse(200, { token: 'csrf-token' });
      }
      return jsonResponse(200, PREVIEW_BODY);
    });
    const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
    await expect(
      api.previewDiff(
        'acme',
        {
          sourceEnvironmentSlug: 'dev',
          targetEnvironmentSlug: 'prod',
          sourceContentRevision: '1',
          targetContentRevision: '2',
          structureRevision: '3',
        },
        {},
        { idempotencyKey: 'not-a-ulid' },
      ),
    ).rejects.toMatchObject({ code: 'invalid_idempotency_key' });
    expect(calls).toHaveLength(0);
  });

  it('reviewValuePage sends the closed query set with the receipt header', async () => {
    const { fetchFn, calls } = mockFetch(() =>
      jsonResponse(200, {
        schemaVersion: 1,
        kind: 'diff-preview-value-page',
        application: 'acme',
        source: 'dev',
        target: 'prod',
        items: PREVIEW_BODY.details,
        nextCursor: null,
        sourceContentRevision: '1',
        targetContentRevision: '2',
        structureRevision: '3',
        changeSetHash: 'sha256:abc',
      }),
    );
    const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
    const page = await api.reviewValuePage(
      'acme',
      { source: 'dev', target: 'prod', limit: 2, cursor: 'cursor-1' },
      RECEIPT,
    );
    expect(page.items).toHaveLength(1);
    expect(page.nextCursor).toBeNull();
    const call = calls[0];
    expect(call?.method).toBe('GET');
    const url = new URL(call?.url ?? '');
    expect(url.pathname).toBe('/v1/applications/acme/diffs:preview/values');
    expect(url.searchParams.get('source')).toBe('dev');
    expect(url.searchParams.get('target')).toBe('prod');
    expect(url.searchParams.get('limit')).toBe('2');
    expect(url.searchParams.get('cursor')).toBe('cursor-1');
    expect(call?.headers['x-i18n-receipt']).toBe(RECEIPT);
  });

  it('reviewKeyPage and reviewExport hit their registered routes', async () => {
    const { fetchFn, calls } = mockFetch((call) => {
      const url = new URL(call.url);
      if (url.pathname.endsWith('/keys')) {
        return jsonResponse(200, {
          schemaVersion: 1,
          kind: 'diff-preview-key-page',
          application: 'acme',
          source: 'dev',
          target: 'prod',
          items: [],
          nextCursor: null,
          sourceContentRevision: '1',
          targetContentRevision: '2',
          structureRevision: '3',
          changeSetHash: 'sha256:abc',
        });
      }
      return jsonResponse(200, {
        schemaVersion: 1,
        kind: 'diff-preview-export',
        application: 'acme',
        source: 'dev',
        target: 'prod',
        locales: ['en'],
        namespaces: ['app'],
        summary: { creations: 1, deletions: 0, modifications: 0, unchanged: 0 },
        details: [],
        keys: [],
        sourceContentRevision: '1',
        targetContentRevision: '2',
        structureRevision: '3',
        changeSetHash: 'sha256:abc',
      });
    });
    const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
    await api.reviewKeyPage('acme', { source: 'dev', target: 'prod' }, RECEIPT);
    const document = await api.reviewExport(
      'acme',
      { source: 'dev', target: 'prod' },
      RECEIPT,
    );
    expect(document.locales).toEqual(['en']);
    const paths = calls.map((call) => new URL(call.url).pathname);
    expect(paths).toEqual([
      '/v1/applications/acme/diffs:preview/keys',
      '/v1/applications/acme/diffs:preview/export',
    ]);
    // The export route's closed query set carries no limit/cursor/order.
    const exportUrl = new URL(calls[1]?.url ?? '');
    expect([...exportUrl.searchParams.keys()].sort()).toEqual([
      'source',
      'target',
    ]);
  });

  it('applyPreviousCopy sends the canonical body with the receipt and key headers', async () => {
    const { fetchFn, calls } = mockFetch((call) => {
      if (CSRF_OK(call)) {
        return jsonResponse(200, { token: 'csrf-token' });
      }
      return jsonResponse(200, {
        schemaVersion: 1,
        kind: 'mutation-result',
        operation: 'applyPreviousCopy',
        result: { resourceType: 'environment' },
        idempotency: {},
        resultExpired: false,
      });
    });
    const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
    const body =
      '{"changeSetHash":"sha256:abc","kind":"copy-apply","schemaVersion":1,"sourceContentRevision":"1","structureRevision":"3","targetContentRevision":"2"}';
    const outcome = await api.applyPreviousCopy('acme', 'prod', body, {
      idempotencyKey: KEY,
      receipt: RECEIPT,
    });
    expect(outcome.replayed).toBe(false);
    expect(outcome.operation).toBe('applyPreviousCopy');
    const call = calls[1];
    const url = new URL(call?.url ?? '');
    expect(url.pathname).toBe(
      '/v1/applications/acme/environments/prod/copy-previous:apply',
    );
    expect(url.search).toBe('');
    expect(call?.headers['content-type']).toBe(
      'application/vnd.i18n.canonical+json; schema=1',
    );
    expect(call?.headers['x-i18n-receipt']).toBe(RECEIPT);
    expect(call?.headers['idempotency-key']).toBe(KEY);
    expect(call?.body).toBe(body);
  });

  it('applyExactReplace parses a replayed apply with the original status', async () => {
    const { fetchFn } = mockFetch((call) => {
      if (CSRF_OK(call)) {
        return jsonResponse(200, { token: 'csrf-token' });
      }
      return jsonResponse(
        200,
        {
          schemaVersion: 1,
          kind: 'idempotent-replay',
          operation: 'applyExactReplace',
          originalStatus: 200,
          summary: {},
          record: {},
          resultExpired: false,
        },
        { 'Idempotency-Replayed': 'true' },
      );
    });
    const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
    const outcome = await api.applyExactReplace('acme', 'prod', '{}', {
      idempotencyKey: KEY,
      receipt: RECEIPT,
    });
    expect(outcome.replayed).toBe(true);
    expect(outcome.originalStatus).toBe(200);
  });

  it('classifies the apply rejections through the standard error envelope', async () => {
    const { fetchFn } = mockFetch((call) => {
      if (CSRF_OK(call)) {
        return jsonResponse(200, { token: 'csrf-token' });
      }
      return jsonResponse(409, errorBody(409, 'receipt_stale'));
    });
    const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
    await expect(
      api.applyPreviousCopy('acme', 'prod', '{}', {
        idempotencyKey: KEY,
        receipt: RECEIPT,
      }),
    ).rejects.toMatchObject({ status: 409, code: 'receipt_stale' });
  });

  it('exportEnvironmentConditional maps 304 to notModified and 200 to a fresh snapshot', async () => {
    const { fetchFn, calls } = mockFetch((call) => {
      if (call.headers['if-none-match'] === '"etag-1"') {
        return new Response(null, { status: 304 });
      }
      return new Response('{"snapshot":true}', {
        status: 200,
        headers: {
          'Content-Type': 'application/vnd.i18n.canonical+json; schema=1',
          ETag: '"etag-2"',
          'Content-Revision': '5',
          'Structure-Revision': '3',
        },
      });
    });
    const api = createApiClient({ fetchFn, baseUrl: 'http://test' });
    const notModified = await api.exportEnvironmentConditional(
      'acme',
      'prod',
      'canonical-json',
      '"etag-1"',
    );
    expect(notModified.notModified).toBe(true);
    expect(notModified.result).toBeNull();
    const fresh = await api.exportEnvironmentConditional(
      'acme',
      'prod',
      'canonical-json',
      '"etag-stale"',
    );
    expect(fresh.notModified).toBe(false);
    expect(fresh.result?.etag).toBe('"etag-2"');
    expect(fresh.result?.contentRevision).toBe('5');
    const url = new URL(calls[0]?.url ?? '');
    expect(url.pathname).toBe('/v1/applications/acme/environments/prod/export');
    expect(calls[0]?.headers['if-none-match']).toBe('"etag-1"');
  });
});
