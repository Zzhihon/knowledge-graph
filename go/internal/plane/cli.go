package plane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	planeStore "github.com/Zzhihon/knowledge-graph/go/internal/store/plane"
)

// NewCommand constructs the `kg plane` Cobra command tree, bound to root flags.
func NewCommand(vaultFlag *string, jsonFlag *bool) *cobra.Command {
	resolveVault := func() (string, error) {
		explicit := ""
		if vaultFlag != nil {
			explicit = *vaultFlag
		}
		return core.DiscoverVault(explicit)
	}
	wantJSON := func(local bool) bool {
		return local || (jsonFlag != nil && *jsonFlag)
	}

	planeCmd := &cobra.Command{
		Use:   "plane",
		Short: "本地管控面：采集器写状态库，异常规则开关事故（不调用模型）",
	}

	planeCmd.AddCommand(
		newCollectCmd(resolveVault, wantJSON),
		newStatusCmd(resolveVault, wantJSON),
		newHealthCmd(resolveVault, wantJSON),
		newNotifyCmd(resolveVault),
		newReportCmd(resolveVault, wantJSON),
		newCompactCmd(resolveVault, wantJSON),
		newIncidentCmd(resolveVault),
		newHealCmd(resolveVault, wantJSON),
	)
	return planeCmd
}

func writeJSONOut(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func newCollectCmd(resolveVault func() (string, error), wantJSON func(bool) bool) *cobra.Command {
	var (
		dryRun   bool
		autoloop bool
		asJSON   bool
	)
	cmd := &cobra.Command{
		Use:   "collect <name>",
		Short: "运行采集器（egress|services|remote|sessions|artifacts|all），写进 .kg/plane/state.db",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			vault, err := resolveVault()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			dbPath := core.VaultPaths(vault).StateDB
			collectCtx := CollectContext{
				Ctx:    ctx,
				Now:    time.Now().Unix(),
				Vault:  vault,
				Run:    RunCommand,
				DryRun: dryRun,
			}
			opts := RunOptions{DryRun: dryRun, CompactAfter: !dryRun}
			name := strings.TrimSpace(args[0])
			out := cmd.OutOrStdout()

			if name == "all" {
				results, runErr := RunAllCollectors(ctx, dbPath, collectCtx, opts)
				if wantJSON(asJSON) {
					if err := writeJSONOut(out, results); err != nil {
						return err
					}
					return runErr
				}
				var allChanges []Change
				var summaries []string
				for _, r := range results {
					summaries = append(summaries, FormatSummary(r))
					allChanges = append(allChanges, r.Changes...)
				}
				if dryRun {
					for _, r := range results {
						fmt.Fprintf(out, "预览，不写入：%s\n", FormatSummary(r))
						printDryRunDetails(out, r)
					}
					return runErr
				}
				if !autoloop {
					for _, line := range summaries {
						fmt.Fprintln(out, line)
					}
					return runErr
				}
				events := AutoloopEvents(allChanges)
				joined := strings.Join(summaries, " | ")
				if len(events) == 0 {
					fmt.Fprintf(out, "没事可做：%s\n", joined)
					return runErr
				}
				receipt, err := FormatAutoloopReceipt(map[string]any{"events": events})
				if err != nil {
					return err
				}
				fmt.Fprintf(out, "%s\n\n%s\n", joined, receipt)
				return runErr
			}

			collector, err := GetCollector(name)
			if err != nil {
				return err
			}
			res, err := RunCollector(ctx, dbPath, collector, collectCtx, opts)
			if err != nil {
				return err
			}
			if wantJSON(asJSON) {
				return writeJSONOut(out, res)
			}
			line := FormatSummary(res)
			if dryRun {
				fmt.Fprintf(out, "预览，不写入：%s\n", line)
				printDryRunDetails(out, res)
				return nil
			}
			if !autoloop {
				fmt.Fprintln(out, line)
				return nil
			}
			events := AutoloopEvents(res.Changes)
			if len(events) == 0 {
				fmt.Fprintf(out, "没事可做：%s\n", line)
				return nil
			}
			receipt, err := FormatAutoloopReceipt(map[string]any{"events": events})
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "%s\n\n%s\n", line, receipt)
			return nil
		},
	}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "完整跑一遍不落盘：看会开关哪些事故，不写入")
	cmd.Flags().BoolVar(&autoloop, "autoloop", false, "按 agent-autoloop 回执格式输出，事故开关时发出 plane.incident.* 事件")
	cmd.Flags().BoolVar(&asJSON, "json", false, "输出 JSON")
	return cmd
}

func printDryRunDetails(out io.Writer, res RunResult) {
	for _, c := range res.Changes {
		verb := "关"
		if c.Action == "open" {
			verb = "开"
		}
		fmt.Fprintf(out, "  会%s事故 %s %s\n", verb, c.ResourceID, c.Summary)
	}
	for _, rid := range res.Gone {
		fmt.Fprintf(out, "  会记消失 %s\n", rid)
	}
}

func newStatusCmd(resolveVault func() (string, error), wantJSON func(bool) bool) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "查看状态库：各采集器的资源和状态、未关闭的事故",
		RunE: func(cmd *cobra.Command, _ []string) error {
			vault, err := resolveVault()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			view, err := QueryPlaneStatus(ctx, vault)
			if err != nil {
				return err
			}
			if wantJSON(asJSON) {
				return writeJSONOut(cmd.OutOrStdout(), view)
			}
			_, err = io.WriteString(cmd.OutOrStdout(), FormatPlaneStatusText(view, time.Now().Unix()))
			return err
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "输出 JSON")
	return cmd
}

func newHealthCmd(resolveVault func() (string, error), wantJSON func(bool) bool) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "health",
		Short: "输出管控面健康摘要（出口、本地服务、索引）",
		RunE: func(cmd *cobra.Command, _ []string) error {
			vault, err := resolveVault()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			pills, err := QueryPlaneHealth(ctx, vault, time.Now().Unix())
			if err != nil {
				return err
			}
			if wantJSON(asJSON) {
				return writeJSONOut(cmd.OutOrStdout(), pills)
			}
			_, err = io.WriteString(cmd.OutOrStdout(), FormatHealthText(pills))
			return err
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "输出 JSON")
	return cmd
}

func newNotifyCmd(resolveVault func() (string, error)) *cobra.Command {
	var (
		autoloop    bool
		dryRun      bool
		contextFile string
	)
	cmd := &cobra.Command{
		Use:   "notify",
		Short: "把 plane.incident.* 事件变成卡片、通知和自愈动作",
		RunE: func(cmd *cobra.Command, _ []string) error {
			vault, err := resolveVault()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			_ = autoloop // both modes print rendered receipt; autoloop kept for CLI contract parity
			outStr, _, err := RunNotify(ctx, vault, contextFile, dryRun, nil, RunCommand, time.Now().Unix())
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), outStr)
			return err
		},
	}
	cmd.Flags().BoolVar(&autoloop, "autoloop", false, "按 agent-autoloop 回执格式输出卡片和事件")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "演练模式：输出通知预览，不写状态文件、不触发外部动作")
	cmd.Flags().StringVar(&contextFile, "context", "", "这一轮的资料文件，默认读 AGENT_AUTOLOOP_CONTEXT")
	return cmd
}

func newReportCmd(resolveVault func() (string, error), wantJSON func(bool) bool) *cobra.Command {
	var (
		week   bool
		days   int
		asJSON bool
	)
	cmd := &cobra.Command{
		Use:   "report",
		Short: "每个资源的可用性、事故次数和时长、错误预算剩余（Markdown / JSON）",
		RunE: func(cmd *cobra.Command, _ []string) error {
			vault, err := resolveVault()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			_ = week
			if days <= 0 {
				days = 7
			}
			dbPath := core.VaultPaths(vault).StateDB
			if _, statErr := os.Stat(dbPath); errors.Is(statErr, os.ErrNotExist) {
				if wantJSON(asJSON) {
					return writeJSONOut(cmd.OutOrStdout(), []ResourceReport{})
				}
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "状态库还没建：%s\n", dbPath)
				return err
			}
			cfg, err := LoadHealSpec(vault)
			if err != nil {
				return err
			}
			st, err := planeStore.OpenReadOnly(ctx, dbPath)
			if err != nil {
				return err
			}
			defer st.Close()

			now := time.Now().Unix()
			rows, err := BuildWeeklyReport(ctx, st, cfg, now, days)
			if err != nil {
				return err
			}
			if wantJSON(asJSON) {
				return writeJSONOut(cmd.OutOrStdout(), rows)
			}
			_, err = io.WriteString(cmd.OutOrStdout(), ReportToMarkdown(rows, now, days))
			return err
		},
	}
	cmd.Flags().BoolVar(&week, "week", false, "最近 7 天（默认）")
	cmd.Flags().IntVar(&days, "days", 7, "最近 N 天")
	cmd.Flags().BoolVar(&asJSON, "json", false, "输出 JSON")
	return cmd
}

func newCompactCmd(resolveVault func() (string, error), wantJSON func(bool) bool) *cobra.Command {
	var (
		days     int
		keepDays int
		vacuum   bool
		asJSON   bool
	)
	cmd := &cobra.Command{
		Use:   "compact",
		Short: "将超期原始信号折叠为按小时聚合，并可选执行 VACUUM 回收磁盘空间",
		RunE: func(cmd *cobra.Command, _ []string) error {
			vault, err := resolveVault()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			res, err := CompactPlaneStore(ctx, core.VaultPaths(vault).StateDB, days, keepDays, vacuum, time.Now().Unix())
			if err != nil {
				return err
			}
			if wantJSON(asJSON) {
				return writeJSONOut(cmd.OutOrStdout(), res)
			}
			vacStr := "否"
			if res.Vacuumed {
				vacStr = "是"
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "压缩完成：折叠 %d 条信号到 %d 个小时桶，清理 %d 条超期信号，VACUUM=%s\n",
				res.Folded, res.Buckets, res.Dropped, vacStr)
			return err
		},
	}
	cmd.Flags().IntVar(&days, "days", planeStore.RawDays, "保留原始信号的天数（更早的折叠为小时桶）")
	cmd.Flags().IntVar(&keepDays, "keep-days", planeStore.KeepDays, "信号最长保留天数（更早的删除）")
	cmd.Flags().BoolVar(&vacuum, "vacuum", false, "压缩后执行 WAL checkpoint + VACUUM 回收磁盘空间")
	cmd.Flags().BoolVar(&asJSON, "json", false, "输出 JSON")
	return cmd
}

func newIncidentCmd(resolveVault func() (string, error)) *cobra.Command {
	incCmd := &cobra.Command{
		Use:   "incident",
		Short: "事故和知识条目的关联",
	}

	var (
		force    bool
		pending  bool
		autoloop bool
	)
	linkCmd := &cobra.Command{
		Use:   "link [<incident_id> <entry_id>]",
		Short: "把复盘条目 id 写回事故（incident.entry_id）",
		RunE: func(cmd *cobra.Command, args []string) error {
			vault, err := resolveVault()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			if pending {
				res, err := LinkPendingIncidents(ctx, vault, autoloop)
				if err != nil {
					return err
				}
				fmt.Fprintln(cmd.OutOrStdout(), res.Output)
				if !res.OK && !autoloop {
					return errors.New(res.Head)
				}
				return nil
			}
			if len(args) != 2 {
				return errors.New("要么给 <事故编号> <条目 id>，要么用 --pending")
			}
			iid, err := strconv.ParseInt(args[0], 10, 64)
			if err != nil {
				return fmt.Errorf("无效事故编号 %q", args[0])
			}
			res, err := LinkSingleIncident(ctx, vault, iid, args[1], force)
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), res.Output)
			if !res.OK {
				return errors.New(res.Head)
			}
			return nil
		},
	}
	linkCmd.Flags().BoolVar(&force, "force", false, "条目不存在或没通过格式校验也写")
	linkCmd.Flags().BoolVar(&pending, "pending", false, "把复盘 Agent 写好 result.md、还没挂回的复盘全部挂回事故")
	linkCmd.Flags().BoolVar(&autoloop, "autoloop", false, "按 agent-autoloop 回执格式输出（配合 --pending）")

	incCmd.AddCommand(linkCmd)
	return incCmd
}

func newHealCmd(resolveVault func() (string, error), wantJSON func(bool) bool) *cobra.Command {
	healCmd := &cobra.Command{
		Use:   "heal",
		Short: "自愈动作的审计记录和撤销",
	}

	var (
		incidentID int64
		asJSON     bool
		limit      int
	)
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "列出自愈审计记录",
		RunE: func(cmd *cobra.Command, _ []string) error {
			vault, err := resolveVault()
			if err != nil {
				return err
			}
			var filter *int64
			if cmd.Flags().Changed("incident") {
				filter = &incidentID
			}
			items := ListHealAudit(vault, filter, limit)
			if wantJSON(asJSON) {
				return writeJSONOut(cmd.OutOrStdout(), items)
			}
			if len(items) == 0 {
				_, err = fmt.Fprintln(cmd.OutOrStdout(), "还没有自愈记录")
				return err
			}
			for _, it := range items {
				flag := ""
				if u, _ := mapBool(it, "undone"); u {
					flag = "（已撤销）"
				} else if u, _ := mapBool(it, "undoable"); u {
					flag = "（可撤销）"
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%v  #%v  %v %v  %v/%v%s\n",
					it["id"], it["incident"], it["action"], it["target"], it["mode"], it["result"], flag)
			}
			return nil
		},
	}
	listCmd.Flags().Int64Var(&incidentID, "incident", 0, "按事故编号过滤")
	listCmd.Flags().BoolVar(&asJSON, "json", false, "输出 JSON")
	listCmd.Flags().IntVar(&limit, "limit", 30, "最多显示条数")

	undoCmd := &cobra.Command{
		Use:   "undo <audit_id>",
		Short: "撤销一条自愈动作（恢复暂停的规则、取消静默、索引标回正常）",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			vault, err := resolveVault()
			if err != nil {
				return err
			}
			cfg, err := LoadHealSpec(vault)
			if err != nil {
				return err
			}
			h := HealContext{
				Ctx:    cmd.Context(),
				Vault:  vault,
				Config: cfg,
				Now:    time.Now().Unix(),
				Hub: HTTPHubActions{
					ConfigFile: cfg.HubConfig,
					Timeout:    time.Duration(cfg.HubTimeoutS * float64(time.Second)),
				},
				Run: RunCommand,
			}
			outcome, err := UndoHeal(h, args[0])
			if err != nil {
				return err
			}
			auditRef := outcome.AuditID
			if auditRef == "" {
				auditRef = "—"
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s（审计 %s）\n", outcome.Text, auditRef)
			if outcome.Result != AuditDone {
				return errors.New(outcome.Text)
			}
			return nil
		},
	}

	healCmd.AddCommand(listCmd, undoCmd)
	return healCmd
}
