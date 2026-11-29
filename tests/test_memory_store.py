"""Tests for `kg.memory.store`: migrations, RO isolation, WAL concurrency, and FTS5 triggers."""

from __future__ import annotations

import sqlite3
from concurrent.futures import ThreadPoolExecutor
from typing import TYPE_CHECKING

import pytest

from kg.memory.store import (
    SCHEMA_VERSION,
    connect_ro,
    connect_rw,
    memory_db_path,
    migrate,
    transaction,
)

if TYPE_CHECKING:
    from pathlib import Path


def _insert_sample(
    conn: sqlite3.Connection,
    *,
    mem_id: str,
    lineage_id: str = "lin-0001",
    content: str = "用 .venv/bin/pytest 跑单测",
    canonical_key: str | None = None,
    boundary: str = "personal",
    scope: str = "boundary:personal",
    tokens: str = "venv bin pytest 单测",
    idempotency_key: str | None = None,
) -> None:
    conn.execute(
        """
        INSERT INTO memory_item (
            id, lineage_id, version, kind, content, canonical_key,
            boundary, scope, source_kind, status, tier, pinned,
            created_at, confirmed_at, content_sha, tokens, idempotency_key
        ) VALUES (?, ?, 1, 'rule', ?, ?, ?, ?, 'user_explicit', 'active', 'L1', 0,
                  1700000000, 1700000000, ?, ?, ?)
        """,
        (
            mem_id,
            lineage_id,
            content,
            canonical_key,
            boundary,
            scope,
            f"sha-{mem_id}",
            tokens,
            idempotency_key,
        ),
    )


def test_memory_db_path_location(tmp_path: Path) -> None:
    assert memory_db_path(tmp_path) == tmp_path / ".kg" / "memory" / "memory.db"


def test_connect_rw_migrates_and_is_idempotent(tmp_path: Path) -> None:
    db = tmp_path / ".kg" / "memory" / "memory.db"
    conn = connect_rw(db)
    try:
        assert conn.execute("PRAGMA user_version").fetchone()[0] == SCHEMA_VERSION
        assert conn.execute("PRAGMA journal_mode").fetchone()[0].lower() == "wal"
        assert conn.execute("PRAGMA foreign_keys").fetchone()[0] == 1
        assert migrate(conn) == SCHEMA_VERSION
    finally:
        conn.close()

    # Re-opening an already-migrated DB succeeds cleanly.
    conn2 = connect_rw(db)
    try:
        assert conn2.execute("PRAGMA user_version").fetchone()[0] == SCHEMA_VERSION
    finally:
        conn2.close()


def test_migrate_rejects_future_schema_version(tmp_path: Path) -> None:
    db = tmp_path / "future.db"
    conn = connect_rw(db)
    try:
        conn.execute(f"PRAGMA user_version = {SCHEMA_VERSION + 5}")
        with pytest.raises(RuntimeError, match="比代码支持的版本"):
            migrate(conn)
    finally:
        conn.close()


def test_connect_ro_missing_db_does_not_create_files(tmp_path: Path) -> None:
    db = tmp_path / "never-created" / "memory.db"
    with pytest.raises(FileNotFoundError):
        connect_ro(db)
    assert not db.exists()
    assert not db.parent.exists()


def test_connect_ro_blocks_all_writes_at_engine_level(tmp_path: Path) -> None:
    db = tmp_path / "ro-test.db"
    rw = connect_rw(db)
    with transaction(rw):
        _insert_sample(rw, mem_id="mem-1")
    rw.close()

    ro = connect_ro(db)
    try:
        assert ro.execute("PRAGMA query_only").fetchone()[0] == 1
        row = ro.execute("SELECT id, content FROM memory_item WHERE id = 'mem-1'").fetchone()
        assert row is not None and row["id"] == "mem-1"

        with pytest.raises(sqlite3.OperationalError):
            _insert_sample(ro, mem_id="mem-2")
        with pytest.raises(sqlite3.OperationalError):
            ro.execute("UPDATE memory_item SET content = 'mutated' WHERE id = 'mem-1'")
        with pytest.raises(sqlite3.OperationalError):
            ro.execute("DELETE FROM memory_item WHERE id = 'mem-1'")
        with pytest.raises(sqlite3.OperationalError):
            ro.execute("CREATE TABLE evil (x INT)")
    finally:
        ro.close()


def test_fts5_triggers_sync_insert_update_delete_and_integrity(tmp_path: Path) -> None:
    db = tmp_path / "fts.db"
    conn = connect_rw(db)
    try:
        with transaction(conn):
            _insert_sample(
                conn,
                mem_id="mem-fts-1",
                canonical_key=None,
                tokens="pytest remote test",
                scope="project:demo",
            )

        hits = conn.execute(
            """
            SELECT m.id FROM memory_fts
            JOIN memory_item m ON memory_fts.rowid = m.rowid
            WHERE memory_fts MATCH '"remote"'
            """
        ).fetchall()
        assert [r["id"] for r in hits] == ["mem-fts-1"]

        # Update tokens & canonical_key (NULL -> non-NULL).
        with transaction(conn):
            conn.execute(
                """
                UPDATE memory_item
                SET tokens = 'ruff lint check', canonical_key = 'rule.lint.ruff'
                WHERE id = 'mem-fts-1'
                """
            )

        old_hits = conn.execute(
            "SELECT rowid FROM memory_fts WHERE memory_fts MATCH '\"remote\"'"
        ).fetchall()
        assert old_hits == []

        new_hits = conn.execute(
            """
            SELECT m.id FROM memory_fts
            JOIN memory_item m ON memory_fts.rowid = m.rowid
            WHERE memory_fts MATCH '"ruff"'
            """
        ).fetchall()
        assert [r["id"] for r in new_hits] == ["mem-fts-1"]

        conn.execute("INSERT INTO memory_fts(memory_fts) VALUES('integrity-check')")

        # Delete row and confirm FTS index cleans up cleanly.
        with transaction(conn):
            conn.execute("DELETE FROM memory_item WHERE id = 'mem-fts-1'")

        after_delete = conn.execute(
            "SELECT rowid FROM memory_fts WHERE memory_fts MATCH '\"ruff\"'"
        ).fetchall()
        assert after_delete == []
        conn.execute("INSERT INTO memory_fts(memory_fts) VALUES('integrity-check')")
    finally:
        conn.close()


def test_schema_constraints_and_origin_cascade(tmp_path: Path) -> None:
    conn = connect_rw(tmp_path / "constraints.db")
    try:
        # > 600 chars rejected by CHECK constraint.
        with pytest.raises(sqlite3.IntegrityError):
            _insert_sample(conn, mem_id="mem-long", content="a" * 601)

        # Duplicate idempotency_key rejected by UNIQUE constraint.
        with transaction(conn):
            _insert_sample(conn, mem_id="mem-i1", idempotency_key="idem-1")
        with pytest.raises(sqlite3.IntegrityError):
            _insert_sample(conn, mem_id="mem-i2", idempotency_key="idem-1")

        # Foreign key ON DELETE CASCADE cleans up memory_origin.
        with transaction(conn):
            conn.execute(
                """
                INSERT INTO memory_origin (memory_id, source, session_id, locator, created_at)
                VALUES ('mem-i1', 'claude_memory', '', 'proj/memory/a.md', 1700000000)
                """
            )
            conn.execute("DELETE FROM memory_item WHERE id = 'mem-i1'")
        remaining = conn.execute("SELECT count(*) FROM memory_origin").fetchone()[0]
        assert remaining == 0
    finally:
        conn.close()


def test_transaction_rollback_on_exception_and_dry_run(tmp_path: Path) -> None:
    conn = connect_rw(tmp_path / "tx.db")
    try:
        with transaction(conn, rollback=True):
            _insert_sample(conn, mem_id="mem-dry")
        assert conn.execute("SELECT count(*) FROM memory_item").fetchone()[0] == 0

        with pytest.raises(RuntimeError), transaction(conn):
            _insert_sample(conn, mem_id="mem-err")
            raise RuntimeError("boom")
        assert conn.execute("SELECT count(*) FROM memory_item").fetchone()[0] == 0
    finally:
        conn.close()


def test_wal_concurrent_migrations_writers_and_ro_readers(tmp_path: Path) -> None:
    db = tmp_path / "concurrent.db"

    def _open_and_write(idx: int) -> int:
        c = connect_rw(db)
        try:
            with transaction(c):
                _insert_sample(c, mem_id=f"mem-w-{idx}", tokens=f"worker {idx}")
            return 1
        finally:
            c.close()

    with ThreadPoolExecutor(max_workers=8) as pool:
        results = list(pool.map(_open_and_write, range(24)))
    assert sum(results) == 24

    def _read_count(_: int) -> int:
        ro = connect_ro(db)
        try:
            return int(ro.execute("SELECT count(*) FROM memory_item").fetchone()[0])
        finally:
            ro.close()

    with ThreadPoolExecutor(max_workers=8) as pool:
        counts = list(pool.map(_read_count, range(16)))
    assert all(c == 24 for c in counts)
