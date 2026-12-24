package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func TestRootVersionAndSubcommandHooks(t *testing.T) {
	var out bytes.Buffer
	cmd := buildRootCmd()
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"version", "--json"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("version --json failed: %v", err)
	}
	var info versionInfo
	if err := json.Unmarshal(out.Bytes(), &info); err != nil {
		t.Fatalf("invalid json from version: %v (raw=%q)", err, out.String())
	}
	if info.Version == "" || info.GoVersion == "" {
		t.Fatalf("unexpected versionInfo: %+v", info)
	}

	// Verify planned stub subcommands exist and return helpful phase error.
	stubCmd := buildRootCmd()
	stubCmd.SetArgs([]string{"mcp"})
	err := stubCmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "Phase G1") {
		t.Fatalf("expected Phase G1 stub error for mcp, got: %v", err)
	}

	// Verify RegisterSubcommand overrides a planned slot cleanly.
	RegisterSubcommand("mcp", func(opts *RootOptions) *cobra.Command {
		return &cobra.Command{
			Use: "mcp",
			RunE: func(c *cobra.Command, _ []string) error {
				_, e := c.OutOrStdout().Write([]byte("custom-mcp:" + opts.Vault))
				return e
			},
		}
	})
	defer delete(registeredFactories, "mcp")

	var customOut bytes.Buffer
	overrideCmd := buildRootCmd()
	overrideCmd.SetOut(&customOut)
	overrideCmd.SetArgs([]string{"--vault", "/tmp/v", "mcp"})
	if err := overrideCmd.Execute(); err != nil {
		t.Fatalf("overridden mcp command failed: %v", err)
	}
	if customOut.String() != "custom-mcp:/tmp/v" {
		t.Fatalf("got %q, want %q", customOut.String(), "custom-mcp:/tmp/v")
	}
}
