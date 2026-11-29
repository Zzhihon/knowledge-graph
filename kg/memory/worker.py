"""Persistent SQLite job queue worker and autoloop integration for `kg.memory`.

Supports four idempotent, lease-fenced job types:
- `ingest_proposals`: validates and ingests a `proposals.json` batch via `ingest_proposals`.
- `index_digests`: incrementally indexes scrubbed capture digests into L2 `session_digest`.
- `flag_stale`: audits active L0 memories past `review_after` and records an audit event
  (never deletes or mutates memories; `l0_snapshot` already hides stale entries).
- `dream`: runs offline consolidation, stale non-pinned L0 demotion, L0 promotion proposals
  (suggestions only), and scrubbed `SKILL.md` proposal drafting via `run_dream`.
"""

from __future__ import annotations

import hashlib
import os
import secrets
import time
from dataclasses import dataclass, field
from pathlib import Path
from typing import TYPE_CHECKING, Any

from kg.memory.dreaming import run_dream
from kg.memory.model import VersionConflictError
from kg.memory.proposals import ingest_proposals
from kg.memory.service import MemoryService
from kg.memory.sessions_index import index_capture_inbox
from kg.memory.store import (
    append_event,
    complete_job,
    connect_rw,
    enqueue_job,
    fail_job,
    lease_next_job,
    memory_db_path,
    transaction,
    verify_lease,
)

if TYPE_CHECKING:
    import sqlite3
    from collections.abc import Callable


@dataclass
class EnqueueReport:
    """Outcome summary for `enqueue_pending_proposals`."""

    scanned: int = 0
    enqueued: int = 0
    skipped_existing: int = 0
    job_ids: list[int] = field(default_factory=list)

    def to_dict(self) -> dict[str, Any]:
        return {
            "scanned": self.scanned,
            "enqueued": self.enqueued,
            "skipped_existing": self.skipped_existing,
            "job_ids": list(self.job_ids),
        }


@dataclass
class WorkerJobOutcome:
    """Execution record for a single leased job handled by `run_worker_once`."""

    job_id: int
    job_type: str
    status: str
    attempts: int
    lease_generation: int
    summary: dict[str, Any] = field(default_factory=dict)
    error: str = ""

    def to_dict(self) -> dict[str, Any]:
        return {
            "job_id": self.job_id,
            "job_type": self.job_type,
            "status": self.status,
            "attempts": self.attempts,
            "lease_generation": self.lease_generation,
            "summary": self.summary,
            "error": self.error,
        }


@dataclass
class WorkerRunReport:
    """Aggregate report for a bounded `run_worker_once` pass."""

    owner: str
    processed: int = 0
    succeeded: int = 0
    failed: int = 0
    dead_lettered: int = 0
    fenced: int = 0
    jobs: list[WorkerJobOutcome] = field(default_factory=list)
    errors: list[str] = field(default_factory=list)

    def to_dict(self) -> dict[str, Any]:
        return {
            "owner": self.owner,
            "processed": self.processed,
            "succeeded": self.succeeded,
            "failed": self.failed,
            "dead_lettered": self.dead_lettered,
            "fenced": self.fenced,
            "jobs": [job.to_dict() for job in self.jobs],
            "errors": list(self.errors),
        }


def enqueue_pending_proposals(
    vault: Path,
    db_path: Path | None = None,
    *,
    inbox_dir: Path | None = None,
    now: int | None = None,
) -> EnqueueReport:
    """Scan `<vault>/.kg/capture/inbox/*/proposals.json` and enqueue idempotent jobs."""
    resolved_vault = Path(vault).resolve()
    resolved_db = Path(db_path) if db_path is not None else memory_db_path(resolved_vault)
    resolved_inbox = (
        Path(inbox_dir).resolve()
        if inbox_dir is not None
        else (resolved_vault / ".kg" / "capture" / "inbox")
    )

    report = EnqueueReport()
    if not resolved_inbox.is_dir():
        return report

    proposal_files: list[tuple[str, Path]] = []
    for batch_dir in sorted(resolved_inbox.iterdir()):
        if not batch_dir.is_dir() or batch_dir.name.startswith("."):
            continue
        prop_file = batch_dir / "proposals.json"
        if prop_file.is_file():
            proposal_files.append((batch_dir.name, prop_file))

    if not proposal_files:
        return report

    conn = connect_rw(resolved_db)
    try:
        for batch_id, prop_file in proposal_files:
            report.scanned += 1
            raw_bytes = prop_file.read_bytes()
            sha = hashlib.sha256(raw_bytes).hexdigest()
            idempotency_key = f"proposals:{batch_id}:{sha[:12]}"
            payload = {
                "path": str(prop_file.resolve()),
                "batch_id": batch_id,
                "sha256": sha,
            }
            job_id, created = enqueue_job(
                conn,
                job_type="ingest_proposals",
                payload=payload,
                idempotency_key=idempotency_key,
                now=now,
            )
            if created:
                report.enqueued += 1
                report.job_ids.append(job_id)
            else:
                report.skipped_existing += 1
    finally:
        conn.close()

    return report


def _run_flag_stale(
    conn: sqlite3.Connection,
    *,
    job_id: int,
    owner: str,
    lease_generation: int,
    payload: dict[str, Any],
    now_ts: int,
) -> dict[str, Any]:
    """Audit active L0 memories past `review_after`, log summary, and complete job atomically."""
    raw_boundary = payload.get("boundary")
    boundary_filter = raw_boundary.strip() or None if isinstance(raw_boundary, str) else None

    with transaction(conn):
        if not verify_lease(conn, job_id, owner, lease_generation):
            raise VersionConflictError(
                f"任务 #{job_id} 租约已失效，拒绝执行 flag_stale"
            )

        if boundary_filter is not None:
            rows = conn.execute(
                """
                SELECT id, lineage_id, boundary, scope, kind, review_after
                FROM memory_item
                WHERE status = 'active'
                  AND tier = 'L0'
                  AND boundary = ?
                  AND review_after IS NOT NULL
                  AND review_after < ?
                ORDER BY boundary ASC, review_after ASC, id ASC
                """,
                (boundary_filter, now_ts),
            ).fetchall()
        else:
            rows = conn.execute(
                """
                SELECT id, lineage_id, boundary, scope, kind, review_after
                FROM memory_item
                WHERE status = 'active'
                  AND tier = 'L0'
                  AND review_after IS NOT NULL
                  AND review_after < ?
                ORDER BY boundary ASC, review_after ASC, id ASC
                """,
                (now_ts,),
            ).fetchall()

        by_boundary: dict[str, int] = {}
        memory_ids: list[str] = []
        for row in rows:
            b = str(row["boundary"])
            by_boundary[b] = by_boundary.get(b, 0) + 1
            memory_ids.append(str(row["id"]))

        summary = {
            "stale_count": len(memory_ids),
            "by_boundary": by_boundary,
            "memory_ids": memory_ids,
        }
        append_event(
            conn,
            ts=now_ts,
            actor="worker",
            action="flag_stale",
            memory_id=None,
            lineage_id=None,
            boundary=boundary_filter,
            detail=summary,
        )
        complete_job(
            conn,
            job_id,
            lease_owner=owner,
            lease_generation=lease_generation,
            now=now_ts,
        )
        return summary


def run_worker_once(
    vault: Path,
    *,
    db_path: Path | None = None,
    owner: str | None = None,
    max_jobs: int = 10,
    lease_seconds: int = 300,
    backoff_seconds: int = 300,
    clock: Callable[[], int] | None = None,
) -> WorkerRunReport:
    """Process up to `max_jobs` queued or expired-lease memory jobs in deterministic FIFO order."""
    resolved_vault = Path(vault).resolve()
    resolved_db = Path(db_path) if db_path is not None else memory_db_path(resolved_vault)
    worker_owner = (owner or "").strip() or f"worker-{os.getpid()}-{secrets.token_hex(4)}"
    now_fn = clock or (lambda: int(time.time()))

    report = WorkerRunReport(owner=worker_owner)
    if max_jobs <= 0:
        return report
    if str(resolved_db) != ":memory:" and not resolved_db.exists():
        return report

    conn = connect_rw(resolved_db)
    try:
        for _ in range(max_jobs):
            job = lease_next_job(
                conn,
                owner=worker_owner,
                lease_seconds=lease_seconds,
                now=now_fn(),
            )
            if job is None:
                break

            report.processed += 1
            job_id = int(job["id"])
            job_type = str(job["job_type"])
            lease_gen = int(job["lease_generation"])
            attempts = int(job["attempts"])
            payload = job["payload"] if isinstance(job["payload"], dict) else {}
            lease_tuple = (job_id, worker_owner, lease_gen)

            try:
                if job_type == "ingest_proposals":
                    raw_path = payload.get("path")
                    if not isinstance(raw_path, str) or not raw_path.strip():
                        raise ValueError("ingest_proposals 任务缺少有效的 payload.path")
                    prop_path = Path(raw_path)
                    if not prop_path.is_absolute():
                        prop_path = resolved_vault / prop_path
                    service = MemoryService(
                        resolved_vault,
                        db_path=resolved_db,
                        clock=now_fn,
                    )
                    ingest_report = ingest_proposals(
                        service,
                        prop_path,
                        dry_run=False,
                        lease=lease_tuple,
                    )
                    complete_job(
                        conn,
                        job_id,
                        lease_owner=worker_owner,
                        lease_generation=lease_gen,
                        now=now_fn(),
                    )
                    summary = ingest_report.to_dict()
                elif job_type == "index_digests":
                    raw_inbox = payload.get("inbox_dir")
                    inbox_override: Path | None = None
                    if isinstance(raw_inbox, str) and raw_inbox.strip():
                        candidate = Path(raw_inbox)
                        inbox_override = (
                            candidate if candidate.is_absolute() else (resolved_vault / candidate)
                        )
                    idx_report = index_capture_inbox(
                        resolved_vault,
                        db_path=resolved_db,
                        inbox_dir=inbox_override,
                        dry_run=False,
                        lease=lease_tuple,
                    )
                    complete_job(
                        conn,
                        job_id,
                        lease_owner=worker_owner,
                        lease_generation=lease_gen,
                        now=now_fn(),
                    )
                    summary = idx_report.to_dict()
                elif job_type == "flag_stale":
                    summary = _run_flag_stale(
                        conn,
                        job_id=job_id,
                        owner=worker_owner,
                        lease_generation=lease_gen,
                        payload=payload,
                        now_ts=now_fn(),
                    )
                elif job_type == "dream":
                    raw_min_cluster = payload.get("min_cluster", 3)
                    min_cluster = (
                        int(raw_min_cluster)
                        if isinstance(raw_min_cluster, int)
                        and not isinstance(raw_min_cluster, bool)
                        else 3
                    )
                    dream_kwargs: dict[str, Any] = {
                        "db_path": resolved_db,
                        "dry_run": bool(payload.get("dry_run", False)),
                        "consolidate": bool(payload.get("consolidate", True)),
                        "demote_stale": bool(payload.get("demote_stale", True)),
                        "propose_skills": bool(payload.get("propose_skills", True)),
                        "min_cluster": max(1, min_cluster),
                        "clock": now_fn,
                        "lease": lease_tuple,
                        "actor": "worker",
                    }
                    raw_cos = payload.get("cosine_threshold")
                    if isinstance(raw_cos, (int, float)) and not isinstance(raw_cos, bool):
                        dream_kwargs["cosine_threshold"] = float(raw_cos)
                    raw_jac = payload.get("jaccard_threshold")
                    if isinstance(raw_jac, (int, float)) and not isinstance(raw_jac, bool):
                        dream_kwargs["jaccard_threshold"] = float(raw_jac)
                    dream_report = run_dream(resolved_vault, **dream_kwargs)
                    complete_job(
                        conn,
                        job_id,
                        lease_owner=worker_owner,
                        lease_generation=lease_gen,
                        now=now_fn(),
                    )
                    summary = dream_report.to_dict()
                else:
                    raise ValueError(f"不支持的任务类型：{job_type!r}")
            except VersionConflictError as exc:
                report.fenced += 1
                msg = f"job#{job_id} ({job_type}) fenced: {exc}"
                report.errors.append(msg)
                report.jobs.append(
                    WorkerJobOutcome(
                        job_id=job_id,
                        job_type=job_type,
                        status="fenced",
                        attempts=attempts,
                        lease_generation=lease_gen,
                        error=str(exc),
                    )
                )
            except Exception as exc:  # noqa: BLE001 - worker catches job errors for retry/DLQ
                err_str = str(exc)
                try:
                    new_status = fail_job(
                        conn,
                        job_id,
                        lease_owner=worker_owner,
                        lease_generation=lease_gen,
                        error=err_str,
                        backoff_seconds=backoff_seconds,
                        now=now_fn(),
                    )
                except VersionConflictError as fence_exc:
                    report.fenced += 1
                    report.errors.append(f"job#{job_id} ({job_type}) fenced: {fence_exc}")
                    report.jobs.append(
                        WorkerJobOutcome(
                            job_id=job_id,
                            job_type=job_type,
                            status="fenced",
                            attempts=attempts,
                            lease_generation=lease_gen,
                            error=str(fence_exc),
                        )
                    )
                else:
                    if new_status == "dead_letter":
                        report.dead_lettered += 1
                    else:
                        report.failed += 1
                    report.errors.append(f"job#{job_id} ({job_type}) -> {new_status}: {err_str}")
                    report.jobs.append(
                        WorkerJobOutcome(
                            job_id=job_id,
                            job_type=job_type,
                            status=new_status,
                            attempts=attempts,
                            lease_generation=lease_gen,
                            error=err_str,
                        )
                    )
            else:
                report.succeeded += 1
                report.jobs.append(
                    WorkerJobOutcome(
                        job_id=job_id,
                        job_type=job_type,
                        status="done",
                        attempts=attempts,
                        lease_generation=lease_gen,
                        summary=summary,
                    )
                )
    finally:
        conn.close()

    return report


def format_worker_autoloop(report: WorkerRunReport, *, enqueued: int = 0) -> str:
    """Format a single-line `--autoloop` status summary."""
    if report.processed == 0 and not report.errors and enqueued == 0:
        return "没事可做：记忆队列暂无待处理任务"
    if report.processed == 0 and not report.errors and enqueued > 0:
        return f"记忆 worker：新入队 {enqueued} 个任务，本次未执行任务"
    prefix = f"新入队 {enqueued} 个，" if enqueued > 0 else ""
    return (
        f"记忆 worker 完成：{prefix}处理 {report.processed} 个任务"
        f"（成功 {report.succeeded}，重试 {report.failed}，"
        f"死信 {report.dead_lettered}，租约冲突 {report.fenced}）"
    )
