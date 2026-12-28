"""基准测试 harness 共享逻辑：统计、S_i 公式、响应归一化、环境探测与进程资源采样。

只依赖 Python 标准库；psutil 若存在仅作可选加速/补充。任何本机依赖缺失都应显式报告，
不得让 harness 把未运行/半运行的结果当作阈值判定通过。
"""
from __future__ import annotations

import ctypes
import hashlib
import importlib.util
import json
import math
import os
import platform
import random
import re
import shutil
import socket
import subprocess
import sys
import threading
import time
from pathlib import Path

BENCH_DIR = Path(__file__).resolve().parent
REPO_ROOT = BENCH_DIR.parent.parent
MANIFEST_PATH = BENCH_DIR / "manifest.json"
DOCKER_RUNTIME_IMAGE = "bench-python-upstream:fbcd7d5"
CLASSES = [
    "sync_push",
    "sync_full",
    "write_batch_rename",
    "stats_aggregate",
    "csv_export",
    "paged_read",
]
REQUIRED_PY_MODULES = [
    "fastapi",
    "uvicorn",
    "sqlalchemy",
    "alembic",
    "pydantic",
    "pydantic_settings",
    "email_validator",
    "passlib",
    "jwt",
    "multipart",
    "PIL",
    "apscheduler",
    "pyzipper",
    "pyotp",
    "cryptography",
    "mcp",
    "httpx",
    "numpy",
    "openpyxl",
]
UUID_RE = re.compile(
    r"[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}"
)
SERVER_SYNC_ID_RE = re.compile(r"(?<![A-Za-z0-9-])(?:tx|acc|cat|tag|bud)_[0-9a-fA-F]{12}(?![A-Za-z0-9])")


def load_manifest(path: str | os.PathLike | None = None) -> dict:
    p = Path(path) if path else MANIFEST_PATH
    with open(p, "r", encoding="utf-8") as fh:
        return json.load(fh)


def file_sha256(path: str | os.PathLike) -> str:
    h = hashlib.sha256()
    with open(path, "rb") as fh:
        for chunk in iter(lambda: fh.read(1024 * 1024), b""):
            h.update(chunk)
    return h.hexdigest()


def bytes_sha256(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


# ---------------------------------------------------------------------------
# 统计 / 公式
# ------------------------------------------------------------------


def percentile_nearest_rank(values, p: float) -> float:
    """nearest-rank 分位：sorted[ceil(p/100*n)-1]（1-based）。"""
    if not values:
        raise ValueError("percentile of empty sequence")
    ordered = sorted(float(v) for v in values)
    if not (0.0 < p <= 100.0):
        raise ValueError(f"invalid percentile {p}")
    rank = int(math.ceil(p / 100.0 * len(ordered)))
    rank = max(1, min(len(ordered), rank))
    return ordered[rank - 1]


def summarize_latencies(values) -> dict:
    vals = [float(v) for v in values]
    if not vals:
        return {"count": 0, "p50": None, "p95": None, "p99": None, "min": None, "max": None, "mean": None}
    return {
        "count": len(vals),
        "min": min(vals),
        "max": max(vals),
        "mean": sum(vals) / len(vals),
        "p50": percentile_nearest_rank(vals, 50),
        "p95": percentile_nearest_rank(vals, 95),
        "p99": percentile_nearest_rank(vals, 99),
    }


def geometric_mean(values) -> float:
    vals = [float(v) for v in values]
    if not vals:
        raise ValueError("geometric mean of empty sequence")
    if any(v <= 0 for v in vals):
        raise ValueError("geometric mean requires positive values")
    return math.exp(sum(math.log(v) for v in vals) / len(vals))


def compute_saturation_ratio(throughputs_by_side: dict, quota_grid) -> dict:
    """throughputs_by_side: {impl: {(quota, concurrency): [throughput per valid run]}}.

    规则（manifest 锁定）：每个配额取并发网格内中位吞吐的最大值，再除以配额 vCPU，
    取配额网格上的最大值作为每 vCPU 饱和吞吐。
    """
    out = {"per_impl": {}, "ratio": None}
    for impl in ("python", "go"):
        points = throughputs_by_side.get(impl, {})
        per_quota = {}
        for quota in quota_grid:
            best = 0.0
            for (q, _conc), values in points.items():
                if q != quota or not values:
                    continue
                med = percentile_nearest_rank(values, 50)
                if med > best:
                    best = med
            if best > 0:
                per_quota[str(quota)] = {
                    "best_throughput_rps": best,
                    "per_vcpu_rps": best / float(quota),
                }
        per_vcpu = max((v["per_vcpu_rps"] for v in per_quota.values()), default=0.0)
        out["per_impl"][impl] = {"per_quota": per_quota, "per_vcpu_saturation_rps": per_vcpu}
    py = out["per_impl"]["python"]["per_vcpu_saturation_rps"]
    go = out["per_impl"]["go"]["per_vcpu_saturation_rps"]
    if py > 0 and go > 0:
        out["ratio"] = go / py
    return out


def score_class_scale(runs: list[dict], latency_point: dict, quota_grid) -> dict:
    """对单一 class + scale 的一组 run 计算 P95 比、每 vCPU 饱和吞吐比和 S_i。

    run 字段：impl(str), quota(int), concurrency(int), latencies(float 秒, 可空),
    throughput_rps(float, 可空), valid(bool), error_count(int)。
    """
    valid = [r for r in runs if r.get("valid") and r.get("error_count", 0) == 0]
    lp_q = int(latency_point["quota_vcpu"])
    lp_c = int(latency_point["concurrency"])
    lat_samples = {"python": [], "go": []}
    for r in valid:
        quota = r.get("quota", r.get("quota_vcpu"))
        if int(quota) == lp_q and int(r["concurrency"]) == lp_c:
            lat_samples[r["impl"]].extend(float(x) for x in (r.get("latencies") or []))
    lat_out = {}
    for impl in ("python", "go"):
        s = summarize_latencies(lat_samples[impl])
        lat_out[impl] = s
    latency_ratio = None
    if lat_out["python"]["p95"] and lat_out["go"]["p95"] and lat_out["go"]["p95"] > 0:
        latency_ratio = lat_out["python"]["p95"] / lat_out["go"]["p95"]

    tputs = {"python": {}, "go": {}}
    for r in valid:
        tp = r.get("throughput_rps")
        if tp is None:
            continue
        key = (int(r.get("quota", r.get("quota_vcpu"))), int(r["concurrency"]))
        tputs[r["impl"]].setdefault(key, []).append(float(tp))
    sat = compute_saturation_ratio(tputs, quota_grid)
    score = None
    if latency_ratio is not None and sat.get("ratio") is not None:
        score = min(latency_ratio, sat["ratio"])
    return {
        "latency": {"samples_per_impl": {k: len(v) for k, v in lat_samples.items()}, **lat_out, "ratio": latency_ratio},
        "saturation": sat,
        "score": score,
        "valid_runs": len(valid),
        "total_runs": len(runs),
    }


def bootstrap_class_ci(runs_by_scale: dict, latency_point: dict, quota_grid, samples: int, seed: int) -> dict:
    """bootstrap 95% CI：每个 scale 重采样请求延迟与各点 run 吞吐，按同一套规则重算
    S_i(scale)，再取跨 scale 最小值。返回 score 分布的 2.5/50/97.5 分位。
    """
    rng = random.Random(seed)
    scale_points = []
    for scale, runs in runs_by_scale.items():
        valid = [r for r in runs if r.get("valid") and r.get("error_count", 0) == 0]
        lp_q = int(latency_point["quota_vcpu"])
        lp_c = int(latency_point["concurrency"])
        lat = {"python": [], "go": []}
        for r in valid:
            if int(r.get("quota", r.get("quota_vcpu"))) == lp_q and int(r["concurrency"]) == lp_c:
                lat[r["impl"]].extend(float(x) for x in (r.get("latencies") or []))
        tputs = {"python": {}, "go": {}}
        for r in valid:
            if r.get("throughput_rps") is None:
                continue
            key = (int(r.get("quota", r.get("quota_vcpu"))), int(r["concurrency"]))
            tputs[r["impl"]].setdefault(key, []).append(float(r["throughput_rps"]))
        if not lat["python"] or not lat["go"] or not tputs["python"] or not tputs["go"]:
            return {"samples": 0, "ci95": None, "note": "insufficient valid runs for bootstrap"}
        scale_points.append((lat, tputs))
    draws = []
    for _ in range(int(samples)):
        scale_scores = []
        for lat, tputs in scale_points:
            p95 = {}
            for impl in ("python", "go"):
                arr = lat[impl]
                n = len(arr)
                res = [arr[rng.randrange(n)] for _ in range(n)]
                p95[impl] = percentile_nearest_rank(res, 95)
            lat_ratio = p95["python"] / p95["go"] if p95["go"] > 0 else None
            sat = compute_saturation_ratio(
                {
                    impl: {
                        key: [vals[rng.randrange(len(vals))] for _ in range(len(vals))]
                        for key, vals in points.items()
                    }
                    for impl, points in tputs.items()
                },
                quota_grid,
            )
            if lat_ratio is None or sat.get("ratio") is None:
                continue
            scale_scores.append(min(lat_ratio, sat["ratio"]))
        if len(scale_scores) == len(scale_points):
            draws.append(min(scale_scores))
    if not draws:
        return {"samples": 0, "ci95": None}
    ordered = sorted(draws)
    lo = ordered[int(math.floor(0.025 * (len(ordered) - 1)))]
    hi = ordered[int(math.ceil(0.975 * (len(ordered) - 1)))]
    return {
        "samples": len(draws),
        "ci95": [lo, hi],
        "median": percentile_nearest_rank(draws, 50),
        "method": "percentile bootstrap over request latencies and run throughputs; fixed seed",
    }


def compute_gate(class_scores: dict, manifest: dict) -> dict:
    gate_cfg = manifest["gate"]
    classes = gate_cfg["classes"]
    missing = [c for c in classes if class_scores.get(c) is None]
    result = {
        "gate_eligible": False,
        "thresholds": {
            "per_class_min_index": gate_cfg["per_class_min_index"],
            "total_min_geomean": gate_cfg["total_min_geomean"],
        },
        "class_scores": {c: class_scores.get(c) for c in classes},
        "missing_classes": missing,
        "total_index": None,
        "all_classes_pass": False,
        "total_pass": False,
        "passed": False,
        "reason": None,
    }
    if missing:
        result["reason"] = "missing classes: " + ", ".join(missing)
        return result
    try:
        total = geometric_mean([float(class_scores[c]) for c in classes])
    except (TypeError, ValueError) as exc:
        result["reason"] = f"invalid class score: {exc}"
        return result
    all_pass = all(float(class_scores[c]) >= gate_cfg["per_class_min_index"] for c in classes)
    total_pass = total >= gate_cfg["total_min_geomean"]
    result.update(
        {
            "total_index": total,
            "all_classes_pass": all_pass,
            "total_pass": total_pass,
            "passed": bool(all_pass and total_pass),
        }
    )
    if not all_pass:
        low = [c for c in classes if float(class_scores[c]) < gate_cfg["per_class_min_index"]]
        result["reason"] = "classes below per-class threshold: " + ", ".join(low)
    elif not total_pass:
        result["reason"] = "total index below threshold"
    return result


# ---------------------------------------------------------------------------
# JSON 规范化 / 等价性
# ---------------------------------------------------------------------------


def _normalize_str(value: str, owner_id: str | None) -> str:
    out = value
    if owner_id:
        out = out.replace(owner_id, "<user:owner>")
    # 服务端为 /write 批量创建生成的 sync_id 形状为 prefix_ + 12 hex；两侧/各次运行随机，统一归一
    out = SERVER_SYNC_ID_RE.sub("<server_id>", out)
    out = UUID_RE.sub("<uuid>", out)
    return out


def normalize_response(value, owner_id: str | None = None, _depth: int = 0):
    """把服务端随机/时钟字段归一化后做语义比较；保留 int/float、null/缺键、数组顺序。"""
    if isinstance(value, dict):
        out = {}
        for k, v in value.items():
            if k == "server_timestamp":
                out[k] = "<server_timestamp>"
            elif k == "request_id":
                out[k] = "<request_id>"
            elif k == "updated_at" and _depth == 1 and "snapshot" in value:
                # /sync/full 的 snapshot.updated_at 是响应生成时刻；snapshot.content 内的时间才会保留
                out[k] = "<server_timestamp>"
            elif k == "snapshot" and isinstance(v, dict):
                sub = normalize_response(v, owner_id, _depth + 1)
                if "updated_at" in sub:
                    sub["updated_at"] = "<server_timestamp>"
                out[k] = sub
            elif k == "content" and isinstance(v, str) and v.lstrip().startswith(("{", "[")):
                try:
                    parsed = json.loads(v)
                    out[k] = {"$parsed": normalize_response(parsed, owner_id, _depth)}
                    continue
                except json.JSONDecodeError:
                    out[k] = _normalize_str(v, owner_id)
            else:
                out[k] = normalize_response(v, owner_id, _depth + 1)
        return out
    if isinstance(value, list):
        return [normalize_response(v, owner_id, _depth) for v in value]
    if isinstance(value, str):
        return _normalize_str(value, owner_id)
    return value


def canonical_json(value) -> str:
    return json.dumps(value, sort_keys=True, separators=(",", ":"), ensure_ascii=False)


def canonical_digest(value) -> str:
    return bytes_sha256(canonical_json(value).encode("utf-8"))


def normalized_digest(value, owner_id: str | None = None) -> str:
    return canonical_digest(normalize_response(value, owner_id))


# ---------------------------------------------------------------------------
# 环境探测
# ---------------------------------------------------------------------------


def run_cmd(cmd, timeout: float = 15.0, cwd: str | None = None) -> dict:
    try:
        proc = subprocess.run(
            cmd,
            capture_output=True,
            text=True,
            timeout=timeout,
            cwd=cwd,
            encoding="utf-8",
            errors="replace",
        )
        return {
            "ok": proc.returncode == 0,
            "exit_code": proc.returncode,
            "stdout": (proc.stdout or "").strip()[:4000],
            "stderr": (proc.stderr or "").strip()[:2000],
        }
    except FileNotFoundError as exc:
        return {"ok": False, "exit_code": None, "stdout": "", "stderr": str(exc)}
    except subprocess.TimeoutExpired:
        return {"ok": False, "exit_code": None, "stdout": "", "stderr": "timeout"}
    except OSError as exc:
        return {"ok": False, "exit_code": None, "stdout": "", "stderr": str(exc)}


def _module_present(name: str) -> bool:
    try:
        return importlib.util.find_spec(name) is not None
    except (ImportError, ValueError):
        return False


def _cpu_model() -> str:
    if os.name == "nt":
        return os.environ.get("PROCESSOR_IDENTIFIER") or platform.processor() or ""
    try:
        with open("/proc/cpuinfo", encoding="utf-8", errors="replace") as fh:
            for line in fh:
                if line.lower().startswith("model name"):
                    return line.split(":", 1)[1].strip()
    except OSError:
        pass
    return platform.processor() or ""


def _memory_bytes() -> int | None:
    try:
        import psutil  # type: ignore

        return int(psutil.virtual_memory().total)
    except Exception:
        pass
    if os.name == "nt":
        try:
            from ctypes import wintypes

            class MEMORYSTATUSEX(ctypes.Structure):
                _fields_ = [
                    ("dwLength", wintypes.DWORD),
                    ("dwMemoryLoad", wintypes.DWORD),
                    ("ullTotalPhys", ctypes.c_ulonglong),
                    ("ullAvailPhys", ctypes.c_ulonglong),
                    ("ullTotalPageFile", ctypes.c_ulonglong),
                    ("ullAvailPageFile", ctypes.c_ulonglong),
                    ("ullTotalVirtual", ctypes.c_ulonglong),
                    ("ullAvailVirtual", ctypes.c_ulonglong),
                    ("ullAvailExtendedVirtual", ctypes.c_ulonglong),
                ]

            stat = MEMORYSTATUSEX()
            stat.dwLength = ctypes.sizeof(MEMORYSTATUSEX)
            if ctypes.windll.kernel32.GlobalMemoryStatusEx(ctypes.byref(stat)):
                return int(stat.ullTotalPhys)
        except Exception:
            return None
        return None
    try:
        with open("/proc/meminfo", encoding="utf-8") as fh:
            for line in fh:
                if line.startswith("MemTotal:"):
                    return int(line.split()[1]) * 1024
    except OSError:
        pass
    return None


def _disk_info(path: str) -> dict:
    try:
        usage = shutil.disk_usage(path)
        return {"path": path, "total_bytes": usage.total, "free_bytes": usage.free}
    except OSError as exc:
        return {"path": path, "error": str(exc)}


def upstream_commit() -> str | None:
    r = run_cmd(["git", "-C", str(REPO_ROOT / "third_party" / "BeeCount-Cloud"), "rev-parse", "HEAD"], timeout=10)
    return r["stdout"] if r["ok"] and r["stdout"] else None


def git_head(repo: str | os.PathLike = REPO_ROOT) -> dict:
    head = run_cmd(["git", "-C", str(repo), "rev-parse", "HEAD"], timeout=10)
    status = run_cmd(["git", "-C", str(repo), "status", "--porcelain"], timeout=15)
    return {
        "head": head["stdout"] if head["ok"] else None,
        "dirty": bool(status["ok"] and status["stdout"]),
        "dirty_entries": len(status["stdout"].splitlines()) if status["ok"] and status["stdout"] else 0,
        "error": head["stderr"] if not head["ok"] else None,
    }


def probe_environment(manifest: dict | None = None, python_runtime: str = "local") -> dict:
    """只读环境探测：不安装、不启动持久服务、不联网。"""
    manifest = manifest or load_manifest()
    go_cmd = run_cmd(["go", "version"], timeout=10)
    go_version = go_cmd["stdout"] if go_cmd["ok"] else None
    modules = {name: _module_present(name) for name in REQUIRED_PY_MODULES}
    missing_modules = [name for name, ok in modules.items() if not ok]
    docker_client = shutil.which("docker")
    docker_info = run_cmd(["docker", "info", "--format", "{{.ServerVersion}}"], timeout=8) if docker_client else {
        "ok": False,
        "stderr": "docker executable not found",
    }
    docker_ok = bool(docker_client and docker_info["ok"])
    image = manifest.get("resources", {}).get("python_image", "python:3.12-slim")
    runtime_image = DOCKER_RUNTIME_IMAGE
    docker_image_present = False
    docker_runtime_image_present = False
    docker_image_check = None
    docker_runtime_image_check = None
    if docker_ok:
        docker_image_check = run_cmd(["docker", "image", "inspect", image], timeout=8)
        docker_image_present = bool(docker_image_check["ok"])
        docker_runtime_image_check = run_cmd(["docker", "image", "inspect", runtime_image], timeout=8)
        docker_runtime_image_present = bool(docker_runtime_image_check["ok"])
    rclone_cmd = shutil.which("rclone")
    rclone_version = run_cmd(["rclone", "version"], timeout=8)["stdout"].splitlines()[0] if rclone_cmd else None
    sqlite_cli = shutil.which("sqlite3")
    python_local_ready = len(missing_modules) == 0
    lock_path = REPO_ROOT / manifest.get("resources", {}).get("python_requirements_lock", "scripts/bench/python-requirements.lock.txt")
    lock_present = lock_path.is_file()
    upstream = upstream_commit()
    expected_upstream = manifest.get("resources", {}).get("upstream_commit")
    try:
        import sqlite3 as _sqlite3

        py_sqlite_version = _sqlite3.sqlite_version
    except Exception:
        py_sqlite_version = None
    available_cpus = available_cpu_ids()
    result = {
        "probed_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "manifest_sha256": file_sha256(MANIFEST_PATH),
        "machine": {
            "hostname": socket.gethostname(),
            "system": platform.system(),
            "release": platform.release(),
            "version": platform.version(),
            "machine": platform.machine(),
            "processor": platform.processor(),
            "cpu_model": _cpu_model(),
            "cpu_count_logical": os.cpu_count(),
            "available_cpu_ids": available_cpus,
            "memory_total_bytes": _memory_bytes(),
            "disk": _disk_info(str(REPO_ROOT)),
            "python_sqlite_library_version": py_sqlite_version,
        },
        "go": {
            "executable": shutil.which("go"),
            "version_output": go_version,
            "expected_version": manifest.get("resources", {}).get("go_version"),
            "version_matches_manifest": bool(
                go_version and manifest.get("resources", {}).get("go_version", "") in go_version
            ),
            "ok": bool(go_cmd["ok"]),
        },
        "python": {
            "version": platform.python_version(),
            "implementation": platform.python_implementation(),
            "executable": sys.executable,
            "prefix": sys.prefix,
            "modules": modules,
            "missing_modules": missing_modules,
            "local_upstream_ready": python_local_ready,
            "sqlite_version": py_sqlite_version,
            "version_matches_manifest": platform.python_version().startswith("3.12."),
            "requirements_lock": {
                "path": str(lock_path),
                "present": lock_present,
                "sha256": file_sha256(lock_path) if lock_present else None,
            },
        },
        "docker": {
            "client_executable": docker_client,
            "daemon_ready": docker_ok,
            "server_version": docker_info["stdout"] if docker_info.get("ok") else None,
            "probe_error": None if docker_ok else (docker_info.get("stderr") or "")[:500],
            "expected_image": image,
            "image_present": docker_image_present,
            "expected_runtime_image": runtime_image,
            "runtime_image_present": docker_runtime_image_present,
        },
        "rclone": {"executable": rclone_cmd, "version": rclone_version},
        "sqlite3_cli": {"executable": sqlite_cli},
        "repo": git_head(REPO_ROOT),
        "upstream": {
            "path": "third_party/BeeCount-Cloud",
            "commit": upstream,
            "expected_commit": expected_upstream,
            "matches_manifest": bool(upstream and expected_upstream and upstream.startswith(expected_upstream)),
        },
    }
    result["blockers"] = compute_blockers(result, manifest, python_runtime=python_runtime)
    return result


def compute_blockers(probe: dict, manifest: dict, python_runtime: str = "local") -> list[dict]:
    blockers = []
    if not probe["go"]["ok"]:
        blockers.append({"code": "BLOCKED_MISSING_GO", "detail": "go executable not available"})
    elif probe["go"].get("expected_version") and not probe["go"].get("version_matches_manifest"):
        blockers.append(
            {
                "code": "BLOCKED_GO_VERSION",
                "detail": f"go version {probe['go'].get('version_output')} != manifest {probe['go'].get('expected_version')}",
            }
        )
    if python_runtime == "local":
        if not probe["python"]["local_upstream_ready"]:
            blockers.append(
                {
                    "code": "BLOCKED_PYTHON_DEPS",
                    "detail": "missing Python modules: " + ", ".join(probe["python"]["missing_modules"]),
                }
            )
        if not probe["python"].get("version_matches_manifest"):
            blockers.append(
                {
                    "code": "BLOCKED_PYTHON_VERSION",
                    "detail": f"local Python {probe['python']['version']} != required 3.12.x for fixed python:3.12-slim runtime",
                }
            )
    elif python_runtime == "docker":
        docker = probe["docker"]
        if not docker["client_executable"]:
            blockers.append({"code": "BLOCKED_NO_DOCKER_CLIENT", "detail": "docker executable not found"})
        elif not docker["daemon_ready"]:
            blockers.append({"code": "BLOCKED_DOCKER_DAEMON", "detail": docker.get("probe_error") or "daemon unavailable"})
        elif not docker.get("runtime_image_present"):
            blockers.append(
                {
                    "code": "BLOCKED_DOCKER_IMAGE",
                    "detail": f"image {docker.get('expected_runtime_image')} not present; build pinned upstream image with scripts/bench/setup_python.sh",
                }
            )
    else:
        blockers.append({"code": "BLOCKED_UNKNOWN_PYTHON_RUNTIME", "detail": str(python_runtime)})
    if not probe["python"]["requirements_lock"]["present"]:
        blockers.append(
            {
                "code": "BLOCKED_MISSING_PYTHON_LOCK",
                "detail": "scripts/bench/python-requirements.lock.txt absent; generate lock in pinned python:3.12-slim env and record sha256",
            }
        )
    upstream = probe.get("upstream") or {}
    if upstream.get("expected_commit") and not upstream.get("matches_manifest"):
        blockers.append(
            {
                "code": "BLOCKED_UPSTREAM_COMMIT",
                "detail": f"third_party/BeeCount-Cloud HEAD={upstream.get('commit')} expected {upstream.get('expected_commit')}",
            }
        )
    return blockers


# ---------------------------------------------------------------------------
# 进程资源 / 亲和性
# ---------------------------------------------------------------------------


def available_cpu_ids() -> list[int]:
    if os.name != "nt" and hasattr(os, "sched_getaffinity"):
        try:
            return sorted(os.sched_getaffinity(0))
        except OSError:
            pass
    if os.name == "nt":
        try:
            from ctypes import wintypes

            process_mask = ctypes.c_size_t()
            system_mask = ctypes.c_size_t()
            if ctypes.windll.kernel32.GetProcessAffinityMask(
                ctypes.windll.kernel32.GetCurrentProcess(),
                ctypes.byref(process_mask),
                ctypes.byref(system_mask),
            ):
                mask = int(process_mask.value)
                cpus = [i for i in range(64) if mask & (1 << i)]
                if cpus:
                    return cpus
        except Exception:
            pass
    return list(range(os.cpu_count() or 1))


def set_process_affinity(pid: int, cpus: list[int]) -> dict:
    if not cpus:
        return {"applied": False, "reason": "empty cpu list", "cpus": []}
    try:
        import psutil  # type: ignore

        psutil.Process(pid).cpu_affinity(list(cpus))
        return {"applied": True, "cpus": list(cpus)}
    except Exception:
        pass
    if os.name != "nt" and hasattr(os, "sched_setaffinity"):
        try:
            os.sched_setaffinity(pid, set(int(c) for c in cpus))
            return {"applied": True, "cpus": list(cpus)}
        except OSError as exc:
            return {"applied": False, "reason": str(exc), "cpus": list(cpus)}
    if os.name == "nt":
        try:
            PROCESS_SET_INFORMATION = 0x0200
            PROCESS_QUERY_INFORMATION = 0x0400
            handle = ctypes.windll.kernel32.OpenProcess(PROCESS_SET_INFORMATION | PROCESS_QUERY_INFORMATION, False, int(pid))
            if not handle:
                return {"applied": False, "reason": "OpenProcess failed", "cpus": list(cpus)}
            try:
                mask = 0
                for c in cpus:
                    mask |= 1 << int(c)
                ok = ctypes.windll.kernel32.SetProcessAffinityMask(handle, ctypes.c_size_t(mask))
                return {"applied": bool(ok), "cpus": list(cpus), "reason": None if ok else "SetProcessAffinityMask failed"}
            finally:
                ctypes.windll.kernel32.CloseHandle(handle)
        except Exception as exc:
            return {"applied": False, "reason": str(exc), "cpus": list(cpus)}
    return {"applied": False, "reason": "unsupported platform", "cpus": list(cpus)}


def _read_proc_cpu_seconds(pid: int) -> float | None:
    if os.name == "nt":
        try:
            class FILETIME(ctypes.Structure):
                _fields_ = [("dwLowDateTime", ctypes.c_uint32), ("dwHighDateTime", ctypes.c_uint32)]

            PROCESS_QUERY_LIMITED_INFORMATION = 0x1000
            handle = ctypes.windll.kernel32.OpenProcess(PROCESS_QUERY_LIMITED_INFORMATION, False, int(pid))
            if not handle:
                return None
            try:
                creation = FILETIME()
                exit_t = FILETIME()
                kernel = FILETIME()
                user = FILETIME()
                if not ctypes.windll.kernel32.GetProcessTimes(
                    handle, ctypes.byref(creation), ctypes.byref(exit_t), ctypes.byref(kernel), ctypes.byref(user)
                ):
                    return None
                k = (kernel.dwHighDateTime << 32) | kernel.dwLowDateTime
                u = (user.dwHighDateTime << 32) | user.dwLowDateTime
                return (k + u) / 1e7
            finally:
                ctypes.windll.kernel32.CloseHandle(handle)
        except Exception:
            return None
    try:
        with open(f"/proc/{pid}/stat", "r", encoding="utf-8") as fh:
            raw = fh.read()
        parts = raw[raw.rfind(")") + 2 :].split()
        utime = int(parts[11])
        stime = int(parts[12])
        hz = os.sysconf("SC_CLK_TCK") if hasattr(os, "sysconf") else 100
        return (utime + stime) / float(hz)
    except Exception:
        try:
            import psutil  # type: ignore

            p = psutil.Process(pid)
            t = p.cpu_times()
            return float(t.user + t.system)
        except Exception:
            return None


def _read_proc_rss_bytes(pid: int) -> int | None:
    if os.name == "nt":
        try:
            class PROCESS_MEMORY_COUNTERS(ctypes.Structure):
                _fields_ = [
                    ("cb", ctypes.c_uint32),
                    ("PageFaultCount", ctypes.c_uint32),
                    ("PeakWorkingSetSize", ctypes.c_size_t),
                    ("WorkingSetSize", ctypes.c_size_t),
                    ("QuotaPeakPagedPoolUsage", ctypes.c_size_t),
                    ("QuotaPagedPoolUsage", ctypes.c_size_t),
                    ("QuotaPeakNonPagedPoolUsage", ctypes.c_size_t),
                    ("QuotaNonPagedPoolUsage", ctypes.c_size_t),
                    ("PagefileUsage", ctypes.c_size_t),
                    ("PeakPagefileUsage", ctypes.c_size_t),
                    ("PrivateUsage", ctypes.c_size_t),
                ]

            PROCESS_QUERY_LIMITED_INFORMATION = 0x1000
            handle = ctypes.windll.kernel32.OpenProcess(PROCESS_QUERY_LIMITED_INFORMATION, False, int(pid))
            if not handle:
                return None
            try:
                counters = PROCESS_MEMORY_COUNTERS()
                counters.cb = ctypes.sizeof(PROCESS_MEMORY_COUNTERS)
                if not ctypes.windll.psapi.GetProcessMemoryInfo(handle, ctypes.byref(counters), counters.cb):
                    return None
                return int(counters.WorkingSetSize)
            finally:
                ctypes.windll.kernel32.CloseHandle(handle)
        except Exception:
            return None
    try:
        with open(f"/proc/{pid}/status", "r", encoding="utf-8") as fh:
            for line in fh:
                if line.startswith("VmRSS:"):
                    return int(line.split()[1]) * 1024
    except Exception:
        pass
    try:
        import psutil  # type: ignore

        return int(psutil.Process(pid).memory_info().rss)
    except Exception:
        return None


class ResourceSampler:
    """周期采样被测进程 RSS 与累计 CPU 时间；不依赖 psutil。"""

    def __init__(self, pid: int | None, interval: float = 0.05):
        self.pid = pid
        self.interval = interval
        self._stop = threading.Event()
        self._thread = None
        self._lock = threading.Lock()
        self.samples = 0
        self.rss_peak_bytes = 0
        self.rss_last_bytes = None
        self.last_cpu_seconds = None

    def snapshot(self) -> dict:
        if self.pid is None:
            return {"cpu_seconds": None, "rss_bytes": None}
        cpu = _read_proc_cpu_seconds(self.pid)
        rss = _read_proc_rss_bytes(self.pid)
        with self._lock:
            self.samples += 1
            if cpu is not None:
                self.last_cpu_seconds = cpu
            if rss is not None:
                self.rss_last_bytes = rss
                if rss > self.rss_peak_bytes:
                    self.rss_peak_bytes = rss
        return {"cpu_seconds": cpu, "rss_bytes": rss}

    def _loop(self) -> None:
        while not self._stop.is_set():
            self.snapshot()
            self._stop.wait(self.interval)

    def start(self) -> None:
        if self.pid is None:
            return
        self.snapshot()
        self._thread = threading.Thread(target=self._loop, daemon=True)
        self._thread.start()

    def stop(self) -> None:
        self._stop.set()
        if self._thread is not None:
            self._thread.join(timeout=2.0)

    def stats(self) -> dict:
        with self._lock:
            return {
                "rss_peak_bytes": self.rss_peak_bytes or None,
                "rss_last_bytes": self.rss_last_bytes,
                "cpu_seconds_last": self.last_cpu_seconds,
                "samples": self.samples,
            }
