package main

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Zzhihon/knowledge-graph/go/internal/capture"
	"github.com/Zzhihon/knowledge-graph/go/internal/core"
)

func init() {
	RegisterSubcommand("brief", newBriefCmd)
}

func newBriefCmd(opts *RootOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "brief",
		Short: "Collect daily brief inputs",
	}
	cmd.AddCommand(newBriefCollectCmd(opts))
	return cmd
}

func newBriefCollectCmd(opts *RootOptions) *cobra.Command {
	var (
		autoloop bool
		noFetch  bool
	)
	cmd := &cobra.Command{
		Use:   "collect",
		Short: "Gather capture results, touched vault pages, plane report, fares, and AIHOT into daily brief input.json",
		RunE: func(cmd *cobra.Command, _ []string) error {
			vaultRoot, err := core.DiscoverVault(opts.Vault)
			if err != nil {
				return err
			}
			cfg, err := capture.LoadConfig(vaultRoot)
			if err != nil {
				return err
			}
			res, err := capture.CollectBrief(cmd.Context(), cfg, capture.BriefOptions{
				Fetch: !noFetch,
			})
			if err != nil {
				return err
			}

			batches, _ := res.Data["batches"].([]string)
			projects, _ := res.Data["projects"].([]map[string]any)
			aihot, _ := res.Data["aihot"].(map[string]any)
			aiItems, _ := aihot["items"].([]map[string]any)

			var aihotErrs []string
			for _, k := range []string{"daily_error", "items_error"} {
				if _, ok := aihot[k]; ok {
					aihotErrs = append(aihotErrs, k)
				}
			}

			line := fmt.Sprintf(
				"日报资料齐了：%d 批整理结果、%d 个项目页更新、AIHOT %d 条",
				len(batches), len(projects), len(aiItems),
			)
			if len(aihotErrs) > 0 {
				line += fmt.Sprintf("（AIHOT 出错：[%s]）", strings.Join(aihotErrs, ", "))
			}

			if !autoloop {
				fmt.Fprintf(cmd.OutOrStdout(), "%s\n%s\n", line, res.File)
				return nil
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s\n\n%s\n", line, autoloopReceipt(map[string]string{
				"id":      "brief-" + res.BriefID,
				"type":    "brief.ready",
				"subject": "brief:" + res.BriefID,
				"summary": "今日日报资料已备好",
			}))
			return nil
		},
	}
	cmd.Flags().BoolVar(&autoloop, "autoloop", false, "Emit agent-autoloop receipt format")
	cmd.Flags().BoolVar(&noFetch, "no-fetch", false, "Skip external AIHOT network fetch")
	return cmd
}
