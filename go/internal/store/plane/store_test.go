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
