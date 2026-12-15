# Control plane (drover server). Static Go binary on a minimal alpine.
# The worker is NOT containerized here (it needs git, gh, Claude Code, logins).
#
#   docker build --build-arg VERSION=$(git describe --tags --always) -t drover .
#   docker buildx build --platform linux/amd64,linux/arm64 -t drover .
#
# See deploy/docker/ for the compose setup.

ARG GO_VERSION=1.27.1
ARG ALPINE_VERSION=3.22

# Build on the native platform and cross-compile (no QEMU needed for Go).
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
ARG VERSION=dev
ARG TARGETOS=linux
ARG TARGETARCH
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X github.com/joaovescudero/drover/internal/worker.Version=${VERSION}" \
      -o /out/drover ./cmd/drover
# Worker binaries the server distributes (workers update themselves from
# GET /api/worker/binary/{os}/{arch}; see README "Atualização dos workers").
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    for t in darwin/arm64 darwin/amd64 linux/amd64 linux/arm64; do \
      os=${t%/*}; arch=${t#*/}; \
      CGO_ENABLED=0 GOOS=$os GOARCH=$arch \
      go build -trimpath -ldflags "-s -w -X github.com/joaovescudero/drover/internal/worker.Version=${VERSION}" \
        -o /out/workers/drover-$os-$arch ./cmd/drover || exit 1; \
    done

FROM alpine:${ALPINE_VERSION}
# git + openssh-client: server.yaml projects_source (configs from a git repo).
RUN apk add --no-cache ca-certificates tzdata git openssh-client \
 && addgroup -S -g 10001 drover \
 && adduser -S -D -H -u 10001 -G drover -h /data drover \
 && mkdir -p /data /config /projects \
 && chown 10001:10001 /data && chmod 0700 /data
COPY --from=build /out/drover /usr/local/bin/drover
COPY --from=build /out/workers/ /usr/local/share/drover/workers/
# A named volume mounted here inherits the 10001 ownership set above.
VOLUME /data
USER 10001:10001
EXPOSE 7420
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
  CMD wget -qO- http://127.0.0.1:7420/healthz >/dev/null || exit 1
ENTRYPOINT ["drover"]
CMD ["server", "-c", "/config/server.yaml"]
