// activity.js 是「全局有多少事在发生」的唯一出口：桌面导航角标、托盘图标、
// 手机「工作区」标签角标都读这一份，谁拉到最新列表谁负责写。
//
// 为什么不让每个入口各自请求 /api/acp/threads：角标和托盘必须与列表同一个
// 口径，各拉一份就会出现「角标 2，列表里只有 1 条在跑」这种自相矛盾。
//
// 数据来自 /api/acp/threads 的 summary（服务端一次算好）；拿不到时前端按
// 会话列表自己折一份，口径保持一致。
import { reactive } from 'vue'

export const activity = reactive({ running: 0, needsYou: 0, failed: 0, stopped: 0 })

export function setActivity(sum) {
  const s = sum || {}
  activity.running = s.running || 0
  activity.needsYou = s.needsYou || 0
  activity.failed = s.failed || 0
  activity.stopped = s.stopped || 0
}

// summarizeThreads 是没拿到 summary 时的兜底：按线程字段粗算（审批数、末轮结果）。
export function summarizeThreads(threads) {
  const out = { running: 0, needsYou: 0, failed: 0, stopped: 0 }
  for (const t of threads || []) {
    const running = t.state === 'running'
    if (running) out.running++
    if (t.pendingApprovals > 0) out.needsYou++
    if (running) continue
    const s = t.lastTurn && t.lastTurn.status
    if (s === 'error') out.failed++
    else if (s === 'cancelled' || s === 'max_tokens' || s === 'refusal' || s === 'interrupted') out.stopped++
  }
  return out
}
