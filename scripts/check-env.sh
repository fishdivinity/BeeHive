#!/bin/sh
# BeeHive 构建环境自检（Linux / CI）。只探测与报错，不改任何路径。
set -u

fail=0
ok()   { printf '  [ok]   %s\n' "$1"; }
warn() { printf '  [warn] %s\n' "$1"; }
bad()  { printf '  [fail] %s\n' "$1"; fail=1; }

echo "Go"
if ! command -v go >/dev/null 2>&1; then
  bad "找不到 go，请安装 Go 1.27+"
else
  ver="$(go env GOVERSION)"
  minor="$(echo "$ver" | sed -n 's/^go1\.\([0-9]*\).*/\1/p')"
  if [ -n "$minor" ] && [ "$minor" -ge 27 ]; then ok "$ver"; else bad "$ver 低于 go.mod 要求的 1.27"; fi
fi

echo "缓存可写性"
for name in GOMODCACHE GOCACHE; do
  dir="$(go env "$name")"
  # 模块缓存首次运行前可能尚不存在；检查最近一级已存在目录的可写性，不创建缓存目录。
  probe_dir="$dir"
  while [ ! -d "$probe_dir" ]; do
    parent="$(dirname "$probe_dir")"
    [ "$parent" = "$probe_dir" ] && break
    probe_dir="$parent"
  done
  probe="$probe_dir/.beehive-write-probe-$$"
  if ( : > "$probe" ) 2>/dev/null; then ok "$name=$dir"; rm -f "$probe"; else bad "$name=$dir 不可写"; fi
done

echo "依赖下载通道"
if [ -n "${HTTPS_PROXY:-}" ]; then ok "HTTPS_PROXY=$HTTPS_PROXY"; else warn "未设置 HTTPS_PROXY；若模块缓存已齐则不影响构建"; fi

if [ "$fail" -ne 0 ]; then echo; echo "自检未通过"; exit 1; fi
echo; echo "自检通过"
