# syntax=docker/dockerfile:1

# ---- build -----------------------------------------------------------------
FROM golang:1.26.8-alpine AS build

WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY . .
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" \
        -o /out/releases-listen ./cmd/releases-listen

# ---- runtime ---------------------------------------------------------------
FROM alpine:3.22

RUN apk add --no-cache ca-certificates tzdata su-exec \
    && mkdir -p /data/Downloads/releases-listen

COPY deploy/docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh
COPY --from=build /out/releases-listen /usr/local/bin/releases-listen
RUN chmod 0755 /usr/local/bin/docker-entrypoint.sh /usr/local/bin/releases-listen

ENV HOME=/data
WORKDIR /data

EXPOSE 8787

HEALTHCHECK --interval=30s --timeout=5s --start-period=15s --retries=3 \
    CMD wget -q -O /dev/null http://127.0.0.1:8787/login || exit 1

# 以 root 启动仅用于修正 bind mount 属主，随后由入口脚本降权到 PUID:PGID。
ENTRYPOINT ["/usr/local/bin/docker-entrypoint.sh"]
CMD ["serve", "--listen", "0.0.0.0:8787", "--data-dir", "/data"]
