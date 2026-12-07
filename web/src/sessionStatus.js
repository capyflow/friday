// sessionStatus.js 是「这条会话现在是什么状态」的唯一判定入口：桌面侧栏、手机
// 列表、会话头、底部/托盘角标都从这里取，不在各个组件里各写一套。
//
// 为什么单独抽一层：状态来自四五处（服务端 state、末轮结果 lastTurn、本端事件流
// 的 streaming、审批卡、已读记录），判定顺序一旦各写各的，两端就会给出不同答案。
// 这里只做纯函数，输入什么就输出什么，方便表驱动测试。
//
// 优先级（一个会话只呈现最靠前的一条）：
//   等你处理 > 不可用 > 执行中 > 失败 > 已停止 > 有新结果 > 待命
//
// 「失败 / 已停止」保留到用户打开会话为止：seenTurnAt 记着用户确认过的末轮时刻
// （lastTurn.at），只有晚于它的新末轮才重新亮红/黄。

// 末轮状态 → 展示词。end_turn 不算状态（跑完就是待命/未读），其余各自说清
// 「为什么停的」——用户点停止、进程被重启带走、达到上限，对用户意义完全不同。
const STOP_LABEL = {
  cancelled: '已停止',
  max_tokens: '达到上限',
  refusal: '模型拒绝',
  interrupted: '异常中断',
}

const TONE = {
  needsYou: 'wait',
  orphaned: 'bad',
  running: 'run',
  failed: 'bad',
  stopped: 'warn',
  queued: 'info',
  fresh: 'info',
  idle: 'idle',
}

// atMs 把时间戳转成毫秒；解析不了按 0 处理（当成很旧，不会误判成「新」）。
function atMs(v) {
  if (!v) return 0
  const n = Date.parse(v)
  return Number.isFinite(n) ? n : 0
}

// turnState 判断末轮是否还需要「亮出来」：失败/停止要保留到用户看过这一轮。
// seenTurnAt 是用户确认过的末轮时刻（不是当前时间——否则一眼没看就被吞掉）。
// 末轮时间解析不出来（旧数据/坏数据）一律当没确认过：宁可多亮一次，也不能
// 把一条失败悄悄咽掉。
export function turnState(lastTurn, seenTurnAt) {
  if (!lastTurn) return ''
  const status = lastTurn.status || ''
  if (status === 'end_turn' || status === '') return ''
  if (status !== 'error' && !STOP_LABEL[status]) return ''
  const at = atMs(lastTurn.at)
  if (seenTurnAt && at > 0 && atMs(seenTurnAt) >= at) return ''
  return status
}

function make(id, label, detail) {
  return { id, label, detail: detail || '', tone: TONE[id] || 'idle' }
}

/**
 * statusOf 计算会话的展示状态。
 * @param {object} p
 * @param {object} p.thread       服务端 Thread（state / lastTurn / degraded / agent）
 * @param {object} [p.live]       本端事件流状态 { streaming, queued }
 * @param {number} [p.approvals]  该会话待处理的审批卡数量
 * @param {boolean} [p.unread]    打开之后有没有新动静
 * @param {string} [p.seenTurnAt] 用户确认过的末轮时刻（lastTurn.at）
 * @returns {{id:string,label:string,detail:string,tone:string}}
 */
export function statusOf({ thread, live = null, approvals = 0, unread = false, seenTurnAt = '' } = {}) {
  const t = thread || {}
  const lt = t.lastTurn || null

  if (approvals > 0) {
    return make('needsYou', '待处理', approvals > 1 ? approvals + ' 张审批卡等你处理' : '有审批卡等你处理')
  }
  if (t.state === 'orphaned') {
    return make('orphaned', '不可用', '绑定的智能体已被删除，历史仍可查看')
  }
  if ((live && live.streaming) || t.state === 'running') {
    return make('running', '执行中', '')
  }
  if (live && live.queued) {
    return make('queued', '排队中', '等前一轮跑完自动发出')
  }
  if (lt && lt.status === 'error' && turnState(lt, seenTurnAt) === 'error') {
    return make('failed', '失败', lt.error || '这一轮没有跑完')
  }
  const st = turnState(lt, seenTurnAt)
  if (st && STOP_LABEL[st]) {
    return make('stopped', STOP_LABEL[st], st === 'interrupted' ? '进程退出或服务重启，继续发消息会重接上下文' : '')
  }
  if (unread) {
    return make('fresh', '新结果', '上次打开之后又有新动静')
  }
  return make('idle', '待命', '')
}

// 列表行只该出现一个状态：失败/停止这类终态优先于未读，但执行中与待处理又压过
// 终态。这里再兜一层——调用方把多个候选丢进来，取优先级最高的。
const RANK = { needsYou: 6, orphaned: 5, running: 4, failed: 3, stopped: 2, queued: 1, fresh: 1, idle: 0 }
export function pickStatus(list) {
  let best = null
  for (const s of list || []) {
    if (!s) continue
    if (!best || (RANK[s.id] || 0) > (RANK[best.id] || 0)) best = s
  }
  return best || make('idle', '待命', '')
}

// 汇总一组状态，给分组头/导航角标用：返回各类会话数（同一条会话只计一次）。
export function summarize(statuses) {
  const out = { running: 0, needsYou: 0, failed: 0, stopped: 0, fresh: 0 }
  for (const s of statuses || []) {
    if (!s) continue
    if (s.id === 'running') out.running++
    else if (s.id === 'needsYou') out.needsYou++
    else if (s.id === 'failed') out.failed++
    else if (s.id === 'stopped') out.stopped++
    else if (s.id === 'fresh') out.fresh++
  }
  return out
}
