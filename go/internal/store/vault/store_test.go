package vault

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
)

func TestVaultChunksArtifactsLinksAndFTS5(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "vault.db")

	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer st.Close()

	n, err := st.ReplaceChunks(ctx, []Chunk{
		{
			ChunkID:    "ke-1#0",
			EntryID:    "ke-1",
			Path:       "03-Debug/ke-1.md",
			Title:      "SQLite WAL 排查",
			Type:       "debug",
			Domain:     []string{"databases", "golang"},
			Status:     "validated",
			Confidence: 0.9,
			Scope:      "personal",
			BoardDir:   "03-Debug",
			Body:       "WAL mode avoids reader blocking",
			Text:       "SQLite WAL mode avoids reader blocking",
			Tokens:     "sqlite wal mode reader blocking",
			Vector:     []float32{1, 0, 0},
		},
		{
			ChunkID:    "ke-2#0",
			EntryID:    "ke-2",
			Path:       "02-Patterns/ke-2.md",
			Title:      "旧方案",
			Type:       "pattern",
			Domain:     []string{"golang"},
			Status:     "superseded",
			Confidence: 0.5,
			Scope:      "personal",
			BoardDir:   "02-Patterns",
			Body:       "SQLite rollback journal",
			Text:       "SQLite rollback journal",
			Tokens:     "sqlite rollback journal",
			Vector:     []float32{0, 1, 0},
		},
	})
	if err != nil || n != 2 {
		t.Fatalf("ReplaceChunks = (%d, %v)", n, err)
	}

	// Default BM25 filters out superseded chunks.
	hits, err := st.BM25Chunks(ctx, []string{"sqlite"}, 10, ChunkFilter{})
	if err != nil || len(hits) != 1 || hits[0].ChunkID != "ke-1#0" {
		t.Fatalf("BM25Chunks active = %+v, %v", hits, err)
	}
	allHits, err := st.BM25Chunks(ctx, []string{"sqlite"}, 10, ChunkFilter{IncludeInactive: true})
	if err != nil || len(allHits) != 2 {
		t.Fatalf("BM25Chunks includeInactive = %+v, %v", allHits, err)
	}

	// Vector search ranks ke-1 first for [1, 0, 0].
	vHits, err := st.VectorSearchChunks(ctx, []float32{0.9, 0.1, 0}, 5, ChunkFilter{IncludeInactive: true})
	if err != nil || len(vHits) != 2 || vHits[0].Chunk.ChunkID != "ke-1#0" {
		t.Fatalf("VectorSearchChunks = %+v, %v", vHits, err)
	}

	// Artifacts table + FTS5.
	artCount, err := st.ReplaceArtifacts(ctx, []ArtifactChunk{
		{
			ChunkID: "art-1#0",
			EntryID: "artifact:local:a1",
			Path:    "/tmp/a1.html",
			Title:   "CCHP Architecture Diagram",
			Tokens:  "cchp architecture diagram",
			Project: "cchp-k8s-ops",
			Vector:  []float32{0.5, 0.5, 0},
		},
	})
	if err != nil || artCount != 1 {
		t.Fatalf("ReplaceArtifacts = (%d, %v)", artCount, err)
	}
	aHits, err := st.BM25Artifacts(ctx, []string{"cchp"}, 5)
	if err != nil || len(aHits) != 1 || aHits[0].ChunkID != "art-1#0" {
		t.Fatalf("BM25Artifacts = %+v, %v", aHits, err)
	}

	// Frozen entry_links table: outgoing, incoming backlinks, update, delete.
	linkCount, err := st.ReplaceEntryLinks(ctx, []EntryLink{
		{Src: "ke-1", Dst: "ke-2", Kind: "wikilink"},
		{Src: "ke-1", Dst: "ke-3", Kind: "related"},
		{Src: "ke-4", Dst: "ke-2", Kind: ""},
	})
	if err != nil || linkCount != 3 {
		t.Fatalf("ReplaceEntryLinks = (%d, %v)", linkCount, err)
	}
	outLinks, err := st.OutgoingLinks(ctx, "ke-1")
	if err != nil || len(outLinks) != 2 {
		t.Fatalf("OutgoingLinks = %+v, %v", outLinks, err)
	}
	inLinks, err := st.IncomingLinks(ctx, "ke-2")
	if err != nil || len(inLinks) != 2 {
		t.Fatalf("IncomingLinks = %+v, %v", inLinks, err)
	}
	if err := st.UpdateEntryLinksForSrc(ctx, "ke-1", []EntryLink{{Dst: "ke-9", Kind: "wikilink"}}); err != nil {
		t.Fatal(err)
	}
	outAfter, err := st.OutgoingLinks(ctx, "ke-1")
	if err != nil || len(outAfter) != 1 || outAfter[0].Dst != "ke-9" {
		t.Fatalf("OutgoingLinks after update = %+v, %v", outAfter, err)
	}
}

func TestVaultSchemaIntrospectionReadsLegacyPythonDBSafely(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy-vault.db")

	// Simulate an existing pre-Wave-2 Python vault.db with ONLY `chunks` + `chunks_fts`
	// (no `entry_links` and no `artifacts`).
	rawDB, err := core.OpenRW(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range schemaStatements[:9] {
		if _, err := rawDB.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed legacy schema failed: %v", err)
		}
	}
	blob, err := core.EncodeVector([]float32{1, 2, 3})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO chunks (chunk_id, entry_id, path, title, tokens, vector, vector_dim)
		VALUES ('legacy#0', 'ke-legacy', '01-Principles/ke-legacy.md', 'Legacy', 'legacy token', ?, 3)
	`, blob); err != nil {
		t.Fatal(err)
	}
	_ = rawDB.Close()

	// OpenReadOnly must NOT fail or mutate the legacy DB.
	ro, err := OpenReadOnly(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly on legacy DB failed: %v", err)
	}
	if !ro.Schema().HasChunks || ro.Schema().HasEntryLinks || ro.Schema().HasArtifacts {
		t.Fatalf("unexpected introspected schema: %+v", ro.Schema())
	}
	if cnt, err := ro.CountChunks(ctx); err != nil || cnt != 1 {
		t.Fatalf("CountChunks = (%d, %v)", cnt, err)
	}
	if links, err := ro.IncomingLinks(ctx, "ke-legacy"); err != nil || len(links) != 0 {
		t.Fatalf("IncomingLinks on legacy DB should return empty nil without error, got (%+v, %v)", links, err)
	}
	_ = ro.Close()

	// Opening RW upgrades non-destructively, adding `entry_links` while keeping legacy chunks intact.
	rw, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open RW on legacy DB failed: %v", err)
	}
	defer rw.Close()
	if !rw.Schema().HasEntryLinks {
		t.Fatal("expected RW open to ensure entry_links table")
	}
	if cnt, err := rw.CountChunks(ctx); err != nil || cnt != 1 {
		t.Fatalf("legacy chunk row lost during RW open: cnt=%d err=%v", cnt, err)
	}
}
