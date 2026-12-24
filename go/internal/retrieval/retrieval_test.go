package retrieval

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	"github.com/Zzhihon/knowledge-graph/go/internal/store/vault"
)

func encodeTestMatrix(t *testing.T, vecs [][]float32) map[string]any {
	t.Helper()
	rows := len(vecs)
	cols := len(vecs[0])
	flat := make([]float32, 0, rows*cols)
	for _, v := range vecs {
		flat = append(flat, v...)
	}
	blob, err := core.EncodeVector(flat)
	if err != nil {
		t.Fatalf("encode test matrix: %v", err)
	}
	return map[string]any{
		"shape": []int{rows, cols},
		"data":  base64.StdEncoding.EncodeToString(blob),
	}
}

func makeDeterministicVec(text string) []float32 {
	low := strings.ToLower(text)
	v := []float32{0.1, 0.1, 0.1, 0.1}
	if strings.Contains(low, "sqlite") || strings.Contains(low, "wal") {
		v[0] = 1.0
	}
	if strings.Contains(low, "redis") || strings.Contains(low, "cache") {
		v[1] = 1.0
	}
	if strings.Contains(low, "kubernetes") || strings.Contains(low, "k8s") {
		v[2] = 1.0
	}
	if strings.Contains(low, "proxy") || strings.Contains(low, "egress") {
		v[3] = 1.0
	}
	core.NormalizeInPlace(v)
	return v
}

func TestModelClientEmbedRerankAndCircuitBreaker(t *testing.T) {
	var failMode atomic.Bool
	var embedCalls atomic.Int32
	var rerankCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			if failMode.Load() {
				http.Error(w, "model server overloaded", http.StatusServiceUnavailable)
				return
			}
			_ = json.NewEncoder(w).Encode(ModelHealth{OK: true, Device: "mps", Loaded: []string{"embed:BAAI/bge-m3"}})
		case "/embed":
			embedCalls.Add(1)
			if failMode.Load() {
				http.Error(w, "model server overloaded", http.StatusServiceUnavailable)
				return
			}
			var req embedRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			vecs := make([][]float32, len(req.Texts))
			for i, txt := range req.Texts {
				vecs[i] = makeDeterministicVec(req.Prompt + txt)
			}
			_ = json.NewEncoder(w).Encode(encodeTestMatrix(t, vecs))
		case "/rerank":
			rerankCalls.Add(1)
			if failMode.Load() {
				http.Error(w, "model server overloaded", http.StatusServiceUnavailable)
				return
			}
			var req rerankRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			scores := make([]float64, len(req.Passages))
			for i, p := range req.Passages {
				if strings.Contains(strings.ToLower(p), strings.ToLower(req.Query)) {
					scores[i] = 0.95 - float64(i)*0.01
				} else {
					scores[i] = 0.2
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"scores": scores})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	client := NewModelClient(ModelClientOptions{
		BaseURL:  srv.URL,
		Cooldown: 60 * time.Second,
		Now:      func() time.Time { return now },
	})

	ctx := context.Background()
	h, err := client.Health(ctx)
	if err != nil || !h.OK || h.Device != "mps" {
		t.Fatalf("Health failed: h=%+v err=%v", h, err)
	}

	vecs, err := client.EmbedDocuments(ctx, DefaultEmbedModel, []string{"SQLite WAL 模式", "Redis 缓存穿透"}, 8)
	if err != nil || len(vecs) != 2 || len(vecs[0]) != 4 {
		t.Fatalf("EmbedDocuments failed: len=%d err=%v", len(vecs), err)
	}

	scores, err := client.Rerank(ctx, DefaultRerankModel, "sqlite", []string{"unrelated", "sqlite wal"}, 512)
	if err != nil || len(scores) != 2 || scores[1] <= scores[0] {
		t.Fatalf("Rerank unexpected: scores=%v err=%v", scores, err)
	}

	// Trip the circuit breaker.
	failMode.Store(true)
	callsBefore := embedCalls.Load()
	if _, err := client.EmbedQuery(ctx, DefaultEmbedModel, "sqlite"); err == nil {
		t.Fatal("expected error when model server fails")
	}
	if embedCalls.Load() != callsBefore+1 {
		t.Fatalf("expected 1 failed attempt, got %d", embedCalls.Load()-callsBefore)
	}
	if client.IsAvailable() {
		t.Fatal("expected circuit breaker to be open")
	}

	// During cooldown, calls must short-circuit immediately without hitting HTTP.
	if _, err := client.EmbedQuery(ctx, DefaultEmbedModel, "sqlite"); !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("expected ErrCircuitOpen during cooldown, got %v", err)
	}
	if embedCalls.Load() != callsBefore+1 {
		t.Fatalf("circuit breaker did not block HTTP call during cooldown")
	}

	// Advance clock past 60s cooldown and restore server.
	failMode.Store(false)
	now = now.Add(61 * time.Second)
	if !client.IsAvailable() {
		t.Fatal("expected circuit breaker to close after cooldown")
	}
	if _, err := client.EmbedQuery(ctx, DefaultEmbedModel, "sqlite"); err != nil {
		t.Fatalf("expected recovery after cooldown, got %v", err)
	}
}

func setupTestVault(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	mustWrite := func(rel, content string) {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("config.yaml", `
project:
  name: Test Vault
agent:
  model: claude-sonnet-4-20250514
  embedding_dim: 4
`)
	mustWrite("04-Architecture/ke-20261201-sqlite-wal.md", `---
id: ke-20261201-sqlite-wal
title: SQLite WAL 并发读写隔离
type: architecture
domain:
  - storage
tags:
  - sqlite
  - wal
status: validated
scope: personal
confidence: 0.92
related:
  - "[[ke-20261202-redis-cache]]"
created: "2026-12-01"
updated: "2026-12-01"
---

## 原理

SQLite 开启 WAL 后支持读写并发，读连接池使用 OpenRO 保持查询只读。
参考 [[ke-20261203-k8s-probes|探针设计]]。
`)
	mustWrite("02-Patterns/ke-20261202-redis-cache.md", `---
id: ke-20261202-redis-cache
title: Redis 缓存击穿与布隆过滤器
type: pattern
domain:
  - cache
tags:
  - redis
status: validated
scope: personal
confidence: 0.85
created: "2026-12-02"
---

使用互斥锁和逻辑过期防止热点 key 失效导致数据库雪崩。
`)
	mustWrite("03-Debug/ke-20261203-k8s-probes.md", `---
id: ke-20261203-k8s-probes
title: Kubernetes 存活探针误杀排查
type: debug
domain:
  - k8s
tags:
  - kubernetes
status: superseded
scope: personal
confidence: 0.75
created: "2026-12-03"
---

旧版 Kubernetes 探针超时导致重启，已被新方案替代。
`)
	return dir
}

func TestIndexerRebuildUpdateLinksAndHybridSearch(t *testing.T) {
	vaultRoot := setupTestVault(t)
	ctx := context.Background()

	var offline atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if offline.Load() {
			http.Error(w, "offline", http.StatusServiceUnavailable)
			return
		}
		switch r.URL.Path {
		case "/embed":
			var req embedRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			vecs := make([][]float32, len(req.Texts))
			for i, txt := range req.Texts {
				vecs[i] = makeDeterministicVec(txt)
			}
			_ = json.NewEncoder(w).Encode(encodeTestMatrix(t, vecs))
		case "/rerank":
			var req rerankRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			scores := make([]float64, len(req.Passages))
			for i, p := range req.Passages {
				if strings.Contains(strings.ToLower(p), "wal") {
					scores[i] = 0.99
				} else {
					scores[i] = 0.10
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"scores": scores})
		}
	}))
	defer srv.Close()

	client := NewModelClient(ModelClientOptions{BaseURL: srv.URL, Cooldown: 60 * time.Second})
	ix := NewIndexer(vaultRoot, client)

	rep, err := ix.Rebuild(ctx, IndexOptions{Granularity: "entry"})
	if err != nil {
		t.Fatalf("Rebuild failed: %v", err)
	}
	if rep.Entries != 3 || rep.Chunks != 3 || rep.Links != 2 {
		t.Fatalf("unexpected rebuild report: %+v", rep)
	}

	// Verify entry_links populated in vault.db.
	roStore, err := vault.OpenReadOnly(ctx, ix.DBPath)
	if err != nil {
		t.Fatalf("OpenReadOnly vault.db: %v", err)
	}
	defer roStore.Close()

	outLinks, err := roStore.OutgoingLinks(ctx, "ke-20261201-sqlite-wal")
	if err != nil || len(outLinks) != 2 {
		t.Fatalf("expected 2 outgoing links, got %+v (err=%v)", outLinks, err)
	}

	// Hybrid search with rerank.
	searcher := NewSearcher(vaultRoot, roStore, client)
	res, err := searcher.Search(ctx, SearchOptions{
		Query:  "SQLite WAL 并发读写",
		TopK:   5,
		Mode:   "hybrid",
		Rerank: true,
	})
	if err != nil {
		t.Fatalf("hybrid search failed: %v", err)
	}
	if len(res.Hits) == 0 || res.Hits[0].ID != "ke-20261201-sqlite-wal" {
		t.Fatalf("expected ke-20261201-sqlite-wal top hit, got %+v", res.Hits)
	}

	// Default search excludes inactive `superseded` entry; IncludeInactive surfaces it.
	resK8s, err := searcher.Search(ctx, SearchOptions{Query: "Kubernetes", Mode: "bm25"})
	if err != nil {
		t.Fatalf("bm25 search failed: %v", err)
	}
	if len(resK8s.Hits) != 0 {
		t.Fatalf("expected superseded entry to be filtered by default, got %+v", resK8s.Hits)
	}
	resK8sAll, err := searcher.Search(ctx, SearchOptions{Query: "Kubernetes", Mode: "bm25", IncludeInactive: true})
	if err != nil || len(resK8sAll.Hits) != 1 || resK8sAll.Hits[0].ID != "ke-20261203-k8s-probes" {
		t.Fatalf("expected superseded entry with IncludeInactive, got %+v (err=%v)", resK8sAll, err)
	}

	// Offline model server gracefully degrades hybrid search to FTS5 BM25 without failing.
	offline.Store(true)
	resOffline, err := searcher.Search(ctx, SearchOptions{Query: "Redis 缓存击穿", Mode: "hybrid", Rerank: true})
	if err != nil {
		t.Fatalf("expected offline hybrid fallback to succeed, got %v", err)
	}
	if len(resOffline.Hits) == 0 || resOffline.Hits[0].ID != "ke-20261202-redis-cache" {
		t.Fatalf("expected redis hit via BM25 fallback, got %+v", resOffline.Hits)
	}
	if len(resOffline.Warnings) == 0 {
		t.Fatalf("expected fallback warning when model server offline")
	}

	// Incremental update: add new file while model server is offline (zero-vector FTS5 fallback).
	newFile := filepath.Join(vaultRoot, "03-Debug", "ke-20261204-proxy-timeout.md")
	if err := os.WriteFile(newFile, []byte(`---
id: ke-20261204-proxy-timeout
title: 出口代理超时诊断
type: debug
domain:
  - network
status: validated
---

本地出口代理连接超时，关联 [[ke-20261201-sqlite-wal]]。
`), 0o644); err != nil {
		t.Fatal(err)
	}
	updRep, err := ix.Update(ctx, IndexOptions{})
	if err != nil {
		t.Fatalf("incremental Update while offline failed: %v", err)
	}
	if updRep.Added != 1 || !updRep.VectorFallback || updRep.Entries != 4 {
		t.Fatalf("unexpected incremental update report: %+v", updRep)
	}
	inLinks, err := roStore.IncomingLinks(ctx, "ke-20261201-sqlite-wal")
	if err != nil || len(inLinks) != 1 || inLinks[0].Src != "ke-20261204-proxy-timeout" {
		t.Fatalf("expected new backlink from incremental update, got %+v (err=%v)", inLinks, err)
	}
}

func TestGitEntryHistory(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := setupTestVault(t)
	runGit := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Tester",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Tester",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
	}
	runGit("init")
	runGit("add", ".")
	runGit("commit", "-m", "initial")

	target := filepath.Join(dir, "04-Architecture", "ke-20261201-sqlite-wal.md")
	raw, _ := os.ReadFile(target)
	_ = os.WriteFile(target, append(raw, []byte("\n补充 WAL checkpoint 说明。\n")...), 0o644)
	runGit("add", ".")
	runGit("commit", "-m", "add wal checkpoint note")

	recs := GitEntryHistory(context.Background(), dir, "ke-20261201-sqlite-wal", 5)
	if len(recs) != 2 {
		t.Fatalf("expected 2 git history records, got %d: %+v", len(recs), recs)
	}
	if recs[0].ChangeType != "modified" || recs[1].ChangeType != "created" {
		t.Fatalf("unexpected change types: %+v", recs)
	}
}
