package acp

import (
	"context"
	"testing"
	"time"
)

// 进程在一轮进行中被回收（空闲回收/崩溃）时，这一轮必须收尾：
// 不能永远停在 running（投影不写、现场不清，重开只剩半截会话）。
func TestKilledProcSettlesRunningTurn(t *testing.T) {
	cfg := testConfig(t)
	cfg.IdleKillSeconds = 0 // 本用例手动回收，不让计时器掺和
	hang := make(chan struct{})
	t.Cleanup(func() { close(hang) })
	f := &fakeAgent{promptScript: func(fc *fakeConn, sid string) string {
		fc.w.notify("session/update", update(sid, "agent_message_chunk",
			map[string]any{"content": textBlock("已经答到一半")}))
		<-hang
		return "end_turn"
	}}
	m := newTestManager(t, &cfg, nil, f)
	th := mustThread(t, m)

	done := make(chan error, 1)
	go func() {
		_, err := m.Send(context.Background(), th.ID, "跑着的时候进程没了", nil, TurnHooks{})
		done <- err
	}()

	waitFor(t, 3*time.Second, "轮次开跑", func() bool {
		lv := m.liveOf(th.ID)
		return lv != nil && lv.turnID != ""
	})
	m.killLive(th.ID, "测试回收")

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("进程被杀后这一轮应以错误收尾")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("进程被杀后这一轮永远没收尾（永远 running）")
	}

	got, _ := m.Get(th.ID)
	if len(got.Messages) < 2 {
		t.Fatalf("这一轮应落进投影（至少 user+assistant），实际: %+v", got.Messages)
	}
	if got.Messages[0].Role != "user" || got.Messages[0].Text != "跑着的时候进程没了" {
		t.Fatalf("投影缺提问: %+v", got.Messages)
	}
	if got.State != StateIdle {
		t.Fatalf("收尾后会话应回到 idle，实际 %q", got.State)
	}
}

// 空闲回收不能杀掉「正在跑的那一轮」：Options/Capabilities 也会武装计时器，
// 而会话里那一轮可能正长跑。到点时还有轮次在跑，就只能续计时。
func TestIdleKillSparesRunningTurn(t *testing.T) {
	cfg := testConfig(t)
	cfg.IdleKillSeconds = 1
	hang := make(chan struct{})
	defer close(hang)
	f := &fakeAgent{promptScript: func(fc *fakeConn, sid string) string {
		fc.w.notify("session/update", update(sid, "agent_message_chunk",
			map[string]any{"content": textBlock("长任务开始")}))
		<-hang
		return "end_turn"
	}}
	m := newTestManager(t, &cfg, nil, f)
	th := mustThread(t, m)

	go func() { _, _ = m.Send(context.Background(), th.ID, "跑一个长任务", nil, TurnHooks{}) }()
	waitFor(t, 3*time.Second, "轮次开跑", func() bool {
		lv := m.liveOf(th.ID)
		return lv != nil && lv.turnID != ""
	})
	// 模拟轮次进行中前端来了一次能力清单请求（ensureProc 收尾时武装计时器）。
	m.armIdle(m.liveOf(th.ID).ps.key)

	// 计时器 1s 后到点：轮次还在跑，应当续计时而不是回收。
	time.Sleep(1600 * time.Millisecond)
	lv := m.liveOf(th.ID)
	if lv == nil || !lv.proc.alive() {
		t.Fatal("空闲计时器把正在跑的轮次杀了（会话会停在半截）")
	}
}

// 一轮卡住不放会话锁时，能力清单不能无限等下去：前端会一直显示「能力加载中」，
// 用户连模型/权限都改不了。
func TestCapabilitiesFailsFastWhileTurnStuck(t *testing.T) {
	cfg := testConfig(t)
	cfg.IdleKillSeconds = 0
	hang := make(chan struct{})
	defer close(hang)
	f := &fakeAgent{promptScript: func(fc *fakeConn, sid string) string {
		<-hang
		return "end_turn"
	}}
	m := newTestManager(t, &cfg, nil, f)
	th := mustThread(t, m)

	go func() { _, _ = m.Send(context.Background(), th.ID, "卡住的一轮", nil, TurnHooks{}) }()
	waitFor(t, 3*time.Second, "轮次开跑", func() bool {
		lv := m.liveOf(th.ID)
		return lv != nil && lv.turnID != ""
	})

	old := procLockWait
	procLockWait = 150 * time.Millisecond
	defer func() { procLockWait = old }()

	start := time.Now()
	if _, err := m.Capabilities(th.ID); err == nil {
		t.Fatal("会话锁被卡住的一轮占着时，能力清单应返回可重试的错误而不是空等")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("能力清单等了 %s 才返回，超时预算没生效", took)
	}
}
