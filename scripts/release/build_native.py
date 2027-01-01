#!/usr/bin/env python3
"""构建单个免安装原生发布压缩包。

从当前提交的源码构建一个目标平台的 beehive 二进制，把发布工作流准备
好的 Web 静态产物、启动脚本、README 与许可文件一起装入压缩包。Web 不在
这里构建；输入目录必须已经带有上游许可与版本元数据。
"""

from __future__ import annotations

import argparse
import os
import re
import shutil
import subprocess
import sys
import tarfile
import zipfile
from pathlib import Path

from targets import TARGETS, WEB_REQUIRED_FILES

# GitHub Windows runner 的重定向输出使用 cp1252；显式 UTF-8，避免中文提示触发编码错误。
for _stream in (sys.stdout, sys.stderr):
    if hasattr(_stream, "reconfigure"):
        try:
            _stream.reconfigure(encoding="utf-8")
        except ValueError:
            pass

VERSION_PATTERN = re.compile(r"^\d+\.\d+\.\d+(?:-alpha\.\d+)?$")
TOP_LEVEL_DOCUMENTS = ("README.md", "LICENSE", "THIRD_PARTY_LICENSES.md")
EXECUTABLE_NAMES = {"beehive", "beehive.exe", "beehive.sh"}


def require(condition: bool, message: str) -> None:
    if not condition:
        raise SystemExit(f"错误：{message}")


def check_web_dir(web_dir: Path) -> None:
    require(web_dir.is_dir(), f"Web 产物目录不存在：{web_dir}")
    for name in WEB_REQUIRED_FILES:
        require((web_dir / name).is_file(), f"Web 产物缺少 {name}：{web_dir}")
    for map_file in web_dir.rglob("*.map"):
        require(False, f"Web 产物包含不应发布的 source map：{map_file}")


def target_launchers(target: str) -> tuple[str, ...]:
    info = TARGETS[target]
    return (info["launcher"], *info.get("extra_launchers", ()))


def build_binary(repo_root: Path, top: Path, target: str, version: str, commit: str, build_time: str) -> None:
    target_info = TARGETS[target]
    binary_name = "beehive.exe" if target_info["goos"] == "windows" else "beehive"
    output = top / binary_name
    env = os.environ.copy()
    env.update(
        {
            "CGO_ENABLED": "0",
            "GOOS": target_info["goos"],
            "GOARCH": target_info["goarch"],
        }
    )
    ldflags = " ".join(
        (
            "-s",
            "-w",
            "-buildid=",
            f"-X main.version={version}",
            f"-X main.commit={commit[:7]}",
            f"-X main.buildTime={build_time}",
        )
    )
    command = [
        "go",
        "build",
        "-trimpath",
        "-buildvcs=false",
        "-ldflags",
        ldflags,
        "-o",
        str(output),
        "./cmd/beehive",
    ]
    try:
        subprocess.run(command, cwd=repo_root, env=env, check=True)
    except subprocess.CalledProcessError as exc:
        raise SystemExit(f"错误：go build 失败（退出码 {exc.returncode}）") from exc


def write_launcher(template: Path, destination: Path, windows: bool) -> None:
    text = template.read_text(encoding="utf-8").replace("\r\n", "\n").replace("\r", "\n")
    if windows:
        text = text.replace("\n", "\r\n")
        destination.write_bytes(text.encode("utf-8"))
        destination.chmod(0o644)
    else:
        destination.write_bytes(text.encode("utf-8"))
        destination.chmod(0o755)


def archive_mode(path: Path) -> int:
    if path.is_dir():
        return 0o755
    if path.name in EXECUTABLE_NAMES:
        return 0o755
    return 0o644


def archive_entries(top: Path) -> list[Path]:
    children = sorted(top.rglob("*"), key=lambda item: item.relative_to(top).as_posix())
    return [top, *children]


def entry_arcname(top: Path, entry: Path) -> str:
    if entry == top:
        return top.name
    return f"{top.name}/{entry.relative_to(top).as_posix()}"


def write_tar(archive: Path, top: Path) -> None:
    with tarfile.open(archive, "w:gz", compresslevel=6) as handle:
        for entry in archive_entries(top):
            info = handle.gettarinfo(str(entry), arcname=entry_arcname(top, entry))
            info.uid = 0
            info.gid = 0
            info.uname = ""
            info.gname = ""
            info.mode = archive_mode(entry)
            if entry.is_file():
                with entry.open("rb") as source:
                    handle.addfile(info, source)
            else:
                handle.addfile(info)


def write_zip(archive: Path, top: Path) -> None:
    with zipfile.ZipFile(archive, "w", compression=zipfile.ZIP_DEFLATED, compresslevel=6) as handle:
        for entry in archive_entries(top):
            arcname = entry_arcname(top, entry)
            if entry.is_dir():
                info = zipfile.ZipInfo(f"{arcname}/", date_time=(1980, 1, 1, 0, 0, 0))
                info.external_attr = (0o755 << 16) | 0x10
                handle.writestr(info, b"")
                continue
            info = zipfile.ZipInfo(arcname, date_time=(1980, 1, 1, 0, 0, 0))
            info.external_attr = (archive_mode(entry) & 0xFFFF) << 16
            info.compress_type = zipfile.ZIP_DEFLATED
            handle.writestr(info, entry.read_bytes(), compress_type=zipfile.ZIP_DEFLATED, compresslevel=6)


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--target", required=True, choices=sorted(TARGETS))
    parser.add_argument("--version", required=True)
    parser.add_argument("--commit", required=True)
    parser.add_argument("--build-time", required=True)
    parser.add_argument("--web-dir", required=True, help="已构建的 Web 静态产物目录")
    parser.add_argument("--out-dir", required=True)
    args = parser.parse_args(argv)

    repo_root = Path(__file__).resolve().parents[2]
    version = args.version.strip()
    commit = args.commit.strip()
    build_time = args.build_time.strip()
    require(bool(VERSION_PATTERN.fullmatch(version)), f"版本标签格式不合法：{version}")
    require(len(commit) >= 7, "commit 长度不足")
    require(bool(build_time), "build time 不能为空")
    version_file = (repo_root / "internal/buildinfo/VERSION").read_text(encoding="utf-8").strip()
    require(version == version_file, f"版本标签 {version} 与版本文件 {version_file} 不一致")

    web_dir = Path(args.web_dir).resolve()
    out_dir = Path(args.out_dir).resolve()
    check_web_dir(web_dir)
    for name in TOP_LEVEL_DOCUMENTS:
        require((repo_root / name).is_file(), f"缺少文件：{repo_root / name}")

    for name in target_launchers(args.target):
        template = repo_root / "scripts/release/templates" / name
        require(template.is_file(), f"缺少启动脚本模板：{template}")

    root_name = f"beehive-{version}-{args.target}"
    archive_name = f"{root_name}.{TARGETS[args.target]['extension']}"
    out_dir.mkdir(parents=True, exist_ok=True)
    archive = out_dir / archive_name

    staging = out_dir / f".staging-{os.getpid()}"
    shutil.rmtree(staging, ignore_errors=True)
    staging.mkdir()
    try:
        top = staging / root_name
        top.mkdir()
        build_binary(repo_root, top, args.target, version, commit, build_time)
        shutil.copytree(web_dir, top / "web", copy_function=shutil.copy2)
        for name in TOP_LEVEL_DOCUMENTS:
            shutil.copy2(repo_root / name, top / name)
        for name in target_launchers(args.target):
            template = repo_root / "scripts/release/templates" / name
            if name.endswith(".ps1"):
                shutil.copyfile(template, top / name)
            else:
                write_launcher(template, top / name, TARGETS[args.target]["goos"] == "windows")

        if archive_name.endswith(".zip"):
            write_zip(archive, top)
        else:
            write_tar(archive, top)
    finally:
        shutil.rmtree(staging, ignore_errors=True)

    print(f"已生成 {archive}（{archive.stat().st_size} 字节）")
    return 0


if __name__ == "__main__":
    sys.exit(main())
