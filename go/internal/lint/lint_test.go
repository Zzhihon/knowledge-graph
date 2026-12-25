package lint

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeLintFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}

func hasIssueCode(issues []Issue, relPath, code string) bool {
	for _, it := range issues {
		if (relPath == "" || it.Path == relPath) && it.Code == code {
			return true
		}
	}
	return false
}

func TestLintVaultCleanEntries(t *testing.T) {
	vault := t.TempDir()
	writeLintFile(t, vault, "01-Principles/ke-20261201-alpha.md", `---
id: ke-20261201-alpha
title: Alpha Principle
type: principle
domain:
  - architecture
status: validated
confidence: 0.9
related:
  - "[[ke-20261202-beta]]"
---

Clean body content with zero secrets.
`)
	writeLintFile(t, vault, "02-Patterns/ke-20261202-beta.md", `---
id: ke-20261202-beta
title: Beta Pattern
type: pattern
domain:
  - golang
status: draft
confidence: 0.75
---

References [[ke-20261201-alpha]].
`)

	rep, err := LintVault(vault, Options{})
	if err != nil {
		t.Fatalf("LintVault failed: %v", err)
	}
	if rep.Checked != 2 {
		t.Fatalf("checked=%d, want 2", rep.Checked)
	}
	if rep.Errors != 0 || rep.Warnings != 0 {
		t.Fatalf("expected clean report, got errors=%d warnings=%d issues=%+v", rep.Errors, rep.Warnings, rep.Issues)
	}
}

func TestLintVaultSchemaViolations(t *testing.T) {
	vault := t.TempDir()

	// 1. Unclosed YAML frontmatter
	writeLintFile(t, vault, "01-Principles/ke-bad-yaml.md", "---\nid: ke-bad-yaml\ntitle: Oops\n")

	// 2. Missing frontmatter
	writeLintFile(t, vault, "02-Patterns/ke-no-fm.md", "# Just markdown\n")

	// 3. Missing required fields + scalar domain + deprecated related_topics + invalid status/confidence
	writeLintFile(t, vault, "03-Debug/ke-schema.md", `---
id: ke-wrong-stem
domain: golang
related_topics:
  - old-link
status: bogus
confidence: "0.8"
related:
  - "[[ke-nonexistent]]"
supersedes: ke-missing-old
---

Body.
`)

	// 4. Duplicate IDs across two files
	writeLintFile(t, vault, "04-Architecture/ke-dup.md", `---
id: ke-dup
title: Dup One
type: architecture
domain: [architecture]
status: validated
---
One.
`)
	writeLintFile(t, vault, "05-Research/ke-dup.md", `---
id: ke-dup
title: Dup Two
type: research
domain: [architecture]
status: validated
---
Two.
`)

	rep, err := LintVault(vault, Options{})
	if err != nil {
		t.Fatalf("LintVault failed: %v", err)
	}
	if rep.Checked != 5 {
		t.Fatalf("checked=%d, want 5", rep.Checked)
	}

	wantCodes := []struct {
		path string
		code string
	}{
		{"01-Principles/ke-bad-yaml.md", "yaml_parse_error"},
		{"02-Patterns/ke-no-fm.md", "missing_frontmatter"},
		{"03-Debug/ke-schema.md", "missing_title"},
		{"03-Debug/ke-schema.md", "missing_type"},
		{"03-Debug/ke-schema.md", "id_filename_mismatch"},
		{"03-Debug/ke-schema.md", "scalar_domain"},
		{"03-Debug/ke-schema.md", "deprecated_related_topics"},
		{"03-Debug/ke-schema.md", "invalid_status"},
		{"03-Debug/ke-schema.md", "quoted_confidence"},
		{"03-Debug/ke-schema.md", "broken_related"},
		{"03-Debug/ke-schema.md", "broken_supersedes"},
		{"04-Architecture/ke-dup.md", "duplicate_id"},
		{"05-Research/ke-dup.md", "duplicate_id"},
	}
	for _, wc := range wantCodes {
		if !hasIssueCode(rep.Issues, wc.path, wc.code) {
			t.Errorf("missing expected issue (%s, %s); got issues=%+v", wc.path, wc.code, rep.Issues)
		}
	}
	if rep.Errors == 0 || rep.Warnings == 0 {
		t.Fatalf("expected both errors and warnings, got errors=%d warnings=%d", rep.Errors, rep.Warnings)
	}
}

func TestLintVaultScrubberSecretsAndCompanyDomains(t *testing.T) {
	vault := t.TempDir()
	writeLintFile(t, vault, ".kg/plane/artifacts.yaml", `
sensitive:
  internal_domains:
    - acme-corp.net
`)
	rawSecret := "sk-live-secretValue1234567890"
	writeLintFile(t, vault, "03-Debug/ke-20261225-leak.md", `---
id: ke-20261225-leak
title: Leak Test
type: debug
domain: [security]
status: draft
---

Token leaked: `+rawSecret+`
Company internal host: api.acme-corp.net
`)

	rep, err := LintVault(vault, Options{})
	if err != nil {
		t.Fatalf("LintVault failed: %v", err)
	}
	if !hasIssueCode(rep.Issues, "03-Debug/ke-20261225-leak.md", "secret_detected") {
		t.Fatalf("expected secret_detected issue, got %+v", rep.Issues)
	}
	if !hasIssueCode(rep.Issues, "03-Debug/ke-20261225-leak.md", "company_domain_detected") {
		t.Fatalf("expected company_domain_detected issue, got %+v", rep.Issues)
	}
	// Never echo raw secret in diagnostic messages.
	for _, it := range rep.Issues {
		if strings.Contains(it.Message, rawSecret) {
			t.Fatalf("lint issue leaked raw secret: %+v", it)
		}
	}
}
