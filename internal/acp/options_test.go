package acp

import (
	"testing"

	acp "github.com/coder/acp-go-sdk"
)

// TestCreditsFromMeta：CodeBuddy 的 _meta.credits 是 "x0.29 credits" 这种写法，
// 展示层只要数字；认不出的格式原样保留，不能猜。
func TestCreditsFromMeta(t *testing.T) {
	cases := []struct{ raw, want string }{
		{"x0.29 credits", "×0.29"},
		{"x1 credits", "×1"},
		{" x0.00 credits ", "×0.00"},
		{"1.5x", "1.5x"}, // 不认识的格式原样透出
		{"", ""},
	}
	for _, c := range cases {
		meta := map[string]any{}
		if c.raw != "" {
			meta["credits"] = c.raw
		}
		if got := creditsFromMeta(meta); got != c.want {
			t.Fatalf("creditsFromMeta(%q) = %q, want %q", c.raw, got, c.want)
		}
	}
	if got := creditsFromMeta(nil); got != "" {
		t.Fatalf("nil meta 应返回空，实际 %q", got)
	}
	// 非字符串（有的 agent 可能报数字）不猜，直接忽略
	if got := creditsFromMeta(map[string]any{"credits": 0.29}); got != "" {
		t.Fatalf("数字形态应忽略，实际 %q", got)
	}
}

// TestConvertConfigOptionCarriesCredits：积分系数要随取值一起下发到前端。
func TestConvertConfigOptionCarriesCredits(t *testing.T) {
	desc := "x0.69 credits"
	flat := acp.SessionConfigSelectOptionsUngrouped{
		{
			Value:       acp.SessionConfigValueId("glm-5.4"),
			Name:        "GLM-5.4",
			Description: &desc,
			Meta:        map[string]any{"credits": "x0.69 credits"},
		},
		{
			Value: acp.SessionConfigValueId("hy4flash-free"),
			Name:  "Hy4 flash",
			Meta:  map[string]any{"credits": "x0.00 credits"},
		},
		{
			Value: acp.SessionConfigValueId("plain"),
			Name:  "无系数的模型",
		},
	}
	sel := &acp.SessionConfigOptionSelect{
		Id:           acp.SessionConfigId("model"),
		Name:         "Model",
		CurrentValue: acp.SessionConfigValueId("glm-5.4"),
		Options:      acp.SessionConfigSelectOptions{Ungrouped: &flat},
	}
	_, cap, ok := convertConfigOption(sel)
	if !ok {
		t.Fatal("model 选项应被识别")
	}
	if got := cap.Values[0].Credits; got != "×0.69" {
		t.Fatalf("第一个取值系数 = %q, want ×0.69", got)
	}
	if got := cap.Values[1].Credits; got != "×0.00" {
		t.Fatalf("免费模型系数 = %q, want ×0.00", got)
	}
	if got := cap.Values[2].Credits; got != "" {
		t.Fatalf("没报系数的取值应为空，实际 %q", got)
	}
}

// TestNormalizeModelsCarryCredits：走协议原生 models 的 agent（如 zcode）也带系数。
func TestNormalizeModelsCarryCredits(t *testing.T) {
	models := &acp.SessionModelState{
		CurrentModelId: acp.SessionModelId("m1"),
		AvailableModels: []acp.SessionModelInfo{
			{Id: acp.SessionModelId("m1"), Name: "M1", Meta: map[string]any{"credits": "x0.35 credits"}},
			{Id: acp.SessionModelId("m2"), Name: "M2"},
		},
	}
	caps := normalizeCapabilities(nil, models, nil)
	if len(caps) != 1 || caps[0].Kind != CapKindModel {
		t.Fatalf("应只有一项模型能力: %+v", caps)
	}
	if got := caps[0].Values[0].Credits; got != "×0.35" {
		t.Fatalf("模型系数 = %q, want ×0.35", got)
	}
	if got := caps[0].Values[1].Credits; got != "" {
		t.Fatalf("无系数模型应为空，实际 %q", got)
	}
}
