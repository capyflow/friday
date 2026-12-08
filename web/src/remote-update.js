// 远程更新待办：手机端在别的设备上点了「远程更新桌面端」，内核会把桌面端的
// 安装包下到这台电脑上，并把下载状态标成 remote=true。
//
// 替换 .app 这一步得桌面壳自己做（要退出应用、挂载 dmg、备份、替换、校验、
// 重开），内核干不了。所以这一侧常驻盯着那个标记——一旦就绪就自己替换重启，
// 不用人在电脑前点（这正是「人在外面用手机更新家里电脑」的意义）。
//
// 为什么放在网页而不是壳里轮询：主窗口的网页本来就在跑（窗口最小化也在），
// 轮询用的接口也是现成的；壳里另起一套 HTTP 客户端反而多一份状态。
import { api } from './api.js'
import { nativeInvoke, hasNative } from './tauri.js'

// 轮询间隔 3 秒：下载本身要几十秒，这个间隔跟得上，也不至于太吵。
const POLL_MS = 3000

let timer = null
// 已经触发过的（版本 + 包路径）：同一个包不重复触发——install_update 会退出
// 应用，重复调用只会报错。
const fired = new Set()

// startRemoteUpdateWatch 开始盯着。浏览器直访没有壳（装不了 .app），不启动。
export function startRemoteUpdateWatch() {
  if (timer || !hasNative()) return
  timer = setInterval(tick, POLL_MS)
  tick()
}

export function stopRemoteUpdateWatch() {
  if (timer) { clearInterval(timer); timer = null }
}

async function tick() {
  let st
  try {
    st = await api('GET', '/api/update')
  } catch {
    return // 没登录或网络抖了：下一轮再看
  }
  const dl = st && st.download
  // 只认「就绪 + 远程」：本机下载的包仍由人在界面上点「重启并更新」。
  if (!dl || dl.state !== 'ready' || !dl.remote) return
  if (!st.latest || !dl.path || !st.asset || !st.asset.sha256) return
  const key = st.latest + '|' + dl.path
  if (fired.has(key)) return
  fired.add(key)
  try {
    // 成功时应用会退出，这里等不到返回；失败则撤掉标记，下一轮再试。
    await nativeInvoke('install_update', {
      version: st.latest,
      dmgPath: dl.path,
      sha256: st.asset.sha256,
    })
  } catch {
    fired.delete(key)
  }
}
