package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	"github.com/Zzhihon/knowledge-graph/go/internal/store/memory"
	"github.com/Zzhihon/knowledge-graph/go/internal/store/plane"
	"github.com/Zzhihon/knowledge-graph/go/internal/store/vault"
)

// Planted secrets constructed in pieces so no static scanner misflags test fixtures.
var testSecrets = map[string]string{
	"openai":   "sk-" + "proj" + "Q7w8E9r0T1y2U3i4O5p6",
	"github":   "gh" + "p_" + "Z9y8X7w6V5u4T3s2R1q0P9o8N7m6",
	"aws":      "AKIA" + "Q3EXAMPLE7KEY9ABCD",
	"jwt":      "eyJ" + "hbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0",
	"password": "Hunter2" + "pass99",
	"bearer":   "Kq8" + "Zr2Lm5Np7Xw3Yt6",
	"random":   "Zx9Qw8Er7Ty6" + "Ui5Op4As3Df2Gh1Jk0LmNbV",
	"hex":      "9f86d081884c7d659a2feaa0c55ad015" + "a3bf4f1b2b0b822cd15d6c15b0f00a08",
	"ip":       "10.23." + "45.67",
	"home":     "/Users/" + "someone",
	"internal": "build01.corp",
	"query":    "sig=" + "Qm9vb3Bz12345678",
}

func leakText() string {
	s := testSecrets
	return fmt.Sprintf(
		"key %s and %s, aws %s, jwt %s, password: %s, Authorization: Bearer %s, id %s, sha %s, host %s / %s, dir %s/repo, see https://example.com/doc?%s",
		s["openai"], s["github"], s["aws"], s["jwt"], s["password"], s["bearer"],
		s["random"], s["hex"], s["ip"], s["internal"], s["home"], s["query"],
	)
}

func assertNoSecretLeaks(t *testing.T, raw string) {
	t.Helper()
	for name, secret := range testSecrets {
		if strings.Contains(raw, secret) {
			t.Fatalf("secret %q leaked in output: %s", name, raw)
		}
	}
}

type testFixture struct {
	vaultDir    string
	stateDB     string
	memoryDB    string
	personalDir string
	workDir     string
	unknownDir  string
	now         int64
}

func setupFixture(t *testing.T) *testFixture {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	vaultDir := filepath.Join(tmp, "vault")
	personalRoot := filepath.Join(tmp, "personal")
	personalDir := filepath.Join(personalRoot, "demo")
	workRoot := filepath.Join(tmp, "work")
	workDir := filepath.Join(workRoot, "corp-app")
	unknownDir := filepath.Join(tmp, "outside")

	for _, d := range []string{vaultDir, personalDir, workDir, unknownDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	now := time.Now().Unix()

	// Write vault entries (with planted secrets and superseded entry).
	writeTestFile(t, filepath.Join(vaultDir, "03-Debug", "ke-20261101-egress-tls-outage.md"), fmt.Sprintf(`---
id: ke-20261101-egress-tls-outage
title: 出口 TLS 握手失败复盘
type: debug
domain: [network]
status: draft
confidence: 0.9
updated: "2026-11-01"
note: "token: %s"
---

## 现象

出口连续 TLS 握手失败。

%s
`, testSecrets["github"], leakText()))

	writeTestFile(t, filepath.Join(vaultDir, "03-Debug", "ke-20250101-old-tls.md"), `---
id: ke-20250101-old-tls
title: 旧版 TLS 排查
type: debug
domain: [network]
status: superseded
confidence: 0.5
updated: "2025-01-01"
---

旧版出口 TLS 握手排查。
`)

	writeTestFile(t, filepath.Join(vaultDir, "10-Experience", "xp-20261102-named-differently.md"), `---
id: xp-renamed
title: 文件名和 id 不一样
type: experience
status: active
---

正文经验总结
`)

	writeTestFile(t, filepath.Join(vaultDir, "07-Projects", "proj-demo.md"), `---
id: proj-demo
title: Demo 项目
status: active
aliases: [demo]
---

## Current State

> [!info] 当前状态
> **阶段**：联调。下一步接入 MCP。
`)

	writeTestFile(t, filepath.Join(vaultDir, "07-Projects", "proj-paper-only.md"), `---
id: proj-paper-only
title: 只有项目页
status: active
---

## Current State

> [!info] 当前状态
> **阶段**：调研。
`)

	// Write boundaries.yaml.
	writeTestFile(t, filepath.Join(vaultDir, ".kg", "memory", "boundaries.yaml"), fmt.Sprintf(`boundaries:
  personal:
    exportable: true
    allow_write: true
    allow_l0: true
    roots:
      - path: %q
        container: true
  work:
    exportable: false
    allow_write: true
    allow_l0: true
    roots:
      - path: %q
        container: true
deny:
  - %q
`, personalRoot, workRoot, filepath.Join(tmp, "forbidden")))

	// Write capture/config.yaml so brief maps personalDir -> "demo".
	writeTestFile(t, filepath.Join(vaultDir, ".kg", "capture", "config.yaml"), fmt.Sprintf(`allow:
  - path: %q
    container: true
`, personalRoot))

	// Write local HTML artifact file with planted secrets.
	artFile := filepath.Join(tmp, "pages", "plan.html")
	writeTestFile(t, artFile, fmt.Sprintf(
		"<html><head><title>MCP 接入方案</title></head><body><h1>MCP 接入方案</h1><p>统一入口的设计。%s</p></body></html>",
		leakText(),
	))

	// Write heal-audit.jsonl for incident actions.
	writeTestFile(t, filepath.Join(vaultDir, ".kg", "plane", "heal-audit.jsonl"),
		`{"id":"h1","at":1700000000,"incident":2,"action":"kickstart","mode":"auto","result":"done"}`+"\n",
	)

	// Seed state.db.
	stateDB := filepath.Join(vaultDir, ".kg", "plane", "state.db")
	pStore, err := plane.Open(ctx, stateDB)
	if err != nil {
		t.Fatal(err)
	}
	sessID := "0b5f3e2a-1111-4222-8333-944455556666"
	sessionAttrs := map[string]any{
		"source":          "claude",
		"session_id":      sessID,
		"project":         "demo",
		"cwd":             testSecrets["home"] + "/demo",
		"branch":          "main",
		"started":         now - 7200,
		"last_active":     now - 600,
		"turns":           12,
		"last_user":       "把 " + testSecrets["openai"] + " 换掉",
		"last_agent":      "已改完，等你确认",
		"last_agent_tail": "已改完。password: " + testSecrets["password"],
		"state":           "waiting",
		"waiting_reason":  "最后一步在问你",
		"resume":          "cd " + testSecrets["home"] + "/demo && claude --resume 0b5f3e2a",
	}
	oldSessAttrs := map[string]any{
		"source":          "claude",
		"session_id":      "0b5f3e2a-old",
		"project":         "demo",
		"cwd":             testSecrets["home"] + "/demo",
		"branch":          "main",
		"started":         now - 5*86400 - 3600,
		"last_active":     now - 5*86400,
		"turns":           4,
		"last_user":       "旧会话",
		"last_agent_tail": "旧结论",
		"state":           "done",
	}
	projAttrs := map[string]any{
		"name":        "demo",
		"stage":       "waiting",
		"stage_label": "等你",
		"reason":      "1 个会话在等你",
		"last_action": now - 600,
		"sessions": map[string]any{
			"total": 2, "recent": 1, "working": 0, "waiting": 1, "done": 1, "interrupted": 0,
		},
		"last_conclusion": map[string]any{
			"text":    "接好了 " + testSecrets["aws"],
			"ts":      now - 600,
			"session": sessID,
			"source":  "claude",
		},
		"repos": []any{
			map[string]any{
				"path":        testSecrets["home"] + "/demo",
				"name":        "demo",
				"branch":      "main",
				"upstream":    "origin/main",
				"ahead":       1,
				"behind":      0,
				"dirty":       3,
				"changed":     2,
				"untracked":   1,
				"conflicts":   0,
				"last_commit": now - 3600,
				"github":      "owner/demo",
			},
		},
		"dirty":    3,
		"open_prs": 1,
		"prs": []any{
			map[string]any{"number": 7, "title": "接 MCP", "url": "https://github.com/owner/demo/pull/7"},
		},
		"orca": nil,
		"kb": map[string]any{
			"path": "07-Projects/proj-demo.md", "title": "Demo 项目", "status": "active",
			"state": "联调。下一步接入 MCP。", "as_of": "", "updated": "",
		},
		"collected_at": now - 60,
	}
	otherAttrs := map[string]any{
		"name":        "other",
		"stage":       "idle",
		"stage_label": "歇着",
		"last_action": now - 86400*2,
	}

	_, err = pStore.UpsertResources(ctx, []plane.Resource{
		{ID: "project:demo", Kind: "project", Name: "demo", Source: "sessions", Attrs: projAttrs},
		{ID: "project:other", Kind: "project", Name: "other", Source: "sessions", Attrs: otherAttrs},
		{ID: "session:claude:" + sessID, Kind: "session", Name: "demo · 换钥匙", Source: "sessions", Attrs: sessionAttrs},
		{ID: "session:claude:0b5f3e2a-old", Kind: "session", Name: "demo · 旧", Source: "sessions", Attrs: oldSessAttrs},
		{ID: "artifact:local:plan", Kind: "artifact", Name: "MCP 接入方案", Source: "artifacts", Attrs: map[string]any{
			"title":      "MCP 接入方案",
			"origin":     "local",
			"adapter":    "local",
			"visibility": "public",
			"url":        "https://share.example.com/a/plan?" + testSecrets["query"],
			"local_file": artFile,
			"updated_at": now - 3600,
			"expires_at": now + 2*86400,
			"project":    "demo",
		}},
		{ID: "artifact:orca:leaky", Kind: "artifact", Name: "带钥匙的链接", Source: "artifacts", Attrs: map[string]any{
			"title":      "带钥匙的链接 MCP",
			"visibility": "public",
			"url":        "https://user:" + testSecrets["password"] + "@share.example.com/x",
		}},
		{ID: "egress:main", Kind: "egress", Name: "main", Source: "egress", Attrs: map[string]any{}},
		{ID: "service:launchd:com.example.web", Kind: "service", Name: "com.example.web", Source: "services", Attrs: map[string]any{}},
	}, now-60)
	if err != nil {
		t.Fatal(err)
	}

	val900 := 900.0
	unitMS := "ms"
	val1 := 1.0
	unitSess := "sessions"
	if _, err := pStore.AppendSignals(ctx, []plane.Signal{
		{ResourceID: "project:demo", TS: now - 60, Status: "degraded", Value: &val1, Unit: &unitSess, Detail: map[string]any{"stage": "waiting"}},
		{ResourceID: "egress:main", TS: now - 60, Status: "down", Value: &val900, Unit: &unitMS, Detail: map[string]any{"exit": 35}},
		{ResourceID: "service:launchd:com.example.web", TS: now - 60, Status: "up"},
	}, false); err != nil {
		t.Fatal(err)
	}

	if _, _, err := pStore.OpenIncident(ctx, plane.Incident{
		ResourceID: "egress:main",
		Rule:       "egress.outage",
		OpenedAt:   now - 1800,
		Severity:   "warning",
		Summary:    "出口断线：TLS 握手失败 " + testSecrets["ip"],
		Evidence:   map[string]any{"exit": 35, "note": leakText()},
	}); err != nil {
		t.Fatal(err)
	}
	inc2ID, _, err := pStore.OpenIncident(ctx, plane.Incident{
		ResourceID: "service:launchd:com.example.web",
		Rule:       "service.down",
		OpenedAt:   now - 86400*3,
		Severity:   "critical",
		Summary:    "服务没在运行",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := pStore.CloseIncident(ctx, "service:launchd:com.example.web", "service.down", now-86400*3+1200, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := pStore.DB().ExecContext(ctx, "UPDATE incident SET entry_id = ? WHERE id = ?", "ke-20261101-egress-tls-outage", inc2ID); err != nil {
		t.Fatal(err)
	}
	_ = pStore.Close()

	// Seed memory.db with personal + work memories and L2 session digests.
	memoryDB := filepath.Join(vaultDir, ".kg", "memory", "memory.db")
	mStore, err := memory.Open(ctx, memoryDB)
	if err != nil {
		t.Fatal(err)
	}
	confirmed := now - 100
	reviewFuture := now + 86400*30
	if err := mStore.InsertMemory(ctx, memory.MemoryRecord{
		ID:          "mem-personal-1",
		LineageID:   "lin-personal-1",
		Version:     1,
		Kind:        "rule",
		Content:     "合并 PR 前必须先跑远端测试 " + testSecrets["openai"],
		Boundary:    "personal",
		Scope:       "boundary:personal",
		SourceKind:  "user_explicit",
		Status:      "active",
		Tier:        "L0",
		Pinned:      true,
		ReviewAfter: &reviewFuture,
		CreatedAt:   now - 200,
		ConfirmedAt: &confirmed,
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := mStore.InsertMemory(ctx, memory.MemoryRecord{
		ID:          "mem-personal-cand",
		LineageID:   "lin-personal-cand",
		Version:     1,
		Kind:        "fact",
		Content:     "待审候选远端测试记录",
		Boundary:    "personal",
		Scope:       "project:demo",
		SourceKind:  "user_claimed",
		Status:      "candidate",
		Tier:        "L1",
		ReviewAfter: &reviewFuture,
		CreatedAt:   now - 150,
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := mStore.InsertMemory(ctx, memory.MemoryRecord{
		ID:          "mem-work-1",
		LineageID:   "lin-work-1",
		Version:     1,
		Kind:        "rule",
		Content:     "工作仓库部署前必须走内部审批单",
		Boundary:    "work",
		Scope:       "boundary:work",
		SourceKind:  "user_explicit",
		Status:      "active",
		Tier:        "L0",
		ReviewAfter: &reviewFuture,
		CreatedAt:   now - 200,
		ConfirmedAt: &confirmed,
	}, nil); err != nil {
		t.Fatal(err)
	}

	// L2 session digests across personal and work boundaries, plus one tombstoned origin.
	if err := mStore.UpsertSessionDigest(ctx, memory.SessionDigest{
		ID:         "dig-p1",
		Source:     "claude",
		SessionID:  "sess-visible",
		Boundary:   "personal",
		Project:    "demo",
		CWD:        personalDir,
		Branch:     "main",
		StartedAt:  "12-24 10:00",
		EndedAt:    "12-24 10:30",
		BatchID:    "20261224-100000",
		DigestPath: "20261224-100000/01-claude.md",
		ByteRange:  "0-512",
		Content:    "我们讨论了 Redis 连接池超时以及 " + testSecrets["github"],
		CreatedAt:  now - 50,
	}); err != nil {
		t.Fatal(err)
	}
	if err := mStore.UpsertSessionDigest(ctx, memory.SessionDigest{
		ID:         "dig-p2-forgotten",
		Source:     "claude",
		SessionID:  "sess-forgotten",
		Boundary:   "personal",
		Project:    "demo",
		CWD:        personalDir,
		Branch:     "main",
		StartedAt:  "12-24 09:00",
		EndedAt:    "12-24 09:30",
		BatchID:    "20261224-090000",
		DigestPath: "20261224-090000/01-claude.md",
		ByteRange:  "0-256",
		Content:    "这段 Redis 连接池记录已被遗忘不应召回",
		CreatedAt:  now - 60,
	}); err != nil {
		t.Fatal(err)
	}
	if err := mStore.UpsertSessionDigest(ctx, memory.SessionDigest{
		ID:         "dig-w1",
		Source:     "codex",
		SessionID:  "sess-work",
		Boundary:   "work",
		Project:    "corp-app",
		CWD:        workDir,
		Branch:     "main",
		StartedAt:  "12-24 08:00",
		EndedAt:    "12-24 08:30",
		BatchID:    "20261224-080000",
		DigestPath: "20261224-080000/01-codex.md",
		ByteRange:  "0-256",
		Content:    "工作区 Redis 连接池内部审批记录",
		CreatedAt:  now - 70,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mStore.InsertTombstone(ctx, memory.TombstoneRecord{
		LineageID:  "lin-forgotten",
		MemoryID:   "mem-forgotten",
		Boundary:   "personal",
		ContentSHA: "deadbeef",
		ExcludedOrigins: []map[string]string{
			{"source": "claude", "session_id": "sess-forgotten", "locator": "0-256"},
		},
		Reason:    "user forgot",
		Hard:      false,
		Active:    true,
		CreatedAt: now - 40,
	}); err != nil {
		t.Fatal(err)
	}
	_ = mStore.Close()

	return &testFixture{
		vaultDir:    vaultDir,
		stateDB:     stateDB,
		memoryDB:    memoryDB,
		personalDir: personalDir,
		workDir:     workDir,
		unknownDir:  unknownDir,
		now:         now,
	}
}

func seedVaultDB(t *testing.T, vaultDir string) {
	t.Helper()
	ctx := context.Background()
	idxDir := filepath.Join(vaultDir, ".kg", "index")
	if err := os.MkdirAll(idxDir, 0o755); err != nil {
		t.Fatal(err)
	}
	vStore, err := vault.Open(ctx, filepath.Join(idxDir, "vault.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer vStore.Close()

	chunks := []vault.Chunk{
		{
			ChunkID:    "ke-20261101-egress-tls-outage#0",
			EntryID:    "ke-20261101-egress-tls-outage",
			Path:       "03-Debug/ke-20261101-egress-tls-outage.md",
			Title:      "出口 TLS 握手失败复盘",
			Heading:    "现象",
			Type:       "debug",
			Domain:     []string{"network"},
			Status:     "draft",
			Confidence: 0.9,
			Scope:      "personal",
			SourceDate: "2026-11-01",
			BoardDir:   "03-Debug",
			Body:       "出口连续 TLS 握手失败。" + leakText(),
			Text:       "出口 TLS 握手失败复盘 出口连续 TLS 握手失败",
			Tokens:     strings.Join(core.Tokenize("出口 TLS 握手失败复盘 出口连续 TLS 握手失败"), " "),
			Vector:     []float32{1, 0, 0, 0},
			VectorDim:  4,
		},
		{
			ChunkID:    "ke-20250101-old-tls#0",
			EntryID:    "ke-20250101-old-tls",
			Path:       "03-Debug/ke-20250101-old-tls.md",
			Title:      "旧版 TLS 排查",
			Heading:    "",
			Type:       "debug",
			Domain:     []string{"network"},
			Status:     "superseded",
			Confidence: 0.5,
			Scope:      "personal",
			SourceDate: "2025-01-01",
			BoardDir:   "03-Debug",
			Body:       "旧版出口 TLS 握手排查",
			Text:       "旧版 TLS 排查 旧版出口 TLS 握手排查",
			Tokens:     strings.Join(core.Tokenize("旧版 TLS 排查 旧版出口 TLS 握手排查"), " "),
			Vector:     []float32{0.9, 0.1, 0, 0},
			VectorDim:  4,
		},
		{
			ChunkID:    "xp-renamed#0",
			EntryID:    "xp-renamed",
			Path:       "10-Experience/xp-20261102-named-differently.md",
			Title:      "文件名和 id 不一样",
			Heading:    "",
			Type:       "experience",
			Domain:     []string{},
			Status:     "active",
			Confidence: 0.8,
			Scope:      "personal",
			SourceDate: "2026-11-02",
			BoardDir:   "10-Experience",
			Body:       "正文经验总结 出口排查经验",
			Text:       "文件名和 id 不一样 正文经验总结 出口排查经验",
			Tokens:     strings.Join(core.Tokenize("文件名和 id 不一样 正文经验总结 出口排查经验"), " "),
			Vector:     []float32{0, 1, 0, 0},
			VectorDim:  4,
		},
	}
	if _, err := vStore.ReplaceChunks(ctx, chunks); err != nil {
		t.Fatal(err)
	}

	// Build matching manifest.json so freshness check sees 0 pending files.
	stamps := scanVaultStamps(vaultDir)
	files := make(map[string]indexManifestFile, len(stamps))
	for rel, st := range stamps {
		files[rel] = indexManifestFile{MtimeNS: st.mtimeNS, Size: st.size, SHA: "ok", EntryID: rel}
	}
	manifest := indexManifest{
		Backend:     "sqlite",
		Schema:      2,
		Model:       "stub-embed",
		Dim:         4,
		Granularity: "entry",
		Updated:     "2026-12-24T22:00:00+08:00",
		Files:       files,
	}
	raw, _ := json.Marshal(manifest)
	writeTestFile(t, filepath.Join(idxDir, "manifest.json"), string(raw))
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func rpcRoundTrip(t *testing.T, srv *Server, req map[string]any) *RPCResponse {
	t.Helper()
	raw, err := MarshalCompactJSON(req)
	if err != nil {
		t.Fatal(err)
	}
	return srv.HandleRaw(context.Background(), raw)
}

func callToolJSON(t *testing.T, srv *Server, name string, args map[string]any) map[string]any {
	t.Helper()
	resp := rpcRoundTrip(t, srv, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": args,
		},
	})
	if resp == nil || resp.Error != nil {
		t.Fatalf("tools/call %s failed: %+v", name, resp)
	}
	tcr, ok := resp.Result.(ToolCallResult)
	if !ok {
		t.Fatalf("unexpected result type %T", resp.Result)
	}
	if tcr.IsError || len(tcr.Content) == 0 {
		t.Fatalf("unexpected tool call result: %+v", tcr)
	}
	text := tcr.Content[0].Text
	assertNoSecretLeaks(t, text)
	if tcr.StructuredContent != nil {
		scRaw, _ := MarshalCompactJSON(tcr.StructuredContent)
		assertNoSecretLeaks(t, string(scRaw))
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("invalid json from tool %s: %v (raw=%s)", name, err, text)
	}
	return out
}

func TestJSONRPCProtocolAndDualProfileSeparation(t *testing.T) {
	fix := setupFixture(t)
	p := NewPlane(fix.vaultDir, fix.stateDB, fix.memoryDB, fix.personalDir, fix.personalDir)
	p.Clock = func() int64 { return fix.now }

	roSrv, err := NewServer(ServerConfig{Profile: ProfileReadonly, Plane: p})
	if err != nil {
		t.Fatal(err)
	}
	memSrv, err := NewServer(ServerConfig{Profile: ProfileMemory, Plane: p})
	if err != nil {
		t.Fatal(err)
	}

	// Initialize readonly profile.
	initRO := rpcRoundTrip(t, roSrv, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{"protocolVersion": "2025-06-18"},
	})
	ir := initRO.Result.(InitializeResult)
	if ir.ServerInfo.Name != ServerNameReadonly || !strings.Contains(ir.Instructions, "project_status") {
		t.Fatalf("unexpected readonly initialize: %+v", ir)
	}

	// Initialize memory profile.
	initMem := rpcRoundTrip(t, memSrv, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{"protocolVersion": "2025-06-18"},
	})
	im := initMem.Result.(InitializeResult)
	if im.ServerInfo.Name != ServerNameMemory || !strings.Contains(im.Instructions, "memory_propose") {
		t.Fatalf("unexpected memory initialize: %+v", im)
	}

	// Notification produces nil response.
	if resp := rpcRoundTrip(t, roSrv, map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
	}); resp != nil {
		t.Fatalf("expected nil reply for notification, got %+v", resp)
	}

	// Ping returns {}.
	ping := rpcRoundTrip(t, roSrv, map[string]any{"jsonrpc": "2.0", "id": 9, "method": "ping"})
	if ping == nil || ping.Error != nil {
		t.Fatalf("ping failed: %+v", ping)
	}

	// Readonly tools/list exposes ALL 10 readonly tools, all readOnlyHint=true, ZERO write tools.
	listRO := rpcRoundTrip(t, roSrv, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
	tlRO := listRO.Result.(ToolListResult)
	var roNames []string
	for _, td := range tlRO.Tools {
		roNames = append(roNames, td.Name)
		if td.Annotations == nil || !td.Annotations.ReadOnlyHint {
			t.Fatalf("readonly tool %q missing readOnlyHint=true", td.Name)
		}
	}
	sort.Strings(roNames)
	wantRO := append([]string{}, ReadonlyToolNames...)
	sort.Strings(wantRO)
	if strings.Join(roNames, ",") != strings.Join(wantRO, ",") {
		t.Fatalf("readonly tools mismatch:\n got: %v\nwant: %v", roNames, wantRO)
	}

	// Memory tools/list exposes ONLY memory_propose & memory_forget (never memory_confirm).
	listMem := rpcRoundTrip(t, memSrv, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
	tlMem := listMem.Result.(ToolListResult)
	var memNames []string
	for _, td := range tlMem.Tools {
		memNames = append(memNames, td.Name)
	}
	sort.Strings(memNames)
	if strings.Join(memNames, ",") != "memory_forget,memory_propose" {
		t.Fatalf("memory tools mismatch: %v", memNames)
	}

	// Calling write tool on readonly server returns -32602 InvalidParams.
	badCall := rpcRoundTrip(t, roSrv, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params":  map[string]any{"name": "memory_propose", "arguments": map[string]any{}},
	})
	if badCall.Error == nil || badCall.Error.Code != CodeInvalidParams {
		t.Fatalf("expected invalid params for disallowed tool, got %+v", badCall)
	}

	// Unknown method & malformed JSON return standard JSON-RPC errors.
	unk := rpcRoundTrip(t, roSrv, map[string]any{"jsonrpc": "2.0", "id": 4, "method": "nope/method"})
	if unk.Error == nil || unk.Error.Code != CodeMethodNotFound {
		t.Fatalf("expected -32601, got %+v", unk)
	}
	parseErr := roSrv.HandleRaw(context.Background(), []byte("{broken"))
	if parseErr == nil || parseErr.Error == nil || parseErr.Error.Code != CodeParseError {
		t.Fatalf("expected -32700, got %+v", parseErr)
	}
}

func TestAllTenReadonlyToolsAndRedaction(t *testing.T) {
	fix := setupFixture(t)
	seedVaultDB(t, fix.vaultDir)

	p := NewPlane(fix.vaultDir, fix.stateDB, fix.memoryDB, fix.personalDir, fix.personalDir)
	p.Clock = func() int64 { return fix.now }
	srv, err := NewServer(ServerConfig{Profile: ProfileReadonly, Plane: p})
	if err != nil {
		t.Fatal(err)
	}

	// 1. search_knowledge (FTS5 + board filter + default inactive exclusion + unknown_board).
	sk := callToolJSON(t, srv, "search_knowledge", map[string]any{"query": "出口 TLS 握手"})
	skRes := sk["results"].([]any)
	if len(skRes) == 0 {
		t.Fatalf("expected search_knowledge hits, got %+v", sk)
	}
	for _, item := range skRes {
		m := item.(map[string]any)
		if m["id"] == "ke-20250101-old-tls" {
			t.Fatalf("superseded entry must be excluded by default")
		}
	}
	skInc := callToolJSON(t, srv, "search_knowledge", map[string]any{
		"query": "TLS", "board": "排障", "include_inactive": true,
	})
	foundOld := false
	for _, item := range skInc["results"].([]any) {
		if item.(map[string]any)["id"] == "ke-20250101-old-tls" {
			foundOld = true
		}
	}
	if !foundOld {
		t.Fatalf("expected superseded entry with include_inactive=true, got %+v", skInc)
	}
	skBadBoard := callToolJSON(t, srv, "search_knowledge", map[string]any{"query": "TLS", "board": "不存在"})
	if skBadBoard["error"].(map[string]any)["code"] != "unknown_board" {
		t.Fatalf("expected unknown_board, got %+v", skBadBoard)
	}

	// 2. get_entry (by id, mismatched filename, relative path, superseded warning, traversal rejected).
	ge := callToolJSON(t, srv, "get_entry", map[string]any{"id": "ke-20261101-egress-tls-outage"})
	if ge["path"] != "03-Debug/ke-20261101-egress-tls-outage.md" {
		t.Fatalf("unexpected get_entry path: %+v", ge)
	}
	geRenamed := callToolJSON(t, srv, "get_entry", map[string]any{"id": "xp-renamed"})
	if !strings.HasSuffix(geRenamed["path"].(string), "named-differently.md") {
		t.Fatalf("expected renamed entry match, got %+v", geRenamed)
	}
	geOld := callToolJSON(t, srv, "get_entry", map[string]any{"id": "ke-20250101-old-tls"})
	if warn, _ := geOld["warning"].(string); !strings.Contains(warn, "superseded") {
		t.Fatalf("expected superseded warning, got %+v", geOld)
	}
	geTrav := callToolJSON(t, srv, "get_entry", map[string]any{"id": "../../etc/passwd"})
	if geTrav["error"].(map[string]any)["code"] != "entry_not_found" {
		t.Fatalf("expected traversal rejection, got %+v", geTrav)
	}

	// 3. project_status (live board match, project page fallback, unknown project).
	ps := callToolJSON(t, srv, "project_status", map[string]any{"project": "Demo"})
	if ps["project"] != "demo" || ps["stage"] != "waiting" || ps["dirty"].(float64) != 3 {
		t.Fatalf("unexpected project_status: %+v", ps)
	}
	psPage := callToolJSON(t, srv, "project_status", map[string]any{"project": "paper-only"})
	if psPage["kb"].(map[string]any)["state"] != "调研。" {
		t.Fatalf("expected paper-only kb fallback, got %+v", psPage)
	}
	psMiss := callToolJSON(t, srv, "project_status", map[string]any{"project": "unknown-proj"})
	if psMiss["error"].(map[string]any)["code"] != "project_not_found" {
		t.Fatalf("expected project_not_found, got %+v", psMiss)
	}

	// 4. recent_sessions (window 24h vs 168h).
	rs24 := callToolJSON(t, srv, "recent_sessions", map[string]any{})
	if rs24["count"].(float64) != 1 {
		t.Fatalf("expected 1 session in 24h, got %+v", rs24)
	}
	rs168 := callToolJSON(t, srv, "recent_sessions", map[string]any{"project": "demo", "hours": 168})
	if rs168["count"].(float64) != 2 {
		t.Fatalf("expected 2 sessions in 168h, got %+v", rs168)
	}

	// 5. plane_health.
	ph := callToolJSON(t, srv, "plane_health", map[string]any{})
	if ph["waiting_sessions"].(float64) != 1 {
		t.Fatalf("expected waiting_sessions=1, got %+v", ph)
	}
	if len(ph["open_incidents"].([]any)) != 1 {
		t.Fatalf("expected 1 open incident, got %+v", ph)
	}
	if !ph["index"].(map[string]any)["built"].(bool) {
		t.Fatalf("expected index.built=true, got %+v", ph["index"])
	}

	// 6. find_artifact (HTML title/body + URL redaction).
	fa := callToolJSON(t, srv, "find_artifact", map[string]any{"query": "MCP 接入方案"})
	faRes := fa["results"].([]any)
	if len(faRes) < 2 {
		t.Fatalf("expected >=2 artifact hits, got %+v", fa)
	}
	topArt := faRes[0].(map[string]any)
	if topArt["id"] != "artifact:local:plan" || topArt["days_left"].(float64) != 2.0 {
		t.Fatalf("unexpected top artifact: %+v", topArt)
	}
	for _, item := range faRes {
		m := item.(map[string]any)
		if m["id"] == "artifact:orca:leaky" && m["url"] != core.LinkMask {
			t.Fatalf("expected leaky userinfo url masked to %q, got %v", core.LinkMask, m["url"])
		}
	}
	faBody := callToolJSON(t, srv, "find_artifact", map[string]any{"query": "统一入口"})
	if len(faBody["results"].([]any)) == 0 || !strings.Contains(faBody["results"].([]any)[0].(map[string]any)["snippet"].(string), "统一入口") {
		t.Fatalf("expected local HTML body match, got %+v", faBody)
	}

	// 7. similar_incidents (IDF ranking + retro path + audit actions + debug retro_entries).
	si := callToolJSON(t, srv, "similar_incidents", map[string]any{"text": "com.example.web 服务没在运行"})
	siIncs := si["incidents"].([]any)
	if len(siIncs) == 0 {
		t.Fatalf("expected similar_incidents hits, got %+v", si)
	}
	firstInc := siIncs[0].(map[string]any)
	if firstInc["rule"] != "service.down" || firstInc["minutes"].(float64) != 20 {
		t.Fatalf("unexpected first incident: %+v", firstInc)
	}
	retro := firstInc["retro"].(map[string]any)
	if retro["path"] != "03-Debug/ke-20261101-egress-tls-outage.md" {
		t.Fatalf("unexpected retro link: %+v", retro)
	}
	if len(firstInc["actions"].([]any)) != 1 {
		t.Fatalf("expected 1 heal audit action, got %+v", firstInc["actions"])
	}

	// 8. memory_recall (personal sees personal active only, never work or candidate by default).
	mr := callToolJSON(t, srv, "memory_recall", map[string]any{"query": "远端测试"})
	mrRes := mr["results"].([]any)
	if len(mrRes) != 1 || mrRes[0].(map[string]any)["id"] != "mem-personal-1" {
		t.Fatalf("expected only mem-personal-1, got %+v", mr)
	}
	mrWorkQuery := callToolJSON(t, srv, "memory_recall", map[string]any{"query": "内部审批单"})
	if len(mrWorkQuery["results"].([]any)) != 0 {
		t.Fatalf("personal boundary must never recall work memory: %+v", mrWorkQuery)
	}
	// Cross-boundary cwd escape blocked!
	mrEsc := callToolJSON(t, srv, "memory_recall", map[string]any{"query": "内部审批单", "cwd": fix.workDir})
	if mrEsc["error"].(map[string]any)["code"] != "boundary_denied" {
		t.Fatalf("expected boundary_denied on pinned cwd escape, got %+v", mrEsc)
	}

	// 9. memory_read (own boundary allowed, cross-boundary denied).
	mReadOK := callToolJSON(t, srv, "memory_read", map[string]any{"id": "mem-personal-1"})
	if mReadOK["id"] != "mem-personal-1" || mReadOK["tier"] != "L0" {
		t.Fatalf("unexpected memory_read: %+v", mReadOK)
	}
	mReadCross := callToolJSON(t, srv, "memory_read", map[string]any{"id": "mem-work-1"})
	if mReadCross["error"].(map[string]any)["code"] != "boundary_denied" {
		t.Fatalf("expected boundary_denied reading work memory, got %+v", mReadCross)
	}

	// 10. session_search (boundary isolated + tombstoned origin excluded + char budget).
	ss := callToolJSON(t, srv, "session_search", map[string]any{"query": "Redis 连接池"})
	ssRes := ss["results"].([]any)
	if len(ssRes) != 1 || ssRes[0].(map[string]any)["id"] != "dig-p1" {
		t.Fatalf("expected only dig-p1 (excluding tombstoned dig-p2 and work dig-w1), got %+v", ss)
	}
}

func TestSearchKnowledgeRemoteModelServerAndFallback(t *testing.T) {
	fix := setupFixture(t)
	seedVaultDB(t, fix.vaultDir)

	var embedHits, rerankHits int
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/embed":
			embedHits++
			// Return vector [0, 1, 0, 0] pointing to xp-renamed!
			blob, _ := core.EncodeVector([]float32{0, 1, 0, 0})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"shape": []int{1, 4},
				"data":  base64.StdEncoding.EncodeToString(blob),
			})
		case "/rerank":
			rerankHits++
			var req struct {
				Passages []string `json:"passages"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			scores := make([]float64, len(req.Passages))
			for i := range scores {
				scores[i] = float64(i + 1) // reverse order so rerank visibly changes ranking
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"scores": scores})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	p := NewPlane(fix.vaultDir, fix.stateDB, fix.memoryDB, fix.personalDir, fix.personalDir)
	p.Clock = func() int64 { return fix.now }
	p.ModelClient = NewModelClient(ts.URL)
	srv, err := NewServer(ServerConfig{Profile: ProfileReadonly, Plane: p})
	if err != nil {
		t.Fatal(err)
	}

	res := callToolJSON(t, srv, "search_knowledge", map[string]any{"query": "出口", "rerank": true})
	if embedHits == 0 || rerankHits == 0 {
		t.Fatalf("expected remote /embed and /rerank calls, got embed=%d rerank=%d", embedHits, rerankHits)
	}
	if len(res["results"].([]any)) < 2 {
		t.Fatalf("expected hybrid+rerank hits, got %+v", res)
	}

	// Shut down mock server -> must automatically fall back to FTS5 BM25 without failing!
	ts.Close()
	fallback := callToolJSON(t, srv, "search_knowledge", map[string]any{"query": "出口 TLS 握手"})
	if _, hasErr := fallback["error"]; hasErr {
		t.Fatalf("offline model server must fall back to FTS5 cleanly, got error: %+v", fallback["error"])
	}
	if len(fallback["results"].([]any)) == 0 {
		t.Fatalf("expected FTS5 fallback results when model server is down")
	}
}

func TestMemoryProfileWriteGuardrailsAndRateLimit(t *testing.T) {
	fix := setupFixture(t)
	p := NewPlane(fix.vaultDir, fix.stateDB, fix.memoryDB, fix.personalDir, fix.personalDir)
	p.Clock = func() int64 { return fix.now }

	memSrv, err := NewServer(ServerConfig{Profile: ProfileMemory, Plane: p, MaxWrites: 6})
	if err != nil {
		t.Fatal(err)
	}
	roSrv, err := NewServer(ServerConfig{Profile: ProfileReadonly, Plane: p})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Secret content rejected without echoing the secret.
	sec := callToolJSON(t, memSrv, "memory_propose", map[string]any{
		"content": "使用密钥 " + testSecrets["openai"],
		"kind":    "fact",
	})
	if sec["error"].(map[string]any)["code"] != "sensitive_content" {
		t.Fatalf("expected sensitive_content, got %+v", sec)
	}

	// 2. Cross-boundary escape rejected.
	esc := callToolJSON(t, memSrv, "memory_propose", map[string]any{
		"content": "跨边界测试规则",
		"kind":    "rule",
		"cwd":     fix.workDir,
	})
	if esc["error"].(map[string]any)["code"] != "boundary_denied" {
		t.Fatalf("expected boundary_denied, got %+v", esc)
	}

	// 3. Valid proposal creates ONLY candidate / L1 / user_claimed.
	prop := callToolJSON(t, memSrv, "memory_propose", map[string]any{
		"content":         "本地不跑并发 race 重负载测试",
		"kind":            "rule",
		"canonical_key":   "rule.test.no_local_race",
		"idempotency_key": "idem-go-1",
		"source_agent":    "claude",
		"session_id":      "sess-prop-1",
	})
	memObj := prop["memory"].(map[string]any)
	memID := memObj["id"].(string)
	if memObj["status"] != "candidate" || memObj["tier"] != "L1" || memObj["source_kind"] != "user_claimed" {
		t.Fatalf("unexpected proposed memory metadata: %+v", memObj)
	}

	// Idempotency replay returns same memory id; conflicting content rejected.
	replay := callToolJSON(t, memSrv, "memory_propose", map[string]any{
		"content":         "本地不跑并发 race 重负载测试",
		"kind":            "rule",
		"canonical_key":   "rule.test.no_local_race",
		"idempotency_key": "idem-go-1",
	})
	if replay["memory"].(map[string]any)["id"] != memID {
		t.Fatalf("idempotency replay returned different id: %+v", replay)
	}
	conflict := callToolJSON(t, memSrv, "memory_propose", map[string]any{
		"content":         "完全不同的内容",
		"kind":            "rule",
		"idempotency_key": "idem-go-1",
	})
	if conflict["error"].(map[string]any)["code"] != "idempotency_conflict" {
		t.Fatalf("expected idempotency_conflict, got %+v", conflict)
	}

	// 4. Forget suppresses immediately & blocks resurrection via tombstone.
	fgt := callToolJSON(t, memSrv, "memory_forget", map[string]any{
		"id":     memID,
		"reason": "流程变更",
	})
	if fgt["memory"].(map[string]any)["status"] != "suppressed" {
		t.Fatalf("expected suppressed status, got %+v", fgt)
	}

	// Verify read-only server cannot read forgotten memory.
	readAfter := callToolJSON(t, roSrv, "memory_read", map[string]any{"id": memID})
	if readAfter["error"].(map[string]any)["code"] != "memory_not_found" {
		t.Fatalf("forgotten memory must be hidden, got %+v", readAfter)
	}

	// 5. Rate limit enforced on 7th write attempt (MaxWrites=6 used above).
	capped := callToolJSON(t, memSrv, "memory_propose", map[string]any{
		"content": "超出配额",
		"kind":    "fact",
	})
	if capped["error"].(map[string]any)["code"] != "rate_limited" {
		t.Fatalf("expected rate_limited after MaxWrites, got %+v", capped)
	}

	// Fresh session: verify tombstone blocks resurrection and logs resurrection_blocked event!
	memSrv2, err := NewServer(ServerConfig{Profile: ProfileMemory, Plane: p, MaxWrites: 5})
	if err != nil {
		t.Fatal(err)
	}
	resurrect := callToolJSON(t, memSrv2, "memory_propose", map[string]any{
		"content":       "本地不跑并发 race 重负载测试",
		"kind":          "rule",
		"canonical_key": "rule.test.no_local_race",
	})
	if resurrect["error"].(map[string]any)["code"] != "tombstone_blocked" {
		t.Fatalf("expected tombstone_blocked, got %+v", resurrect)
	}

	// Cross-boundary forget rejected.
	crossFgt := callToolJSON(t, memSrv2, "memory_forget", map[string]any{
		"id":     "mem-work-1",
		"reason": "cross boundary test",
	})
	if crossFgt["error"].(map[string]any)["code"] != "boundary_denied" {
		t.Fatalf("expected boundary_denied on cross-boundary forget, got %+v", crossFgt)
	}

	// Verify audit event `resurrection_blocked` was committed in memory_event.
	mStore, err := memory.OpenReadOnly(context.Background(), fix.memoryDB)
	if err != nil {
		t.Fatal(err)
	}
	defer mStore.Close()
	var blockedEvents int
	if err := mStore.DB().QueryRow("SELECT COUNT(*) FROM memory_event WHERE action = 'resurrection_blocked'").Scan(&blockedEvents); err != nil {
		t.Fatal(err)
	}
	if blockedEvents != 1 {
		t.Fatalf("expected 1 resurrection_blocked audit event, got %d", blockedEvents)
	}
}

func TestServeStreamEndToEnd(t *testing.T) {
	fix := setupFixture(t)
	p := NewPlane(fix.vaultDir, fix.stateDB, fix.memoryDB, fix.personalDir, fix.personalDir)
	p.Clock = func() int64 { return fix.now }
	srv, err := NewServer(ServerConfig{Profile: ProfileReadonly, Plane: p})
	if err != nil {
		t.Fatal(err)
	}

	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"project_status","arguments":{"project":"demo"}}}`,
		"",
	}, "\n")
	var out bytes.Buffer
	if err := srv.ServeStream(context.Background(), strings.NewReader(in), &out); err != nil {
		t.Fatalf("ServeStream failed: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 JSON-RPC responses (no reply for notification), got %d: %s", len(lines), out.String())
	}
	assertNoSecretLeaks(t, out.String())
}
