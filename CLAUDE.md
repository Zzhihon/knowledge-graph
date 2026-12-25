# Knowledge Graph Vault

## Project Context
Personal knowledge graph vault (Obsidian) powered by a Pure-Go single binary (`./bin/kg-go`, `CGO_ENABLED=0`), a React 19 Web UI (`web/dist/`), and an isolated remote ML sidecar (`ml-sidecar/` on `mac-air:8790`). Vault root: `<repo>/`.

## Algorithm Study Hook

A `UserPromptSubmit` hook (`.claude/hooks/kg-algo-auto-load.sh`) auto-detects algorithm study intent and queries `./bin/kg-go query`. When it fires, you will receive a `<user-prompt-submit-hook>` tag with instructions. **Follow those instructions exactly** — read the specified pattern template, scan the listed problems, and present the structured briefing.

### Hook Output Scenarios

1. **Specific pattern detected** (e.g. "复习滑动窗口"):
   - Hook provides: pattern template path + related problem file names
   - You do: Read pattern template → Read problem frontmatter → Present study panel

2. **Pending pattern** (e.g. "学习动态规划"):
   - Hook says: pattern NOT created yet
   - You do: Inform user → Offer to create it (pattern + 5 problems)

3. **General algorithm** (e.g. "刷几道 leetcode"):
   - Hook says: general algorithm intent
   - You do: Read MOC → Scan for overdue reviews → Present overview

4. **No hook output** (non-algorithm prompts):
   - Normal operation, no special handling

## Vault Structure
```text
00-Index/         — MOC files & Daily briefs
01-Principles/    — Core principles and theory
02-Patterns/      — Design & algorithm pattern templates
03-Debug/         — Debugging & incident retro records
04-Architecture/  — Architecture decisions
05-Research/      — Research explorations
06-Team/          — Team knowledge
07-Projects/      — Project tracking pages
08-Problems/      — Algorithm problems
09-Interview/     — Technical series & interview notes
10-Experience/    — Workflow, engineering, and ops lessons
11-Experiments/   — Experiment notes & ideas
Templates/        — Entry templates
```

## Key CLI Commands (`./bin/kg-go`)
- `./bin/kg-go query "<topic>" --top-k 5 --json` — Local hybrid search (SQLite FTS5 + vector)
- `./bin/kg-go ask "<question>" --no-fallback` — Vault-grounded RAG Q&A
- `./bin/kg-go sync` — Incrementally sync vault entries and `entry_links` into `.kg/index/vault.db`
- `./bin/kg-go lint` — Validate frontmatter schema, links, duplicate IDs, and secret hygiene
- `./bin/kg-go remind --dry-run` / `./bin/kg-go radar --dry-run` — Prioritized review reminder & weekly knowledge radar
- `./bin/kg-go eval retrieval --mode all` — Offline retrieval quality benchmark against `.kg/eval/retrieval.jsonl`
- `./bin/kg-go memory status` / `review` / `recall` — Atomic memory operations
- `./bin/kg-go serve` — Local Web UI (`web/dist/`) and HTTP/SSE API on `127.0.0.1:8765`
- `./bin/kg-go mcp serve` — Read-only MCP server via shared UDS daemon (`--profile memory` for opt-in memory write)

## Architecture & Build Rules
- Core runtime requires **zero local Python**; do not reintroduce root `pyproject.toml`, `uv.lock`, or Python runtime hooks.
- Build binary via `./scripts/build-go.sh`; build frontend via `cd web && npm run build` (outputs to `web/dist/`).
- See `docs/architecture/GOVERNANCE.md` for layer boundaries, CI gates, and ADRs.
