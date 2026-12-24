"""Vault backend benchmark (SQLite FTS5 + float32 BLOB + numpy vs LanceDB) and MCP RSS probe.

Eval-only benchmarking module: does not alter production `kg.retrieval` or `kg.mcp`.
Provides:
- `SqliteNumpyVaultIndex`: reference SQLite WAL + external-content FTS5 + float32 BLOB + numpy
  hybrid retriever with Retrieval v2 pre-filtering and RRF fusion.
- `compare_vault_backends`: apples-to-apples comparison on identical chunks, exact precomputed
  vectors, and identical labelled `Case` evaluation sets (recall, latency, disk, RSS, verdict).
- `measure_mcp_rss`: real stdio child-process probe of `kg mcp serve --profile readonly`
  measuring OS RSS and latency across initialize, plane_health, memory_recall, and optional
  search_knowledge stages.
"""

from __future__ import annotations

import contextlib
import gc
import json
import math
import os
import select
import sqlite3
import subprocess
import sys
import tempfile
import time
from dataclasses import asdict, dataclass, field
from datetime import datetime
from pathlib import Path
from typing import TYPE_CHECKING, Any, cast

import numpy as np

from kg.eval.retrieval import Case, _percentile, score
from kg.retrieval.errors import IndexMissingError
from kg.retrieval.index import Index
from kg.retrieval.models import Embedder
from kg.retrieval.search import INACTIVE_STATUSES, POOL, RRF_K, Searcher, _rrf
from kg.retrieval.text import add_terms, tokenize

if TYPE_CHECKING:
    from collections.abc import Iterable, Mapping, Sequence

_MODES = ("bm25", "vector", "hybrid")
PROXY_RSS_THRESHOLD_MB = 300.0
_RECALL5_TOLERANCE = 0.01

_SCHEMA_SQL: tuple[str, ...] = (
    """
    CREATE TABLE vault_chunk (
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
        tokens TEXT NOT NULL DEFAULT '',
        vector BLOB NOT NULL,
        vector_dim INTEGER NOT NULL
    )
    """,
    "CREATE INDEX idx_vault_chunk_status_scope_board ON vault_chunk(status, scope, board_dir)",
    "CREATE INDEX idx_vault_chunk_type ON vault_chunk(type)",
    "CREATE INDEX idx_vault_chunk_entry_id ON vault_chunk(entry_id)",
    """
    CREATE VIRTUAL TABLE vault_chunk_fts USING fts5(
        tokens,
        content='vault_chunk',
        content_rowid='rowid',
        tokenize='unicode61'
    )
    """,
    """
    CREATE TRIGGER vault_chunk_ai AFTER INSERT ON vault_chunk BEGIN
        INSERT INTO vault_chunk_fts(rowid, tokens)
        VALUES (new.rowid, new.tokens);
    END
    """,
    """
    CREATE TRIGGER vault_chunk_ad AFTER DELETE ON vault_chunk BEGIN
        INSERT INTO vault_chunk_fts(vault_chunk_fts, rowid, tokens)
        VALUES ('delete', old.rowid, old.tokens);
    END
    """,
    """
    CREATE TRIGGER vault_chunk_au AFTER UPDATE ON vault_chunk BEGIN
        INSERT INTO vault_chunk_fts(vault_chunk_fts, rowid, tokens)
        VALUES ('delete', old.rowid, old.tokens);
        INSERT INTO vault_chunk_fts(rowid, tokens)
        VALUES (new.rowid, new.tokens);
    END
    """,
)


# ── helpers ─────────────────────────────────────────────────────────────


def _now_iso() -> str:
    return datetime.now().astimezone().isoformat(timespec="seconds")


def _bytes_to_mb(size: int) -> float:
    return round(size / (1024 * 1024), 3)


def _dir_bytes(path: Path) -> int:
    """Total size in bytes of a file or directory tree (0 if absent)."""
    if not path.exists():
        return 0
    if path.is_file():
        return path.stat().st_size
    total = 0
    for child in path.rglob("*"):
        if child.is_file():
            total += child.stat().st_size
    return total


def _sqlite_total_bytes(db_path: Path) -> int:
    """Total bytes on disk for a SQLite DB including any `-wal` / `-shm` sidecars."""
    total = 0
    for candidate in (
        db_path,
        Path(f"{db_path}-wal"),
        Path(f"{db_path}-shm"),
    ):
        if candidate.exists() and candidate.is_file():
            total += candidate.stat().st_size
    return total


def read_process_rss_mb(pid: int | None = None) -> float | None:
    """Read real resident set size (MiB) via `ps -o rss= -p <pid>` (macOS & Linux)."""
    target = os.getpid() if pid is None else int(pid)
    try:
        proc = subprocess.run(
            ["ps", "-o", "rss=", "-p", str(target)],
            capture_output=True,
            text=True,
            check=False,
            timeout=5,
        )
    except (OSError, subprocess.SubprocessError):
        return None
    if proc.returncode != 0:
        return None
    raw = proc.stdout.strip()
    if not raw:
        return None
    try:
        kb = int(raw.splitlines()[0].strip())
    except ValueError:
        return None
    return round(kb / 1024.0, 2)


def _encode_vector(vec: Any) -> tuple[bytes, int]:
    arr = np.asarray(vec, dtype="<f4").reshape(-1)
    if arr.size == 0:
        raise ValueError("vector must be non-empty")
    return arr.tobytes(), int(arr.size)


def _normalize_domain(raw: Any) -> list[str]:
    if raw is None:
        return []
    if isinstance(raw, str):
        text = raw.strip()
        if not text:
            return []
        if text.startswith("["):
            try:
                parsed = json.loads(text)
                if isinstance(parsed, list):
                    return [str(x).strip() for x in parsed if str(x).strip()]
            except ValueError:
                pass
        return [p.strip() for p in text.split(",") if p.strip()]
    if isinstance(raw, (list, tuple, set)):
        return [str(x).strip() for x in raw if x is not None and str(x).strip()]
    return [str(raw).strip()] if str(raw).strip() else []


def _normalize_confidence(raw: Any) -> float:
    if raw is None or isinstance(raw, bool):
        return -1.0
    try:
        val = float(raw)
    except (TypeError, ValueError):
        return -1.0
    return val if math.isfinite(val) else -1.0


def _str_values(
    raw: Any, *, split_comma: bool = False, lower: bool = False, keep_empty: bool = False
) -> tuple[str, ...] | None:
    if raw is None:
        return None
    items: list[str] = []
    if isinstance(raw, str):
        parts = raw.split(",") if split_comma else [raw]
        for part in parts:
            val = part.strip()
            if val or keep_empty:
                items.append(val.lower() if lower else val)
    elif isinstance(raw, (list, tuple, set)):
        for part in raw:
            if part is None:
                continue
            val = str(part).strip()
            if val or keep_empty:
                items.append(val.lower() if lower else val)
    return tuple(dict.fromkeys(items)) or None


def _build_fts_query(tokens: Sequence[str]) -> str:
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


def _extract_arrow_vectors(vec_col: Any) -> np.ndarray:
    """Convert an Arrow or SqliteTableView vector column to a contiguous 2D float32 numpy array."""
    if len(vec_col) == 0:
        return np.empty((0, 0), dtype="<f4")
    if hasattr(vec_col, "combine_chunks"):
        combined = vec_col.combine_chunks()
        list_size = getattr(combined.type, "list_size", None)
        if list_size is not None and hasattr(combined, "values"):
            flat = combined.values.to_numpy(zero_copy_only=False)
            return np.asarray(flat, dtype="<f4").reshape(len(combined), int(list_size))
    return np.asarray(vec_col.to_pylist(), dtype="<f4")


# ── SQLite + numpy reference vault index ────────────────────────────────


@dataclass
class VaultSearchHit:
    entry_id: str
    chunk_id: str
    title: str
    path: str
    heading: str
    type: str
    domain: list[str]
    status: str
    confidence: float | None
    scope: str
    source_date: str
    board_dir: str
    snippet: str
    score: float
    ranks: dict[str, int] = field(default_factory=dict)
    similarity: float | None = None


class SqliteNumpyVaultIndex:
    """Eval-only SQLite WAL + FTS5 + float32 BLOB + numpy vault search prototype."""

    def __init__(
        self,
        db_path: Path,
        *,
        terms: Iterable[str] = (),
        embedder: Any | None = None,
        build_seconds: float | None = None,
        row_count: int | None = None,
        vector_dim: int | None = None,
    ) -> None:
        self.db_path = Path(db_path)
        self.embedder = embedder
        self.build_seconds = build_seconds
        self._conn: sqlite3.Connection | None = None
        self._rowids: np.ndarray | None = None
        self._chunk_ids: list[str] = []
        self._entry_ids: list[str] = []
        self._norm_matrix: np.ndarray | None = None
        self._row_count = row_count
        self._vector_dim = vector_dim
        term_list = list(terms)
        if term_list:
            add_terms(term_list)

    def __enter__(self) -> SqliteNumpyVaultIndex:
        return self

    def __exit__(self, *_exc: object) -> None:
        self.close()

    @property
    def row_count(self) -> int:
        if self._row_count is None:
            conn = self._connect()
            row = conn.execute("SELECT COUNT(*) FROM vault_chunk").fetchone()
            self._row_count = int(row[0]) if row else 0
        return self._row_count

    @property
    def vector_dim(self) -> int:
        if self._vector_dim is None:
            conn = self._connect()
            row = conn.execute("SELECT vector_dim FROM vault_chunk LIMIT 1").fetchone()
            self._vector_dim = int(row[0]) if row else 0
        return self._vector_dim

    def _connect(self) -> sqlite3.Connection:
        if self._conn is None:
            conn = sqlite3.connect(str(self.db_path))
            conn.row_factory = sqlite3.Row
            conn.execute("PRAGMA query_only = ON")
            self._conn = conn
        return self._conn

    def close(self) -> None:
        if self._conn is not None:
            self._conn.close()
            self._conn = None
        self._rowids = None
        self._chunk_ids = []
        self._entry_ids = []
        self._norm_matrix = None

    @classmethod
    def build(
        cls,
        db_path: Path,
        rows: Sequence[Mapping[str, Any]],
        *,
        terms: Iterable[str] = (),
        embedder: Any | None = None,
    ) -> SqliteNumpyVaultIndex:
        """Build a clean WAL SQLite database from row mappings (each with a `vector`)."""
        term_list = list(terms)
        if term_list:
            add_terms(term_list)

        started = time.perf_counter()
        target = Path(db_path)
        target.parent.mkdir(parents=True, exist_ok=True)
        for stale in (target, Path(f"{target}-wal"), Path(f"{target}-shm")):
            stale.unlink(missing_ok=True)

        prepared: list[tuple[Any, ...]] = []
        dim: int | None = None
        for raw in rows:
            path = str(raw.get("path") or "")
            title = str(raw.get("title") or "")
            heading = str(raw.get("heading") or "")
            body = str(raw.get("body") or "")
            raw_tokens = raw.get("tokens")
            if raw_tokens is None:
                source_text = str(raw.get("text") or f"{title}\n{heading}\n{body}")
                tokens = " ".join(tokenize(source_text))
            else:
                tokens = str(raw_tokens)
            blob, vdim = _encode_vector(raw["vector"])
            if dim is None:
                dim = vdim
            elif vdim != dim:
                raise ValueError(f"向量维度不一致：期望 {dim}，实际 {vdim}")
            board_dir = str(raw.get("board_dir") or "").strip() or (
                path.split("/", 1)[0] if path else ""
            )
            prepared.append(
                (
                    str(raw["chunk_id"]),
                    str(raw["entry_id"]),
                    path,
                    title,
                    heading,
                    str(raw.get("type") or "").strip(),
                    json.dumps(_normalize_domain(raw.get("domain")), ensure_ascii=False),
                    str(raw.get("status") or "").strip().lower(),
                    _normalize_confidence(raw.get("confidence")),
                    str(raw.get("scope") or "personal").strip().lower() or "personal",
                    str(raw.get("supersedes") or "").strip(),
                    str(raw.get("source_date") or "").strip(),
                    board_dir,
                    body,
                    tokens,
                    blob,
                    vdim,
                )
            )

        # Match LanceDB Searcher's last-wins behavior when a vault contains duplicate entry ids.
        deduped = list({row[0]: row for row in prepared}.values())

        conn = sqlite3.connect(str(target))
        try:
            conn.execute("PRAGMA journal_mode = WAL")
            conn.execute("PRAGMA synchronous = NORMAL")
            conn.execute("PRAGMA temp_store = MEMORY")
            for stmt in _SCHEMA_SQL:
                conn.execute(stmt)
            with conn:
                conn.executemany(
                    """
                    INSERT OR REPLACE INTO vault_chunk (
                        chunk_id, entry_id, path, title, heading, type, domain,
                        status, confidence, scope, supersedes, source_date, board_dir,
                        body, tokens, vector, vector_dim
                    ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
                    """,
                    deduped,
                )
            conn.execute("PRAGMA wal_checkpoint(TRUNCATE)")
        finally:
            conn.close()

        build_seconds = round(time.perf_counter() - started, 3)
        return cls(
            target,
            terms=term_list,
            embedder=embedder,
            build_seconds=build_seconds,
            row_count=len(deduped),
            vector_dim=dim or 0,
        )

    @classmethod
    def from_chunks(
        cls,
        db_path: Path,
        chunks: Sequence[Any],
        vectors: Any,
        *,
        terms: Iterable[str] = (),
        embedder: Any | None = None,
    ) -> SqliteNumpyVaultIndex:
        """Build directly from `(chunks, vectors)` (`corpus.Chunk` objects or row dicts)."""
        if len(chunks) != len(vectors):
            raise ValueError(f"chunks ({len(chunks)}) 与 vectors ({len(vectors)}) 长度不一致")
        rows: list[dict[str, Any]] = []
        for idx, chunk in enumerate(chunks):
            vec = vectors[idx]
            if isinstance(chunk, dict):
                rows.append({**chunk, "vector": vec})
            else:
                meta = getattr(chunk, "meta", {}) or {}
                rows.append(
                    {
                        "chunk_id": chunk.chunk_id,
                        "entry_id": chunk.entry_id,
                        "path": chunk.path,
                        "title": chunk.title,
                        "heading": chunk.heading,
                        "type": meta.get("type", ""),
                        "domain": list(meta.get("domain", [])),
                        "status": meta.get("status", ""),
                        "confidence": meta.get("confidence"),
                        "scope": meta.get("scope", "personal"),
                        "supersedes": meta.get("supersedes", ""),
                        "source_date": meta.get("source_date", ""),
                        "board_dir": meta.get("board_dir") or chunk.path.split("/", 1)[0],
                        "body": chunk.body,
                        "text": chunk.text,
                        "vector": vec,
                    }
                )
        return cls.build(db_path, rows, terms=terms, embedder=embedder)

    @classmethod
    def from_lancedb(
        cls,
        vault: Path,
        db_path: Path,
        *,
        root: Path | None = None,
        embedder: Any | None = None,
    ) -> SqliteNumpyVaultIndex:
        """Materialize a standalone SQLite+numpy eval index from the existing `Index` table."""
        index = Index(vault, root)
        manifest = index.manifest()
        if manifest is None:
            raise IndexMissingError("检索索引还没建", hint="运行 kg index rebuild")
        terms = manifest.get("terms", [])
        table = index.table()
        arrow_tbl = table.to_arrow()
        avail = set(arrow_tbl.schema.names)
        want_cols = [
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
            "tokens",
        ]
        meta_cols = [c for c in want_cols if c in avail]
        meta_rows = arrow_tbl.select(meta_cols).to_pylist()
        vectors = _extract_arrow_vectors(arrow_tbl.column("vector"))
        return cls.from_chunks(
            db_path,
            meta_rows,
            vectors,
            terms=terms,
            embedder=embedder,
        )

    # ── vector cache & pre-filtering ────────────────────────────────────

    def _ensure_vectors_loaded(self) -> None:
        if self._norm_matrix is not None:
            return
        conn = self._connect()
        rows = conn.execute(
            "SELECT rowid, chunk_id, entry_id, vector, vector_dim "
            "FROM vault_chunk ORDER BY rowid ASC"
        ).fetchall()
        if not rows:
            self._rowids = np.empty(0, dtype=np.int64)
            self._chunk_ids = []
            self._entry_ids = []
            self._norm_matrix = np.empty((0, 0), dtype=np.float32)
            self._vector_dim = 0
            return
        dim = int(rows[0]["vector_dim"])
        n = len(rows)
        rowids = np.empty(n, dtype=np.int64)
        matrix = np.empty((n, dim), dtype=np.float32)
        chunk_ids: list[str] = []
        entry_ids: list[str] = []
        for i, row in enumerate(rows):
            rowids[i] = int(row["rowid"])
            chunk_ids.append(str(row["chunk_id"]))
            entry_ids.append(str(row["entry_id"]))
            matrix[i] = np.frombuffer(row["vector"], dtype="<f4", count=dim)
        norms = np.linalg.norm(matrix, axis=1, keepdims=True)
        safe_norms = np.where(norms > 0, norms, 1.0)
        self._norm_matrix = (matrix / safe_norms).astype(np.float32, copy=False)
        self._rowids = rowids
        self._chunk_ids = chunk_ids
        self._entry_ids = entry_ids
        self._row_count = n
        self._vector_dim = dim

    @staticmethod
    def _build_where_sql(
        filters: Mapping[str, Any] | None,
        *,
        include_inactive: bool = False,
        scope: str | None = None,
        board_dir: str | Sequence[str] | None = None,
        entry_type: str | Sequence[str] | None = None,
    ) -> tuple[str, list[Any]]:
        merged: dict[str, Any] = dict(filters or {})
        if scope is not None:
            merged["scope"] = scope
        if board_dir is not None:
            merged["board_dir"] = board_dir
        if entry_type is not None:
            merged["type"] = entry_type

        clauses: list[str] = []
        params: list[Any] = []

        statuses = _str_values(
            merged.get("status"), split_comma=True, lower=True, keep_empty=True
        )
        if statuses is not None:
            placeholders = ", ".join("?" for _ in statuses)
            clauses.append(f"lower(c.status) IN ({placeholders})")
            params.extend(statuses)
        elif not include_inactive:
            placeholders = ", ".join("?" for _ in INACTIVE_STATUSES)
            clauses.append(f"lower(c.status) NOT IN ({placeholders})")
            params.extend(INACTIVE_STATUSES)

        raw_scope = merged.get("scope")
        if isinstance(raw_scope, str) and raw_scope.strip():
            clauses.append("lower(c.scope) = ?")
            params.append(raw_scope.strip().lower())

        dirs = _str_values(
            merged.get("board_dir") if merged.get("board_dir") is not None else merged.get("dirs"),
            split_comma=True,
        )
        if dirs is not None:
            placeholders = ", ".join("?" for _ in dirs)
            clauses.append(f"c.board_dir IN ({placeholders})")
            params.extend(dirs)

        types = _str_values(merged.get("type"), split_comma=True, lower=True)
        if types is not None:
            placeholders = ", ".join("?" for _ in types)
            clauses.append(f"lower(c.type) IN ({placeholders})")
            params.extend(types)

        raw_conf = merged.get("min_confidence")
        if raw_conf is not None and raw_conf != "":
            if isinstance(raw_conf, bool):
                raise ValueError(f"min_confidence 必须是数字：{raw_conf!r}")
            conf = float(raw_conf)
            if not math.isfinite(conf):
                raise ValueError(f"min_confidence 必须是有限数字：{raw_conf!r}")
            clauses.append("c.confidence >= ?")
            params.append(conf)

        domains = _str_values(merged.get("domain"), split_comma=True, lower=True)
        if domains is not None:
            placeholders = ", ".join("?" for _ in domains)
            clauses.append(
                "EXISTS (SELECT 1 FROM json_each(c.domain) "
                f"WHERE lower(json_each.value) IN ({placeholders}))"
            )
            params.extend(domains)

        return " AND ".join(clauses), params

    def _lexical_list(
        self, query: str, pool: int, where_sql: str, params: list[Any]
    ) -> list[tuple[str, str, float]]:
        fts_query = _build_fts_query(tokenize(query))
        if not fts_query:
            return []
        conn = self._connect()
        where_clause = f"vault_chunk_fts MATCH ? AND {where_sql}" if where_sql else (
            "vault_chunk_fts MATCH ?"
        )
        sql = (
            "SELECT c.chunk_id, c.entry_id, bm25(vault_chunk_fts) AS rank "
            "FROM vault_chunk_fts "
            "JOIN vault_chunk c ON vault_chunk_fts.rowid = c.rowid "
            f"WHERE {where_clause} "
            "ORDER BY rank ASC, c.chunk_id ASC "
            "LIMIT ?"
        )
        rows = conn.execute(sql, [fts_query, *params, pool]).fetchall()
        return [(str(r["chunk_id"]), str(r["entry_id"]), float(-r["rank"])) for r in rows]

    def _vector_list(
        self, query_vector: np.ndarray, pool: int, where_sql: str, params: list[Any]
    ) -> list[tuple[str, str, float]]:
        self._ensure_vectors_loaded()
        assert self._norm_matrix is not None and self._rowids is not None
        if self._norm_matrix.shape[0] == 0:
            return []

        q_vec = np.asarray(query_vector, dtype=np.float32).reshape(-1)
        if q_vec.shape[0] != self._norm_matrix.shape[1]:
            raise ValueError(
                f"查询向量维度 ({q_vec.shape[0]}) 与索引维度 ({self._norm_matrix.shape[1]}) 不一致"
            )
        q_norm = float(np.linalg.norm(q_vec))
        if q_norm > 0:
            q_vec = q_vec / q_norm

        conn = self._connect()
        if where_sql:
            sql = f"SELECT c.rowid FROM vault_chunk c WHERE {where_sql} ORDER BY c.rowid ASC"
            matched = conn.execute(sql, params).fetchall()
            if not matched:
                return []
            matched_rowids = np.fromiter((int(r[0]) for r in matched), dtype=np.int64,
                                         count=len(matched))
            positions = np.searchsorted(self._rowids, matched_rowids)
            if len(positions) == len(self._rowids):
                scores = self._norm_matrix @ q_vec
            else:
                scores = self._norm_matrix[positions] @ q_vec
        else:
            positions = np.arange(len(self._rowids), dtype=np.int64)
            scores = self._norm_matrix @ q_vec

        k = min(pool, len(scores))
        if k <= 0:
            return []
        if len(scores) > k:
            top_local = np.argpartition(-scores, k - 1)[:k]
        else:
            top_local = np.arange(len(scores), dtype=np.int64)
        ordered_local = sorted(
            (int(i) for i in top_local),
            key=lambda i: (-float(scores[i]), self._chunk_ids[int(positions[i])]),
        )
        return [
            (
                self._chunk_ids[int(positions[i])],
                self._entry_ids[int(positions[i])],
                float(scores[i]),
            )
            for i in ordered_local
        ]

    @staticmethod
    def _collapse(
        scored: Sequence[tuple[str, str, float]]
    ) -> tuple[list[str], dict[str, str]]:
        order: list[str] = []
        best: dict[str, str] = {}
        for chunk_id, entry_id, _score in scored:
            if entry_id not in best:
                best[entry_id] = chunk_id
                order.append(entry_id)
        return order, best

    def search(
        self,
        query: str,
        *,
        query_vector: np.ndarray | Sequence[float] | None = None,
        embedder: Any | None = None,
        top_k: int = 10,
        mode: str = "hybrid",
        filters: Mapping[str, Any] | None = None,
        include_inactive: bool = False,
        scope: str | None = None,
        board_dir: str | Sequence[str] | None = None,
        entry_type: str | Sequence[str] | None = None,
        pool: int = POOL,
    ) -> list[VaultSearchHit]:
        """Execute pre-filtered lexical, vector, or RRF hybrid search."""
        if mode not in _MODES:
            raise ValueError(f"mode must be one of {_MODES}")
        if top_k <= 0:
            return []

        where_sql, params = self._build_where_sql(
            filters,
            include_inactive=include_inactive,
            scope=scope,
            board_dir=board_dir,
            entry_type=entry_type,
        )
        effective_pool = max(pool, top_k)
        lists: dict[str, list[str]] = {}
        best: dict[str, str] = {}
        sims: dict[str, float] = {}

        legs = ("bm25", "vector") if mode == "hybrid" else (mode,)
        for leg in legs:
            if leg == "bm25":
                scored = self._lexical_list(query, effective_pool, where_sql, params)
            else:
                qvec = query_vector
                if qvec is None:
                    active_embedder = embedder or self.embedder
                    if active_embedder is None:
                        raise ValueError("vector/hybrid 检索需要提供 query_vector 或 embedder")
                    qvec = active_embedder.query(query)
                scored = self._vector_list(
                    np.asarray(qvec, dtype=np.float32), effective_pool, where_sql, params
                )
                for cid, _eid, sim in scored:
                    sims.setdefault(cid, sim)
            order, top_chunks = self._collapse(scored)
            lists[leg] = order
            for eid, cid in top_chunks.items():
                best.setdefault(eid, cid)

        fused = (
            _rrf(lists, k=RRF_K)
            if len(lists) > 1
            else [(eid, 1.0 / (RRF_K + i + 1)) for i, eid in enumerate(next(iter(lists.values())))]
        )
        top_fused = fused[:top_k]
        if not top_fused:
            return []

        want_chunks = [best[eid] for eid, _ in top_fused]
        placeholders = ", ".join("?" for _ in want_chunks)
        conn = self._connect()
        meta_rows = conn.execute(
            f"SELECT chunk_id, entry_id, path, title, heading, type, domain, status, "
            f"confidence, scope, source_date, board_dir, body "
            f"FROM vault_chunk WHERE chunk_id IN ({placeholders})",
            want_chunks,
        ).fetchall()
        by_chunk = {str(r["chunk_id"]): r for r in meta_rows}

        hits: list[VaultSearchHit] = []
        for eid, fused_score in top_fused:
            cid = best[eid]
            row = by_chunk.get(cid)
            if row is None:
                continue
            raw_conf = float(row["confidence"])
            hits.append(
                VaultSearchHit(
                    entry_id=eid,
                    chunk_id=cid,
                    title=str(row["title"]),
                    path=str(row["path"]),
                    heading=str(row["heading"]),
                    type=str(row["type"]),
                    domain=_normalize_domain(row["domain"]),
                    status=str(row["status"]),
                    confidence=raw_conf if raw_conf >= 0.0 else None,
                    scope=str(row["scope"]),
                    source_date=str(row["source_date"]),
                    board_dir=str(row["board_dir"]),
                    snippet=str(row["body"])[:240],
                    score=float(fused_score),
                    ranks={n: lst.index(eid) + 1 for n, lst in lists.items() if eid in lst},
                    similarity=round(sims[cid], 4) if cid in sims else None,
                )
            )
        return hits


# ── Backend comparison benchmark ────────────────────────────────────────


class _CachingEmbedder:
    """Caches per-query embeddings so both backends receive identical vectors cleanly."""

    def __init__(self, inner: Any) -> None:
        self._inner = inner
        self.name: str = getattr(inner, "name", "unknown")
        self._vectors: dict[str, np.ndarray] = {}
        self._errors: dict[str, Exception] = {}
        self.embed_ms: dict[str, float] = {}

    def warmup(self, text: str = "预热") -> None:
        try:
            self._inner.query(text)
        except Exception:
            # Leave actual errors to surface during case scoring.
            return

    def precompute(self, queries: Iterable[str]) -> None:
        for q in queries:
            if q in self._vectors or q in self._errors:
                continue
            t0 = time.perf_counter()
            try:
                vec = self._inner.query(q)
            except Exception as exc:  # noqa: BLE001
                self._errors[q] = exc
            else:
                self._vectors[q] = np.asarray(vec, dtype=np.float32)
                self.embed_ms[q] = round((time.perf_counter() - t0) * 1000, 1)

    def query(self, text: str) -> np.ndarray:
        if text in self._errors:
            raise self._errors[text]
        if text in self._vectors:
            return self._vectors[text]
        t0 = time.perf_counter()
        try:
            vec = self._inner.query(text)
        except Exception as exc:  # noqa: BLE001
            self._errors[text] = exc
            raise
        arr = np.asarray(vec, dtype=np.float32)
        self._vectors[text] = arr
        self.embed_ms[text] = round((time.perf_counter() - t0) * 1000, 1)
        return arr


@dataclass
class BackendMetrics:
    backend: str
    cases: int
    hit1: float
    recall5: float
    recall10: float
    mrr10: float
    errors: int
    seconds: float
    cold_ms: float | None
    p50_ms: float | None
    p95_ms: float | None
    e2e_p50_ms: float | None
    e2e_p95_ms: float | None
    disk_bytes: int
    disk_mb: float
    build_seconds: float | None = None
    rss_before_mb: float | None = None
    rss_after_mb: float | None = None
    rss_delta_mb: float | None = None
    misses: list[dict[str, Any]] = field(default_factory=list)
    per_case: list[dict[str, Any]] = field(default_factory=list)


@dataclass
class BackendVerdict:
    recall5_delta: float
    recall10_delta: float
    hit1_delta: float
    mrr10_delta: float
    disk_ratio: float | None
    disk_savings_ratio: float | None
    disk_savings_bytes: int
    migrate_recommended: bool
    rationale: str


@dataclass
class BackendComparisonReport:
    generated_at: str
    model: str
    chunk_count: int
    vector_dim: int
    cases: int
    top_k: int
    embed_p50_ms: float | None
    embed_p95_ms: float | None
    lancedb: BackendMetrics
    sqlite_numpy: BackendMetrics
    verdict: BackendVerdict
    sqlite_path: str | None = None

    def to_dict(self) -> dict[str, Any]:
        return asdict(self)


def _e2e_percentiles(
    per_case: Sequence[Mapping[str, Any]],
    labelled: Sequence[Case],
    embed_ms: Mapping[str, float],
) -> tuple[float | None, float | None]:
    vals = [
        round(float(item["ms"]) + float(embed_ms.get(labelled[int(item["i"])].q, 0.0)), 1)
        for item in per_case
        if item.get("rank") != -1
    ]
    return _percentile(vals, 0.5), _percentile(vals, 0.95)


def _rss_delta(before: float | None, after: float | None) -> float | None:
    if before is None or after is None:
        return None
    return round(after - before, 2)


def _build_verdict(lance: BackendMetrics, sqlite: BackendMetrics) -> BackendVerdict:
    recall5_delta = round(sqlite.recall5 - lance.recall5, 6)
    recall10_delta = round(sqlite.recall10 - lance.recall10, 6)
    hit1_delta = round(sqlite.hit1 - lance.hit1, 6)
    mrr10_delta = round(sqlite.mrr10 - lance.mrr10, 6)
    disk_ratio = round(sqlite.disk_bytes / lance.disk_bytes, 4) if lance.disk_bytes > 0 else None
    disk_savings_ratio = (
        round(1.0 - (sqlite.disk_bytes / lance.disk_bytes), 4) if lance.disk_bytes > 0 else None
    )
    disk_savings_bytes = lance.disk_bytes - sqlite.disk_bytes
    migrate_recommended = bool(
        sqlite.errors == 0
        and sqlite.recall5 >= lance.recall5 - _RECALL5_TOLERANCE
        and sqlite.disk_bytes < lance.disk_bytes
    )

    if migrate_recommended:
        savings_pct = (disk_savings_ratio or 0.0) * 100.0
        rationale = (
            f"建议迁移至 SQLite FTS5 + numpy：recall@5 差值 {recall5_delta:+.3f}"
            f"（不低于 -{_RECALL5_TOLERANCE:.2f} 阈值），查询 0 报错，"
            f"磁盘占用从 {lance.disk_mb:.2f} MB 降至 {sqlite.disk_mb:.2f} MB"
            f"（节省 {savings_pct:.1f}%），后端 p50 延迟 "
            f"{sqlite.p50_ms} ms vs {lance.p50_ms} ms。"
        )
    else:
        reasons: list[str] = []
        if sqlite.errors > 0:
            reasons.append(f"SQLite 后端出现 {sqlite.errors} 次报错")
        if sqlite.recall5 < lance.recall5 - _RECALL5_TOLERANCE:
            reasons.append(
                f"recall@5 差值 {recall5_delta:+.3f} 低于 -{_RECALL5_TOLERANCE:.2f} 容忍阈值"
            )
        if sqlite.disk_bytes >= lance.disk_bytes:
            reasons.append(
                f"磁盘占用未缩减（SQLite {sqlite.disk_mb:.2f} MB "
                f"vs LanceDB {lance.disk_mb:.2f} MB）"
            )
        rationale = f"暂不建议迁移：{'；'.join(reasons)}。"

    return BackendVerdict(
        recall5_delta=recall5_delta,
        recall10_delta=recall10_delta,
        hit1_delta=hit1_delta,
        mrr10_delta=mrr10_delta,
        disk_ratio=disk_ratio,
        disk_savings_ratio=disk_savings_ratio,
        disk_savings_bytes=disk_savings_bytes,
        migrate_recommended=migrate_recommended,
        rationale=rationale,
    )


def _to_backend_metrics(
    *,
    backend: str,
    scored: Any,
    labelled: Sequence[Case],
    embed_ms: Mapping[str, float],
    cold_ms: float | None,
    disk_bytes: int,
    build_seconds: float | None,
    rss_before_mb: float | None,
    rss_after_mb: float | None,
) -> BackendMetrics:
    e2e_p50, e2e_p95 = _e2e_percentiles(scored.per_case, labelled, embed_ms)
    return BackendMetrics(
        backend=backend,
        cases=scored.cases,
        hit1=round(scored.hit1, 6),
        recall5=round(scored.recall5, 6),
        recall10=round(scored.recall10, 6),
        mrr10=round(scored.mrr10, 6),
        errors=scored.errors,
        seconds=scored.seconds,
        cold_ms=cold_ms,
        p50_ms=scored.p50_ms,
        p95_ms=scored.p95_ms,
        e2e_p50_ms=e2e_p50,
        e2e_p95_ms=e2e_p95,
        disk_bytes=disk_bytes,
        disk_mb=_bytes_to_mb(disk_bytes),
        build_seconds=build_seconds,
        rss_before_mb=rss_before_mb,
        rss_after_mb=rss_after_mb,
        rss_delta_mb=_rss_delta(rss_before_mb, rss_after_mb),
        misses=scored.misses,
        per_case=scored.per_case,
    )


def compare_vault_backends(
    vault: Path,
    *,
    cases: list[Case],
    out_dir: Path | None = None,
    embedder: Any | None = None,
    top_k: int = 10,
    root: Path | None = None,
) -> BackendComparisonReport:
    """Benchmark LanceDB vs SQLite FTS5 + numpy on identical chunks, vectors, and cases."""
    index = Index(vault, root)
    manifest = index.manifest()
    if manifest is None:
        raise IndexMissingError("检索索引还没建", hint="运行 kg index rebuild")
    model_name = str(manifest["model"])
    terms = list(manifest.get("terms", []))

    actual_embedder = embedder or Embedder(model_name)
    cached_embedder = _CachingEmbedder(actual_embedder)

    labelled = [c for c in cases if c.expected]
    probe_query = labelled[0].q if labelled else "预热"
    cached_embedder.warmup()
    cached_embedder.precompute([probe_query, *(c.q for c in labelled)])
    embed_times = [
        cached_embedder.embed_ms[c.q] for c in labelled if c.q in cached_embedder.embed_ms
    ]
    embed_p50_ms = _percentile(embed_times, 0.5)
    embed_p95_ms = _percentile(embed_times, 0.95)

    # 1. Measure primary production SQLite backend
    lancedb_bytes = _sqlite_total_bytes(index.sqlite_path)
    gc.collect()
    lance_rss_before = read_process_rss_mb()
    searcher = Searcher(
        vault,
        mode="hybrid",
        rerank=False,
        root=root,
        embedder=cast("Embedder", cached_embedder),
        strict_fresh=False,
    )
    lance_cold_ms: float | None = None
    t0 = time.perf_counter()
    try:
        searcher.search(probe_query, top_k=top_k)
    except Exception:  # noqa: BLE001
        lance_cold_ms = None
    else:
        lance_cold_ms = round((time.perf_counter() - t0) * 1000, 1)

    lance_score = score(
        "lancedb",
        lambda q, k: [h.entry_id for h in searcher.search(q, top_k=k).hits],
        cases,
        k=top_k,
    )
    lance_rss_after = read_process_rss_mb()
    lancedb_metrics = _to_backend_metrics(
        backend="lancedb",
        scored=lance_score,
        labelled=labelled,
        embed_ms=cached_embedder.embed_ms,
        cold_ms=lance_cold_ms,
        disk_bytes=lancedb_bytes,
        build_seconds=None,
        rss_before_mb=lance_rss_before,
        rss_after_mb=lance_rss_after,
    )

    # 2. Materialize & measure SQLite FTS5 + numpy backend
    tmp_ctx: tempfile.TemporaryDirectory[str] | None = None
    if out_dir is not None:
        out_dir.mkdir(parents=True, exist_ok=True)
        sqlite_path = out_dir / "vault_eval.sqlite"
        kept_sqlite_path: str | None = str(sqlite_path)
    else:
        tmp_ctx = tempfile.TemporaryDirectory(prefix="kg-vault-eval-")
        sqlite_path = Path(tmp_ctx.name) / "vault_eval.sqlite"
        kept_sqlite_path = None

    try:
        built = SqliteNumpyVaultIndex.from_lancedb(vault, sqlite_path, root=root)
        build_seconds = built.build_seconds
        chunk_count = built.row_count
        vector_dim = built.vector_dim
        built.close()

        sqlite_bytes = _sqlite_total_bytes(sqlite_path)
        gc.collect()
        sqlite_rss_before = read_process_rss_mb()

        with SqliteNumpyVaultIndex(
            sqlite_path, terms=terms, embedder=cached_embedder
        ) as sqlite_idx:
            sqlite_cold_ms: float | None = None
            t0 = time.perf_counter()
            try:
                sqlite_idx.search(probe_query, top_k=top_k, mode="hybrid")
            except Exception:  # noqa: BLE001
                sqlite_cold_ms = None
            else:
                sqlite_cold_ms = round((time.perf_counter() - t0) * 1000, 1)

            sqlite_score = score(
                "sqlite_numpy",
                lambda q, k: [
                    h.entry_id for h in sqlite_idx.search(q, top_k=k, mode="hybrid")
                ],
                cases,
                k=top_k,
            )
            sqlite_rss_after = read_process_rss_mb()
    finally:
        if tmp_ctx is not None:
            tmp_ctx.cleanup()

    sqlite_metrics = _to_backend_metrics(
        backend="sqlite_numpy",
        scored=sqlite_score,
        labelled=labelled,
        embed_ms=cached_embedder.embed_ms,
        cold_ms=sqlite_cold_ms,
        disk_bytes=sqlite_bytes,
        build_seconds=build_seconds,
        rss_before_mb=sqlite_rss_before,
        rss_after_mb=sqlite_rss_after,
    )

    verdict = _build_verdict(lancedb_metrics, sqlite_metrics)
    return BackendComparisonReport(
        generated_at=_now_iso(),
        model=model_name,
        chunk_count=chunk_count,
        vector_dim=vector_dim,
        cases=len(labelled),
        top_k=top_k,
        embed_p50_ms=embed_p50_ms,
        embed_p95_ms=embed_p95_ms,
        lancedb=lancedb_metrics,
        sqlite_numpy=sqlite_metrics,
        verdict=verdict,
        sqlite_path=kept_sqlite_path,
    )


# ── Real MCP stdio subprocess RSS probe ─────────────────────────────────


@dataclass
class McpRssStage:
    stage: str
    rss_mb: float
    latency_ms: float
    ok: bool = True
    tool_error: str | None = None


@dataclass
class McpRssReport:
    generated_at: str
    pid: int
    profile: str
    query: str | None
    handshake_ms: float
    stages: dict[str, McpRssStage]
    peak_rss_mb: float
    proxy_threshold_mb: float
    proxy_recommended: bool
    rationale: str

    def to_dict(self) -> dict[str, Any]:
        return asdict(self)


class _StdioJsonRpcClient:
    """Minimal newline-delimited JSON-RPC 2.0 client over raw binary pipes with timeout."""

    def __init__(self, proc: subprocess.Popen[bytes], stderr_file: Any) -> None:
        self.proc = proc
        self.stderr_file = stderr_file
        self._buf = bytearray()

    def _stderr_tail(self) -> str:
        try:
            self.stderr_file.flush()
            self.stderr_file.seek(0)
            raw = self.stderr_file.read()
            if isinstance(raw, bytes):
                return raw.decode("utf-8", errors="replace").strip()[-500:]
            return str(raw).strip()[-500:]
        except OSError:
            return ""

    def _readline(self, deadline: float) -> bytes | None:
        assert self.proc.stdout is not None
        fd = self.proc.stdout.fileno()
        while True:
            nl = self._buf.find(b"\n")
            if nl != -1:
                line = bytes(self._buf[:nl])
                del self._buf[: nl + 1]
                return line
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise TimeoutError(
                    f"等待 MCP 子进程响应超时（stderr={self._stderr_tail()!r}）"
                )
            ready, _, _ = select.select([fd], [], [], remaining)
            if not ready:
                continue
            chunk = os.read(fd, 4096)
            if not chunk:
                if self._buf:
                    line = bytes(self._buf)
                    self._buf.clear()
                    return line
                return None
            self._buf.extend(chunk)

    def send(
        self, msg: Mapping[str, Any], *, timeout: float = 60.0
    ) -> dict[str, Any] | None:
        assert self.proc.stdin is not None
        payload = (json.dumps(msg, ensure_ascii=False) + "\n").encode("utf-8")
        self.proc.stdin.write(payload)
        self.proc.stdin.flush()
        if "id" not in msg:
            return None
        deadline = time.monotonic() + timeout
        want_id = msg["id"]
        while True:
            raw_line = self._readline(deadline)
            if raw_line is None:
                code = self.proc.poll()
                raise RuntimeError(
                    f"MCP 子进程在响应 {msg.get('method')} 前退出"
                    f"（exit={code}, stderr={self._stderr_tail()!r}）"
                )
            text = raw_line.decode("utf-8", errors="replace").strip()
            if not text:
                continue
            reply = json.loads(text)
            if isinstance(reply, dict) and reply.get("id") == want_id:
                return reply


def _extract_tool_error(reply: Mapping[str, Any]) -> tuple[bool, str | None]:
    if "error" in reply:
        err = reply["error"]
        msg = err.get("message") if isinstance(err, dict) else str(err)
        return False, str(msg)[:200]
    result = reply.get("result")
    if isinstance(result, dict):
        if result.get("isError"):
            content = result.get("content") or []
            snippet = content[0].get("text", "") if content and isinstance(content[0], dict) else ""
            return False, str(snippet)[:200] or "tool returned isError=true"
        content = result.get("content") or []
        if content and isinstance(content[0], dict):
            text = content[0].get("text", "")
            if isinstance(text, str) and text.strip().startswith("{"):
                try:
                    parsed = json.loads(text)
                except ValueError:
                    parsed = None
                if isinstance(parsed, dict) and isinstance(parsed.get("error"), dict):
                    err_obj = parsed["error"]
                    code = err_obj.get("code", "error")
                    message = err_obj.get("message", "")
                    return True, f"[{code}] {message}"[:200]
    return True, None


def _require_rss_mb(pid: int, stage: str) -> float:
    rss = read_process_rss_mb(pid)
    if rss is None or rss <= 0:
        raise RuntimeError(f"无法读取 MCP 子进程（pid={pid}）在阶段 {stage} 的 RSS")
    return rss


def _terminate_child(proc: subprocess.Popen[bytes]) -> None:
    if proc.stdin is not None:
        with contextlib.suppress(OSError):
            proc.stdin.close()
    if proc.poll() is None:
        try:
            proc.wait(timeout=2)
        except subprocess.TimeoutExpired:
            proc.terminate()
            try:
                proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait(timeout=5)
    if proc.stdout is not None:
        with contextlib.suppress(OSError):
            proc.stdout.close()


def measure_mcp_rss(
    vault: Path,
    db: Path,
    *,
    query: str | None = None,
    memory_db: Path | None = None,
    python_executable: str | None = None,
    env_extra: dict[str, str] | None = None,
    timeout: float = 60.0,
) -> McpRssReport:
    """Spawn a real `kg mcp serve --profile readonly` stdio child and measure OS RSS per stage."""
    py = python_executable or sys.executable
    repo_root = str(Path(__file__).resolve().parents[2])
    env = dict(os.environ)
    if env_extra:
        env.update(env_extra)
    existing_pp = env.get("PYTHONPATH", "")
    pp_parts = [p for p in existing_pp.split(os.pathsep) if p]
    if repo_root not in pp_parts:
        env["PYTHONPATH"] = os.pathsep.join([repo_root, *pp_parts])

    cmd = [
        py,
        "-m",
        "kg.interfaces.cli.commands.mcp",
        "serve",
        "--profile",
        "readonly",
        "--vault",
        str(vault),
        "--db",
        str(db),
    ]
    if memory_db is not None:
        cmd.extend(["--memory-db", str(memory_db)])

    clean_query = query.strip() if query and query.strip() else None
    stages: dict[str, McpRssStage] = {}

    with tempfile.TemporaryFile() as stderr_file:
        t_spawn = time.perf_counter()
        proc = subprocess.Popen(
            cmd,
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=stderr_file,
            cwd=repo_root,
            env=env,
        )
        try:
            client = _StdioJsonRpcClient(proc, stderr_file)

            # Stage 1: MCP initialize + tools/list
            init_reply = client.send(
                {
                    "jsonrpc": "2.0",
                    "id": 1,
                    "method": "initialize",
                    "params": {
                        "protocolVersion": "2025-06-18",
                        "capabilities": {},
                        "clientInfo": {"name": "kg-eval-mcp-rss", "version": "0.1.0"},
                    },
                },
                timeout=timeout,
            )
            if not init_reply or "error" in init_reply:
                raise RuntimeError(f"MCP initialize 失败：{init_reply}")
            client.send({"jsonrpc": "2.0", "method": "notifications/initialized"})
            list_reply = client.send(
                {"jsonrpc": "2.0", "id": 2, "method": "tools/list"},
                timeout=timeout,
            )
            if not list_reply or "error" in list_reply:
                raise RuntimeError(f"MCP tools/list 失败：{list_reply}")
            handshake_ms = round((time.perf_counter() - t_spawn) * 1000, 1)
            stages["after_initialize"] = McpRssStage(
                stage="after_initialize",
                rss_mb=_require_rss_mb(proc.pid, "after_initialize"),
                latency_ms=handshake_ms,
                ok=True,
            )

            def _probe_tool(
                rpc_id: int, stage_name: str, tool_name: str, arguments: Mapping[str, Any]
            ) -> None:
                t0 = time.perf_counter()
                reply = client.send(
                    {
                        "jsonrpc": "2.0",
                        "id": rpc_id,
                        "method": "tools/call",
                        "params": {"name": tool_name, "arguments": dict(arguments)},
                    },
                    timeout=timeout,
                )
                assert reply is not None
                latency_ms = round((time.perf_counter() - t0) * 1000, 1)
                ok, err = _extract_tool_error(reply)
                stages[stage_name] = McpRssStage(
                    stage=stage_name,
                    rss_mb=_require_rss_mb(proc.pid, stage_name),
                    latency_ms=latency_ms,
                    ok=ok,
                    tool_error=err,
                )

            # Stage 2 & 3: zero-model-load tools
            _probe_tool(3, "after_plane_health", "plane_health", {})
            _probe_tool(
                4, "after_memory_recall", "memory_recall", {"query": "preference", "limit": 5}
            )

            # Stage 4 (optional): search_knowledge
            if clean_query is not None:
                _probe_tool(
                    5,
                    "after_search_knowledge",
                    "search_knowledge",
                    {"query": clean_query, "limit": 5},
                )

            pid = proc.pid
        finally:
            _terminate_child(proc)

    peak_rss_mb = round(max(stage.rss_mb for stage in stages.values()), 2)
    proxy_recommended = peak_rss_mb >= PROXY_RSS_THRESHOLD_MB
    if proxy_recommended:
        rationale = (
            f"峰值 RSS 为 {peak_rss_mb:.1f} MB（>= {PROXY_RSS_THRESHOLD_MB:.0f} MB 阈值，"
            f"冷启动握手 {handshake_ms:.1f} ms），多会话并发拉起 stdio 进程内存压力较大，"
            "建议评估引入本地常驻薄代理共享进程。"
        )
    else:
        rationale = (
            f"峰值 RSS 为 {peak_rss_mb:.1f} MB（< {PROXY_RSS_THRESHOLD_MB:.0f} MB 阈值，"
            f"冷启动握手 {handshake_ms:.1f} ms），直连 stdio 子进程足够轻量，"
            "暂无需引入本地常驻代理进程。"
        )

    return McpRssReport(
        generated_at=_now_iso(),
        pid=pid,
        profile="readonly",
        query=clean_query,
        handshake_ms=handshake_ms,
        stages=stages,
        peak_rss_mb=peak_rss_mb,
        proxy_threshold_mb=PROXY_RSS_THRESHOLD_MB,
        proxy_recommended=proxy_recommended,
        rationale=rationale,
    )
