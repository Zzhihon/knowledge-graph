"""Comprehensive tests for `kg.memory.boundaries` and `kg.memory.service`."""

from __future__ import annotations

import threading
from concurrent.futures import ThreadPoolExecutor
from typing import TYPE_CHECKING

import numpy as np
import pytest
import yaml

from agents.utils import VAULT_ENTRY_DIRS
from kg.memory.boundaries import (
    boundaries_config_path,
    load_boundaries_config,
    parse_boundaries_config,
    resolve_cwd,
    validate_scope,
)
from kg.memory.model import (
    BoundaryViolationError,
    IdempotencyConflictError,
    NotFoundError,
    OriginRecord,
    SensitiveContentError,
    TombstoneBlockedError,
    VersionConflictError,
)
from kg.memory.service import MemoryService

if TYPE_CHECKING:
    from pathlib import Path

# Built from fragments so secret scanners never flag this test file.
SYNTHETIC_SECRETS = {
    "openai": "sk-" + "proj" + "A1b2C3d4E5f6G7h8I9j0",
    "github": "gh" + "p_" + "Z9y8X7w6V5u4T3s2R1q0P9o8N7m6",
    "aws": "AKIA" + "Q3EXAMPLE7KEY9ABCD",
    "jwt": "ey" + "JhbGciOiJIUzI1NiJ9." + "ey" + "JzdWIiOiIxMjM0NTY3ODkwIn0",
    "bearer": "Authorization: Bearer " + "Kq8Zr2Lm5Np7Xw3Yt6",
    "kv_password": "password: " + "Hunter2pass99",
    "kv_cn": "密钥是 " + "Abcdef12345678",
    "private_ip": "Deploy server is at 10.23." + "45.67 for staging",
    "internal_host": "Database runs on db01." + "corp",
    "hex": "key " + "9f86d081884c7d659a2feaa0c55ad015" + "a3bf4f1b2b0b822cd15d6c15b0f00a08",
    "random": "secret " + "Zx9Qw8Er7Ty6" + "Ui5Op4As3Df2Gh1Jk0LmNbV",
    "pem": "-----BEGIN RSA " + "PRIVATE KEY-----",
    "cred_url": "Clone https://alice:" + "s3cr3tpass@example.com/repo.git",
}


class FakeClock:
    def __init__(self, now: int = 1_700_000_000) -> None:
        self.now = now

    def __call__(self) -> int:
        return self.now

    def advance(self, seconds: int) -> None:
        self.now += seconds


def _setup_workspace(tmp_path: Path) -> tuple[Path, dict[str, Path]]:
    vault = tmp_path / "vault"
    vault.mkdir()
    dirs = {
        "personal_container": tmp_path / "personal-projects",
        "personal_repo": tmp_path / "personal-projects" / "knowledge-graph",
        "personal_notes": tmp_path / "personal-notes",
        "personal_exact": tmp_path / "exact-home",
        "work_container": tmp_path / "work-repos",
        "work_repo": tmp_path / "work-repos" / "work-app",
        "readonly_dir": tmp_path / "readonly-area",
        "denied_dir": tmp_path / "work-repos" / "denied-secret",
        "unknown_dir": tmp_path / "unregistered-folder",
    }
    for d in dirs.values():
        d.mkdir(parents=True, exist_ok=True)

    cfg = {
        "boundaries": {
            "personal": {
                "exportable": True,
                "allow_write": True,
                "allow_l0": True,
                "roots": [
                    {"path": str(dirs["personal_container"]), "container": True},
                    str(dirs["personal_notes"]),
                    {"path": str(dirs["personal_exact"]), "exact": True},
                ],
            },
            "work": {
                "exportable": False,
                "allow_write": True,
                "allow_l0": True,
                "roots": [
                    {"path": str(dirs["work_container"]), "container": True},
                ],
            },
            "archive": {
                "exportable": False,
                "allow_write": False,
                "allow_l0": False,
                "roots": [str(dirs["readonly_dir"])],
            },
        },
        "deny": [str(dirs["denied_dir"])],
    }
    cfg_path = boundaries_config_path(vault)
    cfg_path.parent.mkdir(parents=True, exist_ok=True)
    cfg_path.write_text(yaml.safe_dump(cfg, allow_unicode=True), encoding="utf-8")
    return vault, dirs


# ── Boundary config & fail-closed tests ──────────────────────────────────────────────────────


def test_missing_boundaries_yaml_fails_closed(tmp_path: Path) -> None:
    vault = tmp_path / "empty-vault"
    vault.mkdir()
    cfg = load_boundaries_config(vault)
    assert cfg.boundaries == {}
    assert resolve_cwd(tmp_path, cfg) is None

    svc = MemoryService(vault)
    with pytest.raises(BoundaryViolationError):
        svc.add("用 .venv/bin/pytest", kind="rule", cwd=tmp_path)
    with pytest.raises(BoundaryViolationError):
        svc.propose("用 .venv/bin/pytest", kind="rule", cwd=tmp_path)
    with pytest.raises(BoundaryViolationError):
        svc.recall("pytest", cwd=tmp_path)
    with pytest.raises(BoundaryViolationError):
        svc.l0_snapshot(cwd=tmp_path)


def test_boundary_resolution_specificity_deny_exact_and_scope_isolation(tmp_path: Path) -> None:
    vault, dirs = _setup_workspace(tmp_path)
    cfg = load_boundaries_config(vault)

    # Container child resolves project slug.
    m_kg = resolve_cwd(dirs["personal_repo"] / "nested", cfg)
    assert m_kg is not None
    assert m_kg.boundary == "personal"
    assert m_kg.project == "knowledge-graph"
    assert m_kg.exportable is True

    # Non-container root uses root folder name.
    m_notes = resolve_cwd(dirs["personal_notes"] / "sub", cfg)
    assert m_notes is not None
    assert m_notes.boundary == "personal"
    assert m_notes.project == "personal-notes"

    # Exact root matches only itself (project=None), NOT children.
    m_exact = resolve_cwd(dirs["personal_exact"], cfg)
    assert m_exact is not None and m_exact.boundary == "personal" and m_exact.project is None
    assert resolve_cwd(dirs["personal_exact"] / "child", cfg) is None

    # Deny overrides work container.
    assert resolve_cwd(dirs["denied_dir"], cfg) is None
    assert resolve_cwd(dirs["denied_dir"] / "sub", cfg) is None

    # Unknown dir fails closed.
    assert resolve_cwd(dirs["unknown_dir"], cfg) is None

    # Work match and strict scope validation.
    m_work = resolve_cwd(dirs["work_repo"], cfg)
    assert m_work is not None
    assert m_work.boundary == "work"
    assert m_work.project == "work-app"
    assert m_work.exportable is False

    assert validate_scope("global", m_kg) == ("boundary:personal", None)
    assert validate_scope("boundary:work", m_work) == ("boundary:work", None)
    assert validate_scope("project:work-app", m_work) == ("project:work-app", "work-app")

    with pytest.raises(BoundaryViolationError):
        validate_scope("global", m_work)
    with pytest.raises(BoundaryViolationError):
        validate_scope("boundary:personal", m_work)
    with pytest.raises(BoundaryViolationError):
        validate_scope("boundary:work", m_kg)
    with pytest.raises(BoundaryViolationError):
        validate_scope("boundary:personal", None)


def test_duplicate_root_across_boundaries_raises_value_error(tmp_path: Path) -> None:
    shared = str(tmp_path / "shared")
    with pytest.raises(ValueError, match="边界配置冲突"):
        parse_boundaries_config(
            {
                "boundaries": {
                    "personal": {"roots": [shared]},
                    "work": {"roots": [shared]},
                }
            }
        )


# ── Dual-MCP contract: add / propose / confirm / reject ──────────────────────────────────────


def test_propose_is_always_candidate_l1_user_claimed_and_deduplicates(tmp_path: Path) -> None:
    vault, dirs = _setup_workspace(tmp_path)
    svc = MemoryService(vault, clock=FakeClock())

    p1 = svc.propose("合并 PR 前先跑远端测试", kind="rule", cwd=dirs["personal_repo"])
    assert p1.status == "candidate"
    assert p1.tier == "L1"
    assert p1.source_kind == "user_claimed"
    assert p1.confirmed_at is None
    assert p1.pinned is False
    assert p1.boundary == "personal"
    assert p1.scope == "project:knowledge-graph"

    # Candidate is NOT returned by default recall or L0 snapshot.
    assert svc.recall("远端测试", cwd=dirs["personal_repo"]) == []
    assert svc.l0_snapshot(cwd=dirs["personal_repo"]).global_items == ()
    assert svc.l0_snapshot(cwd=dirs["personal_repo"]).project_items == ()

    # Visible only when include_candidates=True.
    hits = svc.recall("远端测试", cwd=dirs["personal_repo"], include_candidates=True)
    assert [h.memory.id for h in hits] == [p1.id]

    # Identical content (even with extra spaces) deduplicates cleanly without creating a second row.
    p2 = svc.propose("  合并  PR   前先跑远端测试  ", kind="rule", cwd=dirs["personal_repo"])
    assert p2.id == p1.id
    assert len(svc.list_memories(boundary="personal")) == 1


def test_confirm_promote_l0_supersedes_and_reject(tmp_path: Path) -> None:
    vault, dirs = _setup_workspace(tmp_path)
    clock = FakeClock()
    svc = MemoryService(vault, clock=clock)

    old = svc.add(
        "默认使用 pytest 跑测试",
        kind="rule",
        cwd=dirs["personal_repo"],
        promote_l0=True,
    )
    cand = svc.propose("用 .venv/bin/pytest 跑测试", kind="rule", cwd=dirs["personal_repo"])

    clock.advance(60)
    confirmed = svc.confirm(cand.id, promote_l0=True, supersedes_id=old.id)
    assert confirmed.status == "active"
    assert confirmed.tier == "L0"
    assert confirmed.confirmed_at == clock.now

    # Old record is now superseded and excluded from default recall, visible with include_history.
    default_hits = svc.recall("pytest", cwd=dirs["personal_repo"])
    assert [h.memory.id for h in default_hits] == [confirmed.id]
    history_hits = svc.recall("pytest", cwd=dirs["personal_repo"], include_history=True)
    assert {h.memory.id for h in history_hits} == {confirmed.id, old.id}

    # Rejecting a candidate tombstones it and prevents silent re-proposal.
    bad = svc.propose("提交代码时跳过所有测试", kind="rule", cwd=dirs["personal_repo"])
    rejected = svc.reject(bad.id, reason="dangerous rule")
    assert rejected.status == "tombstoned"
    with pytest.raises(TombstoneBlockedError):
        svc.propose("提交代码时跳过所有测试", kind="rule", cwd=dirs["personal_repo"])


# ── Optimistic CAS `correct()` & concurrency race ────────────────────────────────────────────


def test_correct_versions_and_concurrent_cas_race(tmp_path: Path) -> None:
    vault, dirs = _setup_workspace(tmp_path)
    svc = MemoryService(vault, clock=FakeClock())

    v1 = svc.add(
        "构建前运行 pytest",
        kind="rule",
        cwd=dirs["personal_repo"],
        canonical_key="rule.test.cmd",
        promote_l0=True,
        pinned=True,
    )

    # Wrong expected_version fails immediately.
    with pytest.raises(VersionConflictError):
        svc.correct(v1.id, "构建前运行 ruff", expected_version=99)

    # Concurrent CAS race across 6 threads targeting v1 with expected_version=1.
    barrier = threading.Barrier(6)

    def _race(idx: int) -> str:
        barrier.wait()
        try:
            updated = svc.correct(
                v1.id,
                f"构建前运行 .venv/bin/pytest 模式 {idx}",
                expected_version=1,
            )
            return f"ok:{updated.id}:{updated.version}"
        except VersionConflictError:
            return "conflict"

    with ThreadPoolExecutor(max_workers=6) as pool:
        outcomes = list(pool.map(_race, range(6)))

    ok_outcomes = [o for o in outcomes if o.startswith("ok:")]
    conflict_outcomes = [o for o in outcomes if o == "conflict"]
    assert len(ok_outcomes) == 1
    assert len(conflict_outcomes) == 5

    active_items = svc.list_memories(boundary="personal", status="active")
    assert len(active_items) == 1
    v2 = active_items[0]
    assert v2.lineage_id == v1.lineage_id
    assert v2.version == 2
    assert v2.tier == "L0"
    assert v2.pinned is True
    assert v2.canonical_key == "rule.test.cmd"


# ── Forget (reversible + hard), restore, tombstones & concurrency race ───────────────────────


def test_forget_reversible_restore_expiry_and_hard_tombstone(tmp_path: Path) -> None:
    vault, dirs = _setup_workspace(tmp_path)
    clock = FakeClock(1_700_000_000)
    svc = MemoryService(vault, clock=clock)

    mem = svc.add(
        "合并 PR 前先跑远端测试",
        kind="rule",
        cwd=dirs["personal_repo"],
        promote_l0=True,
        canonical_key="rule.pr.remote_test",
        origins=(OriginRecord(source="claude_memory", locator="proj/memory/pr.md"),),
    )

    # Soft forget (reversible 30d) immediately hides from recall, get_memory, and L0.
    suppressed = svc.forget(mem.id, reason="temporarily paused", hard=False, boundary="personal")
    assert suppressed.status == "suppressed"
    assert suppressed.restorable_until == clock.now + 30 * 86400
    assert svc.recall("远端测试", cwd=dirs["personal_repo"]) == []
    assert svc.recall("远端测试", cwd=dirs["personal_repo"], include_history=True) == []
    assert svc.l0_snapshot(cwd=dirs["personal_repo"]).project_items == ()
    with pytest.raises(NotFoundError):
        svc.get_memory(mem.id, boundary="personal")

    # Anti-resurrection blocks re-proposal by content_sha, canonical_key, AND origin!
    with pytest.raises(TombstoneBlockedError) as exc_sha:
        svc.propose("合并 PR 前先跑远端测试", kind="rule", cwd=dirs["personal_repo"])
    assert exc_sha.value.match_type == "content_sha"

    with pytest.raises(TombstoneBlockedError) as exc_key:
        svc.propose(
            "完全不同的文案但同 key",
            kind="rule",
            cwd=dirs["personal_repo"],
            canonical_key="rule.pr.remote_test",
        )
    assert exc_key.value.match_type == "canonical_key"

    with pytest.raises(TombstoneBlockedError) as exc_origin:
        svc.propose(
            "全新文案但来自同一个已遗忘来源",
            kind="rule",
            cwd=dirs["personal_repo"],
            origins=(OriginRecord(source="claude_memory", locator="proj/memory/pr.md"),),
        )
    assert exc_origin.value.match_type == "origin"

    # Audit log recorded resurrection_blocked events.
    events = svc.audit_events(boundary="personal", limit=20)
    assert any(ev.action == "resurrection_blocked" for ev in events)

    # Restore within 30 days succeeds and re-enables visibility.
    clock.advance(5 * 86400)
    restored = svc.restore(mem.id, boundary="personal")
    assert restored.status == "active"
    assert restored.restorable_until is None
    assert svc.get_memory(mem.id, boundary="personal").id == mem.id

    # Soft forget again, advance past 30d window -> restore fails!
    svc.forget(mem.id, hard=False, boundary="personal")
    clock.advance(31 * 86400)
    with pytest.raises(VersionConflictError, match="可恢复"):
        svc.restore(mem.id, boundary="personal")

    # Hard tombstone can NEVER be restored.
    mem2 = svc.add("固定使用 ruff check", kind="rule", cwd=dirs["personal_repo"])
    hard_tomb = svc.forget(mem2.id, hard=True, reason="obsolete", boundary="personal")
    assert hard_tomb.status == "tombstoned"
    with pytest.raises(VersionConflictError, match="永久删除"):
        svc.restore(mem2.id, boundary="personal")

    # Human CLI can explicitly override a tombstone with allow_resurrect=True.
    resurrected = svc.add(
        "固定使用 ruff check",
        kind="rule",
        cwd=dirs["personal_repo"],
        allow_resurrect=True,
    )
    assert resurrected.status == "active"


def test_tombstone_paraphrase_cosine_blocking_and_hybrid_recall(tmp_path: Path) -> None:
    vault, dirs = _setup_workspace(tmp_path)

    # Deterministic 3D semantic embeddings:
    # A & B have cosine ~ 0.99 (>= 0.90); C is orthogonal (cosine 0.0).
    vectors = {
        "Always run remote tests before merging": np.array([1.0, 0.0, 0.0], dtype=np.float32),
        "Run remote test suite prior to merge": np.array([0.99, 0.14, 0.0], dtype=np.float32),
        "Prefer compact markdown tables": np.array([0.0, 0.0, 1.0], dtype=np.float32),
        "compact tables": np.array([0.0, 0.0, 1.0], dtype=np.float32),
    }

    def fake_embed(texts: list[str]) -> np.ndarray:
        return np.stack([vectors[t] for t in texts], axis=0)

    svc = MemoryService(vault, embed_fn=fake_embed, embedding_model="test-3d", clock=FakeClock())

    m1 = svc.add("Always run remote tests before merging", kind="rule", cwd=dirs["personal_repo"])
    svc.forget(m1.id, hard=True)

    # Paraphrase with cosine >= 0.90 is blocked by tombstone!
    with pytest.raises(TombstoneBlockedError) as exc_cos:
        svc.propose("Run remote test suite prior to merge", kind="rule", cwd=dirs["personal_repo"])
    assert exc_cos.value.match_type.startswith("cosine:")

    # Orthogonal unrelated memory is allowed and recalled via hybrid (FTS + semantic RRF).
    m2 = svc.add("Prefer compact markdown tables", kind="preference", cwd=dirs["personal_repo"])
    hits = svc.recall("compact tables", cwd=dirs["personal_repo"])
    assert len(hits) == 1
    assert hits[0].memory.id == m2.id
    assert "fts" in hits[0].matched_by and "semantic" in hits[0].matched_by


def test_tombstone_concurrency_race_across_connections(tmp_path: Path) -> None:
    vault, dirs = _setup_workspace(tmp_path)
    svc_a = MemoryService(vault, clock=FakeClock())
    svc_b = MemoryService(vault, clock=FakeClock())

    target = svc_a.add("永远使用 .venv/bin/pytest", kind="rule", cwd=dirs["personal_repo"])
    barrier = threading.Barrier(2)
    results: dict[str, str] = {}

    def _forget() -> None:
        barrier.wait()
        svc_a.forget(target.id, hard=True, boundary="personal")
        results["forget"] = "done"

    def _propose() -> None:
        barrier.wait()
        try:
            rec = svc_b.propose("永远使用 .venv/bin/pytest", kind="rule", cwd=dirs["personal_repo"])
            results["propose"] = f"returned:{rec.id}"
        except TombstoneBlockedError:
            results["propose"] = "blocked"

    t1 = threading.Thread(target=_forget)
    t2 = threading.Thread(target=_propose)
    t1.start()
    t2.start()
    t1.join()
    t2.join()

    assert results["forget"] == "done"
    # Either propose ran before forget (deduped existing id) OR ran after forget (blocked).
    assert results["propose"] in (f"returned:{target.id}", "blocked")
    # Regardless of ordering, zero active items remain after hard forget!
    assert svc_a.recall("pytest", cwd=dirs["personal_repo"]) == []
    assert svc_a.list_memories(boundary="personal", status="active") == []


# ── Sensitive content gate ───────────────────────────────────────────────────────────────────


@pytest.mark.parametrize("secret_kind,payload", list(SYNTHETIC_SECRETS.items()))
def test_sensitive_content_gate_rejects_secrets(
    tmp_path: Path, secret_kind: str, payload: str
) -> None:
    vault, dirs = _setup_workspace(tmp_path)
    svc = MemoryService(vault)

    with pytest.raises(SensitiveContentError) as exc_info:
        svc.add(payload, kind="fact", cwd=dirs["personal_repo"])
    assert exc_info.value.reasons, f"Expected reasons for {secret_kind}"
    # Error message must NEVER echo back raw payload secret.
    assert payload not in str(exc_info.value)

    with pytest.raises(SensitiveContentError):
        svc.propose(payload, kind="fact", cwd=dirs["personal_repo"])

    clean = svc.add("用 .venv/bin/pytest", kind="rule", cwd=dirs["personal_repo"])
    with pytest.raises(SensitiveContentError):
        svc.correct(clean.id, payload)


@pytest.mark.parametrize(
    "clean_text",
    [
        "合并 PR 前先跑远端测试",
        "用 .venv/bin/pytest",
        "Check https://docs.python.org/3/ before guessing stdlib behavior",
        "Local dev server runs on http://127.0.0.1:8765",
    ],
)
def test_sensitive_content_gate_allows_clean_engineering_rules(
    tmp_path: Path, clean_text: str
) -> None:
    vault, dirs = _setup_workspace(tmp_path)
    svc = MemoryService(vault)
    rec = svc.add(clean_text, kind="rule", cwd=dirs["personal_repo"])
    assert rec.content == clean_text


# ── Work vs Personal strict boundary isolation ───────────────────────────────────────────────


def test_boundary_work_vs_personal_zero_cross_leak(tmp_path: Path) -> None:
    vault, dirs = _setup_workspace(tmp_path)
    svc = MemoryService(vault, clock=FakeClock())

    w_mem = svc.add(
        "工单发布前必须校验变更窗口",
        kind="rule",
        cwd=dirs["work_repo"],
        promote_l0=True,
    )
    p_mem = svc.add(
        "工单与个人脚本统一用 ruff 格式化",
        kind="preference",
        cwd=dirs["personal_repo"],
        promote_l0=True,
    )

    # Recall strictly isolated.
    work_hits = svc.recall("工单", cwd=dirs["work_repo"])
    assert [h.memory.id for h in work_hits] == [w_mem.id]
    personal_hits = svc.recall("工单", cwd=dirs["personal_repo"])
    assert [h.memory.id for h in personal_hits] == [p_mem.id]

    # L0 snapshot strictly isolated.
    w_snap = svc.l0_snapshot(cwd=dirs["work_repo"])
    assert [m.id for m in w_snap.project_items] == [w_mem.id]
    assert p_mem.id not in w_snap.rendered_text

    p_snap = svc.l0_snapshot(cwd=dirs["personal_repo"])
    assert [m.id for m in p_snap.project_items] == [p_mem.id]
    assert w_mem.id not in p_snap.rendered_text

    # get_memory & forget & confirm & correct reject cross-boundary access.
    with pytest.raises(BoundaryViolationError):
        svc.get_memory(w_mem.id, boundary="personal")
    with pytest.raises(BoundaryViolationError):
        svc.get_memory(p_mem.id, boundary="work")
    with pytest.raises(BoundaryViolationError):
        svc.forget(w_mem.id, boundary="personal")
    with pytest.raises(BoundaryViolationError):
        svc.correct(w_mem.id, "试图跨界改写", boundary="personal")

    # Work caller cannot write to global or personal scope.
    with pytest.raises(BoundaryViolationError):
        svc.add("试图越界写 global", kind="rule", cwd=dirs["work_repo"], scope="global")
    with pytest.raises(BoundaryViolationError):
        svc.propose(
            "试图越界写 personal",
            kind="rule",
            cwd=dirs["work_repo"],
            scope="boundary:personal",
        )

    # Read-only boundary denies writes and returns empty L0 snapshot.
    with pytest.raises(BoundaryViolationError):
        svc.add("只读边界禁止写", kind="fact", cwd=dirs["readonly_dir"])
    assert svc.l0_snapshot(cwd=dirs["readonly_dir"]).rendered_text == ""


def test_same_project_slug_and_tombstones_stay_isolated_across_boundaries(
    tmp_path: Path,
) -> None:
    vault, dirs = _setup_workspace(tmp_path)
    p_same = dirs["personal_container"] / "shared-name"
    w_same = dirs["work_container"] / "shared-name"
    p_same.mkdir()
    w_same.mkdir()

    svc = MemoryService(vault, clock=FakeClock())
    p_item = svc.add("个人同名项目规则", kind="rule", cwd=p_same, promote_l0=True)
    w_item = svc.add("工作同名项目规则", kind="rule", cwd=w_same, promote_l0=True)

    # Identical project slug (`project:shared-name`) never leaks across boundaries.
    assert [h.memory.id for h in svc.recall("同名项目", cwd=p_same)] == [p_item.id]
    assert [h.memory.id for h in svc.recall("同名项目", cwd=w_same)] == [w_item.id]
    assert [m.id for m in svc.l0_snapshot(cwd=p_same).project_items] == [p_item.id]
    assert [m.id for m in svc.l0_snapshot(cwd=w_same).project_items] == [w_item.id]

    # Tombstone in work does NOT block identical text in personal.
    w_tomb = svc.add("统一使用 Makefile 入口", kind="rule", cwd=w_same)
    svc.forget(w_tomb.id, hard=True, boundary="work")
    p_ok = svc.propose("统一使用 Makefile 入口", kind="rule", cwd=p_same)
    assert p_ok.boundary == "personal" and p_ok.status == "candidate"


# ── Idempotency, temporal `as_of`, L0 budget & stale auto-demotion ───────────────────────────


def test_idempotency_replay_and_conflict(tmp_path: Path) -> None:
    vault, dirs = _setup_workspace(tmp_path)
    svc = MemoryService(vault)

    first = svc.propose(
        "用 .venv/bin/pytest",
        kind="rule",
        cwd=dirs["personal_repo"],
        idempotency_key="req-001",
    )
    replay = svc.propose(
        "用 .venv/bin/pytest",
        kind="rule",
        cwd=dirs["personal_repo"],
        idempotency_key="req-001",
    )
    assert replay.id == first.id
    assert len(svc.list_memories()) == 1

    # Different content with same key -> conflict.
    with pytest.raises(IdempotencyConflictError):
        svc.propose(
            "改用 uv run pytest",
            kind="rule",
            cwd=dirs["personal_repo"],
            idempotency_key="req-001",
        )

    # Same content in DIFFERENT boundary with same key -> conflict (never leaks cross-boundary!).
    with pytest.raises(IdempotencyConflictError):
        svc.propose(
            "用 .venv/bin/pytest",
            kind="rule",
            cwd=dirs["work_repo"],
            idempotency_key="req-001",
        )


def test_temporal_as_of_filtering(tmp_path: Path) -> None:
    vault, dirs = _setup_workspace(tmp_path)
    svc = MemoryService(vault)

    q1 = svc.add(
        "发布节奏为每周二",
        kind="fact",
        cwd=dirs["personal_repo"],
        valid_from="2026-01-01",
        valid_until="2026-03-31",
    )
    q2 = svc.add(
        "发布节奏调整为每周四",
        kind="fact",
        cwd=dirs["personal_repo"],
        valid_from="2026-04-01",
        valid_until="2026-06-30",
    )

    hits_feb = svc.recall("发布节奏", cwd=dirs["personal_repo"], as_of="2026-02-15")
    assert [h.memory.id for h in hits_feb] == [q1.id]

    hits_may = svc.recall("发布节奏", cwd=dirs["personal_repo"], as_of="2026-05-10")
    assert [h.memory.id for h in hits_may] == [q2.id]

    hits_dec = svc.recall("发布节奏", cwd=dirs["personal_repo"], as_of="2026-12-01")
    assert hits_dec == []


def test_l0_budget_ordering_and_stale_auto_demotion(tmp_path: Path) -> None:
    vault, dirs = _setup_workspace(tmp_path)
    clock = FakeClock(1_700_000_000)
    svc = MemoryService(vault, clock=clock)

    fact_l0 = svc.add(
        "当前测试节点为 node-a",
        kind="fact",
        cwd=dirs["personal_repo"],
        promote_l0=True,
    )
    clock.advance(10)
    rule_l0 = svc.add(
        "合并 PR 前先跑远端测试",
        kind="rule",
        cwd=dirs["personal_repo"],
        promote_l0=True,
    )
    clock.advance(10)
    pinned_global = svc.add(
        "回复使用简洁中文",
        kind="preference",
        cwd=dirs["personal_repo"],
        scope="boundary:personal",
        promote_l0=True,
        pinned=True,
    )

    snap1 = svc.l0_snapshot(cwd=dirs["personal_repo"])
    assert [m.id for m in snap1.global_items] == [pinned_global.id]
    # Newer confirmed_at comes before older within project items.
    assert [m.id for m in snap1.project_items] == [rule_l0.id, fact_l0.id]
    assert len(snap1.snapshot_hash) == 8
    # Deterministic hash on repeated calls.
    assert svc.l0_snapshot(cwd=dirs["personal_repo"]).snapshot_hash == snap1.snapshot_hash

    # Tight char budget truncates cleanly without exceeding max_chars.
    tight = svc.l0_snapshot(cwd=dirs["personal_repo"], max_chars=55)
    assert tight.total_chars <= 55
    assert len(tight.rendered_text) <= 55

    # Advance 45 days: fact (30d review) auto-demotes from L0, rule (365d) stays in L0!
    clock.advance(45 * 86400)
    snap2 = svc.l0_snapshot(cwd=dirs["personal_repo"])
    assert [m.id for m in snap2.project_items] == [rule_l0.id]
    assert fact_l0.id not in [m.id for m in snap2.project_items]

    # Yet the stale fact is STILL recallable in L1 with stale=True!
    recalled = svc.recall("node-a", cwd=dirs["personal_repo"])
    assert len(recalled) == 1
    assert recalled[0].memory.id == fact_l0.id
    assert recalled[0].stale is True


# ── `export_view` isolation & `VAULT_ENTRY_DIRS` guard ───────────────────────────────────────


def test_export_view_excludes_non_exportable_and_refuses_vault_entry_dirs(tmp_path: Path) -> None:
    vault, dirs = _setup_workspace(tmp_path)
    svc = MemoryService(vault)

    svc.add("个人边界导出测试规则", kind="rule", cwd=dirs["personal_repo"], promote_l0=True)
    svc.add("工作边界敏感项目规则", kind="rule", cwd=dirs["work_repo"], promote_l0=True)

    # Default export writes under <vault>/.kg/memory/view/ and skips non-exportable work.
    exported = svc.export_view()
    assert len(exported) == 1
    assert exported[0] == (vault / ".kg" / "memory" / "view" / "personal.md").resolve()
    text = exported[0].read_text(encoding="utf-8")
    assert "个人边界导出测试规则" in text
    assert "工作边界敏感项目规则" not in text

    # Explicit opt-in exports non-exportable boundaries too.
    exported_all = svc.export_view(include_non_exportable=True)
    assert {p.name for p in exported_all} == {"personal.md", "work.md"}

    # Refuses vault root and EVERY VAULT_ENTRY_DIRS folder (direct and nested).
    with pytest.raises(BoundaryViolationError):
        svc.export_view(out_dir=vault)
    for entry_dir in VAULT_ENTRY_DIRS:
        with pytest.raises(BoundaryViolationError):
            svc.export_view(out_dir=vault / entry_dir)
        with pytest.raises(BoundaryViolationError):
            svc.export_view(out_dir=vault / entry_dir / "nested")
