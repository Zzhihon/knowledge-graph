"""Tests for the single-engine SQLite WAL + FTS5 + float32 + entry_links vault backend."""

from __future__ import annotations

import builtins
import sys
from typing import TYPE_CHECKING

import pytest

from kg.plane.store import Resource, connect, db_path, upsert_resources
from kg.retrieval import sqlite_store
from kg.retrieval.errors import RetrievalError
from kg.retrieval.index import Index
from kg.retrieval.search import Searcher
from tests.test_retrieval_index import FakeEmbedder, _entry

if TYPE_CHECKING:
    from pathlib import Path


def _make_vault(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> Path:
    monkeypatch.delenv("KG_INDEX_DIR", raising=False)
    monkeypatch.delenv("KG_INDEX_BACKEND", raising=False)
    _entry(
        tmp_path,
        "01-Principles/cache.md",
        "ke-cache",
        "缓存击穿与互斥重建",
        "# 缓存击穿\n\n热点键过期瞬间并发请求击穿数据库，使用 singleflight 互斥锁重建缓存。\n"
        "参考 [[ke-oom]]。",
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


def test_default_backend_is_sqlite_and_never_imports_legacy_backends(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    vault = _make_vault(tmp_path, monkeypatch)

    real_import = builtins.__import__
    forbidden = ("lancedb", "bm25s", "weaviate", "surrealdb")

    def _forbid_legacy(name: str, *args, **kwargs):
        if any(name == pkg or name.startswith(f"{pkg}.") for pkg in forbidden):
            raise AssertionError(f"SQLite retrieval path must never import {name}")
        return real_import(name, *args, **kwargs)

    for pkg in forbidden:
        monkeypatch.delitem(sys.modules, pkg, raising=False)
    monkeypatch.setattr(builtins, "__import__", _forbid_legacy)

    index = Index(vault)
    report = index.rebuild(FakeEmbedder())
    assert report.entries == 3
    assert report.links >= 1
    assert index.sqlite_path.exists()
    assert not (index.root / "lancedb").exists()
    assert index.manifest()["backend"] == "sqlite"
    assert index.status()["backend"] == "sqlite"

    searcher = Searcher(vault, mode="hybrid", embedder=FakeEmbedder())
    assert searcher.backend == "sqlite"
    res = searcher.search("缓存击穿 singleflight", top_k=3)
    assert res.hits[0].entry_id == "ke-cache"
    assert set(res.hits[0].ranks) == {"bm25", "vector"}

    links = sqlite_store.list_entry_links(index.sqlite_path, src="ke-cache")
    assert {"src": "ke-cache", "dst": "ke-oom", "kind": "wikilink"} in links


def test_sqlite_indexes_artifacts_and_rejects_unknown_backend(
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

    with pytest.raises(RetrievalError):
        Index(vault, backend="lancedb")

    index = Index(vault)
    report = index.rebuild(FakeEmbedder())
    assert report.artifacts == 1
    art_res = Searcher(
        vault, mode="hybrid", embedder=FakeEmbedder(), kinds=("artifact",)
    ).search("双写 回滚", top_k=3)
    assert art_res.hits[0].entry_id == "artifact:local:plan"
