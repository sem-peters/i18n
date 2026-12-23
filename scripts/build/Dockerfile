# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM node:24.24.0 AS web-build
WORKDIR /src
COPY web/package.json web/package-lock.json ./web/
RUN test "$(node --version)" = "v24.24.0" \
    && test "$(npm --version)" = "11.21.3" \
    && npm --prefix web ci --no-audit --no-fund
COPY web/index.html web/tsconfig.json web/vite.config.ts web/vitest.config.ts ./web/
COPY web/spa ./web/spa
RUN npm --prefix web run build:embedded \
    && test -s cmd/server/spa/dist/index.html \
    && diff -r web/dist cmd/server/spa/dist

FROM --platform=$BUILDPLATFORM golang:1.27.5 AS build
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN rm -rf cmd/server/spa/dist
COPY --from=web-build /src/cmd/server/spa/dist ./cmd/server/spa/dist
RUN test -s cmd/server/spa/dist/index.html \
    && CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build \
    -buildvcs=false \
    -trimpath \
    -ldflags "-s -w -buildid= -X main.version=${VERSION}" \
    -o /out/i18n-server \
    ./cmd/server

FROM gcr.io/distroless/static-debian13:nonroot
ARG VERSION=dev
LABEL org.opencontainers.image.title="i18n-server" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.licenses="Apache-2.0"
ENV I18N_HTTP_ADDR=0.0.0.0:8080
COPY --from=build /out/i18n-server /i18n-server
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/i18n-server"]
