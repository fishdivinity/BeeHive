"""基准测试 harness 自测（不依赖服务端/Python 上游依赖；mock HTTP 仅验证发压器）。"""
from __future__ import annotations

import json
import math
import sys
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from types import SimpleNamespace
from unittest import mock

BENCH_DIR = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(BENCH_DIR))
import bench  # noqa: E402
import common  # noqa: E402
import seed  # noqa: E402
import workloads  # noqa: E402


class ManifestTests(unittest.TestCase):
    def test_manifest_locked_gate_definition(self):
        m = common.load_manifest()
        self.assertEqual(m["version"], 1)
        self.assertEqual(m["name"], "six-class-performance-gate")
        self.assertEqual(common.MANIFEST_PATH.name, "manifest.json")
        self.assertIn("性能对比", m["title"])
        self.assertTrue(m["locked_before_results"])
        self.assertEqual(
            m["gate"]["classes"],
            ["sync_push", "sync_full", "write_batch_rename", "stats_aggregate", "csv_export", "paged_read"],
        )
        self.assertEqual(m["gate"]["per_class_min_index"], 25.0)
        self.assertEqual(m["gate"]["total_min_geomean"], 100.0)
        self.assertEqual(m["profiles"]["gate"]["scales"], [10000, 50000])
        self.assertEqual(m["profiles"]["gate"]["quota_grid_vcpu"], [1, 2, 4])
        self.assertEqual(m["profiles"]["gate"]["concurrency_grid"], [1, 8, 32])
        self.assertTrue(m["profiles"]["gate"]["gate_eligible"])
        self.assertFalse(m["profiles"]["baseline_go"]["gate_eligible"])
        self.assertFalse(m["profiles"]["smoke"]["gate_eligible"])
        # 六类 workload 与 manifest gate.classes 一一对应
        self.assertEqual([w["id"] for w in m["workloads"]], m["gate"]["classes"])
        # gate 两侧顺序对称（每侧出现次数相同）
        lo = m["profiles"]["gate"]["latency_order"]
        so = m["profiles"]["gate"]["saturation_order"]
        self.assertEqual(lo.count("python"), lo.count("go"))
        self.assertEqual(so.count("python"), so.count("go"))
        self.assertEqual(so, ["python", "go", "go", "python"])

    def test_plan_points_gate(self):
        m = common.load_manifest()
        pts = bench.plan_points(m["profiles"]["gate"])
        self.assertEqual(len(pts), 9)
        lat = [p for p in pts if p["mode"] == "latency"]
        self.assertEqual(len(lat), 1)
        self.assertEqual((lat[0]["quota"], lat[0]["concurrency"]), (2, 1))
        self.assertEqual(len({(p["quota"], p["concurrency"]) for p in pts}), 9)
        # baseline_go 不包含 python run
        bpts = bench.plan_points(m["profiles"]["baseline_go"])
        self.assertEqual(len(bpts), 4)
        for p in bpts:
            self.assertEqual(set(p["order"]), {"go"})

    def test_scoring_formula_simple(self):
        # 构造：P95_py=100ms, P95_go=1ms => latency ratio=100；饱和比 go=1000/py=10 =>100
        runs = []
        for impl, lat, tput in (("python", 0.1, 10.0), ("go", 0.001, 1000.0)):
            for quota, conc, mult in ((1, 1, 1.0), (2, 1, 1.0), (4, 1, 1.0), (1, 8, 2.0), (2, 8, 2.0), (4, 8, 2.0)):
                runs.append(
                    {
                        "impl": impl,
                        "quota": quota,
                        "concurrency": conc,
                        "latencies": [lat] * 10 if (quota, conc) == (2, 1) else [],
                        "throughput_rps": tput * quota * mult,
                        "valid": True,
                        "error_count": 0,
                    }
                )
        sc = common.score_class_scale(runs, {"quota_vcpu": 2, "concurrency": 1}, [1, 2, 4])
        self.assertAlmostEqual(sc["latency"]["ratio"], 100.0)
        # py 每 vCPU 饱和度：quota=1、conc=8 时 10*1*2/1=20（quota=2 时 40/2=20），取最大值 20；go=2000/1=2000；比值=100
        self.assertAlmostEqual(sc["saturation"]["ratio"], 100.0)
        self.assertAlmostEqual(sc["score"], 100.0)

    def test_score_takes_min_of_latency_and_throughput(self):
        runs = [
            {"impl": "python", "quota": 2, "concurrency": 1, "latencies": [0.5], "throughput_rps": 2.0, "valid": True, "error_count": 0},
            {"impl": "go", "quota": 2, "concurrency": 1, "latencies": [0.01], "throughput_rps": 100.0, "valid": True, "error_count": 0},
        ]
        sc = common.score_class_scale(runs, {"quota_vcpu": 2, "concurrency": 1}, [2])
        self.assertAlmostEqual(sc["latency"]["ratio"], 50.0)
        self.assertAlmostEqual(sc["saturation"]["ratio"], 50.0)
        self.assertAlmostEqual(sc["score"], 50.0)
        # throughput 比更低时取 throughput
        runs[1]["throughput_rps"] = 50.0
        sc = common.score_class_scale(runs, {"quota_vcpu": 2, "concurrency": 1}, [2])
        self.assertAlmostEqual(sc["latency"]["ratio"], 50.0)
        self.assertAlmostEqual(sc["saturation"]["ratio"], 25.0)
        self.assertAlmostEqual(sc["score"], 25.0)


class StatsTests(unittest.TestCase):
    def test_percentile_nearest_rank(self):
        self.assertEqual(common.percentile_nearest_rank([5.0], 95), 5.0)
        self.assertEqual(common.percentile_nearest_rank(list(range(1, 101)), 95), 95)
        self.assertEqual(common.percentile_nearest_rank(list(range(1, 101)), 50), 50)
        self.assertEqual(common.percentile_nearest_rank(list(range(1, 101)), 99), 99)
        # n=20 => rank ceil(19)=19 -> 第19个
        self.assertEqual(common.percentile_nearest_rank(list(range(1, 21)), 95), 19)
        s = common.summarize_latencies([1, 2, 3, 4, 5])
        self.assertEqual(s["count"], 5)
        self.assertEqual(s["p50"], 3)
        self.assertEqual(s["p95"], 5)
        self.assertEqual(s["p99"], 5)

    def test_geometric_mean(self):
        self.assertAlmostEqual(common.geometric_mean([25.0] * 6), 25.0)
        self.assertAlmostEqual(common.geometric_mean([100.0] * 6), 100.0)
        # 25^5 * 102400 = 100^6
        vals = [25.0, 25.0, 25.0, 25.0, 25.0, 102400.0]
        self.assertAlmostEqual(common.geometric_mean(vals), 100.0)
        with self.assertRaises(ValueError):
            common.geometric_mean([1.0, 0.0])

    def test_compute_saturation_rule(self):
        tputs = {
            "python": {(1, 1): [10.0], (1, 8): [30.0], (2, 1): [40.0], (2, 8): [35.0]},
            "go": {(1, 1): [100.0], (1, 8): [300.0], (2, 1): [400.0], (2, 8): [350.0]},
        }
        sat = common.compute_saturation_ratio(tputs, [1, 2])
        # py：quota=1 时最大 30 → 30/vcpu；quota=2 时最大 40 → 20/vcpu，取最大值 30
        self.assertEqual(sat["per_impl"]["python"]["per_vcpu_saturation_rps"], 30.0)
        # go：quota=1 时最大 300 → 300；quota=2 时最大 400 → 200，取最大值 300
        self.assertEqual(sat["per_impl"]["go"]["per_vcpu_saturation_rps"], 300.0)
        self.assertAlmostEqual(sat["ratio"], 10.0)
        # 中位数规则：同一 (quota,conc) 多次 run 取中位
        tputs2 = {"python": {(1, 1): [10.0, 100.0, 20.0]}, "go": {(1, 1): [20.0]}}
        sat2 = common.compute_saturation_ratio(tputs2, [1])
        self.assertEqual(sat2["per_impl"]["python"]["per_quota"]["1"]["best_throughput_rps"], 20.0)

    def test_compute_gate(self):
        m = common.load_manifest()
        all25 = {c: 25.0 for c in common.CLASSES}
        g = common.compute_gate(all25, m)
        self.assertAlmostEqual(g["total_index"], 25.0, places=9)
        self.assertTrue(g["all_classes_pass"])
        self.assertFalse(g["total_pass"])
        self.assertFalse(g["passed"])
        all100 = {c: 100.0 for c in common.CLASSES}
        g = common.compute_gate(all100, m)
        self.assertAlmostEqual(g["total_index"], 100.0, places=9)
        self.assertTrue(g["passed"])
        one_low = dict(all100)
        one_low["sync_full"] = 24.9
        g = common.compute_gate(one_low, m)
        self.assertFalse(g["all_classes_pass"])
        self.assertFalse(g["passed"])
        missing = dict(all100)
        missing.pop("csv_export")
        g = common.compute_gate(missing, m)
        self.assertIsNone(g["total_index"])
        self.assertFalse(g["passed"])
        self.assertIn("missing classes", g["reason"])

    def test_bootstrap_ci_deterministic_and_bounded(self):
        runs_by_scale = {
            1000: [
                {"impl": "python", "quota": 2, "concurrency": 1, "latencies": [0.1 + 0.001 * i for i in range(20)], "throughput_rps": 10.0, "valid": True, "error_count": 0},
                {"impl": "go", "quota": 2, "concurrency": 1, "latencies": [0.001 + 0.00001 * i for i in range(20)], "throughput_rps": 1000.0, "valid": True, "error_count": 0},
                {"impl": "go", "quota": 1, "concurrency": 1, "latencies": [0.001], "throughput_rps": 900.0, "valid": True, "error_count": 0},
            ]
        }
        a = common.bootstrap_class_ci(runs_by_scale, {"quota_vcpu": 2, "concurrency": 1}, [1, 2], 50, 123)
        b = common.bootstrap_class_ci(runs_by_scale, {"quota_vcpu": 2, "concurrency": 1}, [1, 2], 50, 123)
        self.assertEqual(a, b)
        self.assertIsNotNone(a["ci95"])
        self.assertLessEqual(a["ci95"][0], a["ci95"][1])
        self.assertEqual(a["samples"], 50)
        self.assertIsNone(
            common.bootstrap_class_ci(
                {1000: [runs_by_scale[1000][0]]},
                {"quota_vcpu": 2, "concurrency": 1},
                [1, 2],
                10,
                1,
            )["ci95"]
        )


class NormalizationTests(unittest.TestCase):
    def test_normalize_volatile_and_numeric_types(self):
        owner = "11111111-2222-3333-4444-555555555555"
        resp = {
            "server_timestamp": "2026-01-01T00:00:00Z",
            "snapshot": {
                "updated_at": "2026-01-01T00:00:01Z",
                "payload": {
                    "content": json.dumps(
                        {"syncId": "tx-1", "amount": 12.0, "startDay": 5, "userId": owner, "other": "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"},
                        ensure_ascii=False,
                    )
                },
            },
            "created_sync_ids": ["99999999-2222-3333-4444-555555555555"],
            "request_id": "req-1",
        }
        n = common.normalize_response(resp, owner)
        self.assertEqual(n["server_timestamp"], "<server_timestamp>")
        self.assertEqual(n["snapshot"]["updated_at"], "<server_timestamp>")
        self.assertEqual(n["snapshot"]["payload"]["content"]["$parsed"]["userId"], "<user:owner>")
        self.assertEqual(n["snapshot"]["payload"]["content"]["$parsed"]["other"], "<uuid>")
        self.assertEqual(n["created_sync_ids"], ["<uuid>"])
        self.assertEqual(n["request_id"], "<request_id>")
        # int 与 float 语义不同
        self.assertNotEqual(common.canonical_digest({"a": 1}), common.canonical_digest({"a": 1.0}))
        self.assertNotEqual(common.canonical_digest({"a": None}), common.canonical_digest({}))
        self.assertNotEqual(common.canonical_digest({"a": [1, 2]}), common.canonical_digest({"a": [2, 1]}))
        self.assertEqual(common.canonical_digest({"b": 2, "a": 1}), common.canonical_digest({"a": 1, "b": 2}))
        # 业务时间 happenedAt 不应被归一化
        c = common.normalize_response({"payload": {"content": json.dumps({"happenedAt": "2026-01-01T00:00:00+00:00"})}}, owner)
        self.assertEqual(c["payload"]["content"]["$parsed"]["happenedAt"], "2026-01-01T00:00:00+00:00")

    def test_owner_uuid_in_plain_strings(self):
        owner = "11111111-2222-3333-4444-555555555555"
        self.assertEqual(common.normalize_response({"note": f"by {owner}"}, owner)["note"], "by <user:owner>")
        self.assertEqual(common.normalize_response({"id": "not-a-uuid-123"})["id"], "not-a-uuid-123")
        # /write 批量创建的服务端随机 sync_id（prefix_ + 12 hex）归一
        norm = common.normalize_response(
            {"created_sync_ids": ["tx_0123456789ab", "tx_fedcba987654"], "seeded": ["tx-00000001", "cat-r00"]}
        )
        self.assertEqual(norm["created_sync_ids"], ["<server_id>", "<server_id>"])
        self.assertEqual(norm["seeded"], ["tx-00000001", "cat-r00"])


class SeedTests(unittest.TestCase):
    def test_catalog_counts_and_references(self):
        m = common.load_manifest()
        cat = seed.catalog(m)
        self.assertEqual(len(cat["accounts"]), 6)
        self.assertEqual(len(cat["categories"]), 20 + 20 * 3)
        self.assertEqual(len(cat["tags"]), 20)
        self.assertEqual(len(cat["budgets"]), 8)
        ids = {c["syncId"] for c in cat["categories"]}
        for c in cat["categories"]:
            if c["level"] == 2:
                self.assertIn(c["parentSyncId"], ids)
                self.assertTrue(c["parentName"])
        self.assertEqual(len(ids), len(cat["categories"]))

    def test_seed_plan_deterministic(self):
        m = common.load_manifest()
        a = seed.seed_plan_digest(m, 200)
        b = seed.seed_plan_digest(m, 200)
        self.assertEqual(a, b)
        self.assertEqual(a["counts"]["tx_changes"], 200)
        self.assertEqual(a["counts"]["user_changes"], 6 + 80 + 20)
        self.assertEqual(a["counts"]["budget_changes"], 8)
        c = seed.seed_plan_digest(m, 201)
        self.assertNotEqual(a["plan_sha256"], c["plan_sha256"])
        # 交易字段自洽
        tx = a["first_tx"]
        self.assertEqual(tx["syncId"], "tx-00000000")
        self.assertIn("happenedAt", tx)
        self.assertGreater(tx["amount"], 0)
        # 附件引用、多币种、exclude 标记覆盖（200 笔内）
        changes = seed.build_seed_changes(m, 200)
        payloads = [c["payload"] for c in changes["tx_changes"]]
        self.assertTrue(any("attachments" in p for p in payloads))
        self.assertTrue(any(p.get("currencyCode") == "USD" for p in payloads))
        self.assertTrue(any(p.get("currencyCode") == "EUR" for p in payloads))
        self.assertTrue(any(p.get("excludeFromStats") for p in payloads))
        self.assertTrue(any(p.get("excludeFromBudget") for p in payloads))
        types = {p["type"] for p in payloads}
        self.assertEqual(types, {"expense", "income", "transfer"})

    def test_seed_50k_scale_generation_digest_stable_shape(self):
        m = common.load_manifest()
        # 只验证生成逻辑（不装载服务）：50k 不应触发异常且交易数正确
        changes = seed.build_seed_changes(m, 50000)
        self.assertEqual(len(changes["tx_changes"]), 50000)
        self.assertEqual(changes["tx_changes"][-1]["entity_sync_id"], "tx-00049999")


class WorkloadTests(unittest.TestCase):
    def setUp(self):
        self.m = common.load_manifest()

    def test_six_classes_requests_deterministic(self):
        for cls in self.m["gate"]["classes"]:
            reqs = workloads.build_requests(cls, 12, 10000, self.m, "dev-1")
            reqs2 = workloads.build_requests(cls, 12, 10000, self.m, "dev-1")
            self.assertEqual(len(reqs), 12)
            self.assertEqual(
                common.canonical_digest([{k: v for k, v in r.items() if k != "body"} for r in reqs]),
                common.canonical_digest([{k: v for k, v in r.items() if k != "body"} for r in reqs2]),
            )
            for r in reqs:
                self.assertIn("method", r)
                self.assertTrue(r["path"].startswith("/api/v1/"))
                self.assertIn(r["method"], ("GET", "POST", "PATCH"))

    def test_sync_push_body_shape(self):
        reqs = workloads.build_requests("sync_push", 3, 10000, self.m, "dev-1")
        body = json.loads(reqs[0]["body"])
        self.assertEqual(body["device_id"], "dev-1")
        self.assertFalse(body["return_results"])
        self.assertEqual(len(body["changes"]), 25)
        c = body["changes"][0]
        self.assertEqual(c["entity_type"], "transaction")
        self.assertEqual(c["ledger_id"], "BENCHL01")
        self.assertEqual(c["entity_sync_id"], "bench-push-0000-00")
        self.assertEqual(c["payload"]["syncId"], c["entity_sync_id"])
        # 不同 seq 的 syncId 不冲突
        body2 = json.loads(reqs[1]["body"])
        self.assertNotEqual(body2["changes"][0]["entity_sync_id"], c["entity_sync_id"])

    def test_write_cycle_covers_batch_and_renames(self):
        reqs = workloads.build_requests("write_batch_rename", 10, 10000, self.m, "dev-1")
        kinds = [r["meta"]["kind"] for r in reqs]
        self.assertEqual(kinds.count("batch"), 6)
        self.assertEqual(kinds.count("category_rename"), 2)
        self.assertEqual(kinds.count("tag_rename"), 2)
        # 批次响应请求体: 5 items, base_change_id=0, auto_ai_tag=false
        b = json.loads(reqs[0]["body"])
        self.assertEqual(len(b["transactions"]), 5)
        self.assertEqual(b["base_change_id"], 0)
        self.assertFalse(b["auto_ai_tag"])
        # 重命名目标在单次 35 请求内不重复
        all_reqs = workloads.build_requests("write_batch_rename", 35, 10000, self.m, "dev-1")
        cat_targets = [r["meta"]["target"] for r in all_reqs if r["meta"]["kind"] == "category_rename"]
        tag_targets = [r["meta"]["target"] for r in all_reqs if r["meta"]["kind"] == "tag_rename"]
        self.assertEqual(len(cat_targets), len(set(cat_targets)))
        self.assertEqual(len(tag_targets), len(set(tag_targets)))
        # happened_at 在新写交易间唯一（并发下快照排序不依赖 txIndex）
        stamps = []
        for r in all_reqs:
            if r["meta"]["kind"] == "batch":
                stamps.extend(it["happened_at"] for it in json.loads(r["body"])["transactions"])
        self.assertEqual(len(stamps), len(set(stamps)))

    def test_stats_csv_paged_params(self):
        stats = workloads.build_requests("stats_aggregate", 8, 10000, self.m, "dev-1")
        paths = [r["path"] for r in stats]
        self.assertTrue(any("/stats" in p for p in paths))
        self.assertTrue(any("/analytics?" in p for p in paths))
        self.assertTrue(any("/net-worth-history?" in p for p in paths))
        self.assertTrue(any("/budgets/usage" in p for p in paths))
        csvs = workloads.build_requests("csv_export", 2, 10000, self.m, "dev-1")
        self.assertIn("date_from=2024-01-01T00:00:00Z", csvs[0]["path"])
        self.assertIn("date_to=2027-01-01T00:00:00Z", csvs[0]["path"])
        paged = workloads.build_requests("paged_read", 4, 10000, self.m, "dev-1")
        self.assertEqual([r["meta"]["offset"] for r in paged], [0, 2500, 5000, 7500])
        self.assertTrue(all("limit=50" in r["path"] for r in paged))
        # 200 规模 smoke
        paged_small = workloads.build_requests("paged_read", 4, 200, self.m, "dev-1")
        self.assertEqual([r["meta"]["offset"] for r in paged_small], [0, 50, 100, 150])

    def test_quick_validate(self):
        req = {"meta": {"batch_size": 25}, "seq": 0}
        ok, _, parsed = workloads.quick_validate("sync_push", 200, {}, b'{"accepted":25,"rejected":0,"conflict_count":0,"results":null}', req)
        self.assertTrue(ok)
        self.assertEqual(parsed["accepted"], 25)
        ok, detail, _ = workloads.quick_validate("sync_push", 200, {}, b'{"accepted":24,"rejected":1,"conflict_count":0}', req)
        self.assertFalse(ok)
        self.assertIn("accepted", detail)
        ok, _, _ = workloads.quick_validate("sync_push", 429, {}, b'{"detail":"rate"}', req)
        self.assertFalse(ok)
        ok, _, _ = workloads.quick_validate("csv_export", 200, {}, b"\xef\xbb\xbftype,amount\nx,1\n", {"meta": {}})
        self.assertTrue(ok)
        ok, _, _ = workloads.quick_validate("csv_export", 200, {}, b"type,amount\n", {"meta": {}})
        self.assertFalse(ok)
        ok, _, _ = workloads.quick_validate("sync_full", 200, {}, b'{"snapshot":{"payload":{"content":"{}"}}}', {"meta": {}})
        self.assertTrue(ok)
        ok, _, _ = workloads.quick_validate("sync_full", 200, {}, b'{"snapshot":null}', {"meta": {}})
        self.assertTrue(ok)  # 轻量校验只查 snapshot 字段；语义全量在 equivalence 校验
        ok, _, _ = workloads.quick_validate(
            "paged_read",
            200,
            {},
            json.dumps({"items": [{"id": i} for i in range(50)], "total": 10000}).encode(),
            {"meta": {"scale": 10000, "offset": 2500, "limit": 50}},
        )
        self.assertTrue(ok)
        ok, _, _ = workloads.quick_validate(
            "paged_read",
            200,
            {},
            json.dumps({"items": [], "total": 10000}).encode(),
            {"meta": {"scale": 10000, "offset": 2500, "limit": 50}},
        )
        self.assertFalse(ok)


class MockHandler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    calls = 0
    lock = threading.Lock()

    def log_message(self, fmt, *args):
        return

    def do_POST(self):
        length = int(self.headers.get("Content-Length", "0"))
        body = self.rfile.read(length)
        if self.path == "/api/v1/sync/push":
            payload = json.loads(body.decode())
            data = json.dumps(
                {"accepted": len(payload["changes"]), "rejected": 0, "conflict_count": 0, "results": None}
            ).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)
        else:
            self.send_response(404)
            self.send_header("Content-Length", "0")
            self.end_headers()

    def do_GET(self):
        if self.path == "/ready":
            data = b'{"status":"ready"}'
            self.send_response(200)
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)
        else:
            self.send_response(404)
            self.send_header("Content-Length", "0")
            self.end_headers()


class MockServerTests(unittest.TestCase):
    def test_http_client_and_worker_against_mock_server(self):
        server = ThreadingHTTPServer(("127.0.0.1", 0), MockHandler)
        port = server.server_address[1]
        t = threading.Thread(target=server.serve_forever, daemon=True)
        t.start()
        try:
            c = bench.HttpClient("127.0.0.1", port, timeout=5)
            r = bench.request_with_retry(c, "GET", "/ready", {"Connection": "keep-alive"}, None)
            self.assertEqual(r["status"], 200)
            c.close()
            m = common.load_manifest()
            args = SimpleNamespace(request_timeout=5.0)
            out_dir = Path(tempfile.mkdtemp(prefix="bench-test-"))
            runner = bench.BenchmarkRunner.__new__(bench.BenchmarkRunner)
            runner.args = args
            runner.manifest = m
            reqs = workloads.build_requests("sync_push", 12, 10000, m, "dev-1")
            owner = {"access_token": "tok", "device_id": "dev-1"}
            res = runner._run_requests(reqs, 4, port, owner, "sync_push")
            self.assertEqual(res["total"], 12)
            self.assertEqual(res["success"], 12)
            self.assertEqual(res["errors"], 0)
            self.assertEqual(len(res["latencies"]), 12)
            self.assertGreater(res["throughput_rps"], 0)
            self.assertEqual(len(res["error_samples"]), 0)
        finally:
            server.shutdown()
            server.server_close()

    def test_worker_counts_http_errors(self):
        server = ThreadingHTTPServer(("127.0.0.1", 0), MockHandler)
        port = server.server_address[1]
        t = threading.Thread(target=server.serve_forever, daemon=True)
        t.start()
        try:
            m = common.load_manifest()
            runner = bench.BenchmarkRunner.__new__(bench.BenchmarkRunner)
            runner.args = SimpleNamespace(request_timeout=5.0)
            runner.manifest = m
            reqs = workloads.build_requests("sync_push", 4, 10000, m, "dev-1")
            # 错误路径：不存在的路径 => 404 -> quick_validate 失败
            bad = [dict(r, path="/no-such") for r in reqs]
            res = runner._run_requests(bad, 2, port, {"access_token": "t", "device_id": "d"}, "sync_push")
            self.assertEqual(res["success"], 0)
            self.assertEqual(res["errors"], 4)
            self.assertLessEqual(len(res["error_samples"]), 5)
        finally:
            server.shutdown()
            server.server_close()


class ProbeAndReportTests(unittest.TestCase):
    def _fake_probe(self, **over):
        probe = {
            "go": {"ok": True, "version_output": "go version go1.27.5 windows/amd64", "expected_version": "1.27.5", "version_matches_manifest": True},
            "python": {"version": "3.12.0", "modules": {}, "missing_modules": [], "local_upstream_ready": True, "version_matches_manifest": True, "requirements_lock": {"present": True, "sha256": "x"}, "executable": "python"},
            "docker": {"client_executable": None, "daemon_ready": False, "expected_runtime_image": common.DOCKER_RUNTIME_IMAGE, "runtime_image_present": False, "probe_error": "daemon unavailable", "expected_image": "python:3.12-slim"},
            "upstream": {"commit": "fbcd7d5abc", "expected_commit": "fbcd7d5", "matches_manifest": True},
            "machine": {},
            "repo": {},
        }
        probe.update(over)
        return probe

    def test_blockers_gate_vs_baseline(self):
        m = common.load_manifest()
        gate = m["profiles"]["gate"]
        probe = self._fake_probe()
        blocking, warnings = bench.relevant_blockers(probe, m, "both", gate, "local")
        self.assertEqual(blocking, [])
        missing_py = self._fake_probe()
        missing_py["python"]["local_upstream_ready"] = False
        missing_py["python"]["missing_modules"] = ["fastapi"]
        blocking, _ = bench.relevant_blockers(missing_py, m, "both", gate, "local")
        self.assertTrue(any(b["code"] == "BLOCKED_PYTHON_DEPS" for b in blocking))
        # go-only 非 gate 基线不因缺 Python 依赖被阻塞，但记录 warning
        blocking, warnings = bench.relevant_blockers(missing_py, m, "go", m["profiles"]["baseline_go"], "local")
        self.assertEqual(blocking, [])
        self.assertTrue(any(b["code"] == "BLOCKED_PYTHON_DEPS" for b in warnings))
        # gate profile 单侧直接阻塞
        blocking, _ = bench.relevant_blockers(probe, m, "go", gate, "local")
        self.assertTrue(any(b["code"] == "BLOCKED_GATE_REQUIRES_BOTH_SIDES" for b in blocking))
        # docker runtime 缺镜像
        probe2 = self._fake_probe()
        probe2["docker"]["daemon_ready"] = True
        probe2["docker"]["client_executable"] = "docker"
        probe2["docker"]["runtime_image_present"] = False
        blocking, _ = bench.relevant_blockers(probe2, m, "both", gate, "docker")
        self.assertTrue(any(b["code"] == "BLOCKED_DOCKER_IMAGE" for b in blocking))
        # 版本不符在 gate profile 下阻塞
        probe3 = self._fake_probe()
        probe3["go"]["version_matches_manifest"] = False
        blocking, _ = bench.relevant_blockers(probe3, m, "both", gate, "local")
        self.assertTrue(any(b["code"] == "BLOCKED_GO_VERSION" for b in blocking))

    def _args(self):
        return SimpleNamespace(profile="gate", side="both")

    def test_blocked_report_never_allows_claim(self):
        m = common.load_manifest()
        probe = self._fake_probe()
        args = self._args()
        with tempfile.TemporaryDirectory() as tmp:
            out = Path(tmp)
            with mock.patch("sys.stdout"):
                report = bench.write_blocked_report(out, m, args, probe, [{"code": "BLOCKED_X", "detail": "missing"}])
            self.assertEqual(report["status"], "blocked")
            self.assertFalse(report["gate_claim_allowed"])
            self.assertTrue((out / "report.json").is_file())
            md = (out / "report.md").read_text(encoding="utf-8")
            self.assertIn("gate_claim_allowed", md)
            self.assertIn("BLOCKED_X", md)
            self.assertIn("false", md.lower())

    def test_blocked_report_render_contains_no_claim(self):
        m = common.load_manifest()
        probe = self._fake_probe()
        with tempfile.TemporaryDirectory() as tmp:
            with mock.patch("sys.stdout"):
                report = bench.write_blocked_report(Path(tmp), m, self._args(), probe, [{"code": "BLOCKED_Y", "detail": "x"}])
            self.assertFalse(report["gate_claim_allowed"])
            self.assertEqual(report["gate"]["passed"], False)

    def test_missing_probe_environment_structure(self):
        # 只测试纯函数结构，不调用 probe_environment（避免 docker/CLI 慢探测）
        probe = self._fake_probe()
        self.assertTrue(probe["go"]["version_matches_manifest"])
        self.assertTrue(probe["python"]["requirements_lock"]["present"])

    def test_compare_equivalence_two_sides(self):
        m = common.load_manifest()
        runner = bench.BenchmarkRunner.__new__(bench.BenchmarkRunner)
        runner.manifest = m
        base_digest = {"status": 200, "semantic_sha256": "abc"}
        runner.equiv = {
            ("python", 200, "sync_full"): {
                "request_digests": [base_digest],
                "state_before": {"combined": "s0"},
                "state_after": {"combined": "s0"},
                "state_unchanged": True,
            },
            ("go", 200, "sync_full"): {
                "request_digests": [base_digest],
                "state_before": {"combined": "s0"},
                "state_after": {"combined": "s0"},
                "state_unchanged": True,
            },
        }
        res = runner.compare_equivalence("sync_full", 200)
        self.assertTrue(res["passed"])
        self.assertEqual(res["requests_compared"], 1)
        runner.equiv[("go", 200, "sync_full")]["request_digests"] = [{"status": 200, "semantic_sha256": "xyz"}]
        res = runner.compare_equivalence("sync_full", 200)
        self.assertFalse(res["passed"])
        self.assertTrue(any("request[0]" in x for x in res["mismatches"]))
        # 只读类被修改 -> 失败
        runner.equiv[("go", 200, "sync_full")]["request_digests"] = [base_digest]
        runner.equiv[("go", 200, "sync_full")]["state_unchanged"] = False
        res = runner.compare_equivalence("sync_full", 200)
        self.assertFalse(res["passed"])
        self.assertTrue(any("read-only class mutated state" in x for x in res["mismatches"]))


if __name__ == "__main__":
    unittest.main(verbosity=2)
