package meeting

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/capyflow/friday/internal/acp"
)

func TestNormalizeRejectsTooFewParticipants(t *testing.T) {
	mt := Meeting{Title: "x", Participants: []Participant{{Name: "a"}}, Judge: Participant{Name: "j"}}
	if err := mt.Normalize(); err == nil {
		t.Fatal("一个参会者也应被拒绝")
	}
}

func TestParseSpeech(t *testing.T) {
	cases := []struct {
		name     string
		text     string
		stance   string
		mustFix  int
		blocking bool
	}{
		{
			name:   "standard object",
			text:   "方案有问题。\n【立场】反对\n【必须修改】\n- 补上回滚方案\n- 明确接口超时\n【阻塞】是",
			stance: "object", mustFix: 2, blocking: true,
		},
		{
			name:   "agree with none",
			text:   "【立场】同意\n【必须修改】无\n【阻塞】否",
			stance: "agree", mustFix: 0,
		},
		{
			name:   "template copied is unknown",
			text:   "【立场】同意|反对|弃权\n【必须修改】- 一条一行\n【阻塞】是|否",
			stance: "unknown",
		},
		{
			name:   "fallback objection",
			text:   "这个方案不可交付，必须修改。",
			stance: "object",
		},
		{
			name:   "numbered fix keeps number text",
			text:   "【立场】反对\n【必须修改】\n1. 2 个接口要补鉴权\n【阻塞】否",
			stance: "object", mustFix: 1,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			stance, fixes, blocking := parseSpeech(c.text)
			if stance != c.stance {
				t.Fatalf("stance=%s want %s", stance, c.stance)
			}
			if len(fixes) != c.mustFix {
				t.Fatalf("mustFix=%v want %d 条", fixes, c.mustFix)
			}
			if blocking != c.blocking {
				t.Fatalf("blocking=%v want %v", blocking, c.blocking)
			}
		})
	}
}

func TestParseVerdict(t *testing.T) {
	v := parseVerdict("```json\n{\"deliver\":false,\"score\":40,\"mustFix\":[\"补测试\"],\"rationale\":\"缺验收\"}\n```")
	if v.Deliver || v.Score != 40 || len(v.MustFix) != 1 || v.Rationale != "缺验收" {
		t.Fatalf("unexpected verdict: %+v", v)
	}
	v = parseVerdict("方案不可交付，缺回滚。")
	if v.Deliver {
		t.Fatalf("fallback 应判不可交付: %+v", v)
	}
}

func TestQuorum(t *testing.T) {
	mt := Meeting{
		Participants: []Participant{
			{ID: "p1", State: "active", Stance: "agree"},
			{ID: "p2", State: "active", Stance: "object"},
			{ID: "p3", State: "active", Stance: "agree"},
		},
		Rounds: []Round{{N: 1, Speeches: []Speech{
			{ParticipantID: "p1", Stance: "agree"},
			{ParticipantID: "p2", Stance: "object"},
			{ParticipantID: "p3", Stance: "agree"},
		}}},
	}
	q := quorum(mt)
	if !q.Reached || q.Agree != 2 || q.Need != 2 {
		t.Fatalf("2/3 同意应达到门槛: %+v", q)
	}
	mt.Rounds[0].Speeches[1].Blocking = true
	if q := quorum(mt); q.Reached {
		t.Fatalf("阻塞反对不应达到门槛: %+v", q)
	}
}

func TestQuorumDoesNotCountConditionalAgreement(t *testing.T) {
	mt := Meeting{
		Participants: []Participant{
			{ID: "p1", State: "active"},
			{ID: "p2", State: "active"},
			{ID: "p3", State: "active"},
		},
		Rounds: []Round{{N: 1, Speeches: []Speech{
			{ParticipantID: "p1", Stance: "agree"},
			{ParticipantID: "p2", Stance: "agree", MustFix: []string{"补回滚"}},
			{ParticipantID: "p3", Stance: "object"},
		}}},
	}
	q := quorum(mt)
	if q.Agree != 1 || q.Need != 2 || q.Reached {
		t.Fatalf("同意但带必改项不应算无异议: %+v", q)
	}
}

// fakeRunner 是会议运行器的测试替身：不起 agent 进程，按提示词回固定文本。
type fakeRunner struct {
	mu       sync.Mutex
	seq      int
	prompts  []string
	respond  func(prompt string) string
	threads  map[string]string // threadID → agent
	stopped  []string
	created  int
	wsPolicy string
	// deleted/deletedWs 记下回收过的席位与工作区：终态回收与删除会议的测试要看它。
	deleted   []string
	deletedWs []string
}

func (f *fakeRunner) CreateWorkspace(name string, dirs []string) (acp.Workspace, error) {
	if len(dirs) == 0 {
		dirs = []string{"/tmp/fake-meeting"}
	}
	return acp.Workspace{ID: "ws1", Name: name, Dirs: dirs}, nil
}
func (f *fakeRunner) SetHidden(string, bool) error { return nil }
func (f *fakeRunner) SetPolicy(_, policy string) error {
	f.wsPolicy = policy
	return nil
}
func (f *fakeRunner) DeleteWorkspace(id string) bool {
	f.mu.Lock()
	f.deletedWs = append(f.deletedWs, id)
	f.mu.Unlock()
	return true
}
func (f *fakeRunner) CreateSession(agent, workspaceID, cwd, title string) (acp.Thread, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	f.created++
	id := fmt.Sprintf("th%d", f.seq)
	if f.threads == nil {
		f.threads = map[string]string{}
	}
	f.threads[id] = agent
	return acp.Thread{ID: id, Agent: agent, WorkspaceID: workspaceID, Cwd: cwd, Title: title}, nil
}
func (f *fakeRunner) SetThreadMeeting(string, string) error { return nil }
func (f *fakeRunner) Send(_ context.Context, id, text string, _ []acp.Image, hooks acp.TurnHooks) (acp.TurnResult, error) {
	f.mu.Lock()
	f.prompts = append(f.prompts, text)
	f.mu.Unlock()
	out := ""
	if f.respond != nil {
		out = f.respond(text)
	}
	if hooks.OnText != nil && out != "" {
		hooks.OnText(out)
	}
	return acp.TurnResult{Answer: out, In: 10, Out: 20}, nil
}
func (f *fakeRunner) Stop(id string) bool {
	f.mu.Lock()
	f.stopped = append(f.stopped, id)
	f.mu.Unlock()
	return true
}
func (f *fakeRunner) Delete(id string) bool {
	f.mu.Lock()
	f.deleted = append(f.deleted, id)
	f.mu.Unlock()
	return true
}

func newTestManager(t *testing.T, respond func(string) string) (*Manager, *fakeRunner) {
	t.Helper()
	fr := &fakeRunner{respond: respond}
	m := New(Options{Runner: fr, Path: t.TempDir() + "/meetings.json"})
	return m, fr
}

func testMeeting() Meeting {
	return Meeting{
		Title: "评审登录改造",
		Brief: "把登录换成 OIDC",
		Participants: []Participant{
			{Name: "甲", Kind: "friday"},
			{Name: "乙", Kind: "friday"},
		},
		Judge:     Participant{Name: "裁判", Kind: "friday"},
		MaxRounds: 3,
	}
}

func waitStatus(t *testing.T, m *Manager, id string, want Status) Meeting {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mt, ok := m.Get(id)
		if ok && mt.Status == want {
			return mt
		}
		time.Sleep(20 * time.Millisecond)
	}
	mt, _ := m.Get(id)
	t.Fatalf("等待状态 %s 超时，当前 %s（%s）", want, mt.Status, mt.Error)
	return Meeting{}
}

// waitNoRuns 等运行 goroutine 退出，避免测试临时目录清理时还在写投影。
func waitNoRuns(t *testing.T, m *Manager) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		m.mu.Lock()
		n := len(m.runs)
		m.mu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestRunnerDelivers(t *testing.T) {
	m, fr := newTestManager(t, func(prompt string) string {
		if strings.Contains(prompt, "独立裁判") {
			return `{"deliver":true,"score":88,"mustFix":[],"rationale":"方案完整"}`
		}
		return "【方案】先做 OIDC 接入，再迁移会话。\n【立场】同意\n【必须修改】无\n【阻塞】否"
	})
	mt, err := m.Create(testMeeting())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Start(mt.ID); err != nil {
		t.Fatal(err)
	}
	got := waitStatus(t, m, mt.ID, StatusDelivered)
	waitNoRuns(t, m)
	if got.Verdict == nil || !got.Verdict.Deliver {
		t.Fatalf("缺少可交付裁决: %+v", got.Verdict)
	}
	if got.Round != 1 || len(got.AllSpeeches()) != 2 {
		t.Fatalf("应在一轮内两人发言: round=%d speeches=%d", got.Round, len(got.AllSpeeches()))
	}
	if fr.wsPolicy != acp.WorkspacePolicyReadOnly {
		t.Fatalf("会议工作区应设为只读: %q", fr.wsPolicy)
	}
	if fr.created != 3 {
		t.Fatalf("应建 2 个参会者 + 1 个裁判会话，实际 %d", fr.created)
	}
}

func TestRunnerJudgeRejectsThenDelivers(t *testing.T) {
	var judgeCalls int
	var mu sync.Mutex
	m, _ := newTestManager(t, func(prompt string) string {
		if strings.Contains(prompt, "独立裁判") {
			mu.Lock()
			judgeCalls++
			n := judgeCalls
			mu.Unlock()
			if n == 1 {
				return `{"deliver":false,"score":50,"mustFix":["补回滚方案"],"rationale":"缺回滚"}`
			}
			return `{"deliver":true,"score":90,"mustFix":[],"rationale":"已补齐"}`
		}
		return "【方案】OIDC 接入。\n【立场】同意\n【必须修改】无\n【阻塞】否"
	})
	mt, err := m.Create(testMeeting())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Start(mt.ID); err != nil {
		t.Fatal(err)
	}
	got := waitStatus(t, m, mt.ID, StatusDelivered)
	waitNoRuns(t, m)
	if got.Round < 2 {
		t.Fatalf("裁判打回后应进入第二轮，实际 round=%d", got.Round)
	}
	found := false
	for _, issue := range got.OpenIssues {
		if issue == "补回滚方案" {
			found = true
		}
	}
	if !found {
		t.Fatalf("裁判的必改项应并入未解决意见: %v", got.OpenIssues)
	}
}

func TestStopClosesMeeting(t *testing.T) {
	block := make(chan struct{})
	m, _ := newTestManager(t, func(prompt string) string {
		<-block
		return "【立场】同意"
	})
	mt, err := m.Create(testMeeting())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Start(mt.ID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if err := m.Stop(mt.ID); err != nil {
		t.Fatal(err)
	}
	got := waitStatus(t, m, mt.ID, StatusClosed)
	close(block)
	waitNoRuns(t, m)
	if got.EndedAt == nil {
		t.Fatal("停止后应有结束时间")
	}
}
