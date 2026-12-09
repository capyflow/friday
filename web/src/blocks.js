// blocks.js 是聊天时间线内容块（zcode 风）的纯函数操作集，ChatView 与 WorkspaceView
// 共用：消息对象上的 blocks 数组按到达顺序存放思考/工具调用/正文块，分片交错
// 到达也不会把回答切成碎块（轮次由 round 事件与工具调用推进）。
//
// 消息对象形状（bot）：
//   { role:'bot', text, streaming?, paused?, blocks:[], turn?, round }
// 块形状：
//   { kind:'think', text, meta?, open?, round }            思考（meta=轮次耗时摘要）
//   { kind:'tool', name, text, out?, status, open?, round } 工具调用
//   { kind:'text', text, round }                            回答正文（markdown）
// turn 是本轮问答的 token 汇总 { in, out, ms? }。
import { fmtTokens } from './format.js'

// blockIndex 找当前轮内最后一块指定类型的块；跨轮即停（上一轮的内容不再并入）。
export function blockIndex(m, kind) {
  for (let i = m.blocks.length - 1; i >= 0; i--) {
    const b = m.blocks[i]
    if (b.round !== m.round) break
    if (b.kind === kind) return i
  }
  return -1
}

// 思考预览行：收起时只显示一行，取思考文本最新非空行的尾部，随增量不断更新。
const THINK_LINE_MAX = 120
export function thinkPreview(text) {
  const lines = (text || '').split('\n')
  for (let i = lines.length - 1; i >= 0; i--) {
    const s = lines[i].trim()
    if (!s) continue
    return s.length > THINK_LINE_MAX ? '…' + s.slice(-THINK_LINE_MAX) : s
  }
  return ''
}

// histBlocks 把服务端历史里的块结构转成时间线块（思考/工具默认收起）；
// 旧格式（只有 text）兜底成单个正文块。块顺序由后端排好，与实时时间线同构；
// 一条历史消息就是一轮，轮次号统一记 0。
// 主对话（ChatView）与工作区会话（WorkspaceView）共用这一份映射——两边的
// 历史块形状刻意一致（主聊天 internal/admin/ext.go 的 histBlock、工作区
// internal/acp/blocks.go 的 Block）。
export function histBlocks(m) {
  const src = (m.blocks && m.blocks.length) ? m.blocks : [{ kind: 'text', text: m.text }]
  const out = src.map(b => b.kind === 'think'
    ? { kind: 'think', text: b.text || '', meta: '', open: false, round: 0 }
    : b.kind === 'tool'
      ? { kind: 'tool', name: b.name || '', text: b.text || '', out: b.out || '',
          status: b.status || 'ok', open: false, round: 0 }
      : { kind: 'text', text: b.text || '', round: 0 })
  return trailingThinkBeforeText(out)
}

// trailingThinkBeforeText：agent 答完还在想时，那段思考在投影里排在正文后面
// （留档按到达顺序）。直播时它被摆在正文前面——pushThinking 的原意就是
// 「先思考后回答」，思考插到正文前（正文后跟的思考会插到正文前那行）。
// 回放却不摆，于是刷新/重启后一行孤零零的「思考」吊在答案下面。
// 这里按同一口径把它挪到最后一个正文块之前，回答保持在最后。
function trailingThinkBeforeText(blocks) {
  if (!blocks.length) return blocks
  if (blocks[blocks.length - 1].kind !== 'think') return blocks
  let xi = -1
  for (let i = blocks.length - 2; i >= 0; i--) {
    if (blocks[i].kind === 'text') { xi = i; break }
  }
  if (xi < 0) return blocks // 这一轮没有正文，思考本来就是最后一块
  const tail = blocks.pop()
  blocks.splice(xi, 0, tail)
  return blocks
}

// 思考增量并入本轮的思考块；本轮还没有就新起一块，并插在正文块前面
// （网关把思考分片发在正文之后，时间线上仍按"先思考后回答"读）。
export function pushThinking(m, delta) {
  if (!delta) return
  const ti = blockIndex(m, 'think')
  if (ti >= 0) { m.blocks[ti].text += delta; return }
  // 纯空白也不新起块：它既看不见，还会在外层被当成一次「思考」（时间线上一盏
  // 空的灯泡）。已有思考块时仍追加，保留段内空白。
  if (!delta.trim()) return
  const block = { kind: 'think', text: delta, meta: '', open: false, round: m.round }
  const xi = blockIndex(m, 'text')
  if (xi >= 0) m.blocks.splice(xi, 0, block)
  else m.blocks.push(block)
}

// 轮次结束事件（耗时）：挂到本轮的思考块上，收起时即"思考 · 耗时…"，
// 然后推进轮次——之后的思考与正文另起一块。
export function finishRound(m, detail) {
  const ti = blockIndex(m, 'think')
  if (ti >= 0 && !m.blocks[ti].meta) m.blocks[ti].meta = detail || ''
  m.round++
}

// 工具调用事件：一次调用一行。ACP 会按 toolCallId 把同一次调用拆成多条更新，
// run 只认第一次（同 id 已在跑就更新文案，不新起行）；ok/fail 优先按 id 回填
// 原行，主会话的工具事件没有 id，退回最近的同名运行中块。
export function pushToolStep(m, s) {
  const name = s.name || ''
  let hit = -1
  if (s.id) {
    for (let i = m.blocks.length - 1; i >= 0; i--) {
      if (m.blocks[i].kind === 'tool' && m.blocks[i].id === s.id) { hit = i; break }
    }
  }
  if (s.status === 'run') {
    if (hit >= 0) {
      const b = m.blocks[hit]
      if (name) b.name = name
      if (s.detail) b.text = s.detail
      return
    }
    m.blocks.push({ kind: 'tool', id: s.id || '', name, text: s.detail || '', out: '',
      status: 'run', open: false, round: m.round })
    m.round++
    return
  }
  if (hit < 0 && !s.id) {
    // 只有主会话没 id 时才按名字找：ACP 同名调用可能并行，按名字会收错行。
    for (let i = m.blocks.length - 1; i >= 0; i--) {
      const b = m.blocks[i]
      if (b.kind === 'tool' && b.status === 'run' && b.name === name) { hit = i; break }
    }
  }
  if (hit >= 0) {
    const b = m.blocks[hit]
    if (s.detail) b.out = s.detail // 完成事件没带结果时保留原有展开内容
    b.status = s.status === 'fail' ? 'fail' : 'ok'
  }
}

// 轮次收尾兜底：把还没收到结束事件的运行中工具块标成完成。过程事件走 SSE
// 非阻塞发布，ok/fail 可能被丢在半路，缺了它对应块就永远转圈；Ask 循环是
// 同步收齐工具结果才会继续的，done 帧到了就说明这些调用实际都已执行完。
export function closeRunningTools(m) {
  for (const b of m.blocks || []) {
    if (b.kind === 'tool' && b.status === 'run') b.status = 'ok'
  }
}

// 回答增量并入本轮的正文块；工具调用之后的新一轮回答另起一块。
export function pushText(m, delta) {
  if (!delta) return
  m.text += delta
  const xi = blockIndex(m, 'text')
  if (xi >= 0) m.blocks[xi].text += delta
  else if (delta.trim()) {
    // 纯空白不新起正文块：agent 常在工具调用前后发 "\n"/" " 这类分片，单独
    // 成块后时间线会以「出现正文」为界，把一段连续的思考/工具拆成好几个过程行
    // （261209 现场：同一轮被拆成四行「1 次思考 · 1 次工具调用」）。
    m.blocks.push({ kind: 'text', text: delta, round: m.round })
  }
}

// answerText 提取一条回答的正文：只取 text 块（思考、工具调用不进剪贴板），
// 多段正文之间空一行；供「复制」按钮使用。
export function answerText(blocks) {
  return (blocks || [])
    .filter(b => b && b.kind === 'text' && (b.text || '').trim())
    .map(b => b.text.trim())
    .join('\n\n')
}

// 轮末汇总文案：token 走 k/百万缩写；耗时缺失（被暂停的现场没有结束时刻）就不写。
// context 是 agent 自报的上下文水位（usage_update，M-5），有才显示。
export function turnTotalText(t) {
  if (!t) return ''
  let s = `本轮 · ${fmtTokens(t.in || 0)}+${fmtTokens(t.out || 0)} tokens`
  // 上下文占用只认 agent 自报的数字：没报占用就不写（窗口大小单列在别处），
  // 免得出现「上下文 0/512k」这种看着像占了 0% 的误导文案。
  if (t.contextSize && t.contextUsed) s += ` · 上下文 ${fmtTokens(t.contextUsed)}/${fmtTokens(t.contextSize)}`
  return t.ms ? `${s} · 耗时 ${(t.ms / 1000).toFixed(1)}s` : s
}

// 轮次终态的展示词：跑完以外的结束方式都要说清「为什么停的」。
// 失败可能来自实时事件（bot.failed）或投影回放（turn.stopped === 'error'），
// 两种来源在这里归一，页脚与状态带用同一份文案。
const OUTCOME_LABEL = {
  cancelled: '已停止',
  max_tokens: '达到上限',
  refusal: '模型拒绝',
  interrupted: '异常中断',
}
export function turnOutcome(m) {
  if (!m) return null
  const stopped = (m.turn && m.turn.stopped) || ''
  if (m.failed || stopped === 'error') return { tone: 'bad', label: '失败' }
  if (!stopped || stopped === 'end_turn') return null
  return { tone: 'warn', label: OUTCOME_LABEL[stopped] || stopped }
}
