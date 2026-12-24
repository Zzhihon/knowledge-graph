package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
)

// Server profile and protocol constants matching kg/mcp/server.py.
const (
	ProfileReadonly = "readonly"
	ProfileMemory   = "memory"

	ServerNameReadonly = "kg"
	ServerNameMemory   = "kg-memory"
	ServerVersion      = "0.2.0"

	DefaultProtocolVersion    = "2025-06-18"
	MaxMemoryWritesPerProcess = 10

	JSONRPCVersion = "2.0"

	CodeParseError     = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternalError  = -32603
)

// Instructions matching kg/mcp/server.py::INSTRUCTIONS and MEMORY_INSTRUCTIONS.
const (
	ReadonlyInstructions = `本机知识库、原子记忆与管控面（纯只读）。
- 用户问某个项目做到哪了、上次停在哪、有没有未提交改动或未合并 PR：调 project_status。
- 问最近做了什么、哪些会话在等回答：recent_sessions。
- 查用户偏好、规则或项目短事实（带信任边界隔离）：调 memory_recall，看详情调 memory_read。
- 回溯历史会话摘录证据（L2 脱敏索引，带字符预算与边界隔离）：调 session_search。
- 查长文知识条目（原理/排障/架构/经验）：调 search_knowledge（核对 status/confidence）和 get_entry。
- 问代理出口、本地服务通不通、有没有事故：plane_health。
- 找某份方案页 / 报告 / 分享链接：find_artifact。
- 遇到报错或故障，先看以前有没有类似的：similar_incidents。
返回里带 error 时，把 error.message 和 hint 原样告诉用户，不要当成"没有结果"。
返回里带 warning 时，回答里要提到数据可能过时或非现行版本。`

	MemoryInstructions = `受控记忆写入口（独立 opt-in 服务 kg-memory）。
- 仅在用户明确要求“记住/更正/忘掉某条规则、偏好或事实”时调用。
- memory_propose 只写待审候选（candidate / L1），不自动生效也不进 L0；生效须在 CLI 或 kg-web 确认。
- memory_forget 仅执行 30 天可逆隐藏（suppressed），立即阻断召回；永久删除或恢复只能在 CLI 完成。
- 严禁写入密钥、token、密码、私网 IP 或凭据；命中敏感词会直接拒写。`

	BoardHelp = "板块：项目 / 通识 / 经验 / 实验 / 排障，或目录名（03-Debug）、条目类型（debug）；工件：只搜 Agent 产出的工件页正文"
)

// ReadonlyToolNames lists the 10 read-only tools exposed by the `kg` profile.
var ReadonlyToolNames = []string{
	"search_knowledge",
	"get_entry",
	"memory_recall",
	"memory_read",
	"session_search",
	"project_status",
	"recent_sessions",
	"plane_health",
	"find_artifact",
	"similar_incidents",
}

// MemoryToolNames lists the 2 controlled-write tools exposed by `kg-memory`.
var MemoryToolNames = []string{
	"memory_propose",
	"memory_forget",
}

// SupportedProtocolVersions lists MCP protocol versions accepted during initialize.
var SupportedProtocolVersions = map[string]bool{
	"2025-06-18": true,
	"2025-03-26": true,
	"2024-11-05": true,
}

// RPCRequest models a JSON-RPC 2.0 request or notification.
type RPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// IsNotification reports whether the request omits an id (or has null id).
func (r RPCRequest) IsNotification() bool {
	trimmed := strings.TrimSpace(string(r.ID))
	return trimmed == "" || trimmed == "null"
}

// RPCResponse models a JSON-RPC 2.0 response.
type RPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// RPCError models a JSON-RPC 2.0 error object.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// InitializeParams models MCP initialize parameters.
type InitializeParams struct {
	ProtocolVersion string         `json:"protocolVersion"`
	Capabilities    map[string]any `json:"capabilities,omitempty"`
	ClientInfo      map[string]any `json:"clientInfo,omitempty"`
}

// InitializeResult models MCP initialize results.
type InitializeResult struct {
	ProtocolVersion string             `json:"protocolVersion"`
	Capabilities    ServerCapabilities `json:"capabilities"`
	ServerInfo      ServerInfo         `json:"serverInfo"`
	Instructions    string             `json:"instructions,omitempty"`
}

// ServerCapabilities describes MCP capabilities advertised by the server.
type ServerCapabilities struct {
	Tools *ToolsCapability `json:"tools,omitempty"`
}

// ToolsCapability describes MCP tool list capabilities.
type ToolsCapability struct {
	ListChanged bool `json:"listChanged"`
}

// ServerInfo identifies the MCP server implementation.
type ServerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// ToolAnnotations matches MCP ToolAnnotations (camelCase on the wire).
type ToolAnnotations struct {
	ReadOnlyHint    bool `json:"readOnlyHint"`
	DestructiveHint bool `json:"destructiveHint"`
	IdempotentHint  bool `json:"idempotentHint"`
	OpenWorldHint   bool `json:"openWorldHint"`
}

// ToolDef describes a single MCP tool entry returned by tools/list.
type ToolDef struct {
	Name        string           `json:"name"`
	Description string           `json:"description"`
	InputSchema map[string]any   `json:"inputSchema"`
	Annotations *ToolAnnotations `json:"annotations,omitempty"`
}

// ToolListResult is the response payload for tools/list.
type ToolListResult struct {
	Tools []ToolDef `json:"tools"`
}

// ToolCallParams parses params for tools/call.
type ToolCallParams struct {
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments,omitempty"`
}

// TextContent is an MCP text content block.
type TextContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// ToolCallResult is the response payload for tools/call.
type ToolCallResult struct {
	Content           []TextContent  `json:"content"`
	StructuredContent map[string]any `json:"structuredContent,omitempty"`
	IsError           bool           `json:"isError"`
}

// MarshalCompactJSON encodes v as UTF-8 JSON without escaping HTML characters (<, >, &).
func MarshalCompactJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// ScrubMap deep-normalizes a map through JSON (preserving exact numbers) and runs
// core.Scrubber over every key and string value so no typed slice/struct can bypass redaction.
func ScrubMap(sc *core.Scrubber, data map[string]any) map[string]any {
	if data == nil {
		data = map[string]any{}
	}
	if sc == nil {
		sc = core.NewScrubber()
	}
	raw, err := MarshalCompactJSON(data)
	if err != nil {
		if m, ok := sc.Scrub(data, "").(map[string]any); ok {
			return m
		}
		return map[string]any{}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var normalized any
	if err := dec.Decode(&normalized); err != nil {
		if m, ok := sc.Scrub(data, "").(map[string]any); ok {
			return m
		}
		return map[string]any{}
	}
	scrubbed := sc.Scrub(normalized, "")
	if m, ok := scrubbed.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

// ValidateProfile validates the MCP server profile name.
func ValidateProfile(profile string) error {
	switch profile {
	case ProfileReadonly, ProfileMemory:
		return nil
	default:
		return fmt.Errorf("未知的 MCP profile：%q（可选 readonly / memory）", profile)
	}
}

// ToolNamesForProfile returns the canonical tool names for a profile.
func ToolNamesForProfile(profile string) ([]string, error) {
	switch profile {
	case ProfileReadonly:
		out := make([]string, len(ReadonlyToolNames))
		copy(out, ReadonlyToolNames)
		return out, nil
	case ProfileMemory:
		out := make([]string, len(MemoryToolNames))
		copy(out, MemoryToolNames)
		return out, nil
	default:
		return nil, ValidateProfile(profile)
	}
}

func nullableStringProp(desc string) map[string]any {
	return map[string]any{
		"anyOf": []map[string]any{
			{"type": "string"},
			{"type": "null"},
		},
		"default":     nil,
		"description": desc,
	}
}

func readonlyToolDefs() []ToolDef {
	ro := &ToolAnnotations{
		ReadOnlyHint:    true,
		DestructiveHint: false,
		IdempotentHint:  true,
		OpenWorldHint:   false,
	}
	return []ToolDef{
		{
			Name:        "search_knowledge",
			Description: "检索知识库条目（BM25 + 向量前置过滤融合），返回标题、摘要、路径、状态和置信度。",
			Annotations: ro,
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"query"},
				"properties": map[string]any{
					"query": map[string]any{
						"type":        "string",
						"description": "要找的内容，中英文都行",
					},
					"board": nullableStringProp(BoardHelp),
					"limit": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"maximum":     20,
						"default":     5,
						"description": "返回几条",
					},
					"rerank": map[string]any{
						"type":        "boolean",
						"default":     false,
						"description": "本地重排：更准但慢（十几秒），默认只做 BM25 + 向量融合",
					},
					"include_inactive": map[string]any{
						"type":        "boolean",
						"default":     false,
						"description": "是否包含 superseded / outdated 历史条目，默认排除",
					},
				},
			},
		},
		{
			Name:        "get_entry",
			Description: "取一条知识的全文和元数据（若为 superseded / outdated 会附带提醒）。",
			Annotations: ro,
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"id"},
				"properties": map[string]any{
					"id": map[string]any{
						"type":        "string",
						"description": "条目 id（ke-…、proj-…）或库内相对路径",
					},
				},
			},
		},
		{
			Name:        "memory_recall",
			Description: "在当前信任边界内检索原子记忆（SQLite 只读连接 + FTS5/向量，已遗忘与跨边界不可见）。",
			Annotations: ro,
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"query"},
				"properties": map[string]any{
					"query": map[string]any{
						"type":        "string",
						"description": "要检索的偏好、规则或项目短事实关键词",
					},
					"cwd":  nullableStringProp("当前工作区目录，用于解析信任边界"),
					"kind": nullableStringProp("可选过滤：preference / rule / fact"),
					"limit": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"maximum":     20,
						"default":     8,
						"description": "返回几条",
					},
					"include_candidates": map[string]any{
						"type":        "boolean",
						"default":     false,
						"description": "是否包含待确认 candidate，默认仅返回 active",
					},
					"as_of": nullableStringProp("可选有效时间点（YYYY-MM-DD）"),
				},
			},
		},
		{
			Name:        "memory_read",
			Description: "读取单条原子记忆的完整元数据与内容（受当前信任边界与遗忘状态约束）。",
			Annotations: ro,
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"id"},
				"properties": map[string]any{
					"id": map[string]any{
						"type":        "string",
						"description": "原子记忆 id（mem-…）",
					},
					"cwd": nullableStringProp("当前工作区目录，用于校验信任边界"),
				},
			},
		},
		{
			Name:        "session_search",
			Description: "在当前信任边界内检索脱敏后的历史会话摘录（L2 证据回溯，已遗忘来源自动排除）。",
			Annotations: ro,
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"query"},
				"properties": map[string]any{
					"query": map[string]any{
						"type":        "string",
						"description": "要回溯的历史会话关键词",
					},
					"cwd":     nullableStringProp("当前工作区目录，用于解析信任边界"),
					"project": nullableStringProp("可选项目名过滤"),
					"source":  nullableStringProp("可选来源过滤：claude / codex / agy"),
					"limit": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"maximum":     20,
						"default":     8,
						"description": "最多返回几条",
					},
					"max_chars": map[string]any{
						"type":        "integer",
						"minimum":     200,
						"maximum":     6000,
						"default":     2400,
						"description": "返回片段总字符预算",
					},
				},
			},
		},
		{
			Name:        "project_status",
			Description: "项目当前状态，和\"进行中\"看板同一份数据：阶段和原因、知识库项目页摘要、最后结论、活跃会话、未提交改动、未合并 PR。",
			Annotations: ro,
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"project"},
				"properties": map[string]any{
					"project": map[string]any{
						"type":        "string",
						"description": "项目名（看板上的名字、仓库名或项目页 id）",
					},
				},
			},
		},
		{
			Name:        "recent_sessions",
			Description: "最近的 Claude Code / Codex 会话，每个会话的状态、最后一句话和最后的结论。",
			Annotations: ro,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"project": nullableStringProp("只看这个项目；不填看全部"),
					"hours": map[string]any{
						"type":             "number",
						"exclusiveMinimum": 0,
						"maximum":          168,
						"default":          24,
						"description":      "最近多少小时",
					},
				},
			},
		},
		{
			Name:        "plane_health",
			Description: "本地服务、代理出口线路的当前状态，未关闭的事故，检索索引是否落后。",
			Annotations: ro,
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		{
			Name:        "find_artifact",
			Description: "按标题 / 正文找 Agent 产出的工件（Orca 分享、本地页面等）。返回链接、本地文件和过期时间。",
			Annotations: ro,
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"query"},
				"properties": map[string]any{
					"query": map[string]any{
						"type":        "string",
						"description": "标题或正文里的词",
					},
				},
			},
		},
		{
			Name:        "similar_incidents",
			Description: "找相似的历史事故（规则、资源、时长、自愈动作、复盘条目）和知识库里的排障条目。",
			Annotations: ro,
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"text"},
				"properties": map[string]any{
					"text": map[string]any{
						"type":        "string",
						"description": "现象、报错或事故描述",
					},
				},
			},
		},
	}
}

func memoryToolDefs() []ToolDef {
	proposeAnn := &ToolAnnotations{
		ReadOnlyHint:    false,
		DestructiveHint: false,
		IdempotentHint:  true,
		OpenWorldHint:   false,
	}
	forgetAnn := &ToolAnnotations{
		ReadOnlyHint:    false,
		DestructiveHint: true,
		IdempotentHint:  false,
		OpenWorldHint:   false,
	}
	return []ToolDef{
		{
			Name:        "memory_propose",
			Description: "提交一条待审候选记忆（永远为 candidate / L1，不会自动生效或进 L0）。",
			Annotations: proposeAnn,
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"content", "kind"},
				"properties": map[string]any{
					"content": map[string]any{
						"type":        "string",
						"description": "简短原子记忆内容（≤600 字，不得含密钥或私网地址）",
					},
					"kind": map[string]any{
						"type":        "string",
						"description": "类型：preference（偏好）/ rule（规则）/ fact（短事实）",
					},
					"cwd":             nullableStringProp("当前工作区目录"),
					"scope":           nullableStringProp("可选作用域：boundary:<域> 或 project:<项目>，不得跨当前边界"),
					"canonical_key":   nullableStringProp("可选规范键，例如 pref.git.merge_policy"),
					"evidence_ref":    nullableStringProp("可选知识库条目单向引用，例如 ke-20261105-..."),
					"valid_from":      nullableStringProp("仅在明确提及时填写（YYYY-MM-DD）"),
					"valid_until":     nullableStringProp("仅在明确提及时填写（YYYY-MM-DD）"),
					"idempotency_key": nullableStringProp("可选幂等键，防止重复提交"),
					"source_agent":    nullableStringProp("来源宿主标识，如 claude / codex / agy"),
					"session_id":      nullableStringProp("来源会话 ID"),
				},
			},
		},
		{
			Name:        "memory_forget",
			Description: "立即隐藏指定原子记忆（30 天内可经 CLI 恢复，不可跨边界遗忘）。",
			Annotations: forgetAnn,
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"id"},
				"properties": map[string]any{
					"id": map[string]any{
						"type":        "string",
						"description": "要遗忘的原子记忆 id（mem-…）",
					},
					"reason": map[string]any{
						"type":        "string",
						"default":     "",
						"description": "遗忘原因",
					},
					"cwd": nullableStringProp("当前工作区目录，必须与记忆边界一致"),
				},
			},
		},
	}
}
