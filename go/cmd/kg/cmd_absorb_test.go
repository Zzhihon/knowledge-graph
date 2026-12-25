package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeCLITestFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}

func TestAbsorbedCLISyncQueryLintRemindRadarEval(t *testing.T) {
	vault := t.TempDir()
	// Ensure offline mode so tests never contact a live model server.
	t.Setenv("KG_MODEL_SERVER", "")

	writeCLITestFile(t, vault, "config.yaml", `
project:
  name: AbsorbCLI
domains:
  storage:
    label: 存储
    sub_domains: [sqlite]
  backend:
    label: 后端
    sub_domains: [resilience]
`)
	now := time.Now()
	dayRecent := now.AddDate(0, 0, -2).Format("2006-01-02")
	dayWeekAgo := now.AddDate(0, 0, -6).Format("2006-01-02")
	dayOverdue := now.AddDate(0, 0, -20).Format("2006-01-02")
	dayOld := now.AddDate(0, 0, -45).Format("2006-01-02")

	writeCLITestFile(t, vault, "04-Architecture/ke-20261201-wal.md", fmt.Sprintf(`---
id: ke-20261201-wal
title: SQLite WAL 并发读模式
type: architecture
domain:
  - storage
tags:
  - sqlite
status: validated
scope: personal
confidence: 0.9
related:
  - "[[ke-20261202-cb]]"
created: %q
updated: %q
---

SQLite WAL 允许多个只读连接与单个写连接安全并发。
`, dayWeekAgo, dayRecent))
	writeCLITestFile(t, vault, "02-Patterns/ke-20261202-cb.md", fmt.Sprintf(`---
id: ke-20261202-cb
title: 远程模型服务熔断降级
type: pattern
domain:
  - backend
tags:
  - resilience
status: draft
scope: personal
confidence: 0.45
review_date: %q
created: %q
updated: %q
---

当模型服务不可用时，60 秒熔断并降级到 FTS5 BM25 检索。
`, dayOverdue, dayOld, dayOld))
	writeCLITestFile(t, vault, "07-Projects/proj-go-cutover.md", fmt.Sprintf(`---
id: proj-go-cutover
title: Pure Go 架构收敛
type: project
domain:
  - backend
status: active
created: %q
updated: %q
---

主仓收敛为 Pure Go 与 React SPA。
`, dayWeekAgo, dayRecent))

	// 1. `kg lint --json` passes with 0 errors on clean vault.
	lintOut, err := runKGCLI(t, "--vault", vault, "lint", "--json")
	if err != nil {
		t.Fatalf("kg lint clean vault failed: %v\n%s", err, lintOut)
	}
	var lintRep struct {
		Checked int `json:"checked"`
		Errors  int `json:"errors"`
	}
	if err := json.Unmarshal([]byte(lintOut), &lintRep); err != nil || lintRep.Checked != 3 || lintRep.Errors != 0 {
		t.Fatalf("unexpected lint report: err=%v rep=%+v raw=%s", err, lintRep, lintOut)
	}

	// 2. `kg sync --json` auto-builds vault.db on first run and syncs entry_links.
	syncOut, err := runKGCLI(t, "--vault", vault, "sync", "--json")
	if err != nil {
		t.Fatalf("kg sync initial failed: %v\n%s", err, syncOut)
	}
	var syncRep struct {
		OK      bool `json:"ok"`
		Entries int  `json:"entries"`
		Links   int  `json:"links"`
	}
	if err := json.Unmarshal([]byte(syncOut), &syncRep); err != nil || !syncRep.OK || syncRep.Entries != 3 || syncRep.Links < 1 {
		t.Fatalf("unexpected sync output: err=%v rep=%+v raw=%s", err, syncRep, syncOut)
	}

	// Incremental no-op sync succeeds cleanly.
	syncOut2, err := runKGCLI(t, "--vault", vault, "sync")
	if err != nil || !strings.Contains(syncOut2, "均为最新") {
		t.Fatalf("expected incremental no-op sync message, got err=%v out=%q", err, syncOut2)
	}

	// 3. `kg query` with BM25, filters, and --json.
	qOut, err := runKGCLI(t, "--vault", vault, "query", "SQLite WAL", "--mode", "bm25", "--top-k", "5", "--type", "architecture", "--domain", "storage", "--scope", "personal", "--json")
	if err != nil {
		t.Fatalf("kg query failed: %v\n%s", err, qOut)
	}
	var qRep struct {
		Total int `json:"total"`
		Hits  []struct {
			ID string `json:"id"`
		} `json:"hits"`
	}
	if err := json.Unmarshal([]byte(qOut), &qRep); err != nil || qRep.Total != 1 || qRep.Hits[0].ID != "ke-20261201-wal" {
		t.Fatalf("unexpected query result: err=%v rep=%+v raw=%s", err, qRep, qOut)
	}

	// 4. `kg remind --limit 1 --dry-run --json` caps output and surfaces urgent overdue item first.
	remOut, err := runKGCLI(t, "--vault", vault, "remind", "--limit", "1", "--dry-run", "--json")
	if err != nil {
		t.Fatalf("kg remind failed: %v\n%s", err, remOut)
	}
	var remRep struct {
		TotalDue int `json:"total_due"`
		Items    []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(remOut), &remRep); err != nil || remRep.TotalDue < 1 || len(remRep.Items) != 1 || remRep.Items[0].ID != "ke-20261202-cb" {
		t.Fatalf("unexpected remind result: err=%v rep=%+v raw=%s", err, remRep, remOut)
	}

	// 5. `kg radar --days 30 --dry-run --json` reports real non-zero vault totals & projects.
	radOut, err := runKGCLI(t, "--vault", vault, "radar", "--days", "30", "--dry-run", "--json")
	if err != nil {
		t.Fatalf("kg radar failed: %v\n%s", err, radOut)
	}
	var radRep struct {
		TotalEntries  int `json:"total_entries"`
		TotalProjects int `json:"total_projects"`
	}
	if err := json.Unmarshal([]byte(radOut), &radRep); err != nil || radRep.TotalEntries != 3 || radRep.TotalProjects != 1 {
		t.Fatalf("unexpected radar result: err=%v rep=%+v raw=%s", err, radRep, radOut)
	}

	// 6. `kg eval retrieval --mode bm25 --out <json> --json` scores dataset and writes JSON report.
	writeCLITestFile(t, vault, ".kg/eval/retrieval.jsonl",
		`{"q":"SQLite WAL 并发读","expected":["ke-20261201-wal"],"source":"cli-test"}`+"\n"+
			`{"q":"模型服务熔断降级","expected":["ke-20261202-cb"],"source":"cli-test"}`+"\n",
	)
	outPath := filepath.Join(vault, ".kg", "eval", "cli-report.json")
	evalOut, err := runKGCLI(t, "--vault", vault, "eval", "retrieval", "--mode", "bm25", "--out", outPath, "--json")
	if err != nil {
		t.Fatalf("kg eval retrieval failed: %v\n%s", err, evalOut)
	}
	var evalRep struct {
		Retriever string  `json:"retriever"`
		Cases     int     `json:"cases"`
		Hit1      float64 `json:"hit1"`
		MRR10     float64 `json:"mrr10"`
	}
	if err := json.Unmarshal([]byte(evalOut), &evalRep); err != nil || evalRep.Cases != 2 || evalRep.Hit1 != 1.0 {
		t.Fatalf("unexpected eval result: err=%v rep=%+v raw=%s", err, evalRep, evalOut)
	}
	if _, statErr := os.Stat(outPath); statErr != nil {
		t.Fatalf("expected --out file written: %v", statErr)
	}

	// 7. `kg lint` returns non-zero error when schema violation exists.
	writeCLITestFile(t, vault, "01-Principles/ke-bad.md", `---
id: wrong-id
title: Bad
type: principle
domain: scalar-not-list
related_topics: [deprecated]
---
Body.
`)
	badLintOut, badLintErr := runKGCLI(t, "--vault", vault, "lint", "--json")
	if badLintErr == nil {
		t.Fatalf("expected non-zero error from kg lint on schema errors; out=%s", badLintOut)
	}
	if !strings.Contains(badLintOut, `"scalar_domain"`) || !strings.Contains(badLintOut, `"deprecated_related_topics"`) {
		t.Fatalf("expected structured lint codes in JSON output: %s", badLintOut)
	}
}
