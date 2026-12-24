"""Canonical Obsidian vault Markdown, frontmatter, link extraction and git-history store."""

from __future__ import annotations

from kg.vault.store import (
    VAULT_ENTRY_DIRS,
    extract_entry_links,
    extract_wikilinks,
    find_entry,
    find_entry_file,
    git_entry_history,
    git_entry_stats,
    iter_entry_files,
    load_entries,
)

__all__ = [
    "VAULT_ENTRY_DIRS",
    "extract_entry_links",
    "extract_wikilinks",
    "find_entry",
    "find_entry_file",
    "git_entry_history",
    "git_entry_stats",
    "iter_entry_files",
    "load_entries",
]
