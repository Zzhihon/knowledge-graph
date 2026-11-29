"""Read-only validation of knowledge entry frontmatter for `kg lint`."""

from __future__ import annotations

import json
from typing import TYPE_CHECKING, Any, TypedDict

import click
import yaml

from agents.utils import VAULT_ENTRY_DIRS
from kg.infrastructure.config.loader import load_config

if TYPE_CHECKING:
    from pathlib import Path

    from rich.console import Console

_DEFAULT_STATUSES = {
    "draft", "review", "validated", "outdated", "superseded", "published", "active", "archived",
}
_TYPE_STATUSES = {
    "project": {"active", "paused", "completed", "archived"},
    "experiment": {"idea", "planned", "trying", "concluded", "dropped"},
    "experience": {"draft", "review", "validated", "published", "outdated", "superseded"},
}


class LintIssue(TypedDict):
    path: str
    code: str
    severity: str
    message: str


class LintReport(TypedDict):
    checked: int
    errors: int
    warnings: int
    issues: list[LintIssue]


def _read_metadata(path: Path) -> dict[str, Any]:
    text = path.read_text(encoding="utf-8-sig")
    lines = text.splitlines()
    if not lines or lines[0].rstrip() != "---":
        return {}
    end = next(
        (i for i in range(1, len(lines)) if lines[i].rstrip() in {"---", "..."}),
        None,
    )
    if end is None:
        raise ValueError("YAML frontmatter 缺少结束分隔符")
    metadata = yaml.safe_load("\n".join(lines[1:end]))
    if metadata is None:
        return {}
    if not isinstance(metadata, dict):
        raise ValueError("YAML frontmatter 必须是键值映射")
    return metadata


def lint_vault(vault: Path) -> LintReport:
    """Scan all entry directories without changing files or loading an index."""
    issues: list[LintIssue] = []
    ids: dict[str, list[str]] = {}
    references: list[tuple[str, str]] = []
    checked = 0

    def add(path: str, code: str, severity: str, message: str) -> None:
        issues.append({"path": path, "code": code, "severity": severity, "message": message})

    for directory in VAULT_ENTRY_DIRS:
        root = vault / directory
        if not root.is_dir():
            continue
        for file in sorted(root.rglob("*.md")):
            if not file.is_file():
                continue
            checked += 1
            path = file.relative_to(vault).as_posix()
            try:
                metadata = _read_metadata(file)
            except (UnicodeError, yaml.YAMLError, ValueError) as exc:
                add(path, "yaml_parse_error", "error", f"无法解析 YAML frontmatter 或 UTF-8: {exc}")
                continue

            for field in ("id", "title"):
                value = metadata.get(field)
                if not isinstance(value, str) or not value.strip():
                    add(path, f"missing_{field}", "warning", f"缺少非空的 {field}")
            entry_id = metadata.get("id")
            if isinstance(entry_id, str) and entry_id.strip():
                ids.setdefault(entry_id, []).append(path)

            entry_type = metadata.get("type")
            allowed = (
                _TYPE_STATUSES.get(entry_type, _DEFAULT_STATUSES)
                if isinstance(entry_type, str) else _DEFAULT_STATUSES
            )
            if "status" in metadata:
                status = metadata["status"]
                if not isinstance(status, str) or status not in allowed:
                    add(path, "invalid_status", "error",
                        f"status 必须是: {', '.join(sorted(allowed))}")
            if "confidence" in metadata:
                confidence = metadata["confidence"]
                if confidence is None or (isinstance(confidence, str) and not confidence.strip()):
                    pass
                elif isinstance(confidence, str):
                    try:
                        parsed = float(confidence.strip())
                    except ValueError:
                        add(path, "invalid_confidence", "error",
                            "confidence 必须是 [0, 1] 内的非布尔数值")
                    else:
                        if 0 <= parsed <= 1 and parsed == parsed:
                            add(path, "quoted_confidence", "warning",
                                "confidence 写成了字符串，建议改为数值")
                        else:
                            add(path, "invalid_confidence", "error",
                                "confidence 必须是 [0, 1] 内的非布尔数值")
                elif (
                    isinstance(confidence, bool)
                    or not isinstance(confidence, int | float)
                    or not 0 <= confidence <= 1
                ):
                    add(path, "invalid_confidence", "error",
                        "confidence 必须是 [0, 1] 内的非布尔数值")

            supersedes = metadata.get("supersedes")
            targets = [supersedes] if isinstance(supersedes, str) else supersedes
            if isinstance(targets, list):
                references.extend(
                    (path, target) for target in targets
                    if isinstance(target, str) and target.strip()
                )

    for entry_id, paths in ids.items():
        if len(paths) > 1:
            for path in paths:
                add(path, "duplicate_id", "error", f"条目 id 重复: {entry_id}")
    for path, target in references:
        if target not in ids:
            add(path, "broken_supersedes", "warning", f"supersedes 引用的 id 不存在: {target}")

    issues.sort(key=lambda issue: (issue["path"], issue["code"], issue["message"]))
    return {
        "checked": checked,
        "errors": sum(issue["severity"] == "error" for issue in issues),
        "warnings": sum(issue["severity"] == "warning" for issue in issues),
        "issues": issues,
    }


def run_lint_command(
    *, vault: Path | None, as_json: bool, no_fail: bool, console: Console,
) -> None:
    """Render the lint report and fail only for errors unless requested otherwise."""
    if vault is None:
        try:
            vault = load_config().vault_path
        except FileNotFoundError as exc:
            raise click.ClickException(f"配置错误: {exc}") from exc
    report = lint_vault(vault)
    if as_json:
        click.echo(json.dumps(report, ensure_ascii=False))
    else:
        console.print(
            f"检查完成: {report['checked']} 个文件，"
            f"{report['errors']} 个错误，{report['warnings']} 个警告"
        )
        for severity, label in (("error", "错误"), ("warning", "警告")):
            codes = sorted({issue["code"] for issue in report["issues"]
                            if issue["severity"] == severity})
            for code in codes:
                console.print(f"\n{label} / {code}", style="bold")
                for issue in report["issues"]:
                    if issue["severity"] == severity and issue["code"] == code:
                        console.print(f"  {issue['path']}: {issue['message']}", markup=False)
    if report["errors"] and not no_fail:
        raise SystemExit(1)
