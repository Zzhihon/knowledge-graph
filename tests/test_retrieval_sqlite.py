"""Tests for the production SQLite WAL + FTS5 + float32 vault retrieval backend and migration."""

from __future__ import annotations

import builtins
import json
import sys
from typing import TYPE_CHECKING

from click.testing import CliRunner

from kg.interfaces.cli.commands.index import index_group
from kg.plane.store import Resource, connect, db_path, upsert_resources
from kg.retrieval.index import Index
from kg.retrieval.search import Searcher
from tests.test_retrieval_index import FakeEmbedder, _entry

if TYPE_CHECKING:
    from pathlib import Path

    import pytest


def _make_vault(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> Path:
    monkeypatch.delenv("KG_INDEX_DIR", raising=False)
    monkeypatch.delenv("KG_INDEX_BACKEND", raising=False)
    _entry(
        tmp_path,
        "01-Principles/cache.md",
        "ke-cache",
        "缓存击穿与互斥重建",
        "# 缓存击穿\n\n热点键过期瞬间并发请求击穿数据库，使用 singleflight 互斥锁重建缓存。",
        tags=["redis", "缓存击穿"],
    )
    _entry(
        tmp_path,
        "03-Debug/oom.md",
        "ke-oom",
        "网关内存溢出排查",
        "# 现象\n\n大文件上传导致网关 OOMKill，修复方式是给请求体加上限和背压限流。",
        tags=["oom", "背压"],
    )
    _entry(
        tmp_path,
        "04-Architecture/raft.md",
        "ke-raft",
        "Raft 选主与任期",
        "# 选主\n\n跟随者选举超时后转为候选人，获取多数派投票成为领导者。",
        tags=["raft"],
    )
    return tmp_path


def test_default_backend_is_sqlite_and_never_imports_lancedb(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    vault = _make_vault(tmp_path, monkeypatch)
    index = Index(vault)
    report = index.rebuild(FakeEmbedder())
    assert report.entries == 3
    assert index.sqlite_path.exists()
    assert not (index.root / "lancedb").exists()
    assert index.manifest()["backend"] == "sqlite"
    assert index.status()["backend"] == "sqlite"

    # Block any import of `lancedb` and prove Searcher works 100% natively on SQLite.
    real_import = builtins.__import__

    def _forbid_lancedb(name: str, *args, **kwargs):
        if name == "lancedb" or name.startswith("lancedb."):
            raise AssertionError("SQLite retrieval path must never import lancedb")
        return real_import(name, *args, **kwargs)

    monkeypatch.delitem(sys.modules, "lancedb", raising=False)
    monkeypatch.setattr(builtins, "__import__", _forbid_lancedb)

    searcher = Searcher(vault, mode="hybrid", embedder=FakeEmbedder())
    assert searcher.backend == "sqlite"
    res = searcher.search("缓存击穿 singleflight", top_k=3)
    assert res.hits[0].entry_id == "ke-cache"
    assert set(res.hits[0].ranks) == {"bm25", "vector"}


def test_migrate_to_sqlite_preserves_chunks_artifacts_and_recall_without_reembedding(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    vault = _make_vault(tmp_path, monkeypatch)
    page = tmp_path / "plan.html"
    page.write_text(
        "<html><head><title>迁移计划</title></head>"
        "<body><p>对象存储双写与切流回滚方案。</p></body></html>",
        encoding="utf-8",
    )
    conn = connect(db_path(vault))
    upsert_resources(
        conn,
        [
            Resource(
                "artifact:local:plan",
                "artifact",
                "迁移计划",
                "artifacts",
                {
                    "title": "迁移计划",
                    "local_file": str(page),
                    "url": "https://share.example.test/plan",
                    "project": "demo",
                },
            )
        ],
    )
    conn.close()

    # Build legacy LanceDB index first.
    index = Index(vault)
    index.rebuild(FakeEmbedder(), backend="lancedb")
    assert (index.root / "lancedb").exists()
    assert not index.sqlite_path.exists()
    assert index.manifest()["backend"] == "lancedb"

    before_entry = Searcher(vault, mode="hybrid", embedder=FakeEmbedder()).search(
        "网关 OOMKill 背压", top_k=3
    )
    before_art = Searcher(
        vault, mode="hybrid", embedder=FakeEmbedder(), kinds=("artifact",)
    ).search("双写 回滚", top_k=3)
    assert before_entry.hits[0].entry_id == "ke-oom"
    assert before_art.hits[0].entry_id == "artifact:local:plan"

    # Zero-reembed migration to SQLite (no Embedder invoked!).
    mig = index.migrate_to_sqlite(prune_lancedb=False)
    assert mig.backend_from == "lancedb"
    assert mig.backend_to == "sqlite"
    assert mig.chunks == 3
    assert mig.artifacts == 1
    assert mig.vector_dim == 64
    assert mig.sqlite_bytes > 0
    assert mig.pruned_lancedb is False
    assert (index.root / "lancedb").exists()
    assert index.sqlite_path.exists()
    assert index.manifest()["backend"] == "sqlite"
    assert index.status()["backend"] == "sqlite"

    # Post-migration Searcher uses SQLite and matches recall parity on entries + artifacts.
    after_searcher = Searcher(vault, mode="hybrid", embedder=FakeEmbedder())
    assert after_searcher.backend == "sqlite"
    after_entry = after_searcher.search("网关 OOMKill 背压", top_k=3)
    after_art = Searcher(
        vault, mode="hybrid", embedder=FakeEmbedder(), kinds=("artifact",)
    ).search("双写 回滚", top_k=3)
    assert after_entry.hits[0].entry_id == "ke-oom"
    assert after_art.hits[0].entry_id == "artifact:local:plan"

    # Idempotent second call with prune_lancedb=True cleans up lancedb/.
    mig2 = index.migrate_to_sqlite(prune_lancedb=True)
    assert mig2.backend_from == "sqlite"
    assert mig2.pruned_lancedb is True
    assert not (index.root / "lancedb").exists()


def test_cli_migrate_sqlite_json(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    vault = _make_vault(tmp_path, monkeypatch)
    Index(vault).rebuild(FakeEmbedder(), backend="lancedb")

    from types import SimpleNamespace

    monkeypatch.setattr(
        "kg.infrastructure.config.loader.load_config",
        lambda: SimpleNamespace(vault_path=vault),
    )
    runner = CliRunner()
    res = runner.invoke(index_group, ["migrate-sqlite", "--json"])
    assert res.exit_code == 0, res.output
    payload = json.loads(res.output)
    assert payload["ok"] is True
    assert payload["backend_from"] == "lancedb"
    assert payload["backend_to"] == "sqlite"
    assert payload["chunks"] == 3
