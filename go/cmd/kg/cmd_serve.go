package main

import (
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	"github.com/Zzhihon/knowledge-graph/go/internal/server"
)

func init() {
	RegisterSubcommand("serve", newServeCmd)
}

func newServeCmd(opts *RootOptions) *cobra.Command {
	var (
		host           string
		port           int
		legacyUpstream string
		staticDir      string
	)

	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Start the local HTTP/SSE API and Web UI server",
		RunE: func(cmd *cobra.Command, _ []string) error {
			vaultRoot, err := core.DiscoverVault(opts.Vault)
			if err != nil {
				return err
			}
			srv, err := server.New(server.Options{
				VaultRoot:      vaultRoot,
				Host:           host,
				Port:           port,
				StaticDir:      staticDir,
				LegacyUpstream: legacyUpstream,
			})
			if err != nil {
				return err
			}
			defer srv.Close()

			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			fmt.Fprintf(cmd.OutOrStdout(), "Knowledge Graph Go Server\n")
			fmt.Fprintf(cmd.OutOrStdout(), "  Vault:  %s\n", vaultRoot)
			fmt.Fprintf(cmd.OutOrStdout(), "  Listen: http://%s:%d\n", host, port)
			if legacyUpstream != "" {
				fmt.Fprintf(cmd.OutOrStdout(), "  Legacy: %s\n", legacyUpstream)
			}
			return srv.ListenAndServe(ctx)
		},
	}

	cmd.Flags().StringVar(&host, "host", "127.0.0.1", "Bind host (default 127.0.0.1)")
	cmd.Flags().IntVar(&port, "port", 8765, "Listen port")
	cmd.Flags().StringVar(&legacyUpstream, "legacy-upstream", "", "Optional legacy Python API base URL for non-core study/import endpoints")
	cmd.Flags().StringVar(&staticDir, "static-dir", "", "Override built frontend static directory (default <vault>/web/dist, fallback <vault>/agents/static)")
	return cmd
}
