package plane

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	planeStore "github.com/Zzhihon/knowledge-graph/go/internal/store/plane"
)

func TestSessionsCollectorFourSourcesCursorAndRedaction(t *testing.T) {
	vault := t.TempDir()
	projRoot := filepath.Join(vault, "projects")
	projAlpha := filepath.Join(projRoot, "alpha")
	projBeta := filepath.Join(projRoot, "beta")
	for _, dir := range []string{
		projAlpha,
		projBeta,
		filepath.Join(vault, ".kg", "capture"),
		filepath.Join(vault, ".kg", "plane"),
		filepath.Join(vault, "07-Projects"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Write KB project page for alpha.
	projPage := `---
id: proj-alpha
title: Alpha Project
type: project
status: active
repo: alpha
updated: 2026-12-24
---
## Current State
> [!info] 当前状态（截至 12-24）
> **阶段**：正在推进 Phase G2 采集器迁移。
`
	if err := os.WriteFile(filepath.Join(vault, "07-Projects", "proj-alpha.md"), []byte(projPage), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Claude Code session (waiting on question, contains secret token that must be redacted).
	claudeDir := filepath.Join(vault, "src-claude")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	tsRecent := time.Unix(now-900, 0).UTC().Format(time.RFC3339)
	claudeLines := []string{
		fmt.Sprintf(`{"type":"user","sessionId":"claude-s1","cwd":%q,"gitBranch":"main","timestamp":%q,"message":{"content":"帮我排查一下 api_key=sk-secret1234567890123456 报错"}}`, projAlpha, tsRecent),
		fmt.Sprintf(`{"type":"assistant","sessionId":"claude-s1","cwd":%q,"gitBranch":"main","timestamp":%q,"message":{"content":[{"type":"text","text":"查到了原因，要不要我直接修复？"}]}}`, projAlpha, tsRecent),
	}
	claudeFile := filepath.Join(claudeDir, "s1.jsonl")
	if err := os.WriteFile(claudeFile, []byte(strings.Join(claudeLines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. Codex session (done on beta, older timestamp -> combined with dirty git repo becomes stalled).
	codexDir := filepath.Join(vault, "src-codex")
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	tsOld := time.Unix(now-4*planeStore.Day, 0).UTC().Format(time.RFC3339)
	codexLines := []string{
		fmt.Sprintf(`{"type":"session_meta","timestamp":%q,"payload":{"id":"codex-s1","cwd":%q,"git":{"branch":"feat/old"}}}`, tsOld, projBeta),
		fmt.Sprintf(`{"type":"response_item","timestamp":%q,"payload":{"type":"message","role":"user","content":"开始重构 beta 模块"}}`, tsOld),
		fmt.Sprintf(`{"type":"response_item","timestamp":%q,"payload":{"type":"message","role":"assistant","content":"已完成重构并跑通单元测试。"}}`, tsOld),
	}
	codexFile := filepath.Join(codexDir, "c1.jsonl")
	if err := os.WriteFile(codexFile, []byte(strings.Join(codexLines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldMod := time.Unix(now-4*planeStore.Day, 0)
	_ = os.Chtimes(codexFile, oldMod, oldMod)

	// 3. AGY CLI session + conversation_summaries.db.
	agyRoot := filepath.Join(vault, "src-agy")
	agyLogDir := filepath.Join(agyRoot, "brain", "agy-conv-1", ".system_generated", "logs")
	if err := os.MkdirAll(agyLogDir, 0o755); err != nil {
		t.Fatal(err)
	}
	agyLines := []string{
		fmt.Sprintf(`{"type":"USER_INPUT","source":"USER_EXPLICIT","created_at":%q,"content":"检查 AGY CLI 采集器"}`, tsRecent),
		fmt.Sprintf(`{"type":"PLANNER_RESPONSE","source":"MODEL","created_at":%q,"content":"AGY CLI 采集正常。"}`, tsRecent),
	}
	if err := os.WriteFile(filepath.Join(agyLogDir, "transcript.jsonl"), []byte(strings.Join(agyLines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	seedAgySummaryDB(t, filepath.Join(agyRoot, "conversation_summaries.db"), "agy-conv-1", projAlpha, false)

	// 4. Orca AGY session under `<root>/<hash>/brain/...`.
	orcaAgyRoot := filepath.Join(vault, "src-orca-agy")
	orcaHash := filepath.Join(orcaAgyRoot, "hash01")
	orcaLogDir := filepath.Join(orcaHash, "brain", "orca-conv-1", ".system_generated", "logs")
	if err := os.MkdirAll(orcaLogDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(orcaLogDir, "transcript.jsonl"), []byte(strings.Join(agyLines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	seedAgySummaryDB(t, filepath.Join(orcaHash, "conversation_summaries.db"), "orca-conv-1", projAlpha, false)

	// Capture & plane configs.
	captureYAML := fmt.Sprintf(`sources:
  claude: %s
  codex: %s
  agy: %s
  orca_agy: %s
allow:
  - { path: %s, container: true }
deny: []
`, claudeDir, codexDir, agyRoot, orcaAgyRoot, projRoot)
	if err := os.WriteFile(filepath.Join(vault, ".kg", "capture", "config.yaml"), []byte(captureYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	planeYAML := `sessions:
  days: 7
  orca: false
  github_snapshot: ""
`
	if err := os.WriteFile(filepath.Join(vault, ".kg", "plane", "config.yaml"), []byte(planeYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	fakeGit := func(_ context.Context, argv []string, _ time.Duration) (string, error) {
		if len(argv) >= 4 && argv[0] == "git" && argv[1] == "-C" {
			dir := argv[2]
			sub := argv[3]
			switch sub {
			case "rev-parse":
				return dir + "\n", nil
			case "status":
				if dir == projBeta {
					return "# branch.head feat/old\n1 .M N... 100644 100644 100644 a b main.go\n", nil
				}
				return "# branch.head main\n", nil
			case "log":
				if dir == projBeta {
					return fmt.Sprintf("%d\n", now-4*planeStore.Day), nil
				}
				return fmt.Sprintf("%d\n", now-600), nil
			case "config":
				return "https://github.com/test/repo.git\n", nil
			}
		}
		return "", &CommandError{Command: argv[0], Message: "unsupported"}
	}

	dbPath := filepath.Join(vault, ".kg", "plane", "state.db")
	res, err := RunCollector(context.Background(), dbPath, &SessionsCollector{}, CollectContext{
		Now: now, Vault: vault, Run: fakeGit,
	}, RunOptions{})
	if err != nil {
		t.Fatalf("RunCollector sessions failed: %v", err)
	}
	// Expect 2 projects (alpha, beta) + 4 sessions (claude, codex, agy, orca_agy).
	if res.Resources != 6 {
		t.Fatalf("expected 6 resources (2 projects + 4 sessions), got %d (notes=%v)", res.Resources, res.Notes)
	}
	// Beta is stalled (4 days idle + 1 dirty change) -> opens project.stalled info incident!
	if len(res.Changes) != 1 || res.Changes[0].Rule != "project.stalled" || res.Changes[0].ResourceID != "project:beta" {
		t.Fatalf("expected project.stalled open for project:beta, got %+v", res.Changes)
	}

	// Verify secret redaction in cursor & state.db!
	cursorBytes, err := os.ReadFile(SessionCursorPath(vault))
	if err != nil {
		t.Fatalf("cursor file missing: %v", err)
	}
	if strings.Contains(string(cursorBytes), "sk-secret1234567890123456") {
		t.Fatal("secret leaked into sessions-cursor.json")
	}

	st, err := planeStore.OpenReadOnly(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	claudeRes, err := st.GetResource(context.Background(), "session:claude:claude-s1")
	if err != nil || claudeRes == nil {
		t.Fatalf("missing session:claude:claude-s1: %v", err)
	}
	if mapString(claudeRes.Attrs, "state") != "waiting" {
		t.Fatalf("expected claude session state=waiting, got %+v", claudeRes.Attrs["state"])
	}
	if strings.Contains(mapString(claudeRes.Attrs, "last_user"), "sk-secret1234567890123456") {
		t.Fatal("secret leaked into session resource attrs")
	}
	alphaRes, err := st.GetResource(context.Background(), "project:alpha")
	if err != nil || alphaRes == nil || mapString(alphaRes.Attrs, "stage") != "waiting" {
		t.Fatalf("expected project:alpha stage=waiting, got %+v", alphaRes)
	}
}

func seedAgySummaryDB(t *testing.T, dbPath, convID, cwd string, isSubagent bool) {
	t.Helper()
	db, err := core.OpenRW(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open agy summary db: %v", err)
	}
	defer db.Close()
	_, err = db.Exec(`
		CREATE TABLE conversation_summaries(
			conversation_id TEXT PRIMARY KEY,
			workspace_uris TEXT,
			parent_conversation_id TEXT,
			nesting_depth INTEGER
		);
		CREATE TABLE conversation_parents(conversation_id TEXT PRIMARY KEY);
	`)
	if err != nil {
		t.Fatal(err)
	}
	uris, _ := json.Marshal([]string{"file://" + cwd})
	parent := ""
	depth := 0
	if isSubagent {
		parent = "parent-1"
		depth = 1
	}
	_, err = db.Exec(
		"INSERT INTO conversation_summaries(conversation_id, workspace_uris, parent_conversation_id, nesting_depth) VALUES (?, ?, ?, ?)",
		convID, string(uris), parent, depth,
	)
	if err != nil {
		t.Fatal(err)
	}
}

func TestArtifactsCollectorAdaptersSensitiveAndExpiryRules(t *testing.T) {
	vault := t.TempDir()
	planeDir := filepath.Join(vault, ".kg", "plane")
	localDir := filepath.Join(vault, "pages")
	for _, d := range []string{planeDir, localDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Local HTML file containing a secret + internal host, shared publicly via Orca.
	sharedHTML := filepath.Join(localDir, "arch.html")
	htmlContent := `<!doctype html><html><head><title>架构图</title><style>.a{color:red}</style></head>
<body><h1>架构图</h1><p>API Key: sk-live1234567890abcdef and host db.intra.test</p></body></html>`
	if err := os.WriteFile(sharedHTML, []byte(htmlContent), 0o644); err != nil {
		t.Fatal(err)
	}

	// Orca shares map pointing slug `arch-slug` -> sharedHTML.
	sharesFile := filepath.Join(vault, "artifact-shares.json")
	sharesJSON, _ := json.Marshal(map[string]any{
		"shares": map[string]any{
			sharedHTML: map[string]any{"slug": "arch-slug", "editToken": "NEVER-READ-THIS"},
		},
	})
	if err := os.WriteFile(sharesFile, sharesJSON, 0o644); err != nil {
		t.Fatal(err)
	}

	now := int64(1762300000)
	// Claude import file.
	claudeJSON, _ := json.Marshal(map[string]any{
		"version":   1,
		"synced_at": time.Unix(now-3600, 0).UTC().Format(time.RFC3339),
		"items": []map[string]any{
			{
				"url":        "https://claude.ai/artifact/abc12345",
				"title":      "迁移方案",
				"visibility": "private",
			},
		},
	})
	if err := os.WriteFile(filepath.Join(planeDir, "claude-artifacts.json"), claudeJSON, 0o644); err != nil {
		t.Fatal(err)
	}

	artifactsYAML := fmt.Sprintf(`local:
  - path: %s
    origin: answer-me-with-html
    glob: ["*.html"]
orca:
  enabled: true
  shares: [%s]
claude:
  import: claude-artifacts.json
sensitive:
  internal_domains: [intra.test]
`, localDir, sharesFile)
	if err := os.WriteFile(filepath.Join(planeDir, "artifacts.yaml"), []byte(artifactsYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	// Mock `orca artifacts list --json` returning 1 public artifact expiring in 2 days.
	expiresISO := time.Unix(now+2*planeStore.Day, 0).UTC().Format(time.RFC3339)
	fakeOrca := func(_ context.Context, argv []string, _ time.Duration) (string, error) {
		if len(argv) >= 3 && argv[0] == "orca" && argv[1] == "artifacts" && argv[2] == "list" {
			return fmt.Sprintf(`{"ok":true,"result":{"artifacts":[{"shareUrl":"https://orca.example.com/s/arch-slug","artifact":{"slug":"arch-slug","originalFileName":"arch.html","expiresAt":%q}}]}}`, expiresISO), nil
		}
		return "", &CommandError{Command: argv[0], Message: "unexpected"}
	}

	dbPath := filepath.Join(planeDir, "state.db")
	res, err := RunCollector(context.Background(), dbPath, &ArtifactsCollector{}, CollectContext{
		Now: now, Vault: vault, Run: fakeOrca,
	}, RunOptions{})
	if err != nil {
		t.Fatalf("RunCollector artifacts failed: %v", err)
	}
	// Expect 3 artifacts: orca:arch-slug, local:<hash>, claude:abc12345.
	if res.Resources != 3 {
		t.Fatalf("expected 3 artifacts, got %d (notes=%v)", res.Resources, res.Notes)
	}

	// Expect BOTH artifact.public_sensitive (critical) AND artifact.expiring (warning) on artifact:orca:arch-slug!
	rulesOpened := map[string]bool{}
	for _, c := range res.Changes {
		if c.Action == "open" && c.ResourceID == "artifact:orca:arch-slug" {
			rulesOpened[c.Rule] = true
		}
	}
	if !rulesOpened[RulePublicSensitive] || !rulesOpened[RuleArtifactExpiring] {
		t.Fatalf("expected both public_sensitive and expiring open, got %+v", res.Changes)
	}

	// Verify HTML title replaced filename on Orca share AND same_file linked local & orca artifacts.
	st, err := planeStore.OpenReadOnly(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	orcaRes, err := st.GetResource(context.Background(), "artifact:orca:arch-slug")
	if err != nil || orcaRes == nil {
		t.Fatalf("missing artifact:orca:arch-slug: %v", err)
	}
	if orcaRes.Name != "架构图" {
		t.Fatalf("expected extracted HTML title 架构图, got %q", orcaRes.Name)
	}
	if len(toStringList(orcaRes.Attrs["same_file"])) != 1 {
		t.Fatalf("expected same_file cross-link, got %+v", orcaRes.Attrs["same_file"])
	}
}
