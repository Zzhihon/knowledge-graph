package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	"github.com/Zzhihon/knowledge-graph/go/internal/eval"
)

func init() {
	RegisterSubcommand("eval", newEvalCmd)
}

func newEvalCmd(opts *RootOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "eval",
		Short: "Evaluate local retrieval quality against .kg/eval/retrieval.jsonl",
	}
	cmd.AddCommand(newEvalRetrievalCmd(opts))
	return cmd
}

func newEvalRetrievalCmd(opts *RootOptions) *cobra.Command {
	var (
		mode    string
		dataset string
		topK    int
		outFile string
		asJSON  bool
	)

	cmd := &cobra.Command{
		Use:     "retrieval",
		Aliases: []string{"run"},
		Short:   "Score vault.db retrieval modes (bm25, vector, hybrid, hybrid-rerank, all)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			vaultRoot, err := core.DiscoverVault(opts.Vault)
			if err != nil {
				return err
			}
			dsPath := dataset
			if dsPath == "" {
				dsPath = eval.DefaultDatasetPath(vaultRoot)
			}
			if _, statErr := os.Stat(dsPath); statErr != nil {
				return fmt.Errorf("评测集不存在: %s", dsPath)
			}

			rep, err := eval.RunRetrievalEval(cmd.Context(), vaultRoot, eval.Options{
				DatasetPath: dsPath,
				Mode:        mode,
				TopK:        topK,
			})
			if err != nil {
				return err
			}

			if outFile != "" {
				if err := eval.WriteReportJSON(outFile, rep); err != nil {
					return fmt.Errorf("write --out %s: %w", outFile, err)
				}
			}

			if asJSON || opts.JSON {
				var payload any = rep
				if len(rep.Results) == 1 && rep.Mode != "all" {
					payload = rep.Results[0]
				}
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetEscapeHTML(false)
				enc.SetIndent("", "  ")
				return enc.Encode(payload)
			}

			out := cmd.OutOrStdout()
			for _, r := range rep.Results {
				fmt.Fprintf(
					out,
					"%-14s 题数 %d  hit@1 %.2f  recall@5 %.2f  recall@10 %.2f  MRR@10 %.2f  出错 %d  %.1fs  p50 %s  p95 %s\n",
					r.Retriever, r.Cases, r.Hit1, r.Recall5, r.Recall10, r.MRR10,
					r.Errors, r.Seconds, formatOptMS(r.P50MS), formatOptMS(r.P95MS),
				)
			}
			if outFile != "" {
				fmt.Fprintf(out, "报告已写入: %s\n", outFile)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&mode, "mode", "hybrid", "Retrieval mode: bm25|vector|hybrid|hybrid-rerank|all")
	cmd.Flags().StringVar(&dataset, "dataset", "", "Override dataset JSONL path (default <vault>/.kg/eval/retrieval.jsonl)")
	cmd.Flags().IntVar(&topK, "top-k", 10, "Retrieval cutoff K (default 10)")
	cmd.Flags().StringVar(&outFile, "out", "", "Optional output JSON report path")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit machine-readable JSON output")
	return cmd
}

func formatOptMS(v *float64) string {
	if v == nil {
		return "-"
	}
	return fmt.Sprintf("%.1fms", *v)
}
