// keyboard.js：软键盘弹起 / 收起的探测（Android 壳与浏览器通用）。
//
// 为什么需要它：键盘弹起时页面能用的高度会明显变矮——壳里（windowSoftInputMode=
// adjustResize）整个 WebView 变矮，浏览器里只有 visualViewport 变矮。两种情况都表现为
// 「有效可视高度」变小，所以拿它跟历史最大高度比：差值超过阈值就是键盘弹起。
//
// 键盘弹起时给 <html> 挂 .kb-open：底部导航收起，输入框直接贴到键盘上沿，头部与
// 对话列表留在原位——只有输入框往上浮，而不是整页被顶上去（见 mobile.css）。
//
// 阈值取 120px：浏览器地址栏伸缩、横竖屏切换带来的高度差都在这个量级以内，键盘高度
// （通常 ≥ 200px）落不到阈值里，避免把地址栏收起误判成键盘。

const THRESHOLD = 120

let open = false
let started = false
const subs = new Set()

// 有效可视高度：壳里 innerHeight 自己就变矮；浏览器里 innerHeight 不变、只有
// visualViewport 变矮，所以取两者里更矮的那个。
function viewHeight() {
  const vv = window.visualViewport
  return Math.min(window.innerHeight, vv ? vv.height : window.innerHeight)
}

/** 当前键盘是否弹起。 */
export function isKeyboardOpen() {
  return open
}

/** 订阅键盘状态变化；订阅时立刻回放一次当前状态。返回取消订阅函数。 */
export function onKeyboard(fn) {
  subs.add(fn)
  fn(open)
  return () => { subs.delete(fn) }
}

/** 开始探测（幂等：重复调用只装一次监听）。返回停止函数。 */
export function watchKeyboard() {
  if (started) return () => {}
  started = true
  let max = viewHeight() // 基线：键盘没弹起时的高度
  const apply = () => {
    const h = viewHeight()
    if (h > max) max = h // 键盘收起 / 横竖屏变化后重新取基线
    const now = max - h > THRESHOLD
    if (now === open) return
    open = now
    document.documentElement.classList.toggle('kb-open', open)
    subs.forEach(fn => fn(open))
  }
  window.addEventListener('resize', apply)
  const vv = window.visualViewport
  if (vv) vv.addEventListener('resize', apply)
  apply()
  return () => {
    window.removeEventListener('resize', apply)
    if (vv) vv.removeEventListener('resize', apply)
    started = false
    if (open) {
      open = false
      document.documentElement.classList.remove('kb-open')
    }
  }
}
