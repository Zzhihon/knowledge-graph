"""Tests for Phase 3A Dreaming Engine: v3 migration, demotion, consolidation, skills & worker."""

from __future__ import annotations

import json
import sqlite3
from typing import TYPE_CHECKING

import frontmatter
import numpy as np
import pytest
import yaml
from click.testing import CliRunner

from kg.interfaces.cli.commands.memory import memory_group
from kg.memory.boundaries import boundaries_config_path
from kg.memory.dreaming import (
    _assert_safe_skill_path,
    format_dream_autoloop,
    list_skill_proposals,
    load_latest_dream,
    run_dream,
)
from kg.memory.model import BoundaryViolationError, OriginRecord, VersionConflictError
from kg.memory.service import MemoryService
from kg.memory.store import (
    _MIGRATIONS,
    SCHEMA_VERSION,
    connect_ro,
    connect_rw,
    enqueue_job,
    lease_next_job,
    memory_db_path,
)
from kg.memory.worker import run_worker_once
from kg.plane.sensitive import Scanner

if TYPE_CHECKING:
    from pathlib import Path

# Constructed from fragments so secret/privacy scanners never flag this test source.
SYNTHETIC_KEY = "sk-" + "dream" + "A1b2C3d4E5f6G7h8I9j0"
SYNTHETIC_BEARER = "Bearer " + "Zq9Xr4Lm8Np2Yw6Kt3"
SYNTHETIC_PRIVATE_IP = ".".join(["10", "99", "88", "77"])
SYNTHETIC_INTERNAL_HOST = "db-internal" + "." + "corp"
SYNTHETIC_HOME_PATH = "/" + "Users" + "/demo-person/private-notes"
SYNTHETIC_PEM_START = "-----BEGIN " + "RSA PRIVATE KEY-----"
SYNTHETIC_PEM_END = "-----END " + "RSA PRIVATE KEY-----"


class _Clock:
    def __init__(self, start: int = 1_750_000_000) -> None:
        self.now = start

    def __call__(self) -> int:
        return self.now


def _setup_vault(tmp_path: Path) -> tuple[Path, Path, Path]:
    vault = tmp_path / "vault"
    vault.mkdir()
    personal_root = tmp_path / "personal-projects"
    work_root = tmp_path / "work-projects"
    nol0_root = tmp_path / "nol0-projects"
    for root in (personal_root / "alpha", personal_root / "beta", work_root / "svc", nol0_root):
        root.mkdir(parents=True, exist_ok=True)

    cfg = {
        "boundaries": {
            "personal": {
                "exportable": True,
                "allow_write": True,
                "allow_l0": True,
                "roots": [{"path": str(personal_root), "container": True}],
            },
            "work": {
                "exportable": False,
                "allow_write": True,
                "allow_l0": True,
                "roots": [{"path": str(work_root), "container": True}],
            },
            "sandbox": {
                "exportable": False,
                "allow_write": True,
                "allow_l0": False,
                "roots": [{"path": str(nol0_root), "container": True}],
            },
        },
        "deny": [],
    }
    cfg_path = boundaries_config_path(vault)
    cfg_path.parent.mkdir(parents=True, exist_ok=True)
    cfg_path.write_text(yaml.safe_dump(cfg, allow_unicode=True), encoding="utf-8")
    return vault, personal_root, work_root


def _write_vault_entry(
    vault: Path,
    folder: str,
    entry_id: str,
    *,
    title: str,
    tags: list[str],
    status: str = "validated",
    entry_type: str = "experience",
    body: str = "",
) -> Path:
    target = vault / folder / f"{entry_id}.md"
    target.parent.mkdir(parents=True, exist_ok=True)
    meta = {
        "id": entry_id,
        "title": title,
        "type": entry_type,
        "tags": tags,
        "status": status,
        "domain": ["engineering"],
    }
    text = "---\n" + yaml.safe_dump(meta, allow_unicode=True, sort_keys=False) + "---\n\n" + body
    target.write_text(text.rstrip() + "\n", encoding="utf-8")
    return target


# ── Migration v2 -> v3 ────────────────────────────────────────────────────────────────────────


def test_migration_v2_to_v3_preserves_jobs_indexes_and_accepts_dream(tmp_path: Path) -> None:
    db = tmp_path / "upgrade.db"

    # Build a genuine v2 database whose memory_job CHECK only permitted the original 3 job types.
    raw = sqlite3.connect(str(db), isolation_level=None)
    raw.execute("PRAGMA foreign_keys = ON")
    raw.execute("BEGIN IMMEDIATE")
    for stmt in _MIGRATIONS[0]:
        raw.execute(stmt)
    raw.execute(
        """
        CREATE TABLE memory_job (
            id INTEGER PRIMARY KEY AUTOINCREMENT,
            job_type TEXT NOT NULL CHECK (
                job_type IN ('ingest_proposals', 'index_digests', 'flag_stale')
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
        """
    )
    raw.execute("CREATE INDEX idx_memory_job_status_available ON memory_job(status, available_at)")
    raw.execute("CREATE INDEX idx_memory_job_status_lease ON memory_job(status, lease_until)")
    for stmt in _MIGRATIONS[1][3:]:
        raw.execute(stmt)

    # Seed existing v2 jobs.
    raw.execute(
        """
        INSERT INTO memory_job (
            id, job_type, payload, idempotency_key, status,
            attempts, max_attempts, available_at, created_at, updated_at
        ) VALUES
            (
                1, 'flag_stale', '{"boundary":"personal"}', 'v2-key-1',
                'done', 1, 3, 1000, 1000, 1001
            ),
            (
                5, 'index_digests', '{}', 'v2-key-5',
                'queued', 0, 3, 1010, 1010, 1010
            )
        """
    )
    raw.execute("PRAGMA user_version = 2")
    raw.execute("COMMIT")

    # Confirm genuine v2 rejects job_type='dream'.
    with pytest.raises(sqlite3.IntegrityError):
        raw.execute(
            """
            INSERT INTO memory_job (
                job_type, payload, status, attempts, max_attempts,
                available_at, created_at, updated_at
            ) VALUES ('dream', '{}', 'queued', 0, 3, 1020, 1020, 1020)
            """
        )
    raw.close()

    # Opening via connect_rw upgrades v2 -> v3 atomically.
    conn = connect_rw(db)
    try:
        assert SCHEMA_VERSION == 3
        assert conn.execute("PRAGMA user_version").fetchone()[0] == 3

        rows = conn.execute(
            "SELECT id, job_type, idempotency_key, status, payload FROM memory_job ORDER BY id ASC"
        ).fetchall()
        assert [(r["id"], r["job_type"], r["idempotency_key"], r["status"]) for r in rows] == [
            (1, "flag_stale", "v2-key-1", "done"),
            (5, "index_digests", "v2-key-5", "queued"),
        ]
        assert json.loads(rows[0]["payload"]) == {"boundary": "personal"}

        indexes = {
            r[0]
            for r in conn.execute(
                "SELECT name FROM sqlite_master WHERE type = 'index' AND tbl_name = 'memory_job'"
            ).fetchall()
        }
        assert {"idx_memory_job_status_available", "idx_memory_job_status_lease"}.issubset(indexes)

        # Now enqueueing job_type="dream" works and respects AUTOINCREMENT > 5.
        dream_id, created = enqueue_job(
            conn,
            job_type="dream",
            payload={"dry_run": False},
            idempotency_key="dream:v3-test",
            now=2000,
        )
        assert created is True
        assert dream_id > 5
    finally:
        conn.close()


# ── Auto-demotion OUT of L0 ───────────────────────────────────────────────────────────────────


def test_auto_demotion_demotes_expired_unpinned_l0_preserves_pinned_and_l1(tmp_path: Path) -> None:
    vault, _, _ = _setup_vault(tmp_path)
    clock = _Clock(1_750_000_000)
    svc = MemoryService(vault, clock=clock)

    expired_l0 = svc.add(
        "Temporary release freeze applies to payments service",
        kind="fact",
        boundary="personal",
        promote_l0=True,
        pinned=False,
        review_after=clock.now - 60,
    )
    pinned_expired_l0 = svc.add(
        "Always run pytest and ruff before merging",
        kind="rule",
        boundary="personal",
        promote_l0=True,
        pinned=True,
        review_after=clock.now - 60,
    )
    fresh_l0 = svc.add(
        "Prefer concise technical summaries",
        kind="preference",
        boundary="personal",
        promote_l0=True,
        pinned=False,
        review_after=clock.now + 86400,
    )
    expired_l1 = svc.add(
        "Old fact already residing in L1 tier",
        kind="fact",
        boundary="personal",
        promote_l0=False,
        review_after=clock.now - 120,
    )

    # Dry-run previews demotion without mutating SQLite or logging audit events.
    dry = run_dream(vault, dry_run=True, consolidate=False, propose_skills=False, clock=clock)
    assert [d.memory_id for d in dry.demotions] == [expired_l0.id]
    assert dry.demotions[0].applied is False
    assert svc.get_memory(expired_l0.id, boundary="personal").tier == "L0"
    assert not [ev for ev in svc.audit_events() if ev.action == "auto_demote_l0"]
    assert load_latest_dream(vault) is None

    # Apply demotes ONLY expired_l0 -> L1 and logs auto_demote_l0.
    applied = run_dream(vault, dry_run=False, consolidate=False, propose_skills=False, clock=clock)
    assert [d.memory_id for d in applied.demotions] == [expired_l0.id]
    assert applied.demotions[0].applied is True

    demoted_rec = svc.get_memory(expired_l0.id, boundary="personal")
    assert demoted_rec.tier == "L1"
    assert demoted_rec.status == "active"

    # Still searchable in L1 recall!
    hits = svc.recall("release freeze payments", boundary="personal")
    assert [h.memory.id for h in hits] == [expired_l0.id]

    # Pinned expired L0, fresh L0, and L1 are untouched.
    assert svc.get_memory(pinned_expired_l0.id, boundary="personal").tier == "L0"
    assert svc.get_memory(fresh_l0.id, boundary="personal").tier == "L0"
    assert svc.get_memory(expired_l1.id, boundary="personal").tier == "L1"

    demote_events = [ev for ev in svc.audit_events() if ev.action == "auto_demote_l0"]
    assert len(demote_events) == 1
    assert demote_events[0].memory_id == expired_l0.id
    assert demote_events[0].detail["from_tier"] == "L0"
    assert demote_events[0].detail["to_tier"] == "L1"


# ── Promotion proposals NEVER auto-promote ────────────────────────────────────────────────────


def test_promotion_proposals_suggest_only_and_never_auto_promote_l0(tmp_path: Path) -> None:
    vault, _, _ = _setup_vault(tmp_path)
    clock = _Clock(1_750_000_000)
    svc = MemoryService(vault, clock=clock)

    # Candidate confirmed by 2 independent user sessions -> eligible promotion proposal.
    rec_multi, _, _ = svc.add_extracted(
        "Prefer explicit error messages over silent fallbacks",
        kind="preference",
        boundary="personal",
        scope="boundary:personal",
        origins=[
            OriginRecord(source="claude", session_id="sess-1", locator="0-10", role="user"),
        ],
    )
    svc.add_extracted(
        "Prefer explicit error messages over silent fallbacks",
        kind="preference",
        boundary="personal",
        scope="boundary:personal",
        origins=[
            OriginRecord(source="codex", session_id="sess-2", locator="0-20", role="user"),
        ],
    )

    # Active pinned L1 -> eligible promotion proposal.
    rec_pinned = svc.add(
        "Use strict type annotations for public APIs",
        kind="rule",
        boundary="personal",
        promote_l0=False,
        pinned=True,
    )

    # Single-session unpinned candidate -> NOT proposed.
    svc.add_extracted(
        "Single mention preference should stay in L1",
        kind="preference",
        boundary="personal",
        scope="boundary:personal",
        origins=[
            OriginRecord(source="claude", session_id="sess-only", locator="0-5", role="user"),
        ],
    )

    # Boundary with allow_l0=False -> NEVER proposed even with 2 independent sessions.
    svc.add_extracted(
        "Sandbox rule should never be proposed for L0",
        kind="rule",
        boundary="sandbox",
        scope="boundary:sandbox",
        origins=[
            OriginRecord(source="claude", session_id="sb-1", locator="0-5", role="user"),
            OriginRecord(source="claude", session_id="sb-2", locator="0-8", role="user"),
        ],
    )

    report = run_dream(vault, dry_run=False, consolidate=False, propose_skills=False, clock=clock)
    proposed_ids = {p.memory_id for p in report.promotion_proposals}
    assert proposed_ids == {rec_multi.id, rec_pinned.id}

    by_id = {p.memory_id: p for p in report.promotion_proposals}
    assert by_id[rec_multi.id].independent_sources == 2
    assert by_id[rec_pinned.id].pinned is True

    # STRICT GUARDRAIL: ZERO memories were auto-promoted to L0 even with dry_run=False!
    conn = connect_ro(svc.db_path)
    try:
        l0_count = conn.execute("SELECT COUNT(*) FROM memory_item WHERE tier = 'L0'").fetchone()[0]
        assert l0_count == 0
    finally:
        conn.close()
    assert svc.get_memory(rec_multi.id, boundary="personal").tier == "L1"
    assert svc.get_memory(rec_multi.id, boundary="personal").status == "candidate"
    assert svc.get_memory(rec_pinned.id, boundary="personal").tier == "L1"


# ── Cross-boundary & cross-project isolation ──────────────────────────────────────────────────


def test_cross_boundary_and_cross_project_isolation(tmp_path: Path) -> None:
    vault, _, _ = _setup_vault(tmp_path)
    clock = _Clock(1_750_000_000)
    svc = MemoryService(vault, clock=clock)

    # Identical content & canonical_key across work vs personal -> NEVER match.
    svc.add(
        "Always run linter before commit",
        kind="rule",
        boundary="personal",
        scope="boundary:personal",
        canonical_key="ci.lint",
    )
    svc.add(
        "Always run linter before commit",
        kind="rule",
        boundary="work",
        scope="boundary:work",
        canonical_key="ci.lint",
    )

    # Different project scopes within same boundary, even sharing canonical_key -> NEVER conflict.
    svc.add(
        "Use npm package manager for frontend builds",
        kind="preference",
        boundary="personal",
        scope="project:alpha",
        canonical_key="pkg.manager",
    )
    svc.add(
        "Use pnpm package manager for frontend builds",
        kind="preference",
        boundary="personal",
        scope="project:beta",
        canonical_key="pkg.manager",
    )

    report = run_dream(vault, dry_run=False, demote_stale=False, propose_skills=False, clock=clock)
    assert report.duplicates == []
    assert report.conflicts == []
    assert set(report.boundaries_scanned) == {"personal", "work"}


# ── Conflicts (canonical_key, cosine, Jaccard) & Duplicates ───────────────────────────────────


def test_canonical_key_conflict_flags_candidate_and_newer_active_only_on_apply(
    tmp_path: Path,
) -> None:
    vault, _, _ = _setup_vault(tmp_path)
    clock = _Clock(1_750_000_000)
    svc = MemoryService(vault, clock=clock)

    older_active = svc.add(
        "Use pytest for all backend unit tests",
        kind="rule",
        boundary="personal",
        scope="boundary:personal",
        canonical_key="test.runner",
    )
    clock.now += 100
    conflicting_candidate = svc.propose(
        "Use unittest instead of pytest for backend tests",
        kind="rule",
        boundary="personal",
        scope="boundary:personal",
        canonical_key="test.runner",
    )

    # Two active items with same canonical_key in a separate project scope.
    clock.now += 100
    older_proj_active = svc.add(
        "Format frontend code with Biome",
        kind="preference",
        boundary="personal",
        scope="project:alpha",
        canonical_key="fmt.tool",
    )
    clock.now += 100
    newer_proj_active = svc.add(
        "Format frontend code with Prettier",
        kind="preference",
        boundary="personal",
        scope="project:alpha",
        canonical_key="fmt.tool",
    )

    # Dry-run: detects both conflicts, writes ZERO mutations!
    dry = run_dream(vault, dry_run=True, demote_stale=False, propose_skills=False, clock=clock)
    assert len(dry.conflicts) == 2
    assert all(c.flagged_id is None for c in dry.conflicts)
    assert svc.get_memory(conflicting_candidate.id, boundary="personal").status == "candidate"
    assert svc.get_memory(newer_proj_active.id, boundary="personal").status == "active"

    # Apply: marks candidate and newer active as disputed; NEVER touches older confirmed actives!
    applied = run_dream(vault, dry_run=False, demote_stale=False, propose_skills=False, clock=clock)
    assert len(applied.conflicts) == 2
    flagged = {c.flagged_id for c in applied.conflicts}
    assert flagged == {conflicting_candidate.id, newer_proj_active.id}

    assert svc.get_memory(older_active.id, boundary="personal").status == "active"
    assert svc.get_memory(conflicting_candidate.id, boundary="personal").status == "disputed"
    assert svc.get_memory(older_proj_active.id, boundary="personal").status == "active"
    assert svc.get_memory(newer_proj_active.id, boundary="personal").status == "disputed"

    flag_events = [ev for ev in svc.audit_events() if ev.action == "dream_flag_disputed"]
    assert {ev.memory_id for ev in flag_events} == {conflicting_candidate.id, newer_proj_active.id}


def test_cosine_and_jaccard_similarity_conflict_and_duplicate_classification(
    tmp_path: Path,
) -> None:
    vault, _, _ = _setup_vault(tmp_path)
    clock = _Clock(1_750_000_000)

    # Deterministic vector embedder producing controlled cosine similarities:
    # - base vs conflict_cos -> cos = 0.88 (in [0.85, 0.94) -> conflict)
    # - base vs dup_cos -> cos = 0.98 (>= 0.94 -> duplicate, NEVER auto-deleted)
    def _embed(texts: list[str]) -> np.ndarray:
        vecs = []
        for t in texts:
            if "COS_BASE" in t:
                vecs.append([1.0, 0.0, 0.0, 0.0])
            elif "COS_CONFLICT" in t:
                # cos([1, 0, ...], [0.88, 0.475, ...]) ~= 0.88
                vecs.append([0.88, 0.47497, 0.0, 0.0])
            elif "COS_DUP" in t:
                # cos([1, 0, ...], [0.98, 0.199, ...]) ~= 0.98
                vecs.append([0.98, 0.19899, 0.0, 0.0])
            else:
                vecs.append([0.0, 0.0, 1.0, 0.0])
        return np.asarray(vecs, dtype=np.float32)

    svc_emb = MemoryService(vault, embed_fn=_embed, embedding_model="test-vec", clock=clock)
    cos_base = svc_emb.add(
        "COS_BASE deploy staging cluster on Friday mornings",
        kind="rule",
        boundary="personal",
        scope="project:alpha",
    )
    cos_conflict = svc_emb.propose(
        "COS_CONFLICT deploy staging cluster on Monday evenings",
        kind="rule",
        boundary="personal",
        scope="project:alpha",
    )
    cos_dup = svc_emb.propose(
        "COS_DUP deploy staging cluster every Friday morning",
        kind="rule",
        boundary="personal",
        scope="project:alpha",
    )

    # Without embeddings: Jaccard overlap in [0.65, 0.85) -> conflict.
    svc_no_emb = MemoryService(vault, embed_fn=None, clock=clock)
    jac_active = svc_no_emb.add(
        "alpha beta gamma delta epsilon zeta eta",
        kind="fact",
        boundary="personal",
        scope="project:beta",
    )
    jac_conflict = svc_no_emb.propose(
        "alpha beta gamma delta epsilon zeta theta",
        kind="fact",
        boundary="personal",
        scope="project:beta",
    )

    report = run_dream(vault, dry_run=False, demote_stale=False, propose_skills=False, clock=clock)

    # Duplicate proposal emitted for cos_dup, neither deleted!
    assert any(
        d.keep_id == cos_base.id and d.duplicate_id == cos_dup.id for d in report.duplicates
    )
    assert svc_no_emb.get_memory(cos_base.id, boundary="personal").status == "active"
    assert svc_no_emb.get_memory(cos_dup.id, boundary="personal").status == "candidate"

    # Both cosine conflict and Jaccard conflict flagged their candidates as disputed!
    flagged_ids = {c.flagged_id for c in report.conflicts if c.flagged_id}
    assert cos_conflict.id in flagged_ids
    assert jac_conflict.id in flagged_ids
    assert svc_no_emb.get_memory(cos_conflict.id, boundary="personal").status == "disputed"
    assert svc_no_emb.get_memory(jac_conflict.id, boundary="personal").status == "disputed"
    assert svc_no_emb.get_memory(jac_active.id, boundary="personal").status == "active"


# ── Procedural Memory -> Scrubbed Skill Proposals ─────────────────────────────────────────────


def test_propose_skills_clusters_filters_scrubs_and_contains_paths(tmp_path: Path) -> None:
    vault, _, _ = _setup_vault(tmp_path)
    clock = _Clock(1_750_000_000)

    key_assignment = "API" + "_KEY" + "=" + SYNTHETIC_KEY
    pem_body_placeholder = "SYNTHETIC_PEM_BODY_LINE_REDACTED"

    # 3 valid entries sharing meaningful tag "sqlite-wal" (plus generic tags that must be ignored).
    e1 = _write_vault_entry(
        vault,
        "10-Experience",
        "xp-20261101-sqlite-wal-locking",
        title="SQLite WAL 并发锁治理",
        tags=["sqlite-wal", "experience", "notes"],
        status="validated",
        entry_type="experience",
        body=(
            "## 做法\n"
            "- 统一开启 WAL 模式并设置 busy_timeout=5000。\n"
            f"- 绝对不要把密钥写进配置：{key_assignment}\n"
            f"- 曾连过内网节点 {SYNTHETIC_PRIVATE_IP} 与主机 {SYNTHETIC_INTERNAL_HOST}。\n"
            "## 验证\n"
            "- 运行并发读写压测确认无 database is locked 报错。\n"
        ),
    )
    _write_vault_entry(
        vault,
        "03-Debug",
        "ke-20261102-sqlite-wal-ro-mode",
        title="SQLite 只读查询意外建库排查",
        tags=["SQLite_WAL", "debug", "bug", "fix"],
        status="published",
        entry_type="debug",
        body=(
            "## 根因\n"
            "- 未使用 URI mode=ro 导致只读路径触发创建空文件。\n"
            f"- 排查日志位于 {SYNTHETIC_HOME_PATH}/debug.log。\n"
            f"- 错误头示例：Authorization: {SYNTHETIC_BEARER}\n"
            f"{SYNTHETIC_PEM_START}\n{pem_body_placeholder}\n"
            f"{SYNTHETIC_PEM_END}\n"
            "## 修复\n"
            "- 改为 connect_ro 强制 PRAGMA query_only = ON。\n"
        ),
    )
    _write_vault_entry(
        vault,
        "10-Experience",
        "xp-20261103-sqlite-wal-migrations",
        title="SQLite 表重建迁移安全模式",
        tags=["sqlite-wal", "work"],
        status="review",
        entry_type="experience",
        body=(
            "## 步骤\n"
            "- 在 BEGIN IMMEDIATE 事务内建新表、拷数据、删旧表、重命名并重建索引。\n"
            "## 验证\n"
            "- 校验 PRAGMA user_version 和所有历史索引完整。\n"
        ),
    )

    # 3 entries with ONLY generic tags -> MUST NOT create a skill cluster.
    for idx in range(3):
        _write_vault_entry(
            vault,
            "03-Debug",
            f"ke-20261104-generic-{idx}",
            title=f"通用排障记录 {idx}",
            tags=["debug", "bug", "fix", "notes", "work", "personal"],
            status="validated",
            entry_type="debug",
            body="## 根因\n- 通用问题。\n",
        )

    # 3 entries with superseded/outdated/invalid statuses -> MUST be excluded!
    for idx, bad_status in enumerate(("superseded", "outdated", "invalid")):
        _write_vault_entry(
            vault,
            "10-Experience",
            f"xp-20261105-old-{idx}",
            title=f"过期经验 {idx}",
            tags=["legacy-stack"],
            status=bad_status,
            entry_type="experience",
            body="## 做法\n- 已淘汰流程。\n",
        )

    orig_e1_bytes = e1.read_bytes()

    # Dry-run: discovers 1 cluster (sqlite-wal), writes ZERO files, never creates memory.db!
    dry = run_dream(vault, dry_run=True, consolidate=False, demote_stale=False, clock=clock)
    assert not memory_db_path(vault).exists()
    assert len(dry.skill_proposals) == 1
    assert dry.skill_proposals[0].slug == "sqlite-wal"
    assert dry.skill_proposals[0].written is False
    assert not (vault / ".kg" / "memory" / "skill-proposals").exists()

    # Apply: writes SKILL.md ONLY under .kg/memory/skill-proposals/sqlite-wal/SKILL.md!
    applied = run_dream(vault, dry_run=False, consolidate=False, demote_stale=False, clock=clock)
    assert len(applied.skill_proposals) == 1
    sp = applied.skill_proposals[0]
    assert sp.written is True
    assert sp.path == ".kg/memory/skill-proposals/sqlite-wal/SKILL.md"
    assert len(sp.entry_ids) == 3

    skill_file = vault / sp.path
    assert skill_file.is_file()
    raw_skill = skill_file.read_text(encoding="utf-8")

    # Verify Agent Skills frontmatter & required structured sections.
    post = frontmatter.loads(raw_skill)
    assert post.metadata["name"] == "sqlite-wal"
    assert post.metadata["generated_by"] == "kg-dream"
    assert post.metadata["status"] == "proposal"
    assert set(post.metadata["source_entries"]) == {
        "xp-20261101-sqlite-wal-locking",
        "ke-20261102-sqlite-wal-ro-mode",
        "xp-20261103-sqlite-wal-migrations",
    }
    for heading in (
        "## 适用场景",
        "## 前置条件",
        "## 核心操作步骤 / 排查清单",
        "## 验证判据",
        "## 来源条目引用",
    ):
        assert heading in post.content

    # Security Scrubbing Gate assertions: ZERO secrets, IPs, internal hosts, PEM, or home paths!
    for forbidden in (
        SYNTHETIC_KEY,
        SYNTHETIC_BEARER,
        SYNTHETIC_PRIVATE_IP,
        SYNTHETIC_INTERNAL_HOST,
        SYNTHETIC_HOME_PATH,
        SYNTHETIC_PEM_START,
        pem_body_placeholder,
    ):
        assert forbidden not in raw_skill
    assert Scanner().scan(raw_skill) == []

    # Source entries were strictly read-only (untouched).
    assert e1.read_bytes() == orig_e1_bytes

    # list_skill_proposals reads cleanly and stays scrubbed.
    listed = list_skill_proposals(vault)
    assert len(listed) == 1
    assert listed[0]["slug"] == "sqlite-wal"
    assert listed[0]["status"] == "proposal"
    assert SYNTHETIC_KEY not in listed[0]["content"]

    # Path containment rejects outside directories.
    with pytest.raises(BoundaryViolationError):
        _assert_safe_skill_path(vault, vault / "10-Experience" / "SKILL.md")
    with pytest.raises(BoundaryViolationError):
        escape_path = vault / ".kg" / "memory" / "skill-proposals" / ".." / "escape"
        _assert_safe_skill_path(vault, escape_path)


# ── Worker integration, Lease fencing & CLI ───────────────────────────────────────────────────


def test_worker_executes_dream_job_and_enforces_lease_fencing(tmp_path: Path) -> None:
    vault, _, _ = _setup_vault(tmp_path)
    clock = _Clock(1_750_000_000)
    svc = MemoryService(vault, clock=clock)

    stale_l0 = svc.add(
        "Expired sprint reminder in L0",
        kind="fact",
        boundary="personal",
        promote_l0=True,
        review_after=clock.now - 10,
    )

    # 1. Worker executes queued dream job cleanly.
    conn = connect_rw(svc.db_path)
    try:
        job_id, created = enqueue_job(
            conn,
            job_type="dream",
            payload={"dry_run": False, "propose_skills": False},
            idempotency_key="dream:job-1",
            now=clock.now,
        )
        assert created is True
    finally:
        conn.close()

    worker_report = run_worker_once(vault, owner="worker-dream-1", clock=clock)
    assert worker_report.processed == 1
    assert worker_report.succeeded == 1
    assert worker_report.jobs[0].job_type == "dream"
    assert worker_report.jobs[0].status == "done"
    assert svc.get_memory(stale_l0.id, boundary="personal").tier == "L1"
    assert load_latest_dream(vault) is not None

    # 2. Lease fencing: if a stale worker holds an old lease_generation, run_dream raises
    #    VersionConflictError and writes ZERO DB mutations or files!
    stale_l0_2 = svc.add(
        "Second expired L0 memory for fencing check",
        kind="fact",
        boundary="personal",
        promote_l0=True,
        review_after=clock.now - 10,
    )
    conn = connect_rw(svc.db_path)
    try:
        j2_id, _ = enqueue_job(
            conn,
            job_type="dream",
            payload={"dry_run": False},
            idempotency_key="dream:job-2",
            now=clock.now,
        )
        lease_old = lease_next_job(conn, owner="worker-old", lease_seconds=10, now=clock.now)
        assert lease_old is not None and lease_old["id"] == j2_id
        # Advance clock past lease expiry and let worker-new steal the lease (generation bumps).
        clock.now += 20
        lease_new = lease_next_job(conn, owner="worker-new", lease_seconds=60, now=clock.now)
        assert lease_new is not None
        assert lease_new["lease_generation"] == lease_old["lease_generation"] + 1
    finally:
        conn.close()

    with pytest.raises(VersionConflictError):
        run_dream(
            vault,
            dry_run=False,
            propose_skills=False,
            clock=clock,
            lease=(j2_id, "worker-old", int(lease_old["lease_generation"])),
        )
    # Fenced worker must NOT have demoted stale_l0_2!
    assert svc.get_memory(stale_l0_2.id, boundary="personal").tier == "L0"


def test_cli_dream_dry_run_apply_autoloop_and_json(tmp_path: Path) -> None:
    vault, _, _ = _setup_vault(tmp_path)
    runner = CliRunner()

    # Empty vault + --autoloop -> exact no-op line, never creates memory.db!
    res_empty = runner.invoke(
        memory_group,
        ["dream", "--vault", str(vault), "--autoloop"],
    )
    assert res_empty.exit_code == 0, res_empty.output
    assert (
        res_empty.output.strip()
        == "没事可做：本次 Dreaming 未发现待降级、冲突、晋升或技能草案"
    )
    assert not memory_db_path(vault).exists()

    # Seed an expired L0 memory.
    svc = MemoryService(vault)
    expired = svc.add(
        "Temporary release freeze window",
        kind="fact",
        boundary="personal",
        promote_l0=True,
        review_after=svc.now() - 30,
    )

    # Default (no --apply) is dry-run and outputs valid JSON with --json.
    res_dry = runner.invoke(
        memory_group,
        ["dream", "--vault", str(vault), "--no-propose-skills", "--json"],
    )
    assert res_dry.exit_code == 0, res_dry.output
    dry_data = json.loads(res_dry.output)
    assert dry_data["dry_run"] is True
    assert len(dry_data["demotions"]) == 1
    assert dry_data["demotions"][0]["applied"] is False
    assert svc.get_memory(expired.id, boundary="personal").tier == "L0"

    # --apply mutates DB & saves latest.json.
    res_apply = runner.invoke(
        memory_group,
        ["dream", "--vault", str(vault), "--apply", "--no-propose-skills", "--autoloop"],
    )
    assert res_apply.exit_code == 0, res_apply.output
    assert "Dreaming 完成" in res_apply.output
    assert svc.get_memory(expired.id, boundary="personal").tier == "L1"
    latest = load_latest_dream(vault)
    assert latest is not None and latest["dry_run"] is False

    # Confirm format_dream_autoloop on empty report matches contract.
    empty_report = run_dream(vault, dry_run=True, propose_skills=False)
    assert (
        format_dream_autoloop(empty_report)
        == "没事可做：本次 Dreaming 未发现待降级、冲突、晋升或技能草案"
    )
