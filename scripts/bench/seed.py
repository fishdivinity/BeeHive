"""固定 seed 数据集生成与装载（benchmark）。

设计：同一份确定性逻辑数据通过同一组 HTTP 请求装载到 Python 与 Go 服务；不使用随机数，
所有字段由 SHA-256(seed, key) 派生，重复运行逐字节一致。数据装载不属于计时范围。
"""
from __future__ import annotations

import argparse
import hashlib
import json
import sys
import time
from datetime import datetime, timedelta, timezone
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import common  # noqa: E402


def _h(seed: int, key: str) -> int:
    raw = hashlib.sha256(f"{seed}:{key}".encode("utf-8")).digest()
    return int.from_bytes(raw[:8], "big")


def catalog(manifest: dict | None = None) -> dict:
    manifest = manifest or common.load_manifest()
    seed = int(manifest["seed"]["seed"])
    accounts = []
    acc_specs = [
        ("acc-00", "Cash", "cash", "CNY", 1000.0, False),
        ("acc-01", "Bank CNY", "bank", "CNY", 25000.0, False),
        ("acc-02", "Credit Card", "credit", "CNY", -500.0, False),
        ("acc-03", "Travel USD", "bank", "USD", 800.0, False),
        ("acc-04", "Euro Wallet", "wallet", "EUR", 300.0, False),
        ("acc-05", "Hidden Vault", "bank", "CNY", 5000.0, True),
    ]
    for sid, name, typ, cur, init, hidden in acc_specs:
        accounts.append(
            {
                "syncId": sid,
                "name": name,
                "type": typ,
                "currency": cur,
                "initialBalance": init,
                "hidden": hidden,
            }
        )
    categories = []
    root_ids = []
    for idx in range(20):
        kind = "expense" if idx < 16 else "income"
        label = ("Root" if kind == "expense" else "Income") + f" {idx:02d}"
        rid = f"cat-r{idx:02d}"
        root_ids.append(rid)
        categories.append(
            {
                "syncId": rid,
                "name": label,
                "kind": kind,
                "level": 1,
                "sortOrder": idx + 1,
                "parentSyncId": "",
                "parentName": None,
            }
        )
        for c in range(3):
            categories.append(
                {
                    "syncId": f"{rid}-c{c}",
                    "name": f"{label} Sub {c}",
                    "kind": kind,
                    "level": 2,
                    "sortOrder": c + 1,
                    "parentSyncId": rid,
                    "parentName": label,
                }
            )
    tags = []
    for idx in range(20):
        tags.append(
            {
                "syncId": f"tag-{idx:02d}",
                "name": f"Tag {idx:02d}",
                "color": "#%06x" % (0x101010 + idx * 0x070707 % 0xEFEFEF),
            }
        )
    budgets = []
    budgets.append(
        {
            "syncId": "bud-00",
            "type": "total",
            "categoryId": None,
            "amount": 3000.0,
            "period": "monthly",
            "startDay": 1,
            "enabled": True,
        }
    )
    budgets.append(
        {
            "syncId": "bud-01",
            "type": "total",
            "categoryId": None,
            "amount": 36000.0,
            "period": "yearly",
            "startDay": 1,
            "enabled": True,
        }
    )
    for i in range(6):
        budgets.append(
            {
                "syncId": f"bud-{i + 2:02d}",
                "type": "category",
                "categoryId": root_ids[i],
                "amount": 500.0 + i * 100.0,
                "period": "monthly" if i % 2 == 0 else "yearly",
                "startDay": 1,
                "enabled": True,
            }
        )
    return {"accounts": accounts, "categories": categories, "tags": tags, "budgets": budgets}


def transaction_payload(index: int, manifest: dict, cat: dict | None = None) -> dict:
    """seed 交易 payload（anchor 往前每笔 17 分钟，确定性字段）。"""
    manifest = manifest or common.load_manifest()
    cat = cat or catalog(manifest)
    seed = int(manifest["seed"]["seed"])
    accounts = {a["syncId"]: a for a in cat["accounts"]}
    cats = {c["syncId"]: c for c in cat["categories"]}
    tags = cat["tags"]
    h = _h(seed, f"tx:{index}")
    slot = index % 20
    if slot < 15:
        tx_type = "expense"
    elif slot < 18:
        tx_type = "income"
    else:
        tx_type = "transfer"
    anchor = datetime.fromisoformat(manifest["seed"]["happened_at_anchor"].replace("Z", "+00:00"))
    happened = anchor - timedelta(minutes=int(manifest["seed"]["happened_at_step_minutes"]) * index)
    amount = round((500 + (h % 4_995_000)) / 100.0, 2)
    payload: dict = {
        "syncId": f"tx-{index:08d}",
        "type": tx_type,
        "amount": amount,
        "happenedAt": happened.isoformat(),
        "txIndex": index,
        "excludeFromStats": (index % 97 == 0),
        "excludeFromBudget": (index % 89 == 0),
    }
    if index % 7 == 0:
        payload["note"] = f"午餐 note {index} <&>"
    else:
        payload["note"] = f"tx note {index}"
    if tx_type in ("expense", "income"):
        roots = [c for c in cat["categories"] if c["level"] == 1 and c["kind"] == tx_type]
        root = roots[(h >> 4) % len(roots)]
        use_leaf = ((h >> 12) % 10) < 7
        if use_leaf:
            children = [c for c in cat["categories"] if c["parentSyncId"] == root["syncId"]]
            chosen = children[(h >> 16) % len(children)]
        else:
            chosen = root
        payload["categoryId"] = chosen["syncId"]
        payload["categoryName"] = chosen["name"]
        payload["categoryKind"] = chosen["kind"]
        acc = accounts[f"acc-{(h >> 20) % 3:02d}"]
        payload["accountId"] = acc["syncId"]
        payload["accountName"] = acc["name"]
    else:
        a = (h >> 20) % 3
        b = (a + 1 + ((h >> 24) % 2)) % 3
        from_acc = accounts[f"acc-{a:02d}"]
        to_acc = accounts[f"acc-{b:02d}"]
        payload["fromAccountId"] = from_acc["syncId"]
        payload["fromAccountName"] = from_acc["name"]
        payload["toAccountId"] = to_acc["syncId"]
        payload["toAccountName"] = to_acc["name"]
    tid0 = f"tag-{h % 20:02d}"
    tid1 = f"tag-{(h >> 8) % 20:02d}"
    tag_ids = [tid0]
    if tid1 != tid0:
        tag_ids.append(tid1)
    if index % 3 == 0 and "tag-00" not in tag_ids:
        tag_ids.insert(0, "tag-00")
    tag_by_id = {t["syncId"]: t for t in tags}
    payload["tagIds"] = tag_ids
    payload["tags"] = ",".join(tag_by_id[t]["name"] for t in tag_ids)
    if index % 11 == 0:
        payload["attachments"] = [
            {
                "cloudFileId": f"att-{index:08d}",
                "fileName": f"receipt-{index % 1000}.png",
                "sizeBytes": 1234 + (index % 1000),
                "ratio": 1.5,
                "note": "附件",
            }
        ]
    if index % 10 == 0:
        payload["currencyCode"] = "USD"
        payload["nativeAmount"] = round(amount * 7.1, 2)
    elif index % 10 == 5:
        payload["currencyCode"] = "EUR"
        payload["nativeAmount"] = round(amount * 7.8, 2)
    # 显式校验：所有引用都存在于 catalog
    if "categoryId" in payload:
        assert payload["categoryId"] in cats
    for tid in tag_ids:
        assert tid in tag_by_id
    return payload


def build_seed_changes(manifest: dict, scale: int) -> dict:
    """返回 {user_changes, budget_changes, tx_changes}；纯函数，便于自测。"""
    cat = catalog(manifest)
    user_changes = []
    updated = "2026-07-01T00:00:00+00:00"
    for entity, items in (("account", cat["accounts"]), ("category", cat["categories"]), ("tag", cat["tags"])):
        for item in items:
            user_changes.append(
                {
                    "entity_type": entity,
                    "entity_sync_id": item["syncId"],
                    "action": "upsert",
                    "payload": item,
                    "updated_at": updated,
                    "scope": "user",
                    "ledger_id": None,
                }
            )
    budget_changes = []
    for item in cat["budgets"]:
        budget_changes.append(
            {
                "entity_type": "budget",
                "entity_sync_id": item["syncId"],
                "action": "upsert",
                "payload": item,
                "updated_at": updated,
                "scope": "ledger",
                "ledger_id": manifest["seed"]["ledger_id"],
            }
        )
    tx_changes = []
    for i in range(int(scale)):
        tx_changes.append(
            {
                "entity_type": "transaction",
                "entity_sync_id": f"tx-{i:08d}",
                "action": "upsert",
                "payload": transaction_payload(i, manifest, cat),
                "updated_at": updated,
                "scope": "ledger",
                "ledger_id": manifest["seed"]["ledger_id"],
            }
        )
    return {"user_changes": user_changes, "budget_changes": budget_changes, "tx_changes": tx_changes}


def seed_plan_digest(manifest: dict, scale: int) -> dict:
    """不连服务即可计算的 seed 计划摘要，用于测试与报告。"""
    changes = build_seed_changes(manifest, scale)
    all_tx = changes["tx_changes"]
    amount_sum = sum(c["payload"]["amount"] for c in all_tx)
    return {
        "scale": int(scale),
        "seed": manifest["seed"]["seed"],
        "counts": {
            "user_changes": len(changes["user_changes"]),
            "budget_changes": len(changes["budget_changes"]),
            "tx_changes": len(all_tx),
        },
        "tx_amount_sum": round(amount_sum, 2),
        "first_tx": all_tx[0]["payload"] if all_tx else None,
        "last_tx": all_tx[-1]["payload"] if all_tx else None,
        "plan_sha256": common.canonical_digest(changes),
    }


# ---------------------------------------------------------------------------
# HTTP 装载
# ---------------------------------------------------------------------------


def _json_body(obj) -> bytes:
    return json.dumps(obj, ensure_ascii=False, separators=(",", ":")).encode("utf-8")


def _headers(token: str | None = None, device_id: str | None = None, manifest: dict | None = None) -> dict:
    manifest = manifest or common.load_manifest()
    h = {
        "Content-Type": "application/json",
        "Accept": "application/json",
        "X-BeeCount-App-Version": manifest["resources"]["client"]["app_version_header"],
    }
    if token:
        h["Authorization"] = f"Bearer {token}"
    if device_id:
        h["X-Device-ID"] = device_id
    return h


def _call_json(http_fn, method: str, path: str, headers: dict, body: dict | None = None) -> tuple[int, dict, object]:
    raw_body = _json_body(body) if body is not None else None
    resp = http_fn(method, path, headers, raw_body)
    status = int(resp["status"])
    parsed = None
    if resp.get("body"):
        try:
            parsed = json.loads(resp["body"].decode("utf-8"))
        except (json.JSONDecodeError, UnicodeDecodeError):
            parsed = None
    if status != 200:
        preview = (resp.get("body") or b"")[:600].decode("utf-8", "replace")
        raise RuntimeError(f"seed HTTP {method} {path} -> {status}: {preview}")
    if parsed is None:
        raise RuntimeError(f"seed HTTP {method} {path}: empty/non-JSON response")
    return status, resp.get("headers", {}), parsed


def _register(http_fn, manifest: dict, email: str, device_id: str, name: str) -> dict:
    body = {
        "email": email,
        "password": manifest["seed"]["password"],
        "device_id": device_id,
        "device_name": name,
        "platform": "android",
        "app_version": manifest["resources"]["client"]["app_version_header"],
        "client_type": manifest["resources"]["client"]["client_type"],
    }
    _, _, parsed = _call_json(http_fn, "POST", "/api/v1/auth/register", {
        "Content-Type": "application/json",
        "Accept": "application/json",
        "X-BeeCount-App-Version": manifest["resources"]["client"]["app_version_header"],
    }, body)
    if not parsed.get("access_token"):
        raise RuntimeError(f"register response missing access_token: {str(parsed)[:300]}")
    return {
        "email": email,
        "user_id": (parsed.get("user") or {}).get("id"),
        "access_token": parsed["access_token"],
        "refresh_token": parsed.get("refresh_token"),
        "device_id": parsed.get("device_id") or device_id,
    }


def _create_ledger(http_fn, manifest: dict, token: str, device_id: str, ledger_id: str, name: str) -> None:
    body = {
        "ledger_id": ledger_id,
        "ledger_name": name,
        "currency": manifest["seed"]["ledger_currency"],
        "month_start_day": manifest["seed"]["month_start_day"],
    }
    _call_json(http_fn, "POST", "/api/v1/write/ledgers", _headers(token, device_id, manifest), body)


def push_changes(http_fn, manifest: dict, token: str, device_id: str, changes: list[dict], batch_size: int | None = None) -> int:
    batch_size = int(batch_size or manifest["seed"]["push_batch_size"])
    sent = 0
    headers = _headers(token, device_id, manifest)
    for start in range(0, len(changes), batch_size):
        batch = changes[start : start + batch_size]
        body = {
            "device_id": device_id,
            "return_results": False,
            "changes": batch,
        }
        _, _, parsed = _call_json(http_fn, "POST", "/api/v1/sync/push", headers, body)
        if int(parsed.get("accepted", -1)) != len(batch) or int(parsed.get("rejected", -1)) != 0:
            raise RuntimeError(
                f"seed push batch at {start}: accepted={parsed.get('accepted')} rejected={parsed.get('rejected')} batch={len(batch)}"
            )
        sent += len(batch)
    return sent


def verify_seed(http_fn, manifest: dict, scale: int, owner: dict, log=print) -> dict:
    headers = _headers(owner["access_token"], owner["device_id"], manifest)
    ledger_id = manifest["seed"]["ledger_id"]
    _, _, stats = _call_json(http_fn, "GET", f"/api/v1/read/ledgers/{ledger_id}/stats", headers)
    if int(stats.get("transaction_count", -1)) != int(scale):
        raise RuntimeError(f"seed verify stats transaction_count={stats.get('transaction_count')} expected {scale}: {stats}")
    _, _, page = _call_json(
        http_fn,
        "GET",
        f"/api/v1/read/workspace/transactions?ledger_id={ledger_id}&limit=1",
        headers,
    )
    if int(page.get("total", -1)) != int(scale):
        raise RuntimeError(f"seed verify workspace total={page.get('total')} expected {scale}")
    # CSV 全量核对（行数、BOM、字节哈希）
    csv_path = (
        f"/api/v1/read/workspace/transactions.csv?ledger_id={ledger_id}&lang=en&tz_offset_minutes=0"
        "&date_from=2024-01-01T00:00:00Z&date_to=2027-01-01T00:00:00Z"
    )
    csv_resp = http_fn("GET", csv_path, headers, None)
    if int(csv_resp["status"]) != 200:
        raise RuntimeError(f"seed verify CSV status={csv_resp['status']}")
    csv_body = csv_resp["body"]
    if not csv_body.startswith(b"\xef\xbb\xbf"):
        raise RuntimeError("seed verify CSV missing UTF-8 BOM")
    csv_rows = csv_body.count(b"\n")
    if csv_rows != int(scale) + 1:
        raise RuntimeError(f"seed verify CSV rows={csv_rows} expected {scale + 1}")
    csv_sha = common.bytes_sha256(csv_body)
    # /sync/full 语义核对
    _, _, full = _call_json(http_fn, "GET", f"/api/v1/sync/full?ledger_id={ledger_id}", headers)
    snap = full.get("snapshot")
    if not isinstance(snap, dict):
        raise RuntimeError("seed verify /sync/full returned no snapshot")
    content_obj = None
    payload = snap.get("payload") or {}
    content = payload.get("content")
    if isinstance(content, str):
        content_obj = json.loads(content)
    elif isinstance(content, dict):
        content_obj = content
    elif isinstance(payload, dict) and "items" in payload:
        content_obj = payload
    else:
        raise RuntimeError("seed verify /sync/full snapshot payload has no content")
    items = content_obj.get("items") or []
    if len(items) != int(scale):
        raise RuntimeError(f"seed verify /sync/full items={len(items)} expected {scale}")
    full_digest = common.normalized_digest(content_obj, owner["user_id"])
    log(f"[seed] verified scale={scale} transaction_count={stats.get('transaction_count')} csv_sha256={csv_sha[:16]}… full_digest={full_digest[:16]}…")
    return {
        "owner_user_id": owner["user_id"],
        "owner_device_id": owner["device_id"],
        "stats": stats,
        "workspace_total": page.get("total"),
        "csv_rows": csv_rows,
        "csv_bytes": len(csv_body),
        "csv_sha256": csv_sha,
        "full_items": len(items),
        "full_digest": full_digest,
    }


def seed_service(http_fn, manifest: dict, scale: int, log=print) -> dict:
    """在空库服务上注册用户、建账本、推送固定 seed 并校验；返回会话与种子摘要。"""
    started = time.time()
    owner = _register(
        http_fn,
        manifest,
        manifest["seed"]["owner_email"],
        manifest["seed"]["owner_device_id"],
        "Bench Owner Device",
    )
    shared = _register(
        http_fn,
        manifest,
        manifest["seed"]["shared_email"],
        manifest["seed"]["shared_device_id"],
        "Bench Shared Device",
    )
    _create_ledger(
        http_fn,
        manifest,
        owner["access_token"],
        owner["device_id"],
        manifest["seed"]["ledger_id"],
        manifest["seed"]["ledger_name"],
    )
    _create_ledger(
        http_fn,
        manifest,
        shared["access_token"],
        shared["device_id"],
        manifest["seed"]["second_ledger_id"],
        "Bench Second Ledger",
    )
    changes = build_seed_changes(manifest, scale)
    user_changes = changes["user_changes"]
    log(
        f"[seed] scale={scale} user_changes={len(user_changes)} budget_changes={len(changes['budget_changes'])} "
        f"tx_changes={len(changes['tx_changes'])}"
    )
    # user-global 与 ledger-scope 可以同一次 push 混合，分开发送便于定位问题
    n_user = push_changes(http_fn, manifest, owner["access_token"], owner["device_id"], user_changes)
    n_budget = push_changes(http_fn, manifest, owner["access_token"], owner["device_id"], changes["budget_changes"])
    t0 = time.time()
    n_tx = push_changes(http_fn, manifest, owner["access_token"], owner["device_id"], changes["tx_changes"])
    push_elapsed = time.time() - t0
    log(f"[seed] pushed user={n_user} budget={n_budget} tx={n_tx} in {push_elapsed:.2f}s")
    verified = verify_seed(http_fn, manifest, scale, owner, log=log)
    return {
        "owner": owner,
        "shared": shared,
        "ledger_id": manifest["seed"]["ledger_id"],
        "scale": int(scale),
        "seed": manifest["seed"]["seed"],
        "plan": seed_plan_digest(manifest, scale),
        "verified": verified,
        "seed_wall_seconds": round(time.time() - started, 3),
        "push_tx_seconds": round(push_elapsed, 3),
    }


def main(argv=None) -> int:
    parser = argparse.ArgumentParser(description="生成 benchmark 固定 seed 计划并打印摘要（不连接服务）")
    parser.add_argument("--manifest", default=str(common.MANIFEST_PATH))
    parser.add_argument("--scale", type=int, default=10000)
    parser.add_argument("--out", default=None, help="可选：写出变动清单 JSON（大文件，仅供检查）")
    args = parser.parse_args(argv)
    manifest = common.load_manifest(args.manifest)
    summary = seed_plan_digest(manifest, args.scale)
    print(json.dumps(summary, ensure_ascii=False, indent=2))
    if args.out:
        out = Path(args.out)
        out.parent.mkdir(parents=True, exist_ok=True)
        out.write_text(json.dumps(build_seed_changes(manifest, args.scale), ensure_ascii=False), encoding="utf-8")
        print(f"wrote {out}", file=sys.stderr)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
