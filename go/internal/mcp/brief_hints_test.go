package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	"unicode/utf8"
)

func TestBriefLegacyProjectOnlyAndL0WrappedParity(t *testing.T) {
	fix := setupFixture(t)
	ctx := context.Background()

	// 1. With active L0 memories: wrapped in `<kg-brief snapshot=<sha8> boundary=personal>`.
	l0 := RunBrief(ctx, BriefOptions{
		Vault:    fix.vaultDir,
		StateDB:  fix.stateDB,
		MemoryDB: fix.memoryDB,
		CWD:      fix.personalDir,
		Clock:    func() int64 { return fix.now },
	})
	if !strings.HasPrefix(l0, "<kg-brief snapshot=") || !strings.Contains(l0, "boundary=personal>") || !strings.HasSuffix(l0, "</kg-brief>") {
		t.Fatalf("unexpected L0 brief wrapper:\n%s", l0)
	}
	if !strings.Contains(l0, "合并 PR 前必须先跑远端测试") {
		t.Fatalf("expected active L0 personal rule in brief:\n%s", l0)
	}
	if strings.Contains(l0, "待审候选") || strings.Contains(l0, "内部审批单") {
		t.Fatalf("candidate or cross-boundary work memory leaked into personal brief:\n%s", l0)
	}
	if !strings.Contains(l0, "## kg：demo 的现状") {
		t.Fatalf("expected project status inside L0 brief:\n%s", l0)
	}
	if len(strings.Split(l0, "\n")) > MaxL0BriefLines || utf8.RuneCountInString(l0) > MaxL0BriefChars {
		t.Fatalf("brief exceeded L0 budgets: lines=%d chars=%d", len(strings.Split(l0, "\n")), utf8.RuneCountInString(l0))
	}
	assertNoSecretLeaks(t, l0)

	// 2. Explicit --boundary work isolates work L0 memories cleanly.
	workBrief := RunBrief(ctx, BriefOptions{
		Vault:    fix.vaultDir,
		StateDB:  filepath.Join(t.TempDir(), "missing-state.db"),
		MemoryDB: fix.memoryDB,
		Boundary: "work",
		Clock:    func() int64 { return fix.now },
	})
	if !strings.Contains(workBrief, "boundary=work>") || !strings.Contains(workBrief, "内部审批单") || strings.Contains(workBrief, "远端测试") {
		t.Fatalf("unexpected explicit work boundary brief:\n%s", workBrief)
	}

	// 3. Unknown cwd returns empty string (fail-closed, zero noise).
	if got := RunBrief(ctx, BriefOptions{
		Vault:    fix.vaultDir,
		StateDB:  fix.stateDB,
		MemoryDB: fix.memoryDB,
		CWD:      fix.unknownDir,
		Clock:    func() int64 { return fix.now },
	}); got != "" {
		t.Fatalf("expected empty brief for unknown cwd, got:\n%s", got)
	}

	// 4. Legacy project-only brief (no memory.db): exact format matching Python test_mcp.py.
	legacy := RunBrief(ctx, BriefOptions{
		Vault:    fix.vaultDir,
		StateDB:  fix.stateDB,
		MemoryDB: filepath.Join(t.TempDir(), "no-memory.db"),
		CWD:      fix.personalDir,
		Clock:    func() int64 { return fix.now },
	})
	lines := strings.Split(legacy, "\n")
	if len(lines) == 0 || !strings.HasPrefix(lines[0], "## kg：demo 的现状") {
		t.Fatalf("expected legacy project header, got:\n%s", legacy)
	}
	if len(lines) > MaxBriefLines {
		t.Fatalf("legacy brief exceeded %d lines: %d", MaxBriefLines, len(lines))
	}
	if !strings.Contains(legacy, "3 处未提交") || !strings.Contains(legacy, "未合并 PR 1 个：#7 接 MCP") {
		t.Fatalf("missing repo/PR summary in legacy brief:\n%s", legacy)
	}
	foundIncident := false
	for _, ln := range lines {
		if strings.Contains(ln, "未关闭事故") && !strings.Contains(ln, "egress") {
			foundIncident = true
		}
	}
	if !foundIncident {
		t.Fatalf("expected open incident line without resource prefix:\n%s", legacy)
	}
	assertNoSecretLeaks(t, legacy)

	// 5. Missing both memory.db and state.db -> empty output.
	if got := RunBrief(ctx, BriefOptions{
		Vault:    fix.vaultDir,
		StateDB:  filepath.Join(t.TempDir(), "missing.db"),
		MemoryDB: filepath.Join(t.TempDir(), "missing-mem.db"),
		CWD:      fix.personalDir,
	}); got != "" {
		t.Fatalf("expected empty brief when both DBs missing, got:\n%s", got)
	}
}

func TestBriefLiveGitStatusAndHarnessFormats(t *testing.T) {
	fix := setupFixture(t)
	ctx := context.Background()

	// Initialize a real git repo in fix.personalDir with one untracked file to test QuickGitStatus fallback.
	if _, err := exec.LookPath("git"); err == nil {
		cmdInit := exec.Command("git", "-C", fix.personalDir, "init", "-b", "main")
		if err := cmdInit.Run(); err == nil {
			writeTestFile(t, filepath.Join(fix.personalDir, "dirty.txt"), "uncommitted\n")
			got := RunBrief(ctx, BriefOptions{
				Vault:    fix.vaultDir,
				StateDB:  filepath.Join(t.TempDir(), "missing-state.db"),
				MemoryDB: fix.memoryDB,
				CWD:      fix.personalDir,
				Clock:    func() int64 { return fix.now },
			})
			if !strings.Contains(got, "仓库 demo（main）：1 处未提交") {
				t.Fatalf("expected live git status summary in brief, got:\n%s", got)
			}
		}
	}

	// Test harness stdin parsing and JSON formatting for agy / claude / codex.
	if got := ParseHarnessCWD("agy", strings.NewReader(`{"workspacePaths":["/tmp/a","/tmp/b"]}`)); got != "/tmp/a" {
		t.Fatalf("agy cwd mismatch: %q", got)
	}
	if got := ParseHarnessCWD("claude", strings.NewReader(`{"cwd":"/tmp/c"}`)); got != "/tmp/c" {
		t.Fatalf("claude cwd mismatch: %q", got)
	}
	agyJSON, err := FormatHarnessBrief("agy", "hello <brief>")
	if err != nil || !strings.Contains(agyJSON, `"injectSteps"`) || !strings.Contains(agyJSON, "<brief>") {
		t.Fatalf("unexpected agy JSON: %q err=%v", agyJSON, err)
	}
	if emptyAgy, err := FormatHarnessBrief("agy", ""); err != nil || emptyAgy != "{}" {
		t.Fatalf("expected {} for empty agy brief, got %q err=%v", emptyAgy, err)
	}
	claudeJSON, err := FormatHarnessBrief("claude", "hello")
	if err != nil || !strings.Contains(claudeJSON, `"SessionStart"`) {
		t.Fatalf("unexpected claude JSON: %q err=%v", claudeJSON, err)
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestPromptHintsDirectOpenROAndMarkerSafety(t *testing.T) {
	fix := setupFixture(t)
	seedVaultDB(t, fix.vaultDir)
	cacheDir := filepath.Join(t.TempDir(), "markers")
	ctx := context.Background()

	runHints := func(payload string, cwd string) string {
		var out bytes.Buffer
		RunPromptHints(ctx, PromptHintsOptions{
			Vault:       fix.vaultDir,
			MemoryDB:    fix.memoryDB,
			CWD:         cwd,
			CacheDir:    cacheDir,
			DisableHTTP: true,
			Clock:       func() int64 { return fix.now },
		}, strings.NewReader(payload), &out)
		return out.String()
	}

	// 1. Valid prompt matches vault.db title + boundary-scoped memory.db (NO HTTP server required!).
	out1 := runHints(`{"prompt":"排查出口 TLS 握手失败和远端测试","session_id":"../../unsafe/sess-1"}`, fix.personalDir)
	if out1 == "" {
		t.Fatal("expected UserPromptSubmit hook JSON output")
	}
	assertNoSecretLeaks(t, out1)

	var parsed map[string]any
	if err := json.Unmarshal([]byte(out1), &parsed); err != nil {
		t.Fatalf("invalid hook JSON %q: %v", out1, err)
	}
	spec := parsed["hookSpecificOutput"].(map[string]any)
	if spec["hookEventName"] != "UserPromptSubmit" {
		t.Fatalf("unexpected hookEventName: %+v", spec)
	}
	ctxText := spec["additionalContext"].(string)
	if !strings.Contains(ctxText, "ke-20261101-egress-tls-outage") {
		t.Fatalf("expected vault entry match in hints: %s", ctxText)
	}
	if strings.Contains(ctxText, "ke-20250101-old-tls") {
		t.Fatalf("superseded entry must not appear in prompt hints: %s", ctxText)
	}
	if !strings.Contains(ctxText, "mem-personal-1") || strings.Contains(ctxText, "mem-work-1") {
		t.Fatalf("expected boundary-isolated memory match: %s", ctxText)
	}

	// Marker file is hashed (traversal-safe) with 0600 perms.
	sum := sha256.Sum256([]byte("../../unsafe/sess-1"))
	marker := filepath.Join(cacheDir, hex.EncodeToString(sum[:])+".seen")
	fi, err := os.Stat(marker)
	if err != nil {
		t.Fatalf("expected marker file %s: %v", marker, err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected marker perm 0600, got %o", fi.Mode().Perm())
	}

	// 2. Repeat in same session is suppressed silently.
	if out2 := runHints(`{"prompt":"排查出口 TLS 握手失败","session_id":"../../unsafe/sess-1"}`, fix.personalDir); out2 != "" {
		t.Fatalf("expected duplicate session prompt suppressed, got %q", out2)
	}

	// 3. Quiet/skip heuristics & invalid payloads emit nothing and do not create markers.
	for i, bad := range []string{
		"{invalid",
		`{}`,
		`{"prompt":" ","session_id":"s-bad"}`,
		`{"prompt":"/clear","session_id":"s-slash"}`,
		`{"prompt":"好的","session_id":"s-ok"}`,
		`{"prompt":"的 与 a & ?","session_id":"s-punct"}`,
		`{"prompt":"完全不相关的烹饪食谱","session_id":"s-miss"}`,
	} {
		if got := runHints(bad, fix.personalDir); got != "" {
			t.Fatalf("case %d (%s): expected silent skip, got %q", i, bad, got)
		}
	}
	entries, _ := os.ReadDir(cacheDir)
	if len(entries) != 1 {
		t.Fatalf("skipped/unmatched prompts must not create markers, got %d markers", len(entries))
	}

	// 4. Existing marker symlink is NEVER followed.
	symTarget := filepath.Join(t.TempDir(), "untouched")
	symSum := sha256.Sum256([]byte("sess-symlink"))
	symMarker := filepath.Join(cacheDir, hex.EncodeToString(symSum[:])+".seen")
	if err := os.Symlink(symTarget, symMarker); err != nil {
		t.Fatal(err)
	}
	if got := runHints(`{"prompt":"排查出口 TLS 握手失败","session_id":"sess-symlink"}`, fix.personalDir); got != "" {
		t.Fatalf("symlink marker should suppress output, got %q", got)
	}
	if _, err := os.Stat(symTarget); !os.IsNotExist(err) {
		t.Fatalf("symlink target must remain untouched")
	}

	// 5. Stdout write failure removes marker so the session can retry cleanly.
	failSum := sha256.Sum256([]byte("sess-fail-write"))
	failMarker := filepath.Join(cacheDir, hex.EncodeToString(failSum[:])+".seen")
	RunPromptHints(ctx, PromptHintsOptions{
		Vault:       fix.vaultDir,
		MemoryDB:    fix.memoryDB,
		CWD:         fix.personalDir,
		CacheDir:    cacheDir,
		DisableHTTP: true,
		Clock:       func() int64 { return fix.now },
	}, strings.NewReader(`{"prompt":"排查出口 TLS 握手失败","session_id":"sess-fail-write"}`), failingWriter{})
	if _, err := os.Lstat(failMarker); !os.IsNotExist(err) {
		t.Fatalf("expected marker removed after write failure")
	}
}

func TestPromptHintsFastHTTPTypeaheadAndFallback(t *testing.T) {
	fix := setupFixture(t)
	ctx := context.Background()

	// 1. Warm HTTP /api/typeahead succeeds WITHOUT vault.db existing on disk.
	var hitCount atomic.Int32
	srvOK := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/typeahead" {
			http.NotFound(w, r)
			return
		}
		hitCount.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[` +
			`{"id":"ke-http-tls","title":"出口连续 TLS 握手失败排查指南","kind":"entry"},` +
			`{"id":"art-ignored","title":"出口 TLS 报告工件","kind":"artifact"},` +
			`{"id":"ke-unrelated","title":"咖啡冲煮水温指南","kind":"entry"}` +
			`]}`))
	}))
	defer srvOK.Close()

	cacheOK := filepath.Join(t.TempDir(), "markers-ok")
	var outOK bytes.Buffer
	RunPromptHints(ctx, PromptHintsOptions{
		Vault:    fix.vaultDir, // Note: seedVaultDB NOT called — vault.db does not exist!
		MemoryDB: fix.memoryDB,
		CWD:      fix.personalDir,
		CacheDir: cacheOK,
		APIURL:   srvOK.URL,
		Clock:    func() int64 { return fix.now },
	}, strings.NewReader(`{"prompt":"排查出口 TLS 握手失败和远端测试","session_id":"sess-http-ok"}`), &outOK)

	if hitCount.Load() != 1 {
		t.Fatalf("expected exactly 1 HTTP /api/typeahead request, got %d", hitCount.Load())
	}
	gotOK := outOK.String()
	if !strings.Contains(gotOK, "ke-http-tls") {
		t.Fatalf("expected HTTP typeahead match in output, got: %q", gotOK)
	}
	if strings.Contains(gotOK, "art-ignored") || strings.Contains(gotOK, "ke-unrelated") {
		t.Fatalf("artifact or non-overlapping entry should be filtered out, got: %q", gotOK)
	}
	if !strings.Contains(gotOK, "mem-personal-1") || strings.Contains(gotOK, "mem-work-1") {
		t.Fatalf("expected boundary-isolated memory alongside HTTP vault hints, got: %q", gotOK)
	}

	// Repeat in same session must exit BEFORE making another HTTP request.
	var outDup bytes.Buffer
	RunPromptHints(ctx, PromptHintsOptions{
		Vault:    fix.vaultDir,
		MemoryDB: fix.memoryDB,
		CWD:      fix.personalDir,
		CacheDir: cacheOK,
		APIURL:   srvOK.URL,
		Clock:    func() int64 { return fix.now },
	}, strings.NewReader(`{"prompt":"排查出口 TLS 握手失败","session_id":"sess-http-ok"}`), &outDup)
	if outDup.Len() != 0 || hitCount.Load() != 1 {
		t.Fatalf("repeat session turn should suppress before HTTP call (hits=%d, out=%q)", hitCount.Load(), outDup.String())
	}

	// 2. HTTP 503 seamlessly falls back to direct OpenRO over vault.db + memory.db.
	seedVaultDB(t, fix.vaultDir)
	srvErr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer srvErr.Close()

	cacheFallback := filepath.Join(t.TempDir(), "markers-fb")
	var outFB bytes.Buffer
	RunPromptHints(ctx, PromptHintsOptions{
		Vault:    fix.vaultDir,
		MemoryDB: fix.memoryDB,
		CWD:      fix.personalDir,
		CacheDir: cacheFallback,
		APIURL:   srvErr.URL,
		Clock:    func() int64 { return fix.now },
	}, strings.NewReader(`{"prompt":"排查出口 TLS 握手失败和远端测试","session_id":"sess-http-503"}`), &outFB)

	gotFB := outFB.String()
	if !strings.Contains(gotFB, "ke-20261101-egress-tls-outage") || !strings.Contains(gotFB, "mem-personal-1") {
		t.Fatalf("expected seamless fallback to vault.db + memory.db on HTTP 503, got: %q", gotFB)
	}

	// 3. Slow HTTP server exceeding timeout falls back cleanly within tight latency budget.
	srvSlow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(500 * time.Millisecond):
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srvSlow.Close()

	var outSlow bytes.Buffer
	RunPromptHints(ctx, PromptHintsOptions{
		Vault:       fix.vaultDir,
		MemoryDB:    fix.memoryDB,
		CWD:         fix.personalDir,
		CacheDir:    cacheFallback,
		APIURL:      srvSlow.URL,
		HTTPTimeout: 40 * time.Millisecond,
		Clock:       func() int64 { return fix.now },
	}, strings.NewReader(`{"prompt":"排查出口 TLS 握手失败","session_id":"sess-http-timeout"}`), &outSlow)
	if !strings.Contains(outSlow.String(), "ke-20261101-egress-tls-outage") {
		t.Fatalf("expected fallback after HTTP timeout, got: %q", outSlow.String())
	}
}
