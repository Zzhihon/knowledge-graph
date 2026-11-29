"""Search over the local index: jieba BM25 and vector lists, fused by RRF, optionally reranked.

Chunks are ranked per list, each list is collapsed to entries (an entry ranks where its best
chunk ranks), the entry lists are fused with reciprocal rank fusion, and the top of the fused
list can be re-scored by a local cross-encoder on (query, best chunk).

Two kinds of document are searched: vault entries (table `chunks`) and artifact pages (table
`artifacts`, #6). `kinds` picks which; a filter `{"kind": "artifact"}` overrides it for one call.
Each list queries the chosen tables and merges them by score before collapsing, so a kind that is
not asked for never takes a place in the pool.

Failures raise `RetrievalError` subclasses; nothing here returns an empty list to hide one.
"""

from __future__ import annotations

import math
import os
import time
from dataclasses import dataclass, field
from datetime import datetime
from typing import TYPE_CHECKING, Any

import numpy as np

from kg.retrieval import corpus, sqlite_store
from kg.retrieval.errors import (
    EmbeddingError,
    IndexMissingError,
    IndexStaleError,
    RetrievalError,
)
from kg.retrieval.index import Index
from kg.retrieval.models import Embedder, Reranker
from kg.retrieval.text import add_terms, tokenize

if TYPE_CHECKING:
    from collections.abc import Mapping
    from pathlib import Path

MODES = ("bm25", "vector", "hybrid")
RRF_K = 60
POOL = 50  # chunks taken from each list before collapsing to entries
RERANK_POOL = 30  # fused entries re-scored by the cross-encoder
STALE_AFTER = 36 * 3600  # an unindexed change older than this means the nightly update is broken
KINDS = ("entry", "artifact")
# A vector list always returns its nearest neighbours, and BM25 matches common words like 做法,
# so neither alone says "this artifact is about the question". Measured on the real index
# (19 pages, bge-m3): pages found by a distinctive title word had cosine 0.47–0.61; unrelated
# questions (cooking, poetry, running) topped out at 0.45 with or without a word match.
ARTIFACT_WORD_SIM = float(os.environ.get("KG_ARTIFACT_WORD_SIM", "0.42"))  # with a BM25 match
ARTIFACT_MIN_SIM = float(os.environ.get("KG_ARTIFACT_MIN_SIM", "0.55"))  # vector alone
ARTIFACT_VECTOR_POOL = 400  # artifact pieces are few: score them all, so each hit has a cosine
# What a search returns when the caller does not say (KG_SEARCH_KINDS=entry,artifact to change).
DEFAULT_KINDS = tuple(k for k in os.environ.get("KG_SEARCH_KINDS", "entry").split(",")
                      if k in KINDS) or ("entry",)
INACTIVE_STATUSES = ("superseded", "outdated")
_V2_ENTRY_COLS = ("status", "confidence", "scope", "supersedes", "source_date", "board_dir")


@dataclass
class Hit:
    entry_id: str
    title: str
    path: str
    heading: str
    snippet: str
    type: str
    domain: list[str]
    score: float
    ranks: dict[str, int] = field(default_factory=dict)  # list name → 1-based rank
    kind: str = "entry"  # entry | artifact
    url: str | None = None  # artifact: its share link
    project: str | None = None
    sensitive: bool = False  # artifact: the page had hits; snippet and text are masked
    similarity: float | None = None  # cosine of the best chunk, when the vector list had it
    status: str = ""
    confidence: float | None = None
    scope: str = "personal"
    source_date: str = ""

    def to_dict(self) -> dict[str, Any]:
        extra: dict[str, Any] = {}
        if self.kind != "entry":
            extra = {"url": self.url, "local_file": self.path, "project": self.project,
                     "sensitive": self.sensitive}
        return {
            "id": self.entry_id,
            "title": self.title,
            "file_path": self.path,
            "heading": self.heading,
            "snippet": self.snippet,
            "type": self.type,
            "domain": ", ".join(self.domain),
            "score": round(self.score, 4),
            "ranks": self.ranks,
            "kind": self.kind,
            "status": self.status,
            "confidence": self.confidence,
            "scope": self.scope,
            "source_date": self.source_date,
            **extra,
        }


def _sql_quote(value: str) -> str:
    return "'" + value.replace("'", "''") + "'"


def _sql_in(values: tuple[str, ...]) -> str:
    return ", ".join(_sql_quote(v) for v in values)


@dataclass(frozen=True)
class _FilterSpec:
    domains: tuple[str, ...] | None = None
    types: tuple[str, ...] | None = None
    dirs: tuple[str, ...] | None = None
    scope: str | None = None
    statuses: tuple[str, ...] | None = None
    min_confidence: float | None = None
    include_inactive: bool = False


def _str_tuple(raw: Any, *, split_comma: bool = False, lower: bool = False,
               keep_empty: bool = False) -> tuple[str, ...] | None:
    if raw is None:
        return None
    items: list[str] = []
    if isinstance(raw, str):
        parts = raw.split(",") if split_comma else [raw]
        for part in parts:
            val = part.strip()
            if val:
                items.append(val.lower() if lower else val)
    elif isinstance(raw, (list, tuple, set)):
        for part in raw:
            if part is None:
                continue
            val = str(part).strip()
            if val or keep_empty:
                items.append(val.lower() if lower else val)
    return tuple(dict.fromkeys(items)) or None


def _parse_filters(filters: Mapping[str, Any] | None,
                   include_inactive: bool = False) -> _FilterSpec:
    if not filters:
        return _FilterSpec(include_inactive=include_inactive)
    domains = _str_tuple(filters.get("domain"), lower=True)
    types = _str_tuple(filters.get("type"), lower=True)
    dirs = _str_tuple(filters.get("dirs"), split_comma=True)
    raw_scope = filters.get("scope")
    scope = (
        raw_scope.strip().lower()
        if isinstance(raw_scope, str) and raw_scope.strip()
        else None
    )
    statuses = _str_tuple(filters.get("status"), split_comma=True, lower=True, keep_empty=True)
    raw_conf = filters.get("min_confidence")
    min_confidence: float | None = None
    if raw_conf is not None and raw_conf != "":
        if isinstance(raw_conf, bool):
            raise ValueError(f"min_confidence 必须是数字：{raw_conf!r}")
        val = float(raw_conf)
        if not math.isfinite(val):
            raise ValueError(f"min_confidence 必须是有限数字：{raw_conf!r}")
        min_confidence = val
    return _FilterSpec(
        domains=domains,
        types=types,
        dirs=dirs,
        scope=scope,
        statuses=statuses,
        min_confidence=min_confidence,
        include_inactive=include_inactive,
    )


def relevant(hit: Hit) -> bool:
    """A hit that is about the query, not just the nearest one (needs the vector list)."""
    sim = hit.similarity
    if sim is None:
        return False
    return sim >= (ARTIFACT_WORD_SIM if "bm25" in hit.ranks else ARTIFACT_MIN_SIM)


@dataclass
class Result:
    hits: list[Hit]
    warnings: list[str]
    timings: dict[str, float]


def _rrf(lists: dict[str, list[str]], k: int = RRF_K) -> list[tuple[str, float]]:
    scores: dict[str, float] = {}
    for ranked in lists.values():
        for i, key in enumerate(ranked):
            scores[key] = scores.get(key, 0.0) + 1.0 / (k + i + 1)
    return sorted(scores.items(), key=lambda kv: -kv[1])


class Searcher:
    """Opens the index once; call `search()` many times. Thread-safe for reads."""

    def __init__(
        self,
        vault: Path,
        *,
        mode: str = "hybrid",
        rerank: bool = False,
        bm25: str = "lance",
        root: Path | None = None,
        embedder: Embedder | None = None,
        reranker: Reranker | None = None,
        strict_fresh: bool = True,
        kinds: tuple[str, ...] | None = None,
    ) -> None:
        if mode not in MODES:
            raise ValueError(f"mode must be one of {MODES}")
        self.vault = vault
        self.mode = mode
        self.rerank = rerank
        self.bm25_backend = bm25
        self.index = Index(vault, root)
        self.strict_fresh = strict_fresh
        self.kinds = tuple(kinds or DEFAULT_KINDS)
        if not set(self.kinds) <= set(KINDS):
            raise ValueError(f"kinds must be among {KINDS}")
        manifest = self.index.manifest()
        if manifest is None:
            raise IndexMissingError("检索索引还没建", hint="运行 kg index rebuild")
        self.manifest = manifest
        self.embedder = embedder or Embedder(manifest["model"])
        if self.embedder.name != manifest["model"]:
            raise EmbeddingError(
                f"索引用 {manifest['model']} 建的，查询用的是 {self.embedder.name}",
                hint="换回同一个模型，或 kg index rebuild",
            )
        self.reranker = reranker or (Reranker() if rerank else None)
        self.backend = self.index.resolved_backend(manifest)
        self._known_domains: set[str] = set()
        self.rows: dict[str, dict[str, Any]] = {}
        self.table: Any = None
        self.art_table: Any = None
        self._table_cols: set[str] = set()
        self._entry_chunk_ids: list[str] = []
        self._entry_matrix: np.ndarray = np.empty((0, 0), dtype=np.float32)
        self._art_chunk_ids: list[str] = []
        self._art_matrix: np.ndarray = np.empty((0, 0), dtype=np.float32)

        if self.backend == "sqlite":
            if not self.index.sqlite_path.exists():
                raise IndexMissingError("检索索引表不存在", hint="运行 kg index rebuild")
            data, self._entry_chunk_ids, self._entry_matrix = sqlite_store.load_chunks_with_vectors(
                self.index.sqlite_path
            )
            if not data:
                raise IndexMissingError("检索索引表不存在", hint="运行 kg index rebuild")
            self._entry_chunk_count = len(data)
            self._table_cols = {
                "chunk_id", "entry_id", "path", "title", "heading", "type", "domain", "body",
                "tokens", *_V2_ENTRY_COLS,
            }
            for row in data:
                for dom in row.get("domain") or ():
                    if dom is not None:
                        self._known_domains.add(str(dom))
                self.rows[row["chunk_id"]] = row
            art_rows, self._art_chunk_ids, self._art_matrix = (
                sqlite_store.load_artifacts_with_vectors(self.index.sqlite_path)
            )
            for row in art_rows:
                self.rows[row["chunk_id"]] = row
            self._has_artifacts = bool(art_rows)
        else:
            self.table = self.index.table()
            self._table_cols = set(self.table.schema.names)
            base_cols = [
                "chunk_id", "entry_id", "path", "title", "heading", "type", "domain", "body",
                "tokens",
            ]
            cols = base_cols + [c for c in _V2_ENTRY_COLS if c in self._table_cols]
            data = self.table.to_arrow().select(cols).to_pylist()
            self._entry_chunk_count = len(data)
            for raw in data:
                row = dict(raw)
                row["kind"] = "entry"
                row["status"] = str(row["status"]) if row.get("status") is not None else ""
                raw_conf = row.get("confidence")
                row["confidence"] = float(raw_conf) if raw_conf is not None else -1.0
                row["scope"] = str(row.get("scope") or "personal")
                row["supersedes"] = (
                    str(row["supersedes"]) if row.get("supersedes") is not None else ""
                )
                row["source_date"] = (
                    str(row["source_date"]) if row.get("source_date") is not None else ""
                )
                row["board_dir"] = str(row.get("board_dir") or row["path"].split("/", 1)[0])
                for dom in row.get("domain") or ():
                    if dom is not None:
                        self._known_domains.add(str(dom))
                self.rows[row["chunk_id"]] = row
            self.art_table = self.index.artifact_table()
            if self.art_table is not None and not self.art_table.count_rows():
                self.art_table = None
            self._has_artifacts = self.art_table is not None
            if self.art_table is not None:
                acols = [
                    "chunk_id", "entry_id", "path", "title", "heading", "type", "body", "url",
                    "project", "sensitive",
                ]
                for r in self.art_table.to_arrow().select(acols).to_pylist():
                    self.rows[r["chunk_id"]] = r | {
                        "kind": "artifact",
                        "domain": [],
                        "status": "",
                        "confidence": -1.0,
                        "scope": "personal",
                        "supersedes": "",
                        "source_date": "",
                        "board_dir": "",
                    }
        add_terms(manifest.get("terms", []))
        self._bm25: Any = None
        if bm25 == "bm25s":
            import bm25s

            self._bm25_ids = [r["chunk_id"] for r in data]
            self._bm25 = bm25s.BM25()
            self._bm25.index([r["tokens"].split() for r in data], show_progress=False)

    # ── freshness ──────────────────────────────────────────────────────

    def freshness(self) -> list[str]:
        """Warnings for changes not yet indexed; raise if they have waited too long."""
        pend = self.index.pending()
        if not pend.count:
            return []
        now = time.time()
        oldest = min(
            ((self.vault / p).stat().st_mtime for p in pend.added + pend.modified),
            default=now,
        )
        msg = (
            f"索引落后：新增 {len(pend.added)}、修改 {len(pend.modified)}、"
            f"删除 {len(pend.deleted)} 个文件还没进索引"
        )
        if self.strict_fresh and now - oldest > STALE_AFTER:
            since = datetime.fromtimestamp(oldest).astimezone().isoformat(timespec="minutes")
            raise IndexStaleError(f"{msg}，最早一个改于 {since}", hint="运行 kg index update")
        return [msg + "（运行 kg index update）"]

    # ── lists ──────────────────────────────────────────────────────────

    def _tables(self, kinds: tuple[str, ...]) -> list[Any]:
        tables = [self.table] if "entry" in kinds else []
        if "artifact" in kinds and self.art_table is not None:
            tables.append(self.art_table)
        return tables

    def _entry_where(self, spec: _FilterSpec,
                     deleted: set[str] | None = None) -> tuple[str | None, bool, bool]:
        """Build a LanceDB pre-filter SQL predicate for `self.table`.

        Returns `(where_sql, impossible, unpushed)`:
        - `impossible`: True when no entry row can satisfy `spec` (skip querying `self.table`).
        - `unpushed`: True when a filter could not be pushed into SQL (e.g. a legacy v1 table
          without v2 columns) and must be filtered in Python before taking the top `n`.
        """
        clauses: list[str] = []
        unpushed = False

        if spec.statuses is not None:
            if "status" in self._table_cols:
                clauses.append(f"status IN ({_sql_in(spec.statuses)})")
            elif "" not in spec.statuses:
                return None, True, False
        elif not spec.include_inactive and "status" in self._table_cols:
            clauses.append(f"status NOT IN ({_sql_in(INACTIVE_STATUSES)})")

        if spec.scope is not None:
            if "scope" in self._table_cols:
                clauses.append(f"scope = {_sql_quote(spec.scope)}")
            elif spec.scope != "personal":
                return None, True, False

        if spec.types is not None:
            if "type" in self._table_cols:
                clauses.append(f"lower(type) IN ({_sql_in(spec.types)})")
            else:
                unpushed = True

        if spec.dirs is not None:
            if "board_dir" in self._table_cols:
                clauses.append(f"board_dir IN ({_sql_in(spec.dirs)})")
            else:
                unpushed = True

        if spec.min_confidence is not None:
            if "confidence" in self._table_cols:
                clauses.append(f"confidence >= {spec.min_confidence!r}")
            elif spec.min_confidence > -1.0:
                return None, True, False

        if spec.domains is not None:
            want = set(spec.domains)
            variants = tuple(sorted(d for d in self._known_domains if d.lower() in want))
            if not variants:
                return None, True, False
            if "domain" in self._table_cols:
                exprs = [f"array_has(domain, {_sql_quote(v)})" for v in variants]
                clauses.append("(" + " OR ".join(exprs) + ")" if len(exprs) > 1 else exprs[0])
            else:
                unpushed = True

        if deleted:
            if "path" in self._table_cols and len(deleted) <= 200:
                clauses.append(f"path NOT IN ({_sql_in(tuple(sorted(deleted)))})")
            else:
                unpushed = True

        return (" AND ".join(clauses) if clauses else None), False, unpushed

    @staticmethod
    def _artifact_allowed(spec: _FilterSpec) -> bool:
        if spec.domains is not None or spec.dirs is not None:
            return False
        if spec.min_confidence is not None and spec.min_confidence > -1.0:
            return False
        if spec.types is not None and "artifact" not in spec.types:
            return False
        if spec.scope is not None and spec.scope != "personal":
            return False
        return not (spec.statuses is not None and "" not in spec.statuses)

    def _row_ok(self, chunk_id: str, spec: _FilterSpec | None,
                deleted: set[str] | None = None) -> bool:
        row = self.rows.get(chunk_id)
        if row is None:
            return False
        if deleted and row["kind"] == "entry" and row["path"] in deleted:
            return False
        return True if spec is None else self._match_spec(row, spec)

    def _run_entry_query(
        self,
        builder: Any,
        score_col: str,
        n: int,
        spec: _FilterSpec | None,
        deleted: set[str] | None,
    ) -> list[dict[str, Any]]:
        where_sql, impossible, unpushed = (
            self._entry_where(spec or _FilterSpec(include_inactive=True), deleted)
            if (spec is not None or deleted)
            else (None, False, False)
        )
        if impossible:
            return []
        if where_sql:
            builder = builder.where(where_sql, prefilter=True)
        limit = max(n, self._entry_chunk_count) if unpushed else n
        res: list[dict[str, Any]] = builder.select(["chunk_id", score_col]).limit(limit).to_list()
        if unpushed:
            res = [r for r in res if self._row_ok(r["chunk_id"], spec, deleted)][:n]
        return res

    def _sqlite_entry_where(
        self,
        spec: _FilterSpec | None,
        deleted: set[str] | None = None,
    ) -> tuple[str | None, list[Any], bool]:
        """Build parameterized SQLite pre-filter clauses for `chunks`."""
        effective = spec or _FilterSpec(include_inactive=True)
        clauses: list[str] = []
        params: list[Any] = []

        if effective.statuses is not None:
            placeholders = ", ".join("?" for _ in effective.statuses)
            clauses.append(f"lower(c.status) IN ({placeholders})")
            params.extend(effective.statuses)
        elif not effective.include_inactive:
            placeholders = ", ".join("?" for _ in INACTIVE_STATUSES)
            clauses.append(f"lower(c.status) NOT IN ({placeholders})")
            params.extend(INACTIVE_STATUSES)

        if effective.scope is not None:
            clauses.append("lower(c.scope) = ?")
            params.append(effective.scope)

        if effective.types is not None:
            placeholders = ", ".join("?" for _ in effective.types)
            clauses.append(f"lower(c.type) IN ({placeholders})")
            params.extend(effective.types)

        if effective.dirs is not None:
            placeholders = ", ".join("?" for _ in effective.dirs)
            clauses.append(f"c.board_dir IN ({placeholders})")
            params.extend(effective.dirs)

        if effective.min_confidence is not None:
            clauses.append("c.confidence >= ?")
            params.append(effective.min_confidence)

        if effective.domains is not None:
            want = set(effective.domains)
            if not any(d.lower() in want for d in self._known_domains):
                return None, [], True
            placeholders = ", ".join("?" for _ in effective.domains)
            clauses.append(
                f"EXISTS (SELECT 1 FROM json_each(c.domain) WHERE lower(value) IN ({placeholders}))"
            )
            params.extend(effective.domains)

        if deleted:
            del_sorted = sorted(deleted)
            placeholders = ", ".join("?" for _ in del_sorted)
            clauses.append(f"c.path NOT IN ({placeholders})")
            params.extend(del_sorted)

        return (" AND ".join(clauses) if clauses else None), params, False

    def _sqlite_vector_top(
        self,
        chunk_ids: list[str],
        matrix: np.ndarray,
        q_norm: np.ndarray,
        n: int,
        *,
        spec: _FilterSpec | None = None,
        deleted: set[str] | None = None,
    ) -> list[tuple[str, float]]:
        if not chunk_ids or matrix.size == 0 or n <= 0:
            return []
        if matrix.shape[1] != q_norm.shape[0]:
            return []
        scores = matrix @ q_norm
        if spec is not None or deleted:
            mask = np.fromiter(
                (self._row_ok(cid, spec, deleted) for cid in chunk_ids),
                dtype=bool,
                count=len(chunk_ids),
            )
            allowed = int(mask.sum())
            if allowed == 0:
                return []
            scores = np.where(mask, scores, -np.inf)
            k = min(n, allowed)
        else:
            k = min(n, len(chunk_ids))

        if k < len(scores):
            part = np.argpartition(scores, -k)[-k:]
            top_idx = part[np.argsort(-scores[part], kind="stable")]
        else:
            top_idx = np.argsort(-scores, kind="stable")[:k]

        return [
            (chunk_ids[int(i)], float(scores[int(i)]))
            for i in top_idx
            if np.isfinite(scores[int(i)])
        ]

    def _bm25_list(
        self,
        query: str,
        n: int,
        kinds: tuple[str, ...] = ("entry",),
        *,
        spec: _FilterSpec | None = None,
        deleted: set[str] | None = None,
    ) -> list[tuple[str, float]]:
        """(chunk id, BM25 score), best first, over the tables of `kinds`."""
        toks = tokenize(query)
        if not toks:
            return []
        if self._bm25 is not None and kinds == ("entry",):
            q = [t for t in toks if t in self._bm25.vocab_dict] if hasattr(
                self._bm25, "vocab_dict") else toks
            if not q:
                return []
            if spec is not None or deleted:
                mask = np.fromiter(
                    (self._row_ok(cid, spec, deleted) for cid in self._bm25_ids),
                    dtype=bool,
                    count=len(self._bm25_ids),
                )
                allowed = int(mask.sum())
                if not allowed:
                    return []
                docs, scores = self._bm25.retrieve(
                    [q], k=min(n, allowed), weight_mask=mask, show_progress=False
                )
                return [
                    (self._bm25_ids[int(d)], float(np.asarray(s)))
                    for d, s in zip(docs[0], scores[0], strict=True)
                    if float(np.asarray(s)) > 0 and mask[int(d)]
                ]
            docs, scores = self._bm25.retrieve([q], k=min(n, len(self._bm25_ids)),
                                               show_progress=False)
            return [(self._bm25_ids[int(d)], float(np.asarray(s)))
                    for d, s in zip(docs[0], scores[0], strict=True) if float(np.asarray(s)) > 0]

        if self.backend == "sqlite":
            found: list[tuple[str, float]] = []
            if "entry" in kinds:
                where_sql, params, impossible = self._sqlite_entry_where(spec, deleted)
                if not impossible:
                    found += sqlite_store.bm25_chunks(
                        self.index.sqlite_path, toks, n, where_sql=where_sql, params=params
                    )
            if "artifact" in kinds and self._has_artifacts and (
                spec is None or self._artifact_allowed(spec)
            ):
                found += sqlite_store.bm25_artifacts(self.index.sqlite_path, toks, n)
            return sorted(found, key=lambda x: -x[1])[:n] if len(kinds) > 1 else found

        from lancedb.query import MatchQuery

        found = []
        for table in self._tables(kinds):
            if table is self.table:
                builder = table.search(MatchQuery(" ".join(toks), "tokens"), query_type="fts")
                res = self._run_entry_query(builder, "_score", n, spec, deleted)
                found += [(r["chunk_id"], float(r["_score"])) for r in res]
            else:
                if spec is not None and not self._artifact_allowed(spec):
                    continue
                res = (
                    table.search(MatchQuery(" ".join(toks), "tokens"), query_type="fts")
                    .select(["chunk_id", "_score"]).limit(n).to_list()
                )
                found += [(r["chunk_id"], float(r["_score"])) for r in res]
        return sorted(found, key=lambda x: -x[1])[:n] if len(kinds) > 1 else found

    def _vector_list(
        self,
        query: str,
        n: int,
        kinds: tuple[str, ...] = ("entry",),
        *,
        spec: _FilterSpec | None = None,
        deleted: set[str] | None = None,
    ) -> list[tuple[str, float]]:
        """(chunk id, cosine similarity), best first, over the tables of `kinds`."""
        if self.backend == "sqlite":
            want_entry = "entry" in kinds and bool(self._entry_chunk_ids)
            want_art = (
                "artifact" in kinds
                and self._has_artifacts
                and (spec is None or self._artifact_allowed(spec))
            )
            if not (want_entry or want_art):
                return []
            q_vec = np.asarray(self.embedder.query(query), dtype=np.float32).reshape(-1)
            q_norm_val = float(np.linalg.norm(q_vec))
            q_norm = q_vec / q_norm_val if q_norm_val > 0.0 else q_vec
            found: list[tuple[str, float]] = []
            if want_entry:
                found += self._sqlite_vector_top(
                    self._entry_chunk_ids,
                    self._entry_matrix,
                    q_norm,
                    n,
                    spec=spec,
                    deleted=deleted,
                )
            if want_art:
                art_limit = max(n, ARTIFACT_VECTOR_POOL)
                found += self._sqlite_vector_top(
                    self._art_chunk_ids, self._art_matrix, q_norm, art_limit
                )
            return (
                sorted(found, key=lambda x: -x[1])[:n]
                if (want_entry and want_art)
                else found
            )

        tables = self._tables(kinds)
        if not tables:
            return []
        vec = self.embedder.query(query)
        found = []
        for table in tables:
            if table is self.table:
                builder = table.search(vec, vector_column_name="vector").metric("cosine")
                res = self._run_entry_query(builder, "_distance", n, spec, deleted)
                found += [(r["chunk_id"], 1.0 - float(r["_distance"])) for r in res]
            else:
                if spec is not None and not self._artifact_allowed(spec):
                    continue
                limit = max(n, ARTIFACT_VECTOR_POOL)
                res = (
                    table.search(vec, vector_column_name="vector").metric("cosine")
                    .select(["chunk_id", "_distance"]).limit(limit).to_list()
                )
                found += [(r["chunk_id"], 1.0 - float(r["_distance"])) for r in res]
        return sorted(found, key=lambda x: -x[1])[:n] if len(tables) > 1 else found

    def _collapse(self, chunk_ids: list[str]) -> tuple[list[str], dict[str, str]]:
        """Entry ranking from a chunk ranking, plus each entry's best chunk."""
        order: list[str] = []
        best: dict[str, str] = {}
        for cid in chunk_ids:
            row = self.rows.get(cid)
            if row is None:
                continue
            eid = row["entry_id"]
            if eid not in best:
                best[eid] = cid
                order.append(eid)
        return order, best

    def _validate_candidate(
        self,
        row: dict[str, Any],
        spec: _FilterSpec,
        deleted: set[str],
        modified: set[str],
    ) -> dict[str, Any] | None:
        """Validate current on-disk status and deletion state before reranking / returning."""
        if row["kind"] == "entry":
            path = row["path"]
            if path in deleted:
                return None
            if path in modified:
                try:
                    live = corpus.load(self.vault, path)
                except OSError:
                    return None
                if live is None:
                    return None
                row = row | {
                    "type": live.type,
                    "domain": list(live.domain),
                    "status": live.status,
                    "confidence": live.confidence if live.confidence is not None else -1.0,
                    "scope": live.scope,
                    "supersedes": live.supersedes,
                    "source_date": live.source_date,
                    "board_dir": live.board_dir,
                }
        return row if self._match_spec(row, spec) else None

    # ── public ─────────────────────────────────────────────────────────

    def search(
        self,
        query: str,
        top_k: int = 10,
        filters: Mapping[str, Any] | None = None,
        *,
        include_inactive: bool = False,
    ) -> Result:
        timings: dict[str, float] = {}
        t0 = time.perf_counter()
        warnings = self.freshness()
        timings["fresh_ms"] = (time.perf_counter() - t0) * 1000

        raw_filters = dict(filters or {})
        kinds = self._kinds(raw_filters.pop("kind", None))
        if kinds == ("artifact",) and not self._has_artifacts:
            raise IndexMissingError("索引里还没有工件",
                                    hint="先运行 kg plane collect artifacts，再 kg index update")
        spec = _parse_filters(raw_filters, include_inactive=include_inactive)
        pend = self.index.pending() if warnings else None
        deleted = set(pend.deleted) if pend else set()
        modified = set(pend.modified) if pend else set()

        pool = max(POOL, top_k)
        lists: dict[str, list[str]] = {}
        best: dict[str, str] = {}
        sims: dict[str, float] = {}
        for name in (["bm25", "vector"] if self.mode == "hybrid" else [self.mode]):
            t = time.perf_counter()
            scored = (
                self._bm25_list(query, pool, kinds, spec=spec, deleted=deleted)
                if name == "bm25"
                else self._vector_list(query, pool, kinds, spec=spec, deleted=deleted)
            )
            timings[f"{name}_ms"] = (time.perf_counter() - t) * 1000
            if name == "vector":
                for cid, sim in scored:
                    sims.setdefault(cid, sim)
            order, top = self._collapse([cid for cid, _ in scored])
            lists[name] = order
            for eid, cid in top.items():
                best.setdefault(eid, cid)

        fused = _rrf(lists) if len(lists) > 1 else [
            (eid, 1.0 / (RRF_K + i + 1)) for i, eid in enumerate(next(iter(lists.values())))
        ]
        validated: list[tuple[str, float]] = []
        effective_rows: dict[str, dict[str, Any]] = {}
        for eid, s in fused:
            row = self._validate_candidate(self.rows[best[eid]], spec, deleted, modified)
            if row is not None:
                validated.append((eid, s))
                effective_rows[eid] = row
        fused = validated

        if self.reranker is not None and fused:
            t = time.perf_counter()
            rerank_pool = fused[:RERANK_POOL]
            passages = [self._passage(best[e]) for e, _ in rerank_pool]
            scores = self.reranker.scores(query, passages)
            fused = sorted(
                zip([e for e, _ in rerank_pool], scores, strict=True),
                key=lambda x: -x[1],
            )
            timings["rerank_ms"] = (time.perf_counter() - t) * 1000

        hits = []
        for eid, s in fused[:top_k]:
            row = effective_rows[eid]
            raw_conf = row.get("confidence")
            confidence = (
                float(raw_conf) if raw_conf is not None and float(raw_conf) >= 0.0 else None
            )
            hits.append(Hit(
                entry_id=eid, title=row["title"], path=row["path"], heading=row["heading"],
                snippet=row["body"][:240], type=row["type"], domain=list(row["domain"] or []),
                score=float(s),
                ranks={n: lst.index(eid) + 1 for n, lst in lists.items() if eid in lst},
                kind=row["kind"], url=row.get("url") or None, project=row.get("project") or None,
                sensitive=bool(row.get("sensitive")),
                similarity=round(sims[best[eid]], 4) if best[eid] in sims else None,
                status=row["status"],
                confidence=confidence,
                scope=row["scope"],
                source_date=row["source_date"],
            ))
        timings["total_ms"] = (time.perf_counter() - t0) * 1000
        return Result(hits, warnings, {k: round(v, 1) for k, v in timings.items()})

    def _kinds(self, want: str | None) -> tuple[str, ...]:
        if not want:
            return self.kinds
        if want in ("all", "*"):
            return KINDS
        picked = tuple(k for k in KINDS if k in want.split(","))
        if not picked:
            raise RetrievalError(f"未知的文档种类：{want}", hint="可选 entry、artifact 或 all")
        return picked

    def artifact_text(self, artifact_id: str, limit: int = 6000) -> str:
        """The indexed (masked) text of one artifact, its pieces in order."""
        parts = sorted(
            (r for r in self.rows.values() if r["kind"] == "artifact" and
             r["entry_id"] == artifact_id),
            key=lambda r: int(r["chunk_id"].rsplit("#", 1)[1]))
        return "\n\n".join(r["body"] for r in parts)[:limit]

    def _passage(self, chunk_id: str) -> str:
        row = self.rows[chunk_id]
        head = row["title"] + (f"\n{row['heading']}" if row["heading"] else "")
        return f"{head}\n{row['body']}"[:1500]

    @staticmethod
    def _match_spec(row: dict[str, Any], spec: _FilterSpec) -> bool:
        status = str(row.get("status") or "").strip().lower()
        if spec.statuses is not None:
            if status not in spec.statuses:
                return False
        elif not spec.include_inactive and status in INACTIVE_STATUSES:
            return False

        if spec.scope is not None:
            scope = str(row.get("scope") or "personal").strip().lower()
            if scope != spec.scope:
                return False

        if spec.dirs is not None:
            board_dir = (
                ""
                if row.get("kind") == "artifact"
                else str(row.get("board_dir") or row["path"].split("/", 1)[0])
            )
            if board_dir not in spec.dirs:
                return False

        if spec.min_confidence is not None:
            conf = row.get("confidence")
            if conf is None or float(conf) < spec.min_confidence:
                return False

        if spec.domains is not None:
            row_domains = {str(d).lower() for d in (row.get("domain") or ())}
            if not row_domains.intersection(spec.domains):
                return False

        return not (
            spec.types is not None and str(row.get("type") or "").lower() not in spec.types
        )

    @classmethod
    def _match(cls, row: dict[str, Any], filters: Mapping[str, Any], *,
               include_inactive: bool = False) -> bool:
        return cls._match_spec(row, _parse_filters(filters, include_inactive=include_inactive))

