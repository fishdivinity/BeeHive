#!/bin/sh
# 启动随包的 BeeHive；Web 与持久数据留在解压目录内，环境变量可覆盖以下默认值。
set -eu

ROOT=$(CDPATH= cd "$(dirname "$0")" && pwd -P)
DATA_DIR="${DATA_DIR:-$ROOT/data}"

export DATA_DIR
export WEB_STATIC_DIR="${WEB_STATIC_DIR:-$ROOT/web}"
export DATABASE_URL="${DATABASE_URL:-sqlite:///$DATA_DIR/beecount.db}"
export ATTACHMENT_STORAGE_DIR="${ATTACHMENT_STORAGE_DIR:-$DATA_DIR/attachments}"
export BACKUP_STORAGE_DIR="${BACKUP_STORAGE_DIR:-$DATA_DIR/backups}"
export BACKUP_STAGING_DIR="${BACKUP_STAGING_DIR:-$DATA_DIR/backup-staging}"
export RESTORE_DIR="${RESTORE_DIR:-$DATA_DIR/restore}"
export RAG_INDEX_CACHE_DIR="${RAG_INDEX_CACHE_DIR:-$DATA_DIR/rag-index}"
export RCLONE_CONFIG_PATH="${RCLONE_CONFIG_PATH:-$DATA_DIR/rclone.conf}"
export TMPDIR="${TMPDIR:-$DATA_DIR/tmp}"
export APP_ENV="${APP_ENV:-production}"

mkdir -p "$DATA_DIR" "$DATA_DIR/tmp"
cd "$ROOT"

# 带参数时保持直通，不进入交互菜单；自动化调用不受菜单影响。
if [ "$#" -gt 0 ]; then
  exec "$ROOT/beehive" "$@"
fi

interactive=0
if [ -t 0 ] && [ -t 1 ]; then
  interactive=1
fi
if [ "${BEEHIVE_LAUNCHER_FORCE_INTERACTIVE:-0}" = "1" ]; then
  interactive=1
fi
if [ "$interactive" -ne 1 ]; then
  exec "$ROOT/beehive"
fi

server_pid=""
cleanup() {
  if [ -n "$server_pid" ]; then
    kill "$server_pid" 2>/dev/null || true
    wait "$server_pid" 2>/dev/null || true
    server_pid=""
  fi
}
trap cleanup EXIT INT TERM HUP

port_in_use() {
  p="$1"
  # Linux 优先读内核的监听表；有些容器里的 lsof 过滤参数不可靠，会把所有端口都当成已占用。
  if [ -r /proc/net/tcp ] && command -v awk >/dev/null 2>&1; then
    hex=$(printf '%04X' "$p")
    tcp_files="/proc/net/tcp"
    if [ -r /proc/net/tcp6 ]; then
      tcp_files="/proc/net/tcp /proc/net/tcp6"
    fi
    if awk -v port="$hex" 'NR > 1 && $4 == "0A" { n = split($2, a, ":"); if (n == 2 && a[2] == port) found = 1 } END { exit(found ? 0 : 1) }' $tcp_files 2>/dev/null; then
      return 0
    else
      return 1
    fi
  fi
  if command -v lsof >/dev/null 2>&1; then
    if lsof -nP -iTCP:"$p" -sTCP:LISTEN >/dev/null 2>&1; then return 0; else return 1; fi
  fi
  if command -v ss >/dev/null 2>&1; then
    if ss -ltnH 2>/dev/null | grep -Eq "[:.]$p[[:space:]]"; then return 0; else return 1; fi
  fi
  if command -v nc >/dev/null 2>&1; then
    if nc -z 127.0.0.1 "$p" >/dev/null 2>&1; then return 0; else return 1; fi
  fi
  if command -v bash >/dev/null 2>&1; then
    if bash -c 'exec 3<>/dev/tcp/127.0.0.1/"$1"' _ "$p" >/dev/null 2>&1; then return 0; else return 1; fi
  fi
  return 1
}

find_free_port() {
  start="$1"
  candidate=$((start + 1))
  while [ "$candidate" -le 65535 ]; do
    if ! port_in_use "$candidate"; then
      printf '%s\n' "$candidate"
      return 0
    fi
    candidate=$((candidate + 1))
  done
  printf '0\n'
}

lan_addresses() {
  if command -v hostname >/dev/null 2>&1; then
    hostname -I 2>/dev/null | tr ' ' '\n' | grep -E '^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$' || true
  fi
  if command -v ipconfig >/dev/null 2>&1; then
    for iface in en0 en1; do
      ipconfig getifaddr "$iface" 2>/dev/null || true
    done
  fi
}

show_credentials() {
  cred="$DATA_DIR/.initial_admin_password"
  if [ -f "$cred" ]; then
    printf '\n初始管理员凭据（%s）：\n' "$cred"
    while IFS= read -r line || [ -n "$line" ]; do
      printf '  %s\n' "$line"
    done < "$cred"
    printf '\n'
  fi
}

open_browser() {
  url="$1"
  if [ "${BEEHIVE_NO_BROWSER:-0}" = "1" ]; then
    printf '请打开浏览器访问：%s\n' "$url"
    return 0
  fi
  case "$(uname -s 2>/dev/null || true)" in
    Darwin)
      if command -v open >/dev/null 2>&1; then
        (open "$url" >/dev/null 2>&1 &) || true
        printf '已在默认浏览器打开：%s\n' "$url"
        return 0
      fi
      ;;
    *)
      if command -v xdg-open >/dev/null 2>&1; then
        (xdg-open "$url" >/dev/null 2>&1 &) || true
        printf '已在默认浏览器打开：%s\n' "$url"
        return 0
      fi
      ;;
  esac
  printf '无法自动打开浏览器，请手动访问：%s\n' "$url"
}

wait_for_health() {
  health_url="$1"
  pid="$2"
  i=0
  while [ "$i" -lt 60 ]; do
    if ! kill -0 "$pid" 2>/dev/null; then
      return 1
    fi
    if command -v curl >/dev/null 2>&1; then
      if curl -fsS --max-time 2 "$health_url" >/dev/null 2>&1; then return 0; fi
    elif command -v wget >/dev/null 2>&1; then
      if wget -q -O /dev/null "$health_url" 2>/dev/null; then return 0; fi
    else
      sleep 1
      return 0
    fi
    i=$((i + 1))
    sleep 0.5
  done
  return 1
}

version=""
version=$("$ROOT/beehive" --version 2>/dev/null | sed -n 's/^version: //p' | head -n 1) || version=""
if [ -z "$version" ]; then
  version="BeeHive"
fi
lan_list=$(lan_addresses || true)
port=8080

while :; do
  if port_in_use "$port"; then
    port_free=0
    suggested=$(find_free_port "$port")
  else
    port_free=1
    suggested=0
  fi

  printf '\nBeeHive %s\n' "$version"
  printf '数据目录：%s\n\n' "$DATA_DIR"
  if [ "$port_free" -eq 1 ]; then
    printf '端口 %s 可用。\n\n' "$port"
    printf '  1) 所有网卡访问（默认）  http://127.0.0.1:%s\n' "$port"
    if [ -n "$lan_list" ]; then
      for ip in $lan_list; do
        printf '     局域网：http://%s:%s\n' "$ip" "$port"
      done
    fi
    printf '  2) 仅本机访问            http://127.0.0.1:%s\n' "$port"
    printf '  3) 更换端口\n'
    printf '  4) 退出\n'
    default_choice=1
  else
    printf '端口 %s 已被占用。\n' "$port"
    if [ "$suggested" -gt 0 ]; then
      printf '已找到可用端口 %s。\n\n' "$suggested"
      printf '  1) 所有网卡访问          http://127.0.0.1:%s\n' "$suggested"
      if [ -n "$lan_list" ]; then
        for ip in $lan_list; do
          printf '     局域网：http://%s:%s\n' "$ip" "$suggested"
        done
      fi
      printf '  2) 仅本机访问            http://127.0.0.1:%s\n' "$suggested"
    else
      printf '没有找到可自动建议的空闲端口。\n\n'
      printf '  1) 所有网卡访问（当前不可用）\n'
      printf '  2) 仅本机访问（当前不可用）\n'
    fi
    printf '  3) 更换端口\n'
    printf '  4) 退出\n'
    default_choice=3
  fi

  printf '\n请选择 [%s]: ' "$default_choice"
  choice=""
  IFS= read -r choice || true
  choice=$(printf '%s' "$choice" | tr -d '[:space:]')
  if [ -z "$choice" ]; then
    choice="$default_choice"
  fi

  case "$choice" in
    q|Q|4)
      exit 0
      ;;
    3)
      suggestion=$(find_free_port "$port")
      while :; do
        if [ "$suggestion" -gt 0 ]; then
          printf '请输入端口（1024-65535，直接回车使用 %s，输入 q 退出）：' "$suggestion"
        else
          printf '请输入端口（1024-65535，输入 q 退出）：'
        fi
        raw=""
        IFS= read -r raw || true
        raw=$(printf '%s' "$raw" | tr -d '[:space:]')
        case "$raw" in
          q|Q) exit 0 ;;
          '')
            if [ "$suggestion" -gt 0 ]; then
              raw="$suggestion"
            else
              printf '\n请输入端口号。\n'
              continue
            fi
            ;;
        esac
        case "$raw" in
          *[!0-9]*)
            printf '\n端口必须是 1024-65535 的数字。\n'
            continue
            ;;
        esac
        if [ "$raw" -lt 1024 ] || [ "$raw" -gt 65535 ]; then
          printf '\n端口必须是 1024-65535 的数字。\n'
          continue
        fi
        if port_in_use "$raw"; then
          printf '\n端口 %s 已被占用，请换一个。\n' "$raw"
          continue
        fi
        port="$raw"
        break
      done
      continue
      ;;
    1|2)
      target_port=0
      if [ "$port_free" -eq 1 ]; then
        target_port="$port"
      elif [ "$suggested" -gt 0 ]; then
        target_port="$suggested"
      fi
      if [ "$target_port" -eq 0 ]; then
        printf '\n当前没有可用端口，请选择 3 输入端口。\n'
        continue
      fi
      if port_in_use "$target_port"; then
        printf '\n端口 %s 刚刚被占用，请重新选择。\n' "$target_port"
        port="$target_port"
        continue
      fi

      listen=":$target_port"
      scope="all"
      if [ "$choice" = "2" ]; then
        listen="127.0.0.1:$target_port"
        scope="local"
      fi
      url="http://127.0.0.1:$target_port"
      printf '\n正在启动 BeeHive...\n'
      printf '访问地址：%s\n' "$url"
      if [ "$scope" = "all" ] && [ -n "$lan_list" ]; then
        for ip in $lan_list; do
          printf '局域网地址：http://%s:%s\n' "$ip" "$target_port"
        done
      fi

      "$ROOT/beehive" --listen "$listen" &
      server_pid=$!
      if ! wait_for_health "$url/healthz" "$server_pid"; then
        printf '\nBeeHive 启动失败或健康检查超时；请查看上面的日志。\n' >&2
        exit 1
      fi
      printf '\nBeeHive 已启动。\n'
      show_credentials
      open_browser "$url"
      printf '按 Ctrl+C 停止服务。\n'
      status=0
      wait "$server_pid" || status=$?
      server_pid=""
      exit "$status"
      ;;
    *)
      printf '\n请输入 1-4。\n'
      continue
      ;;
  esac
done
