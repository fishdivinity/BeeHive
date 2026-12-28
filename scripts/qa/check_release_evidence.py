#!/usr/bin/env python3
"""Validate release evidence records (device acceptance / gray-rollback drill).

The required sets are fixed below and cannot be shrunk by the record:
  - device: AC-01..AC-16, at least one iOS and one Android device, every
    declared device x every AC has exactly one result row;
  - gray: phases R/S/W, checks C-01..C-13 and stop conditions STOP-01..STOP-10,
    plus both rollback paths.
Required ID sets are constants in this script; a record cannot shrink the
checklist by omitting rows from its own "items"/"checks"/"stop_conditions".

Flag semantics (device and gray):
  default           structural validation; Pending/draft records are allowed.
                    Any Pass still needs owner, time and hashed evidence.
  --require-complete  every required row is filled and terminal
                    (Pass/Fail/Blocked; no Pending/InProgress). A complete
                    failed/blocked record is allowed; status=passed is NOT.
  --require-passed    complete AND every row is Pass AND status=passed AND
                    no stop condition is triggered.

Templates are intentionally incomplete ("Pending" rows); default-mode records
may contain Pending rows. This validator cannot prove that a real device or
production drill happened.

Exit codes: 0 = record is structurally valid for the requested mode;
1 = invalid or missing required evidence/fields; 2 = usage error.
"""

from __future__ import annotations

import argparse
import datetime as dt
import json
import re
import sys
from collections import Counter
from pathlib import Path
from urllib.parse import urlsplit

SHA256_RE = re.compile(r"^[0-9a-f]{64}$")
COMMIT_RE = re.compile(r"^[0-9a-fA-F]{7,40}$")

# Fixed schema sets (do not derive these from the record being validated).
REQUIRED_AC_ITEMS = tuple(f"AC-{i:02d}" for i in range(1, 17))
REQUIRED_CHECKS = tuple(f"C-{i:02d}" for i in range(1, 14))
REQUIRED_STOPS = tuple(f"STOP-{i:02d}" for i in range(1, 11))
REQUIRED_PHASES = ("R", "S", "W")
REQUIRED_ROLLBACK_PATHS = ("A_pre_upgrade_backup", "B_reverse_export_old_image")

RESULT_VALUES = {"Pending", "Pass", "Fail", "Blocked"}
TERMINAL_RESULTS = {"Pass", "Fail", "Blocked"}
GRAY_STATUS_VALUES = {"Pending", "InProgress", "Pass", "Fail", "Blocked"}
GRAY_TERMINAL_VALUES = {"Pass", "Fail", "Blocked"}
RECORD_STATUS_VALUES = {"draft", "in_progress", "passed", "failed", "blocked"}
EVIDENCE_TYPES = {"screenshot", "video", "log", "api", "db", "report", "artifact", "other"}
DEPENDENCY_VALUES = {"pending", "confirmed", "rejected", "not_applicable"}
PLACEHOLDER_TEXT = {"dev", "none", "unknown", "change-me"}


def parse_iso8601(value: object) -> dt.datetime | None:
    if not isinstance(value, str) or not value.strip():
        return None
    text = value.strip()
    if text.endswith("Z"):
        text = text[:-1] + "+00:00"
    try:
        parsed = dt.datetime.fromisoformat(text)
    except ValueError:
        return None
    if parsed.tzinfo is None:
        return None
    return parsed


class Validator:
    def __init__(self, kind: str):
        self.kind = kind
        self.errors: list[str] = []
        self.warnings: list[str] = []

    def err(self, message: str) -> None:
        self.errors.append(message)

    def warn(self, message: str) -> None:
        self.warnings.append(message)

    def check_exact_ids(self, actual: list[str], required: tuple[str, ...], where: str) -> None:
        """Require actual to contain every required id exactly once, nothing else."""
        counts = Counter(actual)
        for item in required:
            if counts[item] > 1:
                self.err(f"{where}: duplicate id {item}")
        for item, count in counts.items():
            if item not in required:
                self.err(f"{where}: unexpected id {item}")
        missing = [item for item in required if counts[item] == 0]
        if missing:
            self.err(f"{where}: missing required ids {', '.join(missing)}")

    def check_evidence(self, evidence: object, where: str) -> int:
        if not isinstance(evidence, list):
            self.err(f"{where}.evidence must be a list")
            return 0
        for index, item in enumerate(evidence):
            item_where = f"{where}.evidence[{index}]"
            if not isinstance(item, dict):
                self.err(f"{item_where} must be an object")
                continue
            etype = item.get("type")
            if etype not in EVIDENCE_TYPES:
                self.err(f"{item_where}.type must be one of {sorted(EVIDENCE_TYPES)}")
            locator = item.get("locator")
            if not isinstance(locator, str) or not locator.strip():
                self.err(f"{item_where}.locator must be a non-empty string")
            digest = item.get("sha256")
            if not isinstance(digest, str) or not SHA256_RE.match(digest.strip().lower()):
                self.err(f"{item_where}.sha256 must be a 64-char hex SHA-256")
            if item.get("redacted") is not True:
                self.warn(f"{item_where}.redacted is not true; confirm tokens/emails are redacted before sharing")
        return len(evidence)

    def check_service_metadata(self, data: dict, strict: bool) -> None:
        """Always validate non-empty metadata; strict modes require all fields."""
        where = "device"
        record_status = data.get("status")
        release = data.get("release")
        if not isinstance(release, str):
            self.err(f"{where}.release must be a string")
            release = ""
        if release.strip() and release.strip().lower() in PLACEHOLDER_TEXT:
            self.warn(f"{where}.release={release.strip()!r} looks like a placeholder; use the actual release identifier")

        service = data.get("service")
        if not isinstance(service, dict):
            self.err(f"{where}.service must be an object")
            service = {}
        values: dict[str, str] = {}
        for key in ("base_url", "version", "commit", "build_time"):
            raw = service.get(key)
            if not isinstance(raw, str):
                self.err(f"{where}.service.{key} must be a string")
                raw = ""
            values[key] = raw.strip()

        base_url = values["base_url"]
        if base_url:
            try:
                parsed = urlsplit(base_url)
                if parsed.scheme not in ("http", "https") or not parsed.netloc:
                    self.err(f"{where}.service.base_url must be http(s) with a host (got {base_url!r})")
            except ValueError as exc:
                self.err(f"{where}.service.base_url is not a valid URL ({exc})")
        version = values["version"]
        if version and version.lower() in PLACEHOLDER_TEXT:
            self.warn(f"{where}.service.version={version!r} looks like a placeholder; copy it from GET /api/v1/version")
        commit = values["commit"]
        if commit:
            if not COMMIT_RE.match(commit):
                self.err(f"{where}.service.commit must be 7-40 hex characters (got {commit!r})")
            elif set(commit) == {"0"}:
                self.err(f"{where}.service.commit must not be all zeroes (got {commit!r})")
        build_time = values["build_time"]
        if build_time and parse_iso8601(build_time) is None:
            self.err(f"{where}.service.build_time must be ISO-8601 with timezone (got {build_time!r})")

        # --require-complete / --require-passed / status=passed require all of them.
        if strict or record_status == "passed":
            for label, raw in (("release", release), ("service.base_url", values["base_url"]),
                               ("service.version", values["version"]), ("service.commit", values["commit"]),
                               ("service.build_time", values["build_time"])):
                if not raw.strip():
                    self.err(f"{where}.{label} is required for a complete/passed record")

    # ---------- device acceptance ----------

    def validate_device(self, data: dict, require_complete: bool, require_passed: bool) -> None:
        where = "device"
        record_status = data.get("status")
        if record_status not in RECORD_STATUS_VALUES:
            self.err(f"{where}.status must be one of {sorted(RECORD_STATUS_VALUES)}")
        strict = require_complete or require_passed

        self.check_service_metadata(data, strict)

        items_raw = data.get("items")
        if not isinstance(items_raw, list) or not all(isinstance(x, str) and x for x in items_raw):
            self.err(f"{where}.items must be a list of item ids")
            items_actual: list[str] = []
        else:
            items_actual = list(items_raw)
        self.check_exact_ids(items_actual, REQUIRED_AC_ITEMS, f"{where}.items")
        canonical_items = set(REQUIRED_AC_ITEMS)

        devices_raw = data.get("devices")
        devices: dict[str, dict] = {}
        platforms: set[str] = set()
        if not isinstance(devices_raw, list):
            self.err(f"{where}.devices must be a list")
            devices_raw = []
        for index, device in enumerate(devices_raw):
            dw = f"{where}.devices[{index}]"
            if not isinstance(device, dict):
                self.err(f"{dw} must be an object")
                continue
            did = device.get("device_id")
            if not isinstance(did, str) or not did.strip():
                self.err(f"{dw}.device_id must be a non-empty string")
                continue
            if did in devices:
                self.err(f"{dw}.device_id duplicate: {did}")
                continue
            platform = device.get("platform")
            if platform not in ("ios", "android"):
                self.err(f"{dw}.platform must be ios or android")
            else:
                platforms.add(platform)
            devices[did] = device

        results_raw = data.get("results")
        if not isinstance(results_raw, list):
            self.err(f"{where}.results must be a list")
            results_raw = []
        seen_pairs: set[tuple[str, str]] = set()
        pending = 0
        passed = 0
        failed = 0
        blocked = 0
        covered_items_by_device: dict[str, set[str]] = {did: set() for did in devices}
        for index, result in enumerate(results_raw):
            rw = f"{where}.results[{index}]"
            if not isinstance(result, dict):
                self.err(f"{rw} must be an object")
                continue
            item_id = result.get("item_id")
            device_id = result.get("device_id")
            if item_id not in canonical_items:
                self.err(f"{rw}.item_id {item_id!r} is not one of AC-01..AC-16")
            if device_id not in devices:
                self.err(f"{rw}.device_id {device_id!r} is not in device.devices")
            else:
                if item_id in canonical_items:
                    covered_items_by_device[device_id].add(item_id)
            pair = (str(item_id), str(device_id))
            if pair in seen_pairs:
                self.err(f"{rw}: duplicate result for item={item_id} device={device_id}")
            seen_pairs.add(pair)
            status = result.get("result")
            if status not in RESULT_VALUES:
                self.err(f"{rw}.result must be one of {sorted(RESULT_VALUES)}")
                continue
            if status == "Pending":
                # A Pending row must not carry evidence or an execution timestamp.
                ev = result.get("evidence")
                if ev is not None and not (isinstance(ev, list) and len(ev) == 0):
                    self.err(f"{rw}: Pending must not carry evidence")
                ts = result.get("executed_at")
                if ts is not None and (not isinstance(ts, str) or ts.strip()):
                    self.err(f"{rw}: Pending must not carry executed_at")
                pending += 1
                continue
            owner = result.get("owner")
            if not isinstance(owner, str) or not owner.strip():
                self.err(f"{rw}.owner is required for result={status}")
            device = devices.get(str(device_id), {})
            for meta in ("model", "os_version", "app_version", "build"):
                value = device.get(meta)
                if not isinstance(value, str) or not value.strip():
                    self.err(f"{rw}: device {device_id} missing {meta} for result={status}")
            account = result.get("account")
            if not isinstance(account, str) or not account.strip():
                self.err(f"{rw}.account is required for result={status}")
            if parse_iso8601(result.get("executed_at")) is None:
                self.err(f"{rw}.executed_at must be an ISO-8601 timestamp with timezone for result={status}")
            if status == "Pass":
                passed += 1
                if self.check_evidence(result.get("evidence"), rw) == 0:
                    self.err(f"{rw}: Pass requires at least one evidence item with sha256")
            elif status == "Fail":
                failed += 1
                if not isinstance(result.get("note"), str) or not result.get("note", "").strip():
                    self.err(f"{rw}: Fail requires a non-empty note")
                if self.check_evidence(result.get("evidence"), rw) == 0:
                    self.warn(f"{rw}: Fail has no evidence; attach the failing screenshot/log/report")
            else:  # Blocked
                blocked += 1
                if not isinstance(result.get("blocker"), str) or not result.get("blocker", "").strip():
                    self.err(f"{rw}: Blocked requires a non-empty blocker")
                if self.check_evidence(result.get("evidence"), rw) == 0:
                    self.warn(f"{rw}: Blocked has no evidence; attach the blocking message/report")

        for did, covered in covered_items_by_device.items():
            missing = [item for item in REQUIRED_AC_ITEMS if item not in covered]
            if missing:
                message = f"device {did}: missing result rows for {', '.join(missing)}"
                if strict:
                    self.err(message)
                else:
                    self.warn(message)

        if strict:
            if "ios" not in platforms or "android" not in platforms:
                self.err("complete record requires at least one ios and one android device")
            for device in devices_raw:
                if not isinstance(device, dict):
                    continue
                for meta in ("model", "os_version", "app_version", "build"):
                    value = device.get(meta)
                    if not isinstance(value, str) or not value.strip():
                        self.err(f"device {device.get('device_id')}: {meta} is required when record is complete")
            if pending:
                self.err(f"complete record still has {pending} Pending result rows")
            if not devices:
                self.err("complete record has no devices")

        if record_status == "passed":
            if not require_passed:
                self.err("status=passed is not allowed unless validated with --require-passed")
            if pending or failed or blocked or passed == 0:
                self.err(
                    f"status=passed requires every result Pass (pending={pending}, pass={passed}, "
                    f"fail={failed}, blocked={blocked})"
                )
            if "ios" not in platforms or "android" not in platforms:
                self.err("status=passed requires at least one ios and one android device")
        if require_passed:
            if record_status != "passed":
                self.err("--require-passed requires top-level status=passed")
            if pending or failed or blocked or passed == 0 or passed != len(results_raw):
                self.err(
                    f"--require-passed requires every result Pass (pending={pending}, pass={passed}, "
                    f"fail={failed}, blocked={blocked}, total={len(results_raw)})"
                )

        deps = data.get("dependencies")
        if not isinstance(deps, dict):
            self.err(f"{where}.dependencies must be an object")
        else:
            for key, value in deps.items():
                if value not in DEPENDENCY_VALUES:
                    self.warn(
                        f"device.dependencies.{key}={value!r} is not a conventional status; "
                        "keep pending/confirmed/rejected/not_applicable"
                    )

        print(
            f"device: devices={len(devices)} (ios={sum(1 for d in devices.values() if d.get('platform')=='ios')}, "
            f"android={sum(1 for d in devices.values() if d.get('platform')=='android')}) "
            f"required_items={len(REQUIRED_AC_ITEMS)} rows={len(results_raw)} pending={pending} "
            f"pass={passed} fail={failed} blocked={blocked}"
        )

    # ---------- gray / rollback drill ----------

    def _validate_marked(
        self,
        obj: dict,
        where: str,
        status_set: set[str],
        *,
        require_owner: bool = False,
        require_times: bool = False,
    ) -> str:
        status = obj.get("status")
        if status not in status_set:
            self.err(f"{where}.status must be one of {sorted(status_set)}")
            return ""
        if status == "Pending":
            # Pending rows must not carry evidence or timestamps (hard errors).
            ev = obj.get("evidence")
            if ev is not None and not (isinstance(ev, list) and len(ev) == 0):
                self.err(f"{where}: Pending must not carry evidence")
            for key in ("started_at", "finished_at"):
                value = obj.get(key)
                if value is not None and (not isinstance(value, str) or value.strip()):
                    self.err(f"{where}: Pending must not carry {key}")
            return status
        if require_owner:
            owner = obj.get("owner")
            if not isinstance(owner, str) or not owner.strip():
                self.err(f"{where}.owner is required for status={status}")
        evidence_count = self.check_evidence(obj.get("evidence"), where)
        if status == "Pass" and evidence_count == 0:
            self.err(f"{where}: status=Pass requires at least one evidence item with sha256")
        if status in ("Fail", "Blocked"):
            note = obj.get("notes")
            if not isinstance(note, str) or not note.strip():
                note = obj.get("note")
            if not isinstance(note, str) or not note.strip():
                self.err(f"{where}: status={status} requires non-empty notes/note")
        if require_times:
            started = parse_iso8601(obj.get("started_at"))
            finished = parse_iso8601(obj.get("finished_at"))
            if started is None or finished is None:
                self.err(f"{where}: status={status} requires started_at/finished_at ISO-8601 with timezone")
            elif finished < started:
                self.err(f"{where}.finished_at is earlier than started_at")
        return status

    def validate_gray(self, data: dict, require_complete: bool, require_passed: bool) -> None:
        where = "gray"
        record_status = data.get("status")
        if record_status not in RECORD_STATUS_VALUES:
            self.err(f"{where}.status must be one of {sorted(RECORD_STATUS_VALUES)}")
        strict = require_complete or require_passed

        env = data.get("environment")
        if not isinstance(env, dict):
            self.err(f"{where}.environment must be an object")
            env = {}
        mode = env.get("mode")
        if mode not in ("isolated_copy", "production"):
            self.err(f"{where}.environment.mode must be isolated_copy or production")
        env_fields = ("service_url", "data_source", "source_commit", "target_image", "python_image", "data_scale")
        for key in env_fields:
            if not isinstance(env.get(key), str):
                self.err(f"{where}.environment.{key} must be a string")
        operators = env.get("operators")
        if not isinstance(operators, list) or not all(isinstance(x, str) for x in operators):
            self.err(f"{where}.environment.operators must be a list of strings")

        prereq = data.get("rollback_prerequisites")
        if not isinstance(prereq, dict):
            self.err(f"{where}.rollback_prerequisites must be an object")
            prereq = {}
        for key in ("migration_policy", "rollback_window_rpo_owner"):
            if prereq.get(key) not in ("pending", "confirmed", "rejected"):
                self.err(f"{where}.rollback_prerequisites.{key} must be pending/confirmed/rejected")
        if mode == "production" and (
            prereq.get("migration_policy") != "confirmed"
            or prereq.get("rollback_window_rpo_owner") != "confirmed"
        ):
            self.err("production switch requires rollback prerequisites confirmed")

        rpo = data.get("rpo")
        if not isinstance(rpo, dict):
            self.err(f"{where}.rpo must be an object")
            rpo = {}
        for key in ("target", "actual", "rollback_window", "rollback_owner"):
            if not isinstance(rpo.get(key), str):
                self.err(f"{where}.rpo.{key} must be a string")

        phases = data.get("phases")
        if not isinstance(phases, dict):
            self.err(f"{where}.phases must be an object with R/S/W")
            phases = {}
        else:
            extra_phases = [key for key in phases if key not in REQUIRED_PHASES]
            if extra_phases:
                self.err(f"{where}.phases: unexpected phase ids {', '.join(sorted(map(str, extra_phases)))}")
            missing_phases = [key for key in REQUIRED_PHASES if key not in phases]
            if missing_phases:
                self.err(f"{where}.phases: missing required phases {', '.join(missing_phases)}")
        phase_status: dict[str, str] = {}
        for phase in REQUIRED_PHASES:
            value = phases.get(phase)
            if not isinstance(value, dict):
                self.err(f"{where}.phases.{phase} must be an object")
                continue
            phase_status[phase] = self._validate_marked(
                value, f"{where}.phases.{phase}", GRAY_STATUS_VALUES, require_owner=True, require_times=True
            )

        checks_raw = data.get("checks")
        if not isinstance(checks_raw, list):
            self.err(f"{where}.checks must be a non-empty list")
            checks_raw = []
        check_statuses: dict[str, str] = {}
        check_ids: list[str] = []
        for index, check in enumerate(checks_raw):
            cw = f"{where}.checks[{index}]"
            if not isinstance(check, dict):
                self.err(f"{cw} must be an object")
                continue
            cid = check.get("id")
            if not isinstance(cid, str) or not cid.strip():
                self.err(f"{cw}.id must be a non-empty string")
                continue
            cid = cid.strip()
            check_ids.append(cid)
            if not isinstance(check.get("name"), str) or not check.get("name", "").strip():
                self.err(f"{cw}.name must be a non-empty string")
            check_statuses[cid] = self._validate_marked(check, cw, GRAY_STATUS_VALUES)
        self.check_exact_ids(check_ids, REQUIRED_CHECKS, f"{where}.checks[].id")
        if not checks_raw:
            self.err(f"{where}.checks must not be empty")

        rollback = data.get("rollback_paths")
        if not isinstance(rollback, dict):
            self.err(f"{where}.rollback_paths must be an object")
            rollback = {}
        rollback_status: dict[str, str] = {}
        for key in REQUIRED_ROLLBACK_PATHS:
            value = rollback.get(key)
            if not isinstance(value, dict):
                self.err(f"{where}.rollback_paths.{key} must be an object")
                continue
            rollback_status[key] = self._validate_marked(
                value, f"{where}.rollback_paths.{key}", GRAY_STATUS_VALUES, require_owner=True
            )

        stops = data.get("stop_conditions")
        if not isinstance(stops, list):
            self.err(f"{where}.stop_conditions must be a non-empty list")
            stops = []
        stop_ids: list[str] = []
        any_triggered = False
        for index, stop in enumerate(stops):
            sw = f"{where}.stop_conditions[{index}]"
            if not isinstance(stop, dict):
                self.err(f"{sw} must be an object")
                continue
            sid = stop.get("id")
            if not isinstance(sid, str) or not sid.strip():
                self.err(f"{sw}.id must be a non-empty string")
                continue
            sid = sid.strip()
            stop_ids.append(sid)
            for key in ("condition", "action"):
                if not isinstance(stop.get(key), str) or not stop.get(key, "").strip():
                    self.err(f"{sw}.{key} must be a non-empty string")
            triggered = stop.get("triggered")
            if not isinstance(triggered, bool) and triggered is not None:
                self.err(f"{sw}.triggered must be true/false/null")
            if triggered is True:
                any_triggered = True
        self.check_exact_ids(stop_ids, REQUIRED_STOPS, f"{where}.stop_conditions[].id")
        if not stops:
            self.err(f"{where}.stop_conditions must not be empty")

        signoff = data.get("signoff")
        if not isinstance(signoff, dict):
            self.err(f"{where}.signoff must be an object")
            signoff = {}
        for key in ("release_owner", "rollback_owner", "accept_loss"):
            if not isinstance(signoff.get(key), str):
                self.err(f"{where}.signoff.{key} must be a string")
        if not isinstance(data.get("decision_log"), list):
            self.err(f"{where}.decision_log must be a list")
        if not isinstance(data.get("artifacts"), list):
            self.err(f"{where}.artifacts must be a list")
        else:
            self.check_evidence(data.get("artifacts"), where)

        all_phases_pass = all(phase_status.get(p) == "Pass" for p in REQUIRED_PHASES)
        all_phases_terminal = all(phase_status.get(p) in GRAY_TERMINAL_VALUES for p in REQUIRED_PHASES)
        all_checks_pass = bool(check_statuses) and all(v == "Pass" for v in check_statuses.values())
        all_checks_terminal = bool(check_statuses) and all(v in GRAY_TERMINAL_VALUES for v in check_statuses.values())
        both_rollbacks_pass = all(rollback_status.get(k) == "Pass" for k in REQUIRED_ROLLBACK_PATHS)
        both_rollbacks_terminal = all(
            rollback_status.get(k) in GRAY_TERMINAL_VALUES for k in REQUIRED_ROLLBACK_PATHS
        )
        all_terminal = all_phases_terminal and all_checks_terminal and both_rollbacks_terminal
        all_pass = all_phases_pass and all_checks_pass and both_rollbacks_pass
        if any_triggered and not data.get("decision_log"):
            self.warn("stop_conditions has triggered=true but decision_log is empty; record the disposition")

        if any_triggered and (record_status == "passed" or require_passed):
            self.err("a stop condition was triggered (triggered=true); the drill cannot be status=passed or --require-passed")

        if record_status == "passed":
            if not require_passed:
                self.err("status=passed is not allowed unless validated with --require-passed")
            if not all_pass:
                self.err("status=passed requires phases R/S/W, all checks and both rollback paths Pass")
            if not str(rpo.get("actual", "")).strip() or not str(rpo.get("rollback_window", "")).strip():
                self.err("status=passed requires rpo.actual and rpo.rollback_window")
            for key in ("release_owner", "rollback_owner", "accept_loss"):
                if not str(signoff.get(key, "")).strip():
                    self.err(f"status=passed requires signoff.{key}")
            if not data.get("decision_log"):
                self.err("status=passed requires at least one decision_log entry")

        if strict:
            if not all_terminal:
                self.err("complete drill requires phases R/S/W, every check and both rollback paths to be terminal (Pass/Fail/Blocked)")
            for key in env_fields:
                if not str(env.get(key, "")).strip():
                    self.err(f"complete drill requires environment.{key}")
            for key in ("target", "actual", "rollback_window", "rollback_owner"):
                if not str(rpo.get(key, "")).strip():
                    self.err(f"complete drill requires rpo.{key}")
            if not str(signoff.get("release_owner", "")).strip() or not str(signoff.get("rollback_owner", "")).strip():
                self.err("complete drill requires signoff.release_owner and signoff.rollback_owner")

        if require_passed:
            if record_status != "passed":
                self.err("--require-passed requires top-level status=passed")
            if not all_pass:
                self.err("--require-passed requires phases R/S/W, all checks and both rollback paths Pass")
            if any_triggered:
                self.err("--require-passed requires no stop condition to be triggered")

        phase_summary = " ".join(f"{p}={phase_status.get(p, '?')}" for p in REQUIRED_PHASES)
        check_pass = sum(1 for v in check_statuses.values() if v == "Pass")
        rb_summary = " ".join(f"{k}={rollback_status.get(k, '?')}" for k in REQUIRED_ROLLBACK_PATHS)
        print(
            f"gray: mode={mode} phases[{phase_summary}] required_checks={len(REQUIRED_CHECKS)} "
            f"checks_pass={check_pass}/{len(check_statuses)} required_stops={len(REQUIRED_STOPS)} "
            f"triggered={any_triggered} rollback[{rb_summary}] "
            f"prerequisites={prereq.get('migration_policy')}/{prereq.get('rollback_window_rpo_owner')}"
        )


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--kind", choices=("device", "gray"), help="record kind; default is taken from the JSON 'kind' field")
    parser.add_argument("--file", required=True, help="evidence JSON file (copy the template first)")
    parser.add_argument(
        "--require-complete",
        action="store_true",
        help="require every required row/check/phase/rollback path to be terminal (Pass/Fail/Blocked; no Pending/InProgress) and required metadata filled; status=passed is not allowed",
    )
    parser.add_argument(
        "--require-passed",
        action="store_true",
        help="require a complete record where every row is Pass, status=passed, metadata filled and no stop condition triggered",
    )
    args = parser.parse_args(argv)

    path = Path(args.file)
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
    except OSError as exc:
        print(f"ERROR: cannot read {path}: {exc}", file=sys.stderr)
        return 2
    except json.JSONDecodeError as exc:
        print(f"ERROR: invalid JSON in {path}: {exc}", file=sys.stderr)
        return 1
    if not isinstance(data, dict):
        print("ERROR: evidence root must be a JSON object", file=sys.stderr)
        return 1

    json_kind = data.get("kind")
    kind_map = {"device_acceptance": "device", "gray_rollback_drill": "gray"}
    if json_kind not in kind_map:
        print(f"ERROR: unknown kind {json_kind!r}; expected device_acceptance or gray_rollback_drill", file=sys.stderr)
        return 1
    kind = kind_map[json_kind]
    if args.kind and args.kind != kind:
        print(f"ERROR: --kind {args.kind} does not match JSON kind {json_kind}", file=sys.stderr)
        return 2
    if data.get("schema_version") != 1:
        print("ERROR: schema_version must be 1", file=sys.stderr)
        return 1

    validator = Validator(kind)
    if kind == "device":
        validator.validate_device(data, args.require_complete, args.require_passed)
    else:
        validator.validate_gray(data, args.require_complete, args.require_passed)

    for warning in validator.warnings:
        print(f"WARN: {warning}")
    for error in validator.errors:
        print(f"ERROR: {error}")
    if validator.errors:
        print(f"INVALID: {len(validator.errors)} error(s)")
        return 1
    print(f"OK: {path} is a structurally valid {kind} record for the requested mode (this is not proof that tests were executed)")
    return 0


if __name__ == "__main__":
    sys.exit(main())
