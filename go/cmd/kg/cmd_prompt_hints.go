package main

import (
	"context"
	"time"

	"github.com/spf13/cobra"

	"github.com/Zzhihon/knowledge-graph/go/internal/mcp"
)

func init() {
	RegisterSubcommand("prompt-hints", newPromptHintsCmd)
}

func newPromptHintsCmd(opts *RootOptions) *cobra.Command {
	var (
		cwd      string
		memDB    string
		cacheDir string
	)

	cmd := &cobra.Command{
		Use:   "prompt-hints",
		Short: "Fast local UserPromptSubmit hook over vault.db and memory.db (OpenRO)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			parentCtx := cmd.Context()
			if parentCtx == nil {
				parentCtx = context.Background()
			}
			ctx, cancel := context.WithTimeout(parentCtx, 2*time.Second)
			defer cancel()
			mcp.RunPromptHints(ctx, mcp.PromptHintsOptions{
				Vault:    opts.Vault,
				MemoryDB: memDB,
				CWD:      cwd,
				CacheDir: cacheDir,
			}, cmd.InOrStdin(), cmd.OutOrStdout())
			return nil
		},
	}

	cmd.Flags().StringVar(&cwd, "cwd", "", "Optional workspace directory for boundary-isolated memory hints")
	cmd.Flags().StringVar(&memDB, "memory-db", "", "Memory DB path (default <vault>/.kg/memory/memory.db)")
	cmd.Flags().StringVar(&cacheDir, "cache-dir", "", "Session marker cache dir (overrides KG_PROMPT_HINTS_CACHE_DIR)")
	return cmd
}
