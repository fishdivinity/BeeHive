# Benchmark harness (Python vs. Go performance comparison)

[简体中文](README.md) · [English](README.en.md)

This directory contains fixed-workload, fixed-seed, loopback HTTP load-testing tools for comparing the latency and throughput of the Python upstream service and the Go implementation under the same data and configuration. Workloads, seeds, the concurrency/quota grid, statistical formulas, thresholds, and environment requirements are all locked in `manifest.json`.

`gate` is the strict profile that requires complete measurements on both sides; neither `baseline_go` nor `smoke` can produce a 100x conclusion. The report's `gate_claim_allowed` is `true` only when both sides of the gate run are complete and compliant and meet the thresholds.

## Current verification status (2026-12-23)

- Verified on this machine: `python scripts/bench/bench.py selftest` and `python -m unittest discover -s scripts/bench/tests` (26 tests), `python scripts/bench/bench.py --help`, `python -m py_compile` (all Python source files in the harness), and JSON validation of `manifest.json`.
- `python scripts/bench/bench.py probe` exits with code `3` and accurately reports the local `gate` prerequisites unmet on this machine: Go `1.27.5` is available and the upstream `third_party/BeeCount-Cloud` is at `fbcd7d5`; the system Python `3.13.17` lacks `fastapi/alembic/passlib/pyzipper/pyotp`; `python-requirements.lock.txt` has not been generated locally; the Docker client is present but the daemon is not running.
- No Docker image build or container run was performed, and the full two-sided `gate` measurement was not run.

## Dependencies

- Python 3: the harness itself uses only the standard library (the optional `psutil` is used only for supplementary resource sampling).
- Local Python service under test: Python `3.12.x` + the dependencies in `third_party/BeeCount-Cloud/requirements.txt` (recommended: create a dedicated venv with the script below), plus `python-requirements.lock.txt`.
- Go `1.27.5`: builds the Go service binary under test.
- Docker (optional): `--python-runtime docker` requires a running daemon and the `bench-python-upstream:fbcd7d5` image.
- Upstream code: `third_party/BeeCount-Cloud` HEAD must match `fbcd7d5`.
- `rclone` and the `sqlite3` CLI are only probed and recorded; they are not required to run the harness. See `manifest.json` for the full prerequisites and exclusions.

## Files

| File | Purpose |
|---|---|
| `manifest.json` | Locks the six workload categories, seeds, concurrency/quota grid, warmup/measurement, statistical and threshold formulas, and environment requirements |
| `seed.py` | Deterministic seeded logical data generation (pure SHA-256 derivation) plus HTTP loading and verification; can print a seed plan summary offline |
| `workloads.py` | Request construction for the six categories, lightweight validation, equivalence summaries, and logical state fingerprints |
| `common.py` | Nearest-rank percentiles, bootstrap CI, `Sᵢ`/geometric mean/threshold computation, response normalization, environment probing, and resource sampling |
| `bench.py` | CLI: `probe` / `selftest` / `run`; loopback HTTP keep-alive load generation, A/B alternation, service start/stop, and JSON/JSONL/Markdown reports |
| `tests/test_bench.py` | Harness self-tests (formulas, seeds, workload configuration, normalization, mock HTTP load generation, blocked reports) |
| `Dockerfile.python` + `setup_python.sh` | Prepare a pinned Python 3.12 environment/image on a networked benchmark host and generate the dependency lock (not run automatically on this machine) |

## Commands

```sh
# Environment probe (read-only; exits with code 3 when prerequisites are missing)
python scripts/bench/bench.py probe
python scripts/bench/bench.py probe --python-runtime docker

# Harness self-tests (no server required)
python scripts/bench/bench.py selftest
python -m unittest discover -s scripts/bench/tests

# Go release build (same parameters as the Dockerfile)
CGO_ENABLED=0 go build -trimpath \
  -ldflags "-s -w -buildid= -X main.version=bench -X main.commit=$(git rev-parse --short HEAD) -X main.buildTime=2026-12-22T00:00:00Z" \
  -o bin/beehive-bench ./cmd/beehive

# Small-dataset single-side Go self-check (not a gate conclusion)
python scripts/bench/bench.py run --profile smoke --side go --go-bin bin/beehive-bench --out .tmp/bench/results/smoke-go

# Single-side Go 10k baseline (not a gate conclusion; no S_i computed)
python scripts/bench/bench.py run --profile baseline_go --side go --go-bin bin/beehive-bench --out .tmp/bench/results/baseline-go
```

### Python upstream environment (network access required; run once on the benchmark host)

```sh
sh scripts/bench/setup_python.sh venv         # or sh scripts/bench/setup_python.sh docker
```

The script installs the upstream `third_party/BeeCount-Cloud/requirements.txt` (commit `fbcd7d5`) into
`.tmp/bench/py312-venv` (or builds the pinned image `bench-python-upstream:fbcd7d5` from base image `python:3.12-slim`),
and writes `pip freeze` to `scripts/bench/python-requirements.lock.txt`. If the `gate` profile is missing this lock
file, `run` writes a `blocked` report directly (`BLOCKED_MISSING_PYTHON_LOCK`). The Python service must be started over
real loopback HTTP; FastAPI `TestClient` or in-memory SQLite cannot be used as a substitute.

### Formal 100x relative performance target run (dedicated benchmark machine)

```sh
# server-cpus must cover at least the vCPU count of the largest quota; client and server sets must not overlap
python scripts/bench/bench.py run --profile gate --side both --build-go \
  --python-runtime local --python-exe .tmp/bench/py312-venv/bin/python \
  --server-cpus 0,1,2,3 --client-cpus 4,5 \
  --out .tmp/bench/results/gate-$(date -u +%Y%m%dT%H%M%SZ)
# or --python-runtime docker --docker-image bench-python-upstream:fbcd7d5
```

Run prerequisites (`probe` must report no blockers before proceeding; if `run` fails its checks it writes a blocked
report and exits 3): Go `1.27.5`; Python `3.12.x` with all upstream dependencies (local) or a Docker daemon plus the
pinned image (docker); the requirements lock present; upstream `third_party/BeeCount-Cloud` HEAD=`fbcd7d5`; a
dedicated machine, fixed frequency/temperature, and isolated CPU pinning.
`run` follows the `gate` profile in order: seed templates for each scale on both sides → per-category equivalence
(per-request semantics / CSV bytes + state fingerprints) → for each (quota, concurrency) point, A/B alternation in
`latency_order`/`saturation_order` → output `report.json`, `report.md`, and `bench_raw.jsonl`.

## Six path categories (parameters as defined in the manifest)

1. `sync_push`: `POST /api/v1/sync/push`, 25 transaction changes per request (commits persisted to the database).
2. `sync_full`: `GET /api/v1/sync/full?ledger_id=BENCHL01`, reads the full response and parses the embedded snapshot.
3. `write_batch_rename`: cycle of 10 = 6× `POST /transactions/batch` (5 items each) + 2× category rename cascades + 2× tag rename cascades.
4. `stats_aggregate`: rotates through `/read/ledgers/.../stats`, `/workspace/analytics`, `/workspace/net-worth-history`, and `/read/ledgers/.../budgets/usage`.
5. `csv_export`: `GET /read/workspace/transactions.csv` (fixed date range, compared byte for byte).
6. `paged_read`: `GET /read/workspace/transactions?limit=50&offset=<0/25%/50%/75% scale>` deep pagination.

Data scales `10000` and `50000` transactions (both include a category tree of 20 roots × 3 subcategories, 20 tags,
6 accounts/multiple currencies, 8 budgets, attachment references, and exclude-from-stats/budget flags), seed=`20261221`;
the same HTTP load sequence guarantees identical logical data on both sides.
Each timed run copies a fresh DB from the respective seed template database; the scripted SQLite PRAGMAs (WAL/`synchronous=NORMAL`/
`busy_timeout=5000`/`foreign_keys=ON`/`cache_size=-64000`), plus Go's single connection and Python's single worker, are recorded in the manifest.

## Statistical and threshold formulas

- Percentiles: nearest-rank (`sorted[ceil(p/100*n)-1]`); P50/P95/P99.
- Latency ratio: at the latency point (gate: quota=2 vCPU, concurrency=1), all valid runs' latencies are pooled and
  `P95_python / P95_go` is computed.
- Saturated throughput: for each side and quota, take the maximum median throughput within the concurrency grid;
  `sat/vCPU = max over quota(throughput_q / q)`; the ratio is `sat_go / sat_python`.
- `S_i(scale) = min(P95 ratio, saturated throughput ratio)`; `S_i = min over scales`; `total index = (∏_i S_i)^(1/6)`.
- Thresholds: total index ≥100x and each category ≥25x (the 100x/25x here is the relative performance target, i.e., the Go
  speedup over the Python baseline); equivalence must pass, the valid runs must be complete, and request errors must be 0.
- CI: 95% percentile bootstrap (latency resampled per request, saturation resampled across runs within a point; B/seed per profile).

## Exit codes and blocked semantics

| Exit code | Meaning |
|---|---|
| 0 | selftest passed; `probe` reports no blockers; `run` completed (gate met the thresholds, or a non-gate baseline/smoke run completed validly) |
| 1 | selftest failed; equivalence/state fingerprint/run failure; gate below threshold |
| 2 | usage/configuration error (e.g., missing Go binary) |
| 3 | environment blocked (missing Go/Python dependency/version/lock/image/upstream commit/CPU pinning configuration); `run` has written a blocked report |

`status` in the report/JSONL explicitly distinguishes `blocked`, `baseline_measured_no_gate_claim`,
`smoke_measured_non_gate`, `measured_gate_passed/failed`, etc.; `gate_claim_allowed` is true only when the
gate profile is complete and compliant on both sides and passes.

## Local run notes

- On Windows, if the Go service inherits the system temp directory, SQLite may report `unable to open database file (14)` once the WAL grows to a certain size; the harness sets `TMPDIR/TMP/TEMP/SQLITE_TMPDIR=<run_dir>/tmp` uniformly for locally run services; container mode mounts the run directory at `/bench/data`.
- The Go service is passed a nonexistent `WEB_STATIC_DIR` to skip SPA static hosting; both sides disable backups, external exchange-rate proxies, and MCP periodic scheduling, leaving only the six tested path categories (exclusions are listed in the manifest).
