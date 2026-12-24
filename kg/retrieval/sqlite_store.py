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
from collections import deque
from dataclasses import dataclass
from pathlib import Path
from typing import TYPE_CHECKING, Any

import numpy as np

from kg.core.vectors import (
    encode_vector as encode_vector,
)
from kg.core.vectors import (
    normalize_matrix as normalize_matrix,
)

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
    """
    CREATE TABLE IF NOT EXISTS entry_links (
        src  TEXT NOT NULL,
        dst  TEXT NOT NULL,
        kind TEXT NOT NULL DEFAULT 'wikilink',
        PRIMARY KEY (src, dst, kind)
    )
    """,
    "CREATE INDEX IF NOT EXISTS idx_entry_links_dst ON entry_links(dst)",
)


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
    """Return row count of `chunks`, `artifacts`, or `entry_links` (0 if db absent)."""
    if table not in ("chunks", "artifacts", "entry_links"):
        raise ValueError(f"unsupported table: {table}")
    if not db_path.exists():
        return 0
    with contextlib.closing(connect_ro(db_path)) as conn:
        try:
            return int(conn.execute(f"SELECT COUNT(*) FROM {table}").fetchone()[0])
        except sqlite3.OperationalError:
            return 0


# ── Entry link graph (`entry_links`) & vector similarity queries ───────────────────────────────


def replace_entry_links(db_path: Path, links: Sequence[tuple[str, str, str]]) -> int:
    """Atomically replace all rows in `entry_links` and return the resulting edge count."""
    unique = sorted({(str(s), str(d), str(k)) for s, d, k in links if s and d and s != d})
    with contextlib.closing(connect_rw(db_path)) as conn:
        with conn:
            conn.execute("DELETE FROM entry_links")
            if unique:
                conn.executemany(
                    "INSERT OR IGNORE INTO entry_links(src, dst, kind) VALUES (?, ?, ?)",
                    unique,
                )
        return int(conn.execute("SELECT COUNT(*) FROM entry_links").fetchone()[0])


def update_entry_links(
    db_path: Path,
    delete_src_ids: Iterable[str],
    new_links: Sequence[tuple[str, str, str]],
) -> int:
    """Atomically replace outbound `entry_links` for `delete_src_ids` and insert `new_links`."""
    gone = sorted({str(s) for s in delete_src_ids if s})
    unique = sorted({(str(s), str(d), str(k)) for s, d, k in new_links if s and d and s != d})
    with contextlib.closing(connect_rw(db_path)) as conn:
        with conn:
            for i in range(0, len(gone), 200):
                batch = gone[i : i + 200]
                placeholders = ", ".join("?" for _ in batch)
                conn.execute(f"DELETE FROM entry_links WHERE src IN ({placeholders})", batch)
            if unique:
                conn.executemany(
                    "INSERT OR IGNORE INTO entry_links(src, dst, kind) VALUES (?, ?, ?)",
                    unique,
                )
        return int(conn.execute("SELECT COUNT(*) FROM entry_links").fetchone()[0])


def list_entry_links(
    db_path: Path,
    *,
    src: str | None = None,
    dst: str | None = None,
    kind: str | None = None,
) -> list[dict[str, str]]:
    """List edges from `entry_links` matching optional `src`, `dst`, `kind` filters."""
    if not db_path.exists():
        return []
    where: list[str] = []
    params: list[Any] = []
    if src is not None:
        where.append("src = ?")
        params.append(src)
    if dst is not None:
        where.append("dst = ?")
        params.append(dst)
    if kind is not None:
        where.append("kind = ?")
        params.append(kind)
    sql = "SELECT src, dst, kind FROM entry_links"
    if where:
        sql += " WHERE " + " AND ".join(where)
    sql += " ORDER BY src, dst, kind"
    with contextlib.closing(connect_ro(db_path)) as conn:
        try:
            rows = conn.execute(sql, params).fetchall()
        except sqlite3.OperationalError:
            return []
    return [{"src": str(r["src"]), "dst": str(r["dst"]), "kind": str(r["kind"])} for r in rows]


def get_entry_relations(
    db_path: Path,
    entry_id: str,
    *,
    direction: str = "both",
    kind: str | None = None,
) -> list[dict[str, str]]:
    """Return `[{target_id, rel_type, direction}]` for `entry_id` from `entry_links`."""
    if not db_path.exists():
        return []
    out: list[dict[str, str]] = []
    if direction in ("out", "both"):
        for e in list_entry_links(db_path, src=entry_id, kind=kind):
            out.append({"target_id": e["dst"], "rel_type": e["kind"], "direction": "out"})
    if direction in ("in", "both"):
        for e in list_entry_links(db_path, dst=entry_id, kind=kind):
            out.append({"target_id": e["src"], "rel_type": e["kind"], "direction": "in"})
    return out


def _entry_meta_from_chunk_row(row: sqlite3.Row) -> dict[str, Any]:
    raw_dom = row["domain"]
    try:
        domains = json.loads(raw_dom) if raw_dom else []
    except ValueError:
        domains = []
    if not isinstance(domains, list):
        domains = [str(domains)]
    conf = float(row["confidence"])
    return {
        "id": str(row["entry_id"]),
        "title": str(row["title"]),
        "domain": [str(d) for d in domains if d is not None],
        "entry_type": str(row["type"]),
        "status": str(row["status"]),
        "confidence": conf if conf >= 0.0 else None,
        "file_path": str(row["path"]),
        "depth": "",
        "tags": [],
    }


def get_entry_metadata(db_path: Path, entry_id: str) -> dict[str, Any] | None:
    """Return distinct entry metadata from `chunks` for `entry_id`."""
    if not db_path.exists():
        return None
    with contextlib.closing(connect_ro(db_path)) as conn:
        row = conn.execute(
            "SELECT entry_id, title, domain, type, status, confidence, path"
            " FROM chunks WHERE entry_id = ? ORDER BY rowid ASC LIMIT 1",
            (entry_id,),
        ).fetchone()
    return _entry_meta_from_chunk_row(row) if row else None


def list_all_entry_metadata(db_path: Path) -> list[dict[str, Any]]:
    """Return one metadata dict per distinct indexed `entry_id` in `vault.db`."""
    if not db_path.exists():
        return []
    with contextlib.closing(connect_ro(db_path)) as conn:
        rows = conn.execute(
            "SELECT entry_id, title, domain, type, status, confidence, path"
            " FROM chunks GROUP BY entry_id ORDER BY entry_id ASC"
        ).fetchall()
    return [_entry_meta_from_chunk_row(r) for r in rows]


def _load_entry_vectors(db_path: Path) -> tuple[list[dict[str, Any]], np.ndarray]:
    """Load one L2-normalized vector per distinct entry_id (first chunk per entry)."""
    if not db_path.exists():
        return [], np.empty((0, 0), dtype=np.float32)
    with contextlib.closing(connect_ro(db_path)) as conn:
        raw_rows = conn.execute(
            "SELECT entry_id, title, domain, type, status, confidence, path, vector, vector_dim"
            " FROM chunks GROUP BY entry_id ORDER BY rowid ASC"
        ).fetchall()
    entries: list[dict[str, Any]] = []
    vecs: list[np.ndarray] = []
    dim = 0
    for r in raw_rows:
        entries.append(_entry_meta_from_chunk_row(r))
        dim = int(r["vector_dim"])
        vecs.append(np.frombuffer(r["vector"], dtype="<f4").copy())
    return entries, normalize_matrix(vecs, dim)


def search_by_vector(
    db_path: Path,
    query_vector: Any,
    *,
    top_k: int = 5,
    exclude_ids: set[str] | None = None,
) -> list[dict[str, Any]]:
    """Cosine top-k entry search directly against `vault.db` float32 vectors."""
    entries, mat = _load_entry_vectors(db_path)
    if not entries or mat.size == 0 or top_k <= 0:
        return []
    q = np.asarray(query_vector, dtype=np.float32).reshape(-1)
    if q.shape[0] != mat.shape[1]:
        return []
    norm = float(np.linalg.norm(q))
    if norm == 0.0:
        return []
    scores = mat @ (q / norm)
    order = np.argsort(-scores, kind="stable")
    skip = exclude_ids or set()
    hits: list[dict[str, Any]] = []
    for idx in order:
        item = entries[int(idx)]
        eid = item["id"]
        if eid in skip:
            continue
        hits.append({
            "entry_id": eid,
            "title": item["title"],
            "score": float(scores[int(idx)]),
            "domain": item["domain"],
            "metadata": {"file_path": item["file_path"], "title": item["title"]},
        })
        if len(hits) >= top_k:
            break
    return hits


def search_similar_entries(
    db_path: Path,
    entry_id: str,
    *,
    top_k: int = 5,
) -> list[dict[str, Any]]:
    """Find top-k most similar entries to `entry_id` using stored vectors in `vault.db`."""
    entries, mat = _load_entry_vectors(db_path)
    if not entries or mat.size == 0 or top_k <= 0:
        return []
    pos = next((i for i, e in enumerate(entries) if e["id"] == entry_id), None)
    if pos is None:
        return []
    scores = mat @ mat[pos]
    order = np.argsort(-scores, kind="stable")
    hits: list[dict[str, Any]] = []
    for idx in order:
        i = int(idx)
        if i == pos:
            continue
        item = entries[i]
        hits.append({
            "entry_id": item["id"],
            "title": item["title"],
            "score": float(scores[i]),
            "domain": item["domain"],
            "metadata": {"file_path": item["file_path"]},
        })
        if len(hits) >= top_k:
            break
    return hits


def search_cross_domain_entries(
    db_path: Path,
    *,
    min_similarity: float = 0.6,
    top_k_per_entry: int = 3,
) -> list[tuple[str, str, float]]:
    """Find deduplicated `(entry_a_id, entry_b_id, similarity)` pairs across disjoint domains."""
    entries, mat = _load_entry_vectors(db_path)
    n = len(entries)
    if n < 2 or mat.size == 0:
        return []
    domains_by_idx = [{d.lower() for d in e["domain"] if d} for e in entries]
    sim_matrix = mat @ mat.T
    seen: set[tuple[str, str]] = set()
    pairs: list[tuple[str, str, float]] = []
    for i in range(n):
        if not domains_by_idx[i]:
            continue
        row = sim_matrix[i]
        order = np.argsort(-row, kind="stable")
        found = 0
        for idx in order:
            j = int(idx)
            if j == i:
                continue
            score = float(row[j])
            if score < min_similarity:
                break
            if not domains_by_idx[j] or (domains_by_idx[i] & domains_by_idx[j]):
                continue
            eid_a, eid_b = entries[i]["id"], entries[j]["id"]
            pair_key = (eid_a, eid_b) if eid_a < eid_b else (eid_b, eid_a)
            if pair_key not in seen:
                seen.add(pair_key)
                pairs.append((eid_a, eid_b, score))
            found += 1
            if found >= top_k_per_entry:
                break
    pairs.sort(key=lambda item: -item[2])
    return pairs


class VaultGraph:
    """SQLite `vault.db` (`entry_links` + `chunks`) graph reader with live vault fallback.

    Drop-in replacement for legacy SurrealDB `GraphStore` read operations.
    """

    def __init__(self, db_path: Path, vault_path: Path | None = None) -> None:
        self.db_path = db_path
        self.vault_path = vault_path
        self._fallback_loaded = False
        self._fallback_entries: dict[str, dict[str, Any]] = {}
        self._fallback_edges: list[tuple[str, str, str]] = []

    def connect(self) -> None:
        """No-op for compatibility (each query opens a short-lived RO connection)."""

    def close(self) -> None:
        """No-op for compatibility."""

    def __enter__(self) -> VaultGraph:
        return self

    def __exit__(self, *_: object) -> None:
        self.close()

    def _use_db(self) -> bool:
        return self.db_path.exists() and count_rows(self.db_path, "chunks") > 0

    def _ensure_fallback(self) -> None:
        if self._fallback_loaded or self.vault_path is None:
            return
        from kg.vault.store import extract_entry_links, load_entries

        self._fallback_loaded = True
        for raw in load_entries(self.vault_path):
            meta = raw["metadata"]
            eid = str(meta.get("id") or "").strip()
            if not eid:
                continue
            dom = meta.get("domain") or []
            domains = [dom] if isinstance(dom, str) else [str(d) for d in dom if d]
            self._fallback_entries[eid] = {
                "id": eid,
                "title": str(meta.get("title") or eid),
                "domain": domains,
                "entry_type": str(meta.get("type") or ""),
                "depth": str(meta.get("depth") or ""),
                "status": str(meta.get("status") or ""),
                "confidence": meta.get("confidence"),
                "tags": list(meta.get("tags") or []),
                "file_path": raw["relative_path"],
            }
            self._fallback_edges.extend(extract_entry_links(eid, meta, raw["content"]))

    def get_entry(self, entry_id: str) -> dict[str, Any] | None:
        if self._use_db():
            return get_entry_metadata(self.db_path, entry_id)
        self._ensure_fallback()
        return self._fallback_entries.get(entry_id)

    def list_entries(self) -> list[dict[str, Any]]:
        if self._use_db():
            return list_all_entry_metadata(self.db_path)
        self._ensure_fallback()
        return list(self._fallback_entries.values())

    def list_edges(self) -> list[dict[str, str]]:
        if self._use_db():
            return list_entry_links(self.db_path)
        self._ensure_fallback()
        return [{"src": s, "dst": d, "kind": k} for s, d, k in self._fallback_edges]

    def get_relations(
        self,
        entry_id: str,
        *,
        rel_type: str | None = None,
        direction: str = "both",
    ) -> list[dict[str, str]]:
        if self._use_db():
            return get_entry_relations(
                self.db_path, entry_id, direction=direction, kind=rel_type
            )
        self._ensure_fallback()
        out: list[dict[str, str]] = []
        for s, d, k in self._fallback_edges:
            if rel_type is not None and k != rel_type:
                continue
            if direction in ("out", "both") and s == entry_id:
                out.append({"target_id": d, "rel_type": k, "direction": "out"})
            if direction in ("in", "both") and d == entry_id:
                out.append({"target_id": s, "rel_type": k, "direction": "in"})
        return out

    def traverse(
        self,
        entry_id: str,
        *,
        depth: int = 2,
        direction: str = "out",
    ) -> list[dict[str, Any]]:
        """BFS traversal returning reachable nodes up to `depth` hops."""
        visited: set[str] = {entry_id}
        queue: deque[tuple[str, int]] = deque([(entry_id, 0)])
        nodes: list[dict[str, Any]] = []
        while queue:
            current, dist = queue.popleft()
            if dist >= depth:
                continue
            for rel in self.get_relations(current, direction=direction):
                tid = rel["target_id"]
                if tid in visited:
                    continue
                visited.add(tid)
                meta = self.get_entry(tid) or {"id": tid, "title": tid, "entry_type": ""}
                nodes.append({**meta, "_entry_id": tid, "_hop": dist + 1})
                queue.append((tid, dist + 1))
        return nodes

    def neighborhood(self, entry_id: str, *, depth: int = 2) -> dict[str, Any]:
        """Return `{"center": ..., "nodes": [...]}` for up to `depth` undirected hops."""
        return {
            "center": self.get_entry(entry_id),
            "nodes": self.traverse(entry_id, depth=depth, direction="both"),
        }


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

    def __len__(self) -> int:
        return len(self.values)

    def to_pylist(self) -> list[Any]:
        return list(self.values)


@dataclass(frozen=True)
class _SchemaView:
    names: list[str]


class _RowsView:
    def __init__(self, rows: list[dict[str, Any]], columns: tuple[str, ...]) -> None:
        self._rows = rows
        self._columns = columns
        self.schema = _SchemaView(list(columns))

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
