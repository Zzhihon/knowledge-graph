package eval

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Zzhihon/knowledge-graph/go/internal/retrieval"
)

func TestScoreCasesMetricsParity(t *testing.T) {
	cases := []Case{
		{Q: "a", Expected: []string{"x"}},      // hit at rank 1
		{Q: "b", Expected: []string{"y", "z"}}, // y at rank 3, z missing
		{Q: "c", Expected: []string{"w"}},      // miss
		{Q: "d", Expected: []string{}},         // unlabelled: skipped
	}
	ranked := map[string][]string{
		"a": {"x", "q"},
		"b": {"q", "r", "y"},
		"c": {"q"},
		"d": {"x"},
	}

	res := ScoreCases(context.Background(), "fake", func(_ context.Context, q string, _ int) ([]string, error) {
		return ranked[q], nil
	}, cases, 10, nil)

	if res.Cases != 3 {
		t.Fatalf("Cases=%d, want 3", res.Cases)
	}
	if math.Abs(res.Hit1-1.0/3.0) > 1e-9 {
		t.Fatalf("Hit1=%v, want %v", res.Hit1, 1.0/3.0)
	}
	if math.Abs(res.Recall5-(1.0+0.5+0.0)/3.0) > 1e-9 {
		t.Fatalf("Recall5=%v, want %v", res.Recall5, 1.5/3.0)
	}
	if math.Abs(res.Recall10-(1.0+0.5+0.0)/3.0) > 1e-9 {
		t.Fatalf("Recall10=%v, want %v", res.Recall10, 1.5/3.0)
	}
	wantMRR := (1.0 + 1.0/3.0) / 3.0
	if math.Abs(res.MRR10-wantMRR) > 1e-9 {
		t.Fatalf("MRR10=%v, want %v", res.MRR10, wantMRR)
	}
	if len(res.Misses) != 1 || res.Misses[0].Q != "c" {
		t.Fatalf("Misses=%+v, want single miss for 'c'", res.Misses)
	}
}

func TestScoreCasesLatencyExcludesErrors(t *testing.T) {
	base := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	// started, case1 start/end (10ms), case2 start/end (30ms), case3 start/end (100ms, error), finish
	offsets := []time.Duration{
		0,
		0, 10 * time.Millisecond,
		1 * time.Second, 1030 * time.Millisecond,
		2 * time.Second, 2100 * time.Millisecond,
		3 * time.Second,
	}
	idx := 0
	clock := func() time.Time {
		if idx >= len(offsets) {
			return base.Add(9 * time.Second)
		}
		tm := base.Add(offsets[idx])
		idx++
		return tm
	}

	cases := []Case{
		{Q: "a", Expected: []string{"x"}},
		{Q: "b", Expected: []string{"x"}},
		{Q: "c", Expected: []string{"x"}},
	}
	res := ScoreCases(context.Background(), "timed", func(_ context.Context, q string, _ int) ([]string, error) {
		if q == "c" {
			return nil, errors.New("boom")
		}
		return []string{"x"}, nil
	}, cases, 10, clock)

	if res.Errors != 1 {
		t.Fatalf("Errors=%d, want 1", res.Errors)
	}
	if res.P50MS == nil || *res.P50MS != 10.0 || res.P95MS == nil || *res.P95MS != 30.0 {
		t.Fatalf("p50/p95=%v/%v, want 10.0/30.0", res.P50MS, res.P95MS)
	}
	if res.PerCase[2].Rank == nil || *res.PerCase[2].Rank != -1 {
		t.Fatalf("failed case rank=%v, want -1", res.PerCase[2].Rank)
	}
	if len(res.Misses) != 1 || !strings.Contains(res.Misses[0].Error, "boom") {
		t.Fatalf("expected boom error miss, got %+v", res.Misses)
	}
}

func TestPercentileNearestRank(t *testing.T) {
	if got := Percentile(nil, 0.5); got != nil {
		t.Fatalf("expected nil for empty slice, got %v", *got)
	}
	if got := Percentile([]float64{5.0}, 0.95); got == nil || *got != 5.0 {
		t.Fatalf("single element p95=%v, want 5.0", got)
	}
	vals := make([]float64, 20)
	for i := range vals {
		vals[i] = float64(i + 1)
	}
	p50 := Percentile(vals, 0.5)
	p95 := Percentile(vals, 0.95)
	if p50 == nil || *p50 != 10.0 || p95 == nil || *p95 != 19.0 {
		t.Fatalf("p50/p95=%v/%v, want 10.0/19.0", p50, p95)
	}
}

func TestRunRetrievalEvalEndToEndBM25AndOutFile(t *testing.T) {
	ctx := context.Background()
	vault := t.TempDir()

	writeFile := func(rel, content string) {
		full := filepath.Join(vault, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeFile("04-Architecture/ke-wal.md", `---
id: ke-wal
title: SQLite WAL 并发读模式
type: architecture
domain: [storage]
status: validated
---

SQLite WAL 模式支持多连接并发只读与单写连接隔离。
`)
	writeFile("02-Patterns/ke-circuit.md", `---
id: ke-circuit
title: 模型服务熔断器模式
type: pattern
domain: [backend]
status: validated
---

远程推理不可用时触发 60 秒熔断并降级到 FTS5 BM25 检索。
`)

	// Build offline vault.db index (no model server).
	client := retrieval.NewModelClient(retrieval.ModelClientOptions{})
	ix := retrieval.NewIndexer(vault, client)
	if _, err := ix.Rebuild(ctx, retrieval.IndexOptions{Granularity: "entry"}); err != nil {
		t.Fatalf("rebuild vault.db: %v", err)
	}

	dataset := DefaultDatasetPath(vault)
	writeFile(".kg/eval/retrieval.jsonl",
		`{"q":"SQLite WAL 并发读","expected":["ke-wal"],"source":"test"}`+"\n"+
			`{"q":"模型服务熔断降级","expected":["ke-circuit"],"source":"test"}`+"\n"+
			`{"q":"无关问题","expected":[],"source":"test"}`+"\n",
	)

	rep, err := RunRetrievalEval(ctx, vault, Options{
		DatasetPath: dataset,
		Mode:        "bm25",
		TopK:        10,
		ModelClient: client,
	})
	if err != nil {
		t.Fatalf("RunRetrievalEval failed: %v", err)
	}
	if len(rep.Results) != 1 {
		t.Fatalf("len(Results)=%d, want 1", len(rep.Results))
	}
	sc := rep.Results[0]
	if sc.Cases != 2 || sc.Hit1 != 1.0 || sc.Recall5 != 1.0 || sc.Recall10 != 1.0 || sc.MRR10 != 1.0 || sc.Errors != 0 {
		t.Fatalf("unexpected bm25 score: %+v", sc)
	}

	outPath := filepath.Join(vault, ".kg", "eval", "out.json")
	if err := WriteReportJSON(outPath, rep); err != nil {
		t.Fatalf("WriteReportJSON failed: %v", err)
	}
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read outPath: %v", err)
	}
	var decoded Score
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal saved report: %v", err)
	}
	if decoded.Retriever != "bm25" || decoded.Hit1 != 1.0 {
		t.Fatalf("decoded report mismatch: %+v", decoded)
	}
}
