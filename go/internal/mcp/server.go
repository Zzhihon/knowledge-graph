package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
)

// ServerConfig configures an MCP JSON-RPC 2.0 session.
type ServerConfig struct {
	Profile   string
	Plane     *Plane
	MaxWrites int // defaults to MaxMemoryWritesPerProcess (10)
}

// Server handles MCP JSON-RPC 2.0 requests for one client session on a single profile.
type Server struct {
	profile    string
	plane      *Plane
	maxWrites  int
	writesMu   sync.Mutex
	writesUsed int
	writeOutMu sync.Mutex
}

// NewServer constructs a profile-scoped MCP JSON-RPC 2.0 server session.
func NewServer(cfg ServerConfig) (*Server, error) {
	if cfg.Profile == "" {
		cfg.Profile = ProfileReadonly
	}
	if err := ValidateProfile(cfg.Profile); err != nil {
		return nil, err
	}
	if cfg.Plane == nil {
		return nil, errors.New("mcp server requires non-nil Plane")
	}
	maxW := cfg.MaxWrites
	if maxW <= 0 {
		maxW = MaxMemoryWritesPerProcess
	}
	return &Server{
		profile:   cfg.Profile,
		plane:     cfg.Plane,
		maxWrites: maxW,
	}, nil
}

// ServeStream processes line-delimited JSON-RPC 2.0 messages until EOF or ctx cancellation.
func (s *Server) ServeStream(ctx context.Context, r io.Reader, w io.Writer) error {
	reader := bufio.NewReaderSize(r, 64*1024)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := strings.TrimSpace(string(line))
			if trimmed != "" {
				if resp := s.HandleRaw(ctx, []byte(trimmed)); resp != nil {
					if wErr := s.writeResponse(w, resp); wErr != nil {
						return wErr
					}
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

func (s *Server) writeResponse(w io.Writer, resp *RPCResponse) error {
	raw, err := MarshalCompactJSON(resp)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	s.writeOutMu.Lock()
	defer s.writeOutMu.Unlock()
	_, err = w.Write(raw)
	return err
}

// HandleRaw parses and handles a single JSON-RPC 2.0 message line.
// Returns nil for notifications (no response should be emitted).
func (s *Server) HandleRaw(ctx context.Context, raw []byte) *RPCResponse {
	var req RPCRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return &RPCResponse{
			JSONRPC: JSONRPCVersion,
			ID:      json.RawMessage("null"),
			Error: &RPCError{
				Code:    CodeParseError,
				Message: fmt.Sprintf("Parse error: %v", err),
			},
		}
	}
	if req.Method == "" {
		if req.IsNotification() {
			return nil
		}
		return &RPCResponse{
			JSONRPC: JSONRPCVersion,
			ID:      req.ID,
			Error: &RPCError{
				Code:    CodeInvalidRequest,
				Message: "Invalid Request: missing method",
			},
		}
	}
	return s.HandleRequest(ctx, req)
}

// HandleRequest dispatches a parsed JSON-RPC 2.0 request.
func (s *Server) HandleRequest(ctx context.Context, req RPCRequest) *RPCResponse {
	// Notifications never get a JSON-RPC reply.
	if req.IsNotification() || strings.HasPrefix(req.Method, "notifications/") {
		return nil
	}

	switch req.Method {
	case "initialize":
		return s.handleInitialize(req)
	case "ping":
		return &RPCResponse{
			JSONRPC: JSONRPCVersion,
			ID:      req.ID,
			Result:  map[string]any{},
		}
	case "tools/list":
		return s.handleToolsList(req)
	case "tools/call":
		return s.handleToolsCall(ctx, req)
	default:
		return &RPCResponse{
			JSONRPC: JSONRPCVersion,
			ID:      req.ID,
			Error: &RPCError{
				Code:    CodeMethodNotFound,
				Message: fmt.Sprintf("Method not found: %s", req.Method),
			},
		}
	}
}

func (s *Server) handleInitialize(req RPCRequest) *RPCResponse {
	var params InitializeParams
	if len(req.Params) > 0 {
		_ = json.Unmarshal(req.Params, &params)
	}
	protoVersion := DefaultProtocolVersion
	if SupportedProtocolVersions[params.ProtocolVersion] {
		protoVersion = params.ProtocolVersion
	}

	name := ServerNameReadonly
	instructions := ReadonlyInstructions
	if s.profile == ProfileMemory {
		name = ServerNameMemory
		instructions = MemoryInstructions
	}

	return &RPCResponse{
		JSONRPC: JSONRPCVersion,
		ID:      req.ID,
		Result: InitializeResult{
			ProtocolVersion: protoVersion,
			Capabilities: ServerCapabilities{
				Tools: &ToolsCapability{ListChanged: false},
			},
			ServerInfo: ServerInfo{
				Name:    name,
				Version: ServerVersion,
			},
			Instructions: instructions,
		},
	}
}

func (s *Server) handleToolsList(req RPCRequest) *RPCResponse {
	var defs []ToolDef
	if s.profile == ProfileMemory {
		defs = memoryToolDefs()
	} else {
		defs = readonlyToolDefs()
	}
	return &RPCResponse{
		JSONRPC: JSONRPCVersion,
		ID:      req.ID,
		Result:  ToolListResult{Tools: defs},
	}
}

func (s *Server) handleToolsCall(ctx context.Context, req RPCRequest) *RPCResponse {
	var params ToolCallParams
	if len(req.Params) == 0 || json.Unmarshal(req.Params, &params) != nil || strings.TrimSpace(params.Name) == "" {
		return &RPCResponse{
			JSONRPC: JSONRPCVersion,
			ID:      req.ID,
			Error: &RPCError{
				Code:    CodeInvalidParams,
				Message: "Invalid params: expected {name, arguments}",
			},
		}
	}
	if params.Arguments == nil {
		params.Arguments = map[string]any{}
	}

	resultMap, rpcErr := s.CallTool(ctx, params.Name, params.Arguments)
	if rpcErr != nil {
		return &RPCResponse{
			JSONRPC: JSONRPCVersion,
			ID:      req.ID,
			Error:   rpcErr,
		}
	}

	scrubbed := ScrubMap(s.plane.ScrubberInstance(), resultMap)
	encoded, err := MarshalCompactJSON(scrubbed)
	if err != nil {
		return &RPCResponse{
			JSONRPC: JSONRPCVersion,
			ID:      req.ID,
			Error: &RPCError{
				Code:    CodeInternalError,
				Message: fmt.Sprintf("Failed to encode tool result: %v", err),
			},
		}
	}

	return &RPCResponse{
		JSONRPC: JSONRPCVersion,
		ID:      req.ID,
		Result: ToolCallResult{
			Content: []TextContent{
				{Type: "text", Text: string(encoded)},
			},
			StructuredContent: scrubbed,
			IsError:           false,
		},
	}
}

func (s *Server) consumeWriteBudget() map[string]any {
	s.writesMu.Lock()
	defer s.writesMu.Unlock()
	if s.writesUsed >= s.maxWrites {
		return map[string]any{
			"error": errMap(
				"rate_limited",
				fmt.Sprintf("单进程记忆写操作已达上限（%d 次）", s.maxWrites),
				"批量整理请改用 CLI：kg memory",
			),
		}
	}
	s.writesUsed++
	return nil
}

// CallTool invokes a profile-permitted tool and returns its raw result map or an RPCError.
func (s *Server) CallTool(ctx context.Context, name string, args map[string]any) (map[string]any, *RPCError) {
	if s.profile == ProfileMemory {
		return s.callMemoryTool(ctx, name, args)
	}
	return s.callReadonlyTool(ctx, name, args)
}

func (s *Server) callReadonlyTool(ctx context.Context, name string, args map[string]any) (map[string]any, *RPCError) {
	switch name {
	case "search_knowledge":
		query, ok := reqStringArg(args, "query")
		if !ok {
			return nil, invalidParamsErr("search_knowledge requires string argument 'query'")
		}
		return s.plane.SearchKnowledge(
			ctx,
			query,
			optStringArg(args, "board"),
			optIntArg(args, "limit", 5),
			optBoolArg(args, "rerank", false),
			optBoolArg(args, "include_inactive", false),
		), nil

	case "get_entry":
		id, ok := reqStringArg(args, "id")
		if !ok {
			return nil, invalidParamsErr("get_entry requires string argument 'id'")
		}
		return s.plane.GetEntry(ctx, id), nil

	case "memory_recall":
		query, ok := reqStringArg(args, "query")
		if !ok {
			return nil, invalidParamsErr("memory_recall requires string argument 'query'")
		}
		return s.plane.MemoryRecall(
			ctx,
			query,
			optStringArg(args, "cwd"),
			optStringArg(args, "kind"),
			optIntArg(args, "limit", 8),
			optBoolArg(args, "include_candidates", false),
			optStringArg(args, "as_of"),
		), nil

	case "memory_read":
		id, ok := reqStringArg(args, "id")
		if !ok {
			return nil, invalidParamsErr("memory_read requires string argument 'id'")
		}
		return s.plane.MemoryRead(ctx, id, optStringArg(args, "cwd")), nil

	case "session_search":
		query, ok := reqStringArg(args, "query")
		if !ok {
			return nil, invalidParamsErr("session_search requires string argument 'query'")
		}
		return s.plane.SessionSearch(
			ctx,
			query,
			optStringArg(args, "cwd"),
			optStringArg(args, "project"),
			optStringArg(args, "source"),
			optIntArg(args, "limit", 8),
			optIntArg(args, "max_chars", 2400),
		), nil

	case "project_status":
		project, ok := reqStringArg(args, "project")
		if !ok {
			return nil, invalidParamsErr("project_status requires string argument 'project'")
		}
		return s.plane.ProjectStatus(ctx, project), nil

	case "recent_sessions":
		return s.plane.RecentSessions(
			ctx,
			optStringArg(args, "project"),
			optFloatArg(args, "hours", 24),
			optIntArg(args, "limit", 20),
		), nil

	case "plane_health":
		return s.plane.PlaneHealth(ctx), nil

	case "find_artifact":
		query, ok := reqStringArg(args, "query")
		if !ok {
			return nil, invalidParamsErr("find_artifact requires string argument 'query'")
		}
		return s.plane.FindArtifact(ctx, query, optIntArg(args, "limit", 10)), nil

	case "similar_incidents":
		text, ok := reqStringArg(args, "text")
		if !ok {
			return nil, invalidParamsErr("similar_incidents requires string argument 'text'")
		}
		return s.plane.SimilarIncidents(ctx, text, optIntArg(args, "limit", 5), true), nil

	default:
		return nil, invalidParamsErr(fmt.Sprintf("Unknown tool: %s", name))
	}
}

func (s *Server) callMemoryTool(ctx context.Context, name string, args map[string]any) (map[string]any, *RPCError) {
	switch name {
	case "memory_propose":
		content, ok := reqStringArg(args, "content")
		if !ok {
			return nil, invalidParamsErr("memory_propose requires string argument 'content'")
		}
		kind, ok := reqStringArg(args, "kind")
		if !ok {
			return nil, invalidParamsErr("memory_propose requires string argument 'kind'")
		}
		if blocked := s.consumeWriteBudget(); blocked != nil {
			return blocked, nil
		}
		return s.plane.MemoryPropose(ctx, MemoryProposeInput{
			Content:        content,
			Kind:           kind,
			CWD:            optStringArg(args, "cwd"),
			Scope:          optStringArg(args, "scope"),
			CanonicalKey:   optStringArg(args, "canonical_key"),
			EvidenceRef:    optStringArg(args, "evidence_ref"),
			ValidFrom:      optStringArg(args, "valid_from"),
			ValidUntil:     optStringArg(args, "valid_until"),
			IdempotencyKey: optStringArg(args, "idempotency_key"),
			SourceAgent:    optStringArg(args, "source_agent"),
			SessionID:      optStringArg(args, "session_id"),
		}), nil

	case "memory_forget":
		id, ok := reqStringArg(args, "id")
		if !ok {
			return nil, invalidParamsErr("memory_forget requires string argument 'id'")
		}
		if blocked := s.consumeWriteBudget(); blocked != nil {
			return blocked, nil
		}
		return s.plane.MemoryForget(
			ctx,
			id,
			optStringArg(args, "reason"),
			optStringArg(args, "cwd"),
		), nil

	default:
		return nil, invalidParamsErr(fmt.Sprintf("Unknown tool: %s", name))
	}
}

func invalidParamsErr(msg string) *RPCError {
	return &RPCError{Code: CodeInvalidParams, Message: msg}
}

func reqStringArg(args map[string]any, key string) (string, bool) {
	v, exists := args[key]
	if !exists || v == nil {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
}

func optStringArg(args map[string]any, key string) string {
	v, exists := args[key]
	if !exists || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func optIntArg(args map[string]any, key string, fallback int) int {
	v, exists := args[key]
	if !exists || v == nil {
		return fallback
	}
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return int(n)
		}
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(x)); err == nil {
			return n
		}
	}
	return fallback
}

func optFloatArg(args map[string]any, key string, fallback float64) float64 {
	v, exists := args[key]
	if !exists || v == nil {
		return fallback
	}
	switch x := v.(type) {
	case float64:
		return x
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case json.Number:
		if f, err := x.Float64(); err == nil {
			return f
		}
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSpace(x), 64); err == nil {
			return f
		}
	}
	return fallback
}

func optBoolArg(args map[string]any, key string, fallback bool) bool {
	v, exists := args[key]
	if !exists || v == nil {
		return fallback
	}
	switch x := v.(type) {
	case bool:
		return x
	case string:
		if b, err := strconv.ParseBool(strings.TrimSpace(x)); err == nil {
			return b
		}
	}
	return fallback
}
