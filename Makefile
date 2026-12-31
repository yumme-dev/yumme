PROTOC ?= $(shell command -v protoc 2>/dev/null || echo work/protoc/bin/protoc)
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
BUILD_TIME ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
BUILDINFO_PKG := github.com/yumme-dev/yumme/internal/lib/buildinfo
LDFLAGS := -s -w -X '$(BUILDINFO_PKG).Version=$(VERSION)' -X '$(BUILDINFO_PKG).Commit=$(COMMIT)' -X '$(BUILDINFO_PKG).BuildTime=$(BUILD_TIME)'

# 国内网络可通过 goproxy.cn 加速 Go 模块下载；也可自行覆盖，例如：
#   GOPROXY=https://proxy.golang.org,direct make build
export GOPROXY ?= https://goproxy.cn,https://proxy.golang.org,direct
export GOSUMDB ?= sum.golang.google.cn

.PHONY: install generate web-build build build-server build-cli build-worker check-binary-deps check-web-controls test integration-test smoke e2e dev

install:
	pnpm --dir web install --frozen-lockfile

generate:
	test -x "$(PROTOC)"
	mkdir -p work/tools gen/go web/src/gen
	go build -o work/tools/protoc-gen-go google.golang.org/protobuf/cmd/protoc-gen-go
	go build -o work/tools/protoc-gen-connect-go connectrpc.com/connect/cmd/protoc-gen-connect-go
	PATH="$(CURDIR)/work/tools:$(CURDIR)/web/node_modules/.bin:$$PATH" "$(PROTOC)" \
		-I api \
		--go_out=gen/go \
		--go_opt=paths=source_relative \
		--connect-go_out=gen/go \
		--connect-go_opt=paths=source_relative \
		--es_out=web/src/gen \
		--es_opt=target=ts \
		api/platform/v1/*.proto
	python3 -c "from pathlib import Path; [(p.write_bytes(p.read_bytes().rstrip(b'\\n') + b'\\n')) for p in Path('web/src/gen/platform/v1').glob('*.ts')]"

web-build:
	pnpm --dir web build
	rsync -a --delete --exclude placeholder.txt web/dist/ internal/controlplane/webui/dist/

build: build-server build-cli build-worker

build-server: web-build
	mkdir -p bin
	go build -trimpath -ldflags="$(LDFLAGS)" -o bin/yumme-server ./cmd/yumme-server

build-cli:
	mkdir -p bin
	go build -trimpath -ldflags="$(LDFLAGS)" -o bin/yumme ./cmd/yumme

build-worker:
	mkdir -p bin
	go build -trimpath -ldflags="$(LDFLAGS)" -o bin/yumme-worker ./cmd/yumme-worker

check-binary-deps:
	bash scripts/check-binary-deps.sh

check-web-controls:
	bash scripts/check-web-controls.sh

test: check-binary-deps check-web-controls
	go test ./... -race -count=1
	pnpm --dir web test --run

# Real-storage integration tests: require local PostgreSQL, Redis, and RustFS (see compose.yaml).
integration-test:
	TEST_DATABASE_URL="postgres://demo:demo@localhost:5432/demo?sslmode=disable" \
	TEST_REDIS_ADDR="localhost:6379" \
	TEST_OBJECT_STORE_ENDPOINT="http://localhost:9000" \
	TEST_OBJECT_STORE_BUCKET="yumme-test" \
	TEST_OBJECT_STORE_ACCESS_KEY="yumme-demo" \
	TEST_OBJECT_STORE_SECRET_KEY="yumme-demo-secret" \
	go test ./internal/... ./migrations/... -count=1

# Product smoke: exercises bin/yumme-server, bin/yumme CLI, and remote /mcp on an ephemeral database.
smoke: build-server build-cli
	./scripts/smoke-product.sh

# End-to-end Playwright suite against an ephemeral yumme-server, temp Postgres DB, and isolated Redis DB.
e2e: build-server
	./scripts/e2e.sh

# 本机开发一键启动：起 PostgreSQL、Redis、RustFS，准备密钥、专用开发库和管理员，
# 再在前台启动控制面（见 scripts/dev.sh；scripts/dev.sh reset 可丢弃本机开发状态）。
dev:
	./scripts/dev.sh
