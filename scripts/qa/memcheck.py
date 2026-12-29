#!/usr/bin/env python3
"""1 GiB Docker 容器内存冒烟。

每个场景都在新的 1 GiB / 无 swap 容器里运行，覆盖未认证大请求、MCP 64 MiB 附件、
60 MiB 快照上传和 20 MP 16-bit 缩略图。脚本复用真实 HTTP 接口准备用户、账本和 PAT。
`--base-url` 与 `--scale` 只用于诊断脚本链路，结果不能作为 1 GiB 验收证据。
"""

from __future__ import annotations

import argparse
import base64
import dataclasses
import datetime as dt
import http.client
import json
import math
import re
import secrets
import shutil
import socket
import struct
import subprocess
import sys
import threading
import time
import urllib.parse
import zlib
from pathlib import Path
from typing import Any, Callable, Optional


for _stream in (sys.stdout, sys.stderr):
    if hasattr(_stream, "reconfigure"):
        try:
            _stream.reconfigure(encoding="utf-8")
        except ValueError:
            pass


ROOT = Path(__file__).resolve().parents[2]
DEFAULT_IMAGE = "beehive:mem-smoke"
LABEL_KEY = "beehive.mem-smoke"
RUN_LABEL = LABEL_KEY + ".run"
API_PREFIX = "/api/v1"
APP_VERSION = "4.3.1"
MIB = 1024 * 1024

UNAUTH_BODY_BYTES = 80 * MIB
MCP_FILE_BYTES = 64 * MIB
SNAPSHOT_DATA_BYTES = 60 * MIB
THUMBNAIL_WIDTH = 5000
THUMBNAIL_HEIGHT = 4000
CONTROLLED_REJECTION_STATUSES = {413, 429, 503}


class HarnessError(RuntimeError):
    """可展示给运行者的脚本错误。"""


@dataclasses.dataclass(frozen=True)
class Scenario:
    name: str
    kind: str
    concurrency: int
    description: str


SCENARIOS: tuple[Scenario, ...] = (
    Scenario("unauth-mcp-4", "unauth", 4, "未认证 POST /api/v1/mcp，80 MiB JSON ×4"),
    Scenario("unauth-mcp-12", "unauth", 12, "未认证 POST /api/v1/mcp，80 MiB JSON ×12"),
    Scenario("mcp-upload-64-1", "mcp", 1, "已认证 MCP upload_attachment，64 MiB 文件 ×1"),
    Scenario("mcp-upload-64-2", "mcp", 2, "已认证 MCP upload_attachment，64 MiB 文件 ×2"),
    Scenario("snapshot-upload-60-1", "snapshot", 1, "已认证 upload-snapshot，60 MiB payload ×1"),
    Scenario("snapshot-upload-60-2", "snapshot", 2, "已认证 upload-snapshot，60 MiB payload ×2"),
    Scenario("snapshot-upload-60-4", "snapshot", 4, "已认证 upload-snapshot，60 MiB payload ×4"),
    Scenario("thumbnail-20mp-1", "thumbnail", 1, "20 MP 16-bit RGB PNG 缩略图 ×1"),
    Scenario("thumbnail-20mp-2", "thumbnail", 2, "两张不同 20 MP 16-bit RGB PNG 缩略图 ×2"),
)
SCENARIO_BY_NAME = {item.name: item for item in SCENARIOS}


@dataclasses.dataclass
class CommandResult:
    returncode: int
    stdout: str
    stderr: str


@dataclasses.dataclass
class HttpResponse:
    status: Optional[int]
    headers: dict[str, str]
    body: bytes
    error: str = ""
    elapsed_ms: float = 0.0
    request_bytes: int = 0
    tool_ok: Optional[bool] = None
    tool_error: str = ""


@dataclasses.dataclass
class SmokeContext:
    base_url: str
    access_token: str
    pat: str
    device_id: str
    ledger_id: str


@dataclasses.dataclass
class ContainerState:
    running: Optional[bool] = None
    oom_killed: Optional[bool] = None
    exit_code: Optional[int] = None
    memory_peak_bytes: Optional[int] = None
    memory_max_bytes: Optional[int] = None
    container: str = ""
    volume: str = ""


def run_command(args: list[str], *, cwd: Optional[Path] = None, timeout: Optional[float] = None) -> CommandResult:
    """执行外部命令并捕获输出；调用方决定失败是否致命。"""
    try:
        done = subprocess.run(
            args,
            cwd=str(cwd) if cwd else None,
            text=True,
            encoding="utf-8",
            errors="replace",
            capture_output=True,
            timeout=timeout,
            check=False,
        )
    except FileNotFoundError as exc:
        raise HarnessError(f"找不到命令：{args[0]}") from exc
    except subprocess.TimeoutExpired as exc:
        raise HarnessError(f"命令超时：{' '.join(args[:3])}") from exc
    return CommandResult(done.returncode, done.stdout, done.stderr)


def docker(args: list[str], *, timeout: Optional[float] = None) -> CommandResult:
    return run_command(["docker", *args], cwd=ROOT, timeout=timeout)


def docker_checked(args: list[str], *, timeout: Optional[float] = None) -> str:
    result = docker(args, timeout=timeout)
    if result.returncode != 0:
        tail = (result.stderr or result.stdout).strip()[-4000:]
        raise HarnessError(f"docker {' '.join(args[:2])} 失败：{tail}")
    return result.stdout.strip()


def require_docker() -> None:
    if shutil.which("docker") is None:
        raise HarnessError("找不到 docker 命令")
    result = docker(["version", "--format", "{{.Server.Version}}"], timeout=30)
    if result.returncode != 0:
        tail = (result.stderr or result.stdout).strip()[-2000:]
        raise HarnessError(f"Docker daemon 不可用：{tail}")


def safe_name(value: str) -> str:
    return re.sub(r"[^A-Za-z0-9_.-]+", "-", value).strip("-")[:70]


def parse_base_url(base_url: str) -> tuple[str, int, str]:
    parsed = urllib.parse.urlsplit(base_url)
    if parsed.scheme != "http" or not parsed.hostname:
        raise HarnessError(f"--base-url 需要 http://host:port：{base_url}")
    if parsed.path not in ("", "/"):
        raise HarnessError("--base-url 只接受服务根地址，不能带路径前缀")
    return parsed.hostname, parsed.port or 80, parsed.netloc


def api_url(base_url: str, path: str) -> str:
    return base_url.rstrip("/") + path


def _recv_until(sock: socket.socket, initial: bytes, marker: bytes, limit: int) -> tuple[bytes, bytes]:
    data = bytearray(initial)
    while marker not in data:
        chunk = sock.recv(65536)
        if not chunk:
            raise ConnectionError("连接在响应头结束前关闭")
        data.extend(chunk)
        if len(data) > limit:
            raise ConnectionError("响应头过大")
    index = data.index(marker)
    return bytes(data[:index]), bytes(data[index + len(marker) :])


def _read_n(sock: socket.socket, initial: bytes, length: int) -> bytes:
    data = bytearray(initial)
    while len(data) < length:
        chunk = sock.recv(min(65536, length - len(data)))
        if not chunk:
            raise ConnectionError("连接在响应体结束前关闭")
        data.extend(chunk)
    return bytes(data[:length])


def _read_to_eof(sock: socket.socket, initial: bytes, limit: int = 8 * MIB) -> bytes:
    data = bytearray(initial)
    while len(data) < limit:
        chunk = sock.recv(65536)
        if not chunk:
            break
        data.extend(chunk)
    if len(data) >= limit:
        raise ConnectionError("响应体超过脚本读取上限")
    return bytes(data)


def _read_chunked(sock: socket.socket, initial: bytes) -> bytes:
    data = bytearray(initial)
    pos = 0
    out = bytearray()
    while True:
        while True:
            index = data.find(b"\r\n", pos)
            if index >= 0:
                break
            chunk = sock.recv(65536)
            if not chunk:
                raise ConnectionError("chunked 响应提前结束")
            data.extend(chunk)
        line = bytes(data[pos:index])
        pos = index + 2
        size = int(line.split(b";", 1)[0].strip(), 16)
        if size == 0:
            return bytes(out)
        while len(data) < pos + size + 2:
            chunk = sock.recv(65536)
            if not chunk:
                raise ConnectionError("chunked 响应提前结束")
            data.extend(chunk)
        out.extend(data[pos : pos + size])
        pos += size + 2


def _read_response(sock: socket.socket, head_end: bytes, rest: bytes) -> tuple[int, dict[str, str], bytes]:
    lines = head_end.split(b"\r\n")
    parts = lines[0].decode("latin-1", "replace").split(" ", 2)
    if len(parts) < 2 or not parts[1].isdigit():
        raise ConnectionError("无法解析 HTTP 状态行")
    status = int(parts[1])
    headers: dict[str, str] = {}
    for line in lines[1:]:
        if b":" not in line:
            continue
        key, value = line.split(b":", 1)
        headers[key.strip().lower().decode("latin-1")] = value.strip().decode("latin-1")
    if status in (204, 304):
        return status, headers, b""
    if "chunked" in headers.get("transfer-encoding", "").lower():
        body = _read_chunked(sock, rest)
    elif "content-length" in headers:
        body = _read_n(sock, rest, int(headers["content-length"]))
    else:
        body = _read_to_eof(sock, rest)
    return status, headers, body


def raw_post(base_url: str, path: str, body: bytes, headers: dict[str, str], timeout: float) -> HttpResponse:
    """边发请求体边等响应。

    这样服务端在读完请求体前就返回 401/413/429/503 时，客户端仍能拿到状态码，
    而不会因为 ``http.client`` 先写完整个 body 才读响应而误报连接错误。
    """
    host, port, netloc = parse_base_url(base_url)
    request_head = [
        f"POST {path} HTTP/1.1",
        f"Host: {netloc}",
        "Connection: close",
        f"Content-Length: {len(body)}",
    ]
    for key, value in headers.items():
        request_head.append(f"{key}: {value}")
    head = ("\r\n".join(request_head) + "\r\n\r\n").encode("latin-1")
    started = time.monotonic()
    sock: Optional[socket.socket] = None
    sender: Optional[threading.Thread] = None
    status: Optional[int] = None
    response_headers: dict[str, str] = {}
    response_body = b""
    error = ""

    def write_body(conn: socket.socket) -> None:
        try:
            conn.sendall(body)
        except OSError:
            # 服务端提前拒绝时连接可能已关闭，这里不覆盖主线程读到的响应。
            pass

    try:
        sock = socket.create_connection((host, port), timeout=timeout)
        sock.settimeout(timeout)
        sock.sendall(head)
        sender = threading.Thread(target=write_body, args=(sock,), daemon=True)
        sender.start()
        raw_head = bytearray()
        while b"\r\n\r\n" not in raw_head:
            chunk = sock.recv(4096)
            if not chunk:
                raise ConnectionError("连接在响应头结束前关闭")
            raw_head.extend(chunk)
            if len(raw_head) > 65536:
                raise ConnectionError("响应头过大")
        split = raw_head.index(b"\r\n\r\n")
        head_bytes = bytes(raw_head[:split])
        rest = bytes(raw_head[split + 4 :])
        status, response_headers, response_body = _read_response(sock, head_bytes, rest)
    except (OSError, ConnectionError, ValueError) as exc:
        error = f"{type(exc).__name__}: {exc}"
    finally:
        if sock is not None:
            try:
                sock.shutdown(socket.SHUT_RDWR)
            except OSError:
                pass
            try:
                sock.close()
            except OSError:
                pass
        if sender is not None:
            sender.join(timeout=2.0)

    return HttpResponse(
        status=status,
        headers=response_headers,
        body=response_body,
        error=error,
        elapsed_ms=(time.monotonic() - started) * 1000,
        request_bytes=len(body),
    )


def http_request(
    base_url: str,
    method: str,
    path: str,
    *,
    body: Optional[bytes] = None,
    headers: Optional[dict[str, str]] = None,
    timeout: float = 60.0,
) -> HttpResponse:
    host, port, _ = parse_base_url(base_url)
    started = time.monotonic()
    request_headers = dict(headers or {})
    if body is not None:
        request_headers.setdefault("Content-Length", str(len(body)))
    conn = http.client.HTTPConnection(host, port, timeout=timeout)
    status: Optional[int] = None
    response_headers: dict[str, str] = {}
    response_body = b""
    error = ""
    try:
        conn.request(method, path, body=body, headers=request_headers)
        response = conn.getresponse()
        status = response.status
        response_headers = {key.lower(): value for key, value in response.getheaders()}
        response_body = response.read()
    except (OSError, http.client.HTTPException, ValueError) as exc:
        error = f"{type(exc).__name__}: {exc}"
    finally:
        conn.close()
    return HttpResponse(
        status=status,
        headers=response_headers,
        body=response_body,
        error=error,
        elapsed_ms=(time.monotonic() - started) * 1000,
        request_bytes=len(body) if body is not None else 0,
    )


def json_request(
    base_url: str,
    method: str,
    path: str,
    payload: Any = None,
    *,
    headers: Optional[dict[str, str]] = None,
    timeout: float = 60.0,
) -> HttpResponse:
    request_headers = {"Content-Type": "application/json"}
    if headers:
        request_headers.update(headers)
    body = None
    if payload is not None:
        body = json.dumps(payload, separators=(",", ":"), ensure_ascii=False).encode("utf-8")
    return http_request(base_url, method, path, body=body, headers=request_headers, timeout=timeout)


def preview_body(body: bytes, limit: int = 500) -> str:
    text = body[:limit].decode("utf-8", "replace")
    return text.replace("\n", " ").replace("\r", " ")


def parse_json(body: bytes) -> Any:
    return json.loads(body.decode("utf-8"))


def now_rfc3339() -> str:
    return dt.datetime.now(dt.timezone.utc).isoformat(timespec="milliseconds").replace("+00:00", "Z")


def build_png(width: int, height: int, rgb16: tuple[int, int, int]) -> bytes:
    """生成纯色 16-bit RGB PNG；重复扫描行可压缩得很小且覆盖高像素解码路径。"""

    def chunk(kind: bytes, payload: bytes) -> bytes:
        return struct.pack(">I", len(payload)) + kind + payload + struct.pack(">I", zlib.crc32(kind + payload) & 0xFFFFFFFF)

    if not (0 <= rgb16[0] <= 65535 and 0 <= rgb16[1] <= 65535 and 0 <= rgb16[2] <= 65535):
        raise ValueError("RGB16 分量越界")
    pixel = struct.pack(">HHH", *rgb16)
    row = b"\x00" + pixel * width
    compressor = zlib.compressobj(level=6)
    parts: list[bytes] = []
    for _ in range(height):
        part = compressor.compress(row)
        if part:
            parts.append(part)
    parts.append(compressor.flush())
    ihdr = struct.pack(">IIBBBBB", width, height, 16, 2, 0, 0, 0)
    return (
        b"\x89PNG\r\n\x1a\n"
        + chunk(b"IHDR", ihdr)
        + chunk(b"IDAT", b"".join(parts))
        + chunk(b"IEND", b"")
    )


def multipart_upload(ledger_id: str, filename: str, content_type: str, data: bytes) -> tuple[bytes, str]:
    boundary = "----beehive-memcheck-" + secrets.token_hex(8)
    body = bytearray()
    body += f"--{boundary}\r\n".encode()
    body += b'Content-Disposition: form-data; name="ledger_id"\r\n\r\n'
    body += ledger_id.encode("utf-8") + b"\r\n"
    body += f"--{boundary}\r\n".encode()
    body += f'Content-Disposition: form-data; name="file"; filename="{filename}"\r\n'.encode("utf-8")
    body += f"Content-Type: {content_type}\r\n\r\n".encode("ascii")
    body += data
    body += b"\r\n"
    body += f"--{boundary}--\r\n".encode()
    return bytes(body), f"multipart/form-data; boundary={boundary}"


def parse_tool_response(response: HttpResponse, expected_size: int) -> None:
    """填入 MCP upload_attachment 的工具级结果；不修改 HTTP 状态。"""
    if response.status != 200:
        return
    if response.error:
        response.tool_ok = False
        response.tool_error = f"读取响应失败: {response.error}"
        return
    try:
        doc = parse_json(response.body)
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        response.tool_ok = False
        response.tool_error = f"响应不是合法 JSON: {exc}"
        return
    if not isinstance(doc, dict):
        response.tool_ok = False
        response.tool_error = "响应不是 JSON 对象"
        return
    if "error" in doc:
        response.tool_ok = False
        response.tool_error = f"JSON-RPC error: {doc.get('error')}"
        return
    result = doc.get("result")
    if not isinstance(result, dict):
        response.tool_ok = False
        response.tool_error = "缺少 result"
        return
    if result.get("isError"):
        text = ""
        content = result.get("content")
        if isinstance(content, list) and content and isinstance(content[0], dict):
            text = str(content[0].get("text", ""))
        response.tool_ok = False
        response.tool_error = text or "工具返回 isError=true"
        return
    structured = result.get("structuredContent")
    if not isinstance(structured, dict):
        response.tool_ok = False
        response.tool_error = "缺少 structuredContent"
        return
    size = structured.get("size")
    if size != expected_size:
        response.tool_ok = False
        response.tool_error = f"返回 size={size}，期望 {expected_size}"
        return
    response.tool_ok = True


def get_memory_peak(name: str) -> Optional[int]:
    for path in ("/sys/fs/cgroup/memory.peak", "/sys/fs/cgroup/memory/memory.max_usage_in_bytes"):
        result = docker(["exec", name, "cat", path], timeout=20)
        if result.returncode == 0:
            text = result.stdout.strip()
            if text.isdigit():
                return int(text)
    return None


def get_memory_max(name: str) -> Optional[int]:
    for path in ("/sys/fs/cgroup/memory.max", "/sys/fs/cgroup/memory/memory.limit_in_bytes"):
        result = docker(["exec", name, "cat", path], timeout=20)
        if result.returncode == 0:
            text = result.stdout.strip()
            if text.isdigit():
                return int(text)
    return None


def inspect_container(name: str) -> ContainerState:
    state = ContainerState(container=name)
    result = docker(["inspect", "--format", "{{json .State}}", name], timeout=20)
    if result.returncode == 0 and result.stdout.strip():
        try:
            data = json.loads(result.stdout.strip())
            state.running = bool(data.get("Running"))
            state.oom_killed = bool(data.get("OOMKilled"))
            exit_code = data.get("ExitCode")
            state.exit_code = int(exit_code) if exit_code is not None else None
        except (ValueError, TypeError):
            pass
    state.memory_peak_bytes = get_memory_peak(name)
    state.memory_max_bytes = get_memory_max(name)
    return state


def remove_container(name: str) -> None:
    docker(["rm", "-f", "-v", name], timeout=60)


def remove_volume(volume: str) -> None:
    docker(["volume", "rm", "-f", volume], timeout=60)


def cleanup_labeled() -> tuple[int, int]:
    require_docker()
    containers = docker(["ps", "-aq", "--filter", f"label={LABEL_KEY}=1"], timeout=30)
    volumes = docker(["volume", "ls", "-q", "--filter", f"label={LABEL_KEY}=1"], timeout=30)
    removed = 0
    failed = 0
    for name in [line.strip() for line in containers.stdout.splitlines() if line.strip()]:
        result = docker(["rm", "-f", "-v", name], timeout=60)
        if result.returncode == 0:
            removed += 1
        else:
            failed += 1
            print(f"清理容器失败 {name}: {result.stderr.strip()}", file=sys.stderr)
    for volume in [line.strip() for line in volumes.stdout.splitlines() if line.strip()]:
        result = docker(["volume", "rm", "-f", volume], timeout=60)
        if result.returncode == 0:
            removed += 1
        else:
            failed += 1
            print(f"清理卷失败 {volume}: {result.stderr.strip()}", file=sys.stderr)
    return removed, failed


class ContainerServer:
    """一个场景独占的 1 GiB 容器及其数据卷。"""

    def __init__(self, image: str, run_id: str, scenario: str, startup_timeout: float):
        self.image = image
        self.run_id = run_id
        self.scenario = scenario
        self.startup_timeout = startup_timeout
        self.name = safe_name(f"beehive-memcheck-{run_id}-{scenario}")
        self.volume = safe_name(f"beehive-memcheck-{run_id}-{scenario}-data")
        self.base_url = ""
        self.started = False
        self.kept = False

    def start(self) -> None:
        secret = secrets.token_hex(32)
        create = docker(
            [
                "volume",
                "create",
                "--label",
                f"{LABEL_KEY}=1",
                "--label",
                f"{RUN_LABEL}={self.run_id}",
                self.volume,
            ],
            timeout=60,
        )
        if create.returncode != 0:
            raise HarnessError(f"创建数据卷失败：{create.stderr.strip()[-1000:]}")
        args = [
            "run",
            "-d",
            "--name",
            self.name,
            "--label",
            f"{LABEL_KEY}=1",
            "--label",
            f"{RUN_LABEL}={self.run_id}",
            "--memory=1g",
            "--memory-swap=1g",
            "--pids-limit=512",
            "-p",
            "127.0.0.1::8080",
            "-e",
            "APP_ENV=production",
            "-e",
            "JWT_SECRET=" + secret,
            "-e",
            "REGISTRATION_ENABLED=true",
            "-e",
            "BACKUP_SCHEDULER_ENABLED=false",
            "-e",
            "MCP_RECURRING_ENABLED=false",
            "-e",
            "RAG_INDEX_REFRESH_INTERVAL_SECONDS=0",
            "-e",
            "EXCHANGE_RATE_PROXY_ENABLED=false",
            "--mount",
            f"type=volume,source={self.volume},target=/data",
            self.image,
        ]
        result = docker(args, timeout=120)
        if result.returncode != 0:
            remove_volume(self.volume)
            raise HarnessError(f"启动容器失败：{(result.stderr or result.stdout).strip()[-3000:]}")
        self.started = True
        port_result = docker(["port", self.name, "8080/tcp"], timeout=30)
        if port_result.returncode != 0 or not port_result.stdout.strip():
            logs = docker(["logs", "--tail", "80", self.name], timeout=30)
            raise HarnessError(f"读容器端口失败：{port_result.stderr.strip()}\n{logs.stdout}\n{logs.stderr}")
        endpoint = port_result.stdout.strip().splitlines()[0]
        if endpoint.startswith("["):
            _, _, port_text = endpoint.rpartition(":")
        else:
            _, _, port_text = endpoint.rpartition(":")
        if not port_text.isdigit():
            raise HarnessError(f"无法解析容器端口：{endpoint}")
        self.base_url = f"http://127.0.0.1:{port_text}"
        self.wait_ready()

    def wait_ready(self) -> None:
        deadline = time.monotonic() + self.startup_timeout
        while time.monotonic() < deadline:
            result = http_request(self.base_url, "GET", "/ready", timeout=2.0)
            if result.status == 200:
                return
            state = docker(["inspect", "--format", "{{.State.Running}}", self.name], timeout=20)
            if state.returncode == 0 and state.stdout.strip() == "false":
                logs = docker(["logs", "--tail", "100", self.name], timeout=30)
                raise HarnessError(f"容器提前退出：\n{logs.stdout}\n{logs.stderr}")
            time.sleep(0.25)
        logs = docker(["logs", "--tail", "100", self.name], timeout=30)
        raise HarnessError(f"等待 /ready 超时：\n{logs.stdout}\n{logs.stderr}")

    def finish(self, keep: bool) -> ContainerState:
        state = inspect_container(self.name)
        self.kept = keep
        if not keep and self.started:
            remove_container(self.name)
            remove_volume(self.volume)
            self.started = False
        return state

    def cleanup(self, keep: bool) -> None:
        if self.started and not keep:
            remove_container(self.name)
            remove_volume(self.volume)
            self.started = False


def make_context(base_url: str, tag: str, timeout: float) -> SmokeContext:
    email = f"mem-smoke-{tag}@example.com"
    password = "Mem-" + secrets.token_urlsafe(18)
    register = json_request(
        base_url,
        "POST",
        API_PREFIX + "/auth/register",
        {
            "email": email,
            "password": password,
            "client_type": "app",
            "device_name": "mem-smoke",
            "platform": "app",
            "app_version": APP_VERSION,
        },
        timeout=timeout,
    )
    if register.status != 200:
        raise HarnessError(f"注册失败 HTTP {register.status}：{preview_body(register.body)}")
    try:
        data = parse_json(register.body)
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        raise HarnessError(f"注册响应不是 JSON：{exc}") from exc
    access_token = data.get("access_token")
    device_id = data.get("device_id")
    if not isinstance(access_token, str) or not access_token or not isinstance(device_id, str) or not device_id:
        raise HarnessError(f"注册响应缺少 access_token 或 device_id：{preview_body(register.body)}")

    ledger_id = f"mem-smoke-{tag}"
    headers = {
        "Authorization": "Bearer " + access_token,
        "X-BeeCount-App-Version": APP_VERSION,
    }
    happened_at = now_rfc3339()
    pushed = json_request(
        base_url,
        "POST",
        API_PREFIX + "/sync/push",
        {
            "device_id": device_id,
            "return_results": True,
            "changes": [
                {
                    "ledger_id": ledger_id,
                    "entity_type": "transaction",
                    "entity_sync_id": "tx-" + tag,
                    "action": "upsert",
                    "payload": {
                        "syncId": "tx-" + tag,
                        "type": "expense",
                        "amount": 1.0,
                        "happenedAt": happened_at,
                        "note": "mem-smoke",
                        "excludeFromStats": False,
                        "excludeFromBudget": False,
                        "attachments": [],
                    },
                    "updated_at": happened_at,
                }
            ],
        },
        headers=headers,
        timeout=timeout,
    )
    if pushed.status != 200:
        raise HarnessError(f"创建账本失败 HTTP {pushed.status}：{preview_body(pushed.body)}")
    try:
        push_doc = parse_json(pushed.body)
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        raise HarnessError(f"push 响应不是 JSON：{exc}") from exc
    if push_doc.get("accepted") != 1:
        raise HarnessError(f"创建账本未 accepted：{preview_body(pushed.body)}")

    pat_response = json_request(
        base_url,
        "POST",
        API_PREFIX + "/profile/pats",
        {"name": "mem-smoke", "scopes": ["mcp:read", "mcp:write"]},
        headers=headers,
        timeout=timeout,
    )
    if pat_response.status != 201:
        raise HarnessError(f"创建 PAT 失败 HTTP {pat_response.status}：{preview_body(pat_response.body)}")
    try:
        pat = parse_json(pat_response.body).get("token")
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        raise HarnessError(f"PAT 响应不是 JSON：{exc}") from exc
    if not isinstance(pat, str) or not pat:
        raise HarnessError(f"PAT 响应缺少 token：{preview_body(pat_response.body)}")
    return SmokeContext(base_url, access_token, pat, device_id, ledger_id)


def build_unauth_body(scale: float) -> bytes:
    target = max(2, int(UNAUTH_BODY_BYTES * scale))
    prefix = b'{"padding":"'
    suffix = b'"}'
    filler = max(0, target - len(prefix) - len(suffix))
    return prefix + b"a" * filler + suffix


def build_mcp_body(ledger_id: str, scale: float) -> tuple[bytes, int]:
    size = max(1, int(MCP_FILE_BYTES * scale))
    pattern = bytes(range(256))
    data = (pattern * ((size + len(pattern) - 1) // len(pattern)))[:size]
    document = {
        "jsonrpc": "2.0",
        "id": 1,
        "method": "tools/call",
        "params": {
            "name": "upload_attachment",
            "arguments": {
                "ledger_id": ledger_id,
                "file_name": "mem-smoke.bin",
                "mime_type": "application/octet-stream",
                "content_base64": base64.b64encode(data).decode("ascii"),
            },
        },
    }
    return json.dumps(document, separators=(",", ":")).encode("utf-8"), size


def build_snapshot_body(ledger_id: str, scale: float) -> bytes:
    data = b"a" * max(1, int(SNAPSHOT_DATA_BYTES * scale))
    prefix = b'{"ledger_id":"' + ledger_id.encode("utf-8") + b'","payload":{"data":"'
    suffix = b'"},"metadata":{"source":"memcheck"}}'
    return prefix + data + suffix


def run_parallel(count: int, target: Callable[[int], HttpResponse]) -> list[HttpResponse]:
    results: list[HttpResponse] = [HttpResponse(None, {}, b"") for _ in range(count)]

    def worker(index: int) -> None:
        results[index] = target(index)

    threads = [threading.Thread(target=worker, args=(i,)) for i in range(count)]
    for thread in threads:
        thread.start()
    for thread in threads:
        thread.join()
    return results


def upload_image(base_url: str, ledger_id: str, access_token: str, image: bytes, filename: str, timeout: float) -> str:
    body, content_type = multipart_upload(ledger_id, filename, "image/png", image)
    response = http_request(
        base_url,
        "POST",
        API_PREFIX + "/attachments/upload",
        body=body,
        headers={
            "Authorization": "Bearer " + access_token,
            "X-BeeCount-App-Version": APP_VERSION,
            "Content-Type": content_type,
        },
        timeout=timeout,
    )
    if response.status != 200:
        raise HarnessError(f"上传缩略图源文件失败 HTTP {response.status}：{preview_body(response.body)}")
    try:
        file_id = parse_json(response.body).get("file_id")
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        raise HarnessError(f"上传附件响应不是 JSON：{exc}") from exc
    if not isinstance(file_id, str) or not file_id:
        raise HarnessError(f"上传附件响应缺少 file_id：{preview_body(response.body)}")
    return file_id


def run_workload(
    scenario: Scenario,
    context: SmokeContext,
    scale: float,
    timeout: float,
) -> tuple[list[HttpResponse], dict[str, Any]]:
    details: dict[str, Any] = {}
    headers = {
        "Authorization": "Bearer " + context.access_token,
        "X-BeeCount-App-Version": APP_VERSION,
    }
    if scenario.kind == "unauth":
        body = build_unauth_body(scale)
        details["request_bytes"] = len(body)
        request_headers = {
            "Content-Type": "application/json",
            "Accept": "application/json, text/event-stream",
        }
        return run_parallel(
            scenario.concurrency,
            lambda _index: raw_post(context.base_url, API_PREFIX + "/mcp", body, request_headers, timeout),
        ), details

    if scenario.kind == "mcp":
        body, file_bytes = build_mcp_body(context.ledger_id, scale)
        details.update(
            {
                "request_bytes": len(body),
                "file_bytes": file_bytes,
            }
        )
        request_headers = {
            "Authorization": "Bearer " + context.pat,
            "Content-Type": "application/json",
            "Accept": "application/json, text/event-stream",
        }

        def mcp_call(_index: int) -> HttpResponse:
            response = raw_post(context.base_url, API_PREFIX + "/mcp", body, request_headers, timeout)
            parse_tool_response(response, file_bytes)
            return response

        return run_parallel(scenario.concurrency, mcp_call), details

    if scenario.kind == "snapshot":
        body = build_snapshot_body(context.ledger_id, scale)
        details["request_bytes"] = len(body)
        request_headers = {
            **headers,
            "Content-Type": "application/json",
        }
        return run_parallel(
            scenario.concurrency,
            lambda _index: raw_post(
                context.base_url, API_PREFIX + "/admin/backups/upload-snapshot", body, request_headers, timeout
            ),
        ), details

    if scenario.kind == "thumbnail":
        edge_scale = math.sqrt(scale)
        width = max(1, int(round(THUMBNAIL_WIDTH * edge_scale)))
        height = max(1, int(round(THUMBNAIL_HEIGHT * edge_scale)))
        details.update({"image_width": width, "image_height": height})
        colors = [(0x1234, 0x5678, 0x9ABC), (0xFEDC, 0xBA98, 0x7654), (0x1111, 0x8888, 0xEEEE)]
        file_ids: list[str] = []
        for index in range(scenario.concurrency):
            rgb = colors[index % len(colors)]
            image = build_png(width, height, rgb)
            details.setdefault("png_bytes", []).append(len(image))
            file_ids.append(
                upload_image(
                    context.base_url,
                    context.ledger_id,
                    context.access_token,
                    image,
                    f"mem-smoke-20mp-{index}.png",
                    timeout,
                )
            )
        details["file_ids"] = file_ids
        return run_parallel(
            scenario.concurrency,
            lambda index: http_request(
                context.base_url,
                "GET",
                API_PREFIX + "/attachments/" + file_ids[index] + "/thumbnail",
                headers={
                    "Authorization": "Bearer " + context.access_token,
                    "X-BeeCount-App-Version": APP_VERSION,
                },
                timeout=timeout,
            ),
        ), details

    raise HarnessError(f"未知场景类型：{scenario.kind}")


def status_counts(results: list[HttpResponse]) -> str:
    counts: dict[str, int] = {}
    for result in results:
        key = str(result.status) if result.status is not None else "连接错误"
        counts[key] = counts.get(key, 0) + 1
    return "，".join(f"{key}×{value}" for key, value in sorted(counts.items()))


def classify(scenario: Scenario, results: list[HttpResponse], details: dict[str, Any]) -> list[str]:
    reasons: list[str] = []
    if not results:
        return ["没有发出请求"]
    if scenario.kind == "unauth":
        for index, result in enumerate(results):
            if result.status not in (401, 403, 413):
                reasons.append(f"请求 {index + 1} 状态为 {result.status}（期望 401/403/413）")
        return reasons

    if scenario.kind == "mcp":
        successes = 0
        for index, result in enumerate(results):
            if result.status == 200:
                if result.tool_ok:
                    successes += 1
                else:
                    reasons.append(f"请求 {index + 1} 工具调用失败：{result.tool_error or result.error}")
            elif result.status in CONTROLLED_REJECTION_STATUSES:
                pass
            else:
                reasons.append(f"请求 {index + 1} 状态为 {result.status}：{result.error or preview_body(result.body, 200)}")
        if scenario.concurrency == 1 and successes != 1:
            reasons.append("单路 64 MiB 上传没有成功")
        if scenario.concurrency > 1 and successes < 1:
            reasons.append("并发上传没有任何一路成功")
        return reasons

    if scenario.kind == "snapshot":
        successes = 0
        for index, result in enumerate(results):
            if result.status == 200:
                successes += 1
            elif result.status in CONTROLLED_REJECTION_STATUSES:
                pass
            else:
                reasons.append(f"请求 {index + 1} 状态为 {result.status}：{result.error or preview_body(result.body, 200)}")
        if scenario.concurrency == 1 and successes != 1:
            reasons.append("单路 60 MiB 快照上传没有成功")
        if scenario.concurrency > 1 and successes < 1:
            reasons.append("并发快照上传没有任何一路成功")
        return reasons

    if scenario.kind == "thumbnail":
        for index, result in enumerate(results):
            content_type = result.headers.get("content-type", "")
            if result.status != 200:
                reasons.append(f"请求 {index + 1} 状态为 {result.status}：{result.error or preview_body(result.body, 200)}")
            elif not content_type.startswith("image/jpeg"):
                reasons.append(f"请求 {index + 1} Content-Type 为 {content_type!r}，期望 image/jpeg")
            elif len(result.body) < 2 or not result.body.startswith(b"\xff\xd8"):
                reasons.append(f"请求 {index + 1} 响应不是 JPEG")
        return reasons

    return [f"未知场景类型：{scenario.kind}"]


def scenario_details(scenario: Scenario, scale: float) -> dict[str, Any]:
    info: dict[str, Any] = {"scale": scale}
    if scenario.kind == "unauth":
        info["request_bytes"] = len(build_unauth_body(scale))
    elif scenario.kind == "mcp":
        info["file_bytes"] = max(1, int(MCP_FILE_BYTES * scale))
        info["request_bytes"] = "约 " + str(round(info["file_bytes"] * 4 / 3))
    elif scenario.kind == "snapshot":
        info["request_bytes"] = len(build_snapshot_body("ledger", scale))
    elif scenario.kind == "thumbnail":
        edge_scale = math.sqrt(scale)
        info["image_width"] = max(1, int(round(THUMBNAIL_WIDTH * edge_scale)))
        info["image_height"] = max(1, int(round(THUMBNAIL_HEIGHT * edge_scale)))
    return info


def print_scenario_list(scale: float) -> None:
    print("场景                    并发  说明")
    for scenario in SCENARIOS:
        info = scenario_details(scenario, scale)
        size_note = ""
        if scenario.kind == "unauth":
            size_note = f"；请求体 {info['request_bytes'] / MIB:.1f} MiB"
        elif scenario.kind == "mcp":
            size_note = f"；文件 {info['file_bytes'] / MIB:.1f} MiB"
        elif scenario.kind == "snapshot":
            size_note = f"；请求体约 {info['request_bytes'] / MIB:.1f} MiB"
        elif scenario.kind == "thumbnail":
            size_note = f"；{info['image_width']}×{info['image_height']} 像素"
        print(f"{scenario.name:<24} {scenario.concurrency:>3}  {scenario.description}{size_note}")


def select_scenarios(raw: str) -> list[Scenario]:
    if raw.strip() == "all":
        return list(SCENARIOS)
    names = [part.strip() for part in raw.split(",") if part.strip()]
    if not names:
        raise HarnessError("--scenario 不能为空")
    unknown = [name for name in names if name not in SCENARIO_BY_NAME]
    if unknown:
        raise HarnessError("未知场景：" + ", ".join(unknown))
    return [SCENARIO_BY_NAME[name] for name in names]


def image_id(image: str) -> str:
    result = docker(["image", "inspect", "--format", "{{.Id}}", image], timeout=30)
    if result.returncode != 0:
        raise HarnessError(f"镜像不存在：{image}；先执行 --build 或提供 --image")
    return result.stdout.strip()


def build_image(image: str) -> str:
    git = run_command(["git", "describe", "--always", "--dirty"], cwd=ROOT, timeout=30)
    commit = git.stdout.strip() if git.returncode == 0 and git.stdout.strip() else "unknown"
    build_time = dt.datetime.now(dt.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    print(f"构建镜像 {image}（commit={commit}）...")
    result = docker(
        [
            "build",
            "-t",
            image,
            "--build-arg",
            "VERSION=memcheck",
            "--build-arg",
            f"COMMIT={commit}",
            "--build-arg",
            f"BUILD_TIME={build_time}",
            ".",
        ],
        timeout=1800,
    )
    if result.returncode != 0:
        tail = (result.stderr or result.stdout).strip()[-4000:]
        raise HarnessError(f"镜像构建失败：\n{tail}")
    return commit


def describe_non_official(args: argparse.Namespace) -> Optional[str]:
    reasons: list[str] = []
    if args.base_url:
        reasons.append("--base-url")
    if args.scale != 1.0:
        reasons.append("--scale != 1")
    if not reasons:
        return None
    return "仅诊断：" + "、".join(reasons) + "；结果不能作为 1 GiB 容器验收证据"


def run_scenario(
    scenario: Scenario,
    args: argparse.Namespace,
    run_id: str,
    image: Optional[str],
) -> dict[str, Any]:
    tag = safe_name(f"{run_id}-{scenario.name}")
    container: Optional[ContainerServer] = None
    server_state: Optional[ContainerState] = None
    setup_error = ""
    results: list[HttpResponse] = []
    details: dict[str, Any] = {}
    reasons: list[str] = []

    if args.base_url:
        base_url = args.base_url.rstrip("/")
    else:
        assert image is not None
        container = ContainerServer(image, run_id, scenario.name, args.startup_timeout)
        try:
            container.start()
            base_url = container.base_url
        except Exception:
            container.cleanup(args.keep)
            raise

    try:
        try:
            context = make_context(base_url, tag, args.request_timeout)
            results, details = run_workload(scenario, context, args.scale, args.request_timeout)
        except HarnessError as exc:
            setup_error = str(exc)
            reasons.append(setup_error)
        if container is not None:
            server_state = container.finish(args.keep)
    finally:
        if container is not None and not args.keep and container.started:
            container.cleanup(False)

    passed = not setup_error
    if passed:
        reasons.extend(classify(scenario, results, details))
        passed = not reasons

    if server_state is not None:
        if server_state.oom_killed:
            reasons.append("容器 OOMKilled=true")
            passed = False
        if server_state.exit_code == 137:
            reasons.append("容器退出码 137")
            passed = False
        if server_state.running is False:
            reasons.append(f"场景结束时容器已退出（exit={server_state.exit_code}）")
            passed = False
        if server_state.memory_peak_bytes is None:
            reasons.append("无法读取 cgroup memory.peak")
            passed = False
        if args.max_peak_mib is not None and server_state.memory_peak_bytes is not None:
            peak_mib = server_state.memory_peak_bytes / MIB
            if peak_mib > args.max_peak_mib:
                reasons.append(f"memory.peak={peak_mib:.1f} MiB 超过 --max-peak-mib={args.max_peak_mib}")
                passed = False

    result = {
        "scenario": scenario.name,
        "description": scenario.description,
        "concurrency": scenario.concurrency,
        "kind": scenario.kind,
        "passed": passed,
        "reasons": reasons,
        "details": details,
        "requests": [
            {
                "status": item.status,
                "error": item.error,
                "elapsed_ms": round(item.elapsed_ms, 1),
                "request_bytes": item.request_bytes,
                "response_bytes": len(item.body),
                "tool_ok": item.tool_ok,
                "tool_error": item.tool_error,
            }
            for item in results
        ],
        "status_summary": status_counts(results) if results else "无",
        "server": dataclasses.asdict(server_state) if server_state is not None else None,
    }
    if server_state is not None:
        result["memory_peak_mib"] = (
            round(server_state.memory_peak_bytes / MIB, 1) if server_state.memory_peak_bytes is not None else None
        )
    else:
        result["memory_peak_mib"] = None
    return result


def print_result(result: dict[str, Any]) -> None:
    outcome = "PASS" if result["passed"] else "FAIL"
    peak = result.get("memory_peak_mib")
    peak_text = f"{peak:.1f} MiB" if isinstance(peak, (int, float)) else "-"
    print(f"[{outcome}] {result['scenario']:<22} 状态: {result['status_summary']:<24} 峰值: {peak_text}")
    for reason in result["reasons"]:
        print(f"       {reason}")


def write_reports(out_dir: Path, run_id: str, args: argparse.Namespace, results: list[dict[str, Any]], extra: dict[str, Any]) -> None:
    out_dir.mkdir(parents=True, exist_ok=True)
    document = {
        "run_id": run_id,
        "generated_at": dt.datetime.now(dt.timezone.utc).isoformat(timespec="seconds"),
        "image": args.image,
        "base_url": args.base_url or None,
        "scale": args.scale,
        "official": describe_non_official(args) is None,
        "extra": extra,
        "results": results,
    }
    (out_dir / "results.json").write_text(json.dumps(document, ensure_ascii=False, indent=2), encoding="utf-8")
    lines = [
        "# 1 GiB 容器内存冒烟结果",
        "",
        f"- run: `{run_id}`",
        f"- image: `{args.image}`",
        f"- scale: `{args.scale}`",
        f"- official: `{document['official']}`",
        "",
        "| 场景 | 结果 | 请求状态 | memory.peak | 说明 |",
        "|---|---|---|---|---|",
    ]
    for result in results:
        peak = result.get("memory_peak_mib")
        peak_text = f"{peak:.1f} MiB" if isinstance(peak, (int, float)) else "-"
        reasons = "；".join(result["reasons"]) if result["reasons"] else ""
        lines.append(
            f"| {result['scenario']} | {'PASS' if result['passed'] else 'FAIL'} | "
            f"{result['status_summary']} | {peak_text} | {reasons} |"
        )
    (out_dir / "summary.md").write_text("\n".join(lines) + "\n", encoding="utf-8")


def scenario_plan(selected: list[Scenario], args: argparse.Namespace) -> None:
    if args.build and not args.base_url:
        print("dry-run: docker build -t " + args.image + " --build-arg VERSION=memcheck --build-arg COMMIT=<git> --build-arg BUILD_TIME=<utc> .")
    for scenario in selected:
        container = safe_name(f"beehive-memcheck-{args.run_id}-{scenario.name}")
        volume = container + "-data"
        info = scenario_details(scenario, args.scale)
        print(
            f"dry-run: [{scenario.name}] docker run --memory=1g --memory-swap=1g --pids-limit=512 "
            f"--name {container} --mount type=volume,source={volume},target=/data <image>  "
            f"（{scenario.description}；详情 {json.dumps(info, ensure_ascii=False)}）"
        )


def parse_args(argv: list[str]) -> argparse.Namespace:
    parser = argparse.ArgumentParser(
        description="在 1 GiB Docker 容器中运行大请求内存冒烟；默认运行全部场景。",
        formatter_class=argparse.RawDescriptionHelpFormatter,
        epilog=(
            "示例:\n"
            "  python scripts/qa/memcheck.py --list\n"
            "  python scripts/qa/memcheck.py --build\n"
            "  python scripts/qa/memcheck.py --image beehive:mem-smoke --scenario mcp-upload-64-1\n"
            "  python scripts/qa/memcheck.py --cleanup\n"
            "  python scripts/qa/memcheck.py --base-url http://127.0.0.1:8080 --scale 0.05  # 仅诊断脚本链路\n"
        ),
    )
    parser.add_argument("--image", default=DEFAULT_IMAGE, help="现有镜像或构建目标（默认 %(default)s）")
    parser.add_argument("--build", action="store_true", help="运行前从当前工作树构建镜像")
    parser.add_argument("--scenario", default="all", help="all 或逗号分隔的场景名；用 --list 查看")
    parser.add_argument("--list", action="store_true", help="列出场景和大小后退出")
    parser.add_argument("--cleanup", action="store_true", help="清理所有带 mem-smoke 标签的容器与卷后退出")
    parser.add_argument("--keep", action="store_true", help="保留场景容器和数据卷供排查；测完用 --cleanup 清理")
    parser.add_argument("--out", default="", help="结果目录；默认 .tmp/memcheck/<run-id>")
    parser.add_argument("--timeout", dest="request_timeout", type=float, default=180.0, metavar="SECONDS", help="单个请求超时秒数")
    parser.add_argument("--startup-timeout", type=float, default=60.0, metavar="SECONDS", help="容器就绪超时秒数")
    parser.add_argument("--max-peak-mib", type=float, default=None, metavar="MIB", help="可选的 memory.peak 上限；不设时只记录")
    parser.add_argument("--base-url", default="", help="诊断用：请求已运行的服务（不建容器、不读容器内存）")
    parser.add_argument("--scale", type=float, default=1.0, help="诊断用请求体缩放系数 (0,1]；1 才是验收规模")
    parser.add_argument("--dry-run", action="store_true", help="只打印要使用的 Docker 命令与场景大小，不执行")
    args = parser.parse_args(argv)
    if not (0 < args.scale <= 1):
        parser.error("--scale 必须在 (0,1] 之间")
    if args.base_url and args.build:
        parser.error("--base-url 不能与 --build 同时使用")
    if args.cleanup and (args.base_url or args.scale != 1.0 or args.dry_run):
        parser.error("--cleanup 不能与 --base-url/--scale/--dry-run 同时使用")
    if args.keep and args.base_url:
        parser.error("--keep 只适用于 Docker 容器模式")
    return args


def main(argv: Optional[list[str]] = None) -> int:
    args = parse_args(sys.argv[1:] if argv is None else argv)
    if args.list:
        print_scenario_list(args.scale)
        return 0
    if args.cleanup:
        try:
            removed, failed = cleanup_labeled()
        except HarnessError as exc:
            print(str(exc), file=sys.stderr)
            return 2
        print(f"已清理 {removed} 个带 {LABEL_KEY} 标签的容器/卷")
        return 1 if failed else 0

    try:
        selected = select_scenarios(args.scenario)
    except HarnessError as exc:
        print(str(exc), file=sys.stderr)
        return 2
    run_id = time.strftime("%Y%m%d-%H%M%S") + "-" + secrets.token_hex(3)
    args.run_id = run_id

    note = describe_non_official(args)
    if note:
        print("警告：" + note, file=sys.stderr)
    if not args.base_url and not args.dry_run:
        try:
            require_docker()
        except HarnessError as exc:
            print(str(exc), file=sys.stderr)
            return 2
    if args.dry_run:
        scenario_plan(selected, args)
        return 0

    extra: dict[str, Any] = {}
    built_commit = ""
    try:
        if args.build and not args.base_url:
            built_commit = build_image(args.image)
            extra["built_commit"] = built_commit
        if not args.base_url:
            extra["image_id"] = image_id(args.image)
    except HarnessError as exc:
        print(str(exc), file=sys.stderr)
        return 2

    out_dir = Path(args.out).expanduser() if args.out else ROOT / ".tmp" / "memcheck" / run_id
    if not out_dir.is_absolute():
        out_dir = Path.cwd() / out_dir

    results: list[dict[str, Any]] = []
    print(f"run_id={run_id}  image={args.image}  scale={args.scale}")
    if args.base_url:
        wait_deadline = time.monotonic() + args.startup_timeout
        while time.monotonic() < wait_deadline:
            check = http_request(args.base_url.rstrip("/"), "GET", "/ready", timeout=2.0)
            if check.status == 200:
                break
            time.sleep(0.25)
        else:
            print(f"服务未就绪：{args.base_url}/ready", file=sys.stderr)
            return 2
        print("注意：--base-url 模式没有 1 GiB cgroup 隔离，不是验收证据", file=sys.stderr)

    try:
        for scenario in selected:
            result = run_scenario(scenario, args, run_id, None if args.base_url else args.image)
            results.append(result)
            print_result(result)
    except KeyboardInterrupt:
        print("\n已中断；使用 --cleanup 清理可能残留的容器/卷", file=sys.stderr)
        return 130
    except HarnessError as exc:
        print(str(exc), file=sys.stderr)
        return 2

    write_reports(out_dir, run_id, args, results, extra)
    all_passed = all(item["passed"] for item in results)
    print(f"\n总体：{'PASS' if all_passed else 'FAIL'}；结果已写入 {out_dir}")
    if note:
        print("提示：" + note, file=sys.stderr)
    if not all_passed:
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
