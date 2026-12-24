package main

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/Zzhihon/knowledge-graph/go/internal/capture"
	"github.com/Zzhihon/knowledge-graph/go/internal/core"
)

func init() {
	RegisterSubcommand("capture", newCaptureCmd)
}

func newCaptureCmd(opts *RootOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "capture",
		Short: "Incrementally scan Claude/Codex/AGY/Orca AGY sessions into capture inbox",
	}
	cmd.AddCommand(
		newCaptureScanCmd(opts),
		newCaptureStatusCmd(opts),
	)
	return cmd
}

func autoloopReceipt(event map[string]string) string {
	raw, _ := json.Marshal(map[string]any{"events": []map[string]string{event}})
	return fmt.Sprintf("```agent-autoloop\n%s\n```", string(raw))
}

func newCaptureScanCmd(opts *RootOptions) *cobra.Command {
	var (
		dryRun   bool
		autoloop bool
	)
	cmd := &cobra.Command{
		Use:   "scan",
		Short: "Scan allowed agent sessions and write a scrubbed inbox batch",
		RunE: func(cmd *cobra.Command, _ []string) error {
			vaultRoot, err := core.DiscoverVault(opts.Vault)
			if err != nil {
				return err
			}
			cfg, err := capture.LoadConfig(vaultRoot)
			if err != nil {
				return err
			}
			res, err := capture.Scan(cmd.Context(), cfg, capture.ScanOptions{DryRun: dryRun})
			if err != nil {
				return err
			}

			skipped := formatSkippedMap(res.Skipped)
			if len(res.Pending) >= cfg.Budget.MaxPendingBatches {
				waiting := strings.Join(res.Pending, ", ")
				backlog := fmt.Sprintf("没事可做：还有 %d 批没整理完（%s）", len(res.Pending), waiting)
				if len(res.Pending) == 0 || (!dryRun && !autoloop) {
					fmt.Fprintf(cmd.OutOrStdout(), "%s，先不读新的\n", backlog)
					return nil
				}
				batchID := res.Pending[0]
				action, attempts := capture.RetryPendingBatch(cfg, batchID, dryRun)
				preview := ""
				if dryRun {
					preview = "预览，不写入："
				}
				switch action {
				case "cooldown":
					fmt.Fprintf(cmd.OutOrStdout(), "%s%s，重试冷却中\n", preview, backlog)
				case "dead_letter":
					marker := "已写入"
					if dryRun {
						marker = "将写入"
					}
					fmt.Fprintf(cmd.OutOrStdout(), "%s死信批次 %s：超过最大重试次数，%s失败结案标记以便后续批次继续\n", preview, batchID, marker)
				default:
					line := fmt.Sprintf("重派待整理批次 %s（第 %d/%d 次）", batchID, attempts, cfg.Budget.MaxDispatchAttempts)
					fmt.Fprintln(cmd.OutOrStdout(), preview+line)
					if !dryRun {
						fmt.Fprintln(cmd.OutOrStdout())
						fmt.Fprintln(cmd.OutOrStdout(), autoloopReceipt(map[string]string{
							"id":      fmt.Sprintf("capture-%s-r%d", batchID, attempts),
							"type":    "capture.ready",
							"subject": "capture:" + batchID,
							"summary": line,
						}))
					}
				}
				return nil
			}

			if len(res.Parts) == 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "没事可做：没有新的会话内容（跳过：%s）\n", skipped)
				return nil
			}

			totalChars := 0
			projSet := make(map[string]struct{})
			for _, p := range res.Parts {
				totalChars += utf8.RuneCountInString(p.Text)
				if p.Project != "" {
					projSet[p.Project] = struct{}{}
				}
			}
			projects := make([]string, 0, len(projSet))
			for p := range projSet {
				projects = append(projects, p)
			}
			sort.Strings(projects)

			line := fmt.Sprintf(
				"读了 %d 段会话，%d 字，项目：%s；跳过：%s；还有 %d 个会话留到下次",
				len(res.Parts), totalChars, strings.Join(projects, "、"), skipped, res.Remaining,
			)
			if dryRun {
				fmt.Fprintf(cmd.OutOrStdout(), "预览，不写入：%s\n", line)
				for _, p := range res.Parts {
					sid := p.Info.SessionID
					if len(sid) > 8 {
						sid = sid[:8]
					}
					fmt.Fprintf(cmd.OutOrStdout(), "  %s %s %s %d 字 %s\n",
						p.Source, p.Project, sid, utf8.RuneCountInString(p.Text), filepath.Base(p.File))
				}
				return nil
			}
			if !autoloop {
				fmt.Fprintf(cmd.OutOrStdout(), "批次 %s：%s\n", res.BatchID, line)
				return nil
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s\n\n%s\n", line, autoloopReceipt(map[string]string{
				"id":      "capture-" + res.BatchID,
				"type":    "capture.ready",
				"subject": "capture:" + res.BatchID,
				"summary": fmt.Sprintf("%d 段会话待整理", len(res.Parts)),
			}))
			return nil
		},
	}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Preview candidate sessions without writing inbox batches or advancing cursor")
	cmd.Flags().BoolVar(&autoloop, "autoloop", false, "Emit agent-autoloop receipt format")
	return cmd
}

func newCaptureStatusCmd(opts *RootOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show capture scan cursor stats and pending inbox batches",
		RunE: func(cmd *cobra.Command, _ []string) error {
			vaultRoot, err := core.DiscoverVault(opts.Vault)
			if err != nil {
				return err
			}
			cfg, err := capture.LoadConfig(vaultRoot)
			if err != nil {
				return err
			}
			states := capture.LoadState(cfg)
			skipped := make(map[string]int)
			for _, st := range states {
				if st.Skip != "" {
					skipped[st.Skip]++
				}
			}
			pending := capture.PendingBatches(cfg)
			pendingStr := "无"
			if len(pending) > 0 {
				pendingStr = strings.Join(pending, ", ")
			}
			fmt.Fprintf(cmd.OutOrStdout(), "记录了 %d 个会话文件的进度；跳过：%s\n", len(states), formatSkippedMap(skipped))
			fmt.Fprintf(cmd.OutOrStdout(), "待整理批次：%s\n", pendingStr)
			return nil
		},
	}
}

func formatSkippedMap(m map[string]int) string {
	if len(m) == 0 {
		return "无"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s %d", k, m[k])
	}
	return strings.Join(parts, "，")
}
