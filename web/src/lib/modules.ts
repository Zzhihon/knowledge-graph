// Single source of truth for kg-web navigation: 4 groups, 9 top-level sections, and 26 leaf routes.
// Leaf `module.id` values remain the URL hash & `onNavigate()` keys so every bookmark, deep link
// (`#artifacts&open=...`, `#library&read=...`), and in-app jump stays 100% backward-compatible.
import type { ComponentType } from 'react'
import {
  Zap, List, LayoutGrid, FlaskConical, Search, Share2, Boxes, GitMerge, LayoutDashboard, AlertTriangle, Rss,
  Play, Library, Briefcase, GraduationCap, Inbox, Workflow, ClipboardCheck, Home, Server, Globe, Package,
  Siren, FolderKanban, FileText, Brain, Compass, ShieldCheck, BookOpen,
} from 'lucide-react'
import HubView from '../views/HubView'
import RulesRunsView from '../views/RulesRunsView'
import EvalLabelView from '../views/EvalLabelView'
import MemoryView from '../views/MemoryView'
import OverviewView from '../views/OverviewView'
import ServicesView from '../views/ServicesView'
import EgressView from '../views/EgressView'
import InProgressView from '../views/InProgressView'
import ArtifactsView from '../views/ArtifactsView'
import IncidentsView from '../views/IncidentsView'

export const GROUPS = ['工作台', '知识', '管控', '学习'] as const
export type Group = (typeof GROUPS)[number]

/** Groups collapsed by default in the sidebar (auto-expanded when an inner page is active). */
export const COLLAPSIBLE_GROUPS: ReadonlySet<Group> = new Set<Group>(['学习'])

/** What a registered view may receive. Keep it this small so modules plug in without App changes. */
export interface ModuleViewProps { onNavigate: (id: string) => void }

export interface Section {
  id: string
  group: Group
  label: string
  icon: ComponentType<{ className?: string }>
}

export interface Module {
  id: string
  section: string
  label: string
  /** Shorter label shown on SectionBar sub-tabs when distinct from `label`. */
  tabLabel?: string
  /** For hidden sub-pages (e.g. `exam`), which sibling sub-tab stays highlighted. */
  under?: string
  /** Optional legacy hash aliases resolving to this module. */
  aliases?: string[]
  icon: ComponentType<{ className?: string }>
  status: 'live' | 'planned'
  /** The issue that builds or tracks it. */
  issue?: number
  /** Rendered as <view onNavigate={…} />. Pages that need App state are rendered in App.tsx instead. */
  view?: ComponentType<ModuleViewProps>
  /** One line for planned pages and the page search. */
  blurb?: string
  /** Reachable from another page but not listed as a sub-tab or in ⌘K page hits. */
  hidden?: boolean
}

export const SECTIONS: Section[] = [
  { id: 'overview', group: '工作台', label: '总览', icon: Home },
  { id: 'ask', group: '工作台', label: '问答', icon: Search },
  { id: 'inprogress', group: '工作台', label: '进行中', icon: FolderKanban },

  { id: 'library', group: '知识', label: '知识库', icon: List },
  { id: 'series', group: '知识', label: '专题', icon: BookOpen },
  { id: 'review', group: '知识', label: '审核', icon: ShieldCheck },
  { id: 'explore', group: '知识', label: '洞察', icon: Compass },

  { id: 'ops', group: '管控', label: '管控面', icon: Server },
  { id: 'automation', group: '管控', label: '自动化', icon: Workflow },

  { id: 'study', group: '学习', label: '学习', icon: GraduationCap },
]

export const MODULES: Module[] = [
  // 工作台
  { id: 'overview', section: 'overview', label: '总览', icon: Home, status: 'live', issue: 11, view: OverviewView,
    blurb: '要你处理的、出问题的、在推进的' },
  { id: 'ask', section: 'ask', label: '探索与问答', icon: Search, status: 'live',
    blurb: '基于本地知识库的混合检索与多轮问答' },
  { id: 'inprogress', section: 'inprogress', label: '项目与会话', icon: FolderKanban, status: 'live', issue: 5, view: InProgressView,
    blurb: '最近活跃的项目和会话，哪些在等你回答' },

  // 知识
  { id: 'library', section: 'library', label: '知识库', tabLabel: '全部', icon: List, status: 'live',
    blurb: '全库条目时间流与板块筛选' },
  { id: 'daily', section: 'library', label: '日报', tabLabel: '日报', icon: Zap, status: 'live',
    blurb: '每日知识与工作进展简报' },
  { id: 'projects', section: 'library', label: '项目', tabLabel: '项目', icon: LayoutGrid, status: 'live',
    blurb: '07-Projects 项目档案' },
  { id: 'lab', section: 'library', label: '实验', tabLabel: '实验', icon: FlaskConical, status: 'live',
    blurb: '11-Experiments 实验记录' },

  { id: 'series', section: 'series', label: '技术专题', tabLabel: '专题', icon: BookOpen, status: 'live',
    blurb: '系统化面试与技术专题沉浸式阅读（按篇/单元展开目录与页内大纲）' },

  { id: 'memory', section: 'review', label: '记忆审核', tabLabel: '记忆', icon: Brain, status: 'live', view: MemoryView,
    blurb: '审核跨宿主候选记忆、争议、Dreaming 与 L0 核心规则' },
  { id: 'eval', section: 'review', label: '评测集', tabLabel: '评测集', icon: ClipboardCheck, status: 'live', issue: 8, view: EvalLabelView,
    blurb: '审核检索评测集标注' },

  { id: 'network', section: 'explore', label: '知识网络', tabLabel: '网络', icon: Share2, status: 'live',
    blurb: '力导向交互图谱与关联浏览' },
  { id: 'topics', section: 'explore', label: '主题总览', tabLabel: '主题', icon: Boxes, status: 'live',
    blurb: '按技术域浏览核心知识与结构' },
  { id: 'graph', section: 'explore', label: '图谱演进', tabLabel: '演进', icon: GitMerge, status: 'live',
    blurb: '链接建议、演进 diff、跨域洞察与反链' },
  { id: 'health', section: 'explore', label: '知识体检', tabLabel: '知识体检', icon: AlertTriangle, status: 'live',
    blurb: '扫描过时、薄弱与未验证草稿条目' },

  // 管控
  { id: 'services', section: 'ops', label: '本地服务', tabLabel: '服务', icon: Server, status: 'live', issue: 3, view: ServicesView,
    blurb: '本机的 launchd 任务和监听端口：哪些在跑、哪些挂了、24 小时可用性' },
  { id: 'egress', section: 'ops', label: '出口', tabLabel: '出口', icon: Globe, status: 'live', issue: 4, view: EgressView,
    blurb: '代理出口探测记录：哪一段断了、出口身份对不对' },
  { id: 'incidents', section: 'ops', label: '事故', tabLabel: '事故', icon: Siren, status: 'live', issue: 9, view: IncidentsView,
    blurb: '事故的开、关、证据和自愈记录，结案后沉淀成知识条目' },
  { id: 'artifacts', section: 'ops', label: '工件', tabLabel: '工件', icon: Package, status: 'live', issue: 6, view: ArtifactsView,
    blurb: '分享出去的页面和文件：在哪、谁能看、有没有敏感内容' },

  { id: 'hub', section: 'automation', label: '中台', tabLabel: '中台', icon: Inbox, status: 'live', issue: 8, view: HubView,
    blurb: '待处理卡片、花费和处理过的卡片' },
  { id: 'rules', section: 'automation', label: '规则与运行', tabLabel: '规则与运行', icon: Workflow, status: 'live', issue: 8, view: RulesRunsView,
    blurb: '定时和事件规则与运行记录' },
  { id: 'rss', section: 'automation', label: 'RSS 摄取', tabLabel: 'RSS 摄取', icon: Rss, status: 'live',
    blurb: '订阅源拉取与知识入库' },

  // 学习（默认折叠）
  { id: 'dashboard', section: 'study', label: '学习概览', tabLabel: '学习概览', icon: LayoutDashboard, status: 'live',
    blurb: '知识库统计、待复习计数与 SM-2 置信度分布' },
  { id: 'quiz', section: 'study', label: '间隔测验', tabLabel: '测验', icon: Play, status: 'live',
    blurb: '基于 SM-2 间隔重复的知识自测' },
  { id: 'problems', section: 'study', label: '算法题库', tabLabel: '算法题', icon: Library, status: 'live',
    blurb: '算法题解管理与组卷练习' },
  { id: 'interview', section: 'study', label: '面试题库', tabLabel: '面试题', icon: Briefcase, status: 'live',
    blurb: '高频面试题与专题模拟生成' },
  { id: 'course', section: 'study', label: '课程知识', tabLabel: '课程', icon: GraduationCap, status: 'live',
    blurb: '课程资料提炼与结构化整理' },
  { id: 'exam', section: 'study', label: '模拟面试', icon: FileText, status: 'live', hidden: true, under: 'problems' },
]

export const DEFAULT_MODULE = 'overview'

const SECTION_BY_ID = new Map(SECTIONS.map((s) => [s.id, s]))
const MODULE_BY_ID = new Map(MODULES.map((m) => [m.id, m]))
const ALIAS_TO_ID = new Map<string, string>()
for (const m of MODULES) {
  for (const alias of m.aliases ?? []) ALIAS_TO_ID.set(alias, m.id)
}

export const moduleOf = (id: string): Module | undefined => MODULE_BY_ID.get(id)
export const isLive = (id: string): boolean => MODULE_BY_ID.get(id)?.status === 'live'
export const sectionById = (id: string): Section | undefined => SECTION_BY_ID.get(id)
export const sectionOf = (leafId: string): Section => {
  const mod = MODULE_BY_ID.get(leafId)
  return (mod && SECTION_BY_ID.get(mod.section)) || SECTIONS[0]
}
export const childrenOf = (sectionId: string): Module[] =>
  MODULES.filter((m) => m.section === sectionId && !m.hidden)

/** Resolve a leaf id, alias, or section id into a concrete leaf module id. */
export const resolve = (id: string, lastBySection?: Record<string, string>): string => {
  if (MODULE_BY_ID.has(id)) return id
  const aliased = ALIAS_TO_ID.get(id)
  if (aliased && MODULE_BY_ID.has(aliased)) return aliased
  if (SECTION_BY_ID.has(id)) {
    const remembered = lastBySection?.[id]
    if (remembered && MODULE_BY_ID.get(remembered)?.section === id) return remembered
    return childrenOf(id)[0]?.id ?? DEFAULT_MODULE
  }
  return DEFAULT_MODULE
}

/** Sidebar section groups in display order. */
export const groupedSections = (): [Group, Section[]][] =>
  GROUPS.map((g) => [g, SECTIONS.filter((s) => s.group === g)] as [Group, Section[]]).filter(
    ([, ss]) => ss.length > 0,
  )

export { issueUrl } from './overview'
