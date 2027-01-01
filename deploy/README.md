# 部署样例

`deploy/` 是同一份镜像/二进制的编排样例：镜像以 UID `65532` 运行，可写内容都在 `/data`，镜像默认 `APP_ENV=production`。配置键的唯一定义在 [`internal/contract/spec/contract.json`](../internal/contract/spec/contract.json)（说明见根 [`README.md`](../README.md#配置)），这里只列编排所需的项。

| 样例 | 适用场景 | 运行方式 |
|---|---|---|
| `docker-compose.yml` | 有 Docker Compose | 单容器 + 命名卷 `beehive-data:/data`，镜像 `beehive:latest`，`8080:8080` |
| `beehive.service` | 裸二进制 + `systemd --user` | `%h/.local/bin/beehive --listen 127.0.0.1:8080`，`StateDirectory=beehive` |
| `beehive.container` + `beehive-data.volume` | 无根 Podman Quadlet + `systemd --user` | 生成 `beehive.service`，发布 `127.0.0.1:8080`，命名卷挂 `/data` |
| `Caddyfile` | 公网入口/TLS 反代 | Caddy 终结 HTTPS 并反代 `127.0.0.1:8080` |
| `nginx.conf` | 宿主 Nginx 反代 | 站点片段，转发到 `127.0.0.1:8080`，域名与证书需自行替换 |
| `apache.conf` | 宿主 Apache 2.4.47+ 反代 | VirtualHost 片段，转发到 `127.0.0.1:8080`，域名与证书需自行替换 |

从旧 BeeCount Cloud 数据卷迁移到新的 BeeHive 数据卷见 [beecount-cloud-migrate.md](beecount-cloud-migrate.md)。

`Caddyfile` 读取 `ACME_EMAIL`（必填，未设置时 `email` 无参数、Caddyfile 解析失败）与 `BEEHIVE_HOST`（默认 `beehive.example.com`）。启动或校验时显式传入两者，例如 `ACME_EMAIL=ops@example.com BEEHIVE_HOST=beehive.example.com caddy validate --config deploy/Caddyfile`，把 `validate` 换成 `run` 即启动；不要把真实邮箱写进仓库。上传上限 128MB，`flush_interval -1` 保持 WebSocket 与 MCP Streamable HTTP 不被缓冲。走反代时建议让 BeeHive 只监听回环：`beehive.service` 直接监听宿主回环；`beehive.container` 的 `PublishPort=127.0.0.1:8080:8080` 只限制宿主监听地址，端口转发进容器后 BeeHive 看到的对端不保证是回环；`docker-compose.yml` 的 `8080:8080` 绑所有网卡，仅直连时使用，放到 Caddy 后面时改成 `127.0.0.1:8080:8080` 或由防火墙挡住 8080。监听地址和客户端 IP 还原是两件事，见下段。对外域名不同源时把 `CORS_ORIGINS` 设为实际来源（非 development 环境拒绝 `*`）。

共享账本的邀请 `share_url` 默认按本次请求的公开地址生成：反向代理部署优先使用 `X-Forwarded-Proto` 与 `X-Forwarded-Host`，否则使用请求自身的协议与 Host；因此域名只在反向代理配置，代理需把这两个头设成实际对外值（Caddy 的 `reverse_proxy` 默认会发送；自建 Nginx 需显式设置），BeeHive 不需要再填一份。没有反向代理且希望邀请链接固定使用主域名时，设置 `INVITE_SHARE_ORIGIN`；显式设置优先于请求地址。信任转发头的前提是 BeeHive 只经可信反向代理暴露，代理应覆盖客户端自带的同名头；不要把服务直接开放给不可信网络。

客户端 IP 仅在 BeeHive 实际看到的 TCP 对端是回环地址时从 `X-Forwarded-For` 还原（校验为合法 IP，并从右向左跳过可信代理）；只有宿主进程直连宿主上的反向代理（例如裸二进制 `beehive.service` + 宿主 Nginx/Caddy）满足这个条件。代理必须把真实客户端地址追加或覆盖到该头，不能原样透传客户端输入。反代位于容器网络（如 Nginx 容器经 `beehive:8080` 访问 BeeHive 容器）时，对端是容器地址；宿主端口转发进容器时对端也不保证为回环。这些情况下 1.0.0 不会还原客户端 IP，认证/邀请限流与设备审计按代理地址计；显式可信代理白名单尚未在 1.0.0 提供。

`nginx.conf` 与 `apache.conf` 是上述宿主回环反代的站点片段，都指向 `127.0.0.1:8080`，并设置 WebSocket、流式响应、128 MiB 请求体与转发头。Nginx 片段放在 `http {}` 的 `conf.d` 之类 include 位置；Apache 片段需要 Apache 2.4.47+，并启用 `mod_ssl`、`mod_proxy`、`mod_proxy_http`、`mod_headers`、`mod_alias`。两者都要先替换示例域名与 `/etc/beehive/certs/` 下的证书，并分别用 `nginx -t` / `apachectl configtest` 校验。把 upstream 改成容器网络中的 `beehive:8080` 或其他主机时，反代仍可工作，但客户端 IP 的还原条件与上段相同。

## 密钥与环境文件

镜像默认 `APP_ENV=production`。JWT 密钥只保存在数据目录的 `.jwt_secret` 文件（容器内 `/data/.jwt_secret`，权限 `0600`）：首次启动由程序生成 32 字节随机密钥并写入，之后直接读取该文件，不通过环境变量传入，也无需用户手工生成或记忆。文件头部带有“请勿手动编辑”的说明；请连同数据卷一起备份，重启或重建容器只要复用同一个 `/data` 卷就会继续使用原密钥。删除或替换该文件会使已签发会话以及已保存的 2FA 密钥失效。

从 BeeCount-Cloud 迁移时，如果源服务只通过强 `JWT_SECRET` 环境变量提供密钥、没有 `.jwt_secret`，可在首次启动 BeeHive 时临时传入该旧值：只有在 `.jwt_secret` 不存在或没有值时，程序才会把它一次性写入文件；文件存在后环境变量不再覆盖文件。BeeHive 自身的新部署不需要配置 `JWT_SECRET`。

需要配置首个管理员或其他变量时，可另建 `.beehive.env`（权限 0600，不入仓库、不打进镜像）并通过 `--env-file` 传入；其中不需要也不建议写 `JWT_SECRET`。

首个管理员可在同一份 `.beehive.env` 里加 `BOOTSTRAP_ADMIN_EMAIL` 与 `BOOTSTRAP_ADMIN_PASSWORD`（至少 6 个字符，建议强随机密码，权限 0600，勿提交）：服务仅在数据库没有任何用户时创建一次该管理员，已有任意账号时忽略且不改密码，完成首次登录改密后可从 env 移除。两者都不设置时，空库首次启动会自动创建 `owner@example.com`，随机 16 位密码写入容器 `/data/.initial_admin_password`（0600），并在首次创建成功时把邮箱和密码打印到容器 stdout 一次（`docker logs` 可见）；已有用户或重启不再输出，环境变量提供的密码不打印。读取后请立即改密并删除该文件。只设置其中一个或值不合法（邮箱格式/密码长度按注册规则）时不会创建管理员，服务记录错误后继续启动。`docker run --env-file`、systemd `EnvironmentFile` 与 Quadlet `EnvironmentFile` 直接透传这些变量；Compose 样例已声明这两个可选变量。

- Compose：`docker build -t beehive:latest .` 后执行 `docker compose -f deploy/docker-compose.yml up -d`；命名卷 `beehive-data:/data` 必须保留，数据库、附件与 `.jwt_secret` 都在其中。镜像已内置 Web 控制台，无需挂载 `web/dist`；若配置引导管理员或其他可选变量，可加 `--env-file .beehive.env`。
- 裸二进制 `beehive.service`：JWT 密钥自动保存在 `StateDirectory` 的 `.jwt_secret`，无需配置；需要设置 `APP_ENV=production`、`BOOTSTRAP_ADMIN_*` 等环境变量时，把文件放到 `~/.config/beehive/env`，取消单元里 `EnvironmentFile=%h/.config/beehive/env` 的注释（不要写 `JWT_SECRET`）。不设置 `APP_ENV` 时原生二进制的默认值是 `development`（允许占位密钥与通配来源），只适合本机开发。
- Quadlet `beehive.container`：固定读取 `%h/.config/beehive/env`，文件必须存在，但可以留空；JWT 密钥自动保存在 `beehive-data.volume` 的 `.jwt_secret`，不走环境变量。旧版 Podman（#17906 修复前）会把 `%h` 当相对路径并拼上单元目录，届时把该行改为绝对路径。

镜像的 `ENV` 已把 `DATA_DIR`、`DATABASE_URL`、附件/备份/恢复/RAG 缓存/rclone 配置与 `TMPDIR` 指到 `/data` 下；`/data` 一个卷即可全量备份。

## 原生压缩包（免安装）

GitHub Release 附带五个原生包：Linux 与 macOS 的 amd64/arm64（`.tar.gz`），以及 Windows amd64（`.zip`）。解压后目录内有主程序、`web/`、启动脚本（Windows 入口为 `beehive.cmd`，配套 `beehive.ps1`）与许可文件；首次运行 `beehive.sh` 或 `beehive.cmd` 时在解压目录创建 `data/`。它不依赖 Node、Go 或 Docker，也不注册系统服务；需要常驻时按 systemd、launchd 或 Windows 任务计划程序自行配置。

无参数且处于交互终端时，启动器会检查端口并显示启动菜单；菜单内容、端口重试、自动打开浏览器与初始凭据显示见根 [`README.md`](../README.md) 的「原生压缩包（免安装）」。带参数或非交互环境直接运行主程序，不显示菜单。Windows 交互逻辑在 `beehive.ps1`，macOS/Linux 在 `beehive.sh`。

启动脚本显式设置以下默认值，外部同名环境变量优先：

- `WEB_STATIC_DIR` → `<解压目录>/web`
- `DATA_DIR` → `<解压目录>/data`
- `DATABASE_URL` → `<DATA_DIR>/beecount.db`
- `ATTACHMENT_STORAGE_DIR`、`BACKUP_STORAGE_DIR`、`BACKUP_STAGING_DIR`、`RESTORE_DIR`、`RAG_INDEX_CACHE_DIR`、`RCLONE_CONFIG_PATH`、`TMPDIR` → `DATA_DIR` 下对应的子目录或文件
- `APP_ENV` → `production`

`web/` 由 `Dockerfile` 的 `frontend-builder` 阶段产出，包含 `UPSTREAM-*` 许可与来源文件；同一 tag 的五个原生包共用同一份 Web 产物。镜像仍由 `Dockerfile` 自行构建 `/app/static`。

与镜像的差异：原生包不包含 `rclone`、`beecount-cloud-migrate` 和镜像内 `/app/data` 的预置 RAG 文档索引。远端备份前需把 `rclone` 放入 PATH 或设置 `RCLONE_BINARY`；迁移旧库请使用标准镜像内的迁移工具。

## 单实例与数据目录

BeeHive 以本地数据目录为粒度使用 `.beehive.lock` 独占锁：设置 `DATA_DIR` 时锁在 `DATA_DIR`，未设置时锁在 SQLite 数据库文件所在目录。同一数据目录只允许一个 beehive 进程，第二个进程会在启动时报错退出；进程退出或崩溃后操作系统自动释放锁，运行期间不要删除锁文件。

多个容器各自挂载独立的数据卷时互不影响，可以各跑一个 BeeHive；两个容器共用同一数据卷（指向同一数据目录）时会被锁阻断。迁移前先停掉使用该数据目录的服务。

## 裸二进制（systemd --user）

```bash
make build
install -Dm755 bin/beehive ~/.local/bin/beehive
mkdir -p ~/.config/systemd/user ~/.config/beehive
cp deploy/beehive.service ~/.config/systemd/user/
# 按上一节写 ~/.config/beehive/env，并取消单元里 EnvironmentFile 的注释
systemctl --user daemon-reload
systemctl --user enable --now beehive.service
journalctl --user -u beehive.service -f
```

`StateDirectory=beehive` 在 `$XDG_STATE_HOME/beehive` 创建并归属当前用户的目录（默认 `~/.local/state/beehive`），单元里对应的 `WorkingDirectory`、`DATA_DIR`、`ReadWritePaths` 都用 `%S/beehive`（`%S` 即 `$XDG_STATE_HOME`），自定义 `XDG_STATE_HOME` 时仍与 `StateDirectory` 一致。原生二进制的相对默认路径（`./beecount.db`、`./data/*`）按 `WorkingDirectory` 落在该目录；`DATA_DIR` 影响启动日志里的展示值、未提供 `BOOTSTRAP_ADMIN_*` 时自动生成的初始管理员凭证文件路径，以及设置后的单实例锁位置（未设置时锁在 SQLite 数据库文件所在目录）。`ProtectSystem=strict`、`ProtectHome=read-only`、`ReadWritePaths` 与 `PrivateTmp=true` 属于挂载命名空间硬化：**在支持非特权用户命名空间的系统上**，持久化写权限限制在 state 目录，另给私有可写的 `/tmp`；系统不支持时 systemd 会跳过这些挂载类加固，`NoNewPrivileges`、`RestrictSUIDSGID` 等仍生效，不能当作无条件强隔离。Web 产物可从 `%h/.local/share/beehive/web` 只读访问；目录不存在时服务照常启动，只提供 API。

## Podman 无根（Quadlet）

```bash
podman build -t localhost/beehive:latest .

mkdir -p ~/.config/containers/systemd ~/.config/beehive ~/.local/share/beehive/web
cp deploy/beehive.container deploy/beehive-data.volume ~/.config/containers/systemd/
# 写 ~/.config/beehive/env（0600，仅其他可选变量；JWT 密钥自动保存在数据卷）；按「Web 静态产物」准备目录，或注释掉单元里的静态挂载行
systemctl --user daemon-reload
systemctl --user start beehive.service
systemctl --user status beehive.service
journalctl --user -u beehive.service -f
# 需要未登录开机自启时：
loginctl enable-linger "$USER"
```

`beehive.container` 生成的服务名是 `beehive.service`，`[Install] WantedBy=default.target` 由生成器在 `daemon-reload` 时接好，所以直接 `start beehive.service` 即可；`.container` 本身不是 systemd 单元名。生成的服务与裸二进制样例同名，两种方式二选一安装。更换本地镜像后执行 `systemctl --user restart beehive.service`（样例不启用自动更新）。Quadlet 没有 `create_host_path: false` 这样的条件挂载：静态挂载源必须事先存在并含 `index.html`，否则容器会因缺 `index.html` 启动失败；没有 Web 产物时注释掉 `Volume=%h/.local/share/beehive/web:/app/static:ro,Z`，服务仍提供 API。

数据权限：

- 默认使用 `.volume` 命名卷 `beehive-data`。空卷首次挂载时 Podman 把镜像中属主为 `65532:65532` 的 `/data` 复制进卷，容器内 UID 65532 可直接写，不需要 `keep-id` 或修改宿主权限。
- 改用宿主目录 bind mount 挂 `/data` 时，rootless 默认用户命名空间会把容器 UID 65532 映射到 subordinate UID，宿主当前用户拥有的目录对它不可写。二选一：`[Container]` 加 `UserNS=keep-id:uid=65532,gid=65532`（把容器 UID/GID 65532 映射回宿主当前用户）；或挂载加 `:U`（`Volume=%h/.../data:/data:U`，Podman 会改写该目录属主，仅用于专用数据目录）。
- SELinux enforcing 的 Fedora/RHEL 等主机上，无根 Podman 的 bind mount 默认没有容器标签，容器内进程读不到源目录（静态目录会被 Go 判为缺 `index.html` 而启动失败）。样例的静态挂载带 `:ro,Z`：`Z` 给这个专用目录打私有 `container_file_t` 标签，**会改写源目录标签，不要与其他容器共享该目录**；改用 `:U` 的数据目录同样写成 `:U,Z`。非 SELinux 主机（AppArmor/Ubuntu）忽略 `Z`。
- 只读静态目录保持目录 `0755`、文件 `0644`，保证容器内 UID 65532 可读。

## RAG 文档索引（`/app/data`）

镜像构建时由 `docs-index-fetcher` 阶段从 BeeCount-Website 仓库的 `data/` 拉取 `docs-index.{zh,en}.sqlite` 与 `docs-index.hash` 并复制到 `/app/data`（与上游 BeeCount-Cloud 同源）。默认固定到某个 Website commit 并核对语料 hash；可用构建参数覆盖仓库/commit/hash，例如镜像源：

```bash
docker build \
  --build-arg DOCS_INDEX_REPO=https://example.invalid/BeeCount-Website.git \
  --build-arg DOCS_INDEX_COMMIT=db691c3f031b28853cd8ef60c9ea2e30f5ff296e \
  --build-arg DOCS_INDEX_HASH=b02562712b5700a12fea0f2ef45404d7892d9eebcf8c30bc95422e4c5fea7185 \
  -t beehive:latest .
```

拉取失败、commit 不一致或语料 hash 不匹配都会让镜像构建失败，不再生成静默缺索引的镜像。需要验证内置索引可用时，在容器内检查 `/api/v1/ai/docs-index/status` 与一次 `/ai/ask` 命中；需要出网时不要把这个阶段当成离线构建保证。**发布构建要在证据中记录实际使用的 `DOCS_INDEX_REPO`、commit、语料 hash 与 SQLite 文件 sha256**。

## Web 控制台静态产物（`/app/static`）

Docker 镜像会拉取上游 BeeCount-Cloud 的固定 commit（`WEB_REPO` / `WEB_COMMIT` 构建参数），应用 `scripts/frontend/agpl-footer.patch` 后在构建阶段生成上游 Web 静态产物，并复制到 `/app/static`；镜像同时包含 `UPSTREAM-LICENSE`、`UPSTREAM-THIRD-PARTY-NOTICES.md`、`UPSTREAM-REVISION.txt` 与 `UPSTREAM-BUILD-PATCH.diff`。上游前端仍单独按 AGPL-3.0-only 声明，不纳入 BeeHive 自有/商业授权。版本库不包含 `web/dist`；`docker compose` 与 Quadlet 样例都不需要再挂载 `web/dist`。

如需使用自备前端覆盖镜像内产物，设置 `WEB_STATIC_DIR` 并把它只读挂载到该目录（目录必须存在且含 `index.html`）；不覆盖时直接使用镜像内置产物。裸二进制样例仍读取 `%h/.local/share/beehive/web`，没有该目录时 Go 会关闭 SPA 回退路由、仅提供 API。

部署给用户的 Web 控制台必须带可见的 AGPL §13 对应源码入口（页脚或关于页指向 BeeHive 源码仓库）；交付前运行：

```bash
python scripts/qa/check_web_artifact.py --dir web/dist
```

该脚本只做文本级预检（`index.html`、本地资源引用按目录项大小写精确匹配、源码 URL 文本存在；`//host/...` 协议相对地址按外部链接处理），不检查页面渲染。**在 Windows 等大小写不敏感文件系统上运行通过不能证明 Linux 容器内资源大小写匹配**：最终必须在 Linux/大小写敏感存储上对实际部署的产物再跑预检，并在浏览器确认页脚可见。版本库当前不包含 Web 前端构建产物；镜像构建时按固定上游 commit 生成，发布前需在容器内验证 `/app/static` 与页脚。
