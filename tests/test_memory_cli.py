"""Click CliRunner tests for `kg.interfaces.cli.commands.memory` (`memory_group`)."""

from __future__ import annotations

import json
import subprocess
import sys
from typing import TYPE_CHECKING

import yaml
from click.testing import CliRunner

from kg.interfaces.cli.commands.memory import memory_group
from kg.memory.boundaries import boundaries_config_path
from kg.memory.service import MemoryService

if TYPE_CHECKING:
    from pathlib import Path


def _init_vault(tmp_path: Path) -> tuple[Path, Path, Path, Path]:
    vault = tmp_path / "vault"
    vault.mkdir()
    personal_root = tmp_path / "personal-projects"
    personal_repo = personal_root / "knowledge-graph"
    work_root = tmp_path / "work-repos"
    work_repo = work_root / "work-app"
    unknown = tmp_path / "unknown-dir"
    for d in (personal_repo, work_repo, unknown):
        d.mkdir(parents=True)

    cfg = {
        "boundaries": {
            "personal": {
                "exportable": True,
                "allow_write": True,
                "allow_l0": True,
                "roots": [{"path": str(personal_root), "container": True}],
            },
            "work": {
                "exportable": False,
                "allow_write": True,
                "allow_l0": True,
                "roots": [{"path": str(work_root), "container": True}],
            },
        },
        "deny": [],
    }
    cfg_path = boundaries_config_path(vault)
    cfg_path.parent.mkdir(parents=True, exist_ok=True)
    cfg_path.write_text(yaml.safe_dump(cfg, allow_unicode=True), encoding="utf-8")
    return vault, personal_repo, work_repo, unknown


def test_cli_full_lifecycle_add_recall_correct_forget_restore_l0_export_audit(
    tmp_path: Path,
) -> None:
    vault, personal_repo, work_repo, unknown = _init_vault(tmp_path)
    runner = CliRunner()

    # 1. Add L0 rule in personal repo.
    res_add = runner.invoke(
        memory_group,
        [
            "add",
            "合并 PR 前先跑远端测试",
            "--kind",
            "rule",
            "--cwd",
            str(personal_repo),
            "--key",
            "rule.pr.test",
            "--l0",
            "--pinned",
            "--vault",
            str(vault),
            "--json",
        ],
    )
    assert res_add.exit_code == 0, res_add.output
    added = json.loads(res_add.output)
    assert added["status"] == "active"
    assert added["tier"] == "L0"
    assert added["boundary"] == "personal"
    assert added["scope"] == "project:knowledge-graph"
    mem_id = added["id"]

    # 2. Recall finds it in personal_repo, NOT in work_repo.
    res_recall = runner.invoke(
        memory_group,
        ["recall", "远端测试", "--cwd", str(personal_repo), "--vault", str(vault), "--json"],
    )
    assert res_recall.exit_code == 0, res_recall.output
    hits = json.loads(res_recall.output)
    assert len(hits) == 1 and hits[0]["memory"]["id"] == mem_id

    res_work_recall = runner.invoke(
        memory_group,
        ["recall", "远端测试", "--cwd", str(work_repo), "--vault", str(vault), "--json"],
    )
    assert res_work_recall.exit_code == 0
    assert json.loads(res_work_recall.output) == []

    # 3. Unknown cwd fails closed with exit code 1.
    res_unknown = runner.invoke(
        memory_group,
        ["add", "不应该写入", "--kind", "fact", "--cwd", str(unknown), "--vault", str(vault)],
    )
    assert res_unknown.exit_code == 1

    # 4. Sensitive content fails with exit code 1.
    tok = "sk-" + "proj" + "A1b2C3d4E5f6G7h8I9j0"
    res_blocked = runner.invoke(
        memory_group,
        [
            "add",
            f"token {tok}",
            "--kind",
            "fact",
            "--cwd",
            str(personal_repo),
            "--vault",
            str(vault),
        ],
    )
    assert res_blocked.exit_code == 1

    # 5. Correct with CAS expected-version.
    res_corr = runner.invoke(
        memory_group,
        [
            "correct",
            mem_id,
            "合并 PR 前先跑远端测试并检查 ruff",
            "--expected-version",
            "1",
            "--vault",
            str(vault),
            "--json",
        ],
    )
    assert res_corr.exit_code == 0, res_corr.output
    v2 = json.loads(res_corr.output)
    assert v2["version"] == 2
    v2_id = v2["id"]

    # 6. L0 preview includes v2.
    res_l0 = runner.invoke(
        memory_group,
        ["l0-preview", "--cwd", str(personal_repo), "--vault", str(vault), "--json"],
    )
    assert res_l0.exit_code == 0, res_l0.output
    snap = json.loads(res_l0.output)
    assert len(snap["project_items"]) == 1
    assert snap["project_items"][0]["id"] == v2_id

    # 7. Forget (soft) -> restore -> forget (hard).
    res_fsoft = runner.invoke(
        memory_group,
        ["forget", v2_id, "--reason", "temp", "--vault", str(vault), "--json"],
    )
    assert res_fsoft.exit_code == 0
    assert json.loads(res_fsoft.output)["status"] == "suppressed"

    res_restore = runner.invoke(
        memory_group,
        ["restore", v2_id, "--vault", str(vault), "--json"],
    )
    assert res_restore.exit_code == 0
    assert json.loads(res_restore.output)["status"] == "active"

    # 8. Export view writes under .kg/memory/view/ and skips work boundary.
    runner.invoke(
        memory_group,
        ["add", "工作边界记录", "--kind", "fact", "--cwd", str(work_repo), "--vault", str(vault)],
    )
    res_exp = runner.invoke(
        memory_group,
        ["export-view", "--vault", str(vault), "--json"],
    )
    assert res_exp.exit_code == 0, res_exp.output
    exported_files = json.loads(res_exp.output)["files"]
    assert len(exported_files) == 1
    assert exported_files[0].endswith("personal.md")

    # 9. Audit log contains recorded events.
    res_audit = runner.invoke(
        memory_group,
        ["audit", "--vault", str(vault), "--json"],
    )
    assert res_audit.exit_code == 0
    actions = {ev["action"] for ev in json.loads(res_audit.output)}
    assert {"add", "correct", "forget_soft", "restore"}.issubset(actions)


def test_cli_review_confirm_reject_and_import_dry_run_then_apply(tmp_path: Path) -> None:
    vault, personal_repo, _, _ = _init_vault(tmp_path)
    runner = CliRunner()

    # Prepare native Claude and Codex files.
    claude_dir = tmp_path / "claude_projects"
    encoded = str(personal_repo.resolve()).replace("/", "-")
    mem_dir = claude_dir / encoded / "memory"
    mem_dir.mkdir(parents=True)
    (mem_dir / "MEMORY.md").write_text("- index\n", encoding="utf-8")
    (mem_dir / "rule1.md").write_text(
        "---\ntype: feedback\n---\n用 .venv/bin/pytest\n", encoding="utf-8"
    )

    codex_dir = tmp_path / "codex_memories"
    codex_dir.mkdir(parents=True)
    (codex_dir / "MEMORY.md").write_text("- 输出尽量精简\n", encoding="utf-8")

    # Default import is dry-run: zero DB created!
    res_dry = runner.invoke(
        memory_group,
        [
            "import",
            "--source",
            "all",
            "--claude-dir",
            str(claude_dir),
            "--codex-dir",
            str(codex_dir),
            "--vault",
            str(vault),
            "--json",
        ],
    )
    assert res_dry.exit_code == 0, res_dry.output
    dry_data = json.loads(res_dry.output)
    assert dry_data["dry_run"] is True
    assert dry_data["counts"]["to_import"] == 2
    assert not (vault / ".kg" / "memory" / "memory.db").exists()

    # Apply import writes candidate items.
    res_apply = runner.invoke(
        memory_group,
        [
            "import",
            "--source",
            "all",
            "--apply",
            "--claude-dir",
            str(claude_dir),
            "--codex-dir",
            str(codex_dir),
            "--vault",
            str(vault),
            "--json",
        ],
    )
    assert res_apply.exit_code == 0, res_apply.output
    apply_data = json.loads(res_apply.output)
    assert apply_data["dry_run"] is False
    assert apply_data["counts"]["imported"] == 2

    # Review lists both candidates.
    res_review = runner.invoke(
        memory_group,
        ["review", "--boundary", "personal", "--vault", str(vault), "--json"],
    )
    assert res_review.exit_code == 0
    pending = json.loads(res_review.output)
    assert len(pending) == 2

    # Confirm one, reject the other.
    res_confirm = runner.invoke(
        memory_group,
        ["confirm", pending[0]["id"], "--l0", "--vault", str(vault), "--json"],
    )
    assert res_confirm.exit_code == 0
    assert json.loads(res_confirm.output)["status"] == "active"
    assert json.loads(res_confirm.output)["tier"] == "L0"

    res_reject = runner.invoke(
        memory_group,
        ["reject", pending[1]["id"], "--reason", "not needed", "--vault", str(vault), "--json"],
    )
    assert res_reject.exit_code == 0
    assert json.loads(res_reject.output)["status"] == "tombstoned"

    # List active returns 1 item.
    res_list = runner.invoke(
        memory_group,
        ["list", "--boundary", "personal", "--status", "active", "--vault", str(vault), "--json"],
    )
    assert res_list.exit_code == 0
    assert len(json.loads(res_list.output)) == 1

    # Also confirm proposed candidate shows up in review.
    svc = MemoryService(vault)
    svc.propose("候选规则测试", kind="rule", cwd=personal_repo)
    res_rev2 = runner.invoke(memory_group, ["review", "--vault", str(vault)])
    assert res_rev2.exit_code == 0
    assert "候选规则测试" in res_rev2.output


def test_module_entrypoint_runs_directly() -> None:
    proc = subprocess.run(
        [sys.executable, "-m", "kg.interfaces.cli.commands.memory", "--help"],
        capture_output=True,
        text=True,
        check=False,
    )
    assert proc.returncode == 0
    assert "add" in proc.stdout
    assert "recall" in proc.stdout
    assert "import" in proc.stdout
