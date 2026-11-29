"""Data models, constants, and typed exceptions for the unified atomic memory store."""

from __future__ import annotations

from dataclasses import dataclass, field
from typing import Any, Literal

MemoryKind = Literal["preference", "rule", "fact"]
SourceKind = Literal["user_explicit", "user_claimed", "imported", "extracted"]
MemoryStatus = Literal[
    "candidate",
    "active",
    "disputed",
    "suppressed",
    "superseded",
    "tombstoned",
]
MemoryTier = Literal["L0", "L1"]
JobType = Literal["ingest_proposals", "index_digests", "flag_stale", "dream"]
JobStatus = Literal["queued", "leased", "done", "dead_letter"]

MEMORY_KINDS: tuple[MemoryKind, ...] = ("preference", "rule", "fact")
SOURCE_KINDS: tuple[SourceKind, ...] = (
    "user_explicit",
    "user_claimed",
    "imported",
    "extracted",
)
MEMORY_STATUSES: tuple[MemoryStatus, ...] = (
    "candidate",
    "active",
    "disputed",
    "suppressed",
    "superseded",
    "tombstoned",
)
MEMORY_TIERS: tuple[MemoryTier, ...] = ("L0", "L1")
JOB_TYPES: tuple[JobType, ...] = ("ingest_proposals", "index_digests", "flag_stale", "dream")
JOB_STATUSES: tuple[JobStatus, ...] = ("queued", "leased", "done", "dead_letter")

MAX_CONTENT_CHARS = 600
DEFAULT_REVIEW_DAYS: dict[MemoryKind, int] = {
    "fact": 30,
    "preference": 180,
    "rule": 365,
}
DEFAULT_REVERSIBLE_TTL_DAYS = 30
TOMBSTONE_COSINE_THRESHOLD = 0.90


class MemoryError(Exception):  # noqa: A001 - domain base exception required by memory contract
    """Base error for atomic memory operations."""


class BoundaryViolationError(MemoryError):
    """Raised when a caller attempts an unauthorized or cross-boundary operation."""


class SensitiveContentError(MemoryError):
    """Raised when memory content triggers the sensitive-content gate."""

    def __init__(self, message: str, *, reasons: tuple[str, ...] = ()) -> None:
        super().__init__(message)
        self.reasons = reasons


class IdempotencyConflictError(MemoryError):
    """Raised when an idempotency key is reused with a different request payload."""


class VersionConflictError(MemoryError):
    """Raised when optimistic CAS version or status precondition fails."""


class TombstoneBlockedError(MemoryError):
    """Raised when an active tombstone blocks resurrecting a forgotten memory."""

    def __init__(
        self,
        message: str,
        *,
        tombstone_id: int | None = None,
        match_type: str = "",
    ) -> None:
        super().__init__(message)
        self.tombstone_id = tombstone_id
        self.match_type = match_type


class NotFoundError(MemoryError):
    """Raised when a requested memory record does not exist or is no longer visible."""


@dataclass(frozen=True)
class OriginRecord:
    source: str
    session_id: str = ""
    locator: str = ""
    role: str = "user"
    quote_sha: str = ""
    verified: bool = False
    created_at: int = 0
    memory_id: str = ""
    id: int | None = None

    def key(self) -> tuple[str, str, str]:
        return (self.source, self.session_id, self.locator)

    def to_dict(self) -> dict[str, Any]:
        return {
            "id": self.id,
            "memory_id": self.memory_id,
            "source": self.source,
            "session_id": self.session_id,
            "locator": self.locator,
            "role": self.role,
            "quote_sha": self.quote_sha,
            "verified": self.verified,
            "created_at": self.created_at,
        }


@dataclass(frozen=True)
class MemoryRecord:
    id: str
    lineage_id: str
    version: int
    kind: MemoryKind
    content: str
    canonical_key: str | None
    boundary: str
    scope: str
    source_kind: SourceKind
    status: MemoryStatus
    tier: MemoryTier
    pinned: bool
    evidence_ref: str | None
    valid_from: str | None
    valid_until: str | None
    review_after: int | None
    created_at: int
    confirmed_at: int | None
    superseded_at: int | None
    superseded_by: str | None
    restorable_until: int | None
    idempotency_key: str | None
    request_hash: str | None
    content_sha: str
    tokens: str = ""
    embedding_dim: int | None = None
    embedding_model: str | None = None
    origins: tuple[OriginRecord, ...] = ()

    def to_dict(self) -> dict[str, Any]:
        return {
            "id": self.id,
            "lineage_id": self.lineage_id,
            "version": self.version,
            "kind": self.kind,
            "content": self.content,
            "canonical_key": self.canonical_key,
            "boundary": self.boundary,
            "scope": self.scope,
            "source_kind": self.source_kind,
            "status": self.status,
            "tier": self.tier,
            "pinned": self.pinned,
            "evidence_ref": self.evidence_ref,
            "valid_from": self.valid_from,
            "valid_until": self.valid_until,
            "review_after": self.review_after,
            "created_at": self.created_at,
            "confirmed_at": self.confirmed_at,
            "superseded_at": self.superseded_at,
            "superseded_by": self.superseded_by,
            "restorable_until": self.restorable_until,
            "idempotency_key": self.idempotency_key,
            "request_hash": self.request_hash,
            "content_sha": self.content_sha,
            "embedding_dim": self.embedding_dim,
            "embedding_model": self.embedding_model,
            "origins": [o.to_dict() for o in self.origins],
        }


@dataclass(frozen=True)
class TombstoneRecord:
    id: int
    lineage_id: str
    memory_id: str
    boundary: str
    canonical_key: str | None
    content_sha: str
    embedding_dim: int | None
    excluded_origins: tuple[dict[str, str], ...]
    reason: str
    hard: bool
    restorable_until: int | None
    active: bool
    created_at: int

    def to_dict(self) -> dict[str, Any]:
        return {
            "id": self.id,
            "lineage_id": self.lineage_id,
            "memory_id": self.memory_id,
            "boundary": self.boundary,
            "canonical_key": self.canonical_key,
            "content_sha": self.content_sha,
            "embedding_dim": self.embedding_dim,
            "excluded_origins": list(self.excluded_origins),
            "reason": self.reason,
            "hard": self.hard,
            "restorable_until": self.restorable_until,
            "active": self.active,
            "created_at": self.created_at,
        }


@dataclass(frozen=True)
class AuditEvent:
    id: int
    ts: int
    actor: str
    action: str
    memory_id: str | None
    lineage_id: str | None
    boundary: str | None
    detail: dict[str, Any] = field(default_factory=dict)

    def to_dict(self) -> dict[str, Any]:
        return {
            "id": self.id,
            "ts": self.ts,
            "actor": self.actor,
            "action": self.action,
            "memory_id": self.memory_id,
            "lineage_id": self.lineage_id,
            "boundary": self.boundary,
            "detail": self.detail,
        }


@dataclass(frozen=True)
class RecallResult:
    memory: MemoryRecord
    score: float
    stale: bool = False
    matched_by: tuple[str, ...] = ()

    def to_dict(self) -> dict[str, Any]:
        return {
            "memory": self.memory.to_dict(),
            "score": round(self.score, 6),
            "stale": self.stale,
            "matched_by": list(self.matched_by),
        }


@dataclass(frozen=True)
class L0Snapshot:
    boundary: str
    project: str | None
    global_items: tuple[MemoryRecord, ...]
    project_items: tuple[MemoryRecord, ...]
    rendered_text: str
    snapshot_hash: str
    total_chars: int

    def to_dict(self) -> dict[str, Any]:
        return {
            "boundary": self.boundary,
            "project": self.project,
            "global_items": [m.to_dict() for m in self.global_items],
            "project_items": [m.to_dict() for m in self.project_items],
            "rendered_text": self.rendered_text,
            "snapshot_hash": self.snapshot_hash,
            "total_chars": self.total_chars,
        }


@dataclass(frozen=True)
class ImportCandidate:
    index: int
    source: str
    locator: str
    kind: MemoryKind
    content: str
    boundary: str | None
    scope: str | None
    project: str | None
    canonical_key: str | None = None
    title: str = ""
    skip_reason: str | None = None

    def to_dict(self) -> dict[str, Any]:
        return {
            "index": self.index,
            "source": self.source,
            "locator": self.locator,
            "kind": self.kind,
            "content": self.content,
            "boundary": self.boundary,
            "scope": self.scope,
            "project": self.project,
            "canonical_key": self.canonical_key,
            "title": self.title,
            "skip_reason": self.skip_reason,
        }


@dataclass
class ImportReport:
    dry_run: bool
    to_import: list[ImportCandidate] = field(default_factory=list)
    imported: list[MemoryRecord] = field(default_factory=list)
    skipped_duplicate: list[ImportCandidate] = field(default_factory=list)
    skipped_tombstoned: list[ImportCandidate] = field(default_factory=list)
    skipped_sensitive: list[ImportCandidate] = field(default_factory=list)
    skipped_denied: list[ImportCandidate] = field(default_factory=list)
    skipped_unselected: list[ImportCandidate] = field(default_factory=list)

    def to_dict(self) -> dict[str, Any]:
        return {
            "dry_run": self.dry_run,
            "counts": {
                "to_import": len(self.to_import),
                "imported": len(self.imported),
                "skipped_duplicate": len(self.skipped_duplicate),
                "skipped_tombstoned": len(self.skipped_tombstoned),
                "skipped_sensitive": len(self.skipped_sensitive),
                "skipped_denied": len(self.skipped_denied),
                "skipped_unselected": len(self.skipped_unselected),
            },
            "to_import": [c.to_dict() for c in self.to_import],
            "imported": [m.to_dict() for m in self.imported],
            "skipped_duplicate": [c.to_dict() for c in self.skipped_duplicate],
            "skipped_tombstoned": [c.to_dict() for c in self.skipped_tombstoned],
            "skipped_sensitive": [c.to_dict() for c in self.skipped_sensitive],
            "skipped_denied": [c.to_dict() for c in self.skipped_denied],
            "skipped_unselected": [c.to_dict() for c in self.skipped_unselected],
        }
