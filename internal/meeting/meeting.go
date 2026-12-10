// Package meeting 实现「会议室」：一个议题 + 一组只读参会者 + 一个独立裁判，
// 由内核按确定性优先级点名发言，逐轮收敛，最后由裁判裁决是否可交付。
//
// 它不是一个新的 agent 运行时：参会者仍然是工作区里的 ACP 会话（内置 Friday
// 或外部 agent），会议只负责创建席位、拼上下文、点名、抽取立场、算 quorum 和
// 调裁判。所有 agent 共用的是「材料 + 发言记录」，不是私有的会话记忆——ACP
// 协议没有共享会话这回事，这一点在代码里按事实处理，不假装。
package meeting

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Status 是会议状态机的状态。
type Status string

const (
	StatusDraft       Status = "draft"       // 已创建，未开始
	StatusRunning     Status = "running"     // 发言中
	StatusJudging     Status = "judging"     // 已收敛，裁判裁决中
	StatusDelivered   Status = "delivered"   // 裁判判定可交付
	StatusRejected    Status = "rejected"    // 裁判打回且轮次用尽
	StatusClosed      Status = "closed"      // 用户手动结束
	StatusInterrupted Status = "interrupted" // 内核重启/运行中断
	StatusFailed      Status = "failed"      // 装配或运行失败
)

// Terminal 表示该状态不会再自动推进。
func (s Status) Terminal() bool {
	switch s {
	case StatusDelivered, StatusRejected, StatusClosed, StatusInterrupted, StatusFailed:
		return true
	}
	return false
}

// ContextKind 是议题上下文的类型。
type ContextKind string

const (
	ContextDir  ContextKind = "dir"
	ContextFile ContextKind = "file"
)

// ContextRef 是议题引用的一份上下文：目录作为工作区目录（agent 的可见根），
// 文件则把路径与截断后的正文一起带进提示词（ACP 没有通用文件附件）。
type ContextRef struct {
	Kind ContextKind `json:"kind"`
	Path string      `json:"path"`
	Note string      `json:"note,omitempty"`
}

// Participant 是一个参会席位或裁判席位。
type Participant struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`  // friday | acp
	Agent    string `json:"agent"` // ACP 配置里的 agent 名；friday 固定为 "friday"
	ThreadID string `json:"threadId,omitempty"`
	State    string `json:"state"`            // active | absent
	Stance   string `json:"stance,omitempty"` // agree | object | abstain | unknown
	Speeches int    `json:"speeches"`
	Failures int    `json:"failures,omitempty"`
	Error    string `json:"error,omitempty"`
}

// Speech 是一次发言。
type Speech struct {
	ID            string    `json:"id"`
	Round         int       `json:"round"`
	ParticipantID string    `json:"participantId"`
	Name          string    `json:"name"`
	Agent         string    `json:"agent"`
	Phase         string    `json:"phase"` // proposal | consolidate | critique
	Text          string    `json:"text"`
	Stance        string    `json:"stance"`
	MustFix       []string  `json:"mustFix,omitempty"`
	Blocking      bool      `json:"blocking,omitempty"`
	Proposal      bool      `json:"proposal,omitempty"`
	Error         string    `json:"error,omitempty"`
	In            int64     `json:"in,omitempty"`
	Out           int64     `json:"out,omitempty"`
	At            time.Time `json:"at"`
}

// Round 是一轮发言。
type Round struct {
	N        int      `json:"n"`
	Speeches []Speech `json:"speeches"`
}

// Verdict 是裁判的裁决。
type Verdict struct {
	Deliver           bool      `json:"deliver"`
	Score             int       `json:"score"`
	MustFix           []string  `json:"mustFix,omitempty"`
	BlockingAddressed []string  `json:"blockingAddressed,omitempty"`
	Rationale         string    `json:"rationale"`
	At                time.Time `json:"at"`
}

// Meeting 是一场会议。
type Meeting struct {
	ID           string        `json:"id"`
	Title        string        `json:"title"`
	Brief        string        `json:"brief,omitempty"`
	Context      []ContextRef  `json:"context,omitempty"`
	Participants []Participant `json:"participants"`
	Judge        Participant   `json:"judge"`
	Status       Status        `json:"status"`
	Round        int           `json:"round"`
	MaxRounds    int           `json:"maxRounds"`
	// SpeechTimeoutSec / RoundTimeoutSec / MeetingTimeoutSec 是硬上限；到点强制
	// 进裁判或结束，不允许会议无限挂起。
	SpeechTimeoutSec  int   `json:"speechTimeoutSec"`
	RoundTimeoutSec   int   `json:"roundTimeoutSec"`
	MeetingTimeoutSec int   `json:"meetingTimeoutSec"`
	BudgetTokens      int64 `json:"budgetTokens,omitempty"`
	UsedTokens        int64 `json:"usedTokens,omitempty"`
	// WorkspaceID 是会议专属的隐藏工作区：参会者与裁判的会话都建在它下面。
	WorkspaceID string   `json:"workspaceId,omitempty"`
	Draft       string   `json:"draft,omitempty"`
	Rounds      []Round  `json:"rounds,omitempty"`
	OpenIssues  []string `json:"openIssues,omitempty"`
	Verdict     *Verdict `json:"verdict,omitempty"`
	Error       string   `json:"error,omitempty"`
	// CurrentSpeakerID/Name/Phase 是「正在发言」的现场：前端圆桌高亮用。
	// 轮末/失败/停止时清空，不会把上一轮的发言人留在界面上。
	CurrentSpeakerID   string     `json:"currentSpeakerId,omitempty"`
	CurrentSpeakerName string     `json:"currentSpeakerName,omitempty"`
	CurrentPhase       string     `json:"currentPhase,omitempty"`
	CreatedAt          time.Time  `json:"createdAt"`
	UpdatedAt          time.Time  `json:"updatedAt"`
	StartedAt          *time.Time `json:"startedAt,omitempty"`
	EndedAt            *time.Time `json:"endedAt,omitempty"`
}

// 默认值：人数少、轮次少，先保证能收敛，再谈深度。
const (
	DefaultMaxRounds         = 4
	MaxMaxRounds             = 6
	DefaultSpeechTimeoutSec  = 300
	DefaultRoundTimeoutSec   = 1200
	DefaultMeetingTimeoutSec = 3600
	MinParticipants          = 2
	MaxParticipants          = 5
)

// Normalize 补齐默认值并校验必填项。
func (mt *Meeting) Normalize() error {
	mt.Title = strings.TrimSpace(mt.Title)
	if mt.Title == "" {
		return fmt.Errorf("议题标题不能为空")
	}
	if len(mt.Participants) < MinParticipants {
		return fmt.Errorf("至少需要 %d 个参会者", MinParticipants)
	}
	if len(mt.Participants) > MaxParticipants {
		return fmt.Errorf("参会者最多 %d 个（每个席位一个 agent 进程）", MaxParticipants)
	}
	if mt.MaxRounds <= 0 {
		mt.MaxRounds = DefaultMaxRounds
	}
	if mt.MaxRounds > MaxMaxRounds {
		mt.MaxRounds = MaxMaxRounds
	}
	if mt.SpeechTimeoutSec <= 0 {
		mt.SpeechTimeoutSec = DefaultSpeechTimeoutSec
	}
	if mt.RoundTimeoutSec <= 0 {
		// 一轮至少要装得下"本轮全员各发一次言"：固定 1200 秒在 5 人 × 300 秒的
		// 上限面前不够用，最后两位每轮都会被预算切掉，界面上还看不出原因。
		mt.RoundTimeoutSec = len(mt.Participants) * mt.SpeechTimeoutSec
		if mt.RoundTimeoutSec < DefaultRoundTimeoutSec {
			mt.RoundTimeoutSec = DefaultRoundTimeoutSec
		}
	}
	if mt.MeetingTimeoutSec <= 0 {
		// 同理：总时限要装得下 MaxRounds 个满轮，否则"轮次上限"永远先被总时限
		// 打断，配了 4 轮却跑到 2 轮就收场。
		mt.MeetingTimeoutSec = mt.MaxRounds * mt.RoundTimeoutSec
		if mt.MeetingTimeoutSec < DefaultMeetingTimeoutSec {
			mt.MeetingTimeoutSec = DefaultMeetingTimeoutSec
		}
	}
	for i := range mt.Participants {
		p := &mt.Participants[i]
		p.Name = strings.TrimSpace(p.Name)
		if p.Name == "" {
			p.Name = fmt.Sprintf("参会者 %d", i+1)
		}
		p.Agent = normalizeAgent(p.Agent, p.Kind)
		p.Kind = normalizeKind(p.Kind, p.Agent)
		p.State = "active"
		p.Stance = ""
		p.Speeches = 0
		p.Failures = 0
		p.ThreadID = ""
		p.Error = ""
		p.ID = fmt.Sprintf("p%d", i+1)
	}
	mt.Judge.Name = strings.TrimSpace(mt.Judge.Name)
	if mt.Judge.Name == "" {
		mt.Judge.Name = "裁判"
	}
	mt.Judge.Agent = normalizeAgent(mt.Judge.Agent, mt.Judge.Kind)
	mt.Judge.Kind = normalizeKind(mt.Judge.Kind, mt.Judge.Agent)
	mt.Judge.State = "active"
	mt.Judge.Stance = ""
	mt.Judge.Speeches = 0
	mt.Judge.ThreadID = ""
	mt.Judge.Error = ""
	mt.Judge.ID = "judge"
	if mt.BudgetTokens < 0 {
		mt.BudgetTokens = 0
	}
	// 上下文去重，空路径直接拒绝（不猜用户想指哪个目录）。
	seen := map[string]bool{}
	out := make([]ContextRef, 0, len(mt.Context))
	for _, c := range mt.Context {
		c.Path = strings.TrimSpace(c.Path)
		if c.Path == "" {
			continue
		}
		if c.Kind != ContextDir && c.Kind != ContextFile {
			c.Kind = ContextDir
		}
		key := string(c.Kind) + "\x00" + c.Path
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, c)
	}
	mt.Context = out
	return nil
}

func normalizeAgent(agent, kind string) string {
	agent = strings.TrimSpace(agent)
	if agent == "" {
		return "friday"
	}
	if strings.EqualFold(kind, "friday") {
		return "friday"
	}
	return agent
}

func normalizeKind(kind, agent string) string {
	if strings.EqualFold(kind, "friday") || strings.EqualFold(agent, "friday") {
		return "friday"
	}
	return "acp"
}

// AllSpeeches 按轮次顺序展开全部发言（裁判提示词与前端时间线用）。
func (mt *Meeting) AllSpeeches() []Speech {
	out := make([]Speech, 0, 16)
	for _, r := range mt.Rounds {
		out = append(out, r.Speeches...)
	}
	return out
}

// Clone 深拷贝一份会议快照：API 与事件都不能把内部指针发出去。
func (mt *Meeting) Clone() Meeting {
	data, err := json.Marshal(mt)
	if err != nil {
		cp := *mt
		return cp
	}
	var cp Meeting
	if err := json.Unmarshal(data, &cp); err != nil {
		cp = *mt
	}
	return cp
}

// Summary 返回列表用的浅快照：发言、裁决、草稿这些大字段置空，运行期标识（席位
// threadId）也不外带。刻意不走 Clone()——那是一次 JSON 往返，历史一多反而比不做
// 优化更费 CPU，列表接口只需要剩下这几个字段。
func (mt Meeting) Summary() Meeting {
	cp := mt
	cp.Context = append([]ContextRef(nil), mt.Context...)
	cp.Participants = append([]Participant(nil), mt.Participants...)
	for i := range cp.Participants {
		cp.Participants[i].ThreadID = ""
		cp.Participants[i].Speeches = 0
	}
	cp.Judge.ThreadID = ""
	cp.Rounds = nil
	cp.Verdict = nil
	cp.OpenIssues = nil
	cp.Draft = ""
	return cp
}

// newID 生成会议/发言 id。
func newID(prefix string) string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s%d", prefix, time.Now().UnixNano())
	}
	return prefix + hex.EncodeToString(b[:])
}
