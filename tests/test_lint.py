"""Read-only lint coverage using synthetic vaults, without external services."""

from __future__ import annotations

import json
from types import SimpleNamespace
from typing import TYPE_CHECKING, Any
from unittest.mock import patch

import pytest
import yaml
from click.testing import CliRunner

from agents.cli import cli
from agents.utils import VAULT_ENTRY_DIRS
from kg.interfaces.cli.commands.lint import lint_vault

if TYPE_CHECKING:
    from pathlib import Path


def _write(vault: Path, relative: str, text: str) -> Path:
    path = vault / relative
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text, encoding="utf-8")
    return path


def _entry(vault: Path, relative: str = "01-Principles/demo.md", **fields: Any) -> Path:
    metadata = {"id": "ke-demo", "title": "示例条目", **fields}
    text = f"---\n{yaml.safe_dump(metadata, allow_unicode=True)}---\n正文\n"
    return _write(vault, relative, text)


def test_scans_every_entry_directory_recursively_and_ignores_other_files(tmp_path: Path) -> None:
    for number, directory in enumerate(VAULT_ENTRY_DIRS):
        _entry(tmp_path, f"{directory}/nested/deep/entry.md", id=f"ke-{number}")
        _write(tmp_path, f"{directory}/ignored.txt", "---\nbroken: [\n---\n")
    for directory in ("00-Index", "Templates", "Assets", "other"):
        _write(tmp_path, f"{directory}/ignored.md", "---\nbroken: [\n---\n")
    _write(tmp_path, "root.md", "---\nbroken: [\n---\n")
    (tmp_path / VAULT_ENTRY_DIRS[0] / "directory.md").mkdir()

    assert lint_vault(tmp_path) == {
        "checked": len(VAULT_ENTRY_DIRS), "errors": 0, "warnings": 0, "issues": [],
    }


def test_empty_vault_has_no_issues(tmp_path: Path) -> None:
    assert lint_vault(tmp_path) == {"checked": 0, "errors": 0, "warnings": 0, "issues": []}


@pytest.mark.parametrize("text", [
    "# 只有正文\n",
    "---\n---\n正文\n",
    "---\nid: null\ntitle: ''\n---\n",
    "---\nid: '  '\ntitle: '  '\n---\n",
    "---\nid: [demo]\ntitle: {name: demo}\n---\n",
    "---\nid: 429\ntitle: 429\n---\n",
])
def test_missing_or_empty_required_fields_are_warnings(tmp_path: Path, text: str) -> None:
    _write(tmp_path, "01-Principles/demo.md", text)
    report = lint_vault(tmp_path)

    assert report["checked"] == 1
    assert report["errors"] == 0
    assert report["warnings"] == 2
    assert report["issues"] == [
        {"path": "01-Principles/demo.md", "code": f"missing_{field}",
         "severity": "warning", "message": f"缺少非空的 {field}"}
        for field in ("id", "title")
    ]


@pytest.mark.parametrize("text", [
    "---\nid: [unclosed\n---\n",
    "---\nid: demo\n",
    "---\n- list\n---\n",
    "---\n429\n---\n",
    "---\nid: *unknown\n---\n",
    "---\nid: !!python/object:demo {}\n---\n",
])
def test_invalid_yaml_is_reported_without_stopping_scan(tmp_path: Path, text: str) -> None:
    _write(tmp_path, "01-Principles/broken.md", text)
    _entry(tmp_path, "02-Patterns/valid.md")

    report = lint_vault(tmp_path)

    assert (report["checked"], report["errors"], report["warnings"]) == (2, 1, 0)
    assert report["issues"][0]["code"] == "yaml_parse_error"
    assert report["issues"][0]["path"] == "01-Principles/broken.md"
    assert report["issues"][0]["severity"] == "error"


def test_undecodable_utf8_anywhere_in_file_is_parse_error(tmp_path: Path) -> None:
    path = _entry(tmp_path)
    path.write_bytes(path.read_bytes() + b"\xff")

    report = lint_vault(tmp_path)

    assert report["errors"] == 1
    assert report["warnings"] == 0
    assert report["issues"][0]["code"] == "yaml_parse_error"


def test_bom_crlf_and_yaml_end_marker_are_supported(tmp_path: Path) -> None:
    _write(tmp_path, "01-Principles/demo.md",
           "\ufeff---\r\nid: ke-demo\r\ntitle: 示例\r\n...\r\n正文: [\r\n")

    assert lint_vault(tmp_path)["issues"] == []


def test_indented_delimiters_inside_yaml_block_scalars_are_not_boundaries(tmp_path: Path) -> None:
    _write(tmp_path, "01-Principles/demo.md",
           "---\nid: ke-demo\ntitle: |\n  ---\n  ...\nstatus: 429\n---\n正文\n")

    report = lint_vault(tmp_path)

    assert report["errors"] == 1
    assert report["warnings"] == 0
    assert report["issues"][0]["code"] == "invalid_status"


def test_duplicate_ids_report_all_affected_paths_across_directories(tmp_path: Path) -> None:
    paths = ["01-Principles/a.md", "07-Projects/nested/b.md", "11-Experiments/c.md"]
    for path in paths:
        _entry(tmp_path, path)
    _entry(tmp_path, "10-Experience/unique.md", id="ke-unique")

    report = lint_vault(tmp_path)

    assert report["errors"] == 3
    assert report["warnings"] == 0
    assert [issue["path"] for issue in report["issues"]] == paths
    assert all(issue["code"] == "duplicate_id" for issue in report["issues"])


@pytest.mark.parametrize(("entry_type", "statuses"), [
    ("project", ["active", "paused", "completed", "archived"]),
    ("experiment", ["idea", "planned", "trying", "concluded", "dropped"]),
    ("experience", ["draft", "review", "validated", "published", "outdated", "superseded"]),
    ("principle", ["draft", "review", "validated", "outdated", "superseded",
                   "published", "active", "archived"]),
    ("unknown", ["draft", "review", "validated", "outdated", "superseded",
                 "published", "active", "archived"]),
])
def test_type_specific_allowed_statuses(
    tmp_path: Path, entry_type: str, statuses: list[str],
) -> None:
    for number, status in enumerate(statuses):
        _entry(tmp_path, f"01-Principles/{number}.md", id=f"ke-{number}",
               type=entry_type, status=status)

    assert lint_vault(tmp_path)["issues"] == []


@pytest.mark.parametrize(("entry_type", "status"), [
    ("project", "draft"), ("project", "trying"),
    ("experiment", "active"), ("experiment", "draft"),
    ("experience", "active"), ("experience", "archived"),
    ("principle", "paused"), ("unknown", "trying"),
    ("project", "Active"), ("project", " active "),
    ("principle", ""), ("principle", "429"),
])
def test_statuses_outside_type_allowlist_are_errors(
    tmp_path: Path, entry_type: str, status: str,
) -> None:
    _entry(tmp_path, type=entry_type, status=status)

    report = lint_vault(tmp_path)

    assert report["errors"] == 1
    assert report["issues"][0]["code"] == "invalid_status"


@pytest.mark.parametrize("entry_type", ["project", "experiment", "experience", "principle"])
@pytest.mark.parametrize("status", [429, 0, 0.5, True, False, None, [], {}, ["active"]])
def test_non_string_status_including_numeric_429_is_an_error(
    tmp_path: Path, entry_type: str, status: Any,
) -> None:
    _entry(tmp_path, type=entry_type, status=status)

    report = lint_vault(tmp_path)

    assert report["errors"] == 1
    assert report["warnings"] == 0
    assert report["issues"][0]["code"] == "invalid_status"


@pytest.mark.parametrize("entry_type", [None, 429, [], {}])
def test_non_string_type_uses_default_statuses(tmp_path: Path, entry_type: Any) -> None:
    _entry(tmp_path, type=entry_type, status="active")

    assert lint_vault(tmp_path)["issues"] == []


@pytest.mark.parametrize("confidence", [0, 1, 0.0, 1.0, 0.5, None, "", "  "])
def test_confidence_accepts_numbers_in_closed_interval_and_blank(
    tmp_path: Path, confidence: Any,
) -> None:
    _entry(tmp_path, confidence=confidence)

    assert lint_vault(tmp_path)["issues"] == []


@pytest.mark.parametrize("confidence", ["0.5", "0.95", "1"])
def test_quoted_numeric_confidence_is_a_warning(tmp_path: Path, confidence: str) -> None:
    _entry(tmp_path, confidence=confidence)

    report = lint_vault(tmp_path)

    assert report["errors"] == 0
    assert report["warnings"] == 1
    assert report["issues"][0]["code"] == "quoted_confidence"


@pytest.mark.parametrize("confidence", [
    True, False, -0.1, 1.1, 429, "429", "high", [], {},
    float("nan"), float("inf"), float("-inf"),
])
def test_invalid_confidence_is_an_error(tmp_path: Path, confidence: Any) -> None:
    _entry(tmp_path, confidence=confidence)

    report = lint_vault(tmp_path)

    assert report["errors"] == 1
    assert report["warnings"] == 0
    assert report["issues"][0]["code"] == "invalid_confidence"


@pytest.mark.parametrize("supersedes", ["ke-target", ["ke-target", "ke-source"]])
def test_supersedes_resolves_forward_and_self_references(tmp_path: Path, supersedes: Any) -> None:
    _entry(tmp_path, "01-Principles/source.md", id="ke-source", supersedes=supersedes)
    _entry(tmp_path, "11-Experiments/target.md", id="ke-target")

    assert lint_vault(tmp_path)["issues"] == []


@pytest.mark.parametrize(("supersedes", "missing"), [
    ("ke-missing", ["ke-missing"]),
    ("429", ["429"]),
    (["ke-present", "ke-missing", "ke-other"], ["ke-missing", "ke-other"]),
])
def test_broken_supersedes_reports_each_missing_id(
    tmp_path: Path, supersedes: Any, missing: list[str],
) -> None:
    _entry(tmp_path, supersedes=supersedes)
    _entry(tmp_path, "02-Patterns/present.md", id="ke-present")

    report = lint_vault(tmp_path)

    assert report["errors"] == 0
    assert report["warnings"] == len(missing)
    assert all(issue["code"] == "broken_supersedes" for issue in report["issues"])
    assert all(issue["path"] == "01-Principles/demo.md" for issue in report["issues"])
    assert all(any(target in issue["message"] for issue in report["issues"]) for target in missing)


@pytest.mark.parametrize("supersedes", [
    None, "", "  ", [], 429, False, {}, [None, "", " ", 429, {}],
])
def test_supersedes_ignores_empty_and_non_reference_values(tmp_path: Path, supersedes: Any) -> None:
    _entry(tmp_path, supersedes=supersedes)

    assert lint_vault(tmp_path)["issues"] == []


def test_reference_to_unparseable_entry_remains_broken(tmp_path: Path) -> None:
    _entry(tmp_path, supersedes="ke-broken")
    _write(tmp_path, "02-Patterns/broken.md", "---\nid: ke-broken\ntitle: [\n---\n")

    report = lint_vault(tmp_path)

    assert (report["checked"], report["errors"], report["warnings"]) == (2, 1, 1)
    assert {issue["code"] for issue in report["issues"]} == {
        "yaml_parse_error", "broken_supersedes",
    }


@pytest.mark.parametrize("no_fail", [False, True])
def test_json_cli_schema_exit_code_determinism_and_read_only(tmp_path: Path, no_fail: bool) -> None:
    _entry(tmp_path, status=429, supersedes="ke-missing")
    _write(tmp_path, "02-Patterns/no-metadata.md", "# 普通文本\n")
    before = {path.relative_to(tmp_path): (path.read_bytes(), path.stat().st_mtime_ns)
              for path in tmp_path.rglob("*") if path.is_file()}
    args = ["lint", "--vault", str(tmp_path), "--json"]
    if no_fail:
        args.append("--no-fail")
    runner = CliRunner()
    with patch("kg.interfaces.cli.commands.lint.load_config") as config:
        result = runner.invoke(cli, args)
        second = runner.invoke(cli, args)
    config.assert_not_called()

    assert result.exit_code == (0 if no_fail else 1), result.output
    report = json.loads(result.output)
    assert set(report) == {"checked", "errors", "warnings", "issues"}
    assert (report["checked"], report["errors"], report["warnings"]) == (2, 1, 3)
    assert all(set(issue) == {"path", "code", "severity", "message"}
               for issue in report["issues"])
    assert result.output == second.output
    assert {path.relative_to(tmp_path): (path.read_bytes(), path.stat().st_mtime_ns)
            for path in tmp_path.rglob("*") if path.is_file()} == before
    assert {path.relative_to(tmp_path) for path in tmp_path.rglob("*")} == {
        *before, *(path.parent for path in before),
    }


@pytest.mark.parametrize("warnings_only", [False, True])
def test_json_cli_succeeds_without_errors(tmp_path: Path, warnings_only: bool) -> None:
    if warnings_only:
        _write(tmp_path, "01-Principles/demo.md", "# 普通文本\n")
    else:
        _entry(tmp_path)

    result = CliRunner().invoke(cli, ["lint", "--vault", str(tmp_path), "--json"])

    assert result.exit_code == 0, result.output
    assert json.loads(result.output)["warnings"] == (2 if warnings_only else 0)


def test_human_output_groups_severity_then_code_and_escapes_markup(tmp_path: Path) -> None:
    _entry(tmp_path, "01-Principles/[demo].md", status=429, confidence=True,
           supersedes=["ke-missing", "ke-other"])
    _write(tmp_path, "02-Patterns/blank.md", "正文\n")

    result = CliRunner().invoke(cli, ["lint", "--vault", str(tmp_path)])

    assert result.exit_code == 1, result.output
    assert "检查完成: 2 个文件，2 个错误，4 个警告" in result.output
    headers = ["错误 / invalid_confidence", "错误 / invalid_status",
               "警告 / broken_supersedes", "警告 / missing_id", "警告 / missing_title"]
    positions = [result.output.index(header) for header in headers]
    assert positions == sorted(positions)
    assert all(result.output.count(header) == 1 for header in headers)
    assert "01-Principles/[demo].md" in result.output
    assert "ke-missing" in result.output
    assert "ke-other" in result.output


def test_default_vault_comes_from_config(tmp_path: Path) -> None:
    _entry(tmp_path)

    with patch("kg.interfaces.cli.commands.lint.load_config",
               return_value=SimpleNamespace(vault_path=tmp_path)) as config:
        result = CliRunner().invoke(cli, ["lint", "--json"])

    config.assert_called_once_with()
    assert result.exit_code == 0, result.output
    assert json.loads(result.output) == {
        "checked": 1, "errors": 0, "warnings": 0, "issues": [],
    }


def test_missing_default_config_reports_chinese_error_without_traceback() -> None:
    with patch("kg.interfaces.cli.commands.lint.load_config",
               side_effect=FileNotFoundError("找不到 config.yaml")):
        result = CliRunner().invoke(cli, ["lint"])

    assert result.exit_code == 1
    assert "配置错误: 找不到 config.yaml" in result.output


def test_lint_help_is_registered_and_chinese() -> None:
    result = CliRunner().invoke(cli, ["lint", "--help"])

    assert result.exit_code == 0
    for text in ("只读检查", "--vault", "--json", "--no-fail", "知识库根目录"):
        assert text in result.output
