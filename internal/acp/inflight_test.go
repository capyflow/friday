// inflight_test.go 验「轮次中途进程退出」的现场还原：
// 正常轮次不受影响；进程被杀后重启，已发生的内容（问过什么、答到哪）要能还原。
package acp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/capyflow/friday/internal/config"
)

// inflightPathOf 取某份投影旁边的现场文件路径。
func inflightPathOf(t *testing.T, projectionPath string) string {
	t.Helper()
	return filepath.Join(filepath.Dir(projectionPath), "acp-inflight.json")
}

// TestInflightNormalTurnLeavesNoResidue 正常轮次跑完不留现场：
// 否则下次启动会把它当成「被中断的那一轮」又还原一遍，重复内容。
func TestInflightNormalTurnLeavesNoResidue(t *testing.T) {
	f := &fakeAgent{promptScript: defaultScript}
	m := newTestManager(t, nil, nil, f)
	th := mustThread(t, m)

	if _, err := m.Send(context.Background(), th.ID, "打个招呼", nil, (&collector{}).hooks()); err != nil {
		t.Fatalf("Send 失败: %v", err)
	}
	if _, err := os.Stat(inflightPathOf(t, m.path)); err == nil {
		t.Fatal("正常轮次跑完不该留下现场文件")
	}
	// 主投影不受影响：仍然是一条 user + 一条 assistant。
	got, ok := m.Get(th.ID)
	if !ok {
		t.Fatal("thread 丢失")
	}
	if len(got.Messages) != 2 || got.Messages[0].Role != "user" || got.Messages[1].Role != "assistant" {
		t.Fatalf("投影不符: %+v", got.Messages)
	}
}

// TestInflightRestoresInterruptedTurn 核心用例：这一轮跑到一半，进程被带走
// （模拟内核被杀 / 服务重启），重启后内容要还原出来——而不是一条空会话。
func TestInflightRestoresInterruptedTurn(t *testing.T) {
	f := &fakeAgent{promptScript: defaultScript}
	m := newTestManager(t, nil, nil, f)
	th := mustThread(t, m)

	// 手工摆一份「跑了一半」的现场：用户发了什么、agent 已经答到哪。
	m.writeInflight(m.threads[th.ID], "turn-1", "帮我看看这个目录", nil)
	m.appendInflightAnswer(m.threads[th.ID], "turn-1", "我先列一下目录：foo.txt")

	// 模拟进程被杀：直接丢掉内存里的 Manager，另起一个读同一份投影。
	m.Close()
	dir := filepath.Dir(m.path)
	m2 := NewManager(func() config.AcpConfig { return testConfig(t) }, nil, filepath.Join(dir, "threads.json"))
	t.Cleanup(m2.Close)

	got, ok := m2.Get(th.ID)
	if !ok {
		t.Fatal("重启后会话丢了")
	}
	if len(got.Messages) < 2 {
		t.Fatalf("中断的轮次没有还原出来: %+v", got.Messages)
	}
	if got.Messages[0].Role != "user" || got.Messages[0].Text != "帮我看看这个目录" {
		t.Fatalf("用户消息没还原: %+v", got.Messages)
	}
	if got.Messages[1].Role != "assistant" || !strings.Contains(got.Messages[1].Text, "foo.txt") {
		t.Fatalf("已产出的回答没还原: %+v", got.Messages)
	}
	if got.Messages[1].Stopped != "interrupted" {
		t.Fatalf("还原的这条应标为中断: %+v", got.Messages[1])
	}
	// 还要有一条说明为什么断在这里。
	last := got.Messages[len(got.Messages)-1]
	if last.Role != "note" || !strings.Contains(last.Text, "中断") {
		t.Fatalf("缺少中断说明: %+v", got.Messages)
	}
	// 状态要是 interrupted（前端据此挂「上次会话被中断」横幅）。
	if got.State != StateInterrupted {
		t.Fatalf("状态应为 interrupted，实际 %q", got.State)
	}
	// 还原完要把现场清掉：下次启动不该再还原一遍。
	if _, err := os.Stat(inflightPathOf(t, filepath.Join(dir, "threads.json"))); err == nil {
		t.Fatal("还原后现场文件应被清掉")
	}
}

// TestInflightRestoreIsIdempotent 轮末正常跑完、只是清现场失败时（现场还在），
// 重启不该把同一轮再还原一遍——否则历史里会出现两条一样的问答。
func TestInflightRestoreIsIdempotent(t *testing.T) {
	f := &fakeAgent{promptScript: defaultScript}
	m := newTestManager(t, nil, nil, f)
	th := mustThread(t, m)

	if _, err := m.Send(context.Background(), th.ID, "打个招呼", nil, (&collector{}).hooks()); err != nil {
		t.Fatalf("Send 失败: %v", err)
	}
	// 模拟「清现场失败」：把现场补回去（内容与这一轮一致）。
	m.writeInflight(m.threads[th.ID], "turn-1", "打个招呼", nil)

	dir := filepath.Dir(m.path)
	m.Close()
	m2 := NewManager(func() config.AcpConfig { return testConfig(t) }, nil, filepath.Join(dir, "threads.json"))
	t.Cleanup(m2.Close)

	got, ok := m2.Get(th.ID)
	if !ok {
		t.Fatal("重启后会话丢了")
	}
	if len(got.Messages) != 2 {
		t.Fatalf("已完成的轮次被重复还原: %+v", got.Messages)
	}
}

// TestInflightAppendAnswerIgnoresStaleTurn 续写正文时若轮次已被顶替（turnID 对不上），
// 不能把上一轮的正文写进新一轮的现场。
func TestInflightAppendAnswerIgnoresStaleTurn(t *testing.T) {
	m := newTestManager(t, nil, nil, &fakeAgent{})
	th := mustThread(t, m)

	m.writeInflight(m.threads[th.ID], "turn-1", "第一问", nil)
	m.appendInflightAnswer(m.threads[th.ID], "turn-2", "另一轮的正文")

	recs := m.inflight.read()
	rec := recs[th.ID]
	if rec.Answer != "" {
		t.Fatalf("过期轮次的正文不该写进来: %q", rec.Answer)
	}
	m.appendInflightAnswer(m.threads[th.ID], "turn-1", "这一轮的正文")
	rec = m.inflight.read()[th.ID]
	if rec.Answer != "这一轮的正文" {
		t.Fatalf("正文续写不符: %q", rec.Answer)
	}
}

// TestInflightStoreKeepsConcurrentThreads 多条会话同时在跑时，各自的现场不能互相覆盖。
func TestInflightStoreKeepsConcurrentThreads(t *testing.T) {
	m := newTestManager(t, nil, nil, &fakeAgent{})
	ws := mustWorkspace(t, m)
	a := mustThreadIn(t, m, ws)
	b := mustThreadIn(t, m, ws)

	m.writeInflight(m.threads[a.ID], "turn-a", "问题 A", nil)
	m.writeInflight(m.threads[b.ID], "turn-b", "问题 B", nil)
	m.appendInflightAnswer(m.threads[a.ID], "turn-a", "答案 A")

	recs := m.inflight.read()
	if len(recs) != 2 {
		t.Fatalf("两条现场应并存: %+v", recs)
	}
	if recs[a.ID].Question != "问题 A" || recs[b.ID].Question != "问题 B" {
		t.Fatalf("现场被互相覆盖: %+v", recs)
	}
	if recs[a.ID].Answer != "答案 A" || recs[b.ID].Answer != "" {
		t.Fatalf("正文续写串了: %+v", recs)
	}
}

// TestInflightRestoreSkipsDeletedThread 会话被删了但现场还在（删会话时没清干净）：
// 重启后不该凭空造出一条会话。
func TestInflightRestoreSkipsDeletedThread(t *testing.T) {
	m := newTestManager(t, nil, nil, &fakeAgent{})
	th := mustThread(t, m)

	m.writeInflight(m.threads[th.ID], "turn-1", "问过一句", nil)
	if !m.Delete(th.ID) {
		t.Fatal("删除会话失败")
	}
	dir := filepath.Dir(m.path)
	m.Close()
	m2 := NewManager(func() config.AcpConfig { return testConfig(t) }, nil, filepath.Join(dir, "threads.json"))
	t.Cleanup(m2.Close)

	if _, ok := m2.Get(th.ID); ok {
		t.Fatal("已删的会话不该被现场还原出来")
	}
}

// TestE2EInflightSurvivesKill 端到端：模拟「轮次进行到一半、进程被杀」，
// 再新建 Manager（= 重启内核），看已发生的内容是否还原并落进投影。
func TestE2EInflightSurvivesKill(t *testing.T) {
	f := &fakeAgent{promptScript: defaultScript}
	m := newTestManager(t, nil, nil, f)
	th := mustThread(t, m)

	// 手工模拟「轮次进行到一半、进程被杀」：现场文件里有用户消息与半截回答，
	// 主投影里什么都没有（这正是 appendTurnLocked 没执行的样子）。
	m.writeInflight(m.threads[th.ID], "turn-x", "请检查一下构建产物", nil)
	m.appendInflightAnswer(m.threads[th.ID], "turn-x", "正在检查，已经看到 3 个产物文件")

	dir := filepath.Dir(m.path)
	m.Close()

	// 重启：新建 Manager（读同一份投影 + 同一份现场）。
	m2 := NewManager(func() config.AcpConfig { return testConfig(t) }, nil, filepath.Join(dir, "threads.json"))
	t.Cleanup(m2.Close)

	got, ok := m2.Get(th.ID)
	if !ok {
		t.Fatal("重启后会话丢了")
	}
	if len(got.Messages) != 3 {
		t.Fatalf("应有三条（user/assistant/note），实际 %d: %+v", len(got.Messages), got.Messages)
	}
	if got.Messages[0].Role != "user" || got.Messages[0].Text != "请检查一下构建产物" {
		t.Fatalf("用户消息不对: %+v", got.Messages[0])
	}
	if got.Messages[1].Role != "assistant" || !strings.Contains(got.Messages[1].Text, "3 个产物文件") {
		t.Fatalf("已产出正文不对: %+v", got.Messages[1])
	}
	if got.Messages[2].Role != "note" {
		t.Fatalf("缺中断说明: %+v", got.Messages[2])
	}
	// 落盘确认：还原的内容真的写进了投影文件（不是只在内存里）。
	data, err := os.ReadFile(filepath.Join(dir, "threads.json"))
	if err != nil {
		t.Fatalf("读投影失败: %v", err)
	}
	if !strings.Contains(string(data), "请检查一下构建产物") {
		t.Fatal("还原的内容没有落进投影")
	}
}

// TestGetWithInflightShowsPendingQuestion 另一端正在跑的那一轮：详情视图要带上这一轮
// 的提问——投影要轮末才落盘，事件流在 since=0 订阅时又会跳过缓冲里的旧事件，两头
// 都空的话，客户端在轮次进行中打开会话就只看得见回答、看不见提问。
func TestGetWithInflightShowsPendingQuestion(t *testing.T) {
	m := newTestManager(t, nil, nil, &fakeAgent{})
	th := mustThread(t, m)

	// 没有在途轮次：视图就是投影本身。
	if got, ok := m.GetWithInflight(th.ID); !ok || len(got.Messages) != 0 {
		t.Fatalf("没有在途轮次时不该凭空多出消息: ok=%v %+v", ok, got.Messages)
	}

	m.writeInflight(m.threads[th.ID], "turn-1", "手机端问的这句", []string{"a.png"})
	got, ok := m.GetWithInflight(th.ID)
	if !ok {
		t.Fatal("thread 丢失")
	}
	if len(got.Messages) != 1 {
		t.Fatalf("在途提问没补进视图: %+v", got.Messages)
	}
	last := got.Messages[0]
	if last.Role != "user" || last.Text != "手机端问的这句" || last.Images != 1 || len(last.Files) != 1 {
		t.Fatalf("补进去的提问不对: %+v", last)
	}
	// 只改视图副本：投影本身不能动（轮末还要按既有语义落盘）。
	if raw, _ := m.Get(th.ID); len(raw.Messages) != 0 {
		t.Fatalf("投影不该被视图改动: %+v", raw.Messages)
	}
}

// TestGetWithInflightSkipsLandedTurn 轮末已落盘、只是现场没清掉：不补第二遍，
// 否则同一句问两遍。
func TestGetWithInflightSkipsLandedTurn(t *testing.T) {
	f := &fakeAgent{promptScript: defaultScript}
	m := newTestManager(t, nil, nil, f)
	th := mustThread(t, m)
	if _, err := m.Send(context.Background(), th.ID, "打个招呼", nil, (&collector{}).hooks()); err != nil {
		t.Fatalf("Send 失败: %v", err)
	}
	// 模拟「清现场失败」：把这一轮的现场补回去，开始时刻取零值（早于落盘那条的时间）。
	m.inflight.put(inflightRecord{ThreadID: th.ID, TurnID: "turn-1", Question: "打个招呼"})

	got, _ := m.GetWithInflight(th.ID)
	if len(got.Messages) != 2 {
		t.Fatalf("已落盘的轮次被重复补了一遍: %+v", got.Messages)
	}
}

// TestGetWithInflightKeepsRepeatedQuestion 同一句话以前问过、现在又在跑：仍要补上，
// 不能因为历史里有同名的提问就当成「已经有了」。
func TestGetWithInflightKeepsRepeatedQuestion(t *testing.T) {
	f := &fakeAgent{promptScript: defaultScript}
	m := newTestManager(t, nil, nil, f)
	th := mustThread(t, m)
	if _, err := m.Send(context.Background(), th.ID, "继续", nil, (&collector{}).hooks()); err != nil {
		t.Fatalf("Send 失败: %v", err)
	}
	// 又一轮正在进行中，问的还是那句「继续」。
	m.writeInflight(m.threads[th.ID], "turn-2", "继续", nil)

	got, _ := m.GetWithInflight(th.ID)
	if len(got.Messages) != 3 || got.Messages[2].Role != "user" || got.Messages[2].Text != "继续" {
		t.Fatalf("在途的重复提问没补上: %+v", got.Messages)
	}
}
