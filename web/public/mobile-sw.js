// 移动端 PWA 的离线壳：服务器不在线时，浏览器直连 /mobile 会直接甩一张
// “网页无法打开 net::ERR_CONNECTION_REFUSED” 给用户——那不是我们的界面。
//
// 这个 SW 把移动端页面壳缓存下来：断网（或电脑没开、网络质量差）时仍然打得开
// 页面，由前端自己渲染「服务器不在线 + 重试 + 换地址」的卡片。
//
// 缓存策略：
//   ① 页面壳（/mobile）：网络优先 + 超时兜底——在线永远拿最新的；网络慢或断网
//      时不干等浏览器自己报错（那要几十秒，最后还给一张原生错误页），超时后
//      直接用上次缓存的壳；
//   ② 其它请求（接口、附件、WebSocket）：一律不缓存——接口数据带登录态且是活
//      数据，缓存它只会让用户看到别人的旧数据；断网时让请求照常失败，前端据此
//      显示离线态。
//
// 注意：SW 只能在安全上下文（https 且证书被信任，或 localhost）注册，且需要
// 用户先成功打开过一次页面。所以它治的是“打开过之后断网/网络变差”，治不了
// “第一次就断线”——那仍由壳（Android APP）或浏览器自己的错误页兜底。证书没被
// 信任时注册会失败（浏览器拒绝），脚本在 mobile-main.js 里会打日志说明。
//
// 兜底层级：缓存的壳 → 内置离线页（壳从没缓存成功时，至少不再给浏览器原生错误页）。

const CACHE = 'friday-mobile-v2'
const SHELL = '/mobile'
// 网络等待上限：超过就按“连不上”处理。网络差时真正卡住的是 TCP/TLS 建立，
// 浏览器默认要等几十秒才报错；这里 4 秒没拿到壳就先给离线态，用户点重试即可。
const NET_TIMEOUT = 4000

// 内置离线页：只在壳没缓存成功时兜底。内容只有「连不上 + 重试」，不依赖任何
// 外部资源（字体/图标都用内联 SVG 或系统字体），所以断网也一定渲染得出来。
const FALLBACK_HTML = `<!DOCTYPE html>
<html lang="zh-CN" data-theme="dark"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1, viewport-fit=cover">
<title>无法连接 · Friday</title>
<style>
  html,body{margin:0;height:100%;background:#141414;color:#e8e8ea;
    font-family:-apple-system,BlinkMacSystemFont,"PingFang SC","Helvetica Neue",sans-serif}
  body{display:flex;align-items:center;justify-content:center;padding:24px;
    box-sizing:border-box;text-align:center}
  .box{max-width:360px}
  .dot{width:56px;height:56px;border-radius:16px;background:#1f1f22;border:1px solid #303036;
    display:flex;align-items:center;justify-content:center;margin:0 auto 18px}
  h1{font-size:19px;margin:0 0 10px;font-weight:600}
  p{font-size:13px;line-height:1.7;color:#9a9aa2;margin:0 0 18px}
  button{appearance:none;border:0;border-radius:12px;padding:11px 22px;font-size:14px;
    font-weight:600;color:#fff;background:#3b82f6;cursor:pointer}
  .addr{font-size:12px;color:#6f6f77;margin-top:14px;word-break:break-all}
</style></head>
<body><div class="box">
  <div class="dot"><svg width="26" height="26" viewBox="0 0 24 24" fill="none"
    stroke="#9a9aa2" stroke-width="1.8" stroke-linecap="round">
    <path d="M3 12a9 9 0 0 1 18 0"/><path d="M6.5 12a5.5 5.5 0 0 1 11 0"/>
    <circle cx="12" cy="16.5" r="1.4" fill="#9a9aa2" stroke="none"/>
    <path d="M4 4l16 16"/></svg></div>
  <h1>无法连接 Friday 服务器</h1>
  <p>页面没能从电脑上取到。请确认电脑上的 Friday 正在运行、手机和电脑连的是同一个网络，
    然后再试一次。</p>
  <button type="button" onclick="location.reload()">重新加载</button>
  <div class="addr" id="addr"></div>
</div>
<script>document.getElementById('addr').textContent = location.host</script>
</body></html>`

function offlinePage() {
  return new Response(FALLBACK_HTML, {
    status: 200,
    headers: { 'Content-Type': 'text/html; charset=utf-8', 'Cache-Control': 'no-store' },
  })
}

// 把当前在线的壳刷进缓存。失败（网络差/服务器不在）不算错：断网时照旧用旧缓存。
async function cacheShell() {
  const res = await fetch(SHELL, { cache: 'reload' })
  if (!res || !res.ok) return false
  const copy = res.clone()
  const cache = await caches.open(CACHE)
  await cache.put(SHELL, copy)
  return true
}

self.addEventListener('install', e => {
  e.waitUntil(
    cacheShell()
      .catch(() => {}) // 壳拿不到不算安装失败：等下次联网再缓存
      .then(() => self.skipWaiting())
  )
})

self.addEventListener('activate', e => {
  e.waitUntil(
    caches.keys()
      .then(keys => Promise.all(keys.filter(k => k !== CACHE).map(k => caches.delete(k))))
      .then(() => self.clients.claim())
  )
})

// 带超时的网络请求：慢网下别让导航一直挂着，超时即按失败处理。
function fetchWithTimeout(req, ms) {
  const ctrl = new AbortController()
  const timer = setTimeout(() => ctrl.abort(), ms)
  return fetch(req, { signal: ctrl.signal }).finally(() => clearTimeout(timer))
}

self.addEventListener('fetch', e => {
  const req = e.request
  if (req.method !== 'GET') return
  const url = new URL(req.url)
  if (url.origin !== self.location.origin) return
  // 页面壳可能是 /mobile 也可能被带尾斜杠/查询串访问（?pair= 扫码配对就是这个），
  // 统一认作同一个壳，否则那些入口断网时又掉回浏览器的错误页。
  if (url.pathname !== SHELL && url.pathname !== SHELL + '/') return

  e.respondWith(
    fetchWithTimeout(req, NET_TIMEOUT)
      .then(res => {
        // 在线拿到新的就顺手更新缓存（断网后有最新的一份可用）
        if (res && res.ok) {
          const copy = res.clone()
          caches.open(CACHE).then(c => c.put(SHELL, copy)).catch(() => {})
        }
        return res
      })
      .catch(async () => (await caches.match(SHELL)) || offlinePage())
  )
})
