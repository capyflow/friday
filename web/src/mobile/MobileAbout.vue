<script setup>
// 「关于与更新」弹层（移动端头部 ⋯ 菜单 → 关于与更新）。
//
// 更新分工（docs/APP-UPDATE.md §七）：检查与清单在内核（GET /api/update，
// platform=android&version=壳版本），下载校验与拉起安装器在壳
// （native.js → MainActivity.downloadAndInstall，进度经 __fridayUpdateEvent 回传）。
// 浏览器直访（无壳）降级：不比较版本、只给「下载 APK」链接。
import { computed, onBeforeUnmount, ref } from 'vue'
import { api } from '../api.js'
import { getToken } from '../auth.js'
import { appVersion, canInstall, currentOrigin, installUpdate, onUpdateEvent, openInstallSettings } from './native.js'

const emit = defineEmits(['close'])

const app = appVersion() // { name, code } | null（浏览器无壳）
const serverAddr = computed(() => {
  try { return new URL(currentOrigin()).host } catch { return '' }
})
const kernelVersion = ref('…') // /api/status 的 version

const busy = ref(false)        // 正在检查更新
const checking = ref(false)    // /api/status 初载
const state = ref(null)        // GET /api/update 的响应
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
const pct = computed(() => {
  const total = dl.value.total || state.value?.asset?.size || 0
  return total > 0 ? Math.min(100, Math.round((dl.value.received / total) * 100)) : 0
})
const receivedText = computed(() => fmtBytes(dl.value.received))
const totalText = computed(() => fmtBytes(dl.value.total || state.value?.asset?.size))

// 可安装按钮的可用态：有壳、有新版本、还没在下载/安装中
// （app 是普通常量不是 ref：壳版本在挂载时读一次，不会变）
const canStartInstall = computed(() =>
  app && state.value?.available === true && !downloading.value && dl.value.state !== 'installing')
const downloading = computed(() => dl.value.state === 'downloading')

async function loadKernelVersion() {
  checking.value = true
  try {
    const s = await api('GET', '/api/status')
    kernelVersion.value = s.version || '—'
  } catch {
    kernelVersion.value = '—'
  } finally {
    checking.value = false
  }
}

async function check() {
  if (busy.value) return
  busy.value = true
  error.value = ''
  dl.value = { state: '', received: 0, total: 0, message: '' }
  try {
    const q = app ? '?platform=android&version=' + encodeURIComponent(app.name) + '&refresh=1' : '?platform=android&refresh=1'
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

// 壳侧更新事件：下载进度 / 校验完成 / 拉起安装器 / 需要授权 / 失败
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

loadKernelVersion()
// 打开弹层顺手检查一次（命中内核 6h 缓存时不产生请求压力）
check()
</script>

<template>
  <div class="m-sheet-mask" @click.self="emit('close')">
    <div class="m-sheet" role="dialog" aria-modal="true" aria-label="关于与更新">
      <div class="m-sheet-head">
        <h3>关于与更新</h3>
        <button class="m-ico-btn" type="button" aria-label="关闭" @click="emit('close')">✕</button>
      </div>

      <div class="m-about-body">
        <div class="m-about-row"><span>壳版本</span><b>{{ app ? 'v' + app.name : '浏览器页面（无壳）' }}</b></div>
        <div class="m-about-row"><span>内核版本</span><b>{{ checking ? '…' : 'v' + kernelVersion }}</b></div>
        <div class="m-about-row"><span>服务器</span><b>{{ serverAddr || '—' }}</b></div>

        <div v-if="error" class="m-about-err">{{ error }}</div>
        <div v-else-if="dl.message" class="m-about-err">{{ dl.message }}</div>

        <!-- 更新状态 -->
        <div v-if="state" class="m-about-state">
          <p v-if="state.dev" class="m-dim">开发版不参与版本比较。</p>
          <template v-else>
            <p v-if="state.available === true">
              发现新版本 <b>v{{ state.latest }}</b><span v-if="sizeText" class="m-dim">（{{ sizeText }}）</span>
            </p>
            <p v-else-if="state.available === false">已是最新版本 <b>{{ state.current }}</b></p>
            <p v-else-if="state.latest" class="m-dim">最新版本 v{{ state.latest }}，当前壳版本无法比较。</p>
            <p v-if="state.stale" class="m-dim">网络检查失败，以上是上次缓存的结果。</p>

            <!-- 下载进度（壳回传） -->
            <div v-if="state.available === true && dl.state" class="m-about-dl">
              <div v-if="downloading" class="m-about-bar" role="progressbar" :aria-valuenow="pct" aria-valuemin="0" aria-valuemax="100">
                <i :style="{ width: pct + '%' }"></i>
              </div>
              <p v-if="downloading" class="m-dim">正在下载 {{ receivedText }} / {{ totalText }}（{{ pct }}%）</p>
              <p v-else-if="dl.state === 'ready'" class="m-dim">更新包已下载并通过校验（{{ sizeText }}）。</p>
              <p v-else-if="dl.state === 'installing'" class="m-dim">已交给系统安装器，按提示完成安装；安装后需重新打开小五。</p>
              <p v-else-if="dl.state === 'permission'" class="m-about-err">
                需要「安装未知应用」授权，授权后回来再点一次「下载并安装」。
                <button class="m-btn small" type="button" @click="openInstallSettings">去授权</button>
              </p>
              <p v-else-if="dl.state === 'error'" class="m-about-err">{{ dl.message || '下载更新失败' }}</p>
            </div>
          </template>
        </div>
      </div>

      <div class="m-sheet-acts">
        <button class="m-btn" type="button" :disabled="busy" @click="check">重新检查</button>
        <!-- 有壳：应用内下载并安装；无壳：只能浏览器下载（页面拉不起安装器） -->
        <button v-if="app && state?.available === true" class="m-btn primary"
                type="button" :disabled="!canStartInstall" @click="startInstall">
          {{ downloading ? '下载中 ' + pct + '%' : installGranted ? '下载并安装' : '去授权后安装' }}
        </button>
        <a v-else-if="!app && downloadUrl()" class="m-btn primary m-about-link"
           :href="downloadUrl()" download>下载 APK（浏览器手动安装）</a>
        <button class="m-btn" type="button" @click="emit('close')">关闭</button>
      </div>
    </div>
  </div>
</template>
