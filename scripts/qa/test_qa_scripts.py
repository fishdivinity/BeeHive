#!/usr/bin/env python3
"""Standard-library self-tests for the release evidence and Web artifact QA scripts.

Run directly:  python scripts/qa/test_qa_scripts.py
All positive fixtures are built in-memory from the schemas documented in the
scripts and written to a system temporary directory that is removed
automatically; no filled Pass evidence is stored in the repo.
"""

from __future__ import annotations

import copy
import json
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
VALIDATOR = REPO_ROOT / "scripts" / "qa" / "check_release_evidence.py"
WEB_CHECKER = REPO_ROOT / "scripts" / "qa" / "check_web_artifact.py"
ALLOWLIST = REPO_ROOT / "scripts" / "qa" / "parity_allowlist.json"
CASES = REPO_ROOT / "scripts" / "qa" / "parity_cases.json"

VALID_SHA = "a" * 64


def run_script(script: Path, *args: object) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        [sys.executable, str(script), *[str(a) for a in args]],
        capture_output=True,
        text=True,
        encoding="utf-8",
        errors="replace",
        timeout=60,
    )


def valid_evidence() -> list[dict]:
    return [{"type": "screenshot", "locator": "vault/sample.png", "sha256": VALID_SHA, "redacted": True}]


def device_template() -> dict:
    items = [f"AC-{i:02d}" for i in range(1, 17)]
    devices = [
        {
            "device_id": "ios-1",
            "platform": "ios",
            "model": "",
            "os_version": "",
            "app_version": "",
            "build": "",
        },
        {
            "device_id": "android-1",
            "platform": "android",
            "model": "",
            "os_version": "",
            "app_version": "",
            "build": "",
        },
    ]
    results = [
        {
            "item_id": item_id,
            "device_id": device["device_id"],
            "account": "",
            "executed_at": "",
            "result": "Pending",
            "owner": "",
            "evidence": [],
            "note": "",
            "blocker": "",
        }
        for item_id in items
        for device in devices
    ]
    return {
        "schema_version": 1,
        "kind": "device_acceptance",
        "title": "Device acceptance evidence record (all results Pending)",
        "status": "draft",
        "release": "",
        "service": {"base_url": "", "version": "", "commit": "", "build_time": ""},
        "devices": devices,
        "items": items,
        "results": results,
        "dependencies": {
            "ios_device": "pending",
            "android_device": "pending",
            "deployable_linux_image": "pending",
            "reachable_https_or_lan": "pending",
            "web_artifact": "pending",
        },
        "notes": "Copy this fixture to restricted storage before filling it in; redact evidence and record sha256.",
    }


def gray_template() -> dict:
    checks = [
        {
            "id": f"C-{i:02d}",
            "name": f"Release check {i:02d}",
            "status": "Pending",
            "evidence": [],
            "note": "",
        }
        for i in range(1, 14)
    ]
    stops = [
        {
            "id": f"STOP-{i:02d}",
            "condition": f"Stop condition {i:02d}",
            "triggered": None,
            "action": "Stop and roll back",
        }
        for i in range(1, 11)
    ]
    return {
        "schema_version": 1,
        "kind": "gray_rollback_drill",
        "title": "Gray rollout / rollback drill evidence record (all statuses Pending)",
        "status": "draft",
        "environment": {
            "mode": "isolated_copy",
            "service_url": "",
            "data_source": "",
            "source_commit": "",
            "target_image": "",
            "python_image": "",
            "data_scale": "",
            "operators": [],
        },
        "rollback_prerequisites": {
            "migration_policy": "pending",
            "rollback_window_rpo_owner": "pending",
        },
        "rpo": {"target": "", "actual": "", "rollback_window": "", "rollback_owner": ""},
        "phases": {
            phase: {
                "status": "Pending",
                "owner": "",
                "started_at": "",
                "finished_at": "",
                "evidence": [],
                "notes": "",
            }
            for phase in ("R", "S", "W")
        },
        "checks": checks,
        "rollback_paths": {
            path: {"status": "Pending", "owner": "", "evidence": [], "notes": ""}
            for path in ("A_pre_upgrade_backup", "B_reverse_export_old_image")
        },
        "stop_conditions": stops,
        "decision_log": [],
        "signoff": {"release_owner": "", "rollback_owner": "", "accept_loss": ""},
        "artifacts": [],
        "notes": "Copy this fixture to restricted storage before filling it in.",
    }


def passed_device() -> dict:
    data = device_template()
    data["status"] = "passed"
    data["release"] = "1.0.0"
    data["service"] = {
        "base_url": "https://beehive.example.invalid",
        "version": "1.11.0",
        "commit": "abcdef1",
        "build_time": "2026-12-22T00:00:00Z",
    }
    for device in data["devices"]:
        device.update(model="test-device", os_version="OS 1", app_version="4.1.0", build="100")
    for result in data["results"]:
        result.update(
            account="tester@example.invalid",
            executed_at="2026-12-22T12:30:00+08:00",
            result="Pass",
            owner="tester",
            evidence=valid_evidence(),
        )
    return data


def passed_gray() -> dict:
    data = gray_template()
    data["status"] = "passed"
    data["environment"].update(
        mode="isolated_copy",
        service_url="https://beehive-test.example.invalid",
        data_source="isolated copy of fixture",
        source_commit="abcdef1",
        target_image="beehive:test",
        python_image="beecount-cloud:test",
        data_scale="fixture",
        operators=["tester"],
    )
    data["rollback_prerequisites"] = {
        "migration_policy": "confirmed",
        "rollback_window_rpo_owner": "confirmed",
    }
    data["rpo"].update(
        target="zero writes before switch",
        actual="zero writes before switch",
        rollback_window="maintenance window",
        rollback_owner="tester",
    )
    evidence = valid_evidence()
    for phase in data["phases"].values():
        phase.update(
            status="Pass",
            owner="tester",
            started_at="2026-12-22T12:00:00+08:00",
            finished_at="2026-12-22T12:10:00+08:00",
            evidence=copy.deepcopy(evidence),
            notes="",
        )
    for check in data["checks"]:
        check.update(status="Pass", evidence=copy.deepcopy(evidence), note="")
    for path in data["rollback_paths"].values():
        path.update(status="Pass", owner="tester", evidence=copy.deepcopy(evidence), notes="")
    for stop in data["stop_conditions"]:
        stop["triggered"] = False
    data["decision_log"] = [
        {"at": "2026-12-22T12:11:00+08:00", "by": "tester", "decision": "continue"}
    ]
    data["signoff"].update(
        release_owner="release-manager", rollback_owner="tester", accept_loss="release-manager"
    )
    return data


class EvidenceCheckerTestCase(unittest.TestCase):
    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory(prefix="release-evidence-test-")
        self.tmp = Path(self._tmp.name)
        self.counter = 0

    def tearDown(self) -> None:
        self._tmp.cleanup()

    def write_json(self, data: dict, name: str | None = None) -> Path:
        self.counter += 1
        path = self.tmp / (name or f"case-{self.counter}.json")
        path.write_text(json.dumps(data, ensure_ascii=False), encoding="utf-8")
        return path

    def assert_exit(self, data: dict, expected: int, *flags: str) -> subprocess.CompletedProcess[str]:
        proc = run_script(VALIDATOR, "--file", self.write_json(data), *flags)
        self.assertEqual(
            proc.returncode,
            expected,
            f"expected exit {expected}, got {proc.returncode}\nSTDOUT:\n{proc.stdout}\nSTDERR:\n{proc.stderr}",
        )
        return proc

    # ----- 基线夹具 / 正例 -----

    def test_default_fixtures_pass(self) -> None:
        for data in (device_template(), gray_template()):
            proc = self.assert_exit(data, 0)
            self.assertIn("OK:", proc.stdout)

    def test_full_device_pass_positive(self) -> None:
        data = passed_device()
        self.assertEqual(len(data["results"]), 32)
        proc = self.assert_exit(data, 0, "--require-passed")
        self.assertIn("pass=32", proc.stdout)
        # 只有在传入 --require-passed 时才接受 status=passed。
        self.assert_exit(data, 1, "--require-complete")

    def test_device_complete_failed_and_blocked_positive(self) -> None:
        data = passed_device()
        data["status"] = "failed"
        data["results"][0].update(result="Fail", note="observed mismatch", owner="tester")
        data["results"][1].update(result="Blocked", blocker="missing test account", owner="tester")
        proc = self.assert_exit(data, 0, "--require-complete")
        self.assertIn("fail=1", proc.stdout)
        self.assertIn("blocked=1", proc.stdout)
        self.assert_exit(data, 1, "--require-passed")

    def test_full_gray_pass_positive(self) -> None:
        data = passed_gray()
        self.assertEqual(len(data["checks"]), 13)
        self.assertEqual(len(data["stop_conditions"]), 10)
        proc = self.assert_exit(data, 0, "--require-passed")
        self.assertIn("triggered=False", proc.stdout)
        self.assert_exit(data, 1, "--require-complete")

    def test_gray_complete_failed_with_triggered_stop_positive(self) -> None:
        data = passed_gray()
        data["status"] = "failed"
        data["checks"][0].update(status="Fail", note="mismatch detected", evidence=valid_evidence())
        data["stop_conditions"][0]["triggered"] = True
        data["decision_log"] = [{"at": "2026-12-22T12:11:00+08:00", "by": "tester", "decision": "stop and roll back"}]
        proc = self.assert_exit(data, 0, "--require-complete")
        self.assertIn("triggered=True", proc.stdout)
        self.assert_exit(data, 1, "--require-passed")
        # 同一份完整记录改为 passed 后必须被拒绝。
        data["status"] = "passed"
        self.assert_exit(data, 1, "--require-passed")
        self.assert_exit(data, 1)

    # ----- 固定 ID 集合 -----

    def test_device_items_truncated_rejected_in_all_modes(self) -> None:
        data = device_template()
        data["items"] = ["AC-01"]
        self.assert_exit(data, 1)
        self.assert_exit(data, 1, "--require-passed")
        p = passed_device()
        p["items"] = ["AC-01"]
        self.assert_exit(p, 1, "--require-passed")

    def test_device_items_unexpected_or_duplicate_rejected(self) -> None:
        data = device_template()
        data["items"].append("AC-17")
        self.assert_exit(data, 1)
        data = device_template()
        data["items"].append("AC-01")
        self.assert_exit(data, 1)

    def test_device_missing_result_row_rejected_when_complete(self) -> None:
        data = passed_device()
        data["status"] = "failed"
        data["results"][0].update(result="Fail", note="failure")
        data["results"].pop()  # 移除 android 的 AC-16 行
        self.assert_exit(data, 1, "--require-complete")
        # 默认模式只对覆盖不完整发出警告。
        self.assert_exit(data, 0)

    def test_device_duplicate_or_unknown_result_rejected(self) -> None:
        data = device_template()
        data["results"].append(copy.deepcopy(data["results"][0]))
        self.assert_exit(data, 1)
        data = device_template()
        data["results"][0]["item_id"] = "AC-17"
        self.assert_exit(data, 1)
        data = device_template()
        data["results"][0]["device_id"] = "ios-unknown"
        self.assert_exit(data, 1)

    def test_device_require_complete_rejects_pending(self) -> None:
        data = device_template()
        # 补齐 release/service/devices，使 Pending 行成为唯一阻塞项。
        data["release"] = "1.0.0"
        data["service"] = passed_device()["service"]
        for device in data["devices"]:
            device.update(model="m", os_version="os", app_version="app", build="1")
        disclosed = self.assert_exit(data, 1, "--require-complete")
        self.assertIn("Pending", disclosed.stdout)

    def test_gray_checks_truncated_unexpected_duplicate_rejected(self) -> None:
        data = gray_template()
        data["checks"] = data["checks"][:1]
        self.assert_exit(data, 1)
        self.assert_exit(data, 1, "--require-passed")
        data = passed_gray()
        data["checks"] = data["checks"][:1]
        self.assert_exit(data, 1, "--require-passed")
        data = passed_gray()
        data["checks"].append({"id": "C-14", "name": "extra", "status": "Pass", "evidence": valid_evidence(), "note": ""})
        self.assert_exit(data, 1, "--require-passed")
        data = passed_gray()
        data["checks"].append(copy.deepcopy(data["checks"][0]))
        self.assert_exit(data, 1, "--require-passed")

    def test_gray_stops_truncated_unexpected_duplicate_rejected(self) -> None:
        data = gray_template()
        data["stop_conditions"] = data["stop_conditions"][:1]
        self.assert_exit(data, 1)
        data = passed_gray()
        data["stop_conditions"] = data["stop_conditions"][:1]
        self.assert_exit(data, 1, "--require-passed")
        data = passed_gray()
        data["stop_conditions"].append(
            {"id": "STOP-11", "condition": "extra", "triggered": False, "action": "none"}
        )
        self.assert_exit(data, 1, "--require-passed")
        data = passed_gray()
        data["stop_conditions"].append(copy.deepcopy(data["stop_conditions"][0]))
        self.assert_exit(data, 1, "--require-passed")

    def test_gray_missing_phase_or_rollback_rejected(self) -> None:
        data = passed_gray()
        del data["phases"]["W"]
        self.assert_exit(data, 1, "--require-passed")
        data = passed_gray()
        del data["rollback_paths"]["B_reverse_export_old_image"]
        self.assert_exit(data, 1, "--require-passed")

    # ----- 触发停止 / 状态语义 -----

    def test_gray_triggered_stop_rejects_passed(self) -> None:
        for stop in ("STOP-01", "STOP-10"):
            data = passed_gray()
            for item in data["stop_conditions"]:
                if item["id"] == stop:
                    item["triggered"] = True
            self.assert_exit(data, 1, "--require-passed")
            self.assert_exit(data, 1)

    def test_gray_pending_or_inprogress_rejected_when_complete(self) -> None:
        data = passed_gray()
        data["status"] = "failed"
        data["checks"][0]["status"] = "Pending"
        data["checks"][0]["evidence"] = []
        self.assert_exit(data, 1, "--require-complete")
        data = passed_gray()
        data["status"] = "failed"
        data["phases"]["S"]["status"] = "InProgress"
        self.assert_exit(data, 1, "--require-complete")

    def test_gray_passed_only_with_require_passed(self) -> None:
        data = passed_gray()
        self.assert_exit(data, 1)
        self.assert_exit(data, 1, "--require-complete")
        self.assert_exit(data, 0, "--require-passed")

    # ----- release/service 元数据 -----

    def test_device_metadata_empty_rejected_when_strict(self) -> None:
        for field in ("release", "base_url", "version", "commit", "build_time"):
            data = passed_device()
            if field == "release":
                data["release"] = ""
            else:
                data["service"][field] = ""
            self.assert_exit(data, 1, "--require-passed")
            self.assert_exit(data, 1, "--require-complete")
        data = passed_device()
        data["release"] = ""
        self.assert_exit(data, 1, "--require-passed")

    def test_device_metadata_format_validation(self) -> None:
        bad_values = {
            "base_url": ["localhost:8080", "ftp://example.invalid", "https://", "not a url"],
            "commit": ["none", "unknown", "abc", "zzzzzzz", "0" * 7, "a" * 41],
            "build_time": ["", "2026-12-22T00:00:00", "2026-12-22 00:00:00", "not-a-time"],
        }
        for field, values in bad_values.items():
            for value in values:
                data = passed_device()
                data["service"][field] = value
                proc = self.assert_exit(data, 1, "--require-passed")
                self.assertIn("ERROR:", proc.stdout)
        # 非空时，格式错误在默认/草稿模式下也会被拒绝。
        data = device_template()
        data["service"]["commit"] = "none"
        self.assert_exit(data, 1)
        data = device_template()
        data["service"]["base_url"] = "localhost:8080"
        self.assert_exit(data, 1)

    def test_device_valid_short_commit_and_offset_time_accepted(self) -> None:
        data = passed_device()
        data["service"]["commit"] = "a1b2c3d"
        data["service"]["build_time"] = "2026-12-22T00:00:00+08:00"
        self.assert_exit(data, 0, "--require-passed")

    # ----- Pending 行 -----

    def test_device_pending_with_evidence_or_timestamp_rejected(self) -> None:
        data = device_template()
        data["results"][0]["owner"] = "pre-filled-owner"  # owner 可以预填
        self.assert_exit(data, 0)
        data = device_template()
        data["results"][0]["evidence"] = valid_evidence()
        self.assert_exit(data, 1)
        data = device_template()
        data["results"][0]["executed_at"] = "2026-12-22T12:00:00+08:00"
        self.assert_exit(data, 1)

    def test_gray_pending_with_evidence_or_timestamp_rejected(self) -> None:
        data = gray_template()
        data["phases"]["R"]["evidence"] = valid_evidence()
        self.assert_exit(data, 1)
        data = gray_template()
        data["phases"]["R"]["started_at"] = "2026-12-22T12:00:00+08:00"
        self.assert_exit(data, 1)
        data = gray_template()
        data["checks"][0]["evidence"] = valid_evidence()
        self.assert_exit(data, 1)
        data = gray_template()
        data["rollback_paths"]["A_pre_upgrade_backup"]["finished_at"] = "2026-12-22T12:00:00+08:00"
        self.assert_exit(data, 1)
        # 默认空夹具仍然通过。
        self.assert_exit(gray_template(), 0)

    def test_gray_production_requires_confirmed_rollback_prerequisites(self) -> None:
        def production_gray(prerequisites: dict) -> dict:
            data = gray_template()
            data["environment"]["mode"] = "production"
            data["rollback_prerequisites"] = prerequisites
            return data

        scenarios = [
            ({"migration_policy": "pending", "rollback_window_rpo_owner": "pending"}, 1),
            ({"migration_policy": "confirmed", "rollback_window_rpo_owner": "confirmed"}, 0),
            ({"migration_policy": "confirmed", "rollback_window_rpo_owner": "pending"}, 1),
            ({"migration_policy": "pending", "rollback_window_rpo_owner": "confirmed"}, 1),
            ({"migration_policy": "rejected", "rollback_window_rpo_owner": "confirmed"}, 1),
            ({"migration_policy": "confirmed", "rollback_window_rpo_owner": "rejected"}, 1),
            ({"migration_policy": "bogus", "rollback_window_rpo_owner": "confirmed"}, 1),
            ({"migration_policy": "confirmed", "rollback_window_rpo_owner": "bogus"}, 1),
            ({"migration_policy": "confirmed"}, 1),
        ]
        for prerequisites, expected in scenarios:
            with self.subTest(prerequisites=prerequisites, expected=expected):
                proc = self.assert_exit(production_gray(prerequisites), expected)
                if expected == 1:
                    self.assertIn("ERROR:", proc.stdout)


class WebArtifactCheckerTestCase(unittest.TestCase):
    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory(prefix="web-artifact-test-")
        self.root = Path(self._tmp.name)

    def tearDown(self) -> None:
        self._tmp.cleanup()

    def make_dist(self, html: str, files: dict[str, str]) -> Path:
        self.root = Path(tempfile.mkdtemp(dir=self._tmp.name))
        for name, content in files.items():
            target = self.root / name
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_text(content, encoding="utf-8")
        (self.root / "index.html").write_text(html, encoding="utf-8")
        return self.root

    def run_web(self, dist: Path) -> subprocess.CompletedProcess[str]:
        return run_script(WEB_CHECKER, "--dir", dist)

    def test_good_artifact_passes(self) -> None:
        dist = self.make_dist(
            '<html><body><a href="https://github.com/fishdivinity/BeeHive">source</a>'
            '<script src="assets/app.js"></script></body></html>',
            {"assets/app.js": "console.log('ok')"},
        )
        proc = self.run_web(dist)
        self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)

    def test_protocol_relative_external_ref_is_not_missing_local(self) -> None:
        dist = self.make_dist(
            '<html><body><a href="https://github.com/fishdivinity/BeeHive">source</a>'
            '<script src="//cdn.example.com/x.js"></script></body></html>',
            {"assets/app.js": "ok"},
        )
        proc = self.run_web(dist)
        self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)

    def test_case_mismatch_is_rejected_even_on_windows(self) -> None:
        dist = self.make_dist(
            '<html><body><a href="https://github.com/fishdivinity/BeeHive">source</a>'
            '<script src="assets/App.js"></script></body></html>',
            {"assets/app.js": "ok"},
        )
        proc = self.run_web(dist)
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("case mismatch", proc.stdout)

    def test_missing_local_asset_and_source_url_rejected(self) -> None:
        dist = self.make_dist(
            '<html><body><script src="assets/missing.js"></script></body></html>',
            {"assets/app.js": "ok"},
        )
        proc = self.run_web(dist)
        self.assertEqual(proc.returncode, 1)
        self.assertIn("target missing", proc.stdout)
        self.assertIn("source URL", proc.stdout)

    def test_upstream_artifact_requires_metadata_and_upstream_source(self) -> None:
        files = {
            "assets/app.js": "console.log('ok')",
            "UPSTREAM-LICENSE": "AGPL text",
            "UPSTREAM-THIRD-PARTY-NOTICES.md": "notices",
            "UPSTREAM-REVISION.txt": "upstream_revision=abc\n",
            "UPSTREAM-BUILD-PATCH.diff": "diff",
        }
        html = (
            '<html><body><a href="https://github.com/fishdivinity/BeeHive">source</a>'
            '<a href="https://github.com/TNT-Likely/BeeCount-Cloud/tree/abc/frontend">upstream</a>'
            '<script src="assets/app.js"></script></body></html>'
        )
        dist = self.make_dist(html, files)
        proc = self.run_web(dist)
        self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)

        (dist / "UPSTREAM-BUILD-PATCH.diff").unlink()
        proc = self.run_web(dist)
        self.assertEqual(proc.returncode, 1)
        self.assertIn("UPSTREAM-BUILD-PATCH.diff", proc.stdout)

        missing_link = self.make_dist(
            '<html><body><a href="https://github.com/fishdivinity/BeeHive">source</a>'
            '<script src="assets/app.js"></script></body></html>',
            files,
        )
        proc = self.run_web(missing_link)
        self.assertEqual(proc.returncode, 1)
        self.assertIn("upstream source URL", proc.stdout)


class ParityMetadataTestCase(unittest.TestCase):
    def test_allowlist_and_cases_bidirectional_references(self) -> None:
        allowlist = json.loads(ALLOWLIST.read_text(encoding="utf-8"))
        cases_doc = json.loads(CASES.read_text(encoding="utf-8"))
        entries = allowlist["entries"]
        exemptions = allowlist["exemptions"]
        encoder_limits = allowlist["encoder_limitations"]
        self.assertEqual((len(entries), len(exemptions), len(encoder_limits)), (8, 2, 4))
        all_ids = [item["id"] for item in (*entries, *encoder_limits, *exemptions)]
        self.assertEqual(len(all_ids), 14)
        self.assertEqual(len(set(all_ids)), 14)

        case_by_id: dict[str, dict] = {}
        for case in cases_doc["cases"]:
            self.assertNotIn(case["id"], case_by_id, f"duplicate case id {case['id']}")
            case_by_id[case["id"]] = case
        self.assertEqual(len(case_by_id), 19)

        mapped_owners = {item["id"]: item for item in (*entries, *exemptions)}
        for case in cases_doc["cases"]:
            refs = case.get("allowlist", [])
            self.assertEqual(len(refs), len(set(refs)), f"duplicate allowlist ref in {case['id']}")
            for ref in refs:
                self.assertIn(ref, mapped_owners, f"{case['id']} references unknown allowlist id {ref}")
                self.assertIn(
                    case["id"],
                    mapped_owners[ref].get("cases", []),
                    f"{case['id']} -> {ref} is missing from {ref}.cases",
                )
            if case.get("compare") == "contract_exempt":
                self.assertTrue(refs, f"{case['id']} is contract_exempt without an exemption id")

        for owner in mapped_owners.values():
            listed = owner.get("cases", [])
            self.assertEqual(len(listed), len(set(listed)), f"duplicate case ref in {owner['id']}")
            for case_id in listed:
                self.assertIn(case_id, case_by_id, f"{owner['id']} references unknown case {case_id}")
                self.assertIn(
                    owner["id"],
                    case_by_id[case_id].get("allowlist", []),
                    f"{owner['id']} lists {case_id} but the case does not reference it",
                )
            expected = {
                case_id for case_id, case in case_by_id.items() if owner["id"] in case.get("allowlist", [])
            }
            self.assertEqual(set(listed), expected, f"{owner['id']} cases mapping is incomplete")


if __name__ == "__main__":
    unittest.main(verbosity=2)
