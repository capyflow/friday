import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { nextTick } from 'vue'
import { flushPromises, mount } from '@vue/test-utils'
import WorkspaceView from '../src/components/WorkspaceView.vue'
import SelectBox from '../src/components/SelectBox.vue'
import { api } from '../src/api.js'
import { store, toast } from '../src/store.js'

vi.mock('../src/api.js', () => ({ api: vi.fn() }))
// WorkspaceView 静态引入 anim.js，模块加载即调 window.matchMedia（jsdom 未实现）。
vi.mock('../src/anim.js', () => ({ popIn: vi.fn() }))
vi.mock('../src/store.js', async importOriginal => ({ ...(await importOriginal()), toast: vi.fn() }))

// 内嵌终端的替身（与 workspace-terminal.test.js 同一套）：实例按会话挂载，
// 但面板不自动起 shell（要验「面板跟会话走 / 分隔线拖拽」时才需要它们）。
// xterm 在 jsdom 里量不出尺寸，WebSocket 也没有真内核可连。
const termMocks = vi.hoisted(() => {
  const termInstances = []
  class FakeTerminal {
    constructor(options) { Object.assign(this, { options, disposed: false }); termInstances.push(this) }
    loadAddon() {} open() {} write() {} writeln() {} focus() {} dispose() { this.disposed = true }
    onData() {} onResize() {}
  }
  const sockets = []
  class FakeSocket {
    static OPEN = 1
    constructor(url) {
      this.url = url; this.readyState = 0; this.frames = []
      sockets.push(this)
      Promise.resolve().then(() => { this.readyState = FakeSocket.OPEN; this.onopen?.() })
    }
    send(text) { this.frames.push(JSON.parse(text)) }
    close() { this.readyState = 3; this.onclose?.() }
  }
  return { FakeTerminal, termInstances, FakeSocket, sockets }
})
const { termInstances, FakeSocket, sockets } = termMocks
vi.mock('@xterm/xterm', () => ({ Terminal: termMocks.FakeTerminal }))
vi.mock('@xterm/addon-fit', () => ({ FitAddon: class { fit() {} } }))

// 每次装数据都用副本：改名的用例会把 thread.title 改掉，共用同一个对象会串到后面的用例
const copy = v => JSON.parse(JSON.stringify(v))
const wsA = { id: 'ws1', name: 'proj-a', dirs: ['/home/u/proj', '/home/u/shared'] }
const thread = {
  id: 'th1', workspaceId: 'ws1', agent: 'codex', cwd: '/home/u/proj', title: '第一件事',
  state: 'idle', degraded: false, updatedAt: '2026-10-17T10:01:00Z',
  outRate: 384.8, cacheHit: 0.998, // 后端 List 从逐轮记录现算下发的头部统计
  messages: [
    { role: 'user', text: '帮我看下目录', at: '2026-10-17T10:00:00Z' },
    { role: 'note', text: '上下文已重置（历史记录仍可见）' },
    { role: 'assistant', text: '看完了。', in: 10, out: 5, ms: 1200, stopped: 'end_turn' },
  ],
}
// 同工作区里的第二个会话（"一轮进行中可以切换会话"的用例靠它）
const second = {
  id: 'th2', workspaceId: 'ws1', agent: 'codex', cwd: '/home/u/proj', title: '第二件事',
  state: 'idle', degraded: false, updatedAt: '2026-10-18T09:00:00Z',
  messages: [{ role: 'user', text: '另一个问题' }, { role: 'assistant', text: '另一个回答' }],
}
const config = {
  enabled: true,
  agents: [{ name: 'codex', command: 'npx', enabled: true, workspace: '/home/u/proj' },
    { name: 'opencode', command: 'opencode', enabled: true }],
}
// session 视图：后端 GET thread/options 都回带；known=false 表示还没握手过
const sessionOf = (cwd, dirs, supported) => ({
  cwd, dirs, extra: supported ? dirs.filter(d => d !== cwd) : [],
  known: supported !== null, additionalDirectories: !!supported,
})

let wrapper
let fetchMock
let data // 可变的服务端替身：用例直接改它，load() 就拿到新状态
let dirPages
let filesByDir
let changesByTurn
let workspaceMemory
let checkRuns
let checkSuggestions
// 后端在新会话上抄来的"上次这台 agent 的选择"（capChoices）：用例设它来演沿用场景
let inheritChoices
let uploadSeq

beforeEach(() => {
  // 视图选择与"已读"时刻是本地偏好（localStorage）：用例之间必须清干净，
  // 否则上一条把视图切到「最近更新」，后面几条就都在摊平列表里找分组行了
  try { localStorage.clear() } catch { /* 环境没给 localStorage 也不拦用例 */ }
  store.acpOpenThread = ''
  data = {
    workspaces: [copy(wsA)],
    threads: [copy(thread)],
    acp: config,
    seq: {},    // thread id -> 投影覆盖到的事件序号（客户端按它续订）
    caps: {},   // thread id -> 能力清单
    session: {}, // thread id -> 目录视图
  }
  dirPages = {}
  filesByDir = { '': [] }
  changesByTurn = {}
  workspaceMemory = {}
  inheritChoices = null
  checkRuns = []
  checkSuggestions = [{ label: 'npm test', command: 'npm test', source: 'package.json 的 scripts.test' }]
  uploadSeq = 0
  api.mockReset().mockImplementation(server)
  toast.mockClear()
  termInstances.length = 0
  sockets.length = 0
  globalThis.__esReset()   // 每条用例从一条干净的事件连接开始
  turnSeq = 0
  turnLog.length = 0
  queues = {}
  running = {}
  fetchMock = vi.fn(chatFetch)
  vi.stubGlobal('fetch', fetchMock)
  vi.stubGlobal('URL', { createObjectURL: vi.fn(() => 'blob:x'), revokeObjectURL: vi.fn() })
  vi.stubGlobal('WebSocket', FakeSocket)
  vi.stubGlobal('ResizeObserver', class { observe() {} disconnect() {} })
})
afterEach(() => { wrapper?.unmount(); wrapper = null; vi.unstubAllGlobals() })

// server 是 acp 接口的最小替身：形状照 internal/admin/acp.go 的回包，写操作直接改
// data（于是 load() 之后界面就是新状态）。回包一律深拷贝——真实 HTTP 每次都是新的
// JSON，替身若把 data 里的数组原样交出去，组件会把同一份引用当成"没变"而不重算。
const json = v => JSON.parse(JSON.stringify(v === undefined ? null : v))
async function server(method, url, body) {
  if (method === 'GET' && url === '/api/acp/threads') return json({ ...data })
  if (method === 'GET' && url === '/api/permissions') return json({ mode: data.permMode || 'acceptEdits' })
  if (method === 'POST' && url === '/api/permissions') {
    data.permMode = body.mode
    return json({ mode: body.mode })
  }
  if (method === 'GET' && url === '/api/terminal') {
    return json({ enabled: true, local: true, active: 0, maxSessions: 2 })
  }
  const threadMatch = url.match(/^\/api\/acp\/threads\/([^/]+)$/)
  if (method === 'GET' && threadMatch) {
    const t = data.threads.find(x => x.id === threadMatch[1])
    if (!t) throw new Error('未找到该对话')
    return json({ thread: t, session: data.session[t.id], seq: (data.seq || {})[t.id] || 0 })
  }
  const optMatch = url.match(/^\/api\/acp\/threads\/([^/]+)\/options$/)
  if (method === 'GET' && optMatch) {
    return json({ capabilities: data.caps[optMatch[1]] || [], session: data.session[optMatch[1]] })
  }
  // 队列在服务端：快照、撤一条、暂停/继续
  const queueMatch = url.match(/^\/api\/acp\/threads\/([^/]+)\/queue$/)
  if (method === 'GET' && queueMatch) {
    const q = queues[queueMatch[1]] || { items: [], paused: false }
    return json({ items: q.items, paused: q.paused })
  }
  const queueCancel = url.match(/^\/api\/acp\/threads\/([^/]+)\/queue\/cancel$/)
  if (method === 'POST' && queueCancel) {
    const q = queueOf(queueCancel[1])
    q.items = q.items.filter(x => x.turnId !== body.turnId)
    pushTurn(queueCancel[1], body.turnId, { type: 'turn.canceled', reason: '已撤掉' })
    broadcastQueue(queueCancel[1])
    return json({ ok: true })
  }
  const queuePause = url.match(/^\/api\/acp\/threads\/([^/]+)\/queue\/pause$/)
  if (method === 'POST' && queuePause) {
    const q = queueOf(queuePause[1])
    q.paused = !!body.paused
    broadcastQueue(queuePause[1])
    return json({ ok: true, paused: q.paused })
  }
  // 提到队首：服务端重排（位次是服务端的，两端按同一份快照重画）
  const queueMove = url.match(/^\/api\/acp\/threads\/([^/]+)\/queue\/move$/)
  if (method === 'POST' && queueMove) {
    const tid = queueMove[1]
    const q = queueOf(tid)
    const idx = q.items.findIndex(x => x.turnId === body.turnId)
    if (idx < 0) throw new Error('这条已经开跑了，挪不动了')
    const [item] = q.items.splice(idx, 1)
    const pos = Math.max(1, Math.min(Number(body.position) || 1, q.items.length + 1))
    q.items.splice(pos - 1, 0, item)
    q.items.forEach((it, k) => { it.position = k + 1 })
    broadcastQueue(tid)
    return json({ ok: true })
  }
  // 行内编辑：改的是服务端队列里的那一份（turnId、位次与图片不动）
  const queueEdit = url.match(/^\/api\/acp\/threads\/([^/]+)\/queue\/edit$/)
  if (method === 'POST' && queueEdit) {
    const tid = queueEdit[1]
    const q = queueOf(tid)
    const item = q.items.find(x => x.turnId === body.turnId)
    if (!item) throw new Error('这条已经开跑了，改不了了')
    item.text = body.text || ''
    broadcastQueue(tid)
    return json({ ok: true })
  }
  if (method === 'GET' && url.startsWith('/api/acp/dirs')) {
    const path = decodeURIComponent(url.split('?path=')[1] || '')
    if (path.includes('nope')) throw new Error('目录不存在或不可读')
    return json(dirPages[path] || { path, parent: '/home/u', dirs: [{ name: 'proj', path: '/home/u/proj' }] })
  }
  const memList = url.match(/^\/api\/acp\/workspaces\/([^/]+)\/memory$/)
  if (method === 'GET' && memList) {
    return json({ pages: workspaceMemory[memList[1]] || [] })
  }
  if (method === 'POST' && memList) {
    const list = workspaceMemory[memList[1]] || []
    let page = body.id ? list.find(x => x.id === body.id) : list.find(x => x.title === body.title)
    if (page) {
      page.title = body.title
      page.body = body.body
      page.updatedAt = new Date().toISOString()
    } else {
      page = { id: 'm' + (list.length + 1), title: body.title, body: body.body,
        scope: memList[1], updatedAt: new Date().toISOString() }
      list.push(page)
    }
    workspaceMemory[memList[1]] = list
    return json({ page, created: true, message: '已保存' })
  }
  const memPage = url.match(/^\/api\/acp\/workspaces\/([^/]+)\/memory\/([^/]+)$/)
  if (method === 'GET' && memPage) {
    const page = (workspaceMemory[memPage[1]] || []).find(x => x.id === memPage[2])
    if (!page) throw new Error('未找到这页项目记忆')
    return json({ page })
  }
  if (method === 'DELETE' && memPage) {
    workspaceMemory[memPage[1]] = (workspaceMemory[memPage[1]] || []).filter(x => x.id !== memPage[2])
    return json({ message: '已删除' })
  }
  const filesMatch = url.match(/^\/api\/acp\/threads\/([^/]+)\/files\?path=(.*)$/)
  if (method === 'GET' && filesMatch) {
    const rel = decodeURIComponent(filesMatch[2] || '')
    return json({ path: '/home/u/proj/' + rel, entries: filesByDir[rel] || [], truncated: false })
  }
  const changesMatch = url.match(/^\/api\/acp\/threads\/([^/]+)\/changes\?turn=(.*)$/)
  if (method === 'GET' && changesMatch) {
    const turn = decodeURIComponent(changesMatch[2])
    if (!changesByTurn[turn]) throw new Error('这一轮的改动快照已清理或不存在')
    return json({ changes: changesByTurn[turn] })
  }
  if (method === 'POST' && /^\/api\/acp\/threads\/[^/]+\/changes\/revert$/.test(url)) {
    const turn = body.turn
    if (!changesByTurn[turn]) throw new Error('这一轮的改动快照已清理或不存在')
    changesByTurn[turn].revertedAt = '2026-10-30T12:00:00Z'
    return json({ changes: changesByTurn[turn], message: '已还原本轮改动' })
  }
  const checkList = url.match(/^\/api\/acp\/threads\/([^/]+)\/checks$/)
  if (method === 'GET' && checkList) {
    // 列表不带输出（和后端一致），选中那条走 /checks/:run 取详情
    const runs = checkRuns.map(({ output, ...r }) => ({ ...r, output: '', hasOutput: !!output }))
    return json({ runs, suggestions: checkSuggestions })
  }
  if (method === 'POST' && checkList) {
    if (!String(body.command || '').trim()) throw new Error('请求体须为 {"command": "..."}')
    if (/rm -rf/.test(body.command)) throw new Error('命令含毁灭性片段 "rm -rf"，Friday 不执行')
    if (checkRuns.some(r => r.state === 'awaiting' || r.state === 'running')) {
      throw new Error('这条会话已有验证命令在跑或待批，先停掉它')
    }
    const run = { id: 'c' + (checkRuns.length + 1), command: body.command, cwd: '/home/u/proj',
      state: 'awaiting', exitCode: -1, timeoutSec: body.timeoutSec || 300,
      startedAt: new Date().toISOString() }
    checkRuns.unshift(run)
    return json({ run, message: '已提交，等你在审批卡上批准后执行' })
  }
  const checkOne = url.match(/^\/api\/acp\/threads\/([^/]+)\/checks\/([^/]+)$/)
  if (method === 'GET' && checkOne) {
    const run = checkRuns.find(r => r.id === checkOne[2])
    if (!run) throw new Error('未找到这次验证运行')
    return json({ run })
  }
  if (method === 'POST' && /^\/api\/acp\/threads\/[^/]+\/checks\/[^/]+\/stop$/.test(url)) {
    const run = checkRuns.find(r => r.id === url.split('/checks/')[1].split('/stop')[0])
    if (!run) throw new Error('未找到这次验证运行')
    run.state = 'killed'
    run.note = '已手动停止'
    return json({ message: '已停止这次验证' })
  }
  if (method === 'GET' && url.startsWith('/api/files/preview')) {
    const path = decodeURIComponent(url.split('?path=')[1] || '')
    return json({ kind: 'text', name: path.split('/').pop(), path, size: 4,
      content: 'new\n', dataUrl: '', truncated: false, message: '' })
  }
  if (method === 'POST' && url === '/api/acp/workspaces') {
    const id = 'ws' + (data.workspaces.length + 1)
    const dirs = body.dirs.length ? body.dirs : ['/home/u/data/acp-sessions/' + id]
    const ws = { id, name: body.name || dirs[0].split('/').pop(), dirs }
    data.workspaces.push(ws)
    return json({ workspace: ws })
  }
  const wsMatch = url.match(/^\/api\/acp\/workspaces\/([^/]+)$/)
  if (method === 'POST' && wsMatch) {
    const ws = data.workspaces.find(w => w.id === wsMatch[1])
    if (!ws) throw new Error('未找到该工作区')
    if ('pinned' in body) ws.pinned = !!body.pinned
    if ('primaryPath' in body) {
      if (!ws.dirs.includes(body.primaryPath)) throw new Error('目录 ' + body.primaryPath + ' 不在该工作区里')
      ws.dirs = [body.primaryPath, ...ws.dirs.filter(d => d !== body.primaryPath)]
    }
    if ('name' in body) ws.name = body.name || ws.dirs[0].split('/').pop()
    if ('policy' in body) ws.policy = body.policy
    return json({ workspace: ws })
  }
  const wsDirAdd = url.match(/^\/api\/acp\/workspaces\/([^/]+)\/dirs$/)
  if (method === 'POST' && wsDirAdd) {
    const ws = data.workspaces.find(w => w.id === wsDirAdd[1])
    if (!ws.dirs.includes(body.path)) ws.dirs.push(body.path)
    return json({ workspace: ws })
  }
  if (method === 'DELETE' && wsDirAddRe(url)) {
    const { id, path } = wsDirAddRe(url)
    const ws = data.workspaces.find(w => w.id === id)
    if (ws.dirs.length <= 1) throw new Error('工作区至少要留一个目录（会话的主目录从这些目录里选）')
    ws.dirs = ws.dirs.filter(d => d !== path)
    return json({ workspace: ws })
  }
  if (method === 'DELETE' && wsMatch) {
    const ids = data.threads.filter(t => t.workspaceId === wsMatch[1]).map(t => t.id)
    data.threads = data.threads.filter(t => t.workspaceId !== wsMatch[1])
    data.workspaces = data.workspaces.filter(w => w.id !== wsMatch[1])
    return json({ message: '已删除该工作区及其会话', threadIds: ids })
  }
  if (method === 'POST' && /^\/api\/acp\/threads\/[^/]+\/goal$/.test(url)) {
    const t = data.threads.find(x => x.id === url.split('/')[4])
    if (!t) throw new Error('未找到该会话')
    if (body.action === 'set') {
      t.goal = { objective: body.objective, status: 'active', tokenBudget: body.tokenBudget || 0,
        tokensUsed: 0, maxRounds: body.maxRounds || 8, rounds: 0, progress: [] }
    } else if (body.action === 'pause') t.goal.status = 'paused'
    else if (body.action === 'resume') t.goal.status = 'active'
    else if (body.action === 'clear') t.goal = null
    return json({ goal: t.goal })
  }
  if (method === 'POST' && /^\/api\/acp\/threads\/[^/]+\/handoff$/.test(url)) {
    const old = data.threads.find(t => t.id === url.split('/')[4])
    if (!old) throw new Error('未找到该会话')
    // body {"agent": "..."} 可指定交接目标；留空 = 同 agent。未知/停用一律报错，
    // 形状照 internal/admin/acp.go 的 handleAcpThreadHandoff。
    const target = String(body.agent || old.agent).trim()
    const hit = (data.acp.agents || []).find(a => a.name === target)
    if (!hit || hit.enabled === false) throw new Error(`没有叫 "${target}" 的智能体（可在设置 → 智能体里添加）`)
    const nt = {
      ...old, id: 'th' + (data.threads.length + 1), title: old.title + ' · 续', agent: target,
      state: 'idle', handoff: '交接摘要',
      messages: [{ role: 'note', text: hit.name === old.agent
        ? '已从上一个会话交接上下文'
        : `已从上一个会话交接上下文（上一个由 ${old.agent} 跑，这次交给 ${target}）` }],
    }
    data.threads.push(nt)
    return json({ thread: nt, message: '已新开续会话' })
  }
  if (method === 'POST' && url === '/api/acp/threads/batch-delete') {
    // 形状照 internal/admin/acp.go 的 handleAcpThreadsBatchDelete：去重、报实删数与没找到的。
    // 挂在通用 :id（改名）匹配之前——后端靠 gin 静态段优先，替身这里靠先写先匹配。
    const ids = [...new Set(body.ids.map(id => String(id).trim()).filter(Boolean))]
    const hit = ids.filter(id => data.threads.some(t => t.id === id))
    data.threads = data.threads.filter(t => !ids.includes(t.id))
    return json({ deleted: hit.length, missing: ids.filter(id => !hit.includes(id)) })
  }
  if (method === 'POST' && /^\/api\/acp\/threads\/[^/]+$/.test(url)) {
    const id = url.split('/').pop()
    const t = data.threads.find(x => x.id === id)
    if (!t) throw new Error('未找到该会话')
    if (typeof body.title === 'string') t.title = body.title.trim().replace(/\s+/g, ' ')
    return json({ thread: t })
  }
  if (method === 'POST' && url === '/api/acp/threads') {
    const ws = data.workspaces.find(w => w.id === body.workspaceId)
    const t = {
      id: 'th' + (data.threads.length + 1), workspaceId: ws.id, agent: body.agent,
      cwd: body.cwd || ws.dirs[0], title: body.title, state: 'idle', messages: [],
      ...(inheritChoices ? { capChoices: { ...inheritChoices } } : {}),
    }
    data.threads.push(t)
    return json({ thread: t })
  }
  if (method === 'DELETE' && /^\/api\/acp\/threads\//.test(url)) {
    const id = url.split('/').pop()
    data.threads = data.threads.filter(t => t.id !== id)
    return json({ message: '已删除该对话' })
  }
  if (method === 'POST' && url === '/api/upload') {
    uploadSeq += 1
    return json({ id: 'up' + uploadSeq })
  }
  return json({ message: '已完成' })
}
function wsDirAddRe(url) {
  const m = url.match(/^\/api\/acp\/workspaces\/([^/]+)\/dirs\?path=(.*)$/)
  return m ? { id: m[1], path: decodeURIComponent(m[2]) } : null
}

async function show() {
  // teleport stub 成原地渲染：目录选择器弹窗内容才能被 wrapper 查到
  wrapper = mount(WorkspaceView, { global: { stubs: { teleport: true } } })
  await flushPromises()
}

function timeline() { return wrapper.find('.ag-scroller').text() }
function headMeta() { return wrapper.get('.ag-head-txt .meta').text() }
function headTitle() { return wrapper.get('.ag-head-txt .meta').attributes('title') || '' }
async function pickSession(title) {
  const item = wrapper.findAll('.ag-item').find(b => b.text().includes(title))
  await item.trigger('click')
  await flushPromises()
}
async function openMenu(name) {
  await wrapper.get(`[aria-label="${name} 的更多操作"]`).trigger('click')
  await flushPromises()
  return wrapper.find('.ws-menu')
}
async function openDialog(name) {
  const menu = await openMenu(name)
  await menu.get(`[aria-label="编辑工作区 ${name}"]`).trigger('click')
  await flushPromises()
  return wrapper.get('[role="dialog"]')
}
async function openThreadMenu(title) {
  await wrapper.get(`[aria-label="${title} 的更多操作"]`).trigger('click')
  await flushPromises()
  return wrapper.find('.ag-menu-wrap .ws-menu')
}
async function openHandoffDialog(title = '第一件事') {
  const menu = await openThreadMenu(title)
  await menu.get(`[aria-label="把 ${title} 交给其他智能体"]`).trigger('click')
  await flushPromises()
  return wrapper.get('[aria-label="交给其他智能体"]')
}

async function newSession(name) {
  await wrapper.get(`[aria-label="在 ${name} 新建会话"]`).trigger('click')
  await flushPromises()
}
// 下拉一律是 SelectBox 自绘控件（原生 select 已下线）：按 aria-label 找，别按下标数。
// 一律从根 wrapper 查：aria-label 在页内唯一，而弹窗那层套了 Teleport，
// 从 DOMWrapper（如 openDialog 的返回值）再往下找会拿到另一份节点，点不到活的实例。
function selectBox(label) {
  const box = wrapper.findAllComponents(SelectBox).find(s => s.props('ariaLabel') === label)
  if (!box) throw new Error(`找不到下拉：${label}`)
  return box
}
function selectedText(label) {
  return wrapper.get(`.selbox-trigger[aria-label="${label}"] .selbox-label`).text()
}
async function openOptions(label) {
  await wrapper.get(`.selbox-trigger[aria-label="${label}"]`).trigger('click')
  await flushPromises()
  return wrapper.get('.selbox-pop')
}
// 走真实交互：点触发器展开 → 点选项文案
async function pickOption(label, optionLabel) {
  const opt = (await openOptions(label)).findAll('.selbox-opt').find(o => o.text() === optionLabel)
  if (!opt) throw new Error(`下拉「${label}」里没有选项：${optionLabel}`)
  await opt.trigger('click')
  await flushPromises()
}
function headOf(name) {
  return wrapper.findAll('.ws-head').find(h => h.text().includes(name))
}
async function pickWs(name) {
  const head = wrapper.findAll('.ws-head').find(b => b.text().includes(name))
  await head.trigger('click')
  await flushPromises()
}
async function pushText(text) {
  await wrapper.get('[aria-label="智能体输入"]').setValue(text)
  await wrapper.get('[aria-label="发送"]').trigger('click')
  await flushPromises()
}

// ---------- 事件流（ACP 侧） ----------
// ACP 侧也改成事件驱动：POST /api/acp/threads/:id/chat 只负责提交（立刻回 turnId），
// 这一轮的内容统一从 /api/events/stream 来（会话 key = acp:<threadID>）。
let turnSeq = 0
const turnLog = []   // 每次提交记一条：{ tid, turnId }

// ---------- 服务端替身里的排队（ACP 队列在服务端，两端同一份） ----------
let queues = {}   // tid -> { items: [{ turnId, text, position, images }], paused }
let running = {}  // tid -> 正在跑的那一轮 turnId

function queueOf(tid) {
  if (!queues[tid]) queues[tid] = { items: [], paused: false }
  return queues[tid]
}

// broadcastQueue 模拟服务端广播队列快照（items + paused）：队列的结构性变化
// （入队、撤掉、改文字、挪位次、暂停）都走它，两端按同一份重画。
function broadcastQueue(tid) {
  const q = queueOf(tid)
  pushTurn(tid, '', { type: 'turn.queue', items: q.items, paused: q.paused })
}

// nextQueued 模拟服务端：本轮了结后把队首放出去（队列暂停中就不放）。
function nextQueued(tid) {
  const q = queues[tid]
  if (!q || q.paused || !q.items.length) return
  const item = q.items.shift()
  running[tid] = item.turnId
  pushTurn(tid, item.turnId, { type: 'user.message', text: item.text })
  pushTurn(tid, item.turnId, { type: 'turn.start' })
}

// chatResp 提交响应：只回 turnId 与状态
function chatResp(tid, turnId) {
  return new Response(JSON.stringify({ body: { turnId, status: 'running', seq: 1, session: 'acp:' + tid } }),
    { headers: { 'Content-Type': 'application/json' } })
}

// chatFetch 是 fetch 的默认实现：chat POST 回一个 turnId（回复内容从事件流来）。
// 会话正忙着时按服务端的规矩来：这一轮排进服务端队列，回 202 + status=queued +
// 位次，并广播 turn.queued——前端不自己攒队列、不重发。
function chatFetch(url, opts) {
  const m = typeof url === 'string' && url.match(/^\/api\/acp\/threads\/([^/]+)\/chat$/)
  if (!m) return new Response(JSON.stringify({ body: {} }), { headers: { 'Content-Type': 'application/json' } })
  turnSeq += 1
  const turnId = 't' + turnSeq
  const tid = m[1]
  turnLog.push({ tid, turnId })
  let text = ''
  try { text = JSON.parse(opts && opts.body ? opts.body : '{}').message || '' } catch (e) { /* 不是 JSON 就当空 */ }
  if (running[tid]) {
    const q = queueOf(tid)
    q.items.push({ turnId, text, position: q.items.length + 1, images: 0 })
    const position = q.items.length
    pushTurn(tid, turnId, { type: 'turn.queued', position, text })
    return new Response(JSON.stringify({ body: { turnId, status: 'queued', position, seq: 1, session: 'acp:' + tid } }),
      { status: 202, headers: { 'Content-Type': 'application/json' } })
  }
  running[tid] = turnId
  return chatResp(tid, turnId)
}

// esFor 取某会话的事件连接：切走退订、重连后是新的一条（按创建顺序取最后一条）
function esFor(tid) {
  const key = encodeURIComponent('acp:' + tid)
  const list = globalThis.__esAll().filter(s => s.url.includes('session=' + key))
  return list[list.length - 1]
}

// pushTurn 往某会话的事件连接推一帧。事件必须带 turnId——前端按 turnId 归属气泡，
// 缺了就会每条事件都新建一个气泡。
function pushTurn(tid, turnId, ev) {
  esFor(tid).push({ turnId, ...ev })
}

// startTurn 在某会话上发一条消息，返回这一轮的事件句柄：
// push 往事件流推帧，close 等价于旧实现的「关流」（这一轮收尾）。
async function startTurn(text, tid = 'th1') {
  const before = turnLog.length
  await pushText(text)
  const rec = turnLog[before] || { tid, turnId: '' }
  const turnId = rec.turnId
  // 真实服务端在提交时就把 thread 标成 running（manager.SubmitTurn），轮末才回
  // idle/interrupted——前端切回会话时据此判断能不能用投影覆盖本机缓冲。
  const th = data.threads.find(t => t.id === rec.tid)
  if (th) th.state = 'running'
  const end = () => {
    if (th) th.state = 'idle'
    delete running[rec.tid]
    nextQueued(rec.tid)   // 服务端把队首放出去
  }
  return {
    tid: rec.tid,
    turnId,
    push(ev) { pushTurn(rec.tid, turnId, ev) },
    close() { pushTurn(rec.tid, turnId, { type: 'turn.end' }); end() },
    error(text2) { pushTurn(rec.tid, turnId, { type: 'turn.error', error: text2 }); end() },
  }
}

describe('工作区页：两级栏与投影', () => {
  it('工作区一行只有名字与计数，路径不铺在列表里', async () => {
    await show()
    expect(wrapper.text()).toContain('工作区')
    const head = headOf('proj-a')
    expect(head.text()).toContain('proj-a')
    expect(head.text()).toContain('2 个文件夹 · 1 条会话')
    expect(head.text()).not.toContain('/home/u')          // 组头不铺路径
    expect(wrapper.find('.ws-dirs').exists()).toBe(false) // 源文件夹收进「编辑工作区」弹窗
    // 会话行：agent + 多久之前动过，不带目录名也不带 tokens（统计在会话头部）
    const row = wrapper.get('.ag-item')
    expect(row.text()).toContain('第一件事')
    expect(row.text()).toContain('codex ·')
    expect(row.text()).not.toContain('tokens')
    expect(row.text()).not.toContain('shared')
    expect(timeline()).toContain('帮我看下目录')
    expect(timeline()).toContain('上下文已重置')
    expect(timeline()).toContain('看完了。')
    expect(timeline()).toContain('本轮 · ')
    // 会话头部统计：平均输出速率 + 缓存命中率（后端现算，没数不占位）。
    // 显式选中 th1：自动选中可能落在没有统计字段的 second 上。
    // fmtRate 口径：≥100 取整（384.8 → 385）。
    await pickSession('第一件事')
    expect(headMeta()).toContain('↓385 tok/s')
    expect(headMeta()).toContain('缓存命中 99.8%')
    expect(wrapper.find('[aria-label="复制回答正文"]').exists()).toBe(true)
  })

  it('头部一行说清目录语义：握手过且支持 → 扩展目录已下发', async () => {
    data.session = { th1: sessionOf('/home/u/proj', wsA.dirs, true) }
    await show()
    expect(headMeta()).toContain('codex · /home/u/proj') // 头部只留 agent + 主目录
    expect(headMeta()).not.toContain('proj-a ·')          // 工作区名收进悬停提示
    expect(headTitle()).toContain('+1 个扩展目录已下发')
  })

  it('agent 不支持 additionalDirectories 时明说其余目录不生效', async () => {
    data.session = { th1: sessionOf('/home/u/proj', wsA.dirs, false) }
    await show()
    expect(headTitle()).toContain('另 1 个目录不生效（本 agent 只认主目录）')
    expect(headTitle()).not.toContain('已下发')
    expect(headMeta()).not.toContain('目录') // 扩展目录的生效情况不再占正文
  })

  it('还没握手时不下结论（待确认）', async () => {
    data.session = { th1: sessionOf('/home/u/proj', wsA.dirs, null) }
    await show()
    expect(headTitle()).toContain('生效情况待 agent 握手确认')
  })

  it('只有一个目录时不出现「扩展」字样', async () => {
    data.workspaces = [{ id: 'ws1', name: 'solo', dirs: ['/home/u/only'] }]
    data.session = { th1: sessionOf('/home/u/only', ['/home/u/only'], true) }
    await show()
    expect(headTitle()).not.toContain('扩展目录')
  })

  it('agent 自报上下文时，composer 左组出现只读水位 chip，点开看 used/size', async () => {
    data.threads = [{ ...thread, contextUsed: 12000, contextSize: 30000 }]
    await show()
    const chip = wrapper.get('[aria-label="上下文使用情况"]')
    expect(chip.text()).toContain('40%')
    await chip.trigger('click')
    expect(wrapper.get('#agCtxPopover').text()).toContain('占用 12k / 窗口 30k tokens')
    // 只读：交接入口统一收到会话「⋯」菜单里，上下文弹层不再有任何动作键
    expect(wrapper.get('#agCtxPopover').text()).not.toContain('总结并新开')
    const acts = wrapper.findAll('#agCtxPopover button').map(b => b.text())
    expect(acts.filter(t => /压缩|清除|总结|交接/.test(t))).toHaveLength(0)
    // 只剩目标入口（新功能）：上下文本身仍然只读
    expect(acts).toEqual(['设定目标…'])
  })

  // 交接入口只在会话「⋯」菜单里（上下文弹层不再做），agent 不报上下文也能用。
  it('会话菜单里总结并新开：建续会话、选中并带交接说明', async () => {
    data.threads = [{ ...thread, contextUsed: 24000, contextSize: 30000 }]
    await show()
    const dlg = await openHandoffDialog('第一件事')
    await dlg.findAll('button').find(b => b.text() === '总结并新开').trigger('click')
    await flushPromises()
    await flushPromises()
    expect(api).toHaveBeenCalledWith('POST', '/api/acp/threads/th1/handoff', { agent: 'codex' })
    expect(wrapper.get('.ag-head-txt b').text()).toContain('续')
    expect(wrapper.text()).toContain('已从上一个会话交接上下文')
  })

  it('agent 未上报上下文时不显示水位 chip', async () => {
    await show()
    expect(wrapper.find('[aria-label="上下文使用情况"]').exists()).toBe(false)
  })

  it('agent 没报占用时只显示窗口，并明说未上报（Friday 不替它推算）', async () => {
    data.threads = [{ ...thread, contextUsed: 0, contextSize: 512000 }]
    await show()
    const chip = wrapper.get('[aria-label="上下文使用情况"]')
    expect(chip.text()).toContain('512k')
    expect(chip.text()).not.toContain('%')
    await chip.trigger('click')
    const pop = wrapper.get('#agCtxPopover').text()
    expect(pop).toContain('agent 未上报当前占用')
    // 没有占用数字，也不该出现任何估算标记
    expect(pop).not.toContain('≈')
  })

  it('本轮用量与窗口占用分两栏：用量显示这一轮送进模型的 tokens', async () => {
    data.threads = [{ ...thread, contextUsed: 12000, contextSize: 30000,
      turnUsage: { in: 8000, out: 500, cacheRead: 3000 } }]
    await show()
    await wrapper.get('[aria-label="上下文使用情况"]').trigger('click')
    const pop = wrapper.get('#agCtxPopover').text()
    expect(pop).toContain('占用 12k / 窗口 30k tokens')   // 窗口占用一栏
    expect(pop).toContain('最近一轮送进模型的 tokens')    // 本轮用量另一栏
    expect(pop).toContain('未命中缓存 8k')
    expect(pop).toContain('缓存命中 3k')
    expect(pop).toContain('输出 500')
  })

  it('只有本轮用量、没有窗口时也留得下 chip（不显示占用百分比）', async () => {
    data.threads = [{ ...thread, contextUsed: 0, contextSize: 0,
      turnUsage: { in: 8000, out: 500 } }]
    await show()
    const chip = wrapper.get('[aria-label="上下文使用情况"]')
    expect(chip.exists()).toBe(true)
    expect(chip.text()).not.toContain('%')
    await chip.trigger('click')
    expect(wrapper.get('#agCtxPopover').text()).toContain('窗口未知')
  })

  it('输入框挂载为可用的 ChatComposer（textarea，可输入）', async () => {
    await show()
    const ta = wrapper.get('[aria-label="智能体输入"]')
    expect(ta.element.tagName).toBe('TEXTAREA')
    await ta.setValue('看一下目录')
    expect(ta.element.value).toBe('看一下目录')
  })

  it('中断/不可用才在标题后标一格，正常态没有任何圆点或标记', async () => {
    data.threads = [{ ...copy(thread), state: 'interrupted' }]
    await show()
    expect(wrapper.text()).toContain('上次会话被中断')
    expect(wrapper.get('.ag-item .ag-state').text()).toBe('已中断')
    wrapper.unmount()
    data.threads = [{ ...copy(thread), state: 'idle' }]
    wrapper = mount(WorkspaceView, { global: { stubs: { teleport: true } } })
    await flushPromises()
    expect(wrapper.find('.ag-item .ag-state').exists()).toBe(false)
    expect(wrapper.find('.ag-dot').exists()).toBe(false)
  })
})

describe('工作区：新建、目录增删、改名、删除', () => {
  it('未开启功能时显示引导并深链设置', async () => {
    data = { workspaces: [], threads: [], acp: { enabled: false, agents: [] } }
    await show()
    expect(wrapper.text()).toContain('智能体功能未开启')
    const go = wrapper.findAll('button').find(b => b.text() === '去设置')
    await go.trigger('click')
    expect(store.settingsSection).toBe('agent')
    expect(store.settingsOpen).toBe(true)
  })

  it('没有工作区时明确说「还没有工作区」，并给新建入口', async () => {
    data = { workspaces: [], threads: [], acp: config }
    await show()
    expect(wrapper.text()).toContain('还没有工作区')
    expect(wrapper.text()).not.toContain('正在加载')
    await wrapper.findAll('button').find(b => b.text() === '新建工作区').trigger('click')
    expect(wrapper.get('[aria-label="工作区名字"]').exists()).toBe(true)
  })

  it('新建工作区：预填 agent 配置的默认目录，提交 POST /api/acp/workspaces 并摊开新建会话表单', async () => {
    await show()
    await wrapper.get('[aria-label="新建工作区"]').trigger('click')
    expect(wrapper.text()).toContain('/home/u/proj') // 预填自 agent 的默认目录
    const name = wrapper.get('[aria-label="工作区名字"]')
    await name.setValue('notes')
    api.mockClear()
    await wrapper.findAll('button').find(b => b.text() === '创建').trigger('click')
    await flushPromises()
    expect(api).toHaveBeenCalledWith('POST', '/api/acp/workspaces', { name: 'notes', dirs: ['/home/u/proj'] })
    // 建完直接进下一步：新建会话弹窗在新技术区里弹出，agent 默认选中第一个
    expect(wrapper.get('.ws-item.active').text()).toContain('notes')
    expect(selectedText('选择智能体')).toBe('codex')
  })

  it('新建工作区：目录一个都不给也能创建（后端回退临时工作区目录）', async () => {
    data = { workspaces: [], threads: [], acp: { ...config, agents: [{ name: 'codex', command: 'npx', enabled: true }] }, caps: {}, session: {} }
    await show()
    await wrapper.get('[aria-label="新建工作区"]').trigger('click')
    expect(wrapper.text()).toContain('都不填则用临时工作区目录')
    await wrapper.findAll('button').find(b => b.text() === '创建').trigger('click')
    await flushPromises()
    expect(api).toHaveBeenCalledWith('POST', '/api/acp/workspaces', { name: '', dirs: [] })
    expect(toast).toHaveBeenCalledWith('已创建工作区，选个 agent 就能开聊')
    // 回退出来的目录照样能用：新建会话弹窗里写明它当主目录（完整路径在 title 里）
    const hint = wrapper.get('.ws-dlg-hint')
    expect(hint.text()).toContain('ws1')
    expect(hint.attributes('title')).toBe('/home/u/data/acp-sessions/ws1')
  })

  it('目录选择器：逐层浏览、上一级、路径栏直达，选中后追加进新建表单', async () => {
    dirPages[''] = { path: '/home/u', parent: '/home', dirs: [{ name: 'proj', path: '/home/u/proj' }, { name: 'ref', path: '/home/u/ref' }] }
    dirPages['/home/u/ref'] = { path: '/home/u/ref', parent: '/home/u', dirs: [] }
    data = { workspaces: [], threads: [], acp: { ...config, agents: [{ name: 'codex', command: 'npx', enabled: true }] } }
    await show()
    await wrapper.get('[aria-label="新建工作区"]').trigger('click')
    await wrapper.findAll('button').find(b => b.text().includes('添加源文件夹')).trigger('click')
    await flushPromises()
    expect(wrapper.text()).toContain('选择工作目录')
    // 点进 ref，再上一级回 /home/u，用路径栏直达 /home/u/ref 后确认
    await wrapper.findAll('.ag-dirlist button').find(b => b.text() === 'ref').trigger('click')
    await flushPromises()
    expect(wrapper.get('.ag-dir-cur').text()).toBe('/home/u/ref')
    await wrapper.get('[aria-label="上一级"]').trigger('click')
    await flushPromises()
    const bar = wrapper.get('[aria-label="目录路径"]')
    await bar.setValue('/home/u/ref')
    await bar.trigger('keydown.enter')
    await flushPromises()
    await wrapper.findAll('button').find(b => b.text() === '使用此目录').trigger('click')
    // 追加进表单（不是覆盖）：目录行只露名字，完整路径在 title
    const rows = wrapper.findAll('.ws-dir')
    expect(rows.map(r => r.get('.ws-dir-txt').text())).toEqual(['ref'])
    expect(rows[0].get('.ws-dir-txt').attributes('title')).toBe('/home/u/ref')
    expect(rows[0].find('.ws-tag').exists()).toBe(true)
    await wrapper.findAll('button').find(b => b.text() === '创建').trigger('click')
    await flushPromises()
    expect(api).toHaveBeenCalledWith('POST', '/api/acp/workspaces',
      { name: '', dirs: ['/home/u/ref'] })
  })

  it('「编辑工作区」弹窗里改名字与源文件夹，点保存才落后端', async () => {
    dirPages['/home/u/proj'] = { path: '/home/u/proj', parent: '/home/u',
      dirs: [{ name: 'ref', path: '/home/u/proj/ref' }] }
    dirPages['/home/u/proj/ref'] = { path: '/home/u/proj/ref', parent: '/home/u/proj', dirs: [] }
    await show()
    const dlg = await openDialog('proj-a')
    expect(dlg.text()).toContain('编辑工作区')
    // 弹窗里才铺完整路径，主目录带「主」标、其余可「设为主」
    const rows = dlg.findAll('.ws-dir')
    expect(rows.map(r => r.get('.ws-dir-txt').text())).toEqual(['/home/u/proj', '/home/u/shared'])
    expect(rows[0].find('.ws-tag').exists()).toBe(true)
    expect(rows[1].find('.ws-link').text()).toContain('设为主')

    api.mockClear()
    // 改名 + 移掉一个 + 加一个 + 换主目录：全在弹窗里暂存
    await dlg.get('[aria-label="工作区名字"]').setValue('改过的名字')
    await pickOption('默认审批档位', '只读')
    await rows[1].get('[aria-label="从工作区移出 /home/u/shared"]').trigger('click')
    await dlg.findAll('button').find(b => b.text().includes('添加源文件夹')).trigger('click')
    await flushPromises()
    await wrapper.findAll('.ag-dirlist button').find(b => b.text() === 'ref').trigger('click')
    await flushPromises()
    await wrapper.findAll('button').find(b => b.text() === '使用此目录').trigger('click')
    await flushPromises()
    await wrapper.get('[aria-label="设为主目录 /home/u/proj/ref"]').trigger('click')
    const writes = api.mock.calls.filter(([m]) => m !== 'GET')
    expect(writes).toEqual([]) // 没点保存之前一个写请求都不该发
    await wrapper.get('[aria-label="保存"]').trigger('click')
    await flushPromises()
    expect(api).toHaveBeenCalledWith('DELETE',
      '/api/acp/workspaces/ws1/dirs?path=' + encodeURIComponent('/home/u/shared'))
    expect(api).toHaveBeenCalledWith('POST', '/api/acp/workspaces/ws1/dirs', { path: '/home/u/proj/ref' })
    expect(api).toHaveBeenCalledWith('POST', '/api/acp/workspaces/ws1',
      { name: '改过的名字', primaryPath: '/home/u/proj/ref', policy: 'readonly' })
    expect(wrapper.text()).toContain('改过的名字')
    expect(data.workspaces[0].dirs[0]).toBe('/home/u/proj/ref')
    expect(data.workspaces[0].policy).toBe('readonly')
  })

  it('取消弹窗就放弃这次编辑；已经在列表里的文件夹不重复加', async () => {
    await show()
    const dlg = await openDialog('proj-a')
    await dlg.get('[aria-label="工作区名字"]').setValue('白改的名字')
    await dlg.findAll('.ws-dir')[1].get('[aria-label="从工作区移出 /home/u/shared"]').trigger('click')
    api.mockClear()
    await dlg.get('[aria-label="关闭编辑工作区"]').trigger('click')
    await flushPromises()
    expect(api).not.toHaveBeenCalled()
    expect(wrapper.text()).toContain('proj-a')
    expect(data.workspaces[0].dirs).toHaveLength(2)

    // 弹窗里选一个已在列表里的文件夹：提示而不是塞出重复项
    await (async () => {
      const d = await openDialog('proj-a')
      await d.findAll('button').find(b => b.text().includes('添加源文件夹')).trigger('click')
      await flushPromises()
      await wrapper.findAll('button').find(b => b.text() === '使用此目录').trigger('click')
      await flushPromises()
    })()
    expect(toast).toHaveBeenCalledWith('这个文件夹已经在工作区里')
    expect(wrapper.findAll('.ws-dir')).toHaveLength(2)
  })

  it('弹窗里清空源文件夹时挡住保存并说清原因（不必等后端报错）', async () => {
    await show()
    await openDialog('proj-a')
    await wrapper.get('[aria-label="从工作区移出 /home/u/proj"]').trigger('click')
    await wrapper.get('[aria-label="从工作区移出 /home/u/shared"]').trigger('click')
    await flushPromises()
    expect(wrapper.get('[role="dialog"]').text()).toContain('至少留一个源文件夹')
    expect(wrapper.get('[aria-label="保存"]').element.disabled).toBe(true)
  })

  it('加完文件夹，会话头部的扩展根数字立刻跟上', async () => {
    data.session = { th1: sessionOf('/home/u/proj', wsA.dirs, true) }
    dirPages['/home/u/proj'] = { path: '/home/u/proj', parent: '/home/u',
      dirs: [{ name: 'ref', path: '/home/u/proj/ref' }] }
    dirPages['/home/u/proj/ref'] = { path: '/home/u/proj/ref', parent: '/home/u/proj', dirs: [] }
    await show()
    expect(headTitle()).toContain('+1 个扩展目录已下发')
    const dlg = await openDialog('proj-a')
    await dlg.findAll('button').find(b => b.text().includes('添加源文件夹')).trigger('click')
    await flushPromises()
    await wrapper.findAll('.ag-dirlist button').find(b => b.text() === 'ref').trigger('click')
    await flushPromises()
    expect(wrapper.get('.ag-dir-cur').text()).toBe('/home/u/proj/ref')
    await wrapper.findAll('button').find(b => b.text() === '使用此目录').trigger('click')
    await flushPromises()
    expect(wrapper.findAll('[role="dialog"] .ws-dir')).toHaveLength(3)
    await wrapper.get('[aria-label="保存"]').trigger('click')
    await flushPromises()
    expect(headTitle()).toContain('+2 个扩展目录已下发')
  })

  it('文件夹被删掉时组头标「缺N」，弹窗里那一行写「已不存在」', async () => {
    data.workspaces[0] = { ...data.workspaces[0], missingDirs: ['/home/u/shared'] }
    await show()
    expect(headOf('proj-a').text()).toContain('缺1')
    expect(wrapper.find('.ws-missing').exists()).toBe(false) // 列表里不铺，所以也不在这里啰嗦
    const dlg = await openDialog('proj-a')
    expect(dlg.get('.ws-dir.missing').text()).toContain('已不存在')
    expect(dlg.get('.ws-dir.missing').text()).toContain('/home/u/shared')
  })

  it('删除工作区先弹确认，确认后连会话一起删并断掉在跑的流', async () => {
    await show()
    const turn = await startTurn('跑着删', 'th1')
    await openMenu('proj-a')
    await flushPromises()
    const del = wrapper.get('[aria-label="删除工作区 proj-a"]')
    expect(del.text()).toContain('删除工作区')
    await del.trigger('click')
    await flushPromises()
    expect(wrapper.find('.ws-menu').exists()).toBe(false) // 菜单让位给确认弹窗
    expect(api).not.toHaveBeenCalledWith('DELETE', '/api/acp/workspaces/ws1')
    const dlg = wrapper.get('[aria-label="删除工作区确认"]')
    expect(dlg.text()).toContain('「proj-a」')
    expect(dlg.text()).toContain('会话记录')
    expect(dlg.text()).toContain('磁盘上的文件夹不动')
    await dlg.get('[aria-label="确认删除"]').trigger('click')
    await flushPromises()
    expect(api).toHaveBeenCalledWith('DELETE', '/api/acp/workspaces/ws1')
    expect(wrapper.text()).toContain('还没有工作区')
    // 工作区连带会话一起没了：它那条流的落点也没了，事件再进来不落地
    turn.push({ type: 'delta', delta: '不该出现的半截' })
    await flushPromises()
    expect(wrapper.text()).not.toContain('不该出现的半截')
  })
})

describe('会话：在工作区里创建与删除', () => {
  it('新建会话弹窗：选 agent、可预设标题（留空自动命名），主目录用第一个源文件夹', async () => {
    data.workspaces = [{ id: 'ws1', name: 'solo', dirs: ['/home/u/only'] }]
    data.threads = []
    await show()
    await newSession('solo')
    expect(wrapper.get('.ws-dlg-hint').text()).toContain('only')
    expect(wrapper.find('[aria-label="选择主目录"]').exists()).toBe(false) // 没有主目录下拉
    expect(wrapper.get('[aria-label="会话标题"]').exists()).toBe(true)     // 标题可预设
    api.mockClear()
    await wrapper.get('[aria-label="会话标题"]').setValue('  我的新会话  ')
    await wrapper.findAll('button').find(b => b.text() === '创建会话').trigger('click')
    await flushPromises()
    expect(api).toHaveBeenCalledWith('POST', '/api/acp/threads', { workspaceId: 'ws1', agent: 'codex', title: '我的新会话' })
    // 弹窗随创建关闭，标题不残留到下一次
    expect(wrapper.find('[aria-label="会话标题"]').exists()).toBe(false)
  })

  it('多源文件夹的工作区也不弹主目录选择：提示写着用第一个，换主目录去编辑弹窗', async () => {
    data.threads = []
    await show()
    await newSession('proj-a')
    expect(wrapper.find('[aria-label="选择主目录"]').exists()).toBe(false)
    expect(wrapper.get('.ws-dlg-hint').text()).toContain('proj')
    await pickOption('选择智能体', 'opencode')
    api.mockClear()
    await wrapper.findAll('button').find(b => b.text() === '创建会话').trigger('click')
    await flushPromises()
    expect(api).toHaveBeenCalledWith('POST', '/api/acp/threads', { workspaceId: 'ws1', agent: 'opencode', title: '' })
    expect(wrapper.get('.ag-head-txt b').text()).toBe('新会话') // 建好即进对话页，标题等首轮
  })

  it('新建会话会说明沿用了上次这台 agent 的哪几项选择', async () => {
    inheritChoices = { model: 'builtin/b', thought_level: 'high' }
    await show()
    await newSession('proj-a')
    await wrapper.findAll('button').find(b => b.text() === '创建会话').trigger('click')
    await flushPromises()
    expect(toast).toHaveBeenCalledWith('已创建会话，沿用上次这台智能体的模型、思考强度')
  })

  it('没有可沿用的选择时提示照旧说"正在启动 agent"', async () => {
    await show()
    await newSession('proj-a')
    await wrapper.findAll('button').find(b => b.text() === '创建会话').trigger('click')
    await flushPromises()
    expect(toast).toHaveBeenCalledWith('已创建会话，正在启动 agent（就绪后即可切模型/思考强度）')
  })

  it('新建会话只留组头一个入口：按钮是开关，列出会话的底部不再有第二个按钮', async () => {
    await show()
    expect(wrapper.find('.ws-body .primary-act').exists()).toBe(false)
    expect(wrapper.findAll('button').filter(b => b.text() === '新建会话')).toHaveLength(0)
    const plus = wrapper.get('[aria-label="在 proj-a 新建会话"]')
    await plus.trigger('click')
    await flushPromises()
    expect(wrapper.get('[aria-label="选择智能体"]').exists()).toBe(true) // 表单摊开
    expect(plus.classes()).toContain('active')
    await plus.trigger('click')                                          // 再点一次收起
    await flushPromises()
    expect(wrapper.find('[aria-label="选择智能体"]').exists()).toBe(false)
  })

  it('没发过消息的会话在列表里叫「新会话」，不是空白也不是（未命名）', async () => {
    data.threads = [{ ...copy(thread), title: '' }]
    await show()
    expect(wrapper.get('.ag-item').text()).toContain('新会话')
    expect(wrapper.get('.ag-head-txt b').text()).toBe('新会话')
  })

  it('停用的 agent 不能选（下拉里标出来且 disabled）', async () => {
    data.acp = { ...config, agents: [{ name: 'codex', command: 'npx', enabled: false }] }
    data.threads = []
    await show()
    await newSession('proj-a')
    const box = selectBox('选择智能体')
    const opt = (await openOptions('选择智能体')).get('.selbox-opt')
    expect(opt.text()).toContain('已停用')
    expect(opt.element.disabled).toBe(true)
    // 真的点下去也不改变选中值：创建会话仍然是禁用态
    // （VTU 的 trigger 会跳过 disabled 元素，这里手动派发事件才测得到组件里的挡门）
    opt.element.dispatchEvent(new window.MouseEvent('click', { bubbles: true }))
    await flushPromises()
    expect(box.props('modelValue')).toBe('')
    expect(wrapper.get('[aria-label="创建会话"]').element.disabled).toBe(true)
  })

  it('头部速率两态：回答中实时 tok/s，结束回落会话平均', async () => {
    await show()
    await pickSession('第一件事')
    const held = await startTurn('看看速度')
    held.push({ delta: '你好呀，' })
    await new Promise(r => setTimeout(r, 350)) // feedRate 窗口要攒 ≥300ms 才出数
    held.push({ delta: '这是第二段' })
    await flushPromises()
    expect(headMeta()).toMatch(/↓\d+(\.\d+)? tok\/s/) // 实时值（估算，具体数不定）
    held.close()
    await flushPromises()
    expect(headMeta()).toContain('↓385 tok/s') // 空闲回落会话平均（fixture 384.8 → 取整）
    expect(headMeta()).toContain('缓存命中 99.8%')
  })

  it('回答中暂无可估算速率时回落到会话平均，不整段消失', async () => {
    await show()
    await pickSession('第一件事')
    const held = await startTurn('看看速度')
    await flushPromises()
    // 还没吐字（思考/工具调用阶段）：实时值为 0，应显示会话平均而不是空一截
    expect(headMeta()).toContain('↓385 tok/s')
    held.push({ delta: '开始写' })
    await flushPromises()
    expect(headMeta()).toMatch(/↓\d+(\.\d+)? tok\/s/)
    held.close()
    await flushPromises()
  })

  it('双击会话标题弹窗改名：回车提交，列表与头部一起换；留空回到新会话', async () => {
    await show()
    const title = wrapper.get('.ag-item .ag-title span')
    await title.trigger('dblclick')
    const input = wrapper.get('[aria-label="重命名会话"] [aria-label="会话标题"]')
    expect(input.element.value).toBe('第一件事')
    await input.setValue('  换个   名字 ')
    await input.trigger('keydown.enter')
    await flushPromises()
    expect(wrapper.find('[aria-label="重命名会话"]').exists()).toBe(false) // 提交后关窗
    // 改名之后紧跟一次列表刷新（GET），所以按"改名请求"过滤后再断言，别被最后一次 GET 骗了
    const titlePosts = () => api.mock.calls
      .filter(([m, u]) => m === 'POST' && u === '/api/acp/threads/th1')
      .map(([, , body]) => body.title)
    expect(titlePosts()).toEqual(['换个   名字'])
    expect(wrapper.get('.ag-item').text()).toContain('换个 名字')
    expect(wrapper.get('.ag-head-txt b').text()).toBe('换个 名字')

    // 清空 = 回到自动：行上显示「新会话」，请求里传空串
    await wrapper.get('.ag-item .ag-title span').trigger('dblclick')
    const again = wrapper.get('[aria-label="重命名会话"] [aria-label="会话标题"]')
    await again.setValue('')
    await again.trigger('keydown.enter')
    await flushPromises()
    expect(titlePosts()).toEqual(['换个   名字', ''])
    expect(wrapper.get('.ag-item').text()).toContain('新会话')
  })

  it('重命名弹窗按 Esc 关闭：放弃输入，不发请求', async () => {
    await show()
    api.mockClear()
    await wrapper.get('.ag-item .ag-title span').trigger('dblclick')
    await wrapper.get('[aria-label="重命名会话"] [aria-label="会话标题"]').setValue('不要了')
    await wrapper.get('[aria-label="重命名会话"]').trigger('keydown.esc')
    await flushPromises()
    expect(wrapper.find('[aria-label="重命名会话"]').exists()).toBe(false)
    expect(api).not.toHaveBeenCalledWith('POST', '/api/acp/threads/th1', expect.anything())
  })

  it('菜单里的「重命名」打开同一个弹窗', async () => {
    await show()
    const menu = await openThreadMenu('第一件事')
    await menu.get('[aria-label="重命名 第一件事"]').trigger('click')
    await flushPromises()
    expect(wrapper.get('[aria-label="重命名会话"] [aria-label="会话标题"]').element.value).toBe('第一件事')
    expect(wrapper.find('.ag-menu-wrap .ws-menu').exists()).toBe(false) // 进编辑就收起菜单
  })

  // minimax 这类 agent 不上报上下文：上下文 chip 不渲染，交接入口必须在「⋯」里可达。
  it('菜单里的「交给其他智能体」打开交接弹窗，确认后按会话 id 建续会话', async () => {
    await show()
    api.mockClear()
    const menu = await openThreadMenu('第一件事')
    await menu.get('[aria-label="把 第一件事 交给其他智能体"]').trigger('click')
    await flushPromises()
    const dlg = wrapper.get('[aria-label="交给其他智能体"]')
    expect(dlg.text()).toContain('原会话保留不动')
    // 菜单让位给弹窗
    expect(wrapper.find('.ag-menu-wrap .ws-menu').exists()).toBe(false)
    await dlg.get('[aria-label="总结并新开"]').trigger('click')
    await flushPromises()
    expect(api).toHaveBeenCalledWith('POST', '/api/acp/threads/th1/handoff', { agent: 'codex' })
  })

  it('会话行「…」里删除先弹确认：取消不删，确认后才从工作区消失', async () => {
    await show()
    api.mockClear()
    const menu = await openThreadMenu('第一件事')
    await menu.get('[aria-label="删除 第一件事"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('.ag-menu-wrap .ws-menu').exists()).toBe(false) // 菜单让位给确认弹窗
    const dlg = wrapper.get('[aria-label="删除会话确认"]')
    expect(dlg.text()).toContain('「第一件事」')
    expect(dlg.text()).toContain('磁盘上的文件不动')
    expect(api).not.toHaveBeenCalledWith('DELETE', '/api/acp/threads/th1')
    await dlg.get('[aria-label="取消删除"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[aria-label="删除会话确认"]').exists()).toBe(false)
    expect(api).not.toHaveBeenCalledWith('DELETE', '/api/acp/threads/th1')

    const again = await openThreadMenu('第一件事')
    await again.get('[aria-label="删除 第一件事"]').trigger('click')
    await flushPromises()
    await wrapper.get('[aria-label="删除会话确认"] [aria-label="确认删除"]').trigger('click')
    await flushPromises()
    expect(api).toHaveBeenCalledWith('DELETE', '/api/acp/threads/th1')
    expect(wrapper.text()).toContain('这个工作区还没有会话')
  })

  it('删除弹窗支持回车确认、Esc 取消', async () => {
    await show()
    api.mockClear()
    const menu = await openThreadMenu('第一件事')
    await menu.get('[aria-label="删除 第一件事"]').trigger('click')
    await flushPromises()
    await wrapper.get('[aria-label="删除会话确认"]').trigger('keydown.esc')
    await flushPromises()
    expect(wrapper.find('[aria-label="删除会话确认"]').exists()).toBe(false)
    expect(api).not.toHaveBeenCalledWith('DELETE', '/api/acp/threads/th1')

    const again = await openThreadMenu('第一件事')
    await again.get('[aria-label="删除 第一件事"]').trigger('click')
    await flushPromises()
    await wrapper.get('[aria-label="删除会话确认"]').trigger('keydown.enter')
    await flushPromises()
    expect(api).toHaveBeenCalledWith('DELETE', '/api/acp/threads/th1')
  })

  it('多选删除：从工作区菜单进入，点行是勾选（不再切会话），确认后批量删并退出多选', async () => {
    data.threads = [copy(thread), copy(second)]
    await show()
    // 入口在该工作区的「…」菜单里：多选只作用于这一组
    const menu = await openMenu('proj-a')
    await menu.get('[aria-label="多选删除 proj-a 的会话"]').trigger('click')
    await flushPromises()
    // 勾选两条：行点击是勾选，单删入口收起来防误触
    for (const title of ['第一件事', '第二件事']) {
      await wrapper.findAll('.ag-item').find(i => i.text().includes(title)).trigger('click')
    }
    await flushPromises()
    expect(wrapper.get('[aria-label="批量删除 proj-a 的会话"]').text()).toContain('已选 2 条')
    expect(wrapper.find('[aria-label="删除 第一件事"]').exists()).toBe(false)
    // 确认弹窗说清影响几条，确认后带着全部 id 落后端
    await wrapper.get('[aria-label="删除所选会话"]').trigger('click')
    await flushPromises()
    const dlg = wrapper.get('[aria-label="批量删除会话确认"]')
    expect(dlg.text()).toContain('2 条会话记录')
    await dlg.get('[aria-label="确认删除"]').trigger('click')
    await flushPromises()
    expect(api).toHaveBeenCalledWith('POST', '/api/acp/threads/batch-delete', { ids: ['th1', 'th2'] })
    const left = wrapper.findAll('.ag-item').map(i => i.text()).join()
    expect(left).not.toContain('第一件事')
    expect(left).not.toContain('第二件事')
    expect(wrapper.text()).toContain('这个工作区还没有会话')
    // 删完自动退出多选，操作条消失
    expect(wrapper.find('[aria-label="批量删除 proj-a 的会话"]').exists()).toBe(false)
  })

  it('多选删除只作用于所属工作区：全选不带上别组的会话', async () => {
    data.workspaces = [copy(wsA), { id: 'ws2', name: 'proj-b', dirs: ['/home/u/b'] }]
    data.threads = [copy(thread), copy(second), {
      id: 'th3', workspaceId: 'ws2', agent: 'codex', title: '别组的会话',
      state: 'idle', updatedAt: '2026-10-19T09:00:00Z', messages: [],
    }]
    await show()
    const menu = await openMenu('proj-a')
    await menu.get('[aria-label="多选删除 proj-a 的会话"]').trigger('click')
    await flushPromises()
    // 操作条只有 proj-a 那一条，别组不进多选态
    expect(wrapper.findAll('.ws-selbar').length).toBe(1)
    await wrapper.findAll('.ag-item').find(i => i.text().includes('第一件事')).trigger('click')
    await flushPromises()
    // 全选按组全量算：proj-a 有两条，别组的 th3 不在勾选里
    await wrapper.get('[aria-label="全选会话"]').trigger('click')
    await flushPromises()
    expect(wrapper.get('[aria-label="批量删除 proj-a 的会话"]').text()).toContain('已选 2 条')
    await wrapper.get('[aria-label="退出多选"]').trigger('click')
    await flushPromises()
    expect(api).not.toHaveBeenCalledWith('POST', '/api/acp/threads/batch-delete', expect.anything())
  })

  it('多选删除：全选勾上这一组的全部会话，取消退出并恢复行的打开行为', async () => {
    data.threads = [copy(thread), copy(second)]
    await show()
    const menu = await openMenu('proj-a')
    await menu.get('[aria-label="多选删除 proj-a 的会话"]').trigger('click')
    await flushPromises()
    await wrapper.get('[aria-label="全选会话"]').trigger('click')
    await flushPromises()
    expect(wrapper.get('[aria-label="批量删除 proj-a 的会话"]').text()).toContain('已选 2 条')
    // 一条没删就退出：勾选清空，行点击恢复成打开会话
    await wrapper.get('[aria-label="退出多选"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[aria-label="批量删除 proj-a 的会话"]').exists()).toBe(false)
    expect(api).not.toHaveBeenCalledWith('POST', '/api/acp/threads/batch-delete', expect.anything())
    await pickSession('第一件事')
    expect(wrapper.findAll('.ag-item.active').some(i => i.text().includes('第一件事'))).toBe(true)
  })

  // 重启后回放历史：投影里的时间线留档（思考/工具/正文）要还原成过程行与
  // 工具行，不能只剩一段纯正文——那是没有留档时的形态。
  it('历史回放：投影里的时间线留档渲染成过程行与工具行', async () => {
    const t = copy(thread)
    t.messages = [
      { role: 'user', text: '帮我看下目录' },
      { role: 'assistant', text: '看完了。', in: 10, out: 5, ms: 1200,
        blocks: [
          { kind: 'think', text: '思考：先看看目录' },
          { kind: 'tool', name: '运行 ls', text: 'execute', status: 'ok' },
          { kind: 'text', text: '看完了。' },
        ] },
    ]
    data.threads = [t]
    await show()
    await pickSession('第一件事')
    // 思考与工具被并成一个过程行，成员收在展开容器里
    expect(wrapper.find('.proc').exists()).toBe(true)
    expect(wrapper.get('.proc .tool-head').text()).toContain('思考')
    expect(wrapper.find('.proc-body .think').exists()).toBe(true)
    expect(wrapper.find('.proc-body .tool').exists()).toBe(true)
    expect(timeline()).toContain('看完了。')
  })

  it('历史回放：没有留档的旧会话照旧只显示正文', async () => {
    data.threads = [copy(thread)] // 这里的 assistant 消息没有 blocks 字段
    await show()
    await pickSession('第一件事')
    expect(wrapper.find('.proc').exists()).toBe(false)
    expect(timeline()).toContain('看完了。')
  })
})

describe('一轮进行中切换会话', () => {
  beforeEach(() => {
    data.threads = [copy(thread), copy(second)]
    store.view = 'agent'
  })
  afterEach(() => { store.view = 'chat' })

  it('切到别的会话不打断进行中的一轮，切回来还是那份实时缓冲', async () => {
    await show()
    const turn = await startTurn('先跑着', 'th1')
    const sock = esFor('th1')
    turn.push({ type: 'turn.start' })
    turn.push({ type: 'delta', delta: '写到一半' })
    await flushPromises()
    expect(timeline()).toContain('写到一半')

    await pickSession('第二件事')
    // 切走：旧会话还有一轮在跑，订阅**保留**——收尾事件收不到的话，
    // phase 永远停在 streaming，列表的「生成中」就再也不熄。
    expect(sock.closed).toBe(false)
    expect(wrapper.get('.ag-item.active').text()).toContain('第二件事')
    expect(timeline()).toContain('另一个回答')
    // 后台那轮在列表上标「执行中」（状态徽标只有一处，未读/生成中不再二选一）
    expect(wrapper.findAll('.ag-item .ss-badge.st-run')).toHaveLength(1)

    // 后台增量从原来那条连接进来，只进它自己的缓冲，不串到当前会话的时间线
    sock.push({ turnId: turn.turnId, type: 'delta', delta: '继续写' })
    await flushPromises()
    expect(timeline()).not.toContain('继续写')

    await pickSession('第一件事')
    // 切回来不需要重开连接：订阅一直没断，后台期间的增量已经在缓冲里
    expect(esFor('th1')).toBe(sock)
    expect(timeline()).toContain('写到一半')
    expect(timeline()).toContain('继续写')
    expect(wrapper.get('[aria-label="停止本轮"]').exists()).toBe(true) // 仍是进行中
    // 状态带只展示状态：执行中的停止键在输入框旁，状态带里不放操作
    const stBar = wrapper.get('.ag-statusbar')
    expect(stBar.text()).toContain('执行中')
    expect(stBar.findAll('button')).toHaveLength(0)
    expect(wrapper.findAll('.ag-item .ss-badge.st-run')).toHaveLength(1) // 正在看的也标出来，状态不因"在看"而隐藏
    turn.close()
  })

  it('后台那一轮收尾后：「生成中」熄掉，替它保留的订阅也退掉', async () => {
    await show()
    const turn = await startTurn('跑着别停', 'th1')
    const sock = esFor('th1')
    turn.push({ type: 'turn.start' })
    await flushPromises()
    await pickSession('第二件事')
    expect(sock.closed).toBe(false) // 在跑，订阅保留

    // 后台收尾：turn.end 到达 → phase 归位、徽标熄掉；th1 不是当前会话，订阅退掉
    // 服务端顺序是先把 state 归位再广播收尾帧（manager.sendTurn），照抄这个时序
    data.threads.find(t => t.id === 'th1').state = 'idle'
    turn.push({ type: 'turn.end', turn: { in: 10, out: 5 } })
    await flushPromises()
    expect(wrapper.findAll('.ag-item .ss-badge.st-run')).toHaveLength(0)
    expect(sock.closed).toBe(true)

    // 切回去：已归位，不再显示进行中
    await pickSession('第一件事')
    expect(wrapper.find('[aria-label="停止本轮"]').exists()).toBe(false)
  })

  it('折叠的工作区也显示里面有几个会话在生成', async () => {
    data.workspaces = [
      { id: 'ws1', name: 'proj-a', dirs: ['/home/u/proj'] },
      { id: 'ws2', name: 'notes', dirs: ['/home/u/notes'] },
    ]
    data.threads = [copy(thread), { ...copy(second), workspaceId: 'ws2', cwd: '/home/u/notes' }]
    await show()
    const held = await startTurn('跑起来') // 当前展开的是 th1 所属的 ws1
    expect(wrapper.get('.ag-item.active').text()).toContain('第一件事')

    await pickWs('notes') // 收起 ws1、展开 notes：折叠那行的徽标顶上来自代
    expect(wrapper.get('.ws-item.active').text()).toContain('notes')
    expect(headOf('proj-a').text()).toContain('1 执行中')
    expect(wrapper.get('.ag-item.active').text()).toContain('第二件事')
    held.close()
  })

  it('回答进行中接着输入：这条排进服务端队列，两端看到同一位次', async () => {
    data.threads = [copy(thread), copy(second)]
    await show()
    const turnA = await startTurn('第一件事在跑', 'th1')
    // 流式进行中：输入框仍可用，主键变成「加入队列」
    const ta = wrapper.get('[aria-label="智能体输入"]')
    expect(ta.element.disabled).toBe(false)
    await ta.setValue('排队一')
    await wrapper.get('[aria-label="加入队列"]').trigger('click')
    await flushPromises(); await flushPromises()
    // 提交照发：排队在服务端，不是本端攒着不发（一次运行、一次排队）
    expect(fetchMock).toHaveBeenCalledTimes(2)
    // 服务端回 202 + 位次：排队的提问**不进对话**（对话里只有正在跑的那条），
    // 只在底部队列面板里等位次——开跑时才出现在时间线上。
    expect(timeline()).not.toContain('排队中')
    expect(timeline()).not.toContain('排队一')
    // 队列条来自服务端队列（turn.queued 广播）：两端同一份
    expect(wrapper.findAll('.qrow')).toHaveLength(1)
    expect(wrapper.get('.qtext').text()).toBe('排队一')
    expect(wrapper.get('.qbar-head').text()).toContain('1 条排队中')

    // 本轮结束：服务端把排队的这条开跑（前端不用重发）
    turnA.close()
    await flushPromises(); await flushPromises()
    expect(fetchMock).toHaveBeenCalledTimes(2)      // 开跑走服务端，不经前端提交
    expect(wrapper.find('.qbar').exists()).toBe(false) // 队首开跑 → 移出队列条
    expect(timeline()).toContain('排队一')
    expect(timeline()).not.toContain('排队中 · 第 1 位')
  })

  // 闪念笔记 2026-12-10：草稿本地暂存——前端态被销毁重建后，正在打的字要回来。
  it('草稿本地暂存：销毁重建后自动恢复，输入即时落盘', async () => {
    localStorage.setItem('acp-draft-th1', '历史草稿')
    data.threads = [copy(thread)]
    await show()
    await pickSession('第一件事')
    const ta = wrapper.get('[aria-label="智能体输入"]')
    expect(ta.element.value).toBe('历史草稿')
    await ta.setValue('新内容')
    await new Promise(r => setTimeout(r, 400)) // 越过节流窗口
    expect(localStorage.getItem('acp-draft-th1')).toBe('新内容')
    // 删除会话连暂存一起清
    const menu = await openThreadMenu('第一件事')
    await menu.get('[aria-label="删除 第一件事"]').trigger('click')
    await flushPromises()
    const dlg = wrapper.get('[aria-label="删除会话确认"]')
    await dlg.get('[aria-label="确认删除"]').trigger('click')
    await flushPromises()
    expect(localStorage.getItem('acp-draft-th1')).toBe(null)
  })

  // 目标模式：状态卡（上下文弹层）与头部 pill，控制走 /goal 接口。
  it('goal 状态卡：事件驱动更新、按钮走 /goal 接口', async () => {
    data.threads = [{ ...thread, goal: { objective: '把测试跑绿', status: 'active',
      tokenBudget: 120000, tokensUsed: 15000, maxRounds: 8, rounds: 3 } }]
    await show()
    await pickSession('第一件事')
    // 头部 pill（运行中才亮）
    expect(wrapper.get('.goal-pill').text()).toContain('3/8')
    await wrapper.get('.goal-pill').trigger('click')
    const pop = wrapper.get('#agCtxPopover')
    expect(pop.text()).toContain('把测试跑绿')
    expect(pop.text()).toContain('运行中')
    expect(pop.text()).toContain('15k / 120k tokens')  // tokensUsed
    api.mockClear()
    await pop.findAll('button').find(b => b.text() === '暂停').trigger('click')
    await flushPromises()
    expect(api).toHaveBeenCalledWith('POST', '/api/acp/threads/th1/goal', { action: 'pause' })
    // 服务端回 paused → pill 熄灭
    expect(wrapper.find('.goal-pill').exists()).toBe(false)
  })

  it('goal 事件：thread.goal.updated 驱动状态与 pill，null 即清除', async () => {
    data.threads = [copy(thread)]
    await show()
    await pickSession('第一件事')
    expect(wrapper.find('.goal-pill').exists()).toBe(false)
    pushTurn('th1', '', { type: 'thread.goal.updated', goal: { objective: 'x', status: 'active', rounds: 1, maxRounds: 8 } })
    await flushPromises()
    expect(wrapper.get('.goal-pill').text()).toContain('1/8')
    pushTurn('th1', '', { type: 'thread.goal.updated', goal: null })
    await flushPromises()
    expect(wrapper.find('.goal-pill').exists()).toBe(false)
  })

  it('撤掉排队项：走服务端接口，两端同时生效', async () => {
    await show()
    const turnA = await startTurn('正在跑的', 'th1')
    await wrapper.get('[aria-label="智能体输入"]').setValue('不要这条')
    await wrapper.get('[aria-label="加入队列"]').trigger('click')
    await flushPromises(); await flushPromises()
    expect(wrapper.findAll('.qrow')).toHaveLength(1)
    await wrapper.findAll('.qrow')[0].get('[aria-label="撤掉这条"]').trigger('click')
    await flushPromises(); await flushPromises()
    expect(api).toHaveBeenCalledWith('POST', '/api/acp/threads/th1/queue/cancel',
      expect.objectContaining({ turnId: expect.any(String) }))
    expect(wrapper.find('.qbar').exists()).toBe(false)
    // 撤掉的那条不会被服务端跑起来
    turnA.close()
    await flushPromises(); await flushPromises()
    expect(fetchMock).toHaveBeenCalledTimes(2)
  })

  it('暂停与继续队列：服务端状态，两端同步', async () => {
    await show()
    const turnA = await startTurn('正在跑的', 'th1')
    await wrapper.get('[aria-label="智能体输入"]').setValue('排队的')
    await wrapper.get('[aria-label="加入队列"]').trigger('click')
    await flushPromises(); await flushPromises()
    await wrapper.get('[aria-label="暂停发送队列"]').trigger('click')
    await flushPromises()
    expect(api).toHaveBeenCalledWith('POST', '/api/acp/threads/th1/queue/pause', { paused: true })
    expect(wrapper.get('.qbar-head').text()).toContain('已暂停')
    // 暂停中：本轮跑完，服务端不放队首
    turnA.close()
    await flushPromises(); await flushPromises()
    expect(wrapper.findAll('.qrow')).toHaveLength(1)
    // 继续：服务端接手放出去
    await wrapper.get('[aria-label="继续发送队列"]').trigger('click')
    await flushPromises(); await flushPromises()
    expect(api).toHaveBeenCalledWith('POST', '/api/acp/threads/th1/queue/pause', { paused: false })
  })

  it('取回编辑：撤掉服务端那条，文本回到输入框', async () => {
    await show()
    await startTurn('正在跑的', 'th1')
    await wrapper.get('[aria-label="智能体输入"]').setValue('改一改再发')
    await wrapper.get('[aria-label="加入队列"]').trigger('click')
    await flushPromises(); await flushPromises()
    await wrapper.findAll('.qrow')[0].get('[aria-label="取回这条"]').trigger('click')
    await flushPromises(); await flushPromises()
    expect(wrapper.get('[aria-label="智能体输入"]').element.value).toBe('改一改再发')
    expect(wrapper.findAll('.qrow')).toHaveLength(0)
  })

  it('提到队首：服务端重排，位次跟着变', async () => {
    await show()
    await startTurn('正在跑的', 'th1')
    await wrapper.get('[aria-label="智能体输入"]').setValue('排第一的')
    await wrapper.get('[aria-label="加入队列"]').trigger('click')
    await flushPromises(); await flushPromises()
    // 排完第一条，界面还得是「正在回答」：主键继续是「加入队列」，停止键还在
    // （排队的提交不能把在跑的那一轮的状态一起收掉）
    expect(wrapper.find('[aria-label="加入队列"]').exists()).toBe(true)
    expect(wrapper.find('[aria-label="停止本轮"]').exists()).toBe(true)
    await wrapper.get('[aria-label="智能体输入"]').setValue('要提到队首的')
    await wrapper.get('[aria-label="加入队列"]').trigger('click')
    await flushPromises(); await flushPromises()
    const rows = wrapper.findAll('.qrow')
    expect(rows).toHaveLength(2)
    expect(rows[0].get('.qtext').text()).toBe('排第一的')
    // 队首那条不用再提：按钮是禁用的
    expect(rows[0].get('[aria-label="把这条提到队首"]').element.disabled).toBe(true)
    expect(rows[1].get('[aria-label="把这条提到队首"]').element.disabled).toBe(false)

    // 把第 2 条提到队首：挪位次走服务端
    await rows[1].get('[aria-label="把这条提到队首"]').trigger('click')
    await flushPromises(); await flushPromises()
    expect(api).toHaveBeenCalledWith('POST', '/api/acp/threads/th1/queue/move',
      expect.objectContaining({ position: 1 }))
    const after = wrapper.findAll('.qrow')
    expect(after[0].get('.qtext').text()).toBe('要提到队首的')
    expect(after[1].get('.qtext').text()).toBe('排第一的')
  })

  it('行内编辑：就地改内容，改完存回服务端', async () => {
    await show()
    await startTurn('正在跑的', 'th1')
    await wrapper.get('[aria-label="智能体输入"]').setValue('写错了')
    await wrapper.get('[aria-label="加入队列"]').trigger('click')
    await flushPromises(); await flushPromises()

    // 点「编辑」：这一行摊成输入框
    await wrapper.findAll('.qrow')[0].get('[aria-label="编辑这条"]').trigger('click')
    await flushPromises()
    const edit = wrapper.get('.qedit')
    expect(edit.element.value).toBe('写错了')
    await edit.setValue('改好了')
    await wrapper.get('[aria-label="保存这条的修改"]').trigger('click')
    await flushPromises(); await flushPromises()
    // 改的是服务端队列里的那一份：两端看到的是同一份内容
    expect(api).toHaveBeenCalledWith('POST', '/api/acp/threads/th1/queue/edit',
      expect.objectContaining({ text: '改好了' }))
    expect(wrapper.get('.qtext').text()).toBe('改好了')
  })

  it('行内编辑可以放弃：队列那条一个字都不动', async () => {
    await show()
    await startTurn('正在跑的', 'th1')
    await wrapper.get('[aria-label="智能体输入"]').setValue('原文')
    await wrapper.get('[aria-label="加入队列"]').trigger('click')
    await flushPromises(); await flushPromises()
    await wrapper.findAll('.qrow')[0].get('[aria-label="编辑这条"]').trigger('click')
    await flushPromises()
    await wrapper.get('.qedit').setValue('改了又不要')
    await wrapper.get('[aria-label="放弃这条的修改"]').trigger('click')
    await flushPromises()
    expect(wrapper.get('.qtext').text()).toBe('原文')
    expect(api).not.toHaveBeenCalledWith('POST', '/api/acp/threads/th1/queue/edit', expect.anything())
  })

  it('清空队列；队列属于各自会话，切走再回来还在', async () => {
    data.threads = [copy(thread), copy(second)]
    await show()
    const turnA = await startTurn('在跑的', 'th1')
    await wrapper.get('[aria-label="智能体输入"]').setValue('属于第一件事的排队')
    await wrapper.get('[aria-label="加入队列"]').trigger('click')
    await flushPromises(); await flushPromises()
    await pickSession('第二件事')
    expect(wrapper.find('.qbar').exists()).toBe(false)  // 另一条会话看不到这条队列
    await pickSession('第一件事')
    await flushPromises(); await flushPromises()
    expect(wrapper.get('.qtext').text()).toContain('属于第一件事的排队')
    await wrapper.get('[aria-label="清空队列"]').trigger('click')
    await flushPromises(); await flushPromises()
    expect(wrapper.find('.qbar').exists()).toBe(false)
    turnA.close()
    await flushPromises()
    expect(fetchMock).toHaveBeenCalledTimes(2) // 清空后不会再被服务端跑
  })

  it('Esc：焦点在对话区时中断本轮；Esc 先收弹层、不误伤本轮', async () => {
    await show()
    const turn = await startTurn('跑着的时候按 Esc', 'th1')
    api.mockClear()
    // 弹层开着：Esc 先收弹层，不触发停止
    await wrapper.get('[aria-label="添加"]').trigger('click')
    // v-show 用内联 display 表达开关；组件是挂到游离节点上的，别用 isVisible（对游离节点恒 true）
    expect(wrapper.find('#agAddPopover').element.style.display).toBe('')
    document.body.dispatchEvent(new window.KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }))
    await flushPromises()
    expect(wrapper.find('#agAddPopover').element.style.display).toBe('none')
    expect(api).not.toHaveBeenCalledWith('POST', '/api/acp/threads/th1/stop', expect.anything())

    // 焦点在输入框（组字之外的普通 Esc）：中断本轮
    const ta = wrapper.get('[aria-label="智能体输入"]').element
    ta.dispatchEvent(new window.KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }))
    await flushPromises()
    // stop 必带 turnId：服务端按轮次精确定位停哪一轮
    expect(api).toHaveBeenCalledWith('POST', '/api/acp/threads/th1/stop', { turnId: turn.turnId })
    turn.close()
  })

  it('应用内全屏：按钮切换；Esc 空闲退出、忙时只停本轮；在普通布局下 Esc 不做动作', async () => {
    await show()
    const btn = wrapper.get('[aria-label="进入全屏对话"]')
    await btn.trigger('click')
    expect(store.fullscreen).toBe(true)
    expect(wrapper.get('[aria-label="退出全屏对话"]').exists()).toBe(true)

    // 空闲时 Esc：退出应用内全屏
    document.body.dispatchEvent(new window.KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }))
    await flushPromises()
    expect(store.fullscreen).toBe(false)

    // 普通布局下 Esc 不该有任何动作（不调停止）
    api.mockClear()
    document.body.dispatchEvent(new window.KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }))
    await flushPromises()
    expect(api).not.toHaveBeenCalledWith('POST', '/api/acp/threads/th1/stop', expect.anything())

    // 全屏 + 正在跑：Esc 只停本轮，不退出全屏
    const turn = await startTurn('全屏里按 Esc', 'th1')
    store.fullscreen = true
    await flushPromises()
    const ta = wrapper.get('[aria-label="智能体输入"]').element
    ta.dispatchEvent(new window.KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }))
    await flushPromises()
    expect(api).toHaveBeenCalledWith('POST', '/api/acp/threads/th1/stop', { turnId: turn.turnId })
    expect(store.fullscreen).toBe(true)
    turn.close()
    store.fullscreen = false
  })

  it('停止用「当前会话正在跑的那一轮」：在 A 发完去 B 发，回 A 点停止不带 B 的 turnId', async () => {
    data.threads = [copy(thread), copy(second)]
    await show()
    const turnA = await startTurn('第一件事在跑', 'th1')
    await pickSession('第二件事')
    const turnB = await startTurn('第二件事在跑', 'th2')
    await pickSession('第一件事')
    api.mockClear()
    await wrapper.get('[aria-label="停止本轮"]').trigger('click')
    await flushPromises()
    // 回归：turnId 曾做在组件级的单一变量里，被后一次提交覆盖，回 A 停就传了 B 的
    // turnId，后端如实拒绝（"正在跑的不是这一轮，别停错对象"）。
    expect(api).toHaveBeenCalledWith('POST', '/api/acp/threads/th1/stop', { turnId: turnA.turnId })
    turnA.close(); turnB.close()
  })

  it('提交到首字之间的「输入中」动画：turn.start 之后仍在，首个增量才撤', async () => {
    await show()
    const before = turnLog.length
    await pushText('等首字')
    const rec = turnLog[before]
    // 提交接口立刻返回了 turnId，但 agent 还在冷启动：这一步不能把动画收掉
    expect(wrapper.find('.typing').exists()).toBe(true)
    pushTurn(rec.tid, rec.turnId, { type: 'turn.start' })
    await flushPromises()
    expect(wrapper.find('.typing').exists()).toBe(true)
    pushTurn(rec.tid, rec.turnId, { type: 'delta', delta: '第一句' })
    await flushPromises()
    expect(wrapper.find('.typing').exists()).toBe(false)
    pushTurn(rec.tid, rec.turnId, { type: 'turn.end' })
  })

  it('切回会话以服务端为准：别处中断的那一轮，投影里的中断说明要看得见', async () => {
    data.threads = [copy(thread), copy(second)]
    await show()
    await startTurn('跑着跑着断了', 'th1')
    await pickSession('第二件事')
    // 这一轮在别处收尾失败：服务端把 note 写进投影、state 回 idle
    const t = data.threads.find(x => x.id === 'th1')
    t.state = 'idle'
    t.messages.push({ role: 'user', text: '跑着跑着断了' },
      { role: 'assistant', text: '（本轮没有产出文本）', stopped: 'error' },
      { role: 'note', text: '本轮失败：agent 连接中断' })
    await pickSession('第一件事')
    expect(timeline()).toContain('本轮失败：agent 连接中断')
    // 不再假装还在跑：停止键收起，输入框不再是排队态
    expect(wrapper.find('[aria-label="停止本轮"]').exists()).toBe(false)
    expect(wrapper.get('[aria-label="智能体输入"]').attributes('placeholder')).not.toContain('正在回答')
  })

  it('另一端点发起的一轮：本端靠事件流进入回答态，停止用事件里的 turnId', async () => {
    await show()
    pushTurn('th1', 'remote-1', { type: 'turn.start' })
    pushTurn('th1', 'remote-1', { type: 'delta', delta: '手机上让它跑的' })
    await flushPromises()
    expect(wrapper.get('[aria-label="智能体输入"]').attributes('placeholder')).toContain('正在回答')
    api.mockClear()
    await wrapper.get('[aria-label="停止本轮"]').trigger('click')
    await flushPromises()
    expect(api).toHaveBeenCalledWith('POST', '/api/acp/threads/th1/stop', { turnId: 'remote-1' })
    pushTurn('th1', 'remote-1', { type: 'turn.end' })
  })

  it('切过去后可以再派一个会话的活（两轮各自发到自己的 thread）', async () => {
    data.threads = [copy(thread), copy(second)]
    await show()
    const first = await startTurn('第一件事在跑', 'th1')
    await pickSession('第二件事')
    const secondTurn = await startTurn('第二件事也做起', 'th2')
    expect(fetchMock.mock.calls.map(([url]) => url))
      .toEqual(['/api/acp/threads/th1/chat', '/api/acp/threads/th2/chat'])
    secondTurn.push({ type: 'delta', delta: '第二个回答' })
    await flushPromises()
    expect(timeline()).toContain('第二个回答') // 两条流各写各的时间线
    expect(timeline()).not.toContain('第一件事在跑')
    first.close(); secondTurn.close()
  })

  it('能力 chips 跟着会话走，别的会话在跑不影响这里的切换', async () => {
    data.threads = [copy(thread), copy(second)]
    data.caps = {
      th1: [{ id: 'model', kind: 'model', name: '模型', currentValue: 'm1', values: [{ value: 'm1', name: 'M1' }] }],
      th2: [{ id: 'model', kind: 'model', name: '模型', currentValue: 'm2', values: [{ value: 'm2', name: 'M2' }] }],
    }
    await show()
    const held = await startTurn('先跑着')
    expect(wrapper.get('.model-btn').text()).toContain('M1')
    expect(wrapper.get('.model-btn').element.disabled).toBe(true) // 自己这一轮在跑：先不能切

    await pickSession('第二件事')
    expect(wrapper.get('.model-btn').text()).toContain('M2') // 清单不串台
    expect(wrapper.get('.model-btn').element.disabled).toBe(false) // 空闲会话照常可切
    api.mockClear()
    await pickSession('第一件事') // 切回正在生成的会话：不再发 options（服务端会卡到轮末）
    expect(api.mock.calls.filter(([, url]) => url.endsWith('/options'))).toHaveLength(0)
    expect(wrapper.get('.model-btn').element.disabled).toBe(true)
    held.close()
  })

  it('输入草稿跟着会话走，不跟到切过去的另一个会话', async () => {
    data.threads = [copy(thread), copy(second)]
    await show()
    await wrapper.get('[aria-label="智能体输入"]').setValue('还没发的那句')
    await pickSession('第二件事')
    expect(wrapper.get('[aria-label="智能体输入"]').element.value).toBe('')
    await pickSession('第一件事')
    expect(wrapper.get('[aria-label="智能体输入"]').element.value).toBe('还没发的那句')
  })

  it('删除正在生成的会话时断开它那条流', async () => {
    await show()
    const turn = await startTurn('跑着也要删', 'th1')
    await flushPromises()
    const menu = await openThreadMenu('第一件事')
    await menu.get('[aria-label="删除 第一件事"]').trigger('click')
    await flushPromises()
    await wrapper.get('[aria-label="删除会话确认"] [aria-label="确认删除"]').trigger('click')
    await flushPromises()
    expect(api).toHaveBeenCalledWith('DELETE', '/api/acp/threads/th1')
    // 会话没了，它那条流的落点也没了：事件再进来不落地（缓冲已回收）
    turn.push({ type: 'delta', delta: '不该出现的半截' })
    await flushPromises()
    expect(wrapper.text()).not.toContain('不该出现的半截')
    expect(wrapper.findAll('.ag-item').map(i => i.text()).join()).not.toContain('第一件事')
  })
})

describe('工作区页加载与滚动', () => {
  it('首次加载完成前显示加载态，不把"还没拉到"误报成功能未开启', async () => {
    let finish
    api.mockImplementation(async (method, url) => {
      if (method === 'GET' && url === '/api/acp/threads') return new Promise(resolve => { finish = resolve })
      return {}
    })
    wrapper = mount(WorkspaceView, { global: { stubs: { teleport: true } } })
    await flushPromises()
    expect(wrapper.text()).toContain('正在加载工作区…')
    expect(wrapper.text()).not.toContain('智能体功能未开启')
    finish({ ...data })
    await flushPromises()
    expect(wrapper.text()).toContain('第一件事')
  })

  it('首次加载失败给出重试入口，恢复后正常显示', async () => {
    let fail = true
    api.mockImplementation(async (method, url) => {
      if (method === 'GET' && url === '/api/acp/threads') {
        if (fail) throw new Error('网络断了')
        return { ...data }
      }
      return server(method, url)
    })
    await show()
    expect(wrapper.text()).toContain('加载失败')
    fail = false
    await wrapper.findAll('button').find(b => b.text() === '重试').trigger('click')
    await flushPromises()
    expect(wrapper.text()).toContain('第一件事')
  })

  it('会话历史拉不到时留在原来的界面，不切成一片空', async () => {
    data.threads = [copy(thread), copy(second)] // 同一个工作区里的两个会话，行都在眼前
    api.mockImplementation(async (method, url, body) => {
      if (method === 'GET' && url === '/api/acp/threads/th2') throw new Error('服务在重启')
      return server(method, url, body)
    })
    await show()
    await pickSession('第二件事')
    expect(toast).toHaveBeenCalledWith('加载对话失败：服务在重启', true)
    expect(wrapper.get('.ag-item.active').text()).toContain('第一件事')
    expect(timeline()).toContain('看完了。')
  })

  it('打开会话默认滚到最底部，不沿用上一个会话的位置', async () => {
    data.threads = [copy(thread), copy(second)]
    store.view = 'agent'
    await show()
    const el = wrapper.get('.ag-scroller').element
    Object.defineProperty(el, 'scrollHeight', { configurable: true, value: 2000 })
    Object.defineProperty(el, 'clientHeight', { configurable: true, value: 500 })
    el.scrollTop = 0 // 上一个会话停在顶部
    await pickSession('第二件事')
    await flushPromises()
    expect(el.scrollTop).toBe(2000)
    store.view = 'chat'
  })
})

describe('工作区栏：置顶、视图切换与源文件夹管理', () => {
  const wsNotes = { id: 'ws2', name: 'notes', dirs: ['/home/u/notes'], updatedAt: '2026-10-18T09:00:00Z' }

  beforeEach(() => {
    data.workspaces = [
      { id: 'ws1', name: 'proj-a', dirs: ['/home/u/proj', '/home/u/shared'], updatedAt: '2026-10-17T10:01:00Z' },
      wsNotes,
    ]
    data.threads = [copy(thread), { ...copy(second), workspaceId: 'ws2', cwd: '/home/u/notes' }]
  })

  it('默认按最近活动排，置顶的工作区永远排最前', async () => {
    await show()
    // notes 里那条会话更新时间更晚 → 默认在它后面
    expect(headOf('notes').text()).toContain('1 个文件夹')
    expect(wrapper.findAll('.ws-head')[0].text()).toContain('notes') // 活动更晚的那组在前
    api.mockClear()
    await (await openMenu('proj-a')).get('[aria-label="置顶 proj-a"]').trigger('click')
    await flushPromises()
    expect(api).toHaveBeenCalledWith('POST', '/api/acp/workspaces/ws1', { pinned: true })
    expect(wrapper.findAll('.ws-head')[0].text()).toContain('proj-a')
    expect(wrapper.get('.ws-head .ws-pin-mark').text()).toBe('★')
    // 再点一次取消置顶，顺序回落到按活动时间
    await (await openMenu('proj-a')).get('[aria-label="取消置顶 proj-a"]').trigger('click')
    await flushPromises()
    expect(api).toHaveBeenCalledWith('POST', '/api/acp/workspaces/ws1', { pinned: false })
    expect(wrapper.findAll('.ws-head')[0].text()).toContain('notes')
  })

  it('「最近更新」把会话摊平，行上标所属工作区，点一条直接进对话', async () => {
    await show()
    await wrapper.findAll('.ws-seg button')[1].trigger('click')
    expect(wrapper.findAll('.ws-seg button')[1].attributes('aria-pressed')).toBe('true')
    const rows = wrapper.findAll('.ag-item')
    expect(rows).toHaveLength(2)
    // notes 里那条更新更晚 → 排第一，且带工作区名
    expect(rows[0].text()).toContain('第二件事')
    expect(rows[0].text()).toContain('notes · codex')
    expect(rows[0].text()).not.toContain('/home/u')
    await rows[0].trigger('click')
    await flushPromises()
    expect(timeline()).toContain('另一个回答')
    // 点完再切回「按工作区」，展开的应是它所属的那一组
    await wrapper.findAll('.ws-seg button')[0].trigger('click')
    await flushPromises()
    expect(wrapper.get('.ws-item.active').text()).toContain('notes')
  })

  it('视图选择记在本地偏好里，重开页面还是那个视图', async () => {
    await show()
    await wrapper.findAll('.ws-seg button')[1].trigger('click')
    wrapper.unmount()
    wrapper = mount(WorkspaceView, { global: { stubs: { teleport: true } } })
    await flushPromises()
    expect(wrapper.findAll('.ws-seg button')[1].attributes('aria-pressed')).toBe('true')
  })

  it('后台跑完的会话标「未读」，展开读掉就消失', async () => {
    await show()
    await pickWs('notes')          // 展开 notes 并进入那条会话：此刻算"已读"
    await pickSession('第二件事')
    await pickWs('proj-a')         // 回到 proj-a 的会话，notes 折起来
    await pickSession('第一件事')
    expect(wrapper.text()).not.toContain('未读')

    // 服务端那条会话又动了一次（后台跑完一轮）：刷新列表后折叠组头上应有未读点
    data.threads = data.threads.map(t => (t.id === 'th2' ? { ...t, updatedAt: '2026-10-19T08:00:00Z' } : t))
    await (await openMenu('proj-a')).get('[aria-label="置顶 proj-a"]').trigger('click') // 置顶会顺带刷新列表
    await flushPromises()
    expect(headOf('notes').text()).toContain('1 未读')

    await pickWs('notes')          // 点进去读掉：未读与组头计数一起消
    await flushPromises()
    expect(wrapper.text()).not.toContain('未读')
  })

  it('会话多于三条先收着，「显示更多」露全后还能再收起', async () => {
    const extra = ['th3', 'th4'].map((id, i) => ({
      id, workspaceId: 'ws1', agent: 'codex', cwd: '/home/u/proj', title: '第' + (i + 3) + '件事',
      state: 'idle', updatedAt: '2026-10-1' + (6 - i) + 'T08:00:00Z', messages: [],
    }))
    data.threads = [copy(thread), copy(second), ...extra]
    await show()
    expect(wrapper.findAll('.ag-item')).toHaveLength(3)
    const more = wrapper.findAll('button').find(b => b.text().includes('显示更多'))
    expect(more.text()).toContain('还有 1 条')
    await more.trigger('click')
    await flushPromises()
    expect(wrapper.findAll('.ag-item')).toHaveLength(4)
    const less = wrapper.findAll('button').find(b => b.text() === '收起会话')
    expect(less.attributes('aria-expanded')).toBe('true')
    await less.trigger('click')
    await flushPromises()
    expect(wrapper.findAll('.ag-item')).toHaveLength(3) // 收回预览态
  })

  it('「收起全部」把组全折起来，只留一行行标题', async () => {
    await show()
    expect(wrapper.find('.ws-body').exists()).toBe(true)
    await wrapper.get('[aria-label="收起全部工作区"]').trigger('click')
    expect(wrapper.find('.ws-body').exists()).toBe(false)
    expect(wrapper.findAll('.ws-head')).toHaveLength(2)
    // 折叠状态下没有选中会话时，右侧给的是"选一个工作区"的指引而不是空白
    expect(headOf('notes').text()).toContain('个文件夹')
  })

  it('工作区抽屉可读写项目记忆，消息也能一键记到项目', async () => {
    workspaceMemory.ws1 = [{ id: 'm1', title: '项目约定', body: '这个仓库用 pnpm', updatedAt: '2026-10-30T10:00:00Z' }]
    await show()
    await wrapper.get('[aria-label="工具面板"]').trigger('click')
    await flushPromises()
    await wrapper.get('.ag-tools-rail-btn[aria-label="项目记忆"]').trigger('click')
    await flushPromises()
    expect(wrapper.text()).toContain('项目约定')
    await wrapper.findAll('.wfd-change-row').find(b => b.text().includes('项目约定')).trigger('click')
    await flushPromises()
    expect(wrapper.get('[aria-label="项目记忆正文"]').element.value).toContain('pnpm')
    await wrapper.get('[aria-label="项目记忆正文"]').setValue('这个仓库用 pnpm；验收跑 npm run check')
    await wrapper.findAll('.wfd-memory-actions button').find(b => b.text() === '保存').trigger('click')
    await flushPromises()
    expect(api).toHaveBeenCalledWith('POST', '/api/acp/workspaces/ws1/memory',
      { id: 'm1', title: '项目约定', body: '这个仓库用 pnpm；验收跑 npm run check' })
    expect(wrapper.text()).toContain('已保存')

    await wrapper.get('[aria-label="记到项目记忆"]').trigger('click')
    await flushPromises()
    expect(wrapper.get('[aria-label="项目记忆标题"]').element.value).toBe('第一件事')
    expect(wrapper.get('[aria-label="项目记忆正文"]').element.value).toContain('看完了')
  })

  it('运行看板带目标会话时，加载完直接选中它', async () => {
    data.threads = [copy(thread), copy(second)]
    store.acpOpenThread = 'th2'
    await show()
    expect(wrapper.get('.ag-head-txt b').text()).toBe('第二件事')
    expect(store.acpOpenThread).toBe('')
  })

  it('工作区文件抽屉：文件树预览、本轮 diff 与还原', async () => {
    data.threads[0].messages[2].changes = {
      turnId: 't1', at: '2026-10-30T11:00:00Z', snapshot: true,
      files: [{ path: 'src/app.js', status: 'modified', additions: 1, deletions: 1 }],
      additions: 1, deletions: 1,
    }
    filesByDir = {
      '': [{ name: 'src', path: 'src', dir: true }, { name: 'README.md', path: 'README.md', dir: false, size: 12 }],
      src: [{ name: 'app.js', path: 'src/app.js', dir: false, size: 20 }],
    }
    changesByTurn.t1 = {
      turnId: 't1', at: '2026-10-30T11:00:00Z', vcs: 'git', snapshot: true,
      files: [{ path: 'src/app.js', status: 'modified', additions: 1, deletions: 1,
        diff: '@@ -1,2 +1,2 @@\n-old\n+new\n same' }],
      additions: 1, deletions: 1,
    }
    await show()

    await wrapper.get('[aria-label="工具面板"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('.wfd-panel').exists()).toBe(true)
    expect(wrapper.findAll('.wfd-row')).toHaveLength(2)

    await wrapper.findAll('.wfd-row').find(r => r.text().includes('src')).trigger('click')
    await flushPromises()
    expect(wrapper.findAll('.wfd-row')).toHaveLength(3)
    await wrapper.findAll('.wfd-row').find(r => r.text().includes('app.js')).trigger('click')
    await flushPromises()
    expect(wrapper.get('.wfd-code').text()).toContain('new')

    await wrapper.get('.ag-tools-rail-btn[aria-label="改动"]').trigger('click')
    await flushPromises()
    expect(wrapper.get('.wfd-diff').text()).toContain('old')
    expect(wrapper.find('.wfd-diff-row.add').text()).toContain('new')

    const revert = wrapper.findAll('.wfd-revert button')[0]
    await revert.trigger('click')
    expect(revert.text()).toContain('确认还原 1 个文件')
    await revert.trigger('click')
    await flushPromises()
    expect(api).toHaveBeenCalledWith('POST', '/api/acp/threads/th1/changes/revert', { turn: 't1' })
    expect(wrapper.text()).toContain('本轮已还原')
  })

  it('验证入口已从工具面板去掉：图标条里不再有这一项', async () => {
    await show()
    await wrapper.get('[aria-label="工具面板"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('.ag-tools-rail-btn[aria-label="验证"]').exists()).toBe(false)
    expect(wrapper.find('.ag-tools-tabs').exists()).toBe(false) // 面板内不再重复一排文字标签
  })

  it('审批档位退让到别的档时，头部标出实际落点', async () => {
    Object.assign(data.threads[0], {
      policyApplied: 'ask', policyValue: 'workspace-write', policyValueName: 'Workspace Write',
      policyFallback: true,
      policyNote: '该 agent 没有「每次都问」的等价取值，已退到最接近的保守档 Workspace Write（workspace-write）：它不是逐条审批。',
    })
    await show()
    expect(headMeta()).toContain('审批档位实际是 Workspace Write')
    expect(headMeta()).not.toContain('审批档位未下发')
  })

  it('档位压根没下发时仍说「审批档位未下发」', async () => {
    Object.assign(data.threads[0], {
      policyNote: '该 agent 没有上报审批模式，工作区默认档位无法下发；改动仍会记录并可还原。',
    })
    await show()
    expect(headMeta()).toContain('审批档位未下发')
  })
})

// 附件展示：图排在用户气泡上方（同 ZCode），点缩略图看原图。
// 守的是三件事——图不再进气泡、纯图消息不留空气泡、预览层能被 Esc 收掉。
describe('工作区页：附件展示与预览', () => {
  const withUserMsg = msg => {
    data.threads = [{ ...copy(thread), messages: [msg, { role: 'assistant', text: '收到。' }] }]
  }

  it('附件缩略图排在气泡上方，气泡里不再夹图', async () => {
    withUserMsg({ role: 'user', text: '看下这张图', files: ['u1', 'u2'], images: 2 })
    await show()
    const col = wrapper.get('.mrow.user .msg-col')
    const kids = col.element.children
    expect(kids[0].className).toContain('msg-imgs')
    expect(kids[1].className).toContain('bubble')
    expect(col.findAll('.bubble img').length).toBe(0)
    expect(wrapper.findAll('.msg-img').length).toBe(2)
    expect(wrapper.get('.msg-img img').attributes('src')).toBe('/api/upload/u1')
  })

  it('只发图片时不留一个空气泡', async () => {
    withUserMsg({ role: 'user', text: '', files: ['u1'], images: 1 })
    await show()
    expect(wrapper.findAll('.msg-img').length).toBe(1)
    expect(wrapper.find('.mrow.user .bubble').exists()).toBe(false)
  })

  it('历史里图片地址丢了就退回「📷 ×N」文字，不画空图框', async () => {
    withUserMsg({ role: 'user', text: '那条带图的', images: 2 })
    await show()
    expect(wrapper.find('.msg-imgs').exists()).toBe(false)
    expect(wrapper.get('.mrow.user .bubble').text()).toContain('📷 ×2')
  })

  it('点缩略图开全图预览，Esc 只收预览不停本轮', async () => {
    withUserMsg({ role: 'user', text: '两张图', files: ['u1', 'u2'], images: 2 })
    await show()
    await wrapper.findAll('.msg-img')[1].trigger('click')
    await flushPromises()
    expect(wrapper.get('.lb-img').attributes('src')).toBe('/api/upload/u2')
    expect(wrapper.get('.lb-count').text()).toBe('2 / 2')

    document.dispatchEvent(new window.KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }))
    await flushPromises()
    expect(wrapper.find('.lb-mask').exists()).toBe(false)
  })

  it('待发缩略图也能点开预览，「移除」按钮照旧生效', async () => {
    withUserMsg({ role: 'user', text: '准备发图' })
    await show()
    const ev = new window.Event('paste', { bubbles: true, cancelable: true })
    ev.clipboardData = { files: [new File(['photo'], 'photo.png', { type: 'image/png' })] }
    wrapper.get('textarea').element.dispatchEvent(ev)
    await flushPromises()
    expect(wrapper.get('.thumb-open img').attributes('src')).toBe('blob:x')

    await wrapper.get('.thumb-open').trigger('click')
    await flushPromises()
    expect(wrapper.get('.lb-img').attributes('src')).toBe('blob:x')
    await wrapper.get('.lb-close').trigger('click')

    await wrapper.get('.thumb .rm').trigger('click')
    expect(wrapper.find('.thumb').exists()).toBe(false)
  })
})

  it('总结并新开可以换 agent：下拉选谁就交给谁，并提示档位不沿用', async () => {
    data.threads = [{ ...thread, contextUsed: 24000, contextSize: 30000 }]
    await show()
    await openHandoffDialog('第一件事')
    // 打开交接目标下拉，挑 opencode
    await wrapper.get('#handoffDlgAgent, [aria-label="交给其他智能体"] .selbox-trigger').trigger('click')
    await flushPromises()
    const opt = wrapper.findAll('.selbox-opt').find(o => o.text().includes('opencode'))
    await opt.trigger('click')
    await flushPromises()
    // 选完会重渲染（下拉收起、说明文字切换）：旧 wrapper 引用会失效，重新取
    const dlg = wrapper.get('[aria-label="交给其他智能体"]')
    // 换了人就说明白：模型/审批档位不沿用
    expect(dlg.text()).toContain('不沿用')

    await dlg.findAll('button').find(b => b.text() === '总结并新开').trigger('click')
    await flushPromises()
    await flushPromises()
    expect(api).toHaveBeenCalledWith('POST', '/api/acp/threads/th1/handoff', { agent: 'opencode' })
    expect(wrapper.get('.ag-head-txt b').text()).toContain('续')
    expect(wrapper.text()).toContain('这次交给 opencode')
  })

  it('交接目标被停用时报错说清去哪儿加，不静默换人', async () => {
    data.acp = { ...config, agents: [{ name: 'codex', command: 'npx', enabled: true },
      { name: 'opencode', command: 'opencode', enabled: false }] }
    data.threads = [{ ...thread, contextUsed: 24000, contextSize: 30000 }]
    await show()
    const dlg = await openHandoffDialog('第一件事')
    await dlg.get('.selbox-trigger').trigger('click')
    await flushPromises()
    const opt = wrapper.findAll('.selbox-opt').find(o => o.text().includes('opencode'))
    expect(opt.attributes('aria-disabled')).toBe('true') // 停用的列出来但选不中
    expect(toast).not.toHaveBeenCalled()
  })

describe('工作区清单里的内置 Friday', () => {
  // 后端 Normalized 会把内置条目注入清单最前（config.yaml 里没有它）
  function withBuiltin() {
    data.acp = { ...config, agents: [{ name: 'friday', command: '', builtin: true, enabled: true }, ...config.agents] }
  }

  it('内置那条出现在下拉里并标注内置，默认仍选用户自己配的那台', async () => {
    withBuiltin()
    data.threads = []
    await show()
    await newSession('proj-a')
    const opts = (await openOptions('选择智能体')).findAll('.selbox-opt')
    expect(opts.map(o => o.text())).toEqual(['friday（内置）', 'codex', 'opencode'])
    api.mockClear()
    await wrapper.findAll('button').find(b => b.text() === '创建会话').trigger('click')
    await flushPromises()
    expect(api).toHaveBeenCalledWith('POST', '/api/acp/threads', { workspaceId: 'ws1', agent: 'codex', title: '' })
  })

  it('一台外部 agent 都没配时，默认就是内置那条（不装 agent 也能开工作区会话）', async () => {
    data.acp = { enabled: true, agents: [{ name: 'friday', command: '', builtin: true, enabled: true }] }
    data.threads = []
    await show()
    await newSession('proj-a')
    expect(selectedText('选择智能体')).toBe('friday（内置）')
    api.mockClear()
    await wrapper.findAll('button').find(b => b.text() === '创建会话').trigger('click')
    await flushPromises()
    expect(api).toHaveBeenCalledWith('POST', '/api/acp/threads', { workspaceId: 'ws1', agent: 'friday', title: '' })
  })

  it('选中内置那条先说清没有会话级档位，创建后的提示也不提"切模型"', async () => {
    withBuiltin()
    data.threads = []
    await show()
    await newSession('proj-a')
    await pickOption('选择智能体', 'friday（内置）')
    const hints = wrapper.findAll('.ws-dlg-hint').map(h => h.text())
    expect(hints.join('\n')).toContain('没有会话级的模型与审批档位')
    api.mockClear()
    await wrapper.findAll('button').find(b => b.text() === '创建会话').trigger('click')
    await flushPromises()
    expect(toast).toHaveBeenCalledWith(expect.stringContaining('模型与权限用全局设置'))
    expect(toast).not.toHaveBeenCalledWith(expect.stringContaining('即可切模型'))
  })

  it('内置会话的头部标明它是内置那条（解释为什么没有能力 chips）', async () => {
    withBuiltin()
    data.threads = [{ ...copy(thread), id: 'thB', agent: 'friday', title: '内置这条' }]
    await show()
    await pickSession('内置这条')
    expect(headMeta()).toContain('friday（内置）')
    // 内置没有会话级 capabilities，但权限这一项在头部直接可切（全局档）
    expect(wrapper.get('[aria-label="全局权限模式"]').text()).toContain('免审编辑')
    expect(headMeta()).not.toContain('undefined')
  })

  it('内置会话头部切换全局权限档位：POST /api/permissions', async () => {
    withBuiltin()
    data.threads = [{ ...copy(thread), id: 'thB', agent: 'friday', title: '内置这条' }]
    await show()
    await pickSession('内置这条')
    const box = wrapper.findAllComponents(SelectBox).find(c => c.props('ariaLabel') === '全局权限模式')
    expect(box).toBeTruthy()
    expect(box.get('.selbox-label').text()).toContain('免审编辑')
    await box.vm.$emit('update:modelValue', 'confirm')
    await flushPromises()
    const post = api.mock.calls.find(([m, u]) => m === 'POST' && u === '/api/permissions')
    expect(post[2]).toEqual({ mode: 'confirm' })
    expect(toast).toHaveBeenCalledWith(expect.stringContaining('全局生效'))
  })

  it('新建工作区的默认目录仍取外部 agent 配的那份（内置那条没有默认目录）', async () => {
    withBuiltin()
    await show()
    await wrapper.get('[aria-label="新建工作区"]').trigger('click')
    expect(wrapper.text()).toContain('/home/u/proj') // 预填自 codex.workspace，没被清单第一条的内置条目带掉
    await wrapper.findAll('button').find(b => b.text() === '创建').trigger('click')
    await flushPromises()
    expect(api).toHaveBeenCalledWith('POST', '/api/acp/workspaces', { name: '', dirs: ['/home/u/proj'] })
    expect(selectedText('选择智能体')).toBe('codex')
  })
})

describe('统一工具面板：窄图标条 / 展开 / 分栏拖拽', () => {
  // 面板三种形态：rail（默认，只剩图标条）/ panel（对话在左、面板在右）/ focus
  // （工作区一分为二，左会话右工具视图）。入口按钮在会话头部。
  async function openPanel() {
    await wrapper.get('[aria-label="工具面板"]').trigger('click')
    await flushPromises()
  }
  async function pickTool(label) {
    await wrapper.get('.ag-tools-rail-btn[aria-label="' + label + '"]').trigger('click')
    await flushPromises()
  }
  // 当前可见的那块终端面板（v-show 藏起来的实例也在 DOM 里，别抓错）
  function activePanel() {
    return wrapper.findAll('.wt-panel').find(p => !(p.attributes('style') || '').includes('display: none'))
  }

  it('默认只有一条窄图标条，展开后工具面板在对话右边', async () => {
    await show()
    await pickSession('第一件事')
    // 默认形态：图标条在，面板收起（v-show：元素还在，只是不显示——
    // 里面的终端实例不能被卸载，收起时那条 shell 还得继续跑）
    expect(wrapper.find('.ag-tools-rail').exists()).toBe(true)
    expect(wrapper.find('.ag-tools').attributes('style')).toContain('display: none')
    expect(wrapper.find('.wt-divider').attributes('style')).toContain('display: none')

    await openPanel()
    expect(wrapper.find('.ag-tools').attributes('style')).not.toContain('display: none')
    expect(wrapper.find('.wt-divider').attributes('style')).not.toContain('display: none')
    expect(wrapper.find('.wt-divider').exists()).toBe(true)
    // 只有右侧图标条上的五个入口；面板里不再重复一排文字标签
    const labels = wrapper.findAll('.ag-tools-rail-btn').map(b => b.attributes('aria-label'))
    expect(labels).toEqual(['终端', '文件', '改动', 'Git 管理', '项目记忆'])
    expect(wrapper.find('.ag-tools-tabs').exists()).toBe(false)
  })

  it('右上角展开按钮把工作区一分为二：左边会话、右边工具视图', async () => {
    await show()
    await pickSession('第一件事')
    await openPanel()
    expect(wrapper.find('.ag-tools').classes()).not.toContain('focus')

    await wrapper.get('[aria-label="展开工具视图"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('.ag-tools').classes()).toContain('focus')
    // 会话列被收窄（左列宽度由面板报上来）
    expect(wrapper.find('.ag-chat').attributes('style')).toContain('width:')

    await wrapper.get('[aria-label="退出展开视图"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('.ag-tools').classes()).not.toContain('focus')
  })

  it('终端标签下每条会话各自一份实例，切会话不打断连接', async () => {
    data.threads.push({ ...copy(second), cwd: '/home/u/shared' })
    await show()
    await pickSession('第一件事')
    await openPanel()
    await pickTool('终端')
    // 每条会话一份实例；从没开过终端的会话显示面板自己的空态，不自动起 shell
    expect(wrapper.findAll('.wt-panel')).toHaveLength(1)
    expect(sockets).toHaveLength(0)
    expect(wrapper.text()).toContain('按上方 + 新建一个终端')

    // 按 + 才起终端，落在本会话的主目录
    await activePanel().get('[aria-label="新建终端"]').trigger('click')
    await flushPromises()
    expect(sockets).toHaveLength(1)
    expect(sockets[0].frames[0]).toMatchObject({ t: 'start', cwd: '/home/u/proj' })

    await pickSession('第二件事')
    // 切到另一条会话：它的实例也挂上了（空态），第一条的连接还在
    expect(wrapper.findAll('.wt-panel')).toHaveLength(2)
    expect(sockets).toHaveLength(1)

    await activePanel().get('[aria-label="新建终端"]').trigger('click')
    await flushPromises()
    expect(sockets).toHaveLength(2)
    // 每条会话的终端落在各自的主目录
    expect(sockets[1].frames[0]).toMatchObject({ t: 'start', cwd: '/home/u/shared' })

    // 切回第一条：连接还在，不重开
    await pickSession('第一件事')
    await pickTool('终端')
    expect(sockets).toHaveLength(2)
    expect(termInstances[0].disposed).toBe(false)
  })

  it('分隔线拖动把面板宽度钳在 28%–78%，松手后不再跟随', async () => {
    await show()
    await pickSession('第一件事')
    await openPanel()
    wrapper.get('.ag-split').element.getBoundingClientRect =
      () => ({ left: 0, right: 1000, top: 0, bottom: 100, width: 1000, height: 100 })
    await wrapper.get('.wt-divider').trigger('pointerdown', { clientX: 300 })
    expect(document.body.classList.contains('wt-resizing')).toBe(true)
    // Vue 的样式 patch 是批处理的：每动一下等一次 nextTick 再断言
    const move = async clientX => {
      window.dispatchEvent(new MouseEvent('pointermove', { clientX }))
      await nextTick()
    }
    await move(200) // 0.8 -> 顶到 78%
    expect(wrapper.get('.ag-tools').attributes('style')).toContain('width: 78%')
    await move(850) // 0.15 -> 压到 28%
    expect(wrapper.get('.ag-tools').attributes('style')).toContain('width: 28%')
    await move(500)
    expect(wrapper.get('.wt-divider').attributes('aria-valuenow')).toBe('50')
    window.dispatchEvent(new Event('pointerup'))
    expect(document.body.classList.contains('wt-resizing')).toBe(false)
    await move(100) // 松手后指针移动不再影响比例
    expect(wrapper.get('.ag-tools').attributes('style')).toContain('width: 50%')
  })
})

// ---------- 打开会话：按投影序号续订 ----------
// 投影只到上一轮为止，订阅又要等拉完投影才建——中间那段空窗由服务端按「投影覆盖到的
// 序号」重放补齐。少了这一步，另一端正在跑的那一轮就只剩回答：提问、turn.start 与
// 已产出的增量全在 since=0（只要新事件）跳过的缓冲里。
describe('打开会话时的订阅游标', () => {
  it('按投影覆盖到的序号续订，重放的那一轮补齐提问、回答与生成中状态', async () => {
    data.seq = { th1: 12 }
    await show()
    expect(esFor('th1').url).toContain('since=12')

    const es = esFor('th1')
    es.push({ seq: 13, type: 'user.message', turnId: 't9', clientId: 'c-phone', device: '手机端', text: '手机端问的这句' })
    es.push({ seq: 14, type: 'turn.start', turnId: 't9' })
    es.push({ seq: 15, type: 'delta', turnId: 't9', delta: '答到一半' })
    await flushPromises()

    const tl = timeline()
    expect(tl).toContain('手机端问的这句')
    expect(tl).toContain('答到一半')
    // 这一轮在跑：本端没提交过，靠 turn.start 把「生成中」与停止按钮补上。
    expect(wrapper.find('[aria-label="停止本轮"]').exists()).toBe(true)
  })

  it('投影里已带着在途提问时，重放的 user.message 不再添一条', async () => {
    data.seq = { th1: 12 }
    // 服务端把在途那一轮的提问补进了投影视图（Manager.GetWithInflight）。
    const th = data.threads.find(t => t.id === 'th1')
    th.state = 'running'
    th.messages.push({ role: 'user', text: '手机端问的这句' })
    await show()
    esFor('th1').push({ seq: 13, type: 'user.message', turnId: 't9', clientId: 'c-phone', device: '手机端', text: '手机端问的这句' })
    await flushPromises()
    expect(timeline().match(/手机端问的这句/g)).toHaveLength(1)
  })

  it('内核没报序号（旧内核）时退回 since=0，只收新事件', async () => {
    await show()
    expect(esFor('th1').url).toContain('since=0')
  })
})

describe('会话状态带与轮次终态', () => {
  it('末轮失败：会话头给出原因与重试，点重试重新提交上一条提问', async () => {
    data.threads = [{
      ...copy(thread),
      lastTurn: { status: 'error', at: '2026-10-17T10:01:00Z', error: '连接超时' },
    }]
    await show()
    const bar = wrapper.get('.ag-statusbar')
    expect(bar.text()).toContain('失败')
    expect(bar.text()).toContain('连接超时')

    const before = fetchMock.mock.calls.length
    await bar.get('button').trigger('click') // 重试
    await flushPromises()
    expect(fetchMock.mock.calls.length).toBeGreaterThan(before)
    const body = JSON.parse(fetchMock.mock.calls.at(-1)[1].body)
    expect(body.message).toBe('帮我看下目录')
  })

  it('被停的那一轮在页脚标「已停止」，不再摊英文 stopped', async () => {
    data.threads = [{
      ...copy(thread),
      messages: [
        { role: 'user', text: '跑一下', at: '2026-10-17T10:00:00Z' },
        { role: 'assistant', text: '半截回答', in: 3, out: 2, ms: 800, stopped: 'cancelled' },
      ],
    }]
    await show()
    const foot = wrapper.get('.turn-foot').text()
    expect(foot).toContain('已停止')
    expect(foot).not.toContain('cancelled')
  })

  it('正常跑完且已读：列表不挂失败/停止徽标，会话头也不占状态带', async () => {
    await show()
    expect(wrapper.find('.ag-statusbar').exists()).toBe(false)
    expect(wrapper.findAll('.ag-item .ss-badge')).toHaveLength(0)
  })

  it('打开过失败会话后，工作区分组头的「N 失败」跟着消掉', async () => {
    // 失败的那条排在组里第二个（最近活动更早）：map(statusFor) 会把下标 1 当成
    // ignoreSeen 传进去，汇总于是永远忽略「已确认的末轮」，芯片赖着不走。
    data.threads = [
      copy(second),
      { ...copy(thread), lastTurn: { status: 'error', at: '2026-10-17T10:01:00Z', error: '连接超时' } },
    ]
    await show()
    await wrapper.get('.ws-head').trigger('click') // 收起：分组头才显示汇总
    await flushPromises()
    expect(wrapper.get('.ws-fail').text()).toContain('1 失败')

    await wrapper.get('.ws-head').trigger('click') // 展开
    await flushPromises()
    await pickSession('第一件事')                  // 打开失败的那条 → 末轮算已确认
    await wrapper.get('.ws-head').trigger('click') // 再收起
    await flushPromises()
    expect(wrapper.find('.ws-fail').exists()).toBe(false)
  })
})
