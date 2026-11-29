"""Structured shadow proposal validation and guarded ingestion (`proposals.json`).

Safety guarantees:
- Strict Pydantic v2 schema validation (`extra='forbid'`, 1..600 char stripped content).
- Zero recall feedback loop: `preference` and `rule` proposals MUST carry at least one
  interactive user origin (`role == 'user'`, `headless is False`, non-empty `session_id`).
- Fail-closed boundary resolution against `BoundariesConfig` (unknown, denied, cross-boundary,
  or ambiguous project names are skipped as `'boundary_denied'`).
- Sensitive content gate runs before every write (`'sensitive_content'`).
- Writes strictly as `source_kind='extracted'`, `status='candidate'`, `tier='L1'`,
  `allow_resurrect=False`, verifying active tombstones and optional worker lease fencing inside
  the same `BEGIN IMMEDIATE` transaction.
"""

from __future__ import annotations

import hashlib
import re
from dataclasses import dataclass, field
from pathlib import Path
from typing import TYPE_CHECKING, Any, Literal

from pydantic import BaseModel, ConfigDict, Field, field_validator

from kg.memory.boundaries import (
    BoundariesConfig,
    BoundaryMatch,
    default_scope,
    resolve_cwd,
    validate_scope,
)
from kg.memory.model import (
    MAX_CONTENT_CHARS,
    BoundaryViolationError,
    IdempotencyConflictError,
    MemoryKind,
    MemoryRecord,
    OriginRecord,
    SensitiveContentError,
    TombstoneBlockedError,
)
from kg.memory.service import (
    MemoryService,
    check_sensitive_content,
    compute_content_sha,
    find_blocking_tombstone,
    normalize_content,
)
from kg.memory.store import connect_ro

if TYPE_CHECKING:
    import sqlite3

_PROJECT_SLUG_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$")
_USER_REQUIRED_KINDS: frozenset[str] = frozenset({"preference", "rule"})

ProposalRole = Literal["user", "assistant", "tool", "system"]


class ProposalOrigin(BaseModel):
    """Single provenance reference for an extracted memory proposal."""

    model_config = ConfigDict(extra="forbid")

    source: str
    session_id: str
    locator: str = ""
    role: ProposalRole = "user"
    headless: bool = False
    quote: str = ""

    @field_validator("source")
    @classmethod
    def _validate_source(cls, value: str) -> str:
        cleaned = value.strip()
        if not cleaned:
            raise ValueError("origin.source 不能为空")
        return cleaned

    @field_validator("session_id", "locator", "quote")
    @classmethod
    def _strip_text(cls, value: str) -> str:
        return value.strip()


class MemoryProposal(BaseModel):
    """Single structured shadow memory proposal emitted by capture/distill pipelines."""

    model_config = ConfigDict(extra="forbid")

    content: str
    kind: MemoryKind
    cwd: str | None = None
    project: str | None = None
    scope: str | None = None
    canonical_key: str | None = None
    evidence_ref: str | None = None
    valid_from: str | None = None
    valid_until: str | None = None
    origins: list[ProposalOrigin] = Field(default_factory=list)
    idempotency_key: str | None = None

    @field_validator("content")
    @classmethod
    def _validate_content(cls, value: str) -> str:
        cleaned = value.strip()
        if not cleaned:
            raise ValueError("proposal.content 不能为空")
        if len(cleaned) > MAX_CONTENT_CHARS:
            raise ValueError(
                f"proposal.content 超过上限（{len(cleaned)} > {MAX_CONTENT_CHARS} 字符）"
            )
        return cleaned

    @field_validator(
        "cwd",
        "project",
        "scope",
        "canonical_key",
        "evidence_ref",
        "valid_from",
        "valid_until",
        "idempotency_key",
    )
    @classmethod
    def _strip_optional(cls, value: str | None) -> str | None:
        if value is None:
            return None
        cleaned = value.strip()
        return cleaned or None


class ProposalBatch(BaseModel):
    """Top-level schema for `<vault>/.kg/capture/inbox/<batch>/proposals.json`."""

    model_config = ConfigDict(extra="forbid")

    batch_id: str
    proposals: list[MemoryProposal]

    @field_validator("batch_id")
    @classmethod
    def _validate_batch_id(cls, value: str) -> str:
        cleaned = value.strip()
        if not cleaned:
            raise ValueError("batch_id 不能为空")
        return cleaned


@dataclass
class ProposalIngestReport:
    """Structured outcome report for `ingest_proposals`."""

    batch_id: str
    path: str
    dry_run: bool
    total: int = 0
    created: int = 0
    deduplicated_origins_added: int = 0
    skipped_duplicate: int = 0
    skipped_non_user: int = 0
    skipped_boundary: int = 0
    skipped_sensitive: int = 0
    skipped_tombstoned: int = 0
    errors: list[str] = field(default_factory=list)
    records: list[MemoryRecord] = field(default_factory=list)
    decisions: list[dict[str, Any]] = field(default_factory=list)

    def to_dict(self) -> dict[str, Any]:
        return {
            "batch_id": self.batch_id,
            "path": self.path,
            "dry_run": self.dry_run,
            "total": self.total,
            "created": self.created,
            "deduplicated_origins_added": self.deduplicated_origins_added,
            "skipped_duplicate": self.skipped_duplicate,
            "skipped_non_user": self.skipped_non_user,
            "skipped_boundary": self.skipped_boundary,
            "skipped_sensitive": self.skipped_sensitive,
            "skipped_tombstoned": self.skipped_tombstoned,
            "errors": list(self.errors),
            "records": [rec.to_dict() for rec in self.records],
            "decisions": list(self.decisions),
        }


def _has_interactive_user_origin(origins: list[ProposalOrigin]) -> bool:
    return any(
        origin.role == "user" and not origin.headless and bool(origin.session_id.strip())
        for origin in origins
    )


def _to_origin_records(origins: list[ProposalOrigin]) -> tuple[OriginRecord, ...]:
    records: list[OriginRecord] = []
    for origin in origins:
        quote_sha = (
            hashlib.sha256(normalize_content(origin.quote).lower().encode("utf-8")).hexdigest()
            if origin.quote
            else ""
        )
        records.append(
            OriginRecord(
                source=origin.source,
                session_id=origin.session_id,
                locator=origin.locator,
                role=origin.role,
                quote_sha=quote_sha,
                verified=False,
            )
        )
    return tuple(records)


def _resolve_project_boundary(
    project_slug: str,
    config: BoundariesConfig,
) -> BoundaryMatch | None:
    """Resolve an unambiguous boundary owning `project_slug`, or `None` if unknown/ambiguous."""
    if not _PROJECT_SLUG_RE.match(project_slug):
        return None

    matched: dict[str, BoundaryMatch] = {}
    for policy in config.boundaries.values():
        for root in policy.roots:
            if root.exact:
                continue
            if root.container:
                candidate = root.path / project_slug
                if not candidate.is_dir():
                    continue
                resolved = resolve_cwd(candidate, config)
                if (
                    resolved is not None
                    and resolved.boundary == policy.name
                    and resolved.project == project_slug
                ):
                    matched[policy.name] = resolved
            elif root.path.name == project_slug:
                resolved = resolve_cwd(root.path, config)
                if resolved is not None and resolved.boundary == policy.name:
                    matched[policy.name] = resolved

    if len(matched) != 1:
        return None
    return next(iter(matched.values()))


def _resolve_proposal_target(
    proposal: MemoryProposal,
    config: BoundariesConfig,
) -> tuple[str, str] | None:
    """Resolve `(boundary, canonical_scope)` fail-closed from a proposal's cwd/project/scope."""
    match: BoundaryMatch | None = None
    requested_scope: str | None = proposal.scope

    if proposal.cwd is not None:
        match = resolve_cwd(proposal.cwd, config)
        if match is None or not match.allow_write:
            return None
        if requested_scope is None:
            if proposal.project is not None:
                requested_scope = f"project:{proposal.project}"
            else:
                requested_scope = default_scope(match)
    else:
        slug = proposal.project
        if slug is None and proposal.scope and proposal.scope.startswith("project:"):
            slug = proposal.scope.split(":", 1)[1].strip() or None
        if not slug:
            return None
        match = _resolve_project_boundary(slug, config)
        if match is None or not match.allow_write:
            return None
        if requested_scope is None:
            requested_scope = f"project:{slug}"

    try:
        canonical_scope, _ = validate_scope(requested_scope, match)
    except BoundaryViolationError:
        return None
    return match.boundary, canonical_scope


def _dry_run_existing_state(
    conn: sqlite3.Connection | None,
    *,
    boundary: str,
    scope: str,
    content_sha: str,
) -> tuple[str | None, set[tuple[str, str, str, str]]]:
    if conn is None:
        return None, set()
    dup = conn.execute(
        """
        SELECT id, lineage_id FROM memory_item
        WHERE boundary = ? AND scope = ? AND content_sha = ?
          AND status IN ('active', 'candidate')
        ORDER BY created_at ASC, id ASC
        LIMIT 1
        """,
        (boundary, scope, content_sha),
    ).fetchone()
    if dup is None:
        return None, set()
    rows = conn.execute(
        """
        SELECT mo.source, mo.session_id, mo.locator, mo.role
        FROM memory_origin mo
        JOIN memory_item mi ON mo.memory_id = mi.id
        WHERE mi.lineage_id = ?
        """,
        (str(dup["lineage_id"]),),
    ).fetchall()
    existing_keys = {
        (str(r["source"]), str(r["session_id"]), str(r["locator"]), str(r["role"]))
        for r in rows
    }
    return str(dup["id"]), existing_keys


def ingest_proposals(
    service: MemoryService,
    path: Path,
    *,
    dry_run: bool = False,
    lease: tuple[int, str, int] | None = None,
) -> ProposalIngestReport:
    """Validate and ingest a structured `proposals.json` batch into candidate memories.

    Raises `pydantic.ValidationError` (a subclass of `ValueError`) on malformed JSON or schema,
    and re-raises `VersionConflictError` immediately if `lease` is fenced.
    """
    resolved_path = Path(path)
    raw_text = resolved_path.read_text(encoding="utf-8")
    batch = ProposalBatch.model_validate_json(raw_text)

    report = ProposalIngestReport(
        batch_id=batch.batch_id,
        path=str(resolved_path),
        dry_run=dry_run,
        total=len(batch.proposals),
    )

    config = service.boundaries_config()
    scrubber = service.scrubber()

    ro_conn: sqlite3.Connection | None = None
    seen_dry_items: dict[tuple[str, str, str], set[tuple[str, str, str, str]]] = {}
    if dry_run:
        try:
            ro_conn = connect_ro(service.db_path)
        except FileNotFoundError:
            ro_conn = None

    try:
        for idx, proposal in enumerate(batch.proposals):
            if proposal.kind in _USER_REQUIRED_KINDS and not _has_interactive_user_origin(
                proposal.origins
            ):
                report.skipped_non_user += 1
                report.decisions.append(
                    {
                        "index": idx,
                        "action": "skipped",
                        "reason": "non_user_origin_rejected",
                        "kind": proposal.kind,
                    }
                )
                continue

            target = _resolve_proposal_target(proposal, config)
            if target is None:
                report.skipped_boundary += 1
                report.decisions.append(
                    {
                        "index": idx,
                        "action": "skipped",
                        "reason": "boundary_denied",
                        "kind": proposal.kind,
                    }
                )
                continue
            boundary, scope = target

            sensitive_reasons = check_sensitive_content(proposal.content, scrubber)
            if sensitive_reasons:
                report.skipped_sensitive += 1
                report.decisions.append(
                    {
                        "index": idx,
                        "action": "skipped",
                        "reason": "sensitive_content",
                        "details": sensitive_reasons,
                    }
                )
                continue

            origin_records = _to_origin_records(proposal.origins)

            if dry_run:
                content_sha = compute_content_sha(proposal.content)
                _, _, emb_vec = service._embed_single(proposal.content)
                if ro_conn is not None:
                    tomb_hit = find_blocking_tombstone(
                        ro_conn,
                        boundary=boundary,
                        content_sha=content_sha,
                        canonical_key=(
                            proposal.canonical_key.lower() if proposal.canonical_key else None
                        ),
                        origins=origin_records,
                        embedding_vec=emb_vec,
                    )
                    if tomb_hit is not None:
                        report.skipped_tombstoned += 1
                        report.decisions.append(
                            {
                                "index": idx,
                                "action": "skipped",
                                "reason": "tombstoned",
                                "match_type": tomb_hit[1],
                            }
                        )
                        continue

                batch_key = (boundary, scope, content_sha)
                incoming_keys = {
                    (o.source, o.session_id, o.locator, o.role) for o in origin_records
                }
                if batch_key in seen_dry_items:
                    new_keys = incoming_keys - seen_dry_items[batch_key]
                    if new_keys:
                        seen_dry_items[batch_key].update(new_keys)
                        report.deduplicated_origins_added += 1
                        report.decisions.append(
                            {
                                "index": idx,
                                "action": "deduplicated_origins_added",
                                "boundary": boundary,
                                "scope": scope,
                            }
                        )
                    else:
                        report.skipped_duplicate += 1
                        report.decisions.append(
                            {"index": idx, "action": "skipped", "reason": "duplicate"}
                        )
                    continue

                dup_id, existing_keys = _dry_run_existing_state(
                    ro_conn,
                    boundary=boundary,
                    scope=scope,
                    content_sha=content_sha,
                )
                if dup_id is not None:
                    new_keys = incoming_keys - existing_keys
                    seen_dry_items[batch_key] = set(existing_keys) | incoming_keys
                    if new_keys:
                        report.deduplicated_origins_added += 1
                        report.decisions.append(
                            {
                                "index": idx,
                                "action": "deduplicated_origins_added",
                                "memory_id": dup_id,
                                "boundary": boundary,
                                "scope": scope,
                            }
                        )
                    else:
                        report.skipped_duplicate += 1
                        report.decisions.append(
                            {
                                "index": idx,
                                "action": "skipped",
                                "reason": "duplicate",
                                "memory_id": dup_id,
                            }
                        )
                else:
                    seen_dry_items[batch_key] = set(incoming_keys)
                    report.created += 1
                    report.decisions.append(
                        {
                            "index": idx,
                            "action": "created",
                            "boundary": boundary,
                            "scope": scope,
                            "kind": proposal.kind,
                        }
                    )
                continue

            try:
                record, created, ind_sources, origins_added = service._add_extracted_with_meta(
                    proposal.content,
                    kind=proposal.kind,
                    boundary=boundary,
                    scope=scope,
                    canonical_key=proposal.canonical_key,
                    evidence_ref=proposal.evidence_ref,
                    valid_from=proposal.valid_from,
                    valid_until=proposal.valid_until,
                    idempotency_key=proposal.idempotency_key,
                    origins=origin_records,
                    actor="proposal_ingestor",
                    lease=lease,
                )
            except TombstoneBlockedError as exc:
                report.skipped_tombstoned += 1
                report.decisions.append(
                    {
                        "index": idx,
                        "action": "skipped",
                        "reason": "tombstoned",
                        "match_type": exc.match_type,
                    }
                )
            except SensitiveContentError as exc:
                report.skipped_sensitive += 1
                report.decisions.append(
                    {
                        "index": idx,
                        "action": "skipped",
                        "reason": "sensitive_content",
                        "details": list(exc.reasons),
                    }
                )
            except BoundaryViolationError:
                report.skipped_boundary += 1
                report.decisions.append(
                    {
                        "index": idx,
                        "action": "skipped",
                        "reason": "boundary_denied",
                    }
                )
            except (IdempotencyConflictError, ValueError) as exc:
                msg = f"proposal[{idx}]: {exc}"
                report.errors.append(msg)
                report.decisions.append(
                    {
                        "index": idx,
                        "action": "error",
                        "error": str(exc),
                    }
                )
            else:
                if created:
                    report.created += 1
                    report.records.append(record)
                    report.decisions.append(
                        {
                            "index": idx,
                            "action": "created",
                            "memory_id": record.id,
                            "lineage_id": record.lineage_id,
                            "independent_sources": ind_sources,
                            "boundary": record.boundary,
                            "scope": record.scope,
                        }
                    )
                elif origins_added > 0:
                    report.deduplicated_origins_added += 1
                    report.records.append(record)
                    report.decisions.append(
                        {
                            "index": idx,
                            "action": "deduplicated_origins_added",
                            "memory_id": record.id,
                            "lineage_id": record.lineage_id,
                            "origins_added": origins_added,
                            "independent_sources": ind_sources,
                            "boundary": record.boundary,
                            "scope": record.scope,
                        }
                    )
                else:
                    report.skipped_duplicate += 1
                    report.decisions.append(
                        {
                            "index": idx,
                            "action": "skipped",
                            "reason": "duplicate",
                            "memory_id": record.id,
                            "lineage_id": record.lineage_id,
                            "independent_sources": ind_sources,
                        }
                    )
    finally:
        if ro_conn is not None:
            ro_conn.close()

    return report
