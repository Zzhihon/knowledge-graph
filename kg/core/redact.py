"""Canonical zero-dependency secret detection, log redaction, sensitive scanning and MCP scrubbing.

This module is a leaf primitive under `kg.core` (no imports from any other `kg.*` or `agents.*`
package). Consolidating `_SECRETISH`, log redaction, sensitive content scanning and structured
MCP scrubbing here eliminates circular dependencies across `eval`, `plane`, `capture`, `retrieval`
and `mcp`, and ensures "looks like a secret" has one canonical definition across the repository.
"""

from __future__ import annotations

import ipaddress
import math
import re
from collections import Counter
from dataclasses import dataclass
from pathlib import Path
from typing import TYPE_CHECKING, Any
from urllib.parse import urlsplit

import yaml

if TYPE_CHECKING:
    from collections.abc import Iterable

# ── Core secret detector (shared by eval mining, log redaction, sensitive scan, progress) ──

SECRETISH = re.compile(
    r"sk-[A-Za-z0-9_-]{12,}|ark-[0-9a-f-]{16,}|AKIA[0-9A-Z]{12,}|gh[pousr]_[A-Za-z0-9]{20,}|"
    r"xox[abp]-|eyJ[A-Za-z0-9_-]{16,}|\b[A-Fa-f0-9]{32,}\b|\b[A-Za-z0-9+/_-]{40,}\b|https?://|"
    r"(?i:api[_ -]?key|secret|token|password|passwd|密钥|密码|口令)\s*(?:[:：=]|是|为)"
)
_SECRETISH = SECRETISH

# ── Log / CLI redactor (`kg.plane.redact`) ──

MASK = "‹已遮›"
LINK_MASK = "‹链接›"

_KEYWORDS = (
    r"api[_ -]?key|access[_ -]?key|secret|token|password|passwd|authorization|cookie|"
    r"密钥|密码|口令"
)
# keyword (possibly inside a longer name: GITHUB_TOKEN, client_secret), separator, value.
_KEY_VALUE = re.compile(
    rf"(?i)((?:[\w-]*(?:{_KEYWORDS})[\w-]*)[\"']?\s*(?:[:：=]|是|为)\s*)"
    r"(?:(bearer|basic|token)\s+)?(\"[^\"]*\"|'[^']*'|[^\s,;&]+)"
)
_BEARER = re.compile(r"(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]{8,}")
_URL = re.compile(r"https?://[^\s\"'<>`]+")
_LOOPBACK_HOSTS = {"127.0.0.1", "localhost", "::1"}


def _link(match: re.Match[str]) -> str:
    url = match.group(0)
    try:
        parts = urlsplit(url)
        host = parts.hostname or ""
    except ValueError:
        return LINK_MASK
    if host not in _LOOPBACK_HOSTS or "@" in parts.netloc:
        return LINK_MASK
    tail = "?" + MASK if parts.query else ""
    return f"{parts.scheme}://{parts.netloc}{parts.path}{tail}"


def _looks_like_path(text: str, start: int, token: str) -> bool:
    """`\\b[A-Za-z0-9+/_-]{40,}\\b` also catches file paths; keep those that are plainly paths."""
    if start > 0 and text[start - 1] in "/~.":
        return True
    segments = token.split("/")
    return len(segments) >= 4 and max(len(s) for s in segments) < 24


def _token(text: str) -> str:
    out, last = [], 0
    for m in SECRETISH.finditer(text):
        token = m.group(0)
        # Links and "keyword:" were handled above; what is left of them here is already masked.
        if token.startswith(("http://", "https://")) \
                or token.rstrip().endswith((":", "：", "=", "是", "为")):
            continue
        if "/" in token and _looks_like_path(text, m.start(), token):
            continue
        out.append(text[last:m.start()])
        out.append(MASK)
        last = m.end()
    out.append(text[last:])
    return "".join(out)


def redact(text: str) -> str:
    """Return `text` with keys, tokens, passwords and non-local links masked."""
    text = _URL.sub(_link, text)
    text = _KEY_VALUE.sub(
        lambda m: f"{m.group(1)}{m.group(2) + ' ' if m.group(2) else ''}{MASK}", text
    )
    text = _BEARER.sub(lambda m: f"{m.group(1)} {MASK}", text)
    return _token(text)


# ── Sensitive content scanner (`kg.plane.sensitive`) ──

GENERIC_INTERNAL_SUFFIXES = (
    "internal", "intranet", "corp", "lan", "localdomain", "home.arpa", "cluster.local", "svc",
)

KINDS = {
    "credential": "凭据",
    "private_ip": "私网 IP",
    "public_ip": "公网 IP",
    "internal_host": "内网主机",
}

_IPV4 = re.compile(r"(?<![\w.])(?:\d{1,3}\.){3}\d{1,3}(?![\w.]*\d)")
_HEX = re.compile(r"[A-Fa-f0-9]+")
_KNOWN_PREFIX = re.compile(r"sk-|ark-|AKIA|gh[pousr]_|xox[abp]-|eyJ")
_LABEL = re.compile(r"(?i:api[_ -]?key|secret|token|password|passwd|密钥|密码|口令)")
_VALUE = re.compile(r"\s*[`'\"]?([^\s`'\"<>，。,;；]{8,})")
_DOC_NETS = tuple(
    ipaddress.ip_network(n)
    for n in ("192.0.2.0/24", "198.51.100.0/24", "203.0.113.0/24")
)
_RESOLVERS = frozenset({
    "1.1.1.1", "1.0.0.1", "8.8.8.8", "8.8.4.4", "9.9.9.9", "149.112.112.112",
    "208.67.222.222", "114.114.114.114", "223.5.5.5", "223.6.6.6",
    "119.29.29.29", "180.76.76.76",
})
_PRIVATE_NETS = tuple(
    ipaddress.ip_network(n)
    for n in ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "169.254.0.0/16")
)


@dataclass(frozen=True)
class Hit:
    kind: str  # one of KINDS
    sample: str  # masked
    offset: int
    end: int  # what `redact` covers: the secret itself (for `password: x`, only the value)


def _mask(text: str, keep: int = 4) -> str:
    if len(text) <= keep:
        return "*" * len(text)
    return text[:keep] + "…" + ("*" * min(4, len(text) - keep))


def _mask_ip(ip: str) -> str:
    a, b, *_ = ip.split(".")
    return f"{a}.{b}.*.*"


def _looks_like_value(raw: str) -> bool:
    """A value after `password:` that could be a secret: has a digit or symbol, not a word."""
    return bool(re.search(r"\d", raw) and re.search(r"[A-Za-z]", raw)) or bool(
        re.search(r"[^\w一-鿿]", raw) and len(raw) >= 12
    )


def _random_looking(token: str) -> bool:
    """A long run that reads like a key, not like a path or an identifier."""
    if sum(token.count(c) for c in "/_-") > 3:
        return False
    if not (
        sum(c.isupper() for c in token) >= 2
        and sum(c.islower() for c in token) >= 2
        and sum(c.isdigit() for c in token) >= 2
    ):
        return False
    counts = Counter(token)
    entropy = -sum(n / len(token) * math.log2(n / len(token)) for n in counts.values())
    return entropy >= 4.2


def _credentials(text: str) -> Iterable[Hit]:
    for m in SECRETISH.finditer(text):
        found = m.group(0)
        if found.lower() in ("http://", "https://") or _HEX.fullmatch(found):
            continue
        if (
            not _KNOWN_PREFIX.match(found)
            and not _LABEL.match(found)
            and not _random_looking(found)
        ):
            continue
        if _LABEL.match(found):
            value = _VALUE.match(text, m.end())
            if not value or not _looks_like_value(value.group(1)):
                continue
            yield Hit(
                "credential",
                f"{found.strip()} " + _mask(value.group(1), 2),
                value.start(1),
                value.end(1),
            )
            continue
        yield Hit("credential", _mask(found), m.start(), m.end())


def _ips(text: str) -> Iterable[Hit]:
    for m in _IPV4.finditer(text):
        try:
            ip = ipaddress.ip_address(m.group(0))
        except ValueError:
            continue
        if (
            ip.is_loopback
            or ip.is_unspecified
            or str(ip) in _RESOLVERS
            or any(ip in n for n in _DOC_NETS)
        ):
            continue
        kind = "private_ip" if any(ip in n for n in _PRIVATE_NETS) else "public_ip"
        yield Hit(kind, _mask_ip(m.group(0)), m.start(), m.end())


def _host_pattern(suffixes: Iterable[str]) -> re.Pattern[str] | None:
    clean = sorted(
        {s.strip().strip(".").lower() for s in suffixes if s and s.strip(". ")},
        key=len,
        reverse=True,
    )
    if not clean:
        return None
    alts = "|".join(re.escape(s) for s in clean)
    return re.compile(
        rf"(?<![\w.-])((?:[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?\.)+(?:{alts}))"
        rf"(?![\w-])",
        re.IGNORECASE,
    )


def _hosts(text: str, pattern: re.Pattern[str] | None) -> Iterable[Hit]:
    if pattern is None:
        return
    for m in pattern.finditer(text):
        host = m.group(1)
        if "example" in host.lower().split("."):
            continue  # RFC 2606 style placeholders in docs
        first, _, rest = host.partition(".")
        yield Hit("internal_host", f"{_mask(first, 2)}.{rest}", m.start(1), m.end(1))


class Scanner:
    """Compiled once per run; `internal_domains` are extra host suffixes from the local config."""

    def __init__(self, internal_domains: Iterable[str] = ()) -> None:
        self.hosts = _host_pattern((*GENERIC_INTERNAL_SUFFIXES, *internal_domains))

    def scan(self, text: str) -> list[Hit]:
        hits = [*_credentials(text), *_ips(text), *_hosts(text, self.hosts)]
        return sorted(hits, key=lambda h: h.offset)

    def redact(self, text: str) -> str:
        """The text with every hit replaced by `[已遮盖]` (for the search index)."""
        out, last = [], 0
        for hit in self.scan(text):
            if hit.offset < last:
                continue
            out += [text[last:hit.offset], "[已遮盖]"]
            last = hit.end
        out.append(text[last:])
        return "".join(out)


def summarize(hits: Iterable[Hit], samples: int = 3) -> list[dict[str, object]]:
    """[{kind, label, count, samples}] per kind, most frequent first, for signal detail."""
    by_kind: dict[str, list[str]] = {}
    for h in hits:
        by_kind.setdefault(h.kind, []).append(h.sample)
    counts = Counter({k: len(v) for k, v in by_kind.items()})
    return [
        {
            "kind": k,
            "label": KINDS[k],
            "count": n,
            "samples": list(dict.fromkeys(by_kind[k]))[:samples],
        }
        for k, n in counts.most_common()
    ]


# ── Local internal-domains loader (avoids importing kg.plane.collectors.artifacts) ──


def load_internal_domains(vault: Any) -> tuple[str, ...]:
    """Read `sensitive.internal_domains` from `<vault>/.kg/plane/artifacts.yaml` safely."""
    if vault is None:
        return ()
    cfg_file = Path(vault) / ".kg" / "plane" / "artifacts.yaml"
    if not cfg_file.exists():
        return ()
    try:
        raw = yaml.safe_load(cfg_file.read_text(encoding="utf-8")) or {}
    except Exception:  # noqa: BLE001 - a broken local config must not open the filter
        return ()
    if not isinstance(raw, dict):
        return ()
    sensitive = raw.get("sensitive") or {}
    if not isinstance(sensitive, dict):
        return ()
    return tuple(str(d) for d in (sensitive.get("internal_domains") or ()))


# ── Structured scrubber (`kg.mcp.scrub`) ──

_KNOWN_KEY = re.compile(
    r"sk-[A-Za-z0-9_-]{12,}|ark-[0-9a-f-]{16,}|AKIA[0-9A-Z]{12,}|"
    r"gh[pousr]_[A-Za-z0-9]{20,}|xox[abp]-|eyJ[A-Za-z0-9_-]{16,}"
)
_IP_HOST = re.compile(r"^\d{1,3}(?:\.\d{1,3}){3}$|:")
_LOOPBACK = {"127.0.0.1", "localhost", "::1"}
_HEX_RUN = re.compile(r"\b[A-Fa-f0-9]{32,}\b")
_RANDOM_RUN = re.compile(r"\b[A-Za-z0-9+/_-]{24,}\b")  # `SECRETISH` only looks at 40+
_HOME = re.compile(r"/(?:Users|home)/[^/\s\"'`]+")


class Scrubber:
    def __init__(self, internal_domains: tuple[str, ...] = ()) -> None:
        self.scanner = Scanner(internal_domains)

    def text(self, text: str) -> str:
        text = _URL.sub(_link, text)
        text = _KEY_VALUE.sub(
            lambda m: f"{m.group(1)}{m.group(2) + ' ' if m.group(2) else ''}{MASK}", text
        )
        text = _BEARER.sub(lambda m: f"{m.group(1)} {MASK}", text)
        out, last = [], 0
        for hit in self.scanner.scan(text):
            if hit.offset < last:
                continue
            out += [text[last:hit.offset], MASK]
            last = hit.end
        out.append(text[last:])
        text = _HEX_RUN.sub(MASK, "".join(out))
        text = _RANDOM_RUN.sub(lambda m: MASK if _random_looking(m.group(0)) else m.group(0), text)
        return _HOME.sub("~", text)

    def url(self, url: str) -> str:
        try:
            parts = urlsplit(url.strip())
            host = parts.hostname or ""
        except ValueError:
            return LINK_MASK
        if (
            parts.scheme not in ("http", "https")
            or not host
            or "@" in parts.netloc
            or " " in url.strip()
        ):
            return self.text(url)
        if (
            (_IP_HOST.search(host) and host not in _LOOPBACK)
            or _KNOWN_KEY.search(url)
            or self.scanner.scan(f" {host} ")
        ):
            return LINK_MASK
        tail = ("?" + MASK if parts.query else "") + ("#" + MASK if parts.fragment else "")
        return f"{parts.scheme}://{parts.netloc}{parts.path}{tail}"

    def scrub(self, value: Any, key: str = "") -> Any:
        if isinstance(value, str):
            return self.url(value) if key == "url" else self.text(value)
        if isinstance(value, dict):
            return {self.text(str(k)): self.scrub(v, str(k)) for k, v in value.items()}
        if isinstance(value, (list, tuple)):
            return [self.scrub(v, key) for v in value]
        return value


def scrubber_for(vault: Any) -> Scrubber:
    """A scrubber that also knows the internal domains listed in the local artifacts config."""
    return Scrubber(load_internal_domains(vault))
