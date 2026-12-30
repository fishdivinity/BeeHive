GO      ?= go
PYTHON  ?= python
EXE     := $(shell $(GO) env GOEXE)
VERSION ?= $(shell cat internal/buildinfo/VERSION)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
BUILT   ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
SPEC    ?= internal/contract/spec/contract.json
GENOUT  ?= internal/contract
FUZZTIME ?= 30s
MEMCHECK_ARGS ?=
LDFLAGS := -s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.buildTime=$(BUILT)

.PHONY: all build beecount-cloud-migrate run test race fmt fmt-check vet lint lint-all vulncheck cover cover-check fuzz release-check memcheck memcheck-list gen gen-check licenses licenses-check changelog-check changelog-archive verify preflight clean docker bench-selftest bench-probe

all: build

build:
	@mkdir -p bin
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o bin/beehive$(EXE) ./cmd/beehive

beecount-cloud-migrate:
	@mkdir -p bin
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o bin/beecount-cloud-migrate$(EXE) ./cmd/beecountcloudmigrate

run:
	$(GO) run ./cmd/beehive

test:
	$(GO) test ./...

race:
	$(GO) test -race -timeout 30m ./...

fmt:
	gofmt -w .

fmt-check:
	@out="$$(gofmt -l .)"; if [ -n "$$out" ]; then echo "需要 gofmt:"; echo "$$out"; exit 1; fi

vet:
	$(GO) vet ./...

# 固定版本由 scripts/qa/tooling.sh 管理；安装到 .tmp/qa-tools，不改 go.mod 或全局环境。
# lint 只检查比较基线之后的增量问题；全量历史问题用 lint-all 查看。
lint:
	sh scripts/qa/run_lint.sh

lint-all:
	sh scripts/qa/run_lint.sh all

vulncheck:
	sh scripts/qa/run_vulncheck.sh

cover:
	sh scripts/qa/coverage.sh

cover-check:
	sh scripts/qa/coverage.sh --check

# 复用现有 fuzz 种子语料；默认每个目标 30 秒，失败样本留在 Go fuzz 缓存中供重放。
fuzz:
	$(GO) test ./internal/contract -run='^$$' -fuzz=FuzzResolveErrorCodeInputs -fuzztime=$(FUZZTIME)
	$(GO) test ./internal/pyjson -run='^$$' -fuzz=FuzzValidateObjectStringMatchesDecodeOrdered -fuzztime=$(FUZZTIME)
	$(GO) test ./internal/mcp -run='^$$' -fuzz=FuzzValidateStandardBase64 -fuzztime=$(FUZZTIME)
	$(GO) test ./internal/mcp -run='^$$' -fuzz=FuzzRawJSONObjectFields -fuzztime=$(FUZZTIME)
	$(GO) test ./internal/routers -run='^$$' -fuzz=FuzzDecodeBackupSnapshotBodyFieldsMatchesRawMessageMap -fuzztime=$(FUZZTIME)

# 发布前本地检查：覆盖率下限与 fuzz 不进 CI，发布前在本机执行。
release-check: cover-check fuzz

memcheck:
	$(PYTHON) scripts/qa/memcheck.py --build $(MEMCHECK_ARGS)

memcheck-list:
	$(PYTHON) scripts/qa/memcheck.py --list

gen:
	$(GO) run ./cmd/contractgen gen -spec $(SPEC) -out $(GENOUT)

gen-check:
	$(GO) run ./cmd/contractgen gen -check -spec $(SPEC) -out $(GENOUT)

# 第三方许可清单：MIT/BSD 要求在分发副本时保留版权声明与许可全文，镜像也算分发。
licenses:
	$(GO) run ./cmd/licensegen -out THIRD_PARTY_LICENSES.md

licenses-check:
	$(GO) run ./cmd/licensegen -check -out THIRD_PARTY_LICENSES.md

# 中英两份对得上、版本从新到旧、归档链完整；发布说明由 releases/X.Y.Z.md 提供。
changelog-check:
	$(GO) run ./cmd/changelog check

changelog-archive:
	$(GO) run ./cmd/changelog archive

verify: fmt-check vet race gen-check licenses-check changelog-check

preflight:
	@if [ -n "$$WINDIR" ]; then pwsh -NoProfile -File scripts/check-env.ps1; else sh scripts/check-env.sh; fi

docker:
	docker build -t beehive:$(VERSION) --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) --build-arg BUILD_TIME=$(BUILT) .

clean:
	rm -rf bin

# 基准测试 harness（用法与通过条件见 scripts/bench/README.md）
bench-selftest:
	python scripts/bench/bench.py selftest

bench-probe:
	python scripts/bench/bench.py probe
