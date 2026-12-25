# NimbusDb server image: one static binary on Alpine, which brings CA certificates and a shell for debugging.
#
#   docker build --build-arg VERSION=v1.2.3 .      release-like build
#   docker build --build-arg COVER=1 .             server that records statement coverage into GOCOVERDIR
#
# Podman drops HEALTHCHECK unless told otherwise: podman build --format docker .

# The builder runs on the build machine's own architecture and cross-compiles, which is much faster than emulation.
FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS builder
WORKDIR /src

# Dependencies change less often than code, so they get their own layer.
COPY go.mod go.sum ./
RUN go mod download

COPY . .
ARG TARGETOS TARGETARCH
ARG VERSION=dev COMMIT=unknown BUILD_DATE=unknown
ARG COVER=
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath ${COVER:+-cover -coverpkg=./...} \
    -ldflags="-s -w -X NimbusDb/version.Version=$VERSION -X NimbusDb/version.Commit=$COMMIT -X NimbusDb/version.BuildDate=$BUILD_DATE" \
    -o /nimbusdb .

# No RUN below: the image for another architecture is then built without emulation.
FROM docker.io/library/alpine:3.25.1@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e
# Owned by root: the runtime user can run the server but not replace it.
COPY --from=builder /nimbusdb /usr/local/bin/nimbusdb

# Numeric, so Kubernetes can verify runAsNonRoot.
USER 65532:65532
WORKDIR /

EXPOSE 8080

# Written as a shell command, so that HEALTH_PORT is read when the container runs.
HEALTHCHECK --interval=30s --timeout=3s --start-period=10s --retries=3 \
    CMD wget -q -O /dev/null "http://127.0.0.1:${HEALTH_PORT:-8080}/health"

ENTRYPOINT ["/usr/local/bin/nimbusdb"]

ARG VERSION=dev COMMIT=unknown BUILD_DATE=unknown
LABEL org.opencontainers.image.title="NimbusDb" \
      org.opencontainers.image.description="Database on object storage, spoken to over NATS" \
      org.opencontainers.image.source="https://github.com/connectionloops/nimbusdb" \
      org.opencontainers.image.licenses="MIT" \
      org.opencontainers.image.version="$VERSION" \
      org.opencontainers.image.revision="$COMMIT" \
      org.opencontainers.image.created="$BUILD_DATE"
