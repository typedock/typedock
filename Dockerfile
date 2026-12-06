# syntax=docker/dockerfile:1

FROM golang:1.27-alpine AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG VERSION=dev
RUN CGO_ENABLED=0 go build \
    -trimpath \
    -ldflags="-s -w -X github.com/typedock/typedock/internal/core.Version=${VERSION}" \
    -o /out/typedock .

FROM alpine:3.21

RUN apk add --no-cache ca-certificates tzdata \
    && addgroup -g 1000 -S typedock \
    && adduser -u 1000 -S -G typedock typedock

WORKDIR /app

COPY --from=builder /out/typedock /app/typedock
COPY --chown=typedock:typedock public/admin /app/public/admin
COPY --chown=typedock:typedock themes /app/themes
COPY --chown=typedock:typedock plugins /app/plugins
COPY --chown=typedock:typedock embeds /app/embeds

RUN mkdir -p /app/storage/backups /app/storage/cache /app/storage/logs /app/storage/sessions /app/public/uploads \
    && chown -R typedock:typedock /app

USER typedock

ENV TYPEDOCK_HTTP_ADDR=":8080" \
    TYPEDOCK_DATA_DIR="/app/storage" \
    TYPEDOCK_PUBLIC_DIR="/app/public" \
    TYPEDOCK_THEMES_DIR="/app/themes" \
    TYPEDOCK_PLUGINS_DIR="/app/plugins" \
    TYPEDOCK_EMBEDS_DIR="/app/embeds"

EXPOSE 8080

VOLUME ["/app/storage", "/app/public/uploads"]

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD wget -qO- http://127.0.0.1:8080/healthz >/dev/null || exit 1

ENTRYPOINT ["/app/typedock"]
CMD ["-root", "/app"]
