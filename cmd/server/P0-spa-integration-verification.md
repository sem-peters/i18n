# Phase 0 production SPA integration verification

Date: 2026-12-22

## Integration changes

- `cmd/server/http.go` now constructs `cmd/server/spa.NewHandler()` and
  propagates construction errors. The production handler is mounted at the
  GET catch-all; Go ServeMux GET patterns also serve HEAD. Specific
  `/healthz` and `/readyz` routes remain dominant, health-subtree misses return
  404, and more-specific future `/v1` routes take precedence over the SPA.
- `cmd/server/main.go` propagates HTTP handler construction errors during
  startup.
- `cmd/server/http_test.go` and `main_test.go` cover the production index,
  GET/HEAD client-route reloads, generated assets, API/asset/health misses,
  future API precedence, readiness, and timeout defaults.
- Legacy `cmd/server/spa/index.html` and its embed/placeholder handler were
  removed after the updated composition compiled.
- `npm --prefix web run build:embedded` regenerated the embedded distribution;
  no generated file was hand-edited.

Readiness intentionally remains HTTP 503 with:

```json
{"status":"not_ready","reason":"storage and migrations are not wired into the server"}
```

The production SPA is no longer listed as missing. Storage and migrations have
not been composed into this server yet.

## Go verification

```text
go test -count=1 ./cmd/server/... ./internal/spaassets
ok  	github.com/sempeters/i18n/cmd/server	0.002s
ok  	github.com/sempeters/i18n/cmd/server/spa	0.002s
ok  	github.com/sempeters/i18n/internal/spaassets	0.002s
```

```text
go test -race -count=1 ./cmd/server/... ./internal/spaassets
ok  	github.com/sempeters/i18n/cmd/server	1.013s
ok  	github.com/sempeters/i18n/cmd/server/spa	1.012s
ok  	github.com/sempeters/i18n/internal/spaassets	1.008s
```

```text
go vet ./cmd/server/... ./internal/spaassets
```

Exit code 0; no output.

```text
.tmp/tools/golangci-lint run --config .github/golangci.yml ./cmd/server/... ./internal/spaassets
0 issues.
```

## Embedded build comparison

```text
npm --prefix web run build:embedded
```

Passed TypeScript and Vite production build (18 modules), then copied the
production output to `cmd/server/spa/dist`.

```text
diff -r web/dist cmd/server/spa/dist
```

Exit code 0; the directories are identical.

```text
go build -buildvcs=false -trimpath -o /tmp/opencode/i18n-server ./cmd/server
```

Exit code 0.

## Runtime smoke

The compiled binary was started on `127.0.0.1:18080`. The smoke checked
liveness, `/`, `/health`, `/applications`, an extensionless unknown route, a
generated JavaScript asset, readiness, `/v1/applications`, and a health miss:

```text
{"status":"ok","version":"dev"}
binary smoke passed: liveness, production SPA routes, asset, readiness, and misses
```

Docker `29.10.2` was available. This command succeeded:

```text
docker build -f scripts/build/Dockerfile -t i18n-phase0-spa-smoke .
```

The resulting container was run on `127.0.0.1:18081` and passed the same
checks:

```text
{"status":"ok","version":"dev"}
container smoke passed: liveness, production SPA routes, asset, readiness, and misses
```

The smoke container and image were removed after verification.

## Other-owner integration notes

- No Makefile edit was needed: the current Makefile already has
  `build-server: web-build-embedded` and runs `build:embedded` in its web test
  path.
- No Dockerfile edit was needed: the supplied multi-stage Dockerfile already
  builds and compares the web output, copies it into the Go build, and produces
  a distroless runtime image. The actual build and container smoke passed.
- No web source, storage, Makefile, or Dockerfile files were edited.
- Storage and migrations still need their own server composition work before
  readiness can become ready. This report is scoped to the SPA integration and
  does not claim a full-repository test pass.
