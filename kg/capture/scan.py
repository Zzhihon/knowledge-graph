"""Incrementally read allowed Claude Code / Codex / AGY sessions into budgeted batches.

State lives under `<vault>/.kg/capture/` (gitignored):

- `config.yaml`  which session folders to read, which project folders are allowed, budgets
- `state.json`   per session file: byte offset already read, plus what the first lines said
- `inbox/<batch>/` one markdown digest per session part, `manifest.json` and `dispatch.json`

A batch is complete once its digests and manifest are on disk; only then is the
cursor in `state.json` moved, so an interrupted scan simply re-reads the same
bytes next time. Whoever processes a batch writes `result.md` into its folder;
batches without one count as pending.
"""

from __future__ import annotations

import glob
import json
import logging
import os
import sqlite3
from contextlib import closing
from dataclasses import dataclass, field
from datetime import date, datetime, timedelta
from pathlib import Path
from typing import TYPE_CHECKING, Any, Literal
from urllib.parse import unquote, urlsplit
from zoneinfo import ZoneInfo

import yaml

from kg.capture.sessions import HEARTBEAT, Block, SessionInfo, iter_blocks

if TYPE_CHECKING:
    from kg.core.redact import Scrubber

logger = logging.getLogger(__name__)

TZ = ZoneInfo("Asia/Shanghai")
HOME = Path.home()
RESULT_FILE = "result.md"

_EDIT_TOOLS = {
    "Edit",
    "Write",
    "MultiEdit",
    "NotebookEdit",
    "apply_patch",
    "edit_file",
    "write_file",
    "replace_file_content",
    "multi_replace_file_content",
}
_SHELL_TOOLS = {"Bash", "exec", "exec_command", "shell", "local_shell", "run_command"}
_LOOKUP_TOOLS = {
    "WebSearch",
    "WebFetch",
    "web_search",
    "Grep",
    "search_web",
    "read_file",
    "grep_search",
    "find_by_name",
}
_PROGRESS_LIMIT = 300  # assistant notes before the reply that closes an exchange
_ERRORS_PER_TURN = 3


@dataclass(frozen=True)
class AllowRoot:
    path: Path
    container: bool  # each direct child is its own project (e.g. ~/Github-Projects)
    exact: bool  # only this folder itself, not its children (e.g. the home folder)


@dataclass(frozen=True)
class Budget:
    max_chars_per_batch: int = 120_000
    max_chars_per_session: int = 30_000
    max_sessions_per_batch: int = 25
    min_user_chars: int = 60
    idle_minutes: int = 30
    max_pending_batches: int = 2
    retry_cooldown_minutes: int = 30
    max_dispatch_attempts: int = 3


@dataclass(frozen=True)
class CaptureConfig:
    root: Path
    sources: dict[str, Path]
    allow: tuple[AllowRoot, ...]
    deny: tuple[Path, ...]
    start_date: date
    budget: Budget
    brief: dict[str, Any] = field(default_factory=dict)

    @property
    def inbox(self) -> Path:
        return self.root / "inbox"


def _has_glob(text: str) -> bool:
    return any(ch in text for ch in "*?[")


def _expand(raw: str | None) -> Path:
    if not raw:
        # A bare `~` in YAML is null, not the home folder.
        raise ValueError('配置里有空路径；主目录要写成带引号的 "~"')
    expanded = os.path.expanduser(raw)
    if _has_glob(expanded):
        return Path(expanded)
    return Path(expanded).resolve()


def _is_agy_source(source: str) -> bool:
    return source in ("agy", "orca_agy")


def _agy_roots(folder: Path) -> list[tuple[Path, Path]]:
    """Expand an AGY or Orca AGY source into `[(brain_dir, summaries_db), ...]`.

    Supports:
    - Single AGY CLI root (`~/.gemini/antigravity-cli/brain` or its parent)
    - Parent Orca AGY sessions root (`~/Library/Application Support/orca/agy-sessions`)
      containing `<session_hash>/brain` + `<session_hash>/conversation_summaries.db`
    - Glob pattern (`~/Library/Application Support/orca/agy-sessions/*/brain`)
    """
    raw = str(folder)
    if _has_glob(raw):
        matched = sorted(Path(p).resolve() for p in glob.glob(raw) if Path(p).is_dir())
        return [_agy_paths(m) for m in matched]
    if not folder.is_dir():
        return []
    if (
        (folder / "brain").is_dir()
        or folder.name == "brain"
        or (folder / "conversation_summaries.db").is_file()
    ):
        return [_agy_paths(folder)]
    children = [
        _agy_paths(child)
        for child in sorted(folder.iterdir())
        if child.is_dir() and (child / "brain").is_dir()
    ]
    return children or [_agy_paths(folder)]


def load_capture_config(vault: Path) -> CaptureConfig:
    root = vault / ".kg" / "capture"
    file = root / "config.yaml"
    if not file.exists():
        raise FileNotFoundError(f"缺少 {file}，照 capture.yaml.example 写一份")
    raw: dict[str, Any] = yaml.safe_load(file.read_text(encoding="utf-8")) or {}
    allow: list[AllowRoot] = []
    for item in raw.get("allow", []):
        if isinstance(item, str):
            allow.append(AllowRoot(_expand(item), container=False, exact=False))
        else:
            allow.append(AllowRoot(_expand(item["path"]), bool(item.get("container")),
                                   bool(item.get("exact"))))
    sources = {name: _expand(path) for name, path in (raw.get("sources") or {}).items()}
    start = raw.get("start_date") or (datetime.now(TZ).date() - timedelta(days=14))
    budget = Budget(**(raw.get("budget") or {}))
    return CaptureConfig(
        root=root,
        sources=sources or {"claude": _expand("~/.claude/projects"),
                            "codex": _expand("~/.codex/sessions")},
        allow=tuple(allow),
        deny=tuple(_expand(p) for p in raw.get("deny", [])),
        start_date=start if isinstance(start, date) else date.fromisoformat(str(start)),
        budget=budget,
        brief=raw.get("brief") or {},
    )


def _within(path: Path, root: Path) -> bool:
    return path == root or root in path.parents


def project_for(cwd: str, config: CaptureConfig) -> str | None:
    """The project name for a session's folder, or None when it may not be read."""
    if not cwd:
        return None
    path = Path(cwd).resolve()
    if any(_within(path, denied) for denied in config.deny):
        return None
    best: AllowRoot | None = None
    for root in config.allow:
        matched = path == root.path if root.exact else _within(path, root.path)
        if matched and (best is None or len(root.path.parts) > len(best.path.parts)):
            best = root
    if best is None:
        return None
    if best.container and path != best.path:
        return path.relative_to(best.path).parts[0]
    return best.path.name or "home"


@dataclass
class FileState:
    offset: int = 0
    session_id: str = ""
    cwd: str = ""
    branch: str = ""
    skip: str = ""

    def info(self, source: str) -> SessionInfo:
        return SessionInfo(source, self.session_id, self.cwd, self.branch, self.skip)


@dataclass
class Part:
    source: str
    file: Path
    info: SessionInfo
    project: str
    start: int
    end: int
    text: str
    first: str
    last: str
    user_chars: int


@dataclass
class ScanResult:
    batch_id: str | None = None
    parts: list[Part] = field(default_factory=list)
    skipped: dict[str, int] = field(default_factory=dict)
    remaining: int = 0  # session files that still have unread content
    pending: list[str] = field(default_factory=list)


def _stamp(raw: str) -> str:
    try:
        moment = datetime.fromisoformat(raw.replace("Z", "+00:00"))
    except ValueError:
        return ""
    return moment.astimezone(TZ).strftime("%m-%d %H:%M")


def _operations(tools: list[str]) -> str:
    """What an exchange did, in one line: files changed, commands run, what was looked up."""
    changed: list[str] = []
    commands: list[str] = []
    lookups: list[str] = []
    others: dict[str, int] = {}
    for tool in tools:
        name, _, arg = tool.partition(": ")
        if name in _EDIT_TOOLS:
            changed.extend(a.strip() for a in arg.split(",") if a.strip())
        elif name in _SHELL_TOOLS:
            commands.append(arg)
        elif name in _LOOKUP_TOOLS and arg:
            lookups.append(arg)
        else:
            others[name] = others.get(name, 0) + 1
    parts: list[str] = []
    if changed:
        files = list(dict.fromkeys(Path(f).name for f in changed))
        more = f" 等 {len(files)} 个文件" if len(files) > 8 else ""
        parts.append(f"改了 {'、'.join(files[:8])}{more}")
    if commands:
        examples = "；".join(_clip(c, 80) for c in list(dict.fromkeys(commands))[:2])
        parts.append(f"跑了 {len(commands)} 条命令（如 {examples}）")
    if lookups:
        parts.append(f"查了 {'；'.join(_clip(q, 80) for q in list(dict.fromkeys(lookups))[:3])}")
    if others:
        common = sorted(others.items(), key=lambda x: -x[1])[:5]
        parts.append("、".join(f"{n}×{c}" for n, c in common))
    return f"[操作] {'；'.join(parts)}" if parts else ""


def _render_turn(blocks: list[Block]) -> str:
    """One exchange as markdown: the user's words, the assistant's last reply in full,
    earlier progress notes shortened, and the tool calls folded into one line."""
    replies = [i for i, b in enumerate(blocks) if b.role == "assistant"]
    # A scheduled run's report is not a conversation: one short line is enough.
    scheduled = any(b.role == "user" and b.text == HEARTBEAT for b in blocks)
    final = replies[-1] if replies and not scheduled else -1
    lines: list[str] = []
    errors: list[str] = []
    for index, block in enumerate(blocks):
        if block.role == "user":
            lines.append(f"[用户 {_stamp(block.timestamp)}] {block.text}")
        elif block.role == "assistant":
            text = block.text if index == final else _clip(block.text, _PROGRESS_LIMIT)
            lines.append(f"[助手] {text}")
        elif block.role == "error" and len(errors) < _ERRORS_PER_TURN:
            errors.append(f"[报错] {block.text}")
    operations = _operations([b.text for b in blocks if b.role == "tool"])
    return "\n".join(lines + errors + ([operations] if operations else []))


def _clip(text: str, limit: int) -> str:
    return text if len(text) <= limit else text[:limit].rstrip() + " …"


@dataclass(frozen=True)
class AgyMeta:
    """Read-only metadata from Antigravity's `conversation_summaries.db`."""

    conversation_id: str
    cwd: str
    is_subagent: bool


def _vault_for(config: CaptureConfig) -> Path:
    return config.root.parents[1] if len(config.root.parents) > 1 else config.root


def _scrubber_for(config: CaptureConfig) -> Scrubber:
    from kg.core.redact import scrubber_for

    return scrubber_for(_vault_for(config))


def _agy_paths(folder: Path) -> tuple[Path, Path]:
    """Resolve `(brain_dir, summaries_db)` whether `folder` is `.../brain` or its parent."""
    brain_child = folder / "brain"
    if brain_child.is_dir():
        return brain_child, folder / "conversation_summaries.db"
    if folder.name == "brain":
        return folder, folder.parent / "conversation_summaries.db"
    direct_db = folder / "conversation_summaries.db"
    if direct_db.is_file():
        return folder, direct_db
    return folder, folder.parent / "conversation_summaries.db"


def _agy_conversation_id(file: Path) -> str:
    """Derive `<conversation_id>` from `<conv>/.system_generated/logs/transcript.jsonl`."""
    if (
        len(file.parents) >= 3
        and file.parent.name == "logs"
        and file.parents[1].name == ".system_generated"
    ):
        return file.parents[2].name
    return ""


def _extract_local_path(item: str) -> str:
    text = item.strip()
    if not text:
        return ""
    parts = urlsplit(text)
    if parts.scheme == "file":
        if parts.netloc and parts.netloc != "localhost":
            return ""
        return unquote(parts.path)
    if not parts.scheme and not text.startswith(("[", "{")):
        return text
    return ""


def _parse_agy_workspace(raw: Any) -> str:
    if not raw:
        return ""
    candidates: list[str] = []
    if isinstance(raw, list):
        candidates = [item for item in raw if isinstance(item, str)]
    elif isinstance(raw, str):
        text = raw.strip()
        if not text:
            return ""
        try:
            parsed = json.loads(text)
        except ValueError:
            candidates = [text]
        else:
            if isinstance(parsed, list):
                candidates = [item for item in parsed if isinstance(item, str)]
            elif isinstance(parsed, str):
                candidates = [parsed]
    for candidate in candidates:
        local = _extract_local_path(candidate)
        if local:
            return local
    return ""


def _to_int(value: Any) -> int:
    try:
        return int(value) if value is not None else 0
    except (TypeError, ValueError):
        return 0


def _load_agy_metadata(folder: Path) -> dict[str, AgyMeta]:
    """Load AGY conversation workspaces and subagent markers strictly read-only."""
    metadata: dict[str, AgyMeta] = {}
    for _, db_path in _agy_roots(folder):
        if not db_path.is_file():
            continue
        uri = f"{db_path.resolve().as_uri()}?mode=ro"
        try:
            with closing(sqlite3.connect(uri, uri=True)) as conn:
                conn.execute("PRAGMA query_only = ON")
                parent_ids: set[str] = set()
                try:
                    for (cid,) in conn.execute("SELECT conversation_id FROM conversation_parents"):
                        if cid:
                            parent_ids.add(str(cid))
                except sqlite3.OperationalError:
                    pass
                rows = conn.execute(
                    "SELECT conversation_id, workspace_uris, parent_conversation_id, nesting_depth "
                    "FROM conversation_summaries"
                ).fetchall()
        except (sqlite3.Error, OSError, ValueError) as exc:
            logger.warning("读取 AGY 会话元数据失败（%s）：%s", db_path, exc)
            continue

        for conv_id, workspace_uris, parent_conv_id, nesting_depth in rows:
            if not conv_id:
                continue
            cid = str(conv_id)
            is_subagent = (
                bool(str(parent_conv_id or "").strip())
                or _to_int(nesting_depth) > 0
                or cid in parent_ids
            )
            metadata[cid] = AgyMeta(
                conversation_id=cid,
                cwd=_parse_agy_workspace(workspace_uris),
                is_subagent=is_subagent,
            )
        for cid in parent_ids:
            if cid not in metadata:
                metadata[cid] = AgyMeta(conversation_id=cid, cwd="", is_subagent=True)
    return metadata


def _read_part(
    source: str, file: Path, state: FileState, config: CaptureConfig, room: int
) -> tuple[Part | None, FileState]:
    """Read whole exchanges of one session until `room` characters; returns the moved cursor."""
    size = file.stat().st_size
    shrank = state.offset > size
    start = 0 if shrank else state.offset
    with file.open("rb") as handle:
        handle.seek(start)
        data = handle.read()
    info = SessionInfo(source) if (shrank and source != "agy") else state.info(source)
    turns: list[str] = []
    stamps: list[str] = []
    length = user_chars = 0
    end = start
    current: list[Block] = []
    consumed = start  # end of the last line read, whatever it held
    full = False

    def close() -> bool:
        """Add the open exchange if it fits; False once the room is used up."""
        nonlocal length, user_chars, end
        if not current:
            end = consumed
            return True
        text = _render_turn(current)
        if turns and length + len(text) > room:
            return False
        turns.append(text if turns or len(text) <= room else _clip(text, room))
        length += len(turns[-1]) + 2
        user_chars += sum(len(b.text) for b in current if b.role == "user" and b.text != HEARTBEAT)
        stamps.extend(b.timestamp for b in current if b.timestamp)
        current.clear()
        end = consumed
        return True

    for block in iter_blocks(source, data, start, info):
        if info.skip:
            break
        if block.role == "user" and current and not close():
            full = True
            break
        if block.role:
            current.append(block)
        consumed = block.end_offset
    if not info.skip and not full:
        close()
    if info.skip:
        # Not ours to read: jump to the last complete line so it is never looked at again.
        end = start + data.rfind(b"\n") + 1 if b"\n" in data else start
    moved = FileState(end, info.session_id, info.cwd, info.branch, info.skip)
    if info.skip or not turns:
        return None, moved
    project = project_for(info.cwd, config) or ""
    text = "\n\n".join(turns)
    return Part(source, file, info, project, start, end, text, stamps[0] if stamps else "",
                stamps[-1] if stamps else "", user_chars), moved


def _load_state(config: CaptureConfig) -> dict[str, FileState]:
    file = config.root / "state.json"
    if not file.exists():
        return {}
    raw = json.loads(file.read_text(encoding="utf-8"))
    return {path: FileState(**value) for path, value in raw.get("files", {}).items()}


def _save_state(config: CaptureConfig, states: dict[str, FileState]) -> None:
    file = config.root / "state.json"
    tmp = file.with_suffix(".json.tmp")
    data = {"files": {path: vars(value) for path, value in sorted(states.items())}}
    tmp.write_text(json.dumps(data, ensure_ascii=False, indent=1), encoding="utf-8")
    tmp.replace(file)


def pending_batches(config: CaptureConfig) -> list[str]:
    if not config.inbox.is_dir():
        return []
    return sorted(
        d.name for d in config.inbox.iterdir()
        if not d.name.startswith(".") and d.is_dir() and (d / "manifest.json").exists()
        and not (d / RESULT_FILE).exists()
    )


def _atomic_text(file: Path, text: str) -> None:
    tmp = file.with_suffix(file.suffix + ".tmp")
    tmp.write_text(text, encoding="utf-8")
    tmp.replace(file)


def _dispatch_time(stamp: str) -> datetime:
    moment = datetime.fromisoformat(stamp)
    return moment if moment.tzinfo else moment.replace(tzinfo=TZ)


def _save_dispatch(
    file: Path, attempts: int, last_emitted_at: datetime, *, dead_letter: bool = False
) -> None:
    _atomic_text(file, json.dumps({
        "attempts": attempts,
        "last_emitted_at": last_emitted_at.isoformat(timespec="seconds"),
        "status": "dead_letter" if dead_letter else "pending",
    }, indent=1))


def _legacy_dispatch_time(folder: Path) -> datetime:
    try:
        manifest = json.loads((folder / "manifest.json").read_text(encoding="utf-8"))
        return _dispatch_time(manifest["created"])
    except (FileNotFoundError, KeyError, TypeError, ValueError):
        return datetime.fromtimestamp(folder.stat().st_mtime, TZ)


def retry_pending_batch(
    config: CaptureConfig, batch_id: str, *, dry_run: bool
) -> tuple[Literal["cooldown", "retry", "dead_letter"], int]:
    """Decide the next dispatch for a batch, persisting it unless previewing."""
    folder = config.inbox / batch_id
    file = folder / "dispatch.json"
    moment = datetime.now(TZ)
    try:
        dispatch = json.loads(file.read_text(encoding="utf-8"))
    except FileNotFoundError:
        attempts, last_emitted_at, closed = 1, _legacy_dispatch_time(folder), False
    else:
        attempts = dispatch["attempts"]
        last_emitted_at = _dispatch_time(dispatch["last_emitted_at"])
        closed = dispatch["status"] == "dead_letter"

    if not closed and moment - last_emitted_at < timedelta(
        minutes=config.budget.retry_cooldown_minutes
    ):
        return "cooldown", attempts
    if closed or attempts >= config.budget.max_dispatch_attempts:
        if not dry_run:
            _save_dispatch(file, attempts, last_emitted_at, dead_letter=True)
            _atomic_text(
                folder / RESULT_FILE,
                f"# 批次 {batch_id} 整理失败（超过重试上限）\n\n"
                f"已派发 {attempts} 次仍未收到整理结果，停止自动重派；原始摘要保留供排查。\n",
            )
        return "dead_letter", attempts
    if not dry_run:
        _save_dispatch(file, attempts + 1, moment)
    return "retry", attempts + 1


def _candidates(config: CaptureConfig, states: dict[str, FileState], now: float) -> list[Path]:
    earliest = datetime.combine(config.start_date, datetime.min.time(), TZ).timestamp()
    idle_before = now - config.budget.idle_minutes * 60
    found: list[tuple[float, Path]] = []
    seen_files: set[Path] = set()
    for source, folder in config.sources.items():
        if _is_agy_source(source):
            files: list[Path] = []
            for scan_root, _ in _agy_roots(folder):
                if scan_root.is_dir():
                    files.extend(scan_root.glob("*/.system_generated/logs/transcript.jsonl"))
        else:
            if not folder.is_dir():
                continue
            files = list(folder.rglob("*.jsonl"))
        for file in files:
            if not file.is_file() or file in seen_files:
                continue
            seen_files.add(file)
            if source == "claude" and "subagents" in file.parts:
                continue
            stat = file.stat()
            if not earliest <= stat.st_mtime <= idle_before:
                continue
            state = states.get(str(file))
            if state and (state.skip or state.offset >= stat.st_size):
                continue
            found.append((stat.st_mtime, file))
    return [file for _, file in sorted(found)]


def _source_of(file: Path, config: CaptureConfig) -> str:
    matches: list[tuple[str, Path]] = []
    for name, folder in config.sources.items():
        if _is_agy_source(name):
            for scan_root, _ in _agy_roots(folder):
                if scan_root in file.parents:
                    matches.append((name, scan_root))
        elif folder in file.parents:
            matches.append((name, folder))
    return max(matches, key=lambda item: len(item[1].parts))[0]


def scan(
    config: CaptureConfig, *, now: datetime | None = None, dry_run: bool = False
) -> ScanResult:
    """Read the next budgeted batch of allowed sessions into the inbox."""
    moment = now or datetime.now(TZ)
    result = ScanResult(pending=pending_batches(config))
    if len(result.pending) >= config.budget.max_pending_batches:
        return result
    states = _load_state(config)
    budget = config.budget
    room = budget.max_chars_per_batch
    moved: dict[str, FileState] = {}
    agy_meta: dict[str, AgyMeta] = {}
    for src_name, src_folder in config.sources.items():
        if _is_agy_source(src_name):
            agy_meta.update(_load_agy_metadata(src_folder))
    scrubber = _scrubber_for(config)
    candidates = _candidates(config, states, moment.timestamp())
    for index, file in enumerate(candidates):
        if room <= 0 or len(result.parts) >= budget.max_sessions_per_batch:
            result.remaining = len(candidates) - index
            break
        raw_source = _source_of(file, config)
        source = "agy" if _is_agy_source(raw_source) else raw_source
        key = str(file)
        state = states.get(key, FileState())
        if source == "agy":
            conv_id = state.session_id or _agy_conversation_id(file)
            meta = agy_meta.get(conv_id)
            if meta is not None and meta.is_subagent:
                seed = FileState(
                    state.offset, conv_id, meta.cwd or state.cwd, state.branch, state.skip
                )
                moved[key] = _mark_skipped(file, seed, "subagent", result)
                continue
            cwd = (meta.cwd if meta is not None and meta.cwd else "") or state.cwd
            if not cwd:
                seed = FileState(state.offset, conv_id, "", state.branch, state.skip)
                moved[key] = _mark_skipped(file, seed, "no-workspace", result)
                continue
            state = FileState(state.offset, conv_id, cwd, state.branch, state.skip)
        if state.cwd and not project_for(state.cwd, config):
            moved[key] = _mark_skipped(file, state, "not-allowed", result)
            continue
        part, cursor = _read_part(
            source, file, state, config, min(room, budget.max_chars_per_session)
        )
        if cursor.skip:
            moved[key] = _mark_skipped(file, cursor, cursor.skip, result)
            continue
        # Which folder a session ran in is only known once a turn has been read.
        if cursor.cwd and not project_for(cursor.cwd, config):
            moved[key] = _mark_skipped(file, cursor, "not-allowed", result)
            continue
        if part is None:
            moved[key] = cursor
            continue
        whole = state.offset == 0 and cursor.offset >= file.stat().st_size
        if whole and part.user_chars < budget.min_user_chars:
            moved[key] = _mark_skipped(file, cursor, "too-short", result)
            continue
        part.text = scrubber.text(part.text)
        result.parts.append(part)
        moved[key] = cursor
        room -= len(part.text)
    if dry_run:
        return result
    if result.parts:
        result.batch_id = moment.strftime("%Y%m%d-%H%M%S")
        _write_batch(config, result.batch_id, result.parts, moment, scrubber=scrubber)
    states.update(moved)
    if moved:
        config.root.mkdir(parents=True, exist_ok=True)
        _save_state(config, states)
    return result


def _mark_skipped(file: Path, cursor: FileState, reason: str, result: ScanResult) -> FileState:
    result.skipped[reason] = result.skipped.get(reason, 0) + 1
    size = file.stat().st_size
    return FileState(max(cursor.offset, size), cursor.session_id, cursor.cwd, cursor.branch,
                     reason)


def _write_batch(
    config: CaptureConfig,
    batch_id: str,
    parts: list[Part],
    now: datetime,
    *,
    scrubber: Scrubber | None = None,
) -> None:
    folder = config.inbox / batch_id
    tmp = config.inbox / f".{batch_id}.tmp"
    tmp.mkdir(parents=True, exist_ok=True)
    active_scrubber = scrubber or _scrubber_for(config)
    entries = []
    for number, part in enumerate(parts, start=1):
        name = f"{number:02d}-{part.source}-{part.info.session_id[:8] or 'unknown'}.md"
        clean_text = active_scrubber.text(part.text)
        part.text = clean_text
        header = {
            "source": part.source,
            "session": part.info.session_id,
            "project": part.project,
            "cwd": part.info.cwd,
            "branch": part.info.branch,
            "from": _stamp(part.first),
            "to": _stamp(part.last),
            "file": str(part.file),
            "bytes": f"{part.start}-{part.end}",
        }
        body = "---\n" + yaml.safe_dump(header, allow_unicode=True, sort_keys=False) + "---\n\n"
        (tmp / name).write_text(body + clean_text + "\n", encoding="utf-8")
        entries.append({**header, "digest": name, "chars": len(clean_text)})
    manifest = {"batch": batch_id, "created": now.isoformat(timespec="seconds"), "parts": entries}
    (tmp / "manifest.json").write_text(json.dumps(manifest, ensure_ascii=False, indent=1),
                                       encoding="utf-8")
    _save_dispatch(tmp / "dispatch.json", 1, now)
    tmp.rename(folder)
