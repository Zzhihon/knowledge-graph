// Series discovery & structured curriculum definitions for the dedicated "专题" reader view.
import type { LibraryOverview } from './library'

export interface SeriesItem {
  key: string
  num?: number
  title: string
  path?: string // present when the markdown file already exists in the vault
  unitLabel?: string
  tier?: 1 | 2 | 3
}

export interface SeriesUnit {
  id: string
  label: string
  items: SeriesItem[]
}

export interface SeriesPart {
  id: string
  label: string
  units: SeriesUnit[]
}

export interface SeriesBook {
  slug: string
  title: string
  subtitle: string
  countUnit?: string
  intro?: SeriesItem
  parts: SeriesPart[]
  /** Flat ordered list of published items (intro first, then chapters) for Prev/Next navigation. */
  published: SeriesItem[]
  totalCount: number
}

interface PlannedPart {
  id: string
  label: string
  units: {
    id: string
    label: string
    questions: { num: number; title: string; tier: 1 | 2 | 3 }[]
  }[]
}

interface PlannedSeries {
  title: string
  subtitle: string
  introTitle: string
  countUnit: string
  parts: PlannedPart[]
}

const AI_GATEWAY_CURRICULUM: PlannedPart[] = [
  {
    id: 'part-1',
    label: '第一篇 · 认知全景与架构演进',
    units: [
      {
        id: 'u01',
        label: '01｜定位与生态分层',
        questions: [
          { num: 1, title: '什么是 AI 网关？市面上有哪些主流开源方案，它们是什么关系？', tier: 1 },
          { num: 2, title: 'Nginx、Kong、Envoy 已经能做反向代理、限流和负载均衡了，为什么还要专门造 AI 网关？', tier: 1 },
        ],
      },
      {
        id: 'u02',
        label: '02｜生命周期、拆分与演进',
        questions: [
          { num: 3, title: '在 Claude Code 里敲下回车到收到回答，一次请求在网关里经历了什么？', tier: 1 },
          { num: 4, title: '如果从零设计生产级 AI 网关，如何拆分数据面、控制面、Worker、侧车和插件？', tier: 1 },
          { num: 5, title: '从轻量中转脚本到组织级 AI 治理网关，AI 网关的架构经历了哪些演进？', tier: 3 },
        ],
      },
    ],
  },
  {
    id: 'part-2',
    label: '第二篇 · 多协议与 Coding Agent 深水区',
    units: [
      {
        id: 'u03',
        label: '03｜协议转换与 Agent 兼容',
        questions: [
          { num: 6, title: 'OpenAI、Anthropic 和 Gemini 协议差异在哪？如何避免 N×N 转换爆炸？', tier: 1 },
          { num: 7, title: '为什么普通聊天好好的，一接 Claude Code、Codex、Gemini CLI 就频繁报错？', tier: 1 },
        ],
      },
      {
        id: 'u04',
        label: '04｜全双工 WS 与客户端识别',
        questions: [
          { num: 8, title: '什么是 OpenAI Responses WebSocket？遇到不支持 WS 的上游怎么无缝降级？', tier: 2 },
          { num: 9, title: '网关如何精准识别客户端（防 SDK UA 吞噬）？本地工具为何要保真 Header 大小写？', tier: 2 },
        ],
      },
    ],
  },
  {
    id: 'part-3',
    label: '第三篇 · 智能路由、流式与高可用容错',
    units: [
      {
        id: 'u05',
        label: '05｜海量路由图、调度与缓存亲和',
        questions: [
          { num: 10, title: '网关如何在海量密钥中选出最终线路？密钥膨胀到十万级时路由表为什么会崩？', tier: 1 },
          { num: 11, title: '轮询、权重、最少连接、动态评分哪种更适合 AI 网关？新线路没数据怎么办？', tier: 2 },
          { num: 12, title: '为什么还要做「前缀缓存感知路由」？如何平衡缓存命中、负载均衡与多租户安全？', tier: 1 },
        ],
      },
      {
        id: 'u06',
        label: '06｜流式提交机、故障与断连耦合',
        questions: [
          { num: 13, title: '大模型流式输出底层是怎么工作的？为什么上游返回 HTTP 200 用户却没收到回答？', tier: 1 },
          { num: 14, title: '遇到 400、429、5xx、超时或半截断流怎么处理？重试、熔断和竞速边界在哪？', tier: 1 },
          { num: 15, title: '用户关掉窗口为何上游还在生成？断连取消、Live Replay 与竞速落败撞在一起怎么解？', tier: 2 },
        ],
      },
    ],
  },
  {
    id: 'part-4',
    label: '第四篇 · 企业治理：安全、限流与账务',
    units: [
      {
        id: 'u07',
        label: '07｜凭据、多租户与隐私安全扩展',
        questions: [
          { num: 16, title: '企业 API Key 网关和个人订阅账号池（Sub2API / CC Switch）有什么本质区别？', tier: 3 },
          { num: 17, title: '数据库都加了 tenant_id 为何还会串租户？开启 PostgreSQL RLS 有哪些生产大坑？', tier: 2 },
          { num: 18, title: 'Prompt 藏着源码和密钥，如何做流式脱敏、内容审核与零凭据 Wasm 插件扩展？', tier: 2 },
        ],
      },
      {
        id: 'u08',
        label: '08｜多维限流、双轨计费与金融账本',
        questions: [
          { num: 19, title: '为什么大模型限流不能只看 QPS？分布式防超卖怎么实现，Redis/Dragonfly 挂了怎么办？', tier: 1 },
          { num: 20, title: '一次请求上游试了三次还走了缓存，用户账单和供应商成本该怎么记？', tier: 1 },
          { num: 21, title: '输出长度未知如何金融级预扣结算？高并发账本热点锁和 PG 断链怎么扛？', tier: 2 },
        ],
      },
    ],
  },
  {
    id: 'part-5',
    label: '第五篇 · 可观测、极致性能与选型实战',
    units: [
      {
        id: 'u09',
        label: '09｜黄金指标、零堆隔离与长流发布',
        questions: [
          { num: 22, title: '为什么 HTTP 成功率 99.9% 用户仍在抱怨？如何建 AI 网关黄金指标与全链路排障？', tier: 2 },
          { num: 23, title: '为什么 QPS 才几十网关却频繁 OOM？如何做容量估算与「零堆拷贝」内存隔离？', tier: 2 },
          { num: 24, title: 'AI 网关如何无损滚动发布？一条跑了 15 分钟的 Codex 长流遇到 Pod 缩容怎么办？', tier: 3 },
        ],
      },
      {
        id: 'u10',
        label: '10｜竞品组合选型与系统设计压轴',
        questions: [
          { num: 25, title: '个人怎么在 Magpie 和 CC Switch 间选？团队如何在 New API、Sub2API、CCHP 间选型？', tier: 3 },
          { num: 26, title: '【系统设计压轴】如果让你为 500 人研发团队设计企业级 AI 网关，你会怎么做？', tier: 3 },
        ],
      },
    ],
  },
]

const CCH_HQ_CURRICULUM: PlannedPart[] = [
  {
    id: 'cch-part-1',
    label: '第一篇 · 产品全景、演进脉络与部署底座',
    units: [
      {
        id: 'cch-u01',
        label: '01｜定位、边界与开源生态',
        questions: [
          { num: 1, title: '从 CCH 到 CCHP：10k RPM 商业网关架构、DP/CP 分离与产品边界', tier: 1 },
          { num: 2, title: '开源中转网关一线横评：CCHP vs New API vs Sub2API vs CPA', tier: 1 },
        ],
      },
      {
        id: 'cch-u02',
        label: '02｜生产部署、存储调优与平滑迁移',
        questions: [
          { num: 3, title: 'CCHP 生产部署与资源调优：PG+TimescaleDB 硬约束、Dragonfly 避坑与磁盘治理', tier: 1 },
          { num: 4, title: '从 CCH / Sub2API / New API 平滑迁移到 CCHP 实战路径', tier: 2 },
        ],
      },
    ],
  },
  {
    id: 'cch-part-2',
    label: '第二篇 · 智能路由、多协议深水区与高并发性能',
    units: [
      {
        id: 'cch-u03',
        label: '03｜智能路由、竞速与上游伪流式排障',
        questions: [
          { num: 5, title: '全自动“搅拌机”：价格优先概率调度、时间衰减惩罚与真实倍率穿透', tier: 1 },
          { num: 6, title: '对冲竞速（Hedge）、上游伪流式超时与 Latency Load Shed 深度排障', tier: 2 },
        ],
      },
      {
        id: 'cch-u04',
        label: '04｜多协议兼容、WebSocket 与千万级性能调优',
        questions: [
          { num: 7, title: '多协议与 Coding Agent 兼容避坑：Responses WebSocket、Codex 与多模态端点', tier: 1 },
          { num: 8, title: '高并发网关极限性能优化实录：从 300GB 内存到 RLS 3.5MB 与 pgpool 雪崩', tier: 3 },
        ],
      },
    ],
  },
  {
    id: 'cch-part-3',
    label: '第三篇 · 计费账务、多租户治理与安全攻防',
    units: [
      {
        id: 'cch-u05',
        label: '05｜双轨倍率、预扣攻防与商业计费体系',
        questions: [
          { num: 9, title: '双轨倍率、动态预扣与「30 分钟响应缓存」计费攻防闭环', tier: 1 },
          { num: 10, title: '价格表同步、多币种汇率与企业级套餐/限额组合设计', tier: 2 },
        ],
      },
      {
        id: 'cch-u06',
        label: '06｜多租户拓扑、认证体系与全链路安全攻防',
        questions: [
          { num: 11, title: '组织/团队/分销拓扑、RBAC 动态继承与 Linux.do OAuth 认证避坑', tier: 2 },
          { num: 12, title: '内容安全护栏（JEV）、十层请求覆写、百万行源码审计与 DMCA 维权', tier: 3 },
        ],
      },
    ],
  },
  {
    id: 'cch-part-4',
    label: '第四篇 · 运维实战、AI-Native 工程与行业情报',
    units: [
      {
        id: 'cch-u07',
        label: '07｜Agent 运维与公测故障速查',
        questions: [
          { num: 13, title: 'Agent-Native 运维实战：CCHP CLI、OpenAPI、可观测性与创作工作台', tier: 2 },
          { num: 14, title: 'CCHP 公测高频 FAQ 与 20 类生产故障/错误码速查手册', tier: 1 },
        ],
      },
      {
        id: 'cch-u08',
        label: '08｜AI-Native 工程复盘与上游生态情报',
        questions: [
          { num: 15, title: '百万行项目的 AI-Native 研发复盘：20-Agent 并行、自建 300 vCPU CI 与去“AI 味”美学', tier: 3 },
          { num: 16, title: '模型验真（fakellms）与 2026 年末中转上游风控/号池生态观察', tier: 2 },
        ],
      },
    ],
  },
]

const SRE_K8S_OPS_CURRICULUM: PlannedPart[] = [
  {
    id: 'sre-part-1',
    label: '第一篇 · 架构边界、可靠性契约与运行底座',
    units: [
      {
        id: 'sre-u01',
        label: '01｜声明式所有权、证据分层与 SLO 契约',
        questions: [
          { num: 1, title: '怎么管清集群里“谁的组件、跑在哪、谁有权改”？为什么说 Argo Synced、Pod Ready、备份 Completed 都不能单独证明业务健康？', tier: 1 },
          { num: 2, title: 'SLI/SLO 与错误预算怎么定？HTTP 200 很多用户却断流怎么度量，预算烧多快触发限发？', tier: 1 },
        ],
      },
      {
        id: 'sre-u02',
        label: '02｜Linux 性能、cgroup 与磁盘驱逐排障',
        questions: [
          { num: 3, title: '机器负载高或容器频发 OOM/重启，怎么分辨内存泄漏、页缓存误报还是 CPU 限流？', tier: 1 },
          { num: 4, title: '节点磁盘满了会怎样？为什么根盘打爆服务全挂，K8s 却报 DiskPressure=False？Pod 卡在 Pending/Pulling 怎么查？', tier: 2 },
        ],
      },
    ],
  },
  {
    id: 'sre-part-2',
    label: '第二篇 · 集群底座、高可用网络与流量治理',
    units: [
      {
        id: 'sre-u03',
        label: '03｜集群故障域、控制面高可用与节点维护',
        questions: [
          { num: 5, title: '三节点 K8s 控制面丢一个故障域还能写吗？如何规划资源拓扑、防 etcd 脑裂与 VIP“假健康”？', tier: 2 },
          { num: 6, title: 'cordon、drain 和 PDB 各自管什么？节点补丁/内核升级怎样才不把线上业务打断？', tier: 2 },
        ],
      },
      {
        id: 'sre-u04',
        label: '04｜云原生网络转发、DNS 生命线与边缘入口',
        questions: [
          { num: 7, title: '服务偶发超时或建连失败，怎么从 DNS、TCP 三次握手一路查到 MTU 黑洞？', tier: 1 },
          { num: 8, title: 'Service 流量底层怎么转发（iptables/IPVS/eBPF）？切流 Gateway API 后出现 404/502 怎么逐跳定位？', tier: 1 },
        ],
      },
    ],
  },
  {
    id: 'sre-part-3',
    label: '第三篇 · 应用交付、GitOps 变更与零停机演进',
    units: [
      {
        id: 'sre-u05',
        label: '05｜大规模 GitOps 所有权治理与 SSA 深水区',
        questions: [
          { num: 9, title: '几十上百个应用怎么做 GitOps 治理？auto-sync 和 prune 敢不敢开，控制器宕机怎么自举恢复？', tier: 2 },
          { num: 10, title: 'kubectl apply 和 Server-Side Apply（SSA）底层差在哪？为什么升级 SSA 后反而出现字段删不掉或隐形抢权？', tier: 3 },
        ],
      },
      {
        id: 'sre-u06',
        label: '06｜无损发布、门禁反死锁与不停机改表',
        questions: [
          { num: 11, title: '滚动发布如何做到零中断？正在跑的长连接或流式请求遇到 Pod 缩容怎么平滑排空？', tier: 1 },
          { num: 12, title: '发布门禁、灰度与熔断怎么设计？遇到“安全门禁把救急修复自己拦在外面”怎么办？', tier: 2 },
          { num: 13, title: '线上不停机怎么改数据库表结构删列，又怎么防止 DDL 锁把线上事务拖进死锁？', tier: 1 },
        ],
      },
    ],
  },
  {
    id: 'sre-part-4',
    label: '第四篇 · 有状态数据底座、存储演进与真实灾备',
    units: [
      {
        id: 'sre-u07',
        label: '07｜云原生数据库高可用、切主死锁与 WAL 排障',
        questions: [
          { num: 14, title: '数据库到底能不能跑在 K8s 上？主库失联时，Operator 凭什么保证既不丢数据也不脑裂？', tier: 2 },
          { num: 15, title: '生产数据库 WAL 暴涨或复制延迟飙升，怎么区分“写太快”还是“归档/复制槽堵住了”？', tier: 3 },
        ],
      },
      {
        id: 'sre-u08',
        label: '08｜存储架构演进与「真可恢复」灾备演练',
        questions: [
          { num: 16, title: 'K8s 存储怎么选：local-path、分布式块/文件（Longhorn/Ceph）还是对象存储（S3）？', tier: 3 },
          { num: 17, title: '备份任务天天显示 Completed，你敢签字说能恢复吗？分层备份与灾备演练怎么做？', tier: 1 },
        ],
      },
    ],
  },
  {
    id: 'sre-part-5',
    label: '第五篇 · 统一观测底座：告警研判（稳）× 弹性降本（省）',
    units: [
      {
        id: 'sre-u09',
        label: '09｜03→4A：可观测管道、分级防误报告警与受控 AIOps',
        questions: [
          { num: 18, title: '指标、日志、链路、剖析怎么选型与控高基数？遥测管道有哪些隐形“吃数据”陷阱？', tier: 1 },
          { num: 19, title: '分级告警如何做到「不吵（双条件防误报/抑制）也不漏（防监控自盲）」？', tier: 2 },
          { num: 20, title: '从扁平监控到五层运维本体与受控 AIOps：如何消除告警蛛网、落地安全自愈？', tier: 3 },
        ],
      },
      {
        id: 'sre-u10',
        label: '10｜03→4B：容量弹性、资源预算与架构级降本（FinOps）',
        questions: [
          { num: 21, title: '队列越积越长，HPA 为什么反而缩容？怎么建立业务对齐的容量与弹性反馈模型？', tier: 2 },
          { num: 22, title: '集群容量治理与降本（FinOps）怎么落地？除了调小 requests，怎么防超卖撑爆节点、并用架构减法把资源打下来？', tier: 3 },
        ],
      },
    ],
  },
  {
    id: 'sre-part-6',
    label: '第六篇 · 故障闭环、全链路安全防呆与体系压轴',
    units: [
      {
        id: 'sre-u11',
        label: '11｜05 故障全生命周期：发现 · 评估 · 定位 · 止损 · 恢复 · 复盘',
        questions: [
          { num: 23, title: '线上爆发 P1 故障，如何走完「发现 → 评估 → 定位 → 止损 → 恢复」黄金 15 分钟？', tier: 1 },
          { num: 24, title: '讲一个最棘手的线上故障：怎么写无责复盘，并把教训反哺回「高危拦截与防呆底座」？', tier: 1 },
        ],
      },
      {
        id: 'sre-u12',
        label: '12｜贯穿底座的安全治理、零中断退役与 90 天体系设计压轴',
        questions: [
          { num: 25, title: '全链路安全治理怎么做？如何告别共享 admin.conf，管好密钥审计并破除密钥库“恢复死锁”？', tier: 2 },
          { num: 26, title: 'SRE 代码审查、高危拦截与供应链安全怎么落地到日常发布与准入层？', tier: 2 },
          { num: 27, title: '怎么零中断退役一个深耦合的遗留平台组件（如 Rancher 或旧消息中间件）？', tier: 3 },
          { num: 28, title: '【SRE 系统设计压轴】空降接手一家 50 人研发团队的生产集群，如何用 90 天搭起「边界与契约 → 底座与交付 → 统一观测 → 稳/省双轮 → 故障闭环 + 安全防呆」完整 SRE 体系？', tier: 3 },
        ],
      },
    ],
  },
]

const SERIES_CURRICULA: Record<string, PlannedSeries> = {
  'ai-gateway': {
    title: 'AI 网关面试题',
    subtitle: '5 大篇章 · 10 单元 · 26 道高频真题（以 CCHP 为主线，对标 5 大开源方案）',
    introTitle: '专题导读与 26 题全景目录',
    countUnit: '题',
    parts: AI_GATEWAY_CURRICULUM,
  },
  'sre-k8s-ops': {
    title: 'SRE 工程师面试题',
    subtitle: '6 大篇章 · 12 单元 · 28 道高频真题（服务全生命周期治理飞轮 × 双生产集群 59+ 事故）',
    introTitle: '专题导读与 28 题全景目录',
    countUnit: '题',
    parts: SRE_K8S_OPS_CURRICULUM,
  },
  'cch-hq': {
    title: 'CCH HQ 实战专题',
    subtitle: '4 大篇章 · 8 单元 · 16 篇一线实战与演进手册（v1.0.1 → v1.0.19.40）',
    introTitle: '专题导读与 16 篇全景目录',
    countUnit: '篇',
    parts: CCH_HQ_CURRICULUM,
  },
}

const FEATURED_SLUGS = ['ai-gateway', 'sre-k8s-ops', 'cch-hq'] as const
const SERIES_PREFIX = '09-Interview/'

/** Extract series slug if a vault path lives inside `09-Interview/<slug>/<file>.md`. */
export function seriesOfPath(path: string): string | null {
  if (!path.startsWith(SERIES_PREFIX)) return null
  const rest = path.slice(SERIES_PREFIX.length)
  const parts = rest.split('/')
  return parts.length >= 2 && parts[0] ? parts[0] : null
}

function leadingNumber(filename: string): number | null {
  const m = filename.match(/^(\d+)[-_]/)
  return m ? Number(m[1]) : null
}

function buildPlannedBook(
  slug: string,
  plan: PlannedSeries,
  entries: { title: string; path: string }[],
): SeriesBook {
  const byNum = new Map<number, { title: string; path: string }>()
  const extra: { title: string; path: string }[] = []
  for (const e of entries) {
    const fname = e.path.split('/').pop() ?? ''
    const n = leadingNumber(fname)
    if (n !== null && !byNum.has(n)) byNum.set(n, e)
    else extra.push(e)
  }

  const introFile = byNum.get(0)
  const intro: SeriesItem | undefined = introFile
    ? { key: `${slug}-intro`, num: 0, title: plan.introTitle, path: introFile.path, unitLabel: '专题导读' }
    : undefined

  const published: SeriesItem[] = []
  if (intro) published.push(intro)

  let totalCount = intro ? 1 : 0
  const parts: SeriesPart[] = plan.parts.map((part) => ({
    id: part.id,
    label: part.label,
    units: part.units.map((unit) => ({
      id: unit.id,
      label: unit.label,
      items: unit.questions.map((q) => {
        totalCount += 1
        const hit = byNum.get(q.num)
        const item: SeriesItem = {
          key: `${slug}-q-${q.num}`,
          num: q.num,
          title: hit ? hit.title.replace(/^\d+\.\s*/, '') : q.title,
          path: hit?.path,
          unitLabel: unit.label,
          tier: q.tier,
        }
        if (hit) published.push(item)
        return item
      }),
    })),
  }))

  if (extra.length > 0) {
    const extraItems: SeriesItem[] = extra.map((e, i) => {
      totalCount += 1
      const item: SeriesItem = { key: `${slug}-extra-${i}`, title: e.title, path: e.path, unitLabel: '扩展附录' }
      published.push(item)
      return item
    })
    parts.push({
      id: `${slug}-part-extra`,
      label: '附录与扩展',
      units: [{ id: `${slug}-u-extra`, label: '补充篇目', items: extraItems }],
    })
  }

  return {
    slug,
    title: plan.title,
    subtitle: plan.subtitle,
    countUnit: plan.countUnit,
    intro,
    parts,
    published,
    totalCount,
  }
}

/** Build all available series books from the library overview index (auto-discovers new chapters & new series). */
export function buildSeriesBooks(index: LibraryOverview['index']): SeriesBook[] {
  // Deduplicate by path since overview.index maps both stem and frontmatter id to the same tuple.
  const bySeries = new Map<string, Map<string, { title: string; path: string }>>()
  for (const [title, path] of Object.values(index)) {
    const slug = seriesOfPath(path)
    if (!slug) continue
    if (!bySeries.has(slug)) bySeries.set(slug, new Map())
    bySeries.get(slug)!.set(path, { title, path })
  }

  // Always show featured curricula first in stable order, then any other discovered series folders.
  const slugs = Array.from(new Set<string>([...FEATURED_SLUGS, ...bySeries.keys()]))
  const books: SeriesBook[] = []

  for (const slug of slugs) {
    const entries = Array.from(bySeries.get(slug)?.values() ?? []).sort((a, b) => a.path.localeCompare(b.path))
    const plan = SERIES_CURRICULA[slug]
    if (plan) {
      books.push(buildPlannedBook(slug, plan, entries))
      continue
    }

    // Generic auto-discovered series folder under 09-Interview/<slug>/
    if (entries.length === 0) continue
    const items: SeriesItem[] = entries.map((e, idx) => {
      const fname = e.path.split('/').pop() ?? ''
      const n = leadingNumber(fname)
      return {
        key: `${slug}-${idx}`,
        num: n ?? idx + 1,
        title: e.title,
        path: e.path,
        unitLabel: slug,
      }
    })
    books.push({
      slug,
      title: slug.replace(/[-_]+/g, ' '),
      subtitle: `${items.length} 篇文章`,
      countUnit: '篇',
      parts: [{ id: `${slug}-all`, label: '全部章节', units: [{ id: `${slug}-u1`, label: '目录', items }] }],
      published: items,
      totalCount: items.length,
    })
  }

  return books
}
