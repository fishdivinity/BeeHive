#!/bin/sh
# 使用固定版本 golangci-lint。
# 默认只报告比较基线之后的新增问题；参数 all 则报告全量问题（历史问题不清零时退出码非 0）。

set -eu

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
. "$SCRIPT_DIR/tooling.sh"

GIT=${GIT:-git}
MODE=added
if [ "${1:-}" = "all" ]; then
	MODE=all
	shift
fi
if [ "${1:-}" = "-h" ] || [ "${1:-}" = "--help" ]; then
	cat <<'EOF'
用法: sh scripts/qa/run_lint.sh [all] [golangci-lint 参数或包路径...]

默认只检查比较基线之后新增的问题；all 检查全量仓库。
比较基线由环境变量决定：
  LINT_BASE      显式指定 Git revision；
  否则按 PR 的 base 分支、推送前提交依次回退；
  本地默认 HEAD（检查工作树改动）。
EOF
	exit 0
fi

is_zero_sha() {
	case "$1" in
	"" | *[!0]*) return 1 ;;
	*) return 0 ;;
	esac
}

commit_exists() {
	"$GIT" -C "$QA_ROOT" rev-parse --verify --quiet "$1^{commit}" >/dev/null 2>&1
}

base=
basis=
if [ -n "${LINT_BASE:-}" ]; then
	if ! commit_exists "$LINT_BASE"; then
		printf 'LINT_BASE 指向的提交不存在：%s\n' "$LINT_BASE" >&2
		exit 2
	fi
	base=$LINT_BASE
	basis=LINT_BASE
fi

if [ -z "$base" ] && [ -n "${GITHUB_BASE_REF:-}" ]; then
	target=${GITHUB_BASE_REF#refs/heads/}
	for ref in "refs/remotes/origin/$target" "refs/heads/$target" "$target"; do
		if ! commit_exists "$ref"; then
			continue
		fi
		merge_base=$("$GIT" -C "$QA_ROOT" merge-base HEAD "$ref" 2>/dev/null || true)
		if [ -n "$merge_base" ] && commit_exists "$merge_base"; then
			base=$merge_base
			basis="与 $target 的共同祖先"
			break
		fi
	done
	if [ -z "$base" ]; then
		printf '无法找到 PR base 分支 %s 的共同祖先；请设置 LINT_BASE\n' "$GITHUB_BASE_REF" >&2
		exit 2
	fi
fi

if [ -z "$base" ] && [ -n "${LINT_PUSH_BEFORE:-}" ] && ! is_zero_sha "$LINT_PUSH_BEFORE"; then
	if ! commit_exists "$LINT_PUSH_BEFORE"; then
		printf 'LINT_PUSH_BEFORE 指向的提交不存在：%s\n' "$LINT_PUSH_BEFORE" >&2
		exit 2
	fi
	base=$LINT_PUSH_BEFORE
	basis=推送前提交
fi

if [ -z "$base" ]; then
	if [ -n "${CI:-}" ] || [ -n "${GITHUB_ACTIONS:-}" ]; then
		# 新分支或标签推送没有 before 提交时，退回到检查当前提交相对其父提交的改动。
		if commit_exists HEAD^; then
			base=HEAD^
			basis=父提交
		else
			printf '无法确定比较基线；请设置 LINT_BASE\n' >&2
			exit 2
		fi
	else
		base=HEAD
		basis=工作树相对 HEAD
	fi
fi

if [ "$MODE" = all ]; then
	printf 'golangci-lint %s：全量扫描\n' "$GOLANGCI_LINT_VERSION" >&2
	qa_golangci_lint run \
		--timeout="${LINT_TIMEOUT:-10m}" \
		--color=never \
		--max-issues-per-linter=0 \
		--max-same-issues=0 \
		"$@"
else
	base_short=$("$GIT" -C "$QA_ROOT" rev-parse --short "$base")
	printf 'golangci-lint %s：只检查 %s（%s）之后新增的问题\n' \
		"$GOLANGCI_LINT_VERSION" "$base_short" "$basis" >&2
	qa_golangci_lint run \
		--new-from-rev="$base" \
		--timeout="${LINT_TIMEOUT:-10m}" \
		--color=never \
		--max-issues-per-linter=0 \
		--max-same-issues=0 \
		"$@"
fi
