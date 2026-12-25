package memory

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	storemem "github.com/Zzhihon/knowledge-graph/go/internal/store/memory"
)

func TestParseProposalBatchStrictRejectsMalformed(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"invalid_json", "{not valid json"},
		{"missing_batch_id", `{"proposals": []}`},
		{"blank_batch_id", `{"batch_id": "   ", "proposals": []}`},
		{"missing_proposals", `{"batch_id": "b1"}`},
		{"null_proposals", `{"batch_id": "b1", "proposals": null}`},
		{"non_array_proposals", `{"batch_id": "b1", "proposals": "not-a-list"}`},
		{"blank_content", `{"batch_id": "b1", "proposals": [{"content": "   ", "kind": "fact"}]}`},
		{"too_long_content", `{"batch_id": "b1", "proposals": [{"content": "` + strings.Repeat("x", 601) + `", "kind": "fact"}]}`},
		{"invalid_kind", `{"batch_id": "b1", "proposals": [{"content": "valid", "kind": "habit"}]}`},
		{"invalid_role", `{"batch_id": "b1", "proposals": [{"content": "valid", "kind": "rule", "origins": [{"source": "claude", "session_id": "s1", "role": "bot"}]}]}`},
		{"extra_field", `{"batch_id": "b1", "proposals": [{"content": "valid", "kind": "fact", "unexpected": 1}]}`},
		{"blank_origin_source", `{"batch_id": "b1", "proposals": [{"content": "valid", "kind": "fact", "origins": [{"source": "   ", "session_id": "s1"}]}]}`},
		{"missing_origin_session_id", `{"batch_id": "b1", "proposals": [{"content": "valid", "kind": "fact", "origins": [{"source": "claude"}]}]}`},
		{"trailing_garbage", `{"batch_id": "b1", "proposals": []} {"extra": true}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseProposalBatchStrict([]byte(tc.raw)); !errors.Is(err, ErrSchemaValidation) {
				t.Fatalf("case %s: expected ErrSchemaValidation, got %v", tc.name, err)
			}
		})
	}
}

func TestProposalsNonUserOriginTrustBoundarySensitiveAndDedup(t *testing.T) {
	ctx := context.Background()
	env := setupTestEnv(t)
	svc := NewService(env.vault)

	synthToken := "sk-" + "proj" + "A1b2C3d4E5f6G7h8I9j0K1L2"
	privIP := strings.Join([]string{"10", "23", "45", "67"}, ".")

	mixedFile := filepath.Join(t.TempDir(), "mixed.json")
	writeProposalJSON(t, mixedFile, "batch-mixed", []map[string]any{
		// Non-user / headless / empty origins rejected for preference & rule:
		{"content": "回答分点", "kind": "preference", "cwd": env.personalRepo, "origins": []map[string]any{{"source": "claude", "session_id": "s1", "role": "assistant"}}},
		{"content": "工具规则", "kind": "rule", "cwd": env.personalRepo, "origins": []map[string]any{{"source": "claude", "session_id": "s2", "role": "tool"}}},
		{"content": "无头偏好", "kind": "preference", "cwd": env.personalRepo, "origins": []map[string]any{{"source": "claude", "session_id": "s3", "role": "user", "headless": true}}},
		{"content": "空来源规则", "kind": "rule", "cwd": env.personalRepo, "origins": []map[string]any{}},
		{"content": "空会话偏好", "kind": "preference", "cwd": env.personalRepo, "origins": []map[string]any{{"source": "claude", "session_id": "", "role": "user"}}},

		// Fact with tool origin -> ACCEPTED:
		{"content": "alpha-app 使用 Go 1.26", "kind": "fact", "cwd": env.personalRepo, "origins": []map[string]any{{"source": "claude", "session_id": "s-tool", "role": "tool", "headless": true}}},
		// Valid personal rule via cwd -> ACCEPTED:
		{"content": "个人项目优先使用 sqlite WAL 模式", "kind": "rule", "cwd": env.personalRepo, "origins": []map[string]any{{"source": "claude", "session_id": "sess-p1", "locator": "0-100", "role": "user"}}},
		// Valid work rule via unambiguous project slug -> ACCEPTED:
		{"content": "beta-service 发布前核对配置", "kind": "rule", "project": "beta-service", "origins": []map[string]any{{"source": "claude", "session_id": "sess-w1", "role": "user"}}},

		// Boundary denied (cross-boundary, denied dir, unknown dir, ambiguous shared-slug):
		{"content": "跨边界尝试", "kind": "rule", "cwd": env.personalRepo, "scope": "boundary:work", "origins": []map[string]any{{"source": "claude", "session_id": "x1", "role": "user"}}},
		{"content": "禁止目录", "kind": "fact", "cwd": env.deniedDir, "origins": []map[string]any{{"source": "claude", "session_id": "x2", "role": "user"}}},
		{"content": "未知目录", "kind": "fact", "cwd": env.unknownDir, "origins": []map[string]any{{"source": "claude", "session_id": "x3", "role": "user"}}},
		{"content": "歧义项目名", "kind": "fact", "project": "shared-slug", "origins": []map[string]any{{"source": "claude", "session_id": "x4", "role": "user"}}},

		// Sensitive content rejected:
		{"content": "测试凭据 " + synthToken, "kind": "fact", "cwd": env.personalRepo, "origins": []map[string]any{{"source": "claude", "session_id": "s-sec1", "role": "user"}}},
		{"content": "跳板机地址 " + privIP, "kind": "fact", "cwd": env.workRepo, "origins": []map[string]any{{"source": "claude", "session_id": "s-sec2", "role": "user"}}},
	})

	// Dry-run does NOT create memory.db!
	dry, err := IngestProposals(ctx, svc, mixedFile, IngestOptions{DryRun: true})
	if err != nil {
		t.Fatalf("dry-run IngestProposals: %v", err)
	}
	if dry.Total != 14 || dry.SkippedNonUser != 5 || dry.Created != 3 || dry.SkippedBoundary != 4 || dry.SkippedSensitive != 2 {
		t.Fatalf("unexpected dry-run report: %+v", dry)
	}
	if _, err := os.Stat(svc.DBPath()); err == nil {
		t.Fatal("dry-run IngestProposals must not create memory.db")
	}

	// Real ingest.
	rep, err := IngestProposals(ctx, svc, mixedFile, IngestOptions{DryRun: false})
	if err != nil {
		t.Fatalf("apply IngestProposals: %v", err)
	}
	if rep.Created != 3 || rep.SkippedNonUser != 5 || rep.SkippedBoundary != 4 || rep.SkippedSensitive != 2 {
		t.Fatalf("unexpected apply report: %+v", rep)
	}

	// Independent source counting across split batches & distinct sessions:
	splitFile := filepath.Join(t.TempDir(), "split.json")
	writeProposalJSON(t, splitFile, "batch-split", []map[string]any{
		{"content": "个人项目优先使用 sqlite WAL 模式", "kind": "rule", "cwd": env.personalRepo, "origins": []map[string]any{{"source": "claude", "session_id": "sess-p1", "locator": "100-200", "role": "user"}}},
	})
	repSplit, err := IngestProposals(ctx, svc, splitFile, IngestOptions{})
	if err != nil || repSplit.Created != 0 || repSplit.DeduplicatedOriginsAdded != 1 {
		t.Fatalf("expected origin attached on split batch, got err=%v rep=%+v", err, repSplit)
	}
	if repSplit.Decisions[0]["independent_sources"] != 1 {
		t.Fatalf("same session split should keep independent_sources=1, got %v", repSplit.Decisions[0]["independent_sources"])
	}

	secondSessFile := filepath.Join(t.TempDir(), "second-sess.json")
	writeProposalJSON(t, secondSessFile, "batch-sess2", []map[string]any{
		{"content": "个人项目优先使用 sqlite WAL 模式", "kind": "rule", "cwd": env.personalRepo, "origins": []map[string]any{{"source": "codex", "session_id": "sess-p2", "locator": "0-50", "role": "user"}}},
	})
	rep2, err := IngestProposals(ctx, svc, secondSessFile, IngestOptions{})
	if err != nil || rep2.DeduplicatedOriginsAdded != 1 || rep2.Decisions[0]["independent_sources"] != 2 {
		t.Fatalf("expected independent_sources=2 from second user session, got err=%v rep=%+v", err, rep2)
	}

	// Replay same batch -> skipped_duplicate!
	repReplay, err := IngestProposals(ctx, svc, secondSessFile, IngestOptions{})
	if err != nil || repReplay.SkippedDuplicate != 1 || repReplay.DeduplicatedOriginsAdded != 0 {
		t.Fatalf("expected skipped_duplicate on replay, got err=%v rep=%+v", err, repReplay)
	}
}

func TestWorkerInboxEnqueueDeadLetterLeaseFencingAndDigests(t *testing.T) {
	ctx := context.Background()
	env := setupTestEnv(t)
	now := int64(5000)
	clock := func() int64 { return now }

	// Empty queue -> autoloop reports 没事可做!
	idle, err := RunWorkerOnce(ctx, env.vault, WorkerOptions{Clock: clock})
	if err != nil {
		t.Fatalf("idle RunWorkerOnce: %v", err)
	}
	if idle.Processed != 0 || !strings.HasPrefix(FormatWorkerAutoloop(idle, 0), "没事可做：") {
		t.Fatalf("unexpected idle worker: %+v (%q)", idle, FormatWorkerAutoloop(idle, 0))
	}

	// Seed a stale active L0 memory for flag_stale.
	svc := NewService(env.vault, WithClock(func() int64 { return 1000 }))
	ra := int64(2000)
	staleMem, err := svc.Add(ctx, "定期核对发布脚本路径", AddOptions{
		Kind:           "fact",
		CWD:            env.personalRepo,
		PromoteL0:      true,
		ReviewAfterSet: true,
		ReviewAfter:    &ra,
	})
	if err != nil {
		t.Fatalf("Add staleMem: %v", err)
	}

	// Seed valid proposals.json + invalid schema proposals.json + session digest .md in capture inbox.
	inbox := filepath.Join(env.vault, ".kg", "capture", "inbox")
	batchOK := filepath.Join(inbox, "20261225-050000")
	writeProposalJSON(t, filepath.Join(batchOK, "proposals.json"), "20261225-050000", []map[string]any{
		{
			"content": "提交前必须执行 go vet",
			"kind":    "rule",
			"cwd":     env.personalRepo,
			"origins": []map[string]any{{"source": "claude", "session_id": "sess-w99", "locator": "0-200", "role": "user"}},
		},
	})
	writeDigestMD(t, filepath.Join(batchOK, "01-claude-sess99.md"), env.personalRepo, "claude", "sess-99", "alpha-app", "0-512",
		"[用户 12-25 05:00] 需要给记忆队列加上租约栅栏与 go vet 校验")

	batchBad := filepath.Join(inbox, "20261225-050100")
	if err := os.MkdirAll(batchBad, 0o755); err != nil {
		t.Fatalf("mkdir batchBad: %v", err)
	}
	if err := os.WriteFile(filepath.Join(batchBad, "proposals.json"), []byte(`{"proposals": []}`), 0o644); err != nil {
		t.Fatalf("write bad proposals.json: %v", err)
	}

	// InspectInbox reports both batches before enqueue.
	insp, err := InspectInbox(ctx, env.vault, "", "")
	if err != nil || insp.TotalBatches != 2 || insp.ProposalFiles != 2 || insp.DigestFiles != 1 {
		t.Fatalf("unexpected InspectInbox: err=%v rep=%+v", err, insp)
	}

	// Enqueue twice -> second call is 100% idempotent.
	enq1, err := EnqueuePendingProposals(ctx, env.vault, EnqueueOptions{Now: now})
	if err != nil || enq1.Scanned != 2 || enq1.Enqueued != 2 || enq1.SkippedExisting != 0 {
		t.Fatalf("unexpected enq1: err=%v rep=%+v", err, enq1)
	}
	enq2, err := EnqueuePendingProposals(ctx, env.vault, EnqueueOptions{Now: now + 1})
	if err != nil || enq2.Scanned != 2 || enq2.Enqueued != 0 || enq2.SkippedExisting != 2 {
		t.Fatalf("unexpected enq2: err=%v rep=%+v", err, enq2)
	}

	// Also enqueue index_digests and flag_stale jobs.
	st, err := storemem.Open(ctx, svc.DBPath())
	if err != nil {
		t.Fatalf("storemem.Open: %v", err)
	}
	kIdx := "idx:1"
	kStale := "stale:1"
	if _, _, err := st.EnqueueJob(ctx, "index_digests", map[string]any{}, &kIdx, 3, now+2, now+2); err != nil {
		t.Fatalf("enqueue index_digests: %v", err)
	}
	if _, _, err := st.EnqueueJob(ctx, "flag_stale", map[string]any{}, &kStale, 3, now+3, now+3); err != nil {
		t.Fatalf("enqueue flag_stale: %v", err)
	}
	_ = st.Close()

	// Run worker once at t=5010!
	now = 5010
	run1, err := RunWorkerOnce(ctx, env.vault, WorkerOptions{MaxJobs: 10, Clock: clock})
	if err != nil {
		t.Fatalf("RunWorkerOnce: %v", err)
	}
	if run1.Processed != 4 || run1.Succeeded != 3 || run1.DeadLettered != 1 || run1.Failed != 0 || run1.Fenced != 0 {
		t.Fatalf("unexpected run1: %+v", run1)
	}
	alLine := FormatWorkerAutoloop(run1, enq1.Enqueued)
	if !strings.Contains(alLine, "记忆 worker 完成：新入队 2 个，处理 4 个任务（成功 3，重试 0，死信 1，租约冲突 0）") {
		t.Fatalf("unexpected autoloop format: %q", alLine)
	}

	// Valid proposal became extracted candidate L1.
	cands, err := svc.ListMemories(ctx, ListOptions{Boundary: "personal", Statuses: []string{"candidate"}})
	if err != nil || len(cands) != 1 || cands[0].SourceKind != "extracted" || cands[0].Content != "提交前必须执行 go vet" {
		t.Fatalf("unexpected extracted candidates: err=%v items=%+v", err, cands)
	}

	// Digest indexed into session_digest FTS5 and searchable!
	sr, err := SearchSessions(ctx, "租约栅栏", SessionSearchOptions{Vault: env.vault, CWD: env.personalRepo})
	if err != nil || len(sr.Hits) != 1 || sr.Hits[0].SessionID != "sess-99" {
		t.Fatalf("expected 1 session search hit, got err=%v rep=%+v", err, sr)
	}
	// Cross-boundary search returns 0 hits.
	srWork, err := SearchSessions(ctx, "租约栅栏", SessionSearchOptions{Vault: env.vault, CWD: env.workRepo})
	if err != nil || len(srWork.Hits) != 0 {
		t.Fatalf("expected 0 work session search hits, got err=%v rep=%+v", err, srWork)
	}

	// Stale L0 memory was audited (NOT deleted!) by flag_stale.
	still, err := svc.GetMemory(ctx, staleMem.ID, env.personalRepo, "")
	if err != nil || still.Status != "active" || still.Tier != "L0" {
		t.Fatalf("staleMem should remain active L0: err=%v rec=%+v", err, still)
	}

	// Verify stale lease fencing rejects writes from an expired worker!
	st2, err := storemem.Open(ctx, svc.DBPath())
	if err != nil {
		t.Fatalf("storemem.Open 2: %v", err)
	}
	prop2 := filepath.Join(t.TempDir(), "fence.json")
	writeProposalJSON(t, prop2, "batch-fence", []map[string]any{
		{"content": "只有最新租约才能提交", "kind": "rule", "cwd": env.personalRepo, "origins": []map[string]any{{"source": "claude", "session_id": "sf1", "role": "user"}}},
	})
	jid, _, err := st2.EnqueueJob(ctx, "ingest_proposals", map[string]any{"path": prop2}, nil, 3, 6000, 6000)
	if err != nil {
		t.Fatalf("enqueue fence job: %v", err)
	}
	leaseA, err := st2.LeaseNextJob(ctx, "worker-a", 60, 6000)
	if err != nil || leaseA == nil || leaseA.LeaseGeneration != 1 {
		t.Fatalf("leaseA failed: err=%v lease=%+v", err, leaseA)
	}
	leaseB, err := st2.LeaseNextJob(ctx, "worker-b", 60, 6061)
	if err != nil || leaseB == nil || leaseB.LeaseGeneration != 2 {
		t.Fatalf("leaseB takeover failed: err=%v lease=%+v", err, leaseB)
	}
	_ = st2.Close()

	// Stale worker-a (gen 1) is fenced on ingest_proposals and index_digests!
	if _, err := IngestProposals(ctx, svc, prop2, IngestOptions{Lease: &LeaseSpec{JobID: jid, Owner: "worker-a", Generation: 1}}); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("expected ErrVersionConflict for stale worker-a on ingest_proposals, got %v", err)
	}
	if _, err := IndexCaptureInbox(ctx, env.vault, SessionIndexOptions{Lease: &LeaseSpec{JobID: jid, Owner: "worker-a", Generation: 1}}); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("expected ErrVersionConflict for stale worker-a on index_digests, got %v", err)
	}

	// Active worker-b (gen 2) succeeds!
	okRep, err := IngestProposals(ctx, svc, prop2, IngestOptions{Lease: &LeaseSpec{JobID: jid, Owner: "worker-b", Generation: 2}})
	if err != nil || okRep.Created != 1 {
		t.Fatalf("active worker-b should succeed: err=%v rep=%+v", err, okRep)
	}

	// Transient error (missing file, max_attempts=2) retries with backoff then dead-letters.
	st3, _ := storemem.Open(ctx, svc.DBPath())
	_ = st3.CompleteJob(ctx, jid, "worker-b", 2, 6065)
	badMissingID, _, _ := st3.EnqueueJob(ctx, "ingest_proposals", map[string]any{"path": filepath.Join(t.TempDir(), "missing.json")}, nil, 2, 8000, 8000)
	_ = st3.Close()

	now = 8000
	tr1, err := RunWorkerOnce(ctx, env.vault, WorkerOptions{BackoffSeconds: 60, Clock: clock})
	if err != nil || tr1.Failed != 1 || tr1.DeadLettered != 0 {
		t.Fatalf("expected 1 retry on first failure, got err=%v rep=%+v", err, tr1)
	}
	now = 8050
	trWait, _ := RunWorkerOnce(ctx, env.vault, WorkerOptions{BackoffSeconds: 60, Clock: clock})
	if trWait.Processed != 0 {
		t.Fatalf("expected backoff wait at t=8050, got processed=%d", trWait.Processed)
	}
	now = 8060
	tr2, err := RunWorkerOnce(ctx, env.vault, WorkerOptions{BackoffSeconds: 60, Clock: clock})
	if err != nil || tr2.DeadLettered != 1 {
		t.Fatalf("expected dead_letter on second failure, got err=%v rep=%+v", err, tr2)
	}
	jobs, err := svc.ListJobs(ctx, ListJobsOptions{Status: "dead_letter"})
	if err != nil || len(jobs) < 2 {
		t.Fatalf("expected >=2 dead_letter jobs (schema + missing), got err=%v jobs=%+v", err, jobs)
	}
	foundMissing := false
	for _, j := range jobs {
		if j.ID == badMissingID && j.Attempts == 2 {
			foundMissing = true
		}
	}
	if !foundMissing {
		t.Fatalf("expected badMissingID #%d in dead_letter jobs", badMissingID)
	}
}
