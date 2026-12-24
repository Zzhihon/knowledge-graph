"""Find what should not be in a shared page: credentials, IP addresses, internal host names.

Canonical implementation lives in `kg.core.redact`; this module re-exports its scanner and
summary helpers for backwards compatibility.
"""

from __future__ import annotations

from kg.core.redact import (
    _DOC_NETS,
    _HEX,
    _IPV4,
    _KNOWN_PREFIX,
    _LABEL,
    _PRIVATE_NETS,
    _RESOLVERS,
    _SECRETISH,
    _VALUE,
    GENERIC_INTERNAL_SUFFIXES,
    KINDS,
    Hit,
    Scanner,
    _credentials,
    _host_pattern,
    _hosts,
    _ips,
    _looks_like_value,
    _mask,
    _mask_ip,
    _random_looking,
    summarize,
)

__all__ = [
    "GENERIC_INTERNAL_SUFFIXES",
    "KINDS",
    "Hit",
    "Scanner",
    "_DOC_NETS",
    "_HEX",
    "_IPV4",
    "_KNOWN_PREFIX",
    "_LABEL",
    "_PRIVATE_NETS",
    "_RESOLVERS",
    "_SECRETISH",
    "_VALUE",
    "_credentials",
    "_host_pattern",
    "_hosts",
    "_ips",
    "_looks_like_value",
    "_mask",
    "_mask_ip",
    "_random_looking",
    "summarize",
]
