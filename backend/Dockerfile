# ----- 多阶段构建：构建 4 个独立二进制并打入同一镜像 -----
FROM golang:1.24-alpine AS builder

ENV CGO_ENABLED=0 GOOS=linux GOARCH=amd64

WORKDIR /src

RUN apk add --no-cache git ca-certificates tzdata

COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG VERSION=dev
ARG BUILD_TIME=unknown

RUN go build -trimpath -ldflags="-s -w \
        -X github.com/kleinai/backend/pkg/version.Build=${VERSION} \
        -X github.com/kleinai/backend/pkg/version.Time=${BUILD_TIME}" \
    -o /out/api    ./cmd/api  && \
    go build -trimpath -ldflags="-s -w \
        -X github.com/kleinai/backend/pkg/version.Build=${VERSION}" \
    -o /out/admin  ./cmd/admin && \
    go build -trimpath -ldflags="-s -w \
        -X github.com/kleinai/backend/pkg/version.Build=${VERSION}" \
    -o /out/openai ./cmd/openai && \
    go build -trimpath -ldflags="-s -w \
        -X github.com/kleinai/backend/pkg/version.Build=${VERSION}" \
    -o /out/worker ./cmd/worker && \
    go build -trimpath -ldflags="-s -w" \
    -o /out/chatgpt-refresh-token ./cmd/chatgpt-refresh-token

# ----- 运行阶段：Alpine · entrypoint 修复挂载卷权限后降权运行 -----
# 需要 /bin/sh + wget 支持 compose healthcheck，su-exec 用于保持应用非 root 运行。
FROM alpine:3.21

WORKDIR /app

RUN apk add --no-cache ca-certificates tzdata wget su-exec && \
    mkdir -p /app/logs /app/storage/public && \
    chown -R 65532:65532 /app/logs /app/storage

COPY --from=builder /out/api                            /app/api
COPY --from=builder /out/admin                          /app/admin
COPY --from=builder /out/openai                         /app/openai
COPY --from=builder /out/worker                         /app/worker
COPY --from=builder /out/chatgpt-refresh-token          /app/chatgpt-refresh-token
COPY --from=builder /src/configs                        /app/configs
COPY docker-entrypoint.sh                               /app/docker-entrypoint.sh

RUN chmod +x /app/docker-entrypoint.sh

ENV TZ=Asia/Shanghai

EXPOSE 17180 17188 17200 1455

ENTRYPOINT ["/app/docker-entrypoint.sh"]
CMD ["/app/api"]
