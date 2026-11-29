"""Tests for Phase 3B: SQLite+numpy vs LanceDB backend benchmark and real MCP RSS probe."""

from __future__ import annotations

import errno
import hashlib
import json
import os
import sqlite3
from typing import TYPE_CHECKING, Any

import numpy as np
import pytest
import yaml
from click.testing import CliRunner

from kg.eval.retrieval import Case
from kg.eval.vault_backend_eval import (
    PROXY_RSS_THRESHOLD_MB,
    BackendMetrics,
    SqliteNumpyVaultIndex,
    _build_verdict,
    compare_vault_backends,
    measure_mcp_rss,
)
from kg.interfaces.cli.main import cli
from kg.plane.store import Resource, connect, upsert_resources
from kg.retrieval import corpus
from kg.retrieval.index import Index
from kg.retrieval.search import POOL

if TYPE_CHECKING:
    from pathlib import Path


class _StubEmbedder:
    """Deterministic character-bigram embedder (64 dims) for offline tests."""

    name = "stub-embedder-64d"

    def _vec(self, text: str) -> np.ndarray:
        vec = np.zeros(64, dtype=np.float32)
        for a, b in zip(text, text[1:], strict=False):
            bucket = int(hashlib.md5((a + b).encode("utf-8")).hexdigest(), 16) % 64
            vec[bucket] += 1.0
        norm = float(np.linalg.norm(vec))
        return (vec / norm).astype(np.float32) if norm > 0 else vec

    def documents(self, texts: list[str]) -> np.ndarray:
        return np.stack([self._vec(t) for t in texts])

    def query(self, text: str) -> np.ndarray:
        return self._vec(text)


def _write_md(vault: Path, rel: str, meta: dict[str, Any], body: str) -> Path:
    path = vault / rel
    path.parent.mkdir(parents=True, exist_ok=True)
    header = yaml.safe_dump(meta, allow_unicode=True, sort_keys=False)
    path.write_text(f"---\n{header}---\n\n{body}\n", encoding="utf-8")
    return path


def _build_synthetic_vault(vault: Path, monkeypatch: pytest.MonkeyPatch) -> _StubEmbedder:
    monkeypatch.delenv("KG_INDEX_DIR", raising=False)
    _write_md(
        vault,
        "01-Principles/cache.md",
        {
            "id": "ke-cache",
            "title": "缓存击穿与互斥重建机制",
            "type": "principle",
            "domain": ["backend", "cache"],
            "tags": ["redis", "缓存击穿", "singleflight"],
            "status": "active",
            "confidence": 0.92,
            "scope": "personal",
            "updated": "2026-04-01",
        },
        "# 缓存击穿\n\n热点键过期瞬间大量并发请求打穿数据库，使用 singleflight 互斥重建缓存。",
    )
    _write_md(
        vault,
        "03-Debug/oom.md",
        {
            "id": "ke-oom",
            "title": "网关容器内存溢出排查记录",
            "type": "debug",
            "domain": ["ops", "gateway"],
            "tags": ["oom", "网关", "背压"],
            "status": "active",
            "confidence": 0.88,
            "scope": "team",
            "updated": "2026-04-02",
        },
        "# 现象\n\n网关大文件上传时请求体全量读入内存导致 OOMKill，修复方式是流式限流和背压控制。",
    )
    _write_md(
        vault,
        "04-Architecture/raft.md",
        {
            "id": "ke-raft",
            "title": "Raft 领导者选举与任期递增",
            "type": "architecture",
            "domain": ["distributed"],
            "tags": ["raft", "选主", "consensus"],
            "status": "active",
            "confidence": 0.95,
            "scope": "personal",
            "updated": "2026-04-03",
        },
        "# 选主流程\n\n跟随者选举超时后递增任期并转为候选人，获取集群多数派投票成为领导者。",
    )
    _write_md(
        vault,
        "03-Debug/cache-old.md",
        {
            "id": "ke-cache-superseded",
            "title": "缓存击穿与互斥重建机制（已废弃旧方案）",
            "type": "debug",
            "domain": ["backend", "cache"],
            "tags": ["redis", "缓存击穿"],
            "status": "superseded",
            "confidence": 0.4,
            "scope": "personal",
            "updated": "2025-01-01",
        },
        "# 旧方案\n\n缓存击穿与互斥重建机制，已被新条目取代。",
    )
    _write_md(
        vault,
        "03-Debug/oom-outdated.md",
        {
            "id": "ke-oom-outdated",
            "title": "网关容器内存溢出排查记录（过期草稿）",
            "type": "debug",
            "domain": ["ops", "gateway"],
            "tags": ["oom", "网关"],
            "status": "outdated",
            "confidence": 0.3,
            "scope": "team",
            "updated": "2025-02-01",
        },
        "# 过期记录\n\n网关大文件上传内存溢出排查草稿，已过时。",
    )
    embedder = _StubEmbedder()
    Index(vault).rebuild(embedder, backend="lancedb")
    return embedder


# ── SqliteNumpyVaultIndex unit tests ────────────────────────────────────


def test_sqlite_index_from_chunks_prefilters_before_topk(tmp_path: Path) -> None:
    """Excluded superseded/outdated rows must never crowd active entries out of Top-POOL."""
    dim = 16
    target_vec = np.zeros(dim, dtype=np.float32)
    target_vec[0] = 1.0
    active_vec = np.zeros(dim, dtype=np.float32)
    active_vec[0] = 0.85
    active_vec[1] = 0.52

    rows: list[dict[str, Any]] = []
    vectors: list[np.ndarray] = []

    # Plant more than POOL (60 > 50) superseded/outdated chunks with identical exact match.
    for i in range(POOL + 10):
        status = "superseded" if i % 2 == 0 else "outdated"
        rows.append(
            {
                "chunk_id": f"ke-dead-{i}#0",
                "entry_id": f"ke-dead-{i}",
                "path": f"03-Debug/dead-{i}.md",
                "title": "量子隧道缓存雪崩",
                "heading": "旧记录",
                "type": "debug",
                "domain": ["cache"],
                "status": status,
                "confidence": 0.9,
                "scope": "personal",
                "source_date": "2025-01-01",
                "board_dir": "03-Debug",
                "body": "量子隧道缓存雪崩 过期方案",
            }
        )
        vectors.append(target_vec.copy())

    # Active personal entry in 01-Principles
    rows.append(
        {
            "chunk_id": "ke-live-personal#0",
            "entry_id": "ke-live-personal",
            "path": "01-Principles/live-personal.md",
            "title": "量子隧道缓存雪崩防护",
            "heading": "现行方案",
            "type": "principle",
            "domain": ["cache"],
            "status": "active",
            "confidence": 0.9,
            "scope": "personal",
            "source_date": "2026-04-01",
            "board_dir": "01-Principles",
            "body": "量子隧道缓存雪崩 防护指南",
        }
    )
    vectors.append(active_vec.copy())

    # Active team entry in 03-Debug
    rows.append(
        {
            "chunk_id": "ke-live-team#0",
            "entry_id": "ke-live-team",
            "path": "03-Debug/live-team.md",
            "title": "量子隧道缓存雪崩团队排障",
            "heading": "团队 SOP",
            "type": "debug",
            "domain": ["ops"],
            "status": "active",
            "confidence": 0.6,
            "scope": "team",
            "source_date": "2026-04-02",
            "board_dir": "03-Debug",
            "body": "量子隧道缓存雪崩 团队排障步骤",
        }
    )
    vectors.append(active_vec.copy())

    db_path = tmp_path / "synthetic.sqlite"
    with SqliteNumpyVaultIndex.from_chunks(db_path, rows, np.stack(vectors)) as idx:
        assert idx.row_count == POOL + 12
        assert idx.vector_dim == dim

        # Verify WAL mode + FTS5 external-content table populated via triggers.
        conn = sqlite3.connect(str(db_path))
        try:
            journal = conn.execute("PRAGMA journal_mode").fetchone()[0]
            assert str(journal).lower() == "wal"
            fts_count = conn.execute("SELECT COUNT(*) FROM vault_chunk_fts").fetchone()[0]
            assert fts_count == POOL + 12
        finally:
            conn.close()

        # Default search excludes all 60 superseded/outdated entries before Top-K.
        hits = idx.search("量子隧道缓存雪崩", query_vector=target_vec, top_k=5)
        hit_ids = [h.entry_id for h in hits]
        assert set(hit_ids) == {"ke-live-personal", "ke-live-team"}
        assert all(not eid.startswith("ke-dead-") for eid in hit_ids)

        # Scope pre-filter
        team_hits = idx.search("量子隧道缓存雪崩", query_vector=target_vec, scope="team", top_k=5)
        assert [h.entry_id for h in team_hits] == ["ke-live-team"]

        # board_dir pre-filter (both kwarg and Retrieval v2 `dirs` filter dict)
        board_hits = idx.search(
            "量子隧道缓存雪崩", query_vector=target_vec, board_dir="01-Principles", top_k=5
        )
        assert [h.entry_id for h in board_hits] == ["ke-live-personal"]

        dirs_hits = idx.search(
            "量子隧道缓存雪崩",
            query_vector=target_vec,
            filters={"dirs": "03-Debug", "type": "debug"},
            top_k=5,
        )
        assert [h.entry_id for h in dirs_hits] == ["ke-live-team"]

        # min_confidence & domain pre-filter
        high_conf_hits = idx.search(
            "量子隧道缓存雪崩",
            query_vector=target_vec,
            filters={"min_confidence": 0.8, "domain": "cache"},
            top_k=5,
        )
        assert [h.entry_id for h in high_conf_hits] == ["ke-live-personal"]

        # include_inactive=True surfaces superseded/outdated entries again
        all_hits = idx.search(
            "量子隧道缓存雪崩", query_vector=target_vec, include_inactive=True, top_k=5
        )
        assert any(h.entry_id.startswith("ke-dead-") for h in all_hits)


# ── compare_vault_backends end-to-end tests ─────────────────────────────


def test_compare_vault_backends_matches_lancedb_and_excludes_inactive(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    vault = tmp_path / "vault"
    embedder = _build_synthetic_vault(vault, monkeypatch)

    cases = [
        Case("缓存击穿怎么用互斥锁重建？", ["ke-cache"]),
        Case("网关大文件上传内存溢出 OOM 怎么排查修复？", ["ke-oom"]),
        Case("Raft 跟随者选举超时后怎么选主？", ["ke-raft"]),
        Case("没有标注的题目应跳过", []),
    ]

    out_dir = tmp_path / "eval_out"
    report = compare_vault_backends(
        vault,
        cases=cases,
        out_dir=out_dir,
        embedder=embedder,
        top_k=10,
    )

    assert report.cases == 3
    assert report.chunk_count == 5
    assert report.vector_dim == 64
    assert report.model == embedder.name
    assert report.sqlite_path is not None and (out_dir / "vault_eval.sqlite").exists()

    # Both backends achieve 100% recall & hit@1 on the synthetic cases with 0 errors.
    for metrics in (report.lancedb, report.sqlite_numpy):
        assert metrics.errors == 0
        assert metrics.cases == 3
        assert metrics.hit1 == pytest.approx(1.0)
        assert metrics.recall5 == pytest.approx(1.0)
        assert metrics.recall10 == pytest.approx(1.0)
        assert metrics.mrr10 == pytest.approx(1.0)
        assert metrics.disk_bytes > 0
        assert metrics.cold_ms is not None and metrics.cold_ms >= 0.0
        assert metrics.p50_ms is not None and metrics.p50_ms >= 0.0
        assert metrics.p95_ms is not None and metrics.p95_ms >= 0.0
        assert metrics.e2e_p50_ms is not None and metrics.e2e_p50_ms >= 0.0
        assert metrics.e2e_p95_ms is not None and metrics.e2e_p95_ms >= 0.0

    assert report.sqlite_numpy.build_seconds is not None
    assert report.sqlite_numpy.build_seconds >= 0.0

    # Confirm both backends exclude superseded / outdated entries identically.
    with SqliteNumpyVaultIndex(out_dir / "vault_eval.sqlite", embedder=embedder) as sq:
        sq_cache_ids = [h.entry_id for h in sq.search("缓存击穿互斥重建", top_k=10)]
        assert "ke-cache" in sq_cache_ids
        assert "ke-cache-superseded" not in sq_cache_ids
        sq_oom_ids = [h.entry_id for h in sq.search("网关内存溢出排查", top_k=10)]
        assert "ke-oom" in sq_oom_ids
        assert "ke-oom-outdated" not in sq_oom_ids

    # Verdict fields and clean JSON serialization.
    assert report.verdict.recall5_delta == pytest.approx(0.0)
    assert report.verdict.disk_ratio is not None and report.verdict.disk_ratio > 0
    assert isinstance(report.verdict.migrate_recommended, bool)
    assert report.verdict.rationale

    serialized = json.dumps(report.to_dict(), ensure_ascii=False)
    parsed = json.loads(serialized)
    assert parsed["verdict"]["recall5_delta"] == 0.0
    assert parsed["lancedb"]["disk_bytes"] == report.lancedb.disk_bytes
    assert parsed["sqlite_numpy"]["disk_bytes"] == report.sqlite_numpy.disk_bytes


def test_build_verdict_decision_boundaries() -> None:
    base = dict(
        cases=10,
        hit1=0.8,
        recall5=0.9,
        recall10=0.95,
        mrr10=0.85,
        errors=0,
        seconds=0.1,
        cold_ms=2.0,
        p50_ms=1.0,
        p95_ms=2.0,
        e2e_p50_ms=10.0,
        e2e_p95_ms=12.0,
    )
    lance = BackendMetrics(backend="lancedb", disk_bytes=10_000_000, disk_mb=9.537, **base)

    # Matching recall + smaller disk + 0 errors -> migrate recommended
    sq_ok = BackendMetrics(backend="sqlite_numpy", disk_bytes=2_000_000, disk_mb=1.907, **base)
    v_ok = _build_verdict(lance, sq_ok)
    assert v_ok.migrate_recommended is True
    assert v_ok.disk_ratio == pytest.approx(0.2)
    assert "建议迁移" in v_ok.rationale

    # Recall drop > 0.01 -> not recommended
    sq_drop = BackendMetrics(
        backend="sqlite_numpy", disk_bytes=2_000_000, disk_mb=1.907, **{**base, "recall5": 0.85}
    )
    v_drop = _build_verdict(lance, sq_drop)
    assert v_drop.migrate_recommended is False
    assert "暂不建议迁移" in v_drop.rationale

    # Errors > 0 -> not recommended
    sq_err = BackendMetrics(
        backend="sqlite_numpy", disk_bytes=2_000_000, disk_mb=1.907, **{**base, "errors": 1}
    )
    v_err = _build_verdict(lance, sq_err)
    assert v_err.migrate_recommended is False
    assert "报错" in v_err.rationale

    # Larger disk -> not recommended
    sq_big = BackendMetrics(backend="sqlite_numpy", disk_bytes=12_000_000, disk_mb=11.444, **base)
    v_big = _build_verdict(lance, sq_big)
    assert v_big.migrate_recommended is False
    assert "磁盘" in v_big.rationale


# ── Real MCP stdio subprocess RSS probe test ────────────────────────────


def _pid_alive(pid: int) -> bool:
    try:
        os.kill(pid, 0)
    except OSError as exc:
        return exc.errno != errno.ESRCH
    return True


def test_measure_mcp_rss_real_stdio_subprocess(tmp_path: Path) -> None:
    vault = tmp_path / "vault"
    _write_md(
        vault,
        "07-Projects/proj-demo.md",
        {"id": "proj-demo", "title": "Demo", "status": "active"},
        "## Current State\n\n测试项目页。",
    )
    db = tmp_path / "state.db"
    conn = connect(db)
    with conn:
        upsert_resources(
            conn,
            [Resource("service:demo", "service", "demo", "services", {})],
            now=1_700_000_000,
        )
    conn.close()

    report = measure_mcp_rss(
        vault,
        db,
        memory_db=tmp_path / "memory.db",
        timeout=45.0,
    )

    assert report.profile == "readonly"
    assert report.pid > 0
    assert report.handshake_ms > 0
    assert list(report.stages.keys()) == [
        "after_initialize",
        "after_plane_health",
        "after_memory_recall",
    ]
    for stage in report.stages.values():
        assert stage.rss_mb > 0.0
        assert stage.latency_ms >= 0.0
        assert stage.ok is True

    expected_peak = max(s.rss_mb for s in report.stages.values())
    assert report.peak_rss_mb == pytest.approx(expected_peak)
    assert report.proxy_threshold_mb == PROXY_RSS_THRESHOLD_MB
    assert report.proxy_recommended == (report.peak_rss_mb >= PROXY_RSS_THRESHOLD_MB)
    assert report.rationale

    # Verify child process exited cleanly (no lingering/zombie process).
    assert not _pid_alive(report.pid)

    # Verify JSON serializability.
    payload = json.loads(json.dumps(report.to_dict(), ensure_ascii=False))
    assert payload["stages"]["after_initialize"]["rss_mb"] > 0
    assert payload["stages"]["after_plane_health"]["rss_mb"] > 0
    assert payload["stages"]["after_memory_recall"]["rss_mb"] > 0


def test_measure_mcp_rss_with_optional_search_stage(tmp_path: Path) -> None:
    """When query is passed without an index, stage 4 still completes cleanly without hanging."""
    vault = tmp_path / "vault"
    vault.mkdir()
    db = tmp_path / "state.db"
    report = measure_mcp_rss(
        vault,
        db,
        query="测试查询",
        memory_db=tmp_path / "memory.db",
        env_extra={"KG_INDEX_DIR": str(tmp_path / "empty_index")},
        timeout=45.0,
    )
    assert "after_search_knowledge" in report.stages
    stage = report.stages["after_search_knowledge"]
    assert stage.rss_mb > 0.0
    assert stage.latency_ms >= 0.0
    assert not _pid_alive(report.pid)


# ── Click CLI entrypoint tests ──────────────────────────────────────────


def test_cli_eval_backends_and_mcp_rss_help() -> None:
    runner = CliRunner()

    res_backends = runner.invoke(cli, ["eval", "backends", "--help"])
    assert res_backends.exit_code == 0, res_backends.output
    assert "--dataset" in res_backends.output
    assert "--out" in res_backends.output
    assert "--json" in res_backends.output

    res_rss = runner.invoke(cli, ["eval", "mcp-rss", "--help"])
    assert res_rss.exit_code == 0, res_rss.output
    assert "--query" in res_rss.output
    assert "--out" in res_rss.output
    assert "--json" in res_rss.output


def test_sqlite_index_from_corpus_chunks_and_single_leg_modes(tmp_path: Path) -> None:
    entry_a = corpus.Entry(
        entry_id="ke-alpha",
        path="01-Principles/alpha.md",
        title="流控令牌桶算法",
        type="principle",
        domain=["backend"],
        tags=["限流"],
        body="令牌桶以固定速率补充令牌，允许短时突发流量通过。",
        sha="sha-a",
        status="active",
        confidence=0.9,
        scope="personal",
        source_date="2026-04-01",
        board_dir="01-Principles",
    )
    entry_b = corpus.Entry(
        entry_id="ke-beta",
        path="03-Debug/beta.md",
        title="磁盘空间耗尽排障",
        type="debug",
        domain=["ops"],
        tags=["磁盘"],
        body="日志文件未轮转导致根分区写满，排查时使用 lsof 检查已删除句柄。",
        sha="sha-b",
        status="active",
        confidence=0.85,
        scope="personal",
        source_date="2026-04-02",
        board_dir="03-Debug",
    )
    chunks = [*corpus.chunks(entry_a, "entry"), *corpus.chunks(entry_b, "entry")]
    embedder = _StubEmbedder()
    vectors = embedder.documents([c.text for c in chunks])

    db_path = tmp_path / "chunks.sqlite"
    with SqliteNumpyVaultIndex.from_chunks(
        db_path, chunks, vectors, embedder=embedder
    ) as idx:
        bm25_hits = idx.search("令牌桶 突发流量", mode="bm25", top_k=5)
        assert bm25_hits[0].entry_id == "ke-alpha"
        assert set(bm25_hits[0].ranks) == {"bm25"}

        vec_hits = idx.search("磁盘写满 lsof 日志轮转", mode="vector", top_k=5)
        assert vec_hits[0].entry_id == "ke-beta"
        assert set(vec_hits[0].ranks) == {"vector"}
        assert vec_hits[0].similarity is not None


def test_cli_eval_backends_json_and_out(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    vault = tmp_path / "vault"
    embedder = _build_synthetic_vault(vault, monkeypatch)
    dataset = tmp_path / "retrieval.jsonl"
    case_line = json.dumps(
        {"q": "缓存击穿怎么用互斥锁重建？", "expected": ["ke-cache"]},
        ensure_ascii=False,
    )
    dataset.write_text(case_line + "\n", encoding="utf-8")
    out_file = tmp_path / "backend-report.json"

    class _Cfg:
        vault_path = vault

    monkeypatch.setattr("kg.interfaces.cli.commands.eval.load_config", lambda: _Cfg())
    real_compare = compare_vault_backends
    monkeypatch.setattr(
        "kg.interfaces.cli.commands.eval.compare_vault_backends",
        lambda v, *, cases: real_compare(v, cases=cases, embedder=embedder),
    )

    runner = CliRunner()
    result = runner.invoke(
        cli,
        ["eval", "backends", "--dataset", str(dataset), "--out", str(out_file), "--json"],
    )
    assert result.exit_code == 0, result.output
    parsed = json.loads(result.output)
    assert parsed["cases"] == 1
    assert parsed["lancedb"]["recall5"] == pytest.approx(1.0)
    assert parsed["sqlite_numpy"]["recall5"] == pytest.approx(1.0)
    assert out_file.exists()
    assert json.loads(out_file.read_text(encoding="utf-8")) == parsed


def test_cli_eval_mcp_rss_json_and_out(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    vault = tmp_path / "vault"
    vault.mkdir()
    out_file = tmp_path / "mcp-rss-report.json"

    class _Cfg:
        vault_path = vault

    monkeypatch.setattr("kg.interfaces.cli.commands.eval.load_config", lambda: _Cfg())

    runner = CliRunner()
    result = runner.invoke(cli, ["eval", "mcp-rss", "--out", str(out_file), "--json"])
    assert result.exit_code == 0, result.output
    parsed = json.loads(result.output)
    assert parsed["profile"] == "readonly"
    assert parsed["peak_rss_mb"] > 0
    assert set(parsed["stages"]) == {
        "after_initialize",
        "after_plane_health",
        "after_memory_recall",
    }
    assert out_file.exists()
    assert json.loads(out_file.read_text(encoding="utf-8")) == parsed
