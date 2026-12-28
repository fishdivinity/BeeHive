#!/usr/bin/env python3
"""Generate cron oracle corpus from real APScheduler 3.11.2.

Usage: python internal/backup/testdata/gen_cron_oracle.py [out.json]

The JSON is frozen testdata consumed by cron_oracle_test.go (Go compares
accepted/rejected, verbatim error text, normalized field strings and next fire
times at fixed UTC anchors). Runtime CI does not need Python; rerun this script
only to regenerate/verify against the pinned APScheduler version.
"""
import json
import sys
from datetime import datetime, timezone

import apscheduler
from apscheduler.triggers.cron import CronTrigger

VERSION = getattr(apscheduler, "__version__", "unknown")

EXPRS = [
    # baseline / smoke
    "* * * * *", "*/15 * * * *", "0 4 * * mon-fri", "5,10 0-2 1,15 * *",
    "0 0 1 * mon", "0 0 * * mon", "0 0 * * 0", "5/2 * * * *",
    "* * * jan-mar mon-fri", "0 0 last * *",
    # sparse dates (>8y search) and impossible dates
    "0 0 29 2 *", "0 0 29 2 mon", "0 0 29 2 wed", "0 0 29 2 thu",
    "0 0 29 2 sat", "0 0 29 2 mon/wed/thu/sat", "0 0 29 2 0/2/3/5",
    "0 0 31 2 *", "0 0 31 4 *", "0 0 30 2 *",
    # named range / step prefix quirks (no $ anchor in APScheduler 3.11.2)
    "0 0 * * mon/2", "0 0 1 mar-dec/3 *", "0 0 1 jan-dec/3 *",
    "0 0 * * mon-fri/2", "0 0 1 jan-mar/2 *", "0 0 1 jan/2 *",
    "0 0 1 jan-dec-extra *", "0 0 1 jan-foo/2 *",
    "0 0 * * mon-foo/2", "0 0 * * mon2", "0 0 * * fri-mon",
    "0 0 1 january *", "0 0 1 jan-feb-mar *", "0 0 1 dec-jan *",
    "0 0 * * jan/2", "0 0 * * SAT/3", "0 0 1 JAN-DEC/3 *",
    # step > range / signed numbers / malformed tokens
    "*/60 * * * *", "5/55 * * * *", "1-10/20 * * * *", "0 */24 * * *",
    "0 0 * */13 *", "0 0 * * */7", "0 0 1-31/31 * *", "0 0 * * 0-6/7",
    "*/59 * * * *", "0 */23 * * *", "0 0 1 */12 *", "0 0 1 */11 *",
    "0 0 1 1-12/12 *", "0 0 1 1-12/11 *", "+5 * * * *", "0 +5 * * *",
    "0 0 +5 * *", "0 0 * +5 *", "0 0 * * +5", "50-70/30 * * * *",
    "60 * * * *", "* 24 * * *", "* * 32 * *", "* * * 13 *", "* * * * 7",
    "*/0 * * * *", "5/0 * * * *", "*/00 * * * *", "5-2 * * * *",
    "1,,2 * * * *", "not a cron", "* * * *", "* * * * * *", "@daily",
    " 0 4 * * * extra ", "0 0 59/1 * *", "0 0 * * 59/1",
    "0 0 * * 0-0/6", "0 0 * * 0-0/7", "0 0 * * 0/6", "0 0 * * 0/7",
    "0 0 1/30 * *", "0 0 1/31 * *", "0 0 2/31 * *", "0 0 31/31 * *",
    # day last prefix quirk + field validation order
    "0 0 last/2 * *", "0 0 lastxyz * *", "0 0 LAST * *",
    "0 0 last,15 * *", "0 0 15,last * *",
    "60 24 32 13 7", "0 0 32 13 7", "0 24 32 * 7", "60 24 * * 7",
    "0 24 32 * *", "0 0 * * 7", "60 0 * * 7", "0 0 0 1 *",
    "0 0 * 0 *", "0 0 * 13 *", "* * 0 * *", "* * * * 8",
    # whitespace / tabs / extra comma edge
    "\t0\t0\t*\t*\t*", "0 0 * * mon,wed,fri", "0 0 1-31/2 * *",
    " 0 4 * * * ", "*/1 * * * *", "0 0 * * *",
]

ANCHORS = [
    "2026-06-02T00:00:30Z",
    "2026-06-01T00:00:00Z",
    "2026-06-02T00:00:00Z",
    "2026-06-02T00:00:00.500000Z",
    "2026-01-01T00:00:00Z",
    "2024-02-29T12:34:56Z",
]


def parse_anchor(raw: str) -> datetime:
    return datetime.fromisoformat(raw.replace("Z", "+00:00")).astimezone(timezone.utc)


def main() -> int:
    out_path = sys.argv[1] if len(sys.argv) > 1 else (
        "internal/backup/testdata/cron_oracle_apscheduler_3_11_2.json"
    )
    cases = []
    for expr in EXPRS:
        entry = {"expr": expr}
        try:
            trigger = CronTrigger.from_crontab(expr, timezone=timezone.utc)
        except Exception as exc:  # ValueError expected; freeze exact text
            entry["accepted"] = False
            entry["error"] = str(exc)
        else:
            entry["accepted"] = True
            entry["fields"] = [str(field) for field in trigger.fields]
            nexts = []
            for anchor in ANCHORS:
                now = parse_anchor(anchor)
                nxt = trigger.get_next_fire_time(None, now)
                nexts.append(None if nxt is None else nxt.astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"))
            entry["next"] = nexts
        cases.append(entry)
    doc = {
        "oracle": "APScheduler CronTrigger.from_crontab",
        "apscheduler_version": VERSION,
        "anchors_utc": ANCHORS,
        "cases": cases,
    }
    with open(out_path, "w", encoding="utf-8", newline="\n") as fh:
        json.dump(doc, fh, ensure_ascii=False, indent=2)
        fh.write("\n")
    print(f"wrote {len(cases)} cases (APScheduler {VERSION}) -> {out_path}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
