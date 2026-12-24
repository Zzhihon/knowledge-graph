"""Generate one capture batch at a time from sessions older than the normal start_date.

The nightly `kg capture scan` starts at `.kg/capture/config.yaml:start_date`, so sessions
before that day are never read. This script reuses the same scan() with an earlier start
date in memory (the config file is never changed) and stops whenever a batch is already
waiting to be distilled, so the nightly rule is never blocked by a backlog.

Usage: python scripts/backfill_batches.py --from 2026-06-28 --until 2026-10-22
       python scripts/backfill_batches.py --from 2026-06-28 --until 2026-10-22 --all

`--all` is only safe when a human-driven loop distills and writes result.md between calls.
"""

from __future__ import annotations

import argparse
import json
import shutil
import time
from dataclasses import replace
from datetime import date
from typing import TYPE_CHECKING

import kg.capture.scan as capture_scan
from kg.capture.scan import load_capture_config, pending_batches, scan
from kg.infrastructure.config.loader import load_config

if TYPE_CHECKING:
    from pathlib import Path

RESULT = "result.md"
# Session files whose remaining content is after the cutoff. The nightly rule owns them, so
# backfill must neither read them again nor move their cursor.
EXCLUDE = "backfill-exclude.json"


def _load_excluded(root: Path) -> set[str]:
    file = root / EXCLUDE
    return set(json.loads(file.read_text(encoding="utf-8"))) if file.exists() else set()


def _hand_back(cfg: capture_scan.CaptureConfig, dropped: dict[str, int]) -> None:
    """Rewind each dropped file's cursor to the first dropped byte and exclude the file.

    scan() already moved the shared cursor past the dropped parts; leaving it there would hide
    that content from the nightly rule forever. The cursor only ever moves back here.
    """
    states = capture_scan._load_state(cfg)
    for path, start in dropped.items():
        if path in states and states[path].offset > start:
            states[path] = replace(states[path], offset=start)
    capture_scan._save_state(cfg, states)
    excluded = _load_excluded(cfg.root) | set(dropped)
    (cfg.root / EXCLUDE).write_text(json.dumps(sorted(excluded), ensure_ascii=False, indent=1),
                                    encoding="utf-8")


def main() -> None:
    ap = argparse.ArgumentParser()
    ap.add_argument("--from", dest="start", required=True, type=date.fromisoformat)
    ap.add_argument("--until", dest="end", required=True, type=date.fromisoformat)
    ap.add_argument("--all", action="store_true", help="generate until no sessions remain")
    ap.add_argument("--dry-run", action="store_true")
    ap.add_argument("--max-chars", type=int, default=0,
                    help="in-memory batch size; 0 keeps config.yaml's value")
    ap.add_argument("--max-session-chars", type=int, default=0,
                    help="in-memory per-session cap; 0 keeps config.yaml's value")
    args = ap.parse_args()

    vault = load_config().vault_path
    cfg = load_capture_config(vault)
    inbox = cfg.inbox
    # Only sessions before the normal start date; never overlap what the nightly rule owns.
    end = min(args.end, cfg.start_date)
    if args.start >= end:
        raise SystemExit(f"没有可补的区间：{args.start} >= {end}")

    # Scan reads files by mtime, not by the day inside the session. A date window is applied
    # by temporarily narrowing the sources' candidate window through a derived config whose
    # start_date is the requested day; the upper bound is enforced after each batch.
    cfg = replace(cfg, start_date=args.start)
    budget = cfg.budget
    if args.max_chars > 0:
        budget = replace(budget, max_chars_per_batch=args.max_chars)
    if args.max_session_chars > 0:
        budget = replace(budget, max_chars_per_session=args.max_session_chars)
    cfg = replace(cfg, budget=budget)

    excluded = _load_excluded(cfg.root)
    pick = capture_scan._candidates
    capture_scan._candidates = lambda c, s, n: [f for f in pick(c, s, n)
                                                if str(f) not in excluded]

    made = 0
    while True:
        waiting = pending_batches(cfg)
        if waiting:
            print(f"等 {len(waiting)} 批整理完：{', '.join(waiting)}")
            break
        if args.dry_run:
            result = scan(cfg, dry_run=True)
            print(f"预览：{len(result.parts)} 段，{sum(len(p.text) for p in result.parts)} 字，"
                  f"还有 {result.remaining} 个会话")
            break
        result = scan(cfg)
        if not result.batch_id:
            print("没有更多可补的会话了")
            break
        # `scan` selects files by mtime, so a batch can still contain a session whose last
        # turn is on/after the normal start date. That content belongs to the nightly rule:
        # remove those digests from disk and from the manifest before handing the batch over.
        folder = inbox / result.batch_id
        manifest_path = folder / "manifest.json"
        manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
        cutoff = end.strftime("%m-%d")
        keep = []
        dropped: dict[str, int] = {}
        for part in manifest["parts"]:
            last = part.get("to") or ""
            if not last or last[:5] >= cutoff:
                (folder / part["digest"]).unlink(missing_ok=True)
                start = int(part["bytes"].split("-")[0])
                dropped[part["file"]] = min(start, dropped.get(part["file"], start))
            else:
                keep.append(part)
        if dropped:
            _hand_back(cfg, dropped)
            excluded |= set(dropped)
            print(f"交还夜间沉淀 {len(dropped)} 个会话（晚于截止日）：游标退回，补齐不再读")
        if not keep:
            # Everything went back to the nightly rule, so the folder holds nothing to distill.
            # Batch ids have one-second resolution: wait before scanning again so the next
            # batch cannot collide with this one.
            shutil.rmtree(folder)
            print(f"批次 {result.batch_id} 全在截止日之后，已交还，不留空批次")
            time.sleep(1)
            continue
        manifest["parts"] = keep
        manifest_path.write_text(json.dumps(manifest, ensure_ascii=False, indent=1),
                                 encoding="utf-8")
        chars = sum(p["chars"] for p in keep)
        print(f"生成批次 {result.batch_id}：{len(keep)} 段，{chars} 字，"
              f"还有 {result.remaining} 个会话")
        made += 1
        if not args.all:
            break
    print(f"共生成 {made} 批")


if __name__ == "__main__":
    main()
