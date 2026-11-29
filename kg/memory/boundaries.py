"""Trust-boundary configuration and fail-closed path/scope isolation for atomic memories.

Configuration lives at `<vault>/.kg/memory/boundaries.yaml` (gitignored).
If the file is absent, an empty config is returned so all cwd resolutions fail closed (`None`).
"""

from __future__ import annotations

import os
import re
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

import yaml

from kg.memory.model import BoundaryViolationError

_BOUNDARY_NAME_RE = re.compile(r"^[a-z0-9][a-z0-9_-]{0,63}$")
_PROJECT_SLUG_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$")


@dataclass(frozen=True)
class BoundaryRoot:
    path: Path
    container: bool = False
    exact: bool = False
    raw_path: Path | None = None


@dataclass(frozen=True)
class BoundaryPolicy:
    name: str
    roots: tuple[BoundaryRoot, ...]
    exportable: bool
    allow_write: bool = True
    allow_l0: bool = True


@dataclass(frozen=True)
class BoundariesConfig:
    boundaries: dict[str, BoundaryPolicy] = field(default_factory=dict)
    deny: tuple[Path, ...] = ()
    deny_raw: tuple[Path, ...] = ()
    source_path: Path | None = None


@dataclass(frozen=True)
class BoundaryMatch:
    boundary: str
    project: str | None
    exportable: bool
    allow_write: bool
    allow_l0: bool


def boundaries_config_path(vault: Path) -> Path:
    return Path(vault) / ".kg" / "memory" / "boundaries.yaml"


def _expand_paths(raw: str | None) -> tuple[Path, Path]:
    if not raw or not isinstance(raw, str) or not raw.strip():
        raise ValueError('边界配置里有空路径；主目录要写成带引号的 "~"')
    expanded = Path(os.path.expanduser(raw.strip()))
    return expanded.resolve(), expanded


def _parse_root(item: Any) -> BoundaryRoot:
    if isinstance(item, str):
        resolved, expanded = _expand_paths(item)
        return BoundaryRoot(path=resolved, container=False, exact=False, raw_path=expanded)
    if isinstance(item, dict):
        resolved, expanded = _expand_paths(item.get("path"))
        container = bool(item.get("container", False))
        exact = bool(item.get("exact", False))
        if container and exact:
            raise ValueError(f"边界目录 {resolved} 不能同时设置 container=true 和 exact=true")
        return BoundaryRoot(path=resolved, container=container, exact=exact, raw_path=expanded)
    raise ValueError(f"无效的边界目录配置：{item!r}")


def parse_boundaries_config(
    raw: dict[str, Any] | None,
    *,
    source_path: Path | None = None,
) -> BoundariesConfig:
    """Validate and construct a `BoundariesConfig` from a parsed YAML dictionary."""
    if not raw:
        return BoundariesConfig(boundaries={}, deny=(), deny_raw=(), source_path=source_path)
    if not isinstance(raw, dict):
        raise ValueError("boundaries.yaml 顶层必须是映射对象")

    raw_boundaries = raw.get("boundaries") or {}
    if not isinstance(raw_boundaries, dict):
        raise ValueError("boundaries.yaml 中的 boundaries 必须是映射对象")

    policies: dict[str, BoundaryPolicy] = {}
    seen_root_owners: dict[Path, str] = {}

    for name_obj, spec in raw_boundaries.items():
        name = str(name_obj).strip()
        if not _BOUNDARY_NAME_RE.match(name):
            raise ValueError(f"无效的边界名称：{name!r}（仅允许小写字母、数字、-、_）")
        if spec is None:
            spec = {}
        if not isinstance(spec, dict):
            raise ValueError(f"边界 {name} 的配置必须是映射对象")

        raw_roots = spec.get("roots") or []
        if not isinstance(raw_roots, list):
            raise ValueError(f"边界 {name} 的 roots 必须是列表")
        roots = tuple(_parse_root(item) for item in raw_roots)

        for root in roots:
            owner = seen_root_owners.get(root.path)
            if owner is not None and owner != name:
                raise ValueError(
                    f"边界配置冲突：目录 {root.path} 同时声明在 {owner!r} 与 {name!r} 中"
                )
            seen_root_owners[root.path] = name

        default_exportable = name != "work"
        exportable = bool(spec.get("exportable", default_exportable))
        allow_write = bool(spec.get("allow_write", True))
        allow_l0 = bool(spec.get("allow_l0", True))

        policies[name] = BoundaryPolicy(
            name=name,
            roots=roots,
            exportable=exportable,
            allow_write=allow_write,
            allow_l0=allow_l0,
        )

    raw_deny = raw.get("deny") or []
    if not isinstance(raw_deny, list):
        raise ValueError("boundaries.yaml 中的 deny 必须是列表")
    deny_resolved: list[Path] = []
    deny_expanded: list[Path] = []
    for entry in raw_deny:
        resolved, expanded = _expand_paths(entry if isinstance(entry, str) else None)
        deny_resolved.append(resolved)
        deny_expanded.append(expanded)

    return BoundariesConfig(
        boundaries=policies,
        deny=tuple(deny_resolved),
        deny_raw=tuple(deny_expanded),
        source_path=source_path,
    )


def load_boundaries_config(vault: Path) -> BoundariesConfig:
    """Load `<vault>/.kg/memory/boundaries.yaml`.

    If the file does not exist, returns an empty config that fails closed (`resolve_cwd -> None`).
    """
    file = boundaries_config_path(vault)
    if not file.exists():
        return BoundariesConfig(boundaries={}, deny=(), deny_raw=(), source_path=file)
    raw = yaml.safe_load(file.read_text(encoding="utf-8"))
    return parse_boundaries_config(raw, source_path=file)


def _within(path: Path, root: Path) -> bool:
    return path == root or root in path.parents


def resolve_cwd(cwd: Path | str, config: BoundariesConfig) -> BoundaryMatch | None:
    """Resolve `cwd` to a `BoundaryMatch`, or `None` when denied/unmatched (fail-closed)."""
    if not cwd or not config.boundaries:
        return None
    raw_str = str(cwd).strip()
    if not raw_str:
        return None
    path = Path(os.path.expanduser(raw_str)).resolve()

    if any(_within(path, denied) for denied in config.deny):
        return None

    best_policy: BoundaryPolicy | None = None
    best_root: BoundaryRoot | None = None
    best_rank: tuple[int, int] = (-1, -1)

    for policy in config.boundaries.values():
        for root in policy.roots:
            matched = (path == root.path) if root.exact else _within(path, root.path)
            if not matched:
                continue
            rank = (len(root.path.parts), 1 if root.exact else 0)
            if rank > best_rank:
                best_rank = rank
                best_policy = policy
                best_root = root

    if best_policy is None or best_root is None:
        return None

    if best_root.exact:
        project: str | None = None
    elif best_root.container:
        project = path.relative_to(best_root.path).parts[0] if path != best_root.path else None
    else:
        project = best_root.path.name or None

    return BoundaryMatch(
        boundary=best_policy.name,
        project=project,
        exportable=best_policy.exportable,
        allow_write=best_policy.allow_write,
        allow_l0=best_policy.allow_l0,
    )


def default_scope(match: BoundaryMatch) -> str:
    """Default storage scope for a resolved boundary match."""
    if match.project:
        return f"project:{match.project}"
    return f"boundary:{match.boundary}"


def validate_scope(scope: str, match: BoundaryMatch | None) -> tuple[str, str | None]:
    """Validate `scope` against the caller's `BoundaryMatch`.

    Returns `(canonical_scope, project_slug)`. Raises `BoundaryViolationError` when
    `match` is `None` (fail-closed) or when `scope` attempts to cross boundaries.
    """
    if match is None:
        raise BoundaryViolationError("当前目录未命中任何已配置的信任边界，已拒绝访问")

    cleaned = scope.strip() if isinstance(scope, str) else ""
    if not cleaned:
        raise BoundaryViolationError("scope 不能为空")

    if cleaned == "global":
        if match.boundary != "personal":
            raise BoundaryViolationError(
                f"跨边界访问被拒绝：边界 {match.boundary!r} 不允许使用 scope='global'"
            )
        return ("boundary:personal", None)

    if cleaned.startswith("boundary:"):
        target = cleaned.split(":", 1)[1].strip()
        if not target or target != match.boundary:
            raise BoundaryViolationError(
                f"跨边界访问被拒绝：当前边界为 {match.boundary!r}，不能访问 {cleaned!r}"
            )
        return (f"boundary:{match.boundary}", None)

    if cleaned.startswith("project:"):
        slug = cleaned.split(":", 1)[1].strip()
        if not slug or not _PROJECT_SLUG_RE.match(slug):
            raise BoundaryViolationError(f"无效的项目作用域：{cleaned!r}")
        return (f"project:{slug}", slug)

    raise BoundaryViolationError(
        f"无效的 scope：{cleaned!r}；仅允许 boundary:<name>、project:<slug> 或 personal 下的 global"
    )
