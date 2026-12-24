"""Contract test ensuring `kg-distill/SKILL.md` proposal JSON matches `ProposalBatch` schema."""

from __future__ import annotations

import re
from pathlib import Path

from kg.memory.proposals import ProposalBatch

ROOT = Path(__file__).resolve().parents[1]
SKILL_PATH = ROOT / "integrations" / "autoloop" / "skills" / "kg-distill" / "SKILL.md"


def test_kg_distill_skill_proposal_json_example_matches_proposal_batch_schema() -> None:
    text = SKILL_PATH.read_text(encoding="utf-8")
    blocks = re.findall(r"```json\s*\n(.*?)\n```", text, flags=re.DOTALL)
    assert blocks, "Expected a ```json example block in kg-distill/SKILL.md"

    proposal_blocks = [b for b in blocks if '"proposals"' in b]
    assert len(proposal_blocks) == 1, "Expected exactly one proposals.json example block"

    batch = ProposalBatch.model_validate_json(proposal_blocks[0])
    assert batch.batch_id == "<批次>"
    assert len(batch.proposals) == 1
    assert batch.proposals[0].kind == "rule"
    assert batch.proposals[0].origins[0].source == "agy"
