"""`kg mcp` handlers: dual-profile MCP servers and multi-harness L0 SessionStart brief.

  kg mcp serve [--profile readonly|memory] [--vault DIR] [--db FILE] [--memory-db FILE] [--cwd DIR]
  kg mcp brief [--harness agy|codex|claude] [--cwd DIR] [--vault DIR] [--db FILE] [--memory-db FILE]
  kg mcp tools [--profile readonly|memory]
"""

from __future__ import annotations

import json
import os
from pathlib import Path

import click

TOOLS = (
    "search_knowledge",
    "get_entry",
    "memory_recall",
    "memory_read",
    "session_search",
    "project_status",
    "recent_sessions",
    "plane_health",
    "find_artifact",
    "similar_incidents",
)

MEMORY_TOOLS = ("memory_propose", "memory_forget")


def _vault(vault: Path | None) -> Path:
    if vault is not None:
        return vault
    from kg.infrastructure.config.loader import load_config

    return load_config().vault_path


@click.group(name="mcp")
def mcp_group() -> None:
    """MCP 服务：提供只读知识/记忆/状态查询，以及独立 opt-in 的候选记忆写入口。"""


@mcp_group.command(name="serve")
@click.option("--profile", type=click.Choice(["readonly", "memory"]), default="readonly",
              show_default=True,
              help="readonly：主只读服务 kg；memory：独立候选提交/可逆遗忘服务 kg-memory")
@click.option("--vault", type=click.Path(file_okay=False, path_type=Path),
              help="知识库根目录，默认读配置")
@click.option("--db", type=click.Path(dir_okay=False, path_type=Path),
              help="状态库文件，默认 <vault>/.kg/plane/state.db")
@click.option("--memory-db", type=click.Path(dir_okay=False, path_type=Path),
              help="原子记忆库文件，默认 <vault>/.kg/memory/memory.db")
@click.option("--cwd", type=click.Path(file_okay=False, path_type=Path),
              help="锁定该服务进程的工作区目录（也支持环境变量 KG_WORKSPACE_CWD）")
def mcp_serve(
    profile: str,
    vault: Path | None,
    db: Path | None,
    memory_db: Path | None,
    cwd: Path | None,
) -> None:
    """走 stdio 提供 MCP 服务，由 Agent 当子进程启动；不开端口。"""
    from kg.mcp.server import serve
    from kg.plane.store import db_path

    root = _vault(vault)
    env_cwd = os.environ.get("KG_WORKSPACE_CWD")
    pinned = cwd.resolve() if cwd is not None else (Path(env_cwd).resolve() if env_cwd else None)
    serve(root, db or db_path(root), profile=profile, cwd=pinned, memory_db=memory_db)


def _hook_cwd(harness: str) -> Path:
    stream = click.get_text_stream("stdin")
    try:
        payload = json.load(stream) if not stream.isatty() else None
    except ValueError:
        payload = None
    if isinstance(payload, dict):
        if harness == "agy":
            paths = payload.get("workspacePaths")
            if isinstance(paths, list):
                for path in paths:
                    if isinstance(path, str) and path:
                        return Path(path)
        else:
            path = payload.get("cwd")
            if isinstance(path, str) and path:
                return Path(path)
    return Path.cwd()


@mcp_group.command(name="brief")
@click.option("--cwd", type=click.Path(file_okay=False, path_type=Path),
              help="会话所在目录，默认从钩子输入读取或使用当前目录")
@click.option("--harness", type=click.Choice(["agy", "codex", "claude"]),
              help="按指定客户端的 SessionStart 格式读写")
@click.option("--vault", type=click.Path(file_okay=False, path_type=Path),
              help="知识库根目录，默认读配置")
@click.option("--db", type=click.Path(dir_okay=False, path_type=Path),
              help="状态库文件，默认 <vault>/.kg/plane/state.db")
@click.option("--memory-db", type=click.Path(dir_okay=False, path_type=Path),
              help="原子记忆库文件，默认 <vault>/.kg/memory/memory.db")
def mcp_brief(
    cwd: Path | None,
    harness: str | None,
    vault: Path | None,
    db: Path | None,
    memory_db: Path | None,
) -> None:
    """会话开场 L0 简报：核心记忆 + 项目现状 + 未关闭事故（SessionStart hook 用）。"""
    from kg.mcp.brief import run
    from kg.plane.store import db_path

    try:
        root = _vault(vault)
        directory = cwd or (_hook_cwd(harness) if harness else Path.cwd())
        if memory_db is not None:
            text = run(root, db or db_path(root), directory.resolve(), memory_db=memory_db)
        else:
            text = run(root, db or db_path(root), directory.resolve())
    except Exception as exc:  # noqa: BLE001 - a hook must never block the session
        click.echo(f"kg mcp brief 失败：{exc}", err=True)
        text = ""
    if harness == "agy":
        result = {"injectSteps": [{"systemMessage": {"systemMessage": text}}]} if text else {}
        click.echo(json.dumps(result, ensure_ascii=False))
    elif text and harness:
        click.echo(json.dumps({"hookSpecificOutput": {
            "hookEventName": "SessionStart", "additionalContext": text,
        }}, ensure_ascii=False))
    elif text:
        click.echo(text)


@mcp_group.command(name="tools")
@click.option("--profile", type=click.Choice(["readonly", "memory"]), default="readonly",
              show_default=True, help="列出哪个 profile 暴露的工具")
def mcp_tools(profile: str) -> None:
    """列出工具名（写 --allowedTools 用）。"""
    names = MEMORY_TOOLS if profile == "memory" else TOOLS
    for name in names:
        click.echo(name)


if __name__ == "__main__":
    mcp_group()
