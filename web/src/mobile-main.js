import { createApp } from 'vue'
import MobileApp from './mobile/MobileApp.vue'
import { initTheme } from './theme.js'
import './style.css'
import './mobile/mobile.css'

// 移动端入口（/mobile）：与桌面共用全局样式（消息气泡/时间线/markdown 全套
// 类都定义在 style.css），mobile.css 只做数字端版式覆盖；主题机制同源。
initTheme() // 挂载前定好主题（mobile.html 已有内联预设，这里兜底）
createApp(MobileApp).mount('#root')

// 离线壳：服务器不在线时，浏览器直连会甩一张 ERR_CONNECTION_REFUSED 报错页。
// 这里的 SW 把页面壳缓存下来，断网后照样打得开，由前端渲染「服务器不在线」。
// 作用域限定 /mobile——桌面端（/、/palette 等）不受影响。
//
// 注册失败不影响正常使用，但要出声：最典型的失败是「证书未被信任」——那种情况下
// 浏览器按非安全上下文处理，拒绝注册 SW，断网时就只剩浏览器自己的错误页。日志留
// 下来，离线卡片也会据此提示（见 MobileApp.vue 的 noShell）。
if ('serviceWorker' in navigator) {
  const register = () => {
    navigator.serviceWorker.register('/mobile-sw.js', { scope: '/mobile' }).catch(err => {
      console.warn('[mobile] 离线保护未启用，断网时只能看到浏览器错误页：', err && err.message || err)
    })
  }
  if (document.readyState === 'complete') register()
  else window.addEventListener('load', register)
}
