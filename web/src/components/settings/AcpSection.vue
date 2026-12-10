<script setup>
// 设置 → 智能体：ACP agent 清单与运行参数。保存写回 config.yaml 并热生效
// （配置变化的 agent 回收进程，上下文由下次打开对话时 session/load 尝试恢复）。
// 「测试」做一次握手诊断：拉起进程 → initialize → 立即回收，最常见的"没登录"
// 由此变成一句话报错（带 stderr 尾部）。
import { computed, nextTick, onMounted, reactive, ref } from 'vue'
import { api } from '../../api.js'
import { store, setMode, toast } from '../../store.js'
import { copyText } from '../../clipboard.js'
import SelectBox from '../SelectBox.vue'

// 每会话独立进程是三态：auto = 按 agent 判定（CodeBuddy 默认独占）；
// on = 全部独占；off = 全部共享。SelectBox 只收字符串，落盘时转回 bool/null。
const isoOptions = [
  { value: 'auto', label: '按 agent 判定（CodeBuddy 自动独占）' },
  { value: 'on', label: '全部独占' },
  { value: 'off', label: '全部共享' },
]
const isoAgentOptions = [
  { value: 'auto', label: '跟随全局' },
  { value: 'on', label: '独占' },
  { value: 'off', label: '共享' },
]
function boolToTri(v) { return v === true ? 'on' : v === false ? 'off' : 'auto' }
function triToBool(v) { return v === 'on' ? true : v === 'off' ? false : null }

const cfg = reactive({
  enabled: false, idleKillSeconds: 600,
  handshakeTimeoutSeconds: 10, sessionTimeoutSeconds: 60, showThought: true,
  // auto = 按 agent 判定（CodeBuddy 默认独占）；on/off 全局覆盖。
  oneSessionPerProcess: 'auto',
  // 工具门面（facade）：外部 agent 建会话时挂上的 MCP server，能调哪些 Friday
  // 工具由这里的全局清单 + 逐 agent 的 allowedFacadeTools 决定。可编辑态随
  // /api/acp/config 保存；运行态（地址/计数/调用记录）只读，来自 /api/acp/facade。
  facade: { enabled: true, disableAuth: false, tools: [] },
  agents: [],
})
const busy = ref(false)
const catalog = ref([])
// 后端会在工作区清单里注入一台内置 friday（不来自 config.yaml）。本页的可编辑清单
// 不收它，但要说一句——不然「工作区里能选、设置里找不到」看着像漏配。
const hasBuiltin = ref(false)
// 正在安装/排队的目录条目 id，按点击顺序排。后端安装是全局串行的（acpUpdateMu），
// 所以只有队首真正在跑，后面的在等锁——UI 要把「更新中」和「排队中」分开说，
// 否则连点三台只有最后一台有反应，看起来像什么都没发生。
const pending = ref([])
function isPending(id) { return !!id && pending.value.includes(id) }
// 返回空串 = 空闲，调用方据此决定按钮文案。
function pendingLabel(id, busy) {
  if (!isPending(id)) return ''
  return pending.value[0] === id ? busy : '排队中…'
}
const installOutput = ref('') // 安装失败时的命令输出（后端 output 字段）
const msg = reactive({ text: '', cls: '' })
let timer = null
function show(t, ok) {
  msg.text = t; msg.cls = ok ? 'ok' : 'err'
  clearTimeout(timer); timer = setTimeout(() => { msg.text = '' }, 5000)
}

// ---------- 工具门面 ----------

// facadeStatus 是运行态快照（url/计数/活授权/最近调用）；facadeTools 是注册表
// 全目录，全局清单和逐 agent 白名单的勾选框都靠它渲染。白名单为空 = 全部工具
// （第一版口径），所以全局那组在空清单时显示为全选。
// 门面设置面板是否可见：默认隐藏，全开即不配置。
const facadeVisible = false
const facadeStatus = ref(null)
const facadeTools = ref([])
const facadeLoading = ref(false)

async function loadFacade() {
  facadeLoading.value = true
  try {
    const r = await api('GET', '/api/acp/facade')
    facadeStatus.value = r.status || null
    facadeTools.value = r.tools || []
  } catch { /* 门面接口失败不阻塞主配置 */ } finally { facadeLoading.value = false }
}

// 全局清单为空 = 全部工具：勾选框据此显示全选，取消某一个时先展开成全量再从
// 里面剔除（否则"取消"会变成"什么都别用"）。
function globalToolChecked(name) {
  const list = cfg.facade.tools
  return list.length === 0 || list.includes(name)
}
function toggleGlobalTool(name) {
  const list = cfg.facade.tools
  if (list.length === 0) list.push(...facadeTools.value.map(t => t.name))
  toggleIn(list, name)
}

// toggleIn 勾选/取消一个工具名（数组来自 reactive 树，原地改即可触发更新）。
function toggleIn(list, name) {
  const i = list.indexOf(name)
  if (i >= 0) list.splice(i, 1)
  else list.push(name)
}

const OUTCOMES = { ok: '成功', error: '失败', timeout: '超时', denied: '拒绝' }
function outcomeText(o) { return OUTCOMES[o] || o }
function shortTime(iso) {
  // RFC3339（本地时区偏移）截 HH:MM:SS；列表只求一眼可辨先后。
  return String(iso || '').slice(11, 19)
}

// 卡片默认收起：折叠态只留名称 + 启动命令摘要 + 测试/删除，展开才给全字段。
// open 是纯前端状态（toAgent 不带它，不会写回 config.yaml）。
function blankAgent() {
  return { name: '', command: '', argsText: '', envText: '', workspace: '', open: false,
           enabled: true, handshakeTimeoutSeconds: 0, sessionTimeoutSeconds: 0,
           authMethod: '', degradeResume: false, oneSessionPerProcess: 'auto', version: '', detectedVersion: '', testing: false, facadeTools: [] }
}
function toAgent(a) {
  return {
    name: (a.name || '').trim(),
    command: (a.command || '').trim(),
    args: (a.argsText || '').split(',').map(s => s.trim()).filter(Boolean),
    env: parseEnv(a.envText),
    // 工作目录不在卡片上填（每个对话建 thread 时自己选目录），但这里原样带回，
    // 免得手写在 config.yaml 里的 acp.agents[].workspace 被一次保存抹掉。
    workspace: (a.workspace || '').trim(),
    enabled: a.enabled,
    handshakeTimeoutSeconds: Math.max(0, Math.floor(Number(a.handshakeTimeoutSeconds) || 0)),
    sessionTimeoutSeconds: Math.max(0, Math.floor(Number(a.sessionTimeoutSeconds) || 0)),
    // 握手后要显式调用的 ACP 认证方法 id（如 qoder 的 qodercli-login）。
    // 不填就保持旧行为：只握手、不认证。
    authMethod: (a.authMethod || '').trim(),
    degradeResume: a.degradeResume,
    // 三态：auto = 跟随全局/按 agent 判定；on = 独占；off = 共享。
    oneSessionPerProcess: triToBool(a.oneSessionPerProcess),
    version: a.version || '',   // 安装时登记的版本戳（M-4），保存时原样带回
    // Friday 工具白名单逐 agent 覆盖：空数组 = 用全局清单（后端不落盘）。
    allowedFacadeTools: (a.facadeTools || []).filter(Boolean),
  }
}
function parseEnv(text) {
  const env = {}
  for (const line of (text || '').split('\n')) {
    const i = line.indexOf('=')
    if (i > 0) env[line.slice(0, i).trim()] = line.slice(i + 1).trim()
  }
  return env
}
function envText(env) {
  return Object.entries(env || {}).map(([k, v]) => `${k}=${v}`).join('\n')
}

const refreshing = ref(false)
async function loadCatalog(refresh) {
  try {
    const r = await api('GET', '/api/acp/catalog' + (refresh ? '?refresh=1' : ''))
    catalog.value = r.catalog || []
  } catch { /* 目录加载失败不阻塞主配置 */ }
}
async function refreshCatalog() {
  refreshing.value = true
  try {
    await loadCatalog(true)
    show('官方目录已刷新', true)
  } finally { refreshing.value = false }
}

// compareVer 分段比较版本号（与后端 internal/acp 的 compareVersions 同口径）：
// 按 "." 切分逐段比数字，段数不齐右侧补 0；非数字段退化为字符串比较。
// 返回 -1/0/1。
function compareVer(a, b) {
  const as = String(a || '').split('.')
  const bs = String(b || '').split('.')
  for (let i = 0; i < Math.max(as.length, bs.length); i++) {
    const av = as[i] ?? '0'
    const bv = bs[i] ?? '0'
    const an = /^\d+$/.test(av) ? Number(av) : null
    const bn = /^\d+$/.test(bv) ? Number(bv) : null
    if (an !== null && bn !== null) {
      if (an !== bn) return an < bn ? -1 : 1
      continue
    }
    if (av !== bv) return av < bv ? -1 : 1
  }
  return 0
}

// upgradeHint 升级徽标的「v旧 → v新」注记：旧取清单里登记的版本戳（没有就退
// 回目录条目版本），新取后端给的最终可用版本 latestVersion（没有就退回目录
// 版本）。
//
// 只有「新版本严格高于旧版本」才画箭头：后端的 latestVersion 与
// updateAvailable 已同源，但数据来自缓存/npm，理论上仍可能拿到比登记版本更
// 旧的号——那时显示成「v2.180.0 → v2.179.2」就是明晃晃的降级提示，比不显示
// 更糟（2026-11-06 实测）。
function upgradeHint(c) {
  const to = c.latestVersion || c.version
  const reg = cfg.agents.find(a => a.name === (c.template?.name || c.id))
  const from = reg?.version || c.version
  if (!to || !from) return ''
  if (compareVer(to, from) <= 0) return ''
  return `（v${from} → v${to}）`
}

// 安装目录条目：后端装完会自动注册进清单（写回配置并热生效），
// 这里把返回的 agent 模板同步进本地表单，列表即刻可见。
async function installAgent(entry) {
  // 同一台不重复发；目录条目拿不到（目录还没加载完）就直接不做，别静默抛错。
  if (!entry || isPending(entry.id)) return
  pending.value = [...pending.value, entry.id]
  installOutput.value = ''
  try {
    const r = await api('POST', '/api/acp/install', { id: entry.id })
    await loadCatalog()
    if (r.agent) {
      const existing = cfg.agents.find(a => a.name === r.agent.name)
      const installed = {
        command: r.agent.command, open: true,
        argsText: (r.agent.args || []).join(', '), version: r.agent.version || '',
      }
      if (existing) Object.assign(existing, installed)
      else cfg.agents.push({ ...blankAgent(), ...installed, name: r.agent.name,
        envText: envText(r.agent.env) })
      // 装完立刻把详情页打开：新装的 agent 十有八九还没登录，登录入口就在眼前。
      const fresh = cfg.agents.find(x => x.name === r.agent.name)
      if (fresh) {
        fresh.open = true
        probeQuick(fresh)
        focusAgent(r.agent.name)
      }
    }
    sweepAuth()
    // 连点几台时消息会互相覆盖，带上名字才看得出这句说的是哪台。
    const who = r.agent?.name || entry.id
    show((r.message ? r.message + '：' : '安装完成：') + who + ' 已在清单里，点它那一行展开认证', true)
  } catch (e) {
    installOutput.value = e.output || ''
    show(entry.id + ' 安装失败：' + e.message, false)
  } finally {
    pending.value = pending.value.filter(id => id !== entry.id)
  }
}

// focusAgent 把刚装好的那台 agent 滚到眼前并高亮一下：装完人最该做的事
// 就是给它登录，这一步不做，下一句「装好了怎么用不了」就来了。
const focusAgentName = ref('')
function focusAgent(name) {
  focusAgentName.value = name
  nextTick(() => {
    const el = document.querySelector('[data-agent-name="' + name.replace(/"/g, '\\"') + '"]')
    // scrollIntoView 在个别环境（老 WebView、测试环境）不存在，缺了就跳过。
    if (el?.scrollIntoView) el.scrollIntoView({ behavior: 'smooth', block: 'center' })
  })
  setTimeout(() => {
    if (focusAgentName.value === name) focusAgentName.value = ''
  }, 4000)
}

// ---------- 认证面板 ----------
//
// agent 装好之后能不能干活，取决于它自己的登录态（ChatGPT 账号、Google 账号、
// API key…）。这块以前只有「测试」失败时在报错末尾附一句指引，属于事后
// 诸葛亮：人要先踩一次坑才知道这台还没登录。这里做成可主动查 + 可就地做。

const auth = reactive({})   // agent 名 → 面板状态
function authOf(name) {
  if (!auth[name]) {
    auth[name] = { open: false, loading: false, quick: false, status: null, probedAt: 0, detectedAt: 0,
                   vars: {}, message: '', err: '', busy: '' }
  }
  return auth[name]
}
const AUTH_STATE_TEXT = { logged_in: '已登录', logged_out: '未登录', unknown: '状态未知' }
const AUTH_KIND = { agent: '由 agent 自己认证', env_var: '填写密钥', terminal: '在终端里登录' }
// AUTH_SITE 给多站点登录的 agent（codebuddy）补上站点说明：它的四个 method id
// 是 agent 自报的，光看「Login with Google/Github」看不出那是国际站——
// 国内账号点了会跳到 codebuddy.ai，登进去也不是同一个账号体系。
// 映射来自 CLI 自己的对照表：{Chinese Site: internal, International Site: external}。
const AUTH_SITE = {
  internal: '国内站 codebuddy.cn（微信账号）',
  external: '国际站 codebuddy.ai（Google/Github 账号）',
  iOA: '腾讯内网 SSO',
  selfhosted: '企业自有域名',
}
function authSiteOf(m) { return AUTH_SITE[m.id] || '' }
function authStateText(s) { return AUTH_STATE_TEXT[s] || '未检测' }
function authStateCls(s) {
  return s === 'logged_in' ? 'ok' : s === 'logged_out' ? 'warn' : 'no'
}

// authMethods 是面板真正要渲染的认证方式。交互式 agent（codebuddy 这类）的
// 「由 agent 自己认证」一组不渲染：CLI 的 authenticate 语义是「已登录先登出再
// 登录」，已登录时点一次就掉线，而且每次多开一个登录页。这类只留「在终端里
// 登录」与「保存凭据」两条——登录同样落在 CLI 自己的凭据上，只是不经过 RPC。
function authMethods(s) {
  const list = (s && s.methods) || []
  return s && s.interactive ? list.filter(m => m.type !== 'agent') : list
}

// probeAuth 查这台 agent 的登录态与可用认证方式（会拉起一次 agent 进程，2–16 秒）。
async function probeAuth(a) {
  const p = authOf(a.name)
  p.open = true
  p.loading = true
  p.err = ''
  try {
    const r = await api('GET', '/api/acp/auth?agent=' + encodeURIComponent(a.name))
    p.status = r.status || null
    p.quick = false
    p.probedAt = Date.now()
  } catch (e) {
    p.err = e.message
    p.status = null
  } finally { p.loading = false }
}

// probeQuick 只读本机信号（环境变量 / 凭据文件 / 配置里的密钥）判登录态，不拉起
// 进程——列表徽章用它。八台 agent 各拉一次进程既慢又有副作用（非交互式的
// authenticate 会开登录页），列表不该付这个代价。
async function probeQuick(a) {
  if (!a.name) return
  const p = authOf(a.name)
  try {
    const r = await api('GET', '/api/acp/auth?agent=' + encodeURIComponent(a.name) + '&quick=1')
    // 完整探测（probeAuth）的结果更权威，别被快查覆盖。
    // 快查也是一次检测：它读到的是本机凭据信号，徽章显示「已登录」时得有个时刻。
    // 记 detectedAt 而不是 probedAt——probedAt 的含义是「刚问过 CLI」，巡检拿它
    // 判断十分钟内要不要再问一次；快查只读了本机信号，不能算问过 CLI。
    if (p.quick || !p.status) {
      p.status = r.status || null
      p.quick = true
      p.detectedAt = Date.now()
    }
  } catch { /* 徽章查失败不打扰人：详情页点「认证」还会再查 */ }
}
async function probeAllQuick() {
  await Promise.all(cfg.agents.filter(a => a.name).map(a => probeQuick(a)))
}

// sweepAuth 按队列逐台**问一次 CLI**：拉起 agent、握手、建一次会话（mode=safe，
// 全程不碰 authenticate，所以不会把人登出、也不会开登录页）。
//
// 为什么要排队：一次只问一台。八台并行会同时拉起八个 node 进程（各几十到几百
// MB），而列表只是「看一眼状态」，不值得为此打满 CPU 与内存。同一台 10 分钟内
// 不重复问，进页面时先用本地快查的答案，巡检结果回来再逐个替换。
const SWEEP_TTL = 10 * 60 * 1000
const sweeping = ref({ done: 0, total: 0 })
let sweepToken = 0

async function sweepAuth() {
  const list = cfg.agents.filter(a => a.name)
  if (!list.length) return
  const my = ++sweepToken
  sweeping.value = { done: 0, total: list.length }
  for (const a of list) {
    if (my !== sweepToken) return   // 清单变了或又起了一轮：放弃这一轮
    const p = authOf(a.name)
    const fresh = p.probedAt && Date.now() - p.probedAt < SWEEP_TTL
    if (!fresh && !p.loading) {
      try {
        const r = await api('GET', '/api/acp/auth?agent=' + encodeURIComponent(a.name) + '&mode=safe')
        if (r.status && my === sweepToken) {
          p.status = r.status
          p.quick = false
          p.probedAt = Date.now()
        }
      } catch { /* 单台问不到不影响别的 */ }
    }
    if (my === sweepToken) sweeping.value = { done: sweeping.value.done + 1, total: sweeping.value.total }
  }
  if (my === sweepToken) sweeping.value = { done: 0, total: 0 }
}

// statusOf 给列表行用的状态徽章：没查过时是「检测中」，查不出结论就如实说
// 「未检测」——不能因为本地没凭据就显示成「未登录」。
function statusOf(a) {
  const p = a.name ? authOf(a.name) : null
  const st = p && p.status
  if (!st) return { state: '', text: p && p.loading ? '检测中' : '未检测' }
  return { state: st.state, text: authStateText(st.state) }
}

// ---------- agent 展开区 ----------
// 列表行只露「是谁、怎么起、登录态」；点一行原地展开，认证/测试/删除三个操作
// 与全部字段都在展开区里——不弹窗，展开时其余 agent 仍在一屏里可比对。
function toggleAgent(a) {
  a.open = !a.open
  if (!a.open) return
  // 首次展开补一次本地快查：新加的 agent 还没有徽章。
  const p = authOf(a.name)
  if (a.name && !p.status && !p.loading) probeQuick(a)
}

// saveVars 只把填好的环境变量交给后端落进 config.yaml（不做认证动作）：
// agent 没声明 env_var 认证方式时（如 codebuddy），这是唯一能落地的入口——
// 它的凭据只认环境变量或 CLI 交互登录。
async function saveVars(a) {
  const p = authOf(a.name)
  const vars = {}
  for (const [k, v] of Object.entries(p.vars || {})) {
    if (String(v || '').trim()) vars[k] = String(v).trim()
  }
  if (!Object.keys(vars).length) { p.err = '先填一个值再保存'; return }
  p.busy = '__vars__'
  p.err = ''
  try {
    const r = await api('POST', '/api/acp/auth', { name: a.name, methodId: '', vars })
    p.message = (r.result && r.result.message) || '凭据已保存'
    const st = await api('GET', '/api/acp/auth?agent=' + encodeURIComponent(a.name))
    p.status = st.status || null
  } catch (e) {
    p.err = e.message
  } finally { p.busy = '' }
}

// runAuth 执行一次认证。env_var 型先把用户填的变量交给后端落进 config.yaml
// （填完不落盘 = 下次拉起进程时凭据不在，等于没填）。
async function runAuth(a, m) {
  const p = authOf(a.name)
  const vars = {}
  if (m.type === 'env_var') {
    for (const v of (m.vars || [])) {
      const val = (p.vars[v.name] || '').trim()
      if (!val && !v.optional) { p.err = '请先填写 ' + (v.label || v.name); return }
      if (val) vars[v.name] = val
    }
  }
  p.busy = m.id
  p.err = ''
  p.message = ''
  try {
    const r = await api('POST', '/api/acp/auth', { name: a.name, methodId: m.id, vars })
    p.message = (r.result && r.result.message) || '已处理'
    // 认证完立刻复检一次：徽章要马上反映最新状态。
    const st = await api('GET', '/api/acp/auth?agent=' + encodeURIComponent(a.name))
    p.status = st.status || null
  } catch (e) {
    p.err = e.message
  } finally { p.busy = '' }
}

// terminalCmd 拼出这台 agent 的登录命令（agent 自己的启动命令 + 认证参数）。
function terminalCmd(a, m) {
  const args = (a.argsText || '').split(',').map(s => s.trim()).filter(Boolean)
  return [a.command, ...args, ...(m.args || [])].filter(Boolean).join(' ')
}

// loginInTerminal 把登录命令交给内置终端：新开一条终端自动敲进去。
// follow 是启动命令之后还要补敲的行（如 codebuddy 的 /login——参数形式不认
// 斜杠命令，得等交互界面起来再敲）。终端只在本机可用（内核侧有回环硬闸），
// 不可用时那边会自己说明原因。
function loginInTerminal(cmd, follow) {
  if (!cmd) return
  const lines = [cmd, ...(follow || [])].filter(Boolean)
  store.terminalCommand = lines.join('\n')
  setMode('work')
  store.view = 'terminal'
  store.settingsOpen = false
}

async function copyCmd(cmd) {
  try {
    await copyText(cmd)
    toast('登录命令已复制')
  } catch {
    toast('复制失败，请手动选中命令复制', true)
  }
}

// 把目录模板追加进 agent 清单；同名已存在则只提示。
function appendTemplate(entry) {
  if (!entry.template) return
  if (cfg.agents.some(a => a.name === entry.template.name)) {
    show(`清单里已有名为「${entry.template.name}」的 agent，未重复添加`, true)
    return
  }
  const t = entry.template
  // 只有模板命令就是被探测的 CLI 时才回填绝对路径；npx/uvx 适配器模板要保留启动器。
  const command = t.command === entry.check ? (entry.path || t.command) : t.command
  cfg.agents.push({
    ...blankAgent(), open: true, name: t.name,
    command,
    argsText: (t.args || []).join(', '),
  })
  // 加进清单就直接摊开：接下来要做的是核对命令、再登录。
  probeQuick(cfg.agents[cfg.agents.length - 1])
}

async function load() {
  loadCatalog()
  loadFacade()
  loadCache()
  try {
    const r = await api('GET', '/api/acp/config')
    const a = r.acp || {}
    Object.assign(cfg, {
      enabled: !!a.enabled,
      idleKillSeconds: a.idleKillSeconds ?? 600,
      handshakeTimeoutSeconds: a.handshakeTimeoutSeconds ?? 10,
      sessionTimeoutSeconds: a.sessionTimeoutSeconds ?? 60,
      showThought: a.showThought !== false,
      oneSessionPerProcess: boolToTri(a.oneSessionPerProcess),
      // 后端回的是归一化后的值：tools 为空会补默认只读清单，勾选框直接以它为准；
      // 全部取消再保存即回到默认（落盘时与默认相同就不写 facade 段）。
      facade: {
        enabled: a.facade?.enabled !== false,
        disableAuth: !!a.facade?.disableAuth,
        tools: [...(a.facade?.tools || [])],
      },
    })
    const list = a.agents || []
    hasBuiltin.value = list.some(x => x.builtin)
    cfg.agents = list.filter(x => !x.builtin).map(x => ({
      ...blankAgent(), name: x.name, command: x.command,
      argsText: (x.args || []).join(', '), envText: envText(x.env),
      workspace: x.workspace || '', enabled: x.enabled !== false,
      degradeResume: !!x.degradeResume,
      oneSessionPerProcess: boolToTri(x.oneSessionPerProcess),
      handshakeTimeoutSeconds: x.handshakeTimeoutSeconds || 0,
      sessionTimeoutSeconds: x.sessionTimeoutSeconds || 0,
      authMethod: x.authMethod || '',
      version: x.version || '',
      // 后端探测的本机二进制实测版本：只在没有安装版本戳时有值，只读、不回传。
      detectedVersion: x.detectedVersion || '',
      // 后端给的只读字段：这台 agent 的 npx 物化目录在哪儿（空 = 没物化或走本机二进制）。
      materializedPath: x.materializedPath || '',
      facadeTools: [...(x.allowedFacadeTools || [])],
    }))
    // 列表里每台 agent 都露一个登录态徽章：先本地快查（毫秒级、不拉进程），
    // 再后台逐台问一次 CLI（safe 模式，无副作用），结果回来逐个替换。
    probeAllQuick()
    sweepAuth()
  } catch (e) { show(e.message, false) }
}

async function save() {
  busy.value = true
  try {
    const payload = {
      enabled: cfg.enabled,
      idleKillSeconds: num(cfg.idleKillSeconds, 600),
      handshakeTimeoutSeconds: num(cfg.handshakeTimeoutSeconds, 10),
      sessionTimeoutSeconds: num(cfg.sessionTimeoutSeconds, 60),
      showThought: cfg.showThought,
      oneSessionPerProcess: triToBool(cfg.oneSessionPerProcess),
      facade: {
        enabled: cfg.facade.enabled,
        disableAuth: cfg.facade.disableAuth,
        tools: [...cfg.facade.tools],
      },
      agents: cfg.agents.map(toAgent),
    }
    const r = await api('POST', '/api/acp/config', { acp: payload })
    show(r.message || '已保存', true)
    window.dispatchEvent(new CustomEvent('friday:acp-refresh'))
  } catch (e) { show(e.message, false) } finally { busy.value = false }
}
function num(v, dft) {
  const n = Math.floor(Number(v))
  return Number.isFinite(n) && n > 0 ? n : dft
}

async function test(a) {
  a.testing = true
  try {
    const r = await api('POST', '/api/acp/test', { name: a.name })
    show((a.name || 'agent') + '：' + (r.message || '握手成功'), true)
  } catch (e) { show((a.name || 'agent') + '：' + e.message, false) } finally { a.testing = false }
}
function addAgent() { cfg.agents.push({ ...blankAgent(), open: true }) }

// ---------- npm 缓存（只读） ----------
//
// 这块回答的是「我清 npm 缓存会不会把 agent 弄坏」：包管理器拉起器（npx 等）
// 的缓存被收在数据目录 npm-cache/ 下，不在 ~/.npm，所以清系统缓存与 Friday
// 无关。后端只给只读快照，没有清理接口——清理命令摆出来，人自己跑。
const cache = ref(null)
const cacheErr = ref('')
const stripOpen = ref(false)
const catalogOpen = ref(false)
async function loadCache() {
  try {
    const r = await api('GET', '/api/acp/cache')
    // 老内核没这个接口（返回体不是快照形状）：降级成一句说明，页面其余照常。
    if (!r || typeof r.totalBytes !== 'number') throw new Error('缓存信息不可用')
    cache.value = r
    cacheErr.value = ''
  } catch (e) {
    cache.value = null
    cacheErr.value = e.message || ''
  }
}

// sizeText 把字节数写成人类读的体积；等宽数字在版面上更齐。
function sizeText(n) {
  const v = Number(n) || 0
  if (v >= 1024 ** 3) return (v / 1024 ** 3).toFixed(1) + ' GB'
  if (v >= 1024 ** 2) return Math.round(v / 1024 ** 2) + ' MB'
  if (v >= 1024) return Math.round(v / 1024) + ' KB'
  return v + ' B'
}
function npxBytes() {
  return (cache.value?.npxDirs || []).reduce((s, d) => s + (d.bytes || 0), 0)
}

// 目录条目 → 已装 agent：目录条目的 template.name（或 id）就是清单里的 agent 名。
// 目录收敛：默认只列「明确支持」的精选（后端 featured）+ 已在清单里的条目，
// 其余折进「显示全部」。官方注册表有几十条没人验证过的 agent，全摊开会让人
// 挑花眼，也容易点进根本没跑通的适配器（2026-12-10 收敛范围）。
const showAllCatalog = ref(false)
const catalogShown = computed(() => showAllCatalog.value
  ? catalog.value
  : catalog.value.filter(c => c.featured || c.registered))
const catalogFolded = computed(() => catalog.value.length - catalogShown.value.length)

const catalogByAgent = computed(() => {
  const m = {}
  for (const c of catalog.value || []) {
    const k = c.template?.name || c.id
    if (k) m[k] = c
  }
  return m
})
// updatePair 给「当前 → 最新」的版本对。只有新版本确实更高才画箭头
// （与目录卡片的 upgradeHint 同口径，避免显示成降级）。
function updatePair(a) {
  const c = catalogByAgent.value[a.name]
  if (!c) return null
  const to = c.latestVersion || c.version
  const from = a.version || c.version
  if (!to || !from) return null
  // 后端已经算过「有没有新版」（官方 registry 与 npm 真值都参与），信它的口径；
  // 目录条目没这个字段时才自己比版本。
  if (c.updateAvailable === true) return { from, to }
  if (c.updateAvailable === false) return null
  return compareVer(to, from) > 0 ? { from, to } : null
}
function sourceLabel(a) {
  if (a.builtin) return '内置'
  if (catalogByAgent.value[a.name]) return '目录'
  return '手动'
}
function launchLabel(a) {
  const cmd = String(a.command || '').split('/').pop() || ''
  return ['npx', 'pnpm', 'bunx', 'uvx', 'dlx'].includes(cmd) ? 'npx 物化' : '本机二进制'
}
function materializedLabel(a) {
  const p = a.materializedPath || ''
  if (p) {
    const m = p.match(/_npx\/([^/]+)$/)
    return m ? '_npx/' + m[1] : p
  }
  return launchLabel(a) === 'npx 物化' ? '未物化（未运行过）' : '本机二进制，无物化副本'
}
// detectedAt 是这台 agent 的登录态检测时刻；没查过就说没查过。
function detectedAt(a) {
  const p = authOf(a.name)
  const at = p && (p.probedAt || p.detectedAt)
  if (!at) return '未检测'
  const d = new Date(at)
  return [d.getHours(), d.getMinutes(), d.getSeconds()].map(n => String(n).padStart(2, '0')).join(':')
}
// sourceCounts 数一遍安装来源：npx 物化（会在数据目录里落副本）与本机二进制。
const sourceCounts = computed(() => {
  let npx = 0
  let bin = 0
  for (const a of cfg.agents || []) {
    if (a.builtin) continue
    if (launchLabel(a) === 'npx 物化') npx += 1
    else bin += 1
  }
  return { npx, bin }
})
// overviewText 是窄带右侧的摘要：几台、几台登录、几台可更新、几台异常。
const overviewText = computed(() => {
  const list = cfg.agents || []
  const parts = [list.length + ' 台']
  const logged = list.filter(a => statusOf(a).state === 'logged_in').length
  const upd = list.filter(a => updatePair(a)).length
  const unknown = list.filter(a => statusOf(a).state === 'unknown').length
  if (logged) parts.push(logged + ' 已登录')
  if (upd) parts.push(upd + ' 可更新')
  if (unknown) parts.push(unknown + ' 异常')
  return parts.join(' · ')
})
// removeCmd 给「卸包」的手动命令：npx 物化副本删目录，全局 npm 包走 uninstall。
// 只是给用户复制——后端没有删包的接口，也不该有。
function removeCmd(a) {
  const p = a.materializedPath || ''
  if (p) return 'rm -rf "' + p + '"'
  const c = catalogByAgent.value[a.name]
  const cmd = c?.installCmd || ''
  if (/npm install -g/.test(cmd)) return cmd.replace('npm install -g', 'npm uninstall -g')
  return ''
}
// 移出清单：只从 config.yaml 摘掉条目并回收进程，包一律留着。
const removing = ref(null)
const removeDlg = ref(null)
function askRemove(a) {
  removing.value = a
  // 打开后把焦点交给弹窗，Esc 才接得到（与其它确认弹窗一致）。
  nextTick(() => removeDlg.value?.focus())
}
function doRemove() {
  if (!removing.value) return
  const i = cfg.agents.findIndex(x => x.name === removing.value.name)
  if (i >= 0) cfg.agents.splice(i, 1)
  removing.value = null
  show('已移出清单：包仍在磁盘上，需要时按上面的命令自己清', true)
}

onMounted(load)
</script>

<template>
  <div class="acp-settings" :aria-busy="busy">
    <!-- 保障区：先把「清 npm 缓存会不会弄坏 agent」说清楚，再说清单。 -->
    <section class="acp-strip">
      <div class="acp-strip-row">
        <span class="acp-strip-key">npm 缓存</span>
        <template v-if="cache">
          <span class="acp-strip-size">{{ sizeText(cache.totalBytes) }}</span>
          <span class="acp-strip-bar" aria-hidden="true">
            <i class="seg npx" :style="{ flexGrow: npxBytes() || 1 }"></i>
            <i class="seg cacache" :style="{ flexGrow: cache.cacacheBytes || 1 }"></i>
            <i class="seg other" :style="{ flexGrow: cache.otherBytes || 1 }"></i>
          </span>
          <span class="acp-strip-ok">✓ 清 ~/.npm 不影响这里</span>
        </template>
        <span v-else class="acp-strip-muted">缓存信息不可用{{ cacheErr ? '（' + cacheErr + '）' : '' }}</span>
        <span class="acp-strip-sum">{{ overviewText }}</span>
        <button class="acp-strip-toggle btn sm" type="button" :aria-expanded="stripOpen"
                @click="stripOpen = !stripOpen">{{ stripOpen ? '收起' : '展开详情' }}</button>
      </div>

      <div v-show="stripOpen" class="acp-strip-detail">
        <div class="acp-strip-sec">
          <div class="acp-block-head">缓存构成</div>
          <div class="acp-comp">
            <span class="acp-comp-row"><i class="sw npx"></i>npx 物化副本<b class="mono">{{ sizeText(npxBytes()) }}</b></span>
            <span class="acp-comp-row"><i class="sw cacache"></i>tarball 缓存（_cacache）<b class="mono">{{ sizeText(cache?.cacacheBytes) }}</b></span>
            <span class="acp-comp-row"><i class="sw other"></i>日志与状态文件<b class="mono">{{ sizeText(cache?.otherBytes) }}</b></span>
            <span class="acp-comp-row"><i class="sw sys"></i>系统 ~/.npm<b class="mono">不碰</b></span>
          </div>
          <p class="meta acp-coldnote">清系统 ~/.npm 不影响 Friday：包管理器拉起器（npx 等）的缓存被收在数据目录 npm-cache/ 下。
            清 tarball 缓存安全（已物化的包不受影响）；清物化副本会让那台 agent 下次启动重新下载（走 90 秒冷启动预算）。
            当前接口只读，命令要自己跑：</p>
          <code v-if="cache?.dir" class="mono acp-clean-cmd">rm -rf "{{ cache.dir }}/_cacache"</code>
        </div>

        <div v-if="cache" class="acp-strip-sec">
          <div class="acp-block-head">物化目录归属<span class="meta" style="font-weight:450">哪块是谁的</span></div>
          <div class="acp-npx-grid">
            <div v-for="d in cache.npxDirs || []" :key="d.hash" class="acp-npx-card" :class="d.kind">
              <div class="acp-npx-top">
                <span class="mono acp-npx-hash">_npx/{{ d.hash }}</span>
                <span class="mono acp-npx-size">{{ sizeText(d.bytes) }}</span>
              </div>
              <div class="acp-npx-owner">
                <template v-if="d.kind === 'agent'">{{ (d.agents || []).join('、') }} 的物化副本</template>
                <template v-else-if="d.kind === 'tooling'"><b>Friday 自己的工具链，不是 agent —— 别删</b></template>
                <template v-else>认不出来（不属于任何已配置 agent）</template>
              </div>
              <div class="acp-npx-pkgs mono">{{ (d.packages || []).slice(0, 4).join('、') }}</div>
            </div>
          </div>
        </div>

        <div class="acp-strip-sec">
          <div class="acp-block-head">安装来源</div>
          <div class="acp-comp">
            <span class="acp-comp-row">npx 物化<b class="mono">{{ sourceCounts.npx }} 台</b></span>
            <span class="acp-comp-row">本机二进制<b class="mono">{{ sourceCounts.bin }} 台</b></span>
          </div>
          <p class="meta acp-coldnote">目录里的安装命令固定执行 npm install -g &lt;包&gt;（整条经 sh -c），包装在全局 npm，不在 Friday 内部；
            启动时 npx 会按版本 pin 在上面的物化目录里再落一份副本。</p>
        </div>

        <div class="acp-strip-sec acp-policy">
          <div class="acp-block-head">策略</div>
          <label class="acp-check">
            <input v-model="cfg.enabled" type="checkbox">
            <span>启用智能体（侧栏「智能体」页；启用前先添加 agent 并点「测试」确认已登录）</span>
          </label>
          <div class="acp-grid">
            <label><span>空闲回收（秒）</span><input v-model="cfg.idleKillSeconds" type="number" min="0"></label>
            <label><span>握手超时（秒）</span><input v-model="cfg.handshakeTimeoutSeconds" type="number" min="1"></label>
            <label><span>建会话超时（秒）</span><input v-model="cfg.sessionTimeoutSeconds" type="number" min="1"
                    title="session/new 与 session/load 的等待上限：skill 表多的 agent 首启很慢，10 秒建不出会话"></label>
            <label><span>每会话独立进程</span>
              <SelectBox v-model="cfg.oneSessionPerProcess" :options="isoOptions"
                         aria-label="每会话独立进程（全局）"></SelectBox></label>
          </div>
          <label class="acp-check">
            <input v-model="cfg.showThought" type="checkbox">
            <span>显示 agent 思考流</span>
          </label>
          <p class="meta acp-coldnote">npx 这类「每次现拉包」的启动命令，第一次拉起会自动按 90 秒冷启动预算等；起过一次之后回到上面的握手值。</p>
        </div>
      </div>
    </section>

    <!-- 工具门面默认全开（后端口径：白名单为空 = 全部工具），这块先不露；
         需要调节全局/逐 agent 清单时把 facadeVisible 改成 true 即可。 -->
    <div v-if="facadeVisible" class="acp-facade">
      <div class="acp-block-head">Friday 工具门面
        <button class="btn sm" type="button" style="margin-left:8px"
                :disabled="facadeLoading" @click="loadFacade">
          {{ facadeLoading ? '刷新中…' : '刷新状态' }}</button>
      </div>
      <p class="meta">外部 agent（minimax / codex…）建会话时挂上一台 MCP server，即可直接调用勾选的 Friday 工具。
        默认只给只读清单；写文件、执行命令属审批类工具，不能经门面暴露——那类需求 agent 用自己的工具走审批卡。</p>
      <div class="acp-checks">
        <label class="acp-check"><input v-model="cfg.facade.enabled" type="checkbox"><span>启用门面</span></label>
        <label class="acp-check"><input v-model="cfg.facade.disableAuth" type="checkbox">
          <span>关闭鉴权（仅当某家 agent 不转发 Authorization 时用）</span></label>
      </div>
      <div v-if="facadeStatus" class="acp-facade-status meta">
        <span v-if="facadeStatus.url" class="mono">{{ facadeStatus.url }}</span>
        <span>tools/list {{ facadeStatus.lists }} 次 · 调用 {{ facadeStatus.calls }} 次 · 拒绝 {{ facadeStatus.rejects }} 次</span>
        <span v-if="facadeStatus.grants?.length">活授权：{{ facadeStatus.grants.map(g => g.agent || '（关鉴权）').join('、') }}</span>
      </div>
      <div class="acp-facade-tools">
        <label v-for="t in facadeTools" :key="t.name" class="acp-check">
          <input type="checkbox" :checked="globalToolChecked(t.name)"
                 @change="toggleGlobalTool(t.name)">
          <span>{{ t.name }}</span>
        </label>
        <p v-if="!facadeTools.length" class="meta">工具目录未就绪（Friday 大脑还没起工具），稍后点「刷新状态」。</p>
      </div>
      <p class="meta acp-coldnote">留空 = 全部工具（默认）；取消其中某几个才生成白名单。逐 agent 可在其卡片里单独覆盖（不勾 = 沿用这里的全局清单）。</p>
      <table v-if="facadeStatus?.records?.length" class="acp-facade-records" aria-label="最近调用">
        <thead><tr><th>时间</th><th>agent</th><th>工具</th><th>结果</th><th>详情</th></tr></thead>
        <tbody>
          <tr v-for="(r, i) in facadeStatus.records" :key="i">
            <td class="mono">{{ shortTime(r.at) }}</td>
            <td>{{ r.agent || '（关鉴权）' }}</td>
            <td class="mono">{{ r.tool }}</td>
            <td><span class="acp-outcome" :class="r.outcome">{{ outcomeText(r.outcome) }}</span></td>
            <td class="meta">{{ r.detail }}</td>
          </tr>
        </tbody>
      </table>
    </div>

    <div class="acp-agents">
      <div class="acp-block-head">已安装设备台
        <span class="meta" style="font-weight:450">{{ cfg.agents.length }} 台外部<span v-if="hasBuiltin"> + 1 台内置</span></span>
        <button class="btn sm" type="button" style="margin-left:auto" @click="addAgent"
                title="手动写启动命令与参数；官方目录在下方「可安装目录」里">+ 添加 agent</button>
        <span v-if="sweeping.total" class="meta" style="font-weight:450">后台核对中 {{ sweeping.done }}/{{ sweeping.total }}…</span>
      </div>
      <p v-if="hasBuiltin" class="meta acp-builtin-hint">
        工作区的「新建会话」里还多一台 <b>friday（内置）</b>：一轮对话直接交给内置大脑，
        模型与权限用本页上方的全局设置。它是代码给的，不写进 config.yaml，所以不在下面这份可编辑清单里。
      </p>
      <div v-for="(a, i) in cfg.agents" :key="i" class="acp-agent"
           :class="{ 'acp-agent-focus': focusAgentName === a.name }"
           :data-agent-name="a.name">
        <div class="acp-plate-head">
          <button class="acp-agent-row acp-plate-id" type="button"
                  :aria-expanded="a.open ? 'true' : 'false'" :aria-controls="`acp-agent-body-${i}`"
                  :aria-label="`展开 ${a.name || '未命名 agent'} 的设置`" @click="toggleAgent(a)">
            <span class="acp-plate-name">{{ a.name || '未命名 agent' }}</span>
            <span class="acp-plate-src">{{ sourceLabel(a) }}</span>
            <span v-if="!a.enabled" class="acp-agent-tag">已停用</span>
            <span class="acp-plate-ver">
              <template v-if="updatePair(a)">v{{ updatePair(a).from }} <span class="acp-arrow">→</span> <b>v{{ updatePair(a).to }}</b></template>
              <template v-else-if="a.version">v{{ a.version }}</template>
              <template v-else-if="a.detectedVersion"><span class="acp-ver-detected" :title="'本机二进制实测版本（--version 读出），不是安装登记戳；二进制升级后自动变化'">v{{ a.detectedVersion }}<em class="acp-ver-probe">实测</em></span></template>
              <template v-else>版本未记录</template>
            </span>
          </button>
          <div class="acp-plate-acts">
            <button v-if="updatePair(a)" class="btn sm primary" type="button"
                    :disabled="isPending(catalogByAgent[a.name]?.id)"
                    :aria-busy="isPending(catalogByAgent[a.name]?.id)"
                    @click="installAgent(catalogByAgent[a.name])">{{ pendingLabel(catalogByAgent[a.name]?.id, '更新中…') || '更新' }}</button>
            <span v-else-if="a.version" class="acp-plate-latest">已是最新</span>
            <!-- 已登录的 agent 不再露「登录」：下面徽章已经是绿色的「已登录」，
                 再摆一个按钮只会让人以为还要登一次。要重新登录/换账号时点「⋯」
                 展开，展开区的「认证」照样能重新探测并打开认证面板。 -->
            <button v-if="statusOf(a).state !== 'logged_in'" class="btn sm" type="button"
                    @click="probeAuth(a)">登录</button>
            <button class="btn sm" type="button" :disabled="a.testing || !a.name" @click="test(a)">{{ a.testing ? '测试中…' : '测试' }}</button>
            <button class="btn sm" type="button" :aria-expanded="a.open ? 'true' : 'false'"
                    :aria-controls="`acp-agent-body-${i}`" @click="toggleAgent(a)">⋯</button>
          </div>
        </div>
        <div class="acp-plate-facts">
          <span class="acp-auth-badge" :class="authStateCls(statusOf(a).state)"
                :title="authOf(a.name).status?.message || '点开详情查看登录态'">{{ statusOf(a).text }}</span>
          <span class="meta">认证检测 {{ detectedAt(a) }}</span>
          <span class="meta mono">物化 {{ materializedLabel(a) }}</span>
          <span class="meta">启动 {{ launchLabel(a) }}</span>
          <span v-if="a.facadeTools?.length" class="acp-agent-tag"
                :title="`可调用 Friday 工具：${a.facadeTools.join('、')}`">Friday 工具 ×{{ a.facadeTools.length }}</span>
        </div>
        <!-- 展开区：认证 / 测试 / 移出清单三个操作，加上认证面板与全部字段。
             点标题行原地开合，不再弹窗（弹窗会遮住其它 agent，也比对不了）。 -->
        <div v-if="a.open" :id="`acp-agent-body-${i}`" class="acp-agent-detail">
          <div class="acp-agent-acts">
            <button class="btn sm primary" type="button"
                    :disabled="!a.name || authOf(a.name).loading" @click="probeAuth(a)">
              {{ authOf(a.name).loading ? '检测中…' : '认证' }}</button>
            <button class="btn sm" type="button" :disabled="a.testing || !a.name" @click="test(a)">
              {{ a.testing ? '测试中…' : '测试' }}</button>
            <button class="btn sm danger" type="button" @click="askRemove(a)">移出清单</button>
          </div>
        <!-- 认证面板：登录态 + 可选的认证方式（点「认证」展开） -->
        <div v-if="authOf(a.name).open" class="acp-auth">
          <div class="acp-auth-head">
            <span class="acp-auth-badge" :class="authStateCls(authOf(a.name).status?.state)">
              {{ authOf(a.name).status ? authStateText(authOf(a.name).status.state) : '未检测' }}</span>
            <span class="meta">{{ authOf(a.name).loading ? '正在检测登录态…'
              : (authOf(a.name).status?.message || '点「重新检测」查这台 agent 的登录态') }}</span>
            <button class="btn sm" type="button" :disabled="authOf(a.name).loading" @click="probeAuth(a)">重新检测</button>
          </div>
          <p v-if="authOf(a.name).err" class="acp-auth-err">{{ authOf(a.name).err }}</p>
          <p v-if="authOf(a.name).message" class="acp-auth-msg">{{ authOf(a.name).message }}</p>
          <p v-if="authOf(a.name).status?.hint" class="meta acp-auth-hint">{{ authOf(a.name).status.hint }}</p>
          <a v-if="authOf(a.name).status?.link" class="acp-auth-link"
             :href="authOf(a.name).status.link" target="_blank" rel="noreferrer">去获取凭据（API Key）↗</a>
          <div v-if="authOf(a.name).status?.command" class="acp-auth-cmd">
            <code class="mono">{{ authOf(a.name).status.command }}</code>
            <button class="btn sm" type="button" @click="copyCmd(authOf(a.name).status.command)">复制</button>
            <button class="btn sm" type="button"
                    @click="loginInTerminal(authOf(a.name).status.command, authOf(a.name).status.follow)">在终端里登录</button>
          </div>
          <p v-if="authOf(a.name).status?.creds?.length" class="meta">
            凭据文件：{{ authOf(a.name).status.creds.join('、') }}</p>
          <!-- 推荐的环境变量：agent 不声明 env_var 认证方式时（如 codebuddy），
               这是唯一能落地的入口——填进去落到该 agent 的环境变量里。 -->
          <div v-if="authOf(a.name).status?.suggestedVars?.length" class="acp-auth-vars">
            <label v-for="v in authOf(a.name).status.suggestedVars" :key="v">
              <span>{{ v }}</span>
              <input v-model="authOf(a.name).vars[v]" type="password" :placeholder="v" autocomplete="off">
            </label>
            <div class="acp-auth-acts">
              <button class="btn sm primary" type="button" :disabled="authOf(a.name).busy === '__vars__'"
                      @click="saveVars(a)">
                {{ authOf(a.name).busy === '__vars__' ? '保存中…' : '保存凭据' }}</button>
            </div>
          </div>
          <div v-for="m in authMethods(authOf(a.name).status)" :key="m.id" class="acp-auth-method">
            <div class="acp-auth-method-head">
              <b>{{ m.name }}</b>
              <span class="acp-auth-kind">{{ AUTH_KIND[m.type] || m.type }}</span>
              <span v-if="authSiteOf(m)" class="meta">{{ authSiteOf(m) }}</span>
              <span v-if="m.description" class="meta">{{ m.description }}</span>
            </div>
            <div v-if="m.type === 'env_var'" class="acp-auth-vars">
              <label v-for="v in m.vars || []" :key="v.name">
                <span>{{ v.label || v.name }}<em v-if="v.optional">（可选）</em></span>
                <input v-model="authOf(a.name).vars[v.name]" :type="v.secret ? 'password' : 'text'"
                       :placeholder="v.name" autocomplete="off">
              </label>
              <a v-if="m.link" :href="m.link" target="_blank" rel="noreferrer">获取凭据</a>
            </div>
            <div class="acp-auth-acts">
              <button v-if="m.type !== 'terminal'" class="btn sm primary" type="button"
                      :disabled="authOf(a.name).busy === m.id" @click="runAuth(a, m)">
                {{ authOf(a.name).busy === m.id ? '认证中…' : (m.type === 'env_var' ? '保存并认证' : '立即认证') }}</button>
              <button v-else class="btn sm" type="button"
                      @click="loginInTerminal(terminalCmd(a, m))">在终端里登录</button>
            </div>
          </div>
        </div>
        <div class="acp-agent-body">
          <div class="acp-grid">
            <label><span>名称</span><input v-model="a.name" placeholder="codex"></label>
            <label><span>启动命令</span><input v-model="a.command" placeholder="npx 或绝对路径"></label>
            <label><span>参数（逗号分隔）</span><input v-model="a.argsText" placeholder='-y, @zed-industries/codex-acp'></label>
            <label><span>握手超时覆盖（秒，0=全局）</span><input v-model="a.handshakeTimeoutSeconds" type="number" min="0"></label>
            <label><span>建会话超时覆盖（秒，0=全局）</span><input v-model="a.sessionTimeoutSeconds" type="number" min="0"
                    title="该 agent 首启列 skill 表/初始化很慢时调大这一项，不必动全局"></label>
            <label><span>预认证方法（可选）</span><input v-model="a.authMethod" placeholder="qodercli-login"
                    title="握手后显式调用的 ACP authenticate 方法 id，留空则不调用。qoder 不调它时模型清单为空"></label>
          </div>
          <label class="acp-env"><span>额外环境变量（每行 K=V）</span>
            <textarea v-model="a.envText" rows="2" placeholder="API_KEY=sk-..."></textarea></label>
          <div class="acp-checks">
            <label class="acp-check"><input v-model="a.enabled" type="checkbox"><span>启用</span></label>
            <label class="acp-check"><input v-model="a.degradeResume" type="checkbox">
              <span>会话恢复不可靠（重开对话不再尝试重接，直接新开并标注）</span></label>
            <label class="acp-check"><span>每会话独立进程</span>
              <SelectBox v-model="a.oneSessionPerProcess" :options="isoAgentOptions" compact
                         aria-label="每会话独立进程"></SelectBox></label>
          </div>
          <div v-if="facadeVisible" class="acp-facade-agent">
            <span class="acp-facade-agent-label">Friday 工具白名单（不勾 = 沿用全局清单）</span>
            <div class="acp-facade-tools">
              <label v-for="t in facadeTools" :key="t.name" class="acp-check">
                <input type="checkbox" :checked="a.facadeTools.includes(t.name)"
                       @change="toggleIn(a.facadeTools, t.name)">
                <span>{{ t.name }}</span>
              </label>
            </div>
          </div>
        </div>
        </div>
      </div>
    </div>

    <section class="acp-catalog">
      <button class="acp-catalog-head" type="button" :aria-expanded="catalogOpen"
              @click="catalogOpen = !catalogOpen">
        <span class="acp-catalog-title">可安装目录</span>
        <span class="meta">官方 registry {{ catalog.length }} 条</span>
        <span class="acp-catalog-toggle">{{ catalogOpen ? '收起' : '展开' }}</span>
      </button>
      <div v-show="catalogOpen" class="acp-catalog-body">
      <div class="acp-catalog-tools">
        <button class="btn sm" type="button" :disabled="refreshing" @click="refreshCatalog">
          {{ refreshing ? '刷新中…' : '刷新官方目录' }}</button>
        <button v-if="catalogFolded || showAllCatalog" class="btn sm" type="button"
                @click="showAllCatalog = !showAllCatalog">
          {{ showAllCatalog ? '只看精选' : `显示全部 ${catalog.length} 条` }}</button>
        <span class="meta" v-if="!showAllCatalog && catalogFolded">
          默认展示 {{ catalogShown.length }} 条（精选 + 已在清单），折起 {{ catalogFolded }} 条未接入的 agent
        </span>
      </div>
      <div class="acp-catalog-grid">
        <div v-for="c in catalogShown" :key="c.id" class="acp-cat-card">
          <div class="acp-cat-top">
            <b>{{ c.name }}<span v-if="c.version" class="acp-cat-ver"> v{{ c.version }}</span></b>
            <span v-if="c.supported === false" class="acp-cat-badge no">本平台无分发包</span>
            <span v-else-if="c.updateAvailable" class="acp-cat-badge warn">可升级{{ upgradeHint(c) }}</span>
            <span v-else-if="c.registered" class="acp-cat-badge ok">已添加</span>
            <span v-else-if="c.installed" class="acp-cat-badge ok">已安装</span>
            <span v-else class="acp-cat-badge no">未安装</span>
          </div>
          <div class="meta">{{ c.description }}</div>
          <div class="acp-cat-acts">
            <button v-if="c.supported === false" class="btn sm" type="button" disabled>不可安装</button>
            <button v-else-if="c.updateAvailable" class="btn sm primary" type="button"
                    :disabled="isPending(c.id)" @click="installAgent(c)">
              {{ pendingLabel(c.id, '升级中…') || '一键升级' }}</button>
            <button v-else-if="!c.installed" class="btn sm primary" type="button"
                    :disabled="isPending(c.id)" @click="installAgent(c)">
              {{ pendingLabel(c.id, '安装中…（最长 5 分钟）') || '一键安装' }}</button>
            <button v-else-if="!c.registered" class="btn sm" type="button" @click="appendTemplate(c)">添加到清单</button>
          </div>
          <div v-if="c.installed && c.path" class="meta mono acp-cat-path">{{ c.path }}</div>
          <div v-if="c.installCmd" class="acp-cat-install mono">安装会执行：{{ c.installCmd }}</div>
        </div>
      </div>
      </div>
    </section>

    <div class="acp-save-bar">
      <span class="msg" :class="msg.cls">{{ msg.text }}</span>
      <button class="btn primary" type="button" :disabled="busy" @click="save">{{ busy ? '保存中…' : '保存并生效' }}</button>
    </div>
    <pre v-if="installOutput" class="acp-install-output" aria-label="安装命令输出">{{ installOutput }}</pre>
  </div>

  <!-- 移出清单的确认：说清会做什么、不会做什么。包一律留着——删包是另一件事，
       后端没有那个能力，这里只给可复制的命令。 -->
  <Teleport to="body">
    <div v-if="removing" class="dlg-mask" @click.self="removing = null">
      <div ref="removeDlg" class="dlg dlg-confirm" role="dialog" aria-modal="true" tabindex="-1"
           aria-labelledby="acp-rm-title" @keydown.esc="removing = null">
        <!-- .dlg 是横向 flex，头/正文/脚靠 .dlg-form 这层竖排起来（与其它弹窗同一套骨架）。 -->
        <div class="dlg-form">
          <header class="dlg-head">
            <h3 class="dlg-title" id="acp-rm-title">把 {{ removing.name || '未命名 agent' }} 移出清单？</h3>
            <button class="set-close" type="button" aria-label="关闭" @click="removing = null">
              <svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2"
                   stroke-linecap="round" aria-hidden="true"><path d="M18 6 6 18M6 6l12 12"/></svg>
            </button>
          </header>
          <div class="dlg-body acp-rm-body">
            <p>会做：从 config.yaml 移出这台 agent 的条目，并回收它的进程（正在进行的对话会中断，上下文会丢）。</p>
            <p><b>不会做</b>：不卸载任何 npm 包，也不删除它的物化副本。包仍在磁盘上，需要时按下面的命令自己清：</p>
            <p v-if="removeCmd(removing)" class="mono acp-rm-cmd">{{ removeCmd(removing) }}</p>
            <p v-else class="meta">这台不是包管理器装的，没有包可卸。</p>
          </div>
          <footer class="dlg-foot">
            <div class="dlg-btns">
              <button class="btn" type="button" @click="removing = null">取消</button>
              <button class="btn danger" type="button" @click="doRemove">移出清单</button>
            </div>
          </footer>
        </div>
      </div>
    </div>
  </Teleport>
</template>

<style scoped>
.acp-catalog { margin-top: 20px; }
.acp-block-head { font-size: 13px; font-weight: 650; margin-bottom: 8px; }
.acp-catalog-grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(240px, 1fr)); gap: 10px; }
.acp-cat-card { border: 1px solid var(--border); border-radius: 12px; padding: 10px 12px;
                display: flex; flex-direction: column; gap: 6px; }
.acp-cat-top { display: flex; align-items: center; justify-content: space-between; gap: 8px; }
.acp-cat-top b { font-size: 13px; }
.acp-cat-badge { font-size: 11px; padding: 2px 8px; border-radius: 999px; }
.acp-cat-badge.ok { background: rgba(22, 163, 74, .12); color: #16A34A; }
.acp-cat-badge.no { background: rgba(127, 127, 127, .14); color: var(--muted-fg); }
.acp-cat-badge.warn { background: rgba(217, 119, 6, .14); color: #D97706; }
.acp-cat-ver { font-weight: 450; color: var(--muted-fg); font-size: 11px; }
.acp-cat-acts { display: flex; gap: 8px; margin-top: 2px; }
.acp-cat-path { font-size: 11px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.acp-global { display: flex; flex-direction: column; gap: 10px; margin-bottom: 16px; }
.acp-check { display: flex; align-items: center; gap: 8px; font-size: 13px; cursor: pointer; }
.acp-grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(180px, 1fr)); gap: 10px; }
.acp-coldnote { margin: 8px 0 0; font-size: 11.5px; line-height: 1.55; }
.acp-grid label, .acp-env { display: flex; flex-direction: column; gap: 4px; font-size: 12px; }
.acp-grid input, .acp-env textarea {
  font: inherit; font-size: 13px; padding: 7px 9px; border: 1px solid var(--border-strong);
  border-radius: 8px; background: var(--bg); color: var(--fg); }
.acp-env { margin-top: 8px; }
.acp-agents { display: flex; flex-direction: column; gap: 10px; align-items: flex-start; }
.acp-builtin-hint { width: 100%; max-width: 76ch; margin: 0; font-size: 11.5px; line-height: 1.55; }
.acp-agent { width: 100%; border: 1px solid var(--border); border-radius: 12px; padding: 12px 14px;
             display: flex; flex-direction: column; gap: 10px; }
.acp-agent-caret { color: var(--muted-fg); font-size: 15px; line-height: 1;
  transition: transform .12s ease; }
.acp-agent-caret.open { transform: rotate(90deg); }
.acp-agent-tag { flex: none; font-size: 11px; padding: 1px 7px; border-radius: 999px;
  background: rgba(127, 127, 127, .14); color: var(--muted-fg); }
.acp-agent-sum { flex: 1; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
/* 列表行：整行可点，右侧常驻登录态徽章——不点开也能看出哪台登录过。 */
.acp-agent-row { width: 100%; display: flex; align-items: center; gap: 8px;
  padding: 2px 0; border: 0; background: none; color: inherit; font: inherit;
  text-align: left; cursor: pointer; }
.acp-agent-row:hover b { text-decoration: underline; }
/* 展开区：三个操作固定在认证面板与字段上方；原地展开，不弹窗。 */
.acp-agent-detail { display: flex; flex-direction: column; gap: 10px; }
.acp-agent-acts { display: flex; gap: 8px; flex-wrap: wrap;
  padding-bottom: 10px; border-bottom: 1px solid var(--border); }
.acp-agent-body { display: flex; flex-direction: column; gap: 10px; }
.acp-checks { display: flex; gap: 18px; flex-wrap: wrap; }
/* 工具门面卡片：状态行、勾选网格、调用记录表。 */
.acp-facade { display: flex; flex-direction: column; gap: 10px; margin-bottom: 18px;
              border: 1px solid var(--border); border-radius: 12px; padding: 12px 14px; }
.acp-facade-status { display: flex; gap: 14px; flex-wrap: wrap; margin: 0; font-size: 11.5px; }
.acp-facade-tools { display: grid; grid-template-columns: repeat(auto-fit, minmax(150px, 1fr));
                    gap: 6px 14px; }
.acp-facade-records { width: 100%; border-collapse: collapse; font-size: 12px; }
.acp-facade-records th { text-align: left; font-weight: 600; font-size: 11px;
                         color: var(--muted-fg); padding: 4px 8px 4px 0; }
.acp-facade-records td { padding: 4px 8px 4px 0; border-top: 1px solid var(--border);
                         vertical-align: top; }
.acp-outcome { font-size: 11px; padding: 1px 8px; border-radius: 999px; }
.acp-outcome.ok { background: rgba(22, 163, 74, .12); color: #16A34A; }
.acp-outcome.error, .acp-outcome.timeout { background: rgba(217, 119, 6, .14); color: #D97706; }
.acp-outcome.denied { background: rgba(127, 127, 127, .14); color: var(--muted-fg); }
/* agent 卡片里的逐 agent 白名单。 */
.acp-facade-agent { display: flex; flex-direction: column; gap: 6px; }
.acp-facade-agent-label { font-size: 12px; color: var(--muted-fg); }
.acp-install-output { margin: 8px 0 0; padding: 10px 12px; max-height: 240px; overflow: auto;
  border: 1px solid var(--border); border-radius: 10px; background: var(--bg-subtle);
  font: 11.5px/1.55 ui-monospace, SFMono-Regular, Menlo, monospace; white-space: pre-wrap;
  word-break: break-word; color: var(--muted-fg); }
/* 刚装好的那台 agent：描边高亮一下，提示「该做的是登录」。 */
.acp-agent-focus { border-color: var(--accent, #2563eb); box-shadow: 0 0 0 3px rgba(37, 99, 235, .12); }
/* 认证面板：登录态徽章 + 认证方式（密钥输入 / 立即认证 / 去终端登录）。 */
.acp-auth { display: flex; flex-direction: column; gap: 8px; padding: 10px 12px;
            border: 1px solid var(--border); border-radius: 10px; background: var(--bg-subtle); }
.acp-auth-head { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.acp-auth-badge { flex: none; font-size: 11px; padding: 2px 8px; border-radius: 999px; }
.acp-auth-badge.ok { background: rgba(22, 163, 74, .12); color: #16A34A; }
.acp-auth-badge.warn { background: rgba(217, 119, 6, .14); color: #D97706; }
.acp-auth-badge.no { background: rgba(127, 127, 127, .14); color: var(--muted-fg); }
.acp-auth-err { margin: 0; font-size: 12px; color: #D97706; }
.acp-auth-msg { margin: 0; font-size: 12px; color: var(--fg); }
.acp-auth-hint { margin: 0; }
.acp-auth-link { align-self: flex-start; font-size: 12px; color: var(--accent, #2563eb); text-decoration: none; }
.acp-auth-link:hover { text-decoration: underline; }
.acp-auth-cmd { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.acp-auth-cmd code { font-size: 12px; padding: 3px 8px; border-radius: 6px;
                     border: 1px solid var(--border); background: var(--bg); }
.acp-auth-method { display: flex; flex-direction: column; gap: 6px; padding-top: 8px;
                   border-top: 1px solid var(--border); }
.acp-auth-method-head { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; font-size: 13px; }
.acp-auth-kind { font-size: 11px; color: var(--muted-fg); }
.acp-auth-vars { display: flex; flex-direction: column; gap: 6px; }
.acp-auth-vars label { display: flex; flex-direction: column; gap: 3px; font-size: 12px; }
.acp-auth-vars input { font: inherit; font-size: 13px; padding: 6px 8px;
                       border: 1px solid var(--border-strong); border-radius: 8px;
                       background: var(--bg); color: var(--fg); }
.acp-auth-vars em { font-style: normal; color: var(--muted-fg); }
.acp-auth-acts { display: flex; gap: 8px; }
/* 保障区窄带：先把「清 npm 缓存会不会弄坏 agent」说清，再说清单。 */
.acp-strip { border: 1px solid var(--border); border-radius: 12px; padding: 10px 14px; margin-bottom: 16px; }
.acp-strip-row { display: flex; align-items: center; gap: 12px; flex-wrap: wrap; }
.acp-strip-key { font-size: 13px; font-weight: 650; }
.acp-strip-size { font-size: 13px; font-variant-numeric: tabular-nums; }
.acp-strip-bar { display: flex; width: 120px; height: 4px; border-radius: 999px; overflow: hidden; background: var(--bg-subtle); }
.acp-strip-bar .seg { display: block; height: 100%; }
.acp-strip-bar .seg.npx { background: var(--accent, #2563eb); }
.acp-strip-bar .seg.cacache { background: var(--muted-fg); opacity: .45; }
.acp-strip-bar .seg.other { background: var(--border-strong); }
.acp-strip-ok { font-size: 12px; color: var(--ok); }
.acp-strip-muted { font-size: 12px; color: var(--muted-fg); }
.acp-strip-sum { font-size: 12px; color: var(--muted-fg); font-variant-numeric: tabular-nums; }
.acp-strip-toggle { margin-left: auto; }
.acp-strip-detail { margin-top: 12px; padding-top: 12px; border-top: 1px solid var(--border);
                    display: flex; flex-direction: column; gap: 16px; }
.acp-strip-sec { display: flex; flex-direction: column; gap: 8px; }
.acp-comp { display: grid; grid-template-columns: repeat(auto-fit, minmax(200px, 1fr)); gap: 6px 18px; }
.acp-comp-row { display: flex; align-items: center; gap: 8px; font-size: 12px; color: var(--muted-fg); }
.acp-comp-row b { margin-left: auto; color: var(--fg); font-weight: 600; font-variant-numeric: tabular-nums; }
.acp-comp-row .sw { width: 8px; height: 8px; border-radius: 2px; flex: none; }
.acp-comp-row .sw.npx { background: var(--accent, #2563eb); }
.acp-comp-row .sw.cacache { background: var(--muted-fg); opacity: .45; }
.acp-comp-row .sw.other { background: var(--border-strong); }
.acp-comp-row .sw.sys { background: transparent; border: 1px dashed var(--border-strong); }
.acp-clean-cmd { display: inline-block; font-size: 11.5px; padding: 3px 8px; border-radius: 6px;
                 border: 1px solid var(--border); background: var(--bg); word-break: break-all; }
.acp-npx-grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(240px, 1fr)); gap: 10px; }
.acp-npx-card { border: 1px solid var(--border); border-radius: 10px; padding: 10px 12px;
                display: flex; flex-direction: column; gap: 6px; }
.acp-npx-card.tooling { border-color: var(--warn-border, #FDE9B8); }
.acp-npx-top { display: flex; align-items: center; justify-content: space-between; gap: 8px; }
.acp-npx-hash { font-size: 11.5px; }
.acp-npx-size { font-size: 11.5px; color: var(--muted-fg); font-variant-numeric: tabular-nums; }
.acp-npx-owner { font-size: 12px; }
.acp-npx-card.tooling .acp-npx-owner { color: var(--warn); }
.acp-npx-pkgs { font-size: 11px; color: var(--faint-fg); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.acp-policy { display: flex; flex-direction: column; gap: 10px; }

/* 设备铭牌：身份、版本、认证、物化、启动——一行说完「它是谁、能不能用、在哪」。 */
.acp-plate-head { display: flex; align-items: center; gap: 12px; flex-wrap: wrap; }
.acp-plate-id { flex: 1; min-width: 0; display: flex; align-items: center; gap: 8px; flex-wrap: wrap;
                border: 0; background: none; color: inherit; font: inherit; text-align: left;
                cursor: pointer; padding: 0; }
.acp-plate-name { font-weight: 650; font-size: 14px; }
.acp-plate-src { font-size: 11px; padding: 1px 7px; border-radius: 999px;
                 background: rgba(127,127,127,.14); color: var(--muted-fg); }
.acp-plate-ver { font-size: 12px; color: var(--muted-fg); font-variant-numeric: tabular-nums; }
.acp-plate-ver b { color: var(--fg); }
/* 实测版本：可真值但没经过安装流程（无版本戳），用一个小标区分，别让人误以为能点「更新」 */
.acp-ver-detected { display: inline-flex; align-items: baseline; gap: 4px; }
.acp-ver-probe { font-style: normal; font-size: 10px; padding: 0 4px; border-radius: 4px;
                 border: 1px solid var(--border); color: var(--faint-fg); }
.acp-arrow { color: var(--faint-fg); padding: 0 2px; }
.acp-plate-latest { font-size: 11.5px; color: var(--faint-fg); }
.acp-plate-acts { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.acp-plate-facts { display: flex; align-items: center; gap: 14px; flex-wrap: wrap; margin-top: 8px; }
.acp-plate-facts .meta { font-size: 11.5px; }

/* 目录折成一行：官方 registry 是次级内容，别跟设备台抢第一屏。 */
.acp-catalog-head { width: 100%; display: flex; align-items: center; gap: 12px; padding: 10px 14px;
                    border: 1px solid var(--border); border-radius: 12px; background: none; color: inherit;
                    font: inherit; font-size: 13px; text-align: left; cursor: pointer; }
.acp-catalog-title { font-weight: 650; }
.acp-catalog-toggle { margin-left: auto; font-size: 12px; color: var(--muted-fg); }
.acp-catalog-body { margin-top: 10px; display: flex; flex-direction: column; gap: 10px; }
.acp-catalog-tools { display: flex; gap: 8px; }
.acp-cat-install { font-size: 11px; color: var(--muted-fg); word-break: break-all; }

/* 保存条常驻底部：后端契约是整份配置一次落盘，按钮弱化但一直够得着。
   底色必须跟设置面板同一块表面：面板是半透明+模糊，条用纯色 --bg 会在上面叠出一条黑带；
   条自己得是不透明版（--set-surface-solid），否则滚到它下面的那行字会透出来。
   sticky 的可视矩形是滚动容器的内容盒，容器有下内边距时条会悬在半空、下面露出半行内容，
   所以把这段内边距补进条自己的下内边距，再用同名变量把 bottom 抵消掉，让它贴齐面板底边。 */
.acp-save-bar { position: sticky; bottom: calc(-1 * var(--set-scroll-pad-b, 0px)); z-index: 2;
                display: flex; align-items: center; gap: 12px; margin-top: 16px;
                padding: 10px 0 calc(10px + var(--set-scroll-pad-b, 0px));
                background: var(--set-surface-solid); border-top: 1px solid var(--border); }
.acp-save-bar .msg { flex: 1; }
/* 确认弹窗正文：两段结论之间留气口；手动清包的命令做成一块代码条，别混进正文里。 */
.acp-rm-body p + p { margin-top: 10px; }
.acp-rm-cmd { font-size: 11.5px; line-height: 1.6; word-break: break-all; margin-top: 10px;
              padding: 8px 10px; border: 1px solid var(--border); border-radius: 8px;
              background: var(--bg-subtle); }

@media (max-width: 760px) {
  .acp-strip-row { gap: 8px; }
  .acp-strip-toggle { margin-left: 0; }
  .acp-plate-head { gap: 8px; }
}
</style>
