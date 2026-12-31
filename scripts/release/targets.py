"""原生发布包的目标平台元数据。"""

from __future__ import annotations

TARGETS = {
    "linux-amd64": {
        "goos": "linux",
        "goarch": "amd64",
        "extension": "tar.gz",
        "launcher": "beehive.sh",
    },
    "linux-arm64": {
        "goos": "linux",
        "goarch": "arm64",
        "extension": "tar.gz",
        "launcher": "beehive.sh",
    },
    "windows-amd64": {
        "goos": "windows",
        "goarch": "amd64",
        "extension": "zip",
        "launcher": "beehive.cmd",
        "extra_launchers": ("beehive.ps1",),
    },
    "macos-amd64": {
        "goos": "darwin",
        "goarch": "amd64",
        "extension": "tar.gz",
        "launcher": "beehive.sh",
    },
    "macos-arm64": {
        "goos": "darwin",
        "goarch": "arm64",
        "extension": "tar.gz",
        "launcher": "beehive.sh",
    },
}

WEB_REQUIRED_FILES = (
    "index.html",
    "UPSTREAM-LICENSE",
    "UPSTREAM-THIRD-PARTY-NOTICES.md",
    "UPSTREAM-REVISION.txt",
    "UPSTREAM-BUILD-PATCH.diff",
)
