"""Enforceable static & route-level architecture invariants for the backend.

These tests fail CI/verification immediately if anyone reintroduces:
1. Any circular import cycle inside `kg/`.
2. Any import of `kg.eval.*` from production `kg/` or `agents/` modules.
3. Any import of `agents.api_routes` (or `fastapi`) inside `kg/mcp/`.
4. Any import of CLI modules inside `agents/api_routes/`.
5. Any import of other `kg.*` or `agents.*` packages inside leaf `kg/core/`.
6. Any `/api/*` route missing `local_guard` protection.
"""

from __future__ import annotations

import ast
from pathlib import Path

from fastapi.routing import APIRoute

ROOT = Path(__file__).resolve().parents[1]

# Explicit, narrow allowlist for modules whose sole purpose IS running evaluations.
EVAL_IMPORTERS_ALLOWLIST = frozenset({
    "kg.interfaces.cli.commands.eval",
    "kg.mcp.evaluate",
})

# Explicit allowlist for `/api/*` routes exempt from `local_guard` (currently none).
LOCAL_GUARD_EXEMPT_PATHS: frozenset[str] = frozenset()

# Legacy storage / unused SDK packages permanently banned from `agents/` and `kg/`.
BANNED_LEGACY_IMPORTS = frozenset({
    "weaviate",
    "surrealdb",
    "lancedb",
    "bm25s",
    "openai",
})


def _module_map(pkg_dir: Path) -> dict[str, Path]:
    modules: dict[str, Path] = {}
    for file in sorted(pkg_dir.rglob("*.py")):
        rel = file.relative_to(ROOT).with_suffix("")
        parts = list(rel.parts)
        if parts[-1] == "__init__":
            parts = parts[:-1]
        modules[".".join(parts)] = file
    return modules


def _ast_imported_modules(file: Path) -> set[str]:
    """Return every dotted module/symbol path imported in `file` (top-level and lazy)."""
    tree = ast.parse(file.read_text(encoding="utf-8"), filename=str(file))
    found: set[str] = set()
    for node in ast.walk(tree):
        if isinstance(node, ast.Import):
            for alias in node.names:
                found.add(alias.name)
        elif isinstance(node, ast.ImportFrom) and node.module:
            found.add(node.module)
            for alias in node.names:
                if alias.name != "*":
                    found.add(f"{node.module}.{alias.name}")
    return found


def _tarjan_sccs(edges: dict[str, set[str]]) -> list[list[str]]:
    index: dict[str, int] = {}
    low: dict[str, int] = {}
    stack: list[str] = []
    on_stack: set[str] = set()
    counter = [0]
    cycles: list[list[str]] = []

    def visit(v: str) -> None:
        index[v] = low[v] = counter[0]
        counter[0] += 1
        stack.append(v)
        on_stack.add(v)
        for w in sorted(edges[v]):
            if w not in index:
                visit(w)
                low[v] = min(low[v], low[w])
            elif w in on_stack:
                low[v] = min(low[v], index[w])
        if low[v] == index[v]:
            scc: list[str] = []
            while True:
                w = stack.pop()
                on_stack.remove(w)
                scc.append(w)
                if w == v:
                    break
            if len(scc) > 1:
                cycles.append(sorted(scc))

    for node in sorted(edges):
        if node not in index:
            visit(node)
    return cycles


def test_zero_import_cycles_inside_kg() -> None:
    """Every strongly connected component inside `kg/` must have size 1 (strict DAG)."""
    modules = _module_map(ROOT / "kg")
    edges: dict[str, set[str]] = {m: set() for m in modules}
    for mod, file in modules.items():
        tree = ast.parse(file.read_text(encoding="utf-8"), filename=str(file))
        for node in ast.walk(tree):
            if isinstance(node, ast.Import):
                for alias in node.names:
                    if alias.name in modules and alias.name != mod:
                        edges[mod].add(alias.name)
            elif isinstance(node, ast.ImportFrom) and node.module:
                base = node.module
                for alias in node.names:
                    sub = f"{base}.{alias.name}"
                    if sub in modules and sub != mod:
                        edges[mod].add(sub)
                    elif base in modules and base != mod:
                        edges[mod].add(base)
    cycles = _tarjan_sccs(edges)
    assert cycles == [], f"Circular imports detected inside kg/: {cycles}"


def test_zero_eval_imports_in_production_modules() -> None:
    """No production `kg/` or `agents/` module may import `kg.eval`."""
    offenders: list[tuple[str, str]] = []
    for pkg in ("kg", "agents"):
        for mod, file in _module_map(ROOT / pkg).items():
            if mod == "kg.eval" or mod.startswith("kg.eval.") or mod in EVAL_IMPORTERS_ALLOWLIST:
                continue
            for target in sorted(_ast_imported_modules(file)):
                if target == "kg.eval" or target.startswith("kg.eval."):
                    offenders.append((mod, target))
    assert offenders == [], f"Production modules must not import kg.eval: {offenders}"


def test_mcp_does_not_import_api_routes_or_fastapi() -> None:
    """`kg/mcp/` must never couple to FastAPI or `agents.api_routes`."""
    offenders: list[tuple[str, str]] = []
    for mod, file in _module_map(ROOT / "kg" / "mcp").items():
        for target in sorted(_ast_imported_modules(file)):
            if (
                target == "agents.api_routes"
                or target.startswith("agents.api_routes.")
                or target == "fastapi"
                or target.startswith("fastapi.")
            ):
                offenders.append((mod, target))
    assert offenders == [], f"kg.mcp must not import FastAPI or API routes: {offenders}"


def test_api_routes_do_not_import_cli_modules() -> None:
    """HTTP route handlers under `agents/api_routes/` must not depend on CLI modules."""
    offenders: list[tuple[str, str]] = []
    for mod, file in _module_map(ROOT / "agents" / "api_routes").items():
        for target in sorted(_ast_imported_modules(file)):
            if (
                target == "agents.cli"
                or target.startswith("agents.cli.")
                or target == "kg.interfaces.cli"
                or target.startswith("kg.interfaces.cli.")
            ):
                offenders.append((mod, target))
    assert offenders == [], f"API routes must not import CLI modules: {offenders}"


def test_kg_core_is_leaf_layer() -> None:
    """`kg/core/` must remain zero-internal-dependency leaf primitives."""
    offenders: list[tuple[str, str]] = []
    for mod, file in _module_map(ROOT / "kg" / "core").items():
        for target in sorted(_ast_imported_modules(file)):
            is_agents = target == "agents" or target.startswith("agents.")
            is_non_core_kg = (
                (target == "kg" or target.startswith("kg."))
                and not target.startswith("kg.core")
            )
            if is_agents or is_non_core_kg:
                offenders.append((mod, target))
    assert offenders == [], f"kg.core must not depend on other internal packages: {offenders}"


def _dependency_names(dependant: object) -> set[str]:
    names: set[str] = set()
    call = getattr(dependant, "call", None)
    if call is not None and hasattr(call, "__name__"):
        names.add(call.__name__)
    for child in getattr(dependant, "dependencies", ()) or ():
        names |= _dependency_names(child)
    return names


def test_all_api_routes_covered_by_local_guard() -> None:
    """100% of `/api/*` routes must carry `local_guard` (`require_local_api` or `require_local`)."""
    from agents.api import app

    api_routes = [
        r for r in app.routes if isinstance(r, APIRoute) and r.path.startswith("/api/")
    ]
    assert api_routes, "Expected registered /api/* routes on agents.api.app"

    unguarded: list[tuple[list[str], str]] = []
    for route in api_routes:
        if route.path in LOCAL_GUARD_EXEMPT_PATHS:
            continue
        deps = _dependency_names(route.dependant)
        if not (deps & {"require_local_api", "require_local", "require_same_origin_json"}):
            unguarded.append((sorted(route.methods or ()), route.path))
    assert unguarded == [], f"Unguarded /api/* routes found: {unguarded}"


def test_zero_banned_legacy_storage_imports() -> None:
    """`agents/` and `kg/` must never import removed legacy DB/SDK dependencies."""
    offenders: list[tuple[str, str]] = []
    for pkg in ("agents", "kg"):
        for mod, file in _module_map(ROOT / pkg).items():
            for target in sorted(_ast_imported_modules(file)):
                top = target.split(".", 1)[0]
                if top in BANNED_LEGACY_IMPORTS:
                    offenders.append((mod, target))
    assert offenders == [], f"Banned legacy storage imports found: {offenders}"
