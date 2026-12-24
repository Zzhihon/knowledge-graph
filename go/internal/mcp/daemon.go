package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
)

const (
	DefaultDaemonIdleTimeout = 30 * time.Minute
	daemonHelloType          = "kg_mcp_hello"
	daemonHelloVersion       = 1
	daemonDialTimeout        = 250 * time.Millisecond
	daemonHandshakeTimeout   = 2 * time.Second
	daemonSpawnWaitTimeout   = 1200 * time.Millisecond
)

// DefaultSocketPath returns `<vault>/.kg/run/mcp.sock`.
func DefaultSocketPath(vaultRoot string) string {
	return filepath.Join(core.VaultPaths(vaultRoot).KGDir, "run", "mcp.sock")
}

// DaemonConfig configures a multiplexed Unix Domain Socket MCP daemon.
type DaemonConfig struct {
	Vault       string
	StateDB     string
	MemoryDB    string
	SocketPath  string
	IdleTimeout time.Duration // <= 0 disables idle auto-exit
	MaxWrites   int           // per client session write cap (default 10)
	Clock       func() int64
	SearchFn    SearchFn
	ModelClient *ModelClient
}

type daemonHello struct {
	Type     string `json:"type"`
	Version  int    `json:"version"`
	Profile  string `json:"profile"`
	Vault    string `json:"vault"`
	DB       string `json:"db,omitempty"`
	MemoryDB string `json:"memory_db,omitempty"`
	CWD      string `json:"cwd,omitempty"`
}

type daemonHelloAck struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// Daemon multiplexes concurrent `readonly` and `memory` MCP client connections over
// one Unix Domain Socket while sharing read-only SQLite pools, scrubber, model client,
// and the embedded `gse` tokenizer across all connected shims.
type Daemon struct {
	cfg         DaemonConfig
	vaultRoot   string
	stateDB     string
	memoryDB    string
	socketPath  string
	pidPath     string
	pool        *ROPool
	scrubber    *core.Scrubber
	modelClient *ModelClient

	ln           net.Listener
	activeConns  atomic.Int64
	lastActivity atomic.Int64
	wg           sync.WaitGroup
	closeOnce    sync.Once
}

// StartDaemon binds the Unix domain socket (cleaning stale sockets safely),
// writes a 0600 PID file, and begins accepting multiplexed MCP client connections.
func StartDaemon(cfg DaemonConfig) (*Daemon, error) {
	vp := core.VaultPaths(cfg.Vault)
	sockPath := strings.TrimSpace(cfg.SocketPath)
	if sockPath == "" {
		sockPath = DefaultSocketPath(vp.VaultRoot)
	} else if abs, err := filepath.Abs(core.ExpandUser(sockPath)); err == nil {
		sockPath = abs
	}

	stateDB := strings.TrimSpace(cfg.StateDB)
	if stateDB == "" {
		stateDB = vp.StateDB
	} else if abs, err := filepath.Abs(core.ExpandUser(stateDB)); err == nil {
		stateDB = abs
	}
	memoryDB := strings.TrimSpace(cfg.MemoryDB)
	if memoryDB == "" {
		memoryDB = vp.MemoryDB
	} else if abs, err := filepath.Abs(core.ExpandUser(memoryDB)); err == nil {
		memoryDB = abs
	}

	if err := os.MkdirAll(filepath.Dir(sockPath), 0o700); err != nil {
		return nil, fmt.Errorf("create daemon run dir: %w", err)
	}

	if err := prepareSocketPath(sockPath); err != nil {
		return nil, err
	}

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, fmt.Errorf("listen unix %q: %w", sockPath, err)
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		return nil, fmt.Errorf("chmod socket %q: %w", sockPath, err)
	}

	pidPath := sockPath + ".pid"
	_ = os.WriteFile(pidPath, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600)

	// Warm the embedded gse tokenizer once in the daemon so every client call is instant.
	_ = core.Tokenize("预热")

	mc := cfg.ModelClient
	if mc == nil {
		if url := ResolveModelServerURL(vp.VaultRoot); url != "" {
			mc = NewModelClient(url)
		}
	}

	d := &Daemon{
		cfg:         cfg,
		vaultRoot:   vp.VaultRoot,
		stateDB:     stateDB,
		memoryDB:    memoryDB,
		socketPath:  sockPath,
		pidPath:     pidPath,
		pool:        NewROPool(),
		scrubber:    core.ScrubberFor(vp.VaultRoot),
		modelClient: mc,
		ln:          ln,
	}
	d.lastActivity.Store(time.Now().UnixNano())
	return d, nil
}

// SocketPath returns the bound Unix domain socket path.
func (d *Daemon) SocketPath() string { return d.socketPath }

// PIDPath returns the daemon's PID file path.
func (d *Daemon) PIDPath() string { return d.pidPath }

// ActiveConnections returns the number of currently connected MCP shims.
func (d *Daemon) ActiveConnections() int64 { return d.activeConns.Load() }

// Serve runs the daemon accept loop until ctx is canceled or IdleTimeout elapses
// with zero active connections.
func (d *Daemon) Serve(ctx context.Context) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Watch context cancellation and idle timeout.
	go func() {
		if d.cfg.IdleTimeout <= 0 {
			<-runCtx.Done()
			d.shutdownListener()
			return
		}
		checkEvery := d.cfg.IdleTimeout / 4
		if checkEvery < 50*time.Millisecond {
			checkEvery = 50 * time.Millisecond
		}
		if checkEvery > 5*time.Second {
			checkEvery = 5 * time.Second
		}
		ticker := time.NewTicker(checkEvery)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				d.shutdownListener()
				return
			case <-ticker.C:
				if d.activeConns.Load() == 0 {
					last := time.Unix(0, d.lastActivity.Load())
					if time.Since(last) >= d.cfg.IdleTimeout {
						cancel()
						d.shutdownListener()
						return
					}
				}
			}
		}
	}()

	var acceptErr error
	for {
		conn, err := d.ln.Accept()
		if err != nil {
			if runCtx.Err() != nil || errors.Is(err, net.ErrClosed) {
				break
			}
			acceptErr = err
			break
		}
		d.activeConns.Add(1)
		d.lastActivity.Store(time.Now().UnixNano())
		d.wg.Add(1)
		go func(c net.Conn) {
			defer d.wg.Done()
			defer func() {
				_ = c.Close()
				d.lastActivity.Store(time.Now().UnixNano())
				d.activeConns.Add(-1)
			}()
			d.handleConn(runCtx, c)
		}(conn)
	}

	d.wg.Wait()
	d.cleanup()
	return acceptErr
}

func (d *Daemon) shutdownListener() {
	d.closeOnce.Do(func() {
		_ = d.ln.Close()
	})
}

func (d *Daemon) cleanup() {
	d.shutdownListener()
	_ = d.pool.Close()
	_ = os.Remove(d.socketPath)
	_ = os.Remove(d.pidPath)
}

func (d *Daemon) handleConn(ctx context.Context, conn net.Conn) {
	// Stop blocked reads if daemon context cancels.
	stopClose := make(chan struct{})
	defer close(stopClose)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-stopClose:
		}
	}()

	reader := bufio.NewReaderSize(conn, 64*1024)
	_ = conn.SetReadDeadline(time.Now().Add(daemonHandshakeTimeout))
	line, err := reader.ReadBytes('\n')
	_ = conn.SetReadDeadline(time.Time{})
	if err != nil {
		return
	}

	var hello daemonHello
	if err := json.Unmarshal(line, &hello); err != nil || hello.Type != daemonHelloType {
		writeAck(conn, daemonHelloAck{OK: false, Error: "invalid daemon handshake"})
		return
	}
	if err := ValidateProfile(hello.Profile); err != nil {
		writeAck(conn, daemonHelloAck{OK: false, Error: err.Error()})
		return
	}
	if hello.Vault != "" && cleanAbsPath(hello.Vault) != cleanAbsPath(d.vaultRoot) {
		writeAck(conn, daemonHelloAck{OK: false, Error: "vault mismatch"})
		return
	}

	stateDB := d.stateDB
	if strings.TrimSpace(hello.DB) != "" {
		stateDB = cleanAbsPath(hello.DB)
	}
	memoryDB := d.memoryDB
	if strings.TrimSpace(hello.MemoryDB) != "" {
		memoryDB = cleanAbsPath(hello.MemoryDB)
	}

	p := NewPlane(d.vaultRoot, stateDB, memoryDB, hello.CWD, hello.CWD)
	p.Pool = d.pool
	p.Scrubber = d.scrubber
	p.ModelClient = d.modelClient
	p.Clock = d.cfg.Clock
	p.SearchFn = d.cfg.SearchFn

	srv, err := NewServer(ServerConfig{
		Profile:   hello.Profile,
		Plane:     p,
		MaxWrites: d.cfg.MaxWrites,
	})
	if err != nil {
		writeAck(conn, daemonHelloAck{OK: false, Error: err.Error()})
		return
	}

	writeAck(conn, daemonHelloAck{OK: true})

	// Stream JSON-RPC 2.0 lines using the already-buffered reader.
	_ = srv.ServeStream(ctx, reader, conn)
}

func writeAck(w io.Writer, ack daemonHelloAck) {
	raw, err := MarshalCompactJSON(ack)
	if err != nil {
		return
	}
	_, _ = w.Write(append(raw, '\n'))
}

// ErrDaemonAlreadyRunning indicates an active daemon is already listening on socketPath.
var ErrDaemonAlreadyRunning = errors.New("mcp daemon already running")

func prepareSocketPath(socketPath string) error {
	fi, err := os.Lstat(socketPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat socket %q: %w", socketPath, err)
	}
	if fi.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("refusing to overwrite non-socket file %q", socketPath)
	}
	// Probe whether a live daemon is already serving on this socket.
	if probe, dialErr := net.DialTimeout("unix", socketPath, daemonDialTimeout); dialErr == nil {
		_ = probe.Close()
		return fmt.Errorf("%w on %s", ErrDaemonAlreadyRunning, socketPath)
	}
	// Stale socket left by a crashed process: remove cleanly.
	if err := os.Remove(socketPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale socket %q: %w", socketPath, err)
	}
	return nil
}

// ShimConfig configures `kg mcp serve` (thin UDS shim with auto-spawn + --direct fallback).
type ShimConfig struct {
	Profile     string
	Vault       string
	StateDB     string
	MemoryDB    string
	CWD         string
	SocketPath  string
	Direct      bool
	DisableAuto bool // disables detached daemon auto-spawn (useful in unit tests)
	MaxWrites   int
	Clock       func() int64
	SearchFn    SearchFn
}

// ServeStdio serves MCP over (in, out) using either direct in-process mode or
// multiplexed UDS daemon shim mode (auto-spawning the daemon if missing and
// falling back seamlessly to direct mode if UDS is unavailable).
func ServeStdio(ctx context.Context, cfg ShimConfig, in io.Reader, out io.Writer) error {
	if cfg.Profile == "" {
		cfg.Profile = ProfileReadonly
	}
	if err := ValidateProfile(cfg.Profile); err != nil {
		return err
	}

	vp := core.VaultPaths(cfg.Vault)
	sockPath := strings.TrimSpace(cfg.SocketPath)
	if sockPath == "" {
		sockPath = DefaultSocketPath(vp.VaultRoot)
	} else if abs, err := filepath.Abs(core.ExpandUser(sockPath)); err == nil {
		sockPath = abs
	}

	if !cfg.Direct {
		conn, err := connectOrSpawnDaemon(ctx, cfg, vp.VaultRoot, sockPath)
		if err == nil {
			defer conn.Close()
			return proxyBidirectional(ctx, in, out, conn)
		}
		// Seamless fallback to direct in-process execution when UDS cannot connect/bind.
	}

	p := NewPlane(vp.VaultRoot, cfg.StateDB, cfg.MemoryDB, cfg.CWD, cfg.CWD)
	p.Clock = cfg.Clock
	p.SearchFn = cfg.SearchFn
	srv, err := NewServer(ServerConfig{
		Profile:   cfg.Profile,
		Plane:     p,
		MaxWrites: cfg.MaxWrites,
	})
	if err != nil {
		return err
	}
	return srv.ServeStream(ctx, in, out)
}

func connectOrSpawnDaemon(ctx context.Context, cfg ShimConfig, vaultRoot, sockPath string) (net.Conn, error) {
	conn, err := dialAndHandshake(sockPath, cfg, vaultRoot)
	if err == nil {
		return conn, nil
	}
	if cfg.DisableAuto {
		return nil, err
	}

	// Attempt to auto-spawn a detached `kg mcp daemon` and wait briefly for socket readiness.
	if spawnErr := spawnDetachedDaemon(vaultRoot, sockPath, cfg.StateDB, cfg.MemoryDB); spawnErr != nil {
		return nil, spawnErr
	}

	deadline := time.Now().Add(daemonSpawnWaitTimeout)
	backoff := 15 * time.Millisecond
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		conn, err = dialAndHandshake(sockPath, cfg, vaultRoot)
		if err == nil {
			return conn, nil
		}
		time.Sleep(backoff)
		if backoff < 100*time.Millisecond {
			backoff *= 2
		}
	}
	return nil, err
}

func dialAndHandshake(sockPath string, cfg ShimConfig, vaultRoot string) (net.Conn, error) {
	conn, err := net.DialTimeout("unix", sockPath, daemonDialTimeout)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(daemonHandshakeTimeout))

	hello := daemonHello{
		Type:     daemonHelloType,
		Version:  daemonHelloVersion,
		Profile:  cfg.Profile,
		Vault:    vaultRoot,
		DB:       cfg.StateDB,
		MemoryDB: cfg.MemoryDB,
		CWD:      cfg.CWD,
	}
	raw, err := MarshalCompactJSON(hello)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if _, err := conn.Write(append(raw, '\n')); err != nil {
		_ = conn.Close()
		return nil, err
	}

	reader := bufio.NewReaderSize(conn, 4096)
	ackLine, err := reader.ReadBytes('\n')
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	var ack daemonHelloAck
	if err := json.Unmarshal(ackLine, &ack); err != nil || !ack.OK {
		_ = conn.Close()
		msg := ack.Error
		if msg == "" {
			msg = "daemon handshake rejected"
		}
		return nil, errors.New(msg)
	}

	_ = conn.SetDeadline(time.Time{})
	return &bufferedConn{Conn: conn, reader: reader}, nil
}

// bufferedConn preserves any bytes already read into the handshake bufio.Reader.
type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (bc *bufferedConn) Read(p []byte) (int, error) {
	return bc.reader.Read(p)
}

func spawnDetachedDaemon(vaultRoot, sockPath, stateDB, memoryDB string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	args := []string{
		"--vault", vaultRoot,
		"mcp", "daemon",
		"--socket", sockPath,
	}
	if strings.TrimSpace(stateDB) != "" {
		args = append(args, "--db", stateDB)
	}
	if strings.TrimSpace(memoryDB) != "" {
		args = append(args, "--memory-db", memoryDB)
	}
	cmd := exec.Command(exe, args...)
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	setDetachedSysProcAttr(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	// Release child process so it lives independently after shim exits.
	_ = cmd.Process.Release()
	return nil
}

func proxyBidirectional(ctx context.Context, in io.Reader, out io.Writer, conn net.Conn) error {
	outDone := make(chan error, 1)

	// Cancel blocked I/O on context termination.
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-done:
		}
	}()

	// Stdin -> Daemon socket. Half-close write side on stdin EOF so the daemon
	// finishes flushing responses for any in-flight JSON-RPC requests.
	go func() {
		_, _ = io.Copy(conn, in)
		if bc, ok := conn.(*bufferedConn); ok {
			if unixConn, ok2 := bc.Conn.(*net.UnixConn); ok2 {
				_ = unixConn.CloseWrite()
			}
		} else if unixConn, ok := conn.(*net.UnixConn); ok {
			_ = unixConn.CloseWrite()
		}
	}()

	// Daemon socket -> Stdout.
	go func() {
		_, err := io.Copy(out, conn)
		outDone <- err
	}()

	err := <-outDone
	if err != nil && !errors.Is(err, net.ErrClosed) && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}
