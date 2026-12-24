"""Request checks for endpoints that act with the owner's authority on this machine.

- Every `/api/*` request must name a loopback host, which stops DNS rebinding from reading local
  data.
- A write (`POST`/`PUT`/`PATCH`/`DELETE`) must come from a page served by this same origin
  (`Origin`, or `Referer` when the browser sends no `Origin`, equal to `Host`) and pass
  `Sec-Fetch-Site`. JSON endpoints additionally require `Content-Type: application/json`, so a
  cross-site request needs a CORS preflight that this server does not grant to foreign origins.
"""

from __future__ import annotations

from urllib.parse import urlsplit

from fastapi import HTTPException, Request

LOOPBACK = {"127.0.0.1", "localhost", "[::1]", "::1"}
MUTATING_METHODS = frozenset({"POST", "PUT", "PATCH", "DELETE"})

# Mutating endpoints that legitimately do not send `application/json` (multipart uploads and
# bodyless cancel/delete requests). They still require loopback Host + same-origin headers.
NON_JSON_MUTATING_PATHS = frozenset({
    "/api/ingest",
    "/api/ingest/batch",
})


def _hostname(netloc: str) -> str:
    netloc = netloc.strip().lower()
    if netloc.startswith("["):
        return netloc.split("]")[0] + "]"
    return netloc.rsplit(":", 1)[0] if ":" in netloc else netloc


def _is_non_json_mutating(request: Request) -> bool:
    if request.method == "DELETE":
        return True
    path = request.url.path.rstrip("/")
    if path in NON_JSON_MUTATING_PATHS:
        return True
    return path.endswith("/cancel")


def require_local(request: Request) -> None:
    host = request.headers.get("host", "")
    if _hostname(host) not in LOOPBACK:
        raise HTTPException(status_code=403, detail="只接受本机访问")


def require_same_origin(request: Request) -> None:
    require_local(request)
    host = request.headers.get("host", "").strip().lower()
    origin = request.headers.get("origin") or request.headers.get("referer") or ""
    if not origin or origin == "null" or urlsplit(origin).netloc.lower() != host:
        raise HTTPException(status_code=403, detail="只接受本页面发起的请求")
    if request.headers.get("sec-fetch-site", "same-origin") not in ("same-origin", "none"):
        raise HTTPException(status_code=403, detail="只接受本页面发起的请求")


def require_same_origin_json(request: Request) -> None:
    require_same_origin(request)
    kind = request.headers.get("content-type", "").split(";")[0].strip().lower()
    if kind != "application/json":
        raise HTTPException(
            status_code=415, detail="只接受 JSON 请求（Content-Type: application/json）"
        )


def require_local_api(request: Request) -> None:
    """Global dependency applied to all `/api/*` routes in `agents/api.py`.

    - Safe methods (`GET`/`HEAD`/`OPTIONS`): enforce `require_local`.
    - Mutating methods (`POST`/`PUT`/`PATCH`/`DELETE`): enforce `require_same_origin` for
      multipart/bodyless routes and `require_same_origin_json` for all JSON routes.
    """
    if request.method in MUTATING_METHODS:
        if _is_non_json_mutating(request):
            require_same_origin(request)
        else:
            require_same_origin_json(request)
    else:
        require_local(request)
