#!/usr/bin/env python3
"""基准测试 harness：环境探测、回环 HTTP 双实现发压、等价性校验、统计与阈值报告。

子命令：
  probe     只读探测本机依赖并给出 blocked 列表（缺依赖退出码 3）
  selftest  运行 harness 自测（公式/统计/配置/规范化/输出），退出码 0/1
  run       按已锁定 manifest/profile 运行；未具备环境时输出 blocked 报告并退出 3

运行说明见 scripts/bench/README.md，参数定义见 scripts/bench/manifest.json。未实际跑完两侧时
报告中的 gate_claim_allowed 恒为 false，不输出任何“达到 100x 相对性能目标”的结论。
"""
from __future__ import annotations

import argparse
import http.client
import json
import os
import shutil
import socket
import sqlite3
import subprocess
import sys
import threading
import time
import unicodedata
import uuid
from datetime import datetime, timezone
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import common  # noqa: E402
import seed  # noqa: E402
import workloads  # noqa: E402

EXIT_OK = 0
EXIT_FAIL = 1
EXIT_USAGE = 2
EXIT_BLOCKED = 3

BENCH_JWT_SECRET = "benchmark-only-fixed-secret-0123456789abcdef0123456789abcdef"
UPSTREAM_DIR = common.REPO_ROOT / "third_party" / "BeeCount-Cloud"


class FatalRunError(Exception):
    pass


class BlockedRunError(Exception):
    def __init__(self, blockers: list[dict], probe: dict | None = None):
        super().__init__("; ".join(f"{b['code']}: {b['detail']}" for b in blockers))
        self.blockers = blockers
        self.probe = probe


# ---------------------------------------------------------------------------
# HTTP
# ---------------------------------------------------------------------------


class HttpClient:
    """最小 HTTP/1.1 keep-alive 客户端（stdlib，不读代理环境）。"""

    def __init__(self, host: str, port: int, timeout: float = 180.0):
        self.host = host
        self.port = int(port)
        self.timeout = timeout
        self.conn: http.client.HTTPConnection | None = None

    def _connect(self) -> http.client.HTTPConnection:
        if self.conn is None:
            self.conn = http.client.HTTPConnection(self.host, self.port, timeout=self.timeout)
        return self.conn

    def close(self) -> None:
        if self.conn is not None:
            try:
                self.conn.close()
            finally:
                self.conn = None

    def request(self, method: str, path: str, headers: dict | None, body: bytes | None) -> dict:
        conn = self._connect()
        try:
            conn.request(method, path, body=body, headers=headers or {})
            resp = conn.getresponse()
            data = resp.read()
            hdrs = {k.lower(): v for k, v in resp.getheaders()}
            status = resp.status
        except Exception:
            self.close()
            raise
        if hdrs.get("connection", "").lower() == "close":
            self.close()
        return {"status": status, "headers": hdrs, "body": data}


def request_with_retry(client: HttpClient, method: str, path: str, headers: dict | None, body: bytes | None, attempts: int = 3) -> dict:
    last: Exception | None = None
    for i in range(attempts):
        try:
            return client.request(method, path, headers, body)
        except Exception as exc:  # noqa: BLE001 - setup/equivalence 阶段允许重连
            last = exc
            client.close()
            time.sleep(0.05 * (i + 1))
    raise RuntimeError(f"request failed after {attempts} attempts: {method} {path}: {last}")


def free_port() -> int:
    s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    try:
        s.bind(("127.0.0.1", 0))
        return int(s.getsockname()[1])
    finally:
        s.close()


def request_headers(owner: dict, manifest: dict, has_body: bool) -> dict:
    h = {
        "Authorization": f"Bearer {owner['access_token']}",
        "X-Device-ID": owner["device_id"],
        "X-BeeCount-App-Version": manifest["resources"]["client"]["app_version_header"],
        "Accept": "application/json, text/csv;q=0.9, */*;q=0.1",
        "Connection": "keep-alive",
    }
    if has_body:
        h["Content-Type"] = "application/json"
    return h


# ---------------------------------------------------------------------------
# 服务进程（Go 本地发布二进制 / Python 本地 venv 或固定 Docker 镜像）
# ---------------------------------------------------------------------------


def _path(p: Path) -> str:
    return str(p.resolve()).replace("\\", "/")


def base_server_env(run_dir: Path, db_path: Path, manifest: dict, container: bool = False) -> dict:
    fixed = dict(manifest["resources"]["server_env"])
    root = Path("/bench/data") if container else run_dir
    data_root = root
    db_url = "sqlite:////bench/data/beecount.db" if container else "sqlite:///" + _path(db_path)
    env = os.environ.copy()
    env.update(
        {
            "DATA_DIR": str(data_root),
            "DATABASE_URL": db_url,
            "JWT_SECRET": BENCH_JWT_SECRET,
# 指向不存在的目录：Go/Python 都跳过 SPA 静态托管，不要求 index.html，也不注册静态回退路由
            "WEB_STATIC_DIR": str(root / "no-static-dir"),
            "ATTACHMENT_STORAGE_DIR": str(root / "attachments"),
            "BACKUP_STORAGE_DIR": str(root / "backups"),
            "BACKUP_STAGING_DIR": str(root / "backup-staging"),
            "RESTORE_DIR": str(root / "restore"),
            "RCLONE_CONFIG_PATH": str(root / "rclone.conf"),
            "RAG_INDEX_CACHE_DIR": str(root / "rag-index"),
            "TMPDIR": str(root / "tmp"),
            "TMP": str(root / "tmp"),
            "TEMP": str(root / "tmp"),
            "SQLITE_TMPDIR": str(root / "tmp"),
            "PYTHONUNBUFFERED": "1",
            "PYTHONDONTWRITEBYTECODE": "1",
        }
    )
    env.update(fixed)
    return env


def parse_cpu_list(raw: str | None) -> list[int] | None:
    if not raw:
        return None
    out = []
    for part in raw.split(","):
        part = part.strip()
        if not part:
            continue
        if "-" in part:
            a, b = part.split("-", 1)
            out.extend(range(int(a), int(b) + 1))
        else:
            out.append(int(part))
    return sorted(set(out))


class ServiceInstance:
    def __init__(
        self,
        impl: str,
        run_dir: Path,
        db_path: Path,
        port: int,
        quota: int,
        server_cpus: list[int] | None,
        manifest: dict,
        python_runtime: str,
        python_exe: str,
        go_bin: str,
        docker_image: str,
        startup_migrate: bool,
        log_path: Path,
    ):
        self.impl = impl
        self.run_dir = run_dir
        self.db_path = db_path
        self.port = int(port)
        self.quota = int(quota)
        self.server_cpus = server_cpus
        self.manifest = manifest
        self.python_runtime = python_runtime
        self.python_exe = python_exe
        self.go_bin = go_bin
        self.docker_image = docker_image
        self.startup_migrate = startup_migrate
        self.log_path = log_path
        self.proc: subprocess.Popen | None = None
        self.container_name: str | None = None
        self.log_fh = None
        self.affinity: dict = {"applied": False, "cpus": [], "reason": "not started"}
        self.command: list[str] = []
        self.cwd: str | None = None
        self.env: dict = {}
        self.uses_docker = False
        self.started_at: float | None = None
        self.startup_seconds: float | None = None

    def _ensure_dirs(self) -> None:
        for d in ("attachments", "backups", "backup-staging", "restore", "rag-index", "tmp"):
            (self.run_dir / d).mkdir(parents=True, exist_ok=True)

    def _local_go(self) -> None:
        self.env = base_server_env(self.run_dir, self.db_path, self.manifest, container=False)
        self.command = [str(self.go_bin), "-listen", f"127.0.0.1:{self.port}"]
        self.cwd = str(self.run_dir)

    def _local_python(self) -> None:
        self.env = base_server_env(self.run_dir, self.db_path, self.manifest, container=False)
        self.env["BENCH_ALEMBIC"] = "1" if self.startup_migrate else "0"
        self.command = [
            str(self.python_exe),
            "-O",
            "-m",
            "uvicorn",
            "server:app",
            "--host",
            "127.0.0.1",
            "--port",
            str(self.port),
            "--workers",
            "1",
            "--no-access-log",
        ]
        self.cwd = str(UPSTREAM_DIR)

    def _docker_python(self) -> None:
        self.uses_docker = True
        self._ensure_dirs()
        self.container_name = f"bench-python-{os.getpid()}-{uuid.uuid4().hex[:8]}"
        self.env = base_server_env(self.run_dir, self.db_path, self.manifest, container=True)
        self.env["BENCH_ALEMBIC"] = "1" if self.startup_migrate else "0"
        cpuset = None
        if self.server_cpus:
            chosen = self.server_cpus[: self.quota]
            cpuset = ",".join(str(c) for c in chosen)
        cmd = [
            "docker",
            "run",
            "--rm",
            "--name",
            self.container_name,
            "--cpus",
            str(self.quota),
        ]
        if cpuset:
            cmd += ["--cpuset-cpus", cpuset]
        cmd += [
            "-p",
            f"127.0.0.1:{self.port}:{self.port}",
            "-v",
            f"{_path(self.run_dir)}:/bench/data",
            "--workdir",
            "/app",
        ]
        for key in sorted(self.env):
            # 只传 manifest 约定与路径相关变量，避免泄漏宿主无关环境；值可能包含空格，逐项 -e
            if key in (
                "DATA_DIR",
                "DATABASE_URL",
                "JWT_SECRET",
                "WEB_STATIC_DIR",
                "ATTACHMENT_STORAGE_DIR",
                "BACKUP_STORAGE_DIR",
                "BACKUP_STAGING_DIR",
                "RESTORE_DIR",
                "RCLONE_CONFIG_PATH",
                "RAG_INDEX_CACHE_DIR",
                "BENCH_ALEMBIC",
                "APP_ENV",
                "REGISTRATION_ENABLED",
                "ALLOW_APP_RW_SCOPES",
                "ACCESS_TOKEN_EXPIRE_MINUTES",
                "RATE_LIMIT_MAX_REQUESTS",
                "RATE_LIMIT_WINDOW_SECONDS",
                "STRICT_BASE_CHANGE_ID",
                "BACKUP_SCHEDULER_ENABLED",
                "MCP_RECURRING_ENABLED",
                "EXCHANGE_RATE_PROXY_ENABLED",
                "SCHEDULER_TIMEZONE",
                "TZ",
                "CORS_ORIGINS",
                "PYTHONUNBUFFERED",
                "PYTHONDONTWRITEBYTECODE",
            ):
                cmd += ["-e", f"{key}={self.env[key]}"]
        cmd += [
            self.docker_image,
            "sh",
            "-c",
            f'if [ "$BENCH_ALEMBIC" = "1" ]; then alembic upgrade head || exit 1; fi; exec python -O -m uvicorn server:app --host 0.0.0.0 --port {self.port} --workers 1 --no-access-log',
        ]
        self.command = cmd
        self.cwd = str(common.REPO_ROOT)

    def _prepare_local_python_migrate(self) -> None:
        if self.impl != "python" or self.python_runtime != "local" or not self.startup_migrate:
            return
        res = subprocess.run(
            [str(self.python_exe), "-m", "alembic", "upgrade", "head"],
            cwd=str(UPSTREAM_DIR),
            env=self.env,
            capture_output=True,
            text=True,
            timeout=120,
            encoding="utf-8",
            errors="replace",
        )
        if res.returncode != 0:
            raise FatalRunError(f"alembic upgrade head failed: {res.stdout[-1000:]} {res.stderr[-2000:]}")

    def start(self, ready_timeout: float = 60.0) -> float:
        self._ensure_dirs()
        if self.impl == "go":
            self._local_go()
        elif self.python_runtime == "docker":
            self._docker_python()
        else:
            self._local_python()
        self._prepare_local_python_migrate()
        self.log_path.parent.mkdir(parents=True, exist_ok=True)
        self.log_fh = open(self.log_path, "wb")
        self.started_at = time.time()
        try:
            self.proc = subprocess.Popen(
                self.command,
                cwd=self.cwd,
                env=self.env,
                stdout=self.log_fh,
                stderr=subprocess.STDOUT,
                stdin=subprocess.DEVNULL,
            )
        except OSError as exc:
            self.log_fh.close()
            raise FatalRunError(f"failed to start {self.impl}: {exc}") from exc
        if not self.uses_docker:
            if self.server_cpus:
                chosen = self.server_cpus[: self.quota]
                self.affinity = common.set_process_affinity(self.proc.pid, chosen)
            else:
                self.affinity = {"applied": False, "cpus": [], "reason": "no server cpus configured"}
        else:
            self.affinity = {"applied": bool(self.server_cpus), "cpus": (self.server_cpus or [])[: self.quota], "reason": "docker cpuset/cpus"}
        deadline = time.time() + ready_timeout
        probe = HttpClient("127.0.0.1", self.port, timeout=5.0)
        last_err = None
        try:
            while time.time() < deadline:
                if not self.uses_docker and self.proc.poll() is not None:
                    raise FatalRunError(
                        f"{self.impl} exited during startup code={self.proc.returncode}: {self.log_tail()}"
                    )
                try:
                    resp = probe.request("GET", "/ready", {"Connection": "keep-alive"}, None)
                    if resp["status"] == 200:
                        self.startup_seconds = time.time() - self.started_at
                        return self.startup_seconds
                    last_err = f"status={resp['status']} body={resp['body'][:200]!r}"
                except Exception as exc:  # noqa: BLE001
                    last_err = str(exc)
                time.sleep(0.05)
            raise FatalRunError(f"{self.impl} not ready within {ready_timeout}s ({last_err}): {self.log_tail()}")
        finally:
            probe.close()

    def log_tail(self, limit: int = 2000) -> str:
        try:
            if self.log_fh is not None:
                self.log_fh.flush()
        except Exception:
            pass
        try:
            data = self.log_path.read_bytes()
            return data[-limit:].decode("utf-8", "replace")
        except OSError:
            return ""

    def stop(self) -> None:
        if self.uses_docker:
            if self.container_name:
                subprocess.run(["docker", "stop", "-t", "5", self.container_name], capture_output=True, timeout=20)
            if self.proc is not None:
                try:
                    self.proc.wait(timeout=15)
                except subprocess.TimeoutExpired:
                    self.proc.kill()
            self.proc = None
        else:
            if self.proc is not None:
                if self.proc.poll() is None:
                    self.proc.terminate()
                    try:
                        self.proc.wait(timeout=8)
                    except subprocess.TimeoutExpired:
                        self.proc.kill()
                        self.proc.wait(timeout=5)
                self.proc = None
        if self.log_fh is not None:
            try:
                self.log_fh.close()
            except Exception:
                pass
            self.log_fh = None


def checkpoint_and_inspect(db_path: Path, truncate: bool = True) -> dict:
    result = {"path": str(db_path), "exists": db_path.exists()}
    try:
        conn = sqlite3.connect(str(db_path), timeout=10)
        try:
            jm = conn.execute("PRAGMA journal_mode").fetchone()[0]
            if truncate:
                conn.execute("PRAGMA wal_checkpoint(TRUNCATE)").fetchall()
            integrity = [r[0] for r in conn.execute("PRAGMA integrity_check").fetchall()]
            result.update(
                {
                    "journal_mode": jm,
                    "integrity_check": integrity[0] if len(integrity) == 1 else integrity,
                    "integrity_ok": integrity == ["ok"],
                    "sqlite_library": sqlite3.sqlite_version,
                }
            )
        finally:
            conn.close()
    except Exception as exc:  # noqa: BLE001
        result["error"] = str(exc)
        result["integrity_ok"] = False
    files = {}
    for suffix in ("", "-wal", "-shm"):
        p = Path(str(db_path) + suffix)
        if p.exists():
            files[p.name] = p.stat().st_size
    result["files"] = files
    return result


def copy_template(template_db: Path, run_dir: Path) -> Path:
    if run_dir.exists():
        shutil.rmtree(run_dir, ignore_errors=True)
    run_dir.mkdir(parents=True, exist_ok=True)
    db_path = run_dir / "beecount.db"
    shutil.copy2(template_db, db_path)
    for d in ("attachments", "backups", "backup-staging", "restore", "rag-index", "tmp"):
        (run_dir / d).mkdir(exist_ok=True)
    return db_path


# ---------------------------------------------------------------------------
# 探测辅助
# ---------------------------------------------------------------------------


def probe_python_executable(exe: str) -> dict:
    code = (
        "import importlib.util,json,platform,sqlite3;"
        "mods=%r;"
        "res={m: (lambda: importlib.util.find_spec(m) is not None)() for m in mods};"
        "print(json.dumps({'version':platform.python_version(),'modules':res,'sqlite_version':sqlite3.sqlite_version}))"
    ) % (common.REQUIRED_PY_MODULES,)
    res = common.run_cmd([exe, "-c", code], timeout=20)
    if not res["ok"]:
        return {"error": res.get("stderr") or res.get("stdout")}
    try:
        data = json.loads(res["stdout"].strip().splitlines()[-1])
    except Exception as exc:  # noqa: BLE001
        return {"error": f"cannot parse python probe: {exc}: {res['stdout'][:300]}"}
    missing = [m for m, ok in data["modules"].items() if not ok]
    return {
        "version": data["version"],
        "modules": data["modules"],
        "missing_modules": missing,
        "local_upstream_ready": len(missing) == 0,
        "sqlite_version": data.get("sqlite_version"),
        "version_matches_manifest": data["version"].startswith("3.12."),
    }


def apply_python_exe_probe(probe: dict, python_exe: str, manifest: dict) -> None:
    data = probe_python_executable(python_exe)
    py = probe["python"]
    py["configured_executable"] = python_exe
    if "error" in data:
        py["local_upstream_ready"] = False
        py["missing_modules"] = ["<python probe failed>"]
        py["probe_error"] = data["error"]
        py["version_matches_manifest"] = False
        return
    py.update(data)
    lock_path = common.REPO_ROOT / manifest["resources"]["python_requirements_lock"]
    py["requirements_lock"] = {
        "path": str(lock_path),
        "present": lock_path.is_file(),
        "sha256": common.file_sha256(lock_path) if lock_path.is_file() else None,
    }


def relevant_blockers(probe: dict, manifest: dict, side: str, profile: dict, python_runtime: str) -> tuple[list[dict], list[dict]]:
    """返回 (blocking, warnings)。gate profile 要求 manifest 的全部前置条件；非 gate profile 只硬阻塞运行必需项。"""
    all_blockers = common.compute_blockers(probe, manifest, python_runtime=python_runtime)
    blocking: list[dict] = []
    warnings: list[dict] = []
    hard_for_go = {"BLOCKED_MISSING_GO"}
    hard_for_py = {
        "BLOCKED_PYTHON_DEPS",
        "BLOCKED_MISSING_PYTHON_LOCK",
        "BLOCKED_DOCKER_DAEMON",
        "BLOCKED_NO_DOCKER_CLIENT",
        "BLOCKED_DOCKER_IMAGE",
        "BLOCKED_UNKNOWN_PYTHON_RUNTIME",
    }
    for b in all_blockers:
        code = b["code"]
        if side == "go":
            if code in hard_for_go:
                blocking.append(b)
            else:
                warnings.append(b)
        elif side == "python":
            if code in hard_for_py or (profile.get("gate_eligible") and code not in {"BLOCKED_MISSING_GO"}):
                if code == "BLOCKED_PYTHON_VERSION" and not profile.get("gate_eligible"):
                    warnings.append(b)
                else:
                    blocking.append(b)
            else:
                warnings.append(b)
        else:
            if profile.get("gate_eligible"):
                blocking.append(b)
            elif code in hard_for_go or code in hard_for_py:
                if code == "BLOCKED_PYTHON_VERSION":
                    warnings.append(b)
                else:
                    blocking.append(b)
            else:
                warnings.append(b)
    if profile.get("gate_eligible") and side != "both":
        blocking.append({"code": "BLOCKED_GATE_REQUIRES_BOTH_SIDES", "detail": "gate profile requires --side both"})
    return blocking, warnings


# ---------------------------------------------------------------------------
# Runner
# ---------------------------------------------------------------------------


def plan_points(profile: dict) -> list[dict]:
    quotas = [int(q) for q in profile["quota_grid_vcpu"]]
    concs = [int(c) for c in profile["concurrency_grid"]]
    lp = profile["latency_point"]
    lp_q, lp_c = int(lp["quota_vcpu"]), int(lp["concurrency"])
    points = []
    seen = set()
    for q in quotas:
        for c in concs:
            seen.add((q, c))
            mode = "latency" if (q == lp_q and c == lp_c) else "saturation"
            order = profile["latency_order"] if mode == "latency" else profile["saturation_order"]
            points.append({"quota": q, "concurrency": c, "mode": mode, "order": list(order)})
    if (lp_q, lp_c) not in seen:
        points.append({"quota": lp_q, "concurrency": lp_c, "mode": "latency", "order": list(profile["latency_order"])})
    return points


def now_iso() -> str:
    return datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


class BenchmarkRunner:
    def __init__(self, args, manifest: dict, probe: dict, out_dir: Path, go_bin: str | None):
        self.args = args
        self.manifest = manifest
        self.probe = probe
        self.out_dir = out_dir
        self.go_bin = go_bin
        self.profile_name = args.profile
        self.profile = manifest["profiles"][args.profile]
        self.side = args.side
        self.impls = ["python", "go"] if args.side == "both" else [args.side]
        self.scales = [int(s) for s in self.profile["scales"]]
        self.classes = [c for c in manifest["gate"]["classes"] if not args.only_class or c in args.only_class]
        self.server_cpus = parse_cpu_list(args.server_cpus)
        self.client_cpus = parse_cpu_list(args.client_cpus)
        self.warmup = int(self.profile["warmup_requests"])
        self.measure = int(self.profile["measure_requests"])
        self.total_requests = self.warmup + self.measure
        self.raw_path = out_dir / "bench_raw.jsonl"
        self.log_path = out_dir / "run.log"
        self.log_fh = open(self.log_path, "w", encoding="utf-8")
        self.records: list[dict] = []
        self.equiv: dict = {}
        self.equiv_records: list[dict] = []
        self.seed_metas: dict = {}
        self.expected_states: dict = {}
        self.warnings: list[dict] = []
        self.fatal_error: str | None = None
        self.client_affinity: dict = {"applied": False, "cpus": self.client_cpus or [], "reason": "not configured"}
        self.started_at = now_iso()
        self.t_start = time.time()
        self.raw_fh = open(self.raw_path, "w", encoding="utf-8")

    def log(self, msg: str) -> None:
        line = f"[{now_iso()}] {msg}"
        print(line, flush=True)
        self.log_fh.write(line + "\n")
        self.log_fh.flush()

    def raw_write(self, obj: dict) -> None:
        self.raw_fh.write(json.dumps(obj, ensure_ascii=False) + "\n")
        self.raw_fh.flush()

    def close(self) -> None:
        try:
            self.raw_fh.close()
        finally:
            self.log_fh.close()

    def _logical_cpus_ok(self) -> tuple[bool, str]:
        if self.server_cpus is None or self.client_cpus is None:
            if self.profile.get("gate_eligible"):
                return False, "--server-cpus and --client-cpus are required for gate profile"
            return True, ""
        if set(self.server_cpus) & set(self.client_cpus):
            return False, "server and client cpu sets must be disjoint"
        if len(self.server_cpus) < max(int(q) for q in self.profile["quota_grid_vcpu"]):
            return False, "server cpu set smaller than max quota grid vcpu"
        return True, ""

    def start_service(self, impl: str, run_dir: Path, db_path: Path, port: int, quota: int, startup_migrate: bool, log_path: Path) -> ServiceInstance:
        svc = ServiceInstance(
            impl=impl,
            run_dir=run_dir,
            db_path=db_path,
            port=port,
            quota=quota,
            server_cpus=self.server_cpus,
            manifest=self.manifest,
            python_runtime=self.args.python_runtime,
            python_exe=self.args.python_exe or sys.executable,
            go_bin=self.go_bin or "",
            docker_image=self.args.docker_image,
            startup_migrate=startup_migrate,
            log_path=log_path,
        )
        return svc

    # ---- seed template -----------------------------------------------------

    def seed_template(self, impl: str, scale: int) -> dict:
        seed_root = self.out_dir / "seeded" / impl / f"s{scale}"
        if seed_root.exists():
            shutil.rmtree(seed_root, ignore_errors=True)
        seed_root.mkdir(parents=True, exist_ok=True)
        template_dir = seed_root / "template"
        template_dir.mkdir(parents=True, exist_ok=True)
        work_dir = seed_root / "seed_work"
        work_dir.mkdir(parents=True, exist_ok=True)
        db_path = work_dir / "beecount.db"
        port = free_port()
        quota = max(int(q) for q in self.profile["quota_grid_vcpu"])
        svc = self.start_service(impl, work_dir, db_path, port, quota, True, work_dir / "service.log")
        self.log(f"seed[{impl} s{scale}]: starting service on 127.0.0.1:{port}")
        try:
            svc.start(ready_timeout=self.args.startup_timeout)
        except FatalRunError:
            self.log(f"seed[{impl} s{scale}] startup failed: {svc.log_tail()}")
            raise
        client = HttpClient("127.0.0.1", port, timeout=self.args.request_timeout)

        def http_fn(method, path, headers, body):
            return request_with_retry(client, method, path, headers, body)

        try:
            meta = seed.seed_service(http_fn, self.manifest, scale, log=self.log)
        finally:
            client.close()
            svc.stop()
        info = checkpoint_and_inspect(db_path, truncate=True)
        if not info.get("integrity_ok"):
            raise FatalRunError(f"seed template integrity_check failed: {info}")
        template_db = template_dir / "beecount.db"
        shutil.copy2(db_path, template_db)
        template_sha = common.file_sha256(template_db)
        seed_meta = {
            "impl": impl,
            "scale": scale,
            "seed": meta["seed"],
            "owner": meta["owner"],
            "shared": meta["shared"],
            "ledger_id": meta["ledger_id"],
            "verified": meta["verified"],
            "plan": meta["plan"],
            "template_db": str(template_db),
            "template_sha256": template_sha,
            "db_pragma_and_integrity": info,
            "seed_wall_seconds": meta["seed_wall_seconds"],
            "push_tx_seconds": meta["push_tx_seconds"],
            "startup_seconds": svc.startup_seconds,
            "service_command": svc.command,
        }
        (template_dir / "seed_meta.json").write_text(json.dumps(seed_meta, ensure_ascii=False, indent=2), encoding="utf-8")
        self.seed_metas[(impl, scale)] = seed_meta
        self.raw_write({"record_type": "seed", "impl": impl, "scale": scale, **{k: seed_meta[k] for k in (
            "seed", "ledger_id", "verified", "plan", "template_sha256", "db_pragma_and_integrity", "seed_wall_seconds", "push_tx_seconds", "startup_seconds"
        )}})
        self.log(
            f"seed[{impl} s{scale}] OK template_sha256={template_sha[:16]}… verified_csv={meta['verified']['csv_sha256'][:16]}… "
            f"full={meta['verified']['full_digest'][:16]}…"
        )
        if not self.args.keep_run_dirs:
            shutil.rmtree(work_dir, ignore_errors=True)
        return seed_meta

    # ---- equivalence phase -------------------------------------------------

    def run_equivalence(self, impl: str, scale: int, cls: str) -> dict:
        meta = self.seed_metas[(impl, scale)]
        owner = meta["owner"]
        template_db = Path(meta["template_db"])
        eq_root = self.out_dir / "equivalence" / impl / f"s{scale}" / cls
        run_dir = eq_root / "work"
        db_path = copy_template(template_db, run_dir)
        port = free_port()
        quota = int(self.profile["latency_point"]["quota_vcpu"])
        svc = self.start_service(impl, run_dir, db_path, port, quota, False, eq_root / "service.log")
        svc.start(ready_timeout=self.args.startup_timeout)
        client = HttpClient("127.0.0.1", port, timeout=self.args.request_timeout)
        try:
            headers = request_headers(owner, self.manifest, False)
            state_before = workloads.state_fingerprint(
                lambda m, p, h, b: request_with_retry(client, m, p, h, b),
                self.manifest,
                headers,
                scale,
                owner["user_id"],
            )
            reqs = workloads.build_requests(cls, self.total_requests, scale, self.manifest, owner["device_id"])
            digests = []
            request_latencies = []
            for req in reqs:
                hdrs = request_headers(owner, self.manifest, req["body"] is not None)
                t0 = time.perf_counter()
                resp = request_with_retry(client, req["method"], req["path"], hdrs, req["body"])
                request_latencies.append(time.perf_counter() - t0)
                ok, detail, _ = workloads.quick_validate(cls, resp["status"], resp["headers"], resp["body"], req)
                if not ok:
                    raise FatalRunError(
                        f"equivalence[{impl} s{scale} {cls}] seq={req['seq']} {req['method']} {req['path']} invalid: {detail}"
                    )
                digests.append(workloads.equivalence_digest(cls, resp["status"], resp["headers"], resp["body"], owner["user_id"], req))
            state_after = workloads.state_fingerprint(
                lambda m, p, h, b: request_with_retry(client, m, p, h, b),
                self.manifest,
                headers,
                scale,
                owner["user_id"],
            )
        finally:
            client.close()
            svc.stop()
        result = {
            "record_type": "equivalence",
            "impl": impl,
            "scale": scale,
            "class": cls,
            "requests": len(digests),
            "request_digests": digests,
            "state_before": {k: state_before[k] for k in ("combined", "full_digest", "stats_digest", "full_items")},
            "state_after": {k: state_after[k] for k in ("combined", "full_digest", "stats_digest", "full_items")},
            "state_unchanged": state_before["combined"] == state_after["combined"],
            "startup_seconds": svc.startup_seconds,
            "latencies_sample": request_latencies,
        }
        self.equiv[(impl, scale, cls)] = result
        self.expected_states[(impl, scale, cls)] = state_after["combined"]
        self.equiv_records.append(result)
        self.raw_write({k: v for k, v in result.items() if k != "latencies_sample"})
        self.log(
            f"equiv[{impl} s{scale} {cls}] reqs={len(digests)} state_unchanged={result['state_unchanged']} "
            f"state_after={state_after['combined'][:16]}…"
        )
        if not self.args.keep_run_dirs:
            shutil.rmtree(eq_root, ignore_errors=True)
        return result

    def compare_equivalence(self, cls: str, scale: int) -> dict:
        """有两侧时逐请求摘要 + 状态指纹比较；仅单侧时标记 baseline_only_missing_python_reference。"""
        available = [impl for impl in ("python", "go") if (impl, scale, cls) in self.equiv]
        if len(available) < 2:
            result = {
                "class": cls,
                "scale": scale,
                "status": "baseline_only_missing_python_reference" if available else "missing",
                "compared_impls": available,
                "passed": False,
            }
            return result
        py = self.equiv[("python", scale, cls)]
        go = self.equiv[("go", scale, cls)]
        mismatches = []
        if len(py["request_digests"]) != len(go["request_digests"]):
            mismatches.append(f"request count python={len(py['request_digests'])} go={len(go['request_digests'])}")
        for i, (a, b) in enumerate(zip(py["request_digests"], go["request_digests"])):
            if a != b:
                mismatches.append(f"request[{i}] digest differs: python={a} go={b}")
                if len(mismatches) >= 5:
                    break
        if py["state_before"]["combined"] != go["state_before"]["combined"]:
            mismatches.append("seeded template state differs between implementations")
        if py["state_after"]["combined"] != go["state_after"]["combined"]:
            mismatches.append(
                f"post-state differs: python={py['state_after']['combined']} go={go['state_after']['combined']}"
            )
        # 只读类状态不得变化
        is_mutable = next(w["mutable"] for w in self.manifest["workloads"] if w["id"] == cls)
        if not is_mutable:
            for impl in ("python", "go"):
                if not self.equiv[(impl, scale, cls)]["state_unchanged"]:
                    mismatches.append(f"read-only class mutated state for {impl}")
        return {
            "class": cls,
            "scale": scale,
            "status": "passed" if not mismatches else "failed",
            "passed": not mismatches,
            "compared_impls": ["python", "go"],
            "mismatches": mismatches,
            "requests_compared": len(go["request_digests"]),
        }

    # ---- timed run ---------------------------------------------------------

    def _run_requests(self, requests: list[dict], concurrency: int, port: int, owner: dict, cls: str) -> dict:
        results = []
        lock = threading.Lock()
        counter = {"i": 0}
        errors = []
        error_lock = threading.Lock()

        def worker():
            client = HttpClient("127.0.0.1", port, timeout=self.args.request_timeout)
            try:
                while True:
                    with lock:
                        idx = counter["i"]
                        if idx >= len(requests):
                            return
                        counter["i"] = idx + 1
                    req = requests[idx]
                    headers = request_headers(owner, self.manifest, req["body"] is not None)
                    t0 = time.perf_counter()
                    try:
                        resp = client.request(req["method"], req["path"], headers, req["body"])
                    except Exception as exc:  # noqa: BLE001
                        t1 = time.perf_counter()
                        with error_lock:
                            errors.append(
                                {"seq": req["seq"], "error": str(exc)[:300], "method": req["method"], "path": req["path"]}
                            )
                        results.append({"seq": req["seq"], "start": t0, "end": t1, "ok": False, "latency": t1 - t0})
                        continue
                    t1 = time.perf_counter()
                    ok, detail, _ = workloads.quick_validate(cls, resp["status"], resp["headers"], resp["body"], req)
                    if not ok:
                        with error_lock:
                            errors.append(
                                {"seq": req["seq"], "error": detail[:300], "method": req["method"], "path": req["path"]}
                            )
                    results.append({"seq": req["seq"], "start": t0, "end": t1, "ok": bool(ok), "latency": t1 - t0})
            finally:
                client.close()

        phase_start = time.perf_counter()
        if concurrency <= 1:
            worker()
        else:
            threads = [threading.Thread(target=worker, daemon=True) for _ in range(concurrency)]
            for t in threads:
                t.start()
            for t in threads:
                t.join()
        phase_end = time.perf_counter()
        oks = [r for r in results if r["ok"]]
        starts = [r["start"] for r in results]
        ends = [r["end"] for r in results]
        wall = (max(ends) - min(starts)) if results else (phase_end - phase_start)
        latencies = [r["latency"] for r in results if r["ok"]]
        return {
            "latencies": latencies,
            "all_latencies": [r["latency"] for r in results],
            "success": len(oks),
            "total": len(results),
            "errors": len(errors),
            "error_samples": errors[:5],
            "wall_seconds": wall,
            "throughput_rps": (len(oks) / wall) if wall > 0 and oks else 0.0,
            "phase_wall_seconds": phase_end - phase_start,
            "first_start": min(starts) if starts else None,
            "last_end": max(ends) if ends else None,
        }

    def execute_run(self, impl: str, scale: int, cls: str, point: dict, run_idx: int) -> dict:
        meta = self.seed_metas[(impl, scale)]
        owner = meta["owner"]
        template_db = Path(meta["template_db"])
        tag = f"{point['mode']}_q{point['quota']}_c{point['concurrency']}_r{run_idx}"
        run_dir = self.out_dir / "runs" / impl / f"s{scale}" / cls / tag
        db_path = copy_template(template_db, run_dir)
        port = free_port()
        quota = int(point["quota"])
        log_path = run_dir / "service.log"
        svc = self.start_service(impl, run_dir, db_path, port, quota, False, log_path)
        run_id = f"{impl}-s{scale}-{cls}-{tag}"
        rec = {
            "record_type": "run",
            "run_id": run_id,
            "impl": impl,
            "class": cls,
            "scale": scale,
            "profile": self.profile_name,
            "mode": point["mode"],
            "quota_vcpu": quota,
            "concurrency": int(point["concurrency"]),
            "run_index": run_idx,
            "warmup_requests": self.warmup,
            "measure_requests": self.measure,
            "valid": False,
            "error_count": 0,
            "invalid_reasons": [],
        }
        try:
            svc.start(ready_timeout=self.args.startup_timeout)
            rec["startup_seconds"] = svc.startup_seconds
            rec["affinity"] = svc.affinity
            if self.profile.get("gate_eligible") and not svc.affinity.get("applied"):
                raise FatalRunError(f"server affinity was not applied for gate run: {svc.affinity}")
            client = HttpClient("127.0.0.1", port, timeout=self.args.request_timeout)
            headers = request_headers(owner, self.manifest, False)
            reqs = workloads.build_requests(cls, self.total_requests, scale, self.manifest, owner["device_id"])
            warmup_reqs = reqs[: self.warmup]
            measured_reqs = reqs[self.warmup :]
            # warmup（不计入样本）
            if warmup_reqs:
                w = self._run_requests(warmup_reqs, int(point["concurrency"]), port, owner, cls)
                rec["warmup_errors"] = w["errors"]
                rec["warmup_success"] = w["success"]
                if w["errors"] or w["success"] == 0:
                    rec["invalid_reasons"].append(f"warmup failed: errors={w['errors']} samples={w['error_samples']}")
                    raise FatalRunError(
                        f"run {run_id} warmup failed errors={w['errors']} samples={w['error_samples']} log={svc.log_tail(1200)}"
                    )
            sampler = common.ResourceSampler(svc.proc.pid if svc.proc is not None and not svc.uses_docker else None)
            sampler.start()
            before = sampler.snapshot()
            m = self._run_requests(measured_reqs, int(point["concurrency"]), port, owner, cls)
            after = sampler.snapshot()
            sampler.stop()
            cpu_delta = None
            if before.get("cpu_seconds") is not None and after.get("cpu_seconds") is not None:
                cpu_delta = after["cpu_seconds"] - before["cpu_seconds"]
            rec.update(
                {
                    "latencies": m["latencies"],
                    "latency_count": len(m["latencies"]),
                    "throughput_rps": m["throughput_rps"],
                    "error_count": m["errors"],
                    "error_samples": m["error_samples"],
                    "measure_wall_seconds": m["wall_seconds"],
                    "phase_wall_seconds": m["phase_wall_seconds"],
                    "first_start": m["first_start"],
                    "last_end": m["last_end"],
                    "resources": {
                        "cpu_seconds_measured": cpu_delta,
                        "cpu_utilization": (cpu_delta / m["wall_seconds"]) if cpu_delta is not None and m["wall_seconds"] > 0 else None,
                        "rss_peak_bytes": sampler.rss_peak_bytes or None,
                        "rss_last_bytes": sampler.rss_last_bytes,
                        "sampler": "local_pid" if sampler.pid else "unavailable_docker",
                    },
                }
            )
            # SQLite 文件尺寸（服务仍在运行时）
            rec["sqlite_files_running"] = {
                Path(str(db_path) + suffix).name: Path(str(db_path) + suffix).stat().st_size
                for suffix in ("", "-wal", "-shm")
                if Path(str(db_path) + suffix).exists()
            }
            # post-run 状态指纹
            try:
                fp = workloads.state_fingerprint(
                    lambda meth, p, h, b: request_with_retry(client, meth, p, h, b),
                    self.manifest,
                    headers,
                    scale,
                    owner["user_id"],
                )
                rec["state_fingerprint"] = {k: fp[k] for k in ("combined", "full_digest", "stats_digest", "full_items")}
                expected = self.expected_states.get((impl, scale, cls))
                state_ok = expected is not None and fp["combined"] == expected
                rec["state_ok"] = state_ok
                if not state_ok:
                    rec["invalid_reasons"].append("post-run state fingerprint mismatch")
            except Exception as exc:  # noqa: BLE001
                rec["state_ok"] = False
                rec["invalid_reasons"].append(f"state fingerprint failed: {exc}")
            rec["valid"] = (
                rec["error_count"] == 0
                and len(rec.get("latencies") or []) == self.measure
                and rec.get("state_ok") is True
            )
            if not rec["valid"] and not rec["invalid_reasons"]:
                rec["invalid_reasons"].append("incomplete latency samples or errors")
            if not rec.get("latencies") or rec["error_count"] >= self.measure:
                raise FatalRunError(
                    f"run {run_id} all measured requests failed errors={rec['error_count']} samples={rec['error_samples']} log={svc.log_tail(1200)}"
                )
            client.close()
        except Exception:
            rec["valid"] = False
            if not rec["invalid_reasons"]:
                rec["invalid_reasons"].append("fatal run error")
            rec["service_log_tail"] = svc.log_tail(1500)
            self._keep_failed_dir = True
            raise
        finally:
            svc.stop()
            if not self.args.keep_run_dirs:
                if rec.get("valid") or not rec.get("invalid_reasons"):
                    shutil.rmtree(run_dir, ignore_errors=True)
                else:
                    # 失败运行保留日志与 DB 供诊断
                    self.log(f"run {run_id} invalid -> kept {run_dir}")
        if svc.startup_seconds is not None:
            rec["startup_seconds"] = svc.startup_seconds
        rec["service_affinity"] = svc.affinity
        return rec

    # ---- orchestration -----------------------------------------------------

    def execute(self) -> dict:
        ok, detail = self._logical_cpus_ok()
        if not ok:
            raise BlockedRunError([{"code": "BLOCKED_CPU_AFFINITY_CONFIG", "detail": detail}], self.probe)
        if self.client_cpus:
            self.client_affinity = common.set_process_affinity(os.getpid(), self.client_cpus)
            self.log(f"client affinity: {self.client_affinity}")
            if self.profile.get("gate_eligible") and not self.client_affinity.get("applied"):
                raise BlockedRunError(
                    [{"code": "BLOCKED_CLIENT_AFFINITY", "detail": str(self.client_affinity)}], self.probe
                )
        self.raw_write(
            {
                "record_type": "meta",
                "manifest_sha256": common.file_sha256(common.MANIFEST_PATH),
                "profile": self.profile_name,
                "profile_gate_eligible": bool(self.profile.get("gate_eligible")),
                "side": self.side,
                "scales": self.scales,
                "classes": self.classes,
                "started_at": self.started_at,
                "command": sys.argv,
                "environment": {
                    "go": self.probe["go"],
                    "python": {k: self.probe["python"][k] for k in ("version", "executable", "missing_modules", "local_upstream_ready")},
                    "docker": self.probe["docker"],
                    "machine": self.probe["machine"],
                    "upstream": self.probe["upstream"],
                    "repo": self.probe["repo"],
                },
            }
        )
        # 1) seed templates
        for scale in self.scales:
            for impl in self.impls:
                self.seed_template(impl, scale)
        # 2) equivalence phase
        eq_summary = []
        for scale in self.scales:
            for cls in self.classes:
                for impl in self.impls:
                    self.run_equivalence(impl, scale, cls)
                cmp_res = self.compare_equivalence(cls, scale)
                eq_summary.append(cmp_res)
                self.log(f"equiv compare s{scale} {cls}: status={cmp_res['status']} mismatches={cmp_res.get('mismatches')}")
                if len(self.impls) == 2 and not cmp_res["passed"]:
                    raise FatalRunError(
                        f"equivalence failed for class={cls} scale={scale}: {cmp_res.get('mismatches')}"
                    )
        self.equiv_summary = eq_summary
        self.raw_write({"record_type": "equivalence_summary", "items": eq_summary})
        # 3) timed runs
        points = plan_points(self.profile)
        total_run_records = 0
        for scale in self.scales:
            for cls in self.classes:
                for point in points:
                    order = [s for s in point["order"] if s in self.impls]
                    for run_idx, impl in enumerate(order):
                        self.log(
                            f"run[{impl} s{scale} {cls}] {point['mode']} quota={point['quota']} conc={point['concurrency']} "
                            f"run={run_idx}/{len(order) - 1}"
                        )
                        rec = self.execute_run(impl, scale, cls, point, run_idx)
                        self.records.append(rec)
                        self.raw_write(rec)
                        total_run_records += 1
                        if not rec["valid"] and not self.profile.get("gate_eligible") and self.args.fail_fast:
                            # 非 gate 基线/联动自检：首个无效 run 立即早退，避免长时间空跑
                            if rec["error_count"] > 0 or not rec.get("state_ok", False):
                                # 继续完成同点另一侧？对基线无意义：早退
                                pass
        self._write_scoring_and_reports()
        return self.report

    # ---- scoring & reports -------------------------------------------------

    def _expected_run_count(self, impl: str) -> int:
        total = 0
        for point in plan_points(self.profile):
            total += sum(1 for s in point["order"] if s == impl)
        return total

    def _summaries(self) -> dict:
        summaries = {}
        for scale in self.scales:
            for cls in self.classes:
                for impl in self.impls:
                    runs = [
                        r
                        for r in self.records
                        if r["class"] == cls and r["scale"] == scale and r["impl"] == impl
                    ]
                    valid = [r for r in runs if r.get("valid")]
                    summaries[f"{scale}|{cls}|{impl}"] = {
                        "class": cls,
                        "scale": scale,
                        "impl": impl,
                        "total_runs": len(runs),
                        "valid_runs": len(valid),
                        "expected_runs": self._expected_run_count(impl),
                        "error_count": sum(int(r.get("error_count") or 0) for r in runs),
                        "invalid_runs": [
                            {"run_id": r["run_id"], "reasons": r.get("invalid_reasons")}
                            for r in runs
                            if not r.get("valid")
                        ],
                    }
        return summaries

    def _write_scoring_and_reports(self) -> None:
        manifest = self.manifest
        profile = self.profile
        gate_eligible = bool(profile.get("gate_eligible"))
        eq_failed = any(e.get("status") == "failed" for e in getattr(self, "equiv_summary", []))
        eq_all_passed = bool(getattr(self, "equiv_summary", [])) and all(
            e.get("status") == "passed" for e in getattr(self, "equiv_summary", [])
        )
        summaries = self._summaries()
        complete_valid = True
        truthy_reasons = []
        for key, s in summaries.items():
            if s["valid_runs"] != s["expected_runs"] or s["valid_runs"] == 0:
                complete_valid = False
                truthy_reasons.append(f"{key}: valid {s['valid_runs']}/{s['expected_runs']}")
        lp = profile["latency_point"]
        quotas = [int(q) for q in profile["quota_grid_vcpu"]]
        scores = {}
        informational = {}
        both = len(self.impls) == 2
        if both:
            for cls in self.classes:
                runs_by_scale = {
                    scale: [r for r in self.records if r["class"] == cls and r["scale"] == scale]
                    for scale in self.scales
                }
                per_scale = {}
                for scale, runs in runs_by_scale.items():
                    sc = common.score_class_scale(runs, lp, quotas)
                    per_scale[str(scale)] = sc
                class_scores = [per_scale[str(s)]["score"] for s in self.scales]
                class_score = min(class_scores) if all(v is not None for v in class_scores) else None
                ci = common.bootstrap_class_ci(
                    runs_by_scale, lp, quotas, int(profile["bootstrap_samples"]), int(profile["bootstrap_seed"]) + common.CLASSES.index(cls)
                )
                entry = {
                    "class": cls,
                    "score": class_score,
                    "per_scale": per_scale,
                    "ci95": ci.get("ci95"),
                    "ci_detail": ci,
                }
                if gate_eligible:
                    scores[cls] = entry
                    if class_score is not None:
                        pass
                else:
                    informational[cls] = entry
        # 阈值结论（仅 gate profile 且两侧、完整、等价性通过可宣称）
        class_scores_for_gate = {c: (scores[c]["score"] if isinstance(scores[c], dict) else None) for c in manifest["gate"]["classes"]} if gate_eligible else {c: None for c in manifest["gate"]["classes"]}
        gate_result = common.compute_gate(class_scores_for_gate, manifest)
        # baseline / non-gate 的单侧指标摘要（Go-only 也可展示）
        baseline_metrics = {}
        for key, s in summaries.items():
            cls, scale, impl = s["class"], s["scale"], s["impl"]
            runs = [r for r in self.records if r["class"] == cls and r["scale"] == scale and r["impl"] == impl and r.get("valid")]
            sc = common.score_class_scale(
                [r for r in self.records if r["class"] == cls and r["scale"] == scale and r["impl"] == impl],
                lp,
                quotas,
            ) if runs else None
            points_table = []
            for p in plan_points(profile):
                pruns = [r for r in runs if int(r["quota_vcpu"]) == p["quota"] and int(r["concurrency"]) == p["concurrency"]]
                tps = [r["throughput_rps"] for r in pruns if r.get("throughput_rps")]
                all_lat = [x for r in pruns for x in (r.get("latencies") or [])]
                points_table.append(
                    {
                        "mode": p["mode"],
                        "quota_vcpu": p["quota"],
                        "concurrency": p["concurrency"],
                        "runs": len(pruns),
                        "throughput_rps_median": common.percentile_nearest_rank(tps, 50) if tps else None,
                        "latency_ms": (dict(common.summarize_latencies(all_lat), **{k: (v * 1000.0 if isinstance(v, float) else v) for k, v in common.summarize_latencies(all_lat).items() if k in ("min","max","mean","p50","p95","p99")})),
                        "cpu_utilization_median": common.percentile_nearest_rank([r["resources"]["cpu_utilization"] for r in pruns if (r.get("resources") or {}).get("cpu_utilization") is not None], 50) if any((r.get("resources") or {}).get("cpu_utilization") is not None for r in pruns) else None,
                        "rss_peak_max_bytes": max([(r.get("resources") or {}).get("rss_peak_bytes") or 0 for r in pruns], default=0) or None,
                    }
                )
            baseline_metrics[key] = {"class": cls, "scale": scale, "impl": impl, "summary": sc, "points": points_table}

        status = "completed_non_gate"
        exit_code = EXIT_OK
        gate_claim_allowed = False
        if self.fatal_error:
            status = "invalid"
            exit_code = EXIT_FAIL
        elif gate_eligible:
            if eq_failed:
                status = "equivalence_failed"
                exit_code = EXIT_FAIL
            elif not complete_valid or not eq_all_passed:
                status = "incomplete_or_invalid"
                exit_code = EXIT_FAIL
                gate_result["reason"] = "; ".join(truthy_reasons[:3]) or (gate_result.get("reason") or "equivalence not passed")
            elif gate_result.get("passed"):
                status = "measured_gate_passed"
                exit_code = EXIT_OK
                gate_claim_allowed = True
            else:
                status = "measured_gate_failed"
                exit_code = EXIT_FAIL
                gate_claim_allowed = False
        else:
            # 非 gate profile
            if not complete_valid:
                status = "invalid"
                exit_code = EXIT_FAIL
            elif len(self.impls) == 1:
                status = "baseline_measured_no_gate_claim" if self.impls[0] == "go" else "single_side_measured_no_gate_claim"
                exit_code = EXIT_OK
            else:
                if eq_all_passed:
                    status = "smoke_measured_non_gate"
                    exit_code = EXIT_OK
                else:
                    status = "invalid"
                    exit_code = EXIT_FAIL

        finished_at = now_iso()
        report = {
            "schema_version": "bench-report-v1",
            "status": status,
            "gate_claim_allowed": gate_claim_allowed,
            "gate_claim_note": "只有 gate profile、双侧完整实跑、等价性通过且总指数≥100x/每类≥25x（相对性能目标）才能宣称达标；单边基线/小数据集 smoke 不构成达标证据",
            "profile": self.profile_name,
            "profile_gate_eligible": gate_eligible,
            "side": self.side,
            "scales": self.scales,
            "classes": self.classes,
            "manifest_sha256": common.file_sha256(common.MANIFEST_PATH),
            "command": sys.argv,
            "started_at": self.started_at,
            "finished_at": finished_at,
            "duration_seconds": round(time.time() - self.t_start, 3),
            "environment": self.probe,
            "warnings": self.warnings,
            "client_affinity": self.client_affinity,
            "equivalence": {
                "summary": list(getattr(self, "equiv_summary", [])),
                "all_passed": eq_all_passed,
                "records": [
                    {k: v for k, v in rec.items() if k not in ("latencies_sample",)}
                    for rec in self.equiv_records
                ],
            },
            "seed_meta": {
                f"{impl}|s{scale}": {k: v for k, v in meta.items() if k != "owner"}
                for (impl, scale), meta in self.seed_metas.items()
            },
            "run_summaries": summaries,
            "baseline_metrics": baseline_metrics,
            "scores": scores,
            "informational_scores": informational,
            "gate": gate_result,
            "gate_eligible": gate_eligible,
            "invalid_runs": [
                {"run_id": r["run_id"], "reasons": r.get("invalid_reasons")} for r in self.records if not r.get("valid")
            ],
            "fatal_error": self.fatal_error,
            "artifacts": {
                "raw_jsonl": str(self.raw_path),
                "raw_jsonl_sha256": common.file_sha256(self.raw_path) if self.raw_path.exists() else None,
                "report_json": str(self.out_dir / "report.json"),
                "report_md": str(self.out_dir / "report.md"),
                "log": str(self.log_path),
            },
            "profile_config": profile,
            "resources_config": manifest["resources"],
            "statistics_method": manifest["statistics"],
            "exclusions": manifest["exclusions"],
        }
        self.report = report
        self.exit_code = exit_code
        self.raw_write(
            {
                "record_type": "summary",
                "status": status,
                "exit_code": exit_code,
                "gate_claim_allowed": gate_claim_allowed,
                "gate": gate_result,
                "scores": scores,
            }
        )
        report["artifacts"]["raw_jsonl_sha256"] = common.file_sha256(self.raw_path) if self.raw_path.exists() else None
        write_reports(self.out_dir, report)
        self.log(f"finished status={status} exit_code={exit_code} gate_claim_allowed={gate_claim_allowed}")


# ---------------------------------------------------------------------------
# 报告输出
# ---------------------------------------------------------------------------


def _fmt(v, digits=3):
    if v is None:
        return "—"
    if isinstance(v, bool):
        return "true" if v else "false"
    if isinstance(v, float):
        return f"{v:.{digits}f}"
    if isinstance(v, int):
        return str(v)
    return str(v)


def render_markdown(report: dict) -> str:
    lines = []
    lines.append(f"# Benchmark 报告（profile: {report['profile']}）")
    lines.append("")
    lines.append(f"- 状态：**{report['status']}**")
    lines.append(f"- 可宣称 100x 相对性能目标达标（gate_claim_allowed）：**{str(report['gate_claim_allowed']).lower()}**")
    lines.append(f"- 说明：{report['gate_claim_note']}")
    lines.append(f"- profile gate_eligible：{str(report.get('profile_gate_eligible', False)).lower()}；side：{report.get('side')}；scales：{report.get('scales')}；classes：{report.get('classes')}")
    lines.append(f"- manifest sha256：`{report.get('manifest_sha256')}`")
    lines.append(f"- 时间：{report.get('started_at')} → {report.get('finished_at')}（{report.get('duration_seconds', 0)}s）")
    lines.append(f"- 命令：`{' '.join(report.get('command') or [])}`")
    lines.append("")
    if report.get("fatal_error"):
        lines.append(f"> **运行失败/中止**：{report['fatal_error']}")
        lines.append("")
    env = report.get("environment") or {}
    lines.append("## 环境")
    lines.append("")
    machine = env.get("machine") or {}
    lines.append(f"- 机器：{machine.get('system')} {machine.get('release')} / {machine.get('machine')} / CPU: {machine.get('cpu_model')} / logical CPUs: {machine.get('cpu_count_logical')} / mem: {machine.get('memory_total_bytes')}")
    lines.append(f"- Python：{env.get('python', {}).get('version')}（missing={env.get('python', {}).get('missing_modules')}；lock={env.get('python', {}).get('requirements_lock')}）")
    lines.append(f"- Go：{(env.get('go') or {}).get('version_output')}；Docker daemon：{(env.get('docker') or {}).get('daemon_ready')}；rclone：{(env.get('rclone') or {}).get('version')}")
    lines.append(f"- 上游：{(env.get('upstream') or {}).get('commit')}（expected {(env.get('upstream') or {}).get('expected_commit')}）；工作树 dirty={(env.get('repo') or {}).get('dirty')} head={(env.get('repo') or {}).get('head')}")
    if env.get("blockers"):
        lines.append("- 环境 blockers：")
        for b in env["blockers"]:
            lines.append(f"  - `{b['code']}`：{b['detail']}")
    for b in report.get("blockers") or []:
        lines.append(f"- 运行 blockers：`{b['code']}`：{b['detail']}")
    if report.get("warnings"):
        lines.append(f"- 非阻塞警告：{report['warnings']}")
    lines.append("")
    eg = report.get("equivalence") or {}
    lines.append("## 等价性")
    lines.append("")
    lines.append(f"- 全部通过：**{str(eg.get('all_passed')).lower()}**")
    for item in eg.get("summary") or []:
        lines.append(
            f"- `{item.get('class')}` s{item.get('scale')}：{item.get('status')}；对比请求数 {item.get('requests_compared', 0)}；mismatches={item.get('mismatches') or []}"
        )
    lines.append("")
    lines.append("## 六类路径结果")
    lines.append("")
    scores = report.get("scores") or {}
    info = report.get("informational_scores") or {}
    summaries = report.get("run_summaries") or {}
    baseline = report.get("baseline_metrics") or {}
    any_score = bool(scores or info)
    if any_score:
        lines.append("| 类 | 类 S_i（跨 scale 取最小） | CI95 | 备注 |")
        lines.append("|---|---|---|---|")
        for cls in report["classes"]:
            entry = scores.get(cls) or info.get(cls) or {}
            lines.append(f"| {cls} | {_fmt(entry.get('score'))} | {entry.get('ci95')} | {'informational' if cls in info else 'gate'} |")
        lines.append("")
        for cls in report["classes"]:
            entry = scores.get(cls) or info.get(cls) or {}
            for scale, sc in (entry.get("per_scale") or {}).items():
                lat = sc.get("latency") or {}
                sat = sc.get("saturation") or {}
                py_p95 = (((lat.get("python") or {}).get("p95") or 0.0) * 1000.0) if lat.get("python") and lat["python"].get("p95") is not None else None
                go_p95 = (((lat.get("go") or {}).get("p95") or 0.0) * 1000.0) if lat.get("go") and lat["go"].get("p95") is not None else None
                py_sat = ((sat.get("per_impl") or {}).get("python") or {}).get("per_vcpu_saturation_rps")
                go_sat = ((sat.get("per_impl") or {}).get("go") or {}).get("per_vcpu_saturation_rps")
                lines.append(
                    f"- `{cls}` s{scale}：Python P95={_fmt(py_p95)}ms，Go P95={_fmt(go_p95)}ms，P95 比={_fmt(lat.get('ratio'))}；"
                    f"Python 饱和/vCPU={_fmt(py_sat)} req/s，Go={_fmt(go_sat)} req/s，饱和比={_fmt(sat.get('ratio'))}；S_i(scale)={_fmt(sc.get('score'))}"
                )
        lines.append("")
    if baseline:
        lines.append("### 单边/非 gate 基线明细")
        lines.append("")
        lines.append("| 类 | impl | scale | 有效 runs | P50 ms | P95 ms | P99 ms | 各点吞吐/资源 |")
        lines.append("|---|---|---|---|---|---|---|---|")
        for key, b in baseline.items():
            summary = b.get("summary") or {}
            lat = summary.get("latency") or {}
            impl_lat = lat.get(b["impl"]) or {}
            pts = []
            for p in b.get("points") or []:
                lm = p.get("latency_ms") or {}
                pts.append(
                    f"{p['mode']} q{p['quota_vcpu']}/c{p['concurrency']}: tput={_fmt(p.get('throughput_rps_median'),2)} req/s"
                    f" p95={_fmt(lm.get('p95'),2)}ms cpu={_fmt(p.get('cpu_utilization_median'),2)} rss={p.get('rss_peak_max_bytes')}"
                )
            lines.append(
                f"| {b['class']} | {b['impl']} | {b['scale']} | {summary.get('valid_runs')}/{summary.get('total_runs')} | "
                f"{_fmt((impl_lat.get('p50') or 0) * 1000)} | {_fmt((impl_lat.get('p95') or 0) * 1000)} | {_fmt((impl_lat.get('p99') or 0) * 1000)} | {'<br>'.join(pts)} |"
            )
        lines.append("")
    lines.append("## 阈值公式结果")
    lines.append("")
    gate = report.get("gate") or {}
    lines.append(f"- 阈值：{gate.get('thresholds')}")
    lines.append(f"- 总指数：{_fmt(gate.get('total_index'))}；每类均过：{gate.get('all_classes_pass')}；总指数过：{gate.get('total_pass')}；passed：{gate.get('passed')}；reason：{gate.get('reason')}")
    lines.append("")
    lines.append("## 无效/失败 runs")
    lines.append("")
    if report.get("invalid_runs"):
        for r in report["invalid_runs"][:50]:
            lines.append(f"- {r['run_id']}：{r['reasons']}")
        if len(report["invalid_runs"]) > 50:
            lines.append(f"- … 其余 {len(report['invalid_runs']) - 50} 条见 report.json / raw JSONL")
    else:
        lines.append("- 无")
    lines.append("")
    lines.append("## 产物")
    lines.append("")
    for k, v in (report.get("artifacts") or {}).items():
        lines.append(f"- {k}: {v}")
    lines.append("")
    lines.append("## 排除项")
    lines.append("")
    lines.append(f"- {report.get('exclusions')}")
    lines.append("")
    return "\n".join(lines)


def write_reports(out_dir: Path, report: dict) -> None:
    out_dir.mkdir(parents=True, exist_ok=True)
    report_path = out_dir / "report.json"
    report["artifacts"]["report_json"] = str(report_path)
    report["artifacts"]["report_md"] = str(out_dir / "report.md")
    report_path.write_text(json.dumps(report, ensure_ascii=False, indent=2), encoding="utf-8")
    md = render_markdown(report)
    (out_dir / "report.md").write_text(md, encoding="utf-8")
    print(md)


def write_blocked_report(out_dir: Path, manifest: dict, args, probe: dict, blockers: list[dict], status: str = "blocked") -> dict:
    out_dir.mkdir(parents=True, exist_ok=True)
    report = {
        "schema_version": "bench-report-v1",
        "status": status,
        "gate_claim_allowed": False,
        "gate_claim_note": "环境/依赖不满足，未启动双侧完整测量，不能宣称任何 100x 相对性能目标达标结论",
        "profile": getattr(args, "profile", None),
        "profile_gate_eligible": bool(manifest["profiles"].get(getattr(args, "profile", None), {}).get("gate_eligible", False)),
        "side": getattr(args, "side", None),
        "scales": manifest["profiles"].get(getattr(args, "profile", None), {}).get("scales", []),
        "classes": manifest["gate"]["classes"],
        "manifest_sha256": common.file_sha256(common.MANIFEST_PATH),
        "command": sys.argv,
        "started_at": now_iso(),
        "finished_at": now_iso(),
        "duration_seconds": 0.0,
        "blockers": blockers,
        "environment": probe,
        "warnings": [],
        "equivalence": {"summary": [], "all_passed": False, "records": []},
        "run_summaries": {},
        "baseline_metrics": {},
        "scores": {},
        "informational_scores": {},
        "invalid_runs": [],
        "exclusions": manifest.get("exclusions"),
        "gate": {"passed": False, "reason": "blocked: " + "; ".join(f"{b['code']}: {b['detail']}" for b in blockers)},
        "artifacts": {"report_json": str(out_dir / "report.json"), "report_md": str(out_dir / "report.md")},
    }
    write_reports(out_dir, report)
    return report


# ---------------------------------------------------------------------------
# 子命令
# ---------------------------------------------------------------------------


def build_go_binary(out_dir: Path, manifest: dict, log=print) -> str:
    exe_name = "beehive-bench.exe" if os.name == "nt" else "beehive-bench"
    out_bin = out_dir / "bin" / exe_name
    out_bin.parent.mkdir(parents=True, exist_ok=True)
    head = common.git_head(common.REPO_ROOT)
    commit = (head.get("head") or "none")[:12]
    built = datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    ldflags = f"-s -w -buildid= -X main.version=bench -X main.commit={commit} -X main.buildTime={built}"
    env = os.environ.copy()
    env["CGO_ENABLED"] = "0"
    cmd = ["go", "build", "-trimpath", "-ldflags", ldflags, "-o", str(out_bin), "./cmd/beehive"]
    log(f"building Go release binary: {' '.join(cmd)}")
    res = subprocess.run(cmd, cwd=str(common.REPO_ROOT), env=env, capture_output=True, text=True, encoding="utf-8", errors="replace", timeout=300)
    if res.returncode != 0:
        raise RuntimeError(f"go build failed: {res.stdout[-1000:]} {res.stderr[-2000:]}")
    return str(out_bin)


def cmd_probe(args) -> int:
    manifest = common.load_manifest(args.manifest)
    probe = common.probe_environment(manifest, python_runtime=args.python_runtime)
    if args.python_exe:
        apply_python_exe_probe(probe, args.python_exe, manifest)
        probe["blockers"] = common.compute_blockers(probe, manifest, python_runtime=args.python_runtime)
    out = {"probe": probe, "manifest_sha256": common.file_sha256(common.MANIFEST_PATH), "ready_for_gate": not probe["blockers"]}
    text = json.dumps(out, ensure_ascii=False, indent=2)
    if args.json_out:
        Path(args.json_out).parent.mkdir(parents=True, exist_ok=True)
        Path(args.json_out).write_text(text, encoding="utf-8")
    print(text)
    print(
        f"probe: gate prerequisites {'OK' if not probe['blockers'] else 'BLOCKED'} ({len(probe['blockers'])} blockers)",
        file=sys.stderr,
    )
    return EXIT_OK if not probe["blockers"] else EXIT_BLOCKED


def cmd_selftest(args) -> int:
    import unittest

    tests_dir = Path(__file__).resolve().parent / "tests"
    suite = unittest.defaultTestLoader.discover(str(tests_dir), pattern="test_*.py")
    runner = unittest.TextTestRunner(verbosity=2)
    result = runner.run(suite)
    return EXIT_OK if result.wasSuccessful() else EXIT_FAIL


def cmd_run(args) -> int:
    manifest = common.load_manifest(args.manifest)
    if args.profile not in manifest["profiles"]:
        print(f"unknown profile {args.profile}", file=sys.stderr)
        return EXIT_USAGE
    profile = manifest["profiles"][args.profile]
    if args.side not in ("go", "python", "both"):
        print(f"invalid --side {args.side}", file=sys.stderr)
        return EXIT_USAGE
    out_dir = Path(args.out) if args.out else common.REPO_ROOT / ".tmp" / "bench" / "results" / f"{datetime.now().strftime('%Y%m%d-%H%M%S')}-{args.profile}-{args.side}"
    out_dir = out_dir.resolve()
    out_dir.mkdir(parents=True, exist_ok=True)
    probe = common.probe_environment(manifest, python_runtime=args.python_runtime)
    if args.side in ("both", "python") and args.python_runtime == "local":
        py_exe = args.python_exe or sys.executable
        apply_python_exe_probe(probe, py_exe, manifest)
    blockers, warnings = relevant_blockers(probe, manifest, args.side, profile, args.python_runtime)
    if blockers:
        write_blocked_report(out_dir, manifest, args, probe, blockers, status="blocked")
        print(f"BLOCKED: {json.dumps(blockers, ensure_ascii=False)}", file=sys.stderr)
        return EXIT_BLOCKED
    go_bin = None
    if args.side in ("go", "both"):
        if args.build_go:
            try:
                go_bin = build_go_binary(out_dir, manifest, log=lambda m: print(m, file=sys.stderr))
            except Exception as exc:  # noqa: BLE001
                write_blocked_report(out_dir, manifest, args, probe, [{"code": "BLOCKED_GO_BUILD", "detail": str(exc)}], status="blocked")
                return EXIT_BLOCKED
        else:
            default = common.REPO_ROOT / "bin" / ("beehive-bench.exe" if os.name == "nt" else "beehive-bench")
            cand = Path(args.go_bin) if args.go_bin else default
            if not cand.is_file():
                print(
                    f"Go binary not found: {cand}. Build release binary (see scripts/bench/README.md) or pass --build-go.",
                    file=sys.stderr,
                )
                return EXIT_USAGE
            go_bin = str(cand.resolve())
        probe["go"]["bench_binary"] = go_bin
        probe["go"]["bench_binary_sha256"] = common.file_sha256(go_bin)
    if args.side in ("both", "python"):
        if args.python_runtime == "local":
            py_exe = args.python_exe or sys.executable
            if not Path(py_exe).exists():
                print(f"python executable not found: {py_exe}", file=sys.stderr)
                return EXIT_USAGE
            probe["python"]["configured_executable"] = py_exe
        else:
            probe["docker"]["runtime_image_used"] = args.docker_image
    runner = BenchmarkRunner(args, manifest, probe, out_dir, go_bin)
    runner.warnings = warnings
    try:
        runner.execute()
        return runner.exit_code
    except BlockedRunError as exc:
        write_blocked_report(out_dir, manifest, args, probe, exc.blockers, status="blocked")
        print(f"BLOCKED: {exc}", file=sys.stderr)
        return EXIT_BLOCKED
    except FatalRunError as exc:
        runner.fatal_error = str(exc)
        runner.log(f"FATAL: {exc}")
        runner._write_scoring_and_reports()
        return EXIT_FAIL
    finally:
        runner.close()


def main(argv=None) -> int:
    parser = argparse.ArgumentParser(description="基准测试 harness（Python 与 Go 双实现性能对比）")
    sub = parser.add_subparsers(dest="command", required=True)

    p_probe = sub.add_parser("probe", help="只读环境/依赖探测")
    p_probe.add_argument("--manifest", default=None, help="manifest path (default scripts/bench/manifest.json)")
    p_probe.add_argument("--python-runtime", choices=["local", "docker"], default="local")
    p_probe.add_argument("--python-exe", default=None)
    p_probe.add_argument("--json-out", default=None)
    p_probe.set_defaults(func=cmd_probe)

    p_self = sub.add_parser("selftest", help="运行 harness 自测")
    p_self.add_argument("--manifest", default=None, help="manifest path (default scripts/bench/manifest.json)")
    p_self.set_defaults(func=cmd_selftest)

    p_run = sub.add_parser("run", help="运行 benchmark（受 manifest/profile 锁定）")
    p_run.add_argument("--manifest", default=None, help="manifest path (default scripts/bench/manifest.json)")
    p_run.add_argument("--profile", default="gate")
    p_run.add_argument("--side", choices=["go", "python", "both"], default="both")
    p_run.add_argument("--out", default=None)
    p_run.add_argument("--go-bin", default=None)
    p_run.add_argument("--build-go", action="store_true")
    p_run.add_argument("--python-runtime", choices=["local", "docker"], default="local")
    p_run.add_argument("--python-exe", default=None)
    p_run.add_argument("--docker-image", default=common.DOCKER_RUNTIME_IMAGE)
    p_run.add_argument("--server-cpus", default=None)
    p_run.add_argument("--client-cpus", default=None)
    p_run.add_argument("--only-class", default=None, help="调试用：逗号分隔类子集（gate 报告将不完整）")
    p_run.add_argument("--keep-run-dirs", action="store_true")
    p_run.add_argument("--fail-fast", action="store_true", default=True)
    p_run.add_argument("--startup-timeout", type=float, default=60.0)
    p_run.add_argument("--request-timeout", type=float, default=180.0)
    p_run.set_defaults(func=cmd_run)
    args = parser.parse_args(argv)
    if getattr(args, "only_class", None):
        args.only_class = [x.strip() for x in args.only_class.split(",") if x.strip()]
    return args.func(args)


if __name__ == "__main__":
    raise SystemExit(main())
