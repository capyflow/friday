<script setup>
// 工作区（ACP）：左侧「工作区 → 会话」两级栏，右侧进入某个会话后是原来的对话时间线。
// 工作区 = 一组目录（第一个是主目录）；会话在工作区里创建，创建时选 agent 工具与主目录，
// 之后不可切换（换 = 再建一个会话），工作区其余目录作为 additionalDirectories 扩展根下发
// （agent 声明支持才生效，生效情况在会话头部明说）。SSE 帧协议与聊天页一致，时间线块复用
// TimelineBlocks/blocks.js；status 帧显示在"输入中"气泡里（启动 agent /
// 重接会话等生命周期占位）。note 行是服务端投影的系统标注（上下文已重置、
// 中断原因），灰字居中展示。
// 一个会话正在回答时照样可以切到别的会话继续派活：会话状态按 thread 分开放
// （见下方 states），切走不打断进行中的一轮，各会话自己写自己的缓冲，列表上
// 标出哪几个正在生成。
// 事件驱动（2026-11-11 起）：与聊天页、手机端共用同一条事件流——会话 key 是
// acp:<threadID>。以前这里自己建 SSE 连接消费帧，发起端独占，手机端问的
// 东西桌面端看不见；现在提交与订阅分离，两端都从 /api/events/stream 收。
// 在 App 里用 v-show 常驻（同聊天页）：切换左侧导航不卸载组件，进行中的一轮
// SSE 与滚动位置都不会丢。首次打开先拉配置/列表，拿到结果前显示加载态，
// 不能把"还没加载完"当成"功能未开启"。
import { computed, nextTick, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { api, authFailed } from '../api.js'
import { authHeaders, mediaURL } from '../auth.js'
import { popIn } from '../anim.js'
import { turnTotalText, answerText, histBlocks, turnOutcome } from '../blocks.js'
import { feedRate, fmtRate } from '../speed.js'
import { createFootScrollKeep } from '../scrollkeep.js'
import { subscribe, clientId, deviceLabel } from '../events.js'
import { applyEvent, replayLiveTurn, GOAL_STATUS_LABEL } from '../turnevents.js'
import { ago, fmtTokens } from '../format.js'
import { getPref, setPref } from '../prefs.js'
import { store, toast } from '../store.js'
import { setActivity, summarizeThreads } from '../activity.js'
import { statusOf, summarize } from '../sessionStatus.js'
import SessionStatusBadge from './SessionStatusBadge.vue'
import TimelineBlocks from './TimelineBlocks.vue'
import CopyMessageButton from './CopyMessageButton.vue'
import ChatComposer from './ChatComposer.vue'
import DirPickerDialog from './DirPickerDialog.vue'
import SelectBox from './SelectBox.vue'
import FilePreviewDrawer from './FilePreviewDrawer.vue'
import ImageLightbox from './ImageLightbox.vue'
import WorkspaceTools from './WorkspaceTools.vue'

const threads = ref([])
const workspaces = ref([])     // 工作区（一组目录 + 挂在它下面的会话）
const acp = ref(null)          // /api/acp/threads 回带的配置（enabled/agents…）
const loaded = ref(false)      // 配置/列表是否已拉到：加载中 ≠ 功能未开启
const loadError = ref('')      // 首次加载失败原因（可重试）
const currentId = ref('')      // 正在"显示"哪个会话（thread）
const currentWsId = ref('')    // 正在展开哪个工作区（'' = 全收起）
// 右侧工具面板：终端、文件、改动、Git 管理、项目记忆、验证收在同一列里
// （参考 ZCode 的右侧面板：一列面板 + 若干标签，而不是每个工具各开一个抽屉）。
// 面板自己管三种形态——窄图标条（默认）/ 并排两栏 / 展开视图（左边会话、右边
// 工具视图）；这里只留一个入口按钮与「面板开着没有」的显示态。
// 面板组件常驻（不卸载），收起只是 v-show：终端的 WebSocket、xterm 实例与内容
// 都留着，切标签也不打断连接。
const tools = ref(null)
// 面板开着没有（收成图标条时是 false）：入口按钮的按下态靠它。
const toolsOpen = ref(false)
function toggleTools() {
  tools.value?.toggle()
}
// focus 态要收窄左列：布局量由面板报上来，这里套到会话列上。
const toolsFocus = ref(false)
const toolsChatW = ref(0)
function onToolsLayout(layout) {
  toolsFocus.value = !!(layout && layout.focus)
  toolsChatW.value = (layout && layout.chatW) || 0
  toolsOpen.value = !!(layout && layout.open)
}
// 左栏两种视图（照主流 agent 工具的项目栏习惯）：按工作区分组 / 跨工作区按最近活动
const VIEW_KEY = 'friday-acp-view'
const SEEN_KEY = 'friday-acp-seen'
const view = ref(readView())
function readView() {
  const v = getPref(VIEW_KEY)
  return v === 'recent' ? 'recent' : 'grouped'
}
function setView(v) {
  view.value = v
  setPref(VIEW_KEY, v)
}
// 每条会话上次被打开的时刻（未读判定用）：本机展示偏好，跟着 prefs 一起冷备
const SEEN_TURN_KEY = 'friday-acp-seen-turn'
const seen = reactive(readSeen())
const seenTurn = reactive(readSeenTurn())
function readSeen() {
  const out = {}
  try {
    const raw = JSON.parse(getPref(SEEN_KEY) || '{}')
    for (const [k, v] of Object.entries(raw)) if (typeof v === 'string') out[k] = v
  } catch { /* 坏数据当没记录 */ }
  return out
}
function readSeenTurn() {
  const out = {}
  try {
    const raw = JSON.parse(getPref(SEEN_TURN_KEY) || '{}')
    for (const [k, v] of Object.entries(raw)) if (typeof v === 'string') out[k] = v
  } catch { /* 坏数据当没记录 */ }
  return out
}
function markSeen(id) {
  const t = threads.value.find(x => x.id === id)
  const at = (t?.updatedAt) || new Date().toISOString()
  seen[id] = at
  // 失败/停止保留到「用户打开过这条会话」为止：记下确认时刻，末轮比它早就不再亮。
  // 用服务端的 updatedAt（≈ 末轮落盘时刻），不拿本机时钟——两端时差会让提示赖着不走。
  seenTurn[id] = at
  // 只留当前还存在的会话，别的设备/重装后不留脏键（prefs 单值上限 8KB）
  const live = new Set(threads.value.map(x => x.id))
  for (const k of Object.keys(seen)) if (!live.has(k)) delete seen[k]
  for (const k of Object.keys(seenTurn)) if (!live.has(k)) delete seenTurn[k]
  setPref(SEEN_KEY, JSON.stringify(seen))
  setPref(SEEN_TURN_KEY, JSON.stringify(seenTurn))
}
function isUnread(t) {
  if (t.id === currentId.value) return false
  const at = seen[t.id]
  return !!at && !!t.updatedAt && t.updatedAt > at
}
const showAllWs = reactive(new Set()) // 展开了全部会话的工作区（再点一次「收起会话」移出）
const SESSION_PREVIEW = 3             // 每组默认先露出最近 3 条会话
const scroller = ref(null)
const footEl = ref(null)
// 底栏（输入框）变高时把滚动位置跟着挪：对话跟着输入框一起平移，不抖。
let stopKeep = null
const creatingWs = ref(false)  // 新建工作区表单展开
const wsForm = reactive({ name: '', dirs: [] })
const sessionFor = ref('')     // 正在新建会话的工作区 id（'' = 没在建）
const sessionForm = reactive({ agent: '', title: '' })
const sessionNameInput = ref(null)
const sessionWs = computed(() => workspaces.value.find(w => w.id === sessionFor.value) || null)
// 删除确认弹窗：{ kind:'thread'|'workspace', id, title, count }；null = 没打开
const pendingDelete = ref(null)
const deleteDlg = ref(null)        // 确认弹窗本体（打开时接住焦点，回车才能直达确认）
const rename = reactive({ open: false, id: '', title: '', saving: false }) // 重命名弹窗（暂存）
const renameInput = ref(null)
const fileInput = ref(null)
const fileDrawer = ref(null)       // 文件预览抽屉（时间线里点文件路径 chip 打开）

const imgLightbox = ref(null)      // 附件全图预览层（气泡上方的缩略图点开）

/* 每个 thread 一份前端态：消息缓冲、进行中的一轮、能力清单、上下文水位、输入草稿、
   待发的图片。currentId 只是"现在显示哪一份"——切换 thread 不打断别的 thread 正在
   跑的一轮：它的 SSE 继续往自己的缓冲里写，切回去就是实时进度（服务端同一 thread
   的 turn 串行、不同 thread 可并行）。
   AbortController 放在响应式之外：原生对象经 proxy 调用 abort() 会丢内部状态。 */
const states = reactive({})    // thread id -> 该会话的前端态
const inflight = new Map()     // thread id -> AbortController
const threadSubs = new Map() // thread id -> 事件订阅句柄
const threadSeqs = new Map()   // thread id -> 最后收到的事件序号（重连时续传）
const turnTotals = new Map()  // thread id -> 本轮 token 汇总（事件流带回）
// 停止要停「这个会话」正在跑的那一轮：turnId 按会话存，不能做成全局变量——
// 在 A 会话发完消息再去 B 会话发一条，全局值会被 B 覆盖，回到 A 点停止就会
// 拿 B 的 turnId 去停 A，后端如实拒绝（"正在跑的不是这一轮"）。
const device = deviceLabel()  // 设备标签：另一端看到消息时标「来自手机端」

// 正在显示的会话同步到全局：审批卡据此判断卡片是否属于当前对话（不属于就收进
// 右上角提示、点击跳过来），不依赖 WorkspaceView 的内部状态。
watch(currentId, id => { store.acpCurrentThread = id }, { immediate: true })

function stateOf(id) {
  if (!id) return null
  if (!states[id]) {
    states[id] = {
      fetching: false,  // 取历史在路上（连点列表不重复发 GET）
      messages: [],
      phase: 'idle',    // idle | streaming —— 这一会话自己的一轮
      turnId: '',       // 本端最近一次提交的 turnId
      runningTurnId: '', // 事件流确认正在跑的 turnId（另一端点发起时也能停）
      caps: null, capsLoading: false, capBusy: false,
      ctx: null,        // { used, size }；null = 该 agent 未上报
      goal: null,       // 目标模式状态块（ThreadGoal），thread.goal.updated 事件驱动
      session: null,    // { cwd, dirs, extra, known, additionalDirectories } —— 目录生效情况
      // 草稿从本地暂存恢复（见下方 DRAFT_PREFIX）：任何把会话前端态销毁重建的
      // 路径都不该吞掉用户正在打的字（闪念笔记 2026-12-10 的队列 bug）。
      draft: draftBackup(id), pending: [], // 输入草稿与待发的图片也按会话分开
      queue: [],        // 服务端队列快照：{ turnId, text, position, images, imageIds }——两端同一份
      queuePaused: false, // 队列是否暂停（服务端状态，两端同步）
      editingTurnId: '', // 正在行内编辑的那一条（空 = 没在编辑）
      editDraft: '',    // 行内编辑的草稿文字
      typing: null,     // 「输入中」占位气泡：从提交一直挂到这一轮回第一个字

    }
  }
  return states[id]
}
function dropState(id) {  // 会话没了，事件流也要收掉——留着连接会在内核里积一条没人读的连接。
  unsubscribeThread(id, true) // 状态要销毁了，别管还在不在生成，订阅必须退
  const st = states[id]
  if (!st) return
  // 缓冲里的对象 URL 用完即释放（含排着没发的图片）
  for (const p of st.pending) URL.revokeObjectURL(p.url)
  try { localStorage.removeItem(DRAFT_PREFIX + id) } catch { /* 忽略 */ }
  // 队列在服务端，图片由服务端暂存：这里没有要释放的对象 URL。
  delete states[id]
}

// 草稿本地暂存：按会话存 localStorage，写入节流 300ms。恢复点在 stateOf 的
// 创建分支里——只要前端态被销毁重建（加载失败 dropState、页面刷新等），下次
// 打开这条会话时草稿自动回来。
const DRAFT_PREFIX = 'acp-draft-'
function draftBackup(id) {
  try { return localStorage.getItem(DRAFT_PREFIX + id) || '' } catch { return '' }
}
let draftSaveTimer = null
function persistDraft(id, text) {
  try { localStorage.setItem(DRAFT_PREFIX + id, text) } catch { /* 存不下就算了 */ }
}
const cur = computed(() => stateOf(currentId.value))
const messages = computed(() => (cur.value ? cur.value.messages : []))
// 工具面板入口：时间线里的“本轮改动”直接落到对应轮次，
// “记到项目记忆”把面板切到记忆页并起草一条。都走右侧那一列，不再另开抽屉。
function openTurnChanges(turnId) {
  if (!current.value) return
  tools.value?.open('changes', turnId)
}
function rememberMessage(m) {
  const body = m.text || answerText(m.blocks || [])
  if (!body) return
  tools.value?.openMemory({ title: current.value?.title || '项目约定', body })
}

function onChangesReverted(turnId) {
  for (const m of messages.value) {
    if (m.role === 'bot' && m.changes && m.changes.turnId === turnId) {
      m.changes.revertedAt = new Date().toISOString()
    }
  }
}
const phase = computed(() => (cur.value ? cur.value.phase : 'idle'))
const busy = computed(() => phase.value === 'streaming')
const caps = computed(() => (cur.value ? cur.value.caps : null))
const capsLoading = computed(() => !!(cur.value && cur.value.capsLoading))
const capBusy = computed(() => !!(cur.value && cur.value.capBusy))
const ctx = computed(() => (cur.value ? cur.value.ctx : null))
const pendingImages = computed(() => (cur.value ? cur.value.pending : []))
const input = computed({
  get: () => (cur.value ? cur.value.draft : ''),
  set: v => { if (cur.value) cur.value.draft = v },
})
watch(input, v => {
  const id = currentId.value
  if (!id) return
  if (draftSaveTimer) clearTimeout(draftSaveTimer)
  draftSaveTimer = setTimeout(() => persistDraft(id, v), 300)
})
// 后台正在生成的会话（列表据此标"生成中"）。本地 phase 是权威（事件流驱动、
// 轮末精确归位）；服务端 state 是补充——手机端发起的轮本端没提交过也没订阅过，
// 本地 phase 一直是 idle，不看服务端就会"明明还在跑却没有任何生成中标记"。
// 服务端值只在 load() 时刷新，恰好每次轮末都会刷，够新。
function generating(id) {
  const st = states[id]
  if (st && st.phase === 'streaming') return true
  const t = threads.value.find(x => x.id === id)
  return !!t && (t.state === 'running' || t.state === 'queued')
}

// statusFor 把服务端事实（state / lastTurn / pendingApprovals）+ 本端事件流 +
// 已确认终态合成一个展示状态。列表、分组头、会话头都从这一份走，模板里不再
// 拼条件——两端一致靠的就是这里只有一份判定。
function statusFor(t, ignoreSeen = false) {
  if (!t) return statusOf({ thread: {} })
  const st = states[t.id]
  return statusOf({
    thread: t,
    live: st ? { streaming: st.phase === 'streaming', queued: !!(st.queue && st.queue.length) } : null,
    approvals: t.pendingApprovals || 0,
    unread: t.id !== currentId.value && isUnread(t),
    seenTurnAt: ignoreSeen ? '' : (seenTurn[t.id] || ''),
  })
}
// 分组头/导航角标的汇总：同一会话只按最高优先级的那个状态计一次。
// 必须包一层箭头函数：map 会把下标当第二个参数传进去，正好落到 statusFor 的
// ignoreSeen 上——第 2 条起的会话都忽略「已确认的末轮」，分组头的失败/停止就永远不消。
function wsSummary(id) { return summarize(wsThreadsWithOrder(id).map(t => statusFor(t))) }
// 会话头不按「已确认」收起终态：用户正看着这一轮，失败/停止正是他要的信息，
// 旁边还带着重试。列表行才需要「打开过就不亮」。
const curStatus = computed(() => (current.value ? statusFor(current.value, true) : null))
// 执行中已用时：服务端给了本轮开始时刻就按它算，每秒刷新一次；别自己起停表，
// 切到别的会话再切回来还要对得上。
const nowMs = ref(Date.now())
const curElapsed = computed(() => {
  const t = current.value
  if (!t || !curStatus.value || curStatus.value.id !== 'running') return 0
  const start = t.turnStartedAt ? Date.parse(t.turnStartedAt) : 0
  if (!start) return 0
  return Math.max(0, (nowMs.value - start) / 1000)
})

/* 会话能力（统一清单）：后端把 configOptions 与协议原生 models/modes 归一成
   Capability 列表（kind=model/thought_level/approval_mode/other），切换按
   source 路由到 set_config_option / set_model / set_mode。协议可选能力——
   agent 不支持的能力直接缺席，对应 chip 不渲染。选中线程即拉清单（Zed 同款：
   不发消息也能切模型/思考强度）——清单只能在建会话后获得，GET 会顺带把 agent
   拉起建会话（新线程因此「选中即启动」，冷启动期间显示加载 chip），之后每轮
   结束刷新。 */
const capOpen = ref('')         // 展开中的能力 id（'' = 全收起）
const capWrap = ref(null)

const CAP_LABEL = { model: '模型', thought_level: '思考强度', approval_mode: '审批模式' }
function capLabel(cap) { return CAP_LABEL[cap.kind] || cap.name }
// capNameById 按能力 id 给中文名（新建会话的提示里要说清沿用了哪几项）。
function capNameById(id) { return id.startsWith('other:') ? '其他设置' : (CAP_LABEL[id] || id) }
function capCurrentName(cap) {
  return (cap.values || []).find(v => v.value === cap.currentValue)?.name || cap.currentValue
}
// 当前取值的积分消耗系数（CodeBuddy 的模型清单会带，形如 ×0.69）；没报就是空。
function capCurrentCredits(cap) {
  return (cap.values || []).find(v => v.value === cap.currentValue)?.credits || ''
}
function capTitle(cap) {
  const cr = capCurrentCredits(cap)
  return capLabel(cap) + '：' + capCurrentName(cap) + (cr ? '（' + cr + '）' : '')
}
// kind → 图标路径（stroke 风格，currentColor；未知 kind 用滑块兜底）
const CAP_ICON = {
  model: '<rect x="6" y="6" width="12" height="12" rx="2"/><path d="M9 2v3M15 2v3M9 19v3M15 19v3M2 9h3M2 15h3M19 9h3M19 15h3"/>',
  thought_level: '<path d="M9 18h6M10 21h4M12 3a6 6 0 0 0-4 10c.6.6 1 1.2 1 2h6c0-.8.4-1.4 1-2a6 6 0 0 0-4-10z"/>',
  approval_mode: '<path d="M12 22s8-4 8-10V5l-8-3-8 3v7c0 6 8 10 8 10z"/>',
  other: '<path d="M4 21v-7M4 10V3M12 21v-9M12 8V3M20 21v-5M20 12V3M1 14h6M9 8h6M17 16h6"/>',
}
function capIcon(kind) { return CAP_ICON[kind] || CAP_ICON.other }

/* 上下文水位（只读）：agent 经 usage_update 自报的窗口占用。上下文归 agent
   的会话自己管理，ACP 协议没有压缩/清除接口——这里只展示数字，agent 不上报
   就整块缺席（与主对话那个带压缩/清除的 chip 区分开）。 */
const ctxOpen = ref(false)
const ctxWrap = ref(null)
// 水位两种形态：agent 报了合理的 used（≤ size）→ 百分比；只知窗口（agent
// 没上报占用）→ 只显示窗口大小。占用永远是 agent 自报的数字，Friday 不估算
// ——ACP 官方的 Session Context Size and Cost RFD 否决了「客户端自己算」。
const ctxHasUsage = computed(() =>
  !!ctx.value && ctx.value.size > 0 && ctx.value.used > 0 && ctx.value.used <= ctx.value.size)
const ctxPct = computed(() => (ctx.value && ctx.value.size > 0 ? Math.round(ctx.value.used / ctx.value.size * 100) : 0))
const ctxBarPct = computed(() => Math.min(ctxPct.value, 100)) // 超窗时进度条封顶，数字照实显示
const ctxHot = computed(() => !!ctx.value && ctxPct.value >= 95)
// 本轮送进模型的总量 = 未命中缓存的输入 + 缓存读 + 缓存写。它不是窗口占用：
// 占用说「上下文里现在有多少」，这个说「这一轮花了多少」。
const ctxTurnTotal = computed(() => {
  const t = ctx.value && ctx.value.turn
  if (!t) return 0
  return (t.in || 0) + (t.cacheRead || 0) + (t.cacheWrite || 0)
})
// chip 上的短标签：有占用报百分比，有窗口报窗口大小，只有用量就报这一轮的量
const ctxShort = computed(() => {
  if (!ctx.value) return ''
  if (ctxHasUsage.value) return ctxPct.value + '%'
  if (ctx.value.size > 0) return fmtTokens(ctx.value.size)
  return ctxTurnTotal.value > 0 ? fmtTokens(ctxTurnTotal.value) : '—'
})
const ctxTitle = computed(() => {
  if (!ctx.value) return ''
  if (ctxHasUsage.value) return '上下文占用 ' + ctxPct.value + '%（agent 自报），点击查看'
  if (ctx.value.size > 0) return '上下文窗口 ' + fmtTokens(ctx.value.size) + ' tokens（agent 未上报占用），点击查看'
  return 'agent 未上报上下文窗口与占用，点击查看'
})
// 水位归属该 thread：后台会话跑完一轮也能刷新自己的数字，不会串到正在显示的会话上
function syncCtx(id, used, size, turn) {
  const st = stateOf(id)
  if (!st) return
  st.ctx = (size > 0 || turn) ? { used: used || 0, size: size || 0, turn: turn || null } : null
  if (!st.ctx && id === currentId.value) ctxOpen.value = false
}
function toggleCtx() {
  if (!ctx.value && !goal.value) return
  popOpen.value = false
  capOpen.value = ''
  ctxOpen.value = !ctxOpen.value
  if (ctxOpen.value) {
    nextTick(() => { const el = document.getElementById('agCtxPopover'); if (el) popIn(el) })
  }
}

// 总结并新开：ACP 没有压缩接口，只能由 Friday 整理可见时间线，旧会话保留，
// 新会话下一轮带上交接摘要。水位低时也允许手动用（agent 不报水位则入口不出现）。
// 目标 agent 可以换：摘要只是文本，跨 agent 也带得动；模型/审批档位各家取值不同，
// 换人时后端不沿用（新会话回到工作区默认档）。
const handoffBusy = ref(false)
const handoffAgent = ref('')
// 交接弹窗对应的会话（会话「⋯」菜单的入口）：'' = 没打开。上下文弹层里的交接
// 仍然作用于当前打开的会话；agent 不报上下文时（minimax）chip 不出现，就走这里。
const handoffFor = ref('')
function openHandoffDlg(t) {
  if (!t) return
  closeThreadMenu()
  handoffAgent.value = t.agent || ''
  handoffFor.value = t.id
}
const handoffSwitching = computed(() => {
  const owner = handoffFor.value || currentId.value
  const th = threads.value.find(t => t.id === owner)
  return !!th && !!handoffAgent.value && handoffAgent.value !== th.agent
})
async function handoffSession(ownerArg) {
  const owner = ownerArg || currentId.value
  if (!owner || handoffBusy.value || !handoffAgent.value) return
  // 忙碌判定按「要交接的那条会话」算：别处正在跑不该挡住另一个空闲会话的交接。
  const ost = states[owner]
  if (ost && ost.phase === 'streaming') {
    toast('这条会话还在回答，先等它结束或停下再交接', true)
    return
  }
  const from = (threads.value.find(t => t.id === owner) || {}).agent || ''
  const target = handoffAgent.value
  handoffBusy.value = true
  ctxOpen.value = false
  handoffFor.value = ''
  try {
    const r = await api('POST', `/api/acp/threads/${owner}/handoff`, { agent: target })
    await load()
    if (r.thread?.id && currentId.value === owner) select(r.thread.id)
    toast(target === from ? '已新开续会话：交接摘要随下一轮发出'
      : `已新开续会话并交给 ${target}：摘要随下一轮发出，模型与审批档位按工作区默认`)
  } catch (e) {
    toast('交接失败：' + e.message, true)
  } finally {
    handoffBusy.value = false
  }
}

const openCap = computed(() => (caps.value || []).find(c => c.id === capOpen.value) || null)
async function loadOptions(id) {
  const st = stateOf(id)
  if (!st || st.capsLoading) return null
  st.capsLoading = true
  try {
    const r = await api('GET', `/api/acp/threads/${id}/options`)
    st.caps = r.capabilities || [] // 写回它自己的会话：期间切走了也不串台
    if (r.session) st.session = r.session // 清单这条路径必然已拉起进程：顺带刷新目录生效情况
    return null
  } catch (e) { return e } // agent 拉起失败等：保持未加载态，下次选中重试
  finally { if (states[id]) st.capsLoading = false }
}
function toggleCap(cap) {
  if (busy.value || capBusy.value) return
  popOpen.value = false
  ctxOpen.value = false
  if (capOpen.value === cap.id) { capOpen.value = ''; return }
  capOpen.value = cap.id
  nextTick(() => { const el = document.getElementById('agCapPopover'); if (el) popIn(el) })
}
async function setCap(cap, value) {
  const id = currentId.value
  const st = stateOf(id)
  if (!st || st.capBusy || st.phase === 'streaming') return
  if (value === cap.currentValue) { capOpen.value = ''; return }
  st.capBusy = true
  try {
    const r = await api('POST', `/api/acp/threads/${id}/options`, { id: cap.id, value })
    st.caps = r.capabilities || []
    const fresh = (st.caps || []).find(c => c.id === cap.id)
    toast(capLabel(cap) + '已切换为 ' + (fresh ? capCurrentName(fresh) : value))
    capOpen.value = ''
  } catch (e) { toast('切换失败：' + e.message, true) } finally { if (states[id]) st.capBusy = false }
}

const current = computed(() => threads.value.find(t => t.id === currentId.value) || null)
// 内置会话没有会话级能力项（模型与权限都在全局设置里），头部要说明它是内置那条，
// 而不是让"没有 chips"看着像清单没加载出来。
const isBuiltinThread = computed(() => !!(current.value && isBuiltinAgent(current.value.agent)))
// 内置 Friday 的权限是全局的（不走会话级 capabilities）：头部给一个直连全局设置的
// 档位选择——切它等于改「设置 → 权限」，对主对话同样生效。
const permModes = [
  { id: 'confirm', name: '确认', hint: '危险操作/白名单外命令逐次网页批准' },
  { id: 'acceptEdits', name: '免审编辑', hint: '写文件、改 MCP 配置免审批；执行命令仍需批准' },
  { id: 'fullAccess', name: '全放行', hint: '全部免审批（毁灭性命令黑名单仍拦截）' },
]
const permMode = ref('')
// 下拉框选项：SelectBox 只认 {value, label}；每档的说明（hint）挪到触发按钮的
// title 上——原生 <option title> 在自绘下拉里没有对应位置。全站唯一下拉框的
// 约定见 SelectBox.vue。
const permOptions = computed(() => permModes.map(m => ({ value: m.id, label: m.name })))
const permTitle = computed(() => {
  const cur = permModes.find(m => m.id === permMode.value)
  return '全局生效：主对话与所有内置 Friday 会话共用一档' + (cur ? '（' + cur.hint + '）' : '')
})
async function loadPermMode() {
  if (permMode.value) return
  try { permMode.value = (await api('GET', '/api/permissions')).mode || 'confirm' }
  catch { permMode.value = 'confirm' } // 读不到就按默认档显示，不挡住头部
}
async function setPermMode(v) {
  const prev = permMode.value
  permMode.value = v
  try {
    await api('POST', '/api/permissions', { mode: v })
    toast('权限模式已切到「' + (permModes.find(m => m.id === v)?.name || v) + '」（全局生效）')
  } catch (e) {
    permMode.value = prev
    toast('切换权限失败：' + e.message, true)
  }
}
watch(isBuiltinThread, b => { if (b) loadPermMode() }, { immediate: true })
const currentWs = computed(() => workspaces.value.find(w => w.id === currentWsId.value) || null)
const enabled = computed(() => !!(acp.value && acp.value.enabled))
const canSend = computed(() => !!input.value.trim() || pendingImages.value.length > 0)
const stateLabel = { idle: '空闲', running: '对话中', interrupted: '已中断', orphaned: 'agent 已删除' }

// 工作区 → 会话的两级栏。排序按主流 agent 工具的项目栏习惯：置顶优先，其余按
// 组内最近活动（会话的活跃时间，没有会话就用工作区自身时间）倒序；组内会话同样
// 最近优先，默认只露出最近几条，多的收在「显示更多」里。
function ts(v) { return v || '' }
// 活跃时间 = 用户最近一次提问的时刻（后端 Thread.ActiveAt）。旧数据没有这个字段
// 时退回 updatedAt（末轮落盘），再退回 createdAt——不能把老会话当成「从未活跃」。
// 同一活跃时刻按创建时间倒序（新建的更靠前），与后端 List() 的排序一致。
function activeAt(t) {
  const a = t.activeAt || t.updatedAt || t.createdAt || ''
  // 0.7.19~0.7.22 期间落盘过零值时间（0001-01-01）：Go 的 omitempty 对 time.Time
  // 无效，旧投影里 102 条是这种值，直接拿去算「多久之前」就是「24665 个月」。
  // 比 2000 早的都当缺失，退回 updatedAt / createdAt。
  return String(a).slice(0, 4) >= '2000' ? a : (t.updatedAt || t.createdAt || '')
}
// 头部速率：回答中用流式角标的实时值（滑动窗口按字符估算），空闲回落到会话
// 平均（ΣOut/ΣMs，轮末才更新）。实时值只在真收到文本增量时有数——思考/工具
// 调用期间是 0，此时回落到会话平均而不是整段消失（否则看起来"时有时无"）。
// 缓存命中只有轮末口径，不跟着实时变。
const headRate = computed(() => {
  const avg = current.value?.outRate || 0
  if (current.value && generating(current.value.id)) {
    const st = states[current.value.id]
    for (let i = st.messages.length - 1; i >= 0; i--) {
      if (st.messages[i].role === 'bot') return st.messages[i].rate || avg
    }
  }
  return avg
})
function wsThreadsWithOrder(wsId) {
  return threads.value
    .filter(t => t.workspaceId === wsId)
    .sort((a, b) => ts(activeAt(b)).localeCompare(ts(activeAt(a))) ||
                    ts(b.createdAt || '').localeCompare(ts(a.createdAt || '')))
}
function wsThreads(wsId) { return wsThreadsWithOrder(wsId) }
function wsActivity(ws) {
  const latest = wsThreadsWithOrder(ws.id)[0]
  return (latest && activeAt(latest)) || ts(ws.updatedAt) || ts(ws.createdAt)
}
function orderedWorkspaces() {
  return workspaces.value
    .slice()
    .sort((a, b) => {
      if (!!a.pinned !== !!b.pinned) return a.pinned ? -1 : 1
      return ts(wsActivity(b)).localeCompare(ts(wsActivity(a)))
    })
}
function visibleSessions(ws) {
  const list = wsThreadsWithOrder(ws.id)
  return showAllWs.has(ws.id) ? list : list.slice(0, SESSION_PREVIEW)
}
// 超出预览条数的会话数：展开后也要保留这个数，底部的开关才不会消失（否则收不回去）。
function overflowCount(ws) { return Math.max(0, wsThreadsWithOrder(ws.id).length - SESSION_PREVIEW) }
// 「最近更新」视图：跨工作区摊平，行上标出它属于哪个工作区
const recentThreads = computed(() => threads.value
  .slice()
  .sort((a, b) => ts(activeAt(b)).localeCompare(ts(activeAt(a))) ||
                  ts(b.createdAt || '').localeCompare(ts(a.createdAt || '')))
  .slice(0, 30))
function wsName(id) { return workspaces.value.find(w => w.id === id)?.name || '（工作区已删除）' }
function missingDirs(ws) { return ws.missingDirs || [] }
// 目录路径太长，列表行只展示最后一段（完整路径在 title 里）
function base(p) {
  const s = (p || '').replace(/\/+$/, '')
  if (!s) return p || ''
  const i = s.lastIndexOf('/')
  return i >= 0 ? s.slice(i + 1) : s
}

// 目录列表变了（加/移）就把头部的"+N 个扩展目录"跟上：那份数字来自工作区当前目录，
// 而是否真的下发给 agent（known/additionalDirectories）仍沿用上次握手的结论，不猜。
function refreshDirsView() {
  const t = current.value
  const st = t ? states[t.id] : null
  if (!st || !st.session) return
  const ws = workspaces.value.find(w => w.id === t.workspaceId)
  st.session = { ...st.session, dirs: ws ? ws.dirs : [] }
}

const session = computed(() => (cur.value ? cur.value.session : null))
// 目录语义一行说清：ACP 只有一个 cwd，其余目录靠 additionalDirectories 能力——
// 没握手过就明说"待确认"，不支持就明说"不生效"，不假装多根生效。
const dirsNote = computed(() => {
  const s = session.value
  if (!s || !s.cwd) return ''
  const extra = (s.dirs || []).filter(d => d !== s.cwd).length
  if (!extra) return ''
  if (s.known) return s.additionalDirectories ? `+${extra} 个扩展目录已下发` : `另 ${extra} 个目录不生效（本 agent 只认主目录）`
  return `+${extra} 个扩展目录（生效情况待 agent 握手确认）`
})

const STATE_HINT = {
  interrupted: '上次会话被中断（服务重启或进程退出）。继续发消息会重新拉起 agent 并尝试重接上下文。',
  orphaned: '该会话绑定的智能体已被删除；历史仍可查看，但不能继续对话。',
}

onMounted(() => {
  load()
  // 底栏（输入框）变高时把滚动位置跟着挪：对话跟着输入框一起平移，不抖。
  stopKeep = createFootScrollKeep(() => scroller.value, () => footEl.value)
  document.addEventListener('click', onDocClick)
  document.addEventListener('keydown', onKey)
  // 执行中用时（侧栏/会话头）：每秒一跳，只在页面可见时跑。
  tickTimer = setInterval(() => {
    if (document.visibilityState !== 'hidden') nowMs.value = Date.now()
  }, 1000)
  // 列表新鲜度：别的设备在跑什么，本端没订阅那些会话，靠事件驱动看不到。
  // 15s 轻刷一次列表（页签不可见时不动），比给每条会话开一条 SSE 便宜得多。
  pollTimer = setInterval(() => {
    if (document.visibilityState === 'hidden') return
    if (store.view === 'agent') load()
  }, 15000)
})
onBeforeUnmount(() => {
  if (stopKeep) { stopKeep(); stopKeep = null }
  if (tickTimer) { clearInterval(tickTimer); tickTimer = null }
  if (pollTimer) { clearInterval(pollTimer); pollTimer = null }
  document.removeEventListener('click', onDocClick)
  document.removeEventListener('keydown', onKey)
})
let tickTimer = null
let pollTimer = null

/* 「添加」弹窗：与主会话同款交互（外点/Esc 关闭），agent 只保留添加图片一项 */
const popOpen = ref(false)
const popWrap = ref(null)
function setPop(open) {
  if (open === popOpen.value) return
  popOpen.value = open
  if (open) {
    capOpen.value = '' // 弹层互斥：都从 composer 左组向上长
    ctxOpen.value = false
    nextTick(() => { const el = document.getElementById('agAddPopover'); if (el) popIn(el) })
  }
}
function onDocClick(e) {
  if (wsMenu.value && !e.target.closest('.ws-menu-wrap')) closeWsMenu()
  if (threadMenu.value && !e.target.closest('.ag-menu-wrap')) closeThreadMenu()
  if (popOpen.value && popWrap.value && !popWrap.value.contains(e.target)) setPop(false)
  if (capOpen.value && capWrap.value && !capWrap.value.contains(e.target)) capOpen.value = ''
  // 上下文弹层里嵌了下拉（交接目标 agent）：下拉的列表 Teleport 到 body，
  // 点选项不能被当成"点了外面"把整个弹层收掉——那样选完就没法按"总结并新开"了。
  if (ctxOpen.value && ctxWrap.value && !ctxWrap.value.contains(e.target) &&
      !e.target.closest?.('.selbox-pop')) ctxOpen.value = false
}
/* Esc 的优先级：有弹层/菜单/弹窗就先收它们；都没有、焦点又在对话区、这一轮还在
   跑，就中断本轮。输入框自己会先处理（ChatComposer 里有 @keydown），它 preventDefault
   过的这里不再重复动作。全屏退出是系统/浏览器保留给 Esc 的行为，JS 拦不住。 */
function onKey(e) {
  if (e.key !== 'Escape' || e.defaultPrevented) return
  const hasLayer = popOpen.value || capOpen.value || ctxOpen.value || !!wsMenu.value ||
    !!threadMenu.value || wsDlg.open || !!pendingDelete.value || rename.open
  if (hasLayer) {
    e.preventDefault()
    setPop(false); capOpen.value = ''; ctxOpen.value = false
    closeWsMenu(); closeThreadMenu()
    if (wsDlg.open) closeWsDialog() // 弹窗里按 Esc 直接放弃暂存的编辑
    if (pendingDelete.value) cancelDelete()
    if (rename.open) closeRenameDialog()
    return
  }
  if (busy.value && e.target && typeof e.target.closest === 'function' && e.target.closest('.ag-foot, .ag-scroller')) {
    e.preventDefault()
    stop()
    return
  }
  // 没有弹层、也没有在跑的轮次：Esc 收起应用内全屏（普通窗口布局下什么都不做）
  if (store.fullscreen) {
    e.preventDefault()
    store.fullscreen = false
  }
}

async function load() {
  try {
    const r = await api('GET', '/api/acp/threads')
    threads.value = r.threads || []
    workspaces.value = r.workspaces || []
    acp.value = r.acp || { enabled: false, agents: [] }
    // 角标/托盘与列表同源：服务端算好的 summary 直接写进全局。
    setActivity(r.summary || summarizeThreads(threads.value))
    loaded.value = true
    loadError.value = ''
    // 会话在别处被删了：本机这一轮没有落点了，中断它并收起缓冲
    for (const id of Object.keys(states)) {
      if (threads.value.some(t => t.id === id)) continue
      inflight.get(id)?.abort()
      inflight.delete(id)
      dropState(id)
    }
    if (currentId.value && !threads.value.some(t => t.id === currentId.value)) currentId.value = ''
    // 展开着的工作区没了（本机删的或别处删的）：换第一个，保证目录与「新建会话」有落点
    if (currentWsId.value && !workspaces.value.some(w => w.id === currentWsId.value)) {
      currentWsId.value = workspaces.value.length ? workspaces.value[0].id : ''
    }
    // 刷新列表时顺带更新各会话的水位；正在跑的一轮以它 SSE 里 done 帧的数字为准，
    // 别拿上一轮的旧值盖掉实时进度。
    for (const t of threads.value) {
      if (states[t.id]) states[t.id].goal = t.goal || null
      if (states[t.id] && states[t.id].phase !== 'streaming') syncCtx(t.id, t.contextUsed, t.contextSize, t.turnUsage)
    }
    // 状态对账：本地认为还在生成、服务端说已经不在跑的会话（轮末收尾事件彻底
    // 丢了、内核重启把跑着的轮次吞了等），就地归位，免得「生成中」永远挂着、
    // 点停止还拿着早已作废的 turnId。当前正看着的会话不对账——它的流还挂着，
    // 归位交给它自己的收尾事件；而且刚提交的轮有几百毫秒的服务端状态窗口，
    // 这时对账会把正在跑的轮误判成已结束。
    for (const [tid, st] of Object.entries(states)) {
      if (tid === currentId.value || st.phase !== 'streaming') continue
      const t = threads.value.find(x => x.id === tid)
      if (t && (t.state === 'running' || t.state === 'queued')) continue
      st.phase = 'idle'
      st.runningTurnId = ''
      st.turnId = ''
      dropTyping(st)
      unsubscribeThread(tid, true)
    }
    if (!currentId.value && threads.value.length) select(threads.value[0].id)
    // 一个会话都没有时也要摊开一个工作区：否则左栏全是折叠行，"新建会话"没有落点
    else if (!currentWsId.value && workspaces.value.length) currentWsId.value = workspaces.value[0].id
    refreshDirsView()
    // 运行看板 →「打开」：等列表拉齐再选中目标会话；目标已被删就留在当前页。
    if (store.acpOpenThread) {
      const target = store.acpOpenThread
      store.acpOpenThread = ''
      if (threads.value.some(t => t.id === target)) select(target)
    }
  } catch (e) {
    // 已经加载过（轮末刷新失败）就保留现有界面；首次加载失败给可重试的说明。
    if (!loaded.value) loadError.value = e.message || String(e)
    toast('加载工作区失败：' + e.message, true)
  }
}

// applyThreadMessages 用服务端投影覆盖本地消息缓冲。
// 服务端投影是权威（每轮结束落盘），但正在跑的那一轮只在本机缓冲里，
// 所以调用方要自己判断能不能盖（见 select 与 loadThreadMessages）。
// 投影里的 blocks 是这一轮的时间线留档（思考/工具/正文）：有就按它还原过程
// 行，没有（旧数据、留档之前的会话）才退回「只有正文」——别把旧会话也画成
// 有过程的样子。
//
// 覆盖时会把本机在途那一轮的尾巴接回去：投影要轮末才落这一轮，而重拉可能
// 正好发生在刚提交的几百毫秒里（服务端还回 idle）。整段清掉的话，提问与
// 「正在回答」一起消失，用户只看到上一次的回答——排队自动发出的那条尤其
// 容易撞上（见 staleEnd）。判重只看文本：投影里已经有同一句就不再接。
function applyThreadMessages(st, list) {
  const tail = inFlightTail(st)
  st.messages.length = 0
  for (const e of list) {
    if (e.role === 'user') {
      st.messages.push({ role: 'user', text: e.text,
        images: (e.files || []).map(f => '/api/upload/' + f), imgCount: e.images || 0 })
    } else if (e.role === 'note') {
      st.messages.push({ role: 'note', text: e.text })
    } else {
      st.messages.push({ role: 'bot', text: e.text, streaming: false, paused: false,
        blocks: histBlocks(e), round: 0,
        changes: e.changes || null,
        turn: (e.in || e.out || e.ms) ? { in: e.in, out: e.out, ms: e.ms, stopped: e.stopped } : null })
    }
  }
  if (!tail.length) return
  const dup = list.some(e => e.role === 'user' && (e.text || '') === (tail[0].text || ''))
  if (!dup) st.messages.push(...tail)
}

// inFlightTail 取本机在途那一轮的消息段（从最后一条 user 起，含占位气泡与
// 已经流出的回答）；不在跑或没有提问时返回空。
function inFlightTail(st) {
  if (st.phase !== 'streaming') return []
  for (let i = st.messages.length - 1; i >= 0; i--) {
    if (st.messages[i].role === 'user') return st.messages.slice(i)
  }
  return []
}

// loadThreadMessages 重拉某会话的历史（resync 用：事件缺口过大时全量重来）。
// 正在跑的一轮不盖——那一轮的内容只在本机缓冲里，服务端投影要等轮末才落。
async function loadThreadMessages(tid) {
  const st = states[tid]
  if (!st) return 0
  try {
    const r = await api('GET', '/api/acp/threads/' + tid)
    if (states[tid] !== st) return 0
    // 同样以服务端为准：只有「本地说在跑、服务端也说在跑」才保留本机缓冲。
    const serverRunning = r.thread.state === 'running' || r.thread.state === 'queued'
    if (!(st.phase === 'streaming' && serverRunning)) {
      applyThreadMessages(st, r.thread.messages || [])
      // 有轮次正在跑时，服务端随投影带回轮内已广播的事件：按序回放补齐轮内
      // 已发生的内容，再按返回的 seq 订阅——衔接处不缺不重（见 reloadThread）。
      replayLiveTurn(r.liveTurn && r.liveTurn.events, threadEventCtx(tid), st.messages)
      if (!serverRunning) {
        st.phase = 'idle'
        st.runningTurnId = ''
        st.turnId = ''
        dropTyping(st)
      }
    }
    syncCtx(tid, r.thread.contextUsed, r.thread.contextSize, r.thread.turnUsage)
    st.goal = r.thread.goal || null
    // 队列也在服务端：打开会话时拉一份快照（排队项与暂停状态），两端同一份。
    loadQueue(tid)
    return r.seq || 0 // 投影覆盖到的事件序号：重订时按它续
  } catch (e) {
    // 重拉失败不打断对话：事件流仍会继续推，缺口那几条用户可能看不到，
    // 但对话本身不受影响。
    return 0
  }
}

// resyncFloor 记连续 resync 时用过的游标：缓冲过期、服务端补不了的那几段只能
// 跳过——否则重拉、重订会一直循环。
const resyncFloor = new Map()

// reloadThread 重拉这条会话的投影，再按新游标重订它的订阅。
// 光重拉不重订不行：缺口那一段仍然缺着，事件流还停在旧游标上。
async function reloadThread(tid, serverSeq) {
  const projSeq = await loadThreadMessages(tid)
  const floor = resyncFloor.get(tid) || 0
  // 服务端在 resync 帧里带了当前序号时优先用它：投影序号落在环形缓冲之外时
  // 按它续订必然再次 resync（白跑一轮，缺口还在扩大）。没有 seq 的 resync
  // （缺口检测）用投影序号，但不得低于已用过的游标——绝不能退到 0：退到 0
  // 订阅会跳过缓冲里的全部补发，缺口那一段就永远丢了。
  const from = serverSeq > 0 ? serverSeq : Math.max(projSeq, floor)
  resyncFloor.set(tid, from)
  unsubscribeThread(tid, true)
  subscribeThread(tid, from)
}

/* 切换会话：换"显示哪一份缓冲"，不打断任何会话正在跑的一轮。 */
async function select(id) {
  if (!id || id === currentId.value) return
  const prev = currentId.value
  // 切走就退订旧会话：订阅是按会话开的，留着会在内核里积一条没人读的连接。
  if (prev) unsubscribeThread(prev)
  currentId.value = id
  markSeen(id) // 打开即算读过：未读点的语义就是"这条会话在你没看着的时候又动过"
  const owner = threads.value.find(t => t.id === id)
  if (owner?.workspaceId) currentWsId.value = owner.workspaceId
  capOpen.value = ''
  ctxOpen.value = false
  popOpen.value = false
  sessionFor.value = '' // 进了会话就收起"新建会话"表单
  const st = stateOf(id)
  // 先对齐服务端投影，再按「投影覆盖到的序号」订阅：投影之后、订阅之前发生的事件
  // 由服务端从那条序号往后重放——另一端正在跑的那一轮（提问、turn.start、已产出的
  // 增量）因此一条不丢，本端也能立刻显示「生成中」与停止按钮。反过来先订阅（since=0
  // 只要新事件）的话，那一段正好落在空窗里：只剩回答、看不见提问。
  let since = threadSeqs.get(id) || 0
  // 每次打开都对齐一次服务端投影：切走时会退订，那一轮若在别处收尾（用户停止、
  // 连接中断、另一端点跑完），收尾事件收不到，本地就会永远停在「正在回答」，
  // 中断原因（服务端写进投影的 note）也永远看不到。
  if (!st.fetching) {
    st.fetching = true
    try {
      const r = await api('GET', '/api/acp/threads/' + id)
      // 等回包期间用户可能已经发了一条出去：那一轮的内容只在本机缓冲里（服务端
      // 要到轮末才落投影），此时不能用历史投影盖掉它。
      const serverRunning = r.thread.state === 'running' || r.thread.state === 'queued'
      if (!(st.phase === 'streaming' && serverRunning)) {
        applyThreadMessages(st, r.thread.messages || [])
        // 有轮次正在跑时，服务端随投影带回轮内已广播的事件：按序回放补齐轮内
        // 已发生的内容（另一端正在跑的那轮不再只剩「生成中」），再按返回的 seq
        // 订阅，衔接处不缺不重。
        replayLiveTurn(r.liveTurn && r.liveTurn.events, threadEventCtx(id), st.messages)
        if (!serverRunning) {
          st.phase = 'idle'
          st.runningTurnId = ''
          st.turnId = ''
          dropTyping(st)
        }
      }
      // 投影覆盖到的事件序号：订阅从它之后开始（本机缓冲刚被投影盖过，
      // 投影之后的事件必须重放，所以这里不做「取较大值」）。
      if (r.seq) since = r.seq
      syncCtx(id, r.thread.contextUsed, r.thread.contextSize, r.thread.turnUsage)
      st.goal = r.thread.goal || null
      if (r.session) st.session = r.session
    } catch (e) {
      dropState(id) // 半成品缓冲会让下次重试更难判断，删掉重来
      if (currentId.value === id) {
        currentId.value = prev // 拉不到就别把空会话摆在眼前，留在原来那份界面上
        toast('加载对话失败：' + e.message, true)
        nextTick(() => stick(true))
      }
      return
    } finally {
      if (states[id]) st.fetching = false
    }
  }
  // 投影拉到了才订阅：拉不到（上面 catch 已 return）就不订，免得拿一份空缓冲接事件。
  // 等回包期间用户可能已经切走：那就更不能订——切走的那次 select 已经把旧订阅退掉了，
  // 这里再订一条就没人退它，白占一条连接。
  if (currentId.value === id) subscribeThread(id, since)
  // 选中即拉清单（Zed 同款）：没会话的顺带建会话，冷启动可能数秒。
  // 该会话自己那一轮还在跑时不发——服务端按会话串行，options 请求会一直卡到轮末。
  if (st.phase !== 'streaming' && !st.capsLoading) {
    loadOptions(id).then(err => {
      if (err && currentId.value === id) toast('能力清单加载失败：' + (err.message || err), true)
    })
  }
  nextTick(() => {
    stick(true) // 打开会话默认落到最新一条（含切回实时进行中的那一轮）
  })
}

/* ---------- 工作区：新建 / 目录增删 / 改名 / 删除 ---------- */
function enabledAgents() { return (acp.value?.agents || []).filter(a => a.enabled !== false) }

// 内置 Friday 这一项由后端注入（config.acp.agents 里没有它），它吃不到会话级模型与
// 审批档位，靠 builtin 标出来——清单里它排最前，但默认仍选用户自己配的那台。
function isBuiltinAgent(name) {
  return !!(acp.value?.agents || []).find(a => a.name === name && a.builtin)
}

// 智能体下拉：停用的也列出来（让人知道有这台工具、以及为什么选不了），但选不中。
const agentOptions = computed(() => (acp.value?.agents || []).map(a => ({
  value: a.name,
  label: a.name + (a.builtin ? '（内置）' : '') + (a.enabled === false ? '（已停用）' : ''),
  disabled: a.enabled === false,
})))
// 默认审批档位：与后端 policy 取值一一对应，按「问得越多越保守」排。
const POLICY_OPTIONS = [
  { value: 'ask', label: '每次都问（推荐）' },
  { value: 'readonly', label: '只读' },
  { value: 'auto', label: '自动放行' },
]

function openCreateWs() {
  creatingWs.value = !creatingWs.value
  if (!creatingWs.value) return
  wsForm.name = ''
  // 没想好目录也能建（后端回退临时工作区目录）；agent 配过默认目录就拿来做预填。
  // 找"第一个配了默认目录的"而不是清单第一条：内置那一条没有默认目录，
  // 拿它当 first 会让外部 agent 的预填凭空失效。
  const first = enabledAgents().find(a => a.workspace)
  wsForm.dirs = first ? [first.workspace] : []
}
function addWsFormDir(path) {
  if (path && !wsForm.dirs.includes(path)) wsForm.dirs.push(path)
}
function removeWsFormDir(i) { wsForm.dirs.splice(i, 1) }
async function submitWs() {
  try {
    const r = await api('POST', '/api/acp/workspaces', { name: wsForm.name.trim(), dirs: wsForm.dirs })
    creatingWs.value = false
    await load()
    currentWsId.value = r.workspace.id
    openSessionForm(r.workspace.id) // 建完工作区，下一步天然是建会话
    toast('已创建工作区，选个 agent 就能开聊')
  } catch (e) { toast('创建工作区失败：' + e.message, true) }
}

// 点工作区头＝展开/收起（再点一次收起，全收起也是合法状态）。展开时里面已有
// 会话就进到最近活动那条，空的直接把「新建会话」表单摊开——下一步总在最前面。
function toggleWs(id) {
  if (currentWsId.value === id) { currentWsId.value = ''; sessionFor.value = ''; return }
  currentWsId.value = id
  sessionFor.value = ''
  const list = wsThreadsWithOrder(id)
  if (list.some(t => t.id === currentId.value)) return
  if (list.length) select(list[0].id)
  else { currentId.value = ''; openSessionForm(id) }
}
function collapseAll() {
  currentWsId.value = ''
  sessionFor.value = ''
  showAllWs.clear()
}
function toggleShowAll(id) {
  if (showAllWs.has(id)) showAllWs.delete(id)
  else showAllWs.add(id)
}
// 「最近更新」里点一条：选中它，同时把它所属的工作区标记成展开——
// 切回「按工作区」视图时直接落在那一组上，不用自己再找。
function openFromRecent(t) {
  if (t.workspaceId) currentWsId.value = t.workspaceId
  select(t.id)
}

async function patchWorkspace(id, body, okMsg) {
  try {
    await api('POST', '/api/acp/workspaces/' + id, body)
    await load()
    if (okMsg) toast(okMsg)
  } catch (e) { toast('更新工作区失败：' + e.message, true) }
}
function togglePin(ws) {
  patchWorkspace(ws.id, { pinned: !ws.pinned }, ws.pinned ? '已取消置顶' : '已置顶')
}
/* 「…」菜单：一组只留一个入口（编辑工作区 / 置顶 / 删除），新建会话另放一颗按钮。
   同一时刻只展开一组的菜单，点外面或 Esc 收起。 */
const wsMenu = ref('')          // 展开菜单的工作区 id
const threadMenu = ref('')      // 展开菜单的会话 id
function toggleWsMenu(id) { wsMenu.value = wsMenu.value === id ? '' : id }
function closeWsMenu() { wsMenu.value = '' }
function toggleThreadMenu(id) { threadMenu.value = threadMenu.value === id ? '' : id }
function closeThreadMenu() { threadMenu.value = '' }

// 会话标题：弹窗里改（双击标题或「…」→重命名）。留空 = 回到自动（下一轮按那时的消息重新派生）。
function startRenameThread(t) {
  closeThreadMenu()
  rename.open = true
  rename.id = t.id
  rename.title = t.title || ''
  nextTick(() => { renameInput.value?.focus(); renameInput.value?.select() })
}
function closeRenameDialog() { if (!rename.saving) rename.open = false }
// 回车提交；焦点在按钮上时把回车留给按钮自己（取消仍是取消）。
function onRenameEnter(e) {
  if (e.isComposing || e.keyCode === 229) return
  if (e.target?.closest?.('button')) return
  e.preventDefault()
  commitRenameThread()
}
async function commitRenameThread() {
  if (!rename.open || rename.saving) return
  rename.saving = true
  const id = rename.id
  const title = rename.title.trim()
  try {
    await api('POST', `/api/acp/threads/${id}`, { title })
    await load()
    rename.open = false
  } catch (e) { toast('改名失败：' + e.message, true) } finally { rename.saving = false }
}

/* 编辑工作区弹窗：改名 + 源文件夹的增删与主目录，都在这里改。
   列表里默认不铺路径（一组一行只有名字和计数），要看/要改路径是这件明确的事。
   弹窗内是暂存编辑：点保存才按差异落到后端（改主目录要等目录先加进来）。 */
const wsDlg = reactive({ open: false, id: '', name: '', dirs: [], missing: [], policy: 'ask', saving: false })
function openWsDialog(ws) {
  closeWsMenu()
  wsDlg.open = true
  wsDlg.id = ws.id
  wsDlg.name = ws.name
  wsDlg.dirs = [...(ws.dirs || [])]
  wsDlg.missing = [...(ws.missingDirs || [])]
  wsDlg.policy = ws.policy || 'ask'
}
function closeWsDialog() { wsDlg.open = false }
function dlgAddDir() {
  openDirPicker(path => {
    if (wsDlg.dirs.includes(path)) { toast('这个文件夹已经在工作区里'); return }
    wsDlg.missing = wsDlg.missing.filter(d => d !== path)
    wsDlg.dirs.push(path)
  }, wsDlg.dirs[0] || '')
}
function dlgRemoveDir(i) { wsDlg.dirs.splice(i, 1) }
function dlgSetPrimary(i) {
  const [d] = wsDlg.dirs.splice(i, 1)
  wsDlg.dirs.unshift(d)
}
async function saveWsDialog() {
  if (!wsDlg.id) return
  const ws = workspaces.value.find(w => w.id === wsDlg.id)
  if (!ws) { closeWsDialog(); return }
  const want = wsDlg.dirs.filter(Boolean)
  if (!want.length) { toast('至少留一个源文件夹（会话的主目录从这些文件夹里选）', true); return }
  wsDlg.saving = true
  try {
    const removed = (ws.dirs || []).filter(d => !want.includes(d))
    const added = want.filter(d => !(ws.dirs || []).includes(d))
    for (const d of removed) {
      await api('DELETE', `/api/acp/workspaces/${ws.id}/dirs?path=` + encodeURIComponent(d))
    }
    for (const d of added) {
      await api('POST', `/api/acp/workspaces/${ws.id}/dirs`, { path: d })
    }
    // 首位变了才发这一枪：换主目录只影响以后新建的会话，既有会话仍锚自己的主目录
    const body = {}
    if ((ws.name || '') !== wsDlg.name.trim()) body.name = wsDlg.name.trim()
    if (want[0] !== (ws.dirs || [])[0]) body.primaryPath = want[0]
    if ((ws.policy || 'ask') !== wsDlg.policy) body.policy = wsDlg.policy
    if (Object.keys(body).length) await api('POST', '/api/acp/workspaces/' + ws.id, body)
    await load()
    wsDlg.open = false
    toast('工作区已更新')
  } catch (e) {
    toast('保存失败：' + e.message, true)
  } finally {
    wsDlg.saving = false
  }
}

// 删除是不可逆的本地记录操作：统一走确认弹窗，不靠带时限的「再点一次」。
function askRemoveWorkspace(ws) {
  closeWsMenu()
  askDelete({ kind: 'workspace', id: ws.id, title: ws.name, count: wsThreads(ws.id).length })
}
async function doRemoveWorkspace(id) {
  try {
    const r = await api('DELETE', '/api/acp/workspaces/' + id)
    // 连带删掉的会话：本机在途的请求与缓冲都要收起
    for (const tid of r.threadIds || []) {
      inflight.get(tid)?.abort()
      inflight.delete(tid)
      dropState(tid)
      if (currentId.value === tid) currentId.value = ''
    }
    if (currentWsId.value === id) currentWsId.value = ''
    await load()
    toast('已删除该工作区及其会话（磁盘目录不动）')
  } catch (e) { toast('删除失败：' + e.message, true) }
}

/* ---------- 会话：在工作区里选 agent + 主目录 ---------- */
function toggleSessionForm(wsId) {
  if (sessionFor.value === wsId) { sessionFor.value = ''; return }
  openSessionForm(wsId)
}
function openSessionForm(wsId) {
  sessionFor.value = wsId
  const list = enabledAgents()
  // 默认选用户自己配的那台（内置那条排最前，但不抢老用户的默认位）；
  // 一台外部 agent 都没配时，默认就是内置 Friday——这时它确实是唯一能用的。
  const pick = list.find(a => !a.builtin) || list[0]
  sessionForm.agent = pick ? pick.name : ''
  sessionForm.title = ''
  // 弹窗起来焦点直接落标题框：选 agent 有默认值，起名才是唯一要动手的步骤
  nextTick(() => sessionNameInput.value?.focus())
}
// 标题框回车＝创建；焦点在按钮上时把回车留给按钮自己（取消仍是取消）。
function onSessionEnter(e) {
  if (e.isComposing || e.keyCode === 229) return
  if (e.target?.closest?.('button')) return
  e.preventDefault()
  submitSession()
}
async function submitSession() {
  if (!sessionForm.agent) { toast('请先在「设置 → 智能体」添加并开启 agent', true); return }
  const builtin = isBuiltinAgent(sessionForm.agent)
  try {
    const r = await api('POST', '/api/acp/threads', {
      workspaceId: sessionFor.value, agent: sessionForm.agent,
      title: sessionForm.title.trim(),
    })
    sessionFor.value = ''
    await load()
    select(r.thread.id)
    // 内置会话没有会话级能力项（模型/权限都在全局设置里），别说"就绪后即可切模型"。
    if (builtin) {
      toast('已创建会话（内置 Friday：模型与权限用全局设置，工作区档位不下发）')
    } else {
      // 后端已经把这台 agent 上次用过的选择抄到新会话上（capChoices），启动时就照它重放；
      // 说清沿用了哪几项，用户才知道不用重新点一遍，也知道哪一项没被沿用。
      const carried = Object.keys(r.thread.capChoices || {})
      toast(carried.length
        ? `已创建会话，沿用上次这台智能体的${carried.map(capNameById).join('、')}`
        : '已创建会话，正在启动 agent（就绪后即可切模型/思考强度）')
    }
  } catch (e) { toast('创建会话失败：' + e.message, true) }
}

// 目录选择器抽成 DirPickerDialog 组件（工作区页与工作模式的聊天页共用一份）：
// 这里只留 ref 与同名入口，其余调用点（加源文件夹、给会话选主目录）不用改。
const dirDialog = ref(null)
function openDirPicker(onPick, startPath) { dirDialog.value?.open(onPick, startPath) }

// 行尾「×」与会话菜单共用这一条删除入口：先弹确认，再真删。
function askDelete(target) {
  pendingDelete.value = target
  // 焦点收进弹窗：回车直达确认（Esc 走全局监听，不依赖焦点在哪）。
  nextTick(() => deleteDlg.value?.focus())
}
function askRemoveThread(t) {
  closeThreadMenu()
  askDelete({ kind: 'thread', id: t.id, title: t.title || '新会话', count: 0 })
}
function cancelDelete() { pendingDelete.value = null }
// 焦点不在按钮上时回车 = 确认；在按钮上时交给浏览器（取消仍是取消，不会误删）。
function onDeleteEnter(e) {
  if (e.isComposing || e.keyCode === 229) return
  if (e.target?.closest?.('button')) return
  e.preventDefault()
  confirmDelete()
}
async function confirmDelete() {
  const p = pendingDelete.value
  if (!p) return
  pendingDelete.value = null
  if (p.kind === 'workspace') await doRemoveWorkspace(p.id)
  else if (p.kind === 'threads') await doRemoveThreads(p.ids)
  else await doRemoveThread(p.id)
}

async function doRemoveThread(id) {
  try {
    await api('DELETE', '/api/acp/threads/' + id)
    // 服务端删除已回收进程：本机还在读的那条流没有落点，就地断开
    inflight.get(id)?.abort()
    inflight.delete(id)
    dropState(id)
    if (currentId.value === id) currentId.value = ''
    load()
    toast('已删除该会话')
  } catch (e) { toast('删除失败：' + e.message, true) }
}

/* ---------- 多选删除：作用域是单个工作区——从该工作区的「…」菜单进入，
   勾选、全选、删除都只作用于这组里的会话，别的工作区行照常打开 ---------- */
const selMode = ref(false)
const selWsId = ref('')            // 多选属于哪个工作区
const selThreads = reactive(new Set())
function enterSelMode(wsId) {
  selMode.value = true
  selWsId.value = wsId
  selThreads.clear()
  closeThreadMenu()
  closeWsMenu()
  // 组折叠着看不见行：进多选顺手展开这一组（不动 currentId，不抢正在看的对话）
  if (currentWsId.value !== wsId) currentWsId.value = wsId
}
function exitSelMode() {
  selMode.value = false
  selWsId.value = ''
  selThreads.clear()
}
// 多选行为只挂在所属工作区的行上
function selActive(wsId) { return selMode.value && selWsId.value === wsId }
function toggleSel(id) {
  selThreads.has(id) ? selThreads.delete(id) : selThreads.add(id)
}
// 「全选」选这组的全部会话，包括被「显示更多」收起的溢出会话——删除确认弹窗
// 会报总数，勾选框只影响可见行，这里按组全量算。
function selectAllInWs() {
  selThreads.clear()
  for (const t of wsThreads(selWsId.value)) selThreads.add(t.id)
}
function askRemoveSelected() {
  const ids = [...selThreads]
  if (!ids.length) { toast('先勾选要删除的会话', true); return }
  askDelete({ kind: 'threads', ids, count: ids.length, title: '' })
}

async function doRemoveThreads(ids) {
  try {
    const r = await api('POST', '/api/acp/threads/batch-delete', { ids })
    // 服务端删除已回收进程：本机还在读的那条流没有落点，就地断开
    for (const id of ids) {
      inflight.get(id)?.abort()
      inflight.delete(id)
      dropState(id)
      if (currentId.value === id) currentId.value = ''
    }
    exitSelMode()
    load()
    const n = r.deleted ?? ids.length
    toast(r.missing?.length
      ? `已删除 ${n} 条；${r.missing.length} 条没找到（可能已在别处删除）`
      : `已删除 ${n} 条会话`)
  } catch (e) { toast('删除失败：' + e.message, true) }
}

/* ---------- 滚动跟随（发送时与切会话时用） ---------- */
// 「回到最新」悬浮钮：往回翻历史（不在底部）时浮现，点击平滑滚回最新一条
// （Codex 风格圆钮，锚在输入区上方居中）。
const chatAtBottom = ref(true)
function onChatScroll() { chatAtBottom.value = nearBottom() }
function jumpBottom() {
  chatAtBottom.value = true
  const el = scroller.value
  if (el) el.scrollTo({ top: el.scrollHeight, behavior: 'smooth' })
}
function nearBottom() {
  const el = scroller.value
  return !el || el.scrollHeight - el.scrollTop - el.clientHeight < 80
}
function stick(force) {
  const el = scroller.value
  // 组件隐藏（display:none）时布局高度为 0，不能在这里改 scrollTop，否则会把
  // 位置重置到顶部；回到本页时再按离开前的意图落底。
  if (!el || store.view !== 'agent') return
  if (force || nearBottom()) el.scrollTop = el.scrollHeight
}

// 切走时记住是否停在底部（或正在流式），切回来按需落到最新一条。
let backToBottom = false
watch(() => store.view, (v, prev) => {
  if (prev === 'agent' && v !== 'agent') {
    backToBottom = nearBottom() || busy.value
    // v-show 只藏主视图，抽屉是 fixed 兄弟节点；切走时主动收起，别盖到别的页上
    // 工具面板的标签态由面板自己管，这里无需额外收尾。
    fileDrawer.value?.close()
  } else if (v === 'agent') nextTick(() => { if (backToBottom) stick(true) })
})

watch(() => store.acpOpenThread, id => {
  if (!id || !loaded.value) return
  store.acpOpenThread = ''
  if (threads.value.some(t => t.id === id)) select(id)
  else toast('这条会话已经不存在了', true)
})

/* ---------- 发送与排队 ----------
   回答进行中照样能继续输入：这条消息提交给服务端，它排进**服务端队列**，本轮跑完
   按顺序依次发出。排队放在服务端是为了两端同步——手机端排的队，桌面端看得见同一
   份位次，也能把它撤掉。ACP 要求同一 session 的 prompt 串行（C3），所以队列一次
   只放一条上路——前一轮 finally 之后再取下一条，不是并发打两轮，而是"排队等轮到
   它"。 */
async function send() {
  if (!enabled.value) { toast('智能体功能未开启（设置 → 智能体）', true); return }
  const text = input.value.trim()
  if (!text && !pendingImages.value.length) return
  if (!currentId.value) { toast('先新建一个工作区并在里面建会话', true); return }
  const owner = currentId.value
  const st = stateOf(owner)
  // 正忙着也照样提交：服务端把它排进队列（两端同一份位次），不用本端重发。
  await startTurn(owner, text, takePending(st))
}

/* ---------- 目标模式（ThreadGoal） ---------- */
// 状态由 thread.goal.updated 事件驱动（onThreadEvent 特判区），这里只管
// 控制动作与表单。设定/恢复会立即排入目标的第一/下一轮（服务端队列）。
const goal = computed(() => (cur.value ? cur.value.goal : null))
const goalMaxRounds = computed(() => (goal.value && goal.value.maxRounds) || 8)
const goalFormOpen = ref(false)
const goalDraftText = ref('')
const goalDraftBudget = ref('')
const goalDraftRounds = ref('')
const goalBusy = ref(false)

function startGoalForm() {
  goalFormOpen.value = true
  goalDraftText.value = goal.value ? goal.value.objective : ''
  goalDraftBudget.value = String((goal.value && goal.value.tokenBudget) || 120000)
  goalDraftRounds.value = String((goal.value && goal.value.maxRounds) || 8)
}

function submitGoal() {
  const objective = goalDraftText.value.trim()
  if (!objective) { toast('目标内容不能为空', true); return }
  goalAction('set', { objective, tokenBudget: Number(goalDraftBudget.value) || 0, maxRounds: Number(goalDraftRounds.value) || 0 })
}

async function goalAction(action, extra = {}) {
  if (!currentId.value || goalBusy.value) return
  goalBusy.value = true
  try {
    const r = await api('POST', `/api/acp/threads/${currentId.value}/goal`, { action, ...extra })
    if (cur.value) cur.value.goal = r.goal || null
    if (action === 'set') goalFormOpen.value = false
    toast({ set: '目标已设定，开始推进', pause: '目标已暂停', resume: '目标已恢复', clear: '目标已清除' }[action] || '已更新')
  } catch (e) {
    toast('目标操作失败：' + e.message, true)
  } finally {
    goalBusy.value = false
  }
}

function queueState(id) { return states[id] || null }

// queueUpsert 把「又排进一条」写进本端的队列视图。队列在服务端，这里只是把
// 广播来的那一条并进来（位次用服务端给的）。
function queueUpsert(tid, ev) {
  const st = states[tid]
  if (!st || !ev || !ev.turnId) return
  const item = {
    turnId: ev.turnId, text: ev.text || '',
    position: ev.position || (st.queue.length + 1),
    images: ev.images || 0, imageIds: [],
  }
  const i = st.queue.findIndex(q => q.turnId === ev.turnId)
  if (i >= 0) st.queue.splice(i, 1, item)
  else st.queue.push(item)
}

// queueRemove 把一条移出队列视图（它开跑了，或被撤了）。位次顺延。
function queueRemove(tid, turnId) {
  const st = states[tid]
  if (!st || !turnId) return
  const i = st.queue.findIndex(q => q.turnId === turnId)
  if (i < 0) return
  st.queue.splice(i, 1)
  st.queue.forEach((q, k) => { q.position = k + 1 })
}

// applyQueueSnapshot 按服务端给的队列快照重画排队条。
//
// 快照是权威的那一份：位次、顺序、内容都以它为准。两端各算各的位次必然对不上
// （挪了队首、改了文字之后尤其明显）。
function applyQueueSnapshot(tid, snap) {
  const st = states[tid]
  if (!st || !snap) return
  if (Array.isArray(snap.items)) {
    st.queue = snap.items.map(it => ({
      turnId: it.turnId, text: it.text || '',
      position: it.position || 0, images: it.images || 0, imageIds: it.imageIds || [],
    }))
    // 正在编辑的那条要是没了（被另一端撤了，或已经开跑），编辑态得收掉。
    if (st.editingTurnId && !st.queue.some(q => q.turnId === st.editingTurnId)) {
      st.editingTurnId = ''
      st.editDraft = ''
    }
  }
  if (typeof snap.paused === 'boolean') st.queuePaused = snap.paused
}

// loadQueue 拉这条会话的服务端队列快照（排队项与暂停状态）。两端拿到的是同一份
// ——队列在服务端，不在某一端的内存里。
async function loadQueue(id) {
  const st = stateOf(id)
  if (!st) return
  try {
    const r = await api('GET', `/api/acp/threads/${id}/queue`)
    applyQueueSnapshot(id, r)
  } catch (e) { /* 拉不到就按空队列显示：排队只是提示，不该挡住对话 */ }
}

// cancelQueueItem 撤掉一条排队项：撤的是服务端队列里的那一条，两端同时生效。
async function cancelQueueItem(id, turnId) {
  try {
    await api('POST', `/api/acp/threads/${id}/queue/cancel`, { turnId })
    const st = queueState(id)
    if (st) st.queue = st.queue.filter(q => q.turnId !== turnId)
  } catch (e) { toast('撤不掉：' + e.message, true) }
}

// clearQueue 清空队列：服务端一次撤一条，这里逐条撤。
async function clearQueue(id) {
  const st = queueState(id)
  if (!st) return
  for (const q of [...st.queue]) {
    try { await api('POST', `/api/acp/threads/${id}/queue/cancel`, { turnId: q.turnId }) } catch (e) { /* 已开跑的那条撤不掉，跳过 */ }
  }
  st.queue = []
}

// editQueueItem 取回编辑：先把服务端队列里的这条撤掉，再把文本与图片放回输入区
// （不覆盖已经敲了的内容）。撤与放回是一套动作——服务端那条不撤，等下会重复跑。
async function editQueueItem(id, i) {
  const st = queueState(id)
  if (!st || !st.queue[i]) return
  const item = st.queue[i]
  try {
    await api('POST', `/api/acp/threads/${id}/queue/cancel`, { turnId: item.turnId })
  } catch (e) { toast('这条已经开跑了，取不回：' + e.message, true); return }
  st.queue.splice(i, 1)
  if (st.editingTurnId === item.turnId) { st.editingTurnId = ''; st.editDraft = '' }
  input.value = input.value.trim() ? input.value + '\n' + item.text : item.text
  for (const iid of item.imageIds || []) {
    st.pending.push({ id: iid, url: '/api/upload/' + iid })
  }
}

// moveQueueItem 「提到队首」：挪位次是**服务端**能力——POST 过去，服务端重排后
// 广播一份队列快照，两端按同一份重画（不各算各的位次）。
async function moveQueueItem(id, turnId) {
  try {
    await api('POST', `/api/acp/threads/${id}/queue/move`, { turnId, position: 1 })
  } catch (e) { toast('挪不动：' + e.message, true) }
}

// 行内编辑的输入框：同一时刻只编辑一条，一个引用就够。
let editInputEl = null
function setEditInput(el) { editInputEl = el }

// startEditQueueItem 开始行内编辑：把这条的文字摊成输入框。
// 改的是服务端队列里的那一份——只改前端的话，另一端看到的还是旧内容。
function startEditQueueItem(id, turnId) {
  const st = queueState(id)
  if (!st) return
  const item = st.queue.find(q => q.turnId === turnId)
  if (!item) return
  st.editingTurnId = turnId
  st.editDraft = item.text
  nextTick(() => {
    if (editInputEl && editInputEl.focus) {
      editInputEl.focus()
      editInputEl.select()
    }
  })
}

// saveEditQueueItem 存下行内编辑：写回服务端队列（turnId、位次与图片不动）。
async function saveEditQueueItem(id, turnId) {
  const st = queueState(id)
  if (!st) return
  const text = st.editDraft.trim()
  if (!text) { toast('内容不能为空：撤掉这条重发吧', true); return }
  try {
    await api('POST', `/api/acp/threads/${id}/queue/edit`, { turnId, text })
    st.editingTurnId = ''
    st.editDraft = ''
  } catch (e) { toast('改不了：' + e.message, true) }
}

// cancelEditQueueItem 放弃行内编辑：草稿丢掉，队列那条一个字都不动。
function cancelEditQueueItem(id) {
  const st = queueState(id)
  if (!st) return
  st.editingTurnId = ''
  st.editDraft = ''
}

// toggleQueuePause 暂停/继续队列：服务端状态，两端同步。
async function toggleQueuePause(id) {
  const st = queueState(id)
  if (!st) return
  const paused = !st.queuePaused
  try {
    await api('POST', `/api/acp/threads/${id}/queue/pause`, { paused })
    st.queuePaused = paused
    toast(paused ? '队列已暂停：本轮跑完先停在这里' : '队列已继续发送')
  } catch (e) { toast('改不了队列状态：' + e.message, true) }
}

// 把待发图片从输入区交给这一轮；对象 URL 由接收方负责释放
function takePending(st) {
  return st.pending.splice(0).map(p => ({ id: p.id, url: p.url }))
}

// scrollAfterRender 渲染后滚到底：只在看的就是这个会话时才滚
// （切到别的会话去了，别把别人的会话拽到底）。
function scrollAfterRender() {
  if (currentId.value === ownerId()) nextTick(() => stick())
}

// ownerId 当前查看的会话 id（事件回调里用它判断要不要滚）。
function ownerId() { return currentId.value }

// refreshThreadList 轮末重拉会话列表：标题是首轮开始时在服务端派生的，
// 状态与更新时间也只存在服务端投影里——提交式改造后事件流只管时间线，
// 不刷的话侧栏那条会一直停留在提交时的「新会话」。正看着的那条顺手
// 记成已读，免得刚跑完的一轮给自己挂个未读点。
function refreshThreadList(owner) {
  load().then(() => { if (currentId.value === owner) markSeen(owner) })
}

/* ---------- 事件订阅（双端同步） ---------- */
// 每个会话一条订阅（会话 key = acp:<threadID>）。打开会话时订阅，切走时退订，
// 卸载组件时全部退掉——留着连接会在内核里积一条没人读的连接。
function threadEventKey(tid) { return 'acp:' + tid }

// dropTyping 收掉「输入中」占位气泡。调用时机是**这一轮真的吐出东西**（首个
// 增量/思考/工具步骤）或这一轮收尾——不能在提交的 HTTP 返回时就收：提交接口是
// 「立刻回 turnId」，agent 冷启动到首字常常要好几秒，那段时间界面上什么都没有，
// 看起来就像消息丢了。
function dropTyping(st) {
  const t = st.typing
  if (!t) return
  st.typing = null
  const i = st.messages.indexOf(t)
  if (i >= 0) st.messages.splice(i, 1)
}

// staleEnd 判断一条收尾帧是不是「已经讲过的旧轮次」：订阅从投影序号续起时，
// 服务端会把上一轮的 turn.end 重放一次。只认本端记着的当前轮——两边都有 id 且
// 对不上才算旧帧；认不出来时按新帧处理，保持老行为。
function staleEnd(st, ev) {
  const ended = (ev && ev.turnId) || ''
  const known = st.runningTurnId || st.turnId
  return !!(ended && known && ended !== known)
}

// threadEventCtx(tid) 构造共享翻译层的回调集：实时事件（onThreadEvent）与
// 轮内累积回放（replayLiveTurn）共用同一份，渲染出的时间线必然一致。
function threadEventCtx(tid) {
  const st = states[tid]
  if (!st) return null
  return {
    messages: st.messages,
    mine: clientId,
    // 会话页有独立的队列面板：排队的提问不进对话气泡，只在面板里等待位次，
    // 真开跑时由 user.message 补进对话（见 turnevents.js 的 queuePanel）。
    queuePanel: true,
    // 只造不 push：turnevents 的 botFor 负责挂上去（这里再 push 会渲染两份）。
    makeBot: () => reactive({ role: 'bot', text: '', streaming: true, paused: false, blocks: [], turn: null, round: 0, changes: null }),
    // imgCount 可能是图片数量（ACP 侧）或附件数组长度（主会话），两种都收下。
    makeUser: (text, images, imgCount) => reactive({ role: 'user', text, images: images || [], imgCount: typeof imgCount === 'number' ? imgCount : (images || []).length }),
    onDelta: (bot, delta) => {
      if (bot) bot.rate = feedRate(bot, delta)
      scrollAfterRender()
    },
    onThinking: () => scrollAfterRender(),
    onStep: () => scrollAfterRender(),
    // turn.start 是「这一轮真的在跑」的唯一权威来源：另一端点发起的轮本端没
    // 提交过，只有它能把 runningTurnId 与 busy 状态补上（否则本端既显示不出
    // 正在回答，点停止也拿不到可用的 turnId）。
    onStart: (bot, ev2) => {
      st.runningTurnId = ev2.turnId || ''
      st.phase = 'streaming'
      // 轮一开始就刷一次列表：标题是服务端在轮开始时派生的，状态也要翻成
      // running——手机端发起的轮，桌面侧栏这时才能标出「生成中」与新标题。
      refreshThreadList(tid)
    },
    onEnd: (bot, ev2) => {
      if (staleEnd(st, ev2)) {
        // 订阅从投影序号续起时，上一轮的收尾帧会再重放一次。它不能把刚由服务端
        // 放出去的新一轮归位：那会把 phase 打回 idle，随后的投影覆盖就把「刚
        // 排上队的问题」冲掉（用户看到气泡没打印出来）。只刷列表。
        refreshThreadList(tid)
        return
      }
      st.phase = 'idle'
      st.runningTurnId = ''
      st.turnId = ''
      if (ev2 && ev2.turn) turnTotals.set(tid, ev2.turn)
      // 队列在服务端：下一条由服务端自己放出去，本端不用管。
      refreshThreadList(tid)
      // 后台会话的订阅只为等这一轮收尾：收到了就退掉，连接位还回去。
      if (tid !== currentId.value) unsubscribeThread(tid)
      scrollAfterRender()
    },
    onError: (text, bot) => {
      st.phase = 'idle'
      st.runningTurnId = ''
      st.turnId = ''
      if (bot) {
        bot.streaming = false
        if (!bot.text) bot.text = text
        else bot.text += String.fromCharCode(10, 10) + text
      }
      refreshThreadList(tid)
      if (tid !== currentId.value) unsubscribeThread(tid)
      scrollAfterRender()
    },
    onCanceled: turnId => {
      // 被取消的若是正在跑的那一轮，状态就地归位（排队轮的取消与此无关）。
      if (!turnId || st.runningTurnId === turnId) {
        st.runningTurnId = ''
        st.phase = 'idle'
      }
      refreshThreadList(tid)
      if (tid !== currentId.value) unsubscribeThread(tid)
    },
    // 状态行就长在「输入中」气泡里（启动 agent / 重接会话 / 连接中断重试）。
    onStatus: text => { if (text && st.typing) st.typing.label = text },
    onRemoteUser: () => scrollAfterRender(),
  }
}

// onThreadEvent 把事件交给共享翻译层：与聊天页、手机端同一条渲染路径。
function onThreadEvent(tid, ev) {
  const st = states[tid]
  if (!st) return
  // 队列变化：排队在服务端，两端看到的是同一份（排队项增删、暂停状态）。
  if (ev && ev.type === 'turn.queued') queueUpsert(tid, ev)
  else if (ev && ev.type === 'turn.canceled') queueRemove(tid, ev.turnId)
  else if (ev && ev.type === 'turn.start') queueRemove(tid, ev.turnId)
  else if (ev && ev.type === 'turn.queue') applyQueueSnapshot(tid, ev)
  else if (ev && ev.type === 'thread.goal.updated') st.goal = ev.goal || null
  // 有内容落地就撤掉占位气泡；turn.start 只是「agent 接活了」，这之后才是
  // 等首字的空窗，占位还得留着。
  if (ev && ['delta', 'thinking', 'step', 'plan', 'paused', 'turn.end', 'turn.error', 'turn.canceled'].includes(ev.type)) {
    dropTyping(st)
  }
  const ctx = threadEventCtx(tid)
  if (ctx) applyEvent(ev, ctx)
}

// subscribeThread 订阅某会话的事件流。已订阅则不重复订阅。
//
// since 省略时用这条会话最后收到的 seq；打开会话时由 select 传「投影覆盖到的序号」——
// 传 0 等于「只要新事件」，服务端会跳过缓冲里的旧事件，另一端正在跑的那一轮
// （提问、turn.start、已产出的增量）就整段丢了。
function subscribeThread(tid, since) {
  if (!tid || threadSubs.has(tid)) return
  const key = threadEventKey(tid)
  const from = since != null ? since : (threadSeqs.get(tid) || 0)
  if (from) threadSeqs.set(tid, from)
  threadSubs.set(tid, subscribe(key, from, {
    onEvent: ev => {
      if (ev && ev.seq) { threadSeqs.set(tid, ev.seq); resyncFloor.delete(tid) }
      onThreadEvent(tid, ev)
    },
    // 缺口过大：全量重拉这个会话的历史（投影在服务端，以它为准），再按新游标重订。
    onResync: (seq) => reloadThread(tid, seq),
    onState: () => {},
  }))
}

// unsubscribeThread 退订某会话的事件流。
// 这一会话还有一轮在跑（phase=streaming）时**不退**：切走就退订的话，收尾
// 事件收不到，st.phase 永远停在 streaming——侧栏的「生成中」就再也不熄。
// 退订推迟到这一轮的收尾事件里做（onEnd/onError/onCanceled）；dropState 等
// 销毁场景传 force 直接退。后台流最多也就并发生成的会话数那几条，不会压爆
// 浏览器同源连接池。
function unsubscribeThread(tid, force = false) {
  const sub = threadSubs.get(tid)
  if (!sub) return
  if (!force && states[tid] && states[tid].phase === 'streaming') return
  sub.stop()
  threadSubs.delete(tid)
}

async function startTurn(owner, text, shots) {
  const st = stateOf(owner)
  const shown = () => currentId.value === owner

  // 提交前先记住本端此刻的状态：这次提交可能被服务端排队（202），而**上一轮
  // 可能还在跑**——排队的那条不能把「正在回答」与停止键一起收掉。
  const wasStreaming = st.phase === 'streaming'
  const prevTurnId = st.turnId
  const prevTyping = st.typing
  if (shown()) {
    input.value = ''
    persistDraft(owner, '')
  }
  const attachments = shots.map(s => s.id)
  // 气泡直接渲染原图：用服务端 URL（/api/upload/:id），刷新后历史重载也能显示
  const sentImgs = attachments.map(id => '/api/upload/' + id)
  const userMsg = reactive({ role: 'user', text,
    images: sentImgs, imgCount: attachments.length })
  const typing = reactive({ role: 'typing', label: '' })
  st.messages.push(userMsg)
  st.messages.push(typing)
  st.typing = typing // 占位气泡由事件流收（首字/收尾），不跟着提交请求走
  // 预览即时清空（气泡已接手展示，对象 URL 用完即释放）
  for (const s of shots) URL.revokeObjectURL(s.url)
  st.phase = 'streaming'
  scrollAfterRender()

  const controller = new AbortController()
  inflight.set(owner, controller)
  // bot 气泡由事件流创建（turnevents 的 botFor 按 turnId 归属），
  // 这里不再自己造——否则同一条回答会分裂成两个气泡。
  let submitted = false
  try {
    const res = await fetch(`/api/acp/threads/${owner}/chat`, {
      method: 'POST',
      headers: authHeaders({ 'Content-Type': 'application/json' }),
      body: JSON.stringify({ message: text, attachments, clientId, device }),
      signal: controller.signal,
    })
    if (res.status === 403) { authFailed(); return }
    let data = null
    try { data = await res.json() } catch { /* 非 JSON 响应 */ }
    if (!res.ok) {
      const msg = (data && data.body && data.body.error) || ('HTTP ' + res.status)
      throw new Error(msg)
    }
    // 提交成功：这一轮的内容从事件流来（会话 key = acp:<threadID>）。
    const r = (data && data.body) || {}
    submitted = true
    // 气泡带上 turnId：事件流按它归属（排队中的那条靠它挂上「排队中」标记）。
    userMsg.turnId = r.turnId || ''
    if (r.status === 'queued') {
      // 会话正忙着：这一轮排进了**服务端**队列（两端同一份位次）。不用重发——
      // 服务端会按顺序自己把它跑掉；本端把气泡标成「排队中 · 第 N 位」。
      //
      // 只有「本来就没有一轮在跑」才把界面收回空闲：本端自己那一轮还在跑的话，
      // 界面得继续显示「正在回答」与停止键（停的仍是在跑的那一轮，不是排队的
      // 这条），主键也继续是「加入队列」——不然第二条就排不进去了。
      if (wasStreaming) {
        st.phase = 'streaming'
        st.turnId = prevTurnId
      } else {
        st.phase = 'idle'
        st.turnId = ''
      }
      dropTyping(st)
      // 上一轮还在跑的话，它的「输入中」占位还归它管（别把它落在这儿）。
      if (prevTyping && st.messages.indexOf(prevTyping) >= 0) st.typing = prevTyping
      // 排队的不留在对话里：只在底部队列面板（「N 条排队中」）里显示位次。
      // 等它真开跑，事件流的 user.message 会把它作为正常提问补进对话——
      // 那才是「发出去」的时刻。
      const ui = st.messages.indexOf(userMsg)
      if (ui >= 0) st.messages.splice(ui, 1)
      toast('这一轮正在跑，你的问题已排到队列第 ' + (r.position || 1) + ' 位')
    } else {
      st.turnId = r.turnId || ''
    }
  } catch (e) {
    if (e.name !== 'AbortError') toast('发送失败：' + e.message, true)
  } finally {
    if (inflight.get(owner) === controller) inflight.delete(owner)
    // 回复内容由事件流补齐；提交没成功就别留着 streaming——否则界面一直
    // 卡在「正在回答」，点停止还会拿着上一次提交的旧 turnId 去停（被后端拒绝）。
    if (!submitted) { st.phase = 'idle'; st.turnId = ''; dropTyping(st) }
  }
}

// retryLast 重发上一条提问：失败的那一轮常常一句就能重跑（进程冷启动、网络抖动）。
// 图片按 URL 还原成上传 id，和正常发送走同一条提交链路。
function retryLast() {
  const owner = currentId.value
  if (!owner) return
  let q = null
  for (let i = messages.value.length - 1; i >= 0; i--) {
    if (messages.value[i].role === 'user') { q = messages.value[i]; break }
  }
  if (!q || !(q.text || '').trim()) { toast('没有可重发的提问', true); return }
  const shots = (q.images || [])
    .map(u => ({ id: String(u).split('/').pop(), url: u }))
    .filter(s => s.id)
  startTurn(owner, q.text, shots)
}

async function stop() {  const st = cur.value
  if (!currentId.value || !st) return
  // 优先用事件流确认的「正在跑的那一轮」：另一端点发起的轮本端没提交过，
  // 只有它知道 turnId；本端刚提交、turn.start 还没到时退回本端提交的 turnId。
  const turnId = st.runningTurnId || st.turnId
  if (!turnId) { toast('这个会话现在没有正在跑的轮次', true); return }
  try { await api('POST', `/api/acp/threads/${currentId.value}/stop`, { turnId }) }
  catch (e) { toast('停止失败：' + e.message, true) }
}

/* ---------- 图片附件（复用聊天页上传链路，单张 ≤5MB；按钮选图与粘贴共用） ---------- */
function pick() { fileInput.value && fileInput.value.click() }
function onFilesPicked(ev) {
  const files = Array.from(ev.target.files || [])
  ev.target.value = ''
  addImageFiles(files)
}
// 剪贴板里有文件才接管：只认图片（上传链路仅 png/jpeg/webp），非图片文件明确忽略；
// 纯文本粘贴保持浏览器默认行为（同主会话聊天页）。
function onPaste(ev) {
  const files = Array.from(ev.clipboardData?.files || [])
  if (!files.length) return
  ev.preventDefault()
  const imgs = files.filter(f => f.type.startsWith('image/'))
  const skipped = files.length - imgs.length
  if (skipped) toast(`剪贴板里有 ${skipped} 个非图片文件，已忽略（目前只支持图片）`, true)
  if (imgs.length) addImageFiles(imgs)
}
async function addImageFiles(files) {
  const st = stateOf(currentId.value) // 图片归当时正在输入的那个会话，中途切走也不串台
  if (!st) { toast('先新建一个工作区并在里面建会话', true); return }
  for (const file of files) {
    if (st.pending.length >= 4) { toast('一条消息最多 4 张图片', true); break }
    if (file.size > 5 * 1024 * 1024) { toast(`图片 ${file.name} 超过 5MB 上限`, true); continue }
    const fd = new FormData()
    fd.append('file', file)
    try {
      const r = await api('POST', '/api/upload', fd)
      st.pending.push({ id: r.id, url: URL.createObjectURL(file) })
    } catch (e) { toast('上传失败：' + e.message, true) }
  }
}
function removePreview(p) {
  const st = stateOf(currentId.value)
  if (!st) return
  const i = st.pending.indexOf(p)
  if (i >= 0) st.pending.splice(i, 1)
  URL.revokeObjectURL(p.url)
}
// 附件预览：发出去的那条按服务端地址（/api/upload/:id）看，待发的那条按本地 blob 看。
// 一次把整组图交给预览层，多张可以左右翻。
function previewImages(urls, at = 0) {
  imgLightbox.value?.show(urls, at)
}
</script>

<template>
  <!-- 组件多根（抽屉/Teleport 是兄弟节点），v-show 只能落在主根上；
       App 只在首次进入时挂载，之后靠这里随导航隐藏/恢复。 -->
  <div id="workspaceView" class="view" v-show="store.view === 'agent'">
    <!-- 左：工作区（一组目录 + 挂在它里面的会话） -->
    <aside class="ag-rail">
      <div class="ag-rail-head" data-tauri-drag-region>
        <b>工作区</b>
        <div class="ag-rail-acts">
          <button class="ib-btn" aria-label="收起全部工作区" title="收起全部工作区"
                  :disabled="!currentWsId" @click="collapseAll">
            <svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"
                 stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="m7 10 5-5 5 5M7 14l5 5 5-5"/></svg>
          </button>
          <button class="ib-btn" :class="{ active: creatingWs }" aria-label="新建工作区" title="新建工作区" @click="openCreateWs">
            <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><path d="M12 5v14M5 12h14"/></svg>
          </button>
        </div>
      </div>
      <!-- 列表视图切换：分组管理 vs 跨工作区找最近活动 -->
      <div class="ws-seg" role="group" aria-label="列表视图">
        <button :class="{ on: view === 'grouped' }" :aria-pressed="view === 'grouped'" @click="setView('grouped')">按工作区</button>
        <button :class="{ on: view === 'recent' }" :aria-pressed="view === 'recent'" @click="setView('recent')">最近更新</button>
      </div>

      <!-- 新建工作区：名字留空回落主目录名；目录一个都不给则用临时工作区目录 -->
      <div v-if="creatingWs" class="ag-form">
        <label class="meta">名字（留空用主目录名）</label>
        <input v-model="wsForm.name" aria-label="工作区名字" placeholder="比如 proj-a">
        <label class="meta">源文件夹（agent 在这里干活，会写入文件，可加多个）</label>
        <ul v-if="wsForm.dirs.length" class="ws-dirs">
          <li v-for="(d, i) in wsForm.dirs" :key="d" class="ws-dir" :class="{ primary: i === 0 }">
            <span class="ws-dir-txt" :title="d">{{ base(d) }}</span>
            <span v-if="i === 0" class="ws-tag">主</span>
            <span class="ag-del" role="button" :aria-label="'移除目录 ' + d" @click="removeWsFormDir(i)">×</span>
          </li>
        </ul>
        <button type="button" class="ag-ws-pick" title="选择目录加入工作区"
                @click="openDirPicker(addWsFormDir, wsForm.dirs[0] || '')">
          <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" aria-hidden="true"><path d="M3 7a2 2 0 0 1 2-2h4l2 2h8a2 2 0 0 1 2 2v8a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2z"/></svg>
          <span>添加源文件夹…</span>
        </button>
        <p class="meta ag-ws-hint">第一个源文件夹是会话的主目录，其余作为扩展根下发（agent 声明支持才生效）。<br>都不填则用临时工作区目录（数据目录 acp-sessions/）。</p>
        <div class="ag-form-acts">
          <button class="btn sm primary" @click="submitWs">创建</button>
          <button class="btn sm" @click="creatingWs = false">取消</button>
        </div>
      </div>

      <div class="ag-list">
        <!-- 「最近更新」：跨工作区摊平，多项目切换时先找活、不先找项目 -->
        <template v-if="view === 'recent'">
          <div v-for="t in recentThreads" :key="t.id" class="ag-item" role="button" tabindex="0"
               :class="{ active: t.id === currentId }"
               @click="openFromRecent(t)" @keydown.enter.prevent="openFromRecent(t)">
            <span class="ag-item-main">
              <span class="ag-title">
                {{ t.title || '新会话' }}
                <span v-if="t.state === 'interrupted'" class="ag-state warn" title="上次会话被中断，继续发消息会重接上下文">已中断</span>
                <span v-else-if="t.state === 'orphaned'" class="ag-state bad" title="绑定的 agent 已被删除，历史仍可查看">不可用</span>
              </span>
              <span class="meta">{{ wsName(t.workspaceId) }} · {{ t.agent }}{{ ago(activeAt(t)) ? ' · ' + ago(activeAt(t)) : '' }}</span>
            </span>
            <SessionStatusBadge :status="statusFor(t)" />
            <span class="ag-del" role="button" :aria-label="'删除 ' + (t.title || '会话')"
                  title="删除会话" @click.stop="askRemoveThread(t)">×</span>
          </div>
          <div v-if="loaded && !recentThreads.length" class="ag-empty meta">还没有会话。切到「按工作区」，在工作区里新建一条。</div>
        </template>

        <!-- 「按工作区」：分组列表，展开的那组里管理源文件夹与会话 -->
        <template v-else>
          <div v-for="ws in orderedWorkspaces()" :key="ws.id" class="ws-item" :class="{ active: ws.id === currentWsId }">
            <div class="ws-head" role="button" tabindex="0" :aria-expanded="ws.id === currentWsId"
                 @click="toggleWs(ws.id)" @keydown.enter.prevent="toggleWs(ws.id)">
              <svg class="ws-caret" :class="{ open: ws.id === currentWsId }" width="12" height="12" viewBox="0 0 24 24"
                   fill="none" stroke="currentColor" stroke-width="2.4" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="m9 6 6 6-6 6"/></svg>
              <span class="ag-item-main">
                <span class="ag-title" :title="ws.name">
                  <span v-if="ws.pinned" class="ws-pin-mark" title="已置顶" aria-hidden="true">★</span>{{ ws.name }}</span>
                <span class="meta">{{ ws.dirs.length }} 个文件夹 · {{ wsThreads(ws.id).length }} 条会话</span>
              </span>
              <!-- 折叠着也要能看出这组里有事：缺文件夹、待处理、执行中、失败 -->
              <span v-if="missingDirs(ws).length" class="ws-warn"
                    :title="'有 ' + missingDirs(ws).length + ' 个源文件夹已被删除或移动，去「编辑工作区」看'">缺{{ missingDirs(ws).length }}</span>
              <template v-if="ws.id !== currentWsId">
                <span v-if="wsSummary(ws.id).running" class="ag-gen"
                      :title="'该工作区有 ' + wsSummary(ws.id).running + ' 条会话正在执行'">{{ wsSummary(ws.id).running }} 执行中</span>
                <span v-if="wsSummary(ws.id).needsYou" class="ws-wait"
                      :title="'该工作区有 ' + wsSummary(ws.id).needsYou + ' 条会话在等你处理'">{{ wsSummary(ws.id).needsYou }} 待处理</span>
                <span v-if="wsSummary(ws.id).failed" class="ws-fail"
                      :title="'该工作区有 ' + wsSummary(ws.id).failed + ' 条会话上一轮失败'">{{ wsSummary(ws.id).failed }} 失败</span>
                <span v-if="wsSummary(ws.id).fresh" class="ws-unread"
                      :title="'该工作区有 ' + wsSummary(ws.id).fresh + ' 条会话有未读新内容'">{{ wsSummary(ws.id).fresh }} 未读</span>
              </template>
              <!-- 新建会话与「…」并列：一行只留这两个动作，其余收进菜单 -->
              <button class="ib-btn ws-icon" :class="{ active: sessionFor === ws.id }"
                      :aria-label="'在 ' + ws.name + ' 新建会话'" title="新建会话（选 agent、可预设标题）"
                      @click.stop="toggleSessionForm(ws.id)">
                <!-- 对话气泡里带个加号：与「…」区分开，"在这组里再开一条" -->
                <svg width="17" height="17" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8"
                     stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                  <path d="M21 11.5a8.4 8.4 0 0 1-8.5 8.3 9 9 0 0 1-3.4-.7L4 20.5l1.4-4.3a8 8 0 0 1-1.4-4.7A8.4 8.4 0 0 1 12.5 3.2 8.4 8.4 0 0 1 21 11.5Z"/>
                  <path d="M12.3 8.6v5.6M9.5 11.4H15"/>
                </svg>
              </button>
              <span class="ws-menu-wrap" @click.stop>
                <button class="ib-btn ws-icon" :class="{ active: wsMenu === ws.id }" :aria-label="ws.name + ' 的更多操作'"
                        aria-haspopup="menu" :aria-expanded="wsMenu === ws.id" title="更多"
                        @click="toggleWsMenu(ws.id)">
                  <svg width="16" height="16" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true"><circle cx="5" cy="12" r="1.7"/><circle cx="12" cy="12" r="1.7"/><circle cx="19" cy="12" r="1.7"/></svg>
                </button>
                <div v-if="wsMenu === ws.id" class="ws-menu pop-anim" role="menu">
                  <button role="menuitem" :aria-label="'编辑工作区 ' + ws.name" @click="openWsDialog(ws)">
                    <svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9"
                         stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M12 20h9"/><path d="M16.5 3.5a2.1 2.1 0 0 1 3 3L7 19l-4 1 1-4Z"/></svg>
                    编辑工作区
                  </button>
                  <button role="menuitem" :aria-label="(ws.pinned ? '取消置顶 ' : '置顶 ') + ws.name" @click="togglePin(ws); closeWsMenu()">
                    <svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9"
                         stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M12 17v5M9 3h6l1 7 2 2H6l2-2 1-7Z"/></svg>
                    {{ ws.pinned ? '取消置顶' : '置顶' }}
                  </button>
                  <button role="menuitem" :aria-label="'多选删除 ' + ws.name + ' 的会话'" @click="enterSelMode(ws.id)">
                    <svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9"
                         stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><rect x="3" y="3" width="18" height="18" rx="3"/><path d="m8.5 12 2.5 2.5 5-5"/></svg>
                    多选删除会话
                  </button>
                  <button role="menuitem" class="danger" :aria-label="'删除工作区 ' + ws.name"
                          @click="askRemoveWorkspace(ws)">
                    <svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9"
                         stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M3 6h18M8 6V4h8v2M6 6l1 14h10l1-14"/></svg>
                    删除工作区
                  </button>
                  <p class="ws-menu-note">删除会连同里面的会话记录一起删；磁盘上的文件夹不动。</p>
                </div>
              </span>
            </div>

            <div v-if="ws.id === currentWsId" class="ws-body">
              <!-- 多选操作条只属于这一个工作区：勾选、全选、删除都只作用这组里的会话 -->
              <div v-if="selActive(ws.id)" class="ws-selbar" role="toolbar"
                   :aria-label="'批量删除 ' + ws.name + ' 的会话'">
                <span class="meta">已选 {{ selThreads.size }} 条</span>
                <button type="button" class="btn sm" aria-label="全选会话" @click="selectAllInWs">全选</button>
                <button type="button" class="btn sm danger" aria-label="删除所选会话" :disabled="!selThreads.size" @click="askRemoveSelected">删除所选</button>
                <button type="button" class="btn sm" aria-label="退出多选" @click="exitSelMode">取消</button>
              </div>
              <!-- 展开体只列会话：源文件夹的查看与增删收进「…」→「编辑工作区」弹窗 -->
              <div class="ws-sec">
                <div v-for="t in visibleSessions(ws)" :key="t.id" class="ag-item"
                     :role="selActive(ws.id) ? 'checkbox' : 'button'" tabindex="0"
                     :class="{ active: t.id === currentId, selected: selActive(ws.id) && selThreads.has(t.id) }"
                     :aria-checked="selActive(ws.id) ? selThreads.has(t.id) : undefined"
                     @click="selActive(ws.id) ? toggleSel(t.id) : select(t.id)"
                     @keydown.enter.prevent="selActive(ws.id) ? toggleSel(t.id) : select(t.id)">
                  <span v-if="selActive(ws.id)" class="ag-check" :class="{ on: selThreads.has(t.id) }" aria-hidden="true">
                    <svg width="11" height="11" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="3.2"
                         stroke-linecap="round" stroke-linejoin="round"><path d="m5 13 4 4L19 7"/></svg>
                  </span>
                  <span class="ag-item-main">
                    <span class="ag-title">
                      <span @dblclick.stop="startRenameThread(t)" :title="'双击改标题：' + (t.title || '新会话')">{{ t.title || '新会话' }}</span>
                      <span v-if="t.state === 'interrupted'" class="ag-state warn" title="上次会话被中断，继续发消息会重接上下文">已中断</span>
                      <span v-else-if="t.state === 'orphaned'" class="ag-state bad" title="绑定的 agent 已被删除，历史仍可查看">不可用</span>
                    </span>
                    <!-- 行上不铺路径：agent + 多久之前动过（完整目录在会话头部与「编辑工作区」里看） -->
                    <span class="meta">{{ t.agent }}{{ ago(activeAt(t)) ? ' · ' + ago(activeAt(t)) : '' }}</span>
                  </span>
                  <SessionStatusBadge :status="statusFor(t)" />
                  <span v-if="!selActive(ws.id)" class="ag-menu-wrap" @click.stop>
                    <button class="ib-btn ws-icon" :class="{ active: threadMenu === t.id }"
                            :aria-label="(t.title || '会话') + ' 的更多操作'" aria-haspopup="menu"
                            :aria-expanded="threadMenu === t.id" title="更多" @click="toggleThreadMenu(t.id)">
                      <svg width="15" height="15" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true"><circle cx="5" cy="12" r="1.7"/><circle cx="12" cy="12" r="1.7"/><circle cx="19" cy="12" r="1.7"/></svg>
                    </button>
                    <div v-if="threadMenu === t.id" class="ws-menu pop-anim" role="menu">
                      <button role="menuitem" :aria-label="'重命名 ' + (t.title || '会话')" @click="startRenameThread(t)">重命名</button>
                      <!-- 交接与上下文数据解耦：agent 不报上下文（minimax）时上下文 chip
                           不出现，这里仍要能给别的 agent 开新会话。 -->
                      <button role="menuitem" :aria-label="'把 ' + (t.title || '会话') + ' 交给其他智能体'"
                              @click="openHandoffDlg(t)">交给其他智能体…</button>
                      <button role="menuitem" class="danger" :aria-label="'删除 ' + (t.title || '会话')"
                              @click="askRemoveThread(t)">删除会话</button>
                    </div>
                  </span>
                </div>
                <button v-if="overflowCount(ws)" class="ws-act"
                        :aria-expanded="showAllWs.has(ws.id) ? 'true' : 'false'"
                        @click="toggleShowAll(ws.id)">
                  {{ showAllWs.has(ws.id) ? '收起会话' : `显示更多（还有 ${overflowCount(ws)} 条）` }}
                </button>
                <div v-if="!wsThreads(ws.id).length && sessionFor !== ws.id" class="meta ws-none">
                  这个工作区还没有会话。
                </div>
              </div>
            </div>
          </div>
        </template>
        <div v-if="!loaded" class="ag-empty meta">正在加载工作区…</div>
        <div v-else-if="!workspaces.length" class="ag-empty meta">还没有工作区。右上角 + 建一个：起个名字、把要干活的目录加进去（可以先不填，用临时目录）。</div>
      </div>
    </aside>

    <!-- 右：对话（进入某个会话后就是原来那套时间线） -->
    <section class="ag-main">
      <template v-if="!loaded">
        <div class="ag-blank">
          <div class="ag-blank-logo">工</div>
          <h3>{{ loadError ? '加载失败' : '正在加载工作区…' }}</h3>
          <p class="meta">{{ loadError || '读取已配置的 agent、工作区与会话列表。' }}</p>
          <button v-if="loadError" class="btn primary" @click="load()">重试</button>
        </div>
      </template>
      <template v-else-if="!enabled">
        <div class="ag-blank">
          <div class="ag-blank-logo">工</div>
          <h3>智能体功能未开启</h3>
          <p class="meta">在「设置 → 智能体」里添加 agent（如 codex、opencode）并打开总开关，<br>然后回到这里建工作区、把活交给它。</p>
          <button class="btn primary" @click="store.settingsSection = 'agent'; store.settingsOpen = true">去设置</button>
        </div>
      </template>
      <template v-else-if="!workspaces.length">
        <div class="ag-blank">
          <div class="ag-blank-logo">工</div>
          <h3>还没有工作区</h3>
          <p class="meta">工作区 = 一组目录（第一个是会话的主目录）。<br>左侧点 + 建一个，再在里面建会话选 agent 工具。</p>
          <button class="btn primary" @click="openCreateWs">新建工作区</button>
        </div>
      </template>
      <template v-else-if="!current">
        <div class="ag-blank">
          <div class="ag-blank-logo">会</div>
          <h3>{{ currentWs ? '在这个工作区里建一个会话' : '选择一个工作区' }}</h3>
          <p class="meta" v-if="currentWs">
            {{ currentWs.name }} 里有 {{ currentWs.dirs.length }} 个目录。建会话时选 agent 工具与主目录，<br>
            第一条消息发出时 agent 进程才会启动。
          </p>
          <p class="meta" v-else>左侧点一个工作区展开它。</p>
          <button v-if="currentWs" class="btn primary" @click="openSessionForm(currentWs.id)">新建会话</button>
        </div>
      </template>
      <template v-else>
      <!-- 终端面板开着时对话区收成左列：head/hint/scroller/foot 整体进 .ag-chat，
           右列是工作区终端（组件 v-show 常驻，开合不打断里面的连接与内容） -->
      <div class="ag-split" :class="{ 'ag-split-focus': toolsFocus }">
        <div class="ag-chat" :style="toolsFocus ? { width: (toolsChatW * 100).toFixed(2) + '%' } : null">
        <header class="ag-head">
          <div class="ag-head-txt">
            <b>{{ current.title || '新会话' }}</b>
            <!-- 头部一行只说四件事：agent、主目录、输出速率、缓存命中率。
                 工作区名/运行状态/扩展目录的生效情况收进 title 悬停提示，不占版面。 -->
            <span class="meta" :title="[(currentWs ? currentWs.name + ' · ' : '') + current.cwd,
                                       stateLabel[current.state] || current.state, dirsNote].filter(Boolean).join(' · ')">
              {{ current.agent }}<template v-if="isBuiltinThread">（内置）</template> · {{ current.cwd }}
              <template v-if="headRate"> · <span title="回答中：实时输出速度（滑动窗口估算，暂时没有文本增量时显示会话平均）；空闲：会话累计输出 ÷ 累计整轮耗时（含工具调用，跳过 agent 未上报用量的轮次）">↓{{ fmtRate(headRate) }} tok/s</span></template>
              <template v-if="current.cacheHit"> · <span title="缓存读 ÷（缓存读 + 缓存写 + 输入），只统计 agent 上报过缓存的轮次">缓存命中 {{ (current.cacheHit * 100).toFixed(1) }}%</span></template>
              <!-- 内置 Friday 没有会话级能力项：权限是全局的那一份，这里直接给档位选择，
                   切换即 POST /api/permissions（与「设置 → 权限」同一入口、同样全局生效）。 -->
              <template v-if="isBuiltinThread && permMode"> · <SelectBox class="ag-perm-box" compact
                      :model-value="permMode" :options="permOptions" aria-label="全局权限模式"
                      :title="permTitle" @update:model-value="setPermMode" /></template>
              <template v-if="current.degraded"> · 会话恢复不可靠</template>
              <template v-if="current.policyFallback"> · <span class="ag-policy" :title="current.policyNote">审批档位实际是 {{ current.policyValueName || current.policyValue }}</span></template>
              <template v-else-if="current.policyNote"> · <span class="ag-policy" :title="current.policyNote">审批档位未下发</span></template>
            </span>
            <!-- 目标推进中才亮：点击打开上下文/目标弹层 -->
            <button v-if="goal && goal.status === 'active'" class="goal-pill" type="button"
                    aria-label="查看目标" title="目标推进中，点击查看详情" @click.stop="toggleCtx">
              ⟳ 目标 · {{ goal.rounds }}/{{ goalMaxRounds }} 轮
            </button>
          </div>
          <!-- 工具面板入口：终端、文件、改动、Git 管理、项目记忆、验证都收在右侧那一列。
               点开把对话分成两栏（面板在右）；面板右上角还有展开按钮，能在工作区内
               一分为二：左边会话、右边工具视图。 -->
          <button class="ib-btn ag-term" :class="{ active: toolsOpen }" aria-label="工具面板"
                  :aria-pressed="toolsOpen"
                  :title="toolsOpen ? '收起工具面板（内容保留）' : '工具面板（终端、文件、改动、Git、记忆、验证）'"
                  @click="toggleTools">
            <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9"
                 stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><use href="#i-terminal"/></svg>
          </button>
          <!-- 应用内全屏：收起左侧全局导航、对话吃满窗口；Esc 归页面处理（先停本轮，空闲时退出） -->
          <button class="ib-btn ag-full" :class="{ active: store.fullscreen }"
                  :aria-label="store.fullscreen ? '退出全屏对话' : '进入全屏对话'"
                  :title="store.fullscreen ? '退出全屏（Esc）' : '全屏对话（Esc 退出）'"
                  @click="store.fullscreen = !store.fullscreen">
            <svg v-if="store.fullscreen" width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor"
                 stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M9 3H5a2 2 0 0 0-2 2v4M15 3h4a2 2 0 0 1 2 2v4M9 21H5a2 2 0 0 1-2-2v-4M15 21h4a2 2 0 0 0 2-2v-4"/></svg>
            <svg v-else width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor"
                 stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M15 3h6v6M9 21H3v-6M21 3l-7 7M3 21l7-7"/></svg>
          </button>
        </header>
        <!-- 状态带只负责显示状态：执行中给用时，失败给原因，待处理指向审批卡。
             停止本轮在输入框旁（halt-btn），这里不再重复放操作键。
             只在有状态时出现，空闲不占一行。 -->
        <div v-if="curStatus && curStatus.id !== 'idle'" class="ag-statusbar" :class="'st-' + curStatus.tone" role="status">
          <SessionStatusBadge :status="curStatus" :elapsed="curElapsed" />
          <span v-if="curStatus.detail" class="ag-status-detail">{{ curStatus.detail }}</span>
          <button v-if="curStatus.id === 'failed'" class="btn sm" type="button" @click="retryLast">重试</button>
        </div>
        <p v-if="STATE_HINT[current.state]" class="ag-hint">{{ STATE_HINT[current.state] }}</p>
        <div ref="scroller" class="ag-scroller" @scroll="onChatScroll">
          <div id="msgList">
            <template v-for="(m, i) in messages" :key="i">
              <div v-if="m.role === 'note'" class="ag-note">{{ m.text }}</div>
              <div v-else class="mrow" :class="m.role === 'typing' ? 'bot' : m.role">
                <div v-if="m.role === 'typing'" class="bubble">
                  <span v-if="m.label" class="ag-typing-label">{{ m.label }}</span>
                  <span class="typing"><i></i><i></i><i></i></span>
                </div>
                <div v-else-if="m.role === 'bot'" class="turn">
                  <TimelineBlocks :blocks="m.blocks" :streaming="m.streaming" :paused="m.paused" :round="m.round"
                                  :rate="m.rate || 0" :base-dir="current?.cwd || ''" @preview="path => fileDrawer.open(path)" />
                  <button v-if="m.changes && m.changes.files.length && !m.streaming"
                          type="button" class="turn-changes" :class="{ reverted: m.changes.revertedAt }"
                          :aria-label="'查看本轮改动的 ' + m.changes.files.length + ' 个文件'"
                          @click="openTurnChanges(m.changes.turnId)">
                    <svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor"
                         stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                      <path d="M4 6h7M4 12h5M4 18h7"/><path d="M14 6h6M14 12h6M14 18h6"/>
                    </svg>
                    <span>本轮改动 {{ m.changes.files.length }} 个文件</span>
                    <span class="tc-stat">
                      <b v-if="m.changes.additions">+{{ m.changes.additions }}</b>
                      <i v-if="m.changes.deletions">-{{ m.changes.deletions }}</i>
                    </span>
                    <span class="tc-more">{{ m.changes.revertedAt ? '已还原 · 查看' : '查看' }}</span>
                  </button>
                  <div v-if="m.turn || (!m.streaming && answerText(m.blocks))" class="turn-foot">
                    <div class="turn-meta">
                      <span v-if="turnOutcome(m)" class="turn-outcome" :class="'st-' + turnOutcome(m).tone">{{ turnOutcome(m).label }}</span>
                      <span v-else-if="!m.streaming && i === messages.length - 1" class="turn-outcome st-ok">完成</span>
                      <span v-if="m.turn" class="turn-total">{{ turnTotalText(m.turn) }}</span>
                    </div>
                    <div v-if="!m.streaming" class="msg-acts">
                      <button class="copy-btn" type="button" title="记到项目记忆"
                              aria-label="记到项目记忆" @click.stop="rememberMessage(m)">
                        <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor"
                             stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                          <path d="M19 21l-7-5-7 5V5a2 2 0 0 1 2-2h10a2 2 0 0 1 2 2z"/>
                        </svg>
                      </button>
                      <CopyMessageButton :blocks="m.blocks" kind="answer" />
                    </div>
                  </div>
                </div>
                <div v-else class="msg-col">
                  <!-- 来源与排队：另一端发来 / 还在等前一轮跑完，两者都要说清，
                       否则用户只看到一句「没回应」的提问。 -->
                  <div v-if="m.remote" class="remote-tag">{{ m.device || '另一端' }}</div>
                  <!-- 附件排在气泡上方（同 ZCode）：图不进气泡，一排缩略图点开看原图。
                       只有服务端回得图（/api/upload/:id）才画；历史里图已丢失时退回
                       下面那行「📷 ×N」的文字提示，不把"有附件"伪装成"看得到图"。 -->
                  <div v-if="m.images && m.images.length" class="msg-imgs">
                    <button v-for="(src, j) in m.images" :key="j" type="button" class="msg-img"
                            :aria-label="'预览第 ' + (j + 1) + ' 张附件'" @click="previewImages(m.images, j)">
                      <img :src="mediaURL(src)" alt="">
                    </button>
                  </div>
                  <div v-if="m.text || (m.imgCount && !(m.images && m.images.length))" class="bubble">
                    {{ m.text }}
                    <span v-if="m.imgCount && !(m.images && m.images.length)" class="meta"> 📷 ×{{ m.imgCount }}</span>
                  </div>
                  <div v-if="m.queued" class="queued-chip">排队中 · 第 {{ m.position || 1 }} 位</div>
                  <div v-if="m.canceled" class="queued-chip">已取消</div>
                  <div class="msg-acts">
                    <CopyMessageButton :text="m.text" :kind="m.role === 'err' ? 'error' : 'question'" />
                  </div>
                </div>
              </div>
            </template>
          </div>
        </div>
        <div class="ag-foot" ref="footEl">
          <button v-show="!chatAtBottom" class="jump-bottom" type="button"
                  aria-label="滚动到最新" title="滚动到最新" @click="jumpBottom">
            <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor"
                 stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M12 5v14"/><path d="m19 12-7 7-7-7"/></svg>
          </button>
          <ChatComposer v-model="input" :placeholder="busy ? '正在回答，这条会排队…' : '给 ' + current.agent + ' 派活…'"
                        aria-label="智能体输入" :busy="busy" :queue-on="busy"
                        :send-label="busy ? '加入队列' : '发送'" :send-disabled="!canSend"
                        @primary="send" @stop="stop" @paste="onPaste">
            <template #previews>
              <!-- 排队条：本轮跑完按顺序依次发出；每条可以提前、取回编辑或撤掉 -->
              <div v-if="cur && cur.queue.length" class="qbar">
                <div class="qbar-head">
                  <span class="meta">
                    {{ cur.queue.length }} 条排队中 ·
                    {{ cur.queuePaused ? '已暂停（本轮跑完先停在这里）' : '本轮跑完依次发出' }}
                  </span>
                  <button class="ib-btn sm" :aria-label="cur.queuePaused ? '继续发送队列' : '暂停发送队列'"
                          :aria-pressed="cur.queuePaused" @click="toggleQueuePause(currentId)">
                    {{ cur.queuePaused ? '继续' : '暂停' }}
                  </button>
                  <button class="ib-btn sm" aria-label="清空队列" @click="clearQueue(currentId)">清空</button>
                </div>
                <ul class="qlist">
                  <li v-for="(q, i) in cur.queue" :key="q.turnId" class="qrow">
                    <span class="qidx" aria-hidden="true">{{ i + 1 }}</span>
                    <!-- 行内编辑：把这条摊成输入框，改完存回服务端（两端同一份内容） -->
                    <template v-if="cur.editingTurnId === q.turnId">
                      <input :ref="setEditInput" v-model="cur.editDraft" class="qedit"
                             aria-label="改这条排队的内容"
                             @keydown.enter.prevent="saveEditQueueItem(currentId, q.turnId)"
                             @keydown.esc.prevent="cancelEditQueueItem(currentId)">
                      <button class="ib-btn sm" aria-label="保存这条的修改" @click="saveEditQueueItem(currentId, q.turnId)">存</button>
                      <button class="ib-btn sm" aria-label="放弃这条的修改" @click="cancelEditQueueItem(currentId)">弃</button>
                    </template>
                    <template v-else>
                      <span class="qtext" :title="q.text">{{ q.text || '（只发图片）' }}</span>
                      <span v-if="q.images" class="qimg">图 {{ q.images }}</span>
                      <button class="ib-btn sm" :aria-label="'把这条提到队首'" :disabled="i === 0"
                              title="提到队首" @click="moveQueueItem(currentId, q.turnId)">↑</button>
                      <button class="ib-btn sm" :aria-label="'编辑这条'" title="就地改这条的内容"
                              @click="startEditQueueItem(currentId, q.turnId)">编辑</button>
                      <button class="ib-btn sm" :aria-label="'取回这条'" title="撤掉这条，把内容放回输入框"
                              @click="editQueueItem(currentId, i)">取回</button>
                      <button class="ib-btn sm" :aria-label="'撤掉这条'" @click="cancelQueueItem(currentId, q.turnId)">×</button>
                    </template>
                  </li>
                </ul>
              </div>
              <div v-if="pendingImages.length" id="attachPreviews">
                <div v-for="(p, pi) in pendingImages" :key="p.url" class="thumb">
                  <button type="button" class="thumb-open" :aria-label="'预览第 ' + (pi + 1) + ' 张待发图片'"
                          @click="previewImages(pendingImages.map(x => x.url), pi)"><img :src="p.url" alt=""></button>
                  <button class="rm" aria-label="移除图片" @click="removePreview(p)">×</button>
                </div>
              </div>
            </template>
            <template #left>
              <!-- 回答进行中：主键归"加入队列"，停止另给一颗（原来挤在同一个键上，
                   现在两件事都能做，不必为停止而放弃输入下一句） -->
              <button v-if="busy" class="ib-btn halt-btn" aria-label="停止本轮" title="停止本轮（队列里已排的不受影响）"
                      @click.stop="stop()">
                <svg width="15" height="15" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true"><rect x="6" y="5" width="4" height="14" rx="1.2"/><rect x="14" y="5" width="4" height="14" rx="1.2"/></svg>
              </button>
              <button class="ib-btn plus-btn" :class="{ active: popOpen }" aria-label="添加" title="添加"
                      aria-haspopup="true" @click.stop="setPop(!popOpen)">
                <svg width="19" height="19" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round"><path d="M12 5v14M5 12h14"/></svg>
              </button>
              <input type="file" ref="fileInput" accept="image/png,image/jpeg,image/webp" multiple hidden @change="onFilesPicked">
              <!-- 上下文水位：agent 自报的窗口占用，常驻只读；没报占用时只显示窗口 -->
              <button v-if="ctx" class="ib-btn ctx-btn" :class="[ctxHot ? 'hot' : '', { active: ctxOpen }]"
                      aria-label="上下文使用情况" aria-haspopup="true"
                      :title="ctxTitle"
                      @click.stop="toggleCtx">
                <svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9"
                     stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M12 3 3 8l9 5 9-5-9-5z"/><path d="m3 16 9 5 9-5"/><path d="m3 12 9 5 9-5"/></svg>
                <span class="ctx-short">{{ ctxShort }}</span>
              </button>
              <!-- 会话能力 chips（统一清单，agent 报什么显示什么；不支持的自动缺席） -->
              <button v-if="capsLoading && !caps" class="ib-btn ctx-btn model-btn" disabled
                      title="正在拉起 agent、建立会话…" aria-label="能力加载中">
                <span class="ctx-short model-short cap-loading">能力加载中…</span>
              </button>
              <button v-for="cap in (caps || [])" :key="cap.id"
                      class="ib-btn ctx-btn model-btn" :class="{ active: capOpen === cap.id }"
                      aria-haspopup="true" :title="capTitle(cap)" :disabled="busy || capBusy"
                      @click.stop="toggleCap(cap)">
                <svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9"
                     stroke-linecap="round" stroke-linejoin="round" aria-hidden="true" v-html="capIcon(cap.kind)"></svg>
                <span class="ctx-short model-short">{{ capCurrentName(cap) }}</span>
                <span v-if="capCurrentCredits(cap)" class="cap-cr">{{ capCurrentCredits(cap) }}</span>
              </button>
            </template>
          </ChatComposer>
          <!-- 加号弹窗：与主会话同款；权限/模式/上下文/模型 chips 是 Friday 大脑功能，ACP agent 不适用 -->
          <div v-show="popOpen" ref="popWrap" class="popover" id="agAddPopover">
            <div class="popover-title pop-anim">添加</div>
            <button class="pop-item pop-anim" @click="pick(); setPop(false)">
              <span class="pi"><svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"><path d="M20 20a2 2 0 0 0 2-2V8a2 2 0 0 0-2-2h-7.9a2 2 0 0 1-1.69-.9L9.6 3.9A2 2 0 0 0 7.93 3H4a2 2 0 0 0-2 2v13a2 2 0 0 0 2 2Z"/><path d="M12 10v6"/><path d="M9 13h6"/></svg></span>
              <span class="pl">添加图片</span>
              <span class="pd">≤5MB，最多 4 张</span>
            </button>
          </div>
          <!-- 能力弹层：按 source 路由热切换，会话上下文保持连续 -->
          <div v-if="openCap" v-show="capOpen" ref="capWrap" class="popover model-popover" id="agCapPopover">
            <div class="popover-title pop-anim">{{ capLabel(openCap) }}</div>
            <button v-for="v in openCap.values" :key="v.value" class="pop-item pop-anim"
                    :class="{ selected: v.value === openCap.currentValue }" :disabled="capBusy"
                    @click="setCap(openCap, v.value)">
              <span class="pi">
                <svg width="17" height="17" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8"
                     stroke-linecap="round" stroke-linejoin="round" aria-hidden="true" v-html="capIcon(openCap.kind)"></svg>
              </span>
              <span class="pl">{{ v.name }}</span>
              <span v-if="v.credits" class="pd cap-credits">{{ v.credits }}</span>
              <span v-else class="pd">{{ v.value }}</span>
            </button>
          </div>
          <!-- 上下文弹层：agent 自报的窗口水位，只读；ACP 无压缩/清除接口 -->
          <div v-if="ctx || goal" v-show="ctxOpen" ref="ctxWrap" class="popover ctx-popover" id="agCtxPopover">
            <div class="popover-title pop-anim">{{ ctx ? '上下文' : '目标' }}</div>
            <template v-if="ctxHasUsage">
              <div class="ctx-meter pop-anim" :class="ctxHot ? 'hot' : ''">
                <div class="ctx-fill" :style="{ width: ctxBarPct + '%' }"></div>
              </div>
              <p class="ctx-line pop-anim">
                <b>{{ ctxPct }}%</b>
                <span class="meta">占用 {{ fmtTokens(ctx.used) }} / 窗口 {{ fmtTokens(ctx.size) }} tokens（agent 自报）</span>
              </p>
            </template>
            <template v-else-if="ctx && ctx.size > 0">
              <p class="ctx-line pop-anim">
                <b>{{ fmtTokens(ctx.size) }}</b>
                <span class="meta">上下文窗口 tokens；agent 未上报当前占用。占用只有 agent 自己知道（ACP 规定由 agent 上报），Friday 不替它推算。</span>
              </p>
            </template>
            <template v-else>
              <p class="ctx-line pop-anim">
                <b>窗口未知</b>
                <span class="meta">agent 没报上下文窗口，也没有可查的模型元数据。</span>
              </p>
            </template>
            <!-- 本轮用量：与窗口占用分开的一条数据（ACP 的 PromptResponse.usage） -->
            <p v-if="ctx && ctx.turn" class="ctx-line pop-anim">
              <b>{{ fmtTokens(ctxTurnTotal) }}</b>
              <span class="meta">最近一轮送进模型的 tokens（未命中缓存 {{ fmtTokens(ctx.turn.in) }}<template v-if="ctx.turn.cacheRead"> + 缓存命中 {{ fmtTokens(ctx.turn.cacheRead) }}</template>），输出 {{ fmtTokens(ctx.turn.out) }}</span>
            </p>
            <div class="perm-foot pop-anim">
              数字来自 agent 的 usage_update，上下文由 agent 的会话自己管理；ACP 协议不提供压缩或清除，重开会话会丢历史。
            </div>
            <!-- 目标模式：objective 挂会话，内核每轮末自动续排（走标准队列）；
                 完成由模型按验收纪律申报，预算与轮数由系统硬停。 -->
            <div class="ctx-goal pop-anim">
              <div class="ctx-goal-title">目标</div>
              <template v-if="goal">
                <p class="ctx-line"><b>{{ GOAL_STATUS_LABEL[goal.status] || goal.status }}</b>
                  <span class="meta">第 {{ goal.rounds }}/{{ goalMaxRounds }} 轮<template v-if="goal.tokenBudget"> · 已用 {{ fmtTokens(goal.tokensUsed) }} / {{ fmtTokens(goal.tokenBudget) }} tokens</template></span></p>
                <p class="ctx-goal-obj">{{ goal.objective }}</p>
                <div v-if="goal.status !== 'complete' && goal.status !== 'limited'" class="ctx-goal-acts">
                  <button v-if="goal.status === 'active'" class="btn sm" :disabled="goalBusy" @click="goalAction('pause')">暂停</button>
                  <button v-if="goal.status === 'paused' || goal.status === 'blocked'" class="btn sm" :disabled="goalBusy" @click="goalAction('resume')">恢复</button>
                  <button class="btn sm" :disabled="goalBusy" @click="goalAction('clear')">清除</button>
                  <button class="btn sm" :disabled="goalBusy" @click="startGoalForm">重新设定</button>
                </div>
              </template>
              <button v-if="!goal && !goalFormOpen" class="btn sm ctx-goal-add" @click="startGoalForm">设定目标…</button>
              <template v-if="goalFormOpen">
                <textarea v-model="goalDraftText" class="dlg-input ctx-goal-input" rows="3"
                          aria-label="目标内容" placeholder="要 agent 自主推进的目标，如：把仓库测试跑绿并输出报告"></textarea>
                <div class="ctx-goal-row">
                  <label class="meta">预算 tokens <input v-model="goalDraftBudget" class="ctx-goal-num" inputmode="numeric" aria-label="token 预算（0 为不限）"></label>
                  <label class="meta">轮数 <input v-model="goalDraftRounds" class="ctx-goal-num" inputmode="numeric" aria-label="最大轮数"></label>
                  <button class="btn sm primary" :disabled="goalBusy || !goalDraftText.trim()" @click="submitGoal">{{ goalBusy ? '…' : (goal ? '重新开始' : '开始推进') }}</button>
                </div>
              </template>
            </div>
          </div>
        </div>
        </div><!-- /.ag-chat -->
        <!-- 统一工具面板：终端、文件、改动、Git 管理、项目记忆、验证。
             面板自己管三种形态（窄图标条 / 并排两栏 / 展开视图），组件常驻不卸载。 -->
        <WorkspaceTools ref="tools" :thread="current" :threads="threads" :messages="messages"
                       :workspace-id="current?.workspaceId || ''"
                       @reverted="onChangesReverted" @layout="onToolsLayout" />
      </div><!-- /.ag-split -->
      </template>
    </section>
  </div>
  <FilePreviewDrawer ref="fileDrawer" />
  <!-- 附件全图预览：气泡上方的缩略图与输入区待发缩略图共用一层 -->
  <ImageLightbox ref="imgLightbox" />
  <!-- 会话重命名：双击标题或「…」→重命名打开；回车提交，Esc/遮罩取消。
       暂存在弹窗里，点「保存」才落后端（留空 = 回到自动命名）。 -->
  <Teleport to="body">
    <div v-if="rename.open" class="dlg-mask" @click.self="closeRenameDialog">
      <div class="dlg dlg-confirm" role="dialog" aria-modal="true" aria-label="重命名会话"
           @keydown.enter="onRenameEnter" @keydown.esc="closeRenameDialog">
        <div class="dlg-form">
          <header class="dlg-head">
            <h3 class="dlg-title">重命名会话</h3>
          </header>
          <div class="dlg-body">
            <input ref="renameInput" v-model="rename.title" class="dlg-input" aria-label="会话标题" placeholder="新会话">
            <p class="meta dlg-hint">留空 = 回到自动命名（下一轮按消息重新派生）。</p>
          </div>
          <footer class="dlg-foot">
            <div class="dlg-btns">
              <button type="button" class="btn sm" aria-label="取消重命名" @click="closeRenameDialog">取消</button>
              <button type="button" class="btn sm primary" aria-label="确认重命名"
                      :disabled="rename.saving" @click="commitRenameThread">保存</button>
            </div>
          </footer>
        </div>
      </div>
    </div>
  </Teleport>
  <!-- 交接：会话「⋯」→「交给其他智能体…」打开的弹窗。与上下文数据解耦——
       agent 不报上下文（minimax）时上下文 chip 不出现，这里是稳定入口。 -->
  <Teleport to="body">
    <div v-if="handoffFor" class="dlg-mask" @click.self="handoffFor = ''">
      <div class="dlg" role="dialog" aria-modal="true" aria-label="交给其他智能体"
           @keydown.esc="handoffFor = ''">
        <div class="dlg-form">
          <header class="dlg-head">
            <h3 class="dlg-title">交给其他智能体</h3>
          </header>
          <div class="dlg-body">
            <label class="meta" for="handoffDlgAgent">交给</label>
            <SelectBox id="handoffDlgAgent" v-model="handoffAgent" :options="agentOptions" aria-label="交接目标智能体" />
            <p class="meta dlg-hint">
              <template v-if="handoffSwitching">
                换 {{ handoffAgent }} 接着干：摘要照样带过去，但模型与审批档位不沿用（各家用自己的取值），新会话按工作区默认档。
              </template>
              <template v-else>
                原会话保留不动，新会话带着交接摘要接着干，摘要随下一轮发出。
              </template>
            </p>
          </div>
          <footer class="dlg-foot">
            <div class="dlg-btns">
              <button type="button" class="btn sm" aria-label="取消交接" @click="handoffFor = ''">取消</button>
              <button type="button" class="btn sm primary" aria-label="总结并新开"
                      :disabled="handoffBusy || !handoffAgent" @click="handoffSession(handoffFor)">
                {{ handoffBusy ? '正在交接…' : '总结并新开' }}
              </button>
            </div>
          </footer>
        </div>
      </div>
    </div>
  </Teleport>
  <!-- 新建会话：弹窗里选 agent、可预设标题（留空自动取首条消息）。主目录是
       工作区的第一个源文件夹；Esc/点遮罩取消，标题框回车直接建。 -->
  <Teleport to="body">
    <div v-if="sessionFor" class="dlg-mask" @click.self="sessionFor = ''">
      <div class="dlg" role="dialog" aria-modal="true" aria-label="新建会话"
           @keydown.enter="onSessionEnter" @keydown.esc="sessionFor = ''">
        <div class="dlg-form">
          <header class="dlg-head">
            <h3 class="dlg-title">新建会话 · {{ sessionWs ? sessionWs.name : '' }}</h3>
          </header>
          <div class="dlg-body">
            <label class="meta" for="sessionDlgAgent">智能体工具</label>
            <SelectBox id="sessionDlgAgent" v-model="sessionForm.agent" :options="agentOptions" aria-label="选择智能体" />
            <label class="meta ws-dlg-sec" for="sessionDlgTitle">标题（可选）</label>
            <input ref="sessionNameInput" id="sessionDlgTitle" v-model="sessionForm.title" class="dlg-input"
                   aria-label="会话标题" placeholder="留空自动取首条消息">
            <!-- 内置那条要说清差别：它没有会话级模型/审批档位，工作区档位也不下发。
                 不写这句，选了它才发现切不了模型，读起来就像功能坏了。 -->
            <p v-if="isBuiltinAgent(sessionForm.agent)" class="meta ws-dlg-hint">
              内置 Friday 用「设置 → 模型服务 / 权限」的全局配置：没有会话级的模型与审批档位，
              工作区档位不下发（改动仍会记录并可还原）。
            </p>
            <p v-if="sessionWs" class="meta ws-dlg-hint" :title="sessionWs.dirs[0]">
              主目录：{{ base(sessionWs.dirs[0]) }}（工作区的第一个源文件夹；要换去「编辑工作区」）
            </p>
          </div>
          <footer class="dlg-foot">
            <div class="dlg-btns">
              <button type="button" class="btn sm" aria-label="取消新建会话" @click="sessionFor = ''">取消</button>
              <button type="button" class="btn sm primary" aria-label="创建会话"
                      :disabled="!sessionForm.agent" @click="submitSession">创建会话</button>
            </div>
          </footer>
        </div>
      </div>
    </div>
  </Teleport>
  <!-- 删除确认：会话与工作区共用一张，标题和影响范围随目标变化。遮罩、Esc 与「取消」
       同义；破坏性动作不放 ✕，也不靠「再点一次」的带时限第二下。打开即接住焦点，
       回车确认（焦点在「取消」上时回车仍是取消）。 -->
  <Teleport to="body">
    <div v-if="pendingDelete" class="dlg-mask" @click.self="cancelDelete">
      <div ref="deleteDlg" class="dlg dlg-confirm" role="dialog" aria-modal="true" tabindex="-1"
           :aria-label="pendingDelete.kind === 'workspace' ? '删除工作区确认'
             : pendingDelete.kind === 'threads' ? '批量删除会话确认' : '删除会话确认'"
           @keydown.enter="onDeleteEnter" @keydown.esc="cancelDelete">
        <div class="dlg-form">
          <header class="dlg-head">
            <h3 class="dlg-title">{{ pendingDelete.kind === 'workspace' ? '删除工作区？'
              : pendingDelete.kind === 'threads' ? '删除所选会话？' : '删除会话？' }}</h3>
          </header>
          <div class="dlg-body">
            <p v-if="pendingDelete.kind === 'workspace'">
              「{{ pendingDelete.title }}」<template v-if="pendingDelete.count">及其 {{ pendingDelete.count }} 条会话记录</template>会从列表里删除；磁盘上的文件夹不动。
            </p>
            <p v-else-if="pendingDelete.kind === 'threads'">{{ pendingDelete.count }} 条会话记录会从列表里删除；磁盘上的文件不动。</p>
            <p v-else>「{{ pendingDelete.title }}」的会话记录会从列表里删除；磁盘上的文件不动。</p>
          </div>
          <footer class="dlg-foot">
            <div class="dlg-btns">
              <button type="button" class="btn sm" aria-label="取消删除" @click="cancelDelete">取消</button>
              <button type="button" class="btn sm danger" aria-label="确认删除" @click="confirmDelete">删除</button>
            </div>
          </footer>
        </div>
      </div>
    </div>
  </Teleport>
  <!-- 编辑工作区弹窗：改名 + 源文件夹的增删与主目录（列表里不铺路径，要改来这里改）。
       弹窗内是暂存编辑，点「保存」才按差异落后端；Esc/点遮罩 = 放弃这次编辑。 -->
  <Teleport to="body">
    <div v-if="wsDlg.open" class="dlg-mask" @click.self="closeWsDialog">
      <div class="dlg" role="dialog" aria-modal="true" :aria-label="'编辑工作区 ' + wsDlg.name" @keydown.esc="closeWsDialog">
        <div class="dlg-form">
          <header class="dlg-head">
            <h3 class="dlg-title">编辑工作区</h3>
            <button type="button" class="set-close" aria-label="关闭编辑工作区" @click="closeWsDialog">
              <svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2"
                   stroke-linecap="round" aria-hidden="true"><path d="M18 6 6 18M6 6l12 12"/></svg>
            </button>
          </header>
          <div class="dlg-body">
            <label class="meta" for="wsDlgName">名字（留空回落到主文件夹名）</label>
            <input id="wsDlgName" v-model="wsDlg.name" aria-label="工作区名字" placeholder="比如 proj-a">
            <div class="ws-dlg-sec">
              <label class="meta" for="wsDlgPolicy">默认审批档位</label>
              <SelectBox id="wsDlgPolicy" v-model="wsDlg.policy" :options="POLICY_OPTIONS"
                         aria-label="默认审批档位" />
              <p class="meta ws-dlg-hint">新会话或重连时尝试下发给 agent；agent 没有等价档时只朝更保守的方向退一档（比如 codex 的「每次都问」只能落到 workspace-write），并在会话头部标出实际落点。agent 不支持时会明说，不会假装已经生效。本会话里手动选过的审批模式优先。</p>
            </div>
            <div class="ws-dlg-sec">
              <span class="meta">源文件夹（第一个是会话的主目录，其余作为扩展根下发）</span>
              <ul class="ws-dirs">
                <li v-for="(d, i) in wsDlg.dirs" :key="d" class="ws-dir"
                    :class="{ primary: i === 0, missing: wsDlg.missing.includes(d) }">
                  <span class="ws-dir-txt" :title="d">{{ d }}</span>
                  <span v-if="i === 0" class="ws-tag">主</span>
                  <span v-else class="ws-link" role="button" :aria-label="'设为主目录 ' + d" title="设为会话默认的主目录"
                        @click="dlgSetPrimary(i)">设为主</span>
                  <span v-if="wsDlg.missing.includes(d)" class="ws-missing">已不存在</span>
                  <span class="ag-del" role="button" :aria-label="'从工作区移出 ' + d" title="移出工作区（不删磁盘文件夹）"
                        @click="dlgRemoveDir(i)">×</span>
                </li>
                <li v-if="!wsDlg.dirs.length" class="meta ws-dlg-empty">至少留一个源文件夹。</li>
              </ul>
              <button type="button" class="ag-ws-pick" title="选择文件夹加入工作区" @click="dlgAddDir">
                <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" aria-hidden="true"><path d="M3 7a2 2 0 0 1 2-2h4l2 2h8a2 2 0 0 1 2 2v8a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2z"/></svg>
                <span>添加源文件夹…</span>
              </button>
              <p class="meta ws-dlg-hint">移出只是解除分组，不删磁盘上的文件夹；已经建好的会话仍锚它自己当时的主目录。</p>
            </div>
          </div>
          <footer class="dlg-foot">
            <span class="meta ws-dlg-state">{{ wsDlg.dirs.length }} 个源文件夹</span>
            <button class="btn sm primary" aria-label="保存" :disabled="wsDlg.saving || !wsDlg.dirs.length" @click="saveWsDialog">
              {{ wsDlg.saving ? '保存中…' : '保存' }}
            </button>
            <button class="btn sm" aria-label="放弃这次编辑" @click="closeWsDialog">取消</button>
          </footer>
        </div>
      </div>
    </div>
  </Teleport>
  <DirPickerDialog ref="dirDialog" />
</template>
