# 基础镜像钉到具体版本：只写到 minor 的标签（如 `golang:1.27-alpine`、`alpine:3.25`）每次构建
# 会解析到当时的 patch 版本，产物就不可复现。生产工具链版本以这里为准，升级时同步 CI 的 Go pin；
# go.mod 的 go 指令是模块最低版本要求，只有最低要求变化才调整。

FROM golang:1.27.5-alpine3.25 AS builder

WORKDIR /src

# 依赖层单独缓存：只改源码时不必重新下载模块。
COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG VERSION=dev
ARG COMMIT=none
ARG BUILD_TIME=

# 不开 cgo：SQLite 走 modernc.org/sqlite 的纯 Go 实现，因此不需要 C 工具链，
# 也没有 glibc 与交叉编译的约束。配合 -trimpath 与 -buildid=，同样的输入产出同样的二进制。
RUN CGO_ENABLED=0 go build -trimpath \
      -ldflags "-s -w -buildid= -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.buildTime=${BUILD_TIME}" \
      -o /out/beehive ./cmd/beehive
RUN CGO_ENABLED=0 go build -trimpath \
      -ldflags "-s -w -buildid=" \
      -o /out/beecount-cloud-migrate ./cmd/beecountcloudmigrate

# RAG 文档索引：与上游 BeeCount-Cloud 一样，从 BeeCount-Website 拉取 CI 产出的
# docs-index.{zh,en}.sqlite 与 docs-index.hash。仓库/分支可用 build-arg 指向镜像源。
# 拉取失败时留下空目录，运行期 /app/data 缺失时按空索引优雅降级（degraded 状态），
# 不会阻止服务启动；产物架构无关，固定在原生构建平台拉取。
FROM --platform=$BUILDPLATFORM alpine:3.25.1 AS docs-index-fetcher
ARG DOCS_INDEX_REPO=https://github.com/TNT-Likely/BeeCount-Website.git
ARG DOCS_INDEX_BRANCH=main
RUN apk add --no-cache git \
 && (git clone --depth 1 --branch "${DOCS_INDEX_BRANCH}" "${DOCS_INDEX_REPO}" /website || true) \
 && mkdir -p /website/data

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
# 许可随镜像分发是义务，不是可选项（AGPL 正文 + 第三方声明）。
COPY LICENSE THIRD_PARTY_LICENSES.md /usr/share/doc/beehive/

# 数据目录、数据库与附件/备份/恢复/RAG 缓存全部显式落在 /data（单卷备份）；
# 默认值里的 ./beecount.db 相对进程 cwd，容器内没有可写的 cwd，所以必须显式给出绝对路径。
# Web 控制台静态产物不在镜像内：运行时按 WEB_STATIC_DIR 挂载含 index.html 的目录（见 deploy/README.md）。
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
