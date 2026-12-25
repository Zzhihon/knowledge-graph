package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	"github.com/Zzhihon/knowledge-graph/go/internal/memory"
	"github.com/Zzhihon/knowledge-graph/go/internal/retrieval"
	storemem "github.com/Zzhihon/knowledge-graph/go/internal/store/memory"
)

func init() {
	RegisterSubcommand("memory", newMemoryCmd)
}

type memoryCLIOpts struct {
	root *RootOptions
	db   string
}

func (m *memoryCLIOpts) buildService(withEmbed bool) (*memory.Service, string, string, error) {
	vaultRoot, err := core.DiscoverVault(m.root.Vault)
	if err != nil {
		return nil, "", "", err
	}
	var svcOpts []memory.ServiceOption
	if strings.TrimSpace(m.db) != "" {
		svcOpts = append(svcOpts, memory.WithDBPath(core.ExpandUser(m.db)))
	}
	if withEmbed {
		if url := retrieval.ModelServerURL(vaultRoot); url != "" {
			modelName := retrieval.EffectiveEmbedModel()
			mc := retrieval.NewModelClient(retrieval.ModelClientOptions{BaseURL: url})
			svcOpts = append(svcOpts,
				memory.WithEmbedder(func(callCtx context.Context, texts []string) ([][]float32, error) {
					return mc.EmbedDocuments(callCtx, modelName, texts, 0)
				}, modelName),
				memory.WithQueryEmbedder(func(callCtx context.Context, query string) ([]float32, error) {
					return mc.EmbedQuery(callCtx, modelName, query)
				}),
			)
		}
	}
	svc := memory.NewService(vaultRoot, svcOpts...)
	return svc, vaultRoot, svc.DBPath(), nil
}

func writeMemoryJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func formatMemoryRecordLine(rec storemem.MemoryRecord) string {
	pin := ""
	if rec.Pinned {
		pin = " [pinned]"
	}
	key := ""
	if rec.CanonicalKey != nil && *rec.CanonicalKey != "" {
		key = fmt.Sprintf(" (%s)", *rec.CanonicalKey)
	}
	return fmt.Sprintf(
		"%s [%s/%s/%s]%s <%s | %s> v%d%s: %s",
		rec.ID, rec.Status, rec.Tier, rec.Kind, pin,
		rec.Boundary, rec.Scope, rec.Version, key, rec.Content,
	)
}

func effectiveCWD(cwd, boundary string) string {
	if strings.TrimSpace(cwd) != "" || strings.TrimSpace(boundary) != "" {
		return strings.TrimSpace(cwd)
	}
	return "."
}

func optStrPtr(s string) *string {
	t := strings.TrimSpace(s)
	if t == "" {
		return nil
	}
	return &t
}

func newMemoryCmd(opts *RootOptions) *cobra.Command {
	m := &memoryCLIOpts{root: opts}
	cmd := &cobra.Command{
		Use:   "memory",
		Short: "Unified atomic memory management, worker queue, dreaming, and recall",
	}
	cmd.PersistentFlags().StringVar(&m.db, "db", "", "Path to memory.db (defaults to <vault>/.kg/memory/memory.db)")

	cmd.AddCommand(
		newMemoryStatusCmd(m),
		newMemoryAddCmd(m),
		newMemoryProposeCmd(m),
		newMemoryListCmd(m),
		newMemoryReviewCmd(m),
		newMemoryConfirmCmd(m),
		newMemoryRejectCmd(m),
		newMemoryCorrectCmd(m),
		newMemoryForgetCmd(m),
		newMemorySuppressCmd(m),
		newMemoryRestoreCmd(m),
		newMemoryRecallCmd(m),
		newMemoryJobsCmd(m),
		newMemoryInboxCmd(m),
		newMemoryWorkerCmd(m),
		newMemoryDreamCmd(m),
		newMemoryIngestProposalsCmd(m),
		newMemoryIndexSessionsCmd(m),
		newMemorySessionSearchCmd(m),
		newMemoryL0PreviewCmd(m),
		newMemoryExportViewCmd(m),
		newMemoryAuditCmd(m),
		newMemoryImportCmd(m),
	)
	return cmd
}

// ── status ────────────────────────────────────────────────────────────────────

func newMemoryStatusCmd(m *memoryCLIOpts) *cobra.Command {
	var boundary string
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show read-only memory counts, queue status, and session digest count",
		RunE: func(cmd *cobra.Command, _ []string) error {
			svc, _, _, err := m.buildService(false)
			if err != nil {
				return err
			}
			st, err := svc.Status(cmd.Context(), boundary)
			if err != nil {
				return err
			}
			if m.root.JSON {
				return writeMemoryJSON(cmd.OutOrStdout(), st)
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "记忆库：%s（存在=%v，schema=v%d）\n", st.DBPath, st.DBExists, st.SchemaVersion)
			if len(st.BoundariesConfigured) > 0 {
				fmt.Fprintf(out, "已配置边界：%s\n", strings.Join(st.BoundariesConfigured, ", "))
			} else {
				fmt.Fprintln(out, "已配置边界：（未配置，fail-closed）")
			}
			fmt.Fprintf(
				out,
				"记忆条目：共 %d 条（active=%d, candidate=%d, disputed=%d, suppressed=%d, superseded=%d, tombstoned=%d；L0=%d, L1=%d, 过期L0=%d）\n",
				st.TotalItems,
				st.ByStatus["active"], st.ByStatus["candidate"], st.ByStatus["disputed"],
				st.ByStatus["suppressed"], st.ByStatus["superseded"], st.ByStatus["tombstoned"],
				st.ByTier["L0"], st.ByTier["L1"], st.StaleL0,
			)
			fmt.Fprintf(
				out,
				"类型分布：fact=%d, preference=%d, rule=%d\n",
				st.ByKind["fact"], st.ByKind["preference"], st.ByKind["rule"],
			)
			if len(st.ByBoundary) > 0 {
				names := make([]string, 0, len(st.ByBoundary))
				for k := range st.ByBoundary {
					names = append(names, k)
				}
				sort.Strings(names)
				parts := make([]string, len(names))
				for i, n := range names {
					parts[i] = fmt.Sprintf("%s=%d", n, st.ByBoundary[n])
				}
				fmt.Fprintf(out, "边界分布：%s\n", strings.Join(parts, ", "))
			}
			fmt.Fprintf(
				out,
				"任务队列：待处理=%d（queued=%d, leased=%d, done=%d, dead_letter=%d）；会话摘要：%d 条\n",
				st.PendingJobs,
				st.Jobs["queued"], st.Jobs["leased"], st.Jobs["done"], st.Jobs["dead_letter"],
				st.SessionDigests,
			)
			return nil
		},
	}
	cmd.Flags().StringVar(&boundary, "boundary", "", "Filter statistics by boundary")
	return cmd
}

// ── add ───────────────────────────────────────────────────────────────────────

func newMemoryAddCmd(m *memoryCLIOpts) *cobra.Command {
	var (
		kind           string
		cwd            string
		boundary       string
		scope          string
		canonicalKey   string
		promoteL0      bool
		pinned         bool
		validFrom      string
		validUntil     string
		evidenceRef    string
		allowResurrect bool
	)
	cmd := &cobra.Command{
		Use:   "add <content>",
		Short: "Write an active human-trusted atomic memory (source_kind=user_explicit)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, _, _, err := m.buildService(true)
			if err != nil {
				return err
			}
			rec, err := svc.Add(cmd.Context(), args[0], memory.AddOptions{
				Kind:           kind,
				CWD:            effectiveCWD(cwd, boundary),
				Boundary:       boundary,
				Scope:          optStrPtr(scope),
				CanonicalKey:   optStrPtr(canonicalKey),
				PromoteL0:      promoteL0,
				Pinned:         pinned,
				EvidenceRef:    optStrPtr(evidenceRef),
				ValidFrom:      optStrPtr(validFrom),
				ValidUntil:     optStrPtr(validUntil),
				AllowResurrect: allowResurrect,
				Actor:          "cli",
			})
			if err != nil {
				return err
			}
			if m.root.JSON {
				return writeMemoryJSON(cmd.OutOrStdout(), rec)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "已添加：%s\n", formatMemoryRecordLine(*rec))
			return err
		},
	}
	cmd.Flags().StringVar(&kind, "kind", "", "Memory kind: preference | rule | fact (required)")
	_ = cmd.MarkFlagRequired("kind")
	cmd.Flags().StringVar(&cwd, "cwd", "", "Working directory for boundary & project resolution")
	cmd.Flags().StringVar(&boundary, "boundary", "", "Explicit trust boundary name")
	cmd.Flags().StringVar(&scope, "scope", "", "Scope: boundary:<name> | project:<slug> | global")
	cmd.Flags().StringVar(&canonicalKey, "key", "", "Canonical key for conflict & revision tracking")
	cmd.Flags().BoolVar(&promoteL0, "l0", false, "Place directly in L0 always-on tier")
	cmd.Flags().BoolVar(&pinned, "pinned", false, "Pin in L0 ordering and protect from auto-demotion")
	cmd.Flags().StringVar(&validFrom, "valid-from", "", "Effective start date/time (ISO format)")
	cmd.Flags().StringVar(&validUntil, "valid-until", "", "Effective end date/time (ISO format)")
	cmd.Flags().StringVar(&evidenceRef, "evidence-ref", "", "Associated vault entry ID")
	cmd.Flags().BoolVar(&allowResurrect, "allow-resurrect", false, "Explicitly override matching active tombstones")
	return cmd
}

// ── propose ───────────────────────────────────────────────────────────────────

func newMemoryProposeCmd(m *memoryCLIOpts) *cobra.Command {
	var (
		kind           string
		contentFlag    string
		cwd            string
		boundary       string
		scope          string
		canonicalKey   string
		evidence       string
		evidenceRef    string
		validFrom      string
		validUntil     string
		idempotencyKey string
	)
	cmd := &cobra.Command{
		Use:   "propose [content]",
		Short: "Submit a candidate memory proposal (status=candidate, tier=L1)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			content := strings.TrimSpace(contentFlag)
			if content == "" && len(args) > 0 {
				content = args[0]
			}
			if strings.TrimSpace(content) == "" {
				return errors.New("请提供记忆内容（位置参数或 --content）")
			}
			evRef := evidenceRef
			if strings.TrimSpace(evRef) == "" {
				evRef = evidence
			}
			svc, _, _, err := m.buildService(true)
			if err != nil {
				return err
			}
			rec, err := svc.Propose(cmd.Context(), content, memory.ProposeOptions{
				Kind:           kind,
				CWD:            effectiveCWD(cwd, boundary),
				Boundary:       boundary,
				Scope:          optStrPtr(scope),
				CanonicalKey:   optStrPtr(canonicalKey),
				EvidenceRef:    optStrPtr(evRef),
				ValidFrom:      optStrPtr(validFrom),
				ValidUntil:     optStrPtr(validUntil),
				IdempotencyKey: optStrPtr(idempotencyKey),
				Actor:          "cli",
			})
			if err != nil {
				return err
			}
			if m.root.JSON {
				return writeMemoryJSON(cmd.OutOrStdout(), rec)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "已提交候选：%s\n", formatMemoryRecordLine(*rec))
			return err
		},
	}
	cmd.Flags().StringVar(&kind, "kind", "", "Memory kind: fact | preference | rule (required)")
	_ = cmd.MarkFlagRequired("kind")
	cmd.Flags().StringVar(&contentFlag, "content", "", "Memory content text (alternative to positional arg)")
	cmd.Flags().StringVar(&cwd, "cwd", "", "Working directory for boundary & project resolution")
	cmd.Flags().StringVar(&boundary, "boundary", "", "Explicit trust boundary name")
	cmd.Flags().StringVar(&scope, "scope", "", "Scope: boundary:<name> | project:<slug> | global")
	cmd.Flags().StringVar(&canonicalKey, "key", "", "Canonical key")
	cmd.Flags().StringVar(&evidence, "evidence", "", "Associated evidence / vault entry reference")
	cmd.Flags().StringVar(&evidenceRef, "evidence-ref", "", "Associated vault entry ID")
	cmd.Flags().StringVar(&validFrom, "valid-from", "", "Effective start date/time (ISO format)")
	cmd.Flags().StringVar(&validUntil, "valid-until", "", "Effective end date/time (ISO format)")
	cmd.Flags().StringVar(&idempotencyKey, "idempotency-key", "", "Optional idempotency key")
	return cmd
}

// ── list ──────────────────────────────────────────────────────────────────────

func newMemoryListCmd(m *memoryCLIOpts) *cobra.Command {
	var (
		boundary string
		scope    string
		status   string
		tier     string
		kind     string
		limit    int
	)
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List atomic memory records",
		RunE: func(cmd *cobra.Command, _ []string) error {
			svc, _, _, err := m.buildService(false)
			if err != nil {
				return err
			}
			var statuses []string
			trimmedStatus := strings.TrimSpace(status)
			if trimmedStatus != "" && trimmedStatus != "all" {
				for _, part := range strings.Split(trimmedStatus, ",") {
					if s := strings.TrimSpace(part); s != "" && s != "all" {
						statuses = append(statuses, s)
					}
				}
			}
			items, err := svc.ListMemories(cmd.Context(), memory.ListOptions{
				Boundary: boundary,
				Scope:    scope,
				Statuses: statuses,
				Tier:     tier,
				Kind:     kind,
				Limit:    limit,
			})
			if err != nil {
				return err
			}
			if m.root.JSON {
				return writeMemoryJSON(cmd.OutOrStdout(), items)
			}
			if len(items) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "暂无匹配的记忆记录。")
				return nil
			}
			for _, item := range items {
				fmt.Fprintln(cmd.OutOrStdout(), formatMemoryRecordLine(item))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&boundary, "boundary", "", "Filter by boundary")
	cmd.Flags().StringVar(&scope, "scope", "", "Filter by scope")
	cmd.Flags().StringVar(&status, "status", "", "Filter by status (active|candidate|disputed|suppressed|superseded|tombstoned|all)")
	cmd.Flags().StringVar(&tier, "tier", "", "Filter by tier (L0|L1)")
	cmd.Flags().StringVar(&kind, "kind", "", "Filter by kind (preference|rule|fact)")
	cmd.Flags().IntVar(&limit, "limit", 100, "Maximum records to return")
	return cmd
}

// ── review ────────────────────────────────────────────────────────────────────

func newMemoryReviewCmd(m *memoryCLIOpts) *cobra.Command {
	var (
		boundary string
		limit    int
	)
	cmd := &cobra.Command{
		Use:   "review",
		Short: "List pending candidate and disputed memories awaiting human review",
		RunE: func(cmd *cobra.Command, _ []string) error {
			svc, _, _, err := m.buildService(false)
			if err != nil {
				return err
			}
			items, err := svc.ListMemories(cmd.Context(), memory.ListOptions{
				Boundary: boundary,
				Statuses: []string{"candidate", "disputed"},
				Limit:    limit,
			})
			if err != nil {
				return err
			}
			if m.root.JSON {
				return writeMemoryJSON(cmd.OutOrStdout(), items)
			}
			if len(items) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "暂无待审核的 candidate / disputed 记忆。")
				return nil
			}
			fmt.Fprintf(cmd.OutOrStdout(), "待审核记忆（共 %d 条）：\n", len(items))
			for _, item := range items {
				hint := ""
				if len(item.Origins) > 0 {
					o := item.Origins[0]
					ref := o.Locator
					if ref == "" {
						ref = o.SessionID
					}
					hint = fmt.Sprintf(" [来源: %s:%s]", o.Source, ref)
				}
				fmt.Fprintf(cmd.OutOrStdout(), "  %s%s\n", formatMemoryRecordLine(item), hint)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&boundary, "boundary", "", "Filter by boundary")
	cmd.Flags().IntVar(&limit, "limit", 200, "Maximum records to return")
	return cmd
}

// ── confirm ───────────────────────────────────────────────────────────────────

func newMemoryConfirmCmd(m *memoryCLIOpts) *cobra.Command {
	var (
		promoteL0    bool
		supersedesID string
		pinned       bool
		scope        string
		boundary     string
	)
	cmd := &cobra.Command{
		Use:   "confirm <memory_id>",
		Short: "Confirm a candidate or disputed memory into active status",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, _, _, err := m.buildService(false)
			if err != nil {
				return err
			}
			var pinnedPtr *bool
			if cmd.Flags().Changed("pinned") {
				v := pinned
				pinnedPtr = &v
			}
			rec, err := svc.Confirm(cmd.Context(), args[0], memory.ConfirmOptions{
				PromoteL0:    promoteL0,
				SupersedesID: optStrPtr(supersedesID),
				Pinned:       pinnedPtr,
				Scope:        optStrPtr(scope),
				Boundary:     boundary,
				Actor:        "cli",
			})
			if err != nil {
				return err
			}
			if m.root.JSON {
				return writeMemoryJSON(cmd.OutOrStdout(), rec)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "已确认：%s\n", formatMemoryRecordLine(*rec))
			return err
		},
	}
	cmd.Flags().BoolVar(&promoteL0, "l0", false, "Promote to L0 upon confirmation")
	cmd.Flags().StringVar(&supersedesID, "supersedes", "", "Mark an older memory ID as superseded")
	cmd.Flags().BoolVar(&pinned, "pinned", false, "Pin this memory")
	cmd.Flags().StringVar(&scope, "scope", "", "Optionally re-scope strictly within the same boundary")
	cmd.Flags().StringVar(&boundary, "boundary", "", "Require target memory to belong to this boundary")
	return cmd
}

// ── reject ────────────────────────────────────────────────────────────────────

func newMemoryRejectCmd(m *memoryCLIOpts) *cobra.Command {
	var (
		reason   string
		boundary string
	)
	cmd := &cobra.Command{
		Use:   "reject <memory_id>",
		Short: "Reject a candidate/disputed memory and record a tombstone",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, _, _, err := m.buildService(false)
			if err != nil {
				return err
			}
			rec, err := svc.Reject(cmd.Context(), args[0], memory.RejectOptions{
				Reason:   reason,
				Boundary: boundary,
				Actor:    "cli",
			})
			if err != nil {
				return err
			}
			if m.root.JSON {
				return writeMemoryJSON(cmd.OutOrStdout(), rec)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "已拒绝：%s\n", formatMemoryRecordLine(*rec))
			return err
		},
	}
	cmd.Flags().StringVar(&reason, "reason", "", "Rejection reason")
	cmd.Flags().StringVar(&boundary, "boundary", "", "Require target memory to belong to this boundary")
	return cmd
}

// ── correct ───────────────────────────────────────────────────────────────────

func newMemoryCorrectCmd(m *memoryCLIOpts) *cobra.Command {
	var (
		expectedVersion int
		validFrom       string
		validUntil      string
		boundary        string
	)
	cmd := &cobra.Command{
		Use:   "correct <memory_id> <new_content>",
		Short: "Create a new active revision superseding an active memory",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, _, _, err := m.buildService(true)
			if err != nil {
				return err
			}
			opts := memory.CorrectOptions{
				Boundary: boundary,
				Actor:    "cli",
			}
			if cmd.Flags().Changed("expected-version") {
				v := expectedVersion
				opts.ExpectedVersion = &v
			}
			if cmd.Flags().Changed("valid-from") {
				opts.ValidFromSet = true
				opts.ValidFrom = optStrPtr(validFrom)
			}
			if cmd.Flags().Changed("valid-until") {
				opts.ValidUntilSet = true
				opts.ValidUntil = optStrPtr(validUntil)
			}
			rec, err := svc.Correct(cmd.Context(), args[0], args[1], opts)
			if err != nil {
				return err
			}
			if m.root.JSON {
				return writeMemoryJSON(cmd.OutOrStdout(), rec)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "已修订为新版本：%s\n", formatMemoryRecordLine(*rec))
			return err
		},
	}
	cmd.Flags().IntVar(&expectedVersion, "expected-version", 0, "Optimistic CAS expected version")
	cmd.Flags().StringVar(&validFrom, "valid-from", "", "Update valid_from (ISO date/time)")
	cmd.Flags().StringVar(&validUntil, "valid-until", "", "Update valid_until (ISO date/time)")
	cmd.Flags().StringVar(&boundary, "boundary", "", "Require target memory to belong to this boundary")
	return cmd
}

// ── forget & suppress ─────────────────────────────────────────────────────────

func newMemoryForgetCmd(m *memoryCLIOpts) *cobra.Command {
	var (
		reason   string
		hard     bool
		boundary string
	)
	cmd := &cobra.Command{
		Use:   "forget <memory_id>",
		Short: "Forget a memory (30-day reversible suppressed by default; --hard for permanent tombstone)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, _, _, err := m.buildService(false)
			if err != nil {
				return err
			}
			rec, err := svc.Forget(cmd.Context(), args[0], memory.ForgetOptions{
				Reason:   reason,
				Hard:     hard,
				Boundary: boundary,
				Actor:    "cli",
			})
			if err != nil {
				return err
			}
			if m.root.JSON {
				return writeMemoryJSON(cmd.OutOrStdout(), rec)
			}
			mode := "可恢复隐藏（30 天内可 restore）"
			if hard {
				mode = "永久墓碑"
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "已遗忘（%s）：%s\n", mode, formatMemoryRecordLine(*rec))
			return err
		},
	}
	cmd.Flags().StringVar(&reason, "reason", "", "Reason for forgetting")
	cmd.Flags().BoolVar(&hard, "hard", false, "Permanently tombstone (non-restorable)")
	cmd.Flags().StringVar(&boundary, "boundary", "", "Require target memory to belong to this boundary")
	return cmd
}

func newMemorySuppressCmd(m *memoryCLIOpts) *cobra.Command {
	var (
		reason   string
		boundary string
	)
	cmd := &cobra.Command{
		Use:   "suppress <memory_id>",
		Short: "Reversibly suppress a memory (30-day restore window; alias for forget without --hard)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, _, _, err := m.buildService(false)
			if err != nil {
				return err
			}
			rec, err := svc.Forget(cmd.Context(), args[0], memory.ForgetOptions{
				Reason:   reason,
				Hard:     false,
				Boundary: boundary,
				Actor:    "cli",
			})
			if err != nil {
				return err
			}
			if m.root.JSON {
				return writeMemoryJSON(cmd.OutOrStdout(), rec)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "已隐藏（30 天内可 restore）：%s\n", formatMemoryRecordLine(*rec))
			return err
		},
	}
	cmd.Flags().StringVar(&reason, "reason", "", "Reason for suppression")
	cmd.Flags().StringVar(&boundary, "boundary", "", "Require target memory to belong to this boundary")
	return cmd
}

// ── restore ───────────────────────────────────────────────────────────────────

func newMemoryRestoreCmd(m *memoryCLIOpts) *cobra.Command {
	var boundary string
	cmd := &cobra.Command{
		Use:   "restore <memory_id>",
		Short: "Restore a reversibly suppressed memory within its restore window",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, _, _, err := m.buildService(false)
			if err != nil {
				return err
			}
			rec, err := svc.Restore(cmd.Context(), args[0], memory.RestoreOptions{
				Boundary: boundary,
				Actor:    "cli",
			})
			if err != nil {
				return err
			}
			if m.root.JSON {
				return writeMemoryJSON(cmd.OutOrStdout(), rec)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "已恢复：%s\n", formatMemoryRecordLine(*rec))
			return err
		},
	}
	cmd.Flags().StringVar(&boundary, "boundary", "", "Require target memory to belong to this boundary")
	return cmd
}

// ── recall ────────────────────────────────────────────────────────────────────

func newMemoryRecallCmd(m *memoryCLIOpts) *cobra.Command {
	var (
		cwd               string
		boundary          string
		project           string
		kind              string
		limit             int
		includeCandidates bool
		includeHistory    bool
		asOf              string
	)
	cmd := &cobra.Command{
		Use:   "recall <query>",
		Short: "Boundary-isolated hybrid FTS5 + cosine + RRF memory recall",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, _, _, err := m.buildService(true)
			if err != nil {
				return err
			}
			results, err := svc.Recall(cmd.Context(), memory.RecallInput{
				Query:             args[0],
				CWD:               effectiveCWD(cwd, boundary),
				Boundary:          boundary,
				Project:           project,
				Kind:              kind,
				Limit:             limit,
				IncludeCandidates: includeCandidates,
				IncludeHistory:    includeHistory,
				AsOf:              asOf,
			})
			if err != nil {
				return err
			}
			if m.root.JSON {
				return writeMemoryJSON(cmd.OutOrStdout(), results)
			}
			if len(results) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "未召回匹配的记忆。")
				return nil
			}
			for idx, hit := range results {
				staleTag := ""
				if hit.Stale {
					staleTag = " [stale]"
				}
				via := strings.Join(hit.MatchedBy, ",")
				fmt.Fprintf(cmd.OutOrStdout(), "%d. (%.4f via %s)%s %s\n", idx+1, hit.Score, via, staleTag, formatMemoryRecordLine(hit.Memory))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&cwd, "cwd", "", "Working directory for boundary & project resolution")
	cmd.Flags().StringVar(&boundary, "boundary", "", "Explicit trust boundary name")
	cmd.Flags().StringVar(&project, "project", "", "Explicit project slug")
	cmd.Flags().StringVar(&kind, "kind", "", "Filter by kind (preference|rule|fact)")
	cmd.Flags().IntVar(&limit, "limit", 8, "Maximum results to return")
	cmd.Flags().BoolVar(&includeCandidates, "include-candidates", false, "Include unconfirmed candidate memories")
	cmd.Flags().BoolVar(&includeHistory, "include-history", false, "Include superseded historical revisions")
	cmd.Flags().StringVar(&asOf, "as-of", "", "Filter by effective time point (YYYY-MM-DD or ISO datetime)")
	return cmd
}

// ── jobs ──────────────────────────────────────────────────────────────────────

func newMemoryJobsCmd(m *memoryCLIOpts) *cobra.Command {
	var (
		status  string
		jobType string
		limit   int
	)
	cmd := &cobra.Command{
		Use:   "jobs",
		Short: "Inspect memory_job background queue entries (read-only)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			svc, _, _, err := m.buildService(false)
			if err != nil {
				return err
			}
			jobs, err := svc.ListJobs(cmd.Context(), memory.ListJobsOptions{
				Status:  status,
				JobType: jobType,
				Limit:   limit,
			})
			if err != nil {
				return err
			}
			if m.root.JSON {
				return writeMemoryJSON(cmd.OutOrStdout(), jobs)
			}
			if len(jobs) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "暂无匹配的记忆队列任务。")
				return nil
			}
			for _, j := range jobs {
				errNote := ""
				if j.LastError != "" {
					errNote = " err=" + j.LastError
				}
				idem := "-"
				if j.IdempotencyKey != nil {
					idem = *j.IdempotencyKey
				}
				fmt.Fprintf(
					cmd.OutOrStdout(),
					"#%d [%s] %s attempts=%d/%d gen=%d key=%s%s\n",
					j.ID, j.Status, j.JobType, j.Attempts, j.MaxAttempts, j.LeaseGeneration, idem, errNote,
				)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&status, "status", "", "Filter by job status (queued|leased|done|dead_letter|all)")
	cmd.Flags().StringVar(&jobType, "type", "", "Filter by job type (ingest_proposals|index_digests|flag_stale|dream)")
	cmd.Flags().IntVar(&limit, "limit", 50, "Maximum jobs to return")
	return cmd
}

// ── inbox ─────────────────────────────────────────────────────────────────────

func newMemoryInboxCmd(m *memoryCLIOpts) *cobra.Command {
	var (
		enqueue  bool
		index    bool
		dryRun   bool
		inboxDir string
	)
	cmd := &cobra.Command{
		Use:   "inbox",
		Short: "Inspect capture inbox proposals & session digests (optionally --enqueue or --index)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, vaultRoot, dbPath, err := m.buildService(false)
			if err != nil {
				return err
			}
			rep, err := memory.InspectInbox(cmd.Context(), vaultRoot, dbPath, inboxDir)
			if err != nil {
				return err
			}
			if enqueue && !dryRun {
				enqRep, err := memory.EnqueuePendingProposals(cmd.Context(), vaultRoot, memory.EnqueueOptions{
					DBPath:   dbPath,
					InboxDir: inboxDir,
				})
				if err != nil {
					return err
				}
				rep.EnqueueReport = enqRep
			}
			if index {
				idxRep, err := memory.IndexCaptureInbox(cmd.Context(), vaultRoot, memory.SessionIndexOptions{
					DBPath:   dbPath,
					InboxDir: inboxDir,
					DryRun:   dryRun,
				})
				if err != nil {
					return err
				}
				rep.IndexReport = idxRep
			}
			if m.root.JSON {
				return writeMemoryJSON(cmd.OutOrStdout(), rep)
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "Inbox %s：共 %d 个批次，%d 个 proposals.json，%d 篇会话摘要\n",
				rep.InboxDir, rep.TotalBatches, rep.ProposalFiles, rep.DigestFiles)
			for _, b := range rep.Batches {
				pState := "无"
				if b.HasProposals {
					if b.JobStatus != "" {
						pState = "有(" + b.JobStatus + ")"
					} else {
						pState = "有(未入队)"
					}
				}
				fmt.Fprintf(out, "  %s: proposals=%s, digests=%d\n", b.BatchID, pState, b.DigestFiles)
			}
			if rep.EnqueueReport != nil {
				fmt.Fprintf(out, "入队：%d/%d（已存在跳过 %d）\n",
					rep.EnqueueReport.Enqueued, rep.EnqueueReport.Scanned, rep.EnqueueReport.SkippedExisting)
			}
			if rep.IndexReport != nil {
				fmt.Fprintf(out, "摘要索引：新增 %d，更新 %d，跳过 %d\n",
					rep.IndexReport.Indexed, rep.IndexReport.Updated, rep.IndexReport.SkippedUnchanged)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&enqueue, "enqueue", false, "Enqueue pending proposals.json files into memory_job")
	cmd.Flags().BoolVar(&index, "index", false, "Index capture inbox markdown digests into session_digest")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Preview without mutating memory.db")
	cmd.Flags().StringVar(&inboxDir, "inbox-dir", "", "Override capture inbox directory")
	return cmd
}

// ── worker ────────────────────────────────────────────────────────────────────

func newMemoryWorkerCmd(m *memoryCLIOpts) *cobra.Command {
	var (
		once         bool
		enqueueInbox bool
		maxJobs      int
		limitFlag    int
		autoloop     bool
	)
	cmd := &cobra.Command{
		Use:   "worker",
		Short: "Consume persistent memory_job queue with lease fencing & autoloop receipt",
		RunE: func(cmd *cobra.Command, _ []string) error {
			_ = once // Bounded single-pass execution is always enforced.
			_, vaultRoot, dbPath, err := m.buildService(false)
			if err != nil {
				return err
			}
			effectiveMax := maxJobs
			if cmd.Flags().Changed("limit") {
				effectiveMax = limitFlag
			}

			var enqReport *memory.EnqueueReport
			if enqueueInbox {
				enqReport, err = memory.EnqueuePendingProposals(cmd.Context(), vaultRoot, memory.EnqueueOptions{
					DBPath: dbPath,
				})
				if err != nil {
					return err
				}
			}

			runReport, err := memory.RunWorkerOnce(cmd.Context(), vaultRoot, memory.WorkerOptions{
				DBPath:  dbPath,
				MaxJobs: effectiveMax,
			})
			if err != nil {
				return err
			}

			if m.root.JSON {
				raw, _ := json.Marshal(runReport)
				payload := make(map[string]any)
				_ = json.Unmarshal(raw, &payload)
				if enqReport != nil {
					payload["enqueued"] = enqReport
				}
				return writeMemoryJSON(cmd.OutOrStdout(), payload)
			}
			if autoloop {
				enqCount := 0
				if enqReport != nil {
					enqCount = enqReport.Enqueued
				}
				fmt.Fprintln(cmd.OutOrStdout(), memory.FormatWorkerAutoloop(runReport, enqCount))
				return nil
			}
			enqNote := ""
			if enqReport != nil {
				enqNote = fmt.Sprintf("入队 %d/%d 个 proposals 任务；", enqReport.Enqueued, enqReport.Scanned)
			}
			_, err = fmt.Fprintf(
				cmd.OutOrStdout(),
				"%s处理 %d 个任务（成功 %d，重试 %d，死信 %d，租约冲突 %d）。\n",
				enqNote, runReport.Processed, runReport.Succeeded, runReport.Failed, runReport.DeadLettered, runReport.Fenced,
			)
			return err
		},
	}
	cmd.Flags().BoolVar(&once, "once", false, "Run one bounded FIFO pass and exit (always enforced)")
	cmd.Flags().BoolVar(&enqueueInbox, "enqueue-inbox", false, "Scan .kg/capture/inbox/*/proposals.json and enqueue idempotently first")
	cmd.Flags().IntVar(&maxJobs, "max-jobs", 10, "Maximum jobs to process in one pass")
	cmd.Flags().IntVar(&limitFlag, "limit", 10, "Alias for --max-jobs")
	cmd.Flags().BoolVar(&autoloop, "autoloop", false, "Emit agent-autoloop single-line receipt format")
	return cmd
}

// ── dream ─────────────────────────────────────────────────────────────────────

func newMemoryDreamCmd(m *memoryCLIOpts) *cobra.Command {
	var (
		applyChanges    bool
		dryRunFlag      bool
		consolidate     bool
		noConsolidate   bool
		demoteStale     bool
		noDemoteStale   bool
		proposeSkills   bool
		noProposeSkills bool
		minCluster      int
		autoloop        bool
	)
	cmd := &cobra.Command{
		Use:   "dream",
		Short: "Offline memory consolidation: stale L0 demotion, conflict detection, promotion proposals & skill drafts",
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, vaultRoot, dbPath, err := m.buildService(false)
			if err != nil {
				return err
			}
			dryRun := !applyChanges || dryRunFlag
			doConsolidate := consolidate && !noConsolidate
			doDemote := demoteStale && !noDemoteStale
			doSkills := proposeSkills && !noProposeSkills

			report, err := memory.RunDream(cmd.Context(), vaultRoot, memory.DreamOptions{
				DBPath:        dbPath,
				DryRun:        dryRun,
				Consolidate:   &doConsolidate,
				DemoteStale:   &doDemote,
				ProposeSkills: &doSkills,
				MinCluster:    minCluster,
				Actor:         "cli",
			})
			if err != nil {
				return err
			}
			if m.root.JSON {
				return writeMemoryJSON(cmd.OutOrStdout(), report)
			}
			if autoloop {
				fmt.Fprintln(cmd.OutOrStdout(), memory.FormatDreamAutoloop(report))
				return nil
			}
			out := cmd.OutOrStdout()
			modeLabel := "预演模式（dry-run，只读未写入；加 --apply 执行落盘）"
			if !dryRun {
				modeLabel = "已应用（--apply）"
			}
			fmt.Fprintf(
				out,
				"Dreaming %s：过期 L0 降级 %d，L0 晋升建议 %d，重复建议 %d，冲突 %d，技能草案 %d。\n",
				modeLabel, len(report.Demotions), len(report.PromotionProposals),
				len(report.Duplicates), len(report.Conflicts), len(report.SkillProposals),
			)
			for _, d := range report.Demotions {
				state := "待降级"
				if d.Applied {
					state = "已降级"
				}
				fmt.Fprintf(out, "  [降级/%s] %s <%s | %s>: %s\n", state, d.MemoryID, d.Boundary, d.Scope, d.Content)
			}
			for _, p := range report.PromotionProposals {
				fmt.Fprintf(
					out,
					"  [L0 晋升建议] %s <%s | %s> (独立会话=%d, pinned=%v): %s -> 请人工运行 kg memory confirm %s --l0\n",
					p.MemoryID, p.Boundary, p.Scope, p.IndependentSources, p.Pinned, p.Content, p.MemoryID,
				)
			}
			for _, dup := range report.Duplicates {
				fmt.Fprintf(out, "  [重复建议] 保留 %s / 重复 %s <%s | %s> (%s)\n",
					dup.KeepID, dup.DuplicateID, dup.Boundary, dup.Scope, dup.Reason)
			}
			for _, conf := range report.Conflicts {
				flagNote := ""
				if conf.FlaggedID != nil && *conf.FlaggedID != "" {
					flagNote = fmt.Sprintf(" [已标争议: %s]", *conf.FlaggedID)
				}
				fmt.Fprintf(out, "  [冲突]%s %s <-> %s <%s | %s> (%s)\n",
					flagNote, conf.ItemAID, conf.ItemBID, conf.Boundary, conf.Scope, conf.Reason)
			}
			for _, sk := range report.SkillProposals {
				state := "预演"
				if sk.Written {
					state = "已写入"
				}
				fmt.Fprintf(out, "  [技能草案/%s] %s (tag=%s, %d 篇) -> %s\n",
					state, sk.Slug, sk.TriggerTag, len(sk.EntryIDs), sk.Path)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&applyChanges, "apply", false, "Apply safe demotions, disputed flags, and skill proposal files")
	cmd.Flags().BoolVar(&dryRunFlag, "dry-run", false, "Explicit read-only preview (default when --apply is not set)")
	cmd.Flags().BoolVar(&consolidate, "consolidate", true, "Run intra-boundary duplicate and conflict detection")
	cmd.Flags().BoolVar(&noConsolidate, "no-consolidate", false, "Disable duplicate and conflict detection")
	cmd.Flags().BoolVar(&demoteStale, "demote-stale", true, "Auto-demote expired non-pinned active L0 memories to L1")
	cmd.Flags().BoolVar(&noDemoteStale, "no-demote-stale", false, "Disable stale L0 auto-demotion")
	cmd.Flags().BoolVar(&proposeSkills, "propose-skills", true, "Cluster 10-Experience / 03-Debug entries into scrubbed SKILL.md drafts")
	cmd.Flags().BoolVar(&noProposeSkills, "no-propose-skills", false, "Disable SKILL.md proposal generation")
	cmd.Flags().IntVar(&minCluster, "min-cluster", 3, "Minimum tagged entries required to generate a skill proposal")
	cmd.Flags().BoolVar(&autoloop, "autoloop", false, "Emit agent-autoloop single-line receipt format")
	return cmd
}

// ── ingest-proposals ──────────────────────────────────────────────────────────

func newMemoryIngestProposalsCmd(m *memoryCLIOpts) *cobra.Command {
	var dryRun bool
	cmd := &cobra.Command{
		Use:   "ingest-proposals <path>",
		Short: "Validate and ingest a structured proposals.json file as candidate memories",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, _, _, err := m.buildService(true)
			if err != nil {
				return err
			}
			rep, err := memory.IngestProposals(cmd.Context(), svc, args[0], memory.IngestOptions{DryRun: dryRun})
			if err != nil {
				return err
			}
			if m.root.JSON {
				return writeMemoryJSON(cmd.OutOrStdout(), rep)
			}
			mode := "摄入完成"
			if dryRun {
				mode = "预览（dry-run）"
			}
			_, err = fmt.Fprintf(
				cmd.OutOrStdout(),
				"%s batch=%s：共 %d 条，新增 %d，追加来源 %d，重复跳过 %d，非用户来源拦截 %d，边界拦截 %d，敏感拦截 %d，墓碑拦截 %d，错误 %d。\n",
				mode, rep.BatchID, rep.Total, rep.Created, rep.DeduplicatedOriginsAdded,
				rep.SkippedDuplicate, rep.SkippedNonUser, rep.SkippedBoundary,
				rep.SkippedSensitive, rep.SkippedTombstoned, len(rep.Errors),
			)
			return err
		},
	}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Validate and preview without writing memory.db")
	return cmd
}

// ── index-sessions ────────────────────────────────────────────────────────────

func newMemoryIndexSessionsCmd(m *memoryCLIOpts) *cobra.Command {
	var (
		dryRun   bool
		inboxDir string
	)
	cmd := &cobra.Command{
		Use:   "index-sessions",
		Short: "Incrementally index scrubbed L2 session digests from capture inbox",
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, vaultRoot, dbPath, err := m.buildService(false)
			if err != nil {
				return err
			}
			rep, err := memory.IndexCaptureInbox(cmd.Context(), vaultRoot, memory.SessionIndexOptions{
				DBPath:   dbPath,
				InboxDir: inboxDir,
				DryRun:   dryRun,
			})
			if err != nil {
				return err
			}
			if m.root.JSON {
				return writeMemoryJSON(cmd.OutOrStdout(), rep)
			}
			mode := "索引完成"
			if dryRun {
				mode = "预览（dry-run）"
			}
			_, err = fmt.Fprintf(
				cmd.OutOrStdout(),
				"%s：扫描 %d 篇，新增 %d，更新 %d，未变化跳过 %d，边界跳过 %d，无效跳过 %d。\n",
				mode, rep.Scanned, rep.Indexed, rep.Updated,
				rep.SkippedUnchanged, rep.SkippedBoundary, rep.SkippedInvalid,
			)
			return err
		},
	}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Scan and preview without writing memory.db")
	cmd.Flags().StringVar(&inboxDir, "inbox-dir", "", "Override capture inbox directory")
	return cmd
}

// ── session-search ────────────────────────────────────────────────────────────

func newMemorySessionSearchCmd(m *memoryCLIOpts) *cobra.Command {
	var (
		cwd          string
		boundary     string
		project      string
		source       string
		limit        int
		maxChars     int
		snippetChars int
	)
	cmd := &cobra.Command{
		Use:   "session-search <query>",
		Short: "Read-only boundary-isolated FTS5 search over scrubbed L2 session digests",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			_, vaultRoot, dbPath, err := m.buildService(false)
			if err != nil {
				return err
			}
			rep, err := memory.SearchSessions(cmd.Context(), args[0], memory.SessionSearchOptions{
				Vault:        vaultRoot,
				DBPath:       dbPath,
				CWD:          effectiveCWD(cwd, boundary),
				Boundary:     boundary,
				Project:      project,
				Source:       source,
				Limit:        limit,
				MaxChars:     maxChars,
				SnippetChars: snippetChars,
			})
			if err != nil {
				return err
			}
			if m.root.JSON {
				return writeMemoryJSON(cmd.OutOrStdout(), rep)
			}
			if len(rep.Hits) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "未检索到匹配的会话摘要。")
				return nil
			}
			fmt.Fprintf(cmd.OutOrStdout(), "会话检索 <%s> 共 %d 条（%d/%d 字符）：\n",
				rep.Boundary, len(rep.Hits), rep.TotalChars, rep.MaxChars)
			for idx, hit := range rep.Hits {
				proj := hit.Project
				if proj == "" {
					proj = "-"
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%d. (%.4f) [%s:%s] <%s> %s (%s)\n   %s\n",
					idx+1, hit.Score, hit.Source, hit.SessionID, proj, hit.DigestPath, hit.ByteRange, hit.Snippet)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&cwd, "cwd", "", "Working directory for boundary resolution")
	cmd.Flags().StringVar(&boundary, "boundary", "", "Explicit boundary name")
	cmd.Flags().StringVar(&project, "project", "", "Filter by project")
	cmd.Flags().StringVar(&source, "source", "", "Filter by source (claude|codex|agy)")
	cmd.Flags().IntVar(&limit, "limit", 8, "Maximum hits to return")
	cmd.Flags().IntVar(&maxChars, "max-chars", 2400, "Total character budget")
	cmd.Flags().IntVar(&snippetChars, "snippet-chars", 320, "Maximum characters per snippet")
	return cmd
}

// ── l0-preview ────────────────────────────────────────────────────────────────

func newMemoryL0PreviewCmd(m *memoryCLIOpts) *cobra.Command {
	var (
		cwd        string
		boundary   string
		project    string
		maxGlobal  int
		maxProject int
		maxChars   int
	)
	cmd := &cobra.Command{
		Use:   "l0-preview",
		Short: "Preview deterministic L0 always-on memory snapshot for a directory or boundary",
		RunE: func(cmd *cobra.Command, _ []string) error {
			svc, _, _, err := m.buildService(false)
			if err != nil {
				return err
			}
			snap, err := svc.L0Snapshot(cmd.Context(), memory.L0Options{
				CWD:        effectiveCWD(cwd, boundary),
				Boundary:   boundary,
				Project:    project,
				MaxGlobal:  maxGlobal,
				MaxProject: maxProject,
				MaxChars:   maxChars,
			})
			if err != nil {
				return err
			}
			if m.root.JSON {
				return writeMemoryJSON(cmd.OutOrStdout(), snap)
			}
			proj := snap.Project
			if proj == "" {
				proj = "-"
			}
			fmt.Fprintf(cmd.OutOrStdout(), "L0 快照 <%s | project=%s> hash=%s chars=%d/%d\n",
				snap.Boundary, proj, snap.SnapshotHash, snap.TotalChars, maxChars)
			if snap.RenderedText != "" {
				fmt.Fprintln(cmd.OutOrStdout(), snap.RenderedText)
			} else {
				fmt.Fprintln(cmd.OutOrStdout(), "（当前无生效中的 L0 记忆）")
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&cwd, "cwd", "", "Working directory for boundary & project resolution")
	cmd.Flags().StringVar(&boundary, "boundary", "", "Explicit boundary name")
	cmd.Flags().StringVar(&project, "project", "", "Explicit project slug")
	cmd.Flags().IntVar(&maxGlobal, "max-global", 8, "Maximum boundary-level items")
	cmd.Flags().IntVar(&maxProject, "max-project", 8, "Maximum project-level items")
	cmd.Flags().IntVar(&maxChars, "max-chars", 2400, "Total character budget")
	return cmd
}

// ── export-view ───────────────────────────────────────────────────────────────

func newMemoryExportViewCmd(m *memoryCLIOpts) *cobra.Command {
	var (
		outDir               string
		includeNonExportable bool
	)
	cmd := &cobra.Command{
		Use:   "export-view",
		Short: "Export read-only Markdown memory views (skips non-exportable boundaries by default)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			svc, _, _, err := m.buildService(false)
			if err != nil {
				return err
			}
			files, err := svc.ExportView(cmd.Context(), outDir, includeNonExportable)
			if err != nil {
				return err
			}
			if m.root.JSON {
				return writeMemoryJSON(cmd.OutOrStdout(), map[string]any{"files": files})
			}
			if len(files) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "暂无可导出的活跃记忆。")
				return nil
			}
			for _, f := range files {
				fmt.Fprintf(cmd.OutOrStdout(), "已导出：%s\n", f)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&outDir, "out", "", "Output directory (default <vault>/.kg/memory/view/)")
	cmd.Flags().BoolVar(&includeNonExportable, "include-non-exportable", false, "Explicitly include exportable=false boundaries")
	return cmd
}

// ── audit ─────────────────────────────────────────────────────────────────────

func newMemoryAuditCmd(m *memoryCLIOpts) *cobra.Command {
	var (
		boundary string
		limit    int
	)
	cmd := &cobra.Command{
		Use:   "audit",
		Short: "View immutable memory_event audit trail",
		RunE: func(cmd *cobra.Command, _ []string) error {
			svc, _, _, err := m.buildService(false)
			if err != nil {
				return err
			}
			events, err := svc.AuditEvents(cmd.Context(), boundary, limit)
			if err != nil {
				return err
			}
			if m.root.JSON {
				return writeMemoryJSON(cmd.OutOrStdout(), events)
			}
			if len(events) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "暂无审计事件。")
				return nil
			}
			for _, ev := range events {
				detBytes, _ := json.Marshal(ev.Detail)
				bnd := "-"
				if ev.Boundary != nil && *ev.Boundary != "" {
					bnd = *ev.Boundary
				}
				mid := "-"
				if ev.MemoryID != nil && *ev.MemoryID != "" {
					mid = *ev.MemoryID
				}
				fmt.Fprintf(cmd.OutOrStdout(), "#%d ts=%d actor=%s action=%s boundary=%s memory=%s %s\n",
					ev.ID, ev.TS, ev.Actor, ev.Action, bnd, mid, string(detBytes))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&boundary, "boundary", "", "Filter by boundary")
	cmd.Flags().IntVar(&limit, "limit", 50, "Maximum events to return")
	return cmd
}

// ── import ────────────────────────────────────────────────────────────────────

func newMemoryImportCmd(m *memoryCLIOpts) *cobra.Command {
	var (
		source      string
		applyImport bool
		claudeDir   string
		codexDir    string
	)
	cmd := &cobra.Command{
		Use:   "import",
		Short: "One-way read-only scan and import of Claude Code / Codex native memories (dry-run by default)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			switch source {
			case "claude", "codex", "all":
			default:
				return fmt.Errorf("无效的 --source：%q，仅允许 claude | codex | all", source)
			}
			svc, _, _, err := m.buildService(false)
			if err != nil {
				return err
			}
			cfg, err := svc.BoundariesConfig()
			if err != nil {
				return err
			}
			home, _ := os.UserHomeDir()
			resolvedClaude := filepath.Join(home, ".claude", "projects")
			if strings.TrimSpace(claudeDir) != "" {
				if abs, aErr := filepath.Abs(core.ExpandUser(claudeDir)); aErr == nil {
					resolvedClaude = abs
				}
			}
			resolvedCodex := filepath.Join(home, ".codex", "memories")
			if strings.TrimSpace(codexDir) != "" {
				if abs, aErr := filepath.Abs(core.ExpandUser(codexDir)); aErr == nil {
					resolvedCodex = abs
				}
			}

			var rawCands []memory.ImportCandidate
			if source == "claude" || source == "all" {
				rawCands = append(rawCands, memory.ScanClaudeMemories(resolvedClaude, cfg)...)
			}
			if source == "codex" || source == "all" {
				rawCands = append(rawCands, memory.ScanCodexMemories(resolvedCodex, cfg)...)
			}
			for i := range rawCands {
				rawCands[i].Index = i
			}

			report, err := memory.ImportCandidates(cmd.Context(), svc, rawCands, !applyImport, nil)
			if err != nil {
				return err
			}
			if m.root.JSON {
				return writeMemoryJSON(cmd.OutOrStdout(), report)
			}
			modeLabel := "预览模式（dry-run，未写入数据库；加 --apply 执行导入）"
			if applyImport {
				modeLabel = "已写入候选记忆"
			}
			fmt.Fprintf(
				cmd.OutOrStdout(),
				"%s：可导入 %d 条，重复跳过 %d 条，墓碑拦截 %d 条，敏感拦截 %d 条，边界拒绝 %d 条。\n",
				modeLabel, len(report.ToImport), len(report.SkippedDuplicate),
				len(report.SkippedTombstoned), len(report.SkippedSensitive), len(report.SkippedDenied),
			)
			for _, cand := range report.ToImport {
				bnd, sc := "", ""
				if cand.Boundary != nil {
					bnd = *cand.Boundary
				}
				if cand.Scope != nil {
					sc = *cand.Scope
				}
				fmt.Fprintf(cmd.OutOrStdout(), "  [#%d] [%s] <%s | %s> (%s:%s) %s\n",
					cand.Index, cand.Kind, bnd, sc, cand.Source, cand.Locator, cand.Content)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&source, "source", "all", "Import source: claude | codex | all")
	cmd.Flags().BoolVar(&applyImport, "apply", false, "Write candidate memories to DB (default dry-run)")
	cmd.Flags().StringVar(&claudeDir, "claude-dir", "", "Claude projects directory (default ~/.claude/projects)")
	cmd.Flags().StringVar(&codexDir, "codex-dir", "", "Codex memories directory (default ~/.codex/memories)")
	return cmd
}
