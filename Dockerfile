# ─── Stage 1: Frontend assets ────────────────────────────────────────────────
# USE_PREBUILT_WEB=1 (default for release dry-run): copy host-built web/dist.
# USE_PREBUILT_WEB=0: install deps with bun, build with real Node (vite), natively:
# the files are the same for every platform, and Vite can crash under QEMU.
ARG USE_PREBUILT_WEB=0
ARG NODE_BASE_IMAGE=node:22-alpine
ARG ALPINE_BASE_IMAGE=alpine:3.24
ARG GO_BASE_IMAGE=golang:1.27.5-alpine
ARG DISTROLESS_BASE_IMAGE=gcr.io/distroless/static-debian12:nonroot

FROM --platform=$BUILDPLATFORM ${NODE_BASE_IMAGE} AS web-from-source
WORKDIR /app/web
RUN npm install -g bun@1.3.14
COPY web/package.json web/bun.lock ./
RUN bun install --frozen-lockfile
COPY web/ ./
# The context may hold an older build. Without it, a failed build cannot pass.
RUN rm -rf dist src/lib/paraglide && npm run build && test -f dist/index.html

FROM ${ALPINE_BASE_IMAGE} AS web-from-context
COPY web/dist /app/web/dist
RUN test -f /app/web/dist/index.html

FROM web-from-source AS web-builder-0
FROM web-from-context AS web-builder-1
FROM web-builder-${USE_PREBUILT_WEB} AS web-builder

# ─── Stage 2: Build Go binary ────────────────────────────────────────────────
# Wait for web-builder before go mod download so BuildKit does not run both
# heavy stages in parallel (peak RAM spike → BuildKit EOF on Colima/low-memory hosts).
# Run the compiler natively to avoid QEMU failures during module loading and
# compilation; GOOS/GOARCH below still produce the requested target binary.
FROM --platform=$BUILDPLATFORM ${GO_BASE_IMAGE} AS go-builder

# Multi-arch: inherit BuildKit's automatic TARGETOS/TARGETARCH. Never give
# them defaults here: a default replaces the --platform value, so every
# platform would get the same (amd64) binary. BuildKit (docker build since
# Docker 23, and buildx) always sets them; if they are ever empty, GOOS=/GOARCH=
# fall back to the Go toolchain's native target, which is still correct.
# Guarded by scripts/release/check-dockerfile-arch-args.sh.
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev

RUN apk add --no-cache git
WORKDIR /app
COPY --from=web-builder /app/web/dist ./web/dist
COPY go.mod go.sum ./
RUN go mod download && go mod verify
COPY . .
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} GOMAXPROCS=2 \
    go build -trimpath \
      -ldflags="-s -w -X github.com/fiztoz/uptime-phoenix/internal/version.Version=${VERSION}" \
      -o /uptime-phoenix ./cmd/app && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} GOMAXPROCS=2 go build -trimpath \
      -ldflags="-s -w -X github.com/fiztoz/uptime-phoenix/internal/version.Version=${VERSION}" \
      -o /uptime-phoenix-api ./cmd/api && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} GOMAXPROCS=2 go build -trimpath \
      -ldflags="-s -w -X github.com/fiztoz/uptime-phoenix/internal/version.Version=${VERSION}" \
      -o /uptime-phoenix-worker ./cmd/worker

# ─── Stage 3: Final image (distroless, ~25 MB) ──────────────────────────────
# distroless/static has no /usr/share/zoneinfo. Maintenance cron loads IANA
# zones from the database embedded by time/tzdata in cmd/app and cmd/worker.
FROM ${DISTROLESS_BASE_IMAGE}
ARG VERSION=dev
LABEL org.opencontainers.image.title="Uptime Phoenix" \
      org.opencontainers.image.description="Self-hosted K8s-native monitoring" \
      org.opencontainers.image.source="https://github.com/fiztoz/uptime-phoenix" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.vendor="Uptime Phoenix"
COPY --from=go-builder /uptime-phoenix /uptime-phoenix
EXPOSE 3000
USER 65532
# Phase 3: MODE=api|worker|all (default all = single-pod). Set via Helm/env.
ENV MODE=all
ENTRYPOINT ["/uptime-phoenix"]
