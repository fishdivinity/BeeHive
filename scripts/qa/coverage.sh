#!/bin/sh
# 运行 Go 测试并统计语句覆盖率，按包和关键路径分组输出摘要。
# --check 与 scripts/qa/coverage-baseline.tsv 的下限比较；默认只输出摘要，不按阈值失败。

set -eu

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
QA_ROOT=$(CDPATH= cd -- "$SCRIPT_DIR/../.." && pwd)
GO=${GO:-go}
SORT=${SORT:-sort}
case "$(uname -s 2>/dev/null || true)" in
MINGW* | MSYS* | CYGWIN*)
	if [ -x /usr/bin/sort ]; then
		SORT=/usr/bin/sort
	fi
	;;
esac
OUT_DIR=${COVERAGE_OUT_DIR:-"$QA_ROOT/.tmp/qa-results"}
PROFILE="$OUT_DIR/coverage.out"
BASELINE="$QA_ROOT/scripts/qa/coverage-baseline.tsv"
PROFILE_GIVEN=0
CHECK=0
WRITE_BASELINE=0

usage() {
	cat <<'EOF'
用法: sh scripts/qa/coverage.sh [--profile FILE | --out FILE] [--check | --write-baseline]

不带 --profile 时先运行 go test -covermode=set -coverprofile=... ./...。
摘要文件写到 profile 所在目录：coverage-metrics.tsv、coverage-packages.tsv、coverage-groups.tsv。
--check 按 scripts/qa/coverage-baseline.tsv 检查下限；--write-baseline 用当前结果重写该文件。
未带 --check 时不设阈值。只统计覆盖率 profile 中出现的包。
EOF
}

while [ "$#" -gt 0 ]; do
	case "$1" in
	--profile)
		[ "$#" -ge 2 ] || {
			printf '%s\n' '--profile 缺少路径' >&2; exit 2
		}
		PROFILE=$2
		PROFILE_GIVEN=1
		shift 2
		;;
	--out)
		[ "$#" -ge 2 ] || {
			printf '%s\n' '--out 缺少路径' >&2; exit 2
		}
		PROFILE=$2
		shift 2
		;;
	--check)
		CHECK=1
		shift
		;;
	--write-baseline)
		WRITE_BASELINE=1
		shift
		;;
	-h | --help)
		usage
		exit 0
		;;
	*)
		printf '未知参数：%s\n' "$1" >&2
		usage >&2
		exit 2
		;;
	esac
done

if [ "$CHECK" -eq 1 ] && [ "$WRITE_BASELINE" -eq 1 ]; then
	printf '%s\n' '--check 与 --write-baseline 不能同时使用' >&2
	exit 2
fi

case "$PROFILE" in
/*) ;;
*) PROFILE=$(pwd)/$PROFILE ;;
esac
OUT_DIR=$(dirname -- "$PROFILE")
mkdir -p "$OUT_DIR"

if [ "$PROFILE_GIVEN" -eq 0 ]; then
	(
		cd "$QA_ROOT" || exit 2
		"$GO" test -covermode=set -coverprofile="$PROFILE" ./...
	) || exit $?
fi

if [ ! -s "$PROFILE" ]; then
	printf '覆盖率 profile 不存在或为空：%s\n' "$PROFILE" >&2
	exit 2
fi

MODULE=$(cd "$QA_ROOT" && "$GO" list -m)
TAB=$(printf '\t')
METRICS="$OUT_DIR/coverage-metrics.tsv"
PACKAGES="$OUT_DIR/coverage-packages.tsv"
GROUP_ROWS="$OUT_DIR/coverage-groups.tsv"
rm -f "$METRICS" "$METRICS.sorted" "$PACKAGES" "$PACKAGES.unsorted" "$GROUP_ROWS"

# 每个 profile 块按语句数累计；count>0 表示该块全部语句已执行。
awk -v module="$MODULE" -v metrics="$METRICS" -v groups="$GROUP_ROWS" -v packages_out="$PACKAGES.unsorted" '
function group_for(rel) {
	if (rel ~ /^internal\/(httpx|routers|auth|mcp)(\/|$)/) return "http-auth-mcp"
	if (rel ~ /^internal\/(store|ledger|sync|write|read)(\/|$)/) return "storage-sync-write"
	if (rel ~ /^internal\/(attach|admin|backup|importdata|etl|ai|ragdocs)(\/|$)/) return "files-import-ai"
	return "other"
}
/^mode:/ { next }
NF < 3 { next }
{
	file = $1
	sub(/:.*$/, "", file)
	pkg = file
	sub(/\/[^\/]+$/, "", pkg)
	n = $2 + 0
	c = $3 + 0
	total[pkg] += n
	if (c > 0) covered[pkg] += n
}
END {
	order = "http-auth-mcp storage-sync-write files-import-ai other"
	for (p in total) {
		rel = p
		sub("^" module "/", "", rel)
		# tools/ 是仓库外的私有维护脚本，不进入公开覆盖率基线。
		if (rel ~ /^tools(\/|$)/) continue
		g = group_for(rel)
		gtotal[g] += total[p]
		gcovered[g] += covered[p]
		ototal += total[p]
		ocovered += covered[p]
		printf "pkg:%s\t%.4f\n", p, 100 * covered[p] / total[p] >> metrics
		printf "%s\t%s\t%.4f\t%d\t%d\n", p, g, 100 * covered[p] / total[p], covered[p], total[p] >> packages_out
	}
	count = split(order, names, " ")
	for (i = 1; i <= count; i++) {
		g = names[i]
		if (gtotal[g] <= 0) continue
		printf "group:%s\t%.4f\n", g, 100 * gcovered[g] / gtotal[g] >> metrics
		printf "%s\t%.4f\t%d\t%d\n", g, 100 * gcovered[g] / gtotal[g], gcovered[g], gtotal[g] > groups
	}
	printf "overall\t%.4f\n", 100 * ocovered / ototal >> metrics
}
' "$PROFILE"

"$SORT" -t "$TAB" -k1,1 "$PACKAGES.unsorted" >"$PACKAGES"
rm -f "$PACKAGES.unsorted"
"$SORT" -t "$TAB" -k1,1 "$METRICS" >"$METRICS.sorted"
mv -f "$METRICS.sorted" "$METRICS"

printf '覆盖率摘要（Go 语句覆盖率）\n'
printf 'profile：%s\n\n' "$PROFILE"
printf '总体语句覆盖率：'
awk -F "$TAB" '$1 == "overall" { printf "%.2f%%\n", $2 }' "$METRICS"
printf '\n'
printf '关键路径分组\n'
awk -F "$TAB" 'BEGIN { printf "%-24s %10s %17s\n", "分组", "覆盖率", "已覆盖/语句" }
	{ printf "%-24s %9.2f%% %9d/%-8d\n", $1, $2, $3, $4 }' "$GROUP_ROWS"
printf '\n按包（仅列出 profile 中的包）\n'
awk -F "$TAB" 'BEGIN { printf "%-64s %10s %17s\n", "包", "覆盖率", "已覆盖/语句" }
	{ printf "%-64s %9.2f%% %9d/%-8d\n", $1, $3, $4, $5 }' "$PACKAGES"

if [ "$WRITE_BASELINE" -eq 1 ]; then
	{
		printf '%s\n' '# 覆盖率下限（百分比）。首列是可比较范围：overall、group:<分组>、pkg:<包导入路径>。'
		printf '%s\n' '# 下限取测量值向下取整到整数百分点；初始值只作为基线，CI 是否执行 --check 由工作流决定。'
		awk -F "$TAB" '{ printf "%s\t%d\n", $1, int($2 + 0.0000001) }' "$METRICS"
	} >"$BASELINE"
	printf '\n已写入覆盖率下限：%s\n' "$BASELINE"
fi

if [ "$CHECK" -eq 1 ]; then
	if [ ! -s "$BASELINE" ]; then
		printf '覆盖率下限文件不存在或为空：%s\n' "$BASELINE" >&2
		exit 2
	fi
	awk -F "$TAB" '
		FNR == NR {
			if ($0 ~ /^[[:space:]]*#/ || NF < 2) next
			floor[$1] = $2 + 0
			next
		}
		{
			if (!($1 in floor)) next
			seen[$1] = 1
			if ($2 + 0 < floor[$1]) {
				printf "低于下限：%-70s 当前 %.2f%%，下限 %.2f%%\n", $1, $2, floor[$1]
				bad = 1
			}
		}
		END {
			for (key in floor) {
				if (!(key in seen)) {
					printf "缺少当前覆盖率：%s\n", key
					bad = 1
				}
			}
			if (bad) exit 1
			printf "\n覆盖率下限检查通过（%d 项）\n", length(floor)
		}
	' "$BASELINE" "$METRICS"
fi
