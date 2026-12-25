package memory

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestImportersClaudeAndCodexDryRunThenApply(t *testing.T) {
	ctx := context.Background()
	env := setupTestEnv(t)
	svc := NewService(env.vault)
	cfg, err := svc.BoundariesConfig()
	if err != nil {
		t.Fatalf("BoundariesConfig: %v", err)
	}

	// Prepare Claude project dir matching hyphenated personalRepo (`alpha-app`).
	claudeDir := filepath.Join(t.TempDir(), "claude-projects")
	resolvedRepo := env.personalRepo
	if r, err := filepath.EvalSymlinks(resolvedRepo); err == nil {
		resolvedRepo = r
	}
	encodedRepo := strings.ReplaceAll(resolvedRepo, "/", "-")
	memDir := filepath.Join(claudeDir, encodedRepo, "memory")
	if err := os.MkdirAll(memDir, 0o755); err != nil {
		t.Fatalf("mkdir memDir: %v", err)
	}
	_ = os.WriteFile(filepath.Join(memDir, "MEMORY.md"), []byte("- index\n"), 0o644)
	_ = os.WriteFile(filepath.Join(memDir, "rule1.md"), []byte("---\ntype: feedback\n---\n统一使用远端构建验证\n"), 0o644)

	// Prepare Codex memories dir with valid bullet + rollout noise + cross-boundary bullet.
	codexDir := filepath.Join(t.TempDir(), "codex-memories")
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		t.Fatalf("mkdir codexDir: %v", err)
	}
	codexMD := "## 偏好\n" +
		"- 输出保持精简直接。\n" +
		"- 参见 rollout_summaries/2026-12-25.md\n" +
		"- 工作区规则 cwd=" + env.workRepo + " 不要跨界。\n"
	_ = os.WriteFile(filepath.Join(codexDir, "MEMORY.md"), []byte(codexMD), 0o644)

	cands := append(ScanClaudeMemories(claudeDir, cfg), ScanCodexMemories(codexDir, cfg)...)
	for i := range cands {
		cands[i].Index = i
	}

	// Dry-run: 2 importable (1 Claude rule + 1 Codex preference), 1 denied (work cwd), zero DB created!
	dry, err := ImportCandidates(ctx, svc, cands, true, nil)
	if err != nil {
		t.Fatalf("dry ImportCandidates: %v", err)
	}
	if dry.Counts.ToImport != 2 || dry.Counts.SkippedDenied != 1 {
		t.Fatalf("unexpected dry import counts: %+v", dry.Counts)
	}
	if _, err := os.Stat(svc.DBPath()); err == nil {
		t.Fatal("dry-run import must not create memory.db")
	}

	// Apply: creates 2 candidate L1 items with source_kind="imported".
	applied, err := ImportCandidates(ctx, svc, cands, false, nil)
	if err != nil {
		t.Fatalf("apply ImportCandidates: %v", err)
	}
	if applied.Counts.Imported != 2 {
		t.Fatalf("expected 2 imported items, got %+v", applied.Counts)
	}
	for _, rec := range applied.Imported {
		if rec.SourceKind != "imported" || rec.Status != "candidate" || rec.Tier != "L1" {
			t.Fatalf("unexpected imported record: %+v", rec)
		}
	}

	// Second apply skips both as duplicates!
	applied2, err := ImportCandidates(ctx, svc, cands, false, nil)
	if err != nil {
		t.Fatalf("second apply ImportCandidates: %v", err)
	}
	if applied2.Counts.Imported != 0 || applied2.Counts.SkippedDuplicate != 2 {
		t.Fatalf("expected 2 skipped duplicates on re-import, got %+v", applied2.Counts)
	}
}
