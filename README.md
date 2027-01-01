<div align="center">

# BeeHive

**BeeCount 的自部署同步服务端：一个二进制、一个数据目录，账本数据在你自己手里。**

[![CI](https://img.shields.io/github/actions/workflow/status/fishdivinity/BeeHive/ci.yml?branch=main&label=CI)](https://github.com/fishdivinity/BeeHive/actions)
[![license](https://img.shields.io/github/license/fishdivinity/BeeHive)](LICENSE)
[![go](https://img.shields.io/badge/go-1.27-blue)](go.mod)

[快速开始](#快速开始) · [部署](#部署) · [配置](#配置) · [契约从哪来](#契约从哪来) · [开发](#开发) · [许可](#许可)

</div>

## 为什么有这个

[BeeCount](https://github.com/TNT-Likely/BeeCount) 是 Flutter 记账 App，官方服务端是 Python/FastAPI 的 BeeCount-Cloud。愿意自建的人，多半是想把数据留在自己机器上，也不愿为一个记账 App 长期维护一套 Python 环境。

BeeHive 用 Go 重写了 BeeCount Cloud 的服务端，线协议与上游一致。它编译成单个二进制，只用一个数据目录，在容器里以非 root 用户运行；备份时把数据目录打包就行。**BeeCount App 不需要任何改动。** App、Web 控制台和 MCP 客户端只依赖 HTTP 与 WebSocket 报文格式，服务端用什么语言实现并不影响它们；这是整个项目最需要守住的兼容性约束。

## 现在到哪了

功能实现已经覆盖 BeeCount App 实际调用的端点，1.0.0 还在做发布前验证，尚未发布。

尚未实现的端点会登记在 `internal/routers/unimplemented.go`，并在启动时逐项列出。注册表与契约对不上时服务会拒绝启动，所以只要能正常启动，就说明路由注册与契约是一致的。

## 快速开始

需要 Go ≥ 1.27（`go.mod` 的版本下限）。

```bash
make build            # 产出 bin/beehive（Windows 为 bin\beehive.exe）
make run              # 直接跑，默认监听 :8080

curl -s localhost:8080/healthz
curl -s localhost:8080/api/v1/version
```

排查环境时，Windows 运行 `.\bin\beehive.exe -v`（或 `--version`），Linux/macOS 运行 `./bin/beehive -v`（或 `--version`）；加 `--version-json` 输出 JSON。它会打印二进制版本、commit、构建时间、Go 工具链版本、目标平台与 VCS 信息，然后直接退出，不读取配置或数据库。

`/api/v1/version` 无需鉴权，只从内存读取版本信息。客户端在登录前就会请求它检查连通性，因此它不能依赖数据库，也不能要求令牌。

### 本机试跑与手机局域网测试

Windows PowerShell 7：

```powershell
pwsh -File scripts/run-local.ps1        # 127.0.0.1:8080，带 Web 控制台
pwsh -File scripts/run-local.ps1 -Lan   # 0.0.0.0:8080，并打印局域网地址与 mDNS 名称
```

不传参数且在交互终端中运行时，脚本会先显示菜单，可以选择仅本机或局域网启动，也可以先清空数据再启动；加 `-Interactive` 可强制进入菜单，带参数时直接启动。

如需清空数据库、附件、备份和 RAG 缓存后重新开始，加 `-ResetData`：

```powershell
pwsh -File scripts/run-local.ps1 -Lan -ResetData
```

`-ResetData` 会删除 `-DataDir`（默认 `./data`）下的全部内容，不可恢复。

脚本会显式设置以下运行条件：

- Web 静态目录为仓库根 `web/dist`（`WEB_STATIC_DIR`），数据放在 `./data`。
- 首次运行在数据目录生成 `JWT` 密钥并写入 `.jwt_secret`（0600），以 `APP_ENV=production` 启动；无需 `.beehive.env` 或环境变量。
- 自助注册默认关闭，加 `-OpenRegister` 开启普通账号注册。
- 数据目录里还没有 `beecount.db` 时，脚本会生成首个管理员 `owner@example.com` 和随机强密码，只通过本次进程的环境变量传给服务，并在终端显示一次，不写入 `.beehive.env`。也可以用 `-AdminEmail` / `-AdminPassword` 指定。已有数据库时，按 `BOOTSTRAP_ADMIN_*` 或自动生成文件处理。

其余参数见脚本头部注释。直接 `go run ./cmd/beehive --listen 127.0.0.1:8080` 时不会加载这份配置：`WEB_STATIC_DIR` 默认是 `/app/static`，目录不存在则 `/` 返回 404，只提供 API；`REGISTRATION_ENABLED` 默认 `false`，注册返回 403；库中没有任何用户时按 `BOOTSTRAP_ADMIN_*` 创建初始管理员，两者都未设置时自动生成并打印初始凭据（详见[配置](#配置)）。缺少 Web 产物时先运行 `pwsh -File scripts/frontend/build_web.ps1`，或加 `-NoWeb` 只跑 API。

用手机 App 连接（BeeCount App 无需修改）：

1. 电脑运行 `-Lan`（交互菜单选 2 或 4），让手机和电脑连到同一 Wi-Fi 或同网段，记下脚本打印的 `http://<电脑IP>:8080` 或 `http://<电脑名>.local:8080`（mDNS 名称只在同一局域网/热点内有效，且需手机浏览器或 App 支持 `.local`）。首次启动时如果 Windows 防火墙询问，请允许当前网络（专用或公用）；没弹窗或点过拒绝的话，到 Windows 安全中心手动放行 TCP 8080，并检查路由器是否开启了 AP 隔离或访客网络。
2. 先用手机浏览器打开 `http://<电脑IP>:8080/healthz`，返回 `{"status":"ok"}` 说明网络能通。
3. 打开 App 的云同步，选择 BeeCount Cloud，服务器地址填 `http://<电脑IP>:8080`（不要带 `/api/v1`，API 前缀由 App 自动拼接）。
4. App 端只能登录，不能注册。新数据目录首次启动时，用脚本在终端显示一次的管理员邮箱和密码（默认邮箱 `owner@example.com`）登录 Web 或 App，并保存好密码。手机同步也可以用普通账号：加 `-OpenRegister` 自助注册，或在 Web 管理端创建。

   ```powershell
   # 可选：需要普通账号自助注册时，以 -OpenRegister 启动脚本
   pwsh -File scripts/run-local.ps1 -Lan -OpenRegister
   $b = @{email='me@example.com';password='change-me-123';client_type='web'} | ConvertTo-Json
   Invoke-RestMethod -Method Post -Uri http://127.0.0.1:8080/api/v1/auth/register -ContentType 'application/json' -Body $b
   ```

这套局域网测试使用明文 HTTP，不要直接映射到公网；正式对外部署时按 `deploy/README.md` 选择 Caddy/Nginx/Apache 样例做 HTTPS 反向代理。

## 部署

单容器加一个数据卷就够了：

```bash
# 首次启动自动生成 /data/.jwt_secret（0600）；以后复用同一个数据卷即可
docker run -d --name beehive -p 8080:8080 -v beehive-data:/data beehive:latest

# Podman 无根：keep-id:uid=65532,gid=65532 把容器内 UID/GID 65532 映回宿主当前用户；:Z 处理 SELinux 标签
podman run -d --userns=keep-id:uid=65532,gid=65532 -v ./data:/data:Z -p 8080:8080 beehive:latest
```

从 BeeCount Cloud 迁移：先停旧服务，再用标准镜像内置的 `beecount-cloud-migrate` 把旧数据卷迁到新的空数据卷并校验；Compose 样例、Windows PowerShell 与 POSIX sh 封装脚本、完整步骤见 [deploy/beecount-cloud-migrate.md](deploy/beecount-cloud-migrate.md)。

`JWT` 密钥的唯一权威来源是数据目录下的 `.jwt_secret`（镜像内 `/data/.jwt_secret`，权限 `0600`）。首次启动时程序用密码学安全随机源生成 32 字节密钥并写入，之后直接读取该文件，不通过环境变量传入，也不要求用户手工生成或记忆；程序不会把密钥打印到日志或终端。文件头带有“请勿手动编辑”的说明；请随数据卷一并备份，重建容器只要复用同一个卷即可继续使用。删除数据卷或删除/替换该文件会让已签发的会话以及已保存的 2FA 密钥失效。

从 BeeCount-Cloud 迁移时，如果源服务只通过强 `JWT_SECRET` 环境变量提供密钥、没有 `.jwt_secret`，可以在首次启动 BeeHive 时传入该旧值：只有 `.jwt_secret` 不存在或没有值时，程序才会把它一次性写入文件；文件存在后环境变量不再覆盖它。BeeHive 自身的新部署不使用 `JWT_SECRET` 环境变量。

首个管理员由 `BOOTSTRAP_ADMIN_EMAIL` / `BOOTSTRAP_ADMIN_PASSWORD` 在**库中没有任何用户**时创建一次。建议把这两个变量一起写进 `.beehive.env`，使用强密码，首次登录改密后移除。库里已有任意账号时这两个变量会被忽略，不会修改密码。两者都没设置时，服务会自动生成 `owner@example.com` 和 16 位随机密码，写入 `<DATA_DIR>/.initial_admin_password`（0600），并在首次创建成功的那一次把邮箱和密码打印到 stdout（`docker logs` 可见）；已有用户或重启不重复打印，环境变量提供的密码不打印。

同一个数据目录只允许一个 BeeHive 进程：程序持有 `.beehive.lock` 独占锁（设置 `DATA_DIR` 时锁在 `DATA_DIR`，未设置时锁在 SQLite 数据库文件所在目录）。第二个进程使用同一数据目录时会在启动阶段报错退出；进程退出或崩溃后操作系统自动释放锁，运行期间不要删除锁文件。多个容器各自挂载独立的数据卷时互不影响，可以各跑一个；共用同一数据卷会被阻断。迁移前先停掉使用该数据目录的服务。

Docker 镜像和 GitHub Release 的免安装压缩包都已内置上游 Web 控制台静态产物（AGPL-3.0-only，构建时按固定上游 commit 生成，含 `UPSTREAM-*` 许可/来源与源码入口页脚），无需再准备或挂载 `web/dist`；仍可通过 `WEB_STATIC_DIR` 指向自备前端覆盖。自行 `make build` 得到的裸二进制仍需自备含 `index.html` 的 Web 静态目录（见 `deploy/README.md`）。

使用宿主目录时，该目录必须能让容器内的 UID 65532 写入。Docker（rootful）需要把宿主机目录授权给 **UID 65532**。默认的 rootless 用户命名空间下，容器内 UID 65532 映射到宿主的 subordinate UID（通常不是 65532），普通用户无法仅靠 `chown 65532` 解决：可以使用挂载选项 `:U` 让 Podman 改写属主，或按实际映射关系授权。上面的 Podman 示例已经用 `keep-id:uid=65532,gid=65532` 映回当前用户，不需要再改属主。权限不足时会在建库或写文件时失败。附件目录如果跨设备挂载，会退化为复制，功能不受影响。

进程以非 root 用户运行，只写入配置指定的数据路径（原生默认相对 cwd，镜像里都在 `/data` 下），日志输出到 stdout。

systemd 用户单元样例在 `deploy/beehive.service`：用 `systemctl --user` 管理，`StateDirectory` 创建目录，`WorkingDirectory` 让默认的相对路径落在该目录内。

### 原生压缩包（免安装）

每个版本在 [GitHub Releases](https://github.com/fishdivinity/BeeHive/releases) 提供 Windows、Linux、macOS 的免安装压缩包，不需要 Docker、Node 或 Go：

- Linux：`beehive-<版本>-linux-amd64.tar.gz`、`beehive-<版本>-linux-arm64.tar.gz`
- macOS：`beehive-<版本>-macos-amd64.tar.gz`、`beehive-<版本>-macos-arm64.tar.gz`
- Windows：`beehive-<版本>-windows-amd64.zip`

压缩包内有 `beehive`（Windows 为 `beehive.exe`）、同一版本的 Web 静态产物、启动脚本（Windows 入口为 `beehive.cmd`，配套 `beehive.ps1`）、README 与许可文件；Release 还提供 `checksums.txt`。Linux/macOS 解压后运行：

```bash
tar -xzf beehive-1.0.0-linux-amd64.tar.gz
cd beehive-1.0.0-linux-amd64
./beehive.sh
```

Windows PowerShell：

```powershell
Expand-Archive .\beehive-1.0.0-windows-amd64.zip
cd .\beehive-1.0.0-windows-amd64
.\beehive.cmd
```

无参数且处于交互终端时，启动脚本会先显示启动菜单：

- 默认所有网卡 `:8080`（本机访问 `http://127.0.0.1:8080`）；也可选择仅本机 `127.0.0.1`、更换端口或退出。
- 8080 被占用时显示提示和下一个空闲端口建议，回车使用建议或输入其他端口；端口范围 `1024-65535`，格式不对或仍被占用会继续提示。
- 服务就绪后自动打开浏览器，并在 `data/.initial_admin_password` 存在时再显示一次初始管理员凭据。终端保持前台并输出日志，按 Ctrl+C 停止。

带参数时直接传给主程序，不显示菜单，例如 `./beehive.sh --listen 127.0.0.1:8081`；非交互终端（CI、计划任务）也保持直通。启动脚本自动使用包内 `web/`，并把数据库、附件、备份、恢复、RAG 缓存与 rclone 配置放在包内 `data/`；这些默认值可用环境变量覆盖。首次启动的初始管理员凭据会显示在终端并写入 `data/.initial_admin_password`。

压缩包不捆绑 `rclone` 和从 BeeCount Cloud 迁库用的 `beecount-cloud-migrate`；远端备份前需自备 `rclone`，迁移旧库请使用标准镜像。macOS 包尚未签名和公证，Windows 可执行文件未签名，首次运行可能出现系统安全提示。从浏览器或聊天工具取得的 zip 可能被 Windows 标记为来自 Internet（Mark of the Web）；可在解压前于 zip 属性中勾选“解除锁定”，或解压后对目录运行 `Get-ChildItem -Recurse -File | Unblock-File`。这类来源标记由传递方式决定，不是压缩包缺字段，代码签名也不会移除它。

## 配置

配置来自环境变量，也可以写在 `.env` 和 `.env.local` 中（后者覆盖前者）。完整键表由 `internal/contract/spec/contract.json` 的 `config_keys` 生成，配置项以那里为准；下面只列运维常改的几项。

自行运行的原生二进制默认使用相对路径（`./beecount.db`、`./data/*`），按进程 cwd 解析。要把它们集中到一个可写目录，可以设置 `WorkingDirectory`（见 `deploy/beehive.service`），或逐个设置对应的路径变量。镜像已经把数据库、附件、备份、恢复、RAG 缓存和 rclone 配置显式设为 `/data` 下的绝对路径；GitHub Release 的压缩包由启动脚本把它们设到解压目录的 `data/` 下。

| 变量 | 默认 | 说明 |
|---|---|---|
| `DATA_DIR` | `/data` | 启动日志的 `data_dir` 展示、缺省初始管理员凭证文件路径，以及设置后的单实例锁位置；不会把数据库/附件等路径拼到它下面 |
| `DATABASE_URL` | `sqlite:///./beecount.db` | 相对路径按进程 cwd 解析；镜像显式设为 `sqlite:////data/beecount.db` |
| `JWT_SECRET` | 占位值 | 仅用于从 BeeCount-Cloud 迁移时一次性导入：源只用该环境变量且目标 `.jwt_secret` 不存在/没有值时，强环境值会被写入文件；文件存在后以文件为准。BeeHive 新部署不要设置 |
| `CORS_ORIGINS` | 三个 localhost | 含 `*` 时非 `development` 环境拒绝启动 |
| `API_PREFIX` | `/api/v1` | 客户端把前缀拼在路径前面，改它等于改契约 |
| `WEB_STATIC_DIR` | `/app/static` | 目录不存在时不注册 SPA 回退路由 |
| `TZ` / `SCHEDULER_TIMEZONE` | 空 | 影响定时任务与无偏移时间的解析 |
| `INVITE_SHARE_ORIGIN` | 空 | 邀请 `share_url` 的固定公开来源；空时按请求公开地址生成（优先反向代理的 `X-Forwarded-*`），反向代理部署无需设置 |
| `LOG_LEVEL` | `info` | 可选 `debug` / `info` / `warn` / `error`（不区分大小写）；同时决定 stdout 与 Web 管理端日志面板（内存最近 1000 条，重启清空）的捕获级别 |
| `REGISTRATION_ENABLED` | `false` | 关闭时注册接口返回 403 |
| `ALLOW_APP_RW_SCOPES` | `true` | 关闭后读写端点只认 Web scope |
| `BOOTSTRAP_ADMIN_EMAIL` | 空 | 与 `BOOTSTRAP_ADMIN_PASSWORD` 同时非空且库中无任何用户时创建管理员；不合法（按注册规则：邮箱含 `@` 且域名含 `.`、密码至少 6 个字符）或只设一个时拒绝创建并记录错误，服务继续启动 |
| `BOOTSTRAP_ADMIN_PASSWORD` | 空 | 仅首启创建使用，不打印；两者都空时自动生成 `owner@example.com` + 16 位随机密码并写 `<DATA_DIR>/.initial_admin_password`（0600，写失败则拒绝创建）；已有任意用户时忽略 |

`LOG_LEVEL` 是 BeeHive 自有扩展，不在上游 `Settings` 中；Web 日志查询的 `level` 参数是在已捕获条目中按最低级别过滤。

监听地址不进环境变量，用命令行 `--listen` 指定（默认 `:8080`，也可写作 `--listen=:8080`）。命令行只接受 `--listen`、`-v`/`--version`、`--version-json`、`-h`/`--help`：`-h`/`--help` 把包含用法、选项、常用环境变量、示例和退出码的中文帮助写到 stdout 并退出 0，版本选项同样写 stdout 并退出 0；未知选项、多余的位置参数（例如 `beehive version`、`beehive sh`）以及 `--listen` 缺值或空值，只把同一份帮助文本写到 stderr 并退出 2，不启动服务；启动或运行失败退出 1。

`BOOTSTRAP_ADMIN_EMAIL` / `BOOTSTRAP_ADMIN_PASSWORD` 与上游一样不在 `Settings` 契约键表内（键表共 67 项，含 BeeHive 自有的 `LOG_LEVEL`），由启动时的管理员初始化逻辑直接读取。

## 数据目录与权限

| 路径 | 权限 | 说明 |
|---|---|---|
| SQLite 数据库所在子目录 | `0770` | 只新建，不改已存在目录的权限 |
| `.beehive.lock` | `0600` | 单实例独占锁文件；设置 `DATA_DIR` 时位于 `DATA_DIR`，未设置时位于 SQLite 数据库文件所在目录。运行期间不要删除；进程退出或崩溃后操作系统自动释放锁，文件保留 |
| 附件/头像/分类图标/备份/恢复/RAG 缓存等目录 | `0755` | 只新建；宿主目录的属主/权限按上文容器 UID 映射方式授权（镜像内为 UID 65532） |
| 普通文件 | `0644` | 部分备份产物（加密 zip、tar 等）为 `0600` |
| `<DATA_DIR>/.jwt_secret` | `0600` | JWT 签名密钥的唯一权威文件；首次启动自动生成 64 位十六进制值，之后直接读取。程序自动维护、请勿手动编辑；随数据卷备份。文件存在但值无效时启动失败，不会静默覆盖 |
| 初始管理员密码文件 | `0600` | 仅当库空且未提供 `BOOTSTRAP_ADMIN_*` 时写 `<DATA_DIR>/.initial_admin_password`（内容同上游 `email:`/`password:` 两行），写入失败则不创建管理员；首次创建成功时同时把邮箱和密码打印到 stdout 一次，已有用户或重启不重复；env 方式不写文件 |

`TMPDIR` 不在契约键表里，由运行库读取环境变量：镜像设为 `/data/tmp`；原生部署可以把它指向一个可写的持久目录，或使用 `deploy/beehive.service` 里的 `PrivateTmp`。

## 契约从哪来

线协议的权威定义在 `internal/contract/spec/contract.json`：每个端点、错误码规则、配置键和实体字段合并规则都在里面。`internal/contract/gen_*.go` 由它生成，不要手改。

```
internal/contract/spec/contract.json  --make gen-->  internal/contract/gen_*.go
```

`make gen-check` 校验生成代码与 spec 是否一致，CI 也会运行。

**要改契约**：编辑 `internal/contract/spec/contract.json`，再运行 `make gen`。

## 目录

| 路径 | 职责 |
|---|---|
| `cmd/beehive` | 主进程：配置 → 路由 → 监听 → 优雅退出 |
| `cmd/contractgen` | 契约生成器与校验器 |
| `cmd/licensegen` | 第三方许可清单生成器与校验器 |
| `internal/app` | 用例编排骨架：流水线、启动部件生命周期 |
| `internal/config` | 环境变量与 `.env` 解析、启动期校验 |
| `internal/contract` | 契约模型、规格与生成代码 |
| `internal/httpx` | 错误信封、中间件链、响应序列化、指标 |
| `internal/routers` | 路由注册与启动自检 |
| `internal/store` | 数据访问的唯一出口 |
| `deploy` | 编排样例：compose、反代配置、systemd 用户单元 |

其余内部包按同步、写入、读取、实时推送和外围服务等领域划分；扩展约定见 `CONTRIBUTING.md`。

## 开发

```bash
make test             # go test ./...
make race             # 带竞态检测
make verify           # 格式 → vet → 竞态 → 生成物与许可清单新鲜度
make gen              # 从 spec 重新生成契约代码
make licenses         # 重新生成 THIRD_PARTY_LICENSES.md
```

`make verify` 是提交前的检查，不包含 lint、漏洞扫描、覆盖率和 fuzz。质量工具版本固定在仓库脚本中，首次运行 `make lint`、`make vulncheck` 或 `make cover` 会安装到 `.tmp/qa-tools/`；`make lint` 只报告比较基线之后新增的问题，`make lint-all` 复查全量。`make release-check` 在发布前本地执行覆盖率下限与 fuzz；`make memcheck` 运行 1 GiB 容器内存冒烟，需要可用的 Docker。

修改依赖后要重新运行 `make licenses` 并提交生成物。MIT/BSD 许可要求在分发副本时保留版权声明与许可全文，容器镜像也属于分发。

## 兼容性基线

| 仓库 | commit |
|---|---|
| BeeCount（Flutter 客户端） | `91d187d` |
| BeeCount-Cloud（Python 服务端，行为基准） | `07c4093` |

## 许可

本项目采用 [AGPL-3.0](LICENSE)：可以自由使用、修改和分发，包括作为网络服务运行。**修改后的版本必须以同一协议公开源码**（第 13 条）。

**源码**：本仓库即对应源码（<https://github.com/fishdivinity/BeeHive>）。通过网络使用本服务的人可以从这里获取 Corresponding Source。

第三方依赖的版权声明与许可全文见 [THIRD_PARTY_LICENSES.md](THIRD_PARTY_LICENSES.md)，容器镜像里也带同一份（`/usr/share/doc/beehive/`）。

闭源集成或不愿公开改动的场景无法接受 AGPL，可以另行取得商业授权：在仓库提 issue，标题注明「商业授权」。贡献者条款见 [CONTRIBUTING.md](CONTRIBUTING.md#贡献的授权)。
