"""Compatibility surface for search behavior backed exclusively by SQLite `vault.db`."""

from __future__ import annotations

from kg.retrieval.service import build_index, print_results, search

__all__ = ["build_index", "print_results", "search"]
