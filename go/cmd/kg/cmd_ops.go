package main

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	"github.com/Zzhihon/knowledge-graph/go/internal/ops"
)

func init() {
	RegisterSubcommand("remind", newRemindCmd)
	RegisterSubcommand("radar", newRadarCmd)
}

func newRemindCmd(opts *RootOptions) *cobra.Command {
	var (
		limit  int
		dryRun bool
		notify bool
		asJSON bool
	)

	cmd := &cobra.Command{
		Use:   "remind",
		Short: "Prioritize overdue/low-confidence vault entries due for review",
		RunE: func(cmd *cobra.Command, _ []string) error {
			vaultRoot, err := core.DiscoverVault(opts.Vault)
			if err != nil {
				return err
			}
			rep, err := ops.RunRemind(cmd.Context(), vaultRoot, ops.RemindOptions{
				Limit:  limit,
				DryRun: dryRun,
				Notify: notify,
			})
			if err != nil {
				return err
			}

			if asJSON || opts.JSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetEscapeHTML(false)
				enc.SetIndent("", "  ")
				return enc.Encode(rep)
			}

			out := cmd.OutOrStdout()
			prefix := ""
			if rep.DryRun {
				prefix = "[dry-run] "
			}
			fmt.Fprintf(out, "%s复习提醒 (%s): %s\n", prefix, rep.Date, rep.Summary)
			if len(rep.Items) == 0 {
				return nil
			}
			for i, item := range rep.Items {
				confStr := "-"
				if item.Confidence != nil {
					confStr = fmt.Sprintf("%.2f", *item.Confidence)
				}
				domStr := strings.Join(item.Domains, ",")
				if domStr == "" {
					domStr = "-"
				}
				fmt.Fprintf(out, "%2d. [%s] %s (%s | dom=%s | conf=%s | overdue=%dd | %s)\n",
					i+1, item.Type, item.Title, item.ID, domStr, confStr, item.OverdueDays, item.Reason)
			}
			if rep.TotalDue > len(rep.Items) {
				fmt.Fprintf(out, "... 其余 %d 条已折叠（共 %d 条待复习，使用 --limit N 调整）\n",
					rep.TotalDue-len(rep.Items), rep.TotalDue)
			}
			if rep.NotifyError != "" {
				fmt.Fprintf(cmd.ErrOrStderr(), "通知发送失败：%s\n", rep.NotifyError)
			}
			return nil
		},
	}

	cmd.Flags().IntVar(&limit, "limit", 10, "Maximum number of highest-priority entries to surface")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Preview prioritized review list without sending notifications or writing logs")
	cmd.Flags().BoolVar(&notify, "notify", false, "Send macOS desktop notification via osascript and append .reminder.log")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit machine-readable JSON output")
	return cmd
}

func newRadarCmd(opts *RootOptions) *cobra.Command {
	var (
		days   int
		dryRun bool
		notify bool
		asJSON bool
	)

	cmd := &cobra.Command{
		Use:   "radar",
		Short: "Summarize recent vault activity, domain strengths, project pages, and plane health",
		RunE: func(cmd *cobra.Command, _ []string) error {
			vaultRoot, err := core.DiscoverVault(opts.Vault)
			if err != nil {
				return err
			}
			rep, err := ops.RunRadar(cmd.Context(), vaultRoot, ops.RadarOptions{
				Days:   days,
				DryRun: dryRun,
				Notify: notify,
			})
			if err != nil {
				return err
			}

			if asJSON || opts.JSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetEscapeHTML(false)
				enc.SetIndent("", "  ")
				return enc.Encode(rep)
			}

			out := cmd.OutOrStdout()
			prefix := ""
			if rep.DryRun {
				prefix = "[dry-run] "
			}
			fmt.Fprintf(out, "%s知识雷达 (%s ~ %s): %s\n", prefix, rep.SinceDate, rep.UntilDate, rep.Summary)

			if len(rep.RecentByDomain) > 0 {
				parts := make([]string, 0, len(rep.RecentByDomain))
				for _, dc := range rep.RecentByDomain {
					parts = append(parts, fmt.Sprintf("%s(%d)", dc.Domain, dc.Count))
				}
				fmt.Fprintf(out, "\n近 %d 天活跃域: %s\n", rep.WindowDays, strings.Join(parts, ", "))
			}

			if len(rep.DomainDistribution) > 0 {
				fmt.Fprintf(out, "\n域强度分布（前 12 域）:\n")
				limit := len(rep.DomainDistribution)
				if limit > 12 {
					limit = 12
				}
				for _, d := range rep.DomainDistribution[:limit] {
					fmt.Fprintf(out, "  %-22s 条目=%-4d 近期=%-3d 综合=%3.0f%% (cov=%.0f%% dep=%.0f%% fresh=%.0f%% conf=%.0f%%)\n",
						d.Key, d.TotalEntries, d.RecentEntries,
						d.Overall*100, d.Coverage*100, d.DepthScore*100, d.Freshness*100, d.AvgConfidence*100)
				}
			}

			if len(rep.ProjectActivity) > 0 {
				fmt.Fprintf(out, "\n项目页活跃度 (%d/%d 活跃):\n", rep.ActiveProjects, rep.TotalProjects)
				limit := len(rep.ProjectActivity)
				if limit > 10 {
					limit = 10
				}
				for _, p := range rep.ProjectActivity[:limit] {
					mark := " "
					if p.ActiveInWindow {
						mark = "*"
					}
					fmt.Fprintf(out, "  [%s] %-36s %s (%s, %s)\n", mark, p.ID, p.Title, p.Status, p.LastDate)
				}
			}

			if rep.PlaneHealth.Available {
				fmt.Fprintf(out, "\n管控面周报: 资源 %d | 未关闭事故 %d (严重 %d) | 近 %d 天新开 %d / 关闭 %d\n",
					rep.PlaneHealth.TotalResources, rep.PlaneHealth.OpenIncidents, rep.PlaneHealth.CriticalOpen,
					rep.WindowDays, rep.PlaneHealth.WindowOpenedIncidents, rep.PlaneHealth.WindowClosedIncidents)
			}
			if rep.NotifyError != "" {
				fmt.Fprintf(cmd.ErrOrStderr(), "通知发送失败：%s\n", rep.NotifyError)
			}
			return nil
		},
	}

	cmd.Flags().IntVar(&days, "days", 7, "Lookback window in days")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Preview radar report without sending notifications or writing logs")
	cmd.Flags().BoolVar(&notify, "notify", false, "Send macOS desktop notification via osascript and append .radar.log")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit machine-readable JSON output")
	return cmd
}
