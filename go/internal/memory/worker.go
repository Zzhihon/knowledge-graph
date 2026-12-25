package memory

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	storemem "github.com/Zzhihon/knowledge-graph/go/internal/store/memory"
)

// EnqueueReport mirrors kg/memory/worker.py::EnqueueReport.
type EnqueueReport struct {
	Scanned         int     `json:"scanned"`
	Enqueued        int     `json:"enqueued"`
	SkippedExisting int     `json:"skipped_existing"`
	JobIDs          []int64 `json:"job_ids"`
}

// WorkerJobOutcome mirrors kg/memory/worker.py::WorkerJobOutcome.
type WorkerJobOutcome struct {
	JobID           int64          `json:"job_id"`
	JobType         string         `json:"job_type"`
	Status          string         `json:"status"`
	Attempts        int            `json:"attempts"`
	LeaseGeneration int            `json:"lease_generation"`
	Summary         map[string]any `json:"summary"`
	Error           string         `json:"error"`
}

// WorkerRunReport mirrors kg/memory/worker.py::WorkerRunReport.
type WorkerRunReport struct {
	Owner        string             `json:"owner"`
	Processed    int                `json:"processed"`
	Succeeded    int                `json:"succeeded"`
	Failed       int                `json:"failed"`
	DeadLettered int                `json:"dead_lettered"`
	Fenced       int                `json:"fenced"`
	Jobs         []WorkerJobOutcome `json:"jobs"`
	Errors       []string           `json:"errors"`
}

// EnqueueOptions configures EnqueuePendingProposals.
type EnqueueOptions struct {
	DBPath   string
	InboxDir string
	Now      int64
}

// WorkerOptions configures RunWorkerOnce.
type WorkerOptions struct {
	DBPath         string
	Owner          string
	MaxJobs        int
	LeaseSeconds   int64
	BackoffSeconds int64
	Clock          func() int64
	EmbedFn        EmbedFn
	EmbeddingModel string
}

// EnqueuePendingProposals scans `<vault>/.kg/capture/inbox/*/proposals.json` and
// idempotently enqueues `ingest_proposals` jobs into `memory_job`.
func EnqueuePendingProposals(ctx context.Context, vault string, opts EnqueueOptions) (*EnqueueReport, error) {
	paths := core.VaultPaths(vault)
	dbPath := opts.DBPath
	if strings.TrimSpace(dbPath) == "" {
		dbPath = paths.MemoryDB
	}
	inboxRoot := opts.InboxDir
	if strings.TrimSpace(inboxRoot) == "" {
		inboxRoot = paths.CaptureInbox
	}
	if abs, err := filepath.Abs(core.ExpandUser(inboxRoot)); err == nil {
		inboxRoot = abs
	}

	report := &EnqueueReport{JobIDs: []int64{}}
	entries, err := os.ReadDir(inboxRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return report, nil
		}
		return nil, err
	}

	type proposalEntry struct {
		batchID string
		path    string
	}
	var batchNames []string
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			batchNames = append(batchNames, e.Name())
		}
	}
	sort.Strings(batchNames)

	var found []proposalEntry
	for _, batchID := range batchNames {
		p := filepath.Join(inboxRoot, batchID, "proposals.json")
		if fi, statErr := os.Stat(p); statErr == nil && !fi.IsDir() {
			found = append(found, proposalEntry{batchID: batchID, path: p})
		}
	}
	if len(found) == 0 {
		return report, nil
	}

	st, err := storemem.Open(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	defer st.Close()

	for _, item := range found {
		report.Scanned++
		rawBytes, readErr := os.ReadFile(item.path)
		if readErr != nil {
			return nil, readErr
		}
		sum := sha256.Sum256(rawBytes)
		sha := hex.EncodeToString(sum[:])
		idemKey := fmt.Sprintf("proposals:%s:%s", item.batchID, sha[:12])
		absProp := item.path
		if resolved, rErr := filepath.Abs(item.path); rErr == nil {
			absProp = resolved
		}
		payload := map[string]any{
			"path":     absProp,
			"batch_id": item.batchID,
			"sha256":   sha,
		}
		jobID, created, enqErr := st.EnqueueJob(ctx, "ingest_proposals", payload, &idemKey, 3, opts.Now, opts.Now)
		if enqErr != nil {
			return nil, enqErr
		}
		if created {
			report.Enqueued++
			report.JobIDs = append(report.JobIDs, jobID)
		} else {
			report.SkippedExisting++
		}
	}
	return report, nil
}

func runFlagStaleTx(
	ctx context.Context,
	st *storemem.Store,
	lease LeaseSpec,
	payload map[string]any,
	nowTS int64,
) (map[string]any, error) {
	boundaryFilter := ""
	if raw, ok := payload["boundary"].(string); ok {
		boundaryFilter = strings.TrimSpace(raw)
	}

	var summary map[string]any
	err := core.WithImmediateTx(ctx, st.DB(), func(ctx context.Context, conn *sql.Conn) error {
		ok, err := verifyLeaseQ(ctx, conn, &lease)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: 任务 #%d 租约已失效，拒绝执行 flag_stale", ErrVersionConflict, lease.JobID)
		}

		var (
			rows *sql.Rows
			qErr error
		)
		if boundaryFilter != "" {
			rows, qErr = conn.QueryContext(ctx, `
				SELECT id, boundary
				FROM memory_item
				WHERE status = 'active'
				  AND tier = 'L0'
				  AND boundary = ?
				  AND review_after IS NOT NULL
				  AND review_after < ?
				ORDER BY boundary ASC, review_after ASC, id ASC
			`, boundaryFilter, nowTS)
		} else {
			rows, qErr = conn.QueryContext(ctx, `
				SELECT id, boundary
				FROM memory_item
				WHERE status = 'active'
				  AND tier = 'L0'
				  AND review_after IS NOT NULL
				  AND review_after < ?
				ORDER BY boundary ASC, review_after ASC, id ASC
			`, nowTS)
		}
		if qErr != nil {
			return qErr
		}
		byBoundary := make(map[string]int)
		memoryIDs := make([]string, 0)
		for rows.Next() {
			var id, bnd string
			if err := rows.Scan(&id, &bnd); err != nil {
				_ = rows.Close()
				return err
			}
			byBoundary[bnd]++
			memoryIDs = append(memoryIDs, id)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()

		summary = map[string]any{
			"stale_count": len(memoryIDs),
			"by_boundary": byBoundary,
			"memory_ids":  memoryIDs,
		}
		var bndPtr *string
		if boundaryFilter != "" {
			b := boundaryFilter
			bndPtr = &b
		}
		if err := appendEventTx(ctx, conn, nowTS, "worker", "flag_stale", nil, nil, bndPtr, summary); err != nil {
			return err
		}

		res, err := conn.ExecContext(ctx, `
			UPDATE memory_job
			SET status = 'done', lease_until = NULL, last_error = '', updated_at = ?
			WHERE id = ? AND status = 'leased' AND lease_owner = ? AND lease_generation = ?
		`, nowTS, lease.JobID, lease.Owner, lease.Generation)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return fmt.Errorf("%w: 任务 #%d 租约已失效或已被接管", ErrVersionConflict, lease.JobID)
		}
		return nil
	})
	return summary, err
}

// deadLetterJobTx immediately marks a leased job as `dead_letter` (lease-fenced)
// for permanent non-retryable errors such as invalid JSON/schema proposals.
func deadLetterJobTx(ctx context.Context, st *storemem.Store, lease LeaseSpec, errMsg string, nowTS int64) error {
	trimmed := strings.TrimSpace(errMsg)
	if len(trimmed) > 2000 {
		trimmed = trimmed[:2000]
	}
	return core.WithImmediateTx(ctx, st.DB(), func(ctx context.Context, conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `
			UPDATE memory_job
			SET status = 'dead_letter', lease_owner = NULL, lease_until = NULL,
			    available_at = ?, last_error = ?, updated_at = ?
			WHERE id = ? AND status = 'leased' AND lease_owner = ? AND lease_generation = ?
		`, nowTS, trimmed, nowTS, lease.JobID, lease.Owner, lease.Generation)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return fmt.Errorf("%w: 任务 #%d 租约已失效或已被接管", ErrVersionConflict, lease.JobID)
		}
		return nil
	})
}

func randomWorkerOwner() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("worker-%d-%s", os.Getpid(), hex.EncodeToString(b[:]))
}

func payloadBool(m map[string]any, key string, def bool) bool {
	if v, ok := m[key].(bool); ok {
		return v
	}
	return def
}

func payloadInt(m map[string]any, key string, def int) int {
	switch x := m[key].(type) {
	case float64:
		return int(x)
	case int:
		return x
	case int64:
		return int(x)
	default:
		return def
	}
}

func payloadFloat(m map[string]any, key string) (float64, bool) {
	switch x := m[key].(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	default:
		return 0, false
	}
}

func toMap(v any) map[string]any {
	raw, err := json.Marshal(v)
	if err != nil {
		return map[string]any{}
	}
	out := make(map[string]any)
	_ = json.Unmarshal(raw, &out)
	return out
}

// RunWorkerOnce processes up to opts.MaxJobs queued or expired-lease memory_job rows
// in deterministic FIFO order with lease-generation fencing.
func RunWorkerOnce(ctx context.Context, vault string, opts WorkerOptions) (*WorkerRunReport, error) {
	paths := core.VaultPaths(vault)
	dbPath := opts.DBPath
	if strings.TrimSpace(dbPath) == "" {
		dbPath = paths.MemoryDB
	}
	owner := strings.TrimSpace(opts.Owner)
	if owner == "" {
		owner = randomWorkerOwner()
	}
	maxJobs := opts.MaxJobs
	if maxJobs == 0 {
		maxJobs = 10
	}
	leaseSec := opts.LeaseSeconds
	if leaseSec <= 0 {
		leaseSec = 300
	}
	backoffSec := opts.BackoffSeconds
	if backoffSec <= 0 {
		backoffSec = 300
	}
	nowFn := opts.Clock
	if nowFn == nil {
		nowFn = func() int64 { return time.Now().Unix() }
	}

	report := &WorkerRunReport{
		Owner:  owner,
		Jobs:   []WorkerJobOutcome{},
		Errors: []string{},
	}
	if maxJobs < 0 {
		return report, nil
	}
	if dbPath != ":memory:" {
		if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
			return report, nil
		}
	}

	st, err := storemem.Open(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	defer st.Close()

	for range maxJobs {
		job, leaseErr := st.LeaseNextJob(ctx, owner, leaseSec, nowFn())
		if leaseErr != nil {
			return nil, leaseErr
		}
		if job == nil {
			break
		}

		report.Processed++
		lease := LeaseSpec{
			JobID:      job.ID,
			Owner:      owner,
			Generation: job.LeaseGeneration,
		}
		payload := job.Payload
		if payload == nil {
			payload = map[string]any{}
		}

		var (
			summary map[string]any
			jobErr  error
		)
		switch job.JobType {
		case "ingest_proposals":
			rawPath, _ := payload["path"].(string)
			rawPath = strings.TrimSpace(rawPath)
			if rawPath == "" {
				jobErr = fmt.Errorf("%w: ingest_proposals 任务缺少有效的 payload.path", ErrSchemaValidation)
			} else {
				propPath := rawPath
				if !filepath.IsAbs(propPath) {
					propPath = filepath.Join(paths.VaultRoot, propPath)
				}
				svcOpts := []ServiceOption{
					WithDBPath(dbPath),
					WithClock(nowFn),
				}
				if opts.EmbedFn != nil {
					svcOpts = append(svcOpts, WithEmbedder(opts.EmbedFn, opts.EmbeddingModel))
				}
				svc := NewService(paths.VaultRoot, svcOpts...)
				var ingestRep *ProposalIngestReport
				ingestRep, jobErr = IngestProposals(ctx, svc, propPath, IngestOptions{
					DryRun: false,
					Lease:  &lease,
				})
				if jobErr == nil {
					jobErr = st.CompleteJob(ctx, lease.JobID, lease.Owner, lease.Generation, nowFn())
					if jobErr == nil {
						summary = toMap(ingestRep)
					}
				}
			}

		case "index_digests":
			var inboxOverride string
			if rawInbox, ok := payload["inbox_dir"].(string); ok && strings.TrimSpace(rawInbox) != "" {
				cand := strings.TrimSpace(rawInbox)
				if filepath.IsAbs(cand) {
					inboxOverride = cand
				} else {
					inboxOverride = filepath.Join(paths.VaultRoot, cand)
				}
			}
			var idxRep *SessionIndexReport
			idxRep, jobErr = IndexCaptureInbox(ctx, paths.VaultRoot, SessionIndexOptions{
				DBPath:   dbPath,
				InboxDir: inboxOverride,
				DryRun:   false,
				Lease:    &lease,
				Clock:    nowFn,
			})
			if jobErr == nil {
				jobErr = st.CompleteJob(ctx, lease.JobID, lease.Owner, lease.Generation, nowFn())
				if jobErr == nil {
					summary = toMap(idxRep)
				}
			}

		case "flag_stale":
			summary, jobErr = runFlagStaleTx(ctx, st, lease, payload, nowFn())

		case "dream":
			minCluster := payloadInt(payload, "min_cluster", 3)
			if minCluster < 1 {
				minCluster = 1
			}
			dOpts := DreamOptions{
				DBPath:        dbPath,
				DryRun:        payloadBool(payload, "dry_run", false),
				Consolidate:   boolPtr(payloadBool(payload, "consolidate", true)),
				DemoteStale:   boolPtr(payloadBool(payload, "demote_stale", true)),
				ProposeSkills: boolPtr(payloadBool(payload, "propose_skills", true)),
				MinCluster:    minCluster,
				Clock:         nowFn,
				Lease:         &lease,
				Actor:         "worker",
			}
			if cos, ok := payloadFloat(payload, "cosine_threshold"); ok {
				dOpts.CosineThreshold = cos
			}
			if jac, ok := payloadFloat(payload, "jaccard_threshold"); ok {
				dOpts.JaccardThreshold = jac
			}
			var dRep *DreamReport
			dRep, jobErr = RunDream(ctx, paths.VaultRoot, dOpts)
			if jobErr == nil {
				jobErr = st.CompleteJob(ctx, lease.JobID, lease.Owner, lease.Generation, nowFn())
				if jobErr == nil {
					summary = toMap(dRep)
				}
			}

		default:
			jobErr = fmt.Errorf("不支持的任务类型：%q", job.JobType)
		}

		if jobErr == nil {
			report.Succeeded++
			if summary == nil {
				summary = map[string]any{}
			}
			report.Jobs = append(report.Jobs, WorkerJobOutcome{
				JobID:           job.ID,
				JobType:         job.JobType,
				Status:          "done",
				Attempts:        job.Attempts,
				LeaseGeneration: job.LeaseGeneration,
				Summary:         summary,
			})
			continue
		}

		if errors.Is(jobErr, ErrVersionConflict) {
			report.Fenced++
			report.Errors = append(report.Errors, fmt.Sprintf("job#%d (%s) fenced: %v", job.ID, job.JobType, jobErr))
			report.Jobs = append(report.Jobs, WorkerJobOutcome{
				JobID:           job.ID,
				JobType:         job.JobType,
				Status:          "fenced",
				Attempts:        job.Attempts,
				LeaseGeneration: job.LeaseGeneration,
				Summary:         map[string]any{},
				Error:           jobErr.Error(),
			})
			continue
		}

		errStr := jobErr.Error()
		var (
			newStatus string
			failErr   error
		)
		if errors.Is(jobErr, ErrSchemaValidation) {
			// Permanent JSON/schema error on an immutable SHA-keyed proposal file: dead-letter cleanly.
			failErr = deadLetterJobTx(ctx, st, lease, errStr, nowFn())
			newStatus = "dead_letter"
		} else {
			newStatus, failErr = st.FailJob(ctx, lease.JobID, lease.Owner, lease.Generation, errStr, backoffSec, nowFn())
		}
		if failErr != nil && errors.Is(failErr, ErrVersionConflict) {
			report.Fenced++
			report.Errors = append(report.Errors, fmt.Sprintf("job#%d (%s) fenced: %v", job.ID, job.JobType, failErr))
			report.Jobs = append(report.Jobs, WorkerJobOutcome{
				JobID:           job.ID,
				JobType:         job.JobType,
				Status:          "fenced",
				Attempts:        job.Attempts,
				LeaseGeneration: job.LeaseGeneration,
				Summary:         map[string]any{},
				Error:           failErr.Error(),
			})
			continue
		}
		if failErr != nil {
			return nil, failErr
		}
		if newStatus == "dead_letter" {
			report.DeadLettered++
		} else {
			report.Failed++
		}
		report.Errors = append(report.Errors, fmt.Sprintf("job#%d (%s) -> %s: %s", job.ID, job.JobType, newStatus, errStr))
		report.Jobs = append(report.Jobs, WorkerJobOutcome{
			JobID:           job.ID,
			JobType:         job.JobType,
			Status:          newStatus,
			Attempts:        job.Attempts,
			LeaseGeneration: job.LeaseGeneration,
			Summary:         map[string]any{},
			Error:           errStr,
		})
	}

	return report, nil
}

// FormatWorkerAutoloop produces the exact single-line Chinese agent-autoloop receipt
// matching Python `kg/memory/worker.py::format_worker_autoloop` and live hub.db state.
func FormatWorkerAutoloop(report *WorkerRunReport, enqueued int) string {
	if report == nil {
		return "没事可做：记忆队列暂无待处理任务"
	}
	if report.Processed == 0 && len(report.Errors) == 0 && enqueued == 0 {
		return "没事可做：记忆队列暂无待处理任务"
	}
	if report.Processed == 0 && len(report.Errors) == 0 && enqueued > 0 {
		return fmt.Sprintf("记忆 worker：新入队 %d 个任务，本次未执行任务", enqueued)
	}
	prefix := ""
	if enqueued > 0 {
		prefix = fmt.Sprintf("新入队 %d 个，", enqueued)
	}
	return fmt.Sprintf(
		"记忆 worker 完成：%s处理 %d 个任务（成功 %d，重试 %d，死信 %d，租约冲突 %d）",
		prefix, report.Processed, report.Succeeded, report.Failed, report.DeadLettered, report.Fenced,
	)
}

func boolPtr(v bool) *bool { return &v }
