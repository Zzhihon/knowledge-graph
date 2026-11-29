"""Tests for one-way read-only Claude & Codex memory importers (`kg.memory.importers`)."""

from __future__ import annotations

from typing import TYPE_CHECKING

import yaml

from kg.memory.boundaries import boundaries_config_path, load_boundaries_config
from kg.memory.importers import (
    import_candidates,
    resolve_claude_project_dir,
    scan_claude_memories,
    scan_codex_memories,
)
from kg.memory.service import MemoryService

if TYPE_CHECKING:
    from pathlib import Path


def _snapshot_tree(root: Path) -> dict[str, tuple[int, bytes]]:
    """Snapshot relative paths, mtime_ns, and raw bytes to prove strict read-only behavior."""
    out: dict[str, tuple[int, bytes]] = {}
    for p in sorted(root.rglob("*")):
        rel = str(p.relative_to(root))
        if p.is_file():
            out[rel] = (p.stat().st_mtime_ns, p.read_bytes())
        else:
            out[rel + "/"] = (p.stat().st_mtime_ns, b"")
    return out


def _setup_env(tmp_path: Path) -> tuple[Path, dict[str, Path]]:
    vault = tmp_path / "vault"
    vault.mkdir()
    dirs = {
        "gh": tmp_path / "Github-Projects",
        "kg_repo": tmp_path / "Github-Projects" / "knowledge-graph",
        "kg_sub": tmp_path / "Github-Projects" / "knowledge-graph" / "sub-pkg",
        "work": tmp_path / "work-repos",
        "work_app": tmp_path / "work-repos" / "my-work-app",
        "denied_repo": tmp_path / "work-repos" / "secret-repo",
        "claude_projects": tmp_path / "claude" / "projects",
        "codex_memories": tmp_path / "codex" / "memories",
    }
    for d in dirs.values():
        d.mkdir(parents=True, exist_ok=True)

    cfg = {
        "boundaries": {
            "personal": {
                "exportable": True,
                "allow_write": True,
                "allow_l0": True,
                "roots": [{"path": str(dirs["gh"]), "container": True}],
            },
            "work": {
                "exportable": False,
                "allow_write": True,
                "allow_l0": True,
                "roots": [{"path": str(dirs["work"]), "container": True}],
            },
        },
        "deny": [str(dirs["denied_repo"])],
    }
    cfg_path = boundaries_config_path(vault)
    cfg_path.parent.mkdir(parents=True, exist_ok=True)
    cfg_path.write_text(yaml.safe_dump(cfg, allow_unicode=True), encoding="utf-8")
    return vault, dirs


def _claude_encode(path: Path) -> str:
    return str(path.resolve()).replace("/", "-")


def test_claude_hyphen_preserving_matching_and_deny(tmp_path: Path) -> None:
    vault, dirs = _setup_env(tmp_path)
    cfg = load_boundaries_config(vault)

    # Direct hyphenated repo under hyphenated container root.
    m1 = resolve_claude_project_dir(_claude_encode(dirs["kg_repo"]), cfg)
    assert m1 is not None
    assert m1.boundary == "personal"
    assert m1.project == "knowledge-graph"

    # Nested subdir inside hyphenated repo resolves to the same project slug.
    m2 = resolve_claude_project_dir(_claude_encode(dirs["kg_sub"]), cfg)
    assert m2 is not None
    assert m2.boundary == "personal"
    assert m2.project == "knowledge-graph"

    # Non-existent hyphenated repo under container still preserves hyphens intact!
    ghost = dirs["gh"] / "brand-new-hyphen-repo"
    m3 = resolve_claude_project_dir(_claude_encode(ghost), cfg)
    assert m3 is not None
    assert m3.boundary == "personal"
    assert m3.project == "brand-new-hyphen-repo"

    # Work hyphenated repo maps to work boundary.
    m4 = resolve_claude_project_dir(_claude_encode(dirs["work_app"]), cfg)
    assert m4 is not None
    assert m4.boundary == "work"
    assert m4.project == "my-work-app"

    # Denied repo inside work container is rejected (None).
    assert resolve_claude_project_dir(_claude_encode(dirs["denied_repo"]), cfg) is None

    # Completely unknown path fails closed (None).
    assert resolve_claude_project_dir("-some-unknown-project-dir", cfg) is None


def test_scan_claude_skips_memory_md_dotfiles_and_maps_types(tmp_path: Path) -> None:
    vault, dirs = _setup_env(tmp_path)
    cfg = load_boundaries_config(vault)

    kg_mem = dirs["claude_projects"] / _claude_encode(dirs["kg_repo"]) / "memory"
    kg_mem.mkdir(parents=True)

    # Should be skipped: MEMORY.md index, dotfiles, empty files.
    (kg_mem / "MEMORY.md").write_text("- [rule](rule.md)\n", encoding="utf-8")
    (kg_mem / ".consolidate-lock").write_text("12345", encoding="utf-8")
    (kg_mem / "empty.md").write_text("   \n", encoding="utf-8")

    # Should be scanned with type mapping.
    (kg_mem / "feedback_pytest.md").write_text(
        "---\nname: pytest rule\ndescription: test runner\ntype: feedback\n---\n\n"
        "用 .venv/bin/pytest 跑单元测试。\n",
        encoding="utf-8",
    )
    (kg_mem / "user_lang.md").write_text(
        "---\nname: lang pref\ntype: user\n---\n\n回答优先使用简洁中文。\n",
        encoding="utf-8",
    )
    (kg_mem / "project_stack.md").write_text(
        "---\nname: stack\ntype: project\n---\n\n核心检索索引使用 SQLite FTS5。\n",
        encoding="utf-8",
    )

    # Denied project dir should be flagged as skipped_denied.
    denied_mem = dirs["claude_projects"] / _claude_encode(dirs["denied_repo"]) / "memory"
    denied_mem.mkdir(parents=True)
    (denied_mem / "secret_note.md").write_text("内部流程备忘。\n", encoding="utf-8")

    candidates = scan_claude_memories(dirs["claude_projects"], cfg)
    assert len(candidates) == 4
    by_locator = {c.locator.split("/")[-1]: c for c in candidates}

    assert "MEMORY.md" not in by_locator
    assert ".consolidate-lock" not in by_locator
    assert "empty.md" not in by_locator

    assert by_locator["feedback_pytest.md"].kind == "rule"
    assert by_locator["feedback_pytest.md"].boundary == "personal"
    assert by_locator["feedback_pytest.md"].scope == "project:knowledge-graph"

    assert by_locator["user_lang.md"].kind == "preference"
    assert by_locator["project_stack.md"].kind == "fact"

    assert by_locator["secret_note.md"].boundary is None
    assert by_locator["secret_note.md"].skip_reason == "denied"


def test_scan_codex_reads_only_allowed_files_and_extracts_bullets(tmp_path: Path) -> None:
    vault, dirs = _setup_env(tmp_path)
    cfg = load_boundaries_config(vault)

    codex_dir = dirs["codex_memories"]
    (codex_dir / "MEMORY.md").write_text(
        "# Rules\n"
        "- 合并 PR 前先跑远端测试\n"
        "  并汇报退出码。\n"
        "- 用 .venv/bin/pytest\n",
        encoding="utf-8",
    )
    (codex_dir / "memory_summary.md").write_text(
        "## Preferences\n"
        "* 回复结论先行\n",
        encoding="utf-8",
    )
    # Ignored file: NOT MEMORY.md or memory_summary.md.
    (codex_dir / "other.md").write_text("- should never be scanned\n", encoding="utf-8")

    candidates = scan_codex_memories(codex_dir, cfg)
    assert len(candidates) == 3
    assert all(c.source == "codex_memory" for c in candidates)
    assert all(c.boundary == "personal" and c.scope == "boundary:personal" for c in candidates)
    assert candidates[0].kind == "rule"
    assert "合并 PR 前先跑远端测试" in candidates[0].content
    assert "并汇报退出码" in candidates[0].content
    assert candidates[2].kind == "preference"
    assert all("other.md" not in c.locator for c in candidates)


def test_import_dry_run_dedup_tombstone_sensitive_and_readonly_guarantee(tmp_path: Path) -> None:
    vault, dirs = _setup_env(tmp_path)
    cfg = load_boundaries_config(vault)

    kg_mem = dirs["claude_projects"] / _claude_encode(dirs["kg_repo"]) / "memory"
    kg_mem.mkdir(parents=True)
    secret_val = "sk-" + "proj" + "A1b2C3d4E5f6G7h8I9j0"

    (kg_mem / "a_clean.md").write_text(
        "---\ntype: feedback\n---\n合并 PR 前先跑远端测试\n", encoding="utf-8"
    )
    (kg_mem / "b_dup.md").write_text(
        "---\ntype: feedback\n---\n  合并  PR  前先跑远端测试 \n", encoding="utf-8"
    )
    (kg_mem / "c_secret.md").write_text(
        f"---\ntype: project\n---\nAPI token {secret_val}\n", encoding="utf-8"
    )
    (kg_mem / "d_tomb.md").write_text(
        "---\ntype: project\n---\n待遗忘的历史规则\n", encoding="utf-8"
    )

    denied_mem = dirs["claude_projects"] / _claude_encode(dirs["denied_repo"]) / "memory"
    denied_mem.mkdir(parents=True)
    (denied_mem / "e_denied.md").write_text("被拒绝目录的笔记\n", encoding="utf-8")

    (dirs["codex_memories"] / "MEMORY.md").write_text(
        "- 用 .venv/bin/pytest\n", encoding="utf-8"
    )

    claude_before = _snapshot_tree(dirs["claude_projects"])
    codex_before = _snapshot_tree(dirs["codex_memories"])

    svc = MemoryService(vault)
    candidates = [
        *scan_claude_memories(dirs["claude_projects"], cfg),
        *scan_codex_memories(dirs["codex_memories"], cfg),
    ]
    # Re-index sequentially.
    candidates = [
        type(c)(
            index=i,
            source=c.source,
            locator=c.locator,
            kind=c.kind,
            content=c.content,
            boundary=c.boundary,
            scope=c.scope,
            project=c.project,
            canonical_key=c.canonical_key,
            title=c.title,
            skip_reason=c.skip_reason,
        )
        for i, c in enumerate(candidates)
    ]

    # 1. Dry-run performs ZERO DB writes and does NOT even create memory.db!
    dry = import_candidates(svc, candidates, dry_run=True)
    assert dry.dry_run is True
    assert not svc.db_path.exists()
    assert len(dry.to_import) == 3  # a_clean, d_tomb, codex bullet
    assert len(dry.skipped_duplicate) == 1  # b_dup
    assert len(dry.skipped_sensitive) == 1  # c_secret
    assert len(dry.skipped_denied) == 1  # e_denied
    assert dry.imported == []

    # 2. Pre-create & forget "待遗忘的历史规则" so tombstone skips d_tomb!
    tomb_mem = svc.add("待遗忘的历史规则", kind="fact", cwd=dirs["kg_repo"])
    svc.forget(tomb_mem.id, hard=True)

    # 3. Apply import writes ONLY candidates with source_kind='imported', status='candidate', L1.
    applied = import_candidates(svc, candidates, dry_run=False)
    assert applied.dry_run is False
    assert len(applied.imported) == 2  # a_clean + codex bullet
    assert len(applied.skipped_tombstoned) == 1
    assert len(applied.skipped_duplicate) == 1
    assert len(applied.skipped_sensitive) == 1
    assert len(applied.skipped_denied) == 1

    for rec in applied.imported:
        assert rec.source_kind == "imported"
        assert rec.status == "candidate"
        assert rec.tier == "L1"
        assert len(rec.origins) == 1

    # 4. Running apply a second time deduplicates everything cleanly!
    second = import_candidates(svc, candidates, dry_run=False)
    assert len(second.imported) == 0
    assert len(second.skipped_duplicate) == 3  # a_clean, b_dup, codex bullet

    # 5. Native Claude and Codex directories are 100% untouched byte-for-byte!
    assert _snapshot_tree(dirs["claude_projects"]) == claude_before
    assert _snapshot_tree(dirs["codex_memories"]) == codex_before


def test_importer_selected_indices_truncation_and_codex_without_personal_boundary(
    tmp_path: Path,
) -> None:
    vault, dirs = _setup_env(tmp_path)
    cfg = load_boundaries_config(vault)

    # Long Claude memory (> 600 chars) truncates cleanly and imports when selected.
    kg_mem = dirs["claude_projects"] / _claude_encode(dirs["kg_repo"]) / "memory"
    kg_mem.mkdir(parents=True)
    (kg_mem / "long_note.md").write_text(
        "---\ntype: project\n---\n" + ("这是一个很长的工程事实说明。" * 80) + "\n",
        encoding="utf-8",
    )
    (kg_mem / "second_note.md").write_text(
        "---\ntype: feedback\n---\n提交前先跑 ruff check。\n",
        encoding="utf-8",
    )

    cands = scan_claude_memories(dirs["claude_projects"], cfg)
    assert len(cands) == 2
    assert all(len(c.content) <= 600 for c in cands)

    svc = MemoryService(vault)
    report = import_candidates(svc, cands, dry_run=False, selected_indices={0})
    assert len(report.imported) == 1
    assert len(report.skipped_unselected) == 1

    # Codex fails closed when `personal` boundary is absent.
    work_only_vault = tmp_path / "work-only-vault"
    work_only_vault.mkdir()
    wo_cfg_path = boundaries_config_path(work_only_vault)
    wo_cfg_path.parent.mkdir(parents=True)
    wo_cfg_path.write_text(
        yaml.safe_dump({"boundaries": {"work": {"roots": [str(dirs["work"])]}}}),
        encoding="utf-8",
    )
    (dirs["codex_memories"] / "MEMORY.md").write_text("- 个人偏好规则\n", encoding="utf-8")
    wo_cfg = load_boundaries_config(work_only_vault)
    codex_cands = scan_codex_memories(dirs["codex_memories"], wo_cfg)
    assert len(codex_cands) == 1
    assert codex_cands[0].boundary is None
    assert codex_cands[0].skip_reason == "denied"
    wo_report = import_candidates(MemoryService(work_only_vault), codex_cands, dry_run=False)
    assert len(wo_report.imported) == 0
    assert len(wo_report.skipped_denied) == 1


def test_scan_codex_filters_rollout_pointers_keyword_lists_and_cross_boundary_cwd(
    tmp_path: Path,
) -> None:
    vault, dirs = _setup_env(tmp_path)
    cfg = load_boundaries_config(vault)
    codex_dir = dirs["codex_memories"]

    (codex_dir / "MEMORY.md").write_text(
        "# Rules\n"
        "- 合并前先确认远端测试通过。\n"
        "- rollout_summaries/2026-11-21T04-08-59-abcd-incident.md (cwd="
        f"{dirs['kg_repo']})\n"
        "- alpha, beta, gamma, delta, epsilon, zeta\n"
        f"- 某工作区踩坑记录 (cwd={dirs['work_app']})\n"
        "## Keywords\n"
        "- 这一整个关键词小节都不应导入。\n",
        encoding="utf-8",
    )

    cands = scan_codex_memories(codex_dir, cfg)
    assert len(cands) == 2

    kept = [c for c in cands if c.skip_reason is None]
    denied = [c for c in cands if c.skip_reason == "denied"]
    assert len(kept) == 1
    assert kept[0].content == "合并前先确认远端测试通过。"
    assert len(denied) == 1
    assert denied[0].boundary is None
    assert "某工作区踩坑记录" in denied[0].content


def test_confirm_allows_same_boundary_rescope_and_blocks_cross_boundary(tmp_path: Path) -> None:
    import pytest

    from kg.memory.model import BoundaryViolationError

    vault, dirs = _setup_env(tmp_path)
    svc = MemoryService(vault)

    rec = svc.propose("中文回复，结论先行。", kind="rule", cwd=dirs["kg_repo"])
    assert rec.scope == "project:knowledge-graph"

    # Cross-boundary re-scope must fail closed.
    with pytest.raises(BoundaryViolationError):
        svc.confirm(rec.id, scope="boundary:work", promote_l0=True)

    # Same-boundary re-scope succeeds, promotes to L0, and records audit event.
    confirmed = svc.confirm(
        rec.id, scope="boundary:personal", promote_l0=True, pinned=True, actor="cli:triage"
    )
    assert confirmed.status == "active"
    assert confirmed.tier == "L0"
    assert confirmed.pinned is True
    assert confirmed.scope == "boundary:personal"

    snap = svc.l0_snapshot(cwd=dirs["gh"] / "another-repo")
    assert [m.id for m in snap.global_items] == [rec.id]
    events = svc.audit_events(boundary="personal", limit=5)
    assert events[0].action == "confirm"
    assert events[0].detail.get("old_scope") == "project:knowledge-graph"
    assert events[0].detail.get("scope") == "boundary:personal"


def test_reimport_skips_rescoped_and_corrected_memories_until_source_changes(
    tmp_path: Path,
) -> None:
    vault, dirs = _setup_env(tmp_path)
    cfg = load_boundaries_config(vault)
    kg_mem = dirs["claude_projects"] / _claude_encode(dirs["kg_repo"]) / "memory"
    kg_mem.mkdir(parents=True)

    rule_file = kg_mem / "global_rule.md"
    rule_file.write_text(
        "---\ntype: feedback\n---\n原版规则：回复一律使用简体中文。\n", encoding="utf-8"
    )
    rescope_file = kg_mem / "rescope_only.md"
    rescope_file.write_text("---\ntype: project\n---\n跨项目环境事实说明。\n", encoding="utf-8")

    svc = MemoryService(vault)
    cands = scan_claude_memories(dirs["claude_projects"], cfg)
    first = import_candidates(svc, cands, dry_run=False)
    assert len(first.imported) == 2

    by_text = {r.content: r for r in first.imported}
    r1 = svc.confirm(
        by_text["原版规则：回复一律使用简体中文。"].id,
        scope="boundary:personal",
        promote_l0=True,
        pinned=True,
    )
    svc.correct(r1.id, "精简 L0：全程使用简体中文回复。", expected_version=r1.version)
    svc.confirm(by_text["跨项目环境事实说明。"].id, scope="boundary:personal")

    # Both dry-run and apply must skip the already-curated files as duplicates!
    cands2 = scan_claude_memories(dirs["claude_projects"], cfg)
    dry2 = import_candidates(svc, cands2, dry_run=True)
    assert len(dry2.to_import) == 0
    assert len(dry2.skipped_duplicate) == 2

    apply2 = import_candidates(svc, cands2, dry_run=False)
    assert len(apply2.imported) == 0
    assert len(apply2.skipped_duplicate) == 2

    # If the native file later gets edited with genuinely new content, it IS picked up again.
    rule_file.write_text("---\ntype: feedback\n---\n更新后的中文回复规范补充。\n", encoding="utf-8")
    cands3 = scan_claude_memories(dirs["claude_projects"], cfg)
    dry3 = import_candidates(svc, cands3, dry_run=True)
    assert len(dry3.to_import) == 1
    assert len(dry3.skipped_duplicate) == 1
