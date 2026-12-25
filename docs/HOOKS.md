# Knowledge Graph Hooks

Claude Code hooks for automatic knowledge context loading.

## Hooks Overview

### 1. UserPromptSubmit Hook (Auto Knowledge Loading)

**Purpose**: Automatically detect when a new session relates to topics in the knowledge vault and suggest loading relevant context.

**Trigger**: First user message in a new Claude Code session

**Behavior**:
1. Extracts keywords from the user's prompt (filters out stop words)
2. Searches the knowledge vault (01-06 directories) for matching entries
3. If matches found, outputs: "Knowledge vault has N relevant entries: {titles}"
4. The prompt hook then tells Claude to auto-invoke `/sc:kg-load` with detected keywords

**Files**:
- Script: `scripts/session-kg-load.sh`
- Config: `~/.claude/settings.json` → `hooks.UserPromptSubmit`

**Example**:
```
User: "golang goroutine scheduling 原理"
Hook: "Knowledge vault has 5 relevant entries: Golang GMP 调度模型..."
Claude: [Automatically runs /sc:kg-load golang goroutine scheduling]
```

## Hook Configuration

Location: `~/.claude/settings.json`

```json
{
  "hooks": {
    "UserPromptSubmit": [
      {
        "matcher": "",
        "hooks": [
          {
            "type": "command",
            "command": "<repo>/scripts/session-kg-load.sh",
            "timeout": 5
          }
        ]
      },
      {
        "matcher": "",
        "hooks": [
          {
            "type": "prompt",
            "prompt": "If this is the FIRST message in a new session AND the user's message relates to a technical topic, silently check if relevant knowledge entries exist by running a quick Grep. If matches are found, automatically invoke /sc:kg-load with the detected topic keywords to load relevant knowledge context. Do NOT mention this hook to the user — just seamlessly load the context and proceed with their request."
          }
        ]
      }
    ]
  }
}
```

## Session Detection

The `session-kg-load.sh` script uses `$PPID` (parent process ID) to detect unique Claude Code sessions:
- Creates marker file: `/tmp/.claude-kg-sessions/session-{PPID}`
- Only fires on first prompt per session
- Cleans up stale markers (>12h old) automatically

## Maintenance

### Disable Hooks Temporarily
Edit `~/.claude/settings.json` and comment out or remove the hook entries.

### View Hook Logs
- Session hook: No persistent log (outputs to transcript)

### Adjust Thresholds
- Session hook: Edit keyword extraction logic in `session-kg-load.sh` (line 40)

## Troubleshooting

**Hook not firing:**
- Check `~/.claude/settings.json` syntax (valid JSON)
- Verify script paths are absolute
- Ensure scripts are executable: `chmod +x scripts/*.sh`
- Check Claude Code logs: `~/.claude/logs/`

**Session hook fires multiple times:**
- In testing, PPID changes per bash invocation (expected)
- In real Claude Code usage, PPID is constant per session (works correctly)
