#!/usr/bin/env bash
# 从上游 BeeCount-Cloud 前端副本构建 Web 控制台静态产物到 web/dist。
# 前置：公开仓库不随附 third_party/；需自行准备上游前端到
# third_party/BeeCount-Cloud/frontend，或用 SOURCE_DIR 指定已有副本。
# 上游 BeeCount-Cloud 当前采用 GNU AGPL-3.0-only；本产物来自该上游并注入 BeeHive
# 的可见源码入口，上游代码单独按 AGPL-3.0-only 提供，不属于 BeeHive 自有前端或商业授权。
# 产物必须附带上游 LICENSE、THIRD-PARTY-NOTICES.md 与来源修订（复制为 UPSTREAM-* 文件）。
# 流程：复制上游到 .tmp/frontend-build/work → 在副本内 git init 并应用
# scripts/frontend/agpl-footer.patch 注入 BeeHive 的 AGPL §13 可见源码入口（仅改副本，
# 不改上游源码）→ pnpm install --frozen-lockfile → 构建 → 发布到 web/dist。
# 默认成功后删除临时 work/store/tmp，KEEP_WORK=1 保留。依赖安装需要网络；上游源目录
# 与全局 pnpm/npm 配置不会被修改。脚本使用 PATH 上已有的 pnpm：在任何 pnpm 调用前
# 禁用 corepack 的项目 spec 解析与 pnpm 自管理版本切换。
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
TMP_BASE="$ROOT/.tmp/frontend-build"
OUTPUT_DIR="${OUTPUT_DIR:-$ROOT/web/dist}"
WORK_DIR="${WORK_DIR:-$TMP_BASE/work}"
STORE_DIR="${STORE_DIR:-$TMP_BASE/pnpm-store}"
SOURCE_DIR="${SOURCE_DIR:-$ROOT/third_party/BeeCount-Cloud/frontend}"
PATCH_FILE="${PATCH_FILE:-$ROOT/scripts/frontend/agpl-footer.patch}"
PNPM="${PNPM:-pnpm}"
KEEP_WORK="${KEEP_WORK:-0}"
LOG_FILE="$TMP_BASE/build-web-sh.log"

# 规范化路径（解析 . 与 ..；不要求目标已存在），供 rm -rf 前的越界校验使用。
abspath() {
  local p="$1" part last joined
  local -a parts=() out=()
  [[ "$p" == /* ]] || p="$PWD/$p"
  IFS='/' read -r -a parts <<< "$p"
  for part in "${parts[@]}"; do
    case "$part" in
      ''|'.') ;;
      '..')
        if ((${#out[@]} > 0)); then
          last=$((${#out[@]} - 1))
          unset 'out[last]'
        fi
        ;;
      *) out+=("$part") ;;
    esac
  done
  joined="$(IFS=/; printf '%s' "${out[*]}")"
  printf '/%s\n' "$joined"
}

# 只允许清理/写入 TMP_BASE 之内的临时目录；TMP_BASE 本身也不允许。
assert_under_tmp() {
  local p="$1" name="$2"
  case "$p" in
    "$TMP_BASE"/*) ;;
    *) echo "$name 必须位于 $TMP_BASE 下：$p" >&2; exit 1 ;;
  esac
}

TMP_BASE="$(abspath "$TMP_BASE")"
WORK_DIR="$(abspath "$WORK_DIR")"
STORE_DIR="$(abspath "$STORE_DIR")"
OUTPUT_DIR="$(abspath "$OUTPUT_DIR")"
assert_under_tmp "$WORK_DIR" "WORK_DIR"
assert_under_tmp "$STORE_DIR" "STORE_DIR"

mkdir -p "$TMP_BASE"
exec > >(tee "$LOG_FILE") 2>&1

cleanup() {
  if [ "$KEEP_WORK" != "1" ]; then
    rm -rf -- "$WORK_DIR" "$STORE_DIR" "$TMP_BASE/tmp"
  fi
}
trap cleanup EXIT

[ -d "$SOURCE_DIR" ] || { echo "上游前端目录不存在：$SOURCE_DIR" >&2; exit 1; }
[ -f "$PATCH_FILE" ] || { echo "补丁不存在：$PATCH_FILE" >&2; exit 1; }
[ "$(basename "$OUTPUT_DIR")" = "dist" ] || { echo "OUTPUT_DIR 末级目录必须是 dist：$OUTPUT_DIR" >&2; exit 1; }

# 必须在首次调用 pnpm 之前生效：忽略上游 packageManager 声明的 pnpm@10.15.1，
# 不让 corepack 按项目 spec 联网下载/切换；实际使用 PATH 上已有的 pnpm。
export COREPACK_ENABLE_STRICT=0
export COREPACK_ENABLE_PROJECT_SPEC=0
export COREPACK_ENABLE_NETWORK=0
export npm_config_manage_package_manager_versions=false
export CI=1
# 把 esbuild 等工具的临时目录限制在工作区内，避免用户级 Temp 权限问题。
export TMPDIR="$TMP_BASE/tmp"
mkdir -p "$TMPDIR"
export TEMP="$TMPDIR" TMP="$TMPDIR"
export VITE_API_BASE_URL="${VITE_API_BASE_URL:-/api/v1}"
if [ -n "${APP_VERSION:-}" ]; then export VITE_APP_VERSION="$APP_VERSION"; fi

NODE_VERSION="$(node --version)"
PNPM_VERSION="$("$PNPM" --version)"
GIT_VERSION="$(git --version)"
DECLARED="$(sed -n 's/.*"packageManager": *"\([^"]*\)".*/\1/p' "$SOURCE_DIR/package.json" | head -n1)"

echo "== BeeHive Web build $(date -Iseconds 2>/dev/null || date) =="
echo "repo      : $ROOT"
echo "source    : $SOURCE_DIR"
echo "work      : $WORK_DIR"
echo "store     : $STORE_DIR"
echo "output    : $OUTPUT_DIR"
echo "patch     : $PATCH_FILE"
echo "tools     : node=$NODE_VERSION pnpm=$PNPM_VERSION $GIT_VERSION"
echo "upstream  : packageManager=${DECLARED:-(none)}；使用 PATH 上已有 pnpm=$PNPM_VERSION（COREPACK_ENABLE_PROJECT_SPEC=0、COREPACK_ENABLE_NETWORK=0、npm_config_manage_package_manager_versions=false 已在调用 pnpm 前生效；不改全局环境）"
echo "build env : VITE_API_BASE_URL=$VITE_API_BASE_URL VITE_APP_VERSION=${VITE_APP_VERSION:-(unset: package.json version)} CI=$CI"

# 1) 复制上游到临时工作区（third_party 只读）
rm -rf -- "$WORK_DIR"
mkdir -p "$WORK_DIR"
if command -v rsync >/dev/null 2>&1; then
  rsync -a --exclude node_modules --exclude dist --exclude .git "$SOURCE_DIR"/ "$WORK_DIR"/
else
  cp -a "$SOURCE_DIR"/. "$WORK_DIR"/
  rm -rf -- "$WORK_DIR/node_modules" "$WORK_DIR/apps/web/node_modules" "$WORK_DIR/apps/web/dist" "$WORK_DIR/.git"
fi

# 2) 注入 AGPL §13 可见源码入口
# 在临时工作区内建独立 git 仓库再 apply：若直接对子目录 apply，外层 BeeHive
# 仓库会让 git apply 按仓库根解析路径而静默跳过补丁（exit 0 但不改文件）。
git -C "$WORK_DIR" init -q
git -C "$WORK_DIR" apply --check "$PATCH_FILE"
git -C "$WORK_DIR" apply "$PATCH_FILE"
grep -q 'AgplSourceLink' "$WORK_DIR/apps/web/src/layout/AppLayout.tsx"
grep -q 'AgplSourceLink' "$WORK_DIR/apps/web/src/pages/LoginPage.tsx"
[ -f "$WORK_DIR/apps/web/src/components/AgplSourceLink.tsx" ]
echo "patch     : applied $(basename "$PATCH_FILE") (AgplSourceLink wired into AppLayout + LoginPage)"

# 3) 安装依赖
install_args=(--dir "$WORK_DIR" install --frozen-lockfile --store-dir "$STORE_DIR")
if [ -n "${REGISTRY:-}" ]; then install_args+=(--registry "$REGISTRY"); fi
echo "install   : pnpm ${install_args[*]}"
"$PNPM" "${install_args[@]}"

# 4) 生产构建（上游 root script: pnpm -r --filter ./apps/* build）
echo "build     : pnpm build"
"$PNPM" --dir "$WORK_DIR" build

BUILT_DIST="$WORK_DIR/apps/web/dist"
[ -f "$BUILT_DIST/index.html" ] || { echo "构建完成但缺少 $BUILT_DIST/index.html" >&2; exit 1; }
if find "$BUILT_DIST" -type f -name '*.map' | grep -q .; then
  echo "构建产物包含 source map（不应发布）" >&2
  exit 1
fi

# 5) 发布到 web/dist
rm -rf -- "$OUTPUT_DIR"
mkdir -p "$OUTPUT_DIR"
cp -a "$BUILT_DIST"/. "$OUTPUT_DIR"/
UPSTREAM_ROOT="$(cd "$(dirname "$SOURCE_DIR")" && pwd)"
if [ ! -f "$UPSTREAM_ROOT/LICENSE" ]; then
  echo "上游 LICENSE 不存在：$UPSTREAM_ROOT/LICENSE" >&2
  exit 1
fi
cp -f -- "$UPSTREAM_ROOT/LICENSE" "$OUTPUT_DIR/UPSTREAM-LICENSE"
if [ -f "$UPSTREAM_ROOT/THIRD-PARTY-NOTICES.md" ]; then
  cp -f -- "$UPSTREAM_ROOT/THIRD-PARTY-NOTICES.md" "$OUTPUT_DIR/UPSTREAM-THIRD-PARTY-NOTICES.md"
fi
cp -f -- "$PATCH_FILE" "$OUTPUT_DIR/UPSTREAM-BUILD-PATCH.diff"
UPSTREAM_REVISION="$(git -C "$SOURCE_DIR" rev-parse HEAD 2>/dev/null || true)"
cat > "$OUTPUT_DIR/UPSTREAM-REVISION.txt" <<EOF
upstream_repository=https://github.com/TNT-Likely/BeeCount-Cloud
upstream_revision=$UPSTREAM_REVISION
upstream_license=AGPL-3.0-only
source_path=third_party/BeeCount-Cloud/frontend
local_patch=scripts/frontend/agpl-footer.patch
note=Upstream frontend remains under AGPL-3.0-only; it is not part of BeeHive proprietary or commercial licensing.
EOF
echo "published : $OUTPUT_DIR ($(find "$OUTPUT_DIR" -type f | wc -l) files)"
echo "OK: Web 控制台构建完成。下一步：python scripts/qa/check_web_artifact.py --dir web/dist"
