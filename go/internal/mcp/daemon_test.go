package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func shortSocketDir(t *testing.T) string {
	t.Helper()
	// macOS Unix socket sun_path is capped at 104 bytes; keep socket paths short.
	dir, err := os.MkdirTemp("/tmp", "kgmcp-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func runShimSession(
	t *testing.T,
	ctx context.Context,
	cfg ShimConfig,
	requests []map[string]any,
) []map[string]any {
	t.Helper()
	var inBuf bytes.Buffer
	for _, req := range requests {
		raw, err := MarshalCompactJSON(req)
		if err != nil {
			t.Fatal(err)
		}
		inBuf.Write(raw)
		inBuf.WriteByte('\n')
	}

	var outBuf bytes.Buffer
	if err := ServeStdio(ctx, cfg, &inBuf, &outBuf); err != nil {
		t.Fatalf("ServeStdio (%s) failed: %v", cfg.Profile, err)
	}

	var replies []map[string]any
	sc := bufio.NewScanner(&outBuf)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(line, &m); err != nil {
			t.Fatalf("invalid json reply %q: %v", string(line), err)
		}
		replies = append(replies, m)
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return replies
}

func TestUDSDaemonMultiplexesConcurrentDualProfiles(t *testing.T) {
	fix := setupFixture(t)
	sockDir := shortSocketDir(t)
	sockPath := filepath.Join(sockDir, "mcp.sock")

	d, err := StartDaemon(DaemonConfig{
		Vault:       fix.vaultDir,
		StateDB:     fix.stateDB,
		MemoryDB:    fix.memoryDB,
		SocketPath:  sockPath,
		IdleTimeout: 5 * time.Second,
		MaxWrites:   2,
		Clock:       func() int64 { return fix.now },
	})
	if err != nil {
		t.Fatalf("StartDaemon failed: %v", err)
	}

	// Verify socket & PID file permissions (0600).
	fi, err := os.Stat(sockPath)
	if err != nil {
		t.Fatalf("stat socket: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected socket perms 0600, got %o", perm)
	}
	if _, err := os.Stat(d.PIDPath()); err != nil {
		t.Fatalf("expected pid file %s: %v", d.PIDPath(), err)
	}

	// Second StartDaemon against live socket must report ErrDaemonAlreadyRunning.
	if _, err := StartDaemon(DaemonConfig{Vault: fix.vaultDir, SocketPath: sockPath}); !errors.Is(err, ErrDaemonAlreadyRunning) {
		t.Fatalf("expected ErrDaemonAlreadyRunning, got %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- d.Serve(ctx)
	}()

	// Launch 4 concurrent clients over the SINGLE daemon socket:
	// - readonly personal
	// - readonly work
	// - memory personal
	// - memory work
	var wg sync.WaitGroup
	errs := make(chan error, 4)

	runClient := func(name string, cfg ShimConfig, reqs []map[string]any, verify func([]map[string]any) error) {
		defer wg.Done()
		replies := runShimSession(t, ctx, cfg, reqs)
		if err := verify(replies); err != nil {
			errs <- fmt.Errorf("%s: %w", name, err)
		}
	}

	wg.Add(4)
	go runClient("ro-personal", ShimConfig{
		Profile: ProfileReadonly, Vault: fix.vaultDir, StateDB: fix.stateDB, MemoryDB: fix.memoryDB,
		CWD: fix.personalDir, SocketPath: sockPath, DisableAuto: true,
	}, []map[string]any{
		{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-06-18"}},
		{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{"name": "project_status", "arguments": map[string]any{"project": "demo"}}},
		{"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": map[string]any{"name": "memory_recall", "arguments": map[string]any{"query": "远端测试"}}},
	}, func(replies []map[string]any) error {
		if len(replies) != 3 {
			return fmt.Errorf("expected 3 replies, got %d", len(replies))
		}
		if replies[0]["result"].(map[string]any)["serverInfo"].(map[string]any)["name"] != "kg" {
			return fmt.Errorf("wrong server name: %+v", replies[0])
		}
		psText := replies[1]["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
		assertNoSecretLeaks(t, psText)
		mrText := replies[2]["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
		var mr map[string]any
		_ = json.Unmarshal([]byte(mrText), &mr)
		if len(mr["results"].([]any)) != 1 {
			return fmt.Errorf("expected 1 personal memory, got %+v", mr)
		}
		return nil
	})

	go runClient("ro-work", ShimConfig{
		Profile: ProfileReadonly, Vault: fix.vaultDir, StateDB: fix.stateDB, MemoryDB: fix.memoryDB,
		CWD: fix.workDir, SocketPath: sockPath, DisableAuto: true,
	}, []map[string]any{
		{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "memory_recall", "arguments": map[string]any{"query": "内部审批单"}}},
		{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{"name": "memory_read", "arguments": map[string]any{"id": "mem-personal-1"}}},
	}, func(replies []map[string]any) error {
		if len(replies) != 2 {
			return fmt.Errorf("expected 2 replies, got %d", len(replies))
		}
		r1Text := replies[0]["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
		var r1 map[string]any
		_ = json.Unmarshal([]byte(r1Text), &r1)
		if len(r1["results"].([]any)) != 1 {
			return fmt.Errorf("expected 1 work memory, got %+v", r1)
		}
		r2Text := replies[1]["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
		var r2 map[string]any
		_ = json.Unmarshal([]byte(r2Text), &r2)
		if r2["error"].(map[string]any)["code"] != "boundary_denied" {
			return fmt.Errorf("expected boundary_denied, got %+v", r2)
		}
		return nil
	})

	go runClient("mem-personal", ShimConfig{
		Profile: ProfileMemory, Vault: fix.vaultDir, StateDB: fix.stateDB, MemoryDB: fix.memoryDB,
		CWD: fix.personalDir, SocketPath: sockPath, DisableAuto: true,
	}, []map[string]any{
		{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-06-18"}},
		{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{"name": "memory_propose", "arguments": map[string]any{"content": "个人复用守护进程规则一", "kind": "rule"}}},
		{"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": map[string]any{"name": "memory_propose", "arguments": map[string]any{"content": "个人复用守护进程规则二", "kind": "rule"}}},
		{"jsonrpc": "2.0", "id": 4, "method": "tools/call", "params": map[string]any{"name": "memory_propose", "arguments": map[string]any{"content": "第三条触发每会话上限", "kind": "rule"}}},
	}, func(replies []map[string]any) error {
		if len(replies) != 4 {
			return fmt.Errorf("expected 4 replies, got %d", len(replies))
		}
		if replies[0]["result"].(map[string]any)["serverInfo"].(map[string]any)["name"] != "kg-memory" {
			return fmt.Errorf("wrong server name: %+v", replies[0])
		}
		lastText := replies[3]["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
		var last map[string]any
		_ = json.Unmarshal([]byte(lastText), &last)
		if last["error"].(map[string]any)["code"] != "rate_limited" {
			return fmt.Errorf("expected per-session rate_limited on 3rd write, got %+v", last)
		}
		return nil
	})

	go runClient("mem-work", ShimConfig{
		Profile: ProfileMemory, Vault: fix.vaultDir, StateDB: fix.stateDB, MemoryDB: fix.memoryDB,
		CWD: fix.workDir, SocketPath: sockPath, DisableAuto: true,
	}, []map[string]any{
		// Independent 2-write budget in work boundary (must NOT share personal client's cap!).
		{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "memory_propose", "arguments": map[string]any{"content": "工作边界独立写预算规则", "kind": "rule"}}},
	}, func(replies []map[string]any) error {
		if len(replies) != 1 {
			return fmt.Errorf("expected 1 reply, got %d", len(replies))
		}
		t1 := replies[0]["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
		var m map[string]any
		_ = json.Unmarshal([]byte(t1), &m)
		if _, hasErr := m["error"]; hasErr {
			return fmt.Errorf("work memory client should have independent write budget, got %+v", m)
		}
		if m["memory"].(map[string]any)["boundary"] != "work" {
			return fmt.Errorf("expected boundary=work, got %+v", m)
		}
		return nil
	})

	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}

	// Graceful shutdown cleans up socket and PID file.
	cancel()
	if err := <-serveDone; err != nil {
		t.Fatalf("daemon Serve returned error: %v", err)
	}
	if _, err := os.Stat(sockPath); !os.IsNotExist(err) {
		t.Fatalf("expected socket removed on shutdown, stat err=%v", err)
	}
	if _, err := os.Stat(d.PIDPath()); !os.IsNotExist(err) {
		t.Fatalf("expected pid file removed on shutdown, stat err=%v", err)
	}
}

func TestUDSStaleSocketCleanupIdleTimeoutAndDirectFallback(t *testing.T) {
	fix := setupFixture(t)
	sockDir := shortSocketDir(t)
	sockPath := filepath.Join(sockDir, "stale.sock")

	// Create a stale Unix socket by binding and immediately closing the raw listener
	// while leaving the socket file on disk (simulated via unlink-disabled UnixListener).
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	uln := ln.(*net.UnixListener)
	uln.SetUnlinkOnClose(false)
	_ = ln.Close()

	// StartDaemon must detect the stale socket, clean it up, bind, and auto-exit after IdleTimeout!
	d, err := StartDaemon(DaemonConfig{
		Vault:       fix.vaultDir,
		SocketPath:  sockPath,
		IdleTimeout: 120 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("StartDaemon failed to clean stale socket: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		done <- d.Serve(context.Background())
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("idle daemon exit error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("daemon did not exit after IdleTimeout")
	}

	// Shim fallback to --direct when socket does not exist and auto-spawn disabled.
	replies := runShimSession(t, context.Background(), ShimConfig{
		Profile:     ProfileReadonly,
		Vault:       fix.vaultDir,
		StateDB:     fix.stateDB,
		MemoryDB:    fix.memoryDB,
		CWD:         fix.personalDir,
		SocketPath:  filepath.Join(sockDir, "missing.sock"),
		DisableAuto: true,
		Clock:       func() int64 { return fix.now },
	}, []map[string]any{
		{"jsonrpc": "2.0", "id": 1, "method": "ping"},
	})
	if len(replies) != 1 || replies[0]["error"] != nil {
		t.Fatalf("expected seamless direct fallback on missing socket, got %+v", replies)
	}

	// Verify proxyBidirectional does not hang if daemon closes connection early.
	pr, _ := io.Pipe()
	defer pr.Close()
	c1, c2 := net.Pipe()
	_ = c2.Close()
	var out bytes.Buffer
	if err := proxyBidirectional(context.Background(), pr, &out, c1); err != nil {
		t.Fatalf("proxyBidirectional should exit cleanly on server close: %v", err)
	}
}
