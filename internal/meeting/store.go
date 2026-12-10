package meeting

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/capyflow/friday/internal/acp"
	"github.com/capyflow/friday/internal/eventbus"
)

// 会议事件类型：统一发到 session key "meeting:<id>"，前端一条 SSE 连接收全量。
const (
	TypeMeetingUpdated = "meeting.updated" // 整份会议快照（状态/轮次/发言/裁决）
	TypeMeetingDelta   = "meeting.delta"   // 当前发言的正文增量
	TypeMeetingError   = "meeting.error"   // 运行期错误提示
)

// Runner 是会议需要的 ACP 能力（*acp.Manager 满足它）。
// 接口放在消费方，测试可以注入假实现，不必真起 agent 进程。
type Runner interface {
	CreateWorkspace(name string, dirs []string) (acp.Workspace, error)
	SetHidden(id string, hidden bool) error
	SetPolicy(id, policy string) error
	DeleteWorkspace(id string) bool
	CreateSession(agentName, workspaceID, cwd, title string) (acp.Thread, error)
	SetThreadMeeting(threadID, meetingID string) error
	Send(ctx context.Context, id, text string, imgs []acp.Image, hooks acp.TurnHooks) (acp.TurnResult, error)
	Stop(id string) bool
	Delete(id string) bool
}

// Options 是会议管理器的装配参数。
type Options struct {
	Runner Runner
	Bus    *eventbus.Bus
	// Path 是会议投影文件（默认 meetings.json，与 acp-threads.json 同目录）。
	Path string
}

// Manager 持有全部会议、落盘与运行中的取消句柄。
type Manager struct {
	mu       sync.Mutex
	meetings map[string]*Meeting
	order    []string
	runner   Runner
	bus      *eventbus.Bus
	path     string
	runs     map[string]*runState
}

type runState struct {
	cancel   context.CancelFunc
	threadID string // 当前正在发言的会话（停止时按它发 cancel）
	// inflight 记下"哪一席的 Send 还没返回"：超时/停止只是放弃等待，底层那一轮
	// 可能还堵在 acp 的会话锁上。同一席位再发下一轮只会让 goroutine 越堆越多，
	// 还会把迟到的答案写进已经翻篇的会议——runner 用它跳过仍在飞的席位。
	inflight sync.Map
}

// New 创建会议管理器并加载投影。重启时 running/judging 一律转 interrupted：
// 会议不自动续跑，用户可以选择重新开一场或查看已产出的内容。
func New(o Options) *Manager {
	if strings.TrimSpace(o.Path) == "" {
		o.Path = "meetings.json"
	}
	m := &Manager{
		meetings: map[string]*Meeting{},
		runner:   o.Runner,
		bus:      o.Bus,
		path:     o.Path,
		runs:     map[string]*runState{},
	}
	if err := m.load(); err != nil {
		log.Printf("[会议室] 加载投影失败（损坏文件已备份为 .bak-*，本次不加载历史）: %v", err)
	}
	return m
}

type projection struct {
	Meetings []*Meeting `json:"meetings"`
}

func (m *Manager) load() error {
	data, err := os.ReadFile(m.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	var p projection
	if err := json.Unmarshal(data, &p); err != nil {
		// 换个名字留着再报错：调用方接着会正常落盘，不留备份等于把历史会议
		// 静默覆盖掉（日志里也就不该再写"原文件保留"）。
		bak := m.path + ".bak-" + time.Now().Format("20060102-150405")
		if rerr := os.Rename(m.path, bak); rerr != nil {
			log.Printf("[会议室] 投影损坏且备份失败（下次落盘会覆盖原文件）: %v", rerr)
		} else {
			log.Printf("[会议室] 投影损坏，已备份为 %s", bak)
		}
		return err
	}
	dirty := false
	for _, mt := range p.Meetings {
		if mt == nil || mt.ID == "" {
			continue
		}
		if mt.Status == StatusRunning || mt.Status == StatusJudging {
			mt.Status = StatusInterrupted
			mt.Error = "内核重启，会议已中断"
			now := time.Now()
			mt.EndedAt = &now
			dirty = true
		}
		m.meetings[mt.ID] = mt
		m.order = append(m.order, mt.ID)
	}
	if dirty {
		return m.saveLocked()
	}
	return nil
}

// saveLocked 原子写投影。调用方须持 m.mu。
func (m *Manager) saveLocked() error {
	p := projection{Meetings: make([]*Meeting, 0, len(m.order))}
	for _, id := range m.order {
		if mt := m.meetings[id]; mt != nil {
			p.Meetings = append(p.Meetings, mt)
		}
	}
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	if dir := filepath.Dir(m.path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmp := m.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, m.path)
}

// Create 新建一场草稿会议。
func (m *Manager) Create(mt Meeting) (Meeting, error) {
	if err := mt.Normalize(); err != nil {
		return Meeting{}, err
	}
	now := time.Now()
	mt.ID = newID("m")
	// 工作区只由 run 自己创建后写入：客户端传什么都不算。Delete 会按这个字段
	// 回收工作区（连它下面的所有会话一起删），信任入参等于让一次构造请求删掉
	// 用户真实的工作区。
	mt.WorkspaceID = ""
	mt.Status = StatusDraft
	mt.Round = 0
	mt.Rounds = nil
	mt.Verdict = nil
	mt.OpenIssues = nil
	mt.Draft = ""
	mt.UsedTokens = 0
	mt.Error = ""
	mt.CreatedAt = now
	mt.UpdatedAt = now

	m.mu.Lock()
	m.meetings[mt.ID] = &mt
	m.order = append(m.order, mt.ID)
	err := m.saveLocked()
	m.mu.Unlock()
	if err != nil {
		return Meeting{}, err
	}
	snap := mt.Clone()
	m.publish(snap, TypeMeetingUpdated, nil)
	return snap, nil
}

// List 返回全部会议（新建的在前）。
func (m *Manager) List() []Meeting {
	m.mu.Lock()
	out := make([]Meeting, 0, len(m.order))
	for _, id := range m.order {
		if mt := m.meetings[id]; mt != nil {
			out = append(out, mt.Clone())
		}
	}
	m.mu.Unlock()
	sortMeetings(out)
	return out
}

// ListSummaries 给列表接口用：只带标题/状态/轮次这类一眼可见的字段，发言正文与
// 裁决全部剥掉。单场会议的发言可达数百 KB，历史一多整份回传会让首屏线性变慢，
// 详情由 GET /api/meetings/:id 单独取。
func (m *Manager) ListSummaries() []Meeting {
	m.mu.Lock()
	out := make([]Meeting, 0, len(m.order))
	for _, id := range m.order {
		if mt := m.meetings[id]; mt != nil {
			// 直接做浅快照，不走 List() 的 Clone()：后者要把全部发言序列化一遍，
			// 历史一多时列表接口反而更慢。
			out = append(out, mt.Summary())
		}
	}
	m.mu.Unlock()
	sortMeetings(out)
	return out
}

// sortMeetings 按"新建的在前"排序：创建时间相同再按 id 兜底，保证顺序稳定。
func sortMeetings(out []Meeting) {
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID > out[j].ID
	})
}

// Get 返回单场会议快照。
func (m *Manager) Get(id string) (Meeting, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	mt := m.meetings[id]
	if mt == nil {
		return Meeting{}, false
	}
	return mt.Clone(), true
}

// Delete 删除会议：先停运行，再回收参会者会话与隐藏工作区。
func (m *Manager) Delete(id string) bool {
	m.mu.Lock()
	mt := m.meetings[id]
	if mt == nil {
		m.mu.Unlock()
		return false
	}
	if rs := m.runs[id]; rs != nil {
		rs.cancel()
	}
	delete(m.meetings, id)
	delete(m.runs, id)
	for i, v := range m.order {
		if v == id {
			m.order = append(m.order[:i], m.order[i+1:]...)
			break
		}
	}
	wsID := mt.WorkspaceID
	threads := make([]string, 0, len(mt.Participants)+1)
	for _, p := range mt.Participants {
		if p.ThreadID != "" {
			threads = append(threads, p.ThreadID)
		}
	}
	if mt.Judge.ThreadID != "" {
		threads = append(threads, mt.Judge.ThreadID)
	}
	err := m.saveLocked()
	m.mu.Unlock()
	if err != nil {
		log.Printf("[会议室] 删除落盘失败: %v", err)
	}
	if m.runner != nil {
		for _, th := range threads {
			m.runner.Delete(th)
		}
		if wsID != "" {
			m.runner.DeleteWorkspace(wsID)
		}
	}
	return true
}

// Stop 停止正在运行的会议（保留已产出的发言与草稿）。
func (m *Manager) Stop(id string) error {
	m.mu.Lock()
	mt := m.meetings[id]
	if mt == nil {
		m.mu.Unlock()
		return fmt.Errorf("未找到会议 %s", id)
	}
	rs := m.runs[id]
	if rs != nil {
		rs.cancel()
		if rs.threadID != "" && m.runner != nil {
			m.runner.Stop(rs.threadID)
		}
	}
	if !mt.Status.Terminal() {
		now := time.Now()
		mt.Status = StatusClosed
		mt.EndedAt = &now
		mt.UpdatedAt = now
	}
	snap := mt.Clone()
	err := m.saveLocked()
	m.mu.Unlock()
	if err != nil {
		return err
	}
	m.publish(snap, TypeMeetingUpdated, nil)
	return nil
}

// update 在锁内改一场会议并落盘，返回修改后的快照。
func (m *Manager) update(id string, fn func(*Meeting)) (Meeting, bool) {
	m.mu.Lock()
	mt := m.meetings[id]
	if mt == nil {
		m.mu.Unlock()
		return Meeting{}, false
	}
	fn(mt)
	mt.UpdatedAt = time.Now()
	snap := mt.Clone()
	err := m.saveLocked()
	m.mu.Unlock()
	if err != nil {
		log.Printf("[会议室] 会议 %s 落盘失败: %v", id, err)
	}
	m.publish(snap, TypeMeetingUpdated, nil)
	return snap, true
}

// publish 把会议快照发到 meeting:<id> 事件流。
func (m *Manager) publish(mt Meeting, typ string, extra map[string]any) {
	if m.bus == nil {
		return
	}
	data := map[string]any{"meeting": mt}
	for k, v := range extra {
		data[k] = v
	}
	m.bus.Publish("meeting:"+mt.ID, typ, "", eventbus.Origin{}, data)
}

// publishDelta 发一条当前发言的正文增量（不带整份会议，避免每段字都全量广播）。
func (m *Manager) publishDelta(meetingID, participantID, text string) {
	if m.bus == nil || text == "" {
		return
	}
	m.bus.Publish("meeting:"+meetingID, TypeMeetingDelta, "", eventbus.Origin{}, map[string]any{
		"meetingId":     meetingID,
		"participantId": participantID,
		"text":          text,
	})
}

// publishError 发一条运行期错误提示。
func (m *Manager) publishError(meetingID, msg string) {
	if m.bus == nil {
		return
	}
	m.bus.Publish("meeting:"+meetingID, TypeMeetingError, "", eventbus.Origin{}, map[string]any{
		"meetingId": meetingID,
		"error":     msg,
	})
}
