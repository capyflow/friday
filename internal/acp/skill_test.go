package acp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/capyflow/friday/internal/skill"
)

// 外部 agent 收不到 Friday 的系统提示词：命中技能时正文必须随问题带过去，
// 否则它只能靠提示词里那句"去调 read_skill"——既依赖它自觉，又每轮都要重复交代。
func TestExternalAgentGetsSkillBody(t *testing.T) {
	f := &fakeAgent{promptScript: defaultScript}
	m := newTestManager(t, nil, nil, f)
	m.SetSkills(skillStoreWith(t, map[string]string{
		"morning": skillMorningRaw,
	}), false)
	th := mustThread(t, m)
	c := &collector{}
	if _, err := m.Send(context.Background(), th.ID, "/skill 晨会准备 准备今天的晨会", nil, c.hooks()); err != nil {
		t.Fatalf("Send 失败: %v", err)
	}
	blocks := firstPromptBlocks(t, f)
	if !strings.Contains(blocks, "晨会准备") {
		t.Fatalf("外部 agent 的 prompt 应带技能名:\n%s", blocks)
	}
	if !strings.Contains(blocks, "先报日期，再报天气。") {
		t.Fatalf("外部 agent 的 prompt 应带技能正文:\n%s", blocks)
	}
}

// 点名的技能不存在时不带任何技能块：宁可没有，也不降级去猜别的技能
// （与内置链路"没有叫 x 的可用技能"的口径一致）。
func TestExternalAgentUnknownSkillGetsNoBlock(t *testing.T) {
	f := &fakeAgent{promptScript: defaultScript}
	m := newTestManager(t, nil, nil, f)
	m.SetSkills(skillStoreWith(t, map[string]string{
		"morning": skillMorningRaw,
	}), false)
	th := mustThread(t, m)
	c := &collector{}
	if _, err := m.Send(context.Background(), th.ID, "/skill 不存在的技能 干活", nil, c.hooks()); err != nil {
		t.Fatalf("Send 失败: %v", err)
	}
	if blocks := firstPromptBlocks(t, f); strings.Contains(blocks, skillBlockName) {
		t.Fatalf("点名不存在的技能不该注入技能块:\n%s", blocks)
	}
}

// 没点名、也没开自动匹配时不该注入：技能是按次生效的，不是常驻提示词。
func TestExternalAgentNoSkillWithoutInvocation(t *testing.T) {
	f := &fakeAgent{promptScript: defaultScript}
	m := newTestManager(t, nil, nil, f)
	m.SetSkills(skillStoreWith(t, map[string]string{
		"morning": skillMorningRaw,
	}), false)
	th := mustThread(t, m)
	c := &collector{}
	if _, err := m.Send(context.Background(), th.ID, "帮我看看天气", nil, c.hooks()); err != nil {
		t.Fatalf("Send 失败: %v", err)
	}
	if blocks := firstPromptBlocks(t, f); strings.Contains(blocks, skillBlockName) {
		t.Fatalf("没点名就不该注入技能块:\n%s", blocks)
	}
}

// 自动匹配开启时：技能写 auto: true 且消息命中触发词，这一轮就带上技能正文。
func TestExternalAgentAutoMatchedSkill(t *testing.T) {
	f := &fakeAgent{promptScript: defaultScript}
	m := newTestManager(t, nil, nil, f)
	m.SetSkills(skillStoreWith(t, map[string]string{
		"morning": skillMorningAutoRaw,
	}), true)
	th := mustThread(t, m)
	c := &collector{}
	if _, err := m.Send(context.Background(), th.ID, "晨会", nil, c.hooks()); err != nil {
		t.Fatalf("Send 失败: %v", err)
	}
	blocks := firstPromptBlocks(t, f)
	if !strings.Contains(blocks, "先报日期，再报天气。") {
		t.Fatalf("自动匹配命中时该带上技能正文:\n%s", blocks)
	}
}

// 自动匹配关闭时，即使命中触发词也不带：全局开关是总闸。
func TestExternalAgentAutoTriggerOff(t *testing.T) {
	f := &fakeAgent{promptScript: defaultScript}
	m := newTestManager(t, nil, nil, f)
	m.SetSkills(skillStoreWith(t, map[string]string{
		"morning": skillMorningAutoRaw,
	}), false)
	th := mustThread(t, m)
	c := &collector{}
	if _, err := m.Send(context.Background(), th.ID, "晨会", nil, c.hooks()); err != nil {
		t.Fatalf("Send 失败: %v", err)
	}
	if blocks := firstPromptBlocks(t, f); strings.Contains(blocks, skillBlockName) {
		t.Fatalf("autoTrigger=false 时不该自动匹配:\n%s", blocks)
	}
}

// 内置 agent 走同一个 Brain：技能由 Brain 注入系统提示词，ACP 这层不能再带一份，
// 否则同一份正文会在系统提示词与问题正文里各出现一次。
func TestBuiltinAgentDoesNotGetSkillBlock(t *testing.T) {
	r := &stubRunner{handler: func(ctx context.Context, in stubAsk) (string, error) {
		return "好的", nil
	}}
	m, ws := newBuiltinManager(t, r, "")
	m.SetSkills(skillStoreWith(t, map[string]string{
		"morning": skillMorningRaw,
	}), false)
	th := mustBuiltinThread(t, m, ws)
	if _, err := m.Send(context.Background(), th.ID, "/skill 晨会准备 准备今天的晨会", nil, TurnHooks{}); err != nil {
		t.Fatalf("Send 失败: %v", err)
	}
	if q := r.lastAsk(t).Text; strings.Contains(q, skillBlockName) {
		t.Fatalf("内置会话的提问正文不该带技能块:\n%s", q)
	}
}

// 技能层没启用时（store 为 nil）不注入任何东西，也不能 panic。
func TestNoSkillStoreIsSafe(t *testing.T) {
	f := &fakeAgent{promptScript: defaultScript}
	m := newTestManager(t, nil, nil, f)
	th := mustThread(t, m)
	c := &collector{}
	if _, err := m.Send(context.Background(), th.ID, "/skill 晨会准备 干活", nil, c.hooks()); err != nil {
		t.Fatalf("Send 失败: %v", err)
	}
	if blocks := firstPromptBlocks(t, f); strings.Contains(blocks, skillBlockName) {
		t.Fatalf("没装配技能仓库时不该注入:\n%s", blocks)
	}
}

// firstPromptBlocks 返回第一次 prompt 的全部文本块拼起来的内容。
func firstPromptBlocks(t *testing.T, f *fakeAgent) string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.prompts) == 0 {
		t.Fatal("没收到 prompt 块")
	}
	return strings.Join(f.prompts[0], "\n")
}

// skillStoreWith 用一份临时的可写技能目录建仓库。
func skillStoreWith(t *testing.T, files map[string]string) *skill.Store {
	t.Helper()
	dir := t.TempDir()
	for id, content := range files {
		p := filepath.Join(dir, id)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p, "SKILL.md"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s := skill.NewStore(dir, "")
	if err := s.Err(); err != nil {
		t.Fatalf("技能仓库读取失败: %v", err)
	}
	return s
}

// 测试用的技能文件（原始字符串，避免转义手误）。
const skillMorningRaw = `---
name: 晨会准备
description: 汇总今日待办与天气
---
先报日期，再报天气。
`

const skillMorningAutoRaw = `---
name: 晨会准备
description: 汇总今日待办与天气
auto: true
triggers: ["晨会"]
---
先报日期，再报天气。
`
