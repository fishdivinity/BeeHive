#!/usr/bin/env python3
"""Offline dry-run of the migration / verify / reverse-export command chain.

Uses the committed synthetic ETL fixture (internal/etl/testdata/python_head.db
and its asset directories) in a throwaway directory under .tmp/. It never
touches a real database, never starts a service, and is NOT a substitute for
the production-copy drill with real data and rollback-owner sign-off.
The temporary directory is removed unless --keep is passed.

Exit codes: 0 = the whole offline chain passed; 1 = chain failed/invalid.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import shutil
import subprocess
import sys
import tempfile
import time
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]


def sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as handle:
        for chunk in iter(lambda: handle.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def run_step(name: str, args: list[str], cwd: Path) -> dict:
    started = time.monotonic()
    proc = subprocess.run(
        args,
        cwd=str(cwd),
        capture_output=True,
        text=True,
        encoding="utf-8",
        errors="replace",
        timeout=600,
    )
    return {
        "name": name,
        "command": args,
        "exit_code": proc.returncode,
        "elapsed_ms": int((time.monotonic() - started) * 1000),
        "stdout": proc.stdout.strip()[-2000:],
        "stderr": proc.stderr.strip()[-2000:],
    }


def load_report(path: Path) -> dict:
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as exc:
        raise RuntimeError(f"cannot read report {path}: {exc}") from exc
    if not isinstance(data, dict):
        raise RuntimeError(f"report {path} is not a JSON object")
    return data


def verify_summary(report: dict) -> dict:
    verify = report.get("verify")
    if not isinstance(verify, dict):
        return {"ok": False, "checks_total": 0, "checks_passed": 0, "failed_checks": ["missing verify section"]}
    checks = verify.get("checks") or []
    failed = [c.get("name", "?") for c in checks if isinstance(c, dict) and not c.get("ok")]
    return {
        "ok": bool(verify.get("ok")),
        "direction": verify.get("direction"),
        "checks_total": len(checks),
        "checks_passed": sum(1 for c in checks if isinstance(c, dict) and c.get("ok")),
        "failed_checks": failed[:20],
    }


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--fixture", default=str(REPO_ROOT / "internal/etl/testdata/python_head.db"), help="Python-head fixture DB (default: committed ETL fixture)")
    parser.add_argument("--assets", default=None, help="attachment asset root (default: fixture sibling assets/)")
    parser.add_argument("--backups", default=None, help="backup asset root (default: fixture sibling backups/)")
    parser.add_argument("--go", default="go", help="go executable (default: go)")
    parser.add_argument("--report", default=None, help="optional path to write the JSON summary (outside the temp dir)")
    parser.add_argument("--keep", action="store_true", help="keep the temporary work directory for inspection")
    args = parser.parse_args(argv)

    fixture = Path(args.fixture).resolve()
    assets = Path(args.assets).resolve() if args.assets else fixture.parent / "assets"
    backups = Path(args.backups).resolve() if args.backups else fixture.parent / "backups"
    summary: dict = {
        "schema_version": 1,
        "kind": "offline_migration_dry_run",
        "dry_run_only": True,
        "not_a_real_drill": True,
        "ok": False,
        "steps": [],
        "checks": [],
        "artifacts": {},
    }

    for label, path in (("fixture", fixture), ("assets", assets), ("backups", backups)):
        if not path.exists():
            print(f"ERROR: {label} not found: {path}", file=sys.stderr)
            return 1

    base_tmp = REPO_ROOT / ".tmp"
    base_tmp.mkdir(parents=True, exist_ok=True)
    workdir = Path(tempfile.mkdtemp(prefix="release-drill-dryrun-", dir=str(base_tmp)))
    summary["workdir"] = str(workdir.relative_to(REPO_ROOT))
    try:
        py_db = workdir / "python.db"
        shutil.copy2(fixture, py_db)
        shutil.copytree(assets, workdir / "assets")
        shutil.copytree(backups, workdir / "backups")
        work_assets = workdir / "assets"
        work_backups = workdir / "backups"
        go_db = workdir / "go.db"
        rollback_db = workdir / "rollback.db"
        migrate_report = workdir / "migrate-report.json"
        reverse_report = workdir / "reverse-report.json"
        source_backup = workdir / "python.source-backup.db"
        summary["fixture_sha256"] = sha256_file(fixture)

        migrate_cmd = [
            args.go, "run", "./cmd/beecountcloudmigrate",
            "--from", str(py_db), "--to", str(go_db), "--verify",
            "--attachment-dir", str(work_assets), "--backup-dir", str(work_backups),
            "--backup-out", str(source_backup),
            "--report", str(migrate_report), "--quiet",
        ]
        step = run_step("migrate_verify", migrate_cmd, REPO_ROOT)
        summary["steps"].append(step)
        if step["exit_code"] != 0:
            raise RuntimeError(f"migrate --verify failed with exit {step['exit_code']}")
        migrate = load_report(migrate_report)
        summary["migrate"] = {
            "ok": migrate.get("ok"),
            "elapsed_ms": migrate.get("elapsed_ms"),
            "source_fingerprint": migrate.get("source_fingerprint"),
            "backup_sha256": migrate.get("backup_sha256"),
            "verify": verify_summary(migrate),
        }
        summary["checks"].append({"id": "migrate.report.ok", "ok": migrate.get("ok") is True})
        summary["checks"].append({"id": "migrate.report.verify.ok", "ok": summary["migrate"]["verify"]["ok"]})
        summary["artifacts"]["go.db_sha256"] = sha256_file(go_db)
        summary["artifacts"]["source_backup_sha256"] = sha256_file(source_backup) if source_backup.exists() else ""

        reverse_cmd = [
            args.go, "run", "./cmd/beecountcloudmigrate", "--reverse-export",
            "--from", str(go_db), "--to", str(rollback_db), "--verify",
            "--attachment-dir", str(work_assets), "--backup-dir", str(work_backups),
            "--report", str(reverse_report), "--quiet",
        ]
        step = run_step("reverse_export_verify", reverse_cmd, REPO_ROOT)
        summary["steps"].append(step)
        if step["exit_code"] != 0:
            raise RuntimeError(f"reverse-export --verify failed with exit {step['exit_code']}")
        reverse = load_report(reverse_report)
        loss = reverse.get("loss_report") if isinstance(reverse.get("loss_report"), dict) else {}
        loss_items = loss.get("items") if isinstance(loss.get("items"), list) else []
        summary["reverse"] = {
            "ok": reverse.get("ok"),
            "elapsed_ms": reverse.get("elapsed_ms"),
            "verify": verify_summary(reverse),
            "loss_items": len(loss_items),
            "loss_tables": sorted({str(i.get("table")) for i in loss_items if isinstance(i, dict) and i.get("table")}),
        }
        summary["checks"].append({"id": "reverse.report.ok", "ok": reverse.get("ok") is True})
        summary["checks"].append({"id": "reverse.report.verify.ok", "ok": summary["reverse"]["verify"]["ok"]})
        summary["checks"].append({"id": "reverse.loss_report_present", "ok": bool(loss_items)})
        summary["artifacts"]["rollback.db_sha256"] = sha256_file(rollback_db)
        loss_path = rollback_db.with_name(rollback_db.name + ".loss.json")
        summary["artifacts"]["loss_json_present"] = loss_path.exists()

        failed = [c["id"] for c in summary["checks"] if not c["ok"]]
        summary["ok"] = not failed
        if failed:
            raise RuntimeError(f"checks failed: {', '.join(failed)}")
        print(json.dumps(summary, ensure_ascii=True, indent=2))
        if args.report:
            Path(args.report).write_text(json.dumps(summary, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
        return 0
    except Exception as exc:  # noqa: BLE001 - report the chain failure as JSON + non-zero exit
        summary["error"] = str(exc)
        print(json.dumps(summary, ensure_ascii=True, indent=2))
        return 1
    finally:
        if args.keep:
            print(f"kept workdir: {workdir}", file=sys.stderr)
        else:
            shutil.rmtree(workdir, ignore_errors=True)


if __name__ == "__main__":
    sys.exit(main())
