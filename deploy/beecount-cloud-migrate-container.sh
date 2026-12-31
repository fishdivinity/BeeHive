#!/bin/sh
# BeeCount Cloud（Python）→ BeeHive 的一次性迁移编排，运行在 beehive 标准镜像内。
# 由宿主封装或 Compose overlay 作为 entrypoint 调用；只读 /source，只写 /data。
# 前提：操作者已停止旧 Python 服务；本脚本不检测、不停止、不启动任何容器。
set -eu
# Alpine 的 busybox ash 支持 pipefail；下面用管道做流式 tar，必须同时检查两端退出码。
set -o pipefail

say() { printf '[beecount-cloud-migrate] %s\n' "$1"; }
die() { printf '[beecount-cloud-migrate] %s\n' "$1" >&2; exit 1; }

source_db=/source/beecount.db
target_db=/data/beecount.db
exclude_file=

cleanup() {
  if [ -n "$exclude_file" ]; then rm -f "$exclude_file"; fi
}
trap cleanup 0

[ -f "$source_db" ] || die "源数据缺少 /source/beecount.db，请检查源卷挂载。若旧实例使用 PostgreSQL，当前版本不支持直接迁移，请不要把 DATABASE_URL 改为 SQLite（不会搬运数据）；单用户自用可参考迁移指南中的移动端同步说明。"
[ -d /data ] || die "目标 /data 不是目录，请检查目标卷挂载。"

# 目标必须是未被使用的新数据目录。命名卷首次挂载时镜像只会初始化出 tmp。
for entry in /data/* /data/.[!.]* /data/..?*; do
  [ -e "$entry" ] || [ -L "$entry" ] || continue
  case "${entry##*/}" in
    tmp) ;;
    *) die "目标 /data 已有数据（$entry），拒绝覆盖；请改用全新的目标卷或空目录。" ;;
  esac
done

if [ ! -w /data ] || [ ! -x /data ]; then
  die "目标 /data 对当前用户（UID $(id -u)）不可写；请检查目标目录权限，或改用命名卷。"
fi

mkdir -p /data/attachments /data/backups /data/tmp || die "无法创建目标附件/备份目录。"

exclude_file="/data/tmp/.beecount-cloud-migrate-exclude.$$"
printf '%s\n' '.thumbnails' > "$exclude_file" || die "无法写入临时排除列表：$exclude_file"

copy_tree() {
  src=$1
  dst=$2
  if [ ! -e "$src" ]; then
    say "源目录 $src 不存在，目标 $dst 保持为空目录。"
    return 0
  fi
  [ -d "$src" ] || die "源路径 $src 不是目录。"
  if [ ! -r "$src" ] || [ ! -x "$src" ]; then
    die "源目录 $src 不可读。"
  fi
  # 流式 tar 不落地中间归档；以当前 UID 65532 解包，不恢复源属主（-o），避免 cp -a 保留属主时失败。
  tar -C "$src" -cf - -X "$exclude_file" . | tar -C "$dst" -x -o -f - \
    || die "复制 $src → $dst 失败。"
  say "已复制 $src → $dst。"
}

# .thumbnails 是旧 Python 服务的缩略图缓存，不属于业务数据；新服务会按需重新生成。
copy_tree /source/attachments /data/attachments
copy_tree /source/backups /data/backups

rm -f "$exclude_file"
exclude_file=

# 操作者已经停止旧服务。停止后 SQLite 的 WAL 仍可能保留已提交页，这里显式允许读取
# 这种一致快照；该参数不代表可以在旧服务仍在运行时迁移。
#
# 不使用 --copy-assets：源库记录的是 /data/attachments 与 /data/backups 绝对路径，
# 目标 /data 已按同一路径放好资产，迁移只需转换库内数据。
say "开始迁移：请确认旧 Python 服务已停止，源数据不再变化。"
exec /usr/local/bin/beecount-cloud-migrate \
  --from /source/beecount.db \
  --to /data/beecount.db \
  --verify \
  --attachment-dir /data/attachments \
  --backup-dir /data/backups \
  --source-running-ok \
  --report /data/migration-report.json
