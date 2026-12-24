"""Tests for plane `state.db` signal coalescing, availability accuracy, filtering & VACUUM."""

from __future__ import annotations

from typing import TYPE_CHECKING

import pytest

from kg.plane import store
from kg.plane.collectors import CollectContext, Collection, run_collector
from kg.plane.collectors.services import (
    DEFAULT_NOISY_LAUNCHD,
    ServicesCollector,
    load_registry,
    matches_ignore,
)
from kg.plane.heal.report import _availability as report_availability
from kg.plane.queries import availability as queries_availability
from kg.plane.store import DAY, HOUR, Resource, Signal

if TYPE_CHECKING:
    from pathlib import Path

# Hour-aligned timestamp (1_779_998_400 % 3600 == 0) so multi-hour bucket tests are exact.
T0 = 1_779_998_400
TWO_MIN = 120


def _db(tmp_path: Path) -> store.sqlite3.Connection:
    return store.connect(tmp_path / "state.db")


def test_steady_up_signals_coalesce_per_hour_while_preserving_freshness_and_transitions(
    tmp_path: Path,
) -> None:
    conn = _db(tmp_path)
    rid = "service:launchd:com.kg.web"
    store.upsert_resources(conn, [Resource(rid, "service", "kg-web", "services")], now=T0)

    # Simulate 60 identical 2-minute healthy polls across exactly 2 hours (30 polls/hour),
    # with realistic +-1s `started` jitter.
    for i in range(60):
        ts = T0 + i * TWO_MIN
        store.append_signals(
            conn,
            [
                Signal(
                    rid,
                    ts,
                    "up",
                    detail={
                        "pid": 1234,
                        "last_exit": 0,
                        "mode": "keepalive",
                        "runs": 1,
                        "started": T0 - 500 + (i % 2),  # +-1s ps etime jitter
                        "alert": True,
                    },
                )
            ],
        )

    rows = store.list_signals(conn, rid)
    # 2 rows per hour (anchor + weighted sliding heartbeat tip) instead of 60 raw rows.
    assert len(rows) == 4
    assert [(r.ts, r.samples) for r in rows] == [
        (T0, 0),
        (T0 + 29 * TWO_MIN, 29),
        (T0 + 30 * TWO_MIN, 0),
        (T0 + 59 * TWO_MIN, 29),
    ]

    # Latest heartbeat freshness on resource listing reflects the most recent poll.
    (res,) = store.list_resources(conn, kind="service")
    assert res["status"] == "up"
    assert res["status_ts"] == T0 + 59 * TWO_MIN

    # A transition to `down` (and a second `down` for window=2 rules) is NEVER coalesced.
    t_down1 = T0 + 60 * TWO_MIN
    t_down2 = T0 + 61 * TWO_MIN
    t_recover = T0 + 62 * TWO_MIN
    store.append_signals(
        conn,
        [
            Signal(rid, t_down1, "down", detail={"pid": None, "last_exit": 1, "runs": 1}),
            Signal(rid, t_down2, "down", detail={"pid": None, "last_exit": 1, "runs": 1}),
            Signal(rid, t_recover, "up", detail={"pid": 5678, "last_exit": 0, "runs": 2}),
        ],
    )
    after = store.list_signals(conn, rid)
    assert [(s.ts, s.status) for s in after[-3:]] == [
        (t_down1, "down"),
        (t_down2, "down"),
        (t_recover, "up"),
    ]


def test_coalesced_signals_preserve_exact_availability_and_compact_rollups(tmp_path: Path) -> None:
    """60 steady `up` polls across 2 hours + 2 `down` polls must keep exact 60/62 availability
    in both overview queries and weekly reports, and fold cleanly into hourly rollups."""
    conn = _db(tmp_path)
    rid = "service:launchd:com.kg.api"
    store.upsert_resources(conn, [Resource(rid, "service", "kg-api", "services")], now=T0)

    for i in range(60):
        store.append_signals(conn, [Signal(rid, T0 + i * TWO_MIN, "up", detail={"pid": 42})])
    store.append_signals(
        conn,
        [
            Signal(rid, T0 + 60 * TWO_MIN, "down", detail={"pid": None}),
            Signal(rid, T0 + 61 * TWO_MIN, "down", detail={"pid": None}),
        ],
    )

    signals = store.list_signals(conn, rid)
    assert queries_availability(signals) == pytest.approx(round(60 / 62, 4))
    avail, total_samples = report_availability(conn, rid, T0, T0 + 3 * HOUR)
    assert avail == pytest.approx(60 / 62)
    assert total_samples == 62

    # Compact after 40 days: each hour folds into one rollup with exact total sample counts.
    res = store.compact(conn, now=T0 + 40 * DAY)
    assert res.buckets == 3
    rollups = store.list_signals(conn, rid)
    assert [(r.ts, r.status, r.samples) for r in rollups] == [
        (T0, "up", 30),
        (T0 + HOUR, "up", 30),
        (T0 + 2 * HOUR, "down", 2),
    ]
    assert queries_availability(rollups) == pytest.approx(round(60 / 62, 4))
    avail_after, total_after = report_availability(conn, rid, T0, T0 + 3 * HOUR)
    assert avail_after == pytest.approx(60 / 62)
    assert total_after == 62


def test_pid_or_runs_change_prevents_coalescing_so_flapping_is_preserved(tmp_path: Path) -> None:
    conn = _db(tmp_path)
    rid = "service:launchd:com.kg.flappy"
    store.upsert_resources(conn, [Resource(rid, "service", "flappy", "services")], now=T0)

    class _FlappingCollector:
        name = "flappy"

        def __init__(self) -> None:
            self.pid = 100
            self.runs = 1

        def collect(self, ctx: CollectContext) -> Collection:
            return Collection(
                resources=[Resource(rid, "service", "flappy", "flappy")],
                signals=[
                    Signal(
                        rid,
                        ctx.now,
                        "up",
                        detail={
                            "pid": self.pid,
                            "runs": self.runs,
                            "mode": "keepalive",
                            "alert": True,
                        },
                    )
                ],
            )

    col = _FlappingCollector()
    # 4 restarts in 4 minutes -> service.flapping must open.
    opened = False
    for step in range(4):
        col.pid = 100 + step
        col.runs = 1 + step
        res = run_collector(conn, col, ctx=CollectContext(now=T0 + step * 60))
        if any(c.action == "open" and c.rule == "service.flapping" for c in res.changes):
            opened = True
    assert opened, "service.flapping should open when runs increment across polls"

    # Now stabilize for 10 minutes (identical pid/runs -> coalesced, yet flapping MUST close!).
    closed = False
    for step in range(4, 15):
        res = run_collector(conn, col, ctx=CollectContext(now=T0 + step * 60))
        if any(c.action == "close" and c.rule == "service.flapping" for c in res.changes):
            closed = True
    assert closed, "service.flapping must still close when steady heartbeats are coalesced"
    assert len(store.list_signals(conn, rid)) == 5  # 4 distinct restart readings + 1 heartbeat tip


def test_numeric_signals_are_not_coalesced(tmp_path: Path) -> None:
    """Latency/metric readings (`value is not None`) keep every sample for charts."""
    conn = _db(tmp_path)
    rid = "egress:main"
    for i in range(5):
        store.append_signals(conn, [Signal(rid, T0 + i * 60, "up", 120.0, "ms")])
    assert len(store.list_signals(conn, rid)) == 5


def test_compact_with_vacuum_and_safe_vacuum_guards(tmp_path: Path) -> None:
    db_file = tmp_path / "state.db"
    conn = store.connect(db_file)
    rid = "service:port:9000"
    now = T0 + 40 * DAY
    old = [Signal(rid, T0 + i * 60, "up", 10.0 + i, "ms") for i in range(5)]
    store.append_signals(conn, old)

    # Inside an active transaction, vacuum() safely returns False instead of raising.
    with store.transaction(conn):
        assert store.vacuum(conn) is False

    # Outside a transaction, compact(..., vacuum_after=True) folds rows and vacuums cleanly.
    res = store.compact(conn, now=now, vacuum_after=True)
    assert res.folded == 5 and res.buckets == 1 and res.vacuumed is True
    conn.close()

    # On a read-only connection, vacuum() safely returns False.
    ro = store.connect_readonly(db_file)
    try:
        assert store.vacuum(ro) is False
    finally:
        ro.close()

    # On an in-memory DB, vacuum() safely returns False.
    mem = store.connect(":memory:")
    try:
        assert store.vacuum(mem) is False
    finally:
        mem.close()


def test_noisy_launchd_filtering_is_enabled_by_default_and_configurable(tmp_path: Path) -> None:
    assert matches_ignore("com.microsoft.OneDriveLauncher", DEFAULT_NOISY_LAUNCHD)
    assert matches_ignore("com.microsoft.SyncReporter", DEFAULT_NOISY_LAUNCHD)
    assert matches_ignore("com.rogueamoeba.arkaudiod", DEFAULT_NOISY_LAUNCHD)
    assert not matches_ignore("com.kg.web", DEFAULT_NOISY_LAUNCHD)

    # Default registry filters noisy third-party daemons unless explicitly registered.
    vault = tmp_path / "vault"
    (vault / ".kg" / "plane").mkdir(parents=True)
    (vault / ".kg" / "plane" / "services.yaml").write_text(
        "services:\n  com.microsoft.OneDriveLauncher:\n    about: 显式登记就保留\n",
        encoding="utf-8",
    )
    reg = load_registry(vault)
    assert matches_ignore("com.rogueamoeba.arkaudiod", reg.ignore)

    # Collector keeps registered OneDriveLauncher and com.kg.web, drops unregistered arkaudiod.
    def fake_run(argv: list[str], timeout: float = 20) -> str:
        if argv[:2] == ["launchctl", "list"]:
            return (
                "PID\tStatus\tLabel\n"
                "101\t0\tcom.kg.web\n"
                "102\t0\tcom.rogueamoeba.arkaudiod\n"
                "103\t0\tcom.microsoft.SyncReporter\n"
                "104\t0\tcom.microsoft.OneDriveLauncher\n"
            )
        if argv[:1] == ["ps"]:
            return "101 1 01:00\n102 1 01:00\n103 1 01:00\n104 1 01:00\n"
        if argv[:1] == ["lsof"]:
            return ""
        return "runs = 1\n"

    col = ServicesCollector()
    col.launch_agents_dir = tmp_path / "empty-agents"
    collection = col.collect(CollectContext(now=T0, vault=vault, run=fake_run))
    ids = {r.id for r in collection.resources}
    assert "service:launchd:com.kg.web" in ids
    assert "service:launchd:com.microsoft.OneDriveLauncher" in ids
    assert "service:launchd:com.rogueamoeba.arkaudiod" not in ids
    assert "service:launchd:com.microsoft.SyncReporter" not in ids

    # `ignore.filter_noisy: false` disables default noisy filtering.
    (vault / ".kg" / "plane" / "services.yaml").write_text(
        "ignore:\n  filter_noisy: false\n",
        encoding="utf-8",
    )
    reg_off = load_registry(vault)
    assert not matches_ignore("com.rogueamoeba.arkaudiod", reg_off.ignore)
