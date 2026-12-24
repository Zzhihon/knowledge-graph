package plane

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	planeStore "github.com/Zzhihon/knowledge-graph/go/internal/store/plane"
)

type fakeHub struct {
	rules     map[string][]string
	paused    map[string]bool
	skippedAt map[string]int64
	calls     []string
}

func (f *fakeHub) PauseCapability(_ context.Context, capName, _ string, _ *int64) (map[string]any, error) {
	f.calls = append(f.calls, "pause:"+capName)
	if f.paused == nil {
		f.paused = map[string]bool{}
	}
	var matched []string
	for name, reqs := range f.rules {
		if sliceContains(reqs, capName) {
			matched = append(matched, name)
		}
	}
	if len(matched) == 0 {
		return nil, &HubActionError{Kind: HubErrNothingRequires, Status: 404, Message: "no rules"}
	}
	f.paused[capName] = true
	return map[string]any{"changed": true, "requires": capName, "rules": matched}, nil
}

func (f *fakeHub) ResumeCapability(_ context.Context, capName string) (map[string]any, error) {
	f.calls = append(f.calls, "resume:"+capName)
	delete(f.paused, capName)
	return map[string]any{"changed": true, "rules": []string{"kg-agent"}, "stillPaused": []string{}}, nil
}

func (f *fakeHub) RunRule(_ context.Context, name, _ string) (map[string]any, error) {
	f.calls = append(f.calls, "run:"+name)
	return map[string]any{"run": 1}, nil
}

func (f *fakeHub) ListRulesRequiring(_ context.Context, capName string) ([]HubRuleRef, error) {
	f.calls = append(f.calls, "list:"+capName)
	var out []HubRuleRef
	for name, reqs := range f.rules {
		if sliceContains(reqs, capName) {
			var sk *int64
			if t, ok := f.skippedAt[name]; ok {
				v := t
				sk = &v
			}
			out = append(out, HubRuleRef{Name: name, Paused: f.paused[capName], SkippedAt: sk})
		}
	}
	return out, nil
}

func TestNotifyLifecycleDedupSilenceRetroAndDryRun(t *testing.T) {
	vault := t.TempDir()
	planeDir := filepath.Join(vault, ".kg", "plane")
	if err := os.MkdirAll(planeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(planeDir, "state.db")
	st, err := planeStore.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	now := int64(1762300000)
	_, err = st.UpsertResources(context.Background(), []planeStore.Resource{
		{ID: "egress:main", Kind: "egress", Name: "main", Source: "egress", Attrs: map[string]any{}},
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	iid, opened, err := st.OpenIncident(context.Background(), planeStore.Incident{
		ResourceID: "egress:main",
		Rule:       "egress.outage",
		OpenedAt:   now,
		Severity:   "warning",
		Summary:    "出口断线：超时",
		Evidence:   map[string]any{"started_at": now - 120},
	})
	if err != nil || !opened {
		t.Fatalf("open incident failed: %v", err)
	}
	_ = st.Close()

	healYAML := `actions:
  egress_pause: auto
notify:
  min_severity: warning
  desktop: true
  webhook_url: https://hooks.example.test/alert
retro:
  min_minutes: 10
`
	if err := os.WriteFile(filepath.Join(planeDir, "heal.yaml"), []byte(healYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	ctxFile := filepath.Join(vault, "autoloop-ctx.json")
	writeCtx := func(payload map[string]any) {
		raw, _ := json.Marshal(payload)
		if err := os.WriteFile(ctxFile, raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeCtx(map[string]any{
		"events": []map[string]any{
			{"id": fmt.Sprintf("plane-incident-%d-opened", iid), "type": "plane.incident.opened"},
		},
	})

	hub := &fakeHub{
		rules:     map[string][]string{"kg-agent": {"egress"}},
		skippedAt: map[string]int64{"kg-agent": now + 300},
	}

	// 1. Dry-run must produce receipt WITHOUT writing notified.json or calling hub/osascript.
	var osascriptCalled bool
	fakeRun := func(_ context.Context, argv []string, _ time.Duration) (string, error) {
		if len(argv) > 0 && argv[0] == "osascript" {
			osascriptCalled = true
		}
		return "", nil
	}
	dryOut, dryReceipt, err := RunNotify(context.Background(), vault, ctxFile, true, hub, fakeRun, now)
	if err != nil {
		t.Fatalf("dry-run notify failed: %v", err)
	}
	if len(dryReceipt.Ask) != 1 || !strings.Contains(dryOut, "```agent-autoloop") {
		t.Fatalf("expected 1 ask card in dry-run receipt, got: %s", dryOut)
	}
	if _, err := os.Stat(NotifiedPath(vault)); !os.IsNotExist(err) {
		t.Fatal("dry-run must not write notified.json")
	}
	if osascriptCalled || len(hub.calls) != 0 {
		t.Fatalf("dry-run must not invoke osascript or hub (osascript=%v calls=%v)", osascriptCalled, hub.calls)
	}

	// 2. Real run: pauses hub egress capability, dispatches desktop notification, writes notified.json.
	t.Setenv("AGENT_AUTOLOOP_RUN", "run-1")
	stRW, err := planeStore.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadHealSpec(vault)
	if err != nil {
		t.Fatal(err)
	}
	var webhookCalled bool
	notifier := NewNotifier(context.Background(), stRW, vault, cfg, now, "run-1", hub, fakeRun, false)
	notifier.Webhook = func(_ context.Context, _ string, _ map[string]any) error {
		webhookCalled = true
		return nil
	}
	data, _ := ReadNotifyContext(ctxFile)
	r1 := notifier.Handle(data)
	if len(r1.Ask) != 1 || !osascriptCalled || !webhookCalled {
		t.Fatalf("expected ask + desktop + webhook on first open (ask=%d osascript=%v webhook=%v)", len(r1.Ask), osascriptCalled, webhookCalled)
	}
	if !hub.paused["egress"] {
		t.Fatalf("expected hub egress capability to be paused, calls=%v", hub.calls)
	}

	// 3. Second distinct run with same opened event must dedup (empty receipt).
	notifier2 := NewNotifier(context.Background(), stRW, vault, cfg, now+60, "run-2", hub, fakeRun, false)
	r2 := notifier2.Handle(data)
	if !r2.Empty() {
		t.Fatalf("expected deduped empty receipt on second run, got %+v", r2.Body())
	}

	// 4. Close incident after 15 minutes -> resumes hub, catches up skipped rule, emits resolve + retro-input!
	closedAt := now + 15*60
	if _, closed, err := stRW.CloseIncident(context.Background(), "egress:main", "egress.outage", closedAt, map[string]any{"ts": closedAt}); err != nil || !closed {
		t.Fatalf("close incident failed: %v", err)
	}
	closeCtx := map[string]any{
		"events": []map[string]any{
			{"id": fmt.Sprintf("plane-incident-%d-closed", iid), "type": "plane.incident.closed"},
		},
		"open": []map[string]any{
			{"card": 99, "title": fmt.Sprintf("[事故 #%d] 出事：出口断线", iid)},
		},
	}
	notifier3 := NewNotifier(context.Background(), stRW, vault, cfg, closedAt, "run-3", hub, fakeRun, false)
	r3 := notifier3.Handle(closeCtx)
	_ = stRW.Close()

	if len(r3.Notice) != 1 || len(r3.Resolve) != 1 || len(r3.Events) != 1 {
		t.Fatalf("expected 1 recovery notice, 1 resolve, 1 retro event; got %+v", r3.Body())
	}
	if r3.Events[0].Type != RetroEventType {
		t.Fatalf("expected incident.retro.ready event, got %+v", r3.Events[0])
	}
	if hub.paused["egress"] {
		t.Fatal("expected egress capability to be resumed on incident close")
	}
	if _, err := os.Stat(filepath.Join(IncidentDir(vault, iid), "retro-input.json")); err != nil {
		t.Fatalf("expected retro-input.json to be written: %v", err)
	}
}

func TestIncidentLinkPendingDoesNotRewriteRetro(t *testing.T) {
	vault := t.TempDir()
	planeDir := filepath.Join(vault, ".kg", "plane")
	debugDir := filepath.Join(vault, "03-Debug")
	for _, d := range []string{planeDir, debugDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	dbPath := filepath.Join(planeDir, "state.db")
	st, err := planeStore.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	iid, _, err := st.OpenIncident(context.Background(), planeStore.Incident{
		ResourceID: "egress:main",
		Rule:       "egress.outage",
		OpenedAt:   1762300000,
		Severity:   "warning",
		Summary:    "出口断线",
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	entryID := fmt.Sprintf("ke-20261224-egress-outage-incident-%d", iid)
	retroContent := fmt.Sprintf(`---
id: %s
title: 出口断线复盘
type: debug
domain: [networking]
tags: [egress]
status: active
scope: personal
source:
  type: incident
  date: 2026-12-24
  context: egress outage
  incident: %d
confidence: 0.9
created: 2026-12-24
updated: 2026-12-24
---

## 现象
出口连续三次超时。

## 根因
上游节点断开。

`+"```mermaid"+`
flowchart TD
  A[上游断开] --> B[出口超时]
`+"```"+`

## 修复
切换至备用节点并恢复。
`, entryID, iid)
	retroPath := filepath.Join(debugDir, entryID+".md")
	if err := os.WriteFile(retroPath, []byte(retroContent), 0o644); err != nil {
		t.Fatal(err)
	}
	beforeInfo, _ := os.Stat(retroPath)

	incDir := IncidentDir(vault, iid)
	if err := os.MkdirAll(incDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(incDir, "result.md"), []byte("已写入 [["+entryID+"]]\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := LinkPendingIncidents(context.Background(), vault, true)
	if err != nil {
		t.Fatalf("LinkPendingIncidents failed: %v", err)
	}
	if !res.OK || len(res.Linked) != 1 || !strings.Contains(res.Output, entryID) {
		t.Fatalf("unexpected link pending result: %+v", res)
	}

	// Ensure retro file was NOT modified.
	afterBytes, _ := os.ReadFile(retroPath)
	afterInfo, _ := os.Stat(retroPath)
	if string(afterBytes) != retroContent || !afterInfo.ModTime().Equal(beforeInfo.ModTime()) {
		t.Fatal("LinkPendingIncidents must never rewrite existing retro notes")
	}

	// Verify DB entry_id updated, and a second run reports nothing to do.
	stRO, err := planeStore.OpenReadOnly(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	inc, err := GetIncident(context.Background(), stRO, iid)
	_ = stRO.Close()
	if err != nil || inc == nil || inc.EntryID == nil || *inc.EntryID != entryID {
		t.Fatalf("expected incident entry_id=%q, got %+v", entryID, inc)
	}

	res2, err := LinkPendingIncidents(context.Background(), vault, true)
	if err != nil || !res2.OK || !strings.HasPrefix(res2.Output, "没事可做") {
		t.Fatalf("expected idempotent no-op on 2nd pending link, got %+v (err=%v)", res2, err)
	}
}

func TestReportAvailabilityCoalescedAndCompactVacuumCLI(t *testing.T) {
	vault := t.TempDir()
	planeDir := filepath.Join(vault, ".kg", "plane")
	if err := os.MkdirAll(planeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vault, "config.yaml"), []byte("project:\n  name: test\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(planeDir, "state.db")
	st, err := planeStore.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	nowRaw := time.Now().Unix()
	now := nowRaw - (nowRaw % planeStore.Hour) // exact current hour boundary
	_, err = st.UpsertResources(context.Background(), []planeStore.Resource{
		{ID: "service:launchd:kg-web", Kind: "service", Name: "kg-web", Source: "services", Attrs: map[string]any{"group": "mine"}},
		{ID: "egress:main", Kind: "egress", Name: "main", Source: "egress", Attrs: map[string]any{}},
	}, now)
	if err != nil {
		t.Fatal(err)
	}

	// Insert 60 steady up readings across 2 hours (coalesced via AppendSignals) + 2 down readings = 60/62 availability!
	var sigs []planeStore.Signal
	h1 := now - 2*planeStore.Hour
	for i := 0; i < 30; i++ {
		sigs = append(sigs, planeStore.Signal{
			ResourceID: "service:launchd:kg-web",
			TS:         h1 + int64(i)*120,
			Status:     "up",
			Detail:     map[string]any{"pid": 100},
		})
	}
	h2 := now - planeStore.Hour
	for i := 0; i < 30; i++ {
		sigs = append(sigs, planeStore.Signal{
			ResourceID: "service:launchd:kg-web",
			TS:         h2 + int64(i)*120,
			Status:     "up",
			Detail:     map[string]any{"pid": 100},
		})
	}
	sigs = append(sigs,
		planeStore.Signal{ResourceID: "service:launchd:kg-web", TS: now - 240, Status: "down"},
		planeStore.Signal{ResourceID: "service:launchd:kg-web", TS: now - 120, Status: "down"},
	)
	if _, err := st.AppendSignals(context.Background(), sigs, true); err != nil {
		t.Fatal(err)
	}

	// Add an old raw signal 40 days ago for compact + vacuum testing.
	oldTS := now - 40*planeStore.Day
	if _, err := st.AppendSignals(context.Background(), []planeStore.Signal{
		{ResourceID: "egress:main", TS: oldTS, Status: "up"},
		{ResourceID: "egress:main", TS: oldTS + 60, Status: "up"},
		{ResourceID: "egress:main", TS: now - 60, Status: "up"},
	}, false); err != nil {
		t.Fatal(err)
	}

	// Open & close a 60-minute warning incident on kg-web.
	if _, _, err := st.OpenIncident(context.Background(), planeStore.Incident{
		ResourceID: "service:launchd:kg-web",
		Rule:       "service.down",
		OpenedAt:   now - 3600,
		Severity:   "warning",
		Summary:    "挂了",
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.CloseIncident(context.Background(), "service:launchd:kg-web", "service.down", now, nil); err != nil {
		t.Fatal(err)
	}

	// Verify exact 60/62 sample-weighted availability in WeeklyReport.
	rows, err := BuildWeeklyReport(context.Background(), st, DefaultHealConfig(), now, 7)
	if err != nil {
		t.Fatalf("BuildWeeklyReport failed: %v", err)
	}
	_ = st.Close()

	var webReport *ResourceReport
	for i := range rows {
		if rows[i].ID == "service:launchd:kg-web" {
			webReport = &rows[i]
			break
		}
	}
	if webReport == nil || webReport.Availability == nil {
		t.Fatalf("missing kg-web report in %+v", rows)
	}
	wantAvail := 60.0 / 62.0
	if math.Abs(*webReport.Availability-wantAvail) > 1e-9 || webReport.Readings != 62 {
		t.Fatalf("expected availability 60/62 (%.6f, readings=62), got %.6f (readings=%d)", wantAvail, *webReport.Availability, webReport.Readings)
	}
	if webReport.IncidentMinutes != 60 || webReport.SpentMinutes != 60 {
		t.Fatalf("expected 60m incident/spent, got %+v", webReport)
	}

	// Test CLI commands: `report --week --json`, `health --json`, `compact --days 30 --vacuum --json`, `collect egress --autoloop`.
	runCLI := func(args ...string) (string, error) {
		var buf bytes.Buffer
		vFlag := vault
		jFlag := false
		cmd := NewCommand(&vFlag, &jFlag)
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)
		cmd.SetArgs(args)
		err := cmd.Execute()
		return buf.String(), err
	}

	reportJSON, err := runCLI("report", "--week", "--json")
	if err != nil {
		t.Fatalf("plane report --week --json failed: %v", err)
	}
	var parsedReports []ResourceReport
	if err := json.Unmarshal([]byte(reportJSON), &parsedReports); err != nil || len(parsedReports) == 0 {
		t.Fatalf("invalid report JSON: %v (%s)", err, reportJSON)
	}

	healthJSON, err := runCLI("health", "--json")
	if err != nil {
		t.Fatalf("plane health --json failed: %v", err)
	}
	var pills []HealthPill
	if err := json.Unmarshal([]byte(healthJSON), &pills); err != nil || len(pills) != 3 {
		t.Fatalf("expected 3 health pills (egress, services, index), got %v (%s)", err, healthJSON)
	}

	compactJSON, err := runCLI("compact", "--days", "30", "--vacuum", "--json")
	if err != nil {
		t.Fatalf("plane compact --vacuum --json failed: %v", err)
	}
	var compactRes planeStore.CompactResult
	if err := json.Unmarshal([]byte(compactJSON), &compactRes); err != nil {
		t.Fatalf("invalid compact JSON: %v (%s)", err, compactJSON)
	}
	if compactRes.Folded != 2 || compactRes.Buckets != 1 || !compactRes.Vacuumed {
		t.Fatalf("expected folded=2 buckets=1 vacuumed=true, got %+v", compactRes)
	}

	// Verify `--autoloop` contract when egress.yaml is absent (exits 0, prints `没事可做：`).
	egressOut, err := runCLI("collect", "egress", "--autoloop")
	if err != nil {
		t.Fatalf("plane collect egress --autoloop failed: %v", err)
	}
	if !strings.HasPrefix(egressOut, "没事可做：egress：0 个资源") {
		t.Fatalf("unexpected autoloop output: %q", egressOut)
	}

	// Verify `status --json` works cleanly.
	statusJSON, err := runCLI("status", "--json")
	if err != nil {
		t.Fatalf("plane status --json failed: %v", err)
	}
	var statusView PlaneStatusView
	if err := json.Unmarshal([]byte(statusJSON), &statusView); err != nil || !statusView.Exists || len(statusView.Collectors) != 5 {
		t.Fatalf("unexpected status view: %+v (err=%v)", statusView, err)
	}
}
