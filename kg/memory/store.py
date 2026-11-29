"""Dedicated SQLite WAL store for atomic operational memories (`<vault>/.kg/memory/memory.db`).

Design guarantees:
- Completely separate from `.kg/plane/state.db` and never written into `VAULT_ENTRY_DIRS`.
- `connect_rw()` enables WAL, foreign keys, `busy_timeout=5000`, and applies `PRAGMA user_version`
  migrations atomically inside `BEGIN IMMEDIATE`.
- `connect_ro()` enforces engine-level read-only access via SQLite URI `mode=ro` plus
  `PRAGMA query_only = ON`; it never creates a missing database file or runs migrations/WAL.
- `memory_fts` is an FTS5 external-content table synchronized automatically by SQLite triggers.
"""

from __future__ import annotations

import json
import sqlite3
from contextlib import contextmanager
from pathlib import Path
from typing import TYPE_CHECKING, Any, cast

from kg.memory.model import (
    MAX_CONTENT_CHARS,
    MEMORY_KINDS,
    MEMORY_STATUSES,
    MEMORY_TIERS,
    SOURCE_KINDS,
    AuditEvent,
    MemoryKind,
    MemoryRecord,
    MemoryStatus,
    MemoryTier,
    OriginRecord,
    SourceKind,
    TombstoneRecord,
)

if TYPE_CHECKING:
    from collections.abc import Iterable, Iterator

_KINDS_SQL = ", ".join(f"'{k}'" for k in MEMORY_KINDS)
_SOURCES_SQL = ", ".join(f"'{s}'" for s in SOURCE_KINDS)
_STATUSES_SQL = ", ".join(f"'{s}'" for s in MEMORY_STATUSES)
_TIERS_SQL = ", ".join(f"'{t}'" for t in MEMORY_TIERS)

# Each migration is a tuple of standalone SQL statements executed inside a single BEGIN IMMEDIATE.
_MIGRATIONS: tuple[tuple[str, ...], ...] = (
    (
        f"""
        CREATE TABLE memory_item (
            id TEXT PRIMARY KEY,
            lineage_id TEXT NOT NULL,
            version INTEGER NOT NULL DEFAULT 1,
            kind TEXT NOT NULL CHECK (kind IN ({_KINDS_SQL})),
            content TEXT NOT NULL CHECK (length(content) <= {MAX_CONTENT_CHARS}),
            canonical_key TEXT,
            boundary TEXT NOT NULL,
            scope TEXT NOT NULL,
            source_kind TEXT NOT NULL CHECK (source_kind IN ({_SOURCES_SQL})),
            status TEXT NOT NULL CHECK (status IN ({_STATUSES_SQL})),
            tier TEXT NOT NULL DEFAULT 'L1' CHECK (tier IN ({_TIERS_SQL})),
            pinned INTEGER NOT NULL DEFAULT 0,
            evidence_ref TEXT,
            valid_from TEXT,
            valid_until TEXT,
            review_after INTEGER,
            created_at INTEGER NOT NULL,
            confirmed_at INTEGER,
            superseded_at INTEGER,
            superseded_by TEXT,
            restorable_until INTEGER,
            idempotency_key TEXT UNIQUE,
            request_hash TEXT,
            content_sha TEXT NOT NULL,
            tokens TEXT NOT NULL DEFAULT '',
            embedding BLOB,
            embedding_dim INTEGER,
            embedding_model TEXT
        )
        """,
        "CREATE INDEX idx_memory_item_boundary_status_tier "
        "ON memory_item(boundary, status, tier)",
        "CREATE INDEX idx_memory_item_lineage_version ON memory_item(lineage_id, version)",
        "CREATE INDEX idx_memory_item_boundary_key ON memory_item(boundary, canonical_key)",
        "CREATE INDEX idx_memory_item_boundary_sha ON memory_item(boundary, content_sha)",
        """
        CREATE VIRTUAL TABLE memory_fts USING fts5(
            tokens,
            canonical_key,
            scope,
            content='memory_item',
            content_rowid='rowid'
        )
        """,
        """
        CREATE TRIGGER memory_item_ai AFTER INSERT ON memory_item BEGIN
            INSERT INTO memory_fts(rowid, tokens, canonical_key, scope)
            VALUES (new.rowid, new.tokens, new.canonical_key, new.scope);
        END
        """,
        """
        CREATE TRIGGER memory_item_ad AFTER DELETE ON memory_item BEGIN
            INSERT INTO memory_fts(memory_fts, rowid, tokens, canonical_key, scope)
            VALUES ('delete', old.rowid, old.tokens, old.canonical_key, old.scope);
        END
        """,
        """
        CREATE TRIGGER memory_item_au AFTER UPDATE ON memory_item BEGIN
            INSERT INTO memory_fts(memory_fts, rowid, tokens, canonical_key, scope)
            VALUES ('delete', old.rowid, old.tokens, old.canonical_key, old.scope);
            INSERT INTO memory_fts(rowid, tokens, canonical_key, scope)
            VALUES (new.rowid, new.tokens, new.canonical_key, new.scope);
        END
        """,
        """
        CREATE TABLE memory_origin (
            id INTEGER PRIMARY KEY,
            memory_id TEXT NOT NULL REFERENCES memory_item(id) ON DELETE CASCADE,
            source TEXT NOT NULL,
            session_id TEXT NOT NULL DEFAULT '',
            locator TEXT NOT NULL DEFAULT '',
            role TEXT NOT NULL DEFAULT 'user',
            quote_sha TEXT NOT NULL DEFAULT '',
            verified INTEGER NOT NULL DEFAULT 0,
            created_at INTEGER NOT NULL
        )
        """,
        "CREATE INDEX idx_memory_origin_lookup ON memory_origin(source, session_id, locator)",
        "CREATE INDEX idx_memory_origin_memory ON memory_origin(memory_id)",
        """
        CREATE TABLE memory_tombstone (
            id INTEGER PRIMARY KEY,
            lineage_id TEXT NOT NULL,
            memory_id TEXT NOT NULL,
            boundary TEXT NOT NULL,
            canonical_key TEXT,
            content_sha TEXT NOT NULL,
            embedding BLOB,
            embedding_dim INTEGER,
            excluded_origins TEXT NOT NULL DEFAULT '[]',
            reason TEXT NOT NULL DEFAULT '',
            hard INTEGER NOT NULL DEFAULT 0,
            restorable_until INTEGER,
            active INTEGER NOT NULL DEFAULT 1,
            created_at INTEGER NOT NULL
        )
        """,
        "CREATE INDEX idx_memory_tombstone_key ON memory_tombstone(boundary, canonical_key)",
        "CREATE INDEX idx_memory_tombstone_sha ON memory_tombstone(boundary, content_sha)",
        "CREATE INDEX idx_memory_tombstone_lineage ON memory_tombstone(lineage_id)",
        """
        CREATE TABLE memory_event (
            id INTEGER PRIMARY KEY,
            ts INTEGER NOT NULL,
            actor TEXT NOT NULL,
            action TEXT NOT NULL,
            memory_id TEXT,
            lineage_id TEXT,
            boundary TEXT,
            detail TEXT NOT NULL DEFAULT '{}'
        )
        """,
        "CREATE INDEX idx_memory_event_ts ON memory_event(ts DESC, id DESC)",
    ),
)

SCHEMA_VERSION = len(_MIGRATIONS)


def memory_db_path(vault: Path) -> Path:
    return Path(vault) / ".kg" / "memory" / "memory.db"


@contextmanager
def transaction(
    conn: sqlite3.Connection,
    *,
    rollback: bool = False,
) -> Iterator[sqlite3.Connection]:
    """Execute a block atomically inside `BEGIN IMMEDIATE` / `COMMIT` / `ROLLBACK`."""
    if conn.in_transaction:
        yield conn
        return
    conn.execute("BEGIN IMMEDIATE")
    try:
        yield conn
    except BaseException:
        if conn.in_transaction:
            conn.execute("ROLLBACK")
        raise
    if conn.in_transaction:
        conn.execute("ROLLBACK" if rollback else "COMMIT")


def migrate(conn: sqlite3.Connection) -> int:
    """Apply pending schema migrations atomically via `PRAGMA user_version`."""
    version = int(conn.execute("PRAGMA user_version").fetchone()[0])
    if version > SCHEMA_VERSION:
        raise RuntimeError(
            f"记忆库版本 {version} 比代码支持的版本 {SCHEMA_VERSION} 更新，请先升级 kg"
        )
    if version == SCHEMA_VERSION:
        return version

    with transaction(conn):
        # Re-read inside BEGIN IMMEDIATE so concurrent openers serialize cleanly.
        current = int(conn.execute("PRAGMA user_version").fetchone()[0])
        if current > SCHEMA_VERSION:
            raise RuntimeError(
                f"记忆库版本 {current} 比代码支持的版本 {SCHEMA_VERSION} 更新，请先升级 kg"
            )
        for target in range(current + 1, SCHEMA_VERSION + 1):
            for statement in _MIGRATIONS[target - 1]:
                conn.execute(statement)
            conn.execute(f"PRAGMA user_version = {target}")
    return SCHEMA_VERSION


def connect_rw(path: Path | str) -> sqlite3.Connection:
    """Open (creating if needed) and migrate the memory SQLite store in WAL read-write mode."""
    is_memory = str(path) == ":memory:"
    if not is_memory:
        Path(path).parent.mkdir(parents=True, exist_ok=True)

    conn = sqlite3.connect(
        str(path),
        isolation_level=None,
        timeout=5,
        check_same_thread=False,
    )
    conn.row_factory = sqlite3.Row
    conn.execute("PRAGMA busy_timeout = 5000")
    conn.execute("PRAGMA foreign_keys = ON")
    if not is_memory:
        conn.execute("PRAGMA journal_mode = WAL")
        conn.execute("PRAGMA synchronous = NORMAL")
    migrate(conn)
    return conn


def connect_ro(path: Path | str) -> sqlite3.Connection:
    """Open an existing memory SQLite store in strict engine-level read-only mode.

    Raises `FileNotFoundError` if `path` does not exist. Never creates files,
    never enables WAL, and never runs migrations.
    """
    resolved = Path(path).resolve()
    if not resolved.is_file():
        raise FileNotFoundError(f"记忆数据库不存在：{resolved}")

    uri = f"{resolved.as_uri()}?mode=ro"
    conn = sqlite3.connect(
        uri,
        uri=True,
        isolation_level=None,
        timeout=5,
        check_same_thread=False,
    )
    conn.row_factory = sqlite3.Row
    conn.execute("PRAGMA query_only = ON")
    conn.execute("PRAGMA busy_timeout = 5000")
    return conn


def row_to_origin(row: sqlite3.Row) -> OriginRecord:
    return OriginRecord(
        id=int(row["id"]),
        memory_id=str(row["memory_id"]),
        source=str(row["source"]),
        session_id=str(row["session_id"]),
        locator=str(row["locator"]),
        role=str(row["role"]),
        quote_sha=str(row["quote_sha"]),
        verified=bool(row["verified"]),
        created_at=int(row["created_at"]),
    )


def fetch_origins(conn: sqlite3.Connection, memory_id: str) -> tuple[OriginRecord, ...]:
    rows = conn.execute(
        "SELECT * FROM memory_origin WHERE memory_id = ? ORDER BY id ASC",
        (memory_id,),
    ).fetchall()
    return tuple(row_to_origin(r) for r in rows)


def fetch_origins_map(
    conn: sqlite3.Connection,
    memory_ids: Iterable[str],
) -> dict[str, tuple[OriginRecord, ...]]:
    ids = list(dict.fromkeys(memory_ids))
    if not ids:
        return {}
    placeholders = ", ".join("?" for _ in ids)
    rows = conn.execute(
        f"SELECT * FROM memory_origin WHERE memory_id IN ({placeholders}) ORDER BY id ASC",
        ids,
    ).fetchall()
    grouped: dict[str, list[OriginRecord]] = {mid: [] for mid in ids}
    for row in rows:
        origin = row_to_origin(row)
        grouped.setdefault(origin.memory_id, []).append(origin)
    return {mid: tuple(items) for mid, items in grouped.items()}


def row_to_memory(
    row: sqlite3.Row,
    *,
    origins: tuple[OriginRecord, ...] = (),
) -> MemoryRecord:
    return MemoryRecord(
        id=str(row["id"]),
        lineage_id=str(row["lineage_id"]),
        version=int(row["version"]),
        kind=cast("MemoryKind", row["kind"]),
        content=str(row["content"]),
        canonical_key=row["canonical_key"],
        boundary=str(row["boundary"]),
        scope=str(row["scope"]),
        source_kind=cast("SourceKind", row["source_kind"]),
        status=cast("MemoryStatus", row["status"]),
        tier=cast("MemoryTier", row["tier"]),
        pinned=bool(row["pinned"]),
        evidence_ref=row["evidence_ref"],
        valid_from=row["valid_from"],
        valid_until=row["valid_until"],
        review_after=int(row["review_after"]) if row["review_after"] is not None else None,
        created_at=int(row["created_at"]),
        confirmed_at=int(row["confirmed_at"]) if row["confirmed_at"] is not None else None,
        superseded_at=int(row["superseded_at"]) if row["superseded_at"] is not None else None,
        superseded_by=row["superseded_by"],
        restorable_until=(
            int(row["restorable_until"]) if row["restorable_until"] is not None else None
        ),
        idempotency_key=row["idempotency_key"],
        request_hash=row["request_hash"],
        content_sha=str(row["content_sha"]),
        tokens=str(row["tokens"]),
        embedding_dim=int(row["embedding_dim"]) if row["embedding_dim"] is not None else None,
        embedding_model=row["embedding_model"],
        origins=origins,
    )


def row_to_tombstone(row: sqlite3.Row) -> TombstoneRecord:
    raw_origins = json.loads(row["excluded_origins"] or "[]")
    return TombstoneRecord(
        id=int(row["id"]),
        lineage_id=str(row["lineage_id"]),
        memory_id=str(row["memory_id"]),
        boundary=str(row["boundary"]),
        canonical_key=row["canonical_key"],
        content_sha=str(row["content_sha"]),
        embedding_dim=int(row["embedding_dim"]) if row["embedding_dim"] is not None else None,
        excluded_origins=tuple(raw_origins),
        reason=str(row["reason"]),
        hard=bool(row["hard"]),
        restorable_until=(
            int(row["restorable_until"]) if row["restorable_until"] is not None else None
        ),
        active=bool(row["active"]),
        created_at=int(row["created_at"]),
    )


def row_to_audit_event(row: sqlite3.Row) -> AuditEvent:
    return AuditEvent(
        id=int(row["id"]),
        ts=int(row["ts"]),
        actor=str(row["actor"]),
        action=str(row["action"]),
        memory_id=row["memory_id"],
        lineage_id=row["lineage_id"],
        boundary=row["boundary"],
        detail=json.loads(row["detail"] or "{}"),
    )


def append_event(
    conn: sqlite3.Connection,
    *,
    ts: int,
    actor: str,
    action: str,
    memory_id: str | None = None,
    lineage_id: str | None = None,
    boundary: str | None = None,
    detail: dict[str, Any] | None = None,
) -> int:
    """Append an immutable audit log entry to `memory_event`."""
    cur = conn.execute(
        """
        INSERT INTO memory_event (ts, actor, action, memory_id, lineage_id, boundary, detail)
        VALUES (?, ?, ?, ?, ?, ?, ?)
        """,
        (
            int(ts),
            actor,
            action,
            memory_id,
            lineage_id,
            boundary,
            json.dumps(detail or {}, ensure_ascii=False, sort_keys=True),
        ),
    )
    return int(cur.lastrowid or 0)
