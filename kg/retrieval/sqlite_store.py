"""Production SQLite WAL + FTS5 + float32 BLOB storage for the local vault retrieval index.

Stores both `chunks` (vault entries, Retrieval Schema v2) and `artifacts` (masked HTML/plan
artifact pages) in a single local-first database `<vault>/.kg/index/vault.db` with:
- External-content FTS5 tables (`chunks_fts`, `artifacts_fts`) auto-synced by triggers.
- Exact float32 little-endian vector BLOBs for zero-overhead numpy cosine search.
- Engine-level read-only connections (`mode=ro` + `PRAGMA query_only = ON`) for `Searcher`,
  requiring zero `lancedb` / `pyarrow` imports on the hot query path.
"""

from __future__ import annotations

import contextlib
import json
import sqlite3
from dataclasses import dataclass
from pathlib import Path
from typing import TYPE_CHECKING, Any

import numpy as np

if TYPE_CHECKING:
    from collections.abc import Iterable, Mapping, Sequence

SQLITE_FILENAME = "vault.db"

_CHUNK_COLUMNS: tuple[str, ...] = (
    "chunk_id",
    "entry_id",
    "path",
    "title",
    "heading",
    "type",
    "domain",
    "status",
    "confidence",
    "scope",
    "supersedes",
    "source_date",
    "board_dir",
    "body",
    "text",
    "tokens",
    "vector",
)

_ARTIFACT_COLUMNS: tuple[str, ...] = (
    "chunk_id",
    "entry_id",
    "path",
    "title",
    "heading",
    "type",
    "body",
    "text",
    "tokens",
    "url",
    "source",
    "project",
    "sensitive",
    "vector",
)

_SCHEMA_SQL: tuple[str, ...] = (
    """
    CREATE TABLE IF NOT EXISTS chunks (
        chunk_id TEXT PRIMARY KEY,
        entry_id TEXT NOT NULL,
        path TEXT NOT NULL,
        title TEXT NOT NULL,
        heading TEXT NOT NULL DEFAULT '',
        type TEXT NOT NULL DEFAULT '',
        domain TEXT NOT NULL DEFAULT '[]',
        status TEXT NOT NULL DEFAULT '',
        confidence REAL NOT NULL DEFAULT -1.0,
        scope TEXT NOT NULL DEFAULT 'personal',
        supersedes TEXT NOT NULL DEFAULT '',
        source_date TEXT NOT NULL DEFAULT '',
        board_dir TEXT NOT NULL DEFAULT '',
        body TEXT NOT NULL DEFAULT '',
        text TEXT NOT NULL DEFAULT '',
        tokens TEXT NOT NULL DEFAULT '',
        vector BLOB NOT NULL,
        vector_dim INTEGER NOT NULL
    )
    """,
    "CREATE INDEX IF NOT EXISTS idx_chunks_status_scope_board ON chunks(status, scope, board_dir)",
    "CREATE INDEX IF NOT EXISTS idx_chunks_type ON chunks(type)",
    "CREATE INDEX IF NOT EXISTS idx_chunks_entry_id ON chunks(entry_id)",
    "CREATE INDEX IF NOT EXISTS idx_chunks_path ON chunks(path)",
    """
    CREATE VIRTUAL TABLE IF NOT EXISTS chunks_fts USING fts5(
        tokens,
        content='chunks',
        content_rowid='rowid',
        tokenize='unicode61'
    )
    """,
    """
    CREATE TRIGGER IF NOT EXISTS chunks_ai AFTER INSERT ON chunks BEGIN
        INSERT INTO chunks_fts(rowid, tokens) VALUES (new.rowid, new.tokens);
    END
    """,
    """
    CREATE TRIGGER IF NOT EXISTS chunks_ad AFTER DELETE ON chunks BEGIN
        INSERT INTO chunks_fts(chunks_fts, rowid, tokens) VALUES ('delete', old.rowid, old.tokens);
    END
    """,
    """
    CREATE TRIGGER IF NOT EXISTS chunks_au AFTER UPDATE ON chunks BEGIN
        INSERT INTO chunks_fts(chunks_fts, rowid, tokens) VALUES ('delete', old.rowid, old.tokens);
        INSERT INTO chunks_fts(rowid, tokens) VALUES (new.rowid, new.tokens);
    END
    """,
    """
    CREATE TABLE IF NOT EXISTS artifacts (
        chunk_id TEXT PRIMARY KEY,
        entry_id TEXT NOT NULL,
        path TEXT NOT NULL,
        title TEXT NOT NULL,
        heading TEXT NOT NULL DEFAULT '',
        type TEXT NOT NULL DEFAULT 'artifact',
        body TEXT NOT NULL DEFAULT '',
        text TEXT NOT NULL DEFAULT '',
        tokens TEXT NOT NULL DEFAULT '',
        url TEXT NOT NULL DEFAULT '',
        source TEXT NOT NULL DEFAULT '',
        project TEXT NOT NULL DEFAULT '',
        sensitive INTEGER NOT NULL DEFAULT 0,
        vector BLOB NOT NULL,
        vector_dim INTEGER NOT NULL
    )
    """,
    "CREATE INDEX IF NOT EXISTS idx_artifacts_entry_id ON artifacts(entry_id)",
    """
    CREATE VIRTUAL TABLE IF NOT EXISTS artifacts_fts USING fts5(
        tokens,
        content='artifacts',
        content_rowid='rowid',
        tokenize='unicode61'
    )
    """,
    """
    CREATE TRIGGER IF NOT EXISTS artifacts_ai AFTER INSERT ON artifacts BEGIN
        INSERT INTO artifacts_fts(rowid, tokens) VALUES (new.rowid, new.tokens);
    END
    """,
    """
    CREATE TRIGGER IF NOT EXISTS artifacts_ad AFTER DELETE ON artifacts BEGIN
        INSERT INTO artifacts_fts(artifacts_fts, rowid, tokens)
        VALUES ('delete', old.rowid, old.tokens);
    END
    """,
    """
    CREATE TRIGGER IF NOT EXISTS artifacts_au AFTER UPDATE ON artifacts BEGIN
        INSERT INTO artifacts_fts(artifacts_fts, rowid, tokens)
        VALUES ('delete', old.rowid, old.tokens);
        INSERT INTO artifacts_fts(rowid, tokens) VALUES (new.rowid, new.tokens);
    END
    """,
)


def encode_vector(vec: Any) -> tuple[bytes, int]:
    """Encode a 1D vector as little-endian float32 bytes."""
    arr = np.asarray(vec, dtype="<f4").reshape(-1)
    if arr.size == 0:
        raise ValueError("vector must be non-empty")
    return arr.tobytes(), int(arr.size)


def normalize_matrix(vecs: list[np.ndarray], dim: int) -> np.ndarray:
    """Stack vectors into an L2-normalized contiguous `(N, dim)` float32 matrix."""
    if not vecs or dim <= 0:
        return np.empty((0, max(dim, 0)), dtype=np.float32)
    mat = np.vstack(vecs).astype(np.float32, copy=False)
    norms = np.linalg.norm(mat, axis=1, keepdims=True)
    norms = np.where(norms == 0.0, 1.0, norms)
    return mat / norms


def build_fts_query(tokens: Sequence[str]) -> str:
    """Build a safe quoted FTS5 OR-query from pre-tokenized terms."""
    seen: set[str] = set()
    parts: list[str] = []
    for tok in tokens:
        cleaned = tok.strip()
        if not cleaned or cleaned in seen:
            continue
        seen.add(cleaned)
        parts.append('"' + cleaned.replace('"', '""') + '"')
    return " OR ".join(parts)


def connect_rw(db_path: Path) -> sqlite3.Connection:
    """Open or initialize the SQLite vault index database in WAL mode."""
    db_path.parent.mkdir(parents=True, exist_ok=True)
    conn = sqlite3.connect(str(db_path), timeout=30.0)
    conn.row_factory = sqlite3.Row
    conn.execute("PRAGMA journal_mode = WAL")
    conn.execute("PRAGMA synchronous = NORMAL")
    conn.execute("PRAGMA busy_timeout = 5000")
    for stmt in _SCHEMA_SQL:
        conn.execute(stmt)
    return conn


def connect_ro(db_path: Path) -> sqlite3.Connection:
    """Open the SQLite vault index database in strict read-only mode."""
    resolved = Path(db_path).resolve()
    if not resolved.exists():
        raise FileNotFoundError(str(resolved))
    conn = sqlite3.connect(f"file:{resolved}?mode=ro", uri=True, timeout=15.0)
    conn.row_factory = sqlite3.Row
    conn.execute("PRAGMA query_only = ON")
    conn.execute("PRAGMA busy_timeout = 5000")
    return conn


def _prepare_chunk_tuple(row: Mapping[str, Any]) -> tuple[Any, ...]:
    blob, dim = encode_vector(row["vector"])
    raw_domain = row.get("domain")
    if isinstance(raw_domain, str):
        domain_json = raw_domain if raw_domain.startswith("[") else json.dumps([raw_domain])
    else:
        domain_json = json.dumps(
            [str(d) for d in (raw_domain or ()) if d is not None], ensure_ascii=False
        )
    raw_conf = row.get("confidence")
    conf = float(raw_conf) if raw_conf is not None else -1.0
    path = str(row["path"])
    board_dir = str(row.get("board_dir") or path.split("/", 1)[0])
    return (
        str(row["chunk_id"]),
        str(row["entry_id"]),
        path,
        str(row["title"]),
        str(row.get("heading") or ""),
        str(row.get("type") or ""),
        domain_json,
        str(row.get("status") or ""),
        conf,
        str(row.get("scope") or "personal"),
        str(row.get("supersedes") or ""),
        str(row.get("source_date") or ""),
        board_dir,
        str(row.get("body") or ""),
        str(row.get("text") or ""),
        str(row.get("tokens") or ""),
        blob,
        dim,
    )


def _prepare_artifact_tuple(row: Mapping[str, Any]) -> tuple[Any, ...]:
    blob, dim = encode_vector(row["vector"])
    return (
        str(row["chunk_id"]),
        str(row["entry_id"]),
        str(row["path"]),
        str(row["title"]),
        str(row.get("heading") or ""),
        str(row.get("type") or "artifact"),
        str(row.get("body") or ""),
        str(row.get("text") or ""),
        str(row.get("tokens") or ""),
        str(row.get("url") or ""),
        str(row.get("source") or ""),
        str(row.get("project") or ""),
        int(bool(row.get("sensitive"))),
        blob,
        dim,
    )


def _insert_chunks(conn: sqlite3.Connection, rows: Sequence[Mapping[str, Any]]) -> None:
    if not rows:
        return
    # Deduplicate by chunk_id (last-wins) so duplicate entry_ids across vault files never fail.
    deduped: dict[str, tuple[Any, ...]] = {}
    for row in rows:
        prepared = _prepare_chunk_tuple(row)
        deduped[prepared[0]] = prepared
    conn.executemany(
        """
        INSERT OR REPLACE INTO chunks (
            chunk_id, entry_id, path, title, heading, type, domain, status,
            confidence, scope, supersedes, source_date, board_dir,
            body, text, tokens, vector, vector_dim
        ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
        """,
        list(deduped.values()),
    )


def _insert_artifacts(conn: sqlite3.Connection, rows: Sequence[Mapping[str, Any]]) -> None:
    if not rows:
        return
    deduped: dict[str, tuple[Any, ...]] = {}
    for row in rows:
        prepared = _prepare_artifact_tuple(row)
        deduped[prepared[0]] = prepared
    conn.executemany(
        """
        INSERT OR REPLACE INTO artifacts (
            chunk_id, entry_id, path, title, heading, type,
            body, text, tokens, url, source, project, sensitive, vector, vector_dim
        ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
        """,
        list(deduped.values()),
    )


def replace_chunks(db_path: Path, rows: Sequence[Mapping[str, Any]]) -> int:
    """Atomically replace all rows in `chunks` and return the resulting row count."""
    with contextlib.closing(connect_rw(db_path)) as conn:
        with conn:
            conn.execute("DELETE FROM chunks")
            _insert_chunks(conn, rows)
        count = int(conn.execute("SELECT COUNT(*) FROM chunks").fetchone()[0])
        conn.execute("PRAGMA wal_checkpoint(TRUNCATE)")
        return count


def update_chunks(
    db_path: Path,
    delete_paths: Iterable[str],
    new_rows: Sequence[Mapping[str, Any]],
) -> int:
    """Atomically delete chunks for `delete_paths` and upsert `new_rows`."""
    gone = list(delete_paths)
    with contextlib.closing(connect_rw(db_path)) as conn:
        with conn:
            for i in range(0, len(gone), 200):
                batch = gone[i : i + 200]
                placeholders = ", ".join("?" for _ in batch)
                conn.execute(f"DELETE FROM chunks WHERE path IN ({placeholders})", batch)
            _insert_chunks(conn, new_rows)
        return int(conn.execute("SELECT COUNT(*) FROM chunks").fetchone()[0])


def replace_artifacts(db_path: Path, rows: Sequence[Mapping[str, Any]]) -> int:
    """Atomically replace all rows in `artifacts` and return the resulting row count."""
    with contextlib.closing(connect_rw(db_path)) as conn:
        with conn:
            conn.execute("DELETE FROM artifacts")
            _insert_artifacts(conn, rows)
        return int(conn.execute("SELECT COUNT(*) FROM artifacts").fetchone()[0])


def update_artifacts(
    db_path: Path,
    delete_entry_ids: Iterable[str],
    new_rows: Sequence[Mapping[str, Any]],
) -> int:
    """Atomically delete artifacts for `delete_entry_ids` and upsert `new_rows`."""
    gone = list(delete_entry_ids)
    with contextlib.closing(connect_rw(db_path)) as conn:
        with conn:
            for i in range(0, len(gone), 200):
                batch = gone[i : i + 200]
                placeholders = ", ".join("?" for _ in batch)
                conn.execute(f"DELETE FROM artifacts WHERE entry_id IN ({placeholders})", batch)
            _insert_artifacts(conn, new_rows)
        return int(conn.execute("SELECT COUNT(*) FROM artifacts").fetchone()[0])


def clear_artifacts(db_path: Path) -> None:
    """Delete all artifact rows if `db_path` exists."""
    if not db_path.exists():
        return
    with contextlib.closing(connect_rw(db_path)) as conn, conn:
        conn.execute("DELETE FROM artifacts")


def count_rows(db_path: Path, table: str) -> int:
    """Return row count of `chunks` or `artifacts` (0 if db absent)."""
    if table not in ("chunks", "artifacts"):
        raise ValueError(f"unsupported table: {table}")
    if not db_path.exists():
        return 0
    with contextlib.closing(connect_ro(db_path)) as conn:
        return int(conn.execute(f"SELECT COUNT(*) FROM {table}").fetchone()[0])


def _decode_chunk_row(row: sqlite3.Row) -> dict[str, Any]:
    raw_dom = row["domain"]
    try:
        domains = json.loads(raw_dom) if raw_dom else []
    except ValueError:
        domains = []
    if not isinstance(domains, list):
        domains = [str(domains)]
    return {
        "chunk_id": str(row["chunk_id"]),
        "entry_id": str(row["entry_id"]),
        "path": str(row["path"]),
        "title": str(row["title"]),
        "heading": str(row["heading"]),
        "type": str(row["type"]),
        "domain": [str(d) for d in domains if d is not None],
        "status": str(row["status"]),
        "confidence": float(row["confidence"]),
        "scope": str(row["scope"] or "personal"),
        "supersedes": str(row["supersedes"]),
        "source_date": str(row["source_date"]),
        "board_dir": str(row["board_dir"] or str(row["path"]).split("/", 1)[0]),
        "body": str(row["body"]),
        "text": str(row["text"]),
        "tokens": str(row["tokens"]),
        "kind": "entry",
    }


def _decode_artifact_row(row: sqlite3.Row) -> dict[str, Any]:
    return {
        "chunk_id": str(row["chunk_id"]),
        "entry_id": str(row["entry_id"]),
        "path": str(row["path"]),
        "title": str(row["title"]),
        "heading": str(row["heading"]),
        "type": str(row["type"]),
        "body": str(row["body"]),
        "text": str(row["text"]),
        "tokens": str(row["tokens"]),
        "url": str(row["url"]),
        "source": str(row["source"]),
        "project": str(row["project"]),
        "sensitive": bool(row["sensitive"]),
        "kind": "artifact",
        "domain": [],
        "status": "",
        "confidence": -1.0,
        "scope": "personal",
        "supersedes": "",
        "source_date": "",
        "board_dir": "",
    }


def load_chunks_with_vectors(
    db_path: Path,
) -> tuple[list[dict[str, Any]], list[str], np.ndarray]:
    """Read all entry chunks and return `(rows, chunk_ids, normalized_matrix)`."""
    with contextlib.closing(connect_ro(db_path)) as conn:
        raw_rows = conn.execute("SELECT * FROM chunks ORDER BY rowid ASC").fetchall()
    rows: list[dict[str, Any]] = []
    chunk_ids: list[str] = []
    vecs: list[np.ndarray] = []
    dim = 0
    for r in raw_rows:
        rows.append(_decode_chunk_row(r))
        chunk_ids.append(str(r["chunk_id"]))
        dim = int(r["vector_dim"])
        vecs.append(np.frombuffer(r["vector"], dtype="<f4").copy())
    return rows, chunk_ids, normalize_matrix(vecs, dim)


def load_artifacts_with_vectors(
    db_path: Path,
) -> tuple[list[dict[str, Any]], list[str], np.ndarray]:
    """Read all artifact chunks and return `(rows, chunk_ids, normalized_matrix)`."""
    with contextlib.closing(connect_ro(db_path)) as conn:
        raw_rows = conn.execute("SELECT * FROM artifacts ORDER BY rowid ASC").fetchall()
    rows: list[dict[str, Any]] = []
    chunk_ids: list[str] = []
    vecs: list[np.ndarray] = []
    dim = 0
    for r in raw_rows:
        rows.append(_decode_artifact_row(r))
        chunk_ids.append(str(r["chunk_id"]))
        dim = int(r["vector_dim"])
        vecs.append(np.frombuffer(r["vector"], dtype="<f4").copy())
    return rows, chunk_ids, normalize_matrix(vecs, dim)


def bm25_chunks(
    db_path: Path,
    tokens: Sequence[str],
    limit: int,
    *,
    where_sql: str | None = None,
    params: Sequence[Any] = (),
) -> list[tuple[str, float]]:
    """Run pre-filtered FTS5 BM25 search over `chunks` (positive higher-is-better scores)."""
    fts_query = build_fts_query(tokens)
    if not fts_query or limit <= 0:
        return []
    where = f"WHERE chunks_fts MATCH ? AND {where_sql}" if where_sql else "WHERE chunks_fts MATCH ?"
    sql = f"""
        SELECT c.chunk_id, bm25(chunks_fts) AS rank
        FROM chunks_fts
        JOIN chunks c ON chunks_fts.rowid = c.rowid
        {where}
        ORDER BY rank ASC, c.rowid ASC
        LIMIT ?
    """
    with contextlib.closing(connect_ro(db_path)) as conn:
        rows = conn.execute(sql, [fts_query, *params, int(limit)]).fetchall()
    return [(str(r["chunk_id"]), -float(r["rank"])) for r in rows]


def bm25_artifacts(
    db_path: Path,
    tokens: Sequence[str],
    limit: int,
) -> list[tuple[str, float]]:
    """Run FTS5 BM25 search over `artifacts` (positive higher-is-better scores)."""
    fts_query = build_fts_query(tokens)
    if not fts_query or limit <= 0:
        return []
    sql = """
        SELECT a.chunk_id, bm25(artifacts_fts) AS rank
        FROM artifacts_fts
        JOIN artifacts a ON artifacts_fts.rowid = a.rowid
        WHERE artifacts_fts MATCH ?
        ORDER BY rank ASC, a.rowid ASC
        LIMIT ?
    """
    with contextlib.closing(connect_ro(db_path)) as conn:
        rows = conn.execute(sql, [fts_query, int(limit)]).fetchall()
    return [(str(r["chunk_id"]), -float(r["rank"])) for r in rows]


# ── Lightweight read-only table inspection adapter (parity with LanceDB table API) ──


@dataclass(frozen=True)
class _ColumnView:
    values: list[Any]

    def to_pylist(self) -> list[Any]:
        return list(self.values)


@dataclass(frozen=True)
class _SchemaView:
    names: list[str]


class _RowsView:
    def __init__(self, rows: list[dict[str, Any]], columns: tuple[str, ...]) -> None:
        self._rows = rows
        self._columns = columns

    def select(self, cols: Sequence[str]) -> _RowsView:
        return _RowsView(
            [{c: r.get(c) for c in cols} for r in self._rows],
            tuple(cols),
        )

    def column(self, name: str) -> _ColumnView:
        if name not in self._columns:
            raise KeyError(name)
        return _ColumnView([r.get(name) for r in self._rows])

    def to_pylist(self) -> list[dict[str, Any]]:
        return [dict(r) for r in self._rows]


class SqliteTableView:
    """Read-only inspection view over a SQLite `chunks` or `artifacts` table."""

    def __init__(self, db_path: Path, table: str) -> None:
        if table not in ("chunks", "artifacts"):
            raise ValueError(f"unsupported table: {table}")
        self.db_path = db_path
        self.table = table
        self._cols = _CHUNK_COLUMNS if table == "chunks" else _ARTIFACT_COLUMNS
        self.schema = _SchemaView(list(self._cols))

    def count_rows(self) -> int:
        return count_rows(self.db_path, self.table)

    def to_arrow(self) -> _RowsView:
        with contextlib.closing(connect_ro(self.db_path)) as conn:
            raw = conn.execute(f"SELECT * FROM {self.table} ORDER BY rowid ASC").fetchall()
        rows: list[dict[str, Any]] = []
        for r in raw:
            decoded = (
                _decode_chunk_row(r) if self.table == "chunks" else _decode_artifact_row(r)
            )
            decoded["vector"] = np.frombuffer(r["vector"], dtype="<f4").copy()
            rows.append(decoded)
        return _RowsView(rows, self._cols)
