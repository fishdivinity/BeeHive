#!/bin/sh
# 质量工具的公共安装与定位逻辑。
# 版本只在下面两行固定；本脚本把工具安装到仓库内的临时目录，不改 go.mod 或全局 Go 环境。

QA_SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
QA_ROOT=$(CDPATH= cd -- "$QA_SCRIPT_DIR/../.." && pwd)
QA_TOOLS_DIR=${BEEHIVE_QA_TOOLS_DIR:-"$QA_ROOT/.tmp/qa-tools"}
GO=${GO:-go}

GOLANGCI_LINT_VERSION=v2.16.0
GOVULNCHECK_VERSION=v1.11.0

if ! command -v "$GO" >/dev/null 2>&1; then
	printf '找不到 Go 命令：%s\n' "$GO" >&2
	exit 2
fi
GOEXE=$("$GO" env GOEXE)

# qa_tool_path <tool> <version>：输出版本化工具二进制路径。
qa_tool_path() {
	printf '%s/%s-%s/bin/%s%s' "$QA_TOOLS_DIR" "$1" "$2" "$1" "$GOEXE"
}

# qa_install_tool <tool> <version> <module>：二进制不存在时才安装，避免改写已有版本。
qa_install_tool() {
	tool=$1
	version=$2
	module=$3
	bin=$(qa_tool_path "$tool" "$version")
	if [ -x "$bin" ]; then
		return 0
	fi
	dir=$(dirname -- "$bin")
	mkdir -p "$dir"
	gobin=$dir
	if command -v cygpath >/dev/null 2>&1; then
		gobin=$(cygpath -w "$dir")
	fi
	printf '安装固定版本 %s %s\n' "$tool" "$version" >&2
	(
		cd "$QA_ROOT" || exit 2
		GOBIN="$gobin" "$GO" install "$module@$version"
	) >&2
}

qa_golangci_lint() {
	qa_install_tool golangci-lint "$GOLANGCI_LINT_VERSION" github.com/golangci/golangci-lint/v2/cmd/golangci-lint
	bin=$(qa_tool_path golangci-lint "$GOLANGCI_LINT_VERSION")
	export GOLANGCI_LINT_CACHE=${GOLANGCI_LINT_CACHE:-"$QA_TOOLS_DIR/golangci-lint-cache"}
	"$bin" "$@"
}

qa_govulncheck() {
	qa_install_tool govulncheck "$GOVULNCHECK_VERSION" golang.org/x/vuln/cmd/govulncheck
	bin=$(qa_tool_path govulncheck "$GOVULNCHECK_VERSION")
	"$bin" "$@"
}
