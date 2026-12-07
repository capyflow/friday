// approvals.js 是移动端的审批队列：与桌面端同一组接口（GET /api/approvals、
// POST /api/approvals/:id），5 秒轮询一次——与 ApprovalCards.vue 同节奏。
//
// 为什么手机端要单独一份：桌面把卡片按「当前会话」铺开，其余收进右上角提示；
// 手机没有常驻侧栏，需要的是一个跨会话的清单 + 会话内内联两种形态。逻辑
// （判定、提交、从列表移除）相同，放这里共用。
import { reactive } from 'vue'
import { api } from './api.js'
import { store, toast } from './store.js'
import { activity } from './activity.js'

// 待处理项：字段见 internal/approval.Item（id/tool/summary/detail/kind/options/
// questions/allowText/multiSelect/source/threadId/threadTitle）。
export const approvals = reactive([])
export const deciding = reactive(new Set()) // 正在提交的 id（按钮防连点）

let timer = null
let polling = false
let disposed = true

export function startApprovals() {
  stopApprovals()
  disposed = false
  poll()
  timer = setInterval(poll, 5000)
}

export function stopApprovals() {
  disposed = true
  if (timer) { clearInterval(timer); timer = null }
  approvals.splice(0, approvals.length)
  deciding.clear()
}

async function poll() {
  if (disposed || polling || !store.loggedIn) return
  if (typeof document !== 'undefined' && document.visibilityState === 'hidden') return
  polling = true
  try {
    const r = await api('GET', '/api/approvals')
    if (disposed || !store.loggedIn) return
    const list = r.approvals || []
    approvals.splice(0, approvals.length, ...list)
    // 角标即时跟上：审批卡出现/处理掉不必等下一次列表刷新（15s）。
    // 统计口径与会话 summary 一致——同一会话多张卡只算一条会话。
    const perThread = new Set()
    for (const it of list) if (it.source === 'acp' && it.threadId) perThread.add(it.threadId)
    activity.needsYou = perThread.size
  } catch { /* 审批未启用/网络抖动：静默，下一轮再试 */ }
  finally { polling = false }
}

// 会话内该铺哪几张卡：主会话看 source=chat，工作区看 threadId 相同的那条。
export function approvalsFor(kind, threadId) {
  return approvals.filter(it => (kind === 'main'
    ? it.source !== 'acp'
    : it.source === 'acp' && it.threadId === threadId))
}

async function submit(it, body, okText) {
  if (!it || deciding.has(it.id)) return
  deciding.add(it.id)
  try {
    const r = await api('POST', '/api/approvals/' + encodeURIComponent(it.id), body)
    const i = approvals.findIndex(x => x.id === it.id)
    if (i >= 0) approvals.splice(i, 1)
    toast(r.message || okText)
  } catch (e) {
    toast(e.message, true)
  } finally {
    deciding.delete(it.id)
  }
}

export function decide(it, approve, remember = false) {
  return submit(it, { approve, remember }, approve ? '已批准' : '已拒绝')
}
export function choose(it, optionId) {
  return submit(it, { choose: optionId }, '已回答')
}
export function chooseMany(it, ids) {
  if (!ids || !ids.length) return
  return submit(it, { choices: ids }, '已回答')
}
export function answerText(it, text) {
  const t = (text || '').trim()
  if (!t) return
  return submit(it, { text: t }, '已回答')
}
