package main

import (
	"fmt"
	"sort"

	"github.com/spf13/cobra"
)

// RootOptions holds shared persistent CLI flags passed to registered subcommands.
type RootOptions struct {
	Vault string
	JSON  bool
}

// CommandFactory constructs a Cobra subcommand bound to RootOptions.
type CommandFactory func(opts *RootOptions) *cobra.Command

type stubSpec struct {
	name  string
	short string
	phase string
}

// Canonical subcommand slots reserved for Phases G1–G4 so parallel workers can
// register implementations in dedicated files (`cmd_mcp.go`, `cmd_plane.go`,
// `cmd_server.go`, etc.) via RegisterSubcommand without merge conflicts.
var plannedSubcommands = []stubSpec{
	{name: "mcp", short: "MCP server and session-start brief (Phase G1)", phase: "G1"},
	{name: "prompt-hints", short: "Fast prompt context hints hook (Phase G1)", phase: "G1"},
	{name: "plane", short: "Local control plane collectors, rules, and notify (Phase G2)", phase: "G2"},
	{name: "serve", short: "Local HTTP/SSE API and web UI server (Phase G3)", phase: "G3"},
	{name: "index", short: "Build and inspect vault.db retrieval & link index (Phase G3)", phase: "G3"},
	{name: "capture", short: "Scan agent sessions into capture inbox (Phase G3)", phase: "G3"},
	{name: "brief", short: "Collect daily brief inputs (Phase G3)", phase: "G3"},
	{name: "ask", short: "RAG Q&A streaming over local vault (Phase G3)", phase: "G3"},
	{name: "memory", short: "Atomic operational memory operations (Phase G4)", phase: "G4"},
}

var registeredFactories = map[string]CommandFactory{}

// RegisterSubcommand registers (or overrides a placeholder stub for) a top-level
// CLI subcommand. Intended to be called from package-level init() in feature files.
func RegisterSubcommand(name string, factory CommandFactory) {
	if name == "" || factory == nil {
		return
	}
	registeredFactories[name] = factory
}

func attachSubcommands(root *cobra.Command, opts *RootOptions) {
	attached := make(map[string]struct{}, len(plannedSubcommands)+len(registeredFactories))

	for _, spec := range plannedSubcommands {
		if factory, ok := registeredFactories[spec.name]; ok {
			root.AddCommand(factory(opts))
		} else {
			root.AddCommand(newStubCommand(spec))
		}
		attached[spec.name] = struct{}{}
	}

	// Attach any additional subcommands registered outside the planned list, deterministically.
	var extras []string
	for name := range registeredFactories {
		if _, ok := attached[name]; !ok {
			extras = append(extras, name)
		}
	}
	sort.Strings(extras)
	for _, name := range extras {
		root.AddCommand(registeredFactories[name](opts))
	}
}

func newStubCommand(spec stubSpec) *cobra.Command {
	return &cobra.Command{
		Use:   spec.name,
		Short: spec.short,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return fmt.Errorf(
				"subcommand %q is scheduled for Phase %s and not yet wired into this Go binary; use Python `kg %s` until cutover",
				spec.name, spec.phase, spec.name,
			)
		},
	}
}
