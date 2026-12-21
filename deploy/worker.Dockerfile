# Yumme 集群级 worker（yumme-worker）多阶段容器镜像。
# 内置 buildctl 与固定版本 Railpack v0.43.0，可直接作为 k3s 集群内单副本无状态容器运行，
# 通过集群内 tcp://yumme-buildkit:1234（或挂载宿主机 BuildKit socket）执行构建，不依赖宿主机工具链。
ARG GO_IMAGE=golang:1.27-alpine
ARG BUILDKIT_IMAGE=moby/buildkit:v0.20.2-rootless
ARG RUNTIME_IMAGE=alpine:3.21

FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY gen ./gen
COPY internal ./internal

ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=dev
ARG COMMIT=none
ARG BUILD_TIME=unknown

RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath \
    -ldflags="-s -w -X 'github.com/yumme-dev/yumme/internal/lib/buildinfo.Version=${VERSION}' -X 'github.com/yumme-dev/yumme/internal/lib/buildinfo.Commit=${COMMIT}' -X 'github.com/yumme-dev/yumme/internal/lib/buildinfo.BuildTime=${BUILD_TIME}'" \
    -o /out/yumme-worker ./cmd/yumme-worker

# 固定版本 Railpack v0.43.0（仅用于无 Dockerfile 源码识别），按官方发行包 SHA-256 校验。
FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS railpack
ARG TARGETARCH=amd64
ARG RAILPACK_DOWNLOAD_BASE=https://github.com/railwayapp/railpack/releases/download/v0.43.0
RUN if [ "${TARGETARCH}" = "amd64" ]; then \
      wget -q -O /tmp/railpack.tar.gz "${RAILPACK_DOWNLOAD_BASE}/railpack-v0.43.0-x86_64-unknown-linux-musl.tar.gz" \
      && echo "248a8f60f36854aabed6124113631078a802de3461660855fc4de9c26065c1fb  /tmp/railpack.tar.gz" | sha256sum -c - \
      && mkdir -p /out && tar -xzf /tmp/railpack.tar.gz -C /out && chmod 0755 /out/railpack; \
    else \
      mkdir -p /out && printf '#!/bin/sh\necho "railpack 仅在 linux/amd64 镜像中内置" >&2; exit 1\n' > /out/railpack && chmod 0755 /out/railpack; \
    fi

FROM ${BUILDKIT_IMAGE} AS buildkit

FROM ${RUNTIME_IMAGE}
RUN apk add --no-cache ca-certificates tzdata git \
 && addgroup -S -g 10001 yumme \
 && adduser -S -D -H -u 10001 -G yumme yumme \
 && mkdir -p /workspace /run/source-auth /run/build-auth /var/lib/yumme-worker \
 && chown -R 10001:10001 /workspace /run/source-auth /run/build-auth /var/lib/yumme-worker
COPY --from=build /out/yumme-worker /usr/local/bin/yumme-worker
COPY --from=buildkit /usr/bin/buildctl /usr/local/bin/buildctl
COPY --from=railpack /out/railpack /usr/local/bin/railpack
USER 10001:10001
ENTRYPOINT ["/usr/local/bin/yumme-worker"]
CMD ["run"]
