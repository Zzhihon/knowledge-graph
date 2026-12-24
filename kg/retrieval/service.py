"""Search entry point for `kg ask`, `kg query` and the web API.

Keeps one `Searcher` per (mode, rerank) per process and reopens it when the index manifest
changes (after `kg index update` in another process), so the API server loads models once.
Errors are raised as `RetrievalError`; callers turn them into exit codes or API error bodies.
"""

from __future__ import annotations

import os
import threading
from typing import TYPE_CHECKING, Any

from kg.retrieval.search import Result, Searcher, relevant

if TYPE_CHECKING:
    from pathlib import Path

# Best on evaluation set v1 (35 labelled questions): entry-level BM25 + vector, RRF, then the
# local cross-encoder. Override with KG_SEARCH_MODE=bm25|vector|hybrid, KG_SEARCH_RERANK=0|1.
DEFAULT_MODE = os.environ.get("KG_SEARCH_MODE", "hybrid")
DEFAULT_RERANK = os.environ.get("KG_SEARCH_RERANK", "1") == "1"

_lock = threading.Lock()
_searchers: dict[tuple[str, str, bool], tuple[int, Searcher]] = {}

_DOMAIN_KEYWORDS: dict[str, tuple[str, ...]] = {
    "golang": ("go", "golang", "goroutine", "channel", "gmp", "gc", "slice", "sync.map"),
    "cloud-native": ("k8s", "kubernetes", "docker", "pod", "helm", "argo", "cilium", "rke2"),
    "distributed-systems": ("raft", "paxos", "分布式", "一致性", "熔断", "限流", "重试", "幂等"),
    "databases": ("mysql", "postgres", "postgresql", "sqlite", "redis", "innodb", "wal", "索引"),
    "networking": ("tcp", "http", "dns", "tls", "proxy", "tailscale", "clash", "bgp", "grpc"),
    "ai-agent": ("mcp", "llm", "rag", "claude", "codex", "agent", "embedding", "rerank"),
    "algorithm": ("leetcode", "dp", "动态规划", "二分", "单调栈", "图论", "最短路", "并查集"),
    "frontend": ("react", "vite", "typescript", "css", "tailwind", "sse", "dom"),
}


def _vault() -> Path:
    from kg.infrastructure.config.loader import load_config

    return load_config().vault_path


def detect_domains(query: str) -> list[str]:
    """Heuristically infer likely knowledge domains from a question string."""
    lowered = query.lower()
    return [
        domain
        for domain, keywords in _DOMAIN_KEYWORDS.items()
        if any(kw in lowered for kw in keywords)
    ]


def build_index(config: Any = None) -> int:
    """Rebuild the canonical SQLite `vault.db` index and return indexed entry count."""
    from kg.retrieval.index import Index
    from kg.retrieval.models import Embedder

    vault = config.vault_path if config is not None and hasattr(config, "vault_path") else _vault()
    report = Index(vault).rebuild(Embedder())
    return report.entries


def print_results(results: list[dict[str, Any]], query: str = "") -> None:
    """Render search results as a Rich table."""
    from rich.console import Console
    from rich.table import Table

    console = Console()
    if not results:
        console.print(f"[yellow]未找到与 '{query}' 相关的条目。[/]")
        return

    table = Table(title=f"检索结果: {query} ({len(results)} 条)", show_lines=True)
    table.add_column("#", style="dim", width=3, justify="right")
    table.add_column("得分", style="yellow", width=8, justify="right")
    table.add_column("ID", style="cyan", max_width=40)
    table.add_column("标题", style="bold white", max_width=36)
    table.add_column("域", style="magenta", max_width=18)

    for idx, item in enumerate(results, 1):
        table.add_row(
            str(idx),
            f"{float(item.get('score', 0.0)):.4f}",
            str(item.get("id", "")),
            str(item.get("title", "")),
            str(item.get("domain", "")),
        )
    console.print(table)


def get_searcher(mode: str | None = None, rerank: bool | None = None,
                 vault: Path | None = None) -> Searcher:
    from kg.retrieval.index import Index

    vault = vault or _vault()
    mode = mode or DEFAULT_MODE
    rerank = DEFAULT_RERANK if rerank is None else rerank
    manifest = Index(vault).manifest_path
    stamp = manifest.stat().st_mtime_ns if manifest.exists() else 0
    key = (str(vault), mode, rerank)
    with _lock:
        cached = _searchers.get(key)
        if cached and cached[0] == stamp:
            return cached[1]
        searcher = Searcher(vault, mode=mode, rerank=rerank)  # raises IndexMissingError
        _searchers[key] = (stamp, searcher)
        return searcher


def search_full(query: str, *, top_k: int = 10, filters: dict[str, str] | None = None,
                mode: str | None = None, rerank: bool | None = None) -> Result:
    return get_searcher(mode, rerank).search(query, top_k=top_k, filters=filters)


def search(query: str, filters: dict[str, str] | None = None, top_k: int = 5,
           config: Any = None, **kw: Any) -> list[dict[str, Any]]:
    """Canonical SQLite hybrid retrieval returning standard result dicts."""
    searcher = get_searcher(kw.get("mode"), kw.get("rerank"))
    result = searcher.search(query, top_k=top_k, filters=filters)
    out = []
    for h in result.hits:
        path = str(searcher.vault / h.path)  # absolute: `kg ask` reads the file for context
        item = h.to_dict() | {"file_path": path, "metadata": {"file_path": path}}
        if h.kind == "artifact":
            # The page itself may hold credentials; `kg ask` gets the masked, indexed text.
            item["content"] = searcher.artifact_text(h.entry_id)
        out.append(item)
    return out


def search_artifacts(query: str, *, top_k: int = 3, rerank: bool = False) -> list[dict[str, Any]]:
    """Artifact pages for a question, next to (never instead of) the entry hits.

    Only artifacts that match a query word or are close by vector; each carries its masked
    text as `content`. Raises `IndexMissingError` while the index holds no artifacts.
    """
    searcher = get_searcher("hybrid", rerank)
    result = searcher.search(query, top_k=top_k, filters={"kind": "artifact"})
    out = []
    for h in result.hits:
        if relevant(h):
            out.append(h.to_dict() | {"file_path": h.path, "metadata": {"file_path": h.path},
                                      "content": searcher.artifact_text(h.entry_id)})
    return out
