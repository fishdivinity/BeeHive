#!/bin/sh
# 将 BeeCount Cloud（Python）的数据一次性迁移到 BeeHive 的数据卷或宿主目录。
# 先停止旧 Python 服务。本脚本只运行一次性迁移容器，不启动、停止或重启任何容器。
set -eu

usage() {
  printf '%s\n' \
    '用法：' \
    '  sh scripts/beecount-cloud-migrate.sh --source-volume <卷名> --target-volume <卷名> [--image <镜像>]' \
    '  sh scripts/beecount-cloud-migrate.sh --source-dir <目录> --target-dir <目录> [--image <镜像>]' \
    '' \
    '源和目标各自必须且只能指定一个：命名卷（--*-volume）或宿主目录（--*-dir）。' \
    '  --image 默认 beehive:latest。' \
    '目标卷不存在时自动创建；已存在的目标卷或目标目录只允许为空或仅含 tmp，否则拒绝。' \
    '目标目录必须已存在；源卷或源目录必须存在并包含 beecount.db（PostgreSQL 源不支持直接迁移，见迁移指南）。' \
    '运行前请先停止旧 BeeCount Cloud 服务；本脚本不会停止或启动任何容器。'
}

err() { printf 'beecount-cloud-migrate: %s\n' "$1" >&2; }
die() { err "$1"; exit 1; }
usage_error() { err "$1"; usage >&2; exit 2; }

valid_volume_name() {
  case "$1" in
    ''|*[!A-Za-z0-9_.-]*) return 1 ;;
  esac
  case "$1" in
    [A-Za-z0-9]*) return 0 ;;
    *) return 1 ;;
  esac
}

source_volume=
source_dir=
target_volume=
target_dir=
image=beehive:latest
show_help=0

while [ $# -gt 0 ]; do
  case "$1" in
    --source-volume)
      [ $# -ge 2 ] || usage_error "--source-volume 缺少参数。"
      source_volume=$2
      shift 2
      ;;
    --source-volume=*) source_volume=${1#*=}; shift ;;
    --source-dir)
      [ $# -ge 2 ] || usage_error "--source-dir 缺少参数。"
      source_dir=$2
      shift 2
      ;;
    --source-dir=*) source_dir=${1#*=}; shift ;;
    --target-volume)
      [ $# -ge 2 ] || usage_error "--target-volume 缺少参数。"
      target_volume=$2
      shift 2
      ;;
    --target-volume=*) target_volume=${1#*=}; shift ;;
    --target-dir)
      [ $# -ge 2 ] || usage_error "--target-dir 缺少参数。"
      target_dir=$2
      shift 2
      ;;
    --target-dir=*) target_dir=${1#*=}; shift ;;
    --image)
      [ $# -ge 2 ] || usage_error "--image 缺少参数。"
      image=$2
      shift 2
      ;;
    --image=*) image=${1#*=}; shift ;;
    -h|--help) show_help=1; shift ;;
    *) usage_error "未知参数：$1" ;;
  esac
done

[ "$show_help" -eq 0 ] || { usage; exit 0; }

if [ -n "$source_volume" ] && [ -n "$source_dir" ]; then
  usage_error "源只能指定 --source-volume 或 --source-dir 之一。"
fi
if [ -z "$source_volume" ] && [ -z "$source_dir" ]; then
  usage_error "必须指定 --source-volume 或 --source-dir（二选一）。"
fi
if [ -n "$target_volume" ] && [ -n "$target_dir" ]; then
  usage_error "目标只能指定 --target-volume 或 --target-dir 之一。"
fi
if [ -z "$target_volume" ] && [ -z "$target_dir" ]; then
  usage_error "必须指定 --target-volume 或 --target-dir（二选一）。"
fi
if [ -z "$image" ]; then
  usage_error "--image 不能为空。"
fi
if [ -n "$source_volume" ] && ! valid_volume_name "$source_volume"; then
  usage_error "源卷名不合法：$source_volume"
fi
if [ -n "$target_volume" ] && ! valid_volume_name "$target_volume"; then
  usage_error "目标卷名不合法：$target_volume"
fi

command -v docker >/dev/null 2>&1 || die "找不到 docker，请确认 Docker CLI 已安装并在 PATH 中。"

if [ -n "$target_dir" ]; then
  [ -d "$target_dir" ] || die "目标目录不存在或不是目录：$target_dir。请先创建空目录，并确保容器用户 UID 65532 可写。"
  case "$target_dir" in
    /*) ;;
    *) target_dir="$(pwd)/$target_dir" ;;
  esac
fi

if [ -n "$source_dir" ]; then
  [ -d "$source_dir" ] || die "源目录不存在或不是目录：$source_dir"
  case "$source_dir" in
    /*) ;;
    *) source_dir="$(pwd)/$source_dir" ;;
  esac
  [ -f "$source_dir/beecount.db" ] || die "源目录中没有 beecount.db：$source_dir。请检查是否指向旧 BeeCount Cloud 的 SQLite 数据根；若旧实例使用 PostgreSQL，当前版本不支持直接迁移，请不要把 DATABASE_URL 改为 SQLite（不会搬运数据）。单用户自用可参考 deploy/beecount-cloud-migrate.md 的移动端同步说明。"
  source_mount="type=bind,source=$source_dir,target=/source,readonly"
else
  if ! docker volume inspect "$source_volume" >/dev/null 2>&1; then
    die "源卷不存在：$source_volume"
  fi
  source_mount="type=volume,source=$source_volume,target=/source,readonly"
fi

# 先确认容器视角下源库存在且可读，再创建目标卷；避免源有误时留下无用的目标卷。
probe='if [ ! -f /source/beecount.db ]; then echo "missing /source/beecount.db" >&2; exit 3; fi
if [ ! -r /source/beecount.db ]; then echo "unreadable /source/beecount.db" >&2; exit 4; fi'
if docker run --rm --network none --mount "$source_mount" --entrypoint /bin/sh "$image" -c "$probe"; then
  :
else
  probe_rc=$?
  case "$probe_rc" in
    3) die "源数据中没有 beecount.db。请检查源卷或源目录是否指向旧 BeeCount Cloud 的 SQLite 数据根；若旧实例使用 PostgreSQL，当前版本不支持直接迁移，请不要把 DATABASE_URL 改为 SQLite（不会搬运数据）。单用户自用可参考 deploy/beecount-cloud-migrate.md 的移动端同步说明。" ;;
    4) die "源库 /source/beecount.db 对容器用户不可读，请检查源文件权限。" ;;
    *) die "无法检查源数据（docker 退出码 $probe_rc）。" ;;
  esac
fi

if [ -n "$target_volume" ]; then
  if docker volume inspect "$target_volume" >/dev/null 2>&1; then
    :
  else
    if ! docker volume create "$target_volume" >/dev/null; then
      die "创建目标卷失败：$target_volume"
    fi
    printf '已创建目标卷：%s\n' "$target_volume"
  fi
  target_mount="type=volume,source=$target_volume,target=/data"
else
  target_mount="type=bind,source=$target_dir,target=/data"
fi

printf '提示：请确认旧 BeeCount Cloud 服务已停止；本次迁移不会停止或启动任何容器。\n'

if docker run --rm --network none \
    --entrypoint /usr/local/libexec/beecount-cloud-migrate-container \
    --mount "$source_mount" \
    --mount "$target_mount" \
    "$image"; then
  run_rc=0
else
  run_rc=$?
fi

if [ "$run_rc" -ne 0 ]; then
  printf 'beecount-cloud-migrate: 迁移失败（退出码 %s）。请查看上面的日志；源数据保持只读。\n' "$run_rc" >&2
  exit "$run_rc"
fi

printf '\n迁移与校验完成。\n'
if [ -n "$target_volume" ]; then
  printf '报告位于目标卷 %s 的 /data/migration-report.json。\n' "$target_volume"
else
  printf '报告位于：%s/migration-report.json\n' "$target_dir"
fi
printf '下一步：确认校验通过后，按部署文档使用该目标数据启动新 BeeHive。\n'
printf '本脚本没有启动或停止任何服务；源数据保持只读，可用于回滚。请勿对同一目标重复运行迁移。\n'
