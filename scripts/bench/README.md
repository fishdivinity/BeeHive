# 基准测试 harness（Python 与 Go 双实现性能对比）

本目录是固定工作负载、固定种子与回环 HTTP 压测工具，用于在相同数据与配置下比较 Python 上游服务与 Go 实现的延迟与吞吐。工作负载、种子、并发/配额网格、统计公式、阈值与环境要求统一锁定在 `manifest.json`。

`gate` 是要求双侧完整实测的严格 profile；`baseline_go`（仅 Go 单边基线）与 `smoke`（小数据集快速自检）不产生 100x 结论。任何报告在完成双侧完整实测且达到阈值前，`gate_claim_allowed` 恒为 `false`；单边基线或小数据集 smoke 不构成 100x 相对性能目标达标证据。

## 当前验证范围（2026-12-23）

- 已在本机通过：`python scripts/bench/bench.py selftest` 与 `python -m unittest discover -s scripts/bench/tests`（26 项测试）、`python scripts/bench/bench.py --help`、`python -m py_compile`（harness 全部 Python 源文件）、`manifest.json` JSON 校验。
- `python scripts/bench/bench.py probe` 退出码 `3`，如实报告本机未满足本地 `gate` 前置条件：Go `1.27.5` 可用且上游 `third_party/BeeCount-Cloud` 处于 `fbcd7d5`；系统 Python `3.13.17` 缺少 `fastapi/alembic/passlib/pyzipper/pyotp`；本机未生成 `python-requirements.lock.txt`；Docker 客户端存在但 daemon 未运行。
- 未执行 Docker 镜像构建/容器运行，未执行完整 `gate` 双侧实测；本机结果不构成 100x 性能达标结论。

## 依赖

- Python 3：harness 本身只用标准库（可选的 `psutil` 仅用于资源采样补充）。
- 本地 Python 被测服务：Python `3.12.x` + `third_party/BeeCount-Cloud/requirements.txt` 依赖（建议按下文脚本创建独立 venv），以及 `python-requirements.lock.txt`。
- Go `1.27.5`：构建被测 Go 服务二进制。
- Docker（可选）：`--python-runtime docker` 需要可用 daemon 与 `bench-python-upstream:fbcd7d5` 镜像；本机验证未运行 Docker。
- 上游代码：`third_party/BeeCount-Cloud` HEAD 需匹配 `fbcd7d5`。
- `rclone`、`sqlite3` CLI 仅做探测记录，不是 harness 运行必需；完整前置条件与排除项见 `manifest.json`。

## 文件

| 文件 | 作用 |
|---|---|
| `manifest.json` | 锁定六类 workload、seed、并发/配额网格、warmup/measure、统计与阈值公式、环境要求 |
| `seed.py` | 固定 seed 逻辑数据生成（纯 SHA-256 派生）与 HTTP 装载/核对；可离线打印 seed 计划摘要 |
| `workloads.py` | 六类请求构造、轻量校验、等价性摘要、逻辑状态指纹 |
| `common.py` | nearest-rank 分位、bootstrap CI、`Sᵢ`/几何平均/阈值计算、响应归一化、环境探测、资源采样 |
| `bench.py` | CLI：`probe` / `selftest` / `run`；回环 HTTP keep-alive 发压、A/B 交替、服务启停、JSON/JSONL/Markdown 报告 |
| `tests/test_bench.py` | harness 自测（公式、seed、workload 配置、归一化、mock HTTP 发压、blocked 报告） |
| `Dockerfile.python` + `setup_python.sh` | 在联网基准机准备 Python 3.12 固定环境/镜像并生成依赖锁（本机不自动执行） |

## 命令

```sh
# 环境探测（只读；缺前置条件退出码 3）
python scripts/bench/bench.py probe
python scripts/bench/bench.py probe --python-runtime docker

# harness 自测（不依赖服务端）
python scripts/bench/bench.py selftest
python -m unittest discover -s scripts/bench/tests

# Go 发布构建（参数与 Dockerfile 相同）
CGO_ENABLED=0 go build -trimpath \
  -ldflags "-s -w -buildid= -X main.version=bench -X main.commit=$(git rev-parse --short HEAD) -X main.buildTime=2026-12-22T00:00:00Z" \
  -o bin/beehive-bench ./cmd/beehive

# 小数据集单边 Go 自检（非 gate 结论）
python scripts/bench/bench.py run --profile smoke --side go --go-bin bin/beehive-bench --out .tmp/bench/results/smoke-go

# Go 单边 10k 基线（非 gate 结论；不计算 S_i）
python scripts/bench/bench.py run --profile baseline_go --side go --go-bin bin/beehive-bench --out .tmp/bench/results/baseline-go
```

### Python 上游环境（需联网，在基准机执行一次）

```sh
sh scripts/bench/setup_python.sh venv         # 或 sh scripts/bench/setup_python.sh docker
```

脚本把上游 `third_party/BeeCount-Cloud/requirements.txt`（commit `fbcd7d5`）装进
`.tmp/bench/py312-venv`（或固定镜像 `bench-python-upstream:fbcd7d5`，基础镜像 `python:3.12-slim`），
并把 `pip freeze` 写到 `scripts/bench/python-requirements.lock.txt`。`gate` profile 缺少该锁文件时
`run` 直接写 `blocked` 报告（`BLOCKED_MISSING_PYTHON_LOCK`）。Python 服务必须以真实回环 HTTP 启动，不能用
FastAPI `TestClient`/内存 SQLite 替代。

### 正式 100x 相对性能目标运行（固定独占基准机）

```sh
# server-cpus 至少包含最大 quota 的 vCPU 数；client 与 server 必须不相交
python scripts/bench/bench.py run --profile gate --side both --build-go \
  --python-runtime local --python-exe .tmp/bench/py312-venv/bin/python \
  --server-cpus 0,1,2,3 --client-cpus 4,5 \
  --out .tmp/bench/results/gate-$(date -u +%Y%m%dT%H%M%SZ)
# 或 --python-runtime docker --docker-image bench-python-upstream:fbcd7d5
```

运行前置（`probe` 无 blocker 才继续；`run` 检查失败会写 blocked 报告并退出 3）：Go `1.27.5`；Python `3.12.x`
且上游依赖齐全（local）或 Docker daemon + 固定镜像（docker）；requirements 锁存在；上游
`third_party/BeeCount-Cloud` HEAD=`fbcd7d5`；独占机器、固定频率/温度、CPU 绑核隔离。
`run` 按 `gate` profile 依次：两侧各规模 seed 模板 → 逐类等价性（逐请求语义/CSV 字节 +
状态指纹）→ 每个 (quota, concurrency) 点按 `latency_order`/`saturation_order` A/B 交替 →
输出 `report.json`、`report.md`、`bench_raw.jsonl`。

## 六类路径（参数以 manifest 为准）

1. `sync_push`：`POST /api/v1/sync/push`，每请求 25 条 transaction changes（commit 落库）。
2. `sync_full`：`GET /api/v1/sync/full?ledger_id=BENCHL01`，读完整个响应并解析内嵌 snapshot。
3. `write_batch_rename`：cycle 10 = 6× `POST /transactions/batch`（5 条）+ 2× 分类改名级联 + 2× 标签改名级联。
4. `stats_aggregate`：`/read/ledgers/.../stats`、`/workspace/analytics`、`/workspace/net-worth-history`、`/read/ledgers/.../budgets/usage` 轮转。
5. `csv_export`：`GET /read/workspace/transactions.csv`（固定日期区间，逐字节比较）。
6. `paged_read`：`GET /read/workspace/transactions?limit=50&offset=<0/25%/50%/75% scale>` 深分页。

数据规模 `10000` 与 `50000` 交易（均含分类树 20 根×3 子类、20 标签、6 账户/多币种、8 预算、
附件引用、排除统计/预算标记），seed=`20261221`，同一 HTTP 装载序列保证两侧逻辑数据一致。
每次计时 run 从各自 seed 模板库复制全新 DB；脚本化 SQLite PRAGMA（WAL/`synchronous=NORMAL`/
`busy_timeout=5000`/`foreign_keys=ON`/`cache_size=-64000`）与 Go 单连接、Python 单 worker 记录在 manifest。

## 统计与阈值公式

- 分位：nearest-rank（`sorted[ceil(p/100*n)-1]`）；P50/P95/P99。
- 延迟比：latency point（gate：quota=2 vCPU、concurrency=1）所有有效 run 的延迟池化后
  `P95_python / P95_go`。
- 饱和吞吐：每侧每 quota 取并发网格内中位吞吐最大值；`sat/vCPU = max over quota(throughput_q / q)`；
  比值为 `sat_go / sat_python`。
- `S_i(scale) = min(P95 比, 饱和吞吐比)`；`S_i = min over scales`；`总指数 = (∏_i S_i)^(1/6)`。
- 阈值：总指数 ≥100x 且每类 ≥25x（这里的 100x/25x 是相对性能目标，即相对 Python 基线的 Go 加速比）；等价性必须通过、有效 run 完整、请求错误为 0。
- CI：95% percentile bootstrap（延迟按请求重采样、饱和按点内 run 重采样；B/seed 见 profile）。

## 退出码与 blocked 语义

| 退出码 | 含义 |
|---|---|
| 0 | selftest 通过；probe 无 blocker；run 完成（gate 达阈值，或非 gate 基线/smoke 有效完成） |
| 1 | selftest 失败；等价性/状态指纹/运行失败；gate 未达阈值 |
| 2 | 用法/配置错误（如缺 Go 二进制） |
| 3 | 环境 blocked（缺 Go/Python 依赖/版本/锁/镜像/上游 commit/绑核配置）；`run` 已写 blocked 报告 |

报告/JSONL 中的 `status` 明确区分 `blocked`、`baseline_measured_no_gate_claim`、
`smoke_measured_non_gate`、`measured_gate_passed/failed` 等；`gate_claim_allowed` 仅在
gate profile 双侧完整合规且通过时为 true。

## 运行环境注意

- 本机验证环境（2026-12-23）：Go `1.27.5` 可用；系统 Python `3.13.17` 缺 `fastapi/alembic/passlib/pyzipper/pyotp` 且无 requirements 锁；Docker CLI 存在但 daemon 未运行；上游 `third_party/BeeCount-Cloud` HEAD=`fbcd7d5`。因此本地 `probe` 如实 `blocked`（退出码 3），未运行 `gate`。
- SQLite 临时目录：在 Windows 上若 Go 服务继承系统临时目录，WAL 增长到一定规模时曾出现 `unable to open database file (14)`；harness 对本地运行的服务统一设置 `TMPDIR/TMP/TEMP/SQLITE_TMPDIR=<run_dir>/tmp`；容器模式把 run 目录挂载到 `/bench/data`。
- Go 服务传入不存在的 `WEB_STATIC_DIR` 以跳过 SPA 静态托管；两侧关闭备份/汇率外部代理/MCP 周期调度，仅保留六类被测路径（排除项见 manifest）。
