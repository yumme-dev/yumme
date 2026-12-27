# Yumme 集群级 worker（yumme-worker）多阶段容器镜像。
# Bundles buildctl, pinned Railpack v0.43.0, and verified mise v2026.10.14 for stateless in-cluster builds.
# 通过集群内 tcp://yumme-buildkit:1234（或挂载宿主机 BuildKit socket）执行构建，不依赖宿主机工具链。
ARG GO_IMAGE=golang:1.27-alpine
ARG BUILDKIT_IMAGE=moby/buildkit:v0.20.2-rootless
ARG RUNTIME_IMAGE=alpine:3.21

FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS build
WORKDIR /src
COPY go.mod go.sum ./
ARG GOPROXY=https://proxy.golang.org,direct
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

# Pinned Railpack v0.43.0 and matching mise v2026.10.14 (used only for
# Dockerfile-less source planning), both verified against official SHA-256 digests.
FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS railpack
ARG TARGETARCH=amd64
ARG RAILPACK_DOWNLOAD_BASE=https://github.com/railwayapp/railpack/releases/download/v0.43.0
ARG MISE_VERSION=2026.10.14
ARG MISE_DOWNLOAD_BASE=https://github.com/jdx/mise/releases/download/v2026.10.14
RUN if [ "${TARGETARCH}" = "amd64" ]; then \
      wget -q -O /tmp/railpack.tar.gz "${RAILPACK_DOWNLOAD_BASE}/railpack-v0.43.0-x86_64-unknown-linux-musl.tar.gz" \
      && echo "248a8f60f36854aabed6124113631078a802de3461660855fc4de9c26065c1fb  /tmp/railpack.tar.gz" | sha256sum -c - \
      && mkdir -p /out/mise /tmp/mise-extract && tar -xzf /tmp/railpack.tar.gz -C /out && chmod 0755 /out/railpack \
      && wget -q -O /tmp/mise.tar.gz "${MISE_DOWNLOAD_BASE}/mise-v${MISE_VERSION}-linux-x64-musl.tar.gz" \
      && echo "0f95d528ad0b8c54f7022be2ff22a36be149123ff9b27bdaa216d349a9f59c17  /tmp/mise.tar.gz" | sha256sum -c - \
      && tar -xzf /tmp/mise.tar.gz -C /tmp/mise-extract \
      && mv /tmp/mise-extract/mise/bin/mise "/out/mise/mise-${MISE_VERSION}" \
      && chmod 0755 "/out/mise/mise-${MISE_VERSION}" \
      && rm -rf /tmp/railpack.tar.gz /tmp/mise.tar.gz /tmp/mise-extract; \
    else \
      mkdir -p /out/mise && printf '#!/bin/sh\necho "railpack 仅在 linux/amd64 镜像中内置" >&2; exit 1\n' > /out/railpack && chmod 0755 /out/railpack; \
    fi

FROM ${BUILDKIT_IMAGE} AS buildkit

FROM ${RUNTIME_IMAGE}
RUN apk add --no-cache ca-certificates tzdata git \
 && addgroup -S -g 10001 yumme \
 && adduser -S -D -H -u 10001 -G yumme yumme \
 && mkdir -p /workspace /run/source-auth /run/build-auth /var/lib/yumme-worker /tmp/railpack/mise \
 && chown -R 10001:10001 /workspace /run/source-auth /run/build-auth /var/lib/yumme-worker /tmp/railpack
COPY --from=build /out/yumme-worker /usr/local/bin/yumme-worker
COPY --from=buildkit /usr/bin/buildctl /usr/local/bin/buildctl
COPY --from=railpack /out/railpack /usr/local/bin/railpack
COPY --from=railpack --chown=10001:10001 /out/mise /tmp/railpack/mise
USER 10001:10001
ENTRYPOINT ["/usr/local/bin/yumme-worker"]
CMD ["run"]
