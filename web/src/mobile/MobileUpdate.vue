<script setup>
// 「检查更新」弹层（移动端头部 ⋯ 菜单 → 检查更新）。
//
// 与桌面端「检查更新…」对齐（web/src/components/UpdateDialog.vue）：同一份
// 内核接口（GET /api/update，platform=android&version=壳版本）、同一套结论口径、
// 更新公告按 Markdown 渲染。差别只在两处——
//
// 1. 下载与安装由壳接管（native.js → MainActivity.downloadAndInstall）：边下边
//    校验 sha256，进度经 __fridayUpdateEvent 回传，装完**自动重启**小五。
// 2. 浏览器直访（无壳）降级为「下载 APK」链接：页面拉不起系统安装器。
//
// 更新公告的渲染复用 md.js 的 renderMD（与聊天正文同一套清洗口径），样式复用
// 全局的 .up-notes（桌面与移动共用）。
import { computed, onBeforeUnmount, ref } from 'vue'
import { api } from '../api.js'
import { getToken } from '../auth.js'
import { renderMD } from '../md.js'
import { appVersion, canInstall, installUpdate, onUpdateEvent, openInstallSettings } from './native.js'

const emit = defineEmits(['close'])

// 壳版本 { name, code }；浏览器直访（无壳）为 null——页面据此降级。
const app = appVersion()

const busy = ref(false)         // 正在检查
const state = ref(null)         // GET /api/update 的响应
const error = ref('')
const dl = ref({ state: '', received: 0, total: 0, message: '' }) // 壳侧下载状态
const installGranted = ref(canInstall())

let unbind = null

function fmtBytes(n) {
  if (!n) return '0 MB'
  if (n >= 1024 * 1024) return (n / 1024 / 1024).toFixed(1) + ' MB'
  return Math.round(n / 1024) + ' KB'
}

const sizeText = computed(() => fmtBytes(state.value?.asset?.size))
const totalText = computed(() => fmtBytes(dl.value.total || state.value?.asset?.size))
const receivedText = computed(() => fmtBytes(dl.value.received))
const pct = computed(() => {
  const total = dl.value.total || state.value?.asset?.size || 0
  return total > 0 ? Math.min(100, Math.round((dl.value.received / total) * 100)) : 0
})
const downloading = computed(() => dl.value.state === 'downloading')
const installing = computed(() => dl.value.state === 'installing')
const ready = computed(() => dl.value.state === 'ready')
// 可安装按钮的可用态：有壳、有新版本、还没在下载/安装中。
const canStartInstall = computed(() =>
  app && state.value?.available === true && !downloading.value && !installing.value)
// 更新公告：按 Markdown 渲染（发布说明本来就是 markdown 写的）。
const notesHtml = computed(() => (state.value?.notes ? renderMD(state.value.notes) : ''))

async function check() {
  if (busy.value) return
  busy.value = true
  error.value = ''
  try {
    const q = app
      ? '?platform=android&version=' + encodeURIComponent(app.name) + '&refresh=1'
      : '?platform=android&refresh=1'
    state.value = await api('GET', '/api/update' + q)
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

// 壳侧回传：下载进度 / 校验完成 / 拉起安装器 / 需要授权 / 失败
function onEvent(ev) {
  dl.value = {
    state: ev.state || '',
    received: ev.received || 0,
    total: ev.total || 0,
    message: ev.message || '',
  }
  if (ev.state === 'permission') installGranted.value = false
}

function startInstall() {
  if (!state.value?.asset?.url) return
  error.value = ''
  installGranted.value = canInstall() || installGranted.value
  unbind?.()
  unbind = onUpdateEvent(onEvent)
  if (!installUpdate(state.value.asset.url, state.value.asset.sha256 || '', state.value.latest || '')) {
    error.value = '当前环境不支持应用内安装，请用浏览器下载 APK'
  }
}

// 浏览器直访只能下载：走内核同域代理（/api/update/apk），不直接跳清单里的
// GitHub 地址——内嵌 WebView 会吞 target=_blank，境外域名在手机上也可能连不上。
// 同域 GET 带不了 Authorization 头，token 走查询参数（与附件下载同口径）。
function downloadUrl() {
  if (!state.value?.asset) return ''
  return '/api/update/apk?platform=android&token=' + encodeURIComponent(getToken())
}

onBeforeUnmount(() => {
  if (unbind) { unbind(); unbind = null }
})

check()
</script>

<template>
  <div class="m-sheet-mask" @click.self="emit('close')">
    <div class="m-sheet" role="dialog" aria-modal="true" aria-label="检查更新">
      <div class="m-sheet-head">
        <div>
          <h3>检查更新</h3>
          <p class="meta">当前版本 {{ app ? 'v' + app.name : '—' }}</p>
        </div>
        <button class="m-ico-btn" type="button" aria-label="关闭" @click="emit('close')">✕</button>
      </div>

      <div class="m-about-body">
        <p v-if="busy" class="m-dim">正在检查更新…</p>

        <template v-if="state">
          <p v-if="state.dev" class="m-dim">当前是开发版，不参与版本比较。</p>
          <p v-else-if="state.error && !state.stale" class="m-about-err">{{ state.error }}</p>
          <template v-else>
            <p v-if="state.available === true">
              发现新版本 <b>v{{ state.latest }}</b><span v-if="sizeText" class="m-dim">（{{ sizeText }}）</span>
            </p>
            <p v-else-if="state.available === false">已是最新版本 <b>v{{ state.current }}</b></p>
            <p v-else-if="state.latest" class="m-dim">最新版本 v{{ state.latest }}，当前壳版本无法比较。</p>
            <p v-if="state.error" class="m-about-err">{{ state.error }}</p>
            <p v-if="state.stale" class="m-dim">网络检查失败，以上是上次缓存的结果。</p>
          </template>

          <!-- 下载进度（壳回传） -->
          <div v-if="state.available === true && dl.state" class="m-about-dl">
            <div v-if="downloading" class="m-about-bar" role="progressbar" :aria-valuenow="pct" aria-valuemin="0" aria-valuemax="100">
              <i :style="{ width: pct + '%' }"></i>
            </div>
            <p v-if="downloading" class="m-dim">正在下载 {{ receivedText }} / {{ totalText }}（{{ pct }}%）</p>
            <p v-else-if="ready" class="m-dim">更新包已下载并通过校验（{{ sizeText }}），按提示完成安装即可。</p>
            <p v-else-if="installing" class="m-dim">已交给系统安装器，按提示完成安装；装完小五会自己重启并重新连接。</p>
            <p v-else-if="dl.state === 'permission'" class="m-about-err">
              需要「安装未知应用」授权，授权后回来再点一次「下载并安装」。
              <button class="m-btn small" type="button" @click="openInstallSettings">去授权</button>
            </p>
            <p v-else-if="dl.state === 'error'" class="m-about-err">{{ dl.message || '下载更新失败' }}</p>
          </div>

          <!-- 更新公告（Markdown） -->
          <div v-if="notesHtml && state.available !== false" class="up-notes" v-html="notesHtml"></div>
        </template>

        <p v-if="error" class="m-about-err">{{ error }}</p>
      </div>

      <div class="m-sheet-acts">
        <button class="m-btn" type="button" :disabled="busy" @click="check">重新检查</button>
        <!-- 有壳：应用内下载并安装（装完自动重启）；无壳：只能浏览器下载 -->
        <button v-if="app && state?.available === true" class="m-btn primary"
                type="button" :disabled="!canStartInstall" @click="startInstall">
          {{ downloading ? '下载中 ' + pct + '%' : installing ? '安装中…' : installGranted ? '下载并安装' : '去授权后安装' }}
        </button>
        <a v-else-if="!app && downloadUrl()" class="m-btn primary m-about-link"
           :href="downloadUrl()" download>下载 APK（浏览器手动安装）</a>
        <button class="m-btn" type="button" @click="emit('close')">关闭</button>
      </div>
    </div>
  </div>
</template>
