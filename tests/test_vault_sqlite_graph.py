"""Tests for `kg.core.vectors`, `kg.vault.store`, SQLite `entry_links` graph, and routes."""

from __future__ import annotations

import subprocess
from types import SimpleNamespace
from typing import TYPE_CHECKING
from unittest.mock import patch

import numpy as np
import pytest
from fastapi.testclient import TestClient

from agents.api import app
from kg.core.vectors import (
    cosine_similarity,
    decode_array,
    decode_vector,
    encode_array,
    encode_vector,
    normalize_matrix,
)
from kg.retrieval import sqlite_store
from kg.retrieval.index import Index
from kg.retrieval.sqlite_store import VaultGraph
from kg.vault.store import (
    extract_entry_links,
    extract_wikilinks,
    find_entry,
    find_entry_file,
    git_entry_history,
    git_entry_stats,
    load_entries,
)
from tests.test_retrieval_index import FakeEmbedder

if TYPE_CHECKING:
    from pathlib import Path

ORIGIN = "http://127.0.0.1:8765"


def _write(path: Path, text: str) -> Path:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text, encoding="utf-8")
    return path


# ── kg.core.vectors ──────────────────────────────────────────────────────────────────────────


def test_vectors_round_trip_and_cosine_similarity() -> None:
    vec = np.array([3.0, 4.0, 0.0], dtype=np.float32)
    blob, dim = encode_vector(vec)
    assert dim == 3
    decoded = decode_vector(blob, dim)
    assert decoded is not None and np.allclose(decoded, vec)
    assert decode_vector(blob, dim=99) is None
    assert decode_vector(None, 3) is None

    # 2D single-row input also accepted
    blob2, dim2 = encode_vector(vec.reshape(1, 3))
    assert (blob2, dim2) == (blob, dim)

    assert cosine_similarity(np.array([1.0, 0.0]), np.array([1.0, 0.0])) == pytest.approx(1.0)
    assert cosine_similarity(np.array([1.0, 0.0]), np.array([0.0, 1.0])) == pytest.approx(0.0)
    assert cosine_similarity(np.zeros(3), np.ones(3)) == 0.0

    mat = normalize_matrix([np.array([3.0, 4.0]), np.array([0.0, 5.0])], dim=2)
    assert mat.shape == (2, 2)
    assert np.allclose(np.linalg.norm(mat, axis=1), [1.0, 1.0])

    arr = np.arange(6, dtype=np.float32).reshape(2, 3)
    assert np.array_equal(decode_array(encode_array(arr)), arr)


# ── kg.vault.store ───────────────────────────────────────────────────────────────────────────


def test_vault_store_extracts_links_ignoring_code_fences() -> None:
    content = (
        "正文引用 [[ke-target|别名]] 和 [[03-Debug/ke-other#节]]。\n"
        "```markdown\n"
        "代码块里的 [[ke-ignored]] 不应提取。\n"
        "```\n"
        "还有自引用 [[ke-self]]。\n"
    )
    assert extract_wikilinks(content) == ["ke-target", "ke-other", "ke-self"]

    links = extract_entry_links(
        "ke-self",
        {
            "related": ["[[ke-rel-1]]", "ke-rel-2"],
            "supersedes": "ke-old",
            "prerequisites": ["ke-pre"],
        },
        content,
    )
    assert ("ke-self", "ke-target", "wikilink") in links
    assert ("ke-self", "ke-other", "wikilink") in links
    assert ("ke-self", "ke-rel-1", "related") in links
    assert ("ke-self", "ke-rel-2", "related") in links
    assert ("ke-self", "ke-old", "supersedes") in links
    assert ("ke-self", "ke-pre", "prerequisite") in links
    assert all(dst != "ke-self" for _, dst, _ in links)
    assert all(dst != "ke-ignored" for _, dst, _ in links)


def test_vault_store_recursive_lookup_finds_nested_entries(tmp_path: Path) -> None:
    nested = _write(
        tmp_path / "07-Projects" / "archive" / "nested-note.md",
        "---\nid: proj-nested-2026\ntitle: 嵌套项目归档\ntype: project\n---\n\n内容\n",
    )
    assert find_entry_file(tmp_path, "proj-nested-2026") == nested
    found = find_entry(tmp_path, "proj-nested-2026")
    assert found is not None
    assert found["relative_path"] == "07-Projects/archive/nested-note.md"
    assert len(load_entries(tmp_path)) == 1


def test_git_entry_history_and_stats_read_real_git_log(tmp_path: Path) -> None:
    subprocess.run(["git", "init", str(tmp_path)], check=True, capture_output=True)
    subprocess.run(
        ["git", "-C", str(tmp_path), "config", "user.email", "test@example.com"],
        check=True,
        capture_output=True,
    )
    subprocess.run(
        ["git", "-C", str(tmp_path), "config", "user.name", "Tester"],
        check=True,
        capture_output=True,
    )

    note = _write(
        tmp_path / "01-Principles" / "ke-git-demo.md",
        "---\nid: ke-git-demo\ntitle: Git 演化测试\n---\n\n第一版内容\n",
    )
    subprocess.run(["git", "-C", str(tmp_path), "add", "."], check=True, capture_output=True)
    subprocess.run(
        ["git", "-C", str(tmp_path), "commit", "-m", "add entry"],
        check=True,
        capture_output=True,
    )

    note.write_text(
        "---\nid: ke-git-demo\ntitle: Git 演化测试\n---\n\n第一版内容\n第二版新增\n",
        encoding="utf-8",
    )
    subprocess.run(["git", "-C", str(tmp_path), "add", "."], check=True, capture_output=True)
    subprocess.run(
        ["git", "-C", str(tmp_path), "commit", "-m", "update entry"],
        check=True,
        capture_output=True,
    )

    history = git_entry_history(tmp_path, "ke-git-demo", limit=5)
    assert len(history) == 2
    assert history[0]["change_type"] == "modified"
    assert history[1]["change_type"] == "created"
    assert history[0]["stats"]["additions"] >= 1

    stats = git_entry_stats(tmp_path, "ke-git-demo")
    assert stats["total_changes"] == 2
    assert stats["total_additions"] >= 1
    assert stats["last_modified"] is not None


# ── SQLite vault.db entry_links & API routes ─────────────────────────────────────────────────


def test_entry_links_populated_on_rebuild_and_incremental_update(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.delenv("KG_INDEX_DIR", raising=False)
    _write(
        tmp_path / "01-Principles" / "ke-a.md",
        "---\nid: ke-a\ntitle: 原理 A\ntype: principle\ndomain: [golang]\n"
        "related: ['[[ke-b]]']\n---\n\n连接 [[ke-c]]\n",
    )
    _write(
        tmp_path / "02-Patterns" / "ke-b.md",
        "---\nid: ke-b\ntitle: 模式 B\ntype: pattern\ndomain: [databases]\n"
        "supersedes: ke-a\n---\n\n细节\n",
    )
    c_path = _write(
        tmp_path / "03-Debug" / "ke-c.md",
        "---\nid: ke-c\ntitle: 排障 C\ntype: debug\ndomain: [networking]\n---\n\n根因\n",
    )

    idx = Index(tmp_path)
    emb = FakeEmbedder()
    rep = idx.rebuild(emb)
    assert rep.entries == 3
    assert rep.links == 3

    with VaultGraph(idx.sqlite_path, tmp_path) as graph:
        out_a = graph.get_relations("ke-a", direction="out")
        assert {(r["target_id"], r["rel_type"]) for r in out_a} == {
            ("ke-b", "related"),
            ("ke-c", "wikilink"),
        }
        in_a = graph.get_relations("ke-a", direction="in")
        assert in_a == [{"target_id": "ke-b", "rel_type": "supersedes", "direction": "in"}]
        nb = graph.neighborhood("ke-a", depth=2)
        assert {n["id"] for n in nb["nodes"]} == {"ke-b", "ke-c"}

    # Incremental update removes old links when a file is deleted and adds new links on edit.
    c_path.unlink()
    _write(
        tmp_path / "01-Principles" / "ke-a.md",
        "---\nid: ke-a\ntitle: 原理 A\ntype: principle\ndomain: [golang]\n"
        "related: ['[[ke-b]]']\n---\n\n不再引用 C\n",
    )
    rep2 = idx.update(emb)
    assert rep2.deleted == 1
    assert rep2.modified == 1
    links_after = sqlite_store.list_entry_links(idx.sqlite_path, src="ke-a")
    assert links_after == [{"src": "ke-a", "dst": "ke-b", "kind": "related"}]

    # Vector similarity helpers run directly on vault.db without Weaviate.
    sim_hits = sqlite_store.search_similar_entries(idx.sqlite_path, "ke-a", top_k=3)
    assert len(sim_hits) == 1 and sim_hits[0]["entry_id"] == "ke-b"
    cross = sqlite_store.search_cross_domain_entries(idx.sqlite_path, min_similarity=-1.0)
    assert len(cross) == 1 and {cross[0][0], cross[0][1]} == {"ke-a", "ke-b"}


def test_graph_network_and_backlinks_routes_use_sqlite_vault_db(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.delenv("KG_INDEX_DIR", raising=False)
    _write(
        tmp_path / "01-Principles" / "ke-x.md",
        "---\nid: ke-x\ntitle: 条目 X\ntype: principle\ndomain: [golang]\n---\n\n参见 [[ke-y]]\n",
    )
    _write(
        tmp_path / "02-Patterns" / "ke-y.md",
        "---\nid: ke-y\ntitle: 条目 Y\ntype: pattern\ndomain: [databases]\n---\n\n正文\n",
    )
    Index(tmp_path).rebuild(FakeEmbedder())

    client = TestClient(app, base_url=ORIGIN)
    cfg = SimpleNamespace(vault_path=tmp_path)
    with patch("agents.config.load_config", return_value=cfg):
        net_resp = client.get("/api/graph/network")
        bl_resp = client.get("/api/graph/backlinks/ke-y")

    assert net_resp.status_code == 200
    net = net_resp.json()
    assert net["meta"]["node_count"] == 2
    assert net["meta"]["edge_count"] == 1
    assert net["edges"] == [{"source": "ke-x", "target": "ke-y", "type": "wikilink"}]

    assert bl_resp.status_code == 200
    assert bl_resp.json()[0]["source_id"] == "ke-x"
