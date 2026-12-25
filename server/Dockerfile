# Build context: repository root (the image also builds the agent binaries
# that the server hands to its installer).
# Compile natively on the build host for the target platform (no QEMU emulation).
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine3.24@sha256:73ccbb50bd7aee45389a12248d61e76f144a841429551fd6208201b535b09868 AS builder
# Every ARG joins the cache key of the steps after it, so the downloads come first
# and TARGETARCH last: the agents are then built once, not once per platform.
WORKDIR /src
COPY agent/go.mod agent/go.sum agent/
COPY server/go.mod server/go.sum server/
RUN go -C agent mod download && go -C server mod download

ARG VERSION=dev
# Public half of the release signing key, compiled into the agents; the
# private half is the build secret agent_signing_key (CD only).
ARG AGENT_PUBKEY=
WORKDIR /src/agent
COPY agent/ ./
RUN --mount=type=secret,id=agent_signing_key \
    BUILT=$(date +%s); \
    for arch in amd64 arm64; do \
      CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath \
        -ldflags "-s -w -X main.Version=${VERSION} -X main.buildUnix=${BUILT} -X main.trustedPubKeyBuild=${AGENT_PUBKEY}" \
        -o /out/agents/rpatch-agent-linux-$arch ./cmd/rpatch-agent || exit 1; \
    done; \
    if [ -s /run/secrets/agent_signing_key ]; then \
      [ "$(go run ./cmd/rpatch-sign -key /run/secrets/agent_signing_key -pub)" = "${AGENT_PUBKEY}" ] \
        || { echo "AGENT_PUBKEY does not match the signing key" >&2; exit 1; }; \
      for arch in amd64 arm64; do \
        go run ./cmd/rpatch-sign -key /run/secrets/agent_signing_key -version "${VERSION}" -built "${BUILT}" \
          -arch $arch /out/agents/rpatch-agent-linux-$arch || exit 1; \
      done; \
    elif [ -n "${AGENT_PUBKEY}" ]; then \
      echo "AGENT_PUBKEY is set but the agent_signing_key secret is missing" >&2; exit 1; \
    else echo "No agent signing key: agents cannot self-update from this image"; fi

WORKDIR /src/server
COPY server/ ./
ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -trimpath -ldflags "-s -w -X main.Version=${VERSION}" -o /out/rpatch-server ./cmd/rpatch-server

FROM alpine:3.25.1@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e
LABEL org.opencontainers.image.source=https://github.com/arumes31/rpatch
RUN apk add --no-cache --upgrade 'busybox>=1.38.0-r13' 'busybox-binsh>=1.38.0-r13' 'ssl_client>=1.38.0-r13'
WORKDIR /app
COPY --from=builder /out/rpatch-server .
COPY --from=builder /out/agents/ ./agents/

# Run as an unprivileged user.
USER 65532:65532
EXPOSE 8080
# busybox wget; HTTPS when the server terminates TLS itself (cert not checked on loopback).
HEALTHCHECK --interval=30s --timeout=5s --start-period=30s --retries=3 \
  CMD s=http; [ -n "$TLS_CERT_FILE" ] && s=https; wget -q -O /dev/null --no-check-certificate "$s://127.0.0.1:${PORT:-8080}/health" || exit 1
CMD ["./rpatch-server"]
