package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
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

	// All 9 planned subcommands (Phases G1–G4, including `memory`) are now wired!
	for _, spec := range plannedSubcommands {
		if _, ok := registeredFactories[spec.name]; !ok {
			t.Errorf("planned subcommand %q (Phase %s) is not registered", spec.name, spec.phase)
		}
	}

	// Verify stub helper still emits helpful phase error for unregistered slots.
	stub := newStubCommand(stubSpec{name: "future-cmd", short: "test stub", phase: "G9"})
	err := stub.Execute()
	if err == nil || !strings.Contains(err.Error(), "Phase G9") {
		t.Fatalf("expected Phase G9 stub error, got: %v", err)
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

func runKGCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	cmd := buildRootCmd()
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func TestMemoryCLILifecycleAndAutoloop(t *testing.T) {
	tmp := t.TempDir()
	vault := filepath.Join(tmp, "vault")
	personalRoot := filepath.Join(tmp, "personal")
	repoDir := filepath.Join(personalRoot, "demo-repo")
	workRoot := filepath.Join(tmp, "work")
	workRepo := filepath.Join(workRoot, "corp-app")
	for _, d := range []string{vault, repoDir, workRepo} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	bndDir := filepath.Join(vault, ".kg", "memory")
	if err := os.MkdirAll(bndDir, 0o755); err != nil {
		t.Fatalf("mkdir boundaries dir: %v", err)
	}
	bndYAML := "boundaries:\n" +
		"  personal:\n" +
		"    exportable: true\n" +
		"    allow_write: true\n" +
		"    allow_l0: true\n" +
		"    roots:\n" +
		"      - path: " + personalRoot + "\n" +
		"        container: true\n" +
		"  work:\n" +
		"    exportable: false\n" +
		"    allow_write: true\n" +
		"    allow_l0: true\n" +
		"    roots:\n" +
		"      - path: " + workRoot + "\n" +
		"        container: true\n" +
		"deny: []\n"
	if err := os.WriteFile(filepath.Join(bndDir, "boundaries.yaml"), []byte(bndYAML), 0o644); err != nil {
		t.Fatalf("write boundaries.yaml: %v", err)
	}

	// 1. Empty status, worker --autoloop, dream --autoloop do NOT create memory.db!
	out, err := runKGCLI(t, "--vault", vault, "memory", "status", "--json")
	if err != nil {
		t.Fatalf("memory status failed: %v (%s)", err, out)
	}
	var st map[string]any
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		t.Fatalf("parse status json: %v (%s)", err, out)
	}
	if st["db_exists"] != false {
		t.Fatalf("expected db_exists=false on fresh vault, got %v", st["db_exists"])
	}

	wOut, err := runKGCLI(t, "--vault", vault, "memory", "worker", "--once", "--autoloop")
	if err != nil {
		t.Fatalf("memory worker --autoloop failed: %v (%s)", err, wOut)
	}
	if !strings.HasPrefix(strings.TrimSpace(wOut), "没事可做：") {
		t.Fatalf("expected worker no-op autoloop receipt, got %q", wOut)
	}

	dOut, err := runKGCLI(t, "--vault", vault, "memory", "dream", "--autoloop")
	if err != nil {
		t.Fatalf("memory dream --autoloop failed: %v (%s)", err, dOut)
	}
	if strings.TrimSpace(dOut) != "没事可做：本次 Dreaming 未发现待降级、冲突、晋升或技能草案" {
		t.Fatalf("unexpected dream no-op receipt: %q", dOut)
	}
	if _, statErr := os.Stat(filepath.Join(bndDir, "memory.db")); statErr == nil {
		t.Fatalf("read-only status/worker/dream must not create memory.db")
	}

	// 2. Propose -> list -> confirm --l0 -> recall -> suppress -> restore -> forget --hard
	pOut, err := runKGCLI(t, "--vault", vault, "memory", "propose",
		"--kind", "rule", "--content", "合并 PR 前必须运行远端 Go 测试",
		"--cwd", repoDir, "--evidence", "ke-20261225-go", "--json")
	if err != nil {
		t.Fatalf("memory propose failed: %v (%s)", err, pOut)
	}
	var proposed map[string]any
	if err := json.Unmarshal([]byte(pOut), &proposed); err != nil {
		t.Fatalf("parse propose json: %v", err)
	}
	memID, _ := proposed["id"].(string)
	if memID == "" || proposed["status"] != "candidate" || proposed["tier"] != "L1" {
		t.Fatalf("unexpected proposed record: %+v", proposed)
	}

	lOut, err := runKGCLI(t, "--vault", vault, "memory", "list", "--status", "candidate", "--scope", "project:demo-repo", "--json")
	if err != nil {
		t.Fatalf("memory list failed: %v (%s)", err, lOut)
	}
	var listed []map[string]any
	if err := json.Unmarshal([]byte(lOut), &listed); err != nil || len(listed) != 1 {
		t.Fatalf("expected 1 candidate in list, got err=%v len=%d raw=%s", err, len(listed), lOut)
	}

	cOut, err := runKGCLI(t, "--vault", vault, "memory", "confirm", memID, "--l0", "--json")
	if err != nil {
		t.Fatalf("memory confirm failed: %v (%s)", err, cOut)
	}
	var confirmed map[string]any
	if err := json.Unmarshal([]byte(cOut), &confirmed); err != nil || confirmed["status"] != "active" || confirmed["tier"] != "L0" {
		t.Fatalf("unexpected confirm response: %s", cOut)
	}

	rOut, err := runKGCLI(t, "--vault", vault, "memory", "recall", "远端", "--cwd", repoDir, "--json")
	if err != nil {
		t.Fatalf("memory recall failed: %v (%s)", err, rOut)
	}
	var hits []map[string]any
	if err := json.Unmarshal([]byte(rOut), &hits); err != nil || len(hits) != 1 {
		t.Fatalf("expected 1 recall hit, got err=%v len=%d raw=%s", err, len(hits), rOut)
	}

	// Cross-boundary recall returns empty.
	wrOut, err := runKGCLI(t, "--vault", vault, "memory", "recall", "远端", "--cwd", workRepo, "--json")
	if err != nil {
		t.Fatalf("work recall failed: %v", err)
	}
	var workHits []map[string]any
	if err := json.Unmarshal([]byte(wrOut), &workHits); err != nil || len(workHits) != 0 {
		t.Fatalf("expected 0 work recall hits, got %s", wrOut)
	}

	// Suppress (soft) -> restore -> forget --hard
	sOut, err := runKGCLI(t, "--vault", vault, "memory", "suppress", memID, "--reason", "暂缓", "--json")
	if err != nil {
		t.Fatalf("memory suppress failed: %v (%s)", err, sOut)
	}
	var suppressed map[string]any
	if err := json.Unmarshal([]byte(sOut), &suppressed); err != nil || suppressed["status"] != "suppressed" {
		t.Fatalf("unexpected suppress output: %s", sOut)
	}

	rstOut, err := runKGCLI(t, "--vault", vault, "memory", "restore", memID, "--json")
	if err != nil {
		t.Fatalf("memory restore failed: %v (%s)", err, rstOut)
	}
	var restored map[string]any
	if err := json.Unmarshal([]byte(rstOut), &restored); err != nil || restored["status"] != "active" {
		t.Fatalf("unexpected restore output: %s", rstOut)
	}

	fOut, err := runKGCLI(t, "--vault", vault, "memory", "forget", memID, "--hard", "--reason", "作废", "--json")
	if err != nil {
		t.Fatalf("memory forget --hard failed: %v (%s)", err, fOut)
	}
	var forgotten map[string]any
	if err := json.Unmarshal([]byte(fOut), &forgotten); err != nil || forgotten["status"] != "tombstoned" {
		t.Fatalf("unexpected forget output: %s", fOut)
	}

	// Status & jobs JSON work cleanly after mutations.
	stOut2, err := runKGCLI(t, "--vault", vault, "memory", "status", "--json")
	if err != nil {
		t.Fatalf("memory status after mutations failed: %v", err)
	}
	if !strings.Contains(stOut2, `"tombstoned": 1`) {
		t.Fatalf("expected tombstoned count=1 in status: %s", stOut2)
	}
	jOut, err := runKGCLI(t, "--vault", vault, "memory", "jobs", "--json")
	if err != nil {
		t.Fatalf("memory jobs failed: %v (%s)", err, jOut)
	}
	if strings.TrimSpace(jOut) != "[]" {
		t.Fatalf("expected empty jobs array, got %s", jOut)
	}
}
