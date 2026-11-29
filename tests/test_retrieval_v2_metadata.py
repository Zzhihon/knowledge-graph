"""Retrieval v2 metadata schema, pre-filtering before Top-K, trust fields, and v1 compatibility."""

from __future__ import annotations

import json
from typing import TYPE_CHECKING, Any

import lancedb
import pytest
import yaml
from lancedb.index import FTS

from kg.retrieval import corpus
from kg.retrieval.errors import RetrievalError
from kg.retrieval.index import SCHEMA_VERSION, Index
from kg.retrieval.search import POOL, Searcher
from kg.retrieval.text import tokenize
from tests.test_retrieval_index import FakeEmbedder

if TYPE_CHECKING:
    from pathlib import Path


def _write_md(vault: Path, rel: str, meta: dict[str, Any], body: str) -> Path:
    path = vault / rel
    path.parent.mkdir(parents=True, exist_ok=True)
    header = yaml.safe_dump(meta, allow_unicode=True, sort_keys=False)
    path.write_text(f"---\n{header}---\n\n{body}\n", encoding="utf-8")
    return path


# ── corpus metadata parsing ──────────────────────────────────────────────────────────────────


def test_corpus_load_parses_trust_scope_temporal_and_dirty_values(tmp_path: Path) -> None:
    _write_md(
        tmp_path,
        "03-Debug/clean.md",
        {
            "id": "ke-clean",
            "title": "干净条目",
            "type": "debug",
            "domain": ["Network"],
            "status": "  Draft ",
            "confidence": "0.85",
            "scope": " Team ",
            "supersedes": ["ke-old-1", " ke-old-2 "],
            "source": {"kind": "session", "date": "2026-03-10T14:22:00Z"},
            "updated": "2026-04-01",
            "created": "2026-01-01",
        },
        "正文内容。",
    )
    entry = corpus.load(tmp_path, "03-Debug/clean.md")
    assert entry is not None
    assert entry.status == "draft"
    assert entry.confidence == pytest.approx(0.85)
    assert entry.scope == "team"
    assert entry.supersedes == "ke-old-1,ke-old-2"
    assert entry.source_date == "2026-03-10"
    assert entry.board_dir == "03-Debug"

    chunks = corpus.chunks(entry, granularity="entry")
    assert len(chunks) == 1
    meta = chunks[0].meta
    assert meta["status"] == "draft"
    assert meta["confidence"] == pytest.approx(0.85)
    assert meta["scope"] == "team"
    assert meta["supersedes"] == "ke-old-1,ke-old-2"
    assert meta["source_date"] == "2026-03-10"
    assert meta["board_dir"] == "03-Debug"


@pytest.mark.parametrize(
    ("raw_conf", "expected"),
    [
        (None, None),
        (0, 0.0),
        (1, 1.0),
        (0.75, 0.75),
        ("0.9", 0.9),
        (" 0.0 ", 0.0),
        ("1.0", 1.0),
        (True, None),
        (False, None),
        (-0.1, None),
        (1.01, None),
        ("1.5", None),
        ("-0.5", None),
        ("high", None),
        ("nan", None),
        ("inf", None),
        ("", None),
        ([0.9], None),
    ],
)
def test_corpus_confidence_parsing_edges(
    tmp_path: Path, raw_conf: Any, expected: float | None
) -> None:
    meta: dict[str, Any] = {"id": "ke-conf", "title": "置信度测试"}
    if raw_conf is not None:
        meta["confidence"] = raw_conf
    _write_md(tmp_path, "01-Principles/conf.md", meta, "body")
    entry = corpus.load(tmp_path, "01-Principles/conf.md")
    assert entry is not None
    if expected is None:
        assert entry.confidence is None
    else:
        assert entry.confidence == pytest.approx(expected)


def test_corpus_dirty_status_and_source_date_fallbacks(tmp_path: Path) -> None:
    # Unquoted YAML date becomes datetime.date; dirty status integer 429 becomes "invalid".
    path = tmp_path / "03-Debug" / "dirty.md"
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(
        "---\n"
        "id: ke-dirty\n"
        "title: 脏数据条目\n"
        "status: 429\n"
        "confidence: true\n"
        "scope: 123\n"
        "supersedes: 999\n"
        "source: plain-string-not-dict\n"
        "updated: 2026-02-14\n"
        "created: 2025-12-01\n"
        "---\n\n正文\n",
        encoding="utf-8",
    )
    entry = corpus.load(tmp_path, "03-Debug/dirty.md")
    assert entry is not None
    assert entry.status == "invalid"
    assert entry.confidence is None
    assert entry.scope == "personal"
    assert entry.supersedes == ""
    assert entry.source_date == "2026-02-14"

    # Fallback to created when updated is absent, and string supersedes.
    path2 = tmp_path / "10-Experience" / "created-only.md"
    path2.parent.mkdir(parents=True, exist_ok=True)
    path2.write_text(
        "---\n"
        "id: xp-created\n"
        "title: 仅有创建日期\n"
        "supersedes: ' ke-prev '\n"
        "created: 2025-11-05\n"
        "---\n\n正文\n",
        encoding="utf-8",
    )
    entry2 = corpus.load(tmp_path, "10-Experience/created-only.md")
    assert entry2 is not None
    assert entry2.status == ""
    assert entry2.supersedes == "ke-prev"
    assert entry2.source_date == "2025-11-05"
    assert entry2.board_dir == "10-Experience"


# ── schema v2 & v1 upgrade guard ─────────────────────────────────────────────────────────────


def test_index_rebuild_writes_v2_schema_and_update_refuses_v1_manifest(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.delenv("KG_INDEX_DIR", raising=False)
    _write_md(
        tmp_path,
        "03-Debug/a.md",
        {
            "id": "ke-a",
            "title": "A",
            "type": "debug",
            "domain": ["ops"],
            "status": "draft",
            "confidence": "0.9",
            "scope": "personal",
            "supersedes": "ke-old",
            "updated": "2026-04-10",
        },
        "内容 A",
    )
    _write_md(
        tmp_path,
        "01-Principles/b.md",
        {"id": "ke-b", "title": "B", "type": "principle", "domain": ["ops"]},
        "内容 B",
    )

    idx = Index(tmp_path)
    idx.rebuild(FakeEmbedder())
    manifest = idx.manifest()
    assert manifest is not None
    assert manifest["schema"] == SCHEMA_VERSION == 2

    table = idx.table()
    assert {"status", "confidence", "scope", "supersedes", "source_date", "board_dir"} <= set(
        table.schema.names
    )
    rows_by_id = {r["entry_id"]: r for r in table.to_arrow().to_pylist()}
    assert rows_by_id["ke-a"]["status"] == "draft"
    assert rows_by_id["ke-a"]["confidence"] == pytest.approx(0.9)
    assert rows_by_id["ke-a"]["scope"] == "personal"
    assert rows_by_id["ke-a"]["supersedes"] == "ke-old"
    assert rows_by_id["ke-a"]["source_date"] == "2026-04-10"
    assert rows_by_id["ke-a"]["board_dir"] == "03-Debug"
    assert rows_by_id["ke-b"]["status"] == ""
    assert rows_by_id["ke-b"]["confidence"] == -1.0
    assert rows_by_id["ke-b"]["board_dir"] == "01-Principles"

    # Simulate a stale v1 manifest: update() must refuse with helpful rebuild hint.
    manifest["schema"] = 1
    idx.manifest_path.write_text(json.dumps(manifest), encoding="utf-8")
    with pytest.raises(RetrievalError) as err:
        idx.update(FakeEmbedder())
    assert "v1" in err.value.message and f"v{SCHEMA_VERSION}" in err.value.message
    assert err.value.hint == "运行 kg index rebuild"


def test_searcher_gracefully_reads_legacy_v1_table(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.delenv("KG_INDEX_DIR", raising=False)
    p1 = _write_md(
        tmp_path, "03-Debug/v1-debug.md", {"id": "ke-v1d", "title": "排障"}, "熔断降级"
    )
    p2 = _write_md(
        tmp_path, "01-Principles/v1-pr.md", {"id": "ke-v1p", "title": "原理"}, "熔断降级"
    )
    emb = FakeEmbedder()
    idx = Index(tmp_path)
    idx.root.mkdir(parents=True, exist_ok=True)
    db = lancedb.connect(str(idx.root / "lancedb"))
    vecs = emb.documents(["排障\n\n熔断降级", "原理\n\n熔断降级"])
    v1_rows = [
        {
            "chunk_id": "ke-v1d#0",
            "entry_id": "ke-v1d",
            "path": "03-Debug/v1-debug.md",
            "title": "排障",
            "heading": "",
            "type": "debug",
            "domain": ["demo"],
            "body": "熔断降级",
            "text": "排障\n\n熔断降级",
            "tokens": " ".join(tokenize("排障 熔断降级")),
            "vector": vecs[0].astype("float32"),
        },
        {
            "chunk_id": "ke-v1p#0",
            "entry_id": "ke-v1p",
            "path": "01-Principles/v1-pr.md",
            "title": "原理",
            "heading": "",
            "type": "principle",
            "domain": ["demo"],
            "body": "熔断降级",
            "text": "原理\n\n熔断降级",
            "tokens": " ".join(tokenize("原理 熔断降级")),
            "vector": vecs[1].astype("float32"),
        },
    ]
    table = db.create_table("chunks", data=v1_rows, mode="overwrite")
    table.create_index(
        "tokens",
        replace=True,
        config=FTS(
            base_tokenizer="whitespace",
            lower_case=False,
            stem=False,
            remove_stop_words=False,
            ascii_folding=False,
            max_token_length=None,
        ),
    )
    st1, st2 = p1.stat(), p2.stat()
    idx.manifest_path.write_text(
        json.dumps({
            "schema": 1,
            "model": emb.name,
            "dim": 64,
            "granularity": "entry",
            "terms": [],
            "files": {
                "03-Debug/v1-debug.md": {
                    "mtime_ns": st1.st_mtime_ns,
                    "size": st1.st_size,
                    "sha": "x",
                    "entry_id": "ke-v1d",
                },
                "01-Principles/v1-pr.md": {
                    "mtime_ns": st2.st_mtime_ns,
                    "size": st2.st_size,
                    "sha": "y",
                    "entry_id": "ke-v1p",
                },
            },
            "artifacts": {},
        }),
        encoding="utf-8",
    )

    searcher = Searcher(tmp_path, mode="hybrid", embedder=emb)
    hits = searcher.search("熔断降级", top_k=5).hits
    assert {h.entry_id for h in hits} == {"ke-v1d", "ke-v1p"}
    for h in hits:
        assert h.status == ""
        assert h.confidence is None
        assert h.scope == "personal"
        assert h.source_date == ""

    # Filtering by dirs still works on v1 tables without board_dir column.
    only_debug = searcher.search("熔断降级", top_k=5, filters={"dirs": ("03-Debug",)}).hits
    assert [h.entry_id for h in only_debug] == ["ke-v1d"]

    # Filtering by v2-only constraints that no v1 row can satisfy returns empty cleanly.
    assert searcher.search("熔断降级", top_k=5, filters={"scope": "team"}).hits == []
    assert searcher.search("熔断降级", top_k=5, filters={"min_confidence": 0.5}).hits == []


# ── pre-filtering BEFORE Top-K (POOL=50) proof tests ─────────────────────────────────────────


@pytest.mark.parametrize("bm25_backend", ["lance", "bm25s"])
@pytest.mark.parametrize("mode", ["bm25", "vector", "hybrid"])
def test_prefilter_recalls_valid_entries_past_pool_limit(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, bm25_backend: str, mode: str
) -> None:
    """60 high-scoring noise entries (superseded / wrong board / wrong scope) + 2 valid entries.

    Exceeds POOL=50 so post-filtering would yield 0 hits; true pre-filtering MUST recall both
    valid entries in Top-2 across both lance and bm25s backends and all search modes.
    """
    monkeypatch.delenv("KG_INDEX_DIR", raising=False)
    query = "网关熔断限流"
    noise_body = ("网关熔断限流 " * 12).strip()

    # 30 superseded in target board/scope, 20 wrong board, 10 wrong scope = 60 (> POOL=50).
    for i in range(30):
        _write_md(
            tmp_path,
            f"03-Debug/sup-{i:02d}.md",
            {
                "id": f"ke-sup-{i:02d}",
                "title": query,
                "type": "debug",
                "domain": ["Gateway"],
                "status": "superseded",
                "confidence": 0.99,
                "scope": "personal",
            },
            noise_body,
        )
    for i in range(20):
        _write_md(
            tmp_path,
            f"01-Principles/other-board-{i:02d}.md",
            {
                "id": f"ke-ob-{i:02d}",
                "title": query,
                "type": "principle",
                "domain": ["Gateway"],
                "status": "verified",
                "confidence": 0.99,
                "scope": "personal",
            },
            noise_body,
        )
    for i in range(10):
        _write_md(
            tmp_path,
            f"03-Debug/other-scope-{i:02d}.md",
            {
                "id": f"ke-os-{i:02d}",
                "title": query,
                "type": "debug",
                "domain": ["Gateway"],
                "status": "verified",
                "confidence": 0.99,
                "scope": "team",
            },
            noise_body,
        )

    assert POOL < 60
    # 2 valid active entries in 03-Debug + scope=personal with diluted text so they rank < #50
    # without pre-filtering.
    filler = "常规巡检背景说明与外围上下文记录。" * 25
    _write_md(
        tmp_path,
        "03-Debug/valid-draft.md",
        {
            "id": "ke-valid-draft",
            "title": "排障笔记一",
            "type": "debug",
            "domain": ["Gateway"],
            "status": "draft",
            "confidence": "0.85",
            "scope": "personal",
            "updated": "2026-04-02",
        },
        f"{filler}\n\n这里提到了网关熔断限流的处理办法。",
    )
    _write_md(
        tmp_path,
        "03-Debug/valid-empty-status.md",
        {
            "id": "ke-valid-empty",
            "title": "排障笔记二",
            "type": "debug",
            "domain": ["Gateway"],
            "scope": "personal",
            "created": "2026-03-20",
        },
        f"{filler}\n\n这里也记录了网关熔断限流的复盘。",
    )

    Index(tmp_path).rebuild(FakeEmbedder())
    searcher = Searcher(tmp_path, mode=mode, bm25=bm25_backend, embedder=FakeEmbedder())

    # Sanity-prove that without pre-filtering, the 2 diluted entries are buried past POOL=50
    # (so an old post-filter implementation would have returned 0 hits).
    unfiltered_ids = {
        h.entry_id for h in searcher.search(query, top_k=POOL, include_inactive=True).hits
    }
    assert len(unfiltered_ids) == POOL
    assert "ke-valid-draft" not in unfiltered_ids
    assert "ke-valid-empty" not in unfiltered_ids

    res = searcher.search(
        query,
        top_k=5,
        filters={"dirs": ("03-Debug",), "scope": "personal"},
    )
    ids = [h.entry_id for h in res.hits]
    assert set(ids) == {"ke-valid-draft", "ke-valid-empty"}
    assert len(ids) == 2

    by_id = {h.entry_id: h for h in res.hits}
    draft_hit = by_id["ke-valid-draft"]
    assert draft_hit.status == "draft"
    assert draft_hit.confidence == pytest.approx(0.85)
    assert draft_hit.scope == "personal"
    assert draft_hit.source_date == "2026-04-02"
    d = draft_hit.to_dict()
    assert (d["status"], d["confidence"], d["scope"], d["source_date"]) == (
        "draft",
        pytest.approx(0.85),
        "personal",
        "2026-04-02",
    )

    empty_hit = by_id["ke-valid-empty"]
    assert empty_hit.status == ""
    assert empty_hit.confidence is None
    assert empty_hit.to_dict()["confidence"] is None
    assert empty_hit.source_date == "2026-03-20"


@pytest.mark.parametrize("bm25_backend", ["lance", "bm25s"])
def test_inactive_statuses_excluded_by_default_and_controllable(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, bm25_backend: str
) -> None:
    monkeypatch.delenv("KG_INDEX_DIR", raising=False)
    _write_md(
        tmp_path,
        "03-Debug/sup.md",
        {"id": "ke-sup", "title": "连接池泄漏", "status": "superseded", "confidence": 0.9},
        "连接池泄漏 连接池泄漏 连接池泄漏",
    )
    _write_md(
        tmp_path,
        "03-Debug/out.md",
        {"id": "ke-out", "title": "连接池泄漏", "status": "outdated", "confidence": 0.9},
        "连接池泄漏 连接池泄漏",
    )
    _write_md(
        tmp_path,
        "03-Debug/draft.md",
        {"id": "ke-draft", "title": "连接池泄漏", "status": "draft", "confidence": 0.7},
        "连接池泄漏排查草稿",
    )
    _write_md(
        tmp_path,
        "03-Debug/none.md",
        {"id": "ke-none", "title": "连接池泄漏"},
        "连接池泄漏无状态记录",
    )

    Index(tmp_path).rebuild(FakeEmbedder())
    searcher = Searcher(tmp_path, mode="hybrid", bm25=bm25_backend, embedder=FakeEmbedder())

    default_ids = {h.entry_id for h in searcher.search("连接池泄漏", top_k=10).hits}
    assert default_ids == {"ke-draft", "ke-none"}

    all_ids = {
        h.entry_id for h in searcher.search("连接池泄漏", top_k=10, include_inactive=True).hits
    }
    assert all_ids == {"ke-sup", "ke-out", "ke-draft", "ke-none"}

    # Explicit status filter overrides default inactive exclusion.
    only_sup = {
        h.entry_id
        for h in searcher.search("连接池泄漏", top_k=10, filters={"status": "superseded"}).hits
    }
    assert only_sup == {"ke-sup"}

    multi_status = {
        h.entry_id
        for h in searcher.search(
            "连接池泄漏", top_k=10, filters={"status": ["outdated", "draft"]}
        ).hits
    }
    assert multi_status == {"ke-out", "ke-draft"}


@pytest.mark.parametrize("bm25_backend", ["lance", "bm25s"])
def test_domain_and_min_confidence_prefilter_past_pool(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, bm25_backend: str
) -> None:
    monkeypatch.delenv("KG_INDEX_DIR", raising=False)
    query = "分布式事务锁"
    for i in range(55):
        _write_md(
            tmp_path,
            f"04-Architecture/noise-{i:02d}.md",
            {
                "id": f"ke-n-{i:02d}",
                "title": query,
                "type": "architecture",
                "domain": ["OtherDomain"],
                "confidence": 0.2 if i % 2 == 0 else None,
            },
            f"{query} " * 8,
        )
    filler = "补充上下文描述。" * 25
    _write_md(
        tmp_path,
        "04-Architecture/target-a.md",
        {
            "id": "ke-ta",
            "title": "目标一",
            "type": "architecture",
            "domain": ["TargetDomain"],
            "confidence": 0.85,
        },
        f"{filler}\n{query}方案一。",
    )
    _write_md(
        tmp_path,
        "04-Architecture/target-b.md",
        {
            "id": "ke-tb",
            "title": "目标二",
            "type": "architecture",
            "domain": ["targetdomain"],
            "confidence": "0.0",
        },
        f"{filler}\n{query}方案二。",
    )

    Index(tmp_path).rebuild(FakeEmbedder())
    searcher = Searcher(tmp_path, mode="hybrid", bm25=bm25_backend, embedder=FakeEmbedder())

    # Case-insensitive domain pre-filter recalls both past POOL=50.
    dom_hits = searcher.search(query, top_k=5, filters={"domain": "TARGETDOMAIN"}).hits
    assert {h.entry_id for h in dom_hits} == {"ke-ta", "ke-tb"}

    # min_confidence=0.8 recalls only ke-ta past POOL=50.
    hi_hits = searcher.search(query, top_k=5, filters={"min_confidence": 0.8}).hits
    assert [h.entry_id for h in hi_hits] == ["ke-ta"]

    # min_confidence=0.0 includes explicit 0.0 (ke-tb) and excludes omitted confidence (-1.0).
    zero_hits = searcher.search(
        query, top_k=5, filters={"domain": "targetdomain", "min_confidence": 0.0}
    ).hits
    assert {h.entry_id for h in zero_hits} == {"ke-ta", "ke-tb"}

    # Unknown domain returns empty without crashing.
    assert searcher.search(query, top_k=5, filters={"domain": "missing-domain"}).hits == []


def test_sql_quote_escaping_and_dirs_comma_string(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.delenv("KG_INDEX_DIR", raising=False)
    _write_md(
        tmp_path,
        "03-Debug/quote.md",
        {
            "id": "ke-quote",
            "title": "引号测试",
            "scope": "o'reilly",
            "domain": ["O'Reilly"],
            "type": "debug",
        },
        "引号转义验证。",
    )
    _write_md(
        tmp_path,
        "01-Principles/other.md",
        {"id": "ke-other", "title": "引号测试", "scope": "personal", "type": "principle"},
        "引号转义验证。",
    )

    Index(tmp_path).rebuild(FakeEmbedder())
    searcher = Searcher(tmp_path, mode="hybrid", embedder=FakeEmbedder())

    hits = searcher.search(
        "引号转义",
        top_k=5,
        filters={"scope": "o'reilly", "domain": "o'reilly", "dirs": "03-Debug, 10-Experience"},
    ).hits
    assert [h.entry_id for h in hits] == ["ke-quote"]

    # Injection attempt must not match other scopes or error out.
    inj = searcher.search(
        "引号转义",
        top_k=5,
        filters={"scope": "nope' OR 1=1 --"},
    ).hits
    assert inj == []


def test_live_status_and_deleted_validation_runs_before_reranking(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.delenv("KG_INDEX_DIR", raising=False)
    p_keep = _write_md(
        tmp_path,
        "03-Debug/keep.md",
        {"id": "ke-keep", "title": "磁盘校验", "status": "draft"},
        "磁盘校验有效条目。",
    )
    p_flip = _write_md(
        tmp_path,
        "03-Debug/flip.md",
        {"id": "ke-flip", "title": "磁盘校验", "status": "draft"},
        "磁盘校验将被标废。",
    )
    p_del = _write_md(
        tmp_path,
        "03-Debug/del.md",
        {"id": "ke-del", "title": "磁盘校验", "status": "draft"},
        "磁盘校验将被删除。",
    )
    assert p_keep.exists()

    Index(tmp_path).rebuild(FakeEmbedder())

    # Mutate disk WITHOUT updating index: flip one to superseded and delete another.
    _write_md(
        tmp_path,
        "03-Debug/flip.md",
        {"id": "ke-flip", "title": "磁盘校验", "status": "superseded"},
        "磁盘校验将被标废。",
    )
    p_del.unlink()

    seen_passages: list[str] = []

    class RecordingReranker:
        def scores(self, query: str, passages: list[str]) -> list[float]:
            seen_passages.extend(passages)
            return [1.0 for _ in passages]

    searcher = Searcher(
        tmp_path,
        mode="hybrid",
        rerank=True,
        embedder=FakeEmbedder(),
        reranker=RecordingReranker(),  # type: ignore[arg-type]
    )
    res = searcher.search("磁盘校验", top_k=5)
    assert [h.entry_id for h in res.hits] == ["ke-keep"]
    assert len(seen_passages) == 1
    assert "有效条目" in seen_passages[0]
    assert all("将被标废" not in p and "将被删除" not in p for p in seen_passages)
    assert p_flip.exists()
