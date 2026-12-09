<script setup>
// 手机连接（设置 → 数据与系统）：生成一次性配对二维码，手机扫码即以同一内核
// 登录移动端 PWA。配对链接走 TLS 局域网门（admin.tls），未开启时接口报错引导。
// 证书信任的三步指引只在出码后展示（操作路径，不是产品说明）。
//
// 入口列表：服务端把当前所有可用地址（局域网 / Tailscale 隧道 / 自定义域名）
// 连同各自的二维码一起下发——人在外面时电脑的局域网 IP 根本不可达，得换成隧道
// 地址或域名。列出来让人照着挑，不必自己猜「该填哪个地址」。
import { onMounted, ref } from 'vue'
import { api } from '../../api.js'
import { toast } from '../../store.js'

const info = ref(null) // { url, qr, fp, cafp, endpoints[], expiresAt, caURL }
const busy = ref(false)
const activeHost = ref('') // 当前展开二维码的入口

// 局域网门开关：admin.tls.enabled 的当前值。改动立即挂/摘门并写回 config.yaml，
// 不用重启内核（port/extraDomains/extraIPs 仍只在启动时读，改了要重启）。
const tls = ref({ enabled: false, active: false, port: 45679 })
const tlsBusy = ref(false)

onMounted(async () => {
  try {
    tls.value = { port: 45679, enabled: false, active: false, ...(await api('GET', '/api/pair/tls')) }
  } catch { /* 老服务端没有这个接口：开关保持关闭态，点开时报错引导 */ }
})

async function setTLS(on) {
  if (tlsBusy.value) return
  tlsBusy.value = true
  try {
    const r = await api('POST', '/api/pair/tls', { enabled: on })
    tls.value = { port: 45679, enabled: false, active: false, ...r }
    toast(r.message || (on ? '局域网门已开启' : '局域网门已关闭'))
    // 门刚挂上/摘下，配对码的可用性跟着变：已展开的二维码作废重置。
    info.value = null
  } catch (e) {
    toast(e.message || '切换失败', true)
    try { tls.value = { port: 45679, enabled: false, active: false, ...(await api('GET', '/api/pair/tls')) } } catch { /* 回读失败保持原样 */ }
  } finally {
    tlsBusy.value = false
  }
}

async function generate() {
  if (busy.value) return
  busy.value = true
  try {
    info.value = await api('GET', '/api/pair/info')
    // 默认展开第一个入口；有多个时用户再点其它入口切换。
    const eps = info.value.endpoints || []
    activeHost.value = eps.length ? eps[0].host : ''
  } catch (e) {
    toast(e.message || '生成配对码失败', true)
  } finally {
    busy.value = false
  }
}

// endpoints 为空（老服务端）时退回单张二维码。
const endpoints = () => (info.value && info.value.endpoints) || []
const shown = () => {
  const eps = endpoints()
  if (!eps.length) return info.value ? [{ host: '', kind: '局域网', url: info.value.url, qr: info.value.qr }] : []
  return eps.filter(e => e.host === activeHost.value)
}

// 复制地址：外出时不用手打，手机直接粘。
async function copy(text) {
  try {
    await navigator.clipboard.writeText(text)
    toast('已复制地址')
  } catch (e) {
    toast('复制失败，请手动选中复制', true)
  }
}
</script>

<template>
  <div class="pairing">
    <label class="pairing-tls">
      <!-- v-model 先落本地值再发请求：失败回读时 Vue 才会真正把勾选抹掉
           （纯 :checked 绑定在「false→false」的 diff 里不会去碰 DOM 属性）。 -->
      <input type="checkbox" v-model="tls.enabled" :disabled="tlsBusy" @change="setTLS(tls.enabled)">
      <span>局域网门（手机直连）</span>
      <span class="pairing-dim">HTTPS 0.0.0.0:{{ tls.port || 45679 }}{{ tls.active ? ' · 运行中' : (tls.enabled ? ' · 启动失败，见内核日志' : ' · 已关闭') }}；开关立即生效并写回 config.yaml</span>
    </label>
    <div class="row">
      <button class="btn primary" type="button" :disabled="busy" @click="generate">
        {{ busy ? '生成中…' : (info ? '重新生成配对码' : '生成配对二维码') }}
      </button>
    </div>
    <div v-if="info" class="pairing-box">
      <div class="pairing-qr-col">
        <img v-for="ep in shown()" :key="ep.host || 'only'" class="pairing-qr"
             :src="'data:image/png;base64,' + ep.qr" alt="配对二维码" width="180" height="180">
        <div v-for="ep in shown()" :key="'u-' + (ep.host || 'only')" class="pairing-url-row">
          <code class="pairing-url">{{ ep.url }}</code>
          <button class="pairing-copy" type="button" @click="copy(ep.url)">复制</button>
        </div>
      </div>
      <div class="pairing-steps">
        <!-- 入口切换：外出时选隧道地址或域名，别用局域网 IP -->
        <div v-if="endpoints().length > 1" class="pairing-eps">
          <span class="pairing-eps-label">选择手机要连的地址</span>
          <button v-for="ep in endpoints()" :key="ep.host" class="pairing-ep"
                  :class="{ on: ep.host === activeHost }" type="button"
                  @click="activeHost = ep.host">
            <b>{{ ep.kind }}</b>
            <span class="pairing-dim">{{ ep.host }}</span>
          </button>
        </div>
        <p>手机与电脑连同一 Wi-Fi 后：</p>
        <ol>
          <li>浏览器先打开 <a :href="info.caURL" download="friday-ca.crt">{{ info.caURL }}</a>，安装并信任证书
            <span class="pairing-dim">（iOS：设置 → 通用 → VPN与设备管理 → 信任；Android：设置 → 安全 → 加密与凭据）</span></li>
          <li>扫上方二维码（或直接输入下方地址），自动登录</li>
        </ol>
        <!-- CA 指纹：跨证书重签保持不变，手机核对它就够 -->
        <p v-if="info.cafp" class="pairing-fp">
          证书指纹（CA，重签不变）：<code>{{ info.cafp }}</code>
        </p>
      </div>
    </div>
  </div>
</template>

<style scoped>
.pairing-tls {
  display: flex; align-items: baseline; gap: 8px; flex-wrap: wrap;
  font-size: 13px; cursor: pointer;
}
.pairing-box {
  display: flex;
  gap: 16px;
  align-items: flex-start;
  margin-top: 12px;
}
.pairing-qr {
  border-radius: 10px;
  background: #fff;
  padding: 6px;
  flex: none;
}
.pairing-qr-col { display: flex; flex-direction: column; align-items: center; gap: 6px; }
.pairing-url-row { display: flex; align-items: center; gap: 6px; }
.pairing-copy {
  border: 1px solid var(--line, rgba(0,0,0,.12));
  background: transparent; border-radius: 6px; padding: 2px 8px;
  font-size: 12px; cursor: pointer; color: inherit;
}
.pairing-eps { display: flex; flex-wrap: wrap; gap: 6px; align-items: center; margin-bottom: 10px; }
.pairing-eps-label { font-size: 12px; opacity: .7; }
.pairing-ep {
  display: flex; flex-direction: column; align-items: flex-start; gap: 1px;
  border: 1px solid var(--line, rgba(0,0,0,.12)); border-radius: 8px;
  padding: 4px 10px; background: transparent; cursor: pointer; color: inherit;
  font-size: 12px; text-align: left;
}
.pairing-ep.on { border-color: var(--accent, #3b82f6); background: rgba(59,130,246,.08); }
.pairing-fp { font-size: 12px; opacity: .8; word-break: break-all; }
.pairing-steps p { margin: 0 0 6px; }
.pairing-steps ol { margin: 0; padding-left: 20px; }
.pairing-steps li { margin: 4px 0; }
.pairing-dim { opacity: .6; }
.pairing-url {
  display: block;
  margin-top: 8px;
  font-size: 12px;
  word-break: break-all;
  opacity: .75;
}
</style>
