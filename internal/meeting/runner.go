package meeting

import (
	"context"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/capyflow/friday/internal/acp"
)

// Start 启动一场草稿会议：立刻返回，运行在后台 goroutine 里推进。
func (m *Manager) Start(id string) (Meeting, error) {
	if m.runner == nil {
		return Meeting{}, fmt.Errorf("会议室未接入智能体管理器")
	}
	m.mu.Lock()
	mt := m.meetings[id]
	if mt == nil {
		m.mu.Unlock()
		return Meeting{}, fmt.Errorf("未找到会议 %s", id)
	}
	if mt.Status != StatusDraft {
		m.mu.Unlock()
		return Meeting{}, fmt.Errorf("只有草稿状态的会议可以开始（当前：%s）", mt.Status)
	}
	if len(mt.Participants) < MinParticipants {
		m.mu.Unlock()
		return Meeting{}, fmt.Errorf("至少需要 %d 个参会者", MinParticipants)
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.runs[id] = &runState{cancel: cancel}
	now := time.Now()
	mt.Status = StatusRunning
	mt.StartedAt = &now
	mt.UpdatedAt = now
	mt.Error = ""
	snap := mt.Clone()
	err := m.saveLocked()
	m.mu.Unlock()
	if err != nil {
		// 落盘失败要把内存状态一起退回去：否则会议停在 running 却没有 goroutine，
		// 而 Start 只接受 draft——用户既开不了也退不回，只剩停止/删除两条路。
		cancel()
		m.mu.Lock()
		if cur := m.meetings[id]; cur != nil && cur.Status == StatusRunning {
			cur.Status = StatusDraft
			cur.StartedAt = nil
			cur.UpdatedAt = time.Now()
		}
		delete(m.runs, id)
		m.mu.Unlock()
		return Meeting{}, err
	}
	m.publish(snap, TypeMeetingUpdated, nil)
	go m.run(ctx, id)
	return snap, nil
}

// run 是会议主循环：建工作区与席位 → 逐轮点名发言 → 算 quorum → 裁判。
func (m *Manager) run(ctx context.Context, id string) {
	// created 记下这次 run 真正建出来的东西。会议在启动段被删除时（ctx 取消、会议
	// 对象也已不在），下面的 ctx 检查会提前 return——这里负责把已经建出来的工作区
	// 与席位回收掉，否则它们会成为工作区列表里看不见、也删不掉的残留。
	var createdWs string
	var createdThreads []string
	defer func() {
		switch mt, alive := m.Get(id); {
		case !alive:
			// 会议在运行中被删除：本次 run 已经建出来的东西没人认领，只能自己回收。
			if ctx.Err() != nil {
				for _, tid := range createdThreads {
					m.runner.Delete(tid)
				}
				if createdWs != "" {
					m.runner.DeleteWorkspace(createdWs)
				}
			}
		case mt.Status.Terminal():
			// 走到终态（交付/驳回/失败/停止）：席位与隐藏工作区不该继续留着，
			// 发言与裁决都在投影里。停止路径同样要清，否则"停止"只是换个状态。
			m.recycleSeats(id)
		}
		m.mu.Lock()
		if rs := m.runs[id]; rs != nil {
			rs.cancel()
		}
		delete(m.runs, id)
		m.mu.Unlock()
	}()

	mt, ok := m.Get(id)
	if !ok {
		return
	}
	if mt.StartedAt == nil {
		now := time.Now()
		m.update(id, func(x *Meeting) { x.StartedAt = &now })
		mt, _ = m.Get(id)
	}
	deadline := mt.StartedAt.Add(time.Duration(mt.MeetingTimeoutSec) * time.Second)

	// 1) 会议专属隐藏工作区：目录上下文是可见根，文件上下文进提示词。
	// 先校验目录真的存在：CreateWorkspace 会为不存在的路径建空目录，会议里
	// 把用户写错的路径悄悄建成空目录比直接报错更糟。
	for _, c := range mt.Context {
		if c.Kind != ContextDir {
			continue
		}
		info, err := os.Stat(c.Path)
		if err != nil || !info.IsDir() {
			m.fail(id, "上下文目录不存在或不是目录: "+c.Path)
			return
		}
	}
	if ctx.Err() != nil {
		m.interrupt(id, "会议已停止")
		return
	}
	ws, err := m.runner.CreateWorkspace("会议室 · "+mt.Title, contextDirs(mt.Context))
	if err != nil {
		m.fail(id, "创建工作区失败: "+err.Error())
		return
	}
	createdWs = ws.ID
	if err := m.runner.SetHidden(ws.ID, true); err != nil {
		log.Printf("[会议室] 隐藏工作区失败（不影响会议）: %v", err)
	}
	if err := m.runner.SetPolicy(ws.ID, acp.WorkspacePolicyReadOnly); err != nil {
		log.Printf("[会议室] 设置只读策略失败（不影响会议）: %v", err)
	}
	cwd := ""
	if len(ws.Dirs) > 0 {
		cwd = ws.Dirs[0]
	}
	m.update(id, func(x *Meeting) { x.WorkspaceID = ws.ID })

	// 2) 参会者席位。单个席位建不起来就标记缺席，不拖垮整场；有效人数不足才失败。
	active := 0
	for i := range mt.Participants {
		if ctx.Err() != nil {
			m.interrupt(id, "会议已停止")
			return
		}
		p := mt.Participants[i]
		th, err := m.runner.CreateSession(p.Agent, ws.ID, cwd, "会议室 · "+p.Name)
		if err != nil {
			m.updateParticipant(id, i, func(x *Participant) {
				x.State = "absent"
				x.Error = "建会话失败: " + err.Error()
			})
			continue
		}
		createdThreads = append(createdThreads, th.ID)
		_ = m.runner.SetThreadMeeting(th.ID, id)
		m.updateParticipant(id, i, func(x *Participant) {
			x.ThreadID = th.ID
			x.State = "active"
			x.Error = ""
		})
		active++
	}
	// 3) 裁判席位（独立会话，不参与讨论）。
	if ctx.Err() != nil {
		m.interrupt(id, "会议已停止")
		return
	}
	mt, _ = m.Get(id)
	judgeTh, err := m.runner.CreateSession(mt.Judge.Agent, ws.ID, cwd, "会议室 · 裁判")
	if err != nil {
		m.fail(id, "创建裁判会话失败: "+err.Error())
		return
	}
	createdThreads = append(createdThreads, judgeTh.ID)
	_ = m.runner.SetThreadMeeting(judgeTh.ID, id)
	m.update(id, func(x *Meeting) {
		x.Judge.ThreadID = judgeTh.ID
		x.Judge.State = "active"
	})
	if active < MinParticipants {
		m.fail(id, fmt.Sprintf("有效参会者只有 %d 个（至少 %d 个）", active, MinParticipants))
		return
	}

	// 4) 逐轮推进。每轮有自己的硬上限（RoundTimeoutSec）：多席位一轮是"人数 ×
	// 单次发言预算"，只靠会议总时限兜底时，一轮就能把时间吃光。
	roundBudget := time.Duration(mt.RoundTimeoutSec) * time.Second
	if roundBudget <= 0 {
		roundBudget = time.Duration(DefaultRoundTimeoutSec) * time.Second
	}
	// 连续几轮没有任何可用立场（agent 把模板原样抄回、或全员失败）时就收口：
	// 再轮下去只是按"人数 × 轮次"烧调用，最终还是要靠裁判给结论。
	stagnant := 0
	for {
		if ctx.Err() != nil {
			m.interrupt(id, "会议已停止")
			return
		}
		mt, _ = m.Get(id)
		if mt.Round >= mt.MaxRounds || time.Now().After(deadline) {
			break
		}
		if mt.BudgetTokens > 0 && mt.UsedTokens >= mt.BudgetTokens {
			break
		}
		roundEnd := time.Now().Add(roundBudget)
		if deadline.Before(roundEnd) {
			roundEnd = deadline
		}
		round := mt.Round + 1
		order := scheduleOrder(mt)
		m.update(id, func(x *Meeting) {
			x.Round = round
			x.Rounds = append(x.Rounds, Round{N: round})
		})
		first := true
		for _, pid := range order {
			if ctx.Err() != nil {
				m.interrupt(id, "会议已停止")
				return
			}
			mt, _ = m.Get(id)
			p := participantByID(mt, pid)
			if p == nil || p.State != "active" || p.ThreadID == "" {
				continue
			}
			if time.Now().After(roundEnd) {
				break
			}
			if mt.BudgetTokens > 0 && mt.UsedTokens >= mt.BudgetTokens {
				break
			}
			phase := "critique"
			if first {
				if round == 1 {
					phase = "proposal"
				} else {
					phase = "consolidate"
				}
				first = false
			}
			sp := m.speak(ctx, mt, *p, round, phase)
			m.appendSpeech(id, sp)
		}

		// 5) 本轮结束：算 quorum；达到就交裁判，没达到进入下一轮。
		mt, _ = m.Get(id)
		q := quorum(mt)
		m.publishQuorum(id, q)
		if q.Reached {
			if !hasValidSpeech(mt) {
				m.fail(id, "所有参会者都没有产出有效发言，会议终止")
				return
			}
			v, err := m.judge(ctx, mt, judgeBudget(mt, deadline))
			if err != nil {
				m.fail(id, "裁判失败: "+err.Error())
				return
			}
			m.setVerdict(id, v)
			if v.Deliver {
				m.finish(id, StatusDelivered, "")
				return
			}
			if mt.Round >= mt.MaxRounds || time.Now().After(deadline) {
				m.finish(id, StatusRejected, "")
				return
			}
			// 打回：把裁判的必改项带进下一轮，继续讨论。
			m.update(id, func(x *Meeting) {
				x.Status = StatusRunning
				for _, fix := range v.MustFix {
					addUnique(&x.OpenIssues, fix)
				}
			})
			continue
		}
		if roundMadeProgress(mt) {
			stagnant = 0
		} else {
			stagnant++
			if stagnant >= 2 {
				break
			}
		}
		if mt.Round >= mt.MaxRounds || time.Now().After(deadline) {
			break
		}
	}

	// 6) 轮次/时长用尽仍没收敛：强制裁判给出最终裁决。
	mt, _ = m.Get(id)
	if !hasValidSpeech(mt) {
		m.fail(id, "所有参会者都没有产出有效发言，会议终止")
		return
	}
	v, err := m.judge(ctx, mt, judgeBudget(mt, deadline))
	if err != nil {
		m.fail(id, "裁判失败: "+err.Error())
		return
	}
	m.setVerdict(id, v)
	if v.Deliver {
		m.finish(id, StatusDelivered, "")
	} else {
		m.finish(id, StatusRejected, "")
	}
}

// roundMadeProgress 报告最近一轮有没有出现可用立场（非空且不是 unknown）。
// 全员抄模板/全员失败时它就是 false，调用方据此避免空转。
func roundMadeProgress(mt Meeting) bool {
	if len(mt.Rounds) == 0 {
		return false
	}
	last := mt.Rounds[len(mt.Rounds)-1]
	for _, s := range last.Speeches {
		if s.Error == "" && s.Stance != "" && s.Stance != "unknown" {
			return true
		}
	}
	return false
}

// speak 让一位参会者发言：拼提示词 → 发送 → 抽立场。
func (m *Manager) speak(ctx context.Context, mt Meeting, p Participant, round int, phase string) Speech {
	sp := Speech{
		ID: newID("s"), Round: round, ParticipantID: p.ID, Name: p.Name,
		Agent: p.Agent, Phase: phase, At: time.Now(),
	}
	var prompt string
	last := lastSpeech(mt)
	switch phase {
	case "proposal":
		prompt = proposalPrompt(&mt, p)
	case "consolidate":
		prompt = consolidatePrompt(&mt, p, last)
	default:
		prompt = critiquePrompt(&mt, p, last)
	}
	m.update(mt.ID, func(x *Meeting) {
		x.CurrentSpeakerID = p.ID
		x.CurrentSpeakerName = p.Name
		x.CurrentPhase = phase
	})
	m.setRunningThread(mt.ID, p.ThreadID)

	res, err := m.sendWithTimeout(ctx, mt.ID, p, prompt, time.Duration(mt.SpeechTimeoutSec)*time.Second)
	if err != nil {
		sp.Error = err.Error()
		sp.Stance = "unknown"
	} else {
		sp.Text = res.Answer
		sp.In, sp.Out = res.In, res.Out
		sp.Stance, sp.MustFix, sp.Blocking = parseSpeech(res.Answer)
		sp.Proposal = phase == "proposal" || phase == "consolidate"
	}
	m.setRunningThread(mt.ID, "")
	return sp
}

// sendWithTimeout 发送一轮并强制超时。acp.Manager.Send 内部摘掉了 ctx 的取消
// 信号（关页面不中止这一轮），所以这里不能用 ctx 超时，必须自己计时并在到点
// 时调用 Stop。
func (m *Manager) sendWithTimeout(ctx context.Context, meetingID string, p Participant, text string, timeout time.Duration) (acp.TurnResult, error) {
	type result struct {
		res acp.TurnResult
		err error
	}
	// 同一席位同时只允许一轮在飞。超时/停止只是"不等到"，底层 Send 可能还堵在
	// acp 的会话锁上（它按会话串行、没有获取预算），再发下一轮只会让 goroutine
	// 越堆越多，还会把迟到的答案写进已经翻篇的会议。
	release, busy := m.markInflight(meetingID, p.ThreadID)
	if busy {
		return acp.TurnResult{}, fmt.Errorf("上一轮仍未退出，跳过本次发言")
	}
	ch := make(chan result, 1)
	hooks := acp.TurnHooks{
		OnText: func(s string) { m.publishDelta(meetingID, p.ID, s) },
	}
	go func() {
		defer release()
		res, err := m.runner.Send(context.Background(), p.ThreadID, text, nil, hooks)
		ch <- result{res: res, err: err}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case r := <-ch:
		return r.res, r.err
	case <-ctx.Done():
		m.runner.Stop(p.ThreadID)
		return acp.TurnResult{}, fmt.Errorf("会议已停止")
	case <-timer.C:
		m.runner.Stop(p.ThreadID)
		select {
		case r := <-ch:
			if r.err == nil {
				r.err = fmt.Errorf("发言超时（%s）", timeout)
			}
			return r.res, r.err
		case <-time.After(10 * time.Second):
			return acp.TurnResult{}, fmt.Errorf("发言超时（%s），且未能确认 agent 停止", timeout)
		}
	}
}

// judgeBudget 给裁判一轮的时间：默认两倍发言预算，但不越过会议剩余时间。
// 会议到点也得把裁决跑出来（否则整场没有结论），所以留一个下限。
func judgeBudget(mt Meeting, deadline time.Time) time.Duration {
	budget := time.Duration(mt.SpeechTimeoutSec) * 2 * time.Second
	if budget <= 0 {
		budget = time.Duration(DefaultSpeechTimeoutSec) * 2 * time.Second
	}
	if left := time.Until(deadline); left > 0 && left < budget {
		budget = left
	}
	if budget < 10*time.Second {
		budget = 10 * time.Second
	}
	return budget
}

// markInflight 为某个席位登记"一轮在飞"。返回释放函数；busy=true 表示这一席
// 上一轮还没退出，调用方应当跳过本次发言而不是再发一轮。
func (m *Manager) markInflight(meetingID, threadID string) (release func(), busy bool) {
	release = func() {}
	if threadID == "" {
		return release, false
	}
	m.mu.Lock()
	rs := m.runs[meetingID]
	m.mu.Unlock()
	if rs == nil {
		return release, false
	}
	if _, loaded := rs.inflight.LoadOrStore(threadID, true); loaded {
		return release, true
	}
	return func() { rs.inflight.Delete(threadID) }, false
}

// recycleSeats 回收会议的席位会话与隐藏工作区。发言、裁决、待办都在投影里，
// 会话本身不再有用；不回收的话每场会议都会永久留下 1 个隐藏工作区 + 数个
// 既不在工作区列表、也不在运行看板里的会话，用户看不见也删不掉。
func (m *Manager) recycleSeats(id string) {
	m.mu.Lock()
	mt := m.meetings[id]
	if mt == nil {
		m.mu.Unlock()
		return
	}
	threads := make([]string, 0, len(mt.Participants)+1)
	for i := range mt.Participants {
		if tid := mt.Participants[i].ThreadID; tid != "" {
			threads = append(threads, tid)
			mt.Participants[i].ThreadID = ""
		}
	}
	if tid := mt.Judge.ThreadID; tid != "" {
		threads = append(threads, tid)
		mt.Judge.ThreadID = ""
	}
	wsID := mt.WorkspaceID
	mt.WorkspaceID = ""
	mt.UpdatedAt = time.Now()
	snap := mt.Clone()
	err := m.saveLocked()
	m.mu.Unlock()
	if err != nil {
		log.Printf("[会议室] 回收席位后落盘失败: %v", err)
	}
	if m.runner != nil {
		for _, tid := range threads {
			m.runner.Delete(tid)
		}
		if wsID != "" {
			m.runner.DeleteWorkspace(wsID)
		}
	}
	m.publish(snap, TypeMeetingUpdated, nil)
}

// judge 调独立裁判。裁判只拿材料与发言摘要，不给它参会者的私有上下文。
func (m *Manager) judge(ctx context.Context, mt Meeting, budget time.Duration) (Verdict, error) {
	if mt.Judge.ThreadID == "" {
		return Verdict{}, fmt.Errorf("裁判席位未建立")
	}
	m.update(mt.ID, func(x *Meeting) {
		x.Status = StatusJudging
		x.CurrentSpeakerID = x.Judge.ID
		x.CurrentSpeakerName = x.Judge.Name
		x.CurrentPhase = "judge"
	})
	m.setRunningThread(mt.ID, mt.Judge.ThreadID)

	if budget <= 0 {
		budget = time.Duration(mt.SpeechTimeoutSec) * 2 * time.Second
	}
	res, err := m.sendWithTimeout(ctx, mt.ID, Participant{ID: "judge", ThreadID: mt.Judge.ThreadID}, judgePrompt(&mt), budget)
	m.setRunningThread(mt.ID, "")
	if err != nil {
		return Verdict{}, err
	}
	v := parseVerdict(res.Answer)
	if v.Rationale == "" {
		v.Rationale = strings.TrimSpace(res.Answer)
	}
	return v, nil
}

// appendSpeech 把一次发言写进会议：轮次、参会者立场/次数、草稿、未解决意见、用量。
func (m *Manager) appendSpeech(id string, sp Speech) {
	m.update(id, func(x *Meeting) {
		if len(x.Rounds) == 0 || x.Rounds[len(x.Rounds)-1].N != sp.Round {
			x.Rounds = append(x.Rounds, Round{N: sp.Round})
		}
		x.Rounds[len(x.Rounds)-1].Speeches = append(x.Rounds[len(x.Rounds)-1].Speeches, sp)
		for i := range x.Participants {
			p := &x.Participants[i]
			if p.ID != sp.ParticipantID {
				continue
			}
			p.Speeches++
			if sp.Error != "" {
				p.Failures++
				p.Error = sp.Error
				if p.Failures >= 2 {
					p.State = "absent"
					p.Error = "连续失败，已标记缺席: " + sp.Error
				}
			} else {
				p.Failures = 0
				p.Error = ""
				if sp.Stance != "" && sp.Stance != "unknown" {
					p.Stance = sp.Stance
					// 「同意但还有必改项」不是无异议：标成有条件同意，quorum 不把它
					// 算成同意票，下一轮仍会优先给它话筒。
					if sp.Stance == "agree" && len(sp.MustFix) > 0 {
						p.Stance = "conditional"
					}
				}
			}
		}
		if sp.Proposal && strings.TrimSpace(sp.Text) != "" {
			x.Draft = extractPlan(sp.Text)
		}
		for _, fix := range sp.MustFix {
			addUnique(&x.OpenIssues, fix)
		}
		x.UsedTokens += sp.In + sp.Out
		x.CurrentSpeakerID = ""
		x.CurrentSpeakerName = ""
		x.CurrentPhase = ""
	})
}

// setVerdict 记录裁判结果；打回时把必改项并入未解决意见。
func (m *Manager) setVerdict(id string, v Verdict) {
	m.update(id, func(x *Meeting) {
		x.Verdict = &v
		x.CurrentSpeakerID = ""
		x.CurrentSpeakerName = ""
		x.CurrentPhase = ""
		if !v.Deliver {
			for _, fix := range v.MustFix {
				addUnique(&x.OpenIssues, fix)
			}
		}
	})
}

// finish 收尾：状态、结束时间、清空发言人现场。
func (m *Manager) finish(id string, status Status, msg string) {
	now := time.Now()
	m.update(id, func(x *Meeting) {
		if x.Status.Terminal() {
			return // 已经落过终态（用户先点了停止），别覆盖
		}
		x.Status = status
		x.EndedAt = &now
		if msg != "" {
			x.Error = msg
		}
		x.CurrentSpeakerID = ""
		x.CurrentSpeakerName = ""
		x.CurrentPhase = ""
	})
}

// fail 运行失败：保留已产出的内容，状态置 failed 并写明原因。
func (m *Manager) fail(id, msg string) {
	log.Printf("[会议室] %s 失败: %s", id, msg)
	m.publishError(id, msg)
	now := time.Now()
	m.update(id, func(x *Meeting) {
		if x.Status.Terminal() {
			// 用户先点了停止时，那一轮的失败只是"被取消"，不该把已结束的会议
			// 改写成失败（interrupt 早就有这道守卫，fail 之前漏了）。
			return
		}
		x.Status = StatusFailed
		x.Error = msg
		x.EndedAt = &now
		x.CurrentSpeakerID = ""
		x.CurrentSpeakerName = ""
		x.CurrentPhase = ""
	})
}

// interrupt 用户停止或运行中断：已产出的内容保留。
func (m *Manager) interrupt(id, msg string) {
	m.mu.Lock()
	mt := m.meetings[id]
	if mt == nil {
		m.mu.Unlock()
		return
	}
	if mt.Status.Terminal() {
		m.mu.Unlock()
		return
	}
	now := time.Now()
	mt.Status = StatusClosed
	mt.EndedAt = &now
	mt.Error = msg
	mt.CurrentSpeakerID = ""
	mt.CurrentSpeakerName = ""
	mt.CurrentPhase = ""
	mt.UpdatedAt = now
	snap := mt.Clone()
	err := m.saveLocked()
	m.mu.Unlock()
	if err != nil {
		log.Printf("[会议室] 中断落盘失败: %v", err)
	}
	m.publish(snap, TypeMeetingUpdated, nil)
}

// updateParticipant 按下标改一个参会席位。
func (m *Manager) updateParticipant(id string, idx int, fn func(*Participant)) {
	m.update(id, func(x *Meeting) {
		if idx >= 0 && idx < len(x.Participants) {
			fn(&x.Participants[idx])
		}
	})
}

// setRunningThread 记下当前正在跑的会话（停止时按它发 cancel）。
func (m *Manager) setRunningThread(id, threadID string) {
	m.mu.Lock()
	if rs := m.runs[id]; rs != nil {
		rs.threadID = threadID
	}
	m.mu.Unlock()
}

// quorumView 是一次 quorum 计算的中间结果。
type quorumView struct {
	Active  int  `json:"active"`
	Agree   int  `json:"agree"`
	Need    int  `json:"need"`
	Reached bool `json:"reached"`
}

// quorum 计算「是否达到交裁判的门槛」：
//   - 分母是未缺席参会者；
//   - 同意票 ≥ ceil(active/2)；
//   - 任何一位参会者的最新立场是反对且标记阻塞，就不算达成。
func quorum(mt Meeting) quorumView {
	q := quorumView{}
	latest := map[string]string{}
	fixes := map[string][]string{}
	blocking := map[string]bool{}
	for _, r := range mt.Rounds {
		for _, s := range r.Speeches {
			if s.ParticipantID == "" {
				continue
			}
			if s.Error == "" && s.Stance != "" && s.Stance != "unknown" {
				latest[s.ParticipantID] = s.Stance
				fixes[s.ParticipantID] = s.MustFix
			}
			if s.Blocking {
				blocking[s.ParticipantID] = true
			} else if s.Stance != "object" {
				blocking[s.ParticipantID] = false
			}
		}
	}
	for _, p := range mt.Participants {
		if p.State != "active" {
			continue
		}
		q.Active++
		// 「同意」且没有必改项才算无异议；同意但带必改项 = 有条件同意，不进同意票。
		if latest[p.ID] == "agree" && len(fixes[p.ID]) == 0 {
			q.Agree++
		}
	}
	q.Need = (q.Active + 1) / 2
	q.Reached = q.Active >= MinParticipants && q.Agree >= q.Need
	for _, p := range mt.Participants {
		if p.State != "active" {
			continue
		}
		if (latest[p.ID] == "object" || latest[p.ID] == "conditional") && blocking[p.ID] {
			q.Reached = false
		}
	}
	return q
}

// scheduleOrder 是内核点名规则：阻塞反对者 → 一般反对者 → 未表态/弃权 → 同意，
// 同一档内发言次数少的优先，再按加入顺序。确定性排序，会议可复现、可解释。
func scheduleOrder(mt Meeting) []string {
	type cand struct {
		id       string
		rank     int
		speeches int
		idx      int
	}
	out := make([]cand, 0, len(mt.Participants))
	for i, p := range mt.Participants {
		if p.State != "active" {
			continue
		}
		rank := 3
		switch p.Stance {
		case "object", "conditional":
			rank = 1
		case "abstain", "":
			rank = 2
		case "agree":
			rank = 3
		}
		// 阻塞标记在发言里，不在 Participant 上；这里用最近一次反对的阻塞
		// 状态做加权：有阻塞意见的人必须更早拿到话筒。
		if (p.Stance == "object" || p.Stance == "conditional") && participantBlocking(mt, p.ID) {
			rank = 0
		}
		out = append(out, cand{id: p.ID, rank: rank, speeches: p.Speeches, idx: i})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].rank != out[j].rank {
			return out[i].rank < out[j].rank
		}
		if out[i].speeches != out[j].speeches {
			return out[i].speeches < out[j].speeches
		}
		return out[i].idx < out[j].idx
	})
	ids := make([]string, 0, len(out))
	for _, c := range out {
		ids = append(ids, c.id)
	}
	return ids
}

func participantBlocking(mt Meeting, pid string) bool {
	blocking := false
	for _, r := range mt.Rounds {
		for _, s := range r.Speeches {
			if s.ParticipantID != pid {
				continue
			}
			if s.Stance == "object" {
				blocking = s.Blocking
			} else if s.Stance == "agree" {
				blocking = false
			}
		}
	}
	return blocking
}

func participantByID(mt Meeting, id string) *Participant {
	for i := range mt.Participants {
		if mt.Participants[i].ID == id {
			return &mt.Participants[i]
		}
	}
	return nil
}

func lastSpeech(mt Meeting) Speech {
	var last Speech
	for _, r := range mt.Rounds {
		for _, s := range r.Speeches {
			if s.Error == "" && strings.TrimSpace(s.Text) != "" {
				last = s
			}
		}
	}
	return last
}

// hasValidSpeech 判断会议里是否至少有一次成功发言。全部失败时不再浪费一次
// 裁判调用，直接以明确原因终止。
func hasValidSpeech(mt Meeting) bool {
	for _, r := range mt.Rounds {
		for _, s := range r.Speeches {
			if s.Error == "" && strings.TrimSpace(s.Text) != "" {
				return true
			}
		}
	}
	return false
}

func contextDirs(refs []ContextRef) []string {
	out := make([]string, 0, len(refs))
	for _, c := range refs {
		if c.Kind == ContextDir {
			out = append(out, c.Path)
		}
	}
	return out
}

func addUnique(list *[]string, item string) {
	item = strings.TrimSpace(item)
	if item == "" {
		return
	}
	for _, v := range *list {
		if v == item {
			return
		}
	}
	*list = append(*list, item)
}

// publishQuorum 把 quorum 结果发出去（前端显示同意票/门槛）。
func (m *Manager) publishQuorum(id string, q quorumView) {
	mt, ok := m.Get(id)
	if !ok {
		return
	}
	m.publish(mt, TypeMeetingUpdated, map[string]any{"quorum": q})
}
