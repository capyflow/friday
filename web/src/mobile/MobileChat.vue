<script setup>
// 移动端对话视图：主会话（/api/chat）与智能体线程（/api/acp/threads/:id/chat）
// 共用这一个组件，靠 kind 区分——事件协议、块状态机（blocks.js）与时间线渲染
// （TimelineBlocks）都是桌面端原样复用，只换一层数字端版式。
//
// 事件驱动（2026-11-11 起）：不再自己那条 SSE 连接消费帧，而是订阅
// /api/events/stream 统一收事件——与桌面端走同一条渲染路径，所以移动端问完
// 桌面端那边也能实时看见，桌面端问完这里也一样。
import { computed, nextTick, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { api, authFailed } from '../api.js'
import { authHeaders, mediaURL } from '../auth.js'
import { toast } from '../store.js'
import { turnTotalText, turnOutcome } from '../blocks.js'
import { statusOf } from '../sessionStatus.js'
import SessionStatusBadge from '../components/SessionStatusBadge.vue'
import { feedRate } from '../speed.js'
import { createFootScrollKeep } from '../scrollkeep.js'
import { subscribe, clientId, deviceLabel } from '../events.js'
import { applyEvent, replayLiveTurn, GOAL_STATUS_LABEL } from '../turnevents.js'
import TimelineBlocks from '../components/TimelineBlocks.vue'
import { onKeyboard } from './keyboard.js'
import { approvalsFor } from '../approvals.js'
import MobileApprovalCard from './MobileApprovalCard.vue'

const props = defineProps({
  kind: { type: String, required: true }, // 'main'（生活模式）| 'thread'（智能体）
  thread: { type: Object, default: null }, // kind=thread 时的会话对象（至少有 id）
})

const emit = defineEmits(['preview'])

const messages = ref([])
const input = ref('')
const streaming = ref(false)
const typing = ref('')
const attachments = ref([]) // 已上传图片的 id（/api/upload 返回的文件名）
const paused = ref(null) // 主会话暂停现场 { question, partial }
const scroller = ref(null)
const footEl = ref(null)
// 底栏（输入框）变高时把滚动位置跟着挪：对话跟着输入框一起平移，不抖。
let stopKeep = null
const fileInput = ref(null)

let controller = null
let loadGen = 0
let unsub = null            // 事件订阅句柄
const sinceSeq = ref(0)     // 投影覆盖到的事件序号：订阅从它之后开始（见 load）
let myTurnId = ''           // 本端最近一次提交的 turnId：停止时按它精确操作
// 事件流确认的「正在跑的那一轮」。另一端（桌面）发起的轮本端没提交过，
// myTurnId 是空的；只有 turn.start 能告诉我们该停谁。与桌面 WorkspaceView
// 的 runningTurnId 同一含义——否则手机点停止要么报 turnId 缺失，要么拿着
// 已结束的旧 id 去停，后端只能回「没有可停的对话」。
let runningTurnId = ''
// 本端有没有排着队的问题：提交时另一端正在跑，后端把它排进**服务端队列**
// （主会话与智能体线程都是），回 202 + status=queued + 位次。
//
// 这里只记一个布尔（状态徽章用），不自己存队列、更不重发：服务端会按顺序把
// 排队的项跑掉。旧实现在本端存队列、收尾后再 POST 一次——主会话上服务端已经
// 排过队了，同一句提问会被跑两遍。
const queued = ref(false)
// 目标模式（ThreadGoal）：状态由 thread.goal.updated 事件驱动，控制走
// POST /api/acp/threads/:id/goal。桌面端同款语义（active 才自动续轮）。
const goal = ref(null)
const goalSheetOpen = ref(false)
const goalBusy = ref(false)
const goalDraftText = ref('')
const goalStatusLabel = () => GOAL_STATUS_LABEL[goal.value?.status] || goal.value?.status || ''
async function goalAction(action, extra = {}) {
  if (goalBusy.value || props.kind !== 'thread') return
  goalBusy.value = true
  try {
    const r = await api('POST', `/api/acp/threads/${props.thread.id}/goal`, { action, ...extra })
    goal.value = r.goal || null
    toast({ set: '目标已设定，开始推进', pause: '目标已暂停', resume: '目标已恢复', clear: '目标已清除' }[action] || '已更新')
    if (action === 'set') goalDraftText.value = ''
  } catch (e) {
    toast('目标操作失败：' + e.message, true)
  } finally {
    goalBusy.value = false
  }
}
const device = deviceLabel() // 设备标签：另一端看到消息时标「来自手机端」

const canSend = () => !streaming.value && (input.value.trim() || attachments.value.length)

// 这条对话里等你的卡（审批/提问）：桌面把它们铺在对话里，手机同样铺在输入框上方，
// 不另行跳页——用户正看着这段上下文，就地处理最不容易批错。
const cards = computed(() => approvalsFor(props.kind === 'main' ? 'main' : 'thread',
  props.kind === 'thread' ? props.thread?.id : ''))

// 当前会话的展示状态：与桌面共用 sessionStatus.js，列表与会话头不会各说各话。
// 会话打开的会话里终态一律亮出来（seenTurnAt 传空）：用户正看着这一轮，
// 「失败/已停止」正是他要的信息，不需要再"确认一次"才显示。
const localStatus = computed(() => statusOf({
  thread: props.kind === 'thread' ? (props.thread || {}) : {},
  live: { streaming: streaming.value, queued: queued.value },
  // 用轮询到的实时审批数，不用列表快照里的 pendingApprovals（那要等下一次刷新）
  approvals: cards.value.length,
}))

// 失败重试：重发最后一条提问（图片按 URL 还原成上传 id）。
function retryLast() {
  let q = null
  for (let i = messages.value.length - 1; i >= 0; i--) {
    if (messages.value[i].role === 'user') { q = messages.value[i]; break }
  }
  if (!q || !(q.text || '').trim()) { toast('没有可重发的提问', true); return }
  const atts = (q.images || []).map(u => String(u).split('/').pop()).filter(Boolean)
  messages.value.push({ role: 'user', text: q.text, images: (q.images || []), imgCount: atts.length })
  scrollBottom()
  stream({ message: q.text, attachments: atts }, null)
}

function scrollBottom() {
  nextTick(() => {
    const el = scroller.value
    if (el) el.scrollTop = el.scrollHeight
  })
}

function histBlocks(m) {
  // 历史里 bot 消息自带 blocks（think/tool/text）；空 blocks 退回整段文本一块。
  if (Array.isArray(m.blocks) && m.blocks.length) return m.blocks
  return (m.text || '') ? [{ kind: 'text', text: m.text, round: 0 }] : []
}

// localTail 取本机在途那一轮的消息段（从最后一条提问起，含占位与已流出的
// 回答）；不在跑或没有提问时返回空。投影要轮末才落这一轮，覆盖时靠它接回去。
function localTail() {
  if (!streaming.value) return []
  for (let i = messages.value.length - 1; i >= 0; i--) {
    if (messages.value[i].role === 'user') return messages.value.slice(i)
  }
  return []
}

async function load() {
  const gen = ++loadGen
  // 重拉/换会话时先把上一轮的 id 清掉：留着旧 turnId，点停止会被后端判定
  // 「这一轮已经结束了（或不存在）」。若服务端确有活轮，下面的 replayLiveTurn
  // 会用 turn.start 把 runningTurnId 补回来。
  runningTurnId = ''
  myTurnId = ''
  try {
    if (props.kind === 'main') {
      const r = await api('GET', '/api/chat/history?session=web')
      if (gen !== loadGen) return
      // 历史覆盖到的事件序号：订阅从它之后开始，历史之后、订阅之前发生的事件
      // 由服务端重放补齐。
      sinceSeq.value = r.seq || 0
      messages.value = (r.messages || []).map(m => ({
        role: m.role === 'user' ? 'user' : 'bot',
        text: m.text || '', blocks: histBlocks(m), turn: m.turn || null,
        streaming: false, paused: false, round: 0,
      }))
      // 有轮次正在跑时，服务端随历史带回轮内已广播的事件：按序回放补齐，
      // 再按返回的 seq 订阅（见 load 的 thread 分支说明）。
      replayLiveTurn(r.liveTurn && r.liveTurn.events, eventCtx(), messages.value)
    } else {
      const r = await api('GET', '/api/acp/threads/' + props.thread.id)
      if (gen !== loadGen) return
      // 投影覆盖到的事件序号：订阅从它之后开始，投影之后、订阅之前发生的事件由
      // 服务端重放补齐（另一端正在跑的那一轮的提问与已产出的回答才不会丢）。
      sinceSeq.value = r.seq || 0
      const th = r.thread || {}
      goal.value = th.goal || null
      const hist = th.messages || []
      // 本机在途那一轮在投影里还没有（要轮末才落）：覆盖前把它接回去，与桌面
      // applyThreadMessages 同一条纪律——否则刚发出的提问会被一次重拉冲掉。
      const tail = localTail()
      messages.value = hist.map(e => {
        if (e.role === 'note') return { role: 'note', text: e.text || '' }
        if (e.role === 'user') {
          return {
            role: 'user', text: e.text || '',
            images: (e.files || []).map(f => '/api/upload/' + f),
            imgCount: (e.files || []).length,
          }
        }
        return { role: 'bot', text: e.text || '', blocks: histBlocks({ text: e.text }), turn: e.in != null ? { in: e.in, out: e.out || 0, ms: e.ms, stopped: e.stopped } : null, streaming: false, paused: false, round: 0 }
      })
      const dup = hist.some(e => e.role === 'user' && (e.text || '') === (tail[0]?.text || ''))
      if (tail.length && !dup) messages.value.push(...tail)
      // 有轮次正在跑时，服务端随投影带回轮内已广播的事件（不受环形缓冲上限约束）：
      // 按序回放补齐轮内已发生的内容，再按返回的 seq 订阅——衔接处不缺不重。
      replayLiveTurn(r.liveTurn && r.liveTurn.events, eventCtx(), messages.value)
    }
  } catch (e) { /* 拉取失败按空会话处理，输入框还在 */ }
  scrollBottom()
}

// 键盘弹起会把可视区压矮：打字前就贴着底的话，弹起后继续贴底，别让最后一条回复被
// 键盘挡掉。focus 那一刻（键盘还没弹）先记下当时是否贴底，弹起后再按这个记号决定
// 要不要拽回底部——正在翻历史的人不拽。
let stickOnKb = true
let stopKb = null
function atBottom() {
  const el = scroller.value
  return !el || el.scrollHeight - el.scrollTop - el.clientHeight < 60
}
function noteStick() {
  stickOnKb = atBottom()
  mAtBottom.value = atBottom()
}
// 「回到最新」悬浮钮：往回翻历史时浮现（与桌面同款，Codex 风格圆钮）。
const mAtBottom = ref(true)
function jumpBottom() {
  mAtBottom.value = true
  const el = scroller.value
  if (el) el.scrollTo({ top: el.scrollHeight, behavior: 'smooth' })
}

onMounted(() => {
  reload()
  stopKeep = createFootScrollKeep(() => scroller.value, () => footEl.value)
  stopKb = onKeyboard(open => {
    if (!open || !stickOnKb) return
    scrollBottom()
    // 输入法是带动画弹起来的，高度会接着变几次：尾巴上再贴一次底。
    setTimeout(() => { if (stickOnKb) scrollBottom() }, 300)
  })
})
onBeforeUnmount(() => {
  // 订阅必须退：EventSource 不随组件销毁自己断，留下的连接会在内核与浏览器
  // 同源连接池里各占一位（桌面端 WorkspaceView 同理，见 unsubscribeThread）。
  // 漏掉的代价是隐性的——来回切几次标签，连接池被占满，历史请求再也发不出去，
  // 界面就表现成「会话内容没了」。
  if (unsub) { unsub.stop(); unsub = null }
  if (stopKeep) { stopKeep(); stopKeep = null }
  if (stopKb) { stopKb(); stopKb = null }
})
watch(() => props.kind === 'thread' && props.thread && props.thread.id, () => {
  reload()
})

/* ---------- 事件订阅（双端同步的核心） ---------- */
// 会话 key：主会话固定 web；智能体线程用 acp:<threadID>——与后端一致。
function sessionKey() {
  return props.kind === 'main' ? 'web' : 'acp:' + (props.thread && props.thread.id)
}

// onEvent 把事件交给共享翻译层：移动端与桌面端同一条渲染路径。
// ctx 由 eventCtx 提供，轮内累积回放（replayLiveTurn）与实时事件共用同一份，
// 渲染出的时间线必然一致。
function eventCtx() {
  return {
    messages: messages.value,
    mine: clientId,
    onGoal: g => { goal.value = g },
    makeBot: () => reactive({ role: 'bot', text: '', streaming: true, paused: false, blocks: [], turn: null, round: 0 }),
    makeUser: (text, images) => reactive({ role: 'user', text, images: images || [] }),
    // 另一端发起的轮次（重放或实时事件）：本端没提交过，靠 turn.start 把「正在回答」
    // 补上——否则输入框照常可发、也没有停止按钮。turnId 一并记下，停止时才知
    // 道该停哪一轮（改版后服务端按轮次精确停，不容许只给会话）。
    onStart: (bot, ev2) => {
      runningTurnId = (ev2 && ev2.turnId) || ''
      streaming.value = true
      queued.value = false
    },
    onDelta: (bot, delta) => {
      if (bot) bot.rate = feedRate(bot, delta)
      if (typing.value) typing.value = ''
      scrollBottom()
    },
    onThinking: () => scrollBottom(),
    onStep: () => scrollBottom(),
    onPaused: info => {
      streaming.value = false
      typing.value = ''
      runningTurnId = ''
      myTurnId = ''
      let q = ''
      for (let i = messages.value.length - 1; i >= 0; i--) {
        if (messages.value[i].role === 'user') { q = messages.value[i].text; break }
      }
      paused.value = { question: q, partial: info.partial || '' }
      scrollBottom()
    },
    onEnd: (bot, ev2) => {
      // 订阅从投影序号续起时，上一轮的收尾帧会被重放：它既不能给刚起的一轮
      // 归位，也不能把队列状态提前清掉（那一轮其实还在跑）。只认本端记着的
      // 当前轮。
      const ended = (ev2 && ev2.turnId) || ''
      const known = runningTurnId || myTurnId
      if (ended && known && ended !== known) return
      streaming.value = false
      typing.value = ''
      queued.value = false
      runningTurnId = ''
      myTurnId = ''
      scrollBottom()
    },
    onError: (text, bot) => {
      streaming.value = false
      typing.value = ''
      queued.value = false
      runningTurnId = ''
      myTurnId = ''
      if (bot) {
        bot.streaming = false
        if (!bot.text) bot.text = text
        else bot.text += String.fromCharCode(10, 10) + text
      } else {
        messages.value.push({ role: 'err', text })
      }
      scrollBottom()
    },
    onStatus: text => { typing.value = text || '' },
    // 被取消的就是正在跑的那一轮时（另一端点了停止、或本端停止成功后服务端
    // 回发 canceled），状态就地归位，别让停止按钮一直挂着。
    onCanceled: turnId => {
      if (!turnId || turnId === runningTurnId) {
        runningTurnId = ''
        myTurnId = ''
        streaming.value = false
        typing.value = ''
      }
      scrollBottom()
    },
    onRemoteUser: () => scrollBottom(),
  }
}

function onEvent(ev) {
  resyncFloor = 0 // 收到活事件：游标恢复正常，别再拿旧游标硬重订
  applyEvent(ev, eventCtx())
}

// onResync：缺口过大时全量重拉历史（宁可重拉，也不假装消息连续）。
// 拉完还要按新游标重订：光重拉不重订，缺口那一段仍然缺着。
function onResync(seq) {
  reload(seq)
}

// startEvents 订阅当前会话的事件流。切会话时先停旧的再订新的。
function startEvents(since) {
  if (unsub) { unsub.stop(); unsub = null }
  const key = sessionKey()
  if (!key || key === 'acp:') return
  unsub = subscribe(key, since != null ? since : sinceSeq.value, { onEvent, onResync, onState: () => {} })
}

// resyncFloor 记连续 resync 时用过的游标：缓冲过期、服务端补不了的那几段只能
// 跳过——否则重拉、重订会一直循环。
let resyncFloor = 0

// reload 先拉投影再订阅：订阅之前的空窗由服务端按投影序号重放补齐，
// 反过来先订阅（since=0 只要新事件）就会把那一段整段跳过。
// resyncSeq 非空是 resync 触发的重订。
async function reload(resyncSeq) {
  await load()
  // 服务端在 resync 帧里带了当前序号时优先用它：投影序号落在环形缓冲之外时
  // 按它续订必然再次 resync（白跑一轮，缺口还在扩大）。没有 seq 的 resync
  // （缺口检测）用投影序号，但不得低于已用过的游标——绝不能退到 0：退到 0
  // 订阅会跳过缓冲里的全部补发，缺口那一段就永远丢了。
  const from = resyncSeq > 0 ? resyncSeq : Math.max(sinceSeq.value, resyncFloor)
  resyncFloor = from
  startEvents(from)
}

/* ---------- 图片附件：与桌面端同一条上传链路（png/jpeg/webp，单张 ≤5MB） ---------- */
function pickImage() { fileInput.value && fileInput.value.click() }
function onPicked(ev) {
  const files = Array.from(ev.target.files || [])
  ev.target.value = ''
  files.forEach(f => uploadImage(f))
}
async function uploadImage(file) {
  const fd = new FormData()
  fd.append('file', file)
  try {
    const r = await api('POST', '/api/upload', fd)
    attachments.value.push(r.id)
  } catch (e) {
    toast('图片上传失败：' + e.message, true)
  }
}
const attachURL = id => '/api/upload/' + id

/* ---------- 发送 / 停止 / 继续（SSE 帧协议与桌面端完全一致） ---------- */
function chatURL() {
  return props.kind === 'main' ? '/api/chat' : `/api/acp/threads/${props.thread.id}/chat`
}

async function send() {
  const text = input.value.trim()
  if (!canSend()) return
  if (paused.value) return resume()
  capSheet.value = ''
  const atts = [...attachments.value]
  messages.value.push({
    role: 'user', text,
    images: atts.map(attachURL),
    imgCount: atts.length,
  })
  input.value = ''
  attachments.value = []
  scrollBottom()
  await stream({ message: text, attachments: atts }, null)
}

async function resume() {  if (!paused.value) return
  paused.value = null
  // 续跑接在被暂停的那条回答上，不另起新块——partial 已经在屏上了。
  const bot = messages.value.find(m => m.paused)
  if (bot) { bot.paused = false; bot.streaming = true }
  await stream({ session: 'web' }, bot, '/api/chat/resume')
}

async function stop() {
  // 优先用事件流确认的「正在跑的那一轮」：另一端点发起的轮本端没提交过，
  // 只有它能给出 turnId；本端刚提交、turn.start 还没到时退回本端提交的 id。
  // 智能体线程也走同一条规则——以前这里传空 body，后端直接回 turnId 必填。
  const turnId = runningTurnId || myTurnId
  if (!turnId) {
    toast('这个会话现在没有正在跑的轮次', true)
    return
  }
  try {
    if (props.kind === 'main') await api('POST', '/api/chat/stop', { session: 'web', turnId })
    else await api('POST', `/api/acp/threads/${props.thread.id}/stop`, { turnId })
  } catch (e) { toast('停止失败：' + e.message, true) }
}

// stream 提交一轮对话。
//
// 改造前这里自己建 SSE 连接、直接消费帧，发起端独占——桌面端因此看不到
// 手机端问的东西。改造后 POST 只负责提交（立刻返回 turnId），回复内容统一
// 从 /api/events/stream 的事件流里来（与桌面端同一条路径）。
async function stream(body, reuseBot, urlOverride) {
  controller = new AbortController()
  streaming.value = true
  typing.value = ''
  // 继续对话时复用上一轮那条被暂停的 bot 气泡；新的一轮由事件流创建。
  let bot = reuseBot || null
  if (bot) { bot.paused = false; bot.streaming = true }
  try {
    const res = await fetch(urlOverride || chatURL(), {
      method: 'POST',
      headers: authHeaders({ 'Content-Type': 'application/json' }),
      body: JSON.stringify({ ...body, clientId, device }),
      signal: controller.signal,
    })
    if (res.status === 403) { authFailed(); return }
    let data = null
    try { data = await res.json() } catch { /* 非 JSON 响应 */ }
    if (!res.ok) {
      let msg = 'HTTP ' + res.status
      if (data && data.body && data.body.error) msg = data.body.error
      throw new Error(msg)
    }
    const r = (data && data.body) || {}
    myTurnId = r.turnId || ''
    if (r.status === 'queued') {
      // 会话正忙着：这一轮排进了**服务端队列**（主会话与智能体线程都是）。
      // 不用重发——服务端按顺序自己把它跑掉；本端把气泡标成「排队中 · 第 N 位」。
      streaming.value = false
      typing.value = ''
      queued.value = true
      const last = messages.value[messages.value.length - 1]
      if (last && last.role === 'user' && last.text === body.message) {
        last.turnId = r.turnId || ''
        last.queued = true
        last.position = r.position || 1
      }
      toast('小五正在回答（来自另一端），这条已排到队列第 ' + (r.position || 1) + ' 位')
    }
  } catch (e) {
    if (controller.signal.aborted) return
    streaming.value = false
    typing.value = ''
    messages.value.push({ role: 'err', text: e.message })
    scrollBottom()
  } finally {
    if (!controller.signal.aborted) {
      // 事件流负责把这一轮收尾；这里只保证输入框不被锁死。
      if (streaming.value && !myTurnId) streaming.value = false
    }
  }
}


/* ---------- 会话配置：模型 / 思考强度 / 审批档位 ---------- */
// 与桌面端同一份能力清单（GET /api/acp/threads/:id/options）：agent 报什么显示什么，
// 不支持的能力整条缺席。手机端没有 hover/右键，chips 排在输入框上方，点开底部弹层选。
// 回答途中不给切：服务端按会话串行，options 请求会一直卡到轮末。
const caps = ref(null)
const capsLoading = ref(false)
const capBusy = ref(false)
const capSheet = ref('') // 展开的能力 id（'' = 收起）
const CAP_LABEL = { model: '模型', thought_level: '思考强度', approval_mode: '审批模式' }
const capLabel = cap => CAP_LABEL[cap.kind] || cap.name
const capCurrentName = cap =>
  ((cap.values || []).find(v => v.value === cap.currentValue) || {}).name || cap.currentValue
// 当前取值的积分消耗系数（CodeBuddy 的模型清单会带，形如 ×0.69）；没报就是空。
const capCurrentCredits = cap =>
  ((cap.values || []).find(v => v.value === cap.currentValue) || {}).credits || ''
const openCap = computed(() => (caps.value || []).find(c => c.id === capSheet.value) || null)

async function loadCaps() {
  if (props.kind !== 'thread' || !props.thread?.id || capsLoading.value) return
  capsLoading.value = true
  try {
    const r = await api('GET', `/api/acp/threads/${props.thread.id}/options`)
    caps.value = r.capabilities || []
  } catch (e) {
    // 拉不到就整行不显示，不拿这条错误打断对话
  } finally { capsLoading.value = false }
}
function openCapSheet(cap) {
  if (streaming.value || capBusy.value) return
  capSheet.value = capSheet.value === cap.id ? '' : cap.id
}
async function setCap(cap, value) {
  if (capBusy.value || streaming.value) return
  if (value === cap.currentValue) { capSheet.value = ''; return }
  capBusy.value = true
  try {
    const r = await api('POST', `/api/acp/threads/${props.thread.id}/options`, { id: cap.id, value })
    caps.value = r.capabilities || []
    const fresh = (caps.value || []).find(c => c.id === cap.id)
    toast(capLabel(cap) + '已切换为 ' + (fresh ? capCurrentName(fresh) : value))
    capSheet.value = ''
  } catch (e) {
    toast('切换失败：' + e.message, true)
  } finally { capBusy.value = false }
}

// 选中/切换会话即拉清单；轮末再拉一次，agent 自己改过的默认值也能跟上。
watch(() => (props.kind === 'thread' && props.thread ? props.thread.id : ''), id => {
  caps.value = null
  capSheet.value = ''
  if (id) loadCaps()
}, { immediate: true })

// 线程会话的 agent 名，给输入框占位符一点上下文。
const agentName = () => (props.kind === 'thread' && props.thread ? props.thread.agent : '')

defineExpose({ load })
</script>

<template>
  <div class="m-chat">
    <!-- 状态带：执行中/失败/等你处理，只在有状态时占位 -->
    <div v-if="localStatus && localStatus.id !== 'idle'" class="m-statusbar"
         :class="'st-' + localStatus.tone" role="status">
      <SessionStatusBadge :status="localStatus" variant="mobile" />
      <span v-if="localStatus.detail" class="m-status-detail">{{ localStatus.detail }}</span>
      <button v-if="localStatus.id === 'failed'" class="m-btn small" type="button" @click="retryLast">重试</button>
    </div>
    <!-- 目标模式条：objective 挂会话，内核每轮末自动续排；点文字开详情弹层 -->
    <div v-if="goal" class="m-goal-bar" role="status">
      <span class="m-goal-txt" @click="goalSheetOpen = true">
        ⟳ 目标 · {{ goalStatusLabel() }} · 第 {{ goal.rounds }}/{{ goal.maxRounds || 8 }} 轮
      </span>
      <button v-if="goal.status === 'active'" class="m-btn small" type="button"
              :disabled="goalBusy" @click="goalAction('pause')">暂停</button>
      <button v-if="goal.status === 'paused' || goal.status === 'blocked'" class="m-btn small" type="button"
              :disabled="goalBusy" @click="goalAction('resume')">恢复</button>
    </div>
    <div ref="scroller" class="m-chat-list" @scroll="noteStick" @click="e => { const c = e.target.closest?.('.file-chip'); if (c?.dataset.path) emit('preview', c.dataset.path) }">
      <template v-for="(m, i) in messages" :key="i">
        <div v-if="m.role === 'note'" class="ag-note">{{ m.text }}</div>
        <div v-else class="mrow" :class="m.role">
          <div v-if="m.role === 'bot'" class="turn">
            <TimelineBlocks :blocks="m.blocks" :streaming="m.streaming" :paused="m.paused" :round="m.round"
                            :rate="m.rate || 0" @preview="path => emit('preview', path)" />
            <div v-if="m.turn || (!m.streaming && m.blocks.some(b => b.kind === 'text' && b.text))" class="turn-foot">
              <div class="turn-meta">
                <span v-if="turnOutcome(m)" class="turn-outcome" :class="'st-' + turnOutcome(m).tone">{{ turnOutcome(m).label }}</span>
                <span v-else-if="!m.streaming && i === messages.length - 1" class="turn-outcome st-ok">完成</span>
                <span v-if="m.turn" class="turn-total">{{ turnTotalText(m.turn) }}</span>
              </div>
            </div>
            <button v-if="m.paused" class="m-btn small" type="button" @click="resume">继续回答</button>
          </div>
          <div v-else class="msg-col">
            <div v-if="m.remote" class="m-remote-tag">{{ m.device || '另一端' }}</div>
            <div v-if="m.images && m.images.length" class="msg-imgs">
              <a v-for="(src, j) in m.images" :key="j" class="msg-img" :href="mediaURL(src)" target="_blank" rel="noopener">
                <img :src="mediaURL(src)" alt="" loading="lazy">
              </a>
            </div>
            <div v-if="m.text || (m.imgCount && !(m.images && m.images.length))" class="bubble">
              {{ m.text }}
              <span v-if="m.imgCount && !(m.images && m.images.length)" class="meta"> 📷 ×{{ m.imgCount }}</span>
            </div>
            <div v-if="m.queued" class="m-queued-chip">排队中</div>
            <div v-if="m.canceled" class="m-queued-chip">已取消</div>
          </div>
        </div>
      </template>
      <div v-if="streaming" class="mrow bot">
        <div class="bubble">
          <span v-if="typing" class="ag-typing-label">{{ typing }}</span>
          <span class="typing"><i></i><i></i><i></i></span>
        </div>
      </div>
      <div class="m-chat-pad"></div>
    </div>

    <div class="m-composer" ref="footEl">
      <button v-show="!mAtBottom" class="jump-bottom" type="button"
              aria-label="滚动到最新" title="滚动到最新" @click="jumpBottom">
        <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor"
             stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M12 5v14"/><path d="m19 12-7 7-7-7"/></svg>
      </button>
      <!-- 等你的卡：就地处理，别让"小五在等审批"只写在别处 -->
      <div v-if="cards.length" class="m-approvals">
        <MobileApprovalCard v-for="it in cards" :key="it.id" :item="it" />
      </div>
      <div v-if="paused" class="m-composer-hint">上一条回答已暂停，部分内容已保留</div>
      <!-- 目标模式入口：没有目标时也能进来设定；有目标时显示状态词。 -->
      <div v-if="kind === 'thread'" class="m-cap-row">
        <button type="button" class="m-goal-entry" aria-label="目标模式"
                :class="{ open: goalSheetOpen }" @click="goalSheetOpen = true">
          <span class="m-cap-k">⟳ 目标</span>
          <span v-if="goal" class="m-cap-v">{{ goalStatusLabel() }}</span>
        </button>
      </div>
      <!-- 会话配置：模型 / 思考强度 / 审批档位。主会话没有会话级配置，整行不出现。 -->
      <div v-if="kind === 'thread' && (capsLoading || (caps && caps.length))" class="m-cap-row">
        <span v-if="capsLoading && !caps" class="m-cap-chip is-loading">配置加载中…</span>
        <button v-for="cap in (caps || [])" :key="cap.id" type="button" class="m-cap-chip"
                :class="{ open: capSheet === cap.id }" :disabled="streaming || capBusy"
                :aria-label="capLabel(cap) + '：' + capCurrentName(cap) + (capCurrentCredits(cap) ? '（' + capCurrentCredits(cap) + '）' : '')"
                @click="openCapSheet(cap)">
          <span class="m-cap-k">{{ capLabel(cap) }}</span>
          <span class="m-cap-v">{{ capCurrentName(cap) }}</span>
          <span v-if="capCurrentCredits(cap)" class="m-cap-cr">{{ capCurrentCredits(cap) }}</span>
        </button>
      </div>
      <div v-if="attachments.length" class="m-attach-row">
        <span v-for="(id, j) in attachments" :key="id" class="m-attach">
          <img :src="mediaURL(attachURL(id))" alt="">
          <button type="button" class="m-attach-x" :aria-label="'移除第 ' + (j + 1) + ' 张附件'" @click="attachments.splice(j, 1)">×</button>
        </span>
      </div>
      <div class="m-composer-row">
        <button v-if="!streaming" class="m-ico-btn" type="button" aria-label="添加图片" @click="pickImage">
          <svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><rect x="3" y="3" width="18" height="18" rx="3"/><circle cx="8.5" cy="8.5" r="1.5"/><path d="m21 15-5-5L5 21"/></svg>
        </button>
        <textarea v-model="input" class="m-input grow" rows="1" enterkeyhint="send"
                  :placeholder="streaming ? '正在回答…' : (agentName() ? '给 ' + agentName() + ' 派活…' : '说点什么…')"
                  :disabled="streaming"
                  @focus="noteStick"
                  @keydown.enter.exact.prevent="send"
                  @input="e => { e.target.style.height = 'auto'; e.target.style.height = Math.min(e.target.scrollHeight, 120) + 'px' }"></textarea>
        <button v-if="streaming" class="m-btn stop" type="button" aria-label="停止" @click="stop">
          <svg width="16" height="16" viewBox="0 0 24 24" fill="currentColor"><rect x="6" y="6" width="12" height="12" rx="2"/></svg>
        </button>
        <button v-else class="m-btn primary" type="button" aria-label="发送" :disabled="!canSend()" @click="send">
          <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round"><path d="M12 19V5M5 12l7-7 7 7"/></svg>
        </button>
      </div>
      <input ref="fileInput" type="file" accept="image/png,image/jpeg,image/webp" multiple hidden @change="onPicked">
    </div>

    <!-- 会话配置底部弹层：点 chip 展开，选完即关（ZCode / MiniMax 手机端同款） -->
    <div v-if="openCap" class="m-sheet-mask" @click.self="capSheet = ''">
      <div class="m-sheet m-cap-sheet" role="dialog" :aria-label="capLabel(openCap)">
        <div class="m-sheet-title">{{ capLabel(openCap) }}<span class="m-sheet-note">{{ agentName() }}</span></div>
        <div class="m-opt-list">
          <button v-for="v in openCap.values" :key="v.value" type="button" class="m-opt"
                  :class="{ on: v.value === openCap.currentValue }" :disabled="streaming || capBusy"
                  @click="setCap(openCap, v.value)">
            <span class="m-opt-name">{{ v.name }}</span>
            <span v-if="v.credits" class="m-opt-credit">{{ v.credits }}</span>
            <span v-else-if="v.value !== v.name" class="m-opt-val">{{ v.value }}</span>
            <svg v-if="v.value === openCap.currentValue" class="m-opt-check" width="16" height="16"
                 viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.4"
                 stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="m20 6-11 11-5-5"/></svg>
          </button>
        </div>
        <div class="m-sheet-acts">
          <button class="m-btn block" type="button" @click="capSheet = ''">关闭</button>
        </div>
      </div>
    </div>

    <!-- 目标详情弹层：objective、推进进度、预算与控制（暂停/恢复/清除/设定） -->
    <div v-if="goalSheetOpen" class="m-sheet-mask" @click.self="goalSheetOpen = false">
      <div class="m-sheet" role="dialog" aria-label="目标">
        <div class="m-sheet-title">目标<span class="m-sheet-note" v-if="goal">{{ goalStatusLabel() }} · 第 {{ goal.rounds }}/{{ goal.maxRounds || 8 }} 轮<template v-if="goal.tokenBudget"> · {{ goal.tokensUsed }}/{{ goal.tokenBudget }} tokens</template></span></div>
        <p v-if="goal" class="m-goal-obj">{{ goal.objective }}</p>
        <div v-if="goal && goal.status !== 'complete' && goal.status !== 'limited'" class="m-sheet-acts">
          <button v-if="goal.status === 'active'" class="m-btn" type="button" :disabled="goalBusy" @click="goalAction('pause')">暂停</button>
          <button v-if="goal.status === 'paused' || goal.status === 'blocked'" class="m-btn" type="button" :disabled="goalBusy" @click="goalAction('resume')">恢复</button>
          <button class="m-btn" type="button" :disabled="goalBusy" @click="goalAction('clear')">清除</button>
        </div>
        <div class="m-goal-set">
          <textarea v-model="goalDraftText" class="m-goal-input" rows="3"
                    aria-label="目标内容" placeholder="要 agent 自主推进的目标"></textarea>
          <div class="m-sheet-acts">
            <button class="m-btn primary" type="button" :disabled="goalBusy || !goalDraftText.trim()"
                    @click="goalAction('set', { objective: goalDraftText.trim(), tokenBudget: 120000, maxRounds: 8 })">
              {{ goal ? '重新开始' : '开始推进' }}
            </button>
          </div>
        </div>
        <div class="m-sheet-acts">
          <button class="m-btn block" type="button" @click="goalSheetOpen = false">关闭</button>
        </div>
      </div>
    </div>
  </div>
</template>
