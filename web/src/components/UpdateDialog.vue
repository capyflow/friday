<script setup>
// 检查更新弹窗：由 macOS 应用菜单「检查更新…」经 Tauri 事件唤起（main.rs 发
// check-update）。检查、下载与校验都在内核；下载完成后由壳的 install_update
// 拉起替换脚本并退出应用，脚本负责备份/替换/失败回滚/重新打开。
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { api } from '../api.js'
import { renderMD } from '../md.js'
import { openExternal } from '../open-url.js'
import { store } from '../store.js'
import { hasNative } from '../tauri.js'

const open = ref(false)
const busy = ref(false)
const installing = ref(false)
const state = ref(null)
const error = ref('')
const desktop = ref(hasNative())
// 本机版本：/api/status 不联网，先拿到就先显示，不等更新检查回来。
const currentVersion = ref('')
let unlisten = null
let poll = null
let reqSeq = 0

function fmtBytes(n) {
  if (!n) return '0 MB'
  if (n >= 1024 * 1024) return (n / 1024 / 1024).toFixed(1) + ' MB'
  return Math.round(n / 1024) + ' KB'
}

const sizeText = computed(() => fmtBytes(state.value?.asset?.size))
// 更新公告按 Markdown 渲染（发布说明本来就是 markdown 写的）。
const notesHtml = computed(() => (state.value?.notes ? renderMD(state.value.notes) : ''))
const downloading = computed(() => state.value?.download?.state === 'downloading')
const ready = computed(() => state.value?.download?.state === 'ready')
const pct = computed(() => {
  const total = state.value?.download?.total || state.value?.asset?.size || 0
  const got = state.value?.download?.received || 0
  return total > 0 ? Math.min(100, Math.round((got / total) * 100)) : 0
})
const receivedText = computed(() => fmtBytes(state.value?.download?.received))
const totalText = computed(() => fmtBytes(state.value?.download?.total || state.value?.asset?.size))

function stopPoll() {
  if (poll) { clearInterval(poll); poll = null }
}

function startPoll() {
  if (poll) return
  poll = setInterval(refresh, 500)
}

async function refresh() {
  try {
    const st = await api('GET', '/api/update')
    state.value = st
    if (st.download?.state !== 'downloading') stopPoll()
  } catch { /* 网络抖动保留上次快照 */ }
}

function syncPoll() {
  if (state.value?.download?.state === 'downloading') startPoll()
  else stopPoll()
}

async function loadCurrent() {
  try {
    const s = await api('GET', '/api/status')
    if (s?.version) currentVersion.value = s.version
  } catch { /* 拿不到就保持上次的值/占位符 */ }
}

async function check() {
  open.value = true
  if (!store.loggedIn) {
    state.value = null
    error.value = '请先登录后再检查更新'
    return
  }
  const seq = ++reqSeq
  busy.value = true
  error.value = ''
  // 本机版本不联网就能拿到：先显示出来，别让用户对着「—」等网络检查。
  if (!currentVersion.value) loadCurrent()
  // 第一段：内核清单缓存（命中 6h 缓存时立刻返回，不发网络请求）。
  // 上次的「已是最新/有新版本」结论先落地，网络刷新回来再覆盖。
  try {
    const cached = await api('GET', '/api/update?cached=1')
    if (seq === reqSeq && cached?.latest) {
      state.value = cached
      syncPoll()
    }
  } catch { /* 没缓存就等第二段的结果 */ }
  // 第二段：真正联网刷新。旧请求晚归不能覆盖新请求的结果。
  try {
    const fresh = await api('GET', '/api/update?refresh=1')
    if (seq !== reqSeq) return
    state.value = fresh
    if (fresh?.error && fresh?.available == null && !fresh?.latest) {
      error.value = fresh.error
    }
    syncPoll()
  } catch (e) {
    if (seq !== reqSeq) return
    // 有上次结果就留着（下面会显示错误说明），没有才清空。
    if (!state.value?.latest) state.value = null
    error.value = e.message || String(e)
    stopPoll()
  } finally {
    if (seq === reqSeq) busy.value = false
  }
}

async function startDownload() {
  error.value = ''
  try {
    const d = await api('POST', '/api/update/download')
    state.value = { ...state.value, download: d }
    if (d.state === 'error') {
      error.value = d.error || '下载更新失败'
      stopPoll()
      return
    }
    if (d.state === 'downloading') startPoll()
  } catch (e) {
    error.value = e.message || String(e)
  }
}

async function install() {
  if (!desktop.value) { openDownload(); return }
  if (!ready.value) return
  error.value = ''
  installing.value = true
  const started = Date.now()
  try {
    await window.__TAURI__.core.invoke('install_update', {
      version: state.value.latest,
      dmgPath: state.value.download.path,
      sha256: state.value.asset.sha256,
    })
  } catch (e) {
    // 应用正在退出时 invoke 会断连；只有很快返回的错误才真的是启动失败。
    if (Date.now() - started < 2000) {
      installing.value = false
      error.value = '启动安装失败：' + (e?.message || e)
    }
  }
}

function close() {
  open.value = false
  stopPoll()
}

function openDownload() {
  const url = state.value?.notesUrl || state.value?.asset?.url
  if (url) openExternal(url)
}

function onKey(e) {
  if (open.value && e.key === 'Escape') close()
}

onMounted(async () => {
  window.addEventListener('keydown', onKey)
  const listen = window.__TAURI__?.event?.listen
  if (listen) {
    try { unlisten = await listen('check-update', check) } catch { /* 浏览器直访没有事件 */ }
  }
})

onBeforeUnmount(() => {
  window.removeEventListener('keydown', onKey)
  stopPoll()
  if (unlisten) unlisten()
})
</script>

<template>
  <div v-if="open" class="set-mask" @click.self="close">
    <div class="update-dialog" role="dialog" aria-modal="true" aria-labelledby="updateTitle">
      <div class="update-head">
        <div>
          <h3 id="updateTitle">检查更新</h3>
          <p class="meta">当前版本 {{ state?.current || currentVersion || '—' }}</p>
        </div>
        <button class="set-close" type="button" aria-label="关闭" @click="close">✕</button>
      </div>

      <div class="update-body">
        <p v-if="busy" class="meta">正在检查更新…</p>

        <template v-if="state">
          <p v-if="state.dev" class="meta">当前是开发版，不参与版本比较。</p>
          <p v-else-if="state.error && !state.stale" class="up-err">{{ state.error }}</p>
          <template v-else>
            <p v-if="state.available === true">
              发现新版本 <b>v{{ state.latest }}</b>
              <span v-if="sizeText" class="meta">（{{ sizeText }}）</span>
            </p>
            <p v-else-if="state.available === false">已是最新版本 <b>{{ state.current }}</b></p>
            <p v-else-if="state.latest">最新版本 <b>v{{ state.latest }}</b>，当前版本无法比较。</p>
            <p v-if="state.error" class="up-err">{{ state.error }}</p>
            <p v-if="state.stale" class="meta">网络检查失败，以上是上次缓存的结果。</p>

            <div v-if="state.available === true" class="up-progress">
              <template v-if="installing">
                <p class="meta">正在退出并安装，应用会自动重新打开…</p>
              </template>
              <template v-else-if="downloading">
                <div class="up-bar" role="progressbar" :aria-valuenow="pct" aria-valuemin="0" aria-valuemax="100">
                  <i :style="{ width: pct + '%' }"></i>
                </div>
                <p class="meta">正在下载 {{ receivedText }} / {{ totalText }}（{{ pct }}%）</p>
              </template>
              <template v-else-if="ready">
                <p class="meta">更新包已下载并校验（{{ sizeText }}），重启后自动替换。</p>
              </template>
            </div>
          </template>
          <div v-if="notesHtml && state.available !== false" class="up-notes" v-html="notesHtml"></div>
        </template>

        <p v-if="error" class="up-err">{{ error }}</p>
      </div>

      <div class="update-actions">
        <template v-if="state?.available === true">
          <button v-if="downloading" class="btn" type="button" disabled>下载中 {{ pct }}%</button>
          <button v-else-if="ready" class="btn primary" type="button" :disabled="installing" @click="install">
            {{ installing ? '正在退出并安装…' : '重启并更新' }}
          </button>
          <button v-else-if="desktop" class="btn primary" type="button" @click="startDownload">下载更新</button>
          <button v-else class="btn primary" type="button" @click="openDownload">前往 Release 下载</button>
          <button class="btn" type="button" :disabled="installing" @click="close">稍后</button>
        </template>
        <template v-else>
          <button class="btn" type="button" :disabled="busy" @click="check">重新检查</button>
          <button class="btn primary" type="button" @click="close">关闭</button>
        </template>
      </div>
    </div>
  </div>
</template>
