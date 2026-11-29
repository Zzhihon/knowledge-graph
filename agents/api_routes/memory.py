"""/api/memory/*: local-only web triage & dispute review endpoints for atomic memories.

Security invariants:
- Router-level `require_local`: loopback `Host` only (never exposed on public snapshots).
- Every mutating `POST` endpoint additionally requires `require_same_origin_json`
  (same-origin `Origin`/`Referer` + `Content-Type: application/json`).
- All read endpoints open `memory.db` strictly via `connect_ro` (through `MemoryService`)
  and return empty results if `memory.db` does not exist yet — never creating the file.
- Dependencies `memory_vault_path` and `memory_db_override` are injectable via
  `app.dependency_overrides` for isolated tests.
"""

from __future__ import annotations

import hashlib
from datetime import UTC, datetime
from pathlib import Path  # noqa: TC003 - FastAPI resolves dependency annotations at runtime
from typing import Annotated, Any, Literal, NoReturn

from fastapi import APIRouter, Depends, HTTPException, Query
from pydantic import BaseModel, Field

from agents.local_guard import require_local, require_same_origin_json
from kg.memory.boundaries import load_boundaries_config
from kg.memory.dreaming import (
    list_skill_proposals,
    load_latest_dream,
    promote_active_memory_to_l0,
    run_dream,
)
from kg.memory.model import (
    MEMORY_KINDS,
    MEMORY_STATUSES,
    MEMORY_TIERS,
    AuditEvent,
    BoundaryViolationError,
    IdempotencyConflictError,
    MemoryRecord,
    NotFoundError,
    SensitiveContentError,
    TombstoneBlockedError,
    VersionConflictError,
)
from kg.memory.service import MemoryService
from kg.memory.store import connect_ro

router = APIRouter(
    prefix="/memory",
    tags=["memory"],
    dependencies=[Depends(require_local)],
)
write = [Depends(require_same_origin_json)]


def memory_vault_path() -> Path:
    from kg.infrastructure.config.loader import load_config

    return load_config().vault_path


def memory_db_override() -> Path | None:
    return None


def memory_service(
    vault: Annotated[Path, Depends(memory_vault_path)],
    db_override: Annotated[Path | None, Depends(memory_db_override)],
) -> MemoryService:
    return MemoryService(vault, db_path=db_override)


VaultDep = Annotated[Path, Depends(memory_vault_path)]
ServiceDep = Annotated[MemoryService, Depends(memory_service)]


def _ts_to_iso(ts: int | None) -> str | None:
    if ts is None:
        return None
    return datetime.fromtimestamp(ts, tz=UTC).isoformat().replace("+00:00", "Z")


def _serialize_record(rec: MemoryRecord, now: int) -> dict[str, Any]:
    data = rec.to_dict()
    data["stale"] = rec.review_after is not None and now > rec.review_after
    data["origins_count"] = len(rec.origins)
    data["created_at_iso"] = _ts_to_iso(rec.created_at)
    data["confirmed_at_iso"] = _ts_to_iso(rec.confirmed_at)
    data["superseded_at_iso"] = _ts_to_iso(rec.superseded_at)
    data["review_after_iso"] = _ts_to_iso(rec.review_after)
    data["restorable_until_iso"] = _ts_to_iso(rec.restorable_until)
    return data


def _serialize_audit(ev: AuditEvent) -> dict[str, Any]:
    data = ev.to_dict()
    data["ts_iso"] = _ts_to_iso(ev.ts)
    return data


def _zero_counts() -> dict[str, int]:
    return {
        "candidate": 0,
        "disputed": 0,
        "active": 0,
        "l0": 0,
        "suppressed": 0,
        "tombstoned": 0,
        "stale": 0,
    }


def _compute_counts(
    db_path: Path,
    *,
    boundary: str | None,
    scope: str | None = None,
    now: int,
) -> dict[str, int]:
    counts = _zero_counts()
    try:
        conn = connect_ro(db_path)
    except FileNotFoundError:
        return counts

    try:
        clauses: list[str] = []
        params: list[Any] = []
        if boundary is not None:
            clauses.append("boundary = ?")
            params.append(boundary)
        if scope is not None:
            clauses.append("scope = ?")
            params.append(scope)
        where = f"WHERE {' AND '.join(clauses)}" if clauses else ""
        rows = conn.execute(
            f"SELECT status, tier, review_after FROM memory_item {where}",
            params,
        ).fetchall()
        for row in rows:
            st = str(row["status"])
            if st in ("candidate", "disputed", "active", "suppressed", "tombstoned"):
                counts[st] += 1
            if st == "active":
                if str(row["tier"]) == "L0":
                    counts["l0"] += 1
                ra = row["review_after"]
                if ra is not None and now > int(ra):
                    counts["stale"] += 1
        return counts
    finally:
        conn.close()


def _compute_scopes(
    db_path: Path,
    *,
    boundary: str | None,
    statuses: list[str] | None,
) -> list[dict[str, Any]]:
    """Aggregate scope/project facets for the current boundary and status tab (`connect_ro`)."""
    try:
        conn = connect_ro(db_path)
    except FileNotFoundError:
        return []

    try:
        clauses: list[str] = []
        params: list[Any] = []
        if boundary is not None:
            clauses.append("boundary = ?")
            params.append(boundary)
        if statuses:
            placeholders = ", ".join("?" for _ in statuses)
            clauses.append(f"status IN ({placeholders})")
            params.extend(statuses)
        else:
            clauses.append("status != 'superseded'")
        where = f"WHERE {' AND '.join(clauses)}" if clauses else ""
        rows = conn.execute(
            f"""
            SELECT scope, COUNT(*) AS cnt
            FROM memory_item
            {where}
            GROUP BY scope
            """,
            params,
        ).fetchall()

        facets: list[dict[str, Any]] = []
        for row in rows:
            scope_val = str(row["scope"])
            count = int(row["cnt"])
            if scope_val.startswith("project:"):
                proj = scope_val.split(":", 1)[1]
                facets.append(
                    {
                        "scope": scope_val,
                        "label": proj,
                        "project": proj,
                        "count": count,
                    }
                )
            elif scope_val.startswith("boundary:"):
                b_name = scope_val.split(":", 1)[1]
                label = "全局" if boundary is not None else f"{b_name} 全局"
                facets.append(
                    {
                        "scope": scope_val,
                        "label": label,
                        "project": None,
                        "count": count,
                    }
                )
            else:
                facets.append(
                    {
                        "scope": scope_val,
                        "label": scope_val,
                        "project": None,
                        "count": count,
                    }
                )

        # Boundary-global scopes first, then project scopes ordered by count DESC, label ASC.
        facets.sort(
            key=lambda f: (
                0 if f["project"] is None else 1,
                -int(f["count"]),
                str(f["label"]).lower(),
            )
        )
        return facets
    finally:
        conn.close()


def _load_boundaries_meta(vault: Path) -> tuple[list[dict[str, Any]], bool, str | None]:
    try:
        cfg = load_boundaries_config(vault)
    except ValueError as exc:
        return [], False, str(exc)

    boundaries = [
        {
            "name": policy.name,
            "exportable": policy.exportable,
            "allow_write": policy.allow_write,
            "allow_l0": policy.allow_l0,
        }
        for policy in cfg.boundaries.values()
    ]
    return boundaries, bool(cfg.boundaries), None


def _raise_domain_error(exc: Exception) -> NoReturn:
    if isinstance(exc, NotFoundError):
        raise HTTPException(status_code=404, detail=str(exc)) from None
    if isinstance(exc, BoundaryViolationError):
        raise HTTPException(status_code=403, detail=str(exc)) from None
    if isinstance(exc, SensitiveContentError):
        raise HTTPException(status_code=422, detail=str(exc)) from None
    if isinstance(exc, (VersionConflictError, IdempotencyConflictError, TombstoneBlockedError)):
        raise HTTPException(status_code=409, detail=str(exc)) from None
    if isinstance(exc, ValueError):
        raise HTTPException(status_code=400, detail=str(exc)) from None
    raise exc


def _clean_optional_str(value: str | None) -> str | None:
    if value is None:
        return None
    cleaned = value.strip()
    return cleaned or None


def _matches_query(rec: MemoryRecord, q_lower: str) -> bool:
    if q_lower in rec.content.lower():
        return True
    if rec.canonical_key and q_lower in rec.canonical_key.lower():
        return True
    if q_lower in rec.scope.lower() or q_lower in rec.boundary.lower():
        return True
    if q_lower in rec.id.lower():
        return True
    return bool(rec.evidence_ref and q_lower in rec.evidence_ref.lower())


# ── Read-only endpoints (`connect_ro`) ────────────────────────────────────────────────────────


@router.get("/items")
def list_memory_items(
    vault: VaultDep,
    svc: ServiceDep,
    boundary: str | None = None,
    scope: str | None = None,
    status: str | None = None,
    tier: str | None = None,
    kind: str | None = None,
    q: str | None = None,
    stale_only: bool = False,
    limit: Annotated[int, Query(ge=1, le=1000)] = 200,
) -> dict[str, Any]:
    clean_boundary = _clean_optional_str(boundary)
    clean_scope = _clean_optional_str(scope)
    clean_tier = _clean_optional_str(tier)
    clean_kind = _clean_optional_str(kind)
    clean_q = _clean_optional_str(q)

    statuses: list[str] | None = None
    if status is not None and status.strip():
        statuses = [part.strip() for part in status.split(",") if part.strip()]
        invalid = [s for s in statuses if s not in MEMORY_STATUSES]
        if invalid:
            raise HTTPException(
                status_code=400,
                detail=f"无效的状态过滤：{', '.join(invalid)}",
            )

    if clean_tier is not None and clean_tier not in MEMORY_TIERS:
        raise HTTPException(status_code=400, detail=f"无效的层级过滤：{clean_tier}")
    if clean_kind is not None and clean_kind not in MEMORY_KINDS:
        raise HTTPException(status_code=400, detail=f"无效的类型过滤：{clean_kind}")

    now = svc.now()
    boundaries, configured, config_error = _load_boundaries_meta(vault)
    counts = _compute_counts(svc.db_path, boundary=clean_boundary, scope=clean_scope, now=now)
    scopes = _compute_scopes(svc.db_path, boundary=clean_boundary, statuses=statuses)

    fetch_limit = max(limit, 2000) if (clean_q or stale_only) else limit
    records = svc.list_memories(
        boundary=clean_boundary,
        scope=clean_scope,
        status=statuses,
        tier=clean_tier,
        kind=clean_kind,
        limit=fetch_limit,
    )

    if clean_q:
        q_lower = clean_q.lower()
        records = [r for r in records if _matches_query(r, q_lower)]
    if stale_only:
        records = [r for r in records if r.review_after is not None and now > r.review_after]
    records = records[:limit]

    payload: dict[str, Any] = {
        "items": [_serialize_record(r, now) for r in records],
        "counts": counts,
        "boundaries": boundaries,
        "scopes": scopes,
        "configured": configured,
        "db_exists": svc.db_path.is_file(),
        "now": now,
    }
    if config_error is not None:
        payload["config_error"] = config_error
    return payload


@router.get("/audit")
def list_memory_audit(
    svc: ServiceDep,
    boundary: str | None = None,
    limit: Annotated[int, Query(ge=1, le=500)] = 100,
) -> dict[str, Any]:
    clean_boundary = _clean_optional_str(boundary)
    events = svc.audit_events(boundary=clean_boundary, limit=limit)
    return {
        "events": [_serialize_audit(ev) for ev in events],
        "count": len(events),
    }


@router.get("/l0-preview")
def get_l0_preview(
    svc: ServiceDep,
    boundary: str | None = None,
    project: str | None = None,
    cwd: str | None = None,
    max_global: Annotated[int, Query(ge=1, le=50)] = 8,
    max_project: Annotated[int, Query(ge=1, le=50)] = 8,
    max_chars: Annotated[int, Query(ge=100, le=20000)] = 2400,
) -> dict[str, Any]:
    clean_boundary = _clean_optional_str(boundary)
    clean_project = _clean_optional_str(project)
    clean_cwd = _clean_optional_str(cwd)

    try:
        if clean_boundary is None and clean_cwd is None:
            cfg = svc.boundaries_config()
            if not cfg.boundaries:
                return {
                    "boundary": "",
                    "project": clean_project,
                    "snapshot_hash": hashlib.sha256(b"").hexdigest()[:8],
                    "total_chars": 0,
                    "rendered_text": "",
                    "global_items": [],
                    "project_items": [],
                }
            clean_boundary = (
                "personal" if "personal" in cfg.boundaries else next(iter(cfg.boundaries))
            )

        snap = svc.l0_snapshot(
            boundary=clean_boundary,
            project=clean_project,
            cwd=clean_cwd,
            max_global=max_global,
            max_project=max_project,
            max_chars=max_chars,
        )
    except Exception as exc:
        _raise_domain_error(exc)

    now = svc.now()
    return {
        "boundary": snap.boundary,
        "project": snap.project,
        "snapshot_hash": snap.snapshot_hash,
        "total_chars": snap.total_chars,
        "rendered_text": snap.rendered_text,
        "global_items": [_serialize_record(m, now) for m in snap.global_items],
        "project_items": [_serialize_record(m, now) for m in snap.project_items],
    }


@router.get("/dream/latest")
def get_latest_dream(vault: VaultDep) -> dict[str, Any]:
    """Return the latest saved Dreaming report (read-only, never creates DB/files)."""
    return {"report": load_latest_dream(vault)}


@router.get("/skill-proposals")
def get_skill_proposals(vault: VaultDep) -> dict[str, Any]:
    """List scrubbed `SKILL.md` proposal drafts under `.kg/memory/skill-proposals/`."""
    proposals = list_skill_proposals(vault)
    return {"proposals": proposals, "count": len(proposals)}


# ── Mutating endpoints (`require_same_origin_json`) ───────────────────────────────────────────


class ConfirmMemoryBody(BaseModel):
    promote_l0: bool = False
    supersedes_id: str | None = None
    pinned: bool | None = None


class RejectMemoryBody(BaseModel):
    reason: str = Field("", max_length=500)


class CorrectMemoryBody(BaseModel):
    content: str
    expected_version: int | None = None
    valid_from: str | None = None
    valid_until: str | None = None


class ForgetMemoryBody(BaseModel):
    reason: str = Field("", max_length=500)
    hard: bool = False


class AddMemoryBody(BaseModel):
    content: str
    kind: Literal["preference", "rule", "fact"]
    boundary: str
    scope: str | None = None
    canonical_key: str | None = None
    promote_l0: bool = False
    pinned: bool = False
    evidence_ref: str | None = None
    valid_from: str | None = None
    valid_until: str | None = None


class RunDreamBody(BaseModel):
    apply: bool = False
    consolidate: bool = True
    demote_stale: bool = True
    propose_skills: bool = True
    min_cluster: int = Field(3, ge=1, le=50)


def _ensure_db_exists_for_item(svc: MemoryService, memory_id: str) -> None:
    if not svc.db_path.is_file():
        raise HTTPException(status_code=404, detail=f"未找到记忆：{memory_id}")


@router.post("/items", dependencies=write)
def add_memory_item(body: AddMemoryBody, svc: ServiceDep) -> dict[str, Any]:
    try:
        record = svc.add(
            body.content,
            kind=body.kind,
            boundary=body.boundary.strip(),
            scope=_clean_optional_str(body.scope),
            canonical_key=_clean_optional_str(body.canonical_key),
            promote_l0=body.promote_l0,
            pinned=body.pinned,
            evidence_ref=_clean_optional_str(body.evidence_ref),
            valid_from=_clean_optional_str(body.valid_from),
            valid_until=_clean_optional_str(body.valid_until),
            actor="web",
        )
    except Exception as exc:
        _raise_domain_error(exc)
    return {"ok": True, "item": _serialize_record(record, svc.now())}


@router.post("/items/{memory_id}/confirm", dependencies=write)
def confirm_memory_item(
    memory_id: str,
    svc: ServiceDep,
    body: ConfirmMemoryBody | None = None,
) -> dict[str, Any]:
    _ensure_db_exists_for_item(svc, memory_id)
    req = body or ConfirmMemoryBody()
    try:
        record = svc.confirm(
            memory_id,
            promote_l0=req.promote_l0,
            supersedes_id=_clean_optional_str(req.supersedes_id),
            pinned=req.pinned,
            actor="web",
        )
    except VersionConflictError as exc:
        if (
            req.promote_l0
            and _clean_optional_str(req.supersedes_id) is None
            and "当前状态为 'active'" in str(exc)
        ):
            try:
                record = promote_active_memory_to_l0(
                    svc,
                    memory_id,
                    pinned=req.pinned,
                    actor="web",
                )
            except Exception as inner_exc:
                _raise_domain_error(inner_exc)
        else:
            _raise_domain_error(exc)
    except Exception as exc:
        _raise_domain_error(exc)
    return {"ok": True, "item": _serialize_record(record, svc.now())}


@router.post("/items/{memory_id}/reject", dependencies=write)
def reject_memory_item(
    memory_id: str,
    svc: ServiceDep,
    body: RejectMemoryBody | None = None,
) -> dict[str, Any]:
    _ensure_db_exists_for_item(svc, memory_id)
    req = body or RejectMemoryBody()
    try:
        record = svc.reject(memory_id, reason=req.reason.strip(), actor="web")
    except Exception as exc:
        _raise_domain_error(exc)
    return {"ok": True, "item": _serialize_record(record, svc.now())}


@router.post("/items/{memory_id}/correct", dependencies=write)
def correct_memory_item(
    memory_id: str,
    body: CorrectMemoryBody,
    svc: ServiceDep,
) -> dict[str, Any]:
    _ensure_db_exists_for_item(svc, memory_id)
    kwargs: dict[str, Any] = {
        "expected_version": body.expected_version,
        "actor": "web",
    }
    if "valid_from" in body.model_fields_set:
        kwargs["valid_from"] = body.valid_from
    if "valid_until" in body.model_fields_set:
        kwargs["valid_until"] = body.valid_until

    try:
        record = svc.correct(memory_id, body.content, **kwargs)
    except Exception as exc:
        _raise_domain_error(exc)
    return {"ok": True, "item": _serialize_record(record, svc.now())}


@router.post("/items/{memory_id}/forget", dependencies=write)
def forget_memory_item(
    memory_id: str,
    svc: ServiceDep,
    body: ForgetMemoryBody | None = None,
) -> dict[str, Any]:
    _ensure_db_exists_for_item(svc, memory_id)
    req = body or ForgetMemoryBody()
    try:
        record = svc.forget(
            memory_id,
            reason=req.reason.strip(),
            hard=req.hard,
            actor="web",
        )
    except Exception as exc:
        _raise_domain_error(exc)
    return {"ok": True, "item": _serialize_record(record, svc.now())}


@router.post("/items/{memory_id}/restore", dependencies=write)
def restore_memory_item(memory_id: str, svc: ServiceDep) -> dict[str, Any]:
    _ensure_db_exists_for_item(svc, memory_id)
    try:
        record = svc.restore(memory_id, actor="web")
    except Exception as exc:
        _raise_domain_error(exc)
    return {"ok": True, "item": _serialize_record(record, svc.now())}


@router.post("/dream/run", dependencies=write)
def run_memory_dream(
    vault: VaultDep,
    svc: ServiceDep,
    body: RunDreamBody | None = None,
) -> dict[str, Any]:
    """Run Dreaming in read-only dry-run (default) or apply mode."""
    req = body or RunDreamBody()
    try:
        report = run_dream(
            vault,
            db_path=svc.db_path,
            dry_run=not req.apply,
            consolidate=req.consolidate,
            demote_stale=req.demote_stale,
            propose_skills=req.propose_skills,
            min_cluster=req.min_cluster,
            actor="web",
        )
    except Exception as exc:
        _raise_domain_error(exc)
    return {"ok": True, "report": report.to_dict()}
