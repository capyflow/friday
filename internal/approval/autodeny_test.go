package approval

import (
	"context"
	"errors"
	"testing"
	"time"
)

// 会议席位这类无人值守会话：审批卡不进队列、不等待，直接按拒绝结算。
// 若走正常入队（confirm 5 分钟超时），一场会议会被拖到发言超时、席位判缺席。
func TestAutoDenyGateRejectsWithoutQueueing(t *testing.T) {
	// auto 模式故意也拦：会议只读是会议自己的硬约束，不该被全局权限档位改口。
	q := New(string(ModeAuto), nil, 0)
	q.SetAutoDenyGate(func(o Origin) string {
		if o.ThreadID == "t-meeting" {
			return "会议席位无人值守，会议只读"
		}
		return ""
	})
	q.SetOriginResolver(func(context.Context) Origin {
		return Origin{Source: SourceACP, ThreadID: "t-meeting"}
	})

	start := time.Now()
	err := q.Request("write_file", "写 a.go", "x")
	if !errors.Is(err, ErrDenied) {
		t.Fatalf("期望 ErrDenied，得到 %v", err)
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("否决闸门不该等待，耗时 %v", elapsed)
	}
	if n := len(q.Pending()); n != 0 {
		t.Fatalf("卡不该入队，pending=%d", n)
	}

	// 非会议来源照旧走原语义（auto 直接放行）。
	q.SetOriginResolver(func(context.Context) Origin {
		return Origin{Source: SourceACP, ThreadID: "t-normal"}
	})
	if err := q.Request("write_file", "写 a.go", "x"); err != nil {
		t.Fatalf("非会议来源应放行，得到 %v", err)
	}
}
