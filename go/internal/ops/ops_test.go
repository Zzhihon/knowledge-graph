package ops

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	"github.com/Zzhihon/knowledge-graph/go/internal/store/plane"
)

func writeOpsFile(t *testing.T, root, rel, content string) string {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
	return full
}

func TestRunRemindPrioritizationAndAlertFatigueCap(t *testing.T) {
	vault := t.TempDir()
	now := time.Date(2026, 12, 25, 9, 0, 0, 0, shanghaiLocation())

	// 1. Explicit overdue review_date + low confidence (highest priority)
	writeOpsFile(t, vault, "01-Principles/ke-urgent.md", `---
id: ke-urgent
title: Urgent Review Entry
type: principle
domain: [architecture]
status: validated
confidence: 0.4
review_date: "2026-12-01"
created: "2026-11-01"
---
Body.
`)

	// 2. Low confidence without review_date (second tier)
	writeOpsFile(t, vault, "02-Patterns/ke-lowconf.md", `---
id: ke-lowconf
title: Low Confidence Pattern
type: pattern
domain: [golang]
status: draft
confidence: 0.3
created: "2026-12-20"
---
Body.
`)

	// 3. 20 stale unreviewed entries across 8 domains (triggers alert fatigue cap)
	for i := 0; i < 20; i++ {
		dom := fmt.Sprintf("domain-%02d", i%8)
		id := fmt.Sprintf("ke-stale-%02d", i)
		writeOpsFile(t, vault, "03-Debug/"+id+".md", fmt.Sprintf(`---
id: %s
title: Stale Entry %02d
type: debug
domain: [%s]
status: validated
confidence: 0.9
created: "2026-10-%02d"
---
Body.
`, id, i, dom, (i%28)+1))
	}

	// 4. Superseded entry must be excluded
	writeOpsFile(t, vault, "03-Debug/ke-superseded.md", `---
id: ke-superseded
title: Old Superseded
type: debug
domain: [golang]
status: superseded
review_date: "2026-01-01"
---
Body.
`)

	// Dry-run must NOT call NotifyFn or create log file.
	notified := 0
	logPath := filepath.Join(vault, "scripts", ".reminder.log")
	repDry, err := RunRemind(context.Background(), vault, RemindOptions{
		Limit:   10,
		DryRun:  true,
		Notify:  true,
		Now:     func() time.Time { return now },
		LogPath: logPath,
		NotifyFn: func(_ context.Context, _, _ string) error {
			notified++
			return nil
		},
	})
	if err != nil {
		t.Fatalf("RunRemind dry-run failed: %v", err)
	}
	if notified != 0 {
		t.Fatalf("dry-run must not invoke notify, called %d times", notified)
	}
	if _, err := os.Stat(logPath); err == nil {
		t.Fatalf("dry-run must not write log file")
	}
	if repDry.TotalDue != 22 {
		t.Fatalf("TotalDue=%d, want 22 (excluded superseded)", repDry.TotalDue)
	}
	if len(repDry.Items) != 10 {
		t.Fatalf("len(Items)=%d, want capped at 10", len(repDry.Items))
	}
	if repDry.Items[0].ID != "ke-urgent" {
		t.Fatalf("top priority item=%q, want ke-urgent", repDry.Items[0].ID)
	}
	if repDry.Items[1].ID != "ke-lowconf" {
		t.Fatalf("second priority item=%q, want ke-lowconf", repDry.Items[1].ID)
	}
	if len(repDry.TopDomains) > defaultRemindTopDomains {
		t.Fatalf("TopDomains=%d exceeds cap %d", len(repDry.TopDomains), defaultRemindTopDomains)
	}
	if utf8.RuneCountInString(repDry.Summary) > maxNotificationRunes {
		t.Fatalf("summary too long (%d runes): %q", utf8.RuneCountInString(repDry.Summary), repDry.Summary)
	}
	if !strings.Contains(repDry.Summary, "共 22 条待复习") {
		t.Fatalf("summary missing total count: %q", repDry.Summary)
	}

	// Real --notify invokes NotifyFn once and logs.
	var gotTitle, gotMsg string
	repNotify, err := RunRemind(context.Background(), vault, RemindOptions{
		Limit:   5,
		DryRun:  false,
		Notify:  true,
		Now:     func() time.Time { return now },
		LogPath: logPath,
		NotifyFn: func(_ context.Context, title, msg string) error {
			notified++
			gotTitle = title
			gotMsg = msg
			return nil
		},
	})
	if err != nil {
		t.Fatalf("RunRemind notify failed: %v", err)
	}
	if notified != 1 || !repNotify.Notified {
		t.Fatalf("expected 1 notification, got notified=%d rep.Notified=%v", notified, repNotify.Notified)
	}
	if gotTitle == "" || !strings.Contains(gotMsg, "优先 5 条") {
		t.Fatalf("unexpected notification payload: title=%q msg=%q", gotTitle, gotMsg)
	}
	if _, err := os.Stat(logPath); err != nil {
		t.Fatalf("expected reminder log written: %v", err)
	}
}

func TestRunRadarRealVaultCountsProjectsAndPlaneHealth(t *testing.T) {
	ctx := context.Background()
	vault := t.TempDir()
	now := time.Date(2026, 12, 25, 9, 30, 0, 0, shanghaiLocation())

	writeOpsFile(t, vault, "config.yaml", `
project:
  name: RadarTest
domains:
  golang:
    label: Go 工程
    icon: "GO"
    sub_domains:
      - concurrency
      - runtime
  k8s:
    label: Kubernetes
    icon: "K8S"
    sub_domains:
      - networking
`)

	// New entry within 7 days (frontmatter created)
	writeOpsFile(t, vault, "02-Patterns/ke-new.md", `---
id: ke-new
title: Go Concurrency Pattern
type: pattern
domain: [golang]
tags: [concurrency, runtime]
depth: deep
confidence: 0.9
status: validated
created: "2026-12-23"
updated: "2026-12-23"
---
Body.
`)

	// Old created, recently updated within 7 days
	writeOpsFile(t, vault, "03-Debug/ke-upd.md", `---
id: ke-upd
title: Updated Runtime Debug
type: debug
domain: [golang]
depth: intermediate
confidence: 0.85
status: validated
created: "2026-09-01"
updated: "2026-12-24"
---
Body.
`)

	// Entry without frontmatter dates -> falls back to file mtime!
	mtimeFile := writeOpsFile(t, vault, "05-Research/ke-mtime.md", `---
id: ke-mtime
title: Mtime Fallback Note
type: research
domain: [k8s]
tags: [networking]
confidence: 0.8
status: draft
---
Body.
`)
	recentMtime := now.Add(-24 * time.Hour)
	if err := os.Chtimes(mtimeFile, recentMtime, recentMtime); err != nil {
		t.Fatalf("chtimes: %v", err)
	}

	// Active project & idle project
	writeOpsFile(t, vault, "07-Projects/proj-active.md", `---
id: proj-active
title: Active Project
type: project
domain: [golang]
status: active
created: "2026-10-01"
updated: "2026-12-24"
---
Body.
`)
	idleFile := writeOpsFile(t, vault, "07-Projects/proj-idle.md", `---
id: proj-idle
title: Idle Project
type: project
domain: [k8s]
status: paused
created: "2026-08-01"
updated: "2026-08-15"
---
Body.
`)
	oldMtime := now.AddDate(0, -3, 0)
	_ = os.Chtimes(idleFile, oldMtime, oldMtime)

	// Populate state.db for plane weekly health
	pStore, err := plane.Open(ctx, core.VaultPaths(vault).StateDB)
	if err != nil {
		t.Fatalf("open state.db: %v", err)
	}
	nowTS := now.Unix()
	_, _ = pStore.UpsertResources(ctx, []plane.Resource{
		{ID: "egress:main", Kind: "egress", Name: "主出口", Source: "egress"},
		{ID: "service:launchd:kg-web", Kind: "service", Name: "kg-web", Source: "services"},
	}, nowTS)
	_, _ = pStore.AppendSignals(ctx, []plane.Signal{
		{ResourceID: "egress:main", TS: nowTS - 60, Status: "up"},
		{ResourceID: "service:launchd:kg-web", TS: nowTS - 60, Status: "degraded"},
	}, false)
	_, _, _ = pStore.OpenIncident(ctx, plane.Incident{
		ResourceID: "service:launchd:kg-web",
		Rule:       "service.health",
		OpenedAt:   nowTS - 3600,
		Severity:   "critical",
		Summary:    "slow health",
	})
	_ = pStore.Close()

	rep, err := RunRadar(ctx, vault, RadarOptions{
		Days:   7,
		DryRun: true,
		Notify: true,
		Now:    func() time.Time { return now },
		NotifyFn: func(_ context.Context, _, _ string) error {
			t.Fatal("dry-run must not send notification")
			return nil
		},
	})
	if err != nil {
		t.Fatalf("RunRadar failed: %v", err)
	}
	if rep.TotalEntries != 5 {
		t.Fatalf("TotalEntries=%d, want 5 (must not report 0)", rep.TotalEntries)
	}
	if rep.NewEntries != 1 {
		t.Fatalf("NewEntries=%d, want 1", rep.NewEntries)
	}
	if rep.UpdatedEntries < 2 {
		t.Fatalf("UpdatedEntries=%d, want >= 2 (updated + mtime fallback + active project)", rep.UpdatedEntries)
	}
	if rep.TotalProjects != 2 || rep.ActiveProjects != 1 {
		t.Fatalf("projects total=%d active=%d, want 2/1", rep.TotalProjects, rep.ActiveProjects)
	}
	if !rep.PlaneHealth.Available || rep.PlaneHealth.OpenIncidents != 1 || rep.PlaneHealth.CriticalOpen != 1 {
		t.Fatalf("unexpected plane health: %+v", rep.PlaneHealth)
	}
	if strings.Contains(rep.Summary, "共 0 条目") || !strings.Contains(rep.Summary, "全库 5 条") {
		t.Fatalf("radar summary regression: %q", rep.Summary)
	}
}

func TestRunRadarWithoutStateDBDoesNotCreateDB(t *testing.T) {
	vault := t.TempDir()
	writeOpsFile(t, vault, "01-Principles/ke-one.md", `---
id: ke-one
title: One
type: principle
domain: [golang]
created: "2026-12-24"
---
Body.
`)
	rep, err := RunRadar(context.Background(), vault, RadarOptions{
		Days: 7,
		Now:  func() time.Time { return time.Date(2026, 12, 25, 9, 0, 0, 0, shanghaiLocation()) },
	})
	if err != nil {
		t.Fatalf("RunRadar failed: %v", err)
	}
	if rep.PlaneHealth.Available {
		t.Fatalf("expected plane health unavailable when state.db missing")
	}
	if _, err := os.Stat(core.VaultPaths(vault).StateDB); err == nil {
		t.Fatalf("RunRadar must not create state.db on read-only scan")
	}
}
