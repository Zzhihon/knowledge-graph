#!/usr/bin/env bash
# Zero-downtime Tier 1–3, Phase G4, and LaunchAgents cutover & rollback manager for the Go single binary (`bin/kg-go`).
#
# Safety guarantees:
# - Never touches `local.kg-models-bridge.plist`.
# - Tier 1 NEVER touches `kg-memory-worker` or `kg-memory-dream`; those two rules
#   are migrated explicitly via `--apply-g4` (after validating `bin/kg-go memory worker|dream`).
# - Scheduled review/radar LaunchAgents (`com.kg.review-reminder.plist`,
#   `com.kg.weekly-radar.plist`) are migrated explicitly via `--apply-launchagents`.
# - Preserves original pre-cutover backups once in:
#     <repo>/.kg/backups/pre-go-cutover-20261224/
# - Uses atomic temp-file replacement and validates JSON / TOML / plist syntax before commit.
#
# Usage:
#   scripts/cutover-go.sh --status
#   scripts/cutover-go.sh --dry-run [--apply-tier1] [--apply-tier2] [--apply-tier3] [--apply-g4] [--apply-launchagents]
#   scripts/cutover-go.sh --apply-tier1
#   scripts/cutover-go.sh --apply-tier2
#   scripts/cutover-go.sh --apply-tier3 [--legacy-upstream http://127.0.0.1:8766]
#   scripts/cutover-go.sh --apply-g4
#   scripts/cutover-go.sh --apply-launchagents
#   scripts/cutover-go.sh --rollback

set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"
if GIT_COMMON="$(git -C "${SCRIPT_DIR}" rev-parse --path-format=absolute --git-common-dir 2>/dev/null)" && [[ "$(basename -- "${GIT_COMMON}")" == ".git" ]]; then
  REPO_ROOT="$(dirname -- "${GIT_COMMON}")"
else
  REPO_ROOT="$(cd -- "${SCRIPT_DIR}/.." && pwd -P)"
fi
GO_BIN="${REPO_ROOT}/bin/kg-go"
PY_BIN="${REPO_ROOT}/.venv/bin/kg"
PY_PROMPT_HINTS_CMD="${REPO_ROOT}/.venv/bin/python -I ${REPO_ROOT}/integrations/hooks/kg-prompt-hints.py"
BACKUP_DIR="${REPO_ROOT}/.kg/backups/pre-go-cutover-20261224"

MODE=""
DRY_RUN=0
TIER1=0
TIER2=0
TIER3=0
G4=0
LAUNCHAGENTS=0
LEGACY_UPSTREAM=""

usage() {
  cat <<'EOF'
Usage: scripts/cutover-go.sh [OPTIONS]

Actions:
  --status                       Show current Python vs Go wiring across Tiers 1–3, Phase G4, and LaunchAgents
  --apply-tier1                  Switch 10/12 agent-autoloop rules + Claude/Codex/AGY SessionStart hooks
  --apply-tier2                  Switch Claude/Antigravity (both ~/.gemini/antigravity and ~/.gemini/config)/Codex MCP binaries (`kg` & `kg-memory`)
  --apply-tier3                  Switch ~/Library/LaunchAgents/kg-web.plist (prints kickstart command; does NOT auto-restart)
  --apply-g4                     Switch final 2 agent-autoloop rules (`kg-memory-worker`, `kg-memory-dream`) once Phase G4 lands
  --apply-launchagents           Switch com.kg.review-reminder.plist (`remind --notify`) & com.kg.weekly-radar.plist (`radar --notify`)
  --rollback                     Restore all backed-up files from .kg/backups/pre-go-cutover-20261224/

Modifiers:
  --dry-run                      Preview planned edits without modifying any file
  --legacy-upstream <url>        Optional --legacy-upstream URL for Tier 3 `kg-web.plist`
  -h, --help                     Show this help
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --status)
      MODE="status"
      shift
      ;;
    --rollback)
      MODE="rollback"
      shift
      ;;
    --apply-tier1)
      MODE="apply"
      TIER1=1
      shift
      ;;
    --apply-tier2)
      MODE="apply"
      TIER2=1
      shift
      ;;
    --apply-tier3)
      MODE="apply"
      TIER3=1
      shift
      ;;
    --apply-g4)
      MODE="apply"
      G4=1
      shift
      ;;
    --apply-launchagents)
      MODE="apply"
      LAUNCHAGENTS=1
      shift
      ;;
    --dry-run)
      DRY_RUN=1
      shift
      ;;
    --legacy-upstream)
      if [[ $# -lt 2 ]]; then
        echo "[cutover-go] ERROR: --legacy-upstream requires a URL" >&2
        exit 2
      fi
      LEGACY_UPSTREAM="$2"
      shift 2
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "[cutover-go] ERROR: unknown option: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

if [[ -z "${MODE}" ]]; then
  if [[ "${DRY_RUN}" -eq 1 ]]; then
    MODE="apply"
    TIER1=1
    TIER2=1
  else
    MODE="status"
  fi
fi

if [[ "${MODE}" == "apply" && "${DRY_RUN}" -eq 0 ]]; then
  if [[ ! -x "${GO_BIN}" ]]; then
    echo "[cutover-go] ERROR: Go binary missing or not executable: ${GO_BIN}" >&2
    exit 1
  fi
  if [[ "${G4}" -eq 1 ]]; then
    MEM_HELP="$("${GO_BIN}" memory --help 2>&1 || true)"
    if ! printf '%s\n' "${MEM_HELP}" | grep -Eq '^[[:space:]]+worker[[:space:]]' || ! printf '%s\n' "${MEM_HELP}" | grep -Eq '^[[:space:]]+dream[[:space:]]'; then
      echo "[cutover-go] ERROR: ${GO_BIN} does not expose Phase G4 'memory worker' & 'memory dream' subcommands yet; rebuild bin/kg-go first." >&2
      exit 1
    fi
  fi
  if [[ "${LAUNCHAGENTS}" -eq 1 ]]; then
    if ! "${GO_BIN}" remind --help >/dev/null 2>&1 || ! "${GO_BIN}" radar --help >/dev/null 2>&1; then
      echo "[cutover-go] ERROR: ${GO_BIN} does not expose 'remind' & 'radar' subcommands yet; rebuild bin/kg-go first." >&2
      exit 1
    fi
  fi
fi

python3 - "${MODE}" "${DRY_RUN}" "${TIER1}" "${TIER2}" "${TIER3}" "${G4}" "${LAUNCHAGENTS}" "${LEGACY_UPSTREAM}" "${REPO_ROOT}" "${GO_BIN}" "${PY_BIN}" "${PY_PROMPT_HINTS_CMD}" "${BACKUP_DIR}" <<'PY'
from __future__ import annotations

import json
import os
import plistlib
import re
import shutil
import sys
import tempfile
import tomllib
from pathlib import Path

mode = sys.argv[1]
dry_run = sys.argv[2] == "1"
do_t1 = sys.argv[3] == "1"
do_t2 = sys.argv[4] == "1"
do_t3 = sys.argv[5] == "1"
do_g4 = sys.argv[6] == "1"
do_launchagents = sys.argv[7] == "1"
legacy_upstream = sys.argv[8].strip()
repo_root = Path(sys.argv[9])
go_bin = sys.argv[10]
py_bin = sys.argv[11]
py_prompt_hints_cmd = sys.argv[12]
backup_dir = Path(sys.argv[13])

HOME = Path.home()

AUTOLOOP_RULES = HOME / ".agent-autoloop" / "rules.json"
CLAUDE_SETTINGS = HOME / ".claude" / "settings.json"
CODEX_HOOKS = HOME / ".codex" / "hooks.json"
AGY_CONFIG_HOOKS = HOME / ".gemini" / "config" / "hooks.json"

CLAUDE_JSON = HOME / ".claude.json"
AGY_MCP_CONFIG = HOME / ".gemini" / "antigravity" / "mcp_config.json"
AGY_CONFIG_MCP_CONFIG = HOME / ".gemini" / "config" / "mcp_config.json"
CODEX_CONFIG = HOME / ".codex" / "config.toml"

KG_WEB_PLIST = HOME / "Library" / "LaunchAgents" / "kg-web.plist"
REVIEW_REMINDER_PLIST = HOME / "Library" / "LaunchAgents" / "com.kg.review-reminder.plist"
WEEKLY_RADAR_PLIST = HOME / "Library" / "LaunchAgents" / "com.kg.weekly-radar.plist"

# Tier 1: exact 10 autoloop command agents to migrate (NEVER touch kg-memory-worker / kg-memory-dream).
TIER1_AUTOLOOP_AGENTS = {
    "kg-capture",
    "kg-brief-collector",
    "kg-plane-services",
    "kg-plane-egress",
    "kg-plane-sessions",
    "kg-plane-artifacts",
    "kg-plane-notify",
    "kg-index",
    "kg-plane-link",
    "kg-plane-remote",
}
# Phase G4: final 2 autoloop memory agents, migrated explicitly via `--apply-g4`.
G4_AUTOLOOP_AGENTS = {"kg-memory-worker", "kg-memory-dream"}

BACKUP_MANIFEST: dict[str, Path] = {
    "agent-autoloop.rules.json": AUTOLOOP_RULES,
    "claude.settings.json": CLAUDE_SETTINGS,
    "codex.hooks.json": CODEX_HOOKS,
    "agy.config.hooks.json": AGY_CONFIG_HOOKS,
    "claude.json": CLAUDE_JSON,
    "agy.mcp_config.json": AGY_MCP_CONFIG,
    "agy.config.mcp_config.json": AGY_CONFIG_MCP_CONFIG,
    "codex.config.toml": CODEX_CONFIG,
    "kg-web.plist": KG_WEB_PLIST,
    "com.kg.review-reminder.plist": REVIEW_REMINDER_PLIST,
    "com.kg.weekly-radar.plist": WEEKLY_RADAR_PLIST,
}


def backup_name_for(target: Path) -> str:
    for name, path in BACKUP_MANIFEST.items():
        if path == target:
            return name
    raise KeyError(f"Unregistered target: {target}")


def ensure_backup(target: Path) -> Path:
    bname = backup_name_for(target)
    bpath = backup_dir / bname
    if not bpath.exists():
        backup_dir.mkdir(parents=True, exist_ok=True)
        shutil.copy2(target, bpath)
    return bpath


def atomic_write_bytes(target: Path, content: bytes) -> None:
    mode_bits = target.stat().st_mode if target.exists() else 0o600
    fd, tmp_name = tempfile.mkstemp(prefix=".cutover-", dir=str(target.parent))
    try:
        with os.fdopen(fd, "wb") as f:
            f.write(content)
            f.flush()
            os.fsync(f.fileno())
        os.chmod(tmp_name, mode_bits)
        os.replace(tmp_name, target)
    except Exception:
        try:
            os.unlink(tmp_name)
        except OSError:
            pass
        raise


def classify_bin(val: str) -> str:
    if "bin/kg-go" in val:
        return "GO"
    if (
        ".venv/bin/kg" in val
        or ".venv/bin/python" in val
        or "kg-prompt-hints.py" in val
        or "review-reminder.py" in val
        or "weekly-radar.py" in val
    ):
        return "PYTHON"
    return f"OTHER({val})"


def iter_agy_session_start_hooks(data: dict) -> list[dict]:
    """Return mutable hook dicts under AGY `~/.gemini/config/hooks.json` SessionStart entries."""
    out: list[dict] = []
    # Standard Orca/AGY layout: {"kg-session-start": {"SessionStart": [{"type":"command","command":"..."}]}}
    # Also tolerate nested {"matcher": ..., "hooks": [{"command": "..."}]} or top-level "hooks".
    for group_key, group_val in data.items():
        if not isinstance(group_val, dict):
            continue
        if group_key not in ("kg-session-start", "hooks") and "SessionStart" not in group_val:
            continue
        ss = group_val.get("SessionStart")
        if not isinstance(ss, list):
            continue
        for entry in ss:
            if not isinstance(entry, dict):
                continue
            if "command" in entry:
                out.append(entry)
            nested = entry.get("hooks")
            if isinstance(nested, list):
                for h in nested:
                    if isinstance(h, dict) and "command" in h:
                        out.append(h)
    return out


def print_status() -> None:
    print(f"=== Go Cutover Status (repo={repo_root}) ===")
    print(f"  Go binary : {go_bin} ({'EXECUTABLE' if os.access(go_bin, os.X_OK) else 'MISSING'})")
    print(f"  Backup dir: {backup_dir} ({'EXISTS' if backup_dir.exists() else 'not created yet'})")

    print("\n[Tier 1] agent-autoloop rules & SessionStart hooks")
    autoloop_agents: dict = {}
    if AUTOLOOP_RULES.is_file():
        data = json.loads(AUTOLOOP_RULES.read_text(encoding="utf-8"))
        autoloop_agents = data.get("agents", {})
        go_cnt = py_cnt = 0
        for name in sorted(TIER1_AUTOLOOP_AGENTS):
            cmd = (autoloop_agents.get(name) or {}).get("command") or []
            st = classify_bin(str(cmd[0])) if cmd else "MISSING"
            if st == "GO":
                go_cnt += 1
            elif st == "PYTHON":
                py_cnt += 1
            print(f"  autoloop/{name:20s}: {st}")
        print(f"  -> Tier 1 autoloop summary: {go_cnt}/10 GO, {py_cnt}/10 PYTHON")
    else:
        print(f"  MISSING: {AUTOLOOP_RULES}")

    if CLAUDE_SETTINGS.is_file():
        data = json.loads(CLAUDE_SETTINGS.read_text(encoding="utf-8"))
        hooks = data.get("hooks") or {}
        ss = hooks.get("SessionStart") or []
        found = []
        for entry in ss:
            for h in entry.get("hooks", []):
                c = str(h.get("command", ""))
                if "mcp brief" in c:
                    found.append(classify_bin(c))
        print(f"  claude SessionStart brief      : {', '.join(found) or 'NOT FOUND'}")
        ups = hooks.get("UserPromptSubmit") or []
        found_ups = []
        for entry in ups:
            for h in entry.get("hooks", []):
                c = str(h.get("command", ""))
                if "kg-prompt-hints.py" in c or "prompt-hints" in c:
                    found_ups.append(classify_bin(c))
        print(f"  claude UserPromptSubmit hints  : {', '.join(found_ups) or 'NOT FOUND'}")
    if CODEX_HOOKS.is_file():
        data = json.loads(CODEX_HOOKS.read_text(encoding="utf-8"))
        ss = ((data.get("hooks") or {}).get("SessionStart")) or []
        found = []
        for entry in ss:
            for h in entry.get("hooks", []):
                c = str(h.get("command", ""))
                if "mcp brief" in c:
                    found.append(classify_bin(c))
        print(f"  codex  SessionStart brief      : {', '.join(found) or 'NOT FOUND'}")
    if AGY_CONFIG_HOOKS.is_file():
        data = json.loads(AGY_CONFIG_HOOKS.read_text(encoding="utf-8"))
        found = []
        for h in iter_agy_session_start_hooks(data):
            c = str(h.get("command", ""))
            if "mcp brief" in c:
                found.append(classify_bin(c))
        print(f"  agy    SessionStart brief      : {', '.join(found) or 'NOT FOUND'}")
    else:
        print(f"  agy    SessionStart brief      : MISSING ({AGY_CONFIG_HOOKS})")

    print("\n[Tier 2] Dual-profile MCP servers (next session)")
    for label, path, keys in (
        ("claude.json", CLAUDE_JSON, ("kg", "kg-memory")),
        ("agy antigravity mcp", AGY_MCP_CONFIG, ("kg", "kg-memory")),
        ("agy config mcp", AGY_CONFIG_MCP_CONFIG, ("kg", "kg-memory")),
    ):
        if not path.is_file():
            print(f"  {label:24s}: MISSING")
            continue
        data = json.loads(path.read_text(encoding="utf-8"))
        servers = data.get("mcpServers") or {}
        for k in keys:
            cmd = str((servers.get(k) or {}).get("command", ""))
            print(f"  {label:24s} [{k:9s}]: {classify_bin(cmd) if cmd else 'MISSING'}")

    if CODEX_CONFIG.is_file():
        data = tomllib.loads(CODEX_CONFIG.read_text(encoding="utf-8"))
        cmd = str(((data.get("mcp_servers") or {}).get("kg") or {}).get("command", ""))
        print(f"  {'codex config.toml':24s} [{'kg':9s}]: {classify_bin(cmd) if cmd else 'MISSING'}")
    else:
        print(f"  {'codex config.toml':24s}: MISSING")

    print("\n[Tier 3] LaunchAgent kg-web.plist (requires explicit restart)")
    if KG_WEB_PLIST.is_file():
        with KG_WEB_PLIST.open("rb") as f:
            pl = plistlib.load(f)
        args = " ".join(str(x) for x in pl.get("ProgramArguments", []))
        print(f"  kg-web.plist                   : {classify_bin(args)} ({args})")
    else:
        print(f"  kg-web.plist                   : MISSING")

    print("\n[Phase G4] agent-autoloop memory rules (`--apply-g4`)")
    if AUTOLOOP_RULES.is_file():
        g4_go = g4_py = 0
        for name in sorted(G4_AUTOLOOP_AGENTS):
            cmd = (autoloop_agents.get(name) or {}).get("command") or []
            st = classify_bin(str(cmd[0])) if cmd else "MISSING"
            if st == "GO":
                g4_go += 1
            elif st == "PYTHON":
                g4_py += 1
            note = " (cut over)" if st == "GO" else " (pending --apply-g4)"
            print(f"  autoloop/{name:20s}: {st}{note}")
        print(f"  -> Phase G4 autoloop summary: {g4_go}/2 GO, {g4_py}/2 PYTHON")
    else:
        print(f"  MISSING: {AUTOLOOP_RULES}")

    print("\n[LaunchAgents] scheduled remind & radar plists (`--apply-launchagents`)")
    for label, path in (
        ("com.kg.review-reminder.plist", REVIEW_REMINDER_PLIST),
        ("com.kg.weekly-radar.plist", WEEKLY_RADAR_PLIST),
    ):
        if path.is_file():
            with path.open("rb") as f:
                pl = plistlib.load(f)
            args = " ".join(str(x) for x in pl.get("ProgramArguments", []))
            print(f"  {label:30s}: {classify_bin(args)} ({args})")
        else:
            print(f"  {label:30s}: MISSING")


def _update_autoloop_agents(target_agents: set[str]) -> None:
    if not AUTOLOOP_RULES.is_file():
        print(f"  [missing] {AUTOLOOP_RULES}")
        return
    data = json.loads(AUTOLOOP_RULES.read_text(encoding="utf-8"))
    agents = data.get("agents", {})
    changed = []
    for name in sorted(target_agents):
        spec = agents.get(name)
        if not isinstance(spec, dict):
            continue
        cmd = spec.get("command")
        if isinstance(cmd, list) and cmd and str(cmd[0]) == "{cwd}/.venv/bin/kg":
            cmd[0] = "{cwd}/bin/kg-go"
            changed.append(name)
    if changed:
        raw = (json.dumps(data, ensure_ascii=False, indent=2) + "\n").encode("utf-8")
        json.loads(raw.decode("utf-8"))  # validate
        if dry_run:
            print(f"  [dry-run] {AUTOLOOP_RULES}: would update {len(changed)} agents: {', '.join(changed)}")
        else:
            bpath = ensure_backup(AUTOLOOP_RULES)
            atomic_write_bytes(AUTOLOOP_RULES, raw)
            print(f"  [updated] {AUTOLOOP_RULES} ({len(changed)} agents -> bin/kg-go; backup={bpath})")
    else:
        print(f"  [unchanged] {AUTOLOOP_RULES}")


def apply_tier1() -> None:
    print("=== Applying Tier 1 (10/12 autoloop rules + Claude/Codex/AGY SessionStart hooks) ===")
    _update_autoloop_agents(TIER1_AUTOLOOP_AGENTS)

    for path in (CLAUDE_SETTINGS, CODEX_HOOKS):
        if not path.is_file():
            continue
        data = json.loads(path.read_text(encoding="utf-8"))
        hooks = data.get("hooks") or {}
        ss = hooks.get("SessionStart") or []
        hits = 0
        for entry in ss:
            for h in entry.get("hooks", []):
                c = str(h.get("command", ""))
                if "mcp brief" in c and py_bin in c:
                    h["command"] = c.replace(py_bin, go_bin)
                    hits += 1
        if path == CLAUDE_SETTINGS:
            ups = hooks.get("UserPromptSubmit") or []
            for entry in ups:
                for h in entry.get("hooks", []):
                    c = str(h.get("command", ""))
                    if c == py_prompt_hints_cmd:
                        h["command"] = f"{go_bin} prompt-hints"
                        hits += 1
        if hits:
            raw = (json.dumps(data, ensure_ascii=False, indent=2) + "\n").encode("utf-8")
            json.loads(raw.decode("utf-8"))  # validate
            if dry_run:
                print(f"  [dry-run] {path}: would update {hits} hook(s)")
            else:
                bpath = ensure_backup(path)
                atomic_write_bytes(path, raw)
                print(f"  [updated] {path} ({hits} hook(s) -> bin/kg-go; backup={bpath})")
        else:
            print(f"  [unchanged] {path}")

    if AGY_CONFIG_HOOKS.is_file():
        data = json.loads(AGY_CONFIG_HOOKS.read_text(encoding="utf-8"))
        hits = 0
        for h in iter_agy_session_start_hooks(data):
            c = str(h.get("command", ""))
            if "mcp brief" in c and py_bin in c:
                h["command"] = c.replace(py_bin, go_bin)
                hits += 1
        if hits:
            raw = (json.dumps(data, ensure_ascii=False, indent=2) + "\n").encode("utf-8")
            json.loads(raw.decode("utf-8"))  # validate
            if dry_run:
                print(f"  [dry-run] {AGY_CONFIG_HOOKS}: would update {hits} hook(s)")
            else:
                bpath = ensure_backup(AGY_CONFIG_HOOKS)
                atomic_write_bytes(AGY_CONFIG_HOOKS, raw)
                print(f"  [updated] {AGY_CONFIG_HOOKS} ({hits} hook(s) -> bin/kg-go; backup={bpath})")
        else:
            print(f"  [unchanged] {AGY_CONFIG_HOOKS}")


def apply_tier2() -> None:
    print("=== Applying Tier 2 (Claude / Antigravity / Codex MCP servers) ===")
    for path in (CLAUDE_JSON, AGY_MCP_CONFIG, AGY_CONFIG_MCP_CONFIG):
        if not path.is_file():
            continue
        data = json.loads(path.read_text(encoding="utf-8"))
        servers = data.get("mcpServers") or {}
        changed = []
        for name in ("kg", "kg-memory"):
            spec = servers.get(name)
            if isinstance(spec, dict) and str(spec.get("command", "")) == py_bin:
                spec["command"] = go_bin
                changed.append(name)
        if changed:
            raw = (json.dumps(data, ensure_ascii=False, indent=2) + "\n").encode("utf-8")
            json.loads(raw.decode("utf-8"))  # validate
            if dry_run:
                print(f"  [dry-run] {path}: would update {', '.join(changed)}")
            else:
                bpath = ensure_backup(path)
                atomic_write_bytes(path, raw)
                print(f"  [updated] {path} ({', '.join(changed)} -> bin/kg-go; backup={bpath})")
        else:
            print(f"  [unchanged] {path}")

    if CODEX_CONFIG.is_file():
        text = CODEX_CONFIG.read_text(encoding="utf-8")
        # Surgical edit inside `[mcp_servers.kg]` only, preserving formatting and comments.
        lines = text.splitlines(keepends=True)
        in_kg = False
        updated = False
        for i, line in enumerate(lines):
            stripped = line.strip()
            if stripped.startswith("[") and stripped.endswith("]"):
                in_kg = stripped == "[mcp_servers.kg]"
                continue
            if in_kg and re.match(r'^command\s*=\s*"', stripped) and py_bin in line:
                lines[i] = line.replace(py_bin, go_bin, 1)
                updated = True
                break
        if updated:
            new_text = "".join(lines)
            tomllib.loads(new_text)  # validate TOML syntax before writing
            if dry_run:
                print(f"  [dry-run] {CODEX_CONFIG}: would update [mcp_servers.kg].command")
            else:
                bpath = ensure_backup(CODEX_CONFIG)
                atomic_write_bytes(CODEX_CONFIG, new_text.encode("utf-8"))
                print(f"  [updated] {CODEX_CONFIG} ([mcp_servers.kg] -> bin/kg-go; backup={bpath})")
        else:
            print(f"  [unchanged] {CODEX_CONFIG}")


def apply_tier3() -> None:
    print("=== Applying Tier 3 (~/Library/LaunchAgents/kg-web.plist) ===")
    if not KG_WEB_PLIST.is_file():
        print(f"  [missing] {KG_WEB_PLIST}")
        return
    with KG_WEB_PLIST.open("rb") as f:
        pl = plistlib.load(f)
    args = pl.get("ProgramArguments")
    if not isinstance(args, list) or not args:
        raise RuntimeError(f"Unexpected ProgramArguments in {KG_WEB_PLIST}")
    target_cmd = "exec ./bin/kg-go serve"
    if legacy_upstream:
        target_cmd += f" --legacy-upstream {legacy_upstream}"
    new_args = list(args)
    changed = False
    for i, item in enumerate(new_args):
        s = str(item)
        if "./.venv/bin/kg serve" in s or "./bin/kg-go serve" in s:
            if s != target_cmd:
                new_args[i] = target_cmd
                changed = True
    if changed:
        pl["ProgramArguments"] = new_args
        raw = plistlib.dumps(pl, fmt=plistlib.FMT_XML)
        plistlib.loads(raw)  # validate plist XML
        if dry_run:
            print(f"  [dry-run] {KG_WEB_PLIST}: would set ProgramArguments={new_args}")
        else:
            bpath = ensure_backup(KG_WEB_PLIST)
            atomic_write_bytes(KG_WEB_PLIST, raw)
            uid = os.getuid()
            print(f"  [updated] {KG_WEB_PLIST} (backup={bpath})")
            print(f"  [manual restart required] launchctl bootout gui/{uid} {KG_WEB_PLIST} && launchctl bootstrap gui/{uid} {KG_WEB_PLIST}")
    else:
        print(f"  [unchanged] {KG_WEB_PLIST}")


def apply_g4() -> None:
    print("=== Applying Phase G4 (kg-memory-worker & kg-memory-dream autoloop rules) ===")
    _update_autoloop_agents(G4_AUTOLOOP_AGENTS)


def apply_launchagents() -> None:
    print("=== Applying LaunchAgents (com.kg.review-reminder & com.kg.weekly-radar) ===")
    specs = (
        (REVIEW_REMINDER_PLIST, [go_bin, "remind", "--notify"]),
        (WEEKLY_RADAR_PLIST, [go_bin, "radar", "--notify"]),
    )
    uid = os.getuid()
    for path, target_args in specs:
        if not path.is_file():
            print(f"  [missing] {path}")
            continue
        with path.open("rb") as f:
            pl = plistlib.load(f)
        current_args = pl.get("ProgramArguments")
        if current_args == target_args:
            print(f"  [unchanged] {path}")
            continue
        pl["ProgramArguments"] = target_args
        raw = plistlib.dumps(pl, fmt=plistlib.FMT_XML)
        plistlib.loads(raw)  # validate plist XML
        if dry_run:
            print(f"  [dry-run] {path}: would set ProgramArguments={target_args}")
        else:
            bpath = ensure_backup(path)
            atomic_write_bytes(path, raw)
            print(f"  [updated] {path} (backup={bpath})")
            print(f"  [manual reload] launchctl bootout gui/{uid} {path} 2>/dev/null || true; launchctl bootstrap gui/{uid} {path}")


def do_rollback() -> None:
    print(f"=== Rolling back from {backup_dir} ===")
    if not backup_dir.is_dir():
        print("  No backup directory found; nothing to roll back.")
        return
    restored = 0
    for bname, target in BACKUP_MANIFEST.items():
        bpath = backup_dir / bname
        if not bpath.is_file():
            continue
        if dry_run:
            print(f"  [dry-run] would restore {target} <- {bpath}")
        else:
            atomic_write_bytes(target, bpath.read_bytes())
            print(f"  [restored] {target} <- {bpath}")
        restored += 1
    if restored == 0:
        print("  No backed-up files found to restore.")


if mode == "status":
    print_status()
elif mode == "rollback":
    do_rollback()
elif mode == "apply":
    if do_t1:
        apply_tier1()
    if do_t2:
        apply_tier2()
    if do_t3:
        apply_tier3()
    if do_g4:
        apply_g4()
    if do_launchagents:
        apply_launchagents()
    if not dry_run:
        print("")
        print_status()
PY
