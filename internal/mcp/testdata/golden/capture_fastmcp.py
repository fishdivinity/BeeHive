"""抓取上游 FastMCP 服务端（third_party/BeeCount-Cloud/src/mcp/server.py）的协议层 golden。

用法（工作区根）：
    python internal/mcp/testdata/golden/capture_fastmcp.py

只读上游源码，不启动数据库、不调用任何 tool 业务体。上游重依赖（fastapi/passlib/
pydantic_settings 等）未安装在抓包环境里，导入前用最小 stub 顶替；stub 只满足模块
导入期引用，不影响 FastMCP 的 schema 生成与协议处理。本机 mcp 版本写入 golden。

golden 是在 FastMCP StreamableHTTPASGIApp 上直接发送原始 HTTP 得到的（不含 PAT 中间件）。
"""
from __future__ import annotations

import asyncio
import importlib.metadata
import json
import sys
import types
from pathlib import Path

from typing import Any

ROOT = Path(__file__).resolve().parents[4]
UPSTREAM = ROOT / "third_party" / "BeeCount-Cloud"
OUT = Path(__file__).resolve().parent


def _stub_modules() -> None:
    sys.path.insert(0, str(UPSTREAM))

    # 缺失的可选依赖：仅让上游模块能被导入（tool 函数体不会执行）。
    for name in ["jwt", "passlib", "passlib.context", "pydantic_settings", "fastapi"]:
        sys.modules.setdefault(name, types.ModuleType(name))
    sys.modules["passlib.context"].CryptContext = object
    sys.modules["jwt"].encode = lambda *a, **k: "x"
    sys.modules["jwt"].decode = lambda *a, **k: {}

    class BaseSettings:
        def __init__(self, **kwargs: Any) -> None:
            for k, v in kwargs.items():
                setattr(self, k, v)
            self.model_fields_set = set(kwargs)

    sys.modules["pydantic_settings"].BaseSettings = BaseSettings
    sys.modules["pydantic_settings"].SettingsConfigDict = lambda **k: {}

    sec = types.ModuleType("src.security")
    sec.SCOPE_MCP_READ = "mcp:read"
    sec.SCOPE_MCP_WRITE = "mcp:write"
    sec.SCOPE_APP_WRITE = "app:write"
    sec._create_token = lambda *a, **k: "x"
    sec.looks_like_pat = lambda t: isinstance(t, str) and t.startswith("bcmcp_")
    sec.verify_pat_hash = lambda *a, **k: True
    sys.modules["src.security"] = sec

    la = types.ModuleType("src.ledger_access")
    la.list_accessible_ledgers = lambda *a, **k: []
    sys.modules["src.ledger_access"] = la

    routers = types.ModuleType("src.routers")
    routers.__path__ = []
    sys.modules["src.routers"] = routers
    rread = types.ModuleType("src.routers.read")
    rread.__path__ = []
    sys.modules["src.routers.read"] = rread
    shared = types.ModuleType("src.routers.read._shared")
    shared._is_ledger_deleted = lambda *a, **k: False
    sys.modules["src.routers.read._shared"] = shared

    cfg = types.ModuleType("src.config")

    class SimpleSettings:
        api_prefix = "/api/v1"
        attachment_max_upload_bytes = 64 * 1024 * 1024
        attachment_storage_dir = "/tmp/attachments"
        scheduler_timezone = ""
        cloud_timezone = ""
        jwt_secret = "x" * 40
        jwt_algorithm = "HS256"
        access_token_expire_minutes = 30
        database_url = "sqlite://"
        app_env = "development"
        cors_origins = "*"

    cfg.get_settings = lambda: SimpleSettings()
    sys.modules["src.config"] = cfg


async def main() -> None:
    _stub_modules()
    import httpx
    import mcp.server.fastmcp.server as fastmcp_server
    import src.mcp.server as upstream

    fsmcp = upstream.mcp
    fsmcp.streamable_http_app()
    app = fastmcp_server.StreamableHTTPASGIApp(fsmcp.session_manager)

    golden: dict[str, Any] = {
        "source": "third_party/BeeCount-Cloud/src/mcp/server.py",
        "mcp_version": importlib.metadata.version("mcp"),
        "pydantic_version": importlib.metadata.version("pydantic"),
        "cases": {},
    }
    base_headers = {
        "Content-Type": "application/json",
        "Accept": "application/json, text/event-stream",
    }

    async with fsmcp.session_manager.run():
        async with httpx.AsyncClient(
            transport=httpx.ASGITransport(app=app), base_url="http://golden.test"
        ) as client:

            async def call(
                case: str,
                method: str = "POST",
                path: str = "/mcp",
                payload: Any = None,
                headers: dict[str, str] | None = None,
                content: bytes | None = None,
                save_json: Any = None,
            ) -> httpx.Response:
                h = dict(base_headers)
                if headers is not None:
                    for k, v in headers.items():
                        if v is None:
                            h.pop(k, None)
                        else:
                            h[k] = v
                kwargs: dict[str, Any] = {"headers": h}
                if content is not None:
                    kwargs["content"] = content
                elif payload is not None:
                    kwargs["json"] = payload
                print("case", case, flush=True)
                try:
                    resp = await asyncio.wait_for(client.request(method, path, **kwargs), 8)
                except Exception as exc:  # 记录超时/异常，避免抓包脚本挂死
                    golden["cases"][case] = {"error": repr(exc)}
                    return None
                entry: dict[str, Any] = {
                    "http_status": resp.status_code,
                    "content_type": resp.headers.get("content-type"),
                    "allow": resp.headers.get("allow"),
                    "mcp_session_id": resp.headers.get("mcp-session-id"),
                    "body": resp.text,
                }
                try:
                    entry["json"] = resp.json()
                except ValueError:
                    entry["json"] = None
                golden["cases"][case] = entry
                if save_json is not None and entry["json"] is not None:
                    (OUT / save_json).write_text(
                        json.dumps(entry["json"], ensure_ascii=False, indent=2) + "\n",
                        encoding="utf-8",
                    )
                return resp

            def request(req_id: int, method: str, params: Any = None) -> dict[str, Any]:
                msg: dict[str, Any] = {"jsonrpc": "2.0", "id": req_id, "method": method}
                if params is not None:
                    msg["params"] = params
                return msg

            init_params: dict[str, Any] = {
                "protocolVersion": "2025-06-18",
                "capabilities": {},
                "clientInfo": {"name": "golden-capture", "version": "1.0"},
            }
            await call(
                "initialize_2025-06-18",
                payload=request(1, "initialize", init_params),
            )
            await call(
                "initialize_2025-03-26",
                payload=request(
                    1, "initialize", {**init_params, "protocolVersion": "2025-03-26"}
                ),
            )
            await call(
                "initialize_2025-11-25",
                payload=request(
                    1, "initialize", {**init_params, "protocolVersion": "2025-11-25"}
                ),
            )
            await call(
                "notifications_initialized",
                payload={"jsonrpc": "2.0", "method": "notifications/initialized"},
            )
            await call("ping", payload=request(2, "ping"))
            await call(
                "tools_list",
                payload=request(3, "tools/list"),
                save_json="tools_golden.json",
            )
            await call("resources_list", payload=request(4, "resources/list"))
            await call(
                "resources_templates_list", payload=request(5, "resources/templates/list")
            )
            await call("prompts_list", payload=request(6, "prompts/list"))
            await call(
                "prompts_get_monthly_review",
                payload=request(
                    7,
                    "prompts/get",
                    {
                        "name": "monthly_review",
                        "arguments": {"ledger_id": "L1", "period": "2026-12"},
                    },
                ),
            )
            await call(
                "prompts_get_import_statement",
                payload=request(
                    8,
                    "prompts/get",
                    {
                        "name": "import_statement",
                        "arguments": {"ledger_id": "ledger/中文"},
                    },
                ),
            )
            await call(
                "prompts_get_unknown",
                payload=request(9, "prompts/get", {"name": "nope", "arguments": {}}),
            )
            await call(
                "resources_read_unknown",
                payload=request(
                    10, "resources/read", {"uri": "beecount://attachments/missing"}
                ),
            )

            await call(
                "call_unknown_tool",
                payload=request(
                    20, "tools/call", {"name": "nope", "arguments": {}}
                ),
            )
            await call(
                "call_invalid_params",
                payload=request(
                    21,
                    "tools/call",
                    {"name": "list_transactions", "arguments": {"limit": "abc"}},
                ),
            )
            await call(
                "call_extra_field",
                payload=request(
                    22,
                    "tools/call",
                    {"name": "list_ledgers", "arguments": {"bogus": 1}},
                ),
            )
            await call(
                "call_missing_required",
                payload=request(
                    23,
                    "tools/call",
                    {"name": "get_transaction", "arguments": {}},
                ),
            )
            await call(
                "call_null_arguments",
                payload=request(24, "tools/call", {"name": "list_ledgers"}),
            )
            await call(
                "call_no_arguments_field",
                payload=request(25, "tools/call", {"name": "list_ledgers"}),
            )

            await call("unknown_method", payload=request(30, "foo/bar"))
            await call("bad_json", content=b"{bad")
            await call(
                "batch_request",
                payload=[request(31, "ping"), request(32, "tools/list")],
            )
            await call(
                "accept_json_only",
                payload=request(40, "ping"),
                headers={"Accept": "application/json"},
            )
            await call(
                "accept_sse_only",
                payload=request(41, "ping"),
                headers={"Accept": "text/event-stream"},
            )
            await call(
                "accept_missing",
                payload=request(42, "ping"),
                headers={"Accept": None},
            )
            await call(
                "accept_wildcard",
                payload=request(43, "ping"),
                headers={"Accept": "*/*"},
            )
            await call(
                "content_type_text_plain",
                payload=request(44, "ping"),
                headers={"Content-Type": "text/plain"},
            )
            await call(
                "content_type_missing",
                payload=request(45, "ping"),
                headers={"Content-Type": None},
            )
            await call(
                "protocol_header_unsupported",
                payload=request(46, "ping"),
                headers={"MCP-Protocol-Version": "1999-01-01"},
            )
            await call(
                "protocol_header_2025_06_18",
                payload=request(47, "ping"),
                headers={"MCP-Protocol-Version": "2025-06-18"},
            )

            await call("get_mcp", method="GET")
            await call(
                "get_mcp_accept_sse",
                method="GET",
                headers={"Accept": "text/event-stream"},
            )
            await call("delete_mcp", method="DELETE")
            await call(
                "delete_mcp_with_session",
                method="DELETE",
                headers={"Mcp-Session-Id": "bogus"},
            )
            await call("put_mcp", method="PUT", payload=request(48, "ping"))
            await call("get_unknown_path", method="GET", path="/other")
            await call(
                "post_with_query",
                payload=request(49, "ping"),
                path="/mcp?x=1",
            )

            # 结果封装形态（dict / list / 异常），用临时工具抓取 FastMCP 通用行为。
            from typing import Any as Any

            @fsmcp.tool()
            async def golden_echo(amount: float) -> dict[str, Any]:
                """Echo dict."""
                return {"b": 1, "a": amount}

            @fsmcp.tool()
            async def golden_list() -> list[dict[str, Any]]:
                """Echo list."""
                return [{"z": "中文"}, {"y": 2}]

            @fsmcp.tool()
            async def golden_fail() -> dict[str, Any]:
                """Fail."""
                raise ValueError("boom 中文")

            await call(
                "tool_result_dict",
                payload=request(
                    60,
                    "tools/call",
                    {"name": "golden_echo", "arguments": {"amount": 3}},
                ),
            )
            await call(
                "tool_result_list",
                payload=request(
                    61, "tools/call", {"name": "golden_list", "arguments": {}}
                ),
            )
            await call(
                "tool_result_error",
                payload=request(
                    62, "tools/call", {"name": "golden_fail", "arguments": {}}
                ),
            )

    (OUT / "wire_golden.json").write_text(
        json.dumps(golden, ensure_ascii=False, indent=2) + "\n", encoding="utf-8"
    )
    print(f"captured {len(golden['cases'])} cases with mcp {golden['mcp_version']}")


if __name__ == "__main__":
    asyncio.run(main())
