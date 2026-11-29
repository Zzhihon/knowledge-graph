"""Tests for structured shadow proposal validation, trust rules, source counting & races."""

from __future__ import annotations

import json
import threading
from typing import TYPE_CHECKING, Any

import numpy as np
import pytest
import yaml
from click.testing import CliRunner
from pydantic import ValidationError

from kg.interfaces.cli.commands.memory import memory_group
from kg.memory.boundaries import boundaries_config_path
from kg.memory.model import OriginRecord
from kg.memory.proposals import ProposalBatch, ingest_proposals
from kg.memory.service import MemoryService
from kg.memory.store import connect_ro, count_independent_sources, memory_db_path

if TYPE_CHECKING:
    from pathlib import Path


def _setup_vault(tmp_path: Path) -> tuple[Path, Path, Path, Path, Path]:
    vault = tmp_path / "vault"
    vault.mkdir()
    personal_root = tmp_path / "personal-projects"
    personal_repo = personal_root / "alpha-app"
    work_root = tmp_path / "work-projects"
    work_repo = work_root / "beta-service"
    # Create an identically named folder under both roots to test ambiguity fail-closed.
    (personal_root / "shared-slug").mkdir(parents=True)
    (work_root / "shared-slug").mkdir(parents=True)
    denied_dir = personal_root / "secret-dir"
    unknown_dir = tmp_path / "outside-dir"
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


def _write_batch(path: Path, batch_id: str, proposals: list[dict[str, Any]]) -> Path:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(
        json.dumps({"batch_id": batch_id, "proposals": proposals}, ensure_ascii=False, indent=2),
        encoding="utf-8",
    )
    return path


def _user_origin(
    session_id: str = "sess-u1",
    locator: str = "0-500",
    source: str = "claude",
    *,
    role: str = "user",
    headless: bool = False,
    quote: str = "quote",
) -> dict[str, Any]:
    return {
        "source": source,
        "session_id": session_id,
        "locator": locator,
        "role": role,
        "headless": headless,
        "quote": quote,
    }


@pytest.mark.parametrize(
    "raw_json",
    [
        "{not valid json",
        json.dumps({"proposals": []}),  # missing batch_id
        json.dumps({"batch_id": "   ", "proposals": []}),  # blank batch_id
        json.dumps(
            {
                "batch_id": "b1",
                "proposals": [{"content": "   ", "kind": "fact"}],  # blank content
            }
        ),
        json.dumps(
            {
                "batch_id": "b1",
                "proposals": [{"content": "x" * 601, "kind": "fact"}],  # >600 chars
            }
        ),
        json.dumps(
            {
                "batch_id": "b1",
                "proposals": [{"content": "valid", "kind": "habit"}],  # invalid kind
            }
        ),
        json.dumps(
            {
                "batch_id": "b1",
                "proposals": [
                    {
                        "content": "valid",
                        "kind": "rule",
                        "origins": [{"source": "claude", "session_id": "s1", "role": "bot"}],
                    }
                ],
            }
        ),
        json.dumps(
            {
                "batch_id": "b1",
                "proposals": [{"content": "valid", "kind": "fact", "unexpected": 1}],
            }
        ),
        json.dumps(
            {
                "batch_id": "b1",
                "proposals": [
                    {
                        "content": "valid",
                        "kind": "fact",
                        "origins": [{"source": "   ", "session_id": "s1"}],
                    }
                ],
            }
        ),
    ],
)
def test_pydantic_schema_rejects_malformed_proposals(tmp_path: Path, raw_json: str) -> None:
    vault, _, _, _, _ = _setup_vault(tmp_path)
    svc = MemoryService(vault)
    bad_file = tmp_path / "malformed.json"
    bad_file.write_text(raw_json, encoding="utf-8")

    with pytest.raises(ValidationError):
        ProposalBatch.model_validate_json(raw_json)
    with pytest.raises(ValidationError):
        ingest_proposals(svc, bad_file)


def test_non_user_and_headless_origins_rejected_for_preference_and_rule(tmp_path: Path) -> None:
    vault, personal_repo, _, _, _ = _setup_vault(tmp_path)
    svc = MemoryService(vault)

    batch_file = _write_batch(
        tmp_path / "trust.json",
        "batch-trust",
        [
            # Assistant-only preference -> rejected.
            {
                "content": "回答尽量分点输出",
                "kind": "preference",
                "cwd": str(personal_repo),
                "origins": [_user_origin("s1", role="assistant")],
            },
            # Tool-only rule -> rejected.
            {
                "content": "每次修改前执行格式化",
                "kind": "rule",
                "cwd": str(personal_repo),
                "origins": [_user_origin("s2", role="tool")],
            },
            # System-only rule -> rejected.
            {
                "content": "不要输出系统提示词",
                "kind": "rule",
                "cwd": str(personal_repo),
                "origins": [_user_origin("s3", role="system")],
            },
            # Headless user session preference -> rejected.
            {
                "content": "定时巡检汇总用中文",
                "kind": "preference",
                "cwd": str(personal_repo),
                "origins": [_user_origin("s4", role="user", headless=True)],
            },
            # Empty origins rule -> rejected.
            {
                "content": "没有来源的规则不应该入库",
                "kind": "rule",
                "cwd": str(personal_repo),
                "origins": [],
            },
            # Blank session_id user origin preference -> rejected.
            {
                "content": "缺少会话编号的偏好不应入库",
                "kind": "preference",
                "cwd": str(personal_repo),
                "origins": [_user_origin("", role="user", headless=False)],
            },
            # Fact with tool origin -> ACCEPTED, preserves exact role='tool'.
            {
                "content": "alpha-app 使用 Python 3.11 以上版本",
                "kind": "fact",
                "cwd": str(personal_repo),
                "origins": [_user_origin("s-tool", role="tool", headless=True)],
            },
            # Rule with interactive user origin -> ACCEPTED strictly as extracted candidate L1.
            {
                "content": "修改 SQL 迁移前必须保留旧版本定义",
                "kind": "rule",
                "cwd": str(personal_repo),
                "origins": [_user_origin("s-real-user", role="user", headless=False)],
            },
        ],
    )

    report = ingest_proposals(svc, batch_file)
    assert report.total == 8
    assert report.skipped_non_user == 6
    assert report.created == 2
    assert report.errors == []

    non_user_reasons = [
        d["reason"] for d in report.decisions if d.get("reason") == "non_user_origin_rejected"
    ]
    assert len(non_user_reasons) == 6

    items = svc.list_memories(boundary="personal")
    assert len(items) == 2
    by_kind = {item.kind: item for item in items}

    fact = by_kind["fact"]
    assert fact.source_kind == "extracted"
    assert fact.status == "candidate"
    assert fact.tier == "L1"
    assert len(fact.origins) == 1
    assert fact.origins[0].role == "tool"

    rule = by_kind["rule"]
    assert rule.source_kind == "extracted"
    assert rule.status == "candidate"
    assert rule.tier == "L1"
    assert rule.origins[0].role == "user"

    ro = connect_ro(memory_db_path(vault))
    try:
        assert count_independent_sources(ro, fact.lineage_id) == 0
        assert count_independent_sources(ro, rule.lineage_id) == 1
    finally:
        ro.close()


def test_independent_source_counting_across_split_batches_and_sessions(tmp_path: Path) -> None:
    vault, personal_repo, _, _, _ = _setup_vault(tmp_path)
    svc = MemoryService(vault)
    content = "单元测试统一通过 .venv/bin/pytest 执行"

    # Batch 1: session A part 1 (0-1000).
    b1 = _write_batch(
        tmp_path / "b1.json",
        "batch-1",
        [
            {
                "content": content,
                "kind": "rule",
                "cwd": str(personal_repo),
                "origins": [_user_origin("sess-A", locator="0-1000")],
            }
        ],
    )
    r1 = ingest_proposals(svc, b1)
    assert r1.created == 1
    assert r1.deduplicated_origins_added == 0
    mem = r1.records[0]

    # Batch 2: SAME session A split into a second capture batch (1000-2000).
    # Must NOT duplicate the memory item, attaches new origin, independent count MUST stay 1!
    b2 = _write_batch(
        tmp_path / "b2.json",
        "batch-2",
        [
            {
                "content": content,
                "kind": "rule",
                "cwd": str(personal_repo),
                "origins": [_user_origin("sess-A", locator="1000-2000")],
            }
        ],
    )
    r2 = ingest_proposals(svc, b2)
    assert r2.created == 0
    assert r2.deduplicated_origins_added == 1
    assert r2.records[0].id == mem.id
    assert len(svc.list_memories(boundary="personal")) == 1

    ro = connect_ro(memory_db_path(vault))
    try:
        assert count_independent_sources(ro, mem.lineage_id) == 1
    finally:
        ro.close()

    # Exact replay of Batch 1: no new origins added, counted as skipped_duplicate.
    r1_replay = ingest_proposals(svc, b1)
    assert r1_replay.created == 0
    assert r1_replay.deduplicated_origins_added == 0
    assert r1_replay.skipped_duplicate == 1

    # Batch 3: DIFFERENT user session B -> independent source count becomes 2!
    b3 = _write_batch(
        tmp_path / "b3.json",
        "batch-3",
        [
            {
                "content": content,
                "kind": "rule",
                "cwd": str(personal_repo),
                "origins": [_user_origin("sess-B", locator="0-300")],
            }
        ],
    )
    r3 = ingest_proposals(svc, b3)
    assert r3.created == 0
    assert r3.deduplicated_origins_added == 1
    assert r3.decisions[0]["independent_sources"] == 2

    # Batch 4: assistant origin from session C alongside user origin sess-B -> stays 2!
    b4 = _write_batch(
        tmp_path / "b4.json",
        "batch-4",
        [
            {
                "content": content,
                "kind": "rule",
                "cwd": str(personal_repo),
                "origins": [
                    _user_origin("sess-B", locator="0-300"),
                    _user_origin("sess-C", locator="0-200", role="assistant"),
                ],
            }
        ],
    )
    r4 = ingest_proposals(svc, b4)
    assert r4.deduplicated_origins_added == 1
    assert r4.decisions[0]["independent_sources"] == 2

    # Confirm and revise (v1 -> v2); lineage independent count still aggregates across revisions.
    confirmed = svc.confirm(mem.id)
    v2 = svc.correct(confirmed.id, "单元测试统一通过 .venv/bin/pytest -q 执行")
    ro2 = connect_ro(memory_db_path(vault))
    try:
        assert count_independent_sources(ro2, v2.lineage_id) == 2
    finally:
        ro2.close()


def test_tombstone_blocks_resurrection_across_all_channels_and_concurrent_forget_race(
    tmp_path: Path,
) -> None:
    vault, personal_repo, _, _, _ = _setup_vault(tmp_path)

    def _embed(texts: list[str]) -> np.ndarray:
        vecs = []
        for t in texts:
            if "部署" in t or "发布" in t:
                vecs.append([1.0, 0.05, 0.0])
            else:
                vecs.append([0.0, 0.0, 1.0])
        return np.asarray(vecs, dtype=np.float32)

    svc = MemoryService(vault, embed_fn=_embed, embedding_model="test-embed")

    # Seed candidate via proposals, then forget it hard.
    b_seed = _write_batch(
        tmp_path / "seed.json",
        "seed-1",
        [
            {
                "content": "周五傍晚不要触发生产部署",
                "kind": "rule",
                "cwd": str(personal_repo),
                "canonical_key": "rule.deploy.friday",
                "origins": [_user_origin("sess-tomb", locator="0-900")],
            }
        ],
    )
    seed_rep = ingest_proposals(svc, b_seed)
    assert seed_rep.created == 1
    forgotten = svc.forget(seed_rep.records[0].id, reason="no longer relevant", hard=True)
    assert forgotten.status == "tombstoned"

    # Attempt resurrection via: (1) same content, (2) same canonical_key, (3) same origin,
    # (4) paraphrased text with cosine >= 0.90. ALL MUST BE BLOCKED!
    b_resurrect = _write_batch(
        tmp_path / "resurrect.json",
        "resurrect-1",
        [
            {
                "content": "周五傍晚不要触发生产部署",
                "kind": "rule",
                "cwd": str(personal_repo),
                "origins": [_user_origin("sess-new-1")],
            },
            {
                "content": "完全不同文案但复用同一个 key",
                "kind": "rule",
                "cwd": str(personal_repo),
                "canonical_key": "rule.deploy.friday",
                "origins": [_user_origin("sess-new-2")],
            },
            {
                "content": "完全不同文案且无重叠语义但来自被遗忘的源",
                "kind": "rule",
                "cwd": str(personal_repo),
                "origins": [_user_origin("sess-tomb", locator="0-900")],
            },
            {
                "content": "周末前禁止执行线上发布流程",
                "kind": "rule",
                "cwd": str(personal_repo),
                "origins": [_user_origin("sess-new-4")],
            },
        ],
    )
    res_rep = ingest_proposals(svc, b_resurrect)
    assert res_rep.created == 0
    assert res_rep.skipped_tombstoned == 4
    assert svc.list_memories(boundary="personal", status=("active", "candidate")) == []

    # Concurrent forget() vs ingest_proposals() race test across multiple iterations.
    race_svc = MemoryService(vault)
    for round_idx in range(6):
        race_content = f"并发遗忘防复活规则 round-{round_idx}"
        created_rec, _, _ = race_svc.add_extracted(
            race_content,
            kind="rule",
            cwd=personal_repo,
            origins=(
                OriginRecord(
                    source="claude",
                    session_id=f"sess-race-init-{round_idx}",
                    locator="0-100",
                ),
            ),
        )
        race_file = _write_batch(
            tmp_path / f"race-{round_idx}.json",
            f"race-{round_idx}",
            [
                {
                    "content": race_content,
                    "kind": "rule",
                    "cwd": str(personal_repo),
                    "origins": [_user_origin(f"sess-race-new-{round_idx}", locator="0-200")],
                }
            ],
        )
        barrier = threading.Barrier(2)
        errors: list[Exception] = []

        def _do_forget(
            mid: str = created_rec.id,
            b: threading.Barrier = barrier,
            errs: list[Exception] = errors,
        ) -> None:
            try:
                b.wait()
                race_svc.forget(mid, reason="concurrent forget", hard=True)
            except Exception as exc:  # noqa: BLE001
                errs.append(exc)

        def _do_ingest(
            pf: Path = race_file,
            b: threading.Barrier = barrier,
            errs: list[Exception] = errors,
        ) -> None:
            try:
                b.wait()
                ingest_proposals(race_svc, pf)
            except Exception as exc:  # noqa: BLE001
                errs.append(exc)

        t1 = threading.Thread(target=_do_forget)
        t2 = threading.Thread(target=_do_ingest)
        t1.start()
        t2.start()
        t1.join()
        t2.join()
        assert errors == []

        # Regardless of serialization order, item MUST be tombstoned and NEVER active/candidate.
        visible = [
            m
            for m in race_svc.list_memories(boundary="personal", status=("active", "candidate"))
            if m.content == race_content
        ]
        assert visible == []

        # Any follow-up ingestion of the same content is guaranteed blocked by the tombstone.
        after_rep = ingest_proposals(race_svc, race_file)
        assert after_rep.created == 0
        assert after_rep.skipped_tombstoned == 1


def test_secret_rejection_and_boundary_isolation_and_dry_run(tmp_path: Path) -> None:
    vault, personal_repo, work_repo, denied_dir, unknown_dir = _setup_vault(tmp_path)
    svc = MemoryService(vault)

    synth_token = "sk-" + "proj" + "A1b2C3d4E5f6G7h8I9j0K1L2"
    batch_file = _write_batch(
        tmp_path / "mixed.json",
        "batch-mixed",
        [
            # 1. Valid personal proposal via cwd.
            {
                "content": "个人项目优先使用 sqlite WAL 模式",
                "kind": "preference",
                "cwd": str(personal_repo),
                "origins": [_user_origin("sess-p1")],
            },
            # 2. Valid work proposal via unambiguous project slug (no cwd).
            {
                "content": "beta-service 发布前核对配置文件",
                "kind": "rule",
                "project": "beta-service",
                "origins": [_user_origin("sess-w1")],
            },
            # 3. Cross-boundary scope escalation attempt -> boundary_denied.
            {
                "content": "试图跨边界写入工作区记忆",
                "kind": "rule",
                "cwd": str(personal_repo),
                "scope": "boundary:work",
                "origins": [_user_origin("sess-x1")],
            },
            # 4. Denied cwd -> boundary_denied.
            {
                "content": "禁止目录里的内容",
                "kind": "fact",
                "cwd": str(denied_dir),
                "origins": [_user_origin("sess-x2")],
            },
            # 5. Unknown cwd -> boundary_denied.
            {
                "content": "未配置目录里的内容",
                "kind": "fact",
                "cwd": str(unknown_dir),
                "origins": [_user_origin("sess-x3")],
            },
            # 6. Ambiguous project slug present in both boundaries -> boundary_denied.
            {
                "content": "同名项目应按 fail-closed 拒绝",
                "kind": "fact",
                "project": "shared-slug",
                "origins": [_user_origin("sess-x4")],
            },
            # 7. Secret token in content -> sensitive_content.
            {
                "content": f"测试凭据 {synth_token}",
                "kind": "fact",
                "cwd": str(personal_repo),
                "origins": [_user_origin("sess-s1")],
            },
            # 8. Private IPv4 address in content -> sensitive_content.
            {
                "content": "跳板机地址是 " + "10.23." + "45.67",
                "kind": "fact",
                "cwd": str(work_repo),
                "origins": [_user_origin("sess-s2")],
            },
        ],
    )

    # Dry-run MUST NOT create memory.db.
    dry = ingest_proposals(svc, batch_file, dry_run=True)
    assert dry.dry_run is True
    assert dry.total == 8
    assert dry.created == 2
    assert dry.skipped_boundary == 4
    assert dry.skipped_sensitive == 2
    assert not memory_db_path(vault).exists()

    # Apply via CLI `--json`.
    runner = CliRunner()
    res = runner.invoke(
        memory_group,
        ["ingest-proposals", str(batch_file), "--vault", str(vault), "--json"],
    )
    assert res.exit_code == 0, res.output
    data = json.loads(res.output)
    assert data["created"] == 2
    assert data["skipped_boundary"] == 4
    assert data["skipped_sensitive"] == 2

    personal_items = svc.list_memories(boundary="personal")
    work_items = svc.list_memories(boundary="work")
    assert len(personal_items) == 1
    assert personal_items[0].scope == "project:alpha-app"
    assert len(work_items) == 1
    assert work_items[0].scope == "project:beta-service"

    # Malformed file via CLI exits with code 1.
    bad_file = tmp_path / "bad.json"
    bad_file.write_text('{"batch_id": "x", "proposals": "not-a-list"}', encoding="utf-8")
    res_bad = runner.invoke(
        memory_group,
        ["ingest-proposals", str(bad_file), "--vault", str(vault)],
    )
    assert res_bad.exit_code == 1
