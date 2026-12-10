// Package goal 是「目标推进协议」的共享件：单步提示词模板、回答首行标记的
// 解析与验收纪律。主会话的目标引擎（internal/agent/goal.go，任务形态）与
// ACP 智能体会话的 ThreadGoal（internal/acp，会话形态）共用同一套协议——
// 两边推进的轮次长得一样，判定口径也必须一致。
//
// 协议约定（借鉴 Codex goal 的纪律，见闪念调研 2026-12-10）：
//   - 每轮回答的第一行必须是 [继续] / [达成] / [受阻] 之一；缺标记按 [继续]
//     处理（保守：不轻易宣布完成）；
//   - 完成由模型申报，但必须通过验收纪律的逐条检查（对照当前实际状态、
//     禁凭意图/部分进展、禁缩小目标降格）；
//   - [受阻] 连续达到审计阈值（BlockedThreshold）才允许置 blocked，
//     同一阻塞跨轮复核，不许动不动挂起。
//
// 预算与暂停不在本包：token 预算由调用方（GoalRunner / Manager）累计与硬停，
// 暂停/恢复归用户控制。
package goal

import (
	"fmt"
	"strings"
	"time"
)

// 状态词：ParseAnswer 返回的状态（continue/achieved/stalled）与 ThreadGoal
// 的状态（active/paused/blocked/complete/limited）之间的换算由调用方负责，
// 这里只定义协议层的词。
const (
	StateContinue = "continue"
	StateAchieved = "achieved"
	StateStalled  = "stalled"
)

// BlockedThreshold 是 [受阻] 连续多少轮才允许把目标置为 blocked（审计阈值：
// 同一阻塞要跨轮复核，不许一轮受阻就挂起）。
const BlockedThreshold = 2

// MarkContinue 等三个标记是回答首行的协议词，StepPrompt 与 ParseAnswer 共用。
const (
	MarkContinue = "[继续]"
	MarkAchieved = "[达成]"
	MarkStalled  = "[受阻]"
)

// Discipline 是验收纪律段：拼进每一步的提示词，约束模型什么时候才允许
// 宣布达成（措辞借鉴 Codex goal 的内核注入原文）。
const Discipline = `
验收纪律（宣布达成前逐条自查）：
- 把「完成」当作未证实来对待：对照当前实际状态逐条核对目标里的每个要求，不要凭意图、
  部分进展、记忆或一段看起来合理的回答当作完成证据。
- 只有当前证据能证明每个要求都已满足、且没有遗留工作，才允许写 [达成]；证据不完整、
  间接、或还有任何要求缺失/未验证，就继续推进。
- 保持目标原样：现在做不完就朝着真正要求的结果推进一段，写 [继续]；不许把成功
  重定义成更小更简单的任务。
- [受阻] 要过审计：同一个真实阻塞跨轮复核仍然存在才允许再写 [受阻]；措辞变化但
  实质相同的阻塞视为同一条件。`

// StepPrompt 构造单步指令。goalKey 描述目标的会话语境（不依赖具体任务结构）：
// objective 是目标原文，progress 是此前各轮的进展摘要。
func StepPrompt(objective string, step, maxRounds int, progress []string) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("你在推进用户的一个目标（第 %d 轮 / 最多 %d 轮）。\n", step, maxRounds))
	b.WriteString("目标：" + objective + "\n")
	b.WriteString(fmt.Sprintf("当前时间：%s\n", time.Now().Format("2006-01-02 15:04:05 Monday")))
	if len(progress) > 0 {
		b.WriteString("已经做过的事：\n" + strings.Join(progress, "\n") + "\n")
	}
	b.WriteString(`
这一轮只推进目标的一小步（可以用你的全部工具，但别做与目标无关的事）。
回答的第一行必须是下列标记之一：
- [继续] 目标还没完成：第一行写 [继续]，后面简述这一轮做了什么、下一轮打算做什么。
- [达成] 目标已经完成：第一行写 [达成]，后面写给用户的结论（用户会收到这条消息）。
- [受阻] 缺少必要信息或需要用户决定：第一行写 [受阻]，后面说清楚卡在哪、需要用户做什么（不推送，等用户主动看）。
`)
	b.WriteString(Discipline)
	return b.String()
}

// ParseAnswer 解析目标推进协议。缺标记按"继续"处理（保守：不轻易宣布完成）。
func ParseAnswer(answer string) (state, body string) {
	lines := strings.SplitN(strings.TrimSpace(answer), "\n", 2)
	first := strings.TrimSpace(lines[0])
	if len(lines) == 2 {
		body = strings.TrimSpace(lines[1])
	}
	switch {
	case strings.HasPrefix(first, MarkAchieved):
		return StateAchieved, strings.TrimSpace(strings.TrimPrefix(first, MarkAchieved)) + Tail(body)
	case strings.HasPrefix(first, MarkStalled):
		return StateStalled, strings.TrimSpace(strings.TrimPrefix(first, MarkStalled)) + Tail(body)
	default:
		return StateContinue, strings.TrimSpace(strings.TrimPrefix(first, MarkContinue)) + Tail(body)
	}
}

// Tail 给正文补换行（首行标记之后的正文从第二行起）。
func Tail(body string) string {
	if body == "" {
		return ""
	}
	return "\n" + body
}
