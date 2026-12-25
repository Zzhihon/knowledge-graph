package memory

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	storemem "github.com/Zzhihon/knowledge-graph/go/internal/store/memory"
)

type testEnv struct {
	vault        string
	personalRoot string
	personalRepo string
	workRoot     string
	workRepo     string
	nol0Root     string
	deniedDir    string
	unknownDir   string
}

func setupTestEnv(t *testing.T) testEnv {
	t.Helper()
	tmp := t.TempDir()
	env := testEnv{
		vault:        filepath.Join(tmp, "vault"),
		personalRoot: filepath.Join(tmp, "personal-projects"),
		workRoot:     filepath.Join(tmp, "work-projects"),
		nol0Root:     filepath.Join(tmp, "sandbox-projects"),
		unknownDir:   filepath.Join(tmp, "outside-dir"),
	}
	env.personalRepo = filepath.Join(env.personalRoot, "alpha-app")
	env.workRepo = filepath.Join(env.workRoot, "beta-service")
	env.deniedDir = filepath.Join(env.personalRoot, "secret-dir")

	dirs := []string{
		env.vault,
		env.personalRepo,
		filepath.Join(env.personalRoot, "shared-slug"),
		filepath.Join(env.personalRoot, "beta"),
		env.workRepo,
		filepath.Join(env.workRoot, "shared-slug"),
		env.nol0Root,
		env.deniedDir,
		env.unknownDir,
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	cfgDir := filepath.Join(env.vault, ".kg", "memory")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", cfgDir, err)
	}
	yamlText := "boundaries:\n" +
		"  personal:\n" +
		"    exportable: true\n" +
		"    allow_write: true\n" +
		"    allow_l0: true\n" +
		"    roots:\n" +
		"      - path: " + env.personalRoot + "\n" +
		"        container: true\n" +
		"  work:\n" +
		"    exportable: false\n" +
		"    allow_write: true\n" +
		"    allow_l0: true\n" +
		"    roots:\n" +
		"      - path: " + env.workRoot + "\n" +
		"        container: true\n" +
		"  sandbox:\n" +
		"    exportable: false\n" +
		"    allow_write: true\n" +
		"    allow_l0: false\n" +
		"    roots:\n" +
		"      - path: " + env.nol0Root + "\n" +
		"        container: true\n" +
		"deny:\n" +
		"  - " + env.deniedDir + "\n"
	if err := os.WriteFile(filepath.Join(cfgDir, "boundaries.yaml"), []byte(yamlText), 0o644); err != nil {
		t.Fatalf("write boundaries.yaml: %v", err)
	}
	return env
}

func strPtr(s string) *string { return &s }

func TestServiceFullLifecycleAndIsolation(t *testing.T) {
	ctx := context.Background()
	env := setupTestEnv(t)
	now := int64(1_750_000_000)
	svc := NewService(env.vault, WithClock(func() int64 { return now }))

	// Read-only status on empty vault does NOT create memory.db.
	st0, err := svc.Status(ctx, "")
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st0.DBExists || st0.TotalItems != 0 {
		t.Fatalf("expected empty nonexistent DB, got %+v", st0)
	}
	if _, err := os.Stat(svc.DBPath()); err == nil {
		t.Fatal("Status must not create memory.db")
	}

	// 1. Add active L0 rule in personal repo.
	rec, err := svc.Add(ctx, "合并 PR 前必须运行远端测试", AddOptions{
		Kind:         "rule",
		CWD:          env.personalRepo,
		CanonicalKey: strPtr("rule.pr.remote_test"),
		PromoteL0:    true,
		Pinned:       true,
		ValidFrom:    strPtr("2026-01-01"),
		ValidUntil:   strPtr("2027-01-01"),
	})
	if err != nil {
		t.Fatalf("Add failed: %v", err)
	}
	if rec.Status != "active" || rec.Tier != "L0" || rec.Boundary != "personal" || rec.Scope != "project:alpha-app" || rec.Version != 1 {
		t.Fatalf("unexpected Add record: %+v", rec)
	}

	// 2. Fail-closed on unknown and denied cwd; reject sensitive content; reject L0 on sandbox.
	if _, err := svc.Add(ctx, "不应该写入", AddOptions{Kind: "fact", CWD: env.unknownDir}); !errors.Is(err, ErrBoundaryViolation) {
		t.Fatalf("expected ErrBoundaryViolation on unknown cwd, got %v", err)
	}
	if _, err := svc.Add(ctx, "不应该写入", AddOptions{Kind: "fact", CWD: env.deniedDir}); !errors.Is(err, ErrBoundaryViolation) {
		t.Fatalf("expected ErrBoundaryViolation on denied cwd, got %v", err)
	}
	synthTok := "sk-" + "proj" + "A1b2C3d4E5f6G7h8I9j0"
	if _, err := svc.Add(ctx, "凭据 "+synthTok, AddOptions{Kind: "fact", CWD: env.personalRepo}); !errors.Is(err, ErrSensitiveContent) {
		t.Fatalf("expected ErrSensitiveContent, got %v", err)
	}
	if _, err := svc.Add(ctx, "不允许 L0", AddOptions{Kind: "rule", Boundary: "sandbox", PromoteL0: true}); !errors.Is(err, ErrBoundaryViolation) {
		t.Fatalf("expected ErrBoundaryViolation for sandbox L0, got %v", err)
	}

	// 3. Recall finds it in personalRepo (with as_of inside range), NOT outside range or in workRepo.
	hits, err := svc.Recall(ctx, RecallInput{Query: "远端测试", CWD: env.personalRepo, AsOf: "2026-06-01"})
	if err != nil || len(hits) != 1 || hits[0].Memory.ID != rec.ID {
		t.Fatalf("expected 1 recall hit, got err=%v hits=%+v", err, hits)
	}
	outRange, err := svc.Recall(ctx, RecallInput{Query: "远端测试", CWD: env.personalRepo, AsOf: "2025-01-01"})
	if err != nil || len(outRange) != 0 {
		t.Fatalf("expected 0 out-of-range hits, got err=%v len=%d", err, len(outRange))
	}
	workHits, err := svc.Recall(ctx, RecallInput{Query: "远端测试", CWD: env.workRepo})
	if err != nil || len(workHits) != 0 {
		t.Fatalf("expected 0 work hits, got err=%v len=%d", err, len(workHits))
	}

	// 4. Correct with CAS check (wrong version fails, right version succeeds).
	wrongVer := 99
	if _, err := svc.Correct(ctx, rec.ID, "更新版本", CorrectOptions{ExpectedVersion: &wrongVer}); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("expected ErrVersionConflict on CAS mismatch, got %v", err)
	}
	v1 := 1
	v2, err := svc.Correct(ctx, rec.ID, "合并 PR 前必须运行远端测试并检查退出码", CorrectOptions{ExpectedVersion: &v1})
	if err != nil {
		t.Fatalf("Correct failed: %v", err)
	}
	if v2.Version != 2 || v2.LineageID != rec.LineageID || v2.Tier != "L0" {
		t.Fatalf("unexpected v2 record: %+v", v2)
	}

	// 5. L0Snapshot contains v2, hides stale items.
	snap, err := svc.L0Snapshot(ctx, L0Options{CWD: env.personalRepo})
	if err != nil {
		t.Fatalf("L0Snapshot: %v", err)
	}
	if len(snap.ProjectItems) != 1 || snap.ProjectItems[0].ID != v2.ID || !strings.Contains(snap.RenderedText, "检查退出码") {
		t.Fatalf("unexpected L0Snapshot: %+v", snap)
	}

	// 6. Soft forget -> hidden from recall & L0 -> restore -> visible again -> expire window fails restore.
	sup, err := svc.Forget(ctx, v2.ID, ForgetOptions{Reason: "temp", Hard: false})
	if err != nil || sup.Status != "suppressed" {
		t.Fatalf("soft Forget failed: err=%v rec=%+v", err, sup)
	}
	afterSup, _ := svc.Recall(ctx, RecallInput{Query: "远端测试", CWD: env.personalRepo})
	if len(afterSup) != 0 {
		t.Fatalf("suppressed item should not appear in recall")
	}
	restored, err := svc.Restore(ctx, v2.ID, RestoreOptions{})
	if err != nil || restored.Status != "active" {
		t.Fatalf("Restore failed: err=%v rec=%+v", err, restored)
	}

	// Hard forget cannot be restored and blocks resurrection.
	hardFgt, err := svc.Forget(ctx, v2.ID, ForgetOptions{Reason: "obsolete", Hard: true})
	if err != nil || hardFgt.Status != "tombstoned" {
		t.Fatalf("hard Forget failed: err=%v rec=%+v", err, hardFgt)
	}
	if _, err := svc.Restore(ctx, v2.ID, RestoreOptions{}); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("expected ErrVersionConflict restoring tombstoned item, got %v", err)
	}
	if _, err := svc.Propose(ctx, "合并 PR 前必须运行远端测试并检查退出码", ProposeOptions{Kind: "rule", CWD: env.personalRepo}); !errors.Is(err, ErrTombstoneBlocked) {
		t.Fatalf("expected ErrTombstoneBlocked on re-propose, got %v", err)
	}

	// 7. ExportView skips non-exportable work boundary and refuses vault entry dirs.
	if _, err := svc.Add(ctx, "工作区内部记录", AddOptions{Kind: "fact", CWD: env.workRepo}); err != nil {
		t.Fatalf("Add work failed: %v", err)
	}
	if _, err := svc.Add(ctx, "个人可导出记录", AddOptions{Kind: "fact", CWD: env.personalRepo}); err != nil {
		t.Fatalf("Add personal failed: %v", err)
	}
	if _, err := svc.ExportView(ctx, filepath.Join(env.vault, "03-Debug"), false); !errors.Is(err, ErrBoundaryViolation) {
		t.Fatalf("expected ExportView refusal for 03-Debug, got %v", err)
	}
	if _, err := svc.ExportView(ctx, filepath.Join(env.vault, "03-Debug", "nested-nonexistent"), false); !errors.Is(err, ErrBoundaryViolation) {
		t.Fatalf("expected ExportView refusal for nested 03-Debug path, got %v", err)
	}
	exported, err := svc.ExportView(ctx, "", false)
	if err != nil || len(exported) != 1 || !strings.HasSuffix(exported[0], "personal.md") {
		t.Fatalf("unexpected ExportView result: err=%v files=%v", err, exported)
	}

	// 8. Audit events contain lifecycle actions.
	events, err := svc.AuditEvents(ctx, "", 50)
	if err != nil {
		t.Fatalf("AuditEvents: %v", err)
	}
	seenActions := make(map[string]bool)
	for _, ev := range events {
		seenActions[ev.Action] = true
	}
	for _, want := range []string{"add", "correct", "forget_soft", "restore", "forget_hard", "resurrection_blocked"} {
		if !seenActions[want] {
			t.Errorf("expected audit action %q in %v", want, seenActions)
		}
	}
}

func TestIdempotencyReplayAndConflict(t *testing.T) {
	ctx := context.Background()
	env := setupTestEnv(t)
	svc := NewService(env.vault)

	k := "idem-key-1"
	r1, err := svc.Propose(ctx, "使用 Conventional Commits", ProposeOptions{
		Kind:           "rule",
		CWD:            env.personalRepo,
		IdempotencyKey: &k,
	})
	if err != nil {
		t.Fatalf("first Propose: %v", err)
	}
	r2, err := svc.Propose(ctx, "使用 Conventional Commits", ProposeOptions{
		Kind:           "rule",
		CWD:            env.personalRepo,
		IdempotencyKey: &k,
	})
	if err != nil {
		t.Fatalf("replay Propose: %v", err)
	}
	if r1.ID != r2.ID {
		t.Fatalf("idempotency replay created new record: %s vs %s", r1.ID, r2.ID)
	}
	if _, err := svc.Propose(ctx, "完全不同的内容", ProposeOptions{
		Kind:           "rule",
		CWD:            env.personalRepo,
		IdempotencyKey: &k,
	}); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("expected ErrIdempotencyConflict, got %v", err)
	}
}

func TestTombstoneAllChannelsAndConcurrentForgetRace(t *testing.T) {
	ctx := context.Background()
	env := setupTestEnv(t)

	embedFn := func(_ context.Context, texts []string) ([][]float32, error) {
		out := make([][]float32, len(texts))
		for i, txt := range texts {
			if strings.Contains(txt, "部署") || strings.Contains(txt, "发布") {
				out[i] = []float32{1.0, 0.05, 0.0}
			} else {
				out[i] = []float32{0.0, 0.0, 1.0}
			}
		}
		return out, nil
	}
	svc := NewService(env.vault, WithEmbedder(embedFn, "test-embed"))

	seedFile := filepath.Join(t.TempDir(), "seed.json")
	writeProposalJSON(t, seedFile, "seed-1", []map[string]any{
		{
			"content":       "周五傍晚不要触发生产部署",
			"kind":          "rule",
			"cwd":           env.personalRepo,
			"canonical_key": "rule.deploy.friday",
			"origins": []map[string]any{
				{"source": "claude", "session_id": "sess-tomb", "locator": "0-900", "role": "user", "headless": false},
			},
		},
	})
	seedRep, err := IngestProposals(ctx, svc, seedFile, IngestOptions{})
	if err != nil || seedRep.Created != 1 {
		t.Fatalf("seed IngestProposals failed: err=%v rep=%+v", err, seedRep)
	}
	if _, err := svc.Forget(ctx, seedRep.Records[0].ID, ForgetOptions{Reason: "obsolete", Hard: true}); err != nil {
		t.Fatalf("Forget hard failed: %v", err)
	}

	// Attempt resurrection across all 4 channels: content_sha, canonical_key, origin, cosine>=0.90.
	resurrectFile := filepath.Join(t.TempDir(), "resurrect.json")
	writeProposalJSON(t, resurrectFile, "resurrect-1", []map[string]any{
		{
			"content": "周五傍晚不要触发生产部署",
			"kind":    "rule",
			"cwd":     env.personalRepo,
			"origins": []map[string]any{{"source": "claude", "session_id": "sess-new-1", "role": "user"}},
		},
		{
			"content":       "完全不同文案但复用同一个 key",
			"kind":          "rule",
			"cwd":           env.personalRepo,
			"canonical_key": "rule.deploy.friday",
			"origins":       []map[string]any{{"source": "claude", "session_id": "sess-new-2", "role": "user"}},
		},
		{
			"content": "完全不同文案且无重叠语义但来自被遗忘的源",
			"kind":    "rule",
			"cwd":     env.personalRepo,
			"origins": []map[string]any{{"source": "claude", "session_id": "sess-tomb", "locator": "0-900", "role": "user"}},
		},
		{
			"content": "周末前禁止执行线上发布流程",
			"kind":    "rule",
			"cwd":     env.personalRepo,
			"origins": []map[string]any{{"source": "claude", "session_id": "sess-new-4", "role": "user"}},
		},
	})
	resRep, err := IngestProposals(ctx, svc, resurrectFile, IngestOptions{})
	if err != nil {
		t.Fatalf("resurrect IngestProposals: %v", err)
	}
	if resRep.Created != 0 || resRep.SkippedTombstoned != 4 {
		t.Fatalf("expected all 4 blocked by tombstone, got created=%d tombstoned=%d decisions=%+v",
			resRep.Created, resRep.SkippedTombstoned, resRep.Decisions)
	}

	// Concurrent Forget vs IngestProposals race test.
	raceSvc := NewService(env.vault)
	for round := range 4 {
		roundTag := string(rune('a' + round))
		content := "并发遗忘防复活规则 round-" + roundTag
		rec, _, _, err := raceSvc.AddExtracted(ctx, content, ExtractedOptions{
			Kind:    "rule",
			CWD:     env.personalRepo,
			Origins: []storemem.OriginRecord{{Source: "claude", SessionID: "sess-race-init-" + roundTag, Locator: "0-100", Role: "user"}},
		})
		if err != nil {
			t.Fatalf("AddExtracted round %d: %v", round, err)
		}
		raceFile := filepath.Join(t.TempDir(), "race.json")
		writeProposalJSON(t, raceFile, "race-batch-"+roundTag, []map[string]any{
			{
				"content": content,
				"kind":    "rule",
				"cwd":     env.personalRepo,
				"origins": []map[string]any{{"source": "claude", "session_id": "sess-race-new-" + roundTag, "locator": "0-200", "role": "user"}},
			},
		})
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, _ = raceSvc.Forget(ctx, rec.ID, ForgetOptions{Reason: "race", Hard: true})
		}()
		go func() {
			defer wg.Done()
			<-start
			_, _ = IngestProposals(ctx, raceSvc, raceFile, IngestOptions{})
		}()
		close(start)
		wg.Wait()

		visible, _ := raceSvc.ListMemories(ctx, ListOptions{Boundary: "personal", Statuses: []string{"active", "candidate"}})
		for _, m := range visible {
			if m.Content == content {
				t.Fatalf("round %d: tombstoned memory %q resurrected as %s", round, content, m.Status)
			}
		}
		afterRep, err := IngestProposals(ctx, raceSvc, raceFile, IngestOptions{})
		if err != nil || afterRep.Created != 0 || afterRep.SkippedTombstoned != 1 {
			t.Fatalf("round %d follow-up not blocked: err=%v rep=%+v", round, err, afterRep)
		}
	}
}

func writeProposalJSON(t *testing.T, path, batchID string, proposals []map[string]any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	raw, err := json.MarshalIndent(map[string]any{
		"batch_id":  batchID,
		"proposals": proposals,
	}, "", "  ")
	if err != nil {
		t.Fatalf("marshal proposal batch: %v", err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func writeDigestMD(t *testing.T, path, cwd, source, sessionID, project, byteRange, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	text := "---\n" +
		"source: " + source + "\n" +
		"session: " + sessionID + "\n" +
		"project: " + project + "\n" +
		"cwd: " + cwd + "\n" +
		"branch: main\n" +
		"from: '11-29 10:00'\n" +
		"to: '11-29 10:05'\n" +
		"bytes: '" + byteRange + "'\n" +
		"---\n\n" + body + "\n"
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatalf("write digest %s: %v", path, err)
	}
}

func TestHybridCosineAndRRFRecall(t *testing.T) {
	ctx := context.Background()
	env := setupTestEnv(t)

	embedFn := func(_ context.Context, texts []string) ([][]float32, error) {
		out := make([][]float32, len(texts))
		for i, txt := range texts {
			if strings.Contains(txt, "数据库") || strings.Contains(txt, "postgres") {
				out[i] = []float32{1.0, 0.0, 0.0}
			} else {
				out[i] = []float32{0.0, 1.0, 0.0}
			}
		}
		return out, nil
	}
	svc := NewService(env.vault, WithEmbedder(embedFn, "stub"))
	m1, err := svc.Add(ctx, "使用 postgres 连接池并设置超时", AddOptions{Kind: "rule", CWD: env.personalRepo})
	if err != nil {
		t.Fatalf("Add m1: %v", err)
	}
	_, err = svc.Add(ctx, "前端样式统一使用 Tailwind", AddOptions{Kind: "preference", CWD: env.personalRepo})
	if err != nil {
		t.Fatalf("Add m2: %v", err)
	}

	// Query in Chinese ("数据库") has no lexical overlap with "postgres", matched purely via cosine!
	hits, err := svc.Recall(ctx, RecallInput{Query: "数据库", CWD: env.personalRepo})
	if err != nil || len(hits) != 1 || hits[0].Memory.ID != m1.ID {
		t.Fatalf("expected semantic match m1, got err=%v hits=%+v", err, hits)
	}
	if len(hits[0].MatchedBy) != 1 || hits[0].MatchedBy[0] != "semantic" {
		t.Fatalf("expected matched_by=[semantic], got %v", hits[0].MatchedBy)
	}

	// Query matching both FTS and cosine fuses via RRF.
	bothHits, err := svc.Recall(ctx, RecallInput{Query: "postgres", CWD: env.personalRepo})
	if err != nil || len(bothHits) != 1 || len(bothHits[0].MatchedBy) != 2 {
		t.Fatalf("expected hybrid fts+semantic hit, got err=%v hits=%+v", err, bothHits)
	}

	// Verify distinct document vs query embedders (no query instruction leakage on writes).
	docCalls, queryCalls := 0, 0
	sepSvc := NewService(
		env.vault,
		WithEmbedder(func(_ context.Context, texts []string) ([][]float32, error) {
			docCalls++
			out := make([][]float32, len(texts))
			for i := range texts {
				out[i] = []float32{0.0, 0.0, 1.0}
			}
			return out, nil
		}, "qwen-doc"),
		WithQueryEmbedder(func(_ context.Context, _ string) ([]float32, error) {
			queryCalls++
			return []float32{0.0, 0.0, 1.0}, nil
		}),
	)
	if _, err := sepSvc.Add(ctx, "仅用文档向量写入测试", AddOptions{Kind: "fact", CWD: env.personalRepo}); err != nil {
		t.Fatalf("sepSvc Add: %v", err)
	}
	if docCalls != 1 || queryCalls != 0 {
		t.Fatalf("Add must call doc embedder only, got doc=%d query=%d", docCalls, queryCalls)
	}
	if _, err := sepSvc.Recall(ctx, RecallInput{Query: "文档向量", CWD: env.personalRepo}); err != nil {
		t.Fatalf("sepSvc Recall: %v", err)
	}
	if docCalls != 1 || queryCalls != 1 {
		t.Fatalf("Recall must call query embedder only, got doc=%d query=%d", docCalls, queryCalls)
	}
}
