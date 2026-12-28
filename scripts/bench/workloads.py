"""六类 benchmark workload 的确定性请求构造、轻量校验与状态指纹。"""
from __future__ import annotations

import hashlib
import json
import math
import sys
from datetime import datetime, timedelta
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import common  # noqa: E402
import seed  # noqa: E402

W = {w["id"]: w for w in common.load_manifest()["workloads"]}


def _json(obj) -> bytes:
    return json.dumps(obj, ensure_ascii=False, separators=(",", ":")).encode("utf-8")


def _h(key: str) -> int:
    return int.from_bytes(hashlib.sha256(key.encode("utf-8")).digest()[:8], "big")


def _push_body(seq: int, manifest: dict, device_id: str) -> dict:
    wl = W["sync_push"]
    params = wl["params"]
    n = int(params["changes_per_request"])
    cat = seed.catalog(manifest)
    cats = {c["syncId"]: c for c in cat["categories"]}
    base = datetime.fromisoformat(params["happened_at_base"].replace("Z", "+00:00"))
    step = int(params["happened_at_step_minutes"])
    changes = []
    for j in range(n):
        kind = "income" if j % 5 == 0 else "expense"
        if kind == "expense":
            cat_id = f"cat-r{(seq + j) % 16:02d}"
        else:
            cat_id = f"cat-r{16 + ((seq + j) % 4):02d}"
        c = cats[cat_id]
        # 部分行用子分类，和 seed 数据一样覆盖树形分类
        if (seq + j) % 3 == 0:
            side = "expense" if kind == "expense" else "income"
            cands = [x for x in cat["categories"] if x["parentSyncId"] == cat_id and x["kind"] == side]
            if cands:
                c = cands[(seq + j) % len(cands)]
        happened = base + timedelta(minutes=step * (seq * n + j))
        sync_id = f"bench-push-{seq:04d}-{j:02d}"
        hv = _h(f"push:{seq}:{j}")
        amount = round(10.0 + (hv % 9000) / 100.0, 2)
        payload = {
            "syncId": sync_id,
            "type": kind,
            "amount": amount,
            "happenedAt": happened.isoformat(),
            "note": f"bench push {seq}-{j} <&>",
            "categoryId": c["syncId"],
            "categoryName": c["name"],
            "categoryKind": c["kind"],
            "accountId": "acc-01",
            "accountName": "Bank CNY",
            "tagIds": ["tag-00"],
            "tags": "Tag 00",
            "excludeFromStats": False,
            "excludeFromBudget": False,
        }
        changes.append(
            {
                "entity_type": "transaction",
                "entity_sync_id": sync_id,
                "action": "upsert",
                "payload": payload,
                "updated_at": happened.isoformat(),
                "scope": "ledger",
                "ledger_id": manifest["seed"]["ledger_id"],
            }
        )
    return {"device_id": device_id, "return_results": False, "changes": changes}


def _write_batch_body(seq: int, manifest: dict) -> dict:
    ledger_id = manifest["seed"]["ledger_id"]
    base = datetime.fromisoformat(W["write_batch_rename"]["params"]["batch_happened_at_base"].replace("Z", "+00:00"))
    step = int(W["write_batch_rename"]["params"]["batch_happened_at_step_minutes"])
    items = []
    for j in range(int(W["write_batch_rename"]["params"]["batch_items"])):
        hv = _h(f"write:{seq}:{j}")
        kind = "income" if j == 4 else "expense"
        if kind == "expense":
            cat_id = f"cat-r{8 + ((seq + j) % 8):02d}"
        else:
            cat_id = f"cat-r{16 + ((seq + j) % 4):02d}"
        happened = base + timedelta(minutes=step * (seq * 5 + j))
        item = {
            "tx_type": kind,
            "amount": round(5.0 + (hv % 5000) / 100.0, 2),
            "happened_at": happened.isoformat(),
            "note": f"bench write {seq}-{j} <&>",
            "category_id": cat_id,
            "account_id": "acc-01",
            "tag_ids": ["tag-10", f"tag-{11 + ((seq + j) % 9):02d}"],
            "exclude_from_stats": False,
            "exclude_from_budget": False,
        }
        items.append(item)
    return {"base_change_id": 0, "transactions": items, "auto_ai_tag": False, "locale": "en"}


def build_requests(class_id: str, count: int, scale: int, manifest: dict, device_id: str) -> list[dict]:
    """构造 seq=0..count-1 的请求列表；请求体在计时前序列化。"""
    ledger_id = manifest["seed"]["ledger_id"]
    out = []
    for seq in range(int(count)):
        req = {"class": class_id, "seq": seq, "method": "GET", "path": "", "body": None, "meta": {}}
        if class_id == "sync_push":
            req.update({"method": "POST", "path": "/api/v1/sync/push", "body": _json(_push_body(seq, manifest, device_id))})
            req["meta"] = {"batch_size": int(W["sync_push"]["params"]["changes_per_request"])}
        elif class_id == "sync_full":
            req.update({"method": "GET", "path": f"/api/v1/sync/full?ledger_id={ledger_id}"})
            req["meta"] = {"scale": int(scale)}
        elif class_id == "write_batch_rename":
            cycle = seq % 10
            if cycle in W["write_batch_rename"]["params"]["batch_positions"]:
                req.update(
                    {
                        "method": "POST",
                        "path": f"/api/v1/write/ledgers/{ledger_id}/transactions/batch",
                        "body": _json(_write_batch_body(seq, manifest)),
                    }
                )
                req["meta"] = {"kind": "batch", "items": int(W["write_batch_rename"]["params"]["batch_items"])}
            elif cycle in W["write_batch_rename"]["params"]["category_rename_positions"]:
                ordinal = (seq // 10) * 2 + (cycle - 6)
                target = f"cat-r{ordinal % 8:02d}"
                req.update(
                    {
                        "method": "PATCH",
                        "path": f"/api/v1/write/ledgers/{ledger_id}/categories/{target}",
                        "body": _json({"base_change_id": 0, "name": f"Renamed Cat {ordinal:03d}"}),
                    }
                )
                req["meta"] = {"kind": "category_rename", "target": target, "ordinal": ordinal}
            else:
                ordinal = (seq // 10) * 2 + (cycle - 8)
                target = f"tag-{ordinal % 8:02d}"
                req.update(
                    {
                        "method": "PATCH",
                        "path": f"/api/v1/write/ledgers/{ledger_id}/tags/{target}",
                        "body": _json({"base_change_id": 0, "name": f"Renamed Tag {ordinal:03d}"}),
                    }
                )
                req["meta"] = {"kind": "tag_rename", "target": target, "ordinal": ordinal}
        elif class_id == "stats_aggregate":
            endpoints = W["stats_aggregate"]["params"]["endpoints"]
            req.update({"method": "GET", "path": endpoints[seq % len(endpoints)]})
            req["meta"] = {"sub_endpoint": endpoints[seq % len(endpoints)]}
        elif class_id == "csv_export":
            params = W["csv_export"]["params"]
            path = (
                f"/api/v1/read/workspace/transactions.csv?ledger_id={ledger_id}&lang={params['lang']}"
                f"&tz_offset_minutes={params['tz_offset_minutes']}&date_from={params['date_from']}&date_to={params['date_to']}"
            )
            req.update({"method": "GET", "path": path, "meta": {"scale": int(scale)}})
        elif class_id == "paged_read":
            fracs = W["paged_read"]["params"]["offset_fractions"]
            frac = float(fracs[seq % len(fracs)])
            offset = int(math.floor(int(scale) * frac))
            limit = int(W["paged_read"]["params"]["limit"])
            req.update(
                {
                    "method": "GET",
                    "path": f"/api/v1/read/workspace/transactions?ledger_id={ledger_id}&limit={limit}&offset={offset}",
                    "meta": {"offset": offset, "limit": limit, "scale": int(scale)},
                }
            )
        else:
            raise ValueError(f"unknown workload {class_id}")
        out.append(req)
    return out


def quick_validate(class_id: str, status: int, headers: dict, body: bytes, req: dict) -> tuple[bool, str, object]:
    """计时线程里的轻量校验（语义全量比对在 equivalence 阶段单独执行）。"""
    if status != 200:
        preview = (body or b"")[:300].decode("utf-8", "replace")
        return False, f"HTTP {status}: {preview}", None
    if class_id == "csv_export":
        if not body.startswith(b"\xef\xbb\xbf") or len(body) < 16:
            return False, "CSV missing BOM or too short", None
        return True, "", None
    if class_id == "sync_full":
        if not body.lstrip().startswith(b"{") or b'"snapshot"' not in body:
            return False, "full snapshot response missing snapshot field", None
        return True, "", None
    try:
        parsed = json.loads(body.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        return False, f"invalid JSON response: {exc}", None
    if not isinstance(parsed, dict):
        return False, "JSON response is not object", None
    if "error" in parsed and "detail" in parsed:
        return False, f"error envelope: {str(parsed)[:200]}", parsed
    meta = req.get("meta") or {}
    if class_id == "sync_push":
        if int(parsed.get("accepted", -1)) != int(meta.get("batch_size", -1)):
            return False, f"accepted={parsed.get('accepted')} expected {meta.get('batch_size')}", parsed
        if int(parsed.get("rejected", -1)) != 0 or int(parsed.get("conflict_count", 0)) != 0:
            return False, f"rejected/conflict: {parsed.get('rejected')}/{parsed.get('conflict_count')}", parsed
    elif class_id == "write_batch_rename":
        kind = meta.get("kind")
        if kind == "batch":
            ids = parsed.get("created_sync_ids")
            if not isinstance(ids, list) or len(ids) != int(meta.get("items", -1)):
                return False, f"created_sync_ids len={len(ids) if isinstance(ids, list) else 'n/a'} expected {meta.get('items')}", parsed
        if not isinstance(parsed.get("new_change_id"), int):
            return False, "missing integer new_change_id", parsed
    elif class_id == "paged_read":
        items = parsed.get("items")
        if not isinstance(items, list):
            return False, "paged response missing items list", parsed
        if int(parsed.get("total", -1)) != int(meta.get("scale", -1)):
            return False, f"paged total={parsed.get('total')} expected {meta.get('scale')}", parsed
        expected = min(int(meta.get("limit", 0)), int(meta.get("scale", 0)) - int(meta.get("offset", 0)))
        if len(items) != expected:
            return False, f"paged items={len(items)} expected {expected}", parsed
    return True, "", parsed


def state_fingerprint(http_fn, manifest: dict, headers: dict, scale: int, owner_id: str | None) -> dict:
    """读取逻辑状态指纹：ledger stats + 归一化 /sync/full 内容摘要。"""
    ledger_id = manifest["seed"]["ledger_id"]
    resp = http_fn("GET", f"/api/v1/read/ledgers/{ledger_id}/stats", headers, None)
    if int(resp["status"]) != 200:
        raise RuntimeError(f"state fingerprint stats status={resp['status']}")
    stats = json.loads(resp["body"].decode("utf-8"))
    resp = http_fn("GET", f"/api/v1/sync/full?ledger_id={ledger_id}", headers, None)
    if int(resp["status"]) != 200:
        raise RuntimeError(f"state fingerprint full status={resp['status']}")
    full = json.loads(resp["body"].decode("utf-8"))
    snap = full.get("snapshot")
    if not isinstance(snap, dict):
        raise RuntimeError("state fingerprint: full snapshot missing")
    payload = snap.get("payload") or {}
    content = payload.get("content")
    if isinstance(content, str):
        content_obj = json.loads(content)
    elif isinstance(content, dict) and "items" in content:
        content_obj = content
    elif isinstance(payload, dict) and "items" in payload:
        content_obj = payload
    else:
        raise RuntimeError("state fingerprint: content missing")
    normalized = common.normalize_response(content_obj, owner_id)
    full_digest = common.canonical_digest(normalized)
    # 除完整摘要外，保留关键计数/汇总便于定位差异
    items = content_obj.get("items") or []
    stats_norm = common.normalize_response(stats, owner_id)
    return {
        "stats": stats,
        "stats_digest": common.canonical_digest(stats_norm),
        "full_items": len(items),
        "full_digest": full_digest,
        "combined": common.canonical_digest({"stats": stats_norm, "full": normalized}),
        "full_digest_short": full_digest[:16],
    }


def equivalence_digest(class_id: str, status: int, headers: dict, body: bytes, owner_id: str | None, req: dict) -> dict:
    """equivalence 阶段逐请求语义摘要（CSV 逐字节；其余归一化 JSON 语义）。"""
    if status != 200:
        return {"status": status, "body_sha256": common.bytes_sha256(body or b"")}
    if class_id == "csv_export":
        keep_headers = {
            k.lower(): v
            for k, v in (headers or {}).items()
            if k.lower() in ("content-type", "cache-control", "content-disposition")
        }
        return {
            "status": status,
            "body_sha256": common.bytes_sha256(body),
            "body_bytes": len(body),
            "body_lines": body.count(b"\n"),
            "headers": keep_headers,
        }
    parsed = json.loads(body.decode("utf-8"))
    normalized = common.normalize_response(parsed, owner_id)
    return {"status": status, "semantic_sha256": common.canonical_digest(normalized)}
