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
	// Use "memory" (Phase G4) so parallel Phase G1/G2/G3 registrations do not conflict.
	stubCmd := buildRootCmd()
	stubCmd.SetArgs([]string{"memory"})
	err := stubCmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "Phase G4") {
		t.Fatalf("expected Phase G4 stub error for memory, got: %v", err)
	}

	// Verify RegisterSubcommand overrides a planned slot cleanly.
	prevFactory, hadPrev := registeredFactories["memory"]
	RegisterSubcommand("memory", func(opts *RootOptions) *cobra.Command {
		return &cobra.Command{
			Use: "memory",
			RunE: func(c *cobra.Command, _ []string) error {
				_, e := c.OutOrStdout().Write([]byte("custom-memory:" + opts.Vault))
				return e
			},
		}
	})
	defer func() {
		if hadPrev {
			registeredFactories["memory"] = prevFactory
		} else {
			delete(registeredFactories, "memory")
		}
	}()

	var customOut bytes.Buffer
	overrideCmd := buildRootCmd()
	overrideCmd.SetOut(&customOut)
	overrideCmd.SetArgs([]string{"--vault", "/tmp/v", "memory"})
	if err := overrideCmd.Execute(); err != nil {
		t.Fatalf("overridden memory command failed: %v", err)
	}
	if customOut.String() != "custom-memory:/tmp/v" {
		t.Fatalf("got %q, want %q", customOut.String(), "custom-memory:/tmp/v")
	}
}

func TestMCPAndPromptHintsCLIRegistration(t *testing.T) {
	// `kg mcp tools` lists all 10 readonly tools.
	var roOut bytes.Buffer
	roCmd := buildRootCmd()
	roCmd.SetOut(&roOut)
	roCmd.SetErr(&roOut)
	roCmd.SetArgs([]string{"mcp", "tools", "--profile", "readonly"})
	if err := roCmd.Execute(); err != nil {
		t.Fatalf("mcp tools readonly failed: %v", err)
	}
	roLines := strings.Fields(roOut.String())
	if len(roLines) != 10 {
		t.Fatalf("expected 10 readonly tools, got %d: %v", len(roLines), roLines)
	}

	// `kg mcp tools --profile memory` lists only memory_propose & memory_forget.
	var memOut bytes.Buffer
	memCmd := buildRootCmd()
	memCmd.SetOut(&memOut)
	memCmd.SetErr(&memOut)
	memCmd.SetArgs([]string{"mcp", "tools", "--profile", "memory"})
	if err := memCmd.Execute(); err != nil {
		t.Fatalf("mcp tools memory failed: %v", err)
	}
	memLines := strings.Fields(memOut.String())
	if len(memLines) != 2 || memLines[0] != "memory_propose" || memLines[1] != "memory_forget" {
		t.Fatalf("unexpected memory tools: %v", memLines)
	}

	// `kg mcp brief --harness agy` never fails even on missing vault; emits `{}`.
	var briefOut, briefErr bytes.Buffer
	briefCmd := buildRootCmd()
	briefCmd.SetOut(&briefOut)
	briefCmd.SetErr(&briefErr)
	briefCmd.SetIn(strings.NewReader(`{"workspacePaths":["/tmp/unknown-dir"]}`))
	briefCmd.SetArgs([]string{"--vault", t.TempDir(), "mcp", "brief", "--harness", "agy"})
	if err := briefCmd.Execute(); err != nil {
		t.Fatalf("mcp brief --harness agy failed: %v", err)
	}
	if strings.TrimSpace(briefOut.String()) != "{}" {
		t.Fatalf("expected '{}' for empty agy brief, got %q", briefOut.String())
	}

	// `kg prompt-hints` exits silently with code 0 on malformed stdin.
	var hintsOut, hintsErr bytes.Buffer
	hintsCmd := buildRootCmd()
	hintsCmd.SetOut(&hintsOut)
	hintsCmd.SetErr(&hintsErr)
	hintsCmd.SetIn(strings.NewReader("{invalid"))
	hintsCmd.SetArgs([]string{"--vault", t.TempDir(), "prompt-hints", "--cache-dir", t.TempDir()})
	if err := hintsCmd.Execute(); err != nil {
		t.Fatalf("prompt-hints failed on invalid stdin: %v", err)
	}
	if hintsOut.Len() != 0 || hintsErr.Len() != 0 {
		t.Fatalf("expected silent exit on invalid stdin, got out=%q err=%q", hintsOut.String(), hintsErr.String())
	}
}
