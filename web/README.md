# Web 控制台静态产物

`web/dist/` 是供 Go 服务 `WEB_STATIC_DIR` 托管的本机试跑构建物。`.gitignore` 的 `/web/dist/` 使其不进版本库；产物来自只读上游 `third_party/BeeCount-Cloud/frontend`，不是上游源码目录。Docker 镜像不依赖本机 `web/dist`：`Dockerfile` 的 `frontend-builder` 阶段在构建时拉取固定上游 commit、应用补丁、构建并复制到 `/app/static`（含 `UPSTREAM-*` 许可/来源文件）。

## 上游源码与许可

重建前需自行准备上游 BeeCount-Cloud 前端源码到默认路径 `third_party/BeeCount-Cloud/frontend`；公开仓库不随附 `third_party/`，也可用 ps1 `-SourceDir` 或 sh 环境变量 `SOURCE_DIR` 指定已有副本。脚本只复制到 `.tmp/frontend-build/` 并在副本上打补丁，不修改上游源码。

上游 BeeCount-Cloud 当前 `main` 采用 **GNU AGPL-3.0-only**（仓库根 `LICENSE`；`#172` 起的新发布与提交适用，旧版本仍按各自发布时的许可）。当前 `web/dist` 由该上游前端源代码加上 `scripts/frontend/agpl-footer.patch` 注入的 BeeHive 可见源码入口重建，上游前端代码仍单独按 **AGPL-3.0-only** 提供并保留其版权与许可声明；它**不是 BeeHive 自有前端，也不纳入 BeeHive 的商业授权**。

构建脚本把上游 `LICENSE`、`THIRD-PARTY-NOTICES.md` 与来源修订复制到产物中的 `UPSTREAM-LICENSE`、`UPSTREAM-THIRD-PARTY-NOTICES.md`、`UPSTREAM-REVISION.txt`；分发静态产物或衍生部署时必须保留这些文件，并遵守 AGPL-3.0-only 的源码提供等条款。后续的自有前端将不再依赖上游前端产物。

## 重建

需要网络、Node、pnpm、git：`pnpm install --frozen-lockfile` 从当前 registry 配置安装 260 个包（本机为 `https://registry.npmmirror.com`）。脚本不修改 `third_party/`、全局 pnpm/npm 配置或系统工具。

- PowerShell 7：`pwsh -File scripts/frontend/build_web.ps1`
- POSIX shell：`bash scripts/frontend/build_web.sh`

指定上游路径：`pwsh -File scripts/frontend/build_web.ps1 -SourceDir <上游前端目录>`；`SOURCE_DIR=<上游前端目录> bash scripts/frontend/build_web.sh`。其余可覆盖项：ps1 `-OutputDir`、`-WorkDir`、`-StoreDir`、`-PatchFile`、`-AppVersion`、`-Registry`；sh 环境变量 `OUTPUT_DIR`、`WORK_DIR`、`STORE_DIR`、`PATCH_FILE`、`APP_VERSION`、`REGISTRY`、`PNPM`。

流程：复制上游到 `.tmp/frontend-build/work`（排除 `node_modules`/`dist`）→ 在副本内 `git init` 并应用 [`scripts/frontend/agpl-footer.patch`](../scripts/frontend/agpl-footer.patch) → 以工作区内的 store 执行 `pnpm install --frozen-lockfile` → 在 `VITE_API_BASE_URL=/api/v1`、`CI=1` 下执行上游 `pnpm build`（`tsc -b && vite build`，生产模式，无 source map）→ 发布 `apps/web/dist` 到 `web/dist`。每次构建都重新复制上游并执行依赖安装（需要网络）。默认成功后清理临时 work/store/tmp；`-KeepWork`（PS）或 `KEEP_WORK=1`（sh）保留。`WORK_DIR`/`STORE_DIR`（ps1 参数或 sh 环境变量）必须位于 `.tmp/frontend-build/` 之下，越界路径会在任何删除前被拒绝。日志写入 `.tmp/frontend-build/build-web.log`（sh 为 `build-web-sh.log`）。

上游 `packageManager` 为 `pnpm@10.15.1`；脚本在首次调用 `pnpm` 之前设置 `COREPACK_ENABLE_PROJECT_SPEC=0`、`COREPACK_ENABLE_STRICT=0`、`COREPACK_ENABLE_NETWORK=0` 与 `npm_config_manage_package_manager_versions=false`，不按项目 spec 下载/切换 pnpm，直接使用 PATH 上已有的 pnpm（本次验证为 10.27.0，npm 全局 shim），不改全局环境。若 PATH 上只有 corepack shim 且本地没有可用的 pnpm 缓存，`pnpm --version` 会失败而不是联网下载。脚本把 `TEMP/TMP/TMPDIR` 指向 `.tmp/frontend-build/tmp`，因为 esbuild 退出时会删除自己的临时目录，而本机 Windows 用户级 Temp 对子进程报 `Access is denied`。

文本预检：`python scripts/qa/check_web_artifact.py --dir web/dist`。这是文本级检查，不是浏览器测试；部署产物还须在 Linux 大小写敏感文件系统上重跑该脚本。

本机试运行（数据、DB、附件/备份目录都用临时路径，不指向用户数据）：

```powershell
$env:WEB_STATIC_DIR = '<仓库绝对路径>\web\dist'
$env:APP_ENV = 'production'
$env:JWT_SECRET = '<至少 32 字节的随机值>'
$env:DATA_DIR = '<临时数据目录>'
$env:DATABASE_URL = 'sqlite:///D:/<临时目录>/beehive.db'
# 可选：ATTACHMENT_STORAGE_DIR / BACKUP_STORAGE_DIR / RESTORE_DIR / RAG_INDEX_CACHE_DIR 指向同一临时目录
go run ./cmd/beehive --listen 127.0.0.1:18090
```

Go 侧 `internal/routers/spa.go` 使用显式 `staticContentTypes` 表（`.svg → image/svg+xml`、`.webmanifest → application/manifest+json` 等，不依赖操作系统 MIME 表），由 `internal/routers/spa_mime_test.go` 的 `TestSPAStaticMIME`、`TestStaticContentTypeMapping` 锁定；运行旧二进制前需重新构建 Go 服务。

## 对上游的修改

全部集中在 [`scripts/frontend/agpl-footer.patch`](../scripts/frontend/agpl-footer.patch)（LF 换行，未修改上游文件）：

| 文件 | 改动 |
|---|---|
| `apps/web/src/components/AgplSourceLink.tsx`（新增） | 页脚组件：同时链接 BeeHive 源码（`https://github.com/fishdivinity/BeeHive`）与上游固定 commit 的 `frontend/` 源码（`TNT-Likely/BeeCount-Cloud`，固定版本见 `Dockerfile` 的 `WEB_COMMIT` 与产物内 `UPSTREAM-REVISION.txt`），可见文字分别标注 BeeHive 源码与上游 Web 源码，根节点带 `data-beehive-agpl-source="true"` |
| `apps/web/src/layout/AppLayout.tsx` | 在 `<main>` 后渲染页脚（移动端 `pb-24` 避开底部导航） |
| `apps/web/src/pages/LoginPage.tsx` | 登录页改为纵向 flex，底部渲染同一页脚 |

脚本先在工作副本内 `git init` 再 `git apply`：工作副本位于外层仓库内，不 `init` 时 `git apply` 会按外层仓库根解析补丁路径并静默跳过（exit 0 但不改文件）。应用后脚本断言三个文件均包含 `AgplSourceLink`；上游升级导致补丁失配时脚本报错停止。

## 已知限制

- 上游界面仍是 BeeCount Cloud 的品牌、文案与功能；补丁只增加 BeeHive 与上游的 AGPL 源码入口页脚，不改变上游许可或商标归属。
- 未做登录后的浏览器验证：已验证的是无头 Chrome 渲染 `/login`（1360×900 截图页脚可见）与 `/app/overview` 未登录跳转到 `/login`；`AppLayout` 的登录态页脚由源码、构建产物和 CSS 类核对。
- 大小写敏感文件系统上的预检、Linux 部署与真实浏览器视觉检查（移动端/各页面页脚位置）尚未进行。
- 页脚链接 `https://github.com/fishdivinity/BeeHive` 与上游固定 commit 链接目前只保证写入产物；不声明目标当前已公开或匿名可达，发布前需复测 200。
- 当前产物仍使用上游界面与品牌文案；上游许可、第三方声明、修订与构建补丁独立记录在 `UPSTREAM-*` / `UPSTREAM-BUILD-PATCH.diff` 文件中，不能视为自有前端。AGPL 源码义务的最终合规性（尤其修改后前端的对应源码提供方式）需在发布前确认。
