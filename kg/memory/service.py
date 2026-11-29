"""Business logic for the unified atomic memory store (`MemoryService`).

Enforces:
- Strict trust-boundary isolation (fail-closed on unknown cwd/boundary, zero cross-boundary access).
- Sensitive content gate before every write (secrets, bearer tokens, credentials, IPs,
  internal hosts, high-entropy keys).
- Dual-MCP contract: `propose()` ALWAYS writes `status='candidate'`, `tier='L1'`,
  `source_kind='user_claimed'`, never auto-activating or promoting to L0.
- Idempotency key replay & payload-conflict detection inside `BEGIN IMMEDIATE`.
- Atomic tombstone anti-resurrection checks (origin, canonical_key, content_sha, cosine >= 0.90)
  inside `BEGIN IMMEDIATE`.
- Engine-level read-only (`connect_ro`) access for `recall`, `get_memory`, `l0_snapshot`,
  `list_memories`, `audit_events`, and `export_view`.
"""

from __future__ import annotations

import hashlib
import json
import re
import secrets
import time
from collections.abc import Callable, Iterable
from datetime import date, datetime
from pathlib import Path
from typing import TYPE_CHECKING, Any
from urllib.parse import urlsplit

import numpy as np

from agents.utils import VAULT_ENTRY_DIRS
from kg.mcp.scrub import _HEX_RUN, _KNOWN_KEY, _RANDOM_RUN, Scrubber, scrubber_for
from kg.memory.boundaries import (
    BoundariesConfig,
    BoundaryMatch,
    BoundaryPolicy,
    default_scope,
    load_boundaries_config,
    resolve_cwd,
    validate_scope,
)
from kg.memory.model import (
    DEFAULT_REVERSIBLE_TTL_DAYS,
    DEFAULT_REVIEW_DAYS,
    MAX_CONTENT_CHARS,
    MEMORY_KINDS,
    TOMBSTONE_COSINE_THRESHOLD,
    AuditEvent,
    BoundaryViolationError,
    IdempotencyConflictError,
    L0Snapshot,
    MemoryKind,
    MemoryRecord,
    NotFoundError,
    OriginRecord,
    RecallResult,
    SensitiveContentError,
    TombstoneBlockedError,
    TombstoneRecord,
    VersionConflictError,
)
from kg.memory.store import (
    append_event,
    connect_ro,
    connect_rw,
    count_independent_sources,
    fetch_origins,
    fetch_origins_map,
    memory_db_path,
    row_to_audit_event,
    row_to_memory,
    row_to_tombstone,
    transaction,
    verify_lease,
)
from kg.plane.redact import _BEARER, _KEY_VALUE, _URL
from kg.plane.sensitive import _random_looking
from kg.retrieval.text import tokenize

if TYPE_CHECKING:
    import sqlite3

_UNSET: Any = object()
_CANONICAL_KEY_RE = re.compile(r"^[a-z0-9][a-z0-9._-]{0,127}$")
_PRIVATE_KEY_HEADER = re.compile(r"-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----")
_ASCII_TOKEN_RE = re.compile(r"[a-z0-9][a-z0-9._-]{1,63}")

EmbedFn = Callable[[list[str]], np.ndarray]


def normalize_content(text: str) -> str:
    """Collapse runs of whitespace and strip edges for canonical comparison."""
    return " ".join(text.strip().split())


def compute_content_sha(text: str) -> str:
    """Deterministic SHA-256 over normalized lower-cased content."""
    return hashlib.sha256(normalize_content(text).lower().encode("utf-8")).hexdigest()


def compute_tokens(text: str) -> str:
    """Chinese-aware jieba tokens plus normalized ASCII terms for FTS5 indexing."""
    toks = tokenize(text)
    seen = set(toks)
    for m in _ASCII_TOKEN_RE.finditer(text.lower()):
        term = m.group(0)
        if term not in seen:
            seen.add(term)
            toks.append(term)
    return " ".join(toks)


def encode_embedding(vec: np.ndarray) -> tuple[bytes, int]:
    """Encode a 1D float vector as little-endian float32 bytes."""
    arr = np.asarray(vec, dtype="<f4")
    if arr.ndim == 2 and arr.shape[0] == 1:
        arr = arr[0]
    if arr.ndim != 1 or arr.shape[0] == 0:
        raise ValueError(f"无效的 embedding 形状：{arr.shape}")
    return arr.tobytes(), int(arr.shape[0])


def decode_embedding(blob: bytes | None, dim: int | None) -> np.ndarray | None:
    """Decode little-endian float32 bytes into a 1D numpy array."""
    if not blob:
        return None
    arr = np.frombuffer(blob, dtype="<f4")
    if dim is not None and arr.shape[0] != dim:
        return None
    return arr


def cosine_similarity(a: np.ndarray, b: np.ndarray) -> float:
    """Exact cosine similarity between two 1D vectors."""
    if a.shape != b.shape:
        return 0.0
    norm_a = float(np.linalg.norm(a))
    norm_b = float(np.linalg.norm(b))
    if norm_a == 0.0 or norm_b == 0.0:
        return 0.0
    return float(np.dot(a, b) / (norm_a * norm_b))


def check_sensitive_content(text: str, scrubber: Scrubber) -> list[str]:
    """Detect credentials, tokens, private/public IPs, internal hosts, and high-entropy keys.

    Returns safe reason codes (never echoing back the detected secret).
    """
    reasons: list[str] = []
    seen: set[str] = set()

    def _add(reason: str) -> None:
        if reason not in seen:
            seen.add(reason)
            reasons.append(reason)

    for hit in scrubber.scanner.scan(text):
        _add(f"scanner:{hit.kind}")

    if _PRIVATE_KEY_HEADER.search(text):
        _add("private_key")
    if _BEARER.search(text):
        _add("bearer_token")
    if _KEY_VALUE.search(text):
        _add("credential_kv")
    if _KNOWN_KEY.search(text):
        _add("known_secret_prefix")
    if _HEX_RUN.search(text):
        _add("hex_secret")

    for m in _RANDOM_RUN.finditer(text):
        if _random_looking(m.group(0)):
            _add("high_entropy_token")
            break

    for m in _URL.finditer(text):
        try:
            parts = urlsplit(m.group(0))
        except ValueError:
            _add("malformed_url")
            continue
        if "@" in parts.netloc:
            _add("credential_url")

    return reasons


def _new_id(prefix: str) -> str:
    return f"{prefix}-{secrets.token_hex(6)}"


def _validate_kind(kind: str) -> MemoryKind:
    if kind not in MEMORY_KINDS:
        raise ValueError(f"无效的记忆类型：{kind!r}，仅允许 {', '.join(MEMORY_KINDS)}")
    return kind  # type: ignore[return-value]


def _validate_canonical_key(canonical_key: str | None) -> str | None:
    if canonical_key is None:
        return None
    cleaned = canonical_key.strip().lower()
    if not cleaned:
        return None
    if not _CANONICAL_KEY_RE.match(cleaned):
        raise ValueError(f"无效的 canonical_key：{canonical_key!r}")
    return cleaned


def _validate_iso_temporal(value: str | None, field_name: str) -> str | None:
    if value is None:
        return None
    cleaned = value.strip()
    if not cleaned:
        return None
    try:
        if len(cleaned) == 10:
            date.fromisoformat(cleaned)
        else:
            datetime.fromisoformat(cleaned.replace("Z", "+00:00"))
    except ValueError as exc:
        raise ValueError(f"{field_name} 不是合法的 ISO 日期/时间：{value!r}") from exc
    return cleaned


def _validate_temporal_range(valid_from: str | None, valid_until: str | None) -> None:
    if valid_from and valid_until:
        # Compare YYYY-MM-DD prefix when formats differ, or full ISO string when equal length.
        lhs = valid_from[:10] if len(valid_from) != len(valid_until) else valid_from
        rhs = valid_until[:10] if len(valid_from) != len(valid_until) else valid_until
        if lhs > rhs:
            raise ValueError(
                f"时间范围无效：valid_from ({valid_from}) 晚于 valid_until ({valid_until})"
            )


def _validate_content_text(content: str) -> str:
    if not isinstance(content, str):
        raise ValueError("记忆内容必须是字符串")
    cleaned = content.strip()
    if not cleaned:
        raise ValueError("记忆内容不能为空")
    if len(cleaned) > MAX_CONTENT_CHARS:
        raise ValueError(f"记忆内容超过上限（{len(cleaned)} > {MAX_CONTENT_CHARS} 字符）")
    return cleaned


def _origin_is_specific(source: str, session_id: str, locator: str) -> bool:
    return bool(source and (session_id or locator))


def find_blocking_tombstone(
    conn: sqlite3.Connection,
    *,
    boundary: str,
    content_sha: str,
    canonical_key: str | None = None,
    origins: Iterable[OriginRecord] = (),
    embedding_vec: np.ndarray | None = None,
) -> tuple[TombstoneRecord, str] | None:
    """Check active tombstones in `boundary` for anti-resurrection match.

    Checks in order:
    1. Excluded origins `(source, session_id, locator)`
    2. `canonical_key`
    3. `content_sha`
    4. Exact cosine similarity >= `TOMBSTONE_COSINE_THRESHOLD` (0.90) when embeddings present
    """
    rows = conn.execute(
        """
        SELECT * FROM memory_tombstone
        WHERE boundary = ? AND active = 1
        ORDER BY id DESC
        """,
        (boundary,),
    ).fetchall()

    incoming_origin_keys = {
        o.key()
        for o in origins
        if _origin_is_specific(o.source, o.session_id, o.locator)
    }

    for row in rows:
        tomb = row_to_tombstone(row)

        if incoming_origin_keys and tomb.excluded_origins:
            excluded_keys = {
                (
                    str(item.get("source", "")),
                    str(item.get("session_id", "")),
                    str(item.get("locator", "")),
                )
                for item in tomb.excluded_origins
            }
            excluded_keys = {k for k in excluded_keys if _origin_is_specific(*k)}
            if incoming_origin_keys & excluded_keys:
                return tomb, "origin"

        if canonical_key and tomb.canonical_key and tomb.canonical_key == canonical_key:
            return tomb, "canonical_key"

        if tomb.content_sha == content_sha:
            return tomb, "content_sha"

        if embedding_vec is not None and row["embedding"] is not None:
            tomb_vec = decode_embedding(row["embedding"], row["embedding_dim"])
            if tomb_vec is not None and tomb_vec.shape == embedding_vec.shape:
                sim = cosine_similarity(embedding_vec, tomb_vec)
                if sim >= TOMBSTONE_COSINE_THRESHOLD:
                    return tomb, f"cosine:{sim:.3f}"

    return None


def _request_hash(payload: dict[str, Any]) -> str:
    encoded = json.dumps(payload, ensure_ascii=False, sort_keys=True).encode("utf-8")
    return hashlib.sha256(encoded).hexdigest()


def extract_query_terms(query: str) -> list[str]:
    """Tokenize a query with Chinese jieba segmentation plus normalized ASCII terms."""
    terms = tokenize(query)
    seen = set(terms)
    for m in _ASCII_TOKEN_RE.finditer(query.lower()):
        term = m.group(0)
        if term not in seen:
            seen.add(term)
            terms.append(term)
    if not terms:
        terms = [t for t in query.strip().split() if t]
    return terms


def build_fts_query(query: str) -> str:
    """Build a safe quoted FTS5 OR-query from a raw user query string."""
    terms = extract_query_terms(query)
    if not terms:
        return ""
    quoted = ['"' + term.replace('"', '""') + '"' for term in terms]
    return " OR ".join(quoted)


_build_fts_query = build_fts_query


def _render_l0_text(
    boundary: str,
    project: str | None,
    global_items: list[MemoryRecord],
    project_items: list[MemoryRecord],
) -> str:
    sections: list[str] = []
    if global_items:
        lines = [f"## Boundary ({boundary})"]
        for item in global_items:
            lines.append(f"- [{item.kind}] {item.content}")
        sections.append("\n".join(lines))
    if project and project_items:
        lines = [f"## Project ({project})"]
        for item in project_items:
            lines.append(f"- [{item.kind}] {item.content}")
        sections.append("\n".join(lines))
    return "\n\n".join(sections)


class MemoryService:
    """Transactional service layer for atomic operational memories."""

    def __init__(
        self,
        vault: Path,
        *,
        db_path: Path | None = None,
        embed_fn: EmbedFn | None = None,
        embedding_model: str | None = None,
        clock: Callable[[], int] | None = None,
        boundaries: BoundariesConfig | None = None,
    ) -> None:
        self.vault = Path(vault).resolve()
        self.db_path = Path(db_path) if db_path is not None else memory_db_path(self.vault)
        self.embed_fn = embed_fn
        self.embedding_model = embedding_model
        self._clock = clock or (lambda: int(time.time()))
        self._explicit_boundaries = boundaries
        self._scrubber: Scrubber | None = None

    def now(self) -> int:
        return int(self._clock())

    def boundaries_config(self) -> BoundariesConfig:
        if self._explicit_boundaries is not None:
            return self._explicit_boundaries
        return load_boundaries_config(self.vault)

    def scrubber(self) -> Scrubber:
        if self._scrubber is None:
            self._scrubber = scrubber_for(self.vault)
        return self._scrubber

    def _assert_not_sensitive(self, content: str) -> None:
        reasons = check_sensitive_content(content, self.scrubber())
        if reasons:
            raise SensitiveContentError(
                f"内容命中敏感信息拦截规则（{', '.join(reasons)}），已拒绝写入",
                reasons=tuple(reasons),
            )

    def _embed_single(self, text: str) -> tuple[bytes | None, int | None, np.ndarray | None]:
        if self.embed_fn is None:
            return None, None, None
        raw = self.embed_fn([text])
        blob, dim = encode_embedding(raw)
        vec = decode_embedding(blob, dim)
        return blob, dim, vec

    def _resolve_context(
        self,
        *,
        cwd: Path | str | None,
        boundary: str | None,
        scope: str | None = None,
        require_write: bool = False,
    ) -> tuple[BoundaryMatch, str]:
        config = self.boundaries_config()
        match: BoundaryMatch | None = None

        if cwd is not None:
            match = resolve_cwd(cwd, config)
            if match is None:
                raise BoundaryViolationError(
                    f"目录 {cwd} 未命中任何已配置边界或位于 deny 列表，已拒绝访问（fail-closed）"
                )
            if boundary is not None and boundary != match.boundary:
                raise BoundaryViolationError(
                    f"跨边界请求被拒绝：boundary={boundary!r} 与目录边界 {match.boundary!r} 不一致"
                )
        elif boundary is not None:
            policy = config.boundaries.get(boundary)
            if policy is None:
                raise BoundaryViolationError(
                    f"边界 {boundary!r} 未在 boundaries.yaml 中配置，已拒绝访问（fail-closed）"
                )
            match = BoundaryMatch(
                boundary=policy.name,
                project=None,
                exportable=policy.exportable,
                allow_write=policy.allow_write,
                allow_l0=policy.allow_l0,
            )
        else:
            raise BoundaryViolationError("必须提供 cwd 或 boundary 才能访问记忆（fail-closed）")

        if require_write and not match.allow_write:
            raise BoundaryViolationError(f"边界 {match.boundary!r} 禁止写入记忆")

        resolved_scope = scope if scope is not None else default_scope(match)
        canonical_scope, _ = validate_scope(resolved_scope, match)
        return match, canonical_scope

    def _require_policy(self, boundary: str) -> BoundaryPolicy:
        policy = self.boundaries_config().boundaries.get(boundary)
        if policy is None:
            raise BoundaryViolationError(
                f"边界 {boundary!r} 未在 boundaries.yaml 中配置，已拒绝访问（fail-closed）"
            )
        return policy

    def _insert_origins(
        self,
        conn: sqlite3.Connection,
        memory_id: str,
        origins: Iterable[OriginRecord],
        now: int,
    ) -> None:
        for origin in origins:
            conn.execute(
                """
                INSERT INTO memory_origin
                    (memory_id, source, session_id, locator, role, quote_sha, verified, created_at)
                VALUES (?, ?, ?, ?, ?, ?, ?, ?)
                """,
                (
                    memory_id,
                    origin.source,
                    origin.session_id,
                    origin.locator,
                    origin.role,
                    origin.quote_sha,
                    int(origin.verified),
                    origin.created_at or now,
                ),
            )

    def _attach_unique_origins(
        self,
        conn: sqlite3.Connection,
        memory_id: str,
        lineage_id: str,
        origins: Iterable[OriginRecord],
        now: int,
    ) -> int:
        rows = conn.execute(
            """
            SELECT mo.source, mo.session_id, mo.locator, mo.role
            FROM memory_origin mo
            JOIN memory_item mi ON mo.memory_id = mi.id
            WHERE mi.lineage_id = ?
            """,
            (lineage_id,),
        ).fetchall()
        existing_keys = {
            (str(r["source"]), str(r["session_id"]), str(r["locator"]), str(r["role"]))
            for r in rows
        }
        to_insert: list[OriginRecord] = []
        for origin in origins:
            key = (origin.source, origin.session_id, origin.locator, origin.role)
            if key in existing_keys:
                continue
            existing_keys.add(key)
            to_insert.append(origin)
        if to_insert:
            self._insert_origins(conn, memory_id, to_insert, now)
        return len(to_insert)

    def _write_item_with_meta(
        self,
        *,
        op: str,
        content: str,
        kind: str,
        cwd: Path | str | None,
        boundary: str | None,
        scope: str | None,
        canonical_key: str | None,
        source_kind: str,
        status: str,
        tier: str,
        pinned: bool,
        evidence_ref: str | None,
        valid_from: str | None,
        valid_until: str | None,
        review_after: Any,
        idempotency_key: str | None,
        origins: Iterable[OriginRecord],
        allow_resurrect: bool,
        dedup_existing: bool,
        attach_origins_on_dedup: bool,
        actor: str,
        lease: tuple[int, str, int] | None = None,
    ) -> tuple[MemoryRecord, bool, int, int]:
        cleaned_kind = _validate_kind(kind)
        cleaned_content = _validate_content_text(content)
        self._assert_not_sensitive(cleaned_content)
        cleaned_key = _validate_canonical_key(canonical_key)
        cleaned_from = _validate_iso_temporal(valid_from, "valid_from")
        cleaned_until = _validate_iso_temporal(valid_until, "valid_until")
        _validate_temporal_range(cleaned_from, cleaned_until)

        match, canonical_scope = self._resolve_context(
            cwd=cwd,
            boundary=boundary,
            scope=scope,
            require_write=True,
        )
        if tier == "L0" and not match.allow_l0:
            raise BoundaryViolationError(f"边界 {match.boundary!r} 禁止提升到 L0")

        now = self.now()
        content_sha = compute_content_sha(cleaned_content)
        tokens = compute_tokens(cleaned_content)
        emb_blob, emb_dim, emb_vec = self._embed_single(cleaned_content)
        origin_list = tuple(origins)
        req_hash = _request_hash(
            {
                "op": op,
                "boundary": match.boundary,
                "scope": canonical_scope,
                "kind": cleaned_kind,
                "content_sha": content_sha,
                "canonical_key": cleaned_key,
            }
        )
        computed_review_after = (
            now + DEFAULT_REVIEW_DAYS[cleaned_kind] * 86400
            if review_after is _UNSET
            else review_after
        )

        conn = connect_rw(self.db_path)
        blocked_info: tuple[TombstoneRecord, str] | None = None
        try:
            with transaction(conn):
                if lease is not None:
                    job_id, lease_owner, lease_generation = lease
                    if not verify_lease(conn, job_id, lease_owner, lease_generation):
                        raise VersionConflictError(
                            f"任务 #{job_id} 租约已失效或已被接管，拒绝写入记忆"
                        )

                if idempotency_key is not None:
                    existing_idem = conn.execute(
                        "SELECT * FROM memory_item WHERE idempotency_key = ?",
                        (idempotency_key,),
                    ).fetchone()
                    if existing_idem is not None:
                        if (
                            existing_idem["request_hash"] == req_hash
                            and existing_idem["boundary"] == match.boundary
                        ):
                            rec = row_to_memory(
                                existing_idem,
                                origins=fetch_origins(conn, existing_idem["id"]),
                            )
                            ind_sources = count_independent_sources(conn, rec.lineage_id)
                            return rec, False, ind_sources, 0
                        raise IdempotencyConflictError(
                            f"幂等键 {idempotency_key!r} 已被不同内容或边界使用"
                        )

                tomb_hit = find_blocking_tombstone(
                    conn,
                    boundary=match.boundary,
                    content_sha=content_sha,
                    canonical_key=cleaned_key,
                    origins=origin_list,
                    embedding_vec=emb_vec,
                )
                if tomb_hit is not None and not allow_resurrect:
                    tomb, match_type = tomb_hit
                    append_event(
                        conn,
                        ts=now,
                        actor=actor,
                        action="resurrection_blocked",
                        memory_id=None,
                        lineage_id=tomb.lineage_id,
                        boundary=match.boundary,
                        detail={
                            "tombstone_id": tomb.id,
                            "match_type": match_type,
                            "op": op,
                            "scope": canonical_scope,
                        },
                    )
                    blocked_info = tomb_hit
                else:
                    if dedup_existing:
                        dup = conn.execute(
                            """
                            SELECT * FROM memory_item
                            WHERE boundary = ? AND scope = ? AND content_sha = ?
                              AND status IN ('active', 'candidate')
                            ORDER BY created_at ASC, id ASC
                            LIMIT 1
                            """,
                            (match.boundary, canonical_scope, content_sha),
                        ).fetchone()
                        if dup is not None:
                            dup_id = str(dup["id"])
                            dup_lineage = str(dup["lineage_id"])
                            added_origins = 0
                            if attach_origins_on_dedup and origin_list:
                                added_origins = self._attach_unique_origins(
                                    conn, dup_id, dup_lineage, origin_list, now
                                )
                            ind_sources = count_independent_sources(conn, dup_lineage)
                            if added_origins > 0:
                                append_event(
                                    conn,
                                    ts=now,
                                    actor=actor,
                                    action=f"{op}_origin_attached",
                                    memory_id=dup_id,
                                    lineage_id=dup_lineage,
                                    boundary=match.boundary,
                                    detail={
                                        "origins_added": added_origins,
                                        "independent_sources": ind_sources,
                                    },
                                )
                            return (
                                row_to_memory(dup, origins=fetch_origins(conn, dup_id)),
                                False,
                                ind_sources,
                                added_origins,
                            )

                    mem_id = _new_id("mem")
                    lineage_id = _new_id("lin")
                    confirmed_at = now if status == "active" else None

                    conn.execute(
                        """
                        INSERT INTO memory_item (
                            id, lineage_id, version, kind, content, canonical_key,
                            boundary, scope, source_kind, status, tier, pinned,
                            evidence_ref, valid_from, valid_until, review_after,
                            created_at, confirmed_at, superseded_at, superseded_by,
                            restorable_until, idempotency_key, request_hash,
                            content_sha, tokens, embedding, embedding_dim, embedding_model
                        ) VALUES (
                            ?, ?, 1, ?, ?, ?,
                            ?, ?, ?, ?, ?, ?,
                            ?, ?, ?, ?,
                            ?, ?, NULL, NULL,
                            NULL, ?, ?,
                            ?, ?, ?, ?, ?
                        )
                        """,
                        (
                            mem_id,
                            lineage_id,
                            cleaned_kind,
                            cleaned_content,
                            cleaned_key,
                            match.boundary,
                            canonical_scope,
                            source_kind,
                            status,
                            tier,
                            int(pinned),
                            evidence_ref,
                            cleaned_from,
                            cleaned_until,
                            computed_review_after,
                            now,
                            confirmed_at,
                            idempotency_key,
                            req_hash if idempotency_key is not None else None,
                            content_sha,
                            tokens,
                            emb_blob,
                            emb_dim,
                            self.embedding_model if emb_blob is not None else None,
                        ),
                    )
                    if attach_origins_on_dedup:
                        added_origins = self._attach_unique_origins(
                            conn, mem_id, lineage_id, origin_list, now
                        )
                    else:
                        self._insert_origins(conn, mem_id, origin_list, now)
                        added_origins = len(origin_list)

                    ind_sources = count_independent_sources(conn, lineage_id)
                    detail: dict[str, Any] = {
                        "kind": cleaned_kind,
                        "scope": canonical_scope,
                        "status": status,
                        "tier": tier,
                        "source_kind": source_kind,
                    }
                    if attach_origins_on_dedup:
                        detail["independent_sources"] = ind_sources
                    if tomb_hit is not None and allow_resurrect:
                        detail["resurrected_over_tombstone"] = tomb_hit[0].id
                    append_event(
                        conn,
                        ts=now,
                        actor=actor,
                        action=op,
                        memory_id=mem_id,
                        lineage_id=lineage_id,
                        boundary=match.boundary,
                        detail=detail,
                    )

                    row = conn.execute(
                        "SELECT * FROM memory_item WHERE id = ?", (mem_id,)
                    ).fetchone()
                    return (
                        row_to_memory(row, origins=fetch_origins(conn, mem_id)),
                        True,
                        ind_sources,
                        added_origins,
                    )

            if blocked_info is not None:
                tomb, match_type = blocked_info
                raise TombstoneBlockedError(
                    f"记忆命中墓碑 #{tomb.id}（{match_type}），已阻止复活",
                    tombstone_id=tomb.id,
                    match_type=match_type,
                )
            raise AssertionError("unreachable")
        finally:
            conn.close()

    def _write_item(
        self,
        *,
        op: str,
        content: str,
        kind: str,
        cwd: Path | str | None,
        boundary: str | None,
        scope: str | None,
        canonical_key: str | None,
        source_kind: str,
        status: str,
        tier: str,
        pinned: bool,
        evidence_ref: str | None,
        valid_from: str | None,
        valid_until: str | None,
        review_after: Any,
        idempotency_key: str | None,
        origins: Iterable[OriginRecord],
        allow_resurrect: bool,
        dedup_existing: bool,
        actor: str,
    ) -> tuple[MemoryRecord, bool]:
        record, created, _, _ = self._write_item_with_meta(
            op=op,
            content=content,
            kind=kind,
            cwd=cwd,
            boundary=boundary,
            scope=scope,
            canonical_key=canonical_key,
            source_kind=source_kind,
            status=status,
            tier=tier,
            pinned=pinned,
            evidence_ref=evidence_ref,
            valid_from=valid_from,
            valid_until=valid_until,
            review_after=review_after,
            idempotency_key=idempotency_key,
            origins=origins,
            allow_resurrect=allow_resurrect,
            dedup_existing=dedup_existing,
            attach_origins_on_dedup=False,
            actor=actor,
        )
        return record, created

    # ── Human-trusted CLI write operations ────────────────────────────────────────────────────

    def add(
        self,
        content: str,
        *,
        kind: MemoryKind,
        cwd: Path | str | None = None,
        boundary: str | None = None,
        scope: str | None = None,
        canonical_key: str | None = None,
        promote_l0: bool = False,
        pinned: bool = False,
        evidence_ref: str | None = None,
        valid_from: str | None = None,
        valid_until: str | None = None,
        review_after: Any = _UNSET,
        idempotency_key: str | None = None,
        origins: Iterable[OriginRecord] = (),
        allow_resurrect: bool = False,
        actor: str = "cli",
    ) -> MemoryRecord:
        """Human-trusted direct write (`status='active'`, `source_kind='user_explicit'`)."""
        record, _ = self._write_item(
            op="add",
            content=content,
            kind=kind,
            cwd=cwd,
            boundary=boundary,
            scope=scope,
            canonical_key=canonical_key,
            source_kind="user_explicit",
            status="active",
            tier="L0" if promote_l0 else "L1",
            pinned=pinned,
            evidence_ref=evidence_ref,
            valid_from=valid_from,
            valid_until=valid_until,
            review_after=review_after,
            idempotency_key=idempotency_key,
            origins=origins,
            allow_resurrect=allow_resurrect,
            dedup_existing=False,
            actor=actor,
        )
        return record

    # ── Untrusted MCP write operation ─────────────────────────────────────────────────────────

    def propose(
        self,
        content: str,
        *,
        kind: MemoryKind,
        cwd: Path | str | None = None,
        boundary: str | None = None,
        scope: str | None = None,
        canonical_key: str | None = None,
        evidence_ref: str | None = None,
        valid_from: str | None = None,
        valid_until: str | None = None,
        review_after: Any = _UNSET,
        idempotency_key: str | None = None,
        origins: Iterable[OriginRecord] = (),
        actor: str = "mcp",
    ) -> MemoryRecord:
        """Untrusted candidate proposal (ALWAYS `status='candidate'`, `tier='L1'`, `user_claimed`).

        Never auto-activates, never promotes to L0, never overrides tombstones.
        """
        record, _ = self._write_item(
            op="propose",
            content=content,
            kind=kind,
            cwd=cwd,
            boundary=boundary,
            scope=scope,
            canonical_key=canonical_key,
            source_kind="user_claimed",
            status="candidate",
            tier="L1",
            pinned=False,
            evidence_ref=evidence_ref,
            valid_from=valid_from,
            valid_until=valid_until,
            review_after=review_after,
            idempotency_key=idempotency_key,
            origins=origins,
            allow_resurrect=False,
            dedup_existing=True,
            actor=actor,
        )
        return record

    def add_imported(
        self,
        content: str,
        *,
        kind: MemoryKind,
        boundary: str,
        scope: str,
        canonical_key: str | None = None,
        origins: Iterable[OriginRecord] = (),
        actor: str = "importer",
    ) -> tuple[MemoryRecord, bool]:
        """One-way importer write (`source_kind='imported'`, `status='candidate'`, `tier='L1'`).

        Returns `(record, created)` where `created=False` indicates deduplicated existing item.
        """
        return self._write_item(
            op="import",
            content=content,
            kind=kind,
            cwd=None,
            boundary=boundary,
            scope=scope,
            canonical_key=canonical_key,
            source_kind="imported",
            status="candidate",
            tier="L1",
            pinned=False,
            evidence_ref=None,
            valid_from=None,
            valid_until=None,
            review_after=_UNSET,
            idempotency_key=None,
            origins=origins,
            allow_resurrect=False,
            dedup_existing=True,
            actor=actor,
        )

    def _add_extracted_with_meta(
        self,
        content: str,
        *,
        kind: MemoryKind,
        boundary: str | None = None,
        cwd: Path | str | None = None,
        scope: str | None = None,
        canonical_key: str | None = None,
        evidence_ref: str | None = None,
        valid_from: str | None = None,
        valid_until: str | None = None,
        idempotency_key: str | None = None,
        origins: Iterable[OriginRecord] = (),
        actor: str = "extractor",
        lease: tuple[int, str, int] | None = None,
    ) -> tuple[MemoryRecord, bool, int, int]:
        return self._write_item_with_meta(
            op="extract",
            content=content,
            kind=kind,
            cwd=cwd,
            boundary=boundary,
            scope=scope,
            canonical_key=canonical_key,
            source_kind="extracted",
            status="candidate",
            tier="L1",
            pinned=False,
            evidence_ref=evidence_ref,
            valid_from=valid_from,
            valid_until=valid_until,
            review_after=_UNSET,
            idempotency_key=idempotency_key,
            origins=origins,
            allow_resurrect=False,
            dedup_existing=True,
            attach_origins_on_dedup=True,
            actor=actor,
            lease=lease,
        )

    def add_extracted(
        self,
        content: str,
        *,
        kind: MemoryKind,
        boundary: str | None = None,
        cwd: Path | str | None = None,
        scope: str | None = None,
        canonical_key: str | None = None,
        evidence_ref: str | None = None,
        valid_from: str | None = None,
        valid_until: str | None = None,
        idempotency_key: str | None = None,
        origins: Iterable[OriginRecord] = (),
        actor: str = "extractor",
        lease: tuple[int, str, int] | None = None,
    ) -> tuple[MemoryRecord, bool, int]:
        """Shadow extractor write (`source_kind='extracted'`, `status='candidate'`, `tier='L1'`).

        Deduplicates against existing candidate/active memories in `(boundary, scope)` by
        `content_sha`, attaching new origins to the existing lineage without duplicating the item.
        Returns `(record, created, independent_sources_count)`.
        """
        record, created, independent_sources, _ = self._add_extracted_with_meta(
            content,
            kind=kind,
            boundary=boundary,
            cwd=cwd,
            scope=scope,
            canonical_key=canonical_key,
            evidence_ref=evidence_ref,
            valid_from=valid_from,
            valid_until=valid_until,
            idempotency_key=idempotency_key,
            origins=origins,
            actor=actor,
            lease=lease,
        )
        return record, created, independent_sources

    def confirm(
        self,
        memory_id: str,
        *,
        promote_l0: bool = False,
        supersedes_id: str | None = None,
        pinned: bool | None = None,
        scope: str | None = None,
        boundary: str | None = None,
        actor: str = "cli",
    ) -> MemoryRecord:
        """Confirm a `candidate` or `disputed` memory into `active` status.

        Optional `scope` allows re-scoping strictly within the memory's own boundary
        (e.g. promoting a per-project imported rule to `boundary:personal`).
        """
        now = self.now()
        conn = connect_rw(self.db_path)
        try:
            with transaction(conn):
                row = conn.execute(
                    "SELECT * FROM memory_item WHERE id = ?", (memory_id,)
                ).fetchone()
                if row is None:
                    raise NotFoundError(f"未找到记忆：{memory_id}")
                if boundary is not None and row["boundary"] != boundary:
                    raise BoundaryViolationError(
                        f"跨边界确认被拒绝：记忆属于 {row['boundary']!r}，当前边界为 {boundary!r}"
                    )
                if row["status"] not in ("candidate", "disputed"):
                    raise VersionConflictError(
                        f"仅 candidate/disputed 状态可确认，当前状态为 {row['status']!r}"
                    )

                policy = self.boundaries_config().boundaries.get(row["boundary"])
                new_tier = "L0" if promote_l0 else str(row["tier"])
                if promote_l0 and policy is not None and not policy.allow_l0:
                    raise BoundaryViolationError(f"边界 {row['boundary']!r} 禁止提升到 L0")

                old_scope = str(row["scope"])
                new_scope = old_scope
                if scope is not None:
                    if policy is None:
                        raise BoundaryViolationError(f"未知边界：{row['boundary']!r}")
                    scope_match = BoundaryMatch(
                        boundary=policy.name,
                        project=None,
                        exportable=policy.exportable,
                        allow_write=policy.allow_write,
                        allow_l0=policy.allow_l0,
                    )
                    new_scope, _ = validate_scope(scope, scope_match)

                new_pinned = int(pinned) if pinned is not None else int(row["pinned"])

                if supersedes_id is not None:
                    if supersedes_id == memory_id:
                        raise ValueError("supersedes_id 不能指向自身")
                    old_row = conn.execute(
                        "SELECT * FROM memory_item WHERE id = ?", (supersedes_id,)
                    ).fetchone()
                    if old_row is None:
                        raise NotFoundError(f"未找到被替代的旧记忆：{supersedes_id}")
                    if old_row["boundary"] != row["boundary"]:
                        raise BoundaryViolationError(
                            f"禁止跨边界替代：{old_row['boundary']!r} != {row['boundary']!r}"
                        )
                    conn.execute(
                        """
                        UPDATE memory_item
                        SET status = 'superseded', superseded_at = ?, superseded_by = ?
                        WHERE id = ?
                        """,
                        (now, memory_id, supersedes_id),
                    )

                conn.execute(
                    """
                    UPDATE memory_item
                    SET status = 'active', confirmed_at = ?, tier = ?, pinned = ?, scope = ?
                    WHERE id = ?
                    """,
                    (now, new_tier, new_pinned, new_scope, memory_id),
                )
                detail: dict[str, Any] = {
                    "promote_l0": promote_l0,
                    "tier": new_tier,
                    "supersedes_id": supersedes_id,
                }
                if new_scope != old_scope:
                    detail["old_scope"] = old_scope
                    detail["scope"] = new_scope
                append_event(
                    conn,
                    ts=now,
                    actor=actor,
                    action="confirm",
                    memory_id=memory_id,
                    lineage_id=row["lineage_id"],
                    boundary=row["boundary"],
                    detail=detail,
                )
                updated = conn.execute(
                    "SELECT * FROM memory_item WHERE id = ?", (memory_id,)
                ).fetchone()
                return row_to_memory(updated, origins=fetch_origins(conn, memory_id))
        finally:
            conn.close()

    def reject(
        self,
        memory_id: str,
        *,
        reason: str = "",
        boundary: str | None = None,
        actor: str = "cli",
    ) -> MemoryRecord:
        """Reject a `candidate` or `disputed` memory and record a tombstone so it won't recur."""
        now = self.now()
        conn = connect_rw(self.db_path)
        try:
            with transaction(conn):
                row = conn.execute(
                    "SELECT * FROM memory_item WHERE id = ?", (memory_id,)
                ).fetchone()
                if row is None:
                    raise NotFoundError(f"未找到记忆：{memory_id}")
                if boundary is not None and row["boundary"] != boundary:
                    raise BoundaryViolationError(
                        f"跨边界拒绝被拒绝：记忆属于 {row['boundary']!r}，当前边界为 {boundary!r}"
                    )
                if row["status"] not in ("candidate", "disputed"):
                    raise VersionConflictError(
                        f"仅 candidate/disputed 状态可执行 reject，当前状态为 {row['status']!r}"
                    )

                excluded = self._collect_lineage_origins(conn, row["lineage_id"])
                conn.execute(
                    "UPDATE memory_item SET status = 'tombstoned', restorable_until = NULL "
                    "WHERE id = ?",
                    (memory_id,),
                )
                conn.execute(
                    """
                    INSERT INTO memory_tombstone (
                        lineage_id, memory_id, boundary, canonical_key, content_sha,
                        embedding, embedding_dim, excluded_origins, reason,
                        hard, restorable_until, active, created_at
                    ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 1, NULL, 1, ?)
                    """,
                    (
                        row["lineage_id"],
                        memory_id,
                        row["boundary"],
                        row["canonical_key"],
                        row["content_sha"],
                        row["embedding"],
                        row["embedding_dim"],
                        json.dumps(excluded, ensure_ascii=False, sort_keys=True),
                        reason,
                        now,
                    ),
                )
                append_event(
                    conn,
                    ts=now,
                    actor=actor,
                    action="reject",
                    memory_id=memory_id,
                    lineage_id=row["lineage_id"],
                    boundary=row["boundary"],
                    detail={"reason": reason},
                )
                updated = conn.execute(
                    "SELECT * FROM memory_item WHERE id = ?", (memory_id,)
                ).fetchone()
                return row_to_memory(updated, origins=fetch_origins(conn, memory_id))
        finally:
            conn.close()

    def correct(
        self,
        memory_id: str,
        new_content: str,
        *,
        expected_version: int | None = None,
        valid_from: Any = _UNSET,
        valid_until: Any = _UNSET,
        boundary: str | None = None,
        actor: str = "cli",
    ) -> MemoryRecord:
        """Create a new immutable revision superseding `memory_id` with optimistic CAS check."""
        cleaned_content = _validate_content_text(new_content)
        self._assert_not_sensitive(cleaned_content)
        cleaned_from = (
            _UNSET if valid_from is _UNSET else _validate_iso_temporal(valid_from, "valid_from")
        )
        cleaned_until = (
            _UNSET
            if valid_until is _UNSET
            else _validate_iso_temporal(valid_until, "valid_until")
        )

        now = self.now()
        content_sha = compute_content_sha(cleaned_content)
        tokens = compute_tokens(cleaned_content)
        emb_blob, emb_dim, _ = self._embed_single(cleaned_content)

        conn = connect_rw(self.db_path)
        try:
            with transaction(conn):
                row = conn.execute(
                    "SELECT * FROM memory_item WHERE id = ?", (memory_id,)
                ).fetchone()
                if row is None:
                    raise NotFoundError(f"未找到记忆：{memory_id}")
                if boundary is not None and row["boundary"] != boundary:
                    raise BoundaryViolationError(
                        f"跨边界修订被拒绝：记忆属于 {row['boundary']!r}，当前边界为 {boundary!r}"
                    )
                if row["status"] != "active":
                    raise VersionConflictError(
                        f"仅 active 状态可修订，记忆 {memory_id} 当前状态为 {row['status']!r}"
                    )
                if expected_version is not None and int(row["version"]) != expected_version:
                    raise VersionConflictError(
                        f"版本冲突：期望版本 {expected_version}，当前版本为 {row['version']}"
                    )

                next_from = row["valid_from"] if cleaned_from is _UNSET else cleaned_from
                next_until = row["valid_until"] if cleaned_until is _UNSET else cleaned_until
                _validate_temporal_range(next_from, next_until)

                new_id = _new_id("mem")
                new_version = int(row["version"]) + 1
                kind = _validate_kind(row["kind"])
                next_review_after = now + DEFAULT_REVIEW_DAYS[kind] * 86400

                cur = conn.execute(
                    """
                    UPDATE memory_item
                    SET status = 'superseded', superseded_at = ?, superseded_by = ?
                    WHERE id = ? AND status = 'active' AND version = ?
                    """,
                    (now, new_id, memory_id, int(row["version"])),
                )
                if cur.rowcount != 1:
                    raise VersionConflictError(f"并发修订冲突：记忆 {memory_id} 已被其他操作更新")

                conn.execute(
                    """
                    INSERT INTO memory_item (
                        id, lineage_id, version, kind, content, canonical_key,
                        boundary, scope, source_kind, status, tier, pinned,
                        evidence_ref, valid_from, valid_until, review_after,
                        created_at, confirmed_at, superseded_at, superseded_by,
                        restorable_until, idempotency_key, request_hash,
                        content_sha, tokens, embedding, embedding_dim, embedding_model
                    ) VALUES (
                        ?, ?, ?, ?, ?, ?,
                        ?, ?, 'user_explicit', 'active', ?, ?,
                        ?, ?, ?, ?,
                        ?, ?, NULL, NULL,
                        NULL, NULL, NULL,
                        ?, ?, ?, ?, ?
                    )
                    """,
                    (
                        new_id,
                        row["lineage_id"],
                        new_version,
                        kind,
                        cleaned_content,
                        row["canonical_key"],
                        row["boundary"],
                        row["scope"],
                        row["tier"],
                        int(row["pinned"]),
                        row["evidence_ref"],
                        next_from,
                        next_until,
                        next_review_after,
                        now,
                        now,
                        content_sha,
                        tokens,
                        emb_blob,
                        emb_dim,
                        self.embedding_model if emb_blob is not None else None,
                    ),
                )
                append_event(
                    conn,
                    ts=now,
                    actor=actor,
                    action="correct",
                    memory_id=new_id,
                    lineage_id=row["lineage_id"],
                    boundary=row["boundary"],
                    detail={
                        "old_id": memory_id,
                        "old_version": int(row["version"]),
                        "new_version": new_version,
                    },
                )
                new_row = conn.execute(
                    "SELECT * FROM memory_item WHERE id = ?", (new_id,)
                ).fetchone()
                return row_to_memory(new_row, origins=())
        finally:
            conn.close()

    def _collect_lineage_origins(
        self,
        conn: sqlite3.Connection,
        lineage_id: str,
    ) -> list[dict[str, str]]:
        rows = conn.execute(
            """
            SELECT DISTINCT mo.source, mo.session_id, mo.locator
            FROM memory_origin mo
            JOIN memory_item mi ON mo.memory_id = mi.id
            WHERE mi.lineage_id = ?
            ORDER BY mo.source, mo.session_id, mo.locator
            """,
            (lineage_id,),
        ).fetchall()
        return [
            {
                "source": str(r["source"]),
                "session_id": str(r["session_id"]),
                "locator": str(r["locator"]),
            }
            for r in rows
        ]

    def forget(
        self,
        memory_id: str,
        *,
        reason: str = "",
        hard: bool = False,
        boundary: str | None = None,
        actor: str = "cli",
    ) -> MemoryRecord:
        """Forget a memory (30-day reversible suppression by default; permanent if `hard=True`)."""
        now = self.now()
        conn = connect_rw(self.db_path)
        try:
            with transaction(conn):
                row = conn.execute(
                    "SELECT * FROM memory_item WHERE id = ?", (memory_id,)
                ).fetchone()
                if row is None:
                    raise NotFoundError(f"未找到记忆：{memory_id}")
                if boundary is not None and row["boundary"] != boundary:
                    raise BoundaryViolationError(
                        f"跨边界遗忘被拒绝：记忆属于 {row['boundary']!r}，当前边界为 {boundary!r}"
                    )
                if row["status"] == "tombstoned" and not hard:
                    raise VersionConflictError("永久删除（tombstoned）的记忆不能降级为可恢复状态")

                excluded = self._collect_lineage_origins(conn, row["lineage_id"])

                if hard:
                    new_status = "tombstoned"
                    restorable_until: int | None = None
                    conn.execute(
                        "UPDATE memory_tombstone SET active = 0 WHERE memory_id = ? AND hard = 0",
                        (memory_id,),
                    )
                else:
                    new_status = "suppressed"
                    restorable_until = now + DEFAULT_REVERSIBLE_TTL_DAYS * 86400

                conn.execute(
                    "UPDATE memory_item SET status = ?, restorable_until = ? WHERE id = ?",
                    (new_status, restorable_until, memory_id),
                )
                conn.execute(
                    """
                    INSERT INTO memory_tombstone (
                        lineage_id, memory_id, boundary, canonical_key, content_sha,
                        embedding, embedding_dim, excluded_origins, reason,
                        hard, restorable_until, active, created_at
                    ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?)
                    """,
                    (
                        row["lineage_id"],
                        memory_id,
                        row["boundary"],
                        row["canonical_key"],
                        row["content_sha"],
                        row["embedding"],
                        row["embedding_dim"],
                        json.dumps(excluded, ensure_ascii=False, sort_keys=True),
                        reason,
                        int(hard),
                        restorable_until,
                        now,
                    ),
                )
                append_event(
                    conn,
                    ts=now,
                    actor=actor,
                    action="forget_hard" if hard else "forget_soft",
                    memory_id=memory_id,
                    lineage_id=row["lineage_id"],
                    boundary=row["boundary"],
                    detail={
                        "reason": reason,
                        "hard": hard,
                        "restorable_until": restorable_until,
                    },
                )
                updated = conn.execute(
                    "SELECT * FROM memory_item WHERE id = ?", (memory_id,)
                ).fetchone()
                return row_to_memory(updated, origins=fetch_origins(conn, memory_id))
        finally:
            conn.close()

    def restore(
        self,
        memory_id: str,
        *,
        boundary: str | None = None,
        actor: str = "cli",
    ) -> MemoryRecord:
        """Human-only restore of a reversibly `suppressed` memory within its restore window."""
        now = self.now()
        conn = connect_rw(self.db_path)
        try:
            with transaction(conn):
                row = conn.execute(
                    "SELECT * FROM memory_item WHERE id = ?", (memory_id,)
                ).fetchone()
                if row is None:
                    raise NotFoundError(f"未找到记忆：{memory_id}")
                if boundary is not None and row["boundary"] != boundary:
                    raise BoundaryViolationError(
                        f"跨边界恢复被拒绝：记忆属于 {row['boundary']!r}，当前边界为 {boundary!r}"
                    )
                if row["status"] == "tombstoned":
                    raise VersionConflictError("永久删除（tombstoned）的记忆不可恢复")
                if row["status"] != "suppressed":
                    raise VersionConflictError(
                        f"仅 suppressed 状态可恢复，当前状态为 {row['status']!r}"
                    )
                restorable_until = row["restorable_until"]
                if restorable_until is None or now > int(restorable_until):
                    raise VersionConflictError("已超过可恢复时间窗口，无法恢复")

                conn.execute(
                    "UPDATE memory_item SET status = 'active', restorable_until = NULL "
                    "WHERE id = ?",
                    (memory_id,),
                )
                conn.execute(
                    """
                    UPDATE memory_tombstone
                    SET active = 0
                    WHERE memory_id = ? AND hard = 0 AND active = 1
                    """,
                    (memory_id,),
                )
                append_event(
                    conn,
                    ts=now,
                    actor=actor,
                    action="restore",
                    memory_id=memory_id,
                    lineage_id=row["lineage_id"],
                    boundary=row["boundary"],
                    detail={},
                )
                updated = conn.execute(
                    "SELECT * FROM memory_item WHERE id = ?", (memory_id,)
                ).fetchone()
                return row_to_memory(updated, origins=fetch_origins(conn, memory_id))
        finally:
            conn.close()

    # ── Read-only operations (`connect_ro`) ───────────────────────────────────────────────────

    def _resolve_read_target(
        self,
        *,
        cwd: Path | str | None,
        boundary: str | None,
        project: str | None,
    ) -> tuple[str, str | None, BoundaryPolicy]:
        config = self.boundaries_config()
        if cwd is not None:
            match = resolve_cwd(cwd, config)
            if match is None:
                raise BoundaryViolationError(
                    f"目录 {cwd} 未命中任何已配置边界或位于 deny 列表，已拒绝读取（fail-closed）"
                )
            if boundary is not None and boundary != match.boundary:
                raise BoundaryViolationError(
                    f"跨边界读取被拒绝：boundary={boundary!r} 与目录边界 {match.boundary!r} 不一致"
                )
            policy = config.boundaries[match.boundary]
            return match.boundary, project if project is not None else match.project, policy
        if boundary is not None:
            policy = self._require_policy(boundary)
            return policy.name, project, policy
        raise BoundaryViolationError("必须提供 cwd 或 boundary 才能读取记忆（fail-closed）")

    def get_memory(
        self,
        memory_id: str,
        *,
        boundary: str | None = None,
        cwd: Path | str | None = None,
    ) -> MemoryRecord:
        """Read a single visible memory strictly inside the caller's boundary (`connect_ro`)."""
        resolved_boundary, _, _ = self._resolve_read_target(
            cwd=cwd, boundary=boundary, project=None
        )
        try:
            conn = connect_ro(self.db_path)
        except FileNotFoundError as exc:
            raise NotFoundError(f"未找到记忆：{memory_id}") from exc
        try:
            row = conn.execute(
                "SELECT * FROM memory_item WHERE id = ?", (memory_id,)
            ).fetchone()
            if row is None:
                raise NotFoundError(f"未找到记忆：{memory_id}")
            if row["boundary"] != resolved_boundary:
                raise BoundaryViolationError(
                    f"跨边界读取被拒绝：当前边界 {resolved_boundary!r} 无权访问该记忆"
                )
            if row["status"] in ("suppressed", "tombstoned"):
                raise NotFoundError(f"记忆 {memory_id} 已遗忘或不可见")
            return row_to_memory(row, origins=fetch_origins(conn, memory_id))
        finally:
            conn.close()

    def recall(
        self,
        query: str,
        *,
        boundary: str | None = None,
        cwd: Path | str | None = None,
        project: str | None = None,
        kind: MemoryKind | None = None,
        limit: int = 8,
        include_candidates: bool = False,
        include_history: bool = False,
        as_of: str | None = None,
    ) -> list[RecallResult]:
        """Hybrid FTS5 BM25 + optional exact cosine recall strictly within one boundary."""
        resolved_boundary, resolved_project, _ = self._resolve_read_target(
            cwd=cwd, boundary=boundary, project=project
        )
        if kind is not None:
            _validate_kind(kind)
        cleaned_as_of = _validate_iso_temporal(as_of, "as_of")
        if limit <= 0:
            return []

        try:
            conn = connect_ro(self.db_path)
        except FileNotFoundError:
            return []

        now = self.now()
        try:
            where_clauses = ["m.boundary = ?"]
            params: list[Any] = [resolved_boundary]

            if resolved_project:
                where_clauses.append("(m.scope = ? OR m.scope = ?)")
                params.extend([f"boundary:{resolved_boundary}", f"project:{resolved_project}"])
            else:
                where_clauses.append("m.scope = ?")
                params.append(f"boundary:{resolved_boundary}")

            allowed_statuses = ["active"]
            if include_candidates:
                allowed_statuses.append("candidate")
            if include_history:
                allowed_statuses.append("superseded")
            status_placeholders = ", ".join("?" for _ in allowed_statuses)
            where_clauses.append(f"m.status IN ({status_placeholders})")
            params.extend(allowed_statuses)

            if kind is not None:
                where_clauses.append("m.kind = ?")
                params.append(kind)

            if cleaned_as_of is not None:
                if len(cleaned_as_of) == 10:
                    where_clauses.append(
                        "(m.valid_from IS NULL OR substr(m.valid_from, 1, 10) <= ?)"
                    )
                    where_clauses.append(
                        "(m.valid_until IS NULL OR substr(m.valid_until, 1, 10) >= ?)"
                    )
                    params.extend([cleaned_as_of, cleaned_as_of])
                else:
                    where_clauses.append("(m.valid_from IS NULL OR m.valid_from <= ?)")
                    where_clauses.append(
                        "(m.valid_until IS NULL OR "
                        "(CASE WHEN length(m.valid_until) = 10 "
                        "THEN m.valid_until || 'T23:59:59Z' ELSE m.valid_until END) >= ?)"
                    )
                    params.extend([cleaned_as_of, cleaned_as_of])

            where_sql = " AND ".join(where_clauses)
            authorized_rows = conn.execute(
                f"""
                SELECT m.* FROM memory_item m
                WHERE {where_sql}
                ORDER BY
                    m.pinned DESC,
                    COALESCE(m.confirmed_at, 0) DESC,
                    m.created_at DESC,
                    m.id ASC
                """,
                params,
            ).fetchall()

            if not authorized_rows:
                return []

            rows_by_id = {str(r["id"]): r for r in authorized_rows}
            origins_map = fetch_origins_map(conn, rows_by_id.keys())

            def _make_record(mid: str) -> MemoryRecord:
                return row_to_memory(rows_by_id[mid], origins=origins_map.get(mid, ()))

            def _is_stale(rec: MemoryRecord) -> bool:
                return rec.review_after is not None and now > rec.review_after

            cleaned_query = query.strip()
            if not cleaned_query:
                out: list[RecallResult] = []
                for row in authorized_rows[:limit]:
                    rec = _make_record(str(row["id"]))
                    out.append(
                        RecallResult(
                            memory=rec,
                            score=1.0,
                            stale=_is_stale(rec),
                            matched_by=("recent",),
                        )
                    )
                return out

            # 1. Lexical ranking via FTS5 BM25 under identical SQL authorization predicates.
            lexical_ids: list[str] = []
            lexical_source = "fts"
            fts_query = _build_fts_query(cleaned_query)
            if fts_query:
                fts_rows = conn.execute(
                    f"""
                    SELECT m.id, bm25(memory_fts) AS rank
                    FROM memory_fts
                    JOIN memory_item m ON memory_fts.rowid = m.rowid
                    WHERE memory_fts MATCH ? AND {where_sql}
                    ORDER BY rank ASC, m.pinned DESC, m.id ASC
                    """,
                    [fts_query, *params],
                ).fetchall()
                lexical_ids = [str(r["id"]) for r in fts_rows if str(r["id"]) in rows_by_id]

            if not lexical_ids:
                q_lower = cleaned_query.lower()
                sub_hits = [
                    str(r["id"])
                    for r in authorized_rows
                    if q_lower in str(r["content"]).lower()
                    or (r["canonical_key"] and q_lower in str(r["canonical_key"]).lower())
                ]
                if sub_hits:
                    lexical_ids = sub_hits
                    lexical_source = "substring"

            # 2. Optional exact semantic cosine similarity strictly over authorized rows.
            semantic_scores: dict[str, float] = {}
            semantic_ids: list[str] = []
            if self.embed_fn is not None:
                embeddable = [r for r in authorized_rows if r["embedding"] is not None]
                if embeddable:
                    _, _, q_vec = self._embed_single(cleaned_query)
                    if q_vec is not None:
                        scored_sem: list[tuple[float, str]] = []
                        for row in embeddable:
                            r_vec = decode_embedding(row["embedding"], row["embedding_dim"])
                            if r_vec is not None and r_vec.shape == q_vec.shape:
                                sim = cosine_similarity(q_vec, r_vec)
                                if sim > 0.0:
                                    scored_sem.append((sim, str(row["id"])))
                        scored_sem.sort(key=lambda pair: (-pair[0], pair[1]))
                        for sim, mid in scored_sem:
                            semantic_scores[mid] = sim
                            semantic_ids.append(mid)

            if not lexical_ids and not semantic_ids:
                return []

            # 3. Reciprocal Rank Fusion (k=60) when both signals exist.
            lex_rank = {mid: idx for idx, mid in enumerate(lexical_ids, start=1)}
            sem_rank = {mid: idx for idx, mid in enumerate(semantic_ids, start=1)}
            candidate_ids = list(dict.fromkeys([*lexical_ids, *semantic_ids]))

            ranked: list[tuple[float, int, str, tuple[str, ...]]] = []
            both_signals = bool(lexical_ids and semantic_ids)
            for mid in candidate_ids:
                matched_by: list[str] = []
                if both_signals:
                    score = 0.0
                    if mid in lex_rank:
                        score += 1.0 / (60.0 + lex_rank[mid])
                        matched_by.append(lexical_source)
                    if mid in sem_rank:
                        score += 1.0 / (60.0 + sem_rank[mid])
                        matched_by.append("semantic")
                elif lexical_ids:
                    score = 1.0 / (60.0 + lex_rank[mid])
                    matched_by.append(lexical_source)
                else:
                    score = semantic_scores[mid]
                    matched_by.append("semantic")
                ranked.append((score, int(rows_by_id[mid]["pinned"]), mid, tuple(matched_by)))

            ranked.sort(key=lambda item: (-item[0], -item[1], item[2]))
            results: list[RecallResult] = []
            for score, _, mid, matched_signals in ranked[:limit]:
                rec = _make_record(mid)
                results.append(
                    RecallResult(
                        memory=rec,
                        score=score,
                        stale=_is_stale(rec),
                        matched_by=matched_signals,
                    )
                )
            return results
        finally:
            conn.close()

    def l0_snapshot(
        self,
        *,
        boundary: str | None = None,
        cwd: Path | str | None = None,
        project: str | None = None,
        max_global: int = 8,
        max_project: int = 8,
        max_chars: int = 2400,
    ) -> L0Snapshot:
        """Build a deterministic, budgeted L0 memory snapshot via `connect_ro()`.

        Auto-hides stale items (`review_after < now`) from L0 while preserving them in L1 recall.
        """
        resolved_boundary, resolved_project, policy = self._resolve_read_target(
            cwd=cwd, boundary=boundary, project=project
        )

        def _empty() -> L0Snapshot:
            digest = hashlib.sha256(b"").hexdigest()[:8]
            return L0Snapshot(
                boundary=resolved_boundary,
                project=resolved_project,
                global_items=(),
                project_items=(),
                rendered_text="",
                snapshot_hash=digest,
                total_chars=0,
            )

        if not policy.allow_l0 or max_chars <= 0:
            return _empty()

        try:
            conn = connect_ro(self.db_path)
        except FileNotFoundError:
            return _empty()

        now = self.now()
        try:
            scopes = [f"boundary:{resolved_boundary}"]
            if resolved_project:
                scopes.append(f"project:{resolved_project}")
            placeholders = ", ".join("?" for _ in scopes)

            rows = conn.execute(
                f"""
                SELECT * FROM memory_item
                WHERE boundary = ?
                  AND status = 'active'
                  AND tier = 'L0'
                  AND scope IN ({placeholders})
                  AND (review_after IS NULL OR review_after >= ?)
                ORDER BY pinned DESC, COALESCE(confirmed_at, 0) DESC, id ASC
                """,
                [resolved_boundary, *scopes, now],
            ).fetchall()

            if not rows:
                return _empty()

            origins_map = fetch_origins_map(conn, [str(r["id"]) for r in rows])
            global_scope = f"boundary:{resolved_boundary}"
            project_scope = f"project:{resolved_project}" if resolved_project else None

            global_pool: list[MemoryRecord] = []
            project_pool: list[MemoryRecord] = []
            for row in rows:
                rec = row_to_memory(row, origins=origins_map.get(str(row["id"]), ()))
                if rec.scope == global_scope and len(global_pool) < max_global:
                    global_pool.append(rec)
                elif (
                    project_scope
                    and rec.scope == project_scope
                    and len(project_pool) < max_project
                ):
                    project_pool.append(rec)

            selected_global: list[MemoryRecord] = []
            selected_project: list[MemoryRecord] = []

            for item in global_pool:
                trial_global = [*selected_global, item]
                trial_text = _render_l0_text(
                    resolved_boundary, resolved_project, trial_global, selected_project
                )
                if len(trial_text) <= max_chars:
                    selected_global = trial_global

            for item in project_pool:
                trial_project = [*selected_project, item]
                trial_text = _render_l0_text(
                    resolved_boundary, resolved_project, selected_global, trial_project
                )
                if len(trial_text) <= max_chars:
                    selected_project = trial_project

            rendered = _render_l0_text(
                resolved_boundary, resolved_project, selected_global, selected_project
            )
            snapshot_hash = hashlib.sha256(rendered.encode("utf-8")).hexdigest()[:8]
            return L0Snapshot(
                boundary=resolved_boundary,
                project=resolved_project,
                global_items=tuple(selected_global),
                project_items=tuple(selected_project),
                rendered_text=rendered,
                snapshot_hash=snapshot_hash,
                total_chars=len(rendered),
            )
        finally:
            conn.close()

    def list_memories(
        self,
        *,
        boundary: str | None = None,
        scope: str | None = None,
        status: str | Iterable[str] | None = None,
        tier: str | None = None,
        kind: str | None = None,
        limit: int = 100,
    ) -> list[MemoryRecord]:
        """List memories via `connect_ro()` with optional filters."""
        try:
            conn = connect_ro(self.db_path)
        except FileNotFoundError:
            return []

        try:
            where: list[str] = []
            params: list[Any] = []
            if boundary is not None:
                where.append("boundary = ?")
                params.append(boundary)
            if scope is not None:
                where.append("scope = ?")
                params.append(scope)
            if status is not None:
                if isinstance(status, str):
                    where.append("status = ?")
                    params.append(status)
                else:
                    statuses = list(status)
                    if not statuses:
                        return []
                    placeholders = ", ".join("?" for _ in statuses)
                    where.append(f"status IN ({placeholders})")
                    params.extend(statuses)
            if tier is not None:
                where.append("tier = ?")
                params.append(tier)
            if kind is not None:
                where.append("kind = ?")
                params.append(kind)

            where_sql = f"WHERE {' AND '.join(where)}" if where else ""
            rows = conn.execute(
                f"""
                SELECT * FROM memory_item
                {where_sql}
                ORDER BY created_at DESC, id ASC
                LIMIT ?
                """,
                [*params, limit],
            ).fetchall()
            origins_map = fetch_origins_map(conn, [str(r["id"]) for r in rows])
            return [
                row_to_memory(row, origins=origins_map.get(str(row["id"]), ()))
                for row in rows
            ]
        finally:
            conn.close()

    def audit_events(
        self,
        *,
        boundary: str | None = None,
        limit: int = 50,
    ) -> list[AuditEvent]:
        """Read immutable audit trail entries via `connect_ro()`."""
        try:
            conn = connect_ro(self.db_path)
        except FileNotFoundError:
            return []

        try:
            if boundary is not None:
                rows = conn.execute(
                    """
                    SELECT * FROM memory_event
                    WHERE boundary = ?
                    ORDER BY ts DESC, id DESC
                    LIMIT ?
                    """,
                    (boundary, limit),
                ).fetchall()
            else:
                rows = conn.execute(
                    "SELECT * FROM memory_event ORDER BY ts DESC, id DESC LIMIT ?",
                    (limit,),
                ).fetchall()
            return [row_to_audit_event(r) for r in rows]
        finally:
            conn.close()

    def export_view(
        self,
        out_dir: Path | str | None = None,
        *,
        include_non_exportable: bool = False,
    ) -> list[Path]:
        """Write read-only Markdown views for exportable boundaries.

        Refuses writing into any `VAULT_ENTRY_DIRS` folder or the vault root itself.
        """
        default_dir = (self.vault / ".kg" / "memory" / "view").resolve()
        target_dir = Path(out_dir).resolve() if out_dir is not None else default_dir

        if target_dir == self.vault:
            raise BoundaryViolationError("禁止直接导出到知识库根目录，请使用 .kg/memory/view/")
        for entry_dir in VAULT_ENTRY_DIRS:
            forbidden = (self.vault / entry_dir).resolve()
            if target_dir == forbidden or forbidden in target_dir.parents:
                raise BoundaryViolationError(
                    f"禁止将记忆视图导出到知识库条目目录：{entry_dir}"
                )

        config = self.boundaries_config()
        allowed_boundaries = {
            name
            for name, policy in config.boundaries.items()
            if policy.exportable or include_non_exportable
        }
        if not allowed_boundaries:
            return []

        try:
            conn = connect_ro(self.db_path)
        except FileNotFoundError:
            return []

        try:
            placeholders = ", ".join("?" for _ in sorted(allowed_boundaries))
            rows = conn.execute(
                f"""
                SELECT * FROM memory_item
                WHERE status = 'active' AND boundary IN ({placeholders})
                ORDER BY boundary ASC, scope ASC, tier ASC, pinned DESC, id ASC
                """,
                sorted(allowed_boundaries),
            ).fetchall()
        finally:
            conn.close()

        grouped: dict[str, list[MemoryRecord]] = {}
        for row in rows:
            rec = row_to_memory(row)
            grouped.setdefault(rec.boundary, []).append(rec)

        if not grouped:
            return []

        target_dir.mkdir(parents=True, exist_ok=True)
        written: list[Path] = []
        for boundary_name in sorted(grouped):
            items = grouped[boundary_name]
            lines = [
                "<!-- Read-only generated memory view; do not edit manually. -->",
                f"# Atomic Memories ({boundary_name})",
                "",
            ]
            by_scope: dict[str, list[MemoryRecord]] = {}
            for item in items:
                by_scope.setdefault(item.scope, []).append(item)
            for scope_name in sorted(by_scope):
                lines.append(f"## {scope_name}")
                lines.append("")
                for item in by_scope[scope_name]:
                    pin_tag = " [pinned]" if item.pinned else ""
                    key_tag = f" `{item.canonical_key}`" if item.canonical_key else ""
                    lines.append(
                        f"- **[{item.tier}/{item.kind}]**{pin_tag}{key_tag} {item.content} "
                        f"(`{item.id}`)"
                    )
                lines.append("")

            out_file = target_dir / f"{boundary_name}.md"
            out_file.write_text("\n".join(lines).rstrip() + "\n", encoding="utf-8")
            written.append(out_file)

        return written
