package acp

import (
	"testing"
	"time"
)

// lastTurnOf 是列表行「失败 / 已停止」的唯一依据：只读末轮，失败原因从紧随的
// note 里取，别把上一轮或下一轮的内容串进来。
func TestLastTurnOf(t *testing.T) {
	t0 := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)

	cases := []struct {
		name   string
		msgs   []Entry
		want   string // status，空 = 没有末轮
		errHit string
		at     time.Time
	}{
		{
			name: "正常跑完",
			msgs: []Entry{
				{Role: "user", Text: "hi", At: t0},
				{Role: "assistant", Text: "ok", At: t1, Stopped: "end_turn"},
			},
			want: "end_turn", at: t1,
		},
		{
			// 旧投影没有 stopped 字段：按完成算，不当成异常。
			name: "旧数据无 stopped",
			msgs: []Entry{{Role: "assistant", Text: "ok", At: t1}},
			want: "end_turn", at: t1,
		},
		{
			name: "被你停掉",
			msgs: []Entry{
				{Role: "user", Text: "hi", At: t0},
				{Role: "assistant", Text: "半截", At: t1, Stopped: "cancelled"},
			},
			want: "cancelled", at: t1,
		},
		{
			name: "失败带原因",
			msgs: []Entry{
				{Role: "assistant", Text: "（本轮没有产出文本）", At: t1, Stopped: "error"},
				{Role: "note", Text: "本轮失败：连接超时", At: t1},
			},
			want: "error", errHit: "连接超时", at: t1,
		},
		{
			// 失败原因只认「紧跟着这一轮」的 note，不能把后面某轮的原因挂上来。
			name: "失败原因不串轮",
			msgs: []Entry{
				{Role: "assistant", Text: "a", At: t0, Stopped: "error"},
				{Role: "user", Text: "再来", At: t1},
				{Role: "assistant", Text: "b", At: t1},
				{Role: "note", Text: "本轮失败：不该出现", At: t1},
			},
			want: "end_turn", at: t1,
		},
		{
			name: "在途一轮（最后一条是 user）取上一轮",
			msgs: []Entry{
				{Role: "assistant", Text: "a", At: t0, Stopped: "max_tokens"},
				{Role: "user", Text: "新问题", At: t1},
			},
			want: "max_tokens", at: t0,
		},
		{name: "空投影", msgs: nil, want: ""},
		{name: "只有提问", msgs: []Entry{{Role: "user", Text: "hi", At: t0}}, want: ""},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := lastTurnOf(c.msgs)
			if c.want == "" {
				if got != nil {
					t.Fatalf("期望 nil，得 %+v", got)
				}
				return
			}
			if got == nil {
				t.Fatalf("期望 %q，得 nil", c.want)
			}
			if got.Status != c.want {
				t.Errorf("status = %q，期望 %q", got.Status, c.want)
			}
			if c.errHit != "" && got.Error != c.errHit {
				t.Errorf("error = %q，期望 %q", got.Error, c.errHit)
			}
			if c.at != (time.Time{}) && !got.At.Equal(c.at) {
				t.Errorf("at = %v，期望 %v", got.At, c.at)
			}
		})
	}
}
