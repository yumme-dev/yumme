# Yumme 控制面（yumme-server）多阶段生产镜像。
# 生产流水线建议将下列基础镜像替换为带 @sha256:... 摘要的不可变引用。
ARG NODE_IMAGE=node:24-alpine
ARG GO_IMAGE=golang:1.27-alpine
ARG RUNTIME_IMAGE=alpine:3.21

FROM --platform=$BUILDPLATFORM ${NODE_IMAGE} AS web
WORKDIR /src/web
RUN corepack enable
COPY web/package.json web/pnpm-lock.yaml ./
RUN pnpm install --frozen-lockfile
COPY web ./
RUN pnpm build

FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS build
WORKDIR /src
COPY go.mod go.sum ./
ARG GOPROXY=https://proxy.golang.org,direct
RUN go mod download
COPY cmd ./cmd
COPY gen ./gen
COPY internal ./internal
COPY migrations ./migrations
COPY --from=web /src/web/dist ./internal/controlplane/webui/dist

ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=dev
ARG COMMIT=none
ARG BUILD_TIME=unknown

RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath \
    -ldflags="-s -w -X 'github.com/yumme-dev/yumme/internal/lib/buildinfo.Version=${VERSION}' -X 'github.com/yumme-dev/yumme/internal/lib/buildinfo.Commit=${COMMIT}' -X 'github.com/yumme-dev/yumme/internal/lib/buildinfo.BuildTime=${BUILD_TIME}'" \
    -o /out/yumme-server ./cmd/yumme-server

FROM ${RUNTIME_IMAGE}
# ca-certificates 用于 HTTPS 仓库、外部 OIDC 与对象存储校验；
# 若使用私有 CA，请挂载 PEM 证书并设置 SSL_CERT_FILE=/etc/yumme/certs/ca.pem。
ENV GIN_MODE=release
RUN apk add --no-cache ca-certificates tzdata \
 && addgroup -S -g 10001 yumme \
 && adduser -S -D -H -u 10001 -G yumme yumme
COPY --from=build /out/yumme-server /usr/local/bin/yumme-server
USER 10001:10001
EXPOSE 8080 8082 8443
ENTRYPOINT ["/usr/local/bin/yumme-server"]
CMD ["serve"]
