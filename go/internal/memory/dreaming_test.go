package memory

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	storemem "github.com/Zzhihon/knowledge-graph/go/internal/store/memory"
)

func writeVaultEntry(t *testing.T, vault, folder, id, title, entryType, status string, tags []string, body string) string {
	t.Helper()
	dir := filepath.Join(vault, folder)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	tagLines := ""
	for _, tg := range tags {
		tagLines += "  - " + tg + "\n"
	}
	raw := "---\n" +
		"id: " + id + "\n" +
		"title: " + title + "\n" +
		"type: " + entryType + "\n" +
		"status: " + status + "\n" +
		"tags:\n" + tagLines +
		"domain:\n  - engineering\n" +
		"---\n\n" + body + "\n"
	target := filepath.Join(dir, id+".md")
	if err := os.WriteFile(target, []byte(raw), 0o644); err != nil {
		t.Fatalf("write entry %s: %v", target, err)
	}
	return target
}

func TestDreamAutoDemotionPreservesPinnedAndDryRun(t *testing.T) {
	ctx := context.Background()
	env := setupTestEnv(t)
	now := int64(1_750_000_000)
	clock := func() int64 { return now }
	svc := NewService(env.vault, WithClock(clock))

	past := now - 60
	future := now + 86400
	expiredL0, err := svc.Add(ctx, "Temporary release freeze applies to payments service", AddOptions{
		Kind: "fact", Boundary: "personal", PromoteL0: true, Pinned: false,
		ReviewAfterSet: true, ReviewAfter: &past,
	})
	if err != nil {
		t.Fatalf("Add expiredL0: %v", err)
	}
	pinnedL0, err := svc.Add(ctx, "Always run tests before merging", AddOptions{
		Kind: "rule", Boundary: "personal", PromoteL0: true, Pinned: true,
		ReviewAfterSet: true, ReviewAfter: &past,
	})
	if err != nil {
		t.Fatalf("Add pinnedL0: %v", err)
	}
	freshL0, err := svc.Add(ctx, "Prefer concise technical summaries", AddOptions{
		Kind: "preference", Boundary: "personal", PromoteL0: true, Pinned: false,
		ReviewAfterSet: true, ReviewAfter: &future,
	})
	if err != nil {
		t.Fatalf("Add freshL0: %v", err)
	}
	expiredL1, err := svc.Add(ctx, "Old fact already in L1", AddOptions{
		Kind: "fact", Boundary: "personal", PromoteL0: false,
		ReviewAfterSet: true, ReviewAfter: &past,
	})
	if err != nil {
		t.Fatalf("Add expiredL1: %v", err)
	}

	// Dry-run previews demotion without mutating DB or saving latest.json!
	dry, err := RunDream(ctx, env.vault, DreamOptions{
		DryRun: true, Consolidate: boolPtr(false), ProposeSkills: boolPtr(false), Clock: clock,
	})
	if err != nil {
		t.Fatalf("dry RunDream: %v", err)
	}
	if len(dry.Demotions) != 1 || dry.Demotions[0].MemoryID != expiredL0.ID || dry.Demotions[0].Applied {
		t.Fatalf("unexpected dry demotions: %+v", dry.Demotions)
	}
	if rec, _ := svc.GetMemory(ctx, expiredL0.ID, "", "personal"); rec.Tier != "L0" {
		t.Fatalf("dry-run mutated tier to %s", rec.Tier)
	}
	if LoadLatestDream(env.vault) != nil {
		t.Fatal("dry-run must not save latest.json")
	}

	// Apply demotes ONLY expiredL0 -> L1 and logs auto_demote_l0!
	applied, err := RunDream(ctx, env.vault, DreamOptions{
		DryRun: false, Consolidate: boolPtr(false), ProposeSkills: boolPtr(false), Clock: clock,
	})
	if err != nil {
		t.Fatalf("apply RunDream: %v", err)
	}
	if len(applied.Demotions) != 1 || !applied.Demotions[0].Applied {
		t.Fatalf("unexpected applied demotions: %+v", applied.Demotions)
	}
	if rec, _ := svc.GetMemory(ctx, expiredL0.ID, "", "personal"); rec.Tier != "L1" || rec.Status != "active" {
		t.Fatalf("expiredL0 should be active L1, got %+v", rec)
	}
	// Still searchable in L1 recall!
	hits, _ := svc.Recall(ctx, RecallInput{Query: "payments freeze", Boundary: "personal"})
	if len(hits) != 1 || hits[0].Memory.ID != expiredL0.ID {
		t.Fatalf("demoted L1 memory should remain searchable, got %+v", hits)
	}
	// Pinned, fresh, and L1 untouched!
	if rec, _ := svc.GetMemory(ctx, pinnedL0.ID, "", "personal"); rec.Tier != "L0" {
		t.Fatalf("pinnedL0 should stay L0")
	}
	if rec, _ := svc.GetMemory(ctx, freshL0.ID, "", "personal"); rec.Tier != "L0" {
		t.Fatalf("freshL0 should stay L0")
	}
	if rec, _ := svc.GetMemory(ctx, expiredL1.ID, "", "personal"); rec.Tier != "L1" {
		t.Fatalf("expiredL1 should stay L1")
	}

	// Second apply is idempotent (0 demotions, no-op autoloop).
	again, err := RunDream(ctx, env.vault, DreamOptions{
		DryRun: false, Consolidate: boolPtr(false), ProposeSkills: boolPtr(false), Clock: clock,
	})
	if err != nil {
		t.Fatalf("second apply RunDream: %v", err)
	}
	if len(again.Demotions) != 0 {
		t.Fatalf("expected 0 demotions on second run, got %d", len(again.Demotions))
	}
	if got := FormatDreamAutoloop(again); got != "没事可做：本次 Dreaming 未发现待降级、冲突、晋升或技能草案" {
		t.Fatalf("unexpected no-op dream autoloop: %q", got)
	}
}

func TestDreamPromotionProposalsNeverAutoPromoteL0(t *testing.T) {
	ctx := context.Background()
	env := setupTestEnv(t)
	now := int64(1_750_000_000)
	clock := func() int64 { return now }
	svc := NewService(env.vault, WithClock(clock))

	sc := "boundary:personal"
	recMulti, _, _, err := svc.AddExtracted(ctx, "Prefer explicit error messages over silent fallbacks", ExtractedOptions{
		Kind: "preference", Boundary: "personal", Scope: &sc,
		Origins: []storemem.OriginRecord{{Source: "claude", SessionID: "sess-1", Locator: "0-10", Role: "user"}},
	})
	if err != nil {
		t.Fatalf("AddExtracted 1: %v", err)
	}
	if _, _, _, err := svc.AddExtracted(ctx, "Prefer explicit error messages over silent fallbacks", ExtractedOptions{
		Kind: "preference", Boundary: "personal", Scope: &sc,
		Origins: []storemem.OriginRecord{{Source: "codex", SessionID: "sess-2", Locator: "0-20", Role: "user"}},
	}); err != nil {
		t.Fatalf("AddExtracted 2: %v", err)
	}

	recPinned, err := svc.Add(ctx, "Use strict type annotations for public APIs", AddOptions{
		Kind: "rule", Boundary: "personal", PromoteL0: false, Pinned: true,
	})
	if err != nil {
		t.Fatalf("Add recPinned: %v", err)
	}

	// Single-session unpinned -> NOT proposed.
	_, _, _, _ = svc.AddExtracted(ctx, "Single mention stays in L1", ExtractedOptions{
		Kind: "preference", Boundary: "personal", Scope: &sc,
		Origins: []storemem.OriginRecord{{Source: "claude", SessionID: "only-1", Role: "user"}},
	})
	// allow_l0=false sandbox -> NEVER proposed even with 2 sessions.
	scSB := "boundary:sandbox"
	_, _, _, _ = svc.AddExtracted(ctx, "Sandbox rule never promoted", ExtractedOptions{
		Kind: "rule", Boundary: "sandbox", Scope: &scSB,
		Origins: []storemem.OriginRecord{
			{Source: "claude", SessionID: "sb-1", Role: "user"},
			{Source: "claude", SessionID: "sb-2", Role: "user"},
		},
	})

	rep, err := RunDream(ctx, env.vault, DreamOptions{
		DryRun: false, Consolidate: boolPtr(false), ProposeSkills: boolPtr(false), Clock: clock,
	})
	if err != nil {
		t.Fatalf("RunDream: %v", err)
	}
	gotIDs := make(map[string]PromotionProposal)
	for _, p := range rep.PromotionProposals {
		gotIDs[p.MemoryID] = p
	}
	if len(gotIDs) != 2 || gotIDs[recMulti.ID].IndependentSources != 2 || !gotIDs[recPinned.ID].Pinned {
		t.Fatalf("unexpected promotion proposals: %+v", rep.PromotionProposals)
	}

	// STRICT GUARDRAIL: ZERO memories promoted to L0!
	st, _ := svc.Status(ctx, "")
	if st.ByTier["L0"] != 0 {
		t.Fatalf("Dreaming MUST NEVER auto-promote to L0, found %d L0 items", st.ByTier["L0"])
	}
}

func TestDreamConsolidationIsolationConflictsAndDuplicates(t *testing.T) {
	ctx := context.Background()
	env := setupTestEnv(t)
	now := int64(1_750_000_000)
	clock := func() int64 { return now }

	embedFn := func(_ context.Context, texts []string) ([][]float32, error) {
		out := make([][]float32, len(texts))
		for i, txt := range texts {
			switch {
			case strings.Contains(txt, "COS_BASE"):
				out[i] = []float32{1.0, 0.0, 0.0, 0.0}
			case strings.Contains(txt, "COS_CONFLICT"):
				out[i] = []float32{0.88, 0.47497, 0.0, 0.0}
			case strings.Contains(txt, "COS_DUP"):
				out[i] = []float32{0.98, 0.19899, 0.0, 0.0}
			default:
				out[i] = []float32{0.0, 0.0, 1.0, 0.0}
			}
		}
		return out, nil
	}

	svcEmb := NewService(env.vault, WithEmbedder(embedFn, "test-vec"), WithClock(clock))
	svcNoEmb := NewService(env.vault, WithClock(clock))

	// Cross-boundary identical key/content -> NEVER conflict or duplicate.
	_, _ = svcNoEmb.Add(ctx, "Always run linter before commit", AddOptions{Kind: "rule", Boundary: "personal", CanonicalKey: strPtr("ci.lint")})
	_, _ = svcNoEmb.Add(ctx, "Always run linter before commit", AddOptions{Kind: "rule", Boundary: "work", CanonicalKey: strPtr("ci.lint")})

	// Cross-project distinct scopes -> NEVER conflict.
	scA, scB := "project:alpha", "project:beta"
	_, _ = svcNoEmb.Add(ctx, "Use npm for builds", AddOptions{Kind: "preference", Boundary: "personal", Scope: &scA, CanonicalKey: strPtr("pkg.mgr")})
	_, _ = svcNoEmb.Add(ctx, "Use pnpm for builds", AddOptions{Kind: "preference", Boundary: "personal", Scope: &scB, CanonicalKey: strPtr("pkg.mgr")})

	// Same canonical_key conflict: active vs candidate + older active vs newer active.
	olderActive, _ := svcNoEmb.Add(ctx, "Use pytest for backend tests", AddOptions{Kind: "rule", Boundary: "personal", CanonicalKey: strPtr("test.runner")})
	now += 100
	conflictCand, _ := svcNoEmb.Propose(ctx, "Use unittest for backend tests", ProposeOptions{Kind: "rule", Boundary: "personal", CanonicalKey: strPtr("test.runner")})
	now += 100
	olderProjActive, _ := svcNoEmb.Add(ctx, "Format with Biome", AddOptions{Kind: "preference", Boundary: "personal", Scope: &scA, CanonicalKey: strPtr("fmt.tool")})
	now += 100
	newerProjActive, _ := svcNoEmb.Add(ctx, "Format with Prettier", AddOptions{Kind: "preference", Boundary: "personal", Scope: &scA, CanonicalKey: strPtr("fmt.tool")})

	// Cosine conflict (0.88) & cosine duplicate (0.98).
	cosBase, _ := svcEmb.Add(ctx, "COS_BASE deploy staging cluster on Friday mornings", AddOptions{Kind: "rule", Boundary: "personal", Scope: &scA})
	cosConflict, _ := svcEmb.Propose(ctx, "COS_CONFLICT deploy staging cluster on Monday evenings", ProposeOptions{Kind: "rule", Boundary: "personal", Scope: &scA})
	cosDup, _ := svcEmb.Propose(ctx, "COS_DUP deploy staging cluster every Friday morning", ProposeOptions{Kind: "rule", Boundary: "personal", Scope: &scA})

	// Jaccard conflict without embeddings.
	jacActive, _ := svcNoEmb.Add(ctx, "alpha beta gamma delta epsilon zeta eta", AddOptions{Kind: "fact", Boundary: "personal", Scope: &scB})
	jacConflict, _ := svcNoEmb.Propose(ctx, "alpha beta gamma delta epsilon zeta theta", ProposeOptions{Kind: "fact", Boundary: "personal", Scope: &scB})

	// Dry-run flags nothing.
	dry, err := RunDream(ctx, env.vault, DreamOptions{DryRun: true, DemoteStale: boolPtr(false), ProposeSkills: boolPtr(false), Clock: clock})
	if err != nil {
		t.Fatalf("dry RunDream: %v", err)
	}
	for _, c := range dry.Conflicts {
		if c.FlaggedID != nil {
			t.Fatalf("dry-run should not flag conflict: %+v", c)
		}
	}

	// Apply flags candidates & newer active, keeps older actives untouched, never deletes duplicate!
	rep, err := RunDream(ctx, env.vault, DreamOptions{DryRun: false, DemoteStale: boolPtr(false), ProposeSkills: boolPtr(false), Clock: clock})
	if err != nil {
		t.Fatalf("apply RunDream: %v", err)
	}
	foundDup := false
	for _, d := range rep.Duplicates {
		if d.KeepID == cosBase.ID && d.DuplicateID == cosDup.ID {
			foundDup = true
		}
	}
	if !foundDup {
		t.Fatalf("expected cosine duplicate proposal (%s/%s), got %+v", cosBase.ID, cosDup.ID, rep.Duplicates)
	}
	flagged := make(map[string]bool)
	for _, c := range rep.Conflicts {
		if c.FlaggedID != nil {
			flagged[*c.FlaggedID] = true
		}
	}
	for _, wantFlagged := range []string{conflictCand.ID, newerProjActive.ID, cosConflict.ID, jacConflict.ID} {
		if !flagged[wantFlagged] {
			t.Errorf("expected %s flagged as disputed, flagged=%v", wantFlagged, flagged)
		}
	}
	for _, mustStayActive := range []string{olderActive.ID, olderProjActive.ID, cosBase.ID, jacActive.ID} {
		rec, err := svcNoEmb.GetMemory(ctx, mustStayActive, "", "personal")
		if err != nil || rec.Status != "active" {
			t.Errorf("established active %s must stay active, got err=%v status=%v", mustStayActive, err, rec)
		}
	}
	if rec, _ := svcNoEmb.GetMemory(ctx, cosDup.ID, "", "personal"); rec.Status != "candidate" {
		t.Errorf("duplicate %s must never be auto-deleted, got status=%s", cosDup.ID, rec.Status)
	}
}

func TestDreamSkillProposalsScrubbingAndContainment(t *testing.T) {
	ctx := context.Background()
	env := setupTestEnv(t)
	now := int64(1_750_000_000)
	clock := func() int64 { return now }

	synthKey := "sk-" + "dream" + "A1b2C3d4E5f6G7h8I9j0"
	synthBearer := "Bearer " + "Zq9Xr4Lm8Np2Yw6Kt3"
	synthIP := strings.Join([]string{"10", "99", "88", "77"}, ".")
	synthHost := "db-internal" + "." + "corp"
	synthHome := "/" + "Users" + "/demo-person/private-notes"
	synthPEMStart := "-----BEGIN " + "RSA PRIVATE KEY-----"
	synthPEMEnd := "-----END " + "RSA PRIVATE KEY-----"
	pemBody := "SYNTHETIC_PEM_BODY_REDACTED"

	e1 := writeVaultEntry(t, env.vault, "10-Experience", "xp-20261101-sqlite-wal-locking", "SQLite WAL 并发锁治理", "experience", "validated",
		[]string{"sqlite-wal", "experience", "notes"},
		"## 做法\n- 统一开启 WAL 模式并设置 busy_timeout=5000。\n- 不要硬编码：API"+"_KEY="+synthKey+"\n- 曾连过内网节点 "+synthIP+" 与主机 "+synthHost+"。\n## 验证\n- 并发读写压测无锁冲突。\n")
	writeVaultEntry(t, env.vault, "03-Debug", "ke-20261102-sqlite-wal-ro-mode", "SQLite 只读查询意外建库排查", "debug", "published",
		[]string{"SQLite_WAL", "debug", "bug"},
		"## 根因\n- 未使用 mode=ro 触发建库。\n- 日志位于 "+synthHome+"/debug.log。\n- 头示例：Authorization: "+synthBearer+"\n"+synthPEMStart+"\n"+pemBody+"\n"+synthPEMEnd+"\n## 修复\n- 强制 PRAGMA query_only = ON。\n")
	writeVaultEntry(t, env.vault, "10-Experience", "xp-20261103-sqlite-wal-migrations", "SQLite 表重建迁移安全模式", "experience", "review",
		[]string{"sqlite-wal", "work"},
		"## 步骤\n- 在 BEGIN IMMEDIATE 事务内重建表并恢复索引。\n## 验证\n- 校验 PRAGMA user_version 正确。\n")

	// Generic tags only -> MUST NOT create a cluster.
	for i := range 3 {
		writeVaultEntry(t, env.vault, "03-Debug", "ke-gen-"+string(rune('0'+i)), "通用排障", "debug", "validated",
			[]string{"debug", "bug", "fix", "notes"}, "## 根因\n- 通用问题。\n")
	}
	// Superseded/outdated/invalid -> MUST be excluded.
	for i, badSt := range []string{"superseded", "outdated", "invalid"} {
		writeVaultEntry(t, env.vault, "10-Experience", "xp-old-"+string(rune('0'+i)), "过期经验", "experience", badSt,
			[]string{"legacy-stack"}, "## 做法\n- 已淘汰。\n")
	}

	origE1, _ := os.ReadFile(e1)

	// Dry-run: discovers 1 cluster, writes ZERO files, does not create memory.db!
	dry, err := RunDream(ctx, env.vault, DreamOptions{DryRun: true, Consolidate: boolPtr(false), DemoteStale: boolPtr(false), Clock: clock})
	if err != nil {
		t.Fatalf("dry skill RunDream: %v", err)
	}
	if _, statErr := os.Stat(core.VaultPaths(env.vault).MemoryDB); statErr == nil {
		t.Fatal("dry-run dream must not create memory.db")
	}
	if len(dry.SkillProposals) != 1 || dry.SkillProposals[0].Slug != "sqlite-wal" || dry.SkillProposals[0].Written {
		t.Fatalf("unexpected dry skill proposals: %+v", dry.SkillProposals)
	}

	// Apply: writes scrubbed SKILL.md strictly inside .kg/memory/skill-proposals/sqlite-wal/SKILL.md!
	applied, err := RunDream(ctx, env.vault, DreamOptions{DryRun: false, Consolidate: boolPtr(false), DemoteStale: boolPtr(false), Clock: clock})
	if err != nil {
		t.Fatalf("apply skill RunDream: %v", err)
	}
	if len(applied.SkillProposals) != 1 || !applied.SkillProposals[0].Written ||
		applied.SkillProposals[0].Path != ".kg/memory/skill-proposals/sqlite-wal/SKILL.md" {
		t.Fatalf("unexpected applied skill proposals: %+v", applied.SkillProposals)
	}

	rawSkillBytes, err := os.ReadFile(filepath.Join(env.vault, applied.SkillProposals[0].Path))
	if err != nil {
		t.Fatalf("read written SKILL.md: %v", err)
	}
	rawSkill := string(rawSkillBytes)
	for _, heading := range []string{"## 适用场景", "## 前置条件", "## 核心操作步骤 / 排查清单", "## 验证判据", "## 来源条目引用"} {
		if !strings.Contains(rawSkill, heading) {
			t.Errorf("missing heading %q in SKILL.md", heading)
		}
	}
	for _, forbidden := range []string{synthKey, synthBearer, synthIP, synthHost, synthHome, synthPEMStart, pemBody} {
		if strings.Contains(rawSkill, forbidden) {
			t.Errorf("sensitive string %q leaked into SKILL.md!", forbidden)
		}
	}
	if hits := core.NewScanner().Scan(rawSkill); len(hits) > 0 {
		t.Errorf("baseline Scanner found sensitive hits in SKILL.md: %+v", hits)
	}
	// Source entry untouched.
	afterE1, _ := os.ReadFile(e1)
	if string(afterE1) != string(origE1) {
		t.Fatal("source vault entry was modified!")
	}
	// ListSkillProposals reads cleanly.
	listed := ListSkillProposals(env.vault)
	if len(listed) != 1 || listed[0]["slug"] != "sqlite-wal" {
		t.Fatalf("unexpected ListSkillProposals: %+v", listed)
	}
	// Containment guard rejects escape paths.
	if _, err := AssertSafeSkillPath(env.vault, filepath.Join(env.vault, "10-Experience", "SKILL.md")); !errors.Is(err, ErrBoundaryViolation) {
		t.Fatalf("expected ErrBoundaryViolation for 10-Experience, got %v", err)
	}
	if _, err := AssertSafeSkillPath(env.vault, filepath.Join(env.vault, ".kg", "memory", "skill-proposals", "..", "escape")); !errors.Is(err, ErrBoundaryViolation) {
		t.Fatalf("expected ErrBoundaryViolation for escape path, got %v", err)
	}
}

func TestDreamWorkerJobAndLeaseFencing(t *testing.T) {
	ctx := context.Background()
	env := setupTestEnv(t)
	now := int64(1_750_000_000)
	clock := func() int64 { return now }
	svc := NewService(env.vault, WithClock(clock))

	past := now - 10
	stale1, err := svc.Add(ctx, "Expired sprint reminder in L0", AddOptions{
		Kind: "fact", Boundary: "personal", PromoteL0: true, ReviewAfterSet: true, ReviewAfter: &past,
	})
	if err != nil {
		t.Fatalf("Add stale1: %v", err)
	}

	// 1. Worker executes queued dream job cleanly.
	st, err := storemem.Open(ctx, svc.DBPath())
	if err != nil {
		t.Fatalf("storemem.Open: %v", err)
	}
	k1 := "dream:job-1"
	if _, created, err := st.EnqueueJob(ctx, "dream", map[string]any{"dry_run": false, "propose_skills": false}, &k1, 3, now, now); err != nil || !created {
		t.Fatalf("EnqueueJob dream: err=%v created=%v", err, created)
	}
	_ = st.Close()

	wRep, err := RunWorkerOnce(ctx, env.vault, WorkerOptions{Owner: "worker-dream-1", Clock: clock})
	if err != nil || wRep.Processed != 1 || wRep.Succeeded != 1 || wRep.Jobs[0].JobType != "dream" {
		t.Fatalf("unexpected worker dream report: err=%v rep=%+v", err, wRep)
	}
	if rec, _ := svc.GetMemory(ctx, stale1.ID, "", "personal"); rec.Tier != "L1" {
		t.Fatalf("stale1 should have been demoted to L1 by dream job, got %s", rec.Tier)
	}
	if LoadLatestDream(env.vault) == nil {
		t.Fatal("dream job should persist latest.json")
	}

	// 2. Stale lease fencing blocks dream mutations!
	stale2, err := svc.Add(ctx, "Second expired L0 for fencing check", AddOptions{
		Kind: "fact", Boundary: "personal", PromoteL0: true, ReviewAfterSet: true, ReviewAfter: &past,
	})
	if err != nil {
		t.Fatalf("Add stale2: %v", err)
	}
	st2, _ := storemem.Open(ctx, svc.DBPath())
	k2 := "dream:job-2"
	j2ID, _, _ := st2.EnqueueJob(ctx, "dream", map[string]any{"dry_run": false}, &k2, 3, now, now)
	oldLease, _ := st2.LeaseNextJob(ctx, "worker-old", 10, now)
	now += 20
	newLease, _ := st2.LeaseNextJob(ctx, "worker-new", 60, now)
	_ = st2.Close()
	if oldLease == nil || newLease == nil || newLease.LeaseGeneration != oldLease.LeaseGeneration+1 {
		t.Fatalf("lease takeover setup failed: old=%+v new=%+v", oldLease, newLease)
	}

	if _, err := RunDream(ctx, env.vault, DreamOptions{
		DryRun:        false,
		ProposeSkills: boolPtr(false),
		Clock:         clock,
		Lease:         &LeaseSpec{JobID: j2ID, Owner: "worker-old", Generation: oldLease.LeaseGeneration},
	}); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("expected ErrVersionConflict for fenced dream worker, got %v", err)
	}
	if rec, _ := svc.GetMemory(ctx, stale2.ID, "", "personal"); rec.Tier != "L0" {
		t.Fatalf("fenced dream worker must not demote stale2, got tier=%s", rec.Tier)
	}
}
