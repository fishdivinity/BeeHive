# 从 BeeCount Cloud 迁移

[简体中文](beecount-cloud-migrate.md) · [English](beecount-cloud-migrate.en.md)

> 迁移只支持 SQLite 源的 BeeCount Cloud 1.13.1（Alembic `0031_github_community`）。PostgreSQL 源的处理见下方「PostgreSQL 源」。

标准 BeeHive 镜像同时包含：

- `/usr/local/bin/beehive`：正常启动的服务，仍是镜像默认入口；
- `/usr/local/bin/beecount-cloud-migrate`：把 BeeCount Cloud 的 SQLite 数据卷转换到 BeeHive schema 并校验的离线工具；
- `/usr/local/libexec/beecount-cloud-migrate-container`：一次性迁移入口，负责准备目标资产并调用上面的工具。

迁移是维护窗内的离线操作：**先人工停止旧 BeeCount Cloud 服务**，再把旧数据卷以只读方式交给迁移入口，把结果写进一个新的空 BeeHive 数据卷。入口不会停止、启动或重启任何容器；旧数据卷不会被修改，回滚时可以继续使用它。

## PostgreSQL 源

当前版本不支持直接迁移 PostgreSQL 源。旧实例使用 PostgreSQL 时，数据库位于 PostgreSQL 数据卷或外部 PostgreSQL 服务中，不在 `/data/beecount.db`；附件仍在 `/data/attachments` 等文件目录中。

- 向 `beecount-cloud-migrate` 传入 PostgreSQL 连接串、PostgreSQL 数据目录或 `pg_dump` 备份时，工具会识别并拒绝；通过源卷/源目录封装脚本运行时，缺少 `beecount.db` 的报错也会提示 PostgreSQL 可能原因。
- **不要直接把 `DATABASE_URL` 改为 SQLite**：BeeCount Cloud 不会把 PostgreSQL 中的数据搬运到 SQLite，只会对空的 SQLite 库建表。上游 BeeCount Cloud 也没有 PG → SQLite 的转换能力；请保留源 PostgreSQL 数据，等待后续版本支持直接迁移。
- 仅当旧实例只有一个人使用、且手机端已完整保存全部账本与附件/小票时，可以考虑用 BeeCount App 的移动端同步替代数据库迁移：先备份旧数据库与附件，再在 BeeHive 新建账号，在 App 中把服务地址切到新的 BeeHive 并等待全量上传；核对新服务中的账本、交易和附件完整之前不要删除旧数据。该方式不是完整的服务器迁移：多用户、共享账本、仅存于旧服务器的数据，以及用户管理、MCP/访问令牌等服务器侧配置不适用。

## 准备

- 停止旧 BeeCount Cloud 服务与全部写入方，并确认没有容器或定时任务仍在写入旧数据卷。
- 源库必须恰好是 BeeCount Cloud **1.13.1**（Alembic `0031_github_community`）的数据目录。其他版本（含更早的 1.13.0 及以下）不提供向下兼容，不能直接迁移，迁移入口会拒绝；请先在官方 BeeCount Cloud 升级到 1.13.1 并确认 Alembic 为 `0031_github_community`，停服后再执行本迁移。
- 准备一个新的空目标卷或空目标目录；已有数据库或其他数据的目标会被拒绝。目标卷不存在时，下面的封装脚本会自动创建。
- 旧数据卷根目录下需要有 `beecount.db`；`attachments/` 与 `backups/` 存在时会一并复制。旧 `attachments/.thumbnails/` 缓存不复制，BeeHive 会按需重新生成。
- 迁移入口以镜像内的 UID `65532` 运行，需要能读取旧数据卷；宿主目标目录需要能让 UID `65532` 写入（命名卷由镜像初始化，无需额外授权）。
- 迁移不复制 `rclone.conf`、RAG 缓存、旧服务环境变量或 `.jwt_secret`。如需保留旧登录会话与 2FA，停服前取得旧 BeeCount-Cloud 的 JWT 密钥并写入目标数据卷的 `.jwt_secret`（0600，程序只读密钥值，可带注释行）；否则 BeeHive 首次启动会生成新密钥，旧会话与 2FA 密文不能沿用。其他变量按新部署单独配置（BeeHive 新部署无需 `.beehive.env` 或 `JWT_SECRET`）。

## 方式一：宿主封装脚本

需要 Docker CLI 和本地已构建或已拉取的 `beehive:latest` 镜像。脚本只做编排和校验，不会操作容器生命周期。

Windows PowerShell：

```powershell
# 命名卷 → 新命名卷
pwsh -NoProfile -File scripts/beecount-cloud-migrate.ps1 `
  -SourceVolume beecount-cloud-data -TargetVolume beehive-data

# 宿主目录 → 新的空宿主目录（目标目录须先存在）
pwsh -NoProfile -File scripts/beecount-cloud-migrate.ps1 `
  -SourceDir D:\beehive\beecloud-data -TargetDir D:\beehive\data
```

Linux / macOS：

```bash
# 命名卷 → 新命名卷
sh scripts/beecount-cloud-migrate.sh \
  --source-volume beecount-cloud-data --target-volume beehive-data

# 宿主目录 → 新的空宿主目录（目标目录须先存在）
sh scripts/beecount-cloud-migrate.sh \
  --source-dir /srv/beehive/beecloud-data --target-dir /srv/beehive/data
```

源和目标可以各自选择命名卷或宿主目录，但每一边必须恰好指定一种。`-Image` / `--image` 可指定镜像，默认 `beehive:latest`。

成功时退出码为 `0`，并提示报告位置：命名卷目标在 `/data/migration-report.json`，宿主目录目标在 `<目标目录>/migration-report.json`。完整报告包含 `ok` 与 `verify.checks`；退出码非零时不要启动 BeeHive，按报错处理并换一个新的空目标重试。

## 方式二：Docker Compose

已有 `deploy/docker-compose.yml`，并且旧 BeeCount Cloud 数据卷是命名卷时，可叠加一次性迁移 overlay（`.beehive.env` 仅在需要 `BOOTSTRAP_ADMIN_*` 等可选变量时使用，JWT 密钥不需要）。先查出旧数据卷的真实名称（Compose 常会给卷加项目前缀）：

```bash
docker volume ls --format '{{.Name}}'
```

然后停止旧服务并运行迁移：

```bash
BEEHIVE_CLOUD_SOURCE_VOLUME=<旧数据卷名> \
  docker compose -f deploy/docker-compose.yml \
  -f deploy/docker-compose.beecount-cloud-migrate.yml \
  run --rm beecount-cloud-migrate
```

PowerShell：

```powershell
$env:BEEHIVE_CLOUD_SOURCE_VOLUME = '<旧数据卷名>'
docker compose --env-file .beehive.env `
  -f deploy/docker-compose.yml `
  -f deploy/docker-compose.beecount-cloud-migrate.yml `
  run --rm beecount-cloud-migrate
```

overlay 把旧卷只读挂到 `/source`，把 base compose 的 `beehive-data` 目标卷挂到 `/data`。`BEEHIVE_CLOUD_SOURCE_VOLUME` 要填旧数据卷名，不能填服务或容器名。base compose 使用镜像内置的 Web 控制台，不再依赖仓库的 `web/dist` 挂载。

## 校验与启动

迁移成功后，目标卷（或目标目录）包含：

```text
beecount.db
beecount.db.source-backup.db
attachments/
backups/
migration-report.json
```

确认报告 `verify.ok` 为 `true`、命令退出码为 `0` 后，用该目标卷正常启动 BeeHive；不要把旧 Python 数据卷同时挂到这个 Go 容器。Compose 目标卷已有 `beehive-data` 时直接启动：

```bash
docker compose -f deploy/docker-compose.yml up -d beehive
```

若用 `docker run`，把命名卷或宿主目录挂到 `/data`，镜像默认入口会启动 `beehive`。若旧 BeeCount-Cloud 只通过 `JWT_SECRET` 环境变量提供密钥且尚未写入目标数据卷的 `.jwt_secret`，可在首次启动时临时传入该旧的强 `JWT_SECRET`，程序会一次性写入 `.jwt_secret`，之后移除该环境变量；更推荐直接把旧密钥写入目标数据卷的 `.jwt_secret`。迁移完成后不要再对同一个目标重复运行迁移脚本。

需要回滚时，停止 BeeHive，然后用原来的旧 BeeCount Cloud 数据卷启动旧服务。旧卷在迁移过程中保持只读，未被改写；如果切换后已经在 Go 侧产生了新写入，直接回退只能看到切换时点的数据，反向导出与损失说明见 [根目录更新日志](../CHANGELOG.md) 的「升级须知」。

高级场景可直接调用转换工具：镜像内 `/usr/local/bin/beecount-cloud-migrate --help`。上述入口与脚本已经覆盖一次性的标准迁移流程。
