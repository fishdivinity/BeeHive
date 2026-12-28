#!/usr/bin/env python3
"""独立 Python oracle Golden 生成脚本（API / 持久化双实现对拍）。

运行（仓库根目录）：
    python scripts/qa/gen_parity_goldens.py

- 参考实现解释器：CPython 3.13.17（Windows, 64-bit；输出期望值与 Go 测试中的硬编码 Golden 对齐）。
- 仅使用标准库（json/hashlib）；期望值由 `json.dumps` / `json.loads` / sha256
  独立计算，不读取 Go 代码或 Go 输出。
- 覆盖：sync push payload、write 创建/PATCH 附件、/sync/full content、admin
  upload-snapshot（带/不带 content）、upload-db metadata、restore 投影/change_log、
  审计 metadata、MCP request_hash/plan/results/error/state/metadata。
- 比较口径：数据库 JSON 列按语义对拍（仅允许 allowlist 登记的对象键序差异，仍严格
  区分 int/float/null/缺键/数组顺序）；文件/checksum/size、排序 JSON、/sync/full
  内嵌 content、write 附件重编码等硬项逐字节对齐本脚本 oracle。
"""

from __future__ import annotations

import hashlib
import json
import sys
from pathlib import Path

# Windows 控制台默认代码页可能非 UTF-8；显式 UTF-8 输出便于逐字比对中文/转义。
if hasattr(sys.stdout, "reconfigure"):
    sys.stdout.reconfigure(encoding="utf-8")


def dump_ascii(value: object) -> str:
    """SQLAlchemy JSON 列默认 json.dumps：ensure_ascii=True、", "/": "。"""
    return json.dumps(value, ensure_ascii=True)


def dump_utf8(value: object) -> str:
    """显式 ensure_ascii=False 的文件/内嵌 content 落盘。"""
    return json.dumps(value, ensure_ascii=False)


def dump_sorted(value: object) -> str:
    """显式 sort_keys=True, ensure_ascii=False 的文件字节。"""
    return json.dumps(value, ensure_ascii=False, sort_keys=True)


def digest(text: str) -> tuple[str, int]:
    raw = text.encode("utf-8")
    return hashlib.sha256(raw).hexdigest(), len(raw)


def file_sha256(path: Path) -> str:
    return hashlib.sha256(path.read_bytes()).hexdigest()


def main() -> int:
    here = Path(__file__).resolve()
    vectors = here.parent.parent.parent / "internal" / "pyjson" / "testdata" / "vectors.json"
    manifest = vectors.with_name("manifest.json")

    print(f"python_version={sys.version}")
    print(f"vectors_sha256={file_sha256(vectors)}")
    if manifest.exists():
        meta = json.loads(manifest.read_text(encoding="utf-8"))
        print(
            f"pyjson_manifest=count:{meta.get('count')} vectors_sha256:{meta.get('vectors_sha256')}"
        )

    # ---- 1) sync push payload（JSON 列，默认 ensure_ascii=True）----
    sync_payload = {
        "syncId": "tx-sync-1",
        "type": "expense",
        "amount": 12,
        "startDay": 5,
        "ratio": 1.5,
        "happenedAt": "2026-01-02T03:03:05+00:00",
        "note": "中文<&>",
        "excludeFromStats": True,
        "excludeFromBudget": False,
        "attachments": [{"cloudFileId": "f1", "sizeBytes": 123, "ratio": 1.5}],
        "count": 7,
        "big": 9007199254740993,
    }
    print("SYNC_PAYLOAD=" + dump_ascii(sync_payload))
    print(
        "SYNC_PROJECTION_ATTACHMENTS="
        + dump_ascii([{"cloudFileId": "f1", "sizeBytes": 123, "ratio": 1.5}])
    )

    # ---- 2) write create/PATCH 未触碰附件（附件内层键序保持请求顺序）----
    write_attachments = [
        {"cloudFileId": "f1", "sizeBytes": 123, "ratio": 1.5, "note": "中文"}
    ]
    print("WRITE_ATTACHMENTS_JSON=" + dump_ascii(write_attachments))

    def write_wire(note: str, with_account_nulls: bool) -> dict:
        item = {
            "syncId": "TX",
            "type": "expense",
            "amount": 12.0,
            "happenedAt": "2026-01-02T03:04:05+00:00",
            "excludeFromStats": False,
            "excludeFromBudget": False,
            "note": note,
            "attachments": write_attachments,
            "createdByUserId": "USER",
            "updatedByUserId": "USER",
            "tags": "",
            "tagIds": [],
        }
        if with_account_nulls:
            item.update(
                {
                    "fromAccountId": None,
                    "fromAccountName": None,
                    "toAccountId": None,
                    "toAccountName": None,
                }
            )
        return item

    print("WRITE_CREATE_WIRE=" + dump_ascii(write_wire("午餐<&>", True)))
    print("WRITE_PATCH_WIRE=" + dump_ascii(write_wire("改<&>", True)))
    write_idem = {
        "ledger_id": "L01",
        "base_change_id": 0,
        "new_change_id": 2,
        "server_timestamp": "2026-01-02T03:04:05+00:00",
        "idempotency_replayed": False,
        "entity_id": "TX",
    }
    print("WRITE_IDEMPOTENCY_RESPONSE=" + dump_ascii(write_idem))

    # ---- 3) /sync/full 内嵌 content（snapshot_builder 插入序 + ensure_ascii=False）----
    full_snapshot = {
        "ledgerSyncId": "LEF",
        "ledgerName": "日常账本",
        "currency": "CNY",
        "monthStartDay": 1,
        "count": 1,
        "items": [
            {
                "syncId": "TX",
                "type": "expense",
                "amount": 12.0,
                "happenedAt": "2026-01-02T03:03:05+00:00",
                "excludeFromStats": False,
                "excludeFromBudget": False,
                "note": "午餐<&>",
                "categoryId": "CAT",
                "categoryName": "餐饮",
                "categoryKind": "expense",
                "accountId": "ACC",
                "accountName": "现金",
                "tags": "午餐",
                "tagIds": ["TAG"],
                "attachments": write_attachments,
                "createdByUserId": "USER",
            }
        ],
        "accounts": [
            {
                "syncId": "ACC",
                "name": "现金",
                "type": "cash",
                "currency": "CNY",
                "initialBalance": 100.0,
                "hidden": False,
            }
        ],
        "categories": [
            {
                "syncId": "CAT",
                "name": "餐饮",
                "kind": "expense",
                "level": 1,
                "sortOrder": 1,
            }
        ],
        "tags": [{"syncId": "TAG", "name": "午餐", "color": "#FF0000"}],
        "budgets": [
            {
                "syncId": "BUD",
                "ledgerSyncId": "LEF",
                "type": "total",
                "amount": 1000.0,
                "period": "monthly",
                "startDay": 1,
                "enabled": True,
            }
        ],
    }
    print("SYNC_FULL_CONTENT=" + dump_utf8(full_snapshot))

    # ---- 4.1 admin upload-snapshot 带 content（ordered + 排序文件字节）----
    content_obj = {
        "items": [
            {
                "syncId": "tx-r",
                "amount": 12.5,
                "attachments": [{"cloudFileId": "f1", "sizeBytes": 123}],
            }
        ],
        "count": 1,
    }
    content_text = dump_utf8(content_obj)
    payload = {"content": content_text, "extra": {"z": 1, "a": [2.5, 3]}}
    metadata_req = {"m": 2, "f": 1.5, "note": "n2", "zh": "中文"}
    metadata_obj = dict(metadata_req)
    metadata_obj["note"] = "备注<&>"
    normalized = dict(payload)
    payload_metadata = {}
    payload_metadata.update(metadata_obj)
    normalized["metadata"] = payload_metadata
    uploaded_file = dump_sorted(normalized)
    uploaded_sha, uploaded_size = digest(uploaded_file)
    print("ADMIN_UPLOAD_CONTENT_JSON=" + dump_utf8(content_obj))
    print("ADMIN_UPLOAD_FILE=" + uploaded_file)
    print(f"ADMIN_UPLOAD_SHA256={uploaded_sha}")
    print(f"ADMIN_UPLOAD_SIZE={uploaded_size}")
    print("ADMIN_UPLOAD_SNAPSHOT_JSON=" + dump_utf8(normalized))
    print("ADMIN_UPLOAD_METADATA_JSON=" + dump_ascii(metadata_obj))

    # ---- 4.2 upload-snapshot 无 content（包装）----
    wrap_norm = {
        "content": json.dumps({"a": 1}, ensure_ascii=False),
        "metadata": {"m": 2, "note": "n2"},
    }
    wrap_file = dump_sorted(wrap_norm)
    wrap_sha, wrap_size = digest(wrap_file)
    print("ADMIN_WRAP_FILE=" + wrap_file)
    print(f"ADMIN_WRAP_SHA256={wrap_sha}")
    print(f"ADMIN_WRAP_SIZE={wrap_size}")
    print("ADMIN_WRAP_METADATA_JSON=" + dump_ascii(wrap_norm["metadata"]))

    # ---- 4.3 upload-db metadata（order 保留 + ensure_ascii=True）----
    db_metadata = {"k": 3, "ratio": 1.5, "zh": "中文", "note": "db备注<&>"}
    print("ADMIN_UPLOAD_DB_METADATA_JSON=" + dump_ascii(db_metadata))

    # ---- 4.4 restore：change_log 默认确保 ascii；投影附件内层有序 int ----
    restore_content_obj = {
        "ledgerSyncId": "EXT-R",
        "ledgerName": "恢复账本",
        "currency": "CNY",
        "monthStartDay": 1,
        "count": 1,
        "items": [
            {
                "syncId": "tx-r",
                "type": "expense",
                "amount": 12.5,
                "happenedAt": "2026-01-02T03:04:05+00:00",
                "excludeFromStats": False,
                "excludeFromBudget": False,
                "note": "恢复<&>",
                "attachments": [{"cloudFileId": "f1", "sizeBytes": 123}],
                "txIndex": 2,
                "createdByUserId": "u-1",
            }
        ],
        "accounts": [],
        "categories": [],
        "tags": [],
        "budgets": [],
    }
    restore_norm = {
        "content": dump_utf8(restore_content_obj),
        "metadata": {"source": "test"},
    }
    print("ADMIN_RESTORE_UPLOAD_SNAPSHOT=" + dump_utf8(restore_norm))
    print("ADMIN_RESTORE_CHANGE_PAYLOAD=" + dump_ascii(restore_norm))
    print(
        "ADMIN_RESTORE_ATTACHMENTS_JSON="
        + dump_ascii([{"cloudFileId": "f1", "sizeBytes": 123}])
    )

    # ---- 4.5 审计 metadata（DB JSON 列；对象键序 allowlist，int 严格）----
    print(
        "AUDIT_UPLOAD_SNAPSHOT_TEMPLATE="
        + dump_ascii(
            {
                "ledgerId": "EXT-R",
                "artifactId": "ARTIFACT_ID",
                "snapshotId": "SNAPSHOT_ID",
                "size": uploaded_size,
            }
        )
    )
    print(
        "AUDIT_WRAP_TEMPLATE="
        + dump_ascii(
            {
                "ledgerId": "EXT-中文",
                "artifactId": "ARTIFACT_ID",
                "snapshotId": "SNAPSHOT_ID",
                "size": wrap_size,
            }
        )
    )
    print(
        "AUDIT_UPLOAD_DB_TEMPLATE="
        + dump_ascii(
            {
                "ledgerId": "EXT-P",
                "artifactId": "ARTIFACT_ID",
                "size": len("SQLiteDB-中文<&>".encode("utf-8")),
            }
        )
    )

    # ---- 5) MCP create_transaction（Pydantic 默认值 + schema number 转 float）----
    raw_tx = {
        "amount": 12.0,
        "tx_type": "expense",
        "category": None,
        "account": None,
        "happened_at": "2026-01-02T03:04:05+00:00",
        "note": "午餐<&>",
        "tags": None,
        "currency": None,
        "attachments": None,
        "category_id": None,
        "account_id": None,
        "from_account_id": None,
        "to_account_id": None,
        "from_account": None,
        "to_account": None,
        "native_amount": None,
        "exclude_from_stats": False,
        "exclude_from_budget": False,
    }
    mcp_request = {
        "transactions": [raw_tx],
        "ledger_id": "LM1",
        "time_zone": None,
        "single": True,
    }
    canonical = json.dumps(
        mcp_request,
        sort_keys=True,
        separators=(",", ":"),
        ensure_ascii=False,
        default=str,
    )
    print("MCP_REQUEST_CANONICAL=" + canonical)
    print("MCP_REQUEST_HASH=" + hashlib.sha256(canonical.encode("utf-8")).hexdigest())
    step_body = {
        "base_change_id": 0,
        "tx_type": "expense",
        "amount": 12.0,
        "happened_at": "2026-01-02T03:04:05+00:00",
        "note": "午餐<&>",
        "exclude_from_stats": False,
        "exclude_from_budget": False,
        "tags": ["MCP"],
        "tag_ids": ["TAG_ID"],
    }
    step = {"method": "POST", "path": "/api/v1/write/ledgers/LM1/transactions", "body": step_body}
    print("MCP_PLAN=" + dump_ascii([step]))
    mcp_result = {
        "ledger_id": "LM1",
        "base_change_id": 0,
        "new_change_id": 3,
        "server_timestamp": "2026-01-02T03:04:05+00:00",
        "idempotency_replayed": False,
        "entity_id": "TX_ID",
    }
    print("MCP_RESULTS=" + dump_ascii([mcp_result]))
    print(
        "MCP_ERROR="
        + dump_ascii({"step": 0, "code": "HTTP_400", "retryable": False})
    )
    print(
        "MCP_SOURCE_METADATA="
        + dump_ascii({"order_id": "ord-1", "row_number": 7})
    )
    print(
        "MCP_STATE_RULE_FRAGMENTS="
        + json.dumps(
            {
                "interval": 3,
                "transaction.amount": 100.0,
                "next_index": 0,
                "executed_count": 0.0,
                "name": "租金<&>",
            },
            ensure_ascii=True,
        )
    )
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
