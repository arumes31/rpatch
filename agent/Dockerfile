# Compile natively on the build host for the target platform (no QEMU emulation).
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine3.24@sha256:73ccbb50bd7aee45389a12248d61e76f144a841429551fd6208201b535b09868 AS builder
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download

COPY . .
ARG VERSION=dev
ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -trimpath -ldflags "-s -w -X main.Version=${VERSION}" -o rpatch-agent ./cmd/rpatch-agent


# The agent manages host packages and therefore runs as root.
FROM alpine:3.25.1@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e
LABEL org.opencontainers.image.source=https://github.com/arumes31/rpatch
RUN apk add --no-cache --upgrade 'busybox>=1.38.0-r13' 'busybox-binsh>=1.38.0-r13' 'ssl_client>=1.38.0-r13'
WORKDIR /app
COPY --from=builder /app/rpatch-agent .

# Healthy while the agent is connected: its last heartbeat is at most 60 s old.
# Ten retries: a restart of the server must not mark every agent unhealthy.
HEALTHCHECK --interval=30s --timeout=5s --start-period=30s --retries=10 \
  CMD ["./rpatch-agent", "--status"]
CMD ["./rpatch-agent"]
