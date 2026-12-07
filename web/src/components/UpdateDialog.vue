<script setup>
// 检查更新弹窗：由 macOS 应用菜单「检查更新…」经 Tauri 事件唤起（main.rs 发
// check-update）。检查与下载都在内核，这里只负责展示结果；安装入口等桌面壳
// 的替换脚本就绪后再接。
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { api } from '../api.js'
import { openExternal } from '../open-url.js'
import { store } from '../store.js'

const open = ref(false)
const busy = ref(false)
const state = ref(null)
const error = ref('')
let unlisten = null

const sizeText = computed(() => {
  const n = state.value?.asset?.size
  return n ? (n / 1024 / 1024).toFixed(1) + ' MB' : ''
})

async function check() {
  open.value = true
  if (!store.loggedIn) {
    state.value = null
    error.value = '请先登录后再检查更新'
    return
  }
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

function close() { open.value = false }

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
  if (unlisten) unlisten()
})
</script>

<template>
  <div v-if="open" class="set-mask" @click.self="close">
    <div class="update-dialog" role="dialog" aria-modal="true" aria-labelledby="updateTitle">
      <div class="update-head">
        <div>
          <h3 id="updateTitle">检查更新</h3>
          <p class="meta">当前版本 v{{ state?.current || '—' }}</p>
        </div>
        <button class="set-close" type="button" aria-label="关闭" @click="close">✕</button>
      </div>

      <div class="update-body">
        <p v-if="busy" class="meta">正在检查更新…</p>
        <template v-else>
          <p v-if="error" class="up-err">{{ error }}</p>
          <template v-else-if="state">
            <p v-if="state.dev" class="meta">当前是开发版，不参与版本比较。</p>
            <p v-else-if="state.error && !state.stale" class="up-err">{{ state.error }}</p>
            <template v-else>
              <p v-if="state.available === true">
                发现新版本 <b>v{{ state.latest }}</b>
                <span v-if="sizeText" class="meta">（{{ sizeText }}）</span>
              </p>
              <p v-else-if="state.available === false">已是最新版本 <b>v{{ state.current }}</b></p>
              <p v-else-if="state.latest">最新版本 <b>v{{ state.latest }}</b>，当前版本无法比较。</p>
              <p v-if="state.error" class="up-err">{{ state.error }}</p>
              <p v-if="state.stale" class="meta">网络检查失败，以上是上次缓存的结果。</p>
            </template>
            <pre v-if="state.notes && state.available !== false" class="up-notes">{{ state.notes }}</pre>
          </template>
        </template>
      </div>

      <div class="update-actions">
        <button class="btn" type="button" :disabled="busy" @click="check">重新检查</button>
        <button v-if="state?.available === true" class="btn primary" type="button" @click="openDownload">
          前往 Release 下载
        </button>
        <button v-else class="btn primary" type="button" @click="close">关闭</button>
      </div>
    </div>
  </div>
</template>
