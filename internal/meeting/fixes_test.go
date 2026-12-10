// fixes_test.go 覆盖复审后修的几处会议缺陷：终态不被覆盖、启动失败回滚、列表瘦身、
// 投影损坏备份、空转熔断、终态回收席位、同一席位不叠发。
package meeting

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 用户先点停止（已落 Closed），随后那一轮的裁判/发言以"会议已停止"失败返回：
// 不能把已结束的会议改写回 failed。
func TestFailKeepsTerminalStatus(t *testing.T) {
	m, _ := newTestManager(t, nil)
	created, err := m.Create(testMeeting())
	if err != nil {
		t.Fatalf("创建失败: %v", err)
	}
	if err := m.Stop(created.ID); err != nil {
		t.Fatalf("停止失败: %v", err)
	}
	m.fail(created.ID, "裁判失败: 会议已停止")
	got, _ := m.Get(created.ID)
	if got.Status != StatusClosed {
		t.Fatalf("终态被覆盖成 %s", got.Status)
	}
}

// Start 落盘失败要把内存状态一起退回 draft：否则会议停在 running 却没有 goroutine，
// 而 Start 只接受 draft，用户既开不了也退不回。
func TestStartRollsBackWhenSaveFails(t *testing.T) {
	dir := t.TempDir()
	m := New(Options{Runner: &fakeRunner{}, Path: filepath.Join(dir, "meetings.json")})
	created, err := m.Create(testMeeting())
	if err != nil {
		t.Fatalf("创建失败: %v", err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Skipf("无法把目录设为只读: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	if _, err := m.Start(created.ID); err == nil {
		t.Fatal("落盘失败时 Start 应报错")
	}
	got, _ := m.Get(created.ID)
	if got.Status != StatusDraft {
		t.Fatalf("状态应回滚成 draft，得到 %s", got.Status)
	}
	if got.StartedAt != nil {
		t.Fatal("StartedAt 应被清空")
	}
}

// 列表只回摘要：发言正文可能上百 KB，历史一多首屏线性变慢。
func TestListSummariesDropsBodies(t *testing.T) {
	m, _ := newTestManager(t, nil)
	created, err := m.Create(testMeeting())
	if err != nil {
		t.Fatalf("创建失败: %v", err)
	}
	m.update(created.ID, func(x *Meeting) {
		x.Round = 2
		x.Rounds = []Round{{N: 1, Speeches: []Speech{{ID: "s1", Text: strings.Repeat("x", 500)}}}}
		x.Draft = "草稿"
		x.Verdict = &Verdict{Rationale: "理由"}
		x.OpenIssues = []string{"待改"}
	})

	sums := m.ListSummaries()
	if len(sums) != 1 {
		t.Fatalf("摘要条数 = %d", len(sums))
	}
	s := sums[0]
	if s.Rounds != nil || s.Verdict != nil || s.Draft != "" || s.OpenIssues != nil {
		t.Fatalf("摘要里不该带正文: rounds=%v verdict=%v draft=%q issues=%v", s.Rounds != nil, s.Verdict != nil, s.Draft, s.OpenIssues)
	}
	if s.Round != 2 || s.MaxRounds != created.MaxRounds {
		t.Fatalf("列表要用的字段丢了: round=%d maxRounds=%d", s.Round, s.MaxRounds)
	}
	if full := m.List(); len(full[0].Rounds) != 1 {
		t.Fatal("List 仍应回全量（详情接口用它）")
	}
}

// 投影损坏要改名备份：否则下一次落盘直接覆盖，历史会议静默消失。
func TestCorruptProjectionBackedUp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "meetings.json")
	if err := os.WriteFile(path, []byte("{不是 json"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := New(Options{Runner: &fakeRunner{}, Path: path})
	if got := m.ListSummaries(); len(got) != 0 {
		t.Fatalf("损坏的投影不该加载出会议: %d", len(got))
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	backed := false
	for _, e := range entries {
		if strings.Contains(e.Name(), ".bak-") {
			backed = true
		}
	}
	if !backed {
		t.Fatalf("损坏的投影应被改名备份，目录里只有: %v", entries)
	}
	if _, err := m.Create(testMeeting()); err != nil {
		t.Fatalf("备份后应能正常创建: %v", err)
	}
}

// 全员抄模板/全员失败时不要空转满轮次。
func TestRoundMadeProgress(t *testing.T) {
	mt := Meeting{Rounds: []Round{{N: 1, Speeches: []Speech{
		{Stance: "unknown"}, {Error: "发言超时"},
	}}}}
	if roundMadeProgress(mt) {
		t.Fatal("没有有效立场时应判为未推进")
	}
	mt.Rounds[0].Speeches = append(mt.Rounds[0].Speeches, Speech{Stance: "agree"})
	if !roundMadeProgress(mt) {
		t.Fatal("出现有效立场应判为已推进")
	}
}

// 终态回收席位：不清的话每场会议永久留下 1 个隐藏工作区 + 数个看不见的会话。
func TestRecycleSeatsClearsAndDeletes(t *testing.T) {
	m, fr := newTestManager(t, nil)
	created, err := m.Create(testMeeting())
	if err != nil {
		t.Fatalf("创建失败: %v", err)
	}
	m.update(created.ID, func(x *Meeting) {
		x.WorkspaceID = "ws-meeting"
		x.Participants[0].ThreadID = "t1"
		x.Participants[1].ThreadID = "t2"
		x.Judge.ThreadID = "tj"
	})
	m.recycleSeats(created.ID)

	got, _ := m.Get(created.ID)
	if got.WorkspaceID != "" || got.Participants[0].ThreadID != "" || got.Judge.ThreadID != "" {
		t.Fatalf("席位没清干净: ws=%q p0=%q judge=%q", got.WorkspaceID, got.Participants[0].ThreadID, got.Judge.ThreadID)
	}
	if len(fr.deleted) != 3 {
		t.Fatalf("应回收 3 个会话，实际 %v", fr.deleted)
	}
	if len(fr.deletedWs) != 1 || fr.deletedWs[0] != "ws-meeting" {
		t.Fatalf("应回收隐藏工作区，实际 %v", fr.deletedWs)
	}
}

// 同一席位上一轮还没退出时，不再叠发下一轮（否则 goroutine 越堆越多、迟到答案
// 还会写进已经翻篇的会议）。
func TestInflightGuardSkipsBusySeat(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	m, _ := newTestManager(t, func(string) string {
		started <- struct{}{}
		<-release
		return "【立场】同意"
	})
	m.mu.Lock()
	m.runs["m1"] = &runState{}
	m.mu.Unlock()

	go func() {
		_, _ = m.sendWithTimeout(context.Background(), "m1", Participant{ID: "p1", ThreadID: "t1"}, "hi", 2*time.Second)
	}()
	<-started

	_, err := m.sendWithTimeout(context.Background(), "m1", Participant{ID: "p1", ThreadID: "t1"}, "hi", 100*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "上一轮仍未退出") {
		t.Fatalf("应跳过仍在飞的席位，得到 %v", err)
	}
	close(release)
}

// 默认超时要按会议规模推导：一轮至少装得下"全员各发一次言"，否则 5 人 × 300 秒的
// 上限下最后两位每轮都会被预算切掉；总时限同理要装得下 MaxRounds 个满轮。
func TestNormalizeDerivesTimeoutDefaults(t *testing.T) {
	mt := Meeting{
		Title: "t", MaxRounds: 4,
		Participants: []Participant{{Name: "a"}, {Name: "b"}, {Name: "c"}, {Name: "d"}, {Name: "e"}},
		Judge:        Participant{Name: "j"},
	}
	if err := mt.Normalize(); err != nil {
		t.Fatalf("归一化失败: %v", err)
	}
	if mt.SpeechTimeoutSec != DefaultSpeechTimeoutSec {
		t.Fatalf("发言预算 = %d", mt.SpeechTimeoutSec)
	}
	if want := 5 * DefaultSpeechTimeoutSec; mt.RoundTimeoutSec != want {
		t.Fatalf("轮预算 = %d，want %d", mt.RoundTimeoutSec, want)
	}
	if want := 4 * mt.RoundTimeoutSec; mt.MeetingTimeoutSec != want {
		t.Fatalf("会议总时限 = %d，want %d", mt.MeetingTimeoutSec, want)
	}
}

// 摘要必须是浅快照：既不能把运行期字段带出去，也不能改到原对象（列表接口与
// 详情接口共用同一份内存里的会议）。
func TestSummariesDoNotTouchOriginal(t *testing.T) {
	m, _ := newTestManager(t, nil)
	created, err := m.Create(testMeeting())
	if err != nil {
		t.Fatalf("创建失败: %v", err)
	}
	m.update(created.ID, func(x *Meeting) {
		x.Participants[0].ThreadID = "t1"
		x.Rounds = []Round{{N: 1, Speeches: []Speech{{Text: "发言"}}}}
		x.Draft = "草稿"
	})
	sum := m.ListSummaries()[0]
	if sum.Participants[0].ThreadID != "" || len(sum.Rounds) != 0 || sum.Draft != "" {
		t.Fatalf("摘要没剥干净: %+v", sum)
	}
	orig, _ := m.Get(created.ID)
	if orig.Participants[0].ThreadID != "t1" || len(orig.Rounds) != 1 || orig.Draft != "草稿" {
		t.Fatal("摘要改到了原对象")
	}
}

// 上下文文件先看大小：超过上限的若干倍就不读，别把几百 MB 的文件整份塞进内存
// （这段每轮、每位参会者拼提示词时都会跑）。
func TestReadTextFileRejectsOversize(t *testing.T) {
	dir := t.TempDir()
	big := filepath.Join(dir, "big.log")
	if err := os.WriteFile(big, []byte(strings.Repeat("x", 200<<10)), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := readTextFile(big, 1<<10); ok {
		t.Fatal("200KB 的文件在 8KB 上限下不该内联")
	}
	small := filepath.Join(dir, "small.md")
	if err := os.WriteFile(small, []byte("# 标题\n正文"), 0o644); err != nil {
		t.Fatal(err)
	}
	if body, ok := readTextFile(small, 1<<10); !ok || !strings.Contains(body, "正文") {
		t.Fatalf("小文件应正常内联: %q %v", body, ok)
	}
}
