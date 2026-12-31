# 更新日志

## 未发布

### 新增

- 兼容 BeeCount App 的账号与安全能力：注册、登录、刷新令牌、登出，TOTP 两步验证与恢复码，设备管理、个人访问令牌（PAT）与客户端版本门禁。
- 双向同步与共享账本：增量推送/拉取、首次全量快照、账本列表、WebSocket 实时推送，共享账本的邀请、成员角色、成员统计、退出/移除与数据隔离。
- Web 写入与查询：交易、账户、分类、标签、预算的增改删与批量操作、幂等键、统计/分析/净值/预算用量、深分页查询与 CSV 导出。
- 附件与个人资料：交易附件、分类图标、头像的上传与下载、引用计数清理，个人资料、外观与 AI 配置同步。
- AI 与导入：文档 RAG 索引与引用问答、AI 文本/图片记账、CSV/XLSX 导入的预览/进度/取消、汇率代理与缓存。
- 备份与恢复：rclone 远端与定时计划、加密 zip 备份、恢复准备/下载/提取、备份产物上传与管理。
- 管理能力：用户与设备管理、日志与健康检查、数据清理、RAG 索引状态、同步失败记录与调试快照。
- MCP 服务：55 个工具（26 读 / 29 写）、2 个 resources、2 个 prompts，PAT 专属鉴权、调用审计、周期规则与可查询/续跑的操作状态。
- 私有部署：单二进制 + SQLite + 单数据卷，非 root 容器镜像内置 rclone、时区数据、构建时拉取的 RAG 文档索引与上游 AGPL Web 控制台静态产物；裸二进制仍通过 `WEB_STATIC_DIR` 提供 Web。
- 从 BeeCount Cloud 迁移：标准镜像内置 `beecount-cloud-migrate`，支持受控离线迁移、`--verify` 校验、`--resume` 续跑、`--copy-assets` 资产复制与 `--reverse-export` 反向导出回滚；提供一次性 Compose 样例与 PowerShell/POSIX sh 封装脚本。迁移结果启动时自动前滚到当前 Go schema。
- 兼容 BeeCount Cloud 1.13.0 的账户与年度回顾能力：账户支持“不计入总资产”偏好（`excludeFromTotal`）、年度回顾提醒（`POST /api/v1/profile/annual-reminder`）与年度故事只读汇总（`GET /api/v1/read/ledgers/{id}/annual-story`）；共享账本对非 Owner 隐藏账户期初余额，并校验交易引用的账户与分类属于账本所有者；账户类型与资产/负债余额规则与上游一致。
- 兼容 BeeCount Cloud 1.13.1 / BeeCount App 4.3.2：个人资料新增 `github_community` 同步（只读 GitHub 令牌、社区荣誉与偏好；WS 不携带内容）；内置上游 Web 对齐 1.13.1；Web AI 增模型发现、扩展的 provider 连通性测试与思考参数，以及默认关闭的国内合规开关 `AI_DOMESTIC_ONLY`。

### 变更

- 共享账本邀请的 `share_url` 在未设置 `INVITE_SHARE_ORIGIN` 时按本次请求的公开地址生成（优先反向代理传来的 `X-Forwarded-Proto` 与 `X-Forwarded-Host`，否则使用请求自身）；多域名入口只需在反向代理配置，显式设置仍作为固定主域名的覆盖。
- 写入数据库、备份元数据、上传快照与校验和的 JSON 编码按 Python 版语义对齐（含数字类型、转义与缩进）。
- `/sync/full` 使用进程内快照缓存：每个账本一条，版本取账本游标与账本所有者用户级游标的最大值，恢复备份成功提交后失效。
- 数据库 schema 升至 v14：v10 使恢复操作写入的变更可以没有设备字段并记录真实操作用户，新增交易移动回执/退役、用户通知已读与迁移运维表；v12 增加账户“不计入总资产”列，v13 增加年度提醒表，v14 为个人资料增加 GitHub 社区同步字段；ETL 源已更新到 `0031_github_community`，Cloud 兼容号升至 1.13.1，`/version` 推荐 App 升至 4.3.0，版本兼容常量固定为产品值，不受环境变量覆盖。

### 修复

- 修复恢复备份产生的同步变更按设备过滤时在其他设备不可见、操作者字段为空的问题。
- 修复共享账本所有者的用户级变更被 `/sync/full` 旧快照缓存遮住、恢复备份后缓存未失效的问题。
- 修复数据库或文件中的 JSON 数值类型在往返后从整数变成浮点数、以及部分文件字节与 Python 版不一致的问题。

### 升级须知

- 从 BeeCount Cloud 升级需要维护窗：停止旧服务与全部写者后，执行一次性离线迁移并校验（命令见 `beecount-cloud-migrate --help`）；源库与源资产只读保留作回滚锚点。升级前请备份源库与资产。
- 迁移只接受已在官方 BeeCount Cloud **1.13.1** 上升级到 Alembic `0031_github_community` 的源库；更早版本不提供向下兼容，不能直接迁移，请先在官方 Cloud 升级到 1.13.1 并停服。
- 迁移源仅支持 SQLite：PostgreSQL 连接串、数据目录或备份会被识别并拒绝。不要直接把 `DATABASE_URL` 改为 SQLite（不会搬运数据）；单用户自用可通过 BeeCount App 的移动端同步替代（多用户、共享账本或仅存于旧服务器的数据不适用），详见迁移指南。
- 写入开启后回滚优先使用 `--reverse-export --verify` 生成 Python 版 schema 启动旧镜像；需阅读并接受损失报告（`change_log.created_at` 等无法无损还原）。不接受损失时只能恢复切换前备份，将丢失切换后的写入。
- schema 没有降级迁移；旧 Go 二进制会拒绝打开较新版本的数据库，换回旧 Go 镜像前须恢复升级前备份。
- Docker 镜像在构建时从上游固定 commit 生成并内置 Web 控制台静态产物（AGPL-3.0-only，含 `UPSTREAM-*` 许可/来源与页脚源码入口）；裸二进制部署仍需自备含 `index.html` 的目录并通过 `WEB_STATIC_DIR` 指定；面向网络提供时页面需带可访问的源码入口（AGPL §13）。
