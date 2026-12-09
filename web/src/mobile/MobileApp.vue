<script setup>
// 移动端外壳：登录/首装门卫 + 三个底部标签（对话=主会话 / 工作区=智能体
// 会话与文件 / 通知）。登录态建立后拉起通知长链接（push.js），未读角标实时走
// WS，不轮询。首装建号只收本机请求，账号未建时登录页直接给指引（见 MobileLogin）。
import { onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { api } from '../api.js'
import { store, toast, toastState, hideModal, modalState } from '../store.js'
import { activity } from '../activity.js'
import { setToken, hydrateToken } from '../auth.js'
import { push, startPush, stopPush } from './push.js'
import { startApprovals, stopApprovals } from '../approvals.js'
import MobileLogin from './MobileLogin.vue'
import MobileChat from './MobileChat.vue'
import MobileThreads from './MobileThreads.vue'
import MobileFiles from './MobileFiles.vue'
import MobileNotifications from './MobileNotifications.vue'
import MobileScan from './MobileScan.vue'
import MobileServerField from './MobileServerField.vue'
import MobileAbout from './MobileAbout.vue'
import MobileUpdate from './MobileUpdate.vue'
import MobileDesktopUpdate from './MobileDesktopUpdate.vue'
import { addrToOrigin, parseScan } from './server.js'
import { connectTo, currentOrigin } from './native.js'
import { watchKeyboard } from './keyboard.js'

// phase: boot（探测中）| main（登录门卫之后的一切——由 store.loggedIn 分流）
const phase = ref('boot')
const bootErr = ref('')
const tab = ref('chat') // chat | threads | notices
const threadsRef = ref(null) // 工作区面板（保活后手动触发刷新，见下面的 watch）
const openThread = ref(null) // 当前打开的智能体会话对象
const filesOpen = ref(false) // 会话内「对话 ↔ 文件」切换
const scanning = ref(false) // 扫码页开关（服务器不在线时换电脑用）
const srvAddr = ref('') // 服务器地址输入框（host:port 形态）
const offline = ref(false) // 上次探测是否失败（失败时离线卡片才允许换服务器）
const noShell = ref(false) // 失败时页面没被离线壳接管：刷新只能看到浏览器错误页
const menuOpen = ref(false) // 头部「⋯」菜单（检查更新 / 关于与更新 / 退出登录）
const aboutOpen = ref(false) // 「关于与更新」弹层
const updateOpen = ref(false) // 「检查更新」弹层（对齐桌面端的应用菜单项）
const desktopUpdateOpen = ref(false) // 「更新桌面端」弹层（手机远程更新电脑上的 Friday）
const retrying = ref(false) // 正在自动重连（服务器还没就绪）

// 会话页「⋯」菜单与交接弹层：桌面端入口在会话行「⋯」里，这里放在会话页头部。
// 交接与上下文数据无关（minimax 不报上下文也要能交给别的 agent），所以不再挂在
// 上下文里——两端统一由「交给其他智能体…」进入。
const threadMenuOpen = ref(false)
const handoffOpen = ref(false)
const handoffLoading = ref(false)
const handoffBusy = ref(false)
const handoffAgents = ref([])
const handoffAgent = ref('')

async function openHandoff() {
  threadMenuOpen.value = false
  if (!openThread.value) return
  handoffAgent.value = openThread.value.agent || ''
  handoffOpen.value = true
  handoffLoading.value = true
  try {
    // 智能体清单跟着会话列表接口一起下发（acp.agents），不另开接口。
    const r = await api('GET', '/api/acp/threads')
    const list = (r && r.acp && r.acp.agents) || []
    handoffAgents.value = list.filter(a => a && a.name && a.enabled !== false)
    if (!handoffAgents.value.some(a => a.name === handoffAgent.value)) {
      handoffAgent.value = handoffAgents.value[0] ? handoffAgents.value[0].name : ''
    }
  } catch (e) {
    handoffAgents.value = []
    toast('读取智能体清单失败：' + e.message, true)
  } finally {
    handoffLoading.value = false
  }
}

async function doHandoff() {
  const t = openThread.value
  if (!t || !handoffAgent.value || handoffBusy.value) return
  handoffBusy.value = true
  try {
    const r = await api('POST', `/api/acp/threads/${t.id}/handoff`, { agent: handoffAgent.value })
    handoffOpen.value = false
    if (r && r.thread) {
      // 直接切到新会话：标题/事件订阅都跟着 thread id 走（见 MobileChat 的 watch）。
      openThread.value = r.thread
      filesOpen.value = false
      toast(r.thread.agent === t.agent ? '已新开续会话：交接摘要随下一轮发出'
        : `已新开续会话并交给 ${r.thread.agent}：摘要随下一轮发出，模型与审批档位按工作区默认`)
    }
  } catch (e) {
    toast('交接失败：' + e.message, true)
  } finally {
    handoffBusy.value = false
  }
}

// 当前服务器的 host:port —— 地址输入框的初值。
function currentAddr() {
  try {
    return new URL(currentOrigin()).host
  } catch {
    return ''
  }
}

// 扫码结果：带一次性配对码的直接开那个链接（网页自己 redeem 换 JWT 登录），
// 纯地址的填进地址框。
function onScanned(text) {
  scanning.value = false
  const p = parseScan(text, location.protocol === 'http:' ? 'http:' : 'https:')
  if (!p.ok) {
    toast('这个二维码里没认出来是服务器地址', true)
    return
  }
  if (p.kind === 'pair') {
    connectTo(p.url)
    return
  }
  srvAddr.value = p.host + ':' + p.port
  toast('已填入服务器地址')
}

// 地址输入框里的值 → origin。端口由用户自己定，不替他补。
function srvOrigin() {
  return addrToOrigin(srvAddr.value, location.protocol === 'http:' ? 'http:' : 'https:')
}

// 自动重连：前几遍快速退避（2s/4s/8s），之后放慢到 15s 一遍。
//
// 为什么需要：更新装完会自动重启小五，重启那一刻电脑端可能还没就绪；而离线壳
// （service worker）让页面照样打得开——于是变成「页面能开、接口连不上」，壳侧
// 的加载重试不会触发，得前端自己再试。服务器一恢复，页面自己回到主界面。
const AUTO_RETRY_DELAYS = [2000, 4000, 8000]
const AUTO_RETRY_SLOW = 15000
// 上限约 4.5 分钟：够覆盖「电脑端慢半拍才起来」，又不至于永远挂着。
const AUTO_RETRY_MAX = 20
let autoRetryIdx = 0
let autoTimer = null

function scheduleAutoRetry() {
  if (autoRetryIdx >= AUTO_RETRY_MAX) return
  const delay = autoRetryIdx < AUTO_RETRY_DELAYS.length
    ? AUTO_RETRY_DELAYS[autoRetryIdx]
    : AUTO_RETRY_SLOW
  autoRetryIdx++
  clearTimeout(autoTimer)
  autoTimer = setTimeout(() => { boot() }, delay)
}

// 手动重试：把自动重连的计数清零，从第一档退避重新开始。
function retryNow() {
  autoRetryIdx = 0
  clearTimeout(autoTimer)
  boot()
}

async function boot() {
  bootErr.value = ''
  // 离线时填了另一台电脑的地址：先整页跳过去（接口是同源相对路径，跨源调不动），
  // 跳过去后页面重新加载，自然重新探测。
  if (offline.value) {
    const target = srvOrigin()
    if (target && target !== currentOrigin()) {
      connectTo(target + '/mobile')
      return
    }
  }
  try {
    // 扫码配对（?pair=一次性码）：换 JWT 后直达主界面；无论成败都清掉 URL
    // 参数——码已作废，留着只会在刷新时再报一次「无效或已过期」。
    const pairCode = new URLSearchParams(location.search).get('pair')
    if (pairCode) {
      try {
        const r = await api('POST', '/api/pair/redeem', { code: pairCode })
        setToken(r.token)
        store.username = r.username
        store.loggedIn = true
      } catch (e) {
        toast(e.message || '配对失败，请重新扫码', true)
      }
      history.replaceState(null, '', location.pathname)
    }
    await hydrateToken() // 浏览器直访是 no-op（无桌面壳），与桌面端保持一致
    store.setupStatus = await api('GET', '/api/setup/status')
    const s = await api('GET', '/api/session')
    if (s.authenticated) {
      store.loggedIn = true
      store.username = s.username || ''
    } else {
      setToken('') // token 缺失/过期：清掉本地残留
      store.loggedIn = false
    }
    phase.value = 'main' // 探测结束（登录与否交给 store.loggedIn 分流），离开启动屏
    offline.value = false
    // 连上了：重试计数清零（下次再掉线重新开始退避）。
    autoRetryIdx = 0
    retrying.value = false
    clearTimeout(autoTimer)
  } catch (e) {
    offline.value = true
    bootErr.value = e.message || String(e)
    // 没有 SW 接管（证书未被信任、或从未成功加载过页面）时，刷新/断网重进只能
    // 看到浏览器自己的错误页——这句提示是给用户的一个说明，不是吓唬他。
    noShell.value = !('serviceWorker' in navigator) || !navigator.serviceWorker.controller
    srvAddr.value = currentAddr() // 离线页的地址输入框初值：当前服务器
    // 离线卡片照旧立刻给出来（用户马上知道发生了什么），同时后台继续自己重连：
    // 服务器恢复后不用人管，页面自己回到主界面。
    retrying.value = true
    scheduleAutoRetry()
  }
}
// 键盘弹起 / 收起探测：给 <html> 挂 .kb-open，底部导航随之收起（见 keyboard.js、mobile.css）。
let stopKb = null
onMounted(() => {
  boot()
  stopKb = watchKeyboard()
})

// 登录态变化：建立/断开长链接；登出后清现场。
watch(() => store.loggedIn, ok => {
  if (ok) {
    startPush()
    startApprovals() // 审批卡等你处理：与会话状态「待处理」同源
  } else {
    stopPush()
    stopApprovals()
    openThread.value = null
    tab.value = 'chat'
  }
})
onBeforeUnmount(() => {
  stopPush()
  stopApprovals()
  if (stopKb) { stopKb(); stopKb = null }
  clearTimeout(autoTimer)
})

function logout() {
  menuOpen.value = false
  api('POST', '/api/logout', {}).catch(() => {})
  setToken('')
  store.loggedIn = false
  toast('已退出登录')
}

function openThreadFrom(t) {
  openThread.value = t
  filesOpen.value = false
}

// 标签面板保活后 onMounted 只跑一次：每次回到工作区刷一次列表，另一端新建/删除的
// 会话才看得到（会话内那一份对话由它自己的事件订阅持续更新，不用重拉）。
watch(tab, v => {
  if (v === 'threads' && threadsRef.value) threadsRef.value.load?.()
})
</script>

<template>
  <div class="m-app">
    <!-- 启动探测 -->
    <div v-if="phase === 'boot'" class="m-boot">
      <span class="brand-mark m-boot-logo"></span>
      <p v-if="!bootErr">连接中…</p>
      <template v-else>
        <div class="m-offline">
          <h2>服务器不在线</h2>
          <p class="m-offline-detail">{{ bootErr }}</p>
          <p class="m-offline-hint">请确认电脑上的 Friday 正在运行、手机与电脑连的是同一个 Wi-Fi，
            地址不对可以换一个或扫码重连。</p>
          <p v-if="noShell" class="m-offline-hint">留意：这次连接没有离线保护
            （浏览器未信任本机证书或还没成功打开过页面），此时刷新页面会看到浏览器自带的报错页。</p>
          <p v-if="retrying" class="m-offline-hint">正在自动重连服务器，恢复了会自己回到主界面。</p>
          <MobileServerField v-model="srvAddr" @scan="scanning = true" />
          <div class="m-offline-acts">
            <button class="m-btn primary" type="button" @click="retryNow">重试连接</button>
          </div>
        </div>
      </template>
    </div>

    <!-- 登录 / 首装指引 -->
    <MobileLogin v-else-if="!store.loggedIn" :setup-status="store.setupStatus" />

    <!-- 主界面 -->
    <template v-else>
      <header class="m-head">
        <div class="m-head-brand">
          <span class="brand-mark"></span>
          <b>小五</b>
          <span v-if="store.username" class="m-dim">{{ store.username }}</span>
        </div>
        <div class="m-head-acts">
          <!-- 退出登录原来是唯一图标入口，现在收进 ⋯ 菜单：给「关于与更新」让位
               （应用内更新入口放菜单里，符合移动端惯例）。点别处关菜单。 -->
          <button class="m-ico-btn" type="button" aria-label="更多" title="更多"
                  :aria-expanded="menuOpen" @click.stop="menuOpen = !menuOpen">
            <svg width="18" height="18" viewBox="0 0 24 24" fill="currentColor"><circle cx="12" cy="5" r="1.8"/><circle cx="12" cy="12" r="1.8"/><circle cx="12" cy="19" r="1.8"/></svg>
          </button>
          <div v-if="menuOpen" class="m-menu" role="menu" @click.stop>
            <!-- 检查更新单独一项：对齐桌面端应用菜单里的「检查更新…」，不用先
                 打开「关于与更新」再找。远程更新 APP 走的就是这一条路。 -->
            <button class="m-menu-item" type="button" role="menuitem" @click="menuOpen = false; updateOpen = true">检查更新</button>
            <!-- 更新电脑上的 Friday：手机是遥控器，人在外面也能把家里的电脑更新掉 -->
            <button class="m-menu-item" type="button" role="menuitem" @click="menuOpen = false; desktopUpdateOpen = true">更新桌面端</button>
            <button class="m-menu-item" type="button" role="menuitem" @click="menuOpen = false; aboutOpen = true">关于与更新</button>
            <button class="m-menu-item" type="button" role="menuitem" @click="logout">退出登录</button>
          </div>
        </div>
        <div v-if="menuOpen" class="m-menu-mask" @click="menuOpen = false"></div>
      </header>

      <main class="m-body">
        <!-- 三个标签都用 v-show 保活：切走再回来时会话内容、滚动位置、输入框
             草稿与事件订阅都还在。原先工作区/通知用 v-if，来回切一次就整块销毁
             重建——对话回来自动重拉历史（空窗期看着像内容丢了），旧订阅又没人
             退，连接一位位占掉，最终连历史都拉不回来。 -->
        <MobileChat v-show="tab === 'chat'" kind="main" />

        <!-- 工作区：会话列表 ↔ 会话（对话 + 文件） -->
        <div v-show="tab === 'threads'" class="m-fill">
          <div v-if="!openThread" class="m-fill">
            <MobileThreads ref="threadsRef" :active="tab === 'threads'" @open="openThreadFrom" />
          </div>
          <div v-else class="m-fill m-thread">
            <div class="m-thread-head">
              <button class="m-ico-btn" type="button" aria-label="返回列表" @click="openThread = null">
                <svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="m15 18-6-6 6-6"/></svg>
              </button>
              <span class="m-thread-title">{{ openThread.title || '未命名会话' }}</span>
              <button class="m-btn small" type="button" @click="filesOpen = !filesOpen">
                {{ filesOpen ? '关文件' : '文件' }}
              </button>
              <!-- 会话动作：交接（总结并新开给另一个 agent）。手机上放在会话页头部，
                   与桌面端会话行「⋯」同一个入口，不塞进上下文弹层。 -->
              <span class="m-thread-more" @click.stop>
                <button class="m-ico-btn" type="button" aria-label="会话更多操作"
                        :aria-expanded="threadMenuOpen" @click="threadMenuOpen = !threadMenuOpen">
                  <svg width="16" height="16" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true"><circle cx="5" cy="12" r="1.7"/><circle cx="12" cy="12" r="1.7"/><circle cx="19" cy="12" r="1.7"/></svg>
                </button>
                <div v-if="threadMenuOpen" class="m-menu m-thread-menu" role="menu">
                  <button class="m-menu-item" type="button" role="menuitem" @click="openHandoff">交给其他智能体…</button>
                </div>
              </span>
              <div v-if="threadMenuOpen" class="m-menu-mask" @click="threadMenuOpen = false"></div>
            </div>
            <MobileChat v-if="!filesOpen" kind="thread" :thread="openThread" />
            <MobileFiles v-else :thread="openThread" />
          </div>
        </div>

        <!-- 通知 -->
        <MobileNotifications v-show="tab === 'notices'" />
      </main>

      <nav class="m-nav">
        <button class="m-nav-item" :class="{ on: tab === 'chat' }" type="button" @click="tab = 'chat'">
          <svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="M21 11.5a8.38 8.38 0 0 1-.9 3.8 8.5 8.5 0 0 1-7.6 4.7 8.38 8.38 0 0 1-3.8-.9L3 21l1.9-5.7a8.38 8.38 0 0 1-.9-3.8 8.5 8.5 0 0 1 4.7-7.6 8.38 8.38 0 0 1 3.8-.9h.5a8.48 8.48 0 0 1 8 8v.5z"/></svg>
          <span>对话</span>
        </button>
        <button class="m-nav-item" :class="{ on: tab === 'threads' }" type="button" @click="tab = 'threads'">
          <svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><rect x="4" y="8" width="16" height="12" rx="2"/><path d="M12 8V4M8 4h8"/><circle cx="9" cy="13" r="1"/><circle cx="15" cy="13" r="1"/><path d="M9 17h6"/></svg>
          <span>工作区</span>
          <i v-if="activity.needsYou" class="m-badge wait" :aria-label="activity.needsYou + ' 条会话在等你处理'">{{ activity.needsYou > 99 ? '99+' : activity.needsYou }}</i>
          <i v-else-if="activity.running" class="m-run-dot" aria-label="有会话正在执行"></i>
        </button>
        <button class="m-nav-item" :class="{ on: tab === 'notices' }" type="button" @click="tab = 'notices'">
          <svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="M18 8a6 6 0 0 0-12 0c0 7-3 7-3 9h18c0-2-3-2-3-9"/><path d="M10 21h4"/></svg>
          <span>通知</span>
          <i v-if="push.unread" class="m-badge">{{ push.unread > 99 ? '99+' : push.unread }}</i>
        </button>
      </nav>
    </template>

    <!-- 扫码页（服务器不在线时换电脑用） -->
    <!-- 交接：会话页「⋯」→交给其他智能体。与上下文数据无关，minimax 也能用；
         原会话保留，新会话带交接摘要，换 agent 时模型与审批档位按工作区默认。 -->
    <div v-if="handoffOpen" class="m-sheet-mask" @click.self="handoffOpen = false">
      <div class="m-sheet" role="dialog" aria-label="交给其他智能体">
        <div class="m-sheet-title">交给其他智能体<span class="m-sheet-note">{{ openThread ? openThread.agent : '' }}</span></div>
        <div v-if="handoffLoading" class="m-handoff-hint">正在读取智能体清单…</div>
        <div v-else class="m-handoff-list">
          <button v-for="a in handoffAgents" :key="a.name" type="button" class="m-opt"
                  :class="{ on: handoffAgent === a.name }" :disabled="handoffBusy"
                  :aria-label="'交给 ' + a.name" @click="handoffAgent = a.name">
            <span class="m-opt-name">{{ a.name }}</span>
            <svg v-if="handoffAgent === a.name" class="m-opt-check" width="16" height="16"
                 viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.4"
                 stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="m20 6-11 11-5-5"/></svg>
          </button>
          <div v-if="!handoffAgents.length" class="m-handoff-hint">没有可用的智能体（设置 → 智能体里添加）</div>
        </div>
        <div class="m-handoff-hint">
          原会话保留不动，新会话带着交接摘要接着干，摘要随下一轮发出；换 agent 时模型与审批档位按工作区默认。
        </div>
        <div class="m-sheet-acts">
          <button class="m-btn" type="button" @click="handoffOpen = false">取消</button>
          <button class="m-btn primary" type="button" :disabled="handoffBusy || !handoffAgent" @click="doHandoff">
            {{ handoffBusy ? '正在交接…' : '总结并新开' }}
          </button>
        </div>
      </div>
    </div>

    <MobileScan v-if="scanning" @scanned="onScanned" @close="scanning = false" />

    <!-- 关于与更新（头部 ⋯ 菜单进入） -->
    <MobileAbout v-if="aboutOpen" @close="aboutOpen = false" />

    <!-- 检查更新（头部 ⋯ 菜单进入；装完壳会自动重启并重新连接） -->
    <MobileUpdate v-if="updateOpen" @close="updateOpen = false" />

    <!-- 更新桌面端（手机远程更新电脑上的 Friday） -->
    <MobileDesktopUpdate v-if="desktopUpdateOpen" @close="desktopUpdateOpen = false" />

    <!-- 轻提示与弹窗（与桌面同一套 store） -->
    <div id="m-toast" :class="{ show: toastState.show, err: toastState.err }" role="status" aria-live="polite">{{ toastState.text }}</div>
    <div v-if="modalState.show" id="m-modal-mask" @click.self="hideModal">
      <div class="m-modal" role="alertdialog" aria-modal="true">
        <h3>{{ modalState.title || '提示' }}</h3>
        <p>{{ modalState.text }}</p>
        <button class="m-btn primary block" type="button" @click="hideModal">知道了</button>
      </div>
    </div>
  </div>
</template>
