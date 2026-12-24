package core

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRedactParity(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "known_api_key_prefixes",
			in:   "openai sk-abcdefghijklmnop aws AKIA1234567890ABCD github ghp_1234567890abcdefghij",
			want: "openai " + Mask + " aws " + Mask + " github " + Mask,
		},
		{
			name: "kv_and_chinese_password",
			in:   "GITHUB_TOKEN=supersecret123 密码：mySecret99",
			want: "GITHUB_TOKEN=" + Mask + " 密码：" + Mask,
		},
		{
			name: "bearer_token",
			in:   "Authorization: Bearer abcdef1234567890",
			want: "Authorization: Bearer " + Mask,
		},
		{
			name: "external_and_loopback_urls",
			in:   "ext https://example.com/a?x=1 local http://127.0.0.1:8765/api/x?token=abc",
			want: "ext " + LinkMask + " local http://127.0.0.1:8765/api/x?" + Mask,
		},
		{
			name: "file_path_not_masked_as_40char_secret",
			in:   "path /usr/local/share/something/very/deep/nested/file.txt ok",
			want: "path /usr/local/share/something/very/deep/nested/file.txt ok",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Redact(tc.in)
			if got != tc.want {
				t.Fatalf("Redact(%q)\n got: %q\nwant: %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestScannerAndScrubberParity(t *testing.T) {
	sc := NewScanner("corp.example-internal")
	input := "ip 10.20.30.40 pub 81.2.69.142 doc 192.0.2.1 dns 8.8.8.8 loop 127.0.0.1 ver v1.2.3.4 oid 10.0.0.1.2 host api.prod.internal custom db.corp.example-internal ex foo.example.internal key sk-AbCdEf1234567890 pw password: MyPassword123"
	hits := sc.Scan(input)

	kinds := make(map[string]int)
	for _, h := range hits {
		kinds[h.Kind]++
	}
	if kinds["private_ip"] != 1 {
		t.Fatalf("expected 1 private_ip, got %v (hits=%+v)", kinds, hits)
	}
	if kinds["public_ip"] != 1 {
		t.Fatalf("expected 1 public_ip, got %v (hits=%+v)", kinds, hits)
	}
	if kinds["internal_host"] != 2 {
		t.Fatalf("expected 2 internal_host (ignoring example.internal), got %v (hits=%+v)", kinds, hits)
	}
	if kinds["credential"] != 2 {
		t.Fatalf("expected 2 credentials, got %v (hits=%+v)", kinds, hits)
	}

	redacted := sc.Redact(input)
	for _, leaked := range []string{"10.20.30.40", "81.2.69.142", "api.prod.internal", "db.corp.example-internal", "sk-AbCdEf1234567890", "MyPassword123"} {
		if strings.Contains(redacted, leaked) {
			t.Errorf("Scanner.Redact leaked %q in %q", leaked, redacted)
		}
	}
	for _, kept := range []string{"192.0.2.1", "8.8.8.8", "127.0.0.1", "v1.2.3.4", "10.0.0.1.2", "foo.example.internal"} {
		if !strings.Contains(redacted, kept) {
			t.Errorf("Scanner.Redact over-masked %q in %q", kept, redacted)
		}
	}

	summary := SummarizeHits(hits, 3)
	if len(summary) != 4 {
		t.Fatalf("expected 4 summary groups, got %d", len(summary))
	}

	// Test Scrubber text, url, nested structure, and home path masking.
	scrubber := NewScrubber("intra.test")
	nested := map[string]any{
		"url":  "https://docs.python.org/3/library/sqlite3.html?q=1#top",
		"priv": "https://secret.intra.test/admin",
		"path": "/Users/alice/projects/app hex deadbeefdeadbeefdeadbeefdeadbeef",
	}
	scrubbed := scrubber.Scrub(nested, "").(map[string]any)
	if scrubbed["url"] != "https://docs.python.org/3/library/sqlite3.html?"+Mask+"#"+Mask {
		t.Errorf("unexpected scrubbed url: %v", scrubbed["url"])
	}
	if scrubbed["priv"] != LinkMask {
		t.Errorf("expected internal url masked as %q, got %v", LinkMask, scrubbed["priv"])
	}
	if scrubbed["path"] != "~/projects/app hex "+Mask {
		t.Errorf("unexpected scrubbed path: %v", scrubbed["path"])
	}

	// Test LoadInternalDomains from artifacts.yaml.
	tmp := t.TempDir()
	artDir := filepath.Join(tmp, ".kg", "plane")
	if err := os.MkdirAll(artDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(artDir, "artifacts.yaml"),
		[]byte("sensitive:\n  internal_domains:\n    - intra.test\n"),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	domains := LoadInternalDomains(tmp)
	if len(domains) != 1 || domains[0] != "intra.test" {
		t.Fatalf("LoadInternalDomains = %v, want [intra.test]", domains)
	}
	if reasons := CheckSensitiveContent("token=abc123456789 10.0.0.5", ScrubberFor(tmp)); len(reasons) < 2 {
		t.Fatalf("expected >=2 sensitive reasons, got %v", reasons)
	}
}

func TestVectorsLittleEndianParityAndCosine(t *testing.T) {
	vec := []float32{1.0, -2.5, 0.0, 3.25}
	blob, err := EncodeVector(vec)
	if err != nil {
		t.Fatalf("EncodeVector failed: %v", err)
	}
	if len(blob) != 16 {
		t.Fatalf("expected 16 bytes, got %d", len(blob))
	}

	// Verify exact little-endian IEEE 754 float32 bytes (numpy '<f4' wire layout).
	var expected bytes.Buffer
	for _, v := range vec {
		_ = binary.Write(&expected, binary.LittleEndian, v)
	}
	if !bytes.Equal(blob, expected.Bytes()) {
		t.Fatalf("blob mismatch: got %x, want %x", blob, expected.Bytes())
	}

	decoded, err := DecodeVectorDim(blob, 4)
	if err != nil {
		t.Fatalf("DecodeVectorDim failed: %v", err)
	}
	for i := range vec {
		if decoded[i] != vec[i] {
			t.Fatalf("decoded[%d] = %v, want %v", i, decoded[i], vec[i])
		}
	}
	if _, err := DecodeVectorDim(blob, 3); err == nil {
		t.Fatal("expected error on dimension mismatch")
	}
	if _, err := EncodeVector(nil); err == nil {
		t.Fatal("expected error on empty vector")
	}

	a := []float32{3, 4}
	b := []float32{6, 8}
	if got := CosineSimilarity(a, b); math.Abs(got-1.0) > 1e-6 {
		t.Fatalf("CosineSimilarity(a, b) = %v, want 1.0", got)
	}
	na, nb := Normalize(a), Normalize(b)
	if got := Dot(na, nb); math.Abs(got-1.0) > 1e-6 {
		t.Fatalf("Dot(norm(a), norm(b)) = %v, want 1.0", got)
	}
	if got := CosineSimilarity([]float32{0, 0}, a); got != 0 {
		t.Fatalf("zero vector cosine = %v, want 0", got)
	}
}

func TestFrontmatterAndWikilinks(t *testing.T) {
	md := `---
id: ke-20261224-go-sqlite-wal
title: Go SQLite WAL 并发读写
type: debug
domain: golang
tags: [sqlite, wal, golang]
status: Validated
confidence: 0.85
related:
  - "[[ke-20261105-goroutine-leak|泄漏排查]]"
source:
  type: agent-session
  date: 2026-12-24
  sessions: ["claude:abc123"]
created: 2026-12-24
updated: "2026-12-24"
---

正文引用 [[ke-20261220-vm-oom#根因|OOM]] 和 [[02-Patterns/ke-20261215-cilium.md]]。
行内代码 ` + "`[[not-a-link]]`" + ` 不应提取。

` + "```go" + `
// [[also-not-a-link]]
` + "```" + `
`
	doc, err := ParseDocument([]byte(md))
	if err != nil {
		t.Fatalf("ParseDocument failed: %v", err)
	}
	if !doc.HasFrontmatter {
		t.Fatal("expected HasFrontmatter=true")
	}
	if doc.Meta.ID != "ke-20261224-go-sqlite-wal" || doc.Meta.Type != "debug" || doc.Meta.Status != "validated" {
		t.Fatalf("unexpected meta: %+v", doc.Meta)
	}
	if len(doc.Meta.Domain) != 1 || doc.Meta.Domain[0] != "golang" {
		t.Fatalf("scalar domain not normalized to slice: %v", doc.Meta.Domain)
	}
	if doc.Meta.Confidence == nil || math.Abs(*doc.Meta.Confidence-0.85) > 1e-9 {
		t.Fatalf("unexpected confidence: %v", doc.Meta.Confidence)
	}
	if doc.Meta.Created != "2026-12-24" || doc.Meta.Source.Date != "2026-12-24" {
		t.Fatalf("unexpected dates: created=%q source.date=%q", doc.Meta.Created, doc.Meta.Source.Date)
	}
	if len(doc.Wikilinks) != 2 || doc.Wikilinks[0] != "ke-20261220-vm-oom" || doc.Wikilinks[1] != "ke-20261215-cilium" {
		t.Fatalf("unexpected wikilinks: %v", doc.Wikilinks)
	}

	links := ExtractEntryLinks(doc)
	if len(links) != 3 {
		t.Fatalf("expected 3 entry links (1 related + 2 wikilink), got %+v", links)
	}
	if links[0].Kind != "related" || links[0].Dst != "ke-20261105-goroutine-leak" {
		t.Fatalf("unexpected first link: %+v", links[0])
	}
}

func TestSQLiteOpenRWAndRO(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	missing := filepath.Join(tmp, "nope", "missing.db")

	if _, err := OpenRO(ctx, missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("OpenRO on missing file must return os.ErrNotExist, got %v", err)
	}
	if _, err := os.Stat(filepath.Dir(missing)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("OpenRO must never create parent directories")
	}

	dbPath := filepath.Join(tmp, "sub", "test.db")
	rw, err := OpenRW(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenRW failed: %v", err)
	}
	defer rw.Close()

	var journalMode string
	if err := rw.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil {
		t.Fatal(err)
	}
	if strings.ToLower(journalMode) != "wal" {
		t.Fatalf("expected journal_mode=wal, got %q", journalMode)
	}

	if err := WithImmediateTx(ctx, rw, func(ctx context.Context, conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, "CREATE TABLE kv (k TEXT PRIMARY KEY, v TEXT)"); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, "INSERT INTO kv(k, v) VALUES ('a', '1')")
		return err
	}); err != nil {
		t.Fatalf("WithImmediateTx failed: %v", err)
	}

	ro, err := OpenRO(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenRO failed: %v", err)
	}
	defer ro.Close()

	var val string
	if err := ro.QueryRowContext(ctx, "SELECT v FROM kv WHERE k = 'a'").Scan(&val); err != nil || val != "1" {
		t.Fatalf("OpenRO read failed: val=%q err=%v", val, err)
	}
	if _, err := ro.ExecContext(ctx, "INSERT INTO kv(k, v) VALUES ('b', '2')"); err == nil {
		t.Fatal("OpenRO must reject writes at SQLite engine level")
	}
}

func TestConfigLoadersAndVaultDiscovery(t *testing.T) {
	tmp := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmp, "config.yaml"), []byte(`
project:
  name: TestKG
domains:
  golang:
    label: Golang
agent:
  model_server: http://127.0.0.1:8790
`), 0o644); err != nil {
		t.Fatal(err)
	}

	discovered, err := DiscoverVault(tmp)
	if err != nil || discovered != tmp {
		t.Fatalf("DiscoverVault = %q, %v", discovered, err)
	}

	proj, err := LoadProjectConfig(tmp)
	if err != nil {
		t.Fatalf("LoadProjectConfig failed: %v", err)
	}
	if proj.Project.Name != "TestKG" || proj.Agent.ModelServer != "http://127.0.0.1:8790" {
		t.Fatalf("unexpected ProjectConfig: %+v", proj)
	}

	// Optional configs return clean defaults when absent.
	if pCfg, err := LoadPlaneConfig(tmp); err != nil || pCfg.Sessions.Days != 7 {
		t.Fatalf("LoadPlaneConfig default mismatch: %+v, %v", pCfg, err)
	}
	if eCfg, err := LoadEgressConfig(tmp); err != nil || eCfg.IntervalS != 60 {
		t.Fatalf("LoadEgressConfig default mismatch: %+v, %v", eCfg, err)
	}
	if sCfg, err := LoadServicesConfig(tmp); err != nil || sCfg.Ignore.FilterNoisy == nil || !*sCfg.Ignore.FilterNoisy {
		t.Fatalf("LoadServicesConfig default mismatch: %+v, %v", sCfg, err)
	}
	if rCfg, err := LoadRemoteConfig(tmp); err != nil || rCfg.Hosts == nil {
		t.Fatalf("LoadRemoteConfig default mismatch: %+v, %v", rCfg, err)
	}
	if aCfg, err := LoadArtifactsConfig(tmp); err != nil || aCfg.MaxBytes != 2_000_000 {
		t.Fatalf("LoadArtifactsConfig default mismatch: %+v, %v", aCfg, err)
	}
	if hCfg, err := LoadHealConfig(tmp); err != nil || hCfg.Actions.EgressPause != "suggest" {
		t.Fatalf("LoadHealConfig default mismatch: %+v, %v", hCfg, err)
	}
	if cCfg, err := LoadCaptureConfig(tmp); err != nil || cCfg.Budget.MaxPendingBatches != 2 {
		t.Fatalf("LoadCaptureConfig default mismatch: %+v, %v", cCfg, err)
	}
	if bCfg, err := LoadBoundariesConfig(tmp); err != nil || len(bCfg.Boundaries) != 0 {
		t.Fatalf("LoadBoundariesConfig default mismatch: %+v, %v", bCfg, err)
	}

	// Boundaries conflict detection.
	conflictYAML := []byte(`
boundaries:
  personal:
    roots:
      - /tmp/shared-dir
  work:
    roots:
      - /tmp/shared-dir
`)
	if _, err := ParseBoundariesConfig(conflictYAML, "test"); err == nil {
		t.Fatal("expected boundary conflict error for overlapping root")
	}
}

func TestTokenizeAndFTSQuery(t *testing.T) {
	AddTerms([]string{"前缀缓存", "argocd"})
	toks := Tokenize("ArgoCD 的 前缀缓存 为什么 失效了?")
	if len(toks) == 0 {
		t.Fatal("expected non-empty tokens")
	}
	joined := strings.Join(toks, " ")
	if !strings.Contains(joined, "argocd") || !strings.Contains(joined, "前缀缓存") {
		t.Fatalf("expected domain terms preserved, got %v", toks)
	}
	for _, sw := range []string{"的", "为什么"} {
		for _, tok := range toks {
			if tok == sw {
				t.Errorf("stop word %q should have been filtered out from %v", sw, toks)
			}
		}
	}

	q := BuildFTSQuery([]string{"sqlite", `foo"bar`, "sqlite", ""})
	want := `"sqlite" OR "foo""bar"`
	if q != want {
		t.Fatalf("BuildFTSQuery = %q, want %q", q, want)
	}
}
