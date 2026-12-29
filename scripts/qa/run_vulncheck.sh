#!/bin/sh
# 使用固定版本 govulncheck 扫描当前模块；无已知漏洞时退出码为 0。

set -eu

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
. "$SCRIPT_DIR/tooling.sh"

if [ "${1:-}" = "-h" ] || [ "${1:-}" = "--help" ]; then
	cat <<'EOF'
用法: sh scripts/qa/run_vulncheck.sh [govulncheck 参数...]

不传参数时扫描 ./...。工具版本固定，需要能访问 Go 模块代理与漏洞数据库。
EOF
	exit 0
fi

if [ "$#" -eq 0 ]; then
	set -- ./...
fi

cd "$QA_ROOT" || exit 2
printf 'govulncheck %s\n' "$GOVULNCHECK_VERSION" >&2
qa_govulncheck -show=version "$@"
