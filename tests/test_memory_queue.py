"""Tests for schema v2 migration, persistent `memory_job` queue, lease fencing, and worker."""

from __future__ import annotations

import json
import sqlite3
from concurrent.futures import ThreadPoolExecutor
from typing import TYPE_CHECKING

import pytest
import yaml
from click.testing import CliRunner

from kg.interfaces.cli.commands.memory import memory_group
from kg.memory.boundaries import boundaries_config_path
from kg.memory.model import VersionConflictError
from kg.memory.proposals import ingest_proposals
from kg.memory.service import MemoryService
from kg.memory.sessions_index import index_capture_inbox, search_sessions
from kg.memory.store import (
    _MIGRATIONS,
    SCHEMA_VERSION,
    complete_job,
    connect_ro,
    connect_rw,
    enqueue_job,
    fail_job,
    lease_next_job,
    memory_db_path,
    transaction,
    verify_lease,
)
from kg.memory.worker import (
    enqueue_pending_proposals,
    format_worker_autoloop,
    run_worker_once,
)

if TYPE_CHECKING:
    from pathlib import Path


def _setup_vault(tmp_path: Path) -> tuple[Path, Path, Path]:
    vault = tmp_path / "vault"
    vault.mkdir()
    personal_root = tmp_path / "personal-projects"
    personal_repo = personal_root / "demo-repo"
    work_root = tmp_path / "work-projects"
    work_repo = work_root / "svc-repo"
    for folder in (personal_repo, work_repo):
        folder.mkdir(parents=True)

    cfg = {
        "boundaries": {
            "personal": {
                "exportable": True,
                "allow_write": True,
                "allow_l0": True,
                "roots": [{"path": str(personal_root), "container": True}],
            },
            "work": {
                "exportable": False,
                "allow_write": True,
                "allow_l0": True,
                "roots": [{"path": str(work_root), "container": True}],
            },
        },
        "deny": [],
    }
    cfg_path = boundaries_config_path(vault)
    cfg_path.parent.mkdir(parents=True, exist_ok=True)
    cfg_path.write_text(yaml.safe_dump(cfg, allow_unicode=True), encoding="utf-8")
    return vault, personal_repo, work_repo


def _write_proposals_file(
    path: Path,
    *,
    batch_id: str,
    cwd: Path,
    content: str = "合并前运行 pytest 和 ruff",
    session_id: str = "sess-queue-1",
) -> Path:
    path.parent.mkdir(parents=True, exist_ok=True)
    payload = {
        "batch_id": batch_id,
        "proposals": [
            {
                "content": content,
                "kind": "rule",
                "cwd": str(cwd),
                "origins": [
                    {
                        "source": "claude",
                        "session_id": session_id,
                        "locator": "0-400",
                        "role": "user",
                        "headless": False,
                        "quote": content,
                    }
                ],
            }
        ],
    }
    path.write_text(json.dumps(payload, ensure_ascii=False, indent=2), encoding="utf-8")
    return path


def _write_digest_file(
    path: Path,
    *,
    cwd: Path,
    source: str = "claude",
    session_id: str = "sess-dig-1",
    project: str = "demo-repo",
    byte_range: str = "0-512",
    body: str = "[用户 11-29 10:00] 需要给记忆队列加上租约栅栏",
) -> Path:
    path.parent.mkdir(parents=True, exist_ok=True)
    header = {
        "source": source,
        "session": session_id,
        "project": project,
        "cwd": str(cwd),
        "branch": "main",
        "from": "11-29 10:00",
        "to": "11-29 10:05",
        "bytes": byte_range,
    }
    text = "---\n" + yaml.safe_dump(header, allow_unicode=True, sort_keys=False) + "---\n\n" + body
    path.write_text(text + "\n", encoding="utf-8")
    return path


def test_migration_v1_to_v2_preserves_existing_data_and_adds_v2_tables(tmp_path: Path) -> None:
    vault, personal_repo, _ = _setup_vault(tmp_path)
    db = memory_db_path(vault)
    db.parent.mkdir(parents=True, exist_ok=True)

    # Create a genuine v1 database using only Migration v1.
    raw = sqlite3.connect(str(db), isolation_level=None)
    raw.execute("PRAGMA foreign_keys = ON")
    raw.execute("BEGIN IMMEDIATE")
    for stmt in _MIGRATIONS[0]:
        raw.execute(stmt)
    raw.execute(
        """
        INSERT INTO memory_item (
            id, lineage_id, version, kind, content, canonical_key,
            boundary, scope, source_kind, status, tier, pinned,
            created_at, confirmed_at, content_sha, tokens
        ) VALUES (
            'mem-v1-keep', 'lin-v1-keep', 1, 'rule', '保持迁移向后兼容', 'rule.migration',
            'personal', 'boundary:personal', 'user_explicit', 'active', 'L1', 0,
            1700000000, 1700000000, 'sha-v1', '保持 迁移 向后 兼容'
        )
        """
    )
    raw.execute("PRAGMA user_version = 1")
    raw.execute("COMMIT")
    raw.close()

    # Read-only search_sessions on v1 DB must NOT migrate and must return empty cleanly.
    ro_report = search_sessions("兼容", vault=vault, cwd=personal_repo)
    assert ro_report.hits == []
    ro = connect_ro(db)
    try:
        assert ro.execute("PRAGMA user_version").fetchone()[0] == 1
    finally:
        ro.close()

    # Opening via connect_rw upgrades v1 -> latest schema atomically.
    conn = connect_rw(db)
    try:
        assert SCHEMA_VERSION >= 2
        assert conn.execute("PRAGMA user_version").fetchone()[0] == SCHEMA_VERSION

        kept = conn.execute(
            "SELECT id, content FROM memory_item WHERE id = 'mem-v1-keep'"
        ).fetchone()
        assert kept is not None and kept["content"] == "保持迁移向后兼容"

        tables = {
            r[0]
            for r in conn.execute(
                "SELECT name FROM sqlite_master WHERE type = 'table'"
            ).fetchall()
        }
        assert {"memory_job", "session_digest", "session_digest_fts"}.issubset(tables)

        # Verify session_digest FTS5 triggers sync insert/update/delete cleanly.
        with transaction(conn):
            conn.execute(
                """
                INSERT INTO session_digest (
                    id, source, session_id, boundary, project, byte_range,
                    content, tokens, content_sha, created_at
                ) VALUES (
                    'sd-1', 'claude', 'sess-1', 'personal', 'demo-repo', '0-100',
                    'lease fencing test', 'lease fencing test', 'sha-1', 1700000000
                )
                """
            )
        hits = conn.execute(
            """
            SELECT d.id FROM session_digest_fts
            JOIN session_digest d ON session_digest_fts.rowid = d.rowid
            WHERE session_digest_fts MATCH '"fencing"'
            """
        ).fetchall()
        assert [r["id"] for r in hits] == ["sd-1"]
        conn.execute("INSERT INTO session_digest_fts(session_digest_fts) VALUES('integrity-check')")
        conn.execute("INSERT INTO memory_fts(memory_fts) VALUES('integrity-check')")
    finally:
        conn.close()


def test_enqueue_idempotency_fifo_and_concurrent_leasing(tmp_path: Path) -> None:
    db = tmp_path / "queue.db"
    conn = connect_rw(db)
    try:
        j1, created1 = enqueue_job(
            conn,
            job_type="flag_stale",
            payload={"step": 1},
            idempotency_key="stale:1",
            now=1000,
        )
        j1_dup, created_dup = enqueue_job(
            conn,
            job_type="flag_stale",
            payload={"step": 1},
            idempotency_key="stale:1",
            now=1001,
        )
        assert created1 is True
        assert created_dup is False
        assert j1 == j1_dup

        with pytest.raises(ValueError, match="无效的任务类型"):
            enqueue_job(conn, job_type="invalid_type", payload={}, now=1000)

        for i in range(2, 11):
            enqueue_job(conn, job_type="flag_stale", payload={"step": i}, now=1000 + i)
    finally:
        conn.close()

    # Concurrent workers must never double-lease the same job.
    def _claim(worker_idx: int) -> list[int]:
        c = connect_rw(db)
        claimed_ids: list[int] = []
        try:
            while True:
                job = lease_next_job(c, owner=f"w-{worker_idx}", lease_seconds=120, now=2000)
                if job is None:
                    break
                claimed_ids.append(int(job["id"]))
            return claimed_ids
        finally:
            c.close()

    with ThreadPoolExecutor(max_workers=6) as pool:
        per_worker = list(pool.map(_claim, range(6)))

    all_claimed = [jid for batch in per_worker for jid in batch]
    assert len(all_claimed) == 10
    assert len(set(all_claimed)) == 10


def test_lease_expiry_takeover_and_stale_generation_fencing(tmp_path: Path) -> None:
    vault, personal_repo, _ = _setup_vault(tmp_path)
    db = memory_db_path(vault)
    prop_file = _write_proposals_file(
        vault / ".kg" / "capture" / "inbox" / "20261129-100000" / "proposals.json",
        batch_id="20261129-100000",
        cwd=personal_repo,
        content="只有最新租约代次的 worker 才能提交候选记忆",
    )

    conn = connect_rw(db)
    try:
        job_id, created = enqueue_job(
            conn,
            job_type="ingest_proposals",
            payload={"path": str(prop_file)},
            max_attempts=3,
            now=1000,
        )
        assert created is True

        # Worker A acquires lease generation 1 (expires at 1060).
        lease_a = lease_next_job(conn, owner="worker-a", lease_seconds=60, now=1000)
        assert lease_a is not None
        assert lease_a["id"] == job_id
        assert lease_a["lease_owner"] == "worker-a"
        assert lease_a["lease_generation"] == 1
        assert lease_a["attempts"] == 1
        assert verify_lease(conn, job_id, "worker-a", 1) is True

        # Before expiry (t=1060, strict `<` check), Worker B cannot steal the lease.
        assert lease_next_job(conn, owner="worker-b", lease_seconds=60, now=1060) is None

        # After expiry (t=1061), Worker B takes over -> generation increments to 2.
        lease_b = lease_next_job(conn, owner="worker-b", lease_seconds=60, now=1061)
        assert lease_b is not None
        assert lease_b["id"] == job_id
        assert lease_b["lease_owner"] == "worker-b"
        assert lease_b["lease_generation"] == 2
        assert lease_b["attempts"] == 2
        assert verify_lease(conn, job_id, "worker-a", 1) is False
        assert verify_lease(conn, job_id, "worker-b", 2) is True

        # Stale Worker A wakes up and tries to commit proposals -> fenced!
        svc = MemoryService(vault, db_path=db)
        with pytest.raises(VersionConflictError):
            ingest_proposals(svc, prop_file, lease=(job_id, "worker-a", 1))
        assert svc.list_memories() == []

        # Stale Worker A also CANNOT complete_job or fail_job.
        with pytest.raises(VersionConflictError):
            complete_job(conn, job_id, lease_owner="worker-a", lease_generation=1, now=1062)
        with pytest.raises(VersionConflictError):
            fail_job(
                conn,
                job_id,
                lease_owner="worker-a",
                lease_generation=1,
                error="stale error",
                now=1062,
            )

        # Active Worker B commits cleanly with generation 2.
        report = ingest_proposals(svc, prop_file, lease=(job_id, "worker-b", 2))
        assert report.created == 1
        complete_job(conn, job_id, lease_owner="worker-b", lease_generation=2, now=1065)

        row = conn.execute(
            "SELECT status, lease_generation FROM memory_job WHERE id = ?",
            (job_id,),
        ).fetchone()
        assert row is not None
        assert row["status"] == "done"
        assert row["lease_generation"] == 2
    finally:
        conn.close()


def test_stale_lease_fences_index_digests(tmp_path: Path) -> None:
    vault, personal_repo, _ = _setup_vault(tmp_path)
    db = memory_db_path(vault)
    _write_digest_file(
        vault / ".kg" / "capture" / "inbox" / "20261129-100000" / "01-claude-dig1.md",
        cwd=personal_repo,
    )
    conn = connect_rw(db)
    try:
        job_id, _ = enqueue_job(conn, job_type="index_digests", payload={}, now=1000)
        lease_a = lease_next_job(conn, owner="worker-a", lease_seconds=30, now=1000)
        assert lease_a is not None
        lease_b = lease_next_job(conn, owner="worker-b", lease_seconds=30, now=1031)
        assert lease_b is not None and lease_b["lease_generation"] == 2

        with pytest.raises(VersionConflictError):
            index_capture_inbox(vault, db_path=db, lease=(job_id, "worker-a", 1))
        assert conn.execute("SELECT COUNT(*) FROM session_digest").fetchone()[0] == 0

        idx_report = index_capture_inbox(vault, db_path=db, lease=(job_id, "worker-b", 2))
        assert idx_report.indexed == 1
        complete_job(conn, job_id, lease_owner="worker-b", lease_generation=2, now=1035)
    finally:
        conn.close()


def test_retry_backoff_and_dead_letter_transitions(tmp_path: Path) -> None:
    db = tmp_path / "retry.db"
    conn = connect_rw(db)
    try:
        # Case 1: explicit fail_job retries with backoff then dead-letters.
        j1, _ = enqueue_job(conn, job_type="flag_stale", payload={}, max_attempts=2, now=1000)
        l1 = lease_next_job(conn, owner="w1", lease_seconds=60, now=1000)
        assert l1 is not None and l1["attempts"] == 1

        st1 = fail_job(
            conn,
            j1,
            lease_owner="w1",
            lease_generation=1,
            error="transient error",
            backoff_seconds=120,
            now=1005,
        )
        assert st1 == "queued"
        # Not available before 1125.
        assert lease_next_job(conn, owner="w1", lease_seconds=60, now=1124) is None
        l2 = lease_next_job(conn, owner="w1", lease_seconds=60, now=1125)
        assert l2 is not None and l2["attempts"] == 2 and l2["lease_generation"] == 2

        st2 = fail_job(
            conn,
            j1,
            lease_owner="w1",
            lease_generation=2,
            error="permanent failure",
            backoff_seconds=120,
            now=1130,
        )
        assert st2 == "dead_letter"
        assert lease_next_job(conn, owner="w1", lease_seconds=60, now=9999) is None

        # Case 2: expired lease on final attempt dead-letters automatically on next lease check.
        j2, _ = enqueue_job(conn, job_type="flag_stale", payload={"k": 2}, max_attempts=1, now=2000)
        j3, _ = enqueue_job(conn, job_type="flag_stale", payload={"k": 3}, max_attempts=2, now=2005)
        l_j2 = lease_next_job(conn, owner="w-crash", lease_seconds=30, now=2000)
        assert l_j2 is not None and l_j2["id"] == j2 and l_j2["attempts"] == 1

        # Lease for j2 expires at 2030; at 2031 lease_next_job dead-letters j2 and leases j3.
        l_next = lease_next_job(conn, owner="w-next", lease_seconds=30, now=2031)
        assert l_next is not None and l_next["id"] == j3

        j2_row = conn.execute(
            "SELECT status, last_error FROM memory_job WHERE id = ?", (j2,)
        ).fetchone()
        assert j2_row is not None
        assert j2_row["status"] == "dead_letter"
        assert "expired" in j2_row["last_error"]
    finally:
        conn.close()


def test_run_worker_once_end_to_end_idempotency_and_autoloop(tmp_path: Path) -> None:
    vault, personal_repo, _ = _setup_vault(tmp_path)
    db = memory_db_path(vault)

    # Empty queue -> autoloop reports 没事可做.
    idle_report = run_worker_once(vault, db_path=db, clock=lambda: 5000)
    assert idle_report.processed == 0
    assert format_worker_autoloop(idle_report).startswith("没事可做：")

    # Seed a stale active L0 memory to verify flag_stale audits without deleting.
    svc = MemoryService(vault, db_path=db, clock=lambda: 1000)
    stale_mem = svc.add(
        "定期核对发布脚本路径",
        kind="fact",
        cwd=personal_repo,
        promote_l0=True,
        review_after=2000,
    )

    # Seed inbox proposals.json + session digest markdown.
    batch_dir = vault / ".kg" / "capture" / "inbox" / "20261129-120000"
    _write_proposals_file(
        batch_dir / "proposals.json",
        batch_id="20261129-120000",
        cwd=personal_repo,
        content="提交前必须执行 ruff check",
    )
    _write_digest_file(
        batch_dir / "01-claude-sess99.md",
        cwd=personal_repo,
        session_id="sess-99",
        body="[用户 11-29 12:00] 需要配置 ruff check 流水线",
    )

    # Enqueue proposals twice -> second call is 100% idempotent.
    enq1 = enqueue_pending_proposals(vault, db, now=5000)
    assert enq1.scanned == 1 and enq1.enqueued == 1 and enq1.skipped_existing == 0
    enq2 = enqueue_pending_proposals(vault, db, now=5001)
    assert enq2.scanned == 1 and enq2.enqueued == 0 and enq2.skipped_existing == 1

    conn = connect_rw(db)
    try:
        enqueue_job(conn, job_type="index_digests", payload={}, idempotency_key="idx:1", now=5002)
        enqueue_job(conn, job_type="flag_stale", payload={}, idempotency_key="stale:1", now=5003)
    finally:
        conn.close()

    # Run worker once at t=5010 (past stale_mem.review_after=2000).
    run1 = run_worker_once(vault, db_path=db, max_jobs=10, clock=lambda: 5010)
    assert run1.processed == 3
    assert run1.succeeded == 3
    assert run1.failed == 0
    assert run1.dead_lettered == 0
    assert [j.job_type for j in run1.jobs] == ["ingest_proposals", "index_digests", "flag_stale"]
    assert "处理 3 个任务" in format_worker_autoloop(run1)

    # Candidate memory created by ingest_proposals job.
    candidates = svc.list_memories(boundary="personal", status="candidate")
    assert len(candidates) == 1
    assert candidates[0].source_kind == "extracted"
    assert candidates[0].content == "提交前必须执行 ruff check"

    # Digest indexed by index_digests job and searchable via search_sessions.
    search_res = search_sessions("ruff", vault=vault, cwd=personal_repo, db_path=db)
    assert len(search_res.hits) == 1
    assert search_res.hits[0].session_id == "sess-99"

    # Stale L0 memory was audited (not deleted!) by flag_stale job.
    still_active = svc.get_memory(stale_mem.id, cwd=personal_repo)
    assert still_active.status == "active" and still_active.tier == "L0"
    stale_events = [ev for ev in svc.audit_events() if ev.action == "flag_stale"]
    assert len(stale_events) == 1
    assert stale_events[0].detail["stale_count"] == 1
    assert stale_mem.id in stale_events[0].detail["memory_ids"]

    # Second pass has nothing left to do.
    run2 = run_worker_once(vault, db_path=db, max_jobs=10, clock=lambda: 5020)
    assert run2.processed == 0
    assert format_worker_autoloop(run2).startswith("没事可做：")


def test_worker_cli_autoloop_and_failed_job_dead_letter(tmp_path: Path) -> None:
    vault, personal_repo, _ = _setup_vault(tmp_path)
    db = memory_db_path(vault)
    runner = CliRunner()

    # Empty queue with --autoloop outputs 没事可做.
    res_idle = runner.invoke(
        memory_group,
        ["worker", "--once", "--autoloop", "--vault", str(vault), "--db", str(db)],
    )
    assert res_idle.exit_code == 0, res_idle.output
    assert res_idle.output.strip().startswith("没事可做：")

    # Add a proposals batch and run --enqueue-inbox --once --json.
    batch_dir = vault / ".kg" / "capture" / "inbox" / "20261129-130000"
    _write_proposals_file(
        batch_dir / "proposals.json",
        batch_id="20261129-130000",
        cwd=personal_repo,
        content="CLI worker 自动入队测试",
    )
    res_run = runner.invoke(
        memory_group,
        [
            "worker",
            "--once",
            "--enqueue-inbox",
            "--max-jobs",
            "5",
            "--vault",
            str(vault),
            "--db",
            str(db),
            "--json",
        ],
    )
    assert res_run.exit_code == 0, res_run.output
    data = json.loads(res_run.output)
    assert data["enqueued"]["enqueued"] == 1
    assert data["processed"] == 1
    assert data["succeeded"] == 1

    # Enqueue a broken job pointing to a missing proposals file (max_attempts=2) -> retries -> DLQ.
    conn = connect_rw(db)
    try:
        bad_id, _ = enqueue_job(
            conn,
            job_type="ingest_proposals",
            payload={"path": str(tmp_path / "does-not-exist.json")},
            max_attempts=2,
            now=8000,
        )
    finally:
        conn.close()

    r1 = run_worker_once(vault, db_path=db, backoff_seconds=60, clock=lambda: 8000)
    assert r1.failed == 1 and r1.dead_lettered == 0

    # Still in backoff at 8050.
    r_wait = run_worker_once(vault, db_path=db, backoff_seconds=60, clock=lambda: 8050)
    assert r_wait.processed == 0

    # Second attempt at 8060 transitions to dead_letter.
    r2 = run_worker_once(vault, db_path=db, backoff_seconds=60, clock=lambda: 8060)
    assert r2.dead_lettered == 1

    ro = connect_ro(db)
    try:
        row = ro.execute(
            "SELECT status, attempts FROM memory_job WHERE id = ?",
            (bad_id,),
        ).fetchone()
        assert row is not None and row["status"] == "dead_letter" and row["attempts"] == 2
    finally:
        ro.close()
