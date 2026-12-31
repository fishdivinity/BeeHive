# 基础镜像钉到具体版本：只写到 minor 的标签（如 `golang:1.27-alpine`、`alpine:3.25`）每次构建
# 会解析到当时的 patch 版本，产物就不可复现。生产工具链版本以这里为准，升级时同步 CI 的 Go pin；
# go.mod 的 go 指令是模块最低版本要求，只有最低要求变化才调整。

FROM golang:1.27.5-alpine3.25 AS builder

WORKDIR /src

# 依赖层单独缓存：只改源码时不必重新下载模块。
COPY go.mod go.sum ./
RUN go mod download

COPY . .

# 默认版本来自仓库内的单一来源；发布工作流会传入与 git tag 一致的 VERSION。
ARG VERSION=
ARG COMMIT=none
ARG BUILD_TIME=

# 不开 cgo：SQLite 走 modernc.org/sqlite 的纯 Go 实现，因此不需要 C 工具链，
# 也没有 glibc 与交叉编译的约束。配合 -trimpath 与 -buildid=，同样的输入产出同样的二进制。
RUN BUILD_VERSION="${VERSION:-$(cat internal/buildinfo/VERSION)}" && \
    CGO_ENABLED=0 go build -trimpath \
      -ldflags "-s -w -buildid= -X main.version=${BUILD_VERSION} -X main.commit=${COMMIT} -X main.buildTime=${BUILD_TIME}" \
      -o /out/beehive ./cmd/beehive
RUN CGO_ENABLED=0 go build -trimpath \
      -ldflags "-s -w -buildid=" \
      -o /out/beecount-cloud-migrate ./cmd/beecountcloudmigrate

# RAG 文档索引：从 BeeCount-Website 固定 commit 拉取 CI 产出的
# docs-index.{zh,en}.sqlite 与 docs-index.hash，并核对语料 hash。拉取或核对失败
# 直接让构建失败，不留下静默的空索引；镜像源可用 build-arg 覆盖。
# 产物架构无关，固定在原生构建平台拉取。
FROM --platform=$BUILDPLATFORM alpine:3.25.1 AS docs-index-fetcher
ARG DOCS_INDEX_REPO=https://github.com/TNT-Likely/BeeCount-Website.git
ARG DOCS_INDEX_COMMIT=db691c3f031b28853cd8ef60c9ea2e30f5ff296e
ARG DOCS_INDEX_HASH=b02562712b5700a12fea0f2ef45404d7892d9eebcf8c30bc95422e4c5fea7185
RUN apk add --no-cache git ca-certificates \
 && git init -q /website \
 && git -C /website remote add origin "${DOCS_INDEX_REPO}" \
 && git -C /website fetch --depth 1 origin "${DOCS_INDEX_COMMIT}" \
 && git -C /website checkout -q --detach FETCH_HEAD \
 && test "$(git -C /website rev-parse HEAD)" = "${DOCS_INDEX_COMMIT}" \
 && test -s /website/data/docs-index.zh.sqlite \
 && test -s /website/data/docs-index.en.sqlite \
 && test "$(tr -d '\n' < /website/data/docs-index.hash)" = "${DOCS_INDEX_HASH}"

# Web 控制台：拉取上游 BeeCount-Cloud 的固定 commit，在临时目录应用 BeeHive 的
# AGPL 源码入口补丁后构建上游（AGPL-3.0-only）静态产物；不把上游源码或构建产物
# 放进仓库。UPSTREAM-* 许可/来源文件随产物进入镜像，供源码义务与审计核对。
FROM --platform=$BUILDPLATFORM node:24.14.1-alpine3.23 AS frontend-builder
ARG WEB_REPO=https://github.com/TNT-Likely/BeeCount-Cloud.git
ARG WEB_COMMIT=390e2b91786e14d6624f938cce2bb98b41bbcab7
RUN apk add --no-cache git ca-certificates \
 && git init -q /upstream \
 && git -C /upstream remote add origin "${WEB_REPO}" \
 && git -C /upstream fetch --depth 1 origin "${WEB_COMMIT}" \
 && git -C /upstream checkout -q --detach FETCH_HEAD \
 && test "$(git -C /upstream rev-parse HEAD)" = "${WEB_COMMIT}"
COPY scripts/frontend/agpl-footer.patch /tmp/agpl-footer.patch
RUN cp -a /upstream/frontend /work \
 && git -C /work init -q \
 && git -C /work apply --check /tmp/agpl-footer.patch \
 && git -C /work apply /tmp/agpl-footer.patch
RUN npm install -g pnpm@10.15.1
WORKDIR /work
RUN pnpm install --frozen-lockfile --store-dir /tmp/pnpm-store
RUN pnpm build
RUN mkdir -p /out/static \
 && cp -a apps/web/dist/. /out/static/ \
 && test -s /out/static/index.html \
 && test -z "$(find /out/static -name '*.map' -print -quit)" \
 && cp /upstream/LICENSE /out/static/UPSTREAM-LICENSE \
 && cp /upstream/THIRD-PARTY-NOTICES.md /out/static/UPSTREAM-THIRD-PARTY-NOTICES.md \
 && cp /tmp/agpl-footer.patch /out/static/UPSTREAM-BUILD-PATCH.diff \
 && printf '%s\n' \
   'upstream_repository=https://github.com/TNT-Likely/BeeCount-Cloud' \
   "upstream_revision=${WEB_COMMIT}" \
   'upstream_license=AGPL-3.0-only' \
   'source_path=frontend' \
   'local_patch=scripts/frontend/agpl-footer.patch' \
   'note=Upstream frontend remains under AGPL-3.0-only; it is not part of BeeHive proprietary or commercial licensing.' \
   > /out/static/UPSTREAM-REVISION.txt

FROM alpine:3.25.1

# rclone 给备份用，tzdata 给定时任务与时区解析，ca-certificates 给出网调用。
# 用户固定 65532；挂载宿主目录时按这个 UID 授权，否则写不进去。
RUN apk add --no-cache ca-certificates rclone tzdata \
 && addgroup -g 65532 -S beehive \
 && adduser -u 65532 -S -G beehive -h /data beehive \
 && mkdir -p /data/tmp && chown -R 65532:65532 /data

COPY --from=builder /out/beehive /usr/local/bin/beehive
COPY --from=builder /out/beecount-cloud-migrate /usr/local/bin/beecount-cloud-migrate
# 一次性迁移编排：由宿主封装或 Compose overlay 作为 entrypoint 调用，只读 /source、写 /data。
COPY deploy/beecount-cloud-migrate-container.sh /usr/local/libexec/beecount-cloud-migrate-container
RUN chmod 0755 /usr/local/libexec/beecount-cloud-migrate-container
# RAG 文档索引（缺失时目录为空，运行期优雅降级）。
COPY --from=docs-index-fetcher /website/data /app/data
# Web 控制台静态产物（上游 AGPL-3.0-only 构建，含 UPSTREAM-* 许可/来源）。
COPY --from=frontend-builder /out/static /app/static
# 许可随镜像分发是义务，不是可选项（AGPL 正文 + 第三方声明）。
COPY LICENSE THIRD_PARTY_LICENSES.md /usr/share/doc/beehive/

# 数据目录、数据库与附件/备份/恢复/RAG 缓存全部显式落在 /data（单卷备份）；
# 默认值里的 ./beecount.db 相对进程 cwd，容器内没有可写的 cwd，所以必须显式给出绝对路径。
# Web 控制台静态产物已内置在 /app/static；仍可通过 WEB_STATIC_DIR 指定外部目录覆盖。
USER 65532:65532
ENV HOME=/data \
    DATA_DIR=/data \
    APP_ENV=production \
    DATABASE_URL=sqlite:////data/beecount.db \
    ATTACHMENT_STORAGE_DIR=/data/attachments \
    BACKUP_STORAGE_DIR=/data/backups \
    BACKUP_STAGING_DIR=/data/backup-staging \
    RESTORE_DIR=/data/restore \
    RAG_INDEX_CACHE_DIR=/data/rag-index \
    RCLONE_CONFIG_PATH=/data/rclone.conf \
    WEB_STATIC_DIR=/app/static \
    TMPDIR=/data/tmp
VOLUME ["/data"]
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
  CMD wget -q -O - http://127.0.0.1:8080/healthz >/dev/null 2>&1 || exit 1
ENTRYPOINT ["/usr/local/bin/beehive"]
