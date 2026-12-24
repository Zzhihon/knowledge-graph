"""The last filter before anything leaves the MCP server: every string in every tool result.

Canonical implementation lives in `kg.core.redact`; this module re-exports `Scrubber` and
`scrubber_for` (plus its helper constants) for backwards compatibility.
"""

from __future__ import annotations

from kg.core.redact import (
    _HEX_RUN,
    _HOME,
    _IP_HOST,
    _KNOWN_KEY,
    _LOOPBACK,
    _RANDOM_RUN,
    LINK_MASK,
    MASK,
    Scrubber,
    load_internal_domains,
    scrubber_for,
)

__all__ = [
    "LINK_MASK",
    "MASK",
    "Scrubber",
    "_HEX_RUN",
    "_HOME",
    "_IP_HOST",
    "_KNOWN_KEY",
    "_LOOPBACK",
    "_RANDOM_RUN",
    "load_internal_domains",
    "scrubber_for",
]
