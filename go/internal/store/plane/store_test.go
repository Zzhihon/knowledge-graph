package plane

import (
	"context"
	"math"
	"path/filepath"
	"testing"
)

// Hour-aligned Unix timestamp (1779998400 % 3600 == 0), matching tests/test_plane_coalescing.py.
const (
	testT0     = int64(1_779_998_400)
	testTwoMin = int64(120)
)

func TestResourceIDs(t *testing.T) {
	id, err := MakeID("service", "launchd", "com.kg.web")
	if err != nil || id != "service:launchd:com.kg.web" {
		t.Fatalf("MakeID = %q, %v", id, err)
	}
	kind, parts, err := ParseID(id)
	if err != nil || kind != "service" || len(parts) != 2 || parts[1] != "com.kg.web" {
		t.Fatalf("ParseID = %q, %v, %v", kind, parts, err)
	}
	if IsValidID("bogus:foo") || IsValidID("service:bad space") || IsValidID("service:") {
		t.Fatal("expected invalid ids to fail validation")
	}
}

func TestCoalescedSignalsPreserveExact60Over62AvailabilityAndCompactRollups(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer st.Close()

	rid := "service:launchd:com.kg.api"
	upRes, err := st.UpsertResources(ctx, []Resource{
		{ID: rid, Kind: "service", Name: "kg-api", Source: "services"},
	}, testT0)
	if err != nil || len(upRes.New) != 1 {
		t.Fatalf("UpsertResources = %+v, %v", upRes, err)
	}

	// Simulate 60 identical 2-minute healthy polls across 2 hours (30 polls/hour)
	// with realistic +-1s volatile `started` jitter.
	for i := range 60 {
		ts := testT0 + int64(i)*testTwoMin
		_, err := st.AppendSignals(ctx, []Signal{
			{
				ResourceID: rid,
				TS:         ts,
				Status:     "up",
				Detail: map[string]any{
					"pid":     42,
					"runs":    1,
					"started": testT0 - 500 + int64(i%2),
				},
			},
		}, true)
		if err != nil {
			t.Fatalf("AppendSignals poll %d failed: %v", i, err)
		}
	}

	// Expect exactly 4 rows: 2 per hour (anchor samples=0 + sliding heartbeat tip samples=29).
	steadyRows, err := st.ListSignals(ctx, rid, nil, nil, 0)
	if err != nil {
		t.Fatalf("ListSignals failed: %v", err)
	}
	if len(steadyRows) != 4 {
		t.Fatalf("expected 4 coalesced rows, got %d: %+v", len(steadyRows), steadyRows)
	}
	wantSteady := [][2]int64{
		{testT0, 0},
		{testT0 + 29*testTwoMin, 29},
		{testT0 + 30*testTwoMin, 0},
		{testT0 + 59*testTwoMin, 29},
	}
	for i, w := range wantSteady {
		if steadyRows[i].TS != w[0] || int64(steadyRows[i].Samples) != w[1] {
			t.Fatalf("row %d = (ts=%d, samples=%d), want (%d, %d)", i, steadyRows[i].TS, steadyRows[i].Samples, w[0], w[1])
		}
	}

	// Append 2 consecutive `down` readings (never coalesced).
	if _, err := st.AppendSignals(ctx, []Signal{
		{ResourceID: rid, TS: testT0 + 60*testTwoMin, Status: "down", Detail: map[string]any{"pid": nil}},
		{ResourceID: rid, TS: testT0 + 61*testTwoMin, Status: "down", Detail: map[string]any{"pid": nil}},
	}, true); err != nil {
		t.Fatalf("AppendSignals down failed: %v", err)
	}

	allRows, err := st.ListSignals(ctx, rid, nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(allRows) != 6 {
		t.Fatalf("expected 6 rows after 2 down polls, got %d", len(allRows))
	}

	// Verify exact 60/62 availability in both queries.Availability and ReportAvailability.
	wantRounded := math.Round(60.0/62.0*10000) / 10000
	avail := Availability(allRows)
	if avail == nil || math.Abs(*avail-wantRounded) > 1e-9 {
		t.Fatalf("Availability = %v, want %v", avail, wantRounded)
	}
	repAvail, totalSamples, err := st.ReportAvailability(ctx, rid, testT0, testT0+3*Hour)
	if err != nil {
		t.Fatal(err)
	}
	if repAvail == nil || math.Abs(*repAvail-60.0/62.0) > 1e-9 || totalSamples != 62 {
		t.Fatalf("ReportAvailability = (%v, %d), want (%v, 62)", repAvail, totalSamples, 60.0/62.0)
	}

	// Compact after 40 days + VacuumAfter=true: exact rollups (30, 30, 2) and vacuumed=true.
	cres, err := st.Compact(ctx, CompactOptions{Now: testT0 + 40*Day, VacuumAfter: true})
	if err != nil {
		t.Fatalf("Compact failed: %v", err)
	}
	if cres.Buckets != 3 || cres.Folded != 6 || !cres.Vacuumed {
		t.Fatalf("unexpected CompactResult: %+v", cres)
	}

	rollups, err := st.ListSignals(ctx, rid, nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(rollups) != 3 {
		t.Fatalf("expected 3 hourly rollups, got %d: %+v", len(rollups), rollups)
	}
	wantRollups := []struct {
		ts      int64
		status  string
		samples int
	}{
		{testT0, "up", 30},
		{testT0 + Hour, "up", 30},
		{testT0 + 2*Hour, "down", 2},
	}
	for i, w := range wantRollups {
		if rollups[i].TS != w.ts || rollups[i].Status != w.status || rollups[i].Samples != w.samples {
			t.Fatalf("rollup %d = (%d, %s, %d), want (%d, %s, %d)",
				i, rollups[i].TS, rollups[i].Status, rollups[i].Samples, w.ts, w.status, w.samples)
		}
	}

	// Availability must stay identical after compaction!
	availAfter := Availability(rollups)
	if availAfter == nil || math.Abs(*availAfter-wantRounded) > 1e-9 {
		t.Fatalf("Availability after compact = %v, want %v", availAfter, wantRounded)
	}
	repAfter, totAfter, err := st.ReportAvailability(ctx, rid, testT0, testT0+3*Hour)
	if err != nil {
		t.Fatal(err)
	}
	if repAfter == nil || math.Abs(*repAfter-60.0/62.0) > 1e-9 || totAfter != 62 {
		t.Fatalf("ReportAvailability after compact = (%v, %d), want (%v, 62)", repAfter, totAfter, 60.0/62.0)
	}
}

func TestNumericSignalsAndDetailChangesDoNotCoalesce(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Numeric latency measurements are never coalesced.
	ms := "ms"
	for i := range 5 {
		v := 120.0 + float64(i)
		if _, err := st.AppendSignals(ctx, []Signal{
			{ResourceID: "egress:main", TS: testT0 + int64(i)*60, Status: "up", Value: &v, Unit: &ms},
		}, true); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := st.ListSignals(ctx, "egress:main", nil, nil, 0)
	if err != nil || len(rows) != 5 {
		t.Fatalf("expected 5 numeric signal rows, got %d (err=%v)", len(rows), err)
	}

	// Vacuum on in-memory store safely returns false without error.
	if vac, err := st.Vacuum(ctx); err != nil || vac {
		t.Fatalf("in-memory Vacuum = (%v, %v), want (false, nil)", vac, err)
	}
}

func TestCoalescingIgnoresVolatileTelemetryAndPreservesStateTransitions(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer st.Close()

	// 1. Real production scheduled cron (`com.bt1q.claude-chain-probe`): `runs` increments
	// every tick (`11226 -> 11227 -> 11229 -> 11231`) while status stays steady `asleep`.
	cronID := "service:launchd:com.bt1q.claude-chain-probe"
	runsSeq := []int{11226, 11227, 11229, 11231, 11233}
	for i, runs := range runsSeq {
		if _, err := st.AppendSignals(ctx, []Signal{
			{
				ResourceID: cronID,
				TS:         testT0 + int64(i)*testTwoMin,
				Status:     "asleep",
				Detail: map[string]any{
					"alert": false, "expected_port": nil, "group": "tool", "health": nil,
					"last_exit": 0, "loaded": true, "mode": "scheduled", "pid": nil,
					"port_ok": nil, "ports": []int{}, "runs": runs, "started": nil,
				},
			},
		}, true); err != nil {
			t.Fatalf("append cron poll %d: %v", i, err)
		}
	}
	cronRows, err := st.ListSignals(ctx, cronID, nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(cronRows) != 2 || cronRows[0].Samples != 0 || cronRows[1].Samples != 4 {
		t.Fatalf("scheduled cron should coalesce to 2 rows (0, 4), got %+v", cronRows)
	}
	if gotRuns := asInt(cronRows[1].Detail["runs"]); gotRuns != 11233 {
		t.Fatalf("tip detail must retain latest runs=11233, got %d", gotRuns)
	}

	// 2. Alerting `keepalive` job: `runs` increments MUST NOT coalesce (preserves `service.flapping`).
	flapID := "service:launchd:com.kg.keepalive"
	for i := range 4 {
		if _, err := st.AppendSignals(ctx, []Signal{
			{
				ResourceID: flapID,
				TS:         testT0 + int64(i)*60,
				Status:     "up",
				Detail: map[string]any{
					"alert": true, "mode": "keepalive", "pid": 500, "runs": 1 + i,
				},
			},
		}, true); err != nil {
			t.Fatal(err)
		}
	}
	flapRows, err := st.ListSignals(ctx, flapID, nil, nil, 0)
	if err != nil || len(flapRows) != 4 {
		t.Fatalf("alerting keepalive runs change must not coalesce; got %d rows (err=%v)", len(flapRows), err)
	}

	// 3. Volatile telemetry keys (`latency_ms`, `elapsed_ms`, `rss`, `cpu`, `uptime`,
	// `checked_at`, `ts`, nested `health.ms`) + +-2s `started` jitter coalesce cleanly,
	// while >2s `started` jump or `port_ok`/`last_exit`/`loaded`/`alert` changes break coalescing.
	webID := "service:launchd:kg-web"
	startedJitter := []int64{testT0 - 500, testT0 - 499, testT0 - 498, testT0 - 500}
	for i, started := range startedJitter {
		if _, err := st.AppendSignals(ctx, []Signal{
			{
				ResourceID: webID,
				TS:         testT0 + int64(i)*testTwoMin,
				Status:     "up",
				Detail: map[string]any{
					"pid": 2399, "mode": "keepalive", "alert": true, "loaded": true,
					"last_exit": 0, "port_ok": true, "runs": 1, "started": started,
					"latency_ms": 1.2 + float64(i), "elapsed_ms": 10 + i, "elapsed": i,
					"rss": 12000 + i*100, "cpu": 0.5 + float64(i)*0.1,
					"uptime": 3600 + i*120, "checked_at": testT0 + int64(i)*testTwoMin,
					"ts":     testT0 + int64(i)*testTwoMin,
					"health": map[string]any{"url": "http://127.0.0.1:8765/health", "code": 200, "ok": true, "ms": 1.1 + float64(i)},
				},
			},
		}, true); err != nil {
			t.Fatal(err)
		}
	}
	webRows, err := st.ListSignals(ctx, webID, nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(webRows) != 2 || webRows[0].Samples != 0 || webRows[1].Samples != 3 {
		t.Fatalf("volatile telemetry + +-2s started jitter should coalesce to [0, 3], got %+v", webRows)
	}
	if gotUptime := asInt(webRows[1].Detail["uptime"]); gotUptime != 3600+3*120 {
		t.Fatalf("sliding tip must preserve latest detail payload, got uptime=%d", gotUptime)
	}

	// Now verify state-bearing changes break coalescing: port_ok=false and alert=false,
	// while unchanged pid still tolerates derived `started` skew (e.g. macOS sleep/wake).
	if _, err := st.AppendSignals(ctx, []Signal{
		{
			ResourceID: webID,
			TS:         testT0 + 4*testTwoMin,
			Status:     "up",
			Detail: map[string]any{
				"pid": 2399, "mode": "keepalive", "alert": true, "loaded": true,
				"last_exit": 0, "port_ok": true, "runs": 1, "started": testT0 - 380, // sleep skew, same pid
				"health": map[string]any{"url": "http://127.0.0.1:8765/health", "code": 200, "ok": true, "ms": 1.0},
			},
		},
		{
			ResourceID: webID,
			TS:         testT0 + 5*testTwoMin,
			Status:     "up",
			Detail: map[string]any{
				"pid": 2399, "mode": "keepalive", "alert": true, "loaded": true,
				"last_exit": 0, "port_ok": false, "runs": 1, "started": testT0 - 380,
				"health": map[string]any{"url": "http://127.0.0.1:8765/health", "code": 200, "ok": true, "ms": 1.0},
			},
		},
		{
			ResourceID: webID,
			TS:         testT0 + 6*testTwoMin,
			Status:     "up",
			Detail: map[string]any{
				"pid": 2399, "mode": "keepalive", "alert": false, "loaded": true,
				"last_exit": 0, "port_ok": false, "runs": 1, "started": testT0 - 380,
				"health": map[string]any{"url": "http://127.0.0.1:8765/health", "code": 200, "ok": true, "ms": 1.0},
			},
		},
	}, true); err != nil {
		t.Fatal(err)
	}
	webRowsAfter, err := st.ListSignals(ctx, webID, nil, nil, 0)
	if err != nil || len(webRowsAfter) != 4 || webRowsAfter[1].Samples != 4 {
		t.Fatalf("expected 4 rows with tip samples=4 after sleep skew + 2 state changes, got %+v (err=%v)", webRowsAfter, err)
	}

	// Without pid/pids identity, `started` tolerates +-2s jitter but splits on larger jumps.
	noPidID := "service:launchd:com.kg.nopid"
	for i, started := range []int64{testT0 - 500, testT0 - 499, testT0 - 498, testT0 - 400} {
		if _, err := st.AppendSignals(ctx, []Signal{
			{
				ResourceID: noPidID,
				TS:         testT0 + int64(i)*testTwoMin,
				Status:     "up",
				Detail:     map[string]any{"started": started, "loaded": true},
			},
		}, true); err != nil {
			t.Fatal(err)
		}
	}
	noPidRows, err := st.ListSignals(ctx, noPidID, nil, nil, 0)
	if err != nil || len(noPidRows) != 3 || noPidRows[1].Samples != 2 {
		t.Fatalf("no-pid started +-2s jitter should coalesce first 3 and split on +100s jump, got %+v (err=%v)", noPidRows, err)
	}

	// 4. Remote heartbeat service (`service:remote:mac-air:local.ticket-monitor`):
	// fluctuating `value` (`unit="s"`) + `heartbeat_age_s` coalesces while up, updating tip value/detail.
	remoteID := "service:remote:mac-air:local.ticket-monitor"
	unitS := "s"
	ages := []float64{5, 4, 29, 28, 12}
	for i, age := range ages {
		v := age
		if _, err := st.AppendSignals(ctx, []Signal{
			{
				ResourceID: remoteID,
				TS:         testT0 + int64(i)*300,
				Status:     "up",
				Value:      &v,
				Unit:       &unitS,
				Detail: map[string]any{
					"alert": true, "group": "mine", "heartbeat_age_s": int(age),
					"loaded": true, "mode": "keepalive", "pid": 878, "reachable": true,
					"runs": 1, "state": "running", "fares": []any{"HKG-NRT"},
				},
			},
		}, true); err != nil {
			t.Fatal(err)
		}
	}
	remRows, err := st.ListSignals(ctx, remoteID, nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(remRows) != 2 || remRows[0].Samples != 0 || remRows[1].Samples != 4 {
		t.Fatalf("remote heartbeat service should coalesce to [0, 4], got %+v", remRows)
	}
	if remRows[1].Value == nil || *remRows[1].Value != 12 || asInt(remRows[1].Detail["heartbeat_age_s"]) != 12 {
		t.Fatalf("remote tip must keep latest value/heartbeat_age_s=12, got val=%v det=%+v", remRows[1].Value, remRows[1].Detail)
	}

	// 5. Discrete count gauges (`session` turns, `project` sessions) coalesce when value is equal
	// and split immediately when value increments.
	sessID := "session:claude:abc"
	unitTurns := "turns"
	turns := []float64{3, 3, 3, 3, 4}
	for i, tv := range turns {
		v := tv
		if _, err := st.AppendSignals(ctx, []Signal{
			{
				ResourceID: sessID,
				TS:         testT0 + int64(i)*300,
				Status:     "degraded",
				Value:      &v,
				Unit:       &unitTurns,
				Detail:     map[string]any{"state": "waiting"},
			},
		}, true); err != nil {
			t.Fatal(err)
		}
	}
	sessRows, err := st.ListSignals(ctx, sessID, nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(sessRows) != 3 || sessRows[0].Samples != 0 || sessRows[1].Samples != 3 || sessRows[2].Samples != 0 || *sessRows[2].Value != 4 {
		t.Fatalf("discrete turns gauge should yield [0, 3, 0(val=4)], got %+v", sessRows)
	}

	// 6. Non-alerting `down` (`homebrew.mxcl.mysql`, alert=false) & steady `unknown` (`com.multica.imate`)
	// coalesce cleanly while preserving exact availability weights!
	mysqlID := "service:launchd:homebrew.mxcl.mysql"
	for i := range 10 {
		if _, err := st.AppendSignals(ctx, []Signal{
			{
				ResourceID: mysqlID,
				TS:         testT0 + int64(i)*testTwoMin,
				Status:     "down",
				Detail: map[string]any{
					"alert": false, "mode": "keepalive", "loaded": true,
					"last_exit": 0, "pid": nil, "runs": 67647 + i*12,
				},
			},
		}, true); err != nil {
			t.Fatal(err)
		}
	}
	// Plus 2 up readings -> exact 2/12 availability.
	for i := 10; i < 12; i++ {
		if _, err := st.AppendSignals(ctx, []Signal{
			{
				ResourceID: mysqlID,
				TS:         testT0 + int64(i)*testTwoMin,
				Status:     "up",
				Detail: map[string]any{
					"alert": false, "mode": "keepalive", "loaded": true,
					"last_exit": 0, "pid": 999, "runs": 67767,
				},
			},
		}, true); err != nil {
			t.Fatal(err)
		}
	}
	mysqlRows, err := st.ListSignals(ctx, mysqlID, nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(mysqlRows) != 4 || mysqlRows[0].Samples != 0 || mysqlRows[1].Samples != 9 {
		t.Fatalf("non-alerting down should coalesce to [0, 9] + 2 up rows, got %+v", mysqlRows)
	}
	repAvail, totalSamples, err := st.ReportAvailability(ctx, mysqlID, testT0, testT0+Hour)
	if err != nil {
		t.Fatal(err)
	}
	if repAvail == nil || math.Abs(*repAvail-2.0/12.0) > 1e-9 || totalSamples != 12 {
		t.Fatalf("ReportAvailability = (%v, %d), want (%v, 12)", repAvail, totalSamples, 2.0/12.0)
	}
}

func TestIncidentsQueriesAndReadOnlyEnforcement(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "state.db")
	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}

	now := testT0 + 1000
	_, err = st.UpsertResources(ctx, []Resource{
		{ID: "egress:main", Kind: "egress", Name: "main", Source: "egress"},
		{ID: "service:launchd:com.kg.web", Kind: "service", Name: "kg-web", Source: "services"},
		{
			ID: "project:kg", Kind: "project", Name: "knowledge-graph", Source: SessionsCollector,
			Attrs: map[string]any{"name": "knowledge-graph", "stage": "active", "last_action": now - 60},
		},
		{
			ID: "project:stale-app", Kind: "project", Name: "stale-app", Source: SessionsCollector,
			Attrs: map[string]any{"name": "stale-app", "stage": "stalled", "last_action": now - 5*Day},
		},
		{
			ID: "session:claude:s1", Kind: "session", Name: "s1", Source: SessionsCollector,
			Attrs: map[string]any{"source": "claude", "project": "knowledge-graph", "state": "waiting", "last_active": now - 120},
		},
		{
			ID: "artifact:local:plan-go", Kind: "artifact", Name: "Go Rewrite Plan", Source: "artifacts",
			Attrs: map[string]any{"title": "Go Rewrite Plan", "project": "knowledge-graph", "origin": "orca"},
		},
	}, now)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := st.AppendSignals(ctx, []Signal{
		{ResourceID: "egress:main", TS: now - 60, Status: "up"},
		{ResourceID: "service:launchd:com.kg.web", TS: now - 60, Status: "down"},
	}, true); err != nil {
		t.Fatal(err)
	}

	// Open & duplicate incident check + close evidence merge.
	incID, created, err := st.OpenIncident(ctx, Incident{
		ResourceID: "service:launchd:com.kg.web",
		Rule:       "service.down",
		OpenedAt:   now - 300,
		Severity:   "critical",
		Summary:    "kg-web down",
		Evidence:   map[string]any{"exit": 1},
	})
	if err != nil || !created || incID == 0 {
		t.Fatalf("OpenIncident = (%d, %v, %v)", incID, created, err)
	}
	if _, dupCreated, err := st.OpenIncident(ctx, Incident{
		ResourceID: "service:launchd:com.kg.web",
		Rule:       "service.down",
		OpenedAt:   now - 200,
		Severity:   "critical",
	}); err != nil || dupCreated {
		t.Fatalf("duplicate OpenIncident should not create: created=%v err=%v", dupCreated, err)
	}
	if closedID, closed, err := st.CloseIncident(ctx, "service:launchd:com.kg.web", "service.down", now, map[string]any{"recovered": true}); err != nil || !closed || closedID != incID {
		t.Fatalf("CloseIncident = (%d, %v, %v)", closedID, closed, err)
	}
	_ = st.Close()

	// Verify read-only store can run every read query and rejects writes.
	ro, err := OpenReadOnly(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly failed: %v", err)
	}
	defer ro.Close()

	health, err := ro.QueryHealth(ctx, nil, now)
	if err != nil || len(health) != 2 {
		t.Fatalf("QueryHealth = %+v, %v", health, err)
	}
	if health[0].Status != "up" || health[1].Status != "down" {
		t.Fatalf("unexpected health statuses: egress=%s services=%s", health[0].Status, health[1].Status)
	}

	pv, err := ro.QueryProjects(ctx, now)
	if err != nil || pv.Count != 2 || len(pv.Attention.Waiting) != 1 || len(pv.Attention.Stalled) != 1 {
		t.Fatalf("QueryProjects = %+v, %v", pv, err)
	}

	sv, err := ro.QuerySessions(ctx, SessionFilter{Project: "knowledge-graph", State: "waiting"}, now)
	if err != nil || sv.Count != 1 {
		t.Fatalf("QuerySessions = %+v, %v", sv, err)
	}

	incs, err := ro.QueryIncidents(ctx, IncidentFilter{ResourceID: "service:launchd:com.kg.web"})
	if err != nil || len(incs) != 1 || incs[0].ClosedAt == nil || incs[0].Evidence["closed"] == nil {
		t.Fatalf("QueryIncidents = %+v, %v", incs, err)
	}

	arts, err := ro.FindArtifacts(ctx, "Go Rewrite", 5)
	if err != nil || len(arts) != 1 || arts[0].Artifact.ID != "artifact:local:plan-go" {
		t.Fatalf("FindArtifacts = %+v, %v", arts, err)
	}

	if vac, err := ro.Vacuum(ctx); err != nil || vac {
		t.Fatalf("read-only Vacuum = (%v, %v), want (false, nil)", vac, err)
	}
	if _, err := ro.AppendSignals(ctx, []Signal{{ResourceID: "egress:main", TS: now, Status: "up"}}, false); err == nil {
		t.Fatal("read-only plane store must reject writes")
	}
}
