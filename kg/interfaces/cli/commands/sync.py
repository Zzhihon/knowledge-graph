"""`kg sync` command handler delegating to canonical SQLite `vault.db` indexing."""

from __future__ import annotations

import sys
from typing import TYPE_CHECKING

from rich.panel import Panel
from rich.table import Table

from kg.application.services.sync_service import full_sync, incremental_sync
from kg.infrastructure.config.loader import load_config

if TYPE_CHECKING:
    from rich.console import Console


def run_sync_command(*, full: bool, console: Console) -> None:
    """Execute `kg sync` against canonical SQLite `vault.db` (chunks + FTS5 + `entry_links`)."""
    try:
        config = load_config()
    except FileNotFoundError as exc:
        console.print(f"[red]配置错误: {exc}[/]")
        sys.exit(1)

    result = full_sync(config) if full else incremental_sync(config)

    if (
        not full
        and result.get("new", 0) == 0
        and result.get("changed", 0) == 0
        and result.get("deleted", 0) == 0
    ):
        console.print(
            Panel(
                f"[green]所有 {result.get('entries', 0)} 个条目均为最新，无需操作。[/]",
                title="增量同步 (SQLite vault.db)",
                border_style="green",
            ),
        )
        return

    title = "全量同步摘要 (SQLite vault.db)" if full else "增量同步摘要 (SQLite vault.db)"
    table = Table(title=title, show_lines=True)
    table.add_column("类别", style="bold cyan")
    table.add_column("数量", justify="right")
    table.add_row("新增", str(result.get("new", 0)))
    table.add_row("修改", str(result.get("changed", 0)))
    table.add_row("删除", str(result.get("deleted", 0)))
    table.add_row("总条目", str(result.get("entries", 0)))
    table.add_row("总块数", str(result.get("chunks", 0)))
    table.add_row("链接边 (entry_links)", str(result.get("links", 0)))
    console.print(table)
