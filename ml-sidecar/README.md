# `ml-sidecar` — Standalone Retrieval Model Sidecar (`mac-air:8790`)

Self-contained FastAPI + PyTorch MPS/CPU inference service for Knowledge Graph's Go binary (`bin/kg-go`).  
This directory has **zero dependencies** on the main repository (`go/`, `web/`) and is deployed **only** on `mac-air`.

## HTTP Contract

| Endpoint | Method | Purpose |
|---|---|---|
| `/health` | `GET` | Returns `{"ok": true, "device": "mps|cuda|cpu", "loaded": ["embed:...", "rerank:..."]}` |
| `/embed` | `POST` | Encodes `texts` (with optional `prompt`) into L2-normalized little-endian `float32` base64 `{shape, data}` |
| `/rerank` | `POST` | Cross-encoder scores `(query, passage)` pairs and returns `{"scores": [...]}` |

Default models (overridable via env vars):
- `KG_EMBED_MODEL=Qwen/Qwen3-Embedding-0.6B`
- `KG_RERANK_MODEL=BAAI/bge-reranker-v2-m3`
- `HF_HUB_OFFLINE=1` (enforced by default unless `KG_ALLOW_DOWNLOAD=1` or `--download`)

---

## Deploying to `mac-air` (`/Users/echo/kg-models`)

### 1. Sync `ml-sidecar/` to `mac-air`

```bash
rsync -az ml-sidecar/ mac-air:/Users/echo/kg-models/
```

### 2. Create / update isolated `.venv` on `mac-air`

```bash
ssh mac-air 'cd /Users/echo/kg-models && uv sync'
```

*(First-time cold setup only, to cache both Hugging Face models locally)*:

```bash
ssh mac-air 'cd /Users/echo/kg-models && KG_ALLOW_DOWNLOAD=1 .venv/bin/python server.py --download --host 127.0.0.1 --port 8790'
# Wait for preload to complete, then Ctrl-C. Subsequent runs stay 100% offline (`HF_HUB_OFFLINE=1`).
```

### 3. `mac-air` LaunchAgent (`~/Library/LaunchAgents/local.kg-models.plist`)

```xml
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>local.kg-models</string>
    <key>WorkingDirectory</key>
    <string>/Users/echo/kg-models</string>
    <key>ProgramArguments</key>
    <array>
        <string>/Users/echo/kg-models/.venv/bin/python</string>
        <string>/Users/echo/kg-models/server.py</string>
        <string>--host</string>
        <string>0.0.0.0</string>
        <string>--port</string>
        <string>8790</string>
    </array>
    <key>EnvironmentVariables</key>
    <dict>
        <key>KG_EMBED_MODEL</key>
        <string>Qwen/Qwen3-Embedding-0.6B</string>
        <key>KG_RERANK_MODEL</key>
        <string>BAAI/bge-reranker-v2-m3</string>
        <key>HF_HUB_OFFLINE</key>
        <string>1</string>
    </dict>
    <key>RunAtLoad</key>
    <true/>
    <key>KeepAlive</key>
    <true/>
    <key>StandardOutPath</key>
    <string>/Users/echo/kg-models/server.stdout.log</string>
    <key>StandardErrorPath</key>
    <string>/Users/echo/kg-models/server.stderr.log</string>
</dict>
</plist>
```

Reload on `mac-air`:

```bash
ssh mac-air 'uid=$(id -u); launchctl bootout gui/$uid ~/Library/LaunchAgents/local.kg-models.plist 2>/dev/null || true; launchctl bootstrap gui/$uid ~/Library/LaunchAgents/local.kg-models.plist'
```

### 4. Verify from the main Mac (via `local.kg-models-bridge.plist` -> `127.0.0.1:8790`)

```bash
curl -s http://127.0.0.1:8790/health
# Expected:
# {"ok":true,"device":"mps","loaded":["embed:Qwen/Qwen3-Embedding-0.6B","rerank:BAAI/bge-reranker-v2-m3"]}
```

If `mac-air` sleeps or is unreachable, `bin/kg-go` trips its 60-second circuit breaker and degrades transparently to local SQLite FTS5 BM25 retrieval without blocking.
