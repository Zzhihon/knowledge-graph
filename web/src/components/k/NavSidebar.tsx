import {
  Search, Moon, Monitor, Sun, Plus, Trash2, MessageSquare, X,
  RefreshCw, PanelLeftClose, PanelLeftOpen,
} from 'lucide-react'
import type { ConversationListItem } from '../../types'
import type { ThemeChoice } from '../../lib/theme'
import { groupedSections, sectionOf } from '../../lib/modules'

interface Props {
  activeTab: string
  setActiveTab: (tab: string) => void
  theme: ThemeChoice
  setTheme: (t: ThemeChoice) => void
  onOpenSearch: () => void
  conversations: ConversationListItem[]
  currentConversationId: string | null
  onSelectConversation: (id: string) => void
  onNewConversation: () => void
  onDeleteConversation: (id: string) => void
  isSyncing: boolean
  onSync: () => void
  /** 'drawer' is the narrow-screen menu: always shown, with a close button. */
  variant?: 'side' | 'drawer'
  onClose?: () => void
  collapsed?: boolean
  onToggleCollapse?: () => void
}

export default function NavSidebar(p: Props) {
  const drawer = p.variant === 'drawer'
  const collapsed = !drawer && Boolean(p.collapsed)
  const activeSection = sectionOf(p.activeTab)

  if (collapsed) {
    return (
      <aside className="hidden w-[58px] shrink-0 flex-col items-center border-r border-k-line bg-k-sidebar py-4 md:flex">
        <button
          type="button"
          onClick={p.onToggleCollapse}
          title="展开主侧栏"
          aria-label="展开主侧栏"
          className="mb-3 flex h-9 w-9 items-center justify-center rounded-tile text-k-ink3 transition-colors hover:bg-k-sunk hover:text-k-ink"
        >
          <PanelLeftOpen className="h-[18px] w-[18px]" />
        </button>

        <nav className="flex flex-1 flex-col items-center gap-1 overflow-y-auto px-1.5">
          {groupedSections().map(([group, sections], gi) => (
            <div key={group} className={`flex flex-col items-center gap-1 ${gi > 0 ? 'mt-2 border-t border-k-line-soft pt-2' : ''}`}>
              {sections.map(({ id, label, icon: Icon }) => {
                const isActive = activeSection.id === id
                return (
                  <button
                    key={id}
                    type="button"
                    onClick={() => { p.setActiveTab(id); if (id === 'ask') p.onNewConversation() }}
                    title={`${group} · ${label}`}
                    aria-label={label}
                    aria-current={isActive ? 'page' : undefined}
                    className={`flex h-9 w-9 items-center justify-center rounded-tile transition-colors ${
                      isActive ? 'bg-k-accent-soft text-k-accent' : 'text-k-ink3 hover:bg-k-sunk hover:text-k-ink'
                    }`}
                  >
                    <Icon className="h-[18px] w-[18px]" />
                  </button>
                )
              })}
            </div>
          ))}
        </nav>

        <div className="mt-3 flex flex-col items-center gap-1.5 border-t border-k-line-soft pt-3">
          <button
            type="button"
            onClick={p.onOpenSearch}
            title="全局搜索 (⌘K)"
            aria-label="全局搜索"
            className="flex h-9 w-9 items-center justify-center rounded-tile text-k-ink3 transition-colors hover:bg-k-sunk hover:text-k-ink"
          >
            <Search className="h-4 w-4" />
          </button>
          <button
            type="button"
            onClick={p.onSync}
            disabled={p.isSyncing}
            title={p.isSyncing ? '正在同步索引…' : '同步索引 (kg sync)'}
            aria-label="同步索引"
            className="flex h-9 w-9 items-center justify-center rounded-tile text-k-ink3 transition-colors hover:bg-k-sunk hover:text-k-ink disabled:opacity-50"
          >
            <RefreshCw className={`h-4 w-4 ${p.isSyncing ? 'animate-spin text-k-accent' : ''}`} />
          </button>
          <button
            type="button"
            onClick={() => p.setTheme(p.theme === 'dark' ? 'light' : 'dark')}
            title="切换浅/深色主题"
            aria-label="切换主题"
            className="flex h-9 w-9 items-center justify-center rounded-tile text-k-ink3 transition-colors hover:bg-k-sunk hover:text-k-ink"
          >
            {p.theme === 'dark' ? <Sun className="h-4 w-4" /> : <Moon className="h-4 w-4" />}
          </button>
        </div>
      </aside>
    )
  }

  return (
    <aside className={drawer
      ? 'flex h-full w-[280px] max-w-[86vw] flex-col bg-k-sidebar'
      : 'hidden w-[236px] shrink-0 flex-col border-r border-k-line bg-k-sidebar md:flex'}>
      <div className="flex items-start px-6 pb-5 pt-7">
        <div>
          <div className="text-[22px] font-light tracking-[0.34em] text-k-ink">KG<span className="text-k-accent">·</span>VAULT</div>
          <div className="mt-1 text-[12px] tracking-[0.2em] text-k-ink4">个人知识库</div>
        </div>
        {drawer ? (
          <button onClick={p.onClose} className="-mr-2 ml-auto rounded-full p-1.5 text-k-ink3 hover:bg-k-sunk" aria-label="关闭菜单">
            <X className="h-5 w-5" />
          </button>
        ) : p.onToggleCollapse ? (
          <button
            type="button"
            onClick={p.onToggleCollapse}
            title="收起主侧栏（获得更宽阅读视野）"
            aria-label="收起主侧栏"
            className="-mr-2 ml-auto rounded-tile p-1.5 text-k-ink4 transition-colors hover:bg-k-sunk hover:text-k-ink"
          >
            <PanelLeftClose className="h-4 w-4" />
          </button>
        ) : null}
      </div>

      <nav className="flex-1 overflow-y-auto px-4 pb-4">
        {groupedSections().map(([group, sections]) => (
          <div key={group}>
            <div className="px-3 pb-1 pt-4 text-[12px] text-k-ink4">{group}</div>

            {sections.map(({ id, label, icon: Icon }) => {
              const isActive = activeSection.id === id
              return (
                <div key={id}>
                  <button
                    onClick={() => { p.setActiveTab(id); if (id === 'ask') p.onNewConversation() }}
                    aria-current={isActive ? 'page' : undefined}
                    className={`flex w-full items-center gap-3 rounded-tile px-3.5 py-2 text-left text-[14.5px] transition-colors ${
                      isActive ? 'bg-k-sunk font-semibold text-k-ink' : 'text-k-ink2 hover:bg-k-sunk'
                    }`}
                  >
                    <Icon className="h-[17px] w-[17px] opacity-80" />
                    <span className="min-w-0 flex-1 truncate">{label}</span>
                  </button>
                  {id === 'ask' && isActive && (
                    <div className="mb-2 ml-4 mt-1 border-l border-k-line pl-2">
                      <button onClick={p.onNewConversation} className="flex w-full items-center gap-2 rounded-control px-2 py-1 text-[12.5px] text-k-ink3 hover:bg-k-sunk">
                        <Plus className="h-3.5 w-3.5" />新对话
                      </button>
                      {p.conversations.slice(0, 12).map((c) => (
                        <div key={c.id} onClick={() => p.onSelectConversation(c.id)}
                          className={`group flex cursor-pointer items-center gap-2 rounded-control px-2 py-1 text-[12.5px] ${
                            p.currentConversationId === c.id ? 'bg-k-sunk text-k-ink' : 'text-k-ink3 hover:bg-k-sunk'}`}>
                          <MessageSquare className="h-3.5 w-3.5 shrink-0" />
                          <span className="flex-1 truncate">{c.title}</span>
                          <button onClick={(e) => { e.stopPropagation(); p.onDeleteConversation(c.id) }}
                            className="opacity-0 hover:text-k-hot group-hover:opacity-100" aria-label="删除会话"><Trash2 className="h-3 w-3" /></button>
                        </div>
                      ))}
                    </div>
                  )}
                </div>
              )
            })}
          </div>
        ))}
      </nav>

      <div className="space-y-2.5 border-t border-k-line-soft px-5 py-3.5">
        <button onClick={p.onOpenSearch} className="k-search h-9 w-full text-[13.5px]">
          <Search className="h-4 w-4" /><span className="flex-1 text-left">全局搜索</span><kbd className="k-kbd">⌘K</kbd>
        </button>

        <button
          type="button"
          onClick={() => { p.onClose?.(); p.onSync() }}
          disabled={p.isSyncing}
          title={p.isSyncing ? '正在同步索引…' : '同步索引 (kg sync)'}
          aria-label="同步索引"
          className="flex h-9 w-full items-center gap-2.5 rounded-tile border border-k-line bg-k-surface px-3 text-[13.5px] text-k-ink2 transition-colors hover:bg-k-sunk hover:text-k-ink disabled:opacity-50"
        >
          <RefreshCw className={`h-4 w-4 shrink-0 text-k-ink3 ${p.isSyncing ? 'animate-spin text-k-accent' : ''}`} />
          <span className="flex-1 text-left">{p.isSyncing ? '正在同步索引…' : '同步索引'}</span>
        </button>

        <div className="flex justify-center gap-1 rounded-full bg-k-sunk p-1" role="group" aria-label="主题">
          {([['dark', Moon, '深色'], ['system', Monitor, '跟随系统'], ['light', Sun, '浅色']] as const).map(([v, Icon, label]) => (
            <button key={v} onClick={() => p.setTheme(v)} aria-pressed={p.theme === v} title={label}
              className={`flex flex-1 justify-center rounded-full py-1.5 ${p.theme === v ? 'bg-k-surface text-k-ink shadow-sm' : 'text-k-ink4 hover:text-k-ink'}`}>
              <Icon className="h-4 w-4" />
            </button>
          ))}
        </div>
      </div>
    </aside>
  )
}
