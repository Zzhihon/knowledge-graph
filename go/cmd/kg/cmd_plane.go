package main

import (
	"github.com/spf13/cobra"

	planecli "github.com/Zzhihon/knowledge-graph/go/internal/plane"
)

func init() {
	RegisterSubcommand("plane", func(opts *RootOptions) *cobra.Command {
		return planecli.NewCommand(&opts.Vault, &opts.JSON)
	})
}
