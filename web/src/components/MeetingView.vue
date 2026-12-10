<script setup>
// MeetingView 是工作模式里的「会议室」：一个议题 + 一组只读参会者 + 一个独立
// 裁判。内核按确定性优先级点名发言，前端只做两件事：展示圆桌现场、把用户的
// 创建/开始/停止动作发出去。运行事件走 meeting:<id> 一条 SSE 流。
import { computed, nextTick, onMounted, onUnmounted, reactive, ref } from 'vue'
import { api } from '../api.js'
import { subscribe } from '../events.js'
import { toast } from '../store.js'
import DirPickerDialog from './DirPickerDialog.vue'
import SelectBox from './SelectBox.vue'

const meetings = ref([])
const current = ref(null)
const loading = ref(false)
const busy = ref(false)
const err = ref('')
const live = ref({}) // participantId → 正在输出的正文
const agents = ref([])
const acpEnabled = ref(true)
const dirPicker = ref(null)
const filePath = ref('')

let sub = null

const STATUS = {
  draft: { label: '草稿', cls: 'st-draft' },
  running: { label: '进行中', cls: 'st-run' },
  judging: { label: '裁判裁决中', cls: 'st-judge' },
  delivered: { label: '已交付', cls: 'st-ok' },
  rejected: { label: '已打回', cls: 'st-bad' },
  closed: { label: '已结束', cls: 'st-muted' },
  interrupted: { label: '已中断', cls: 'st-warn' },
  failed: { label: '失败', cls: 'st-bad' },
}
const STANCE = { agree: '同意', conditional: '有条件同意', object: '反对', abstain: '弃权', unknown: '未表态' }
const PHASE = { proposal: '初始方案', consolidate: '修订方案', critique: '批判评价', judge: '裁判' }

function statusOf(mt) { return STATUS[mt?.status] || { label: mt?.status || '—', cls: 'st-muted' } }
function stanceOf(s) { return STANCE[s] || '未表态' }
function phaseOf(p) { return PHASE[p] || p || '' }
function fmtTime(t) {
  if (!t) return ''
  try { return new Date(t).toLocaleString('zh-CN', { hour12: false }) } catch (_) { return '' }
}
function shortPath(p, n = 42) {
  if (!p) return ''
  return p.length > n ? '…' + p.slice(p.length - n) : p
}

const agentOptions = computed(() => agents.value.map(a => ({ value: a.name, label: a.label })))
const activeCount = computed(() => (current.value?.participants || []).filter(p => p.state === 'active').length)
const agreeCount = computed(() => (current.value?.participants || []).filter(p => p.state === 'active' && p.stance === 'agree').length)
const needCount = computed(() => Math.ceil(activeCount.value / 2))
const currentSpeaker = computed(() => {
  const mt = current.value
  if (!mt?.currentSpeakerId) return null
  if (mt.currentSpeakerId === 'judge') return mt.judge
  return (mt.participants || []).find(p => p.id === mt.currentSpeakerId) || null
})

async function loadAgents() {
  try {
    const r = await api('GET', '/api/acp/config')
    const cfg = r.acp || {}
    acpEnabled.value = cfg.enabled !== false
    agents.value = (cfg.agents || []).map(a => ({ name: a.name, label: a.name === 'friday' ? 'Friday（内置）' : a.name }))
    if (!agents.value.length) agents.value = [{ name: 'friday', label: 'Friday（内置）' }]
  } catch (_) {
    agents.value = [{ name: 'friday', label: 'Friday（内置）' }]
  }
}

async function loadList() {
  loading.value = true
  err.value = ''
  try {
    const r = await api('GET', '/api/meetings')
    meetings.value = r.meetings || []
  } catch (e) {
    err.value = e.message
  } finally {
    loading.value = false
  }
}

function stopSub() {
  if (sub) { sub.stop(); sub = null }
}

// 打开会议的并发保护：连点两场会议时，先发起的那次响应可能后回来，把界面与
// SSE 抢回旧会议——用户会看到自己正在看的那场再也不更新。用序号丢弃过期响应。
let openSeq = 0
async function openMeeting(id) {
  const seq = ++openSeq
  stopSub()
  err.value = ''
  live.value = {}
  try {
    const r = await api('GET', '/api/meetings/' + encodeURIComponent(id))
    if (seq !== openSeq) return
    current.value = r.meeting
    subscribeMeeting(id)
  } catch (e) {
    if (seq === openSeq) err.value = e.message
  }
}

function subscribeMeeting(id) {
  sub = subscribe('meeting:' + id, 0, {
    onEvent: ev => {
      if (!ev || !ev.type) return
      if (ev.type === 'meeting.updated' && ev.meeting) {
        applyMeeting(ev.meeting)
      } else if (ev.type === 'meeting.delta' && ev.participantId) {
        const next = { ...live.value }
        next[ev.participantId] = (next[ev.participantId] || '') + (ev.text || '')
        live.value = next
      } else if (ev.type === 'meeting.error') {
        err.value = ev.error || '会议运行出错'
      }
    },
    onResync: () => openMeeting(id),
    onState: () => {},
  })
}

function applyMeeting(mt) {
  current.value = mt
  if (!mt.currentSpeakerId) live.value = {}
  const i = meetings.value.findIndex(x => x.id === mt.id)
  if (i >= 0) meetings.value.splice(i, 1, mt)
}

/* ---------- 新建会议 ---------- */
const formOpen = ref(false)
const form = reactive({
  title: '', brief: '', maxRounds: 4, context: [], participants: [], judge: { name: '裁判', agent: 'friday' },
})

function resetForm() {
  form.title = ''
  form.brief = ''
  form.maxRounds = 4
  form.context = []
  form.participants = [
    { name: '甲', agent: 'friday' },
    { name: '乙', agent: 'friday' },
  ]
  form.judge = { name: '裁判', agent: 'friday' }
  filePath.value = ''
}

function openCreate() {
  resetForm()
  formOpen.value = true
  nextTick(() => {})
}

function addParticipant() {
  if (form.participants.length >= 5) { toast('参会者最多 5 个', true); return }
  form.participants.push({ name: '参会者 ' + (form.participants.length + 1), agent: 'friday' })
}
function removeParticipant(i) { form.participants.splice(i, 1) }

function addDir() {
  dirPicker.value?.open(path => {
    if (!form.context.some(c => c.kind === 'dir' && c.path === path)) {
      form.context.push({ kind: 'dir', path })
    }
  })
}
function addFile() {
  const p = filePath.value.trim()
  if (!p) return
  if (!form.context.some(c => c.kind === 'file' && c.path === p)) {
    form.context.push({ kind: 'file', path: p })
  }
  filePath.value = ''
}
function removeContext(i) { form.context.splice(i, 1) }

async function submitCreate() {
  if (!form.title.trim()) { toast('请先写议题标题', true); return }
  if (form.participants.length < 2) { toast('至少需要 2 个参会者', true); return }
  busy.value = true
  try {
    const body = {
      title: form.title.trim(),
      brief: form.brief.trim(),
      maxRounds: Number(form.maxRounds) || 4,
      context: form.context.map(c => ({ kind: c.kind, path: c.path })),
      participants: form.participants.map(p => ({
        name: p.name.trim() || p.agent,
        kind: p.agent === 'friday' ? 'friday' : 'acp',
        agent: p.agent,
      })),
      judge: {
        name: form.judge.name.trim() || '裁判',
        kind: form.judge.agent === 'friday' ? 'friday' : 'acp',
        agent: form.judge.agent,
      },
    }
    const r = await api('POST', '/api/meetings', body)
    formOpen.value = false
    await loadList()
    await openMeeting(r.meeting.id)
    toast('会议已创建，点「开始会议」让参会者入场')
  } catch (e) {
    toast('创建失败：' + e.message, true)
  } finally {
    busy.value = false
  }
}

async function startMeeting() {
  if (!current.value) return
  busy.value = true
  try {
    const r = await api('POST', '/api/meetings/' + encodeURIComponent(current.value.id) + '/start')
    applyMeeting(r.meeting)
  } catch (e) {
    toast('开始失败：' + e.message, true)
  } finally {
    busy.value = false
  }
}

async function stopMeeting() {
  if (!current.value) return
  busy.value = true
  try {
    const r = await api('POST', '/api/meetings/' + encodeURIComponent(current.value.id) + '/stop')
    if (r.meeting) applyMeeting(r.meeting)
  } catch (e) {
    toast('停止失败：' + e.message, true)
  } finally {
    busy.value = false
  }
}

async function removeMeeting(mt) {
  if (!mt) return
  if (!window.confirm(`删除会议「${mt.title}」？参会者会话与工作区会一并回收。`)) return
  try {
    await api('DELETE', '/api/meetings/' + encodeURIComponent(mt.id))
    if (current.value?.id === mt.id) { stopSub(); current.value = null }
    await loadList()
  } catch (e) {
    toast('删除失败：' + e.message, true)
  }
}

onMounted(async () => {
  await Promise.all([loadAgents(), loadList()])
  if (meetings.value.length) await openMeeting(meetings.value[0].id)
})
onUnmounted(stopSub)
</script>

<template>
  <div class="mv">
    <!-- 左侧：会议列表 -->
    <aside class="mv-side">
      <div class="mv-side-head">
        <div>
          <h2>会议室</h2>
          <p class="meta">议题 · 只读参会者 · 独立裁判</p>
        </div>
        <button class="btn primary sm" type="button" @click="openCreate">新建</button>
      </div>
      <div class="mv-list">
        <button v-for="mt in meetings" :key="mt.id" class="mv-item"
                :class="{ active: current?.id === mt.id }" @click="openMeeting(mt.id)">
          <span class="mv-item-title">{{ mt.title }}</span>
          <span class="mv-item-meta">
            <span class="badge" :class="statusOf(mt).cls">{{ statusOf(mt).label }}</span>
            <span class="meta">第 {{ mt.round }}/{{ mt.maxRounds }} 轮</span>
          </span>
        </button>
        <p v-if="!meetings.length && !loading" class="mv-empty">还没有会议。新建一个议题，把上下文、参会者和裁判配好，再点开始。</p>
      </div>
    </aside>

    <!-- 右侧：会议详情 -->
    <section class="mv-main">
      <p v-if="err" class="mv-err" role="alert">{{ err }}</p>
      <template v-if="current">
        <header class="mv-head">
          <div class="mv-head-main">
            <div class="mv-title-row">
              <h2>{{ current.title }}</h2>
              <span class="badge" :class="statusOf(current).cls">{{ statusOf(current).label }}</span>
              <span class="meta">第 {{ current.round }}/{{ current.maxRounds }} 轮</span>
              <span class="meta">同意 {{ agreeCount }} 人 · 门槛 {{ needCount }} 人（有效 {{ activeCount }} 人）</span>
            </div>
            <p v-if="current.brief" class="mv-brief">{{ current.brief }}</p>
            <div class="mv-ctx" v-if="current.context?.length">
              <span v-for="(c, i) in current.context" :key="i" class="mv-chip" :title="c.path">
                <b>{{ c.kind === 'dir' ? '目录' : '文件' }}</b>{{ shortPath(c.path) }}
              </span>
            </div>
          </div>
          <div class="mv-actions">
            <button v-if="current.status === 'draft'" class="btn primary" type="button" :disabled="busy" @click="startMeeting">
              开始会议
            </button>
            <button v-if="current.status === 'running' || current.status === 'judging'" class="btn" type="button" :disabled="busy" @click="stopMeeting">
              停止
            </button>
            <button class="btn danger" type="button" :disabled="busy" @click="removeMeeting(current)">删除</button>
          </div>
        </header>

        <div class="mv-body">
          <p v-if="current.error" class="mv-err" role="alert">{{ current.error }}</p>

          <!-- 圆桌：参会者 + 裁判 -->
          <div class="mv-round">
            <article v-for="p in current.participants" :key="p.id" class="mv-person"
                     :class="{ speaking: current.currentSpeakerId === p.id, absent: p.state !== 'active' }">
              <div class="mv-person-top">
                <b>{{ p.name }}</b>
                <span class="badge" :class="'st-' + (p.stance || 'muted')">{{ stanceOf(p.stance) }}</span>
              </div>
              <p class="meta">{{ p.agent }} · {{ p.state === 'active' ? '在场' : '缺席' }} · 发言 {{ p.speeches }} 次</p>
              <p v-if="p.error" class="mv-person-err">{{ p.error }}</p>
              <p v-if="current.currentSpeakerId === p.id" class="mv-speaking">
                {{ phaseOf(current.currentPhase) }}中…
              </p>
            </article>
            <article class="mv-person judge" :class="{ speaking: current.currentSpeakerId === 'judge' }">
              <div class="mv-person-top">
                <b>{{ current.judge.name }}</b>
                <span class="badge st-judge">裁判</span>
              </div>
              <p class="meta">{{ current.judge.agent }} · 独立裁决</p>
              <p v-if="current.currentSpeakerId === 'judge'" class="mv-speaking">裁决中…</p>
            </article>
          </div>

          <!-- 正在输出 -->
          <div v-if="currentSpeaker && live[currentSpeaker.id || 'judge']" class="mv-live">
            <div class="mv-sec-head">
              <h3>{{ currentSpeaker.name }} 正在输出</h3>
              <span class="meta">{{ phaseOf(current.currentPhase) }}</span>
            </div>
            <pre class="mv-pre">{{ live[currentSpeaker.id || 'judge'] }}</pre>
          </div>

          <!-- 当前方案 -->
          <section class="mv-card">
            <div class="mv-sec-head">
              <h3>当前方案</h3>
              <span class="meta" v-if="current.updatedAt">更新于 {{ fmtTime(current.updatedAt) }}</span>
            </div>
            <pre v-if="current.draft" class="mv-pre draft">{{ current.draft }}</pre>
            <p v-else class="mv-muted">{{ current.status === 'draft' ? '还没有方案。开始会议后，第一位发言人会先给出初始方案。' : '这场会议没有产出方案。' }}</p>
          </section>

          <!-- 未解决意见 -->
          <section v-if="current.openIssues?.length" class="mv-card">
            <div class="mv-sec-head"><h3>{{ current.status === 'delivered' ? '未被采纳的修改意见' : '未解决的修改意见' }}</h3><span class="meta">{{ current.openIssues.length }} 条</span></div>
            <ul class="mv-issues">
              <li v-for="(it, i) in current.openIssues" :key="i">{{ it }}</li>
            </ul>
          </section>

          <!-- 发言时间线 -->
          <section class="mv-card">
            <div class="mv-sec-head"><h3>发言记录</h3><span class="meta">{{ current.rounds?.length || 0 }} 轮</span></div>
            <div v-for="r in current.rounds" :key="r.n" class="mv-round-block">
              <h4>第 {{ r.n }} 轮</h4>
              <article v-for="s in r.speeches" :key="s.id" class="mv-speech">
                <div class="mv-speech-head">
                  <b>{{ s.name }}</b>
                  <span class="badge" :class="'st-' + (s.stance || 'muted')">{{ stanceOf(s.stance) }}</span>
                  <span class="meta">{{ phaseOf(s.phase) }} · {{ fmtTime(s.at) }}</span>
                  <span v-if="s.blocking" class="badge st-bad">阻塞</span>
                </div>
                <p v-if="s.error" class="mv-person-err">{{ s.error }}</p>
                <ul v-if="s.mustFix?.length" class="mv-issues">
                  <li v-for="(f, i) in s.mustFix" :key="i">{{ f }}</li>
                </ul>
                <details v-if="s.text" :open="r.n === current.round">
                  <summary>查看发言全文</summary>
                  <pre class="mv-pre">{{ s.text }}</pre>
                </details>
              </article>
              <p v-if="!r.speeches?.length" class="mv-muted">这一轮还没有发言。</p>
            </div>
            <p v-if="!current.rounds?.length" class="mv-muted">会议开始后，发言会按轮次记录在这里。</p>
          </section>

          <!-- 裁判结果 -->
          <section v-if="current.verdict" class="mv-card" :class="{ ok: current.verdict.deliver, bad: !current.verdict.deliver }">
            <div class="mv-sec-head">
              <h3>裁判裁决：{{ current.verdict.deliver ? '可交付' : '打回' }}</h3>
              <span class="meta">评分 {{ current.verdict.score }} · {{ fmtTime(current.verdict.at) }}</span>
            </div>
            <p class="mv-verdict-text">{{ current.verdict.rationale }}</p>
            <ul v-if="current.verdict.mustFix?.length" class="mv-issues">
              <li v-for="(f, i) in current.verdict.mustFix" :key="i">{{ f }}</li>
            </ul>
          </section>
        </div>
      </template>

      <div v-else class="mv-welcome">
        <h2>会议室</h2>
        <p>选一个议题，或者新建一个：把上下文目录/文件、参会者和裁判配好，内核会按规则点名发言，裁判最后裁决方案是否可交付。</p>
        <button class="btn primary" type="button" @click="openCreate">新建会议</button>
      </div>
    </section>

    <!-- 新建会议弹窗 -->
    <Teleport to="body">
      <div v-if="formOpen" class="dlg-mask" @click.self="formOpen = false">
        <div class="dlg" role="dialog" aria-modal="true" aria-labelledby="meetingDialogTitle">
          <form class="dlg-form" @submit.prevent="submitCreate">
            <header class="dlg-head">
              <h3 id="meetingDialogTitle" class="dlg-title">新建会议</h3>
              <button type="button" class="set-close" aria-label="关闭" @click="formOpen = false">
                <svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2"
                     stroke-linecap="round" aria-hidden="true"><path d="M18 6 6 18M6 6l12 12"/></svg>
              </button>
            </header>
            <div class="dlg-body mv-form">
              <label class="wide">议题标题<input v-model="form.title" required placeholder="如：登录改造方案评审" :disabled="busy"></label>
              <label class="wide">背景（可选）<textarea v-model="form.brief" rows="3" placeholder="这次要解决什么问题、有哪些约束" :disabled="busy"></textarea></label>

              <div class="wide">
                <div class="mv-form-head">
                  <span>上下文（只读）</span>
                  <span class="mv-form-actions">
                    <button type="button" class="btn sm" :disabled="busy" @click="addDir">添加目录</button>
                    <input v-model="filePath" class="mv-file-input" placeholder="文件绝对路径" :disabled="busy" @keydown.enter.prevent="addFile">
                    <button type="button" class="btn sm" :disabled="busy" @click="addFile">添加文件</button>
                  </span>
                </div>
                <div class="mv-ctx" v-if="form.context.length">
                  <span v-for="(c, i) in form.context" :key="i" class="mv-chip" :title="c.path">
                    <b>{{ c.kind === 'dir' ? '目录' : '文件' }}</b>{{ shortPath(c.path) }}
                    <button type="button" class="mv-chip-x" aria-label="移除" @click="removeContext(i)">×</button>
                  </span>
                </div>
                <p v-else class="meta">不加上下文也能开会，但参会者只能凭议题文字讨论。</p>
              </div>

              <div class="wide">
                <div class="mv-form-head">
                  <span>参会者（2–5 人）</span>
                  <button type="button" class="btn sm" :disabled="busy" @click="addParticipant">加一位</button>
                </div>
                <div class="mv-person-row" v-for="(p, i) in form.participants" :key="i">
                  <input v-model="p.name" placeholder="名字" :disabled="busy">
                  <SelectBox v-model="p.agent" class="mv-agent-sel" :options="agentOptions" aria-label="参会者 agent" :disabled="busy" />
                  <button type="button" class="btn sm danger" :disabled="busy || form.participants.length <= 2" @click="removeParticipant(i)">移除</button>
                </div>
              </div>

              <div class="wide">
                <div class="mv-form-head"><span>裁判（独立，不参与讨论）</span></div>
                <div class="mv-person-row">
                  <input v-model="form.judge.name" placeholder="裁判名字" :disabled="busy">
                  <SelectBox v-model="form.judge.agent" class="mv-agent-sel" :options="agentOptions" aria-label="裁判 agent" :disabled="busy" />
                </div>
              </div>

              <label>最多轮次<input v-model="form.maxRounds" type="number" min="1" max="6" :disabled="busy"></label>
              <p v-if="!acpEnabled" class="wide mv-warn">智能体功能当前未开启，会议无法启动。请先到「设置 → 智能体」启用。</p>
            </div>
            <footer class="dlg-foot">
              <div class="dlg-btns">
                <button class="btn" type="button" :disabled="busy" @click="formOpen = false">取消</button>
                <button class="btn primary" type="submit" :disabled="busy">{{ busy ? '创建中…' : '创建' }}</button>
              </div>
            </footer>
          </form>
        </div>
      </div>
    </Teleport>

    <DirPickerDialog ref="dirPicker" />
  </div>
</template>

<style scoped>
.mv { display: flex; height: 100%; min-height: 0; }
.mv-side { width: 270px; flex: none; border-right: 1px solid var(--border); display: flex; flex-direction: column; min-height: 0; background: var(--sidebar); }
.mv-side-head { display: flex; align-items: flex-start; justify-content: space-between; gap: 10px; padding: 18px 16px 12px; }
.mv-side-head h2 { font-size: 15px; font-weight: 650; margin: 0; }
.mv-side-head .meta { margin: 4px 0 0; font-size: 11.5px; }
.mv-list { flex: 1; overflow-y: auto; padding: 0 8px 12px; }
.mv-item { display: flex; flex-direction: column; gap: 7px; width: 100%; text-align: left; padding: 11px 10px; border: 1px solid transparent; border-radius: var(--radius-sm); background: transparent; cursor: pointer; color: var(--fg); }
.mv-item:hover { background: var(--bg-subtle); }
.mv-item.active { background: var(--accent-subtle); border-color: color-mix(in srgb, var(--accent) 18%, transparent); }
.mv-item-title { font-size: 13px; font-weight: 550; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.mv-item-meta { display: flex; align-items: center; gap: 8px; }
.mv-empty { padding: 12px; font-size: 12px; color: var(--muted-fg); line-height: 1.7; }

.mv-main { flex: 1; min-width: 0; min-height: 0; display: flex; flex-direction: column; }
.mv-head { display: flex; align-items: flex-start; justify-content: space-between; gap: 16px; padding: 20px 24px 14px; border-bottom: 1px solid var(--border); }
.mv-head-main { min-width: 0; }
.mv-title-row { display: flex; align-items: center; gap: 10px; flex-wrap: wrap; }
.mv-title-row h2 { font-size: 17px; font-weight: 650; margin: 0; }
.mv-brief { margin: 8px 0 0; font-size: 13px; line-height: 1.7; color: var(--fg-2); max-width: 760px; }
.mv-ctx { display: flex; flex-wrap: wrap; gap: 6px; margin-top: 10px; }
.mv-chip { display: inline-flex; align-items: center; gap: 6px; max-width: 360px; padding: 4px 8px; border: 1px solid var(--border); border-radius: 999px; font-size: 11.5px; color: var(--muted-fg); background: var(--bg-subtle); }
.mv-chip b { color: var(--fg-2); font-weight: 600; }
.mv-chip-x { border: none; background: transparent; color: var(--faint-fg); cursor: pointer; font-size: 14px; line-height: 1; padding: 0 0 0 2px; }
.mv-actions { display: flex; gap: 8px; flex: none; }
.mv-body { flex: 1; overflow-y: auto; padding: 18px 24px 32px; display: flex; flex-direction: column; gap: 16px; }
.mv-err { margin: 0; padding: 10px 14px; overflow-wrap: anywhere; max-height: 180px; overflow-y: auto; border: 1px solid var(--danger-border); background: var(--danger-subtle); color: var(--danger-fg); border-radius: var(--radius-sm); font-size: 12.5px; line-height: 1.6; }
.mv-warn { margin: 0; padding: 9px 12px; border: 1px solid var(--warn-border); background: var(--warn-subtle); color: var(--warn); border-radius: var(--radius-sm); font-size: 12.5px; }

.mv-round { display: grid; grid-template-columns: repeat(auto-fill, minmax(180px, 1fr)); gap: 10px; }
.mv-person { border: 1px solid var(--border); border-radius: var(--radius); background: var(--card); padding: 12px 13px; min-width: 0; }
.mv-person.speaking { border-color: var(--accent); box-shadow: 0 0 0 2px var(--accent-subtle); }
.mv-person.absent { opacity: .55; }
.mv-person.judge { border-style: dashed; }
.mv-person-top { display: flex; align-items: center; justify-content: space-between; gap: 8px; }
.mv-person-top b { font-size: 13.5px; }
.mv-person .meta { margin: 6px 0 0; font-size: 11.5px; }
.mv-person-err { margin: 6px 0 0; font-size: 11.5px; color: var(--danger-fg); line-height: 1.5; overflow-wrap: anywhere; max-height: 110px; overflow-y: auto; }
.mv-speaking { margin: 7px 0 0; font-size: 11.5px; color: var(--accent-fg); }

.mv-card { border: 1px solid var(--border); border-radius: var(--radius); background: var(--card); padding: 14px 16px; }
.mv-card.ok { border-color: color-mix(in srgb, var(--ok) 30%, var(--border)); background: var(--ok-subtle); }
.mv-card.bad { border-color: var(--danger-border); background: var(--danger-subtle); }
.mv-sec-head { display: flex; align-items: baseline; justify-content: space-between; gap: 12px; margin-bottom: 10px; }
.mv-sec-head h3 { margin: 0; font-size: 13.5px; font-weight: 650; }
.mv-pre { margin: 0; padding: 12px; overflow-wrap: anywhere; border-radius: var(--radius-sm); background: var(--bg-subtle); border: 1px solid var(--border); font-family: var(--mono, ui-monospace, SFMono-Regular, Menlo, monospace); font-size: 12px; line-height: 1.7; white-space: pre-wrap; word-break: break-word; max-height: 420px; overflow: auto; }
.mv-pre.draft { max-height: 520px; }
.mv-live .mv-pre { border-color: color-mix(in srgb, var(--accent) 30%, var(--border)); }
.mv-muted { margin: 0; color: var(--muted-fg); font-size: 12.5px; line-height: 1.7; }
.mv-issues { margin: 8px 0 0; padding-left: 20px; font-size: 12.5px; line-height: 1.75; color: var(--fg-2); }
.mv-issues li { margin: 2px 0; }
.mv-verdict-text { margin: 0; font-size: 13px; line-height: 1.75; color: var(--fg-2); white-space: pre-wrap; }

.mv-round-block { margin-top: 14px; }
.mv-round-block:first-of-type { margin-top: 0; }
.mv-round-block h4 { margin: 0 0 8px; font-size: 12px; color: var(--muted-fg); font-weight: 600; letter-spacing: .02em; }
.mv-speech { border-top: 1px solid var(--border); padding: 10px 0 4px; }
.mv-speech:first-of-type { border-top: none; }
.mv-speech-head { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.mv-speech-head b { font-size: 13px; }
.mv-speech details { margin-top: 8px; }
.mv-speech summary { cursor: pointer; font-size: 12px; color: var(--muted-fg); }

.badge { display: inline-flex; align-items: center; padding: 1px 7px; border-radius: 5px; font-size: 10.5px; font-weight: 600; line-height: 1.6; background: var(--bg-muted); color: var(--muted-fg); }
.st-draft { background: var(--bg-muted); color: var(--muted-fg); }
.st-run { background: var(--accent-subtle); color: var(--accent-fg); }
.st-judge { background: var(--cyan-subtle); color: var(--cyan); }
.st-ok, .st-agree { background: var(--ok-subtle); color: var(--ok); }
.st-bad, .st-object { background: var(--danger-subtle); color: var(--danger); }
.st-warn, .st-abstain, .st-conditional { background: var(--warn-subtle); color: var(--warn); }
.st-muted, .st-unknown { background: var(--bg-muted); color: var(--muted-fg); }

.mv-welcome { margin: auto; max-width: 560px; padding: 40px 24px; text-align: center; }
.mv-welcome h2 { font-size: 20px; font-weight: 650; margin: 0 0 10px; }
.mv-welcome p { margin: 0 0 18px; color: var(--muted-fg); font-size: 13px; line-height: 1.8; }

.mv-form { display: grid; grid-template-columns: repeat(auto-fit, minmax(min(240px, 100%), 1fr)); gap: 16px; }
.mv-form label { display: flex; flex-direction: column; gap: 8px; font-size: 13.5px; min-width: 0; }
.mv-form input, .mv-form textarea, .mv-form select { width: 100%; box-sizing: border-box; }
.mv-form textarea { resize: vertical; }
.mv-form .wide { grid-column: 1 / -1; }
.mv-form-head { display: flex; align-items: center; justify-content: space-between; gap: 10px; flex-wrap: wrap; margin-bottom: 8px; font-size: 13.5px; }
.mv-form-actions { display: flex; align-items: center; gap: 6px; flex-wrap: wrap; }
.mv-file-input { width: 200px !important; font-size: 12px; }
.mv-person-row { display: flex; align-items: center; gap: 8px; margin-top: 8px; }
.mv-person-row input { flex: 1; min-width: 0; }
.mv-person-row .mv-agent-sel { width: 190px; flex: none; }
</style>
