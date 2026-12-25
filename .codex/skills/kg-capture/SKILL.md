---
name: kg-capture
description: Produce a proposal-only knowledge capture draft from the current task's stable conclusions, without writing anything into the knowledge graph. Use when a session yields reusable knowledge and you want a clean candidate before explicit ingest.
---

# KG Capture

Use this skill to turn a stable conclusion into a **proposal-only** knowledge draft.

## When to use
- After finishing debugging, design, or implementation work with a reusable lesson
- When the session produced a principle, pattern, or incident takeaway worth preserving
- When you want a draft before deciding whether it should enter the knowledge graph

## Workflow
1. Distill the conclusion into a short subject.
2. Add 1-5 lines of supporting notes.
3. Check for existing or overlapping entries using `search_knowledge(query="<subject>", limit=5)` via MCP (or fall back to the Go CLI):

```bash
./bin/kg-go query "<subject>" --top-k 5 --json
```

4. Present a proposal-only draft containing:
   - suggested domain and entry type (`principle` / `pattern` / `debug` / `architecture` / `experience` / `experiment`)
   - related existing entry IDs
   - concise draft outline following `docs/knowledge-schema.md`
5. Only if the user explicitly approves, write the Markdown entry (or propose an atomic memory via the opt-in `kg-memory` MCP / `./bin/kg-go memory propose`).

## Guardrails
- This skill is **proposal-only**.
- It does **not** write Markdown, modify the vault, or trigger sync.
- Do not use it for noisy intermediate reasoning; use it only for stable conclusions.
