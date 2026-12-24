# 自动沉淀与每日日报

不用再在会话里手动敲 `/sc:kg`：每晚把 Claude Code、Codex 和 Antigravity (AGY) 的会话读一遍，整理进知识库，早上出一份精简日报。调度交给 [agent-autoloop](https://github.com/KKKKhazix/agent-autoloop)，读会话和收资料是固定脚本、不花 Token，只有整理和写日报两步调用模型。

```
02:30  kg capture scan --autoloop   读会话 → .kg/capture/inbox/<批次>/   ──capture.ready──▶  Claude + kg-distill  → 写入各板块，result.md 结案
09:15  kg brief collect --autoloop  收资料 → .kg/brief/<日期>/input.json ──brief.ready────▶  Claude + kg-daily    → 00-Index/Daily/<日期>.md + 桌面通知
```

板块和条目格式见 [knowledge-schema.md](knowledge-schema.md)。

## 读会话：`kg capture scan`

- **只读白名单。** 会话的 cwd 落在 `.kg/capture/config.yaml` 的 `allow` 里、且不在 `deny` 里才读（模板见 `capture.yaml.example`）。未知的 `sources` 类型会直接报错（fail-closed），避免静默错解析。
- **Antigravity (AGY) 支持。** 在 `sources:` 下配置 `agy: ~/.gemini/antigravity-cli/brain`（或指向其父目录 `~/.gemini/antigravity-cli`）即可开启。扫描器只读取 `*/.system_generated/logs/transcript.jsonl`，显式忽略 `transcript_full.jsonl` 及其他 `.jsonl`；通过只读 SQLite URI（`?mode=ro` + `PRAGMA query_only = ON`）读取 `conversation_summaries.db` 获取 `workspace_uris` 和子会话关系，在读取正文前就完成白名单与子会话判定。数据库缺失或无法解析出工作目录时，按 fail-closed 标记为 `no-workspace` 跳过，绝不猜测放行。
- **自动跳过的会话：**
  - Claude 子 agent（`subagents/`）和无头运行（`entrypoint: sdk-cli`）
  - Codex 子线程
  - Codex 从 Claude 导入的副本
  - Antigravity (AGY) 子会话（`parent_conversation_id`、`nesting_depth > 0` 或 `conversation_parents` 命中）、无工作目录会话（`no-workspace`）以及 cospan 委派子会话（含 `[cospan delegation context]`）
  - agent-autoloop 自己派的活
  - 用户只说了一两句的新会话
- **压缩。** 摘录只保留四样东西：
  - 本人原话（大段粘贴折成"粘贴 N 字：开头…"）
  - 每段交流里 Agent 最后一条完整回复
  - 前面的进展说明，截到 300 字
  - 一行操作摘要（改了哪些文件、跑了几条命令）

  定时心跳触发的自动化运行只留一行。实测 14 天的会话从约 2400 万字压到约 105 万字。
- **`<kg-brief>` 剥离（防回声环）。** 解析 Claude、Codex、AGY 三个来源的用户与助手文本时，统一剥离会话启动时注入的 `<kg-brief ...>...</kg-brief>` L0 快照，防止召回的记忆再次被蒸馏进知识库或候选记忆。
- **采集期确定性脱敏。** 写入 `.kg/capture/inbox/<批次>/*.md` 摘录前，统一通过 `kg.mcp.scrub.scrubber_for(vault)` 对摘录正文执行确定性脱敏，掩盖密钥（`sk-...`、`ghp_...` 等）、Bearer 凭据、密码键值、非回环 IPv4、内网域名及本机用户目录前缀，避免原始凭据落盘到待整理批次。
- **限量。** `budget` 控制每批多少字、单个会话一批读多少字。读不完的会话下一批从断点接着读。没整理完的批次达到 `max_pending_batches` 时停止读新的，订阅额度不会被积压的批次一次用光。
- **积压恢复。** `kg capture scan --autoloop` 在积压达到上限时，只处理最早的待整理批次。默认距上次派发至少 30 分钟才可重派，总计最多派发 3 次（包含首次）；仍未完成则写入失败结案并由日报收集，后续扫描可继续读新批次。派发记录保存在批次目录的 `dispatch.json`；可在 `budget` 中覆盖 `retry_cooldown_minutes` 和 `max_dispatch_attempts`。`--dry-run` 只预览，不写入。
- **断点续读。** `state.json` 按文件记录读到的字节位置。只有整批写完，才会移动进度。写到一半的行（会话还开着）留到下次再读。

`kg capture scan --dry-run` 预览下一批会读哪些会话；`kg capture status` 查看进度和待整理的批次。

## 日报：`kg brief collect`

收集这些资料：

- 上次日报以来整理完的批次
- 更新过的项目页
- 全部实验条目和新写的经验条目
- `brief.extra` 里列的本机文件，比如 GitHub 每日汇总，全文复制进来，因为日报 Agent 只能读知识库目录
- AIHOT 公开 API（`/api/v1`）的最新日报，以及 24 小时内的精选条目

AIHOT 读取失败只记录原因，不影响其余部分。

## 在 agent-autoloop 里接上

规则在 `~/.agent-autoloop/rules.json`。两个 Skill 的源文件在 `integrations/autoloop/skills/`，软链到后台 Claude 配置目录的 `skills/` 下。后台用哪个 Claude 账号、走哪个代理，由 `~/.agent-autoloop/agent-env.sh` 决定。

## 在网页里看

`kg serve` 启动后打开 http://127.0.0.1:8765 ，默认是日报页。

- **日报**：一句话总结、数字栏、"今天要你动手"、今日图解，下面按时间线排项目进展、新沉淀、实验和外部简报。
- **知识库 / 项目 / 实验**：按板块筛选和全文搜索（按 `/` 聚焦搜索框），按**内容日期**分组（`source.date` → `updated` → `created` → 文件修改时间兜底）。11-06 整理 10 月会话写入的项目页会排在 10 月，而不是排在整理当天；内容日期与文件改动日期不同的卡片标「内容日期」。点开条目，在右侧阅读：Obsidian 提示框、`[[双链]]`、mermaid 图解都会画出来，底部可以一键在 Obsidian 里打开。

## 补齐历史会话

自动沉淀从 `start_date` 那天开始读，更早的会话不会自动进知识库。离线补齐用 `scripts/backfill_batches.py` 在内存里把起点提前（不改 `config.yaml`），一次生成一批；`scripts/backfill_distill.sh` 用本机普通 `claude`（默认 hy4）加 `kg-distill` 整理这批，写完 `result.md` 才生成下一批，所以不会积压、也不占用中台的回执通道。整理出的条目一律 `draft`，`source.date` 写会话当天；跑完用 `kg index update` 增量并入检索索引。离线补齐不是中台派发的活，**不会发 ask / notice**，有冲突只在 `result.md` 里记为待本人确认。

候选会话按文件修改时间挑选，所以一批里可能混进最后一轮晚于 `start_date` 的会话。这部分归夜间沉淀：补齐删掉这些段，把共用的 `state.json` 游标退回到第一个删掉的字节，并把文件记进 `.kg/capture/backfill-exclude.json`，以后补齐不再读它。
- 地址可以收藏：`#library`、`#projects`、`#read=<条目路径>`。

界面配色和组件借用了 [AIHOT](https://github.com/KKKKhazix/AIHOT) 的设计（MIT），变量在 `web/src/styles/aihot.css`。`kg serve` 默认只监听本机；要让局域网访问，用 `--host 0.0.0.0`，但这样同一局域网里的设备都能读到知识库内容。
