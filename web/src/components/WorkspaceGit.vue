<script setup>
// WorkspaceGit 是工作区「Git 管理」面板：顶部是仓库概览（当前分支、领先落后、
// 各类改动计数），下面拆成若干子页——改动 / 分支 / Worktree / 历史 / 记录。
// 每个子页只管自己那块数据，父面板只管概览、写操作排队与操作记录。
//
// 与验证面板同一条原则：写操作不直接落地。POST /git/ops 只是把命令排进审批队列
// （state=awaiting），用户到审批卡上点「批准」才真正执行。所以本组件不能在
// POST 返回时就宣称「已提交」，只能老老实实轮询 GET /git/ops，等这条 op 走到
// 终态（ok / failed / denied / error）再刷新仓库状态并把结果讲清楚。
//
// 只读查询不设闸（它不改仓库），所以状态/分支/worktree/历史可以直接拉。
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import { api } from '../api.js'
import { opLabel } from './git/git-labels.js'
import WorkspaceGitChanges from './git/WorkspaceGitChanges.vue'
import WorkspaceGitBranches from './git/WorkspaceGitBranches.vue'
import WorkspaceGitWorktrees from './git/WorkspaceGitWorktrees.vue'
import WorkspaceGitLog from './git/WorkspaceGitLog.vue'
import WorkspaceGitOps from './git/WorkspaceGitOps.vue'

const props = defineProps({
  thread: { type: Object, default: null },
  messages: { type: Array, default: () => [] },
  // 轮询间隔做成 prop 只是为了测试能用毫秒级间隔跑轮询；面板本身不传，用默认 1.5 秒。
  pollInterval: { type: Number, default: 1500 },
})

// 子页清单：加一个新子页只改这一处。
const SUB_TABS = [
  { id: 'changes', label: '改动' },
  { id: 'branches', label: '分支' },
  { id: 'worktrees', label: 'Worktree' },
  { id: 'log', label: '历史' },
  { id: 'ops', label: '记录' },
]
const tab = ref('changes')

const status = ref(null)
const ops = ref([])
const error = ref('')
const notice = ref('')
const noticeKind = ref('info')
const busy = ref(false)
// refreshToken：写操作落地后 +1，各子页 watch 它来重拉自己的数据。
const refreshToken = ref(0)

// 四个请求各带一个代号：切会话后旧回包必须作废，否则上一个仓库的状态会盖到当前面板上。
let statusGen = 0
let opsGen = 0

const TERMINAL = ['ok', 'failed', 'denied', 'error']
const ACTIVE = ['awaiting', 'running']

// waitOpId：正在等它落地的那个 op。轮询只盯它，终态一到就收工并刷新仓库。
let waitOpId = ''
let pollTimer = null
// waitDeadline：等一个 op 的上限。列表里迟迟不出现它（后端还没登记）也不能
// 无限轮询下去，超时就放弃等待并把状态留在操作记录里。
let waitDeadline = 0

// pendingOps：还在等批准或还在跑的写操作条数（显示在「记录」角标上）。
const pendingOps = computed(() => ops.value.filter(o => ACTIVE.includes(o.state)).length)

async function loadStatus() {
  const th = props.thread
  if (!th?.id) return
  const g = ++statusGen
  try {
    const r = await api('GET', `/api/acp/threads/${th.id}/git/status`)
    if (g !== statusGen) return
    status.value = r.status || null
  } catch (e) {
    if (g !== statusGen) return
    error.value = e.message || String(e)
  }
}

async function loadOps() {
  const th = props.thread
  if (!th?.id) return
  const g = ++opsGen
  try {
    const r = await api('GET', `/api/acp/threads/${th.id}/git/ops`)
    if (g !== opsGen) return
    ops.value = r.ops || []
    // 盯着的那条 op 到终态了就收工：停轮询、刷新仓库、把结果讲出来。
    if (waitOpId) {
      const mine = ops.value.find(o => o.id === waitOpId)
      if (mine && TERMINAL.includes(mine.state)) {
        waitOpId = ''
        stopPolling()
        onOpFinished(mine)
      }
    }
    ensurePolling()
  } catch (e) {
    if (g !== opsGen) return
    error.value = e.message || String(e)
  }
}

// ensurePolling：还有待批/在跑的 op，或正在等某条 op 落地时才轮询，
// 都结束了就停，不空转网络。
function ensurePolling() {
  if (waitOpId && Date.now() > waitDeadline) {
    // 等太久了：不再追这条 op，避免面板一直转圈
    waitOpId = ''
  }
  if (pendingOps.value > 0 || waitOpId) {
    if (!pollTimer) pollTimer = setInterval(loadOps, Math.max(50, props.pollInterval || 1500))
    return
  }
  stopPolling()
}

function stopPolling() {
  if (pollTimer) {
    clearInterval(pollTimer)
    pollTimer = null
  }
}

function onOpFinished(op) {
  if (op.state === 'ok') {
    notice.value = op.message || `${opLabel(op.op)}成功`
    noticeKind.value = 'ok'
  } else {
    notice.value = op.message || `${opLabel(op.op)}没成功`
    noticeKind.value = 'err'
  }
  refreshRepo()
}

// 一次写操作落地后仓库的样子一定变了：概览要重拉，各子页也各自重拉自己的数据。
async function refreshRepo() {
  await loadStatus()
  refreshToken.value++
}

async function loadAll() {
  const th = props.thread
  if (!th?.id) return
  error.value = ''
  await loadStatus()
  await loadOps()
}

// resetState：切会话时把上一个仓库的一切痕迹清干净（轮询、等待中的 op）。
function resetState() {
  statusGen++
  opsGen++
  stopPolling()
  waitOpId = ''
  waitDeadline = 0
  status.value = null
  ops.value = []
  error.value = ''
  notice.value = ''
  noticeKind.value = 'info'
  busy.value = false
  refreshToken.value++
}

// submitOp：把一次写操作排进审批队列。
// payload 形如 { op: 'checkout', arg: 'main' } 或 { op: 'addWorktree', params: {...} }。
async function submitOp(payload) {
  const th = props.thread
  if (!th?.id || busy.value) return
  const op = String(payload?.op || '').trim()
  if (!op) return
  const arg = String(payload?.arg ?? '').trim()
  const params = payload?.params || null
  busy.value = true
  error.value = ''
  try {
    const body = { op, arg }
    if (params && Object.keys(params).length) body.params = params
    const r = await api('POST', `/api/acp/threads/${th.id}/git/ops`, body)
    notice.value = r.message || '已提交，等你在审批卡上批准后执行'
    noticeKind.value = 'info'
    waitOpId = r.op?.id || ''
    waitDeadline = Date.now() + 120000
    await loadOps()
  } catch (e) {
    error.value = e.message || String(e)
  } finally {
    busy.value = false
  }
}

async function stopOp(o) {
  const th = props.thread
  if (!th?.id || !o) return
  error.value = ''
  try {
    const r = await api('POST', `/api/acp/threads/${th.id}/git/ops/${encodeURIComponent(o.id)}/stop`)
    notice.value = r.message || '已停止这次操作'
    noticeKind.value = 'info'
    await loadOps()
  } catch (e) {
    error.value = e.message || String(e)
  }
}

onMounted(() => {
  if (props.thread?.id) loadAll()
})

onUnmounted(() => stopPolling())

watch(() => props.thread?.id, () => {
  resetState()
  if (props.thread?.id) loadAll()
})
</script>

<template>
  <section class="wg" aria-label="Git 管理">
    <div v-if="!thread?.id" class="wg-empty">
      <svg width="30" height="30" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5"
           stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
        <line x1="6" y1="3" x2="6" y2="15"/><circle cx="18" cy="6" r="3"/><circle cx="6" cy="18" r="3"/>
        <path d="M18 9a9 9 0 0 1-9 9"/>
      </svg>
      <b>没有会话</b>
      <p class="meta">先选一条会话，才能看它的 Git 状态。</p>
    </div>

    <template v-else>
      <header class="wg-head">
        <div v-if="!status" class="wg-status">读取中…</div>
        <template v-else-if="!status.isRepo">
          <div class="wg-note" role="status">{{ status.note || '这个目录不是 git 仓库' }}</div>
        </template>
        <template v-else>
          <div class="wg-head-row">
            <svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8"
                 stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
              <line x1="6" y1="3" x2="6" y2="15"/><circle cx="18" cy="6" r="3"/><circle cx="6" cy="18" r="3"/>
              <path d="M18 9a9 9 0 0 1-9 9"/>
            </svg>
            <b class="wg-branch" :title="status.branch">{{ status.branch || '未知分支' }}</b>
            <span v-if="status.detached" class="wg-tag">分离 HEAD</span>
            <span v-if="status.upstream" class="meta">上游 {{ status.upstream }}</span>
            <span v-if="status.ahead" class="wg-cnt is-ahead">领先 {{ status.ahead }}</span>
            <span v-if="status.behind" class="wg-cnt is-behind">落后 {{ status.behind }}</span>
          </div>
          <div class="wg-counts">
            <span class="wg-cnt">暂存 {{ status.staged || 0 }}</span>
            <span class="wg-cnt">修改 {{ status.modified || 0 }}</span>
            <span class="wg-cnt">未跟踪 {{ status.untracked || 0 }}</span>
            <span class="wg-cnt">删除 {{ status.deleted || 0 }}</span>
            <span v-if="status.conflicted" class="wg-cnt is-conflict">冲突 {{ status.conflicted }}</span>
          </div>
        </template>
      </header>

      <p v-if="error" class="wg-status is-error" role="alert">{{ error }}</p>
      <p v-if="notice" class="wg-notice" :class="'is-' + noticeKind" role="status">{{ notice }}</p>

      <nav v-if="status?.isRepo" class="wg-tabs" role="tablist" aria-label="Git 管理子页">
        <button v-for="t in SUB_TABS" :key="t.id" type="button" role="tab"
                :aria-selected="tab === t.id" :class="{ on: tab === t.id }"
                :aria-label="t.label" @click="tab = t.id">
          {{ t.label }}
          <span v-if="t.id === 'ops' && pendingOps" class="wg-tab-n">{{ pendingOps }}</span>
        </button>
      </nav>

      <div v-if="status?.isRepo" class="wg-body" role="tabpanel">
        <WorkspaceGitChanges v-if="tab === 'changes'" :status="status" :busy="busy" @op="submitOp" />
        <WorkspaceGitBranches v-else-if="tab === 'branches'" :thread="thread" :busy="busy"
                              :refresh-token="refreshToken" @op="submitOp" />
        <WorkspaceGitWorktrees v-else-if="tab === 'worktrees'" :thread="thread" :busy="busy"
                               :refresh-token="refreshToken" @op="submitOp" />
        <WorkspaceGitLog v-else-if="tab === 'log'" :thread="thread" :refresh-token="refreshToken" />
        <WorkspaceGitOps v-else :ops="ops" @stop="stopOp" />
      </div>
    </template>
  </section>
</template>

<style scoped>
/* Git 面板整体是一个纵向可滚的列：紧凑信息在上，细节往下展开。 */
.wg { display: flex; flex-direction: column; gap: 14px; padding: 12px; min-width: 0; }
.wg-head { display: flex; flex-direction: column; gap: 8px; padding: 10px 12px;
           border: 1px solid var(--border); border-radius: var(--radius-sm);
           background: var(--card); box-shadow: var(--shadow-sm); }
.wg-head-row { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; color: var(--fg); }
.wg-branch { font-size: 14px; }
.wg-counts { display: flex; gap: 8px; flex-wrap: wrap; }
.wg-cnt { font-size: 12px; color: var(--muted-fg); padding: 2px 8px; border-radius: 999px;
          background: var(--bg-subtle); }
.wg-cnt.is-ahead { color: var(--ok); }
.wg-cnt.is-behind { color: var(--warn); }
.wg-cnt.is-conflict { color: var(--danger); }
.wg-tag { font-size: 11.5px; color: var(--muted-fg); padding: 1px 7px; border-radius: 999px;
          border: 1px solid var(--border); }
.wg-note { font-size: 13px; color: var(--muted-fg); }
.wg-status { font-size: 12.5px; color: var(--muted-fg); }
.wg-status.is-error { color: var(--danger); }
.wg-notice { margin: 0; font-size: 12.5px; color: var(--muted-fg); padding: 8px 10px;
             border: 1px solid var(--border); border-radius: var(--radius-sm); background: var(--bg-subtle); }
.wg-notice.is-ok { color: var(--ok); border-color: var(--ok); background: var(--ok-subtle); }
.wg-notice.is-err { color: var(--danger); border-color: var(--danger-border); background: var(--danger-subtle); }
.wg-empty { display: flex; flex-direction: column; align-items: center; gap: 8px; padding: 36px 16px;
             text-align: center; color: var(--muted-fg); }
.wg-empty .meta { margin: 0; }

/* 子页标签行：面板内部的二级导航。 */
.wg-tabs { display: flex; gap: 4px; flex-wrap: wrap; padding: 4px; border: 1px solid var(--border);
            border-radius: var(--radius-sm); background: var(--bg-subtle); }
.wg-tabs button { display: inline-flex; align-items: center; gap: 5px; border: 0; background: transparent;
                   padding: 5px 10px; border-radius: var(--radius-xs); cursor: pointer; font: inherit;
                   font-size: 12.5px; color: var(--muted-fg); }
.wg-tabs button:hover { color: var(--fg); }
.wg-tabs button.on { background: var(--card); color: var(--fg); font-weight: 600;
                     box-shadow: var(--shadow-sm); }
.wg-tab-n { font-size: 11px; color: var(--on-primary); background: var(--primary);
            border-radius: 999px; padding: 0 5px; line-height: 1.5; }

.wg-body { display: flex; flex-direction: column; gap: 14px; }
</style>
