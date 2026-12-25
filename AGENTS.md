# Knowledge Graph Project Guidance

This file applies to the repository root and everything beneath it.

## Architecture Snapshot

- **Single-binary Pure-Go core (`go/`, `bin/kg-go`, `CGO_ENABLED=0`)**: owns CLI, dual-profile MCP + UDS daemon, HTTP/SSE server (`serve`), hybrid retrieval + `vault.db` indexer, atomic memory (`memory.db`, worker, dreaming), control plane (`state.db`), session capture, daily brief collector, `lint`, `remind`, `radar`, and `eval`.
- **Web Console (`web/`, built to `web/dist/`)**: React 19 + TypeScript + Vite SPA served by `bin/kg-go serve`.
- **Isolated ML Sidecar (`ml-sidecar/`)**: standalone FastAPI `/embed` + `/rerank` service deployed exclusively on `mac-air:8790` (zero imports from the main repository; local runtime requires zero Python).
- **CI gates (`.github/workflows/ci.yml`)**: Go (`CGO_ENABLED=0` build/vet/test across 16 packages + `archtest`), Web (`typecheck` + `arch-check` + 21 tests + `build`), and `ml-sidecar`/shell syntax checks. See `docs/architecture/GOVERNANCE.md` for full ADRs and layer boundaries.

## Knowledge-graph skill routing

- For architecture, debugging, planning, refactor, or incident-analysis tasks that may benefit from prior local knowledge, prefer using the project skills **`kg-load`** or **`kg-review`** before broader search.
- For direct questions about previously captured local knowledge, prefer **`kg-ask`** over generic answering when a grounded local answer is useful.
- When the **`kg` MCP server** is connected (`./bin/kg-go mcp serve`), call its read-only tools directly: `project_status` for "how far is project X / where did we stop", `recent_sessions` for recent work, `plane_health` for egress / local services / open incidents, `find_artifact` for plan pages and share links, `similar_incidents` for errors seen before, `search_knowledge` + `get_entry` for captured knowledge. `kg-load` / `kg-ask` use these tools first and fall back to `./bin/kg-go query` / `./bin/kg-go ask`.
- For knowledge capture, use **`kg-capture`** only to create a **proposal-only** draft from stable conclusions.
- Do **not** write new knowledge entries or trigger ingest/integrate automatically unless the user explicitly asks for that behavior.
- The one standing exception is the automatic capture pipeline the owner set up (`docs/auto-capture.md`): runs dispatched by agent-autoloop with the `kg-distill` or `kg-daily` skill write entries, project pages and daily briefs following `docs/knowledge-schema.md`. Interactive sessions stay proposal-only.

## Integration direction

- Treat OMX as the workflow/orchestration layer and this repository as the knowledge capability layer.
- Prefer **Skill → MCP → Hook** in that order when extending OMX integration.
- Keep automatic context loading concise; avoid injecting large note bodies into working context by default.
