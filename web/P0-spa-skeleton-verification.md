# Phase 0 SPA skeleton verification

**Date:** 2026-12-22  
**Scope:** Minimal React + TypeScript History API shell, generated Vite assets, and the Go embed/static-file boundary. This is skeleton evidence only. It does not mark a plan checkbox complete and does not claim CLT-001, CLT-006, ARC-002, or Phase 0 completion.

## Implemented boundary

- English navigation and client rendering for `/`, `/health`, and `/applications`, plus an escaped not-found view.
- Native links, modified-click preservation, History API `pushState`/`popstate`, a skip link, semantic landmarks, accessible names, current-page notation, visible focus, and route-heading focus after navigation.
- A small Unicode/RTL fixture rendered with `lang="ar"` and `dir="rtl"`; status text is explicit rather than color-only.
- No router, CSS framework, component framework, production Node server, fixed development port, or new dependency was added.
- `internal/spaassets.Handler` serves GET/HEAD files with explicit content types, security headers, `no-cache` for HTML/unfingerprinted files, and immutable caching only for fingerprinted `/assets/` files. Extensionless client routes fall back to `index.html`; asset, `/v1`, `/healthz`, and `/readyz` misses do not. Non-canonical paths are rejected.
- `cmd/server/spa.NewHandler() (http.Handler, error)` is the server integration interface. `cmd/server/spa.Files() (fs.FS, error)` exposes the embedded root for artifact checks.

## Reproducible production build

From the repository root:

```bash
npm --prefix web run build:embedded
```

This runs `tsc --noEmit && vite build`, then executes `web/spa/build-embedded.mjs`. The script validates the generated HTML entry, removes only the previous generated `cmd/server/spa/dist`, and copies the actual `web/dist` output there. Bundle files are not hand-edited.

Final build result: exit 0; Vite 8.4.5 transformed 18 modules and produced:

```text
web/dist/index.html                   0.51 kB │ gzip:  0.31 kB
web/dist/assets/index-BFv4N7oS.css    0.83 kB │ gzip:  0.48 kB
web/dist/assets/index-C9zVzlGb.js   222.08 kB │ gzip: 69.51 kB
```

The same generated files were copied to:

```text
cmd/server/spa/dist/index.html
cmd/server/spa/dist/assets/index-BFv4N7oS.css
cmd/server/spa/dist/assets/index-C9zVzlGb.js
```

`cmd/server/spa/dist/index.html` contains `<div id="root"></div>` and references the generated `/assets/index-C9zVzlGb.js` and `/assets/index-BFv4N7oS.css`. Inspection of the generated JS found the Unicode fixture, Arabic RTL fixture, application route, and not-found route. Two consecutive production builds emitted the same filenames and sizes.

## Exact final verification commands and results

Commands were run from `web/` unless the command explicitly uses `--prefix` or the Go package paths; Go commands were run from the repository root.

| Command                                                                                                                                                                                                                      | Result                                                                                             |
| ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | -------------------------------------------------------------------------------------------------- |
| `npm test`                                                                                                                                                                                                                   | Exit 0; 2 test files and 19 tests passed with Vitest 5.1.2.                                        |
| `npm run typecheck`                                                                                                                                                                                                          | Exit 0; strict `tsc --noEmit` passed, including `noUncheckedIndexedAccess`.                        |
| `npm run lint`                                                                                                                                                                                                               | Exit 0; the repository's honest lint script is `tsc --noEmit`, not an ESLint claim.                |
| `npx prettier --write index.html package.json tsconfig.json vite.config.ts vitest.config.ts spa/App.tsx spa/main.tsx spa/router.ts spa/content.ts spa/styles.css spa/App.test.tsx spa/router.test.ts spa/build-embedded.mjs` | Exit 0; only owned web source/configuration files were formatted.                                  |
| `npx prettier --check index.html package.json tsconfig.json vite.config.ts vitest.config.ts spa/App.tsx spa/main.tsx spa/router.ts spa/content.ts spa/styles.css spa/App.test.tsx spa/router.test.ts spa/build-embedded.mjs` | Exit 0; all matched files use Prettier code style.                                                 |
| `npm run format:check`                                                                                                                                                                                                       | Exit 0; the full existing web formatting check passed. This was read-only for other owners' files. |
| `npm run build:embedded`                                                                                                                                                                                                     | Exit 0; strict typecheck, production Vite build, entry validation, and reproducible copy passed.   |
| `GOFLAGS=-mod=readonly go test -run '^$' ./cmd/server/spa ./internal/spaassets`                                                                                                                                              | Exit 0; both packages compiled with the generated embed present (`[no tests to run]`).             |
| `GOFLAGS=-mod=readonly go test ./cmd/server/spa ./internal/spaassets`                                                                                                                                                        | Exit 0; all embed, content-type, cache, fallback, traversal, method, and HEAD tests passed.        |
| `GOFLAGS=-mod=readonly go test ./cmd/server`                                                                                                                                                                                 | Exit 0; the existing, not-yet-integrated server placeholder tests still pass.                      |

`npm ci` was not needed because no dependency or lockfile change was made; `web/package-lock.json` remains unchanged. No server or fixed-port development process was started.

## Artifact identity

`sha256sum web/dist/index.html cmd/server/spa/dist/index.html web/dist/assets/* cmd/server/spa/dist/assets/*` produced these pairwise-identical hashes:

```text
8e03038bd5fb91abb7993c88f36c7da9ec49bd81b64e95f0f5566bba322d9f1b  index.html
efbf2a6db213bcb6859c10b4f95cded1383068bfecd69c01287962fb06767c36  assets/index-BFv4N7oS.css
e889032aa079b7b7a11f5c3bdd1b39f82338bbc35c280581f52674dc5057a424  assets/index-C9zVzlGb.js
```

## De Morgan lint follow-up

`internal/spaassets/assets.go` now expresses the cleaned-path rejection as `cleaned != value && (!strings.HasSuffix(value, "/") || cleaned+"/" != value)`, which is De Morgan-equivalent to the previous nested negation. The rejection table also covers `/../`, exercising the trailing-slash branch.

Final follow-up results:

| Command                                                                               | Result                                                              |
| ------------------------------------------------------------------------------------- | ------------------------------------------------------------------- |
| `.tmp/tools/golangci-lint run --config .github/golangci.yml ./internal/spaassets/...` | Exit 0; `0 issues`.                                                 |
| `GOFLAGS=-mod=readonly go test ./cmd/server/spa ./internal/spaassets`                 | Exit 0; all tests passed, including the added path case.            |
| `GOFLAGS=-mod=readonly go test -run '^$' ./cmd/server/spa ./internal/spaassets`       | Exit 0; both packages compiled.                                     |
| `npm test`                                                                            | Exit 0; 2 files and 19 tests passed.                                |
| `npm run typecheck`                                                                   | Exit 0.                                                             |
| `npm run build:embedded`                                                              | Exit 0; the same three artifact filenames and sizes were generated. |

The post-build HTML/CSS/JS SHA-256 hashes are unchanged from the artifact identity section, and `git diff --no-index -- web/dist cmd/server/spa/dist` exited 0 with no differences.

## Remaining integration needs (other owners)

1. **`cmd/server` owner:** import `cmd/server/spa`, call `spa.NewHandler()`, handle its error during composition, and mount the returned handler at the root GET/HEAD route instead of `GET /{$}`/`handleSPAPlaceholder`. Keep the more specific `/healthz`, `/readyz`, and future `/v1/` routes. Remove the old `_ "embed"` import, `spaIndex`, and placeholder handler, and replace `TestEmbeddedSPAPlaceholder` with integrated production-asset/reload tests. Update the readiness reason only when the real integration exists.
2. **Legacy placeholder compatibility:** `cmd/server/spa/index.html` remains temporarily because the forbidden `cmd/server/http.go` still has `//go:embed spa/index.html` and `http_test.go` still expects its placeholder text. The new production package embeds only `cmd/server/spa/dist`. Removing the legacy file before the server-owner change would break compilation, so it is an explicit integration step, not silently claimed as replaced.
3. **Makefile owner:** make development/release builds run or verify `npm --prefix web run build:embedded` before compiling the server; add `npm test` and the production build to web verification. Extend Go formatting beyond `./cmd/server` so `./cmd/server/spa` and `./internal/spaassets` are included. The existing `scripts/build/go-packages.sh` discovers both new packages automatically.
4. **Dockerfile/release owner:** add `COPY internal ./internal` (required by the new SPA package and already required by existing storage drivers). Use a pinned Node 24.24.0 build stage running `npm ci` and `npm run build:embedded`, then copy the generated dist into the Go build, or explicitly verify the reviewed generated dist against a fresh web build. Production runtime still needs no Node.js.
5. **Verification/architecture owners:** compare a clean embedded copy with a fresh Vite build, inspect the final Go binary/container, and exercise `/`, `/health`, `/applications`, and an unknown client route on actual server reload. Reconcile the stale placeholder statements in `scripts/build/README.md`. Full translation/admin workflows, automated and manual WCAG acceptance, and clean-node ARC-002/CLT-001/CLT-006 certification remain later work.
