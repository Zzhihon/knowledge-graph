"""Tests for L2 scrubbed session digest indexing and read-only `search_sessions`."""

from __future__ import annotations

import json
from typing import TYPE_CHECKING

import pytest
import yaml
from click.testing import CliRunner

from kg.interfaces.cli.commands.memory import memory_group
from kg.memory.boundaries import boundaries_config_path
from kg.memory.model import BoundaryViolationError, OriginRecord
from kg.memory.service import MemoryService
from kg.memory.sessions_index import index_capture_inbox, search_sessions
from kg.memory.store import connect_ro, connect_rw, memory_db_path, transaction

if TYPE_CHECKING:
    from pathlib import Path


def _setup_vault(tmp_path: Path) -> tuple[Path, Path, Path, Path, Path]:
    vault = tmp_path / "vault"
    vault.mkdir()
    personal_root = tmp_path / "personal-projects"
    personal_repo = personal_root / "notes-app"
    work_root = tmp_path / "work-projects"
    work_repo = work_root / "ops-service"
    denied_dir = personal_root / "private-deny"
    unknown_dir = tmp_path / "unconfigured-dir"
    for d in (personal_repo, work_repo, denied_dir, unknown_dir):
        d.mkdir(parents=True)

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
        },
        "deny": [str(denied_dir)],
    }
    cfg_path = boundaries_config_path(vault)
    cfg_path.parent.mkdir(parents=True, exist_ok=True)
    cfg_path.write_text(yaml.safe_dump(cfg, allow_unicode=True), encoding="utf-8")
    return vault, personal_repo, work_repo, denied_dir, unknown_dir


def _write_digest(
    vault: Path,
    batch_id: str,
    filename: str,
    *,
    source: str,
    session_id: str,
    project: str,
    cwd: Path,
    body: str,
    byte_range: str = "0-500",
    started_at: str = "11-29 10:00",
    ended_at: str = "11-29 10:10",
    branch: str = "main",
) -> Path:
    folder = vault / ".kg" / "capture" / "inbox" / batch_id
    folder.mkdir(parents=True, exist_ok=True)
    header = {
        "source": source,
        "session": session_id,
        "project": project,
        "cwd": str(cwd),
        "branch": branch,
        "from": started_at,
        "to": ended_at,
        "bytes": byte_range,
    }
    text = "---\n" + yaml.safe_dump(header, allow_unicode=True, sort_keys=False) + "---\n\n" + body
    target = folder / filename
    target.write_text(text + "\n", encoding="utf-8")
    return target


def test_incremental_index_capture_inbox_and_skips(tmp_path: Path) -> None:
    vault, personal_repo, _, denied_dir, unknown_dir = _setup_vault(tmp_path)

    d1 = _write_digest(
        vault,
        "20261129-100000",
        "01-claude-s1.md",
        source="claude",
        session_id="sess-1",
        project="notes-app",
        cwd=personal_repo,
        body="[用户 11-29 10:00] 排查 sqlite WAL 并发读写锁问题",
    )
    # Ignored files: result.md, dotfile, hidden batch dir.
    batch_dir = d1.parent
    (batch_dir / "result.md").write_text("# done\n", encoding="utf-8")
    (batch_dir / ".hidden.md").write_text("hidden\n", encoding="utf-8")
    hidden_batch = vault / ".kg" / "capture" / "inbox" / ".20261129-100000.tmp"
    hidden_batch.mkdir(parents=True, exist_ok=True)
    (hidden_batch / "01-claude-tmp.md").write_text("tmp\n", encoding="utf-8")

    # Denied & unknown cwd digests MUST fail closed and never be indexed.
    _write_digest(
        vault,
        "20261129-100000",
        "02-codex-denied.md",
        source="codex",
        session_id="sess-denied",
        project="private-deny",
        cwd=denied_dir,
        body="denied boundary digest",
    )
    _write_digest(
        vault,
        "20261129-100000",
        "03-agy-unknown.md",
        source="agy",
        session_id="sess-unknown",
        project="unknown",
        cwd=unknown_dir,
        body="unknown boundary digest",
    )

    # Dry-run creates ZERO DB files.
    dry = index_capture_inbox(vault, dry_run=True)
    assert dry.dry_run is True
    assert dry.scanned == 3
    assert dry.indexed == 1
    assert dry.skipped_boundary == 2
    assert not memory_db_path(vault).exists()

    # First real run indexes 1 digest.
    r1 = index_capture_inbox(vault)
    assert r1.indexed == 1
    assert r1.updated == 0
    assert r1.skipped_unchanged == 0
    assert r1.skipped_boundary == 2

    # Second run with no changes is completely idempotent.
    r2 = index_capture_inbox(vault)
    assert r2.indexed == 0
    assert r2.updated == 0
    assert r2.skipped_unchanged == 1

    # Update digest content -> triggers UPDATE + FTS5 trigger resync.
    _write_digest(
        vault,
        "20261129-100000",
        "01-claude-s1.md",
        source="claude",
        session_id="sess-1",
        project="notes-app",
        cwd=personal_repo,
        body="[用户 11-29 10:00] 改用 FTS5 外置内容表做全文检索",
    )
    r3 = index_capture_inbox(vault)
    assert r3.indexed == 0
    assert r3.updated == 1

    old_hits = search_sessions("WAL", vault=vault, cwd=personal_repo)
    assert old_hits.hits == []
    new_hits = search_sessions("全文检索", vault=vault, cwd=personal_repo)
    assert len(new_hits.hits) == 1
    assert new_hits.hits[0].session_id == "sess-1"

    ro = connect_ro(memory_db_path(vault))
    try:
        ro.execute("INSERT INTO session_digest_fts(session_digest_fts) VALUES('integrity-check')")
    except Exception:
        # `connect_ro` blocks writes (even integrity-check command); verify via rw instead.
        pass
    finally:
        ro.close()

    rw = connect_rw(memory_db_path(vault))
    try:
        rw.execute("INSERT INTO session_digest_fts(session_digest_fts) VALUES('integrity-check')")
    finally:
        rw.close()


def test_secret_scrubbing_on_index_and_defensive_scrub_on_search(tmp_path: Path) -> None:
    vault, personal_repo, _, _, _ = _setup_vault(tmp_path)
    synth_key = "sk-" + "proj" + "AbCdEfGhIjKlMnOpQrStUvWxYz"
    synth_pw = "pass" + "word=DemoSecret987654"
    synth_ip = "10.23." + "45.67"
    synth_home = "/Users/alice/projects/notes-app"

    _write_digest(
        vault,
        "20261129-110000",
        "01-claude-scrub.md",
        source="claude",
        session_id="sess-scrub",
        project="notes-app",
        cwd=personal_repo,
        body=(
            f"[用户 11-29 11:00] 调试部署配置，日志里曾出现 {synth_key}、"
            f"{synth_pw}、主机 {synth_ip} 以及路径 {synth_home}，请保留部署关键词。"
        ),
    )

    rep = index_capture_inbox(vault)
    assert rep.indexed == 1

    # Verify raw stored columns contain ZERO leaked secrets or raw home usernames.
    ro = connect_ro(memory_db_path(vault))
    try:
        row = ro.execute(
            "SELECT content, tokens, cwd FROM session_digest WHERE session_id = 'sess-scrub'"
        ).fetchone()
        assert row is not None
        for leaked in (synth_key, "DemoSecret987654", synth_ip, "/Users/alice"):
            assert leaked not in row["content"]
            assert leaked not in row["tokens"]
        assert "/Users/" not in row["cwd"]
    finally:
        ro.close()

    # Also test defensive scrubbing at search time even if DB somehow contained raw secrets.
    rw = connect_rw(memory_db_path(vault))
    try:
        with transaction(rw):
            rw.execute(
                """
                UPDATE session_digest
                SET content = ?
                WHERE session_id = 'sess-scrub'
                """,
                (f"部署配置 raw leak {synth_key} {synth_ip} {synth_home}",),
            )
    finally:
        rw.close()

    search_res = search_sessions("部署配置", vault=vault, cwd=personal_repo)
    assert len(search_res.hits) == 1
    snippet = search_res.hits[0].snippet
    for leaked in (synth_key, synth_ip, "/Users/alice"):
        assert leaked not in snippet


def test_strict_boundary_isolation_work_vs_personal(tmp_path: Path) -> None:
    vault, personal_repo, work_repo, denied_dir, unknown_dir = _setup_vault(tmp_path)

    # Identical high-BM25 keyword ("dragonfly") in both personal and work digests.
    _write_digest(
        vault,
        "20261129-120000",
        "01-claude-personal.md",
        source="claude",
        session_id="sess-personal",
        project="notes-app",
        cwd=personal_repo,
        body="[用户 11-29 12:00] 个人环境调试 dragonfly 缓存内存上限",
    )
    _write_digest(
        vault,
        "20261129-120000",
        "02-codex-work.md",
        source="codex",
        session_id="sess-work",
        project="ops-service",
        cwd=work_repo,
        body="[用户 11-29 12:00] 工作环境排查 dragonfly dragonfly dragonfly 集群延迟",
    )

    rep = index_capture_inbox(vault)
    assert rep.indexed == 2

    # Personal search sees ONLY personal digest (zero cross-boundary hits!).
    p_res = search_sessions("dragonfly", vault=vault, cwd=personal_repo)
    assert [h.session_id for h in p_res.hits] == ["sess-personal"]
    assert all(h.boundary == "personal" for h in p_res.hits)

    # Work search sees ONLY work digest (zero cross-boundary hits!).
    w_res = search_sessions("dragonfly", vault=vault, cwd=work_repo)
    assert [h.session_id for h in w_res.hits] == ["sess-work"]
    assert all(h.boundary == "work" for h in w_res.hits)

    # Source & project filters work inside boundary.
    assert search_sessions("dragonfly", vault=vault, boundary="work", source="claude").hits == []
    assert len(search_sessions("dragonfly", vault=vault, boundary="work", source="codex").hits) == 1
    assert (
        len(
            search_sessions(
                "dragonfly", vault=vault, boundary="personal", project="notes-app"
            ).hits
        )
        == 1
    )

    # Fail-closed checks: unknown cwd, denied cwd, missing boundary/cwd, mismatched boundary.
    with pytest.raises(BoundaryViolationError):
        search_sessions("dragonfly", vault=vault, cwd=unknown_dir)
    with pytest.raises(BoundaryViolationError):
        search_sessions("dragonfly", vault=vault, cwd=denied_dir)
    with pytest.raises(BoundaryViolationError):
        search_sessions("dragonfly", vault=vault)
    with pytest.raises(BoundaryViolationError):
        search_sessions("dragonfly", vault=vault, cwd=personal_repo, boundary="work")


def test_tombstoned_origin_exclusion_from_l2_search(tmp_path: Path) -> None:
    vault, personal_repo, work_repo, _, _ = _setup_vault(tmp_path)

    # Two parts of sess-1 (0-500 and 500-900) plus sess-2 in personal, plus sess-1 in work.
    _write_digest(
        vault,
        "20261129-130000",
        "01-claude-s1-part1.md",
        source="claude",
        session_id="sess-tomb-1",
        project="notes-app",
        cwd=personal_repo,
        byte_range="0-500",
        body="[用户 11-29 13:00] 讨论 kratos 网关熔断策略 part1",
    )
    _write_digest(
        vault,
        "20261129-130000",
        "02-claude-s1-part2.md",
        source="claude",
        session_id="sess-tomb-1",
        project="notes-app",
        cwd=personal_repo,
        byte_range="500-900",
        body="[用户 11-29 13:05] 讨论 kratos 网关熔断策略 part2",
    )
    _write_digest(
        vault,
        "20261129-130000",
        "03-claude-s2.md",
        source="claude",
        session_id="sess-keep-2",
        project="notes-app",
        cwd=personal_repo,
        byte_range="0-400",
        body="[用户 11-29 13:10] 讨论 kratos 网关熔断策略 kept",
    )
    _write_digest(
        vault,
        "20261129-130000",
        "04-claude-work.md",
        source="claude",
        session_id="sess-work-1",
        project="ops-service",
        cwd=work_repo,
        byte_range="0-500",
        body="[用户 11-29 13:15] 工作边界 kratos 网关熔断策略",
    )
    assert index_capture_inbox(vault).indexed == 4

    svc = MemoryService(vault)

    # 1. Forget a memory referencing specific byte_range 0-500 -> excludes ONLY part1 in personal!
    m_range = svc.add(
        "熔断规则 part1",
        kind="rule",
        cwd=personal_repo,
        origins=(OriginRecord(source="claude", session_id="sess-tomb-1", locator="0-500"),),
    )
    svc.forget(m_range.id, reason="remove part1", hard=False)

    res_after_range = search_sessions("熔断策略", vault=vault, cwd=personal_repo)
    returned_pairs = {(h.session_id, h.byte_range) for h in res_after_range.hits}
    assert ("sess-tomb-1", "0-500") not in returned_pairs
    assert ("sess-tomb-1", "500-900") in returned_pairs
    assert ("sess-keep-2", "0-400") in returned_pairs

    # A work-boundary tombstone mentioning sess-keep-2 MUST NOT hide personal digests.
    m_work = svc.add(
        "工作边界独立规则",
        kind="rule",
        cwd=work_repo,
        origins=(OriginRecord(source="claude", session_id="sess-keep-2", locator=""),),
    )
    svc.forget(m_work.id, reason="work-only tombstone", hard=True)
    res_still_visible = search_sessions("熔断策略", vault=vault, cwd=personal_repo)
    assert ("sess-keep-2", "0-400") in {
        (h.session_id, h.byte_range) for h in res_still_visible.hits
    }

    # Work boundary is unaffected by personal tombstone.
    work_res = search_sessions("熔断策略", vault=vault, cwd=work_repo)
    assert [h.session_id for h in work_res.hits] == ["sess-work-1"]

    # 2. Restoring the soft-forgotten memory makes part1 searchable again.
    svc.restore(m_range.id)
    res_restored = search_sessions("熔断策略", vault=vault, cwd=personal_repo)
    assert ("sess-tomb-1", "0-500") in {(h.session_id, h.byte_range) for h in res_restored.hits}

    # 3. Hard-forgetting a session-level origin (empty locator) hides ALL parts of sess-1!
    m_sess = svc.add(
        "整段会话需遗忘",
        kind="fact",
        cwd=personal_repo,
        origins=(OriginRecord(source="claude", session_id="sess-tomb-1", locator=""),),
    )
    svc.forget(m_sess.id, reason="forget whole session", hard=True)

    res_after_sess = search_sessions("熔断策略", vault=vault, cwd=personal_repo)
    assert [h.session_id for h in res_after_sess.hits] == ["sess-keep-2"]


def test_max_chars_budget_focused_snippets_empty_query_and_ro_mode(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    vault, personal_repo, _, _, _ = _setup_vault(tmp_path)

    # Missing DB returns empty cleanly without creating files.
    empty_res = search_sessions("anything", vault=vault, cwd=personal_repo)
    assert empty_res.hits == [] and empty_res.total_chars == 0
    assert not memory_db_path(vault).exists()

    # Create 6 long digests containing "sentinel" deep in the text.
    filler = "这是一段用于测试摘要截断与字符预算控制的背景上下文内容。" * 15
    for idx in range(6):
        _write_digest(
            vault,
            "20261129-140000",
            f"0{idx + 1}-claude-long-{idx}.md",
            source="claude",
            session_id=f"sess-long-{idx}",
            project="notes-app",
            cwd=personal_repo,
            byte_range=f"{idx * 100}-{(idx + 1) * 100}",
            ended_at=f"11-29 14:0{idx}",
            body=f"{filler} 关键标记 sentinel-{idx} 需要出现在聚焦片段中 {filler}",
        )
    assert index_capture_inbox(vault).indexed == 6

    # Spy on connect_ro to verify search_sessions strictly opens DB via connect_ro.
    ro_calls = 0
    orig_connect_ro = connect_ro

    def _spy_connect_ro(path: Path | str):
        nonlocal ro_calls
        ro_calls += 1
        conn = orig_connect_ro(path)
        assert conn.execute("PRAGMA query_only").fetchone()[0] == 1
        return conn

    monkeypatch.setattr("kg.memory.sessions_index.connect_ro", _spy_connect_ro)

    # Strict max_chars budget enforcement.
    budget_res = search_sessions(
        "sentinel",
        vault=vault,
        cwd=personal_repo,
        limit=8,
        max_chars=300,
        snippet_chars=120,
    )
    assert ro_calls == 1
    assert len(budget_res.hits) >= 2
    assert budget_res.truncated is True
    assert budget_res.total_chars == sum(len(h.snippet) for h in budget_res.hits)
    assert budget_res.total_chars <= 300
    for hit in budget_res.hits:
        assert len(hit.snippet) <= 120
        assert "sentinel" in hit.snippet

    # Tight budget smaller than snippet_chars still enforces total_chars <= max_chars.
    tight_res = search_sessions(
        "sentinel",
        vault=vault,
        cwd=personal_repo,
        max_chars=60,
        snippet_chars=320,
    )
    assert len(tight_res.hits) == 1
    assert tight_res.total_chars <= 60

    # Empty query returns most recent digests gracefully within budget.
    recent_res = search_sessions(
        "", vault=vault, cwd=personal_repo, limit=3, max_chars=500, snippet_chars=150
    )
    assert len(recent_res.hits) == 3
    assert recent_res.hits[0].session_id == "sess-long-5"
    assert recent_res.total_chars <= 500


def test_cli_index_sessions_and_session_search(tmp_path: Path) -> None:
    vault, personal_repo, work_repo, _, unknown_dir = _setup_vault(tmp_path)
    runner = CliRunner()

    _write_digest(
        vault,
        "20261129-150000",
        "01-agy-personal.md",
        source="agy",
        session_id="sess-cli-p1",
        project="notes-app",
        cwd=personal_repo,
        body="[用户 11-29 15:00] 讨论 session-search 命令行参数与字符预算",
    )
    _write_digest(
        vault,
        "20261129-150000",
        "02-claude-work.md",
        source="claude",
        session_id="sess-cli-w1",
        project="ops-service",
        cwd=work_repo,
        body="[用户 11-29 15:00] 讨论 session-search 工作区隔离",
    )

    # Dry-run index-sessions.
    res_dry = runner.invoke(
        memory_group,
        ["index-sessions", "--dry-run", "--vault", str(vault), "--json"],
    )
    assert res_dry.exit_code == 0, res_dry.output
    assert json.loads(res_dry.output)["indexed"] == 2
    assert not memory_db_path(vault).exists()

    # Real index-sessions.
    res_idx = runner.invoke(
        memory_group,
        ["index-sessions", "--vault", str(vault), "--json"],
    )
    assert res_idx.exit_code == 0, res_idx.output
    assert json.loads(res_idx.output)["indexed"] == 2

    # session-search in personal repo finds ONLY personal agy digest.
    res_search = runner.invoke(
        memory_group,
        [
            "session-search",
            "session-search",
            "--cwd",
            str(personal_repo),
            "--source",
            "agy",
            "--max-chars",
            "200",
            "--vault",
            str(vault),
            "--json",
        ],
    )
    assert res_search.exit_code == 0, res_search.output
    search_data = json.loads(res_search.output)
    assert search_data["boundary"] == "personal"
    assert [h["session_id"] for h in search_data["hits"]] == ["sess-cli-p1"]
    assert search_data["total_chars"] <= 200

    # Unknown cwd fails closed with exit code 1.
    res_denied = runner.invoke(
        memory_group,
        ["session-search", "session-search", "--cwd", str(unknown_dir), "--vault", str(vault)],
    )
    assert res_denied.exit_code == 1
