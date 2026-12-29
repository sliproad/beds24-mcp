# syntax=docker/dockerfile:1

# ---------------------------------------------------------------------------
# Stage 1: build the program.
#
# The result is one file with no dependencies: CGO_ENABLED=0 leaves out
# everything that would need C libraries at run time (the SQLite driver used
# here is written in Go for exactly this reason).
# ---------------------------------------------------------------------------
# The exact Go version comes from go.mod. If this image is older than that,
# the go command fetches the right one itself before it builds.
FROM golang:1.27-alpine AS build
WORKDIR /src

# Download dependencies first, in their own layer. Docker reuses the layer
# until go.mod or go.sum change, so most builds skip the download.
COPY go.mod go.sum ./
RUN go mod download && go mod verify

COPY cmd ./cmd
COPY internal ./internal

# VERSION ends up in /healthz and in the logs:
#   docker build --build-arg VERSION=$(git rev-parse --short HEAD) .
ARG VERSION=dev
# -trimpath removes local folder names from the binary; -s -w drop debug
# tables that are of no use in production and make the file smaller.
RUN CGO_ENABLED=0 go build -trimpath \
        -ldflags "-s -w -X main.version=${VERSION}" \
        -o /out/beds24-mcp ./cmd/beds24-mcp

# ---------------------------------------------------------------------------
# Stage 2: the image that runs.
#
# It holds the program, root certificates (to verify api.beds24.com and the
# sites of the apps that connect) and a tool to drop root. No compiler, no
# source code.
# ---------------------------------------------------------------------------
FROM alpine:3.25
RUN apk add --no-cache ca-certificates su-exec \
    && addgroup -S app && adduser -S -G app -H -s /sbin/nologin app

COPY --from=build /out/beds24-mcp /usr/local/bin/beds24-mcp
COPY deploy/entrypoint.sh /usr/local/bin/entrypoint.sh

# Defaults for running in a container. PUBLIC_URL and ENCRYPTION_KEY must
# come from outside; the server refuses to start without the key.
ENV PORT=8080 \
    DATABASE_PATH=/data/beds24-mcp.db
EXPOSE 8080

# For `docker run`. Fly.io uses its own check, defined in fly.toml.
HEALTHCHECK --interval=30s --timeout=3s --start-period=5s \
    CMD wget -q -O /dev/null "http://127.0.0.1:${PORT}/healthz" || exit 1

# The script starts as root only to make /data writable, then runs the
# server as the user "app". See deploy/entrypoint.sh.
ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
CMD ["/usr/local/bin/beds24-mcp"]
