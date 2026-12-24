import { useState, useRef, useEffect, useCallback, type CSSProperties } from 'react'
import { Search, Sparkles, BrainCircuit, Send, Loader2, BookPlus, RotateCcw, ExternalLink } from 'lucide-react'
import Markdown from 'react-markdown'
import remarkGfm from 'remark-gfm'
import { get, post } from '../api/client'
import { streamSSE } from '../api/sse'
import { artifacts } from '../api/artifacts'
import { btn, btnPrimary } from '../components/k/HubBits'
import type { SearchResult, Source, Conversation } from '../types'

type AskPhase = 'idle' | 'search' | 'generate' | 'fallback'

interface Message {
  role: 'user' | 'assistant'
  content: string
  sources?: Source[]
  ingestedId?: string
  isError?: boolean
}

const WELCOME_MSG: Message = {
  role: 'assistant',
  content: '你好，我是你的 Vault 知识助理。你可以直接向我提问（如："滑动窗口和双指针的区别"），我会调用图谱进行 RAG 回答；或者切换到语义检索模式进行搜索。',
}

const chipTone = (c: string, cs: string): CSSProperties => ({
  ['--c' as string]: `var(${c})`,
  ['--cs' as string]: `var(${cs})`,
})

interface Props {
  conversationId: string | null
  onConversationCreated: (id: string) => void
  onPreviewEntry?: (entryId: string) => void
}

export default function AskView({ conversationId, onConversationCreated, onPreviewEntry }: Props) {
  const [messages, setMessages] = useState<Message[]>([WELCOME_MSG])
  const [input, setInput] = useState('')
  const [mode, setMode] = useState<'ask' | 'query'>('ask')
  const [loading, setLoading] = useState(false)
  const [, setAskPhase] = useState<AskPhase>('idle')
  const [statusMsg, setStatusMsg] = useState('')
  const scrollRef = useRef<HTMLDivElement>(null)
  const abortRef = useRef<AbortController | null>(null)
  const activeConvId = useRef<string | null>(conversationId)
  const lastQuestionRef = useRef('')

  // Keep ref in sync with prop
  activeConvId.current = conversationId

  // Load conversation when id changes
  useEffect(() => {
    if (!conversationId) {
      setMessages([WELCOME_MSG])
      return
    }

    let cancelled = false
    ;(async () => {
      try {
        const conv = await get<Conversation>(`/conversations/${conversationId}`)
        if (cancelled) return
        if (conv.messages.length > 0) {
          setMessages(
            conv.messages.map((m) => ({
              role: m.role as 'user' | 'assistant',
              content: m.content,
              sources: m.sources ?? undefined,
            })),
          )
        } else {
          setMessages([WELCOME_MSG])
        }
        setMode(conv.mode as 'ask' | 'query')
      } catch {
        if (!cancelled) setMessages([WELCOME_MSG])
      }
    })()

    return () => { cancelled = true }
  }, [conversationId])

  useEffect(() => {
    scrollRef.current?.scrollTo({ top: scrollRef.current.scrollHeight, behavior: 'smooth' })
  }, [messages])

  const persistMessage = async (convId: string, role: string, content: string, sources?: Source[]) => {
    try {
      await post('/conversations/' + convId + '/messages', {
        role,
        content,
        sources: sources ?? null,
      })
    } catch {
      // non-critical
    }
  }

  const executeQuestion = useCallback(async (q: string, isRetry = false) => {
    if (!q || loading) return

    lastQuestionRef.current = q

    if (isRetry) {
      // Remove the last error message before retrying
      setMessages((prev) => {
        const last = prev[prev.length - 1]
        return last?.isError ? prev.slice(0, -1) : prev
      })
    } else {
      setMessages((prev) => [...prev, { role: 'user', content: q }])
    }
    setLoading(true)

    // Ensure we have a conversation id
    let convId = activeConvId.current
    if (!convId) {
      try {
        const created = await post<{ id: string }>('/conversations', {
          title: q.slice(0, 50),
          mode,
        })
        convId = created.id
        activeConvId.current = convId
        onConversationCreated(convId)
      } catch {
        setMessages((prev) => [...prev, { role: 'assistant', content: '创建会话失败，请检查后端。', isError: true }])
        setLoading(false)
        return
      }
    }

    // Persist user message (skip on retry — already persisted)
    if (!isRetry) {
      await persistMessage(convId, 'user', q)
    }

    if (mode === 'query') {
      try {
        const results = await post<SearchResult[]>('/query', { query: q, top_k: 10 })
        const text = results.length
          ? results.map((r, i) => `${i + 1}. **${r.title}** (${r.domain}) — 相似度 ${r.score?.toFixed(2) ?? '?'}\n   ${r.snippet || ''}`).join('\n\n')
          : '未找到相关条目。'
        setMessages((prev) => [...prev, { role: 'assistant', content: text }])
        await persistMessage(convId, 'assistant', text)
      } catch {
        setMessages((prev) => [...prev, { role: 'assistant', content: '检索失败，请检查后端是否运行。', isError: true }])
      } finally {
        setLoading(false)
      }
      return
    }

    // Ask mode: SSE streaming
    setMessages((prev) => [...prev, { role: 'assistant', content: '' }])
    setAskPhase('search')
    setStatusMsg('正在检索相关条目...')
    const capturedConvId = convId
    let fullContent = ''
    let ingestedEntryId: string | undefined

    abortRef.current = streamSSE('/ask', { question: q }, {
      onToken: (text) => {
        fullContent += text
        setMessages((prev) => {
          const updated = [...prev]
          const last = updated[updated.length - 1]
          updated[updated.length - 1] = { ...last, content: last.content + text }
          return updated
        })
      },
      onDone: (sources) => {
        setMessages((prev) => {
          const updated = [...prev]
          const last = updated[updated.length - 1]
          updated[updated.length - 1] = { ...last, sources, ingestedId: ingestedEntryId }
          return updated
        })
        setLoading(false)
        setAskPhase('idle')
        setStatusMsg('')
        persistMessage(capturedConvId, 'assistant', fullContent, sources)
      },
      onStatus: (message, phase) => {
        setStatusMsg(message)
        if (phase === 'generate' || phase === 'fallback') {
          setAskPhase(phase as AskPhase)
        }
      },
      onIngested: (entryId) => {
        ingestedEntryId = entryId
      },
      onError: (message) => {
        setMessages((prev) => {
          const updated = [...prev]
          const last = updated[updated.length - 1]
          // Replace the empty streaming message with an error message
          updated[updated.length - 1] = { ...last, content: message, isError: true }
          return updated
        })
        setLoading(false)
        setAskPhase('idle')
        setStatusMsg('')
      },
    })
  }, [loading, mode, onConversationCreated])

  const handleSend = (e: React.FormEvent) => {
    e.preventDefault()
    const q = input.trim()
    if (!q) return
    setInput('')
    executeQuestion(q)
  }

  const handleRetry = () => {
    const q = lastQuestionRef.current
    if (q) executeQuestion(q, true)
  }

  return (
    <div className="flex h-full min-h-0 flex-col">
      {/* Compact header */}
      <div className="flex shrink-0 flex-wrap items-baseline gap-x-4 gap-y-1 border-b border-k-line-soft pb-3">
        <h1 className="text-[24px] font-[650] tracking-[0.01em] text-k-ink">探索与问答</h1>
        <span className="text-[14px] text-k-ink4">基于本地知识图谱的 RAG 问答与语义检索</span>
      </div>

      {/* Scrollable message area */}
      <div ref={scrollRef} className="min-h-0 flex-1 overflow-y-auto py-5">
        <div className="mx-auto w-full max-w-[880px] space-y-5 pr-1">
          {messages.map((msg, i) => {
            const isUser = msg.role === 'user'
            const isStreamingPlaceholder = !isUser && !msg.content && loading && i === messages.length - 1
            return (
              <div key={i} className={`flex items-start gap-3 ${isUser ? 'flex-row-reverse' : ''}`}>
                <div
                  className={`mt-0.5 flex h-8 w-8 shrink-0 items-center justify-center rounded-control border ${
                    isUser
                      ? 'border-k-accent/25 bg-k-accent-soft text-k-accent'
                      : 'border-k-line bg-k-surface text-k-ink3'
                  }`}
                >
                  {isUser ? <Search className="h-4 w-4" /> : <BrainCircuit className="h-4 w-4" />}
                </div>

                <div
                  className={`min-w-0 max-w-[85%] text-[14.5px] leading-[1.7] ${
                    isUser
                      ? 'rounded-card border border-k-accent/25 bg-k-accent-soft px-4 py-2.5 text-k-ink'
                      : 'k-card px-5 py-3.5 text-k-ink2'
                  }`}
                  style={
                    msg.isError
                      ? {
                          background: 'var(--k-hot-soft)',
                          borderColor: 'color-mix(in srgb, var(--k-hot) 32%, transparent)',
                        }
                      : undefined
                  }
                >
                  {/* Status indicator for streaming assistant message */}
                  {isStreamingPlaceholder && (
                    <div className="flex items-center gap-2 py-0.5 text-[13px] text-k-ink4">
                      <Loader2 className="h-3.5 w-3.5 animate-spin text-k-accent" />
                      <span>{statusMsg || '思考中...'}</span>
                    </div>
                  )}

                  {!isUser && msg.content ? (
                    <div className={msg.isError ? 'whitespace-pre-wrap text-k-hot' : 'prose-chat'}>
                      {msg.isError ? (
                        msg.content
                      ) : (
                        <Markdown remarkPlugins={[remarkGfm]}>{msg.content}</Markdown>
                      )}
                    </div>
                  ) : isUser ? (
                    <div className="whitespace-pre-wrap break-words">{msg.content}</div>
                  ) : null}

                  {/* Auto-ingest notification */}
                  {msg.ingestedId && (
                    <div className="mt-3 flex items-center">
                      <span className="k-chip plain" style={chipTone('--k-ok', '--k-ok-soft')}>
                        <BookPlus className="h-3 w-3 shrink-0" />
                        <span>已自动写入知识库：</span>
                        <span className="k-mono">{msg.ingestedId}</span>
                      </span>
                    </div>
                  )}

                  {/* Retry button on error messages */}
                  {msg.isError && (
                    <div className="mt-3">
                      <button
                        type="button"
                        onClick={handleRetry}
                        disabled={loading}
                        className={`${btn} !py-1 !text-[12.5px]`}
                      >
                        <RotateCcw className="h-3.5 w-3.5" />
                        重试
                      </button>
                    </div>
                  )}

                  {/* Referenced sources */}
                  {msg.sources && msg.sources.length > 0 && (
                    <div className="mt-3.5 border-t border-k-line-soft pt-3">
                      <div className="mb-1.5 text-[12px] font-medium text-k-ink4">
                        参考来源 · <span className="k-num">{msg.sources.length}</span>
                      </div>
                      <div className="space-y-1">
                        {msg.sources.map((s) =>
                          s.kind === 'artifact' ? (
                            // An artifact page (#6): open its share link, or the sandboxed local preview.
                            <a
                              key={s.id}
                              href={s.url || artifacts.previewUrl(s.id)}
                              target="_blank"
                              rel="noreferrer noopener"
                              className="flex w-full items-center gap-2 rounded-control px-2.5 py-1.5 text-left text-[13px] text-k-ink2 transition-colors hover:bg-k-sunk hover:text-k-accent"
                            >
                              <span className="min-w-0 flex-1 truncate">{s.title}</span>
                              <span className="k-chip plain shrink-0" style={chipTone('--k-violet', '--k-violet-soft')}>
                                工件
                              </span>
                              <ExternalLink className="h-3.5 w-3.5 shrink-0 text-k-ink4" />
                            </a>
                          ) : (
                            <button
                              key={s.id}
                              type="button"
                              onClick={() => onPreviewEntry?.(s.id)}
                              className="group flex w-full items-center gap-2 rounded-control px-2.5 py-1.5 text-left text-[13px] text-k-ink2 transition-colors hover:bg-k-sunk hover:text-k-accent"
                            >
                              <span className="min-w-0 flex-1 truncate">{s.title}</span>
                              <span className="k-chip plain shrink-0" style={chipTone('--k-ink-3', '--k-sunk')}>
                                {s.domain}
                              </span>
                            </button>
                          ),
                        )}
                      </div>
                    </div>
                  )}
                </div>
              </div>
            )
          })}
        </div>
      </div>

      {/* Pinned bottom input composer */}
      <div className="shrink-0 pt-3">
        <div className="mx-auto w-full max-w-[880px]">
          <div className="k-card overflow-hidden transition-colors focus-within:border-k-accent">
            <form onSubmit={handleSend}>
              <div className="flex items-center px-4 pb-2.5 pt-3.5">
                <input
                  type="text"
                  value={input}
                  onChange={(e) => setInput(e.target.value)}
                  placeholder={mode === 'ask' ? '向知识图谱提问...' : '输入关键词进行语义检索...'}
                  className="flex-1 bg-transparent text-[14.5px] text-k-ink placeholder:text-k-ink4 focus:outline-none"
                />
              </div>
              <div className="flex items-center justify-between gap-3 border-t border-k-line-soft bg-k-sunk/50 px-3 py-2">
                {/* Mode toggle */}
                <div className="k-seg" role="group" aria-label="问答模式">
                  <button
                    type="button"
                    aria-pressed={mode === 'ask'}
                    onClick={() => setMode('ask')}
                    className="inline-flex items-center gap-1.5 !px-3 !py-1 !text-[13px]"
                  >
                    <Sparkles className="h-3.5 w-3.5" />
                    <span>问答</span>
                  </button>
                  <button
                    type="button"
                    aria-pressed={mode === 'query'}
                    onClick={() => setMode('query')}
                    className="inline-flex items-center gap-1.5 !px-3 !py-1 !text-[13px]"
                  >
                    <Search className="h-3.5 w-3.5" />
                    <span>检索</span>
                  </button>
                </div>

                <button
                  type="submit"
                  disabled={!input.trim() || loading}
                  className={btnPrimary}
                >
                  <Send className="h-3.5 w-3.5" />
                  发送
                </button>
              </div>
            </form>
          </div>
        </div>
      </div>
    </div>
  )
}
