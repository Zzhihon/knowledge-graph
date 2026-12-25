package main

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	"github.com/Zzhihon/knowledge-graph/go/internal/retrieval"
)

func init() {
	RegisterSubcommand("query", newQueryCmd)
}

func newQueryCmd(opts *RootOptions) *cobra.Command {
	var (
		mode             string
		topK             int
		types            []string
		domains          []string
		scope            string
		includeArtifacts bool
		includeInactive  bool
		format           string
		asJSON           bool
	)

	cmd := &cobra.Command{
		Use:   "query <query>",
		Short: "Search the local vault index (BM25 / vector / hybrid / hybrid-rerank)",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			q := strings.TrimSpace(strings.Join(args, " "))
			if q == "" {
				return fmt.Errorf("query must not be empty")
			}

			normMode := strings.ToLower(strings.TrimSpace(mode))
			searchMode := normMode
			rerank := false
			switch normMode {
			case "", "hybrid":
				normMode = "hybrid"
				searchMode = "hybrid"
			case "hybrid-rerank":
				searchMode = "hybrid"
				rerank = true
			case "bm25", "vector":
				searchMode = normMode
			default:
				return fmt.Errorf("invalid --mode %q (expected bm25|vector|hybrid|hybrid-rerank)", mode)
			}

			vaultRoot, err := core.DiscoverVault(opts.Vault)
			if err != nil {
				return err
			}

			kinds := []string{"entry"}
			if includeArtifacts {
				kinds = []string{"all"}
			}

			searcher := retrieval.NewSearcher(vaultRoot, nil, nil)
			res, err := searcher.Search(cmd.Context(), retrieval.SearchOptions{
				Query:           q,
				TopK:            topK,
				Mode:            searchMode,
				Rerank:          rerank,
				Kinds:           kinds,
				Types:           splitCSVFlags(types),
				Domains:         splitCSVFlags(domains),
				Scope:           scope,
				IncludeInactive: includeInactive,
			})
			if err != nil {
				return err
			}

			emitJSON := asJSON || opts.JSON || strings.EqualFold(strings.TrimSpace(format), "json")
			if emitJSON {
				hits := res.Hits
				if hits == nil {
					hits = []retrieval.Hit{}
				}
				warnings := res.Warnings
				if warnings == nil {
					warnings = []string{}
				}
				payload := map[string]any{
					"query":    q,
					"mode":     normMode,
					"total":    len(hits),
					"hits":     hits,
					"warnings": warnings,
					"timings":  res.Timings,
				}
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetEscapeHTML(false)
				enc.SetIndent("", "  ")
				return enc.Encode(payload)
			}

			out := cmd.OutOrStdout()
			if len(res.Hits) == 0 {
				fmt.Fprintf(out, "未找到匹配条目：%s\n", q)
			} else {
				for i, h := range res.Hits {
					tag := h.Type
					if tag == "" {
						tag = h.Kind
					}
					dom := ""
					if h.Domain != "" {
						dom = " · " + h.Domain
					}
					fmt.Fprintf(out, "%2d. [%s] %s (%s%s) score=%.4f\n", i+1, tag, h.Title, h.ID, dom, h.Score)
					if h.FilePath != "" {
						fmt.Fprintf(out, "    %s\n", h.FilePath)
					}
					if snip := strings.TrimSpace(strings.ReplaceAll(h.Snippet, "\n", " ")); snip != "" {
						fmt.Fprintf(out, "    %s\n", snip)
					}
				}
			}
			for _, w := range res.Warnings {
				fmt.Fprintf(cmd.ErrOrStderr(), "注意：%s\n", w)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&mode, "mode", "hybrid", "Search mode: bm25|vector|hybrid|hybrid-rerank")
	cmd.Flags().IntVar(&topK, "top-k", 10, "Maximum number of hits to return")
	cmd.Flags().StringSliceVar(&types, "type", nil, "Filter by entry type (repeatable or comma-separated)")
	cmd.Flags().StringSliceVar(&domains, "domain", nil, "Filter by domain (repeatable or comma-separated)")
	cmd.Flags().StringVar(&scope, "scope", "", "Filter by scope (e.g. personal, work)")
	cmd.Flags().BoolVar(&includeArtifacts, "include-artifacts", false, "Include indexed artifacts alongside vault entries")
	cmd.Flags().BoolVar(&includeInactive, "include-inactive", false, "Include superseded/outdated entries")
	cmd.Flags().StringVar(&format, "format", "text", "Output format: text|json")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit machine-readable JSON output")
	return cmd
}

func splitCSVFlags(values []string) []string {
	var out []string
	for _, raw := range values {
		for _, part := range strings.Split(raw, ",") {
			if s := strings.TrimSpace(part); s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}
