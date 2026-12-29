# syntax=docker/dockerfile:1.7

# The SideChat server, in Go (server-go/). The TypeScript server.ts is kept
# in the repo until the Go server has run in production for a week.
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY server-go/go.mod server-go/go.sum ./
RUN go mod download
COPY server-go/ ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /sidechat .

FROM alpine:3 AS runtime
WORKDIR /app

# Operator tooling for the container console plus the requested network
# utilities. bash gives a predictable shell; bind-tools provides dig/nslookup;
# iputils provides a ping binary that works for non-root users once we set the
# net_raw capability on it. The bun user (uid/gid 1000) matches the owner of
# existing data volumes from the Bun image.
RUN apk add --no-cache bash curl bind-tools iputils libcap \
 && setcap cap_net_raw+ep /bin/ping \
 && addgroup -g 1000 bun && adduser -D -u 1000 -G bun bun \
 && mkdir -p /var/sidechat/archives /var/sidechat/files \
 && chown -R bun:bun /var/sidechat

COPY --from=build /sidechat /usr/local/bin/sidechat
COPY --chown=bun:bun package.json ./
COPY --chown=bun:bun static ./static
COPY --chown=bun:bun install ./install
COPY --chown=bun:bun docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh
RUN chmod 755 /usr/local/bin/docker-entrypoint.sh

# Build-time SHA stamp (set via --build-arg BUILD_SHA=<short-sha>).
# Server reads /app/version.txt at startup and exposes it via /version
# and /install/version so clients can detect they're behind.
ARG BUILD_SHA=unknown
RUN echo "${BUILD_SHA}" > /app/version.txt

USER bun

ENV PORT=3000 \
    DB_PATH=/var/sidechat/sidechat.db \
    ARCHIVE_DIR=/var/sidechat/archives \
    FILES_DIR=/var/sidechat/files \
    ADMIN_USER=admin

EXPOSE 3000 2222
VOLUME ["/var/sidechat"]

HEALTHCHECK --interval=30s --timeout=3s --start-period=5s \
  CMD wget -qO- http://127.0.0.1:${PORT}/health || exit 1

ENTRYPOINT ["docker-entrypoint.sh"]
CMD ["sidechat"]
