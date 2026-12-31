"""生成 internal/etl/testdata/python_head.db（上游 1.13.1 / alembic 0031_github_community）。

开发期可选生成器：Go 测试与迁移工具不依赖 Python 运行时或本脚本。
运行（仓库根目录）：python scripts/qa/gen_etl_fixture.py
上游源码默认取 third_party/BeeCount-Cloud（只读）；可用环境变量 UPSTREAM_DIR 指定其他本地检出。
夹具包含 39 张上游表的最小样本，覆盖 NULL 设备/时间/JSON、Unicode、金额、MCP/备份/移动回执等表；
同时写回 internal/etl/reverse_schema.sql（fixture 的完整表 DDL 与 93 条显式索引，含 4 条 UNIQUE）。
""" 
import base64, os, sys, sqlite3, hashlib, shutil
root = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
upstream_dir = os.path.abspath(os.environ.get("UPSTREAM_DIR") or os.path.join(root, "third_party", "BeeCount-Cloud"))
BASELINE_RELEASE = "1.13.1"
BASELINE_COMMIT = "390e2b91"
BASELINE_ALEMBIC = "0031_github_community"
if not os.path.isfile(os.path.join(upstream_dir, "src", "models.py")):
    raise SystemExit(
        "ERROR: 未找到上游源码 src/models.py：%s（默认读取仓库内 third_party/BeeCount-Cloud，"
        "可通过环境变量 UPSTREAM_DIR 指定本地检出）" % upstream_dir
    )
sys.path.insert(0, upstream_dir)
os.environ.setdefault("DATABASE_URL", "sqlite:///" + os.path.join(root, ".tmp", "etl-fixture-up.db").replace("\\", "/"))
from sqlalchemy import create_engine
import src.models as m
td = os.path.join(root, "internal", "etl", "testdata")
os.makedirs(td, exist_ok=True)
p = os.path.join(td, "python_head.db")
if os.path.exists(p): os.remove(p)
eng = create_engine("sqlite:///" + p.replace("\\", "/"))
m.Base.metadata.create_all(eng)
con = sqlite3.connect(p)
con.execute("PRAGMA foreign_keys=ON")
con.execute("CREATE TABLE alembic_version (version_num VARCHAR(32) NOT NULL, CONSTRAINT alembic_version_pkc PRIMARY KEY (version_num))")
con.execute("INSERT INTO alembic_version(version_num) VALUES (?)", (BASELINE_ALEMBIC,))
T = "2026-01-02 03:04:05.123456"
T0 = "2026-01-03 04:05:06.000000"
PH = "$pbkdf2-sha256$29000$AAECAwQFBgcICQoLDA0ODw$uQpmFal2EbroKwz7RA3p0cnJY188Al5dZiWM/Ng8VfU"
H64 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
def ins(table, **cols):
    names = ", ".join('"%s"' % k for k in cols)
    ph = ", ".join("?" for _ in cols)
    con.execute(f'INSERT INTO "{table}" ({names}) VALUES ({ph})', list(cols.values()))

ins("users", id="u1", email="alice@example.com", password_hash=PH, is_admin=1, is_enabled=1, created_at=T, totp_secret_encrypted=None, totp_enabled=0, totp_enabled_at=None)
ins("users", id="u2", email="bob@example.com", password_hash=PH, is_admin=0, is_enabled=1, created_at=T0, totp_secret_encrypted="enc-secret", totp_enabled=0, totp_enabled_at=None)
ins("users", id="u3", email="carol@example.com", password_hash=PH, is_admin=0, is_enabled=0, created_at=T0, totp_secret_encrypted=None, totp_enabled=1, totp_enabled_at=T)

github_community = '{"version":1,"token":"github_pat_fixture_token_12345","tokenInvalid":false,"updatedAt":1767323045000,"profile":{"login":"alice","name":"爱丽丝"},"prefs":{"showHaloAndBadge":true}}'
ins("user_profiles", id=1, user_id="u1", display_name="爱丽丝", avatar_file_id="avatar-u1.png", avatar_version=2, income_is_red=1, theme_primary_color="#112233", appearance_json='{"theme":"dark","lang":"zh"}', ai_config_json='{"enabled":false}', primary_currency="CNY", github_community_json=github_community, updated_at=T)
ins("user_profiles", id=2, user_id="u2", display_name=None, avatar_file_id=None, avatar_version=0, income_is_red=None, theme_primary_color=None, appearance_json=None, ai_config_json=None, primary_currency=None, github_community_json=None, updated_at=T0)

ins("refresh_tokens", id="rt1", user_id="u1", device_id="d1", token_hash=H64, expires_at="2026-12-31 00:00:00.000000", revoked_at=None, created_at=T)
ins("refresh_tokens", id="rt2", user_id="u2", device_id=None, token_hash="a"*64, expires_at="2026-12-31 00:00:00.000000", revoked_at=T0, created_at=T)

ins("personal_access_tokens", id="pat1", user_id="u1", name="Claude", token_hash="b"*64, prefix="bcmcp_abc12345", scopes_json='["mcp:read","mcp:write"]', expires_at=None, last_used_at=T, last_used_ip="127.0.0.1", revoked_at=None, created_at=T)
ins("personal_access_tokens", id="pat2", user_id="u2", name="Cursor", token_hash="c"*64, prefix="bcmcp_def12345", scopes_json='["mcp:read"]', expires_at="2027-01-01 00:00:00.000000", last_used_at=None, last_used_ip=None, revoked_at=T0, created_at=T)

ins("recovery_codes", id=1, user_id="u1", code_hash="d"*64, used_at=None, created_at=T)
ins("recovery_codes", id=2, user_id="u1", code_hash="e"*64, used_at=T0, created_at=T)

ins("devices", id="d1", user_id="u1", name="Alice Phone", platform="android", app_version="4.0.0", os_version="14", device_model="Pixel", last_ip="127.0.0.1", last_seen_at=T, revoked_at=None, created_at=T)
ins("devices", id="d2", user_id="u2", name="Bob Phone", platform="ios", app_version="4.0.0", os_version="17", device_model="iPhone", last_ip=None, last_seen_at=T0, revoked_at=None, created_at=T0)
ins("devices", id="d3", user_id="u1", name="Web", platform="web", app_version="1.0.0", os_version=None, device_model=None, last_ip=None, last_seen_at=T, revoked_at=T0, created_at=T)

ins("device_sync_failures", device_id="d1", direction="push", incident_id="inc-1", failure_count=2, reason="lww", first_failed_at=T, last_failed_at=T0)

ins("ledgers", id="l1", user_id="u1", external_id="ledger-a", name="家庭账本", currency="CNY", month_start_day=1, created_at=T)
ins("ledgers", id="l2", user_id="u2", external_id="ledger-b", name="Trip", currency="USD", month_start_day=15, created_at=T0)
ins("ledgers", id="l3", user_id="u1", external_id="ledger-empty", name=None, currency="CNY", month_start_day=1, created_at=T)

ins("ledger_members", ledger_id="l1", user_id="u1", role="owner", invited_by=None, joined_at=T)
ins("ledger_members", ledger_id="l1", user_id="u2", role="editor", invited_by="u1", joined_at=T0)
ins("ledger_members", ledger_id="l2", user_id="u2", role="owner", invited_by=None, joined_at=T0)
ins("ledger_members", ledger_id="l3", user_id="u1", role="owner", invited_by=None, joined_at=T)

ins("ledger_invites", code="ABC12345", ledger_id="l1", invited_by="u1", target_role="viewer", expires_at="2026-12-31 00:00:00.000000", used_at=None, used_by=None, created_at=T)

snap_payload = '{"content": "{\\"items\\": [], \\"count\\": 0}", "metadata": {"note": "快照 中文"}}'
tx1_payload = '{"syncId": "tx-1", "type": "expense", "amount": 12.5, "happenedAt": "2026-02-01T12:30:00+00:00", "note": "午餐 ☕", "categoryId": "cat-1", "accountId": "acc-1", "tags": "旅行,工作", "tagIds": ["t-1"], "attachments": [{"fileId": "att-1", "fileName": "a.png"}], "currencyCode": "USD", "nativeAmount": 90.5, "createdByUserId": "u1", "updatedByUserId": "u2"}'
cat_payload = '{"syncId": "cat-1", "name": "餐饮", "kind": "expense"}'
ins("sync_changes", change_id=1, user_id="u1", ledger_id="l1", scope="ledger", entity_type="ledger_snapshot", entity_sync_id="ledger-a", action="upsert", payload_json=snap_payload, updated_at=T, updated_by_device_id="d1", updated_by_user_id="u1")
ins("sync_changes", change_id=2, user_id="u1", ledger_id="l1", scope="ledger", entity_type="transaction", entity_sync_id="tx-1", action="upsert", payload_json=tx1_payload, updated_at=T, updated_by_device_id=None, updated_by_user_id="u2")
ins("sync_changes", change_id=3, user_id="u1", ledger_id=None, scope="user", entity_type="category", entity_sync_id="cat-1", action="upsert", payload_json=cat_payload, updated_at=T, updated_by_device_id="d1", updated_by_user_id="u1")
ins("sync_changes", change_id=5, user_id="u1", ledger_id="l1", scope="ledger", entity_type="budget", entity_sync_id="b-1", action="upsert", payload_json='{"syncId":"b-1","amount":500.0}', updated_at=T, updated_by_device_id="d1", updated_by_user_id="u1")
ins("sync_changes", change_id=8, user_id="u2", ledger_id=None, scope="user", entity_type="tag", entity_sync_id="t-1", action="upsert", payload_json='{"syncId":"t-1","name":"旅行"}', updated_at=T0, updated_by_device_id="d2", updated_by_user_id="u2")
ins("sync_changes", change_id=13, user_id="u1", ledger_id="l1", scope="ledger", entity_type="transaction", entity_sync_id="tx-2", action="delete", payload_json="{}", updated_at=T0, updated_by_device_id="d2", updated_by_user_id="u2")
ins("sync_changes", change_id=14, user_id="u1", ledger_id=None, scope="user", entity_type="account", entity_sync_id="acc-1", action="upsert", payload_json='{"syncId":"acc-1","name":"现金"}', updated_at=T0, updated_by_device_id="d3", updated_by_user_id="u1")
ins("sync_changes", change_id=15, user_id="u1", ledger_id="l1", scope="ledger", entity_type="ledger_snapshot", entity_sync_id="ledger_snapshot_restore", action="upsert", payload_json=snap_payload, updated_at=T0, updated_by_device_id=None, updated_by_user_id="u1")

ins("sync_cursors", id=1, user_id="u1", device_id="d1", ledger_external_id="ledger-a", last_cursor=13, updated_at=T)
ins("sync_cursors", id=2, user_id="u1", device_id="d1", ledger_external_id="__user_global__", last_cursor=14, updated_at=T0)

ins("sync_operation_receipts", device_id="d1", operation_id="op-1", change_id=2, ledger_id="l1", entity_type="transaction", entity_sync_id="tx-1", action="upsert")
ins("sync_operation_receipts", device_id="d1", operation_id="op-2", change_id=3, ledger_id=None, entity_type="category", entity_sync_id="cat-1", action="upsert")

ins("sync_push_idempotency", id=1, user_id="u1", device_id="d1", idempotency_key="k1", request_hash="f"*64, response_json='{"ok":true}', created_at=T, expires_at="2026-12-31 00:00:00.000000")

ins("transaction_move_receipts", user_id="u1", operation_id="move-op-1", request_hash=H64, result_json='{"moved":["tx-1"]}')
ins("transaction_move_retirements", ledger_id="l1", sync_id="tx-old")

ins("backup_snapshots", id="snap-1", user_id="u1", ledger_id="l1", snapshot_json=snap_payload, note=None, created_at=T)
ins("backup_artifacts", id="art-1", user_id="u1", ledger_id="l1", kind="db", file_name="backup.zip", storage_path="backup-assets/b.zip", content_type="application/zip", checksum_sha256=hashlib.sha256(b"zipdata").hexdigest(), size_bytes=7, metadata_json='{"note":"备份"}', created_at=T)
ins("backup_remotes", id=1, user_id="u1", name="r2", backend_type="s3", encrypted=1, config_summary='{"remote":"s3"}', last_test_at=None, last_test_ok=None, last_test_error=None, created_at=T, updated_at=T)
ins("backup_schedules", id=1, user_id="u1", name="daily", enabled=1, cron_expr="0 4 * * *", cron_effective_at=None, retention_days=30, include_attachments=1, next_run_at=None, last_run_at=None, last_run_status=None, created_at=T, updated_at=T)
ins("backup_schedule_remotes", schedule_id=1, remote_id=1, sort_order=0)
ins("backup_runs", id=7, user_id="u1", schedule_id=1, started_at=T, finished_at=None, status="running", backup_filename=None, bytes_total=None, error_message=None, log_text="starting")
ins("backup_run_targets", id=5, run_id=7, remote_id=1, status="pending", started_at=None, finished_at=None, bytes_transferred=None, error_message=None)

ins("audit_logs", id=1, user_id="u1", ledger_id="l1", action="backup_create", metadata_json='{"snapshotId":"snap-1"}', created_at=T)
ins("audit_logs", id=2, user_id=None, ledger_id=None, action="admin_login", metadata_json="{}", created_at=T0)

ins("user_account_projection", user_id="u1", sync_id="acc-1", name="现金", account_type="cash", currency="CNY", initial_balance=1000.5, note=None, credit_limit=None, billing_day=None, payment_due_day=None, billing_day_rule="current_cycle", bank_name=None, card_last_four=None, source_change_id=14, hidden=0, exclude_from_total=0)
ins("user_account_projection", user_id="u2", sync_id="acc-2", name="旅行基金", account_type="investment", currency="USD", initial_balance=250.0, note="不计入总资产", credit_limit=None, billing_day=None, payment_due_day=None, billing_day_rule=None, bank_name=None, card_last_four=None, source_change_id=0, hidden=0, exclude_from_total=1)
ins("user_category_projection", user_id="u1", sync_id="cat-1", name="餐饮", kind="expense", level=1, sort_order=2, icon="restaurant", icon_type="material", custom_icon_path=None, icon_cloud_file_id=None, icon_cloud_sha256=None, parent_name=None, parent_sync_id=None, source_change_id=3)
ins("user_category_projection", user_id="u1", sync_id="cat-custom", name="自定义图标分类", kind="expense", level=1, sort_order=3, icon="custom", icon_type="custom", custom_icon_path="icons/cat-custom.png", icon_cloud_file_id=None, icon_cloud_sha256=None, parent_name=None, parent_sync_id=None, source_change_id=0)
ins("user_category_projection", user_id="u1", sync_id="cat-cloud", name="云端图标分类", kind="expense", level=1, sort_order=4, icon="cat-1.png", icon_type="custom", custom_icon_path=None, icon_cloud_file_id="att-2", icon_cloud_sha256=hashlib.sha256(b"icon-bytes").hexdigest(), parent_name=None, parent_sync_id=None, source_change_id=0)
ins("user_tag_projection", user_id="u2", sync_id="t-1", name="旅行", color="#ff0000", source_change_id=8)
ins("user_exchange_rate_projection", user_id="u1", sync_id="r-1", base_currency="USD", quote_currency="CNY", rate="7.1234", updated_at=T, source_change_id=4)
ins("read_budget_projection", ledger_id="l1", sync_id="b-1", user_id="u1", budget_type="category", category_sync_id="cat-1", amount=500.0, period="monthly", start_day=1, enabled=1, source_change_id=5)
ins("read_tx_projection", ledger_id="l1", sync_id="tx-1", user_id="u1", tx_type="expense", amount=12.5, happened_at="2026-02-01 12:30:00.000000", note="午餐 ☕", category_sync_id="cat-1", category_name="餐饮", category_kind="expense", account_sync_id="acc-1", account_name="现金", from_account_sync_id=None, from_account_name=None, to_account_sync_id=None, to_account_name=None, tags_csv="旅行,工作", tag_sync_ids_json='["t-1"]', attachments_json='[{"fileId":"att-1","fileName":"a.png"}]', pending_attachment_gc_json=None, attachment_gc_after=None, tx_index=0, created_by_user_id="u1", last_edited_by_user_id="u2", source_change_id=2, exclude_from_stats=0, exclude_from_budget=1, currency_code="USD", native_amount=90.5)
ins("read_tx_projection", ledger_id="l2", sync_id="tx-3", user_id="u2", tx_type="income", amount=100.0, happened_at="2026-02-02 08:00:00.000000", note=None, category_sync_id=None, category_name=None, category_kind=None, account_sync_id=None, account_name=None, from_account_sync_id=None, from_account_name=None, to_account_sync_id=None, to_account_name=None, tags_csv=None, tag_sync_ids_json=None, attachments_json=None, pending_attachment_gc_json='["att-pending"]', attachment_gc_after="2026-02-03 08:00:00.000000", tx_index=1, created_by_user_id=None, last_edited_by_user_id=None, source_change_id=0, exclude_from_stats=0, exclude_from_budget=0, currency_code=None, native_amount=None)
ins("exchange_rate_cache", base_currency="USD", rate_date="2026-12-20", source="frankfurter", payload_json='{"base":"USD","rates":{"CNY":7.1}}', fetched_at=T)

ins("attachment_files", id="att-1", ledger_id="l1", user_id="u1", sha256=hashlib.sha256(b"hello attachment").hexdigest(), size_bytes=len(b"hello attachment"), mime_type="image/png", file_name="a.png", storage_path="ledger-a/att-1.png", attachment_kind="transaction", created_at=T)
ins("attachment_files", id="att-2", ledger_id=None, user_id="u1", sha256=hashlib.sha256(b"icon-bytes").hexdigest(), size_bytes=len(b"icon-bytes"), mime_type="image/png", file_name="cat-1.png", storage_path="icons/cat-1.png", attachment_kind="category_icon", created_at=T)

ins("mcp_write_operations", id="op-1", user_id="u1", ledger_id="l1", request_key="rk", request_hash=H64, kind="create_transaction", status="done", plan_json='[{"tool":"x"}]', results_json="[]", error_json=None, lease_id=None, lease_until=None, created_at=T, updated_at=T)
ins("mcp_state_records", id="st-1", user_id="u1", ledger_id="l1", kind="workflow", revision=3, status="open", data_json='{"step":1}', next_due_at=None, created_at=T, updated_at=T)
ins("mcp_source_references", id="sr-1", ledger_id="l1", tx_sync_id="tx-1", source_system="bank", source_id="bank-1", metadata_json='{"k":"v"}', created_by_user_id="u1", created_at=T)
ins("mcp_call_logs", id=1, user_id="u1", pat_id=None, pat_prefix=None, pat_name=None, tool_name="list_ledgers", status="ok", error_message=None, args_summary=None, duration_ms=42, client_ip="127.0.0.1", called_at=T)
ins("mcp_call_logs", id=2, user_id="u1", pat_id="pat1", pat_prefix="bcmcp_abc12345", pat_name="Claude", tool_name="list_transactions", status="error", error_message="boom", args_summary="limit=10", duration_ms=5, client_ip=None, called_at=T0)

ins("user_notification_reads", user_id="u1", notification_id="n-1")
ins("user_notification_reads", user_id="u2", notification_id="n-1")

ins("annual_reminders", user_id="u1", muted=1, shown_year=2026, shown_at=1767323045, viewed_year=2025, hidden_year=2024)
ins("annual_reminders", user_id="u2")

ins("ws_relay_frames", id=1, user_id="u1", payload='{"type":"ping"}', created_at=T)
con.commit()
con.close()

assets = os.path.join(td, "assets")
if os.path.exists(assets): shutil.rmtree(assets)
os.makedirs(os.path.join(assets, "ledger-a"))
os.makedirs(os.path.join(assets, "icons"))
os.makedirs(os.path.join(assets, "profile-avatars", "u1"))
open(os.path.join(assets, "ledger-a", "att-1.png"), "wb").write(b"hello attachment")
open(os.path.join(assets, "icons", "cat-1.png"), "wb").write(b"icon-bytes")
PNG_1X1 = base64.b64decode("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAFgwJ/l6kqWwAAAABJRU5ErkJggg==")
open(os.path.join(assets, "profile-avatars", "u1", "avatar-u1.png"), "wb").write(PNG_1X1)
open(os.path.join(assets, "icons", "cat-custom.png"), "wb").write(PNG_1X1 + b"custom")
backups = os.path.join(td, "backups")
if os.path.exists(backups): shutil.rmtree(backups)
os.makedirs(os.path.join(backups, "backup-assets"))
open(os.path.join(backups, "backup-assets", "b.zip"), "wb").write(b"zipdata")

# reverse_schema.sql 与夹具同源同序：全部表 DDL + 全部显式索引（逐条按 sqlite_master 原样输出）。
con = sqlite3.connect(p)
lines = [
    "-- 上游 SQLite schema（由 third_party/BeeCount-Cloud/src/models.py @ %s（%s）的 SQLAlchemy metadata 生成）。" % (BASELINE_COMMIT, BASELINE_RELEASE),
    "-- 反向导出用：alembic_version=%s 时上游 `alembic upgrade head` 不再执行迁移。" % BASELINE_ALEMBIC,
    "-- 本文件由 scripts/qa/gen_etl_fixture.py 从 fixture 的 sqlite_master 导出，勿手改。",
]
for name, sql in con.execute(
    "SELECT name, sql FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name"
):
    lines.append(sql.rstrip().rstrip(";") + ";")
for name, sql in con.execute(
    "SELECT name, sql FROM sqlite_master WHERE type='index' AND sql IS NOT NULL ORDER BY name"
):
    lines.append(sql.rstrip().rstrip(";") + ";")
con.close()
rev_path = os.path.join(root, "internal", "etl", "reverse_schema.sql")
with open(rev_path, "w", encoding="utf-8", newline="\n") as f:
    f.write("\n".join(lines) + "\n")
print("fixture written", p)
print("reverse schema written", rev_path)
