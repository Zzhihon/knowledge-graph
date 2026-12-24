package ask

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	"github.com/Zzhihon/knowledge-graph/go/internal/retrieval"
	"github.com/Zzhihon/knowledge-graph/go/internal/store/vault"
)

func TestLoopbackProxyBypass(t *testing.T) {
	if !IsLoopbackBaseURL("http://127.0.0.1:8788") {
		t.Fatal("expected 127.0.0.1 to be loopback")
	}
	if !IsLoopbackBaseURL("http://localhost:8788/v1") {
		t.Fatal("expected localhost to be loopback")
	}
	if !IsLoopbackBaseURL("http://[::1]:8788") {
		t.Fatal("expected ::1 to be loopback")
	}
	if IsLoopbackBaseURL("https://api.anthropic.com") {
		t.Fatal("expected external URL not to be loopback")
	}

	localTr := NewTransportForBaseURL("http://127.0.0.1:8788")
	if localTr.Proxy != nil {
		t.Fatal("expected loopback transport to set Proxy=nil explicitly")
	}
	extTr := NewTransportForBaseURL("https://api.anthropic.com")
	if extTr.Proxy == nil {
		t.Fatal("expected external transport to preserve ProxyFromEnvironment")
	}
}

func TestStreamClientAnthropicWithContinuationAndProxyBypass(t *testing.T) {
	var turn atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("x-api-key") != "test-key" || r.Header.Get("anthropic-version") == "" {
			http.Error(w, "missing anthropic headers", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		cur := turn.Add(1)
		if cur == 1 {
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"第一段\"}}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"max_tokens\"}}\n\n")
		} else {
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"第二段\"}}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n")
		}
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer srv.Close()

	// Set dead HTTP_PROXY to prove loopback transport bypasses it without mutating os.Environ.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")

	client := NewStreamClient(LLMConfig{
		BaseURL: srv.URL,
		Model:   "claude-sonnet-4-20250514",
		APIKey:  "test-key",
	})
	if client.Provider() != ProviderAnthropic {
		t.Fatalf("expected anthropic provider, got %s", client.Provider())
	}

	var tokens []string
	full, err := client.StreamWithContinuation(context.Background(), "sys", "hello", func(tok string) error {
		tokens = append(tokens, tok)
		return nil
	})
	if err != nil {
		t.Fatalf("StreamWithContinuation failed: %v", err)
	}
	if full != "第一段第二段" || len(tokens) != 2 || turn.Load() != 2 {
		t.Fatalf("unexpected continuation output: full=%q tokens=%v turns=%d", full, tokens, turn.Load())
	}
	if os.Getenv("HTTP_PROXY") != "http://127.0.0.1:1" {
		t.Fatal("client must never mutate process-wide HTTP_PROXY")
	}
}

func TestStreamClientOpenAI(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer sk-openai-test" {
			http.Error(w, "missing auth", http.StatusUnauthorized)
			return
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"你好\"},\"finish_reason\":null}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"世界\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	client := NewStreamClient(LLMConfig{
		BaseURL: srv.URL,
		Model:   "gpt-4o-mini",
		APIKey:  "sk-openai-test",
	})
	if client.Provider() != ProviderOpenAI {
		t.Fatalf("expected openai provider, got %s", client.Provider())
	}

	var collected strings.Builder
	full, err := client.StreamWithContinuation(context.Background(), "system", "hi", func(tok string) error {
		collected.WriteString(tok)
		return nil
	})
	if err != nil {
		t.Fatalf("OpenAI stream failed: %v", err)
	}
	if full != "你好世界" || collected.String() != "你好世界" {
		t.Fatalf("got %q / %q, want 你好世界", full, collected.String())
	}
}

func TestAskStreamRAGWithGraphNeighbors(t *testing.T) {
	ctx := context.Background()
	vaultDir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(vaultDir, "04-Architecture"), 0o755)
	_ = os.WriteFile(filepath.Join(vaultDir, "config.yaml"), []byte(`
project:
  name: AskTest
agent:
  model: claude-sonnet-4-20250514
  ask:
    base_url: http://127.0.0.1:1
    model: claude-sonnet-4-20250514
`), 0o644)
	_ = os.WriteFile(filepath.Join(vaultDir, "04-Architecture", "ke-20261210-wal.md"), []byte(`---
id: ke-20261210-wal
title: SQLite WAL 架构笔记
type: architecture
domain:
  - storage
status: validated
---

SQLite WAL 允许读写并发，配合 [[ke-20261211-pool]] 使用。
`), 0o644)

	// Index vault (offline zero-vector fallback).
	ix := retrieval.NewIndexer(vaultDir, retrieval.NewModelClient(retrieval.ModelClientOptions{}))
	if _, err := ix.Rebuild(ctx, retrieval.IndexOptions{Granularity: "entry"}); err != nil {
		t.Fatalf("rebuild index: %v", err)
	}
	roStore, err := vault.OpenReadOnly(ctx, ix.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer roStore.Close()

	var receivedPrompt string
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []Message `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.Messages) > 0 {
			receivedPrompt = req.Messages[0].Content
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"根据 [ke-20261210-wal]，WAL 支持并发读写。\"}}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n")
	}))
	defer llmSrv.Close()

	cfg, err := core.LoadProjectConfig(vaultDir)
	if err != nil {
		t.Fatal(err)
	}
	llmClient := NewStreamClient(LLMConfig{BaseURL: llmSrv.URL, Model: "claude-sonnet-4-20250514", APIKey: "local"})
	searcher := retrieval.NewSearcher(vaultDir, roStore, retrieval.NewModelClient(retrieval.ModelClientOptions{}))

	var events []Event
	err = AskStream(ctx, Options{
		VaultRoot:      vaultDir,
		Question:       "SQLite WAL 为什么支持并发读写？",
		TopK:           3,
		UseGraph:       true,
		EnableFallback: false,
		Searcher:       searcher,
		VaultStore:     roStore,
		LLMClient:      llmClient,
		ProjectConfig:  cfg,
	}, func(ev Event) error {
		events = append(events, ev)
		return nil
	})
	if err != nil {
		t.Fatalf("AskStream failed: %v", err)
	}
	if !strings.Contains(receivedPrompt, "ke-20261211-pool") {
		t.Fatalf("expected 1-hop graph neighbor in LLM context, got:\n%s", receivedPrompt)
	}

	var gotToken, gotSources, gotDone bool
	for _, ev := range events {
		switch ev.Type {
		case "token":
			if txt, _ := ev.Data["text"].(string); strings.Contains(txt, "ke-20261210-wal") {
				gotToken = true
			}
		case "sources":
			if srcs, ok := ev.Data["sources"].([]Source); ok && len(srcs) == 1 && srcs[0].ID == "ke-20261210-wal" {
				gotSources = true
			}
		case "done":
			gotDone = true
		}
	}
	if !gotToken || !gotSources || !gotDone {
		t.Fatalf("missing expected SSE events: token=%v sources=%v done=%v events=%+v", gotToken, gotSources, gotDone, events)
	}
}
