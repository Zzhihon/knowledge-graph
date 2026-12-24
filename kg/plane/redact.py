"""Mask what looks like a secret before local text (log tails, command lines) is shown.

Canonical implementation lives in `kg.core.redact`; this module re-exports its log redaction
symbols for backwards compatibility.
"""

from __future__ import annotations

from kg.core.redact import (
    _BEARER,
    _KEY_VALUE,
    _KEYWORDS,
    _LOOPBACK_HOSTS,
    _SECRETISH,
    _URL,
    LINK_MASK,
    MASK,
    _link,
    _looks_like_path,
    _token,
    redact,
)

__all__ = [
    "LINK_MASK",
    "MASK",
    "_BEARER",
    "_KEYWORDS",
    "_KEY_VALUE",
    "_LOOPBACK_HOSTS",
    "_SECRETISH",
    "_URL",
    "_link",
    "_looks_like_path",
    "_token",
    "redact",
]
