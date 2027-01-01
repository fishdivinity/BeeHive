#!/usr/bin/env python3
"""解压并冒烟验证一个原生发布包。

检查归档布局、启动脚本、构建信息、交互菜单、首次启动的数据目录、/healthz，
以及首页与首页引用的本地脚本资源。验证只在隔离的临时目录进行，不改源码目录。
"""

from __future__ import annotations

import argparse
import json
import os
import re
import signal
import shutil
import socket
import subprocess
import sys
import tarfile
import tempfile
import time
import zipfile
from contextlib import contextmanager
from pathlib import Path
from typing import Iterator
from urllib.parse import urljoin, urlsplit
from urllib.request import ProxyHandler, build_opener

from targets import TARGETS, WEB_REQUIRED_FILES

# GitHub Windows runner 的重定向输出使用 cp1252；显式 UTF-8，避免中文提示触发编码错误。
for _stream in (sys.stdout, sys.stderr):
    if hasattr(_stream, "reconfigure"):
        try:
            _stream.reconfigure(encoding="utf-8")
        except ValueError:
            pass

OPENER = build_opener(ProxyHandler({}))
TOP_LEVEL_DOCUMENTS = ("README.md", "LICENSE", "THIRD_PARTY_LICENSES.md")
MACHO_CPU_TYPES = {"amd64": 0x01000007, "arm64": 0x0100000C}


def check(condition: bool, message: str) -> None:
    if not condition:
        raise RuntimeError(message)


def extract_archive(archive: Path, extension: str, destination: Path) -> None:
    if extension == "zip":
        with zipfile.ZipFile(archive) as handle:
            handle.extractall(destination)
        return
    with tarfile.open(archive, "r:gz") as handle:
        kwargs = {"filter": "fully_trusted"} if hasattr(tarfile, "fully_trusted_filter") else {}
        handle.extractall(destination, **kwargs)


def check_macho_architecture(binary: Path, goarch: str) -> None:
    with binary.open("rb") as handle:
        header = handle.read(8)
    check(len(header) == 8 and header[:4] == b"\xcf\xfa\xed\xfe", f"不是 64 位小端 Mach-O：{binary.name}")
    cpu_type = int.from_bytes(header[4:8], "little")
    check(cpu_type == MACHO_CPU_TYPES[goarch], f"Mach-O 架构不符：{binary.name} 期望 {goarch}")


def launcher_command(root: Path, *arguments: str) -> list[str]:
    if os.name == "nt":
        launcher = root / "beehive.cmd"
        check(launcher.is_file(), f"缺少 Windows 启动脚本：{launcher}")
        return ["cmd.exe", "/d", "/c", "beehive.cmd", *arguments]
    launcher = root / "beehive.sh"
    check(launcher.is_file(), f"缺少启动脚本：{launcher}")
    check(os.access(launcher, os.X_OK), f"启动脚本没有执行权限：{launcher}")
    return [str(launcher), *arguments]


def read_version(root: Path, version: str, commit: str, build_time: str, target: str) -> None:
    target_info = TARGETS[target]
    completed = subprocess.run(
        launcher_command(root, "--version-json"),
        cwd=root,
        capture_output=True,
        text=True,
        timeout=120,
    )
    check(completed.returncode == 0, f"版本命令退出码 {completed.returncode}：{completed.stderr.strip()}")
    try:
        info = json.loads(completed.stdout)
    except json.JSONDecodeError as exc:
        raise RuntimeError(f"版本命令没有输出 JSON：{completed.stdout[:300]!r}") from exc
    check(info.get("version") == version, f"版本号不符：{info.get('version')!r}")
    check(info.get("commit") == commit[:7], f"commit 不符：{info.get('commit')!r}")
    check(info.get("build_time") == build_time, f"build time 不符：{info.get('build_time')!r}")
    check(info.get("goos") == target_info["goos"], f"GOOS 不符：{info.get('goos')!r}")
    check(info.get("goarch") == target_info["goarch"], f"GOARCH 不符：{info.get('goarch')!r}")


def free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as listener:
        listener.bind(("0.0.0.0", 0))
        return int(listener.getsockname()[1])


def wait_for_health(base: str, process: subprocess.Popen[bytes], timeout: float) -> None:
    deadline = time.monotonic() + timeout
    last_error = "尚未收到响应"
    while time.monotonic() < deadline:
        if process.poll() is not None:
            raise RuntimeError(f"服务提前退出（退出码 {process.returncode}）")
        try:
            with OPENER.open(base + "/healthz", timeout=3) as response:
                if response.status == 200:
                    response.read()
                    return
        except Exception as exc:
            last_error = str(exc)
        time.sleep(0.5)
    raise RuntimeError(f"等待 /healthz 超时：{last_error}")


def check_web_page(base: str) -> None:
    with OPENER.open(base + "/", timeout=15) as response:
        check(response.status == 200, f"首页状态码不是 200：{response.status}")
        content_type = response.headers.get("Content-Type", "")
        body = response.read()
    check("text/html" in content_type.lower(), f"首页 Content-Type 不是 HTML：{content_type}")
    page = body.decode("utf-8", errors="replace")
    match = re.search(r"<script[^>]+src=[\"']([^\"']+)[\"']", page, re.IGNORECASE)
    check(match is not None, "首页没有脚本引用")
    asset_url = urljoin(base + "/", match.group(1))
    check(urlsplit(asset_url).netloc == urlsplit(base).netloc, f"首页脚本不是本地资源：{asset_url}")
    with OPENER.open(asset_url, timeout=15) as response:
        check(response.status == 200, f"脚本资源状态码不是 200：{response.status}")
        check(len(response.read()) > 0, "脚本资源为空")


def interactive_menu_smoke(root: Path) -> None:
    env = os.environ.copy()
    env["BEEHIVE_LAUNCHER_FORCE_INTERACTIVE"] = "1"
    env["BEEHIVE_NO_BROWSER"] = "1"

    def run_menu(answers: str) -> subprocess.CompletedProcess[str]:
        return subprocess.run(
            launcher_command(root),
            cwd=root,
            input=answers,
            capture_output=True,
            text=True,
            encoding="utf-8",
            errors="replace",
            timeout=30,
            env=env,
        )

    completed = run_menu("4\n")
    check(completed.returncode == 0, f"交互菜单退出失败：{completed.returncode} {completed.stderr.strip()}")
    combined = completed.stdout + completed.stderr
    check("请选择" in combined, f"没有显示交互菜单：{combined[:300]!r}")

    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as blocker:
        blocker.bind(("0.0.0.0", 0))
        blocker.listen(1)
        occupied = int(blocker.getsockname()[1])
        completed = run_menu(f"3\n{occupied}\nq\n")
    check(completed.returncode == 0, f"交互端口选择退出失败：{completed.returncode} {completed.stderr.strip()}")
    combined = completed.stdout + completed.stderr
    check("已被占用" in combined, f"端口占用没有被提示：{combined[-500:]!r}")


def interactive_start_smoke(root: Path, server_binary: Path) -> None:
    env = os.environ.copy()
    env["BEEHIVE_LAUNCHER_FORCE_INTERACTIVE"] = "1"
    env["BEEHIVE_NO_BROWSER"] = "1"
    interactive_data = root.parent / "interactive-data"
    shutil.rmtree(interactive_data, ignore_errors=True)
    env["DATA_DIR"] = str(interactive_data)
    port = free_port()
    log_path = root.parent / "interactive-server.log"
    process: subprocess.Popen[bytes] | None = None
    try:
        with log_path.open("wb") as log_file:
            popen_options: dict[str, object] = {}
            if os.name != "nt":
                popen_options["start_new_session"] = True
            process = subprocess.Popen(
                launcher_command(root),
                cwd=root,
                stdin=subprocess.PIPE,
                stdout=log_file,
                stderr=subprocess.STDOUT,
                env=env,
                **popen_options,
            )
        check(process.stdin is not None, "无法向交互启动器写入输入")
        process.stdin.write(f"3\n{port}\n1\n".encode("ascii"))
        process.stdin.flush()
        base = f"http://127.0.0.1:{port}"
        wait_for_health(base, process, timeout=45)
        check_web_page(base)
        credential_file = interactive_data / ".initial_admin_password"
        check(credential_file.is_file(), "交互启动后没有生成初始管理员凭据文件")
        deadline = time.monotonic() + 10
        text = ""
        while time.monotonic() < deadline:
            text = log_path.read_text(encoding="utf-8", errors="replace")
            if "BeeHive 已启动" in text and "初始管理员凭据" in text:
                break
            time.sleep(0.2)
        check("BeeHive 已启动" in text, "交互启动没有打印启动完成提示")
        check("初始管理员凭据" in text, "交互启动没有显示初始管理员凭据")
    finally:
        if process is not None and process.stdin is not None:
            try:
                process.stdin.close()
            except OSError:
                pass
        stop_process(process, server_binary)


def stop_windows_image(binary_path: Path) -> None:
    # 启动脚本经 cmd.exe 运行，进程树结束失败时按该临时目录里的可执行文件路径再清理，
    # 避免碰到本机已有的其他 beehive 进程。
    literal = str(binary_path).replace("'", "''")
    script = (
        "$target = '" + literal + "'; "
        "Get-Process -Name beehive -ErrorAction SilentlyContinue | "
        "Where-Object { $_.Path -ieq $target } | "
        "Stop-Process -Force -ErrorAction SilentlyContinue"
    )
    subprocess.run(
        ["powershell", "-NoProfile", "-NonInteractive", "-Command", script],
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
        check=False,
    )


def stop_process(process: subprocess.Popen[bytes] | None, binary_path: Path | None) -> None:
    if process is not None and process.poll() is None:
        if os.name == "nt":
            subprocess.run(
                ["taskkill", "/PID", str(process.pid), "/T", "/F"],
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
                check=False,
            )
            try:
                process.wait(timeout=10)
            except subprocess.TimeoutExpired:
                process.kill()
                try:
                    process.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    pass
        else:
            try:
                os.killpg(os.getpgid(process.pid), signal.SIGTERM)
                process.wait(timeout=10)
            except ProcessLookupError:
                pass
            except subprocess.TimeoutExpired:
                try:
                    os.killpg(os.getpgid(process.pid), signal.SIGKILL)
                except ProcessLookupError:
                    pass
                process.wait(timeout=10)
    if os.name == "nt" and binary_path is not None:
        stop_windows_image(binary_path)
        if process is not None:
            try:
                process.wait(timeout=10)
            except subprocess.TimeoutExpired:
                process.kill()
        time.sleep(0.3)


def print_log_tail(log_path: Path) -> None:
    if not log_path.is_file():
        return
    lines = log_path.read_text(encoding="utf-8", errors="replace").splitlines()
    if lines:
        sys.stderr.write("服务日志（末尾）：\n" + "\n".join(lines[-60:]) + "\n")


@contextmanager
def temporary_workspace() -> Iterator[Path]:
    # 显式创建目录而不是用 TemporaryDirectory：后者在受限 Windows 环境里
    # 生成的目录可能不允许子进程继续创建嵌套目录。
    path = Path(tempfile.gettempdir()) / f"beehive-smoke-{os.getpid()}"
    shutil.rmtree(path, ignore_errors=True)
    path.mkdir(parents=True)
    try:
        yield path
    finally:
        for _ in range(20):
            shutil.rmtree(path, ignore_errors=True)
            if not path.exists():
                break
            time.sleep(0.2)


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--archive", required=True)
    parser.add_argument("--target", required=True, choices=sorted(TARGETS))
    parser.add_argument("--version", required=True)
    parser.add_argument("--commit", required=True)
    parser.add_argument("--build-time", required=True)
    parser.add_argument("--static-only", action="store_true", help="只做归档结构与二进制架构检查，不启动服务（用于 macOS 交叉构建）")
    args = parser.parse_args(argv)

    archive = Path(args.archive).resolve()
    check(archive.is_file(), f"归档不存在：{archive}")
    target_info = TARGETS[args.target]
    root_name = f"beehive-{args.version}-{args.target}"

    with temporary_workspace() as temp_root:
        extract_root = temp_root / "extracted"
        extract_root.mkdir()
        log_path = temp_root / "server.log"
        process: subprocess.Popen[bytes] | None = None
        server_binary: Path | None = None
        error: Exception | None = None

        try:
            extract_archive(archive, target_info["extension"], extract_root)
            entries = list(extract_root.iterdir())
            check(
                len(entries) == 1 and entries[0].is_dir() and entries[0].name == root_name,
                f"归档顶层目录不符合预期：{[entry.name for entry in entries]}",
            )
            root = entries[0]
            binary_name = "beehive.exe" if target_info["goos"] == "windows" else "beehive"
            server_binary = root / binary_name
            launchers = (target_info["launcher"], *target_info.get("extra_launchers", ()))
            for name in (*TOP_LEVEL_DOCUMENTS, binary_name, *launchers):
                check((root / name).is_file(), f"归档缺少 {name}")
            for name in WEB_REQUIRED_FILES:
                check((root / "web" / name).is_file(), f"归档的 Web 缺少 {name}")
            check(not list((root / "web").rglob("*.map")), "归档的 Web 含有 source map")
            if args.static_only:
                check(target_info["goos"] == "darwin", "--static-only 只用于 macOS 交叉构建归档")
                check_macho_architecture(server_binary, target_info["goarch"])
                check(
                    os.access(root / target_info["launcher"], os.X_OK),
                    f"启动脚本没有执行权限：{target_info['launcher']}",
                )
                print(f"静态检查通过：{archive.name}（目标 {args.target}；未运行二进制）")
                return 0
            read_version(root, args.version, args.commit, args.build_time, args.target)

            port = free_port()
            base = f"http://127.0.0.1:{port}"
            env = os.environ.copy()
            env.update(
                {
                    "BOOTSTRAP_ADMIN_EMAIL": "smoke@example.test",
                    "BOOTSTRAP_ADMIN_PASSWORD": "smoke-test-password-123",
                    "LOG_LEVEL": "info",
                }
            )
            command = launcher_command(root, "--listen", f"127.0.0.1:{port}")
            popen_options: dict[str, object] = {}
            if os.name != "nt":
                popen_options["start_new_session"] = True
            with log_path.open("wb") as log_file:
                process = subprocess.Popen(
                    command,
                    cwd=root,
                    stdout=log_file,
                    stderr=subprocess.STDOUT,
                    env=env,
                    **popen_options,
                )
            wait_for_health(base, process, timeout=60)
            check_web_page(base)
            for relative in ("data/.jwt_secret", "data/beecount.db", "data/.beehive.lock"):
                check((root / relative).is_file(), f"启动后缺少 {relative}")
            interactive_menu_smoke(root)
            interactive_start_smoke(root, server_binary)
        except Exception as exc:
            error = exc
        finally:
            stop_process(process, server_binary)

        if error is not None:
            print_log_tail(log_path)
            print(f"冒烟验证失败：{error}", file=sys.stderr)
            return 1

    print(f"冒烟验证通过：{archive.name}（版本 {args.version}，目标 {args.target}）")
    return 0


if __name__ == "__main__":
    sys.exit(main())
