package capture

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	"github.com/Zzhihon/knowledge-graph/go/internal/store/plane"
)

func TestScanClaudeAndOrcaAGYWithScrubbingAndPendingCap(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	vaultDir := filepath.Join(root, "vault")
	projDir := filepath.Join(root, "projects", "demo-app")
	deniedDir := filepath.Join(root, "projects", "secret-corp")
	claudeDir := filepath.Join(root, "claude-projects", "p1")
	orcaHashDir := filepath.Join(root, "orca", "agy-sessions", "hash123")
	orcaConvMain := filepath.Join(orcaHashDir, "brain", "conv-main-001", ".system_generated", "logs")
	orcaConvSub := filepath.Join(orcaHashDir, "brain", "conv-sub-002", ".system_generated", "logs")

	for _, d := range []string{
		filepath.Join(vaultDir, ".kg", "capture"),
		projDir, deniedDir, claudeDir, orcaConvMain, orcaConvSub,
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Build read-only Orca AGY conversation_summaries.db fixture.
	sumDBPath := filepath.Join(orcaHashDir, "conversation_summaries.db")
	db, err := core.OpenRW(ctx, sumDBPath)
	if err != nil {
		t.Fatalf("open summaries db: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE conversation_summaries (
			conversation_id TEXT PRIMARY KEY,
			workspace_uris TEXT,
			parent_conversation_id TEXT,
			nesting_depth INTEGER
		);
		CREATE TABLE conversation_parents (
			conversation_id TEXT PRIMARY KEY
		);
	`); err != nil {
		t.Fatal(err)
	}
	wsJSON, _ := json.Marshal([]string{"file://" + projDir})
	if _, err := db.ExecContext(ctx, `
		INSERT INTO conversation_summaries VALUES ('conv-main-001', ?, '', 0);
		INSERT INTO conversation_summaries VALUES ('conv-sub-002', ?, 'conv-main-001', 1);
	`, string(wsJSON), string(wsJSON)); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	// Write Claude session containing sensitive token, IP, and home path.
	claudeFile := filepath.Join(claudeDir, "sess-claude.jsonl")
	claudeLines := strings.Join([]string{
		mustJSON(map[string]any{
			"type":      "user",
			"sessionId": "claude-12345678",
			"cwd":       projDir,
			"gitBranch": "main",
			"timestamp": "2026-12-24T08:00:00Z",
			"message": map[string]any{
				"content": "请帮我排查 SQLite WAL 写入锁问题，另外不要泄露 sk-proj-ABCDEF1234567890XYZ 以及内网 10.20.30.40 和 /Users/alice/secret.env 路径。",
			},
		}),
		mustJSON(map[string]any{
			"type":      "assistant",
			"sessionId": "claude-12345678",
			"cwd":       projDir,
			"timestamp": "2026-12-24T08:01:00Z",
			"message": map[string]any{
				"content": []any{
					map[string]any{"type": "text", "text": "已定位原因：需要把读连接池和写连接池拆开，OpenRO 设置 query_only=ON。"},
					map[string]any{"type": "tool_use", "name": "Edit", "input": map[string]any{"file_path": "/Users/alice/go/server.go"}},
				},
			},
		}),
	}, "\n") + "\n"
	if err := os.WriteFile(claudeFile, []byte(claudeLines), 0o644); err != nil {
		t.Fatal(err)
	}

	// Write Orca AGY main & subagent transcripts.
	agyMainFile := filepath.Join(orcaConvMain, "transcript.jsonl")
	agyMainLines := strings.Join([]string{
		mustJSON(map[string]any{
			"type":       "USER_INPUT",
			"source":     "USER_EXPLICIT",
			"created_at": "2026-12-24T08:05:00Z",
			"content":    "排查 Orca AGY 会话采集逻辑，确认 glob 路径 ~/Library/Application Support/orca/agy-sessions/*/brain 能否正确命中工作区。",
		}),
		mustJSON(map[string]any{
			"type":       "PLANNER_RESPONSE",
			"source":     "MODEL",
			"created_at": "2026-12-24T08:06:00Z",
			"content":    "已确认 Orca AGY 会话按 glob 展开并从 conversation_summaries.db 解析 workspace_uris。",
			"tool_calls": []any{map[string]any{"name": "run_command", "args": map[string]any{"CommandLine": "git status"}}},
		}),
	}, "\n") + "\n"
	if err := os.WriteFile(agyMainFile, []byte(agyMainLines), 0o644); err != nil {
		t.Fatal(err)
	}
	agySubFile := filepath.Join(orcaConvSub, "transcript.jsonl")
	if err := os.WriteFile(agySubFile, []byte(agyMainLines), 0o644); err != nil {
		t.Fatal(err)
	}

	// Set mtime older than idle_minutes (30m).
	oldTime := time.Date(2026, 12, 24, 9, 0, 0, 0, ShanghaiTZ())
	for _, f := range []string{claudeFile, agyMainFile, agySubFile} {
		if err := os.Chtimes(f, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
	}

	// Write capture config.yaml with Orca AGY glob + max_pending_batches=1.
	orcaGlob := filepath.Join(root, "orca", "agy-sessions", "*", "brain")
	cfgYAML := "start_date: \"2026-12-01\"\n" +
		"sources:\n" +
		"  claude: " + claudeDir + "\n" +
		"  orca_agy: " + orcaGlob + "\n" +
		"allow:\n" +
		"  - path: " + filepath.Join(root, "projects") + "\n" +
		"    container: true\n" +
		"deny:\n" +
		"  - " + deniedDir + "\n" +
		"budget:\n" +
		"  min_user_chars: 20\n" +
		"  idle_minutes: 30\n" +
		"  max_pending_batches: 1\n"
	if err := os.WriteFile(filepath.Join(vaultDir, ".kg", "capture", "config.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig(vaultDir)
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}

	now := time.Date(2026, 12, 24, 11, 0, 0, 0, ShanghaiTZ())
	res, err := Scan(ctx, cfg, ScanOptions{Now: now})
	if err != nil {
		t.Fatalf("Scan failed: %v", err)
	}
	if res.BatchID == "" || len(res.Parts) != 2 {
		t.Fatalf("expected 1 batch with 2 parts (claude + orca_agy main), got batch=%q parts=%d skipped=%+v",
			res.BatchID, len(res.Parts), res.Skipped)
	}
	if res.Skipped["subagent"] != 1 {
		t.Fatalf("expected 1 skipped AGY subagent, got skipped=%+v", res.Skipped)
	}

	// Verify secret scrubbing on written digest files.
	batchDir := filepath.Join(cfg.InboxDir, res.BatchID)
	entries, err := os.ReadDir(batchDir)
	if err != nil {
		t.Fatalf("read batch dir: %v", err)
	}
	foundDigest := false
	for _, ent := range entries {
		if !strings.HasSuffix(ent.Name(), ".md") {
			continue
		}
		foundDigest = true
		raw, _ := os.ReadFile(filepath.Join(batchDir, ent.Name()))
		txt := string(raw)
		if strings.Contains(txt, "sk-proj-ABCDEF1234567890XYZ") {
			t.Fatalf("secret API key leaked into digest %s", ent.Name())
		}
		if strings.Contains(txt, "10.20.30.40") {
			t.Fatalf("private IP leaked into digest %s", ent.Name())
		}
		if strings.Contains(txt, "/Users/alice") {
			t.Fatalf("home directory username leaked into digest %s", ent.Name())
		}
	}
	if !foundDigest {
		t.Fatal("expected markdown digest files in batch dir")
	}

	// Second scan must hit max_pending_batches cap (1 pending batch without result.md).
	res2, err := Scan(ctx, cfg, ScanOptions{Now: now.Add(time.Hour)})
	if err != nil {
		t.Fatalf("second Scan failed: %v", err)
	}
	if res2.BatchID != "" || len(res2.Parts) != 0 || len(res2.Pending) != 1 {
		t.Fatalf("expected scan blocked by max_pending_batches=1, got %+v", res2)
	}
}

func TestCollectBriefWithPlaneAndMockAIHot(t *testing.T) {
	ctx := context.Background()
	vaultDir := t.TempDir()
	for _, d := range []string{
		filepath.Join(vaultDir, ".kg", "capture", "inbox", "20261224-080000"),
		filepath.Join(vaultDir, "07-Projects"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(vaultDir, ".kg", "capture", "config.yaml"), []byte("brief:\n  aihot: true\n"), 0o644)
	_ = os.WriteFile(filepath.Join(vaultDir, ".kg", "capture", "inbox", "20261224-080000", ResultFile), []byte("# Done\n"), 0o644)
	_ = os.WriteFile(filepath.Join(vaultDir, "07-Projects", "proj-demo.md"), []byte("---\nid: proj-demo\ntitle: Demo Project\nstatus: active\n---\nProgress.\n"), 0o644)

	// Populate state.db with one incident and remote fare.
	pStore, err := plane.Open(ctx, core.VaultPaths(vaultDir).StateDB)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().In(ShanghaiTZ())
	_, _ = pStore.UpsertResources(ctx, []plane.Resource{
		{ID: "egress:main", Kind: "egress", Name: "主出口", Source: "egress", Attrs: map[string]any{}},
	}, now.Unix())
	_, _, _ = pStore.OpenIncident(ctx, plane.Incident{
		ResourceID: "egress:main", Rule: "egress.outage", OpenedAt: now.Unix() - 600,
		Severity: "warning", Summary: "短时断线",
	})
	_ = pStore.Close()

	aihotSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dailies/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{"report": map[string]any{"summary": "今日 AI 摘要"}})
		case "/items":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []any{
					map[string]any{
						"title":       "Go 1.26 Released",
						"summary":     "Faster SQLite",
						"publishedAt": now.UTC().Format(time.RFC3339),
						"links":       map[string]any{"original": "https://example.org/go"},
					},
				},
				"page": map[string]any{"hasMore": false},
			})
		}
	}))
	defer aihotSrv.Close()

	cfg, err := LoadConfig(vaultDir)
	if err != nil {
		t.Fatal(err)
	}
	res, err := CollectBrief(ctx, cfg, BriefOptions{
		Fetch:     true,
		Now:       now,
		AIHotBase: aihotSrv.URL,
	})
	if err != nil {
		t.Fatalf("CollectBrief failed: %v", err)
	}
	if res.BriefID == "" || !fileExists(res.File) {
		t.Fatalf("expected input.json written, got %+v", res)
	}
	if _, ok := res.Data["plane"]; !ok {
		t.Fatalf("expected plane block in brief input")
	}
	aihot, _ := res.Data["aihot"].(map[string]any)
	items, _ := aihot["items"].([]map[string]any)
	if len(items) != 1 || items[0]["title"] != "Go 1.26 Released" {
		t.Fatalf("unexpected aihot items: %+v", aihot)
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
