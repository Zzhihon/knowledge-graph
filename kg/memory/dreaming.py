"""Offline memory consolidation, auto-demotion, promotion proposals, and skill drafting.

Safety guarantees (enforced in code and tests):
1. NEVER auto-promotes any memory to L0 — only emits `PromotionProposal` records for explicit
   human confirmation (`kg memory confirm <id> --l0` or Web UI).
2. Auto-demotion OUT of L0 IS allowed for active, non-pinned L0 memories past `review_after`
   (`review_after < now`), logging immutable `memory_event(action="auto_demote_l0")` while
   keeping the record active and searchable in L1.
3. Conservative consolidation & conflict detection strictly within the same `(boundary, kind)`
   and compatible scope (NEVER across boundaries, NEVER across distinct `project:*` scopes).
   Never auto-deletes active memories and never silently supersedes an older confirmed active
   memory.
4. Procedural memory -> reviewable `SKILL.md` drafts read `<vault>/10-Experience/*.md` and
   `<vault>/03-Debug/*.md` strictly read-only, pass every draft through `scrubber_for(vault)`
   and `Scanner`, and write ONLY inside `<vault>/.kg/memory/skill-proposals/<slug>/SKILL.md`.
5. `dry_run=True` opens SQLite strictly via `connect_ro` (never creates `memory.db` if absent)
   and performs zero disk or DB writes unless `save_report=True` is explicitly passed.
"""

from __future__ import annotations

import json
import os
import re
import tempfile
import time
from dataclasses import dataclass, field
from datetime import UTC, datetime
from pathlib import Path
from typing import TYPE_CHECKING, Any

import frontmatter
import yaml

from agents.utils import VAULT_ENTRY_DIRS, slugify
from kg.mcp.scrub import _KNOWN_KEY, Scrubber, scrubber_for
from kg.memory.boundaries import BoundariesConfig, load_boundaries_config
from kg.memory.model import (
    BoundaryViolationError,
    MemoryRecord,
    NotFoundError,
    VersionConflictError,
)
from kg.memory.service import (
    _PRIVATE_KEY_HEADER,
    MemoryService,
    compute_tokens,
    cosine_similarity,
    decode_embedding,
    normalize_content,
)
from kg.memory.store import (
    append_event,
    connect_ro,
    connect_rw,
    count_independent_sources,
    fetch_origins,
    memory_db_path,
    row_to_memory,
    transaction,
    verify_lease,
)
from kg.plane.redact import _BEARER, _KEY_VALUE
from kg.plane.sensitive import Scanner

if TYPE_CHECKING:
    import sqlite3
    from collections.abc import Callable

    import numpy as np

_DUPLICATE_COSINE_THRESHOLD = 0.94
_DUPLICATE_JACCARD_THRESHOLD = 0.85
_SUBSET_MIN_CHARS = 12
_SUBSET_MIN_RATIO = 0.65
_PROMOTION_MIN_INDEPENDENT_SOURCES = 2

_WIN_HOME_RE = re.compile(r"[A-Za-z]:\\Users\\[^\\\s\"'`]+")
_PEM_END_RE = re.compile(r"-----END [A-Z0-9 ]*PRIVATE KEY-----")
_HOME_PATH_RE = re.compile(r"/(?:Users|home)/[^/\s\"'`]+")

_NEGATION_TOKENS: frozenset[str] = frozenset(
    {
        "not",
        "never",
        "no",
        "dont",
        "don't",
        "avoid",
        "forbid",
        "forbidden",
        "ban",
        "banned",
        "disable",
        "disabled",
        "不要",
        "禁止",
        "严禁",
        "避免",
        "勿",
        "禁用",
        "取消",
        "不能",
        "不可",
        "别用",
        "不用",
    }
)

_GENERIC_SKILL_TAGS: frozenset[str] = frozenset(
    {
        "debug",
        "experience",
        "bug",
        "fix",
        "notes",
        "note",
        "todo",
        "draft",
        "work",
        "personal",
        "misc",
        "general",
        "other",
        "summary",
        "til",
        "log",
        "daily",
        "troubleshooting",
        "排障",
        "经验",
        "笔记",
        "草稿",
    }
)

_EXCLUDED_ENTRY_STATUSES: frozenset[str] = frozenset({"superseded", "outdated", "invalid"})
_STATUS_PRIORITY: dict[str, int] = {
    "validated": 0,
    "published": 1,
    "review": 2,
    "draft": 3,
}

_SKILL_SOURCE_DIRS: tuple[str, ...] = ("10-Experience", "03-Debug")

_PREREQ_HEADING_KEYWORDS: tuple[str, ...] = (
    "前置",
    "背景",
    "环境",
    "前提",
    "依赖",
    "prereq",
    "context",
    "background",
    "setup",
)
_STEP_HEADING_KEYWORDS: tuple[str, ...] = (
    "做法",
    "步骤",
    "修复",
    "排查",
    "根因",
    "解决",
    "方案",
    "操作",
    "清单",
    "避免",
    "step",
    "fix",
    "solution",
    "checklist",
    "workflow",
    "root cause",
    "runbook",
)
_VERIFY_HEADING_KEYWORDS: tuple[str, ...] = (
    "验证",
    "测试",
    "效果",
    "检查",
    "验收",
    "判据",
    "verify",
    "validation",
    "test",
    "check",
    "result",
)


def _ts_to_iso(ts: int | None) -> str | None:
    if ts is None:
        return None
    return datetime.fromtimestamp(ts, tz=UTC).isoformat().replace("+00:00", "Z")


def _atomic_write_text(path: Path, text: str) -> None:
    """Atomically write UTF-8 text to `path` via a same-directory temp file + `os.replace`."""
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, tmp_name = tempfile.mkstemp(prefix=f".{path.name}.", suffix=".tmp", dir=str(path.parent))
    tmp_path = Path(tmp_name)
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as handle:
            handle.write(text)
            handle.flush()
            os.fsync(handle.fileno())
        os.replace(tmp_path, path)
    except BaseException:
        if tmp_path.exists():
            tmp_path.unlink(missing_ok=True)
        raise


@dataclass(frozen=True)
class ConflictProposal:
    """Detected contradiction or semantic conflict between two memories in the same boundary."""

    boundary: str
    scope: str
    kind: str
    item_a_id: str
    item_b_id: str
    item_a_content: str
    item_b_content: str
    reason: str
    similarity: float
    flagged_id: str | None = None

    def to_dict(self) -> dict[str, Any]:
        return {
            "boundary": self.boundary,
            "scope": self.scope,
            "kind": self.kind,
            "item_a_id": self.item_a_id,
            "item_b_id": self.item_b_id,
            "item_a_content": self.item_a_content,
            "item_b_content": self.item_b_content,
            "reason": self.reason,
            "similarity": round(float(self.similarity), 4),
            "flagged_id": self.flagged_id,
        }


@dataclass(frozen=True)
class DuplicateProposal:
    """Suggested duplicate merge pair (Dreaming never auto-deletes active memories)."""

    boundary: str
    scope: str
    kind: str
    keep_id: str
    duplicate_id: str
    similarity: float
    reason: str
    keep_content: str = ""
    duplicate_content: str = ""

    def to_dict(self) -> dict[str, Any]:
        return {
            "boundary": self.boundary,
            "scope": self.scope,
            "kind": self.kind,
            "keep_id": self.keep_id,
            "duplicate_id": self.duplicate_id,
            "similarity": round(float(self.similarity), 4),
            "reason": self.reason,
            "keep_content": self.keep_content,
            "duplicate_content": self.duplicate_content,
        }


@dataclass(frozen=True)
class DemotionRecord:
    """Record of an expired non-pinned L0 memory demoted (or eligible for demotion) to L1."""

    memory_id: str
    boundary: str
    scope: str
    content: str
    review_after: int
    applied: bool

    def to_dict(self) -> dict[str, Any]:
        return {
            "memory_id": self.memory_id,
            "boundary": self.boundary,
            "scope": self.scope,
            "content": self.content,
            "review_after": self.review_after,
            "review_after_iso": _ts_to_iso(self.review_after),
            "applied": self.applied,
        }


@dataclass(frozen=True)
class PromotionProposal:
    """Human-reviewable L0 promotion suggestion (Dreaming NEVER auto-promotes to L0)."""

    memory_id: str
    boundary: str
    scope: str
    kind: str
    content: str
    independent_sources: int
    pinned: bool
    reason: str
    status: str = ""

    def to_dict(self) -> dict[str, Any]:
        return {
            "memory_id": self.memory_id,
            "boundary": self.boundary,
            "scope": self.scope,
            "kind": self.kind,
            "content": self.content,
            "independent_sources": self.independent_sources,
            "pinned": self.pinned,
            "reason": self.reason,
            "status": self.status,
        }


@dataclass(frozen=True)
class SkillProposal:
    """Reviewable Agent Skill draft generated from clustered experience/debug entries."""

    slug: str
    title: str
    path: str
    trigger_tag: str
    entry_ids: list[str]
    entry_titles: list[str]
    written: bool

    def to_dict(self) -> dict[str, Any]:
        return {
            "slug": self.slug,
            "title": self.title,
            "path": self.path,
            "trigger_tag": self.trigger_tag,
            "entry_ids": list(self.entry_ids),
            "entry_titles": list(self.entry_titles),
            "written": self.written,
        }


@dataclass
class DreamReport:
    """Aggregate report produced by `run_dream`."""

    ran_at: int
    dry_run: bool
    boundaries_scanned: list[str] = field(default_factory=list)
    demotions: list[DemotionRecord] = field(default_factory=list)
    promotion_proposals: list[PromotionProposal] = field(default_factory=list)
    duplicates: list[DuplicateProposal] = field(default_factory=list)
    conflicts: list[ConflictProposal] = field(default_factory=list)
    skill_proposals: list[SkillProposal] = field(default_factory=list)
    errors: list[str] = field(default_factory=list)

    def to_dict(self) -> dict[str, Any]:
        return {
            "ran_at": self.ran_at,
            "ran_at_iso": _ts_to_iso(self.ran_at),
            "dry_run": self.dry_run,
            "boundaries_scanned": list(self.boundaries_scanned),
            "counts": {
                "demotions": len(self.demotions),
                "promotion_proposals": len(self.promotion_proposals),
                "duplicates": len(self.duplicates),
                "conflicts": len(self.conflicts),
                "skill_proposals": len(self.skill_proposals),
                "errors": len(self.errors),
            },
            "demotions": [d.to_dict() for d in self.demotions],
            "promotion_proposals": [p.to_dict() for p in self.promotion_proposals],
            "duplicates": [d.to_dict() for d in self.duplicates],
            "conflicts": [c.to_dict() for c in self.conflicts],
            "skill_proposals": [s.to_dict() for s in self.skill_proposals],
            "errors": list(self.errors),
        }


# ── Internal item representation for consolidation ────────────────────────────────────────────


@dataclass(frozen=True)
class _ConsolidationItem:
    id: str
    lineage_id: str
    version: int
    boundary: str
    scope: str
    kind: str
    status: str
    tier: str
    pinned: bool
    content: str
    canonical_key: str | None
    content_sha: str
    tokens_set: frozenset[str]
    embedding: np.ndarray | None
    created_at: int
    confirmed_at: int | None


def _row_to_consolidation_item(row: sqlite3.Row) -> _ConsolidationItem:
    content = str(row["content"])
    raw_tokens = str(row["tokens"] or "").strip()
    if not raw_tokens:
        raw_tokens = compute_tokens(content)
    toks = frozenset(tok.lower() for tok in raw_tokens.split() if tok.strip())
    emb_dim = int(row["embedding_dim"]) if row["embedding_dim"] is not None else None
    emb_vec = decode_embedding(row["embedding"], emb_dim)
    raw_key = row["canonical_key"]
    cleaned_key = str(raw_key).strip().lower() if raw_key else None
    return _ConsolidationItem(
        id=str(row["id"]),
        lineage_id=str(row["lineage_id"]),
        version=int(row["version"]),
        boundary=str(row["boundary"]),
        scope=str(row["scope"]),
        kind=str(row["kind"]),
        status=str(row["status"]),
        tier=str(row["tier"]),
        pinned=bool(row["pinned"]),
        content=content,
        canonical_key=cleaned_key or None,
        content_sha=str(row["content_sha"]),
        tokens_set=toks,
        embedding=emb_vec,
        created_at=int(row["created_at"]),
        confirmed_at=int(row["confirmed_at"]) if row["confirmed_at"] is not None else None,
    )


def _are_comparable(a: _ConsolidationItem, b: _ConsolidationItem) -> bool:
    """Strictly enforce same `(boundary, kind)` and compatible scope.

    Never compares across boundaries and never compares distinct `project:*` scopes.
    """
    if a.boundary != b.boundary or a.kind != b.kind:
        return False
    if a.scope == b.scope:
        return True
    if a.scope.startswith("project:") and b.scope.startswith("project:"):
        return False
    return bool(a.canonical_key and b.canonical_key and a.canonical_key == b.canonical_key)


def _has_negation_polarity_mismatch(text_a: str, text_b: str) -> bool:
    """Detect when one claim uses explicit negation markers and the other does not."""
    norm_a = normalize_content(text_a).lower()
    norm_b = normalize_content(text_b).lower()
    toks_a = set(re.findall(r"[a-z']+|[一-鿿]+", norm_a))
    toks_b = set(re.findall(r"[a-z']+|[一-鿿]+", norm_b))

    def _has_neg(norm: str, toks: set[str]) -> bool:
        if toks & _NEGATION_TOKENS:
            return True
        return any(
            marker in norm
            for marker in ("不要", "禁止", "严禁", "避免", "禁用", "不能", "不可", "别用", "不用")
        )

    return _has_neg(norm_a, toks_a) != _has_neg(norm_b, toks_b)


def _is_normalized_subset(text_a: str, text_b: str) -> bool:
    norm_a = normalize_content(text_a).lower()
    norm_b = normalize_content(text_b).lower()
    if not norm_a or not norm_b:
        return False
    if norm_a == norm_b:
        return True
    shorter, longer = (norm_a, norm_b) if len(norm_a) <= len(norm_b) else (norm_b, norm_a)
    if len(shorter) < _SUBSET_MIN_CHARS:
        return False
    if len(shorter) / len(longer) < _SUBSET_MIN_RATIO:
        return False
    if shorter not in longer:
        return False
    return not _has_negation_polarity_mismatch(text_a, text_b)


def _pair_similarity(a: _ConsolidationItem, b: _ConsolidationItem) -> tuple[float, str]:
    """Compute exact cosine similarity if both embeddings match dim, else Jaccard over tokens."""
    if (
        a.embedding is not None
        and b.embedding is not None
        and a.embedding.shape == b.embedding.shape
    ):
        return cosine_similarity(a.embedding, b.embedding), "cosine"
    union = a.tokens_set | b.tokens_set
    if not union:
        return (1.0 if a.content_sha == b.content_sha else 0.0), "jaccard"
    return len(a.tokens_set & b.tokens_set) / len(union), "jaccard"


def _authoritative_rank(item: _ConsolidationItem) -> tuple[int, int, int, int, int, str]:
    """Lower tuple sorts first (preferred item to keep / treat as established baseline)."""
    return (
        0 if item.status == "active" else 1,
        0 if item.tier == "L0" else 1,
        0 if item.pinned else 1,
        -item.version,
        item.confirmed_at if item.confirmed_at is not None else item.created_at,
        item.id,
    )


def _older_active_rank(item: _ConsolidationItem) -> tuple[int, int, str]:
    """Rank older confirmed active memories first so newer conflicting items are flagged."""
    return (
        item.confirmed_at if item.confirmed_at is not None else item.created_at,
        item.created_at,
        item.id,
    )


def _order_pair(
    a: _ConsolidationItem,
    b: _ConsolidationItem,
) -> tuple[_ConsolidationItem, _ConsolidationItem]:
    if _authoritative_rank(a) <= _authoritative_rank(b):
        return a, b
    return b, a


# ── DB phase helpers ──────────────────────────────────────────────────────────────────────────


def _run_demotions(
    conn: sqlite3.Connection,
    *,
    now_ts: int,
    dry_run: bool,
    actor: str,
) -> list[DemotionRecord]:
    """Demote expired non-pinned active L0 memories to L1 (or preview in dry-run)."""
    rows = conn.execute(
        """
        SELECT id, lineage_id, boundary, scope, content, review_after
        FROM memory_item
        WHERE status = 'active'
          AND tier = 'L0'
          AND pinned = 0
          AND review_after IS NOT NULL
          AND review_after < ?
        ORDER BY boundary ASC, review_after ASC, id ASC
        """,
        (now_ts,),
    ).fetchall()

    records: list[DemotionRecord] = []
    for row in rows:
        mem_id = str(row["id"])
        lineage_id = str(row["lineage_id"])
        boundary = str(row["boundary"])
        scope = str(row["scope"])
        content = str(row["content"])
        review_after = int(row["review_after"])
        applied = False

        if not dry_run:
            cur = conn.execute(
                """
                UPDATE memory_item
                SET tier = 'L1'
                WHERE id = ? AND status = 'active' AND tier = 'L0' AND pinned = 0
                """,
                (mem_id,),
            )
            if cur.rowcount == 1:
                applied = True
                append_event(
                    conn,
                    ts=now_ts,
                    actor=actor,
                    action="auto_demote_l0",
                    memory_id=mem_id,
                    lineage_id=lineage_id,
                    boundary=boundary,
                    detail={
                        "from_tier": "L0",
                        "to_tier": "L1",
                        "review_after": review_after,
                        "scope": scope,
                    },
                )

        records.append(
            DemotionRecord(
                memory_id=mem_id,
                boundary=boundary,
                scope=scope,
                content=content,
                review_after=review_after,
                applied=applied,
            )
        )
    return records


def _run_consolidation(
    conn: sqlite3.Connection,
    *,
    now_ts: int,
    dry_run: bool,
    cosine_threshold: float,
    jaccard_threshold: float,
    actor: str,
) -> tuple[list[DuplicateProposal], list[ConflictProposal], set[str]]:
    """Detect duplicates and conflicts conservatively inside each `(boundary, kind)` bucket."""
    rows = conn.execute(
        """
        SELECT
            id, lineage_id, version, boundary, scope, kind, status, tier, pinned,
            content, canonical_key, content_sha, tokens, embedding, embedding_dim,
            created_at, confirmed_at
        FROM memory_item
        WHERE status IN ('active', 'candidate')
        ORDER BY boundary ASC, kind ASC, scope ASC, created_at ASC, id ASC
        """
    ).fetchall()

    buckets: dict[tuple[str, str], list[_ConsolidationItem]] = {}
    for row in rows:
        item = _row_to_consolidation_item(row)
        buckets.setdefault((item.boundary, item.kind), []).append(item)

    duplicates: list[DuplicateProposal] = []
    conflicts: list[ConflictProposal] = []
    flagged_ids: set[str] = set()

    for (_, _), items in sorted(buckets.items()):
        count = len(items)
        if count < 2:
            continue
        for i in range(count):
            for j in range(i + 1, count):
                first = items[i]
                second = items[j]
                if not _are_comparable(first, second):
                    continue

                same_key = bool(
                    first.canonical_key
                    and second.canonical_key
                    and first.canonical_key == second.canonical_key
                )
                same_sha = first.content_sha == second.content_sha
                sim, metric = _pair_similarity(first, second)
                scope_label = (
                    first.scope
                    if first.scope == second.scope
                    else f"{first.scope} / {second.scope}"
                )

                # 1. Exact same non-empty canonical_key with different content -> ALWAYS conflict!
                if same_key and not same_sha:
                    # Preserve older confirmed active item as item_a; newer or candidate as item_b.
                    if first.status == "active" and second.status == "active":
                        item_a, item_b = (
                            (first, second)
                            if _older_active_rank(first) <= _older_active_rank(second)
                            else (second, first)
                        )
                    else:
                        item_a, item_b = _order_pair(first, second)

                    reason = f"同 canonical_key 冲突（{first.canonical_key}）"
                    flagged_id = _maybe_flag_conflict(
                        conn,
                        item_a=item_a,
                        item_b=item_b,
                        same_key=True,
                        reason=reason,
                        similarity=sim,
                        scope_label=scope_label,
                        now_ts=now_ts,
                        dry_run=dry_run,
                        actor=actor,
                        flagged_ids=flagged_ids,
                    )
                    conflicts.append(
                        ConflictProposal(
                            boundary=item_a.boundary,
                            scope=scope_label,
                            kind=item_a.kind,
                            item_a_id=item_a.id,
                            item_b_id=item_b.id,
                            item_a_content=item_a.content,
                            item_b_content=item_b.content,
                            reason=reason,
                            similarity=sim,
                            flagged_id=flagged_id,
                        )
                    )
                    continue

                # 2. Exact duplicate or very high similarity -> DuplicateProposal (no auto-delete)
                polarity_mismatch = _has_negation_polarity_mismatch(first.content, second.content)
                is_high_sim_dup = (
                    (metric == "cosine" and sim >= _DUPLICATE_COSINE_THRESHOLD)
                    or (metric == "jaccard" and sim >= _DUPLICATE_JACCARD_THRESHOLD)
                )
                if same_sha or (
                    not polarity_mismatch
                    and (is_high_sim_dup or _is_normalized_subset(first.content, second.content))
                ):
                    keep, dup = _order_pair(first, second)
                    if same_sha:
                        dup_reason = "内容完全一致（content_sha 相同）"
                        dup_sim = 1.0
                    elif is_high_sim_dup:
                        dup_reason = f"极高相似度（{metric}={sim:.2f}），建议人工合并"
                        dup_sim = sim
                    else:
                        dup_reason = "归一化文本包含关系，建议人工合并"
                        dup_sim = max(sim, 0.85)
                    duplicates.append(
                        DuplicateProposal(
                            boundary=keep.boundary,
                            scope=scope_label,
                            kind=keep.kind,
                            keep_id=keep.id,
                            duplicate_id=dup.id,
                            similarity=dup_sim,
                            reason=dup_reason,
                            keep_content=keep.content,
                            duplicate_content=dup.content,
                        )
                    )
                    continue

                # 3. Medium-high similarity (or high similarity with polarity mismatch) -> Conflict
                in_conflict_band = (
                    (metric == "cosine" and sim >= cosine_threshold)
                    or (metric == "jaccard" and sim >= jaccard_threshold)
                )
                if not same_sha and in_conflict_band:
                    item_a, item_b = _order_pair(first, second)
                    if polarity_mismatch:
                        reason = f"语义相近但极性相反（{metric}={sim:.2f}）"
                    else:
                        reason = f"高相似度但表述分歧（{metric}={sim:.2f}）"
                    flagged_id = _maybe_flag_conflict(
                        conn,
                        item_a=item_a,
                        item_b=item_b,
                        same_key=False,
                        reason=reason,
                        similarity=sim,
                        scope_label=scope_label,
                        now_ts=now_ts,
                        dry_run=dry_run,
                        actor=actor,
                        flagged_ids=flagged_ids,
                    )
                    conflicts.append(
                        ConflictProposal(
                            boundary=item_a.boundary,
                            scope=scope_label,
                            kind=item_a.kind,
                            item_a_id=item_a.id,
                            item_b_id=item_b.id,
                            item_a_content=item_a.content,
                            item_b_content=item_b.content,
                            reason=reason,
                            similarity=sim,
                            flagged_id=flagged_id,
                        )
                    )

    return duplicates, conflicts, flagged_ids


def _maybe_flag_conflict(
    conn: sqlite3.Connection,
    *,
    item_a: _ConsolidationItem,
    item_b: _ConsolidationItem,
    same_key: bool,
    reason: str,
    similarity: float,
    scope_label: str,
    now_ts: int,
    dry_run: bool,
    actor: str,
    flagged_ids: set[str],
) -> str | None:
    """Flag candidate (or newer active on same canonical_key) as `disputed` when `not dry_run`.

    Never silently supersedes an older confirmed active memory.
    """
    if dry_run:
        return None

    target: _ConsolidationItem | None = None
    other: _ConsolidationItem | None = None

    if item_a.status == "active" and item_b.status == "candidate":
        target, other = item_b, item_a
    elif item_b.status == "active" and item_a.status == "candidate":
        target, other = item_a, item_b
    elif item_a.status == "active" and item_b.status == "active" and same_key:
        # Mark the newer conflicting active item as disputed; keep older confirmed item untouched.
        if _older_active_rank(item_a) <= _older_active_rank(item_b):
            other, target = item_a, item_b
        else:
            other, target = item_b, item_a

    if target is None or other is None:
        return None

    if target.id in flagged_ids:
        return target.id

    cur = conn.execute(
        """
        UPDATE memory_item
        SET status = 'disputed'
        WHERE id = ? AND status IN ('candidate', 'active')
        """,
        (target.id,),
    )
    if cur.rowcount == 1:
        flagged_ids.add(target.id)
        append_event(
            conn,
            ts=now_ts,
            actor=actor,
            action="dream_flag_disputed",
            memory_id=target.id,
            lineage_id=target.lineage_id,
            boundary=target.boundary,
            detail={
                "conflicting_with": other.id,
                "reason": reason,
                "similarity": round(float(similarity), 4),
                "scope": scope_label,
                "canonical_key": target.canonical_key or other.canonical_key,
            },
        )
        return target.id
    return None


def _collect_promotion_proposals(
    conn: sqlite3.Connection,
    *,
    now_ts: int,
    boundaries_cfg: BoundariesConfig,
    excluded_ids: set[str],
) -> list[PromotionProposal]:
    """Emit human-reviewable L0 promotion suggestions; NEVER modifies `tier`."""
    rows = conn.execute(
        """
        SELECT id, lineage_id, boundary, scope, kind, status, content, pinned, review_after
        FROM memory_item
        WHERE tier = 'L1'
          AND status IN ('candidate', 'active')
          AND (review_after IS NULL OR review_after >= ?)
        ORDER BY pinned DESC, boundary ASC, created_at ASC, id ASC
        """,
        (now_ts,),
    ).fetchall()

    proposals: list[PromotionProposal] = []
    for row in rows:
        mem_id = str(row["id"])
        if mem_id in excluded_ids:
            continue
        boundary = str(row["boundary"])
        policy = boundaries_cfg.boundaries.get(boundary)
        if policy is not None and not policy.allow_l0:
            continue

        pinned = bool(row["pinned"])
        ind_sources = count_independent_sources(conn, str(row["lineage_id"]))

        if ind_sources >= _PROMOTION_MIN_INDEPENDENT_SOURCES and pinned:
            reason = (
                f"已置顶且来自 {ind_sources} 个独立用户会话印证，建议人工确认晋升至 L0"
            )
        elif ind_sources >= _PROMOTION_MIN_INDEPENDENT_SOURCES:
            reason = f"来自 {ind_sources} 个独立用户会话重复印证，建议人工确认晋升至 L0"
        elif pinned:
            reason = "已置顶（pinned）但仍位于 L1，建议人工确认晋升至 L0"
        else:
            continue

        proposals.append(
            PromotionProposal(
                memory_id=mem_id,
                boundary=boundary,
                scope=str(row["scope"]),
                kind=str(row["kind"]),
                content=str(row["content"]),
                independent_sources=ind_sources,
                pinned=pinned,
                reason=reason,
                status=str(row["status"]),
            )
        )

    proposals.sort(key=lambda p: (-int(p.pinned), -p.independent_sources, p.boundary, p.memory_id))
    return proposals


# ── Procedural Memory -> Reviewable Skill Proposals ───────────────────────────────────────────


@dataclass(frozen=True)
class _VaultProcedureEntry:
    entry_id: str
    title: str
    entry_type: str
    status: str
    tags: tuple[str, ...]
    rel_path: str
    content: str


def _normalize_tag(raw: str) -> str:
    cleaned = raw.strip().lstrip("#").lower()
    cleaned = re.sub(r"[\s_]+", "-", cleaned)
    cleaned = re.sub(r"-{2,}", "-", cleaned).strip("-")
    return cleaned


def _extract_tags(raw_tags: Any) -> tuple[str, ...]:
    items: list[str] = []
    if isinstance(raw_tags, list):
        for elem in raw_tags:
            if elem is not None:
                items.append(str(elem))
    elif isinstance(raw_tags, str):
        items.extend(part for part in re.split(r"[,，;；\s]+", raw_tags) if part)

    normalized: list[str] = []
    seen: set[str] = set()
    for raw in items:
        tag = _normalize_tag(raw)
        if len(tag) < 2 or tag in _GENERIC_SKILL_TAGS or tag in seen:
            continue
        seen.add(tag)
        normalized.append(tag)
    return tuple(normalized)


def _scan_procedure_entries(vault: Path) -> list[_VaultProcedureEntry]:
    """Read `<vault>/10-Experience/*.md` and `<vault>/03-Debug/*.md` strictly read-only."""
    resolved_vault = vault.resolve()
    entries: list[_VaultProcedureEntry] = []

    for dir_name in _SKILL_SOURCE_DIRS:
        dir_path = resolved_vault / dir_name
        if not dir_path.is_dir():
            continue
        default_type = "experience" if dir_name == "10-Experience" else "debug"
        for md_file in sorted(dir_path.rglob("*.md")):
            if not md_file.is_file():
                continue
            if any(part.startswith(".") for part in md_file.relative_to(dir_path).parts):
                continue
            try:
                post = frontmatter.loads(md_file.read_text(encoding="utf-8"))
            except Exception:  # noqa: BLE001 - malformed user markdown must not abort dreaming
                continue

            meta = dict(post.metadata)
            status = str(meta.get("status") or "draft").strip().lower()
            if status in _EXCLUDED_ENTRY_STATUSES:
                continue

            tags = _extract_tags(meta.get("tags"))
            if not tags:
                continue

            entry_id = str(meta.get("id") or md_file.stem).strip() or md_file.stem
            title = str(meta.get("title") or entry_id).strip() or entry_id
            entry_type = str(meta.get("type") or default_type).strip().lower()
            rel_path = md_file.relative_to(resolved_vault).as_posix()

            entries.append(
                _VaultProcedureEntry(
                    entry_id=entry_id,
                    title=title,
                    entry_type=entry_type,
                    status=status,
                    tags=tags,
                    rel_path=rel_path,
                    content=str(post.content or ""),
                )
            )

    return entries


def _is_credential_line(line: str, scanner: Scanner) -> bool:
    """Detect raw secret/credential lines that should be omitted entirely from skill drafts."""
    if _PRIVATE_KEY_HEADER.search(line):
        return True
    if _KNOWN_KEY.search(line) or _BEARER.search(line) or _KEY_VALUE.search(line):
        return True
    return any(hit.kind == "credential" for hit in scanner.scan(line))


def _scrub_line(
    line: str,
    scrubber: Scrubber,
    scanner: Scanner,
    *,
    omit_credentials: bool,
) -> str | None:
    """Scrub one line; return `None` if it has raw secrets or cannot be cleanly redacted."""
    if omit_credentials and _is_credential_line(line, scanner):
        return None
    cleaned = scrubber.text(line)
    cleaned = _WIN_HOME_RE.sub("~", cleaned)
    cleaned = _HOME_PATH_RE.sub("~", cleaned)
    if scanner.scan(cleaned):
        cleaned = scanner.redact(cleaned)
    if (
        scanner.scan(cleaned)
        or _KNOWN_KEY.search(cleaned)
        or _PRIVATE_KEY_HEADER.search(cleaned)
        or _HOME_PATH_RE.search(cleaned)
        or _WIN_HOME_RE.search(cleaned)
    ):
        return None
    return cleaned


def _scrub_skill_markdown(text: str, vault: Path) -> str:
    """Pass generated or loaded `SKILL.md` text through `scrubber_for(vault)` and `Scanner`.

    Omits raw credential/private-key blocks and masks private/public IPs, internal domains,
    tokens, and personal home paths so zero sensitive data enters a skill proposal.
    """
    scrubber = scrubber_for(vault)
    scanner = scrubber.scanner
    # Also run a baseline Scanner instance in case local artifacts config had overrides.
    baseline_scanner = Scanner()

    out_lines: list[str] = []
    in_pem_block = False
    in_frontmatter = False
    frontmatter_seen = False

    for idx, raw_line in enumerate(text.splitlines()):
        stripped = raw_line.strip()
        if idx == 0 and stripped == "---":
            in_frontmatter = True
            frontmatter_seen = True
            out_lines.append("---")
            continue
        if in_frontmatter and stripped == "---":
            in_frontmatter = False
            out_lines.append("---")
            continue

        if _PRIVATE_KEY_HEADER.search(raw_line):
            in_pem_block = True
            continue
        if in_pem_block:
            if _PEM_END_RE.search(raw_line):
                in_pem_block = False
            continue

        cleaned = _scrub_line(
            raw_line,
            scrubber,
            scanner,
            omit_credentials=not in_frontmatter,
        )
        if cleaned is None:
            if in_frontmatter and ":" in raw_line:
                key_part = raw_line.split(":", 1)[0]
                out_lines.append(f"{key_part}: '[已脱敏]'")
            continue

        if baseline_scanner.scan(cleaned):
            cleaned = baseline_scanner.redact(cleaned)
        if baseline_scanner.scan(cleaned):
            if not in_frontmatter:
                continue
            cleaned = "[已脱敏]"

        out_lines.append(cleaned)

    result = "\n".join(out_lines).rstrip() + "\n"
    # Final defense-in-depth verification on the assembled document.
    if scanner.scan(result):
        result = scanner.redact(result)
    if baseline_scanner.scan(result):
        result = baseline_scanner.redact(result)
    result = _HOME_PATH_RE.sub("~", _WIN_HOME_RE.sub("~", result))
    if frontmatter_seen and not result.startswith("---\n"):
        result = "---\n" + result
    return result


def _extract_section_bullets(
    body: str,
    heading_keywords: tuple[str, ...],
    *,
    max_items: int = 4,
) -> list[str]:
    """Extract clean concise bullets from sections matching `heading_keywords`."""
    lines = body.splitlines()
    in_target = False
    in_code_fence = False
    extracted: list[str] = []

    for raw in lines:
        stripped = raw.strip()
        if stripped.startswith("```"):
            in_code_fence = not in_code_fence
            continue
        if in_code_fence:
            continue
        if stripped.startswith("#"):
            heading_text = stripped.lstrip("#").strip().lower()
            in_target = any(kw in heading_text for kw in heading_keywords)
            continue
        if not in_target or not stripped:
            continue
        if stripped.startswith(("|", "---", "<!--")):
            continue
        bullet = re.sub(r"^(?:[-*+]|\d+[.)])\s+", "", stripped).strip()
        if len(bullet) >= 4:
            extracted.append(bullet[:220])
            if len(extracted) >= max_items:
                break
    return extracted


def _extract_fallback_points(body: str, *, max_items: int = 2) -> list[str]:
    """Extract first few non-heading, non-code summary lines when no explicit section matched."""
    in_code_fence = False
    points: list[str] = []
    for raw in body.splitlines():
        stripped = raw.strip()
        if stripped.startswith("```"):
            in_code_fence = not in_code_fence
            continue
        if in_code_fence or not stripped or stripped.startswith(("#", "|", "---", "<!--", ">")):
            continue
        bullet = re.sub(r"^(?:[-*+]|\d+[.)])\s+", "", stripped).strip()
        if len(bullet) >= 6:
            points.append(bullet[:220])
            if len(points) >= max_items:
                break
    return points


def _skill_proposals_root(vault: Path) -> Path:
    return (vault.resolve() / ".kg" / "memory" / "skill-proposals").resolve()


def _assert_safe_skill_path(vault: Path, skill_path: Path) -> Path:
    """Assert `skill_path` is strictly inside `<vault>/.kg/memory/skill-proposals/`."""
    resolved_vault = vault.resolve()
    proposals_root = _skill_proposals_root(resolved_vault)
    resolved_target = skill_path.resolve()

    if proposals_root not in resolved_target.parents:
        raise BoundaryViolationError(
            f"Skill 草案路径越界：必须位于 {proposals_root} 内部，实际为 {resolved_target}"
        )

    agents_skills_dir = (Path.home() / ".agents" / "skills").resolve()
    if resolved_target == agents_skills_dir or agents_skills_dir in resolved_target.parents:
        raise BoundaryViolationError("禁止将 Skill 草案直接写入 ~/.agents/skills/")

    for entry_dir in VAULT_ENTRY_DIRS:
        forbidden = (resolved_vault / entry_dir).resolve()
        if resolved_target == forbidden or forbidden in resolved_target.parents:
            raise BoundaryViolationError(
                f"禁止将 Skill 草案写入知识库条目目录：{entry_dir}"
            )
    return resolved_target


def _render_skill_draft(
    *,
    vault: Path,
    slug: str,
    tag: str,
    entries: list[_VaultProcedureEntry],
) -> tuple[str, str, list[str]]:
    """Build scrubbed Agent Skills `SKILL.md` content, clean title, and scrubbed entry titles."""
    scrubber = scrubber_for(vault)
    scanner = scrubber.scanner

    def _clean_short(text: str, fallback: str) -> str:
        cleaned = _scrub_line(text, scrubber, scanner, omit_credentials=True)
        if not cleaned or not cleaned.strip():
            return fallback
        return cleaned.strip()

    safe_tag = _clean_short(tag, slug)
    title = f"{safe_tag} 实践与排障技能草案"
    types_present = sorted({e.entry_type for e in entries})
    type_label = " / ".join(types_present)
    description = (
        f"基于 {len(entries)} 篇知识库 {type_label} 条目（标签：{safe_tag}）自动整理的"
        f"操作与排障技能草案，供人工复核后启用。"
    )

    frontmatter_data: dict[str, Any] = {
        "name": slug,
        "description": description,
        "generated_by": "kg-dream",
        "status": "proposal",
        "trigger_tag": safe_tag,
        "source_entries": [e.entry_id for e in entries],
    }
    fm_yaml = yaml.safe_dump(frontmatter_data, allow_unicode=True, sort_keys=False).strip()

    prereqs: list[str] = []
    steps: list[str] = []
    verifications: list[str] = []
    scrubbed_entry_titles: list[str] = []

    for entry in entries:
        clean_title = _clean_short(entry.title, entry.entry_id)
        scrubbed_entry_titles.append(clean_title)
        for item in _extract_section_bullets(entry.content, _PREREQ_HEADING_KEYWORDS, max_items=2):
            cleaned = _scrub_line(item, scrubber, scanner, omit_credentials=True)
            if cleaned and cleaned not in prereqs:
                prereqs.append(cleaned)

        entry_steps = _extract_section_bullets(entry.content, _STEP_HEADING_KEYWORDS, max_items=3)
        if not entry_steps:
            entry_steps = _extract_fallback_points(entry.content, max_items=2)
        for item in entry_steps:
            cleaned = _scrub_line(item, scrubber, scanner, omit_credentials=True)
            if cleaned:
                labeled = f"[{clean_title}] {cleaned}"
                if labeled not in steps:
                    steps.append(labeled)

        for item in _extract_section_bullets(entry.content, _VERIFY_HEADING_KEYWORDS, max_items=2):
            cleaned = _scrub_line(item, scrubber, scanner, omit_credentials=True)
            if cleaned and cleaned not in verifications:
                verifications.append(cleaned)

    if not prereqs:
        prereqs = [
            f"确认当前任务涉及 `{safe_tag}` 相关场景，并明确目标仓库、环境与变更边界。",
            "执行任何写操作前先备份或以只读/预演方式核对当前状态。",
        ]
    if not steps:
        steps = [
            f"对照来源条目逐项排查 `{safe_tag}` 已知坑点与标准操作流程。",
            "定位根因后再执行最小范围变更，避免跳过前置校验。",
        ]
    if not verifications:
        verifications = [
            "复核关键命令退出码、测试结果或日志输出，确认现象已消除且无回归。",
            "如沉淀出新的通用结论，反向更新来源条目或知识库记录。",
        ]

    lines: list[str] = [
        "---",
        fm_yaml,
        "---",
        "",
        f"# {title}",
        "",
        "> 本文件由 `kg-dream` 自动聚合生成（`status: proposal`），人工审阅确认前不会自动生效。",
        "",
        "## 适用场景",
        "",
        f"- 触发主题标签：`{safe_tag}`（聚类自 {len(entries)} 篇 `{type_label}` 条目）",
    ]
    for entry, clean_title in zip(entries, scrubbed_entry_titles, strict=True):
        lines.append(f"- 覆盖案例：{clean_title}（`{entry.entry_type}` / `{entry.status}`）")

    lines.extend(["", "## 前置条件", ""])
    for item in prereqs[:6]:
        lines.append(f"- {item}")

    lines.extend(["", "## 核心操作步骤 / 排查清单", ""])
    for idx, item in enumerate(steps[:12], start=1):
        lines.append(f"{idx}. {item}")

    lines.extend(["", "## 验证判据", ""])
    for item in verifications[:6]:
        lines.append(f"- [ ] {item}")

    lines.extend(["", "## 来源条目引用", ""])
    for entry, clean_title in zip(entries, scrubbed_entry_titles, strict=True):
        lines.append(f"- `[[{entry.entry_id}]]` — {clean_title} (`{entry.rel_path}`)")

    raw_doc = "\n".join(lines).rstrip() + "\n"
    scrubbed_doc = _scrub_skill_markdown(raw_doc, vault)
    return title, scrubbed_doc, scrubbed_entry_titles


def _propose_skills(
    vault: Path,
    *,
    dry_run: bool,
    min_cluster: int,
) -> list[SkillProposal]:
    """Cluster valid `10-Experience` & `03-Debug` entries and emit scrubbed `SKILL.md` drafts."""
    resolved_vault = vault.resolve()
    entries = _scan_procedure_entries(resolved_vault)
    if not entries:
        return []

    by_tag: dict[str, list[_VaultProcedureEntry]] = {}
    for entry in entries:
        for tag in entry.tags:
            by_tag.setdefault(tag, []).append(entry)

    threshold = max(1, int(min_cluster))
    candidate_clusters = [
        (tag, sorted(cluster, key=lambda e: (_STATUS_PRIORITY.get(e.status, 9), e.entry_id)))
        for tag, cluster in by_tag.items()
        if len(cluster) >= threshold
    ]
    candidate_clusters.sort(key=lambda pair: (-len(pair[1]), pair[0]))

    proposals_root = _skill_proposals_root(resolved_vault)
    seen_entry_sets: set[frozenset[str]] = set()
    used_slugs: set[str] = set()
    proposals: list[SkillProposal] = []

    for tag, cluster_entries in candidate_clusters:
        entry_id_set = frozenset(e.entry_id for e in cluster_entries)
        if entry_id_set in seen_entry_sets:
            continue
        seen_entry_sets.add(entry_id_set)

        base_slug = slugify(tag, max_length=48)
        if not base_slug or base_slug in (".", ".."):
            continue
        slug = base_slug
        suffix = 2
        while slug in used_slugs:
            slug = f"{base_slug}-{suffix}"
            suffix += 1
        used_slugs.add(slug)

        target_path = _assert_safe_skill_path(
            resolved_vault,
            proposals_root / slug / "SKILL.md",
        )
        rel_path = target_path.relative_to(resolved_vault).as_posix()

        title, scrubbed_markdown, scrubbed_titles = _render_skill_draft(
            vault=resolved_vault,
            slug=slug,
            tag=tag,
            entries=cluster_entries,
        )

        written = False
        if not dry_run:
            _atomic_write_text(target_path, scrubbed_markdown)
            written = True

        proposals.append(
            SkillProposal(
                slug=slug,
                title=title,
                path=rel_path,
                trigger_tag=tag,
                entry_ids=[e.entry_id for e in cluster_entries],
                entry_titles=scrubbed_titles,
                written=written,
            )
        )

    return proposals


# ── Report persistence & read-only query helpers ──────────────────────────────────────────────


def _dream_dir(vault: Path) -> Path:
    return (Path(vault).resolve() / ".kg" / "memory" / "dream").resolve()


def _save_dream_report(vault: Path, report: DreamReport) -> Path:
    dream_dir = _dream_dir(vault)
    payload = json.dumps(report.to_dict(), ensure_ascii=False, indent=2) + "\n"
    stamp = datetime.fromtimestamp(report.ran_at, tz=UTC).strftime("%Y%m%d-%H%M%S")
    archive_path = dream_dir / f"dream-{stamp}.json"
    latest_path = dream_dir / "latest.json"
    _atomic_write_text(archive_path, payload)
    _atomic_write_text(latest_path, payload)
    return latest_path


def load_latest_dream(vault: Path) -> dict[str, Any] | None:
    """Read `<vault>/.kg/memory/dream/latest.json` strictly read-only, or `None` if absent."""
    latest_path = _dream_dir(vault) / "latest.json"
    if not latest_path.is_file():
        return None
    try:
        parsed = json.loads(latest_path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError):
        return None
    return parsed if isinstance(parsed, dict) else None


def list_skill_proposals(vault: Path) -> list[dict[str, Any]]:
    """List drafted `SKILL.md` proposals under `.kg/memory/skill-proposals/` strictly read-only."""
    resolved_vault = Path(vault).resolve()
    root = _skill_proposals_root(resolved_vault)
    if not root.is_dir():
        return []

    scrubber = scrubber_for(resolved_vault)
    scanner = scrubber.scanner
    results: list[dict[str, Any]] = []

    for sub in sorted(root.iterdir()):
        if not sub.is_dir() or sub.name.startswith("."):
            continue
        skill_file = sub / "SKILL.md"
        if not skill_file.is_file():
            continue
        try:
            resolved_file = skill_file.resolve()
        except OSError:
            continue
        if root not in resolved_file.parents:
            continue

        try:
            raw_text = resolved_file.read_text(encoding="utf-8")
            stat = resolved_file.stat()
        except OSError:
            continue

        scrubbed_markdown = _scrub_skill_markdown(raw_text, resolved_vault)
        try:
            post = frontmatter.loads(scrubbed_markdown)
            meta = dict(post.metadata)
            body = str(post.content or "")
        except Exception:  # noqa: BLE001 - handle corrupted frontmatter gracefully
            meta = {}
            body = scrubbed_markdown

        title = sub.name
        for line in body.splitlines():
            stripped = line.strip()
            if stripped.startswith("# "):
                title = stripped[2:].strip() or sub.name
                break

        def _scrub_field(val: Any, default: str = "") -> str:
            text = str(val).strip() if val is not None else default
            cleaned = _scrub_line(text, scrubber, scanner, omit_credentials=True)
            return (cleaned or default).strip()

        raw_sources = meta.get("source_entries")
        source_entries: list[str] = []
        if isinstance(raw_sources, list):
            for entry in raw_sources:
                cleaned_entry = _scrub_field(entry)
                if cleaned_entry:
                    source_entries.append(cleaned_entry)

        body_preview_lines = [
            ln.strip()
            for ln in body.splitlines()
            if ln.strip() and not ln.strip().startswith(("#", ">"))
        ]
        preview = " ".join(body_preview_lines[:3])[:240]

        updated_at = int(stat.st_mtime)
        results.append(
            {
                "slug": sub.name,
                "name": _scrub_field(meta.get("name"), sub.name),
                "title": _scrub_field(title, sub.name),
                "description": _scrub_field(meta.get("description"), ""),
                "status": _scrub_field(meta.get("status"), "proposal"),
                "generated_by": _scrub_field(meta.get("generated_by"), "kg-dream"),
                "trigger_tag": _scrub_field(meta.get("trigger_tag"), sub.name),
                "source_entries": source_entries,
                "path": resolved_file.relative_to(resolved_vault).as_posix(),
                "updated_at": updated_at,
                "updated_at_iso": _ts_to_iso(updated_at),
                "preview": preview,
                "content": scrubbed_markdown,
            }
        )

    return results


# ── Explicit human promotion helper for active L1 items (Web UI one-click) ───────────────────


def promote_active_memory_to_l0(
    service: MemoryService,
    memory_id: str,
    *,
    pinned: bool | None = None,
    actor: str = "web",
) -> MemoryRecord:
    """Explicit human confirmation promoting an already-active L1 memory to L0."""
    now = service.now()
    conn = connect_rw(service.db_path)
    try:
        with transaction(conn):
            row = conn.execute(
                "SELECT * FROM memory_item WHERE id = ?",
                (memory_id,),
            ).fetchone()
            if row is None:
                raise NotFoundError(f"未找到记忆：{memory_id}")
            if row["status"] != "active":
                raise VersionConflictError(
                    f"仅 active 状态可执行 L1->L0 晋升，当前状态为 {row['status']!r}"
                )
            if row["tier"] == "L0":
                raise VersionConflictError(f"记忆 {memory_id} 已位于 L0 层")

            policy = service.boundaries_config().boundaries.get(str(row["boundary"]))
            if policy is not None and not policy.allow_l0:
                raise BoundaryViolationError(f"边界 {row['boundary']!r} 禁止提升到 L0")

            new_pinned = int(pinned) if pinned is not None else int(row["pinned"])
            conn.execute(
                "UPDATE memory_item SET tier = 'L0', pinned = ? WHERE id = ?",
                (new_pinned, memory_id),
            )
            append_event(
                conn,
                ts=now,
                actor=actor,
                action="confirm",
                memory_id=memory_id,
                lineage_id=row["lineage_id"],
                boundary=row["boundary"],
                detail={
                    "promote_l0": True,
                    "tier": "L0",
                    "from_active_l1": True,
                },
            )
            updated = conn.execute(
                "SELECT * FROM memory_item WHERE id = ?",
                (memory_id,),
            ).fetchone()
            return row_to_memory(updated, origins=fetch_origins(conn, memory_id))
    finally:
        conn.close()


# ── Main Dreaming entrypoint ──────────────────────────────────────────────────────────────────


def run_dream(
    vault: Path,
    *,
    db_path: Path | None = None,
    dry_run: bool = True,
    consolidate: bool = True,
    demote_stale: bool = True,
    propose_skills: bool = True,
    min_cluster: int = 3,
    cosine_threshold: float = 0.85,
    jaccard_threshold: float = 0.65,
    clock: Callable[[], int] | None = None,
    lease: tuple[int, str, int] | None = None,
    save_report: bool | None = None,
    actor: str = "dream",
) -> DreamReport:
    """Run offline memory consolidation, stale L0 demotion, promotion suggestions & skill drafting.

    - `dry_run=True` uses `connect_ro` (never creates `memory.db`), mutates nothing, and writes
      nothing unless `save_report=True`.
    - `dry_run=False` executes DB updates inside `BEGIN IMMEDIATE` (checking optional `lease`
      first for fencing), writes scrubbed `SKILL.md` drafts only under
      `<vault>/.kg/memory/skill-proposals/<slug>/SKILL.md`, and atomically saves `latest.json`.
    - NEVER auto-promotes any memory to L0.
    """
    resolved_vault = Path(vault).resolve()
    resolved_db = Path(db_path) if db_path is not None else memory_db_path(resolved_vault)
    now_fn = clock or (lambda: int(time.time()))
    now_ts = int(now_fn())

    report = DreamReport(ran_at=now_ts, dry_run=bool(dry_run))

    try:
        boundaries_cfg = load_boundaries_config(resolved_vault)
    except ValueError as exc:
        boundaries_cfg = BoundariesConfig(boundaries={}, deny=())
        report.errors.append(f"boundaries.yaml 解析失败：{exc}")

    # 1. Database phase (demotions, consolidation/conflicts, promotion proposals)
    if dry_run:
        ro_conn: sqlite3.Connection | None = None
        try:
            ro_conn = connect_ro(resolved_db)
        except FileNotFoundError:
            ro_conn = None

        if ro_conn is not None:
            try:
                if lease is not None:
                    job_id, owner, gen = lease
                    if not verify_lease(ro_conn, job_id, owner, gen):
                        raise VersionConflictError(
                            f"任务 #{job_id} 租约已失效，拒绝执行 dream 预演"
                            f"（owner={owner!r}, generation={gen}）"
                        )
                boundary_rows = ro_conn.execute(
                    "SELECT DISTINCT boundary FROM memory_item ORDER BY boundary ASC"
                ).fetchall()
                report.boundaries_scanned = [str(r["boundary"]) for r in boundary_rows]

                if demote_stale:
                    report.demotions = _run_demotions(
                        ro_conn, now_ts=now_ts, dry_run=True, actor=actor
                    )
                flagged_ids: set[str] = set()
                if consolidate:
                    report.duplicates, report.conflicts, flagged_ids = _run_consolidation(
                        ro_conn,
                        now_ts=now_ts,
                        dry_run=True,
                        cosine_threshold=cosine_threshold,
                        jaccard_threshold=jaccard_threshold,
                        actor=actor,
                    )
                report.promotion_proposals = _collect_promotion_proposals(
                    ro_conn,
                    now_ts=now_ts,
                    boundaries_cfg=boundaries_cfg,
                    excluded_ids=flagged_ids,
                )
            finally:
                ro_conn.close()
        elif lease is not None:
            raise VersionConflictError("记忆数据库不存在，无法校验任务租约")
    else:
        db_exists = str(resolved_db) == ":memory:" or resolved_db.exists()
        if db_exists or lease is not None:
            rw_conn = connect_rw(resolved_db)
            try:
                with transaction(rw_conn):
                    if lease is not None:
                        job_id, owner, gen = lease
                        if not verify_lease(rw_conn, job_id, owner, gen):
                            raise VersionConflictError(
                                f"任务 #{job_id} 租约已失效，拒绝执行 dream"
                                f"（owner={owner!r}, generation={gen}）"
                            )

                    boundary_rows = rw_conn.execute(
                        "SELECT DISTINCT boundary FROM memory_item ORDER BY boundary ASC"
                    ).fetchall()
                    report.boundaries_scanned = [str(r["boundary"]) for r in boundary_rows]

                    if demote_stale:
                        report.demotions = _run_demotions(
                            rw_conn, now_ts=now_ts, dry_run=False, actor=actor
                        )
                    flagged_ids = set()
                    if consolidate:
                        report.duplicates, report.conflicts, flagged_ids = _run_consolidation(
                            rw_conn,
                            now_ts=now_ts,
                            dry_run=False,
                            cosine_threshold=cosine_threshold,
                            jaccard_threshold=jaccard_threshold,
                            actor=actor,
                        )
                    report.promotion_proposals = _collect_promotion_proposals(
                        rw_conn,
                        now_ts=now_ts,
                        boundaries_cfg=boundaries_cfg,
                        excluded_ids=flagged_ids,
                    )
            finally:
                rw_conn.close()

    # 2. Procedural memory -> scrubbed SKILL.md drafts
    if propose_skills:
        try:
            report.skill_proposals = _propose_skills(
                resolved_vault,
                dry_run=dry_run,
                min_cluster=min_cluster,
            )
        except Exception as exc:  # noqa: BLE001 - capture skill drafting errors cleanly
            report.errors.append(f"技能草案生成失败：{exc}")

    # 3. Persist latest.json + timestamped archive when applying or explicitly requested
    should_save = (not dry_run) if save_report is None else bool(save_report)
    if should_save:
        _save_dream_report(resolved_vault, report)

    return report


def format_dream_autoloop(report: DreamReport) -> str:
    """Format a crisp single-line `--autoloop` status summary for Dreaming."""
    if (
        not report.demotions
        and not report.promotion_proposals
        and not report.duplicates
        and not report.conflicts
        and not report.skill_proposals
        and not report.errors
    ):
        return "没事可做：本次 Dreaming 未发现待降级、冲突、晋升或技能草案"

    if report.dry_run:
        return (
            f"Dreaming 预演：待降级 {len(report.demotions)}，"
            f"L0 晋升建议 {len(report.promotion_proposals)}，"
            f"重复 {len(report.duplicates)}，冲突 {len(report.conflicts)}，"
            f"技能草案 {len(report.skill_proposals)}，错误 {len(report.errors)}"
        )

    demoted_applied = sum(1 for d in report.demotions if d.applied)
    flagged_conflicts = sum(1 for c in report.conflicts if c.flagged_id)
    written_skills = sum(1 for s in report.skill_proposals if s.written)
    return (
        f"Dreaming 完成：降级 {demoted_applied}/{len(report.demotions)}，"
        f"L0 晋升建议 {len(report.promotion_proposals)}，"
        f"重复 {len(report.duplicates)}，"
        f"冲突标争议 {flagged_conflicts}/{len(report.conflicts)}，"
        f"技能草案 {written_skills}/{len(report.skill_proposals)}，"
        f"错误 {len(report.errors)}"
    )
