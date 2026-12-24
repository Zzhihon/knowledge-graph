package memory

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
)

func strPtr(s string) *string { return &s }
func i64Ptr(v int64) *int64   { return &v }

func TestBoundariesResolveAndScopeValidation(t *testing.T) {
	tmp := t.TempDir()
	personalRoot := filepath.Join(tmp, "personal")
	projA := filepath.Join(personalRoot, "knowledge-graph")
	workRoot := filepath.Join(tmp, "work")
	workRepo := filepath.Join(workRoot, "corp-svc")
	denyDir := filepath.Join(personalRoot, "secret-sandbox")

	for _, d := range []string{projA, workRepo, denyDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	raw := []byte(`
boundaries:
  personal:
    exportable: true
    allow_write: true
    allow_l0: true
    roots:
      - { path: "` + personalRoot + `", container: true }
  work:
    roots:
      - { path: "` + workRoot + `", container: true }
deny:
  - "` + denyDir + `"
`)
	cfg, err := core.ParseBoundariesConfig(raw, "test")
	if err != nil {
		t.Fatalf("ParseBoundariesConfig failed: %v", err)
	}

	// Fail closed on deny & unknown directories.
	if m := ResolveCWD(denyDir, cfg); m != nil {
		t.Fatalf("denied dir must resolve to nil, got %+v", m)
	}
	if m := ResolveCWD(tmp, cfg); m != nil {
		t.Fatalf("unmatched dir must resolve to nil, got %+v", m)
	}

	// Container project resolution.
	pm := ResolveCWD(projA, cfg)
	if pm == nil || pm.Boundary != "personal" || pm.Project != "knowledge-graph" || !pm.Exportable {
		t.Fatalf("unexpected personal match: %+v", pm)
	}
	if DefaultScope(pm) != "project:knowledge-graph" {
		t.Fatalf("unexpected DefaultScope: %q", DefaultScope(pm))
	}

	wm := ResolveCWD(workRepo, cfg)
	if wm == nil || wm.Boundary != "work" || wm.Project != "corp-svc" || wm.Exportable {
		t.Fatalf("unexpected work match (work defaults exportable=false): %+v", wm)
	}

	// Scope validation enforces strict boundary isolation.
	if sc, _, err := ValidateScope("global", pm); err != nil || sc != "boundary:personal" {
		t.Fatalf("personal global scope = (%q, %v)", sc, err)
	}
	if _, _, err := ValidateScope("global", wm); !errors.Is(err, ErrBoundaryViolation) {
		t.Fatalf("work global scope must fail with ErrBoundaryViolation, got %v", err)
	}
	if _, _, err := ValidateScope("boundary:personal", wm); !errors.Is(err, ErrBoundaryViolation) {
		t.Fatalf("cross-boundary scope must fail with ErrBoundaryViolation, got %v", err)
	}
}

func TestMemoryStoreRecallL0TombstonesJobsAndDigests(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "memory.db")
	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer st.Close()

	ver, err := core.UserVersion(ctx, st.DB())
	if err != nil || ver != SchemaVersion {
		t.Fatalf("PRAGMA user_version = %d (err=%v), want %d", ver, err, SchemaVersion)
	}

	now := int64(1_780_000_000)

	// Insert personal active L0, personal candidate L1, and work active L0.
	if err := st.InsertMemory(ctx, MemoryRecord{
		ID:          "mem-p1",
		LineageID:   "lin-p1",
		Version:     1,
		Kind:        "rule",
		Content:     "重负载 Go 构建必须放到 mac-air 执行",
		Boundary:    "personal",
		Scope:       "boundary:personal",
		SourceKind:  "user_explicit",
		Status:      "active",
		Tier:        "L0",
		Pinned:      true,
		CreatedAt:   now - 100,
		ConfirmedAt: i64Ptr(now - 90),
		ReviewAfter: i64Ptr(now + 86400),
		Embedding:   []float32{1, 0, 0},
	}, []OriginRecord{
		{Source: "claude", SessionID: "sess-1", Locator: "line:1", Role: "user", CreatedAt: now - 100},
		{Source: "codex", SessionID: "sess-2", Locator: "line:5", Role: "user", CreatedAt: now - 95},
		{Source: "claude", SessionID: "sess-3", Locator: "line:9", Role: "assistant", CreatedAt: now - 90},
	}); err != nil {
		t.Fatalf("InsertMemory mem-p1 failed: %v", err)
	}

	if err := st.InsertMemory(ctx, MemoryRecord{
		ID:          "mem-p2-stale",
		LineageID:   "lin-p2",
		Version:     1,
		Kind:        "fact",
		Content:     "过期 L0 条目测试",
		Boundary:    "personal",
		Scope:       "project:knowledge-graph",
		SourceKind:  "user_explicit",
		Status:      "active",
		Tier:        "L0",
		CreatedAt:   now - 500,
		ConfirmedAt: i64Ptr(now - 400),
		ReviewAfter: i64Ptr(now - 10), // already stale -> hidden from L0, visible in recall with stale=true
	}, nil); err != nil {
		t.Fatalf("InsertMemory mem-p2-stale failed: %v", err)
	}

	if err := st.InsertMemory(ctx, MemoryRecord{
		ID:          "mem-w1",
		LineageID:   "lin-w1",
		Version:     1,
		Kind:        "fact",
		Content:     "公司内网 mac-air 秘密配置",
		Boundary:    "work",
		Scope:       "boundary:work",
		SourceKind:  "user_explicit",
		Status:      "active",
		Tier:        "L0",
		CreatedAt:   now - 50,
		ConfirmedAt: i64Ptr(now - 40),
		Embedding:   []float32{1, 0, 0},
	}, nil); err != nil {
		t.Fatalf("InsertMemory mem-w1 failed: %v", err)
	}

	// CountIndependentSources counts only distinct user sessions (sess-1, sess-2 -> 2).
	if cnt, err := st.CountIndependentSources(ctx, "lin-p1"); err != nil || cnt != 2 {
		t.Fatalf("CountIndependentSources = (%d, %v), want 2", cnt, err)
	}

	// Cross-boundary GetMemory is blocked.
	if _, err := st.GetMemory(ctx, "mem-w1", "personal"); !errors.Is(err, ErrBoundaryViolation) {
		t.Fatalf("cross-boundary GetMemory must fail with ErrBoundaryViolation, got %v", err)
	}

	// Recall strictly isolates personal boundary and combines FTS + cosine via RRF.
	hits, err := st.Recall(ctx, RecallOptions{
		Query:          "mac-air 构建",
		Boundary:       "personal",
		Project:        "knowledge-graph",
		Limit:          5,
		QueryEmbedding: []float32{1, 0, 0},
		Now:            now,
	})
	if err != nil || len(hits) != 1 || hits[0].Memory.ID != "mem-p1" {
		t.Fatalf("Recall = %+v, %v", hits, err)
	}
	if len(hits[0].MatchedBy) != 2 {
		t.Fatalf("expected both fts and semantic signals in MatchedBy, got %v", hits[0].MatchedBy)
	}

	// L0 snapshot includes fresh mem-p1 and excludes stale mem-p2-stale & work mem-w1.
	snap, err := st.BuildL0Snapshot(ctx, "personal", "knowledge-graph", 8, 8, 2400, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.GlobalItems) != 1 || len(snap.ProjectItems) != 0 || !strings.Contains(snap.RenderedText, "mac-air") {
		t.Fatalf("unexpected L0Snapshot: %+v", snap)
	}
	if len(snap.SnapshotHash) != 8 {
		t.Fatalf("expected 8-char snapshot hash, got %q", snap.SnapshotHash)
	}

	// Tombstone anti-resurrection check (by key, sha, origin, and cosine >= 0.90).
	if _, err := st.InsertTombstone(ctx, TombstoneRecord{
		LineageID:       "lin-dead",
		MemoryID:        "mem-dead",
		Boundary:        "personal",
		CanonicalKey:    strPtr("no.auto.push"),
		ContentSHA:      ComputeContentSHA("never push automatically"),
		Embedding:       []float32{0, 1, 0},
		ExcludedOrigins: []map[string]string{{"source": "claude", "session_id": "s9", "locator": "l1"}},
		Reason:          "user forgot",
		Active:          true,
		CreatedAt:       now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, why, err := st.FindBlockingTombstone(ctx, "personal", "other", strPtr("no.auto.push"), nil, nil); err != nil || why != "canonical_key" {
		t.Fatalf("expected canonical_key tombstone block, got (%q, %v)", why, err)
	}
	if _, why, err := st.FindBlockingTombstone(ctx, "personal", "other", nil, nil, []float32{0.05, 0.998, 0}); err != nil || why != "embedding" {
		t.Fatalf("expected embedding cosine >= 0.90 tombstone block, got (%q, %v)", why, err)
	}

	// Background job queue: idempotency, lease fencing, retry backoff, dead-letter.
	jid1, created1, err := st.EnqueueJob(ctx, "ingest_proposals", map[string]any{"batch": "b1"}, strPtr("k1"), 2, now, now)
	if err != nil || !created1 {
		t.Fatalf("EnqueueJob 1 = (%d, %v, %v)", jid1, created1, err)
	}
	jid2, created2, err := st.EnqueueJob(ctx, "ingest_proposals", map[string]any{"batch": "b1"}, strPtr("k1"), 2, now, now)
	if err != nil || created2 || jid2 != jid1 {
		t.Fatalf("EnqueueJob idempotent = (%d, %v, %v)", jid2, created2, err)
	}
	leased, err := st.LeaseNextJob(ctx, "worker-1", 60, now)
	if err != nil || leased == nil || leased.LeaseGeneration != 1 || leased.Attempts != 1 {
		t.Fatalf("LeaseNextJob = %+v, %v", leased, err)
	}
	// Wrong generation must fail with ErrVersionConflict.
	if err := st.CompleteJob(ctx, leased.ID, "worker-1", 99, now); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("stale generation CompleteJob must fail with ErrVersionConflict, got %v", err)
	}
	nextStatus, err := st.FailJob(ctx, leased.ID, "worker-1", leased.LeaseGeneration, "transient", 10, now)
	if err != nil || nextStatus != "queued" {
		t.Fatalf("FailJob 1 = (%q, %v)", nextStatus, err)
	}
	leased2, err := st.LeaseNextJob(ctx, "worker-2", 60, now+15)
	if err != nil || leased2 == nil || leased2.Attempts != 2 || leased2.LeaseGeneration != 2 {
		t.Fatalf("LeaseNextJob 2 = %+v, %v", leased2, err)
	}
	finalStatus, err := st.FailJob(ctx, leased2.ID, "worker-2", leased2.LeaseGeneration, "fatal", 10, now+20)
	if err != nil || finalStatus != "dead_letter" {
		t.Fatalf("FailJob 2 = (%q, %v), want dead_letter", finalStatus, err)
	}

	// Session digests + FTS5 strict boundary search.
	if err := st.UpsertSessionDigest(ctx, SessionDigest{
		ID:        "dig-1",
		Source:    "claude",
		SessionID: "sess-1",
		Boundary:  "personal",
		Project:   "knowledge-graph",
		ByteRange: "0-500",
		Content:   "排查 SQLite WAL 模式锁表问题",
		CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	digHits, err := st.SearchSessionDigests(ctx, "SQLite WAL", "personal", "knowledge-graph", "", 5)
	if err != nil || len(digHits) != 1 || digHits[0].Digest.ID != "dig-1" {
		t.Fatalf("SearchSessionDigests personal = %+v, %v", digHits, err)
	}
	workDigHits, err := st.SearchSessionDigests(ctx, "SQLite WAL", "work", "", "", 5)
	if err != nil || len(workDigHits) != 0 {
		t.Fatalf("SearchSessionDigests work must not see personal digest: %+v", workDigHits)
	}

	// OpenReadOnly rejects writes.
	ro, err := OpenReadOnly(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly failed: %v", err)
	}
	defer ro.Close()
	if _, err := ro.AppendEvent(ctx, AuditEvent{Actor: "test", Action: "nope"}); err == nil {
		t.Fatal("read-only memory store must reject writes")
	}
}

func TestParseProposalBatchStrictSchema(t *testing.T) {
	valid := []byte(`{
		"batch_id": "20261224-023000",
		"proposals": [
			{
				"content": "优先使用纯 Go 的 modernc.org/sqlite",
				"kind": "preference",
				"origins": [{"source": "claude", "session_id": "s1", "role": "user"}]
			}
		]
	}`)
	batch, err := ParseProposalBatch(valid)
	if err != nil || batch.BatchID != "20261224-023000" || len(batch.Proposals) != 1 {
		t.Fatalf("ParseProposalBatch valid failed: %+v, %v", batch, err)
	}

	// Legacy drifted key `"batch"` instead of `"batch_id"` must be rejected.
	legacyDrift := []byte(`{"batch": "20261224-023000", "proposals": []}`)
	if _, err := ParseProposalBatch(legacyDrift); err == nil {
		t.Fatal("expected ParseProposalBatch to reject unknown field 'batch'")
	}
}
