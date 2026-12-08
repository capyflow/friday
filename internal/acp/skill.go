package acp

import (
	"strings"
	"unicode/utf8"

	"github.com/capyflow/friday/internal/skill"
)

// skill.go 把 Friday 的技能正文随 prompt 块发给外部 agent。
//
// 为什么需要它：ACP 协议没有「技能」这个概念，外部 agent 收不到 Friday 的系统提示词，
// 所以内置 agent 那套「命中技能 → 正文注入系统提示词」的机制对它们完全无效。
// 剩下的办法只有两条：让 agent 自己去调 read_skill 取（要它在提示词里点名，
// 而且每次都要重复交代），或者 Friday 直接把正文随这一轮的问题带过去。
// 这里是第二条：外部 agent 不需要知道 Friday 有技能这回事，收到问题就已经带着规范。
//
// 与内置链路的分工：内置 agent（agentCfg.Builtin）走同一个 Brain，技能由
// internal/agent 的 resolveSkill 注入系统提示词（见 brain.go），这里不再重复注入
// ——否则同一份技能正文会在系统提示词与问题正文里各出现一次。

// skillBlockName 是技能块的标记：外部 agent 收到这段就知道「这是要照着做的规范」。
// 与框架注入系统提示词时的 <skill-instruction> 语义一致，但这里用的是普通文本块
// ——外部 agent 拿不到 Friday 的系统提示词，只能靠正文里的标记识别。
const skillBlockName = "【Friday 技能】"

// skillRemindName 是「同一技能已交代过」的续行标记：正文只在首次发，之后每轮只带
// 一行提醒，让 agent 知道自己仍在按哪份规范做事。
const skillRemindName = "【Friday 技能·续】"

// skillBlock 生成随这一轮问题发给外部 agent 的技能块。
//
// 返回空串表示这一轮不该带技能（没点名、技能层未启用、技能不存在或不可用）。
//
// 长度口径与内置链路一致（skill.InlineBudget）：预算内整段给，超预算只给概览——
// 概览里写明正文有多长、怎么用 read_skill 取全文（外部 agent 经门面也能调它）。
// 不做这个判断的话，上万字的技能会整段硬塞进每一轮。
func skillBlock(e *skill.Entry) string {
	return skillOutlineBlock(e)
}

// skillRemindBlock 生成「这份技能已经交代过了」的续行提醒。
//
// 为什么需要它：技能正文是随**用户消息**发过去的，外部 agent 会把它存进会话历史——
// 每轮命中就叠一份，10 轮就是 10 份技能正文躺在上下文里（内置链路不存在这问题：
// 那边技能拼在系统提示词里，每轮重建，不进历史）。所以同一会话里同一技能只发一次
// 正文，之后每轮只带一行提醒——语义不变（agent 仍知道按哪份规范做事），
// 上下文不再线性膨胀。
func skillRemindBlock(e *skill.Entry) string {
	if e == nil || !e.Usable() || e.Skill == nil {
		return ""
	}
	name := strings.TrimSpace(e.Skill.Metadata.Name)
	if name == "" {
		return ""
	}
	return skillRemindName + name + "\n" +
		"继续按上面这份技能做事（正文已交代过，不再重复发送）。" +
		"需要正文全文或引用资料时，用 read_skill({\"name\":\"" + name + "\"}) 取。"
}

// resolveSkill 决定这一轮给外部 agent 带哪份技能。
//
// 选择口径与内置 agent 一致（internal/skill/select.go）：
//   - 显式点名优先：消息以 "/skill 名" 或 "$名" 开头时按名取，点名不存在就不带
//     （不降级去猜）——与内置链路「没有叫 x 的可用技能」的口径一致。
//   - 其次自动匹配：技能自身写 auto: true 且配置 skills.autoTrigger 开启时，
//     按触发词/描述打分命中。
//
// 文本是用户这一轮的原话。点名语法解析出来的正文部分在这里用不到
// （剥前缀是内置链路的事——那边要把重写后的问题送进 Brain），所以只取名字。
// 自动匹配跑在原话上：显式点名已经返回了，不会走到这里。
func resolveSkill(text string, store *skill.Store, autoTrigger bool) *skill.Entry {
	if store == nil {
		return nil
	}
	name, _, invoked := skill.ParseInvocation(text)
	if invoked {
		e, ok := store.FindName(name)
		if !ok || !e.Usable() {
			return nil
		}
		return e
	}
	if !autoTrigger {
		return nil
	}
	e, _, ok := skill.Match(text, store.Candidates(), skill.MatchConfig{Enabled: true})
	if !ok {
		return nil
	}
	return e
}

// skillOutlineBlock 生成「按需取」形态的技能块：只给概览 + 明确的取全文指引。
//
// 为什么默认走这个形态：技能正文是随**用户消息**发过去的，外部 agent 会把它存进
// 会话历史——每轮命中就叠一份（内置链路不存在这问题：那边技能拼在系统提示词里，
// 每轮重建，不进历史）。概览只有几百字，agent 需要细节时自己调 read_skill 取全文
// （门面默认暴露注册表里的全部工具，read_skill 就在其中）。
//
// 代价：agent 得愿意多调一次工具。所以短技能（预算内）仍整段给——一次到位，
// 不折腾；长技能才走概览通道。
func skillOutlineBlock(e *skill.Entry) string {
	if e == nil || !e.Usable() || e.Skill == nil {
		return ""
	}
	name := strings.TrimSpace(e.Skill.Metadata.Name)
	if name == "" {
		return ""
	}
	content := strings.TrimSpace(e.Skill.Content)
	if content == "" {
		return ""
	}
	if utf8.RuneCountInString(content) <= skill.InlineBudget {
		// 预算内：整段给，一次到位。
		var b strings.Builder
		b.WriteString(skillBlockName + name + "\n")
		if desc := strings.TrimSpace(e.Skill.Metadata.Description); desc != "" {
			b.WriteString(desc + "\n")
		}
		b.WriteString("\n" + content)
		return b.String()
	}
	// 超预算：只给概览，正文与引用资料由 agent 按需取。
	return skillBlockName + name + "\n" + e.Overview()
}
