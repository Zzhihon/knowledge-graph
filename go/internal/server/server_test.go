package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Zzhihon/knowledge-graph/go/internal/ask"
	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	"github.com/Zzhihon/knowledge-graph/go/internal/retrieval"
	"github.com/Zzhihon/knowledge-graph/go/internal/store/memory"
	"github.com/Zzhihon/knowledge-graph/go/internal/store/plane"
)

func buildServerFixture(t *testing.T, legacyUpstream string) (*Server, string, func()) {
	t.Helper()
	ctx := context.Background()
	vaultDir := t.TempDir()

	writeFile := func(rel, content string) string {
		p := filepath.Join(vaultDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	writeFile("config.yaml", `
project:
  name: ServerTest
domains:
  storage:
    label: 存储系统
    icon: "DB"
    sub_domains:
      - sqlite
agent:
  model: claude-sonnet-4-20250514
`)
	writeFile("04-Architecture/ke-20261201-wal.md", `---
id: ke-20261201-wal
title: SQLite WAL 架构
type: architecture
domain:
  - storage
tags:
  - sqlite
status: validated
scope: personal
confidence: 0.9
related:
  - "[[ke-20261202-pool]]"
created: "2026-12-01"
updated: "2026-12-01"
---

SQLite WAL 允许多个读连接并发访问，参考 [[ke-20261202-pool]]。
`)
	writeFile("02-Patterns/ke-20261202-pool.md", `---
id: ke-20261202-pool
title: 读写连接池分离
type: pattern
domain:
  - storage
status: validated
created: "2026-12-02"
---

读池 MaxOpenConns(4) 与写池 MaxOpenConns(1) 隔离。
`)
	writeFile("00-Index/Daily/2026-12-24.md", `---
date: 2026-12-24
---

> 一句话：Go Phase G3 服务端上线。
`)
	writeFile("agents/static/index.html", `<!doctype html><html><body>KG-WEB-SPA</body></html>`)
	writeFile("Assets/logo.txt", `vault-asset-ok`)
	writeFile("secret-outside.txt", `top-secret`)

	// Artifact preview root + sample HTML artifact.
	artDir := filepath.Join(vaultDir, "artifacts-local")
	_ = os.MkdirAll(artDir, 0o755)
	artHTML := filepath.Join(artDir, "report.html")
	_ = os.WriteFile(artHTML, []byte("<html><body><h1>Plan</h1></body></html>"), 0o644)
	writeFile(".kg/plane/artifacts.yaml", fmt.Sprintf("preview_roots:\n  - %s\n", artDir))

	// Boundaries config for memory tests.
	writeFile(".kg/memory/boundaries.yaml", fmt.Sprintf(`
boundaries:
  personal:
    roots:
      - %s
    exportable: true
    allow_write: true
    allow_l0: true
`, vaultDir))

	// Populate state.db.
	now := int64(1798100000)
	pStore, err := plane.Open(ctx, core.VaultPaths(vaultDir).StateDB)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = pStore.UpsertResources(ctx, []plane.Resource{
		{ID: "egress:main", Kind: "egress", Name: "主出口", Source: "egress", Attrs: map[string]any{"availability_target": 0.995}},
		{ID: "service:launchd:com.kg.web", Kind: "service", Name: "kg-web", Source: "services", Attrs: map[string]any{"manager": "launchd", "group": "mine", "registered": true}},
		{ID: "project:demo", Kind: "project", Name: "demo", Source: "sessions", Attrs: map[string]any{"name": "demo", "stage": "active", "stage_label": "进行中", "last_action": now - 60}},
		{ID: "session:claude:s1", Kind: "session", Name: "s1", Source: "sessions", Attrs: map[string]any{"source": "claude", "project": "demo", "state": "waiting", "last_active": now - 120, "last_user": "检查 Go 服务"}},
		{ID: "artifact:local:r1", Kind: "artifact", Name: "Plan Report", Source: "artifacts", Attrs: map[string]any{"title": "Plan Report", "adapter": "local", "visibility": "local", "local_file": artHTML, "updated_at": now - 30}},
	}, now)
	_, _ = pStore.AppendSignals(ctx, []plane.Signal{
		{
			ResourceID: "egress:main", TS: now - 60, Status: "up",
			Detail: map[string]any{
				"kind": "probe", "interval_s": 60, "exit_ip": "1.2.3.4", "ip_ok": true, "total_ms": 120, "tls_ms": 40,
				"segments": map[string]any{"identity": map[string]any{"status": "up"}},
			},
		},
		{ResourceID: "service:launchd:com.kg.web", TS: now - 60, Status: "up", Detail: map[string]any{"pid": 1234}},
		{ResourceID: "artifact:local:r1", TS: now - 30, Status: "up", Detail: map[string]any{"sensitive": false, "hits": []any{}}},
	}, false)
	_, _, _ = pStore.OpenIncident(ctx, plane.Incident{
		ResourceID: "service:launchd:com.kg.web", Rule: "service.health", OpenedAt: now - 300,
		Severity: "warning", Summary: "健康检查慢",
	})
	_ = pStore.Close()

	// Build vault.db index (offline zero-vector fallback).
	ix := retrieval.NewIndexer(vaultDir, retrieval.NewModelClient(retrieval.ModelClientOptions{}))
	if _, err := ix.Rebuild(ctx, retrieval.IndexOptions{Granularity: "entry"}); err != nil {
		t.Fatalf("rebuild vault.db: %v", err)
	}

	// Populate memory.db with 1 candidate item.
	mStore, err := memory.Open(ctx, core.VaultPaths(vaultDir).MemoryDB)
	if err != nil {
		t.Fatal(err)
	}
	if err := mStore.InsertMemory(ctx, memory.MemoryRecord{
		ID: "mem-cand01", LineageID: "lin-cand01", Version: 1, Kind: "rule",
		Content: "重负载 Go 测试优先放到 mac-air 执行", Boundary: "personal", Scope: "boundary:personal",
		SourceKind: "user_claimed", Status: "candidate", Tier: "L1", CreatedAt: now - 60,
	}, nil); err != nil {
		t.Fatal(err)
	}
	_ = mStore.Close()

	// Build mock hub.db + rules.json.
	hubDir := filepath.Join(vaultDir, "mock-hub")
	_ = os.MkdirAll(hubDir, 0o755)
	hubRules := filepath.Join(hubDir, "rules.json")
	_ = os.WriteFile(hubRules, []byte(`{"sources":{},"agents":{},"rules":[{"name":"kg-index","when":{"cron":"0 3 * * *"},"to":"cmd","cwd":"."}]}`), 0o644)
	hubDBPath := filepath.Join(hubDir, "hub.db")
	hdb, err := core.OpenRW(ctx, hubDBPath)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = hdb.ExecContext(ctx, `
		CREATE TABLE projections(collection TEXT, key TEXT, data TEXT NOT NULL, PRIMARY KEY(collection, key));
		INSERT INTO projections VALUES ('runs', '1', '{"id":1,"rule":"kg-index","state":"done","finished_at":"2026-12-24T03:00:00Z"}');
	`)
	_ = hdb.Close()

	// Mock Anthropic SSE server for `/api/ask`.
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"WAL 允许并发读。\"}}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n")
	}))

	srv, err := New(Options{
		VaultRoot:      vaultDir,
		LegacyUpstream: legacyUpstream,
		ModelClient:    retrieval.NewModelClient(retrieval.ModelClientOptions{}),
		AskClient:      ask.NewStreamClient(ask.LLMConfig{BaseURL: llmSrv.URL, Model: "claude-sonnet-4-20250514", APIKey: "local"}),
		HubConfigPath:  filepath.Join(hubDir, "missing-config.json"),
		HubRulesPath:   hubRules,
		HubDBPath:      hubDBPath,
		Now:            func() time.Time { return time.Unix(now, 0) },
	})
	if err != nil {
		llmSrv.Close()
		t.Fatal(err)
	}
	cleanup := func() {
		_ = srv.Close()
		llmSrv.Close()
	}
	return srv, vaultDir, cleanup
}

func doReq(h http.Handler, method, target string, body io.Reader, host, remoteAddr string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, body)
	req.Host = host
	req.RemoteAddr = remoteAddr
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestLocalGuardSecurityMatrix(t *testing.T) {
	srv, _, cleanup := buildServerFixture(t, "")
	defer cleanup()
	h := srv.Handler()

	const (
		localHost   = "127.0.0.1:8765"
		localOrigin = "http://127.0.0.1:8765"
		localPeer   = "127.0.0.1:54321"
	)

	// 1. DNS rebinding / non-loopback Host rejected on GET routes.
	for _, path := range []string{
		"/api/health", "/api/stats", "/api/typeahead?q=wal",
		"/api/library/entries", "/api/entries/ke-20261201-wal",
		"/api/plane/resources", "/api/plane/projects", "/api/artifacts", "/api/memory/items",
	} {
		rec := doReq(h, http.MethodGet, path, nil, "evil.example:8765", localPeer, nil)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("GET %s with evil Host expected 403, got %d", path, rec.Code)
		}
	}

	// 2. Non-loopback RemoteAddr rejected.
	recPeer := doReq(h, http.MethodGet, "/api/health", nil, localHost, "203.0.113.10:9999", nil)
	if recPeer.Code != http.StatusForbidden {
		t.Fatalf("non-loopback RemoteAddr expected 403, got %d", recPeer.Code)
	}

	// 3. Mutating routes reject missing Origin, cross-origin Origin, and Sec-Fetch-Site: cross-site.
	mutatingCases := []struct {
		method string
		path   string
		body   string
		ct     string
	}{
		{http.MethodPost, "/api/query", `{"query":"wal"}`, "application/json"},
		{http.MethodPost, "/api/sync", `{"full":false}`, "application/json"},
		{http.MethodPost, "/api/memory/items", `{"content":"x","kind":"fact","boundary":"personal"}`, "application/json"},
		{http.MethodPost, "/api/plane/services/fares/budget", `{"service":"x","budget":500}`, "application/json"},
		{http.MethodDelete, "/api/conversations/nonexistent", "", ""},
		{http.MethodPost, "/api/integrate/job-1/cancel", "", ""},
		{http.MethodPost, "/api/ingest", "multipart-body", "multipart/form-data; boundary=x"},
	}
	for _, tc := range mutatingCases {
		hdr := map[string]string{}
		if tc.ct != "" {
			hdr["Content-Type"] = tc.ct
		}
		if rec := doReq(h, tc.method, tc.path, strings.NewReader(tc.body), localHost, localPeer, hdr); rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s without Origin expected 403, got %d", tc.method, tc.path, rec.Code)
		}
		hdrEvil := map[string]string{"Origin": "https://evil.example"}
		if tc.ct != "" {
			hdrEvil["Content-Type"] = tc.ct
		}
		if rec := doReq(h, tc.method, tc.path, strings.NewReader(tc.body), localHost, localPeer, hdrEvil); rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s cross-origin expected 403, got %d", tc.method, tc.path, rec.Code)
		}
		hdrCrossSite := map[string]string{"Origin": localOrigin, "Sec-Fetch-Site": "cross-site"}
		if tc.ct != "" {
			hdrCrossSite["Content-Type"] = tc.ct
		}
		if rec := doReq(h, tc.method, tc.path, strings.NewReader(tc.body), localHost, localPeer, hdrCrossSite); rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s Sec-Fetch-Site=cross-site expected 403, got %d", tc.method, tc.path, rec.Code)
		}
	}

	// 4. Non-JSON Content-Type rejected with 415 on JSON mutating routes.
	for _, path := range []string{"/api/query", "/api/sync", "/api/memory/items"} {
		rec := doReq(h, http.MethodPost, path, strings.NewReader("plain"), localHost, localPeer, map[string]string{
			"Origin":       localOrigin,
			"Content-Type": "text/plain",
		})
		if rec.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("POST %s text/plain expected 415, got %d", path, rec.Code)
		}
	}

	// 5. Legitimate loopback GET without Origin succeeds (prompt-hints hook contract).
	recTA := doReq(h, http.MethodGet, "/api/typeahead?q=WAL", nil, localHost, localPeer, nil)
	if recTA.Code != http.StatusOK {
		t.Fatalf("GET /api/typeahead expected 200, got %d (%s)", recTA.Code, recTA.Body.String())
	}

	// 6. Legitimate same-origin bodyless DELETE and `/cancel` pass guard without Content-Type: json.
	recDel := doReq(h, http.MethodDelete, "/api/conversations/nonexistent", nil, localHost, localPeer, map[string]string{"Origin": localOrigin})
	if recDel.Code != http.StatusNotFound {
		t.Fatalf("bodyless DELETE expected 404 from handler (not 403/415), got %d", recDel.Code)
	}
	recCancel := doReq(h, http.MethodPost, "/api/integrate/job-1/cancel", nil, localHost, localPeer, map[string]string{"Origin": localOrigin})
	if recCancel.Code != http.StatusNotImplemented {
		t.Fatalf("bodyless /cancel expected 501 from legacy handler (not 403/415), got %d", recCancel.Code)
	}
}

func TestCoreAPIContractsSSEMemoryAndAssets(t *testing.T) {
	srv, vaultDir, cleanup := buildServerFixture(t, "")
	defer cleanup()
	h := srv.Handler()

	const (
		host   = "127.0.0.1:8765"
		origin = "http://127.0.0.1:8765"
		peer   = "127.0.0.1:54321"
	)
	jsonHeaders := map[string]string{"Origin": origin, "Content-Type": "application/json"}

	// Separate DB pool verification: RO pool is query_only=ON.
	pRO, err := srv.getPlaneRO(context.Background())
	if err != nil {
		t.Fatalf("getPlaneRO: %v", err)
	}
	if qo, err := core.IsQueryOnly(context.Background(), pRO.DB()); err != nil || !qo {
		t.Fatalf("expected plane RO pool query_only=ON, got qo=%v err=%v", qo, err)
	}

	// Core GET JSON contracts.
	getPaths := []string{
		"/api/health",
		"/api/overview",
		"/api/library/overview",
		"/api/library/entries?board=04-Architecture",
		"/api/library/file?path=04-Architecture/ke-20261201-wal.md",
		"/api/library/daily/2026-12-24",
		"/api/entries/ke-20261201-wal",
		"/api/entries/ke-20261201-wal/history",
		"/api/search?q=WAL",
		"/api/graph/network",
		"/api/graph/backlinks/ke-20261202-pool",
		"/api/plane/health",
		"/api/plane/projects",
		"/api/plane/sessions",
		"/api/plane/services",
		"/api/plane/egress?hours=24",
		"/api/artifacts",
		"/api/plane/artifacts",
		"/api/plane/incidents?open=1",
		"/api/plane/incidents/board?days=7",
		"/api/memory/items",
		"/api/memory/stats",
		"/api/memory/scopes",
		"/api/memory/audit",
		"/api/memory/l0-preview?boundary=personal",
		"/api/hub/state",
		"/api/hub/rules",
		"/api/hub/runs",
	}
	for _, p := range getPaths {
		rec := doReq(h, http.MethodGet, p, nil, host, peer, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s expected 200, got %d: %s", p, rec.Code, rec.Body.String())
		}
		if !json.Valid(rec.Body.Bytes()) {
			t.Fatalf("GET %s returned invalid JSON: %s", p, rec.Body.String())
		}
	}

	// Verify backlinks returned ke-20261201-wal -> ke-20261202-pool.
	blRec := doReq(h, http.MethodGet, "/api/graph/backlinks/ke-20261202-pool", nil, host, peer, nil)
	if !strings.Contains(blRec.Body.String(), "ke-20261201-wal") {
		t.Fatalf("expected backlink from ke-20261201-wal, got %s", blRec.Body.String())
	}

	// Artifact sandboxed preview.
	prevRec := doReq(h, http.MethodGet, "/api/artifacts/preview?id=artifact:local:r1", nil, host, peer, nil)
	if prevRec.Code != http.StatusOK || !strings.Contains(prevRec.Header().Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("artifact preview unexpected: code=%d csp=%q", prevRec.Code, prevRec.Header().Get("Content-Security-Policy"))
	}

	// SSE Ask endpoint.
	askRec := doReq(h, http.MethodPost, "/api/ask", bytes.NewBufferString(`{"question":"SQLite WAL"}`), host, peer, jsonHeaders)
	if askRec.Code != http.StatusOK || !strings.HasPrefix(askRec.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("POST /api/ask unexpected: code=%d ct=%q body=%s", askRec.Code, askRec.Header().Get("Content-Type"), askRec.Body.String())
	}
	sseBody := askRec.Body.String()
	for _, want := range []string{"event: status", "event: token", "WAL 允许并发读", "event: sources", "event: done"} {
		if !strings.Contains(sseBody, want) {
			t.Fatalf("SSE stream missing %q:\n%s", want, sseBody)
		}
	}

	// Memory triage flow: confirm -> correct -> forget (soft) -> restore + sensitive content rejection.
	sensRec := doReq(h, http.MethodPost, "/api/memory/items",
		strings.NewReader(`{"content":"API key 是 sk-proj-ABCDEF1234567890XYZ","kind":"fact","boundary":"personal"}`),
		host, peer, jsonHeaders)
	if sensRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("sensitive memory write expected 422, got %d: %s", sensRec.Code, sensRec.Body.String())
	}

	confRec := doReq(h, http.MethodPost, "/api/memory/items/mem-cand01/confirm", strings.NewReader(`{"promote_l0":true}`), host, peer, jsonHeaders)
	if confRec.Code != http.StatusOK || !strings.Contains(confRec.Body.String(), `"tier":"L0"`) {
		t.Fatalf("memory confirm failed: %d %s", confRec.Code, confRec.Body.String())
	}

	corrRec := doReq(h, http.MethodPost, "/api/memory/items/mem-cand01/correct", strings.NewReader(`{"content":"重负载 Go 构建与测试统一放到 mac-air 执行","expected_version":1}`), host, peer, jsonHeaders)
	if corrRec.Code != http.StatusOK {
		t.Fatalf("memory correct failed: %d %s", corrRec.Code, corrRec.Body.String())
	}
	var corrResp struct {
		Item struct {
			ID      string `json:"id"`
			Version int    `json:"version"`
		} `json:"item"`
	}
	_ = json.Unmarshal(corrRec.Body.Bytes(), &corrResp)
	if corrResp.Item.ID == "" || corrResp.Item.Version != 2 {
		t.Fatalf("expected version 2 revised memory, got %+v", corrResp)
	}

	forgetRec := doReq(h, http.MethodPost, "/api/memory/items/"+corrResp.Item.ID+"/forget", strings.NewReader(`{"reason":"test"}`), host, peer, jsonHeaders)
	if forgetRec.Code != http.StatusOK || !strings.Contains(forgetRec.Body.String(), `"status":"suppressed"`) {
		t.Fatalf("memory forget failed: %d %s", forgetRec.Code, forgetRec.Body.String())
	}

	restoreRec := doReq(h, http.MethodPost, "/api/memory/items/"+corrResp.Item.ID+"/restore", strings.NewReader(`{}`), host, peer, jsonHeaders)
	if restoreRec.Code != http.StatusOK || !strings.Contains(restoreRec.Body.String(), `"status":"active"`) {
		t.Fatalf("memory restore failed: %d %s", restoreRec.Code, restoreRec.Body.String())
	}

	// /vault-assets/ legitimate + path-traversal + symlink-escape rejection.
	assetOK := doReq(h, http.MethodGet, "/vault-assets/logo.txt", nil, host, peer, nil)
	if assetOK.Code != http.StatusOK || strings.TrimSpace(assetOK.Body.String()) != "vault-asset-ok" {
		t.Fatalf("legitimate asset failed: %d %q", assetOK.Code, assetOK.Body.String())
	}
	for _, evil := range []string{"/vault-assets/../config.yaml", "/vault-assets/%2e%2e/config.yaml", "/vault-assets/..%5cconfig.yaml"} {
		rec := doReq(h, http.MethodGet, evil, nil, host, peer, nil)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("traversal %s expected 403, got %d", evil, rec.Code)
		}
	}
	escapeLink := filepath.Join(vaultDir, "Assets", "escape.txt")
	if err := os.Symlink(filepath.Join(vaultDir, "secret-outside.txt"), escapeLink); err == nil {
		recSym := doReq(h, http.MethodGet, "/vault-assets/escape.txt", nil, host, peer, nil)
		if recSym.Code != http.StatusForbidden {
			t.Fatalf("symlink escape expected 403, got %d", recSym.Code)
		}
	}

	// SPA fallback on frontend route.
	spaRec := doReq(h, http.MethodGet, "/memory/triage", nil, host, peer, nil)
	if spaRec.Code != http.StatusOK || !strings.Contains(spaRec.Body.String(), "KG-WEB-SPA") {
		t.Fatalf("SPA fallback failed: %d %q", spaRec.Code, spaRec.Body.String())
	}
}

func TestLegacyUpstreamProxyAnd501(t *testing.T) {
	// 1. Without --legacy-upstream -> structured 501 JSON.
	srvNoProxy, _, cleanup1 := buildServerFixture(t, "")
	defer cleanup1()
	rec501 := doReq(srvNoProxy.Handler(), http.MethodGet, "/api/quiz/entries", nil, "127.0.0.1:8765", "127.0.0.1:54321", nil)
	if rec501.Code != http.StatusNotImplemented || !strings.Contains(rec501.Body.String(), "legacy_endpoint_not_enabled") {
		t.Fatalf("expected structured 501 JSON, got %d %s", rec501.Code, rec501.Body.String())
	}

	// 2. With --legacy-upstream -> proxies cleanly behind local_guard.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"proxied": true, "path": r.URL.Path})
	}))
	defer upstream.Close()

	srvProxy, _, cleanup2 := buildServerFixture(t, upstream.URL)
	defer cleanup2()

	// Still blocked by local_guard if non-loopback Host!
	recBlocked := doReq(srvProxy.Handler(), http.MethodGet, "/api/quiz/entries", nil, "evil.example:8765", "127.0.0.1:54321", nil)
	if recBlocked.Code != http.StatusForbidden {
		t.Fatalf("proxied route must remain behind local_guard, got %d", recBlocked.Code)
	}

	recOK := doReq(srvProxy.Handler(), http.MethodGet, "/api/quiz/entries", nil, "127.0.0.1:8765", "127.0.0.1:54321", nil)
	if recOK.Code != http.StatusOK || !strings.Contains(recOK.Body.String(), `"proxied":true`) {
		t.Fatalf("expected proxied 200 response, got %d %s", recOK.Code, recOK.Body.String())
	}
}

func TestStaticDirPrefersWebDistWithAgentsStaticFallback(t *testing.T) {
	vault := t.TempDir()

	// 1. Neither exists -> defaults to <vault>/web/dist
	wantDist := filepath.Join(vault, "web", "dist")
	if got := resolveStaticDir(vault, ""); got != wantDist {
		t.Fatalf("resolveStaticDir empty vault = %q, want %q", got, wantDist)
	}

	// 2. Only agents/static exists -> falls back to agents/static
	legacyDir := filepath.Join(vault, "agents", "static")
	if err := os.MkdirAll(legacyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacyDir, "index.html"), []byte("LEGACY-SPA"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := resolveStaticDir(vault, ""); got != legacyDir {
		t.Fatalf("resolveStaticDir fallback = %q, want %q", got, legacyDir)
	}

	// 3. Once web/dist exists, it strictly takes precedence over agents/static
	if err := os.MkdirAll(wantDist, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wantDist, "index.html"), []byte("WEB-DIST-SPA"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := resolveStaticDir(vault, ""); got != wantDist {
		t.Fatalf("resolveStaticDir with web/dist = %q, want %q", got, wantDist)
	}

	srv, err := New(Options{VaultRoot: vault})
	if err != nil {
		t.Fatalf("New server: %v", err)
	}
	defer srv.Close()
	rec := doReq(srv.Handler(), http.MethodGet, "/", nil, "127.0.0.1:8765", "127.0.0.1:54321", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "WEB-DIST-SPA") {
		t.Fatalf("expected WEB-DIST-SPA from web/dist, got %d %q", rec.Code, rec.Body.String())
	}

	// 4. Explicit --static-dir overrides both.
	if got := resolveStaticDir(vault, "/custom/static"); got != "/custom/static" {
		t.Fatalf("resolveStaticDir explicit = %q, want /custom/static", got)
	}
}

func TestNativeEvalRoutesAndMemoryDreamRun(t *testing.T) {
	srv, vaultDir, cleanup := buildServerFixture(t, "")
	defer cleanup()
	h := srv.Handler()

	const (
		host   = "127.0.0.1:8765"
		origin = "http://127.0.0.1:8765"
		peer   = "127.0.0.1:54321"
	)
	jsonHeaders := map[string]string{"Origin": origin, "Content-Type": "application/json"}

	// 1. Missing draft -> 404 JSON
	recMissing := doReq(h, http.MethodGet, "/api/eval/draft", nil, host, peer, nil)
	if recMissing.Code != http.StatusNotFound {
		t.Fatalf("GET /api/eval/draft without file expected 404, got %d %s", recMissing.Code, recMissing.Body.String())
	}

	// 2. POST /api/eval/draft requires same-origin guard
	recGuard := doReq(h, http.MethodPost, "/api/eval/draft", strings.NewReader(`{"items":[]}`), host, peer, map[string]string{"Content-Type": "application/json"})
	if recGuard.Code != http.StatusForbidden {
		t.Fatalf("POST /api/eval/draft without Origin expected 403, got %d", recGuard.Code)
	}

	// 3. Save draft and read it back with resolved vault entry metadata
	payload := `{"items":[
		{"n":0,"q":"SQLite WAL 原理","source":"claude:1","project":"demo","expected":["ke-20261201-wal"],"candidates":["ke-20261202-pool"],"state":"ok","none":true},
		{"n":1,"q":"跳过这题","source":"claude:2","project":"demo","expected":[],"candidates":[],"state":"skip"},
		{"n":2,"q":"知识库没有答案","source":"claude:3","project":"demo","expected":[],"candidates":[],"state":"ok","none":true}
	]}`
	recSave := doReq(h, http.MethodPost, "/api/eval/draft", strings.NewReader(payload), host, peer, jsonHeaders)
	if recSave.Code != http.StatusOK || !strings.Contains(recSave.Body.String(), `"saved":3`) {
		t.Fatalf("POST /api/eval/draft failed: %d %s", recSave.Code, recSave.Body.String())
	}

	recGet := doReq(h, http.MethodGet, "/api/eval/draft", nil, host, peer, nil)
	if recGet.Code != http.StatusOK {
		t.Fatalf("GET /api/eval/draft failed: %d %s", recGet.Code, recGet.Body.String())
	}
	var draftResp struct {
		Items   []map[string]any             `json:"items"`
		Entries map[string]map[string]string `json:"entries"`
	}
	if err := json.Unmarshal(recGet.Body.Bytes(), &draftResp); err != nil {
		t.Fatalf("unmarshal draft response: %v", err)
	}
	if len(draftResp.Items) != 3 {
		t.Fatalf("expected 3 items, got %d", len(draftResp.Items))
	}
	if draftResp.Items[0]["none"] != false {
		t.Fatalf("item with expected entries must normalize none=false, got %v", draftResp.Items[0]["none"])
	}
	if draftResp.Entries["ke-20261201-wal"]["title"] != "SQLite WAL 架构" {
		t.Fatalf("expected resolved entry metadata, got %+v", draftResp.Entries)
	}

	// 4. Publish writes retrieval.jsonl excluding state=skip
	recPub := doReq(h, http.MethodPost, "/api/eval/publish", strings.NewReader(payload), host, peer, jsonHeaders)
	if recPub.Code != http.StatusOK {
		t.Fatalf("POST /api/eval/publish failed: %d %s", recPub.Code, recPub.Body.String())
	}
	var pubResp struct {
		Saved     int `json:"saved"`
		Published int `json:"published"`
		Labelled  int `json:"labelled"`
	}
	if err := json.Unmarshal(recPub.Body.Bytes(), &pubResp); err != nil {
		t.Fatalf("unmarshal publish response: %v", err)
	}
	if pubResp.Saved != 3 || pubResp.Published != 2 || pubResp.Labelled != 1 {
		t.Fatalf("unexpected publish counts: %+v", pubResp)
	}
	jsonlRaw, err := os.ReadFile(filepath.Join(vaultDir, ".kg", "eval", "retrieval.jsonl"))
	if err != nil {
		t.Fatalf("read retrieval.jsonl: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(jsonlRaw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 lines in retrieval.jsonl, got %d: %s", len(lines), string(jsonlRaw))
	}

	// 5. Native POST /api/memory/dream/run executes Go Dreaming (dry-run) without legacy proxy
	recDream := doReq(h, http.MethodPost, "/api/memory/dream/run", strings.NewReader(`{"apply":false}`), host, peer, jsonHeaders)
	if recDream.Code != http.StatusOK || !strings.Contains(recDream.Body.String(), `"ok":true`) || !strings.Contains(recDream.Body.String(), `"dry_run":true`) {
		t.Fatalf("POST /api/memory/dream/run failed: %d %s", recDream.Code, recDream.Body.String())
	}
}
