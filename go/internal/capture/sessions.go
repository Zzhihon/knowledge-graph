package capture

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	// AutoloopPromptPrefix identifies agent-autoloop self-dispatched sessions.
	AutoloopPromptPrefix = "Agent 自动化中台按规则"
	// Heartbeat marks Codex automation scheduled wakeups.
	Heartbeat = "（定时触发）"

	cospanDelegationMarker = "[cospan delegation context]"
	importedMarker         = "[external_agent_tool_call"

	userLimit      = 4000
	assistantLimit = 3000
	toolArgLimit   = 160
	errorLimit     = 240
	pasteHeadLimit = 160
)

var (
	kgBriefRE     = regexp.MustCompile(`(?s)<kg-brief\b[^>]*>.*?</kg-brief>`)
	reminderRE    = regexp.MustCompile(`(?s)<system-reminder>.*?</system-reminder>`)
	commandNameRE = regexp.MustCompile(`(?s)<command-name>(.*?)</command-name>`)
	commandArgsRE = regexp.MustCompile(`(?s)<command-args>(.*?)</command-args>`)
	localTagREs   = []*regexp.Regexp{
		regexp.MustCompile(`(?s)<local-command-stdout>.*?</local-command-stdout>`),
		regexp.MustCompile(`(?s)<local-command-stderr>.*?</local-command-stderr>`),
		regexp.MustCompile(`(?s)<command-message>.*?</command-message>`),
		regexp.MustCompile(`(?s)<command-args>.*?</command-args>`),
		regexp.MustCompile(`(?s)<command-name>.*?</command-name>`),
	}
	pasteRE     = regexp.MustCompile(`(?s)<pasted_content[^>]*>(.*?)(?:</pasted_content>|\z)`)
	patchFileRE = regexp.MustCompile(`(?m)^\*\*\* (?:Add|Update|Delete) File: (.+)$`)

	codexPreambles = []string{
		"# AGENTS.md instructions",
		"<environment_context>",
		"<user_instructions>",
		"<INSTRUCTIONS>",
		"<turn_aborted>",
		"<recommended_plugins>",
		"<in-app-browser-context",
	}
	noiseUserPrefixes = []string{
		"[Request interrupted by user",
		"This session is being continued from a previous",
		"<task-notification",
		"<artifact-content-",
	}
	noiseAssistantPrefixes = []string{
		"API Error:",
	}
	toolArgKeys = []string{
		"file_path",
		"path",
		"Path",
		"TargetFile",
		"AbsolutePath",
		"command",
		"CommandLine",
		"cmd",
		"pattern",
		"url",
		"Url",
		"query",
		"Query",
		"description",
		"toolSummary",
	}
)

// Block represents one rendered piece of a session turn tagged with its ending byte offset.
type Block struct {
	Role      string // "user", "assistant", "tool", "error", or "" (cursor advance marker)
	Text      string
	Timestamp string
	EndOffset int64
}

// SessionInfo holds metadata inferred from session log headers.
type SessionInfo struct {
	Source    string
	SessionID string
	CWD       string
	Branch    string
	Skip      string
}

func clipText(text string, limit int) string {
	text = strings.TrimSpace(text)
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	runes := []rune(text)
	return strings.TrimRight(string(runes[:limit]), " \t\n\r") + " …[截断]"
}

func foldPastes(text string) string {
	return pasteRE.ReplaceAllStringFunc(text, func(match string) string {
		sub := pasteRE.FindStringSubmatch(match)
		if len(sub) < 2 {
			return match
		}
		body := strings.TrimSpace(sub[1])
		bodyLen := utf8.RuneCountInString(body)
		head := body
		if bodyLen > pasteHeadLimit {
			head = string([]rune(body)[:pasteHeadLimit])
		}
		head = strings.ReplaceAll(head, "\n", " ")
		if bodyLen <= pasteHeadLimit {
			return fmt.Sprintf("〔粘贴：%s〕", body)
		}
		return fmt.Sprintf("〔粘贴 %d 字：%s…〕", bodyLen, head)
	})
}

func stripKGBrief(text string) string {
	return strings.TrimSpace(kgBriefRE.ReplaceAllString(text, ""))
}

func cleanUserText(text string) string {
	text = stripKGBrief(text)
	text = foldPastes(text)
	if m := commandNameRE.FindStringSubmatch(text); len(m) == 2 {
		args := ""
		if am := commandArgsRE.FindStringSubmatch(text); len(am) == 2 {
			args = strings.TrimSpace(am[1])
		}
		text = strings.TrimSpace(strings.TrimSpace(m[1]) + " " + args)
	}
	text = reminderRE.ReplaceAllString(text, "")
	for _, re := range localTagREs {
		text = re.ReplaceAllString(text, "")
	}
	return strings.TrimSpace(text)
}

func hasAnyPrefixStr(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

func toolSummary(name string, args any) string {
	if rawStr, ok := args.(string); ok {
		var parsed any
		if err := json.Unmarshal([]byte(rawStr), &parsed); err == nil {
			args = parsed
		} else {
			matches := patchFileRE.FindAllStringSubmatch(rawStr, -1)
			if len(matches) > 0 {
				files := make([]string, 0, len(matches))
				for _, m := range matches {
					files = append(files, strings.TrimSpace(m[1]))
				}
				return fmt.Sprintf("%s: %s", name, strings.Join(files, ", "))
			}
			return fmt.Sprintf("%s: %s", name, clipText(rawStr, toolArgLimit))
		}
	}
	m, ok := args.(map[string]any)
	if !ok {
		return name
	}
	for _, key := range toolArgKeys {
		val, exists := m[key]
		if !exists || val == nil {
			continue
		}
		var s string
		switch v := val.(type) {
		case string:
			s = v
		case []any:
			parts := make([]string, 0, len(v))
			for _, item := range v {
				parts = append(parts, fmt.Sprint(item))
			}
			s = strings.Join(parts, " ")
		}
		if strings.TrimSpace(s) != "" {
			s = strings.ReplaceAll(s, "\n", " ")
			return fmt.Sprintf("%s: %s", name, clipText(s, toolArgLimit))
		}
	}
	return name
}

func contentText(content any) string {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		parts := make([]string, 0, len(c))
		for _, item := range c {
			if m, ok := item.(map[string]any); ok {
				if t, ok := m["text"].(string); ok {
					parts = append(parts, t)
				}
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

func strField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if s, ok := m[key].(string); ok {
		return s
	}
	return ""
}

func boolField(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	b, _ := m[key].(bool)
	return b
}

// ParseClaudeBlocks parses one Claude Code JSONL record.
func ParseClaudeBlocks(record map[string]any, endOffset int64, info *SessionInfo) []Block {
	kind := strField(record, "type")
	if kind != "user" && kind != "assistant" {
		return nil
	}
	if info.SessionID == "" {
		info.SessionID = strField(record, "sessionId")
	}
	if info.CWD == "" {
		info.CWD = strField(record, "cwd")
	}
	if info.Branch == "" {
		info.Branch = strField(record, "gitBranch")
	}
	if strField(record, "entrypoint") == "sdk-cli" && info.Skip == "" {
		info.Skip = "headless"
	}
	if boolField(record, "isMeta") || boolField(record, "isSidechain") ||
		boolField(record, "isApiErrorMessage") || boolField(record, "isCompactSummary") {
		return nil
	}
	stamp := strField(record, "timestamp")
	msg, _ := record["message"].(map[string]any)
	var parts []any
	if msg != nil {
		switch c := msg["content"].(type) {
		case string:
			parts = []any{map[string]any{"type": "text", "text": c}}
		case []any:
			parts = c
		}
	}
	var blocks []Block
	for _, rawPart := range parts {
		part, ok := rawPart.(map[string]any)
		if !ok {
			continue
		}
		ptype := strField(part, "type")
		switch ptype {
		case "text":
			raw := strField(part, "text")
			if kind == "user" {
				text := cleanUserText(raw)
				if text == "" || hasAnyPrefixStr(text, noiseUserPrefixes) {
					continue
				}
				if strings.HasPrefix(text, AutoloopPromptPrefix) && info.Skip == "" {
					info.Skip = "autoloop"
				}
				blocks = append(blocks, Block{Role: "user", Text: clipText(text, userLimit), Timestamp: stamp, EndOffset: endOffset})
			} else {
				cleaned := stripKGBrief(raw)
				if cleaned != "" && !hasAnyPrefixStr(cleaned, noiseAssistantPrefixes) {
					blocks = append(blocks, Block{Role: "assistant", Text: clipText(cleaned, assistantLimit), Timestamp: stamp, EndOffset: endOffset})
				}
			}
		case "tool_use":
			blocks = append(blocks, Block{
				Role:      "tool",
				Text:      toolSummary(strField(part, "name"), part["input"]),
				Timestamp: stamp,
				EndOffset: endOffset,
			})
		case "tool_result":
			if boolField(part, "is_error") {
				text := contentText(part["content"])
				if strings.TrimSpace(text) != "" && !strings.Contains(text, "doesn't want to proceed") {
					blocks = append(blocks, Block{Role: "error", Text: clipText(text, errorLimit), Timestamp: stamp, EndOffset: endOffset})
				}
			}
		}
	}
	return blocks
}

// ParseCodexBlocks parses one Codex JSONL record.
func ParseCodexBlocks(record map[string]any, endOffset int64, info *SessionInfo) []Block {
	kind := strField(record, "type")
	payload, _ := record["payload"].(map[string]any)
	stamp := strField(record, "timestamp")
	if kind == "session_meta" {
		info.SessionID = strField(payload, "id")
		info.CWD = strField(payload, "cwd")
		if gitMap, ok := payload["git"].(map[string]any); ok {
			info.Branch = strField(gitMap, "branch")
		}
		if strField(payload, "thread_source") == "subagent" {
			info.Skip = "subagent"
		}
		return nil
	}
	if kind != "response_item" || payload == nil {
		return nil
	}
	ptype := strField(payload, "type")
	switch ptype {
	case "message":
		role := strField(payload, "role")
		text := stripKGBrief(contentText(payload["content"]))
		if role == "user" {
			if strings.HasPrefix(text, "<heartbeat>") {
				return []Block{{Role: "user", Text: Heartbeat, Timestamp: stamp, EndOffset: endOffset}}
			}
			if text == "" || hasAnyPrefixStr(text, codexPreambles) || hasAnyPrefixStr(text, noiseUserPrefixes) {
				return nil
			}
			text = foldPastes(text)
			if strings.HasPrefix(text, AutoloopPromptPrefix) && info.Skip == "" {
				info.Skip = "autoloop"
			}
			return []Block{{Role: "user", Text: clipText(text, userLimit), Timestamp: stamp, EndOffset: endOffset}}
		}
		if role == "assistant" {
			if strings.HasPrefix(text, importedMarker) {
				if info.Skip == "" {
					info.Skip = "imported"
				}
				return nil
			}
			if text != "" && !hasAnyPrefixStr(text, noiseAssistantPrefixes) {
				return []Block{{Role: "assistant", Text: clipText(text, assistantLimit), Timestamp: stamp, EndOffset: endOffset}}
			}
		}
	case "function_call", "custom_tool_call":
		args := payload["arguments"]
		if ptype == "custom_tool_call" {
			args = payload["input"]
		}
		return []Block{{
			Role:      "tool",
			Text:      toolSummary(strField(payload, "name"), args),
			Timestamp: stamp,
			EndOffset: endOffset,
		}}
	}
	return nil
}

func agyErrorText(record map[string]any) string {
	for _, key := range []string{"content", "error", "message"} {
		val := record[key]
		if s, ok := val.(string); ok && strings.TrimSpace(s) != "" {
			return s
		}
		if m, ok := val.(map[string]any); ok {
			for _, nestedKey := range []string{"message", "error", "content"} {
				if ns, ok := m[nestedKey].(string); ok && strings.TrimSpace(ns) != "" {
					return ns
				}
			}
		}
	}
	return ""
}

// ParseAGYBlocks parses one Antigravity CLI / Orca AGY `transcript.jsonl` record.
func ParseAGYBlocks(record map[string]any, endOffset int64, info *SessionInfo) []Block {
	kind := strField(record, "type")
	recSource := strField(record, "source")
	stamp := strField(record, "created_at")

	if kind == "ERROR_MESSAGE" {
		if msg := agyErrorText(record); msg != "" {
			return []Block{{Role: "error", Text: clipText(msg, errorLimit), Timestamp: stamp, EndOffset: endOffset}}
		}
		return nil
	}
	if kind == "SYSTEM_MESSAGE" || recSource == "SYSTEM" || kind == "GENERIC" {
		return nil
	}
	if kind == "USER_INPUT" && recSource == "USER_EXPLICIT" {
		text := strings.TrimSpace(foldPastes(stripKGBrief(contentText(record["content"]))))
		if text == "" || hasAnyPrefixStr(text, noiseUserPrefixes) {
			return nil
		}
		if strings.HasPrefix(text, AutoloopPromptPrefix) && info.Skip == "" {
			info.Skip = "autoloop"
		}
		if strings.Contains(text, cospanDelegationMarker) && info.Skip == "" {
			info.Skip = "cospan"
		}
		return []Block{{Role: "user", Text: clipText(text, userLimit), Timestamp: stamp, EndOffset: endOffset}}
	}
	if kind == "PLANNER_RESPONSE" && recSource == "MODEL" {
		var blocks []Block
		if content, ok := record["content"].(string); ok {
			cleaned := stripKGBrief(content)
			if cleaned != "" && !hasAnyPrefixStr(cleaned, noiseAssistantPrefixes) {
				blocks = append(blocks, Block{Role: "assistant", Text: clipText(cleaned, assistantLimit), Timestamp: stamp, EndOffset: endOffset})
			}
		}
		if toolCalls, ok := record["tool_calls"].([]any); ok {
			for _, rawTC := range toolCalls {
				if tc, ok := rawTC.(map[string]any); ok {
					blocks = append(blocks, Block{
						Role:      "tool",
						Text:      toolSummary(strField(tc, "name"), tc["args"]),
						Timestamp: stamp,
						EndOffset: endOffset,
					})
				}
			}
		}
		return blocks
	}
	return nil
}

// IterBlocks parses every complete newline-terminated JSONL record in data (starting at file offset start).
// Trailing partial lines are left unread. Lines yielding no turns still emit an empty-role marker block
// so callers advance their resume offset accurately.
func IterBlocks(source string, data []byte, start int64, info *SessionInfo) ([]Block, error) {
	var parse func(map[string]any, int64, *SessionInfo) []Block
	switch source {
	case "claude":
		parse = ParseClaudeBlocks
	case "codex":
		parse = ParseCodexBlocks
	case "agy", "orca_agy":
		parse = ParseAGYBlocks
	default:
		return nil, fmt.Errorf("未知的会话来源：%q", source)
	}

	var out []Block
	pos := 0
	for {
		nl := bytes.IndexByte(data[pos:], '\n')
		if nl < 0 {
			break
		}
		line := data[pos : pos+nl]
		pos += nl + 1
		end := start + int64(pos)

		var rec map[string]any
		if err := json.Unmarshal(line, &rec); err != nil || rec == nil {
			out = append(out, Block{EndOffset: end})
			continue
		}
		produced := parse(rec, end, info)
		if len(produced) == 0 {
			out = append(out, Block{EndOffset: end})
		} else {
			out = append(out, produced...)
		}
	}
	return out, nil
}
