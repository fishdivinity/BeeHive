#!/usr/bin/env python3
"""Text-level preflight for a Web console static artifact directory.

This is NOT a browser check and does not build the Web console. It checks:
  1. index.html exists and is non-empty;
  2. local <script src> / <link href> / <img src> references resolve to files
     inside dist, matching directory-entry case exactly (so a Windows
     case-insensitive filesystem cannot hide an assets/App.js vs assets/app.js
     mismatch); protocol-relative //host/... refs are treated as external;
  3. the BeeHive Corresponding Source URL is present in the HTML or a built
     asset (needed for the AGPL §13 source entry in the deployed Web console).
Presence of the URL is only a heuristic: the footer/source entry must still be
confirmed visually in a browser, and the final preflight must run on the Linux /
case-sensitive storage where the artifact is deployed. Do not treat a Windows
exit 0 as Web artifact acceptance.

Exit codes: 0 = preflight passed; 1 = failed; 2 = usage error.
"""

from __future__ import annotations

import argparse
import os
import sys
from html.parser import HTMLParser
from pathlib import Path
from urllib.parse import unquote, urlsplit

TEXT_SUFFIXES = {".html", ".htm", ".js", ".mjs", ".css", ".json", ".txt", ".map"}
MAX_SCAN_BYTES = 40 * 1024 * 1024


class RefCollector(HTMLParser):
    def __init__(self) -> None:
        super().__init__()
        self.refs: list[tuple[str, str]] = []

    def handle_starttag(self, tag: str, attrs: list[tuple[str, str | None]]) -> None:
        wanted = {"script": "src", "link": "href", "img": "src"}.get(tag.lower())
        if not wanted:
            return
        for key, value in attrs:
            if key.lower() == wanted and value:
                self.refs.append((tag.lower(), value))


def local_ref_ok(ref: str) -> bool:
    trimmed = ref.strip()
    if trimmed.startswith("//"):
        return True  # 协议相对的外部 URL
    parsed = urlsplit(trimmed)
    if parsed.scheme or parsed.netloc:
        return True  # http(s)、data:、mailto:、blob: 等是外部或非文件引用
    if not parsed.path or trimmed.startswith("#"):
        return True
    return False


def resolve_case_exact(root: Path, url_path: str) -> tuple[bool, str]:
    """Resolve a URL path under root with exact directory-entry case matching."""
    decoded = unquote(url_path)
    if "\\" in decoded:
        return False, "backslash is not allowed in a local URL path"
    parts = [part for part in decoded.split("/") if part not in ("", ".")]
    current = root
    for part in parts:
        if part == "..":
            return False, "escapes artifact dir"
        try:
            names = os.listdir(current)
        except OSError:
            return False, "target missing"
        if part not in names:
            matches = [name for name in names if name.lower() == part.lower()]
            if matches:
                return False, f"case mismatch: expected {part!r}, found {matches[0]!r}"
            return False, "target missing"
        current = current / part
    if not current.is_file():
        return False, "target is not a file"
    return True, ""


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--dir", required=True, help="Web static artifact directory containing index.html")
    parser.add_argument(
        "--source-url",
        default="https://github.com/fishdivinity/BeeHive",
        help="AGPL §13 Corresponding Source URL expected in the artifact (default: %(default)s)",
    )
    args = parser.parse_args(argv)

    root = Path(args.dir).resolve()
    if not root.is_dir():
        print(f"ERROR: static artifact directory not found: {root}", file=sys.stderr)
        return 2
    index = root / "index.html"
    if not index.is_file() or index.stat().st_size == 0:
        print(f"ERROR: {index} is missing or empty", file=sys.stderr)
        return 1

    errors: list[str] = []
    html = index.read_text(encoding="utf-8", errors="replace")
    collector = RefCollector()
    collector.feed(html)
    for tag, ref in collector.refs:
        if local_ref_ok(ref):
            continue
        url_path = urlsplit(ref.strip()).path
        ok, reason = resolve_case_exact(root, url_path)
        if not ok:
            errors.append(f"{tag} ref {reason}: {ref}")

    source_url = args.source_url.rstrip("/")
    found_source = False
    scanned = 0
    files = sorted(p for p in root.rglob("*") if p.is_file() and p.suffix.lower() in TEXT_SUFFIXES)
    for path in files:
        try:
            size = path.stat().st_size
        except OSError:
            continue
        if size > MAX_SCAN_BYTES:
            continue
        scanned += 1
        try:
            text = path.read_text(encoding="utf-8", errors="replace")
        except OSError:
            continue
        if source_url in text or source_url.replace("https://", "") in text:
            found_source = True
            break
    if not found_source:
        errors.append(
            f"source URL {source_url!r} not found in index.html or {scanned} built asset(s): "
            "add the AGPL §13 footer/About source link to the Web build and rebuild"
        )

    # 上游派生产物会携带 UPSTREAM-* 文件：许可、第三方声明、修订与本地构建补丁
    # 必须齐备，并同时提供上游源码入口。
    upstream_license = root / "UPSTREAM-LICENSE"
    if upstream_license.is_file():
        for name in (
            "UPSTREAM-THIRD-PARTY-NOTICES.md",
            "UPSTREAM-REVISION.txt",
            "UPSTREAM-BUILD-PATCH.diff",
        ):
            if not (root / name).is_file() or (root / name).stat().st_size == 0:
                errors.append(f"missing or empty upstream metadata file: {name}")
        upstream_url = "https://github.com/TNT-Likely/BeeCount-Cloud"
        upstream_found = any(
            upstream_url in p.read_text(encoding="utf-8", errors="replace")
            for p in files
            if p.stat().st_size <= MAX_SCAN_BYTES
        )
        if not upstream_found:
            errors.append(
                f"upstream source URL {upstream_url!r} not found in upstream-derived artifact; "
                "add the upstream source link alongside the BeeHive entry"
            )

    if errors:
        for error in errors:
            print(f"ERROR: {error}")
        print(f"FAIL: Web static preflight for {root}")
        return 1
    print(f"OK: index.html present, local refs resolve case-exactly, source URL found in {root} ({scanned} text assets scanned)")
    print("NOTE: text-level check only; run this preflight on the final Linux/case-sensitive artifact and confirm the visible footer/link in a browser before release.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
