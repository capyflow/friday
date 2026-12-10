// turnevents.js 把会话事件帧翻译成「时间线动作」：桌面端聊天页与移动端聊天页
// 共用这一份，两端渲染出的时间线因此必然一致（契约见 docs/EVENTS-API.md）。
//
// 为什么不再由各自那条 SSE 连接直接渲染：改造后提交与订阅分离，两端都从
// /api/events/stream 收事件。若渲染逻辑各写一份，很快就会漂移——同一轮问答
// 在两端显示成不同的样子，比不同步更难排查。
//
// 事件帧是顶层平铺的（与旧 SSE 帧键名一致）：{ seq, type, turnId, clientId,
// device, session, at, ...载荷 }。
import { closeRunningTools, finishRound, pushText, pushThinking, pushToolStep } from './blocks.js'

// botFor 找到某轮对应的 bot 气泡；找不到就按 makeBot 新建一条并归属该 turnId。
// 按 turnId 归属是双端一致的关键：同一轮的增量无论来自哪个连接，都落到同一条气泡上。
function botFor(ctx, turnId) {
  if (turnId) {
    const hit = ctx.messages.find(m => m.role === 'bot' && m.turnId === turnId)
    if (hit) return hit
  }
  const bot = ctx.makeBot()
  bot.turnId = turnId || ''
  ctx.messages.push(bot)
  return bot
}

// botFind 只找不造。收尾类事件（paused / turn.end / turn.error）用它：客户端按
// 「投影覆盖到的序号」续订时，上一轮的收尾事件会被重放一次，而那一轮的内容已经在
// 投影里（本地气泡不带 turnId），凭空造一条只会多出一个空回答——所以找不到气泡时
// 不造，但回调照常走（状态归位、队列放行都靠它）。
function botFind(ctx, turnId) {
  if (!turnId) return null
  return ctx.messages.find(m => m.role === 'bot' && m.turnId === turnId) || null
}

// lastUser 取最后一条用户气泡（没有就 null）。
function lastUser(ctx) {
  for (let i = ctx.messages.length - 1; i >= 0; i--) {
    if (ctx.messages[i].role === 'user') return ctx.messages[i]
  }
  return null
}

// userFor 找到某条用户消息气泡：优先按 turnId 归属（继续对话的「问题」不带
// turnId 时退化为按文本匹配）。
function userFor(ctx, turnId, text) {
  if (turnId) {
    const hit = ctx.messages.find(m => m.role === 'user' && m.turnId === turnId)
    if (hit) return hit
  }
  if (text) {
    const hit = ctx.messages.find(m => m.role === 'user' && m.text === text)
    if (hit) return hit
  }
  return null
}

// applyEvent 处理一条事件帧。ctx 由各页面提供：
//   messages        消息数组（reactive）
//   makeBot()       新建一个 bot 气泡
//   mine            本端 clientId
//   onPlan(plan)    计划卡回调（ChatView 要 watchPlan，弹窗不需要）
//   onPaused(info)  暂停现场回调
//   onEnd(info)     本轮结束回调
//   onError(text)   错误回调
//   onStatus(text)  状态行回调
//   onRemoteUser(m) 收到「另一端发来的用户消息」回调（加「来自手机端」标识）
// 目标状态展示词（桌面与手机共用一份口径）。
export const GOAL_STATUS_LABEL = {
  active: '运行中',
  paused: '已暂停',
  blocked: '受阻',
  complete: '已达成',
  limited: '预算用尽',
}

export function applyEvent(ev, ctx) {
  if (!ev || !ev.type) return
  const type = ev.type

  if (type === 'thread.goal.updated') {
    // 目标模式状态快照：goal 为 null 表示已清除。不进时间线，由各端的
    // onGoal 回调更新 goal 卡片（queuePanel 特判区同款模式）。
    if (ctx.onGoal) ctx.onGoal(ev.goal || null)
    return
  }

  if (type === 'user.message') {
    // 同一条已经有气泡了（自己发的乐观气泡）：转正，不新建。
    const byTurn = ev.turnId
      ? ctx.messages.find(m => m.role === 'user' && m.turnId === ev.turnId)
      : null
    if (byTurn) {
      byTurn.queued = false
      byTurn.position = 0
      if (!byTurn.remote && ev.clientId && ev.clientId !== ctx.mine) {
        byTurn.remote = true
        byTurn.device = ev.device || byTurn.device || ''
        if (ctx.onRemoteUser) ctx.onRemoteUser(byTurn)
      }
      return
    }
    // 自己发的消息已经有乐观气泡了，广播来的同一条不再显示一遍。
    // 队列面板模式例外：排队时本端没有留气泡（见 turn.queued），这一条开跑时的
    // user.message 是它第一次进对话，必须补上——否则排队的提问永远不出现。
    if (!ctx.queuePanel && ev.clientId && ev.clientId === ctx.mine) return
    // 投影里已经带着这一轮的提问（服务端把在途提问补进了视图）时不再添一条，
    // 只把来源标上。只认「没有 turnId 的最后一条用户气泡」——投影来的气泡不带
    // turnId，事件来的带；这样同一句话连着问两次也不会被前一条吞掉。
    const tail = lastUser(ctx)
    if (tail && !tail.turnId && tail.text === (ev.text || '')) {
      tail.remote = !(ev.clientId && ev.clientId === ctx.mine)
      tail.device = ev.device || tail.device || ''
      // 排队中的那条真的开跑了：撤掉「排队中」标记（否则气泡会一直挂着）。
      tail.queued = false
      tail.position = 0
      if (ctx.onRemoteUser) ctx.onRemoteUser(tail)
      return
    }
    // images 三种形态：ACP 侧给数量 + imageIds（拼 /api/upload/<id> 回显原图），
    // 老 ACP 只有数量，主会话给附件 id 数组（ChatView 自己映射）。imageIds 只在
    // ACP 侧出现——排队过的提问开跑时补进对话，就靠它显示原图而不是「📷 ×1」。
    const ids = Array.isArray(ev.imageIds) ? ev.imageIds : []
    const imgs = ids.length ? ids.map(id => '/api/upload/' + id)
      : (Array.isArray(ev.images) ? ev.images : [])
    const u = ctx.makeUser(ev.text || '', imgs, ev.images || 0)
    if (ev.turnId) u.turnId = ev.turnId
    // 队列面板模式下本端排队的提问也走这条（开跑时才进对话），来源要按 clientId
    // 判断，不能一律标成「来自另一端」。
    u.remote = !(ev.clientId && ev.clientId === ctx.mine)
    u.device = ev.device || ''
    ctx.messages.push(u)
    if (ctx.onRemoteUser) ctx.onRemoteUser(u)
    return
  }

  if (type === 'turn.queued') {
    // 队列面板模式：排队的提问不进对话，只在底部的队列面板里显示（面板自己
    // 按 turn.queued / 队列快照维护）。等它真开跑时，user.message 会把它补进
    // 对话——那才是「发出去」的时刻。
    if (ctx.queuePanel) return
    // 有 turnId 才按轮次归属；ACP 侧排队时后端还不知道真正的 turnId（要等
    // 前端重发），只按文本找——找不到就在另一端留个「排队中」的痕。
    const u = ev.turnId ? userFor(ctx, ev.turnId, ev.text) : null
    if (u) {
      u.queued = true
      u.position = ev.position || 0
      // 别人排的队，本端标一句「手机端排队中」，免得以为没人理。
      if (!u.remote) u.device = ev.device || ''
    } else if (ev.clientId && ev.clientId !== ctx.mine) {
      // 另一端排队的问题在本端也留个痕（它还没进历史接口，刷新前只有事件知道）。
      const ids2 = Array.isArray(ev.imageIds) ? ev.imageIds : []
      const u2 = ctx.makeUser(ev.text || '', ids2.length ? ids2.map(id => '/api/upload/' + id) : [])
      u2.turnId = ev.turnId || ''
      u2.remote = true
      u2.queued = true
      u2.position = ev.position || 0
      u2.device = ev.device || ''
      ctx.messages.push(u2)
      if (ctx.onRemoteUser) ctx.onRemoteUser(u2)
    }
    return
  }

  if (type === 'turn.start') {
    const bot = botFor(ctx, ev.turnId)
    bot.streaming = true
    if (ctx.onStart) ctx.onStart(bot, ev)
    return
  }

  if (type === 'delta') {
    const bot = botFor(ctx, ev.turnId)
    pushText(bot, ev.delta || '')
    if (ctx.onDelta) ctx.onDelta(bot, ev.delta || '')
    return
  }

  if (type === 'thinking') {
    const bot = botFor(ctx, ev.turnId)
    pushThinking(bot, ev.thinking || '')
    if (ctx.onThinking) ctx.onThinking(bot)
    return
  }

  if (type === 'step') {
    const bot = botFor(ctx, ev.turnId)
    const s = ev.step || {}
    if (s.kind === 'round') finishRound(bot, s.detail)
    else pushToolStep(bot, s)
    if (ctx.onStep) ctx.onStep(bot, s)
    return
  }

  if (type === 'plan') {
    const bot = botFor(ctx, ev.turnId)
    bot.plan = ev.plan
    if (ctx.onPlan) ctx.onPlan(ev.plan)
    return
  }

  if (type === 'paused') {
    const bot = botFind(ctx, ev.turnId)
    if (bot) {
      bot.paused = true
      bot.streaming = false
      bot.partial = ev.partial || bot.text
      closeRunningTools(bot)
    }
    // 没有气泡也照常回调：这一轮的内容可能已经在投影里，但「停在哪儿」仍要通知上层。
    if (ctx.onPaused) ctx.onPaused({ partial: ev.partial || (bot ? bot.text : ''), bot })
    return
  }

  if (type === 'turn.end') {
    const bot = botFind(ctx, ev.turnId)
    if (bot) {
      bot.streaming = false
      bot.paused = false
      if (ev.turn) bot.turn = ev.turn
      closeRunningTools(bot)
    }
    // 回调照常走：队列放行、「生成中」归位都靠它，不能因为没有气泡就不通知。
    if (ctx.onEnd) ctx.onEnd(bot, ev)
    return
  }

  if (type === 'turn.error') {
    // 与 turn.end 不同：找不到气泡就直接放弃，不回调。失败的那一轮若已落进投影，
    // 投影里本来就带着「本轮失败」的说明，再让页面补一条错误气泡只会重复；
    // 而真丢了事件的场景由 events.js 的缺口检测触发 resync 全量重拉来兜。
    const bot = botFind(ctx, ev.turnId)
    if (!bot) return
    bot.streaming = false
    // 失败要在气泡上留一个「终态」：收尾事件只带 error 文本，没有 turn 汇总，
    // 页脚靠这个标记画 ⚠（刷新后由投影里的 stopped=error 复原）。
    bot.failed = true
    closeRunningTools(bot)
    if (ctx.onError) ctx.onError(ev.error || '这一轮回复失败了', bot)
    return
  }

  if (type === 'turn.canceled') {
    const u = userFor(ctx, ev.turnId, '')
    if (u) {
      u.queued = false
      u.canceled = true
    }
    if (ctx.onCanceled) ctx.onCanceled(ev.turnId)
    return
  }

  if (type === 'status') {
    if (ctx.onStatus) ctx.onStatus(ev.status || '')
    return
  }
}

// replayLiveTurn 回放服务端随历史/投影带来的「正在跑的那一轮」已广播的事件
// （契约 §2.1 liveTurn）：正文、思考、工具步骤整段补齐，中途打开或重连的端
// 不再受事件环形缓冲上限的约束。与实时事件走同一条 applyEvent 渲染路径，
// 两端渲染必然一致。
//
// 回放前先撤掉本机同一轮的半截气泡（带 turnId 且还在流式的 bot 气泡）与
// 输入占位：回放会从头重建这一轮，不撤的话已流出的那段文本会出现两遍。
// 返回是否真的回放了（调用方据此判断服务端有没有带轮内累积）。
export function replayLiveTurn(events, ctx, messages) {
  const evs = Array.isArray(events) ? events : []
  if (!evs.length) return false
  for (let i = messages.length - 1; i >= 0; i--) {
    const m = messages[i]
    if (m.role === 'typing' || (m.role === 'bot' && m.turnId && m.streaming)) {
      messages.splice(i, 1)
    }
  }
  for (const ev of evs) applyEvent(ev, ctx)
  return true
}
