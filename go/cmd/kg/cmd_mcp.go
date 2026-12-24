package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	"github.com/Zzhihon/knowledge-graph/go/internal/mcp"
)

func init() {
	RegisterSubcommand("mcp", newMCPCmd)
}

func newMCPCmd(opts *RootOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Dual-profile MCP server, UDS daemon multiplexer, and SessionStart brief",
	}

	cmd.AddCommand(
		newMCPServeCmd(opts),
		newMCPDaemonCmd(opts),
		newMCPBriefCmd(opts),
		newMCPToolsCmd(),
	)
	return cmd
}

func newMCPServeCmd(opts *RootOptions) *cobra.Command {
	var (
		profile string
		dbPath  string
		memDB   string
		cwd     string
		socket  string
		direct  bool
	)

	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Serve MCP JSON-RPC 2.0 over stdio (via shared UDS daemon or --direct)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := mcp.ValidateProfile(profile); err != nil {
				return err
			}
			vaultRoot, err := core.DiscoverVault(opts.Vault)
			if err != nil {
				return err
			}
			pinnedCWD := strings.TrimSpace(cwd)
			if pinnedCWD == "" {
				pinnedCWD = strings.TrimSpace(os.Getenv("KG_WORKSPACE_CWD"))
			}

			parentCtx := cmd.Context()
			if parentCtx == nil {
				parentCtx = context.Background()
			}
			ctx, stop := signal.NotifyContext(parentCtx, syscall.SIGTERM, syscall.SIGINT)
			defer stop()

			return mcp.ServeStdio(ctx, mcp.ShimConfig{
				Profile:    profile,
				Vault:      vaultRoot,
				StateDB:    dbPath,
				MemoryDB:   memDB,
				CWD:        pinnedCWD,
				SocketPath: socket,
				Direct:     direct,
			}, cmd.InOrStdin(), cmd.OutOrStdout())
		},
	}

	cmd.Flags().StringVar(&profile, "profile", mcp.ProfileReadonly, "MCP profile: readonly (kg) or memory (kg-memory)")
	cmd.Flags().StringVar(&dbPath, "db", "", "State DB path (default <vault>/.kg/plane/state.db)")
	cmd.Flags().StringVar(&memDB, "memory-db", "", "Memory DB path (default <vault>/.kg/memory/memory.db)")
	cmd.Flags().StringVar(&cwd, "cwd", "", "Pin workspace cwd for trust boundary isolation (overrides KG_WORKSPACE_CWD)")
	cmd.Flags().StringVar(&socket, "socket", "", "Unix domain socket path (default <vault>/.kg/run/mcp.sock)")
	cmd.Flags().BoolVar(&direct, "direct", false, "Run in-process without UDS daemon multiplexing")
	return cmd
}

func newMCPDaemonCmd(opts *RootOptions) *cobra.Command {
	var (
		socket      string
		idleTimeout time.Duration
		dbPath      string
		memDB       string
	)

	cmd := &cobra.Command{
		Use:   "daemon",
		Short: "Run shared Unix Domain Socket MCP multiplexing daemon",
		RunE: func(cmd *cobra.Command, _ []string) error {
			vaultRoot, err := core.DiscoverVault(opts.Vault)
			if err != nil {
				return err
			}
			d, err := mcp.StartDaemon(mcp.DaemonConfig{
				Vault:       vaultRoot,
				StateDB:     dbPath,
				MemoryDB:    memDB,
				SocketPath:  socket,
				IdleTimeout: idleTimeout,
			})
			if err != nil {
				if errors.Is(err, mcp.ErrDaemonAlreadyRunning) {
					return nil
				}
				return err
			}
			parentCtx := cmd.Context()
			if parentCtx == nil {
				parentCtx = context.Background()
			}
			ctx, stop := signal.NotifyContext(parentCtx, syscall.SIGTERM, syscall.SIGINT)
			defer stop()
			return d.Serve(ctx)
		},
	}

	cmd.Flags().StringVar(&socket, "socket", "", "Unix domain socket path (default <vault>/.kg/run/mcp.sock)")
	cmd.Flags().DurationVar(&idleTimeout, "idle-timeout", mcp.DefaultDaemonIdleTimeout, "Exit gracefully after being idle with 0 connections (0 disables)")
	cmd.Flags().StringVar(&dbPath, "db", "", "State DB path (default <vault>/.kg/plane/state.db)")
	cmd.Flags().StringVar(&memDB, "memory-db", "", "Memory DB path (default <vault>/.kg/memory/memory.db)")
	return cmd
}

func newMCPBriefCmd(opts *RootOptions) *cobra.Command {
	var (
		cwd      string
		boundary string
		harness  string
		dbPath   string
		memDB    string
	)

	cmd := &cobra.Command{
		Use:   "brief",
		Short: "Emit budgeted SessionStart L0 memory + project status brief",
		RunE: func(cmd *cobra.Command, _ []string) error {
			// A SessionStart hook must never block or fail the host session.
			if harness != "" && harness != "agy" && harness != "codex" && harness != "claude" {
				return fmt.Errorf("未知的 harness：%q（可选 agy / codex / claude）", harness)
			}
			text := ""
			vaultRoot, err := core.DiscoverVault(opts.Vault)
			if err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "kg mcp brief 失败：%v\n", err)
			} else {
				dir := strings.TrimSpace(cwd)
				if dir == "" && harness != "" && !stdinIsTTY(cmd) {
					dir = mcp.ParseHarnessCWD(harness, cmd.InOrStdin())
				}
				if dir == "" {
					if wd, wdErr := os.Getwd(); wdErr == nil {
						dir = wd
					}
				}
				parentCtx := cmd.Context()
				if parentCtx == nil {
					parentCtx = context.Background()
				}
				ctx, cancel := context.WithTimeout(parentCtx, 5*time.Second)
				defer cancel()
				text = mcp.RunBrief(ctx, mcp.BriefOptions{
					Vault:    vaultRoot,
					StateDB:  dbPath,
					MemoryDB: memDB,
					CWD:      dir,
					Boundary: boundary,
				})
			}

			formatted, fmtErr := mcp.FormatHarnessBrief(harness, text)
			if fmtErr != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "kg mcp brief 格式化失败：%v\n", fmtErr)
				return nil
			}
			if formatted != "" {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), formatted)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&cwd, "cwd", "", "Session working directory (defaults to hook stdin or current dir)")
	cmd.Flags().StringVar(&boundary, "boundary", "", "Optional explicit trust boundary name")
	cmd.Flags().StringVar(&harness, "harness", "", "Client SessionStart protocol: agy, codex, or claude")
	cmd.Flags().StringVar(&dbPath, "db", "", "State DB path (default <vault>/.kg/plane/state.db)")
	cmd.Flags().StringVar(&memDB, "memory-db", "", "Memory DB path (default <vault>/.kg/memory/memory.db)")
	return cmd
}

func newMCPToolsCmd() *cobra.Command {
	var profile string

	cmd := &cobra.Command{
		Use:   "tools",
		Short: "List tool names exposed by a profile",
		RunE: func(cmd *cobra.Command, _ []string) error {
			names, err := mcp.ToolNamesForProfile(profile)
			if err != nil {
				return err
			}
			for _, name := range names {
				if _, err := fmt.Fprintln(cmd.OutOrStdout(), name); err != nil {
					return err
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&profile, "profile", mcp.ProfileReadonly, "Profile to inspect: readonly or memory")
	return cmd
}

func stdinIsTTY(cmd *cobra.Command) bool {
	f, ok := cmd.InOrStdin().(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}
