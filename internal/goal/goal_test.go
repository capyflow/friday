package goal

import (
	"strings"
	"testing"
)

func TestParseAnswer(t *testing.T) {
	cases := []struct {
		in    string
		state string
		body  string
	}{
		{"[继续] 做了半步\n下一步再查", StateContinue, "做了半步\n下一步再查"},
		{"[达成] 全部跑通", StateAchieved, "全部跑通"},
		{"[受阻] 缺少 API key\n需要用户提供", StateStalled, "缺少 API key\n需要用户提供"},
		{"没有标记的回答", StateContinue, "没有标记的回答"}, // 缺标记按继续（保守：整段当正文）
		{"   [达成] 有前导空白", StateAchieved, "有前导空白"}, // TrimSpace 容忍
	}
	for _, c := range cases {
		state, body := ParseAnswer(c.in)
		if state != c.state {
			t.Errorf("ParseAnswer(%q) state=%q, want %q", c.in, state, c.state)
		}
		if body != c.body {
			t.Errorf("ParseAnswer(%q) body=%q, want %q", c.in, body, c.body)
		}
	}
}

func TestStepPromptCarriesDiscipline(t *testing.T) {
	p := StepPrompt("把仓库测试跑绿", 2, 8, []string{"第 1 轮：修了导入"})
	for _, kw := range []string{"把仓库测试跑绿", "第 2 轮 / 最多 8 轮", "[继续]", "[达成]", "[受阻]", "已经做过的事", "第 1 轮：修了导入"} {
		if !strings.Contains(p, kw) {
			t.Errorf("StepPrompt 缺 %q", kw)
		}
	}
	// 验收纪律三要点：对照实况逐条核对、禁缩小目标、受阻审计
	for _, kw := range []string{"对照当前实际状态", "重定义成更小更简单的任务", "审计"} {
		if !strings.Contains(p, kw) {
			t.Errorf("验收纪律缺 %q", kw)
		}
	}
}
