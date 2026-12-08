<script setup>
// 「更新桌面端」弹层（移动端头部 ⋯ 菜单 → 更新桌面端）。
//
// 手机是电脑的遥控器：这个弹层让**人在外面**也能把家里那台电脑上的 Friday
// 更新掉。分工与桌面端一致——检查与下载在内核（GET /api/update、POST
// /api/update/download），但「替换 .app 并重启」只有桌面壳做得到（要退出应用、
// 挂载 dmg、备份、替换、校验、重开）。所以远程下载会在下载状态上带 remote
// 标记，桌面端常驻盯着它，就绪就自己替换重启（见 web/src/remote-update.js）。
//
// 手机这边的职责：把「查到什么版本、下载到哪一步了」如实显示出来，让人知道
// 电脑那边在干什么。
//
// platform 不传：内核按自己运行的平台选资产（电脑上就是 macOS 的 dmg）。
import { computed, onBeforeUnmount, ref } from 'vue'
import { api } from '../api.js'
import { renderMD } from '../md.js'

const emit = defineEmits(['close'])

const busy = ref(false)        // 正在检查
const triggering = ref(false)  // 正在发起远程更新
const state = ref(null)        // GET /api/update 的响应
const error = ref('')
let poll = null

function fmtBytes(n) {
  if (!n) return '0 MB'
  if (n >= 1024 * 1024) return (n / 1024 / 1024).toFixed(1) + ' MB'
  return Math.round(n / 1024) + ' KB'
}

const sizeText = computed(() => fmtBytes(state.value?.asset?.size))
const receivedText = computed(() => fmtBytes(state.value?.download?.received))
const totalText = computed(() => fmtBytes(state.value?.download?.total || state.value?.asset?.size))
const pct = computed(() => {
  const total = state.value?.download?.total || state.value?.asset?.size || 0
  const got = state.value?.download?.received || 0
  return total > 0 ? Math.min(100, Math.round((got / total) * 100)) : 0
})
const downloading = computed(() => state.value?.download?.state === 'downloading')
const ready = computed(() => state.value?.download?.state === 'ready')
const notesHtml = computed(() => (state.value?.notes ? renderMD(state.value.notes) : ''))

async function check() {
  if (busy.value) return
  busy.value = true
  error.value = ''
  try {
    state.value = await api('GET', '/api/update?refresh=1')
    if (state.value?.error && state.value?.available == null && !state.value?.latest) {
      error.value = state.value.error
    }
  } catch (e) {
    state.value = null
    error.value = e.message || String(e)
  } finally {
    busy.value = false
  }
}

// startRemote 让电脑那边开始下载（内核下到本机并校验），remote=1 标成远程请求。
async function startRemote() {
  if (triggering.value) return
  triggering.value = true
  error.value = ''
  try {
    const d = await api('POST', '/api/update/download?remote=1')
    state.value = { ...state.value, download: d }
    if (d.state === 'error') {
      error.value = d.error || '发起远程更新失败'
      return
    }
    startPoll()
  } catch (e) {
    error.value = e.message || String(e)
  } finally {
    triggering.value = false
  }
}

function startPoll() {
  if (poll) return
  poll = setInterval(refresh, 1000)
}

function stopPoll() {
  if (poll) { clearInterval(poll); poll = null }
}

// refresh 只拉下载状态：清单部分不变，刷新它没有意义。
async function refresh() {
  try {
    const st = await api('GET', '/api/update')
    if (!st) return
    state.value = { ...state.value, download: st.download }
    if (st.download?.state !== 'downloading') stopPoll()
  } catch { /* 网络抖动：保留上次状态，下一轮再看 */ }
}

onBeforeUnmount(() => {
  stopPoll()
})

check()
// 上次远程更新可能已经下完了（页面是刚打开的）：状态里带着 ready 就直接显示。
if (state.value?.download?.state === 'ready') startPoll()
</script>

<template>
  <div class="m-sheet-mask" @click.self="emit('close')">
    <div class="m-sheet" role="dialog" aria-modal="true" aria-label="更新桌面端">
      <div class="m-sheet-head">
        <div>
          <h3>更新桌面端</h3>
          <p class="meta">电脑上的 Friday v{{ state?.current || '—' }}</p>
        </div>
        <button class="m-ico-btn" type="button" aria-label="关闭" @click="emit('close')">✕</button>
      </div>

      <div class="m-about-body">
        <p v-if="busy" class="m-dim">正在检查桌面端版本…</p>

        <template v-if="state">
          <p v-if="state.dev" class="m-dim">电脑上是开发版，不参与版本比较。</p>
          <p v-else-if="state.error && !state.stale" class="m-about-err">{{ state.error }}</p>
          <template v-else>
            <p v-if="state.available === true">
              发现新版本 <b>v{{ state.latest }}</b><span v-if="sizeText" class="m-dim">（{{ sizeText }}）</span>
            </p>
            <p v-else-if="state.available === false">电脑已是最新版本 <b>v{{ state.current }}</b></p>
            <p v-else-if="state.latest" class="m-dim">最新版本 v{{ state.latest }}。</p>
            <p v-if="state.stale" class="m-dim">网络检查失败，以上是上次缓存的结果。</p>
          </template>

          <!-- 下载进度（内核下到电脑上，进度回传到这里） -->
          <div v-if="state.download && state.download.state" class="m-about-dl">
            <div v-if="downloading" class="m-about-bar" role="progressbar" :aria-valuenow="pct" aria-valuemin="0" aria-valuemax="100">
              <i :style="{ width: pct + '%' }"></i>
            </div>
            <p v-if="downloading" class="m-dim">电脑正在下载 {{ receivedText }} / {{ totalText }}（{{ pct }}%）</p>
            <p v-else-if="ready" class="m-dim">更新包已下载并校验，电脑会自己重启更新（期间手机会短暂断开，恢复后自动连回）。</p>
            <p v-else-if="state.download.state === 'error'" class="m-about-err">{{ state.download.error || '下载失败' }}</p>
          </div>

          <!-- 更新说明（Markdown） -->
          <div v-if="notesHtml && state.available !== false" class="up-notes" v-html="notesHtml"></div>
        </template>

        <p v-if="error" class="m-about-err">{{ error }}</p>
      </div>

      <div class="m-sheet-acts">
        <button class="m-btn" type="button" :disabled="busy" @click="check">重新检查</button>
        <button v-if="state?.available === true" class="m-btn primary" type="button"
                :disabled="triggering || downloading || ready" @click="startRemote">
          {{ downloading ? '下载中 ' + pct + '%' : ready ? '已下载，等待重启' : triggering ? '正在发起…' : '远程更新电脑' }}
        </button>
        <button class="m-btn" type="button" @click="emit('close')">关闭</button>
      </div>
    </div>
  </div>
</template>
