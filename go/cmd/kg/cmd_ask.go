package main

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Zzhihon/knowledge-graph/go/internal/ask"
	"github.com/Zzhihon/knowledge-graph/go/internal/core"
)

func init() {
	RegisterSubcommand("ask", newAskCmd)
}

func newAskCmd(opts *RootOptions) *cobra.Command {
	var (
		topK       int
		domain     string
		noGraph    bool
		noFallback bool
	)

	cmd := &cobra.Command{
		Use:   "ask <question>",
		Short: "RAG question-answering streamed over the local vault",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			question := strings.TrimSpace(strings.Join(args, " "))
			if question == "" {
				return fmt.Errorf("question must not be empty")
			}
			vaultRoot, err := core.DiscoverVault(opts.Vault)
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			errOut := cmd.ErrOrStderr()
			printedToken := false
			var sources []ask.Source

			emit := func(ev ask.Event) error {
				switch ev.Type {
				case "status":
					if msg, ok := ev.Data["message"].(string); ok && msg != "" {
						fmt.Fprintln(errOut, msg)
					}
				case "token":
					if txt, ok := ev.Data["text"].(string); ok {
						fmt.Fprint(out, txt)
						printedToken = true
					}
				case "sources":
					if raw, ok := ev.Data["sources"].([]ask.Source); ok {
						sources = raw
					}
				case "ingested":
					if eid, ok := ev.Data["entry_id"].(string); ok && eid != "" {
						fmt.Fprintf(errOut, "\n已自动创建知识条目: %s\n", eid)
					}
				case "error":
					if msg, ok := ev.Data["message"].(string); ok && msg != "" {
						fmt.Fprintf(errOut, "\n错误: %s\n", msg)
					}
				}
				return nil
			}

			if err := ask.AskStream(cmd.Context(), ask.Options{
				VaultRoot:      vaultRoot,
				Question:       question,
				TopK:           topK,
				Domain:         domain,
				UseGraph:       !noGraph,
				EnableFallback: !noFallback,
			}, emit); err != nil {
				return err
			}

			if printedToken {
				fmt.Fprintln(out)
			}
			if len(sources) > 0 {
				fmt.Fprintln(errOut, "\n来源条目:")
				for i, src := range sources {
					fmt.Fprintf(errOut, "  %d. [%s] %s (%s, score=%.4f)\n", i+1, src.ID, src.Title, src.Domain, src.Score)
				}
			}
			return nil
		},
	}

	cmd.Flags().IntVar(&topK, "top-k", 5, "Number of entries to retrieve")
	cmd.Flags().StringVar(&domain, "domain", "", "Optional domain filter")
	cmd.Flags().BoolVar(&noGraph, "no-graph", false, "Disable 1-hop graph neighbor augmentation")
	cmd.Flags().BoolVar(&noFallback, "no-fallback", false, "Disable fallback LLM answer when vault has no hits")
	return cmd
}
