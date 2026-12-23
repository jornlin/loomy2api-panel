# syntax=docker/dockerfile:1
# 多阶段构建：Go 编译 + alpine 运行时（非 root + healthcheck）。
FROM golang:1.26.10-alpine AS build
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/loo2api ./cmd/server

FROM alpine:3.20
RUN apk add --no-cache wget ca-certificates tzdata \
 && adduser -D -u 10001 app \
 && mkdir -p /app/auths /app/data \
 && chown -R app:app /app
USER app
WORKDIR /app
COPY --from=build /out/loo2api /app/loo2api
EXPOSE 17890
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
  CMD wget -qO- http://127.0.0.1:17890/healthz || exit 1
ENTRYPOINT ["/app/loo2api", "-config", "/app/config.json"]
