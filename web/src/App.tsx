import { useState, useEffect, useCallback, useRef } from 'react'
import NavSidebar from './components/k/NavSidebar'
import SectionBar from './components/k/SectionBar'
import ReaderSheet from './components/k/ReaderSheet'
import DailyView from './views/DailyView'
import LibraryView from './views/LibraryView'
import PlannedView from './views/PlannedView'
import SeriesView from './views/SeriesView'
import { IncidentBadge, IncidentDrawer } from './components/k/IncidentBadge'
import { MODULES, moduleOf, resolve, sectionOf } from './lib/modules'
import { fetchOpenIncidents, usePoll } from './lib/overview'
import { ReaderContext, fetchOverview, type LibraryOverview } from './lib/library'
import { useTheme } from './lib/theme'
import ExportModal from './components/ExportModal'
import IngestModal from './components/IngestModal'
import SearchOverlay from './components/SearchOverlay'
import DashboardView from './views/DashboardView'
import AskView from './views/AskView'
import QuizView from './views/QuizView'
import HealthView from './views/HealthView'
import GraphView from './views/GraphView'
import ProblemBankView from './views/ProblemBankView'
import ExamView from './views/ExamView'
import RSSView from './views/RSSView'
import NetworkGraphView from './views/NetworkGraphView'
import TopicExplorerView from './views/TopicExplorerView'
import InterviewView from './views/InterviewView'
import CourseKnowledgeView from './views/CourseKnowledgeView'
import IntegrationPanel from './components/IntegrationPanel'
import { useRSSPull } from './hooks/useRSSPull'
import { useInterviewGenerate } from './hooks/useInterviewGenerate'
import { useCourseProcess } from './hooks/useCourseProcess'
import { useIntegrate } from './hooks/useIntegrate'
import { get, post, del } from './api/client'
import { Menu, Search } from 'lucide-react'
import type { SyncResult, ConversationListItem, ExamPaper, EntryDetail } from './types'

// Single unified reading shell for all views. Section/group definitions live in lib/modules.ts.
const tabFromHash = () => {
  const raw = location.hash.slice(1).split('&')[0].replace(/^read=.*/, '')
  return resolve(raw)
}

const hashParam = (key: string): string | null => {
  const raw = location.hash.match(new RegExp(`(?:^|[#&])${key}=([^&]+)`))?.[1]
  if (!raw) return null
  try {
    return decodeURIComponent(raw) || null
  } catch {
    return raw || null
  }
}

export default function App() {
  // #library, #memory, #ops … opens that leaf or section; #read=<path> opens ReaderSheet.
  const [activeTab, setActiveTab] = useState(tabFromHash)
  const lastBySection = useRef<Record<string, string>>({})
  const [theme, setTheme] = useTheme()
  const [overview, setOverview] = useState<LibraryOverview>({ counts: {}, index: {}, dailies: [] })
  const [readerPath, setReaderPath] = useState<string | null>(() => hashParam('read'))
  const [seriesDocPath, setSeriesDocPath] = useState<string | null>(() => hashParam('doc'))
  const [sidebarCollapsed, setSidebarCollapsed] = useState<boolean>(() => {
    try { return localStorage.getItem('kg-sidebar-collapsed') === '1' } catch { return false }
  })

  const setSidebarCollapsedPersisted = useCallback((v: boolean) => {
    setSidebarCollapsed(v)
    try { localStorage.setItem('kg-sidebar-collapsed', v ? '1' : '0') } catch { /* ignore */ }
  }, [])

  const toggleSidebarCollapsed = useCallback(() => {
    setSidebarCollapsed((prev) => {
      const next = !prev
      try { localStorage.setItem('kg-sidebar-collapsed', next ? '1' : '0') } catch { /* ignore */ }
      return next
    })
  }, [])

  useEffect(() => {
    const onHashChange = () => {
      setActiveTab(tabFromHash())
      setReaderPath(hashParam('read'))
      setSeriesDocPath(hashParam('doc'))
    }
    window.addEventListener('hashchange', onHashChange)
    return () => window.removeEventListener('hashchange', onHashChange)
  }, [])

  useEffect(() => {
    const sec = sectionOf(activeTab)
    const mod = moduleOf(activeTab)
    if (!mod?.hidden) {
      lastBySection.current[sec.id] = activeTab
    }
    const hash = [
      activeTab,
      activeTab === 'series' && seriesDocPath && `doc=${encodeURIComponent(seriesDocPath)}`,
      readerPath && `read=${encodeURIComponent(readerPath)}`,
    ].filter(Boolean).join('&')
    history.replaceState(null, '', `#${hash}`)
  }, [activeTab, readerPath, seriesDocPath])

  const [isExportOpen, setIsExportOpen] = useState(false)
  const [isIngestOpen, setIsIngestOpen] = useState(false)
  const [isSearchOpen, setIsSearchOpen] = useState(false)
  const [isSyncing, setIsSyncing] = useState(false)
  const [isMenuOpen, setIsMenuOpen] = useState(false)
  const [isIncidentsOpen, setIsIncidentsOpen] = useState(false)
  const incidents = usePoll(fetchOpenIncidents)

  // Every in-app link (leaf id, section id, or alias) goes through here.
  const navigate = useCallback((id: string) => {
    setIsMenuOpen(false)
    setActiveTab(resolve(id, lastBySection.current))
  }, [])

  const [conversations, setConversations] = useState<ConversationListItem[]>([])
  const [currentConversationId, setCurrentConversationId] = useState<string | null>(null)
  const [examData, setExamData] = useState<ExamPaper | null>(null)

  // Persistent App-level workflow states (survive tab switches)
  const [rssPullState, rssPullActions] = useRSSPull()
  const [interviewGenState, interviewGenActions] = useInterviewGenerate()
  const [courseProcessState, courseProcessActions] = useCourseProcess()
  const [integrateState, integrateActions] = useIntegrate()
  const [isIntegratePanelOpen, setIsIntegratePanelOpen] = useState(false)

  const refreshConversations = useCallback(async () => {
    try {
      const list = await get<ConversationListItem[]>('/conversations')
      setConversations(list)
    } catch {
      // backend may not be up yet
    }
  }, [])

  useEffect(() => {
    refreshConversations()
  }, [refreshConversations])

  // Always keep overview index warm so ReaderSheet resolves any entry id across every view.
  useEffect(() => {
    fetchOverview().then(setOverview).catch(() => {})
  }, [activeTab])

  // Open an entry in the unified ReaderSheet from an entry id (O(1) via overview index, fallback to /entries/:id).
  const openEntryById = useCallback((entryId: string) => {
    const knownPath = overview.index[entryId]?.[1]
    if (knownPath) {
      setReaderPath(knownPath)
      return
    }
    get<EntryDetail>(`/entries/${encodeURIComponent(entryId)}`)
      .then((entry) => {
        if (entry?.relative_path) setReaderPath(entry.relative_path)
      })
      .catch(() => {})
  }, [overview.index])

  // Global Cmd+K / Ctrl+K shortcut to toggle search overlay
  useEffect(() => {
    const handleKeyDown = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && e.key === 'k') {
        e.preventDefault()
        setIsSearchOpen(prev => !prev)
      }
    }
    window.addEventListener('keydown', handleKeyDown)
    return () => window.removeEventListener('keydown', handleKeyDown)
  }, [])

  const handleSelectConversation = (id: string) => {
    setCurrentConversationId(id)
    setActiveTab('ask')
  }

  const handleNewConversation = () => {
    setCurrentConversationId(null)
    setActiveTab('ask')
  }

  const handleDeleteConversation = async (id: string) => {
    try {
      await del<{ ok: boolean }>(`/conversations/${id}`)
      if (currentConversationId === id) setCurrentConversationId(null)
      await refreshConversations()
    } catch {
      // ignore
    }
  }

  const handleConversationCreated = (id: string) => {
    setCurrentConversationId(id)
    refreshConversations()
  }

  const [syncResult, setSyncResult] = useState<SyncResult | null>(null)
  const [syncError, setSyncError] = useState<string | null>(null)

  const handleSync = async () => {
    setIsSyncing(true)
    setSyncResult(null)
    setSyncError(null)
    try {
      const result = await post<SyncResult>('/sync', { full: false })
      setSyncResult(result)
      fetchOverview().then(setOverview).catch(() => {})
      setTimeout(() => setSyncResult(null), 5000)
    } catch (err) {
      setSyncError(err instanceof Error ? err.message : '同步失败')
      setTimeout(() => setSyncError(null), 4000)
    } finally {
      setIsSyncing(false)
    }
  }

  const reader = { index: overview.index, open: setReaderPath }
  const current = moduleOf(activeTab)
  const currentSection = sectionOf(activeTab)
  const openIncidents = () => setIsIncidentsOpen(true)
  const badge = (compact?: boolean) => (
    <IncidentBadge count={incidents.data?.count ?? null} error={incidents.error} onOpen={openIncidents} compact={compact} />
  )
  const nav = {
    activeTab,
    setActiveTab: navigate,
    theme,
    setTheme,
    onOpenSearch: () => { setIsMenuOpen(false); setIsSearchOpen(true) },
    conversations,
    currentConversationId,
    onSelectConversation: (id: string) => { setIsMenuOpen(false); handleSelectConversation(id) },
    onNewConversation: handleNewConversation,
    onDeleteConversation: handleDeleteConversation,
    isSyncing,
    onSync: handleSync,
    onOpenIngest: () => setIsIngestOpen(true),
    onOpenIntegrate: () => setIsIntegratePanelOpen(true),
    onOpenExport: () => setIsExportOpen(true),
    integrateActive: integrateState.phase !== 'idle',
    collapsed: sidebarCollapsed,
    onToggleCollapse: toggleSidebarCollapsed,
  }

  const renderPage = () => {
    if (!current) return null
    if (current.status === 'planned') return <PlannedView module={current} onNavigate={navigate} />
    if (current.view) {
      const View = current.view
      return <View onNavigate={navigate} />
    }
    switch (activeTab) {
      case 'daily': return <DailyView dailies={overview.dailies} />
      case 'library': return <LibraryView title="知识库" counts={overview.counts} />
      case 'projects': return <LibraryView title="项目" board="07-Projects" counts={overview.counts} />
      case 'lab': return <LibraryView title="实验" board="11-Experiments" counts={overview.counts} />
      case 'dashboard': return <DashboardView setActiveTab={navigate} onPreviewEntry={openEntryById} />
      case 'ask': return (
        <AskView
          conversationId={currentConversationId}
          onConversationCreated={handleConversationCreated}
          onPreviewEntry={openEntryById}
        />
      )
      case 'quiz': return <QuizView onPreviewEntry={openEntryById} />
      case 'problems': return (
        <ProblemBankView
          onPreviewEntry={openEntryById}
          onStartExam={(exam) => { setExamData(exam); navigate('exam') }}
          setActiveTab={navigate}
        />
      )
      case 'exam': return (
        <ExamView
          examData={examData}
          onPreviewEntry={openEntryById}
          setActiveTab={navigate}
        />
      )
      case 'health': return <HealthView onPreviewEntry={openEntryById} />
      case 'graph': return <GraphView onPreviewEntry={openEntryById} />
      case 'interview': return (
        <InterviewView
          onPreviewEntry={openEntryById}
          genState={interviewGenState}
          genActions={interviewGenActions}
        />
      )
      case 'course': return (
        <CourseKnowledgeView
          onPreviewEntry={openEntryById}
          processState={courseProcessState}
          processActions={courseProcessActions}
        />
      )
      case 'topics': return <TopicExplorerView onPreviewEntry={openEntryById} />
      case 'rss': return <RSSView pullState={rssPullState} pullActions={rssPullActions} />
      default: return null
    }
  }

  return (
    <ReaderContext.Provider value={reader}>
      <div className="k-app flex h-[100dvh] flex-col md:flex-row">
        <NavSidebar {...nav} />

        {/* Narrow screens: a top bar with the menu, the section name, search and the 异常 badge. */}
        <div className="flex h-14 shrink-0 items-center gap-2 border-b border-k-line bg-k-sidebar px-2 md:hidden">
          <button onClick={() => setIsMenuOpen(true)} className="rounded-full p-2 text-k-ink2 hover:bg-k-sunk" aria-label="打开菜单" aria-expanded={isMenuOpen}>
            <Menu className="h-5 w-5" />
          </button>
          <span className="min-w-0 flex-1 truncate text-[16px] font-[650] text-k-ink">{currentSection.label}</span>
          <button onClick={() => setIsSearchOpen(true)} className="rounded-full p-2 text-k-ink3 hover:bg-k-sunk" aria-label="搜索">
            <Search className="h-5 w-5" />
          </button>
          <span className="pr-1">{badge(true)}</span>
        </div>
        {isMenuOpen && (
          <div className="fixed inset-0 z-50 flex md:hidden" role="dialog" aria-modal="true" aria-label="导航">
            <NavSidebar {...nav} variant="drawer" onClose={() => setIsMenuOpen(false)} />
            <div className="flex-1 bg-[color-mix(in_srgb,var(--k-ink)_28%,transparent)]" onClick={() => setIsMenuOpen(false)} />
          </div>
        )}

        {/* Single unified reading shell */}
        <main className="relative flex min-h-0 min-w-0 flex-1 flex-col bg-k-bg text-k-ink">
          {activeTab !== 'series' && <SectionBar activeTab={activeTab} onNavigate={navigate} badge={badge()} />}

          {activeTab === 'network' ? (
            <div className="min-h-0 flex-1 overflow-hidden">
              <NetworkGraphView onPreviewEntry={openEntryById} />
            </div>
          ) : activeTab === 'series' ? (
            <div className="min-h-0 flex-1 overflow-hidden">
              <SeriesView
                index={overview.index}
                selectedPath={seriesDocPath}
                onSelectPath={setSeriesDocPath}
                onOpenExternal={setReaderPath}
                mainSidebarCollapsed={sidebarCollapsed}
                onSetMainSidebarCollapsed={setSidebarCollapsedPersisted}
                badge={badge()}
              />
            </div>
          ) : activeTab === 'ask' ? (
            <div className="min-h-0 flex-1 overflow-hidden px-4 py-4 sm:px-10 sm:py-5">
              <div className="mx-auto flex h-full w-full max-w-[1180px] flex-col">
                {renderPage()}
              </div>
            </div>
          ) : (
            <div className="min-h-0 flex-1 overflow-y-auto scroll-smooth">
              <div className="px-4 pb-12 pt-4 sm:px-10 sm:pt-6">
                {renderPage()}
              </div>
            </div>
          )}
        </main>

        {/* Bottom-left sync toast (visible across every view, never collides with right drawers) */}
        {(syncResult || syncError) && (
          <div className="fixed bottom-5 left-4 z-30 max-w-md md:left-[256px]">
            {syncResult && (
              <div
                className="flex items-center gap-3 rounded-tile border px-4 py-2.5 text-[13px] shadow-md backdrop-blur animate-fade-in"
                style={{
                  background: 'var(--k-surface)',
                  borderColor: 'color-mix(in srgb, var(--k-ok) 40%, transparent)',
                }}
              >
                <span className="font-semibold text-k-ok">✓ 同步完成</span>
                <span className="text-k-ink3">
                  新增 <b className="k-num text-k-ok">{syncResult.new}</b>
                  {' · '}更新 <b className="k-num text-k-amber-ink">{syncResult.changed}</b>
                  {' · '}删除 <b className="k-num text-k-hot">{syncResult.deleted}</b>
                  {' · '}向量 <b className="k-num text-k-accent">{syncResult.vector_upserted}</b>
                </span>
                <button onClick={() => setSyncResult(null)} className="ml-auto text-k-ink4 hover:text-k-ink">关闭</button>
              </div>
            )}
            {syncError && (
              <div
                className="flex items-center gap-3 rounded-tile border px-4 py-2.5 text-[13px] shadow-md backdrop-blur animate-fade-in"
                style={{
                  background: 'var(--k-surface)',
                  borderColor: 'color-mix(in srgb, var(--k-hot) 40%, transparent)',
                }}
              >
                <span className="font-medium text-k-hot">✗ 同步失败：{syncError}</span>
                <button onClick={() => setSyncError(null)} className="ml-auto text-k-ink4 hover:text-k-ink">关闭</button>
              </div>
            )}
          </div>
        )}

        {isExportOpen && <ExportModal onClose={() => setIsExportOpen(false)} />}
        {isIngestOpen && (
          <IngestModal
            onClose={() => setIsIngestOpen(false)}
            onIngestComplete={(entryIds) => {
              if (entryIds.length > 0) {
                integrateActions.start(entryIds)
                setIsIntegratePanelOpen(true)
              }
            }}
          />
        )}
        <SearchOverlay
          open={isSearchOpen}
          onClose={() => setIsSearchOpen(false)}
          onSelectEntry={openEntryById}
          modules={MODULES}
          onNavigate={navigate}
        />
        {isIncidentsOpen && (
          <IncidentDrawer items={incidents.data?.items ?? []} error={incidents.error}
            onClose={() => setIsIncidentsOpen(false)} onNavigate={navigate} />
        )}
        {(isIntegratePanelOpen || integrateState.phase !== 'idle') && (
          <IntegrationPanel
            state={integrateState}
            actions={integrateActions}
            onClose={() => setIsIntegratePanelOpen(false)}
          />
        )}
        {readerPath && (
          <ReaderSheet
            path={readerPath}
            onClose={() => setReaderPath(null)}
            onOpenInSeries={(path) => {
              setReaderPath(null)
              setSeriesDocPath(path)
              navigate('series')
            }}
          />
        )}
      </div>
    </ReaderContext.Provider>
  )
}
