#!/bin/sh
# 在联网的基准机上准备 Python 3.12 上游环境（本脚本不会由本机 harness 自动运行）。
# 用法：
#   scripts/bench/setup_python.sh venv [venv-dir]
#   scripts/bench/setup_python.sh docker
# venv 默认建在 .tmp/bench/py312-venv（不在 third_party/ 内，不写入上游仓库）。
set -eu

ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)
UPSTREAM="$ROOT/third_party/BeeCount-Cloud"
LOCK="$ROOT/scripts/bench/python-requirements.lock.txt"
MODE=${1:-venv}

case "$MODE" in
  venv)
    VENV=${2:-"$ROOT/.tmp/bench/py312-venv"}
    PY=${PYTHON312:-python3.12}
    command -v "$PY" >/dev/null 2>&1 || { echo "python3.12 not found; install Python 3.12 or use docker mode" >&2; exit 3; }
    "$PY" -m venv "$VENV"
    "$VENV/bin/python" -m pip install --upgrade pip
    "$VENV/bin/python" -m pip install -r "$UPSTREAM/requirements.txt"
    "$VENV/bin/python" -m pip freeze > "$LOCK"
    echo "venv ready: $VENV/bin/python"
    echo "lock written: $LOCK"
    echo "run gate with: python scripts/bench/bench.py run --profile gate --side both --build-go --python-runtime local --python-exe $VENV/bin/python --server-cpus 0,1,2,3 --client-cpus 4,5"
    ;;
  docker)
    command -v docker >/dev/null 2>&1 || { echo "docker not found" >&2; exit 3; }
    docker info >/dev/null 2>&1 || { echo "docker daemon not running" >&2; exit 3; }
    (cd "$UPSTREAM" && docker build -t bench-python-upstream:fbcd7d5 -f "$ROOT/scripts/bench/Dockerfile.python" .)
    docker run --rm --entrypoint python bench-python-upstream:fbcd7d5 -m pip freeze > "$LOCK"
    echo "image ready: bench-python-upstream:fbcd7d5"
    echo "lock written: $LOCK"
    docker image inspect bench-python-upstream:fbcd7d5 --format 'image id: {{.Id}}'
    echo "run gate with: python scripts/bench/bench.py run --profile gate --side both --build-go --python-runtime docker --docker-image bench-python-upstream:fbcd7d5 --server-cpus 0,1,2,3 --client-cpus 4,5"
    ;;
  *)
    echo "usage: $0 [venv [dir] | docker]" >&2
    exit 2
    ;;
esac
