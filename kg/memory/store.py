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
import time
from contextlib import contextmanager
from pathlib import Path
from typing import TYPE_CHECKING, Any, cast

from kg.memory.model import (
    JOB_STATUSES,
    JOB_TYPES,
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
    VersionConflictError,
)

if TYPE_CHECKING:
    from collections.abc import Iterable, Iterator

_KINDS_SQL = ", ".join(f"'{k}'" for k in MEMORY_KINDS)
_SOURCES_SQL = ", ".join(f"'{s}'" for s in SOURCE_KINDS)
_STATUSES_SQL = ", ".join(f"'{s}'" for s in MEMORY_STATUSES)
_TIERS_SQL = ", ".join(f"'{t}'" for t in MEMORY_TIERS)
_JOB_TYPES_SQL = ", ".join(f"'{t}'" for t in JOB_TYPES)
_JOB_STATUSES_SQL = ", ".join(f"'{s}'" for s in JOB_STATUSES)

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
    (
        f"""
        CREATE TABLE memory_job (
            id INTEGER PRIMARY KEY AUTOINCREMENT,
            job_type TEXT NOT NULL CHECK (job_type IN ({_JOB_TYPES_SQL})),
            payload TEXT NOT NULL DEFAULT '{{}}',
            idempotency_key TEXT UNIQUE,
            status TEXT NOT NULL DEFAULT 'queued' CHECK (status IN ({_JOB_STATUSES_SQL})),
            lease_owner TEXT,
            lease_generation INTEGER NOT NULL DEFAULT 0,
            lease_until INTEGER,
            attempts INTEGER NOT NULL DEFAULT 0,
            max_attempts INTEGER NOT NULL DEFAULT 3,
            available_at INTEGER NOT NULL,
            last_error TEXT NOT NULL DEFAULT '',
            created_at INTEGER NOT NULL,
            updated_at INTEGER NOT NULL
        )
        """,
        "CREATE INDEX idx_memory_job_status_available ON memory_job(status, available_at)",
        "CREATE INDEX idx_memory_job_status_lease ON memory_job(status, lease_until)",
        """
        CREATE TABLE session_digest (
            id TEXT PRIMARY KEY,
            source TEXT NOT NULL,
            session_id TEXT NOT NULL,
            boundary TEXT NOT NULL,
            project TEXT NOT NULL,
            cwd TEXT NOT NULL DEFAULT '',
            branch TEXT NOT NULL DEFAULT '',
            started_at TEXT NOT NULL DEFAULT '',
            ended_at TEXT NOT NULL DEFAULT '',
            batch_id TEXT NOT NULL DEFAULT '',
            digest_path TEXT NOT NULL DEFAULT '',
            byte_range TEXT NOT NULL DEFAULT '',
            content TEXT NOT NULL,
            tokens TEXT NOT NULL DEFAULT '',
            content_sha TEXT NOT NULL,
            created_at INTEGER NOT NULL
        )
        """,
        "CREATE UNIQUE INDEX idx_session_digest_source_session_range "
        "ON session_digest(source, session_id, byte_range)",
        "CREATE INDEX idx_session_digest_boundary_project ON session_digest(boundary, project)",
        "CREATE INDEX idx_session_digest_session ON session_digest(session_id)",
        """
        CREATE VIRTUAL TABLE session_digest_fts USING fts5(
            tokens,
            project,
            source,
            session_id,
            content='session_digest',
            content_rowid='rowid'
        )
        """,
        """
        CREATE TRIGGER session_digest_ai AFTER INSERT ON session_digest BEGIN
            INSERT INTO session_digest_fts(rowid, tokens, project, source, session_id)
            VALUES (new.rowid, new.tokens, new.project, new.source, new.session_id);
        END
        """,
        """
        CREATE TRIGGER session_digest_ad AFTER DELETE ON session_digest BEGIN
            INSERT INTO session_digest_fts(
                session_digest_fts, rowid, tokens, project, source, session_id
            )
            VALUES ('delete', old.rowid, old.tokens, old.project, old.source, old.session_id);
        END
        """,
        """
        CREATE TRIGGER session_digest_au AFTER UPDATE ON session_digest BEGIN
            INSERT INTO session_digest_fts(
                session_digest_fts, rowid, tokens, project, source, session_id
            )
            VALUES ('delete', old.rowid, old.tokens, old.project, old.source, old.session_id);
            INSERT INTO session_digest_fts(rowid, tokens, project, source, session_id)
            VALUES (new.rowid, new.tokens, new.project, new.source, new.session_id);
        END
        """,
    ),
    (
        """
        CREATE TABLE memory_job_v3 (
            id INTEGER PRIMARY KEY AUTOINCREMENT,
            job_type TEXT NOT NULL CHECK (
                job_type IN ('ingest_proposals', 'index_digests', 'flag_stale', 'dream')
            ),
            payload TEXT NOT NULL DEFAULT '{}',
            idempotency_key TEXT UNIQUE,
            status TEXT NOT NULL DEFAULT 'queued' CHECK (
                status IN ('queued', 'leased', 'done', 'dead_letter')
            ),
            lease_owner TEXT,
            lease_generation INTEGER NOT NULL DEFAULT 0,
            lease_until INTEGER,
            attempts INTEGER NOT NULL DEFAULT 0,
            max_attempts INTEGER NOT NULL DEFAULT 3,
            available_at INTEGER NOT NULL,
            last_error TEXT NOT NULL DEFAULT '',
            created_at INTEGER NOT NULL,
            updated_at INTEGER NOT NULL
        )
        """,
        """
        INSERT INTO memory_job_v3 (
            id, job_type, payload, idempotency_key, status,
            lease_owner, lease_generation, lease_until,
            attempts, max_attempts, available_at,
            last_error, created_at, updated_at
        )
        SELECT
            id, job_type, payload, idempotency_key, status,
            lease_owner, lease_generation, lease_until,
            attempts, max_attempts, available_at,
            last_error, created_at, updated_at
        FROM memory_job
        """,
        "DROP TABLE memory_job",
        "ALTER TABLE memory_job_v3 RENAME TO memory_job",
        "CREATE INDEX idx_memory_job_status_available ON memory_job(status, available_at)",
        "CREATE INDEX idx_memory_job_status_lease ON memory_job(status, lease_until)",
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


def _enable_wal(conn: sqlite3.Connection) -> None:
    """Enable WAL mode safely even when multiple connections open a fresh DB simultaneously."""
    for attempt in range(50):
        try:
            mode = str(conn.execute("PRAGMA journal_mode").fetchone()[0]).lower()
            if mode == "wal":
                return
            conn.execute("PRAGMA journal_mode = WAL")
            return
        except sqlite3.OperationalError as exc:
            msg = str(exc).lower()
            if ("locked" in msg or "busy" in msg) and attempt < 49:
                time.sleep(0.02)
                continue
            raise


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
    try:
        conn.row_factory = sqlite3.Row
        conn.execute("PRAGMA busy_timeout = 5000")
        conn.execute("PRAGMA foreign_keys = ON")
        if not is_memory:
            _enable_wal(conn)
            conn.execute("PRAGMA synchronous = NORMAL")
        migrate(conn)
    except BaseException:
        conn.close()
        raise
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


def row_to_job(row: sqlite3.Row) -> dict[str, Any]:
    """Convert a `memory_job` row into a plain dictionary with decoded JSON payload."""
    return {
        "id": int(row["id"]),
        "job_type": str(row["job_type"]),
        "payload": json.loads(row["payload"] or "{}"),
        "idempotency_key": row["idempotency_key"],
        "status": str(row["status"]),
        "lease_owner": row["lease_owner"],
        "lease_generation": int(row["lease_generation"]),
        "lease_until": int(row["lease_until"]) if row["lease_until"] is not None else None,
        "attempts": int(row["attempts"]),
        "max_attempts": int(row["max_attempts"]),
        "available_at": int(row["available_at"]),
        "last_error": str(row["last_error"]),
        "created_at": int(row["created_at"]),
        "updated_at": int(row["updated_at"]),
    }


def enqueue_job(
    conn: sqlite3.Connection,
    *,
    job_type: str,
    payload: dict[str, Any] | None = None,
    idempotency_key: str | None = None,
    max_attempts: int = 3,
    available_at: int | None = None,
    now: int | None = None,
) -> tuple[int, bool]:
    """Idempotently enqueue a background memory job.

    Returns `(job_id, created)`. When `idempotency_key` already exists, returns
    `(existing_job_id, False)` without modifying the existing job.
    """
    if job_type not in JOB_TYPES:
        raise ValueError(f"无效的任务类型：{job_type!r}，仅允许 {', '.join(JOB_TYPES)}")
    if max_attempts < 1:
        raise ValueError("max_attempts 必须 >= 1")

    now_ts = int(time.time()) if now is None else int(now)
    avail_ts = now_ts if available_at is None else int(available_at)
    payload_json = json.dumps(payload or {}, ensure_ascii=False, sort_keys=True)

    with transaction(conn):
        if idempotency_key is not None:
            existing = conn.execute(
                "SELECT id FROM memory_job WHERE idempotency_key = ?",
                (idempotency_key,),
            ).fetchone()
            if existing is not None:
                return int(existing["id"]), False

        cur = conn.execute(
            """
            INSERT INTO memory_job (
                job_type, payload, idempotency_key, status,
                lease_owner, lease_generation, lease_until,
                attempts, max_attempts, available_at,
                last_error, created_at, updated_at
            ) VALUES (
                ?, ?, ?, 'queued',
                NULL, 0, NULL,
                0, ?, ?,
                '', ?, ?
            )
            """,
            (
                job_type,
                payload_json,
                idempotency_key,
                int(max_attempts),
                avail_ts,
                now_ts,
                now_ts,
            ),
        )
        return int(cur.lastrowid or 0), True


def lease_next_job(
    conn: sqlite3.Connection,
    *,
    owner: str,
    lease_seconds: int = 300,
    now: int | None = None,
) -> dict[str, Any] | None:
    """Atomically claim the next ready or expired-lease job inside `BEGIN IMMEDIATE`.

    - Expired leases (`status='leased' AND lease_until < now`) whose `attempts >= max_attempts`
      are transitioned to `dead_letter` instead of being re-leased.
    - Claimed jobs increment `lease_generation` and `attempts` for fencing and retry tracking.
    """
    cleaned_owner = owner.strip() if isinstance(owner, str) else ""
    if not cleaned_owner:
        raise ValueError("lease owner 不能为空")
    if lease_seconds <= 0:
        raise ValueError("lease_seconds 必须 > 0")

    now_ts = int(time.time()) if now is None else int(now)
    lease_until = now_ts + int(lease_seconds)

    with transaction(conn):
        # Dead-letter expired leases that have already exhausted their max attempts.
        conn.execute(
            """
            UPDATE memory_job
            SET status = 'dead_letter',
                lease_owner = NULL,
                lease_until = NULL,
                last_error = CASE
                    WHEN last_error = '' THEN 'lease expired after max attempts'
                    ELSE last_error
                END,
                updated_at = ?
            WHERE status = 'leased'
              AND lease_until IS NOT NULL
              AND lease_until < ?
              AND attempts >= max_attempts
            """,
            (now_ts, now_ts),
        )

        row = conn.execute(
            """
            SELECT * FROM memory_job
            WHERE (
                (status = 'queued' AND available_at <= ?)
                OR (status = 'leased' AND lease_until IS NOT NULL AND lease_until < ?)
            )
              AND attempts < max_attempts
            ORDER BY available_at ASC, id ASC
            LIMIT 1
            """,
            (now_ts, now_ts),
        ).fetchone()
        if row is None:
            return None

        job_id = int(row["id"])
        old_gen = int(row["lease_generation"])
        new_gen = old_gen + 1
        new_attempts = int(row["attempts"]) + 1

        cur = conn.execute(
            """
            UPDATE memory_job
            SET status = 'leased',
                lease_owner = ?,
                lease_generation = ?,
                lease_until = ?,
                attempts = ?,
                updated_at = ?
            WHERE id = ? AND lease_generation = ?
            """,
            (cleaned_owner, new_gen, lease_until, new_attempts, now_ts, job_id, old_gen),
        )
        if cur.rowcount != 1:
            return None

        claimed = conn.execute(
            "SELECT * FROM memory_job WHERE id = ?",
            (job_id,),
        ).fetchone()
        return row_to_job(claimed) if claimed is not None else None


def verify_lease(
    conn: sqlite3.Connection,
    job_id: int,
    lease_owner: str,
    lease_generation: int,
) -> bool:
    """Verify inside a transaction that `(job_id, lease_owner, lease_generation)` still holds."""
    row = conn.execute(
        """
        SELECT 1 FROM memory_job
        WHERE id = ?
          AND status = 'leased'
          AND lease_owner = ?
          AND lease_generation = ?
        """,
        (int(job_id), lease_owner, int(lease_generation)),
    ).fetchone()
    return row is not None


def complete_job(
    conn: sqlite3.Connection,
    job_id: int,
    *,
    lease_owner: str,
    lease_generation: int,
    now: int | None = None,
) -> None:
    """Mark a leased job `done` if and only if the caller's lease generation still holds."""
    now_ts = int(time.time()) if now is None else int(now)
    with transaction(conn):
        cur = conn.execute(
            """
            UPDATE memory_job
            SET status = 'done',
                lease_until = NULL,
                last_error = '',
                updated_at = ?
            WHERE id = ?
              AND status = 'leased'
              AND lease_owner = ?
              AND lease_generation = ?
            """,
            (now_ts, int(job_id), lease_owner, int(lease_generation)),
        )
        if cur.rowcount != 1:
            raise VersionConflictError(
                f"任务 #{job_id} 租约已失效或已被接管"
                f"（owner={lease_owner!r}, generation={lease_generation}）"
            )


def fail_job(
    conn: sqlite3.Connection,
    job_id: int,
    *,
    lease_owner: str,
    lease_generation: int,
    error: str,
    backoff_seconds: int = 300,
    now: int | None = None,
) -> str:
    """Record a job failure: re-queue with backoff or transition to `dead_letter`.

    Raises `VersionConflictError` if the caller's lease has been fenced.
    Returns the resulting job status (`'queued'` or `'dead_letter'`).
    """
    now_ts = int(time.time()) if now is None else int(now)
    err_text = str(error).strip()[:2000]
    with transaction(conn):
        row = conn.execute(
            """
            SELECT attempts, max_attempts, status, lease_owner, lease_generation
            FROM memory_job
            WHERE id = ?
            """,
            (int(job_id),),
        ).fetchone()
        if (
            row is None
            or row["status"] != "leased"
            or row["lease_owner"] != lease_owner
            or int(row["lease_generation"]) != int(lease_generation)
        ):
            raise VersionConflictError(
                f"任务 #{job_id} 租约已失效或已被接管，无法回写失败状态"
                f"（owner={lease_owner!r}, generation={lease_generation}）"
            )

        if int(row["attempts"]) >= int(row["max_attempts"]):
            new_status = "dead_letter"
            next_available = now_ts
        else:
            new_status = "queued"
            next_available = now_ts + max(0, int(backoff_seconds))

        cur = conn.execute(
            """
            UPDATE memory_job
            SET status = ?,
                lease_owner = NULL,
                lease_until = NULL,
                available_at = ?,
                last_error = ?,
                updated_at = ?
            WHERE id = ?
              AND status = 'leased'
              AND lease_owner = ?
              AND lease_generation = ?
            """,
            (
                new_status,
                next_available,
                err_text,
                now_ts,
                int(job_id),
                lease_owner,
                int(lease_generation),
            ),
        )
        if cur.rowcount != 1:
            raise VersionConflictError(
                f"任务 #{job_id} 租约状态并发变更（owner={lease_owner!r}, gen={lease_generation}）"
            )
        return new_status


def count_independent_sources(conn: sqlite3.Connection, lineage_id: str) -> int:
    """Count distinct non-empty user `session_id`s across all revisions of `lineage_id`.

    Assistant, tool, and system origins contribute 0; a single session split across
    multiple capture batches counts as 1 independent source.
    """
    row = conn.execute(
        """
        SELECT COUNT(DISTINCT TRIM(mo.session_id))
        FROM memory_origin mo
        JOIN memory_item mi ON mo.memory_id = mi.id
        WHERE mi.lineage_id = ?
          AND mo.role = 'user'
          AND TRIM(mo.session_id) != ''
        """,
        (lineage_id,),
    ).fetchone()
    return int(row[0]) if row is not None else 0
