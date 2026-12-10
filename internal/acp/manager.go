// manager.go 是智能体对话空间的核心：工作区与 thread（会话）的生命周期、投影落盘、
// agent 进程的拉起与空闲回收、session/load 重接与降级、权限审批桥接、以及
// 一轮 turn 的编排。
//
// 设计要点（docs/ACP-AGENTS-P1.md §二 已拍板决策 + 261029 工作区改造）：
//   - 页面主体是「工作区」：一组目录（第一个是主目录）+ 挂在它下面的会话；
//   - 会话创建时绑定 agent + 主目录，之后不可切换（D1，换 = 再建一个会话）；
//     工作区其余目录经 `additionalDirectories` 下发（agent 声明支持才生效，见 workspace.go）；
//   - 进程空闲 10 分钟回收，上下文经 session/load 重接（D3/N2），降级显式标注；
//   - request_permission 经 approval.Queue 强制入队人工审批，30 分钟超时（D7/N3）；
//   - 每 thread 一进程一连接，同一 thread 的 turn 串行（C3 结构性满足）；
//   - 投影落盘只记历史不恢复执行：重启后 running 一律转 interrupted（D3）。
package acp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	vxagent "github.com/capyflow/vortexagent/agent"
	"github.com/capyflow/friday/internal/goal"
	acp "github.com/coder/acp-go-sdk"

	"github.com/capyflow/friday/internal/agent"
	"github.com/capyflow/friday/internal/approval"
	"github.com/capyflow/friday/internal/config"
	"github.com/capyflow/friday/internal/eventbus"
	"github.com/capyflow/friday/internal/memory"
	"github.com/capyflow/friday/internal/skill"
	"github.com/capyflow/friday/internal/usage"
)

// thread 状态。orphaned 不落盘——绑定的 agent 被删除是读时计算的展示态。
const (
	StateIdle        = "idle"
	StateRunning     = "running"
	StateInterrupted = "interrupted"
	StateOrphaned    = "orphaned"
)

// stopKillGrace 是用户点停止后等 agent 自报 cancelled 的宽限；超时仍未收尾
// 就强杀进程组（取消只是通知，agent 可能不执行）。测试会临时改小。
var stopKillGrace = 8 * time.Second

// turnSilenceNotice 是"这一轮收工后多久没有任何 update 就先说一声"的静默阈值：
// 干等几分钟不出一句话，用户只会以为界面坏了。测试会改小。
var turnSilenceNotice = 30 * time.Second

// turnTailIdleNotice 是"有过输出之后"的尾部静默阈值：agent 流了一阵之后长时间
// 再无任何 update，也不把 prompt 响应发回来（mcode 0.8.5 与 codebuddy 2.189 都
// 实测过：进程空闲、不再吐字，一轮永远不结束，用户只能靠点停止收尾——停止会
// 取消轮次并把残余缓冲冲出来，所以"最后几个字"要点了停止才出现）。看门狗到点
// 只发一条状态提醒，不替用户停——构建/测试这类长任务中间也可能长时间没输出，
// 自动停会有误杀。测试会改小。
var turnTailIdleNotice = 3 * time.Minute

// busyRetryDelay 是 busy 自愈里 session/cancel 之后等 agent 收尾的宽限：取消只是
// 通知、没有回执，给运行时一点 abort 的余地再重发。测试会改小。
var busyRetryDelay = 800 * time.Millisecond

// activeTurnBusy 识别"agent 侧还有活跃轮，新消息被拒"的 busy 错误：MiniMax 的
// runtime 在问卷回复后可能与 ACP 桥状态分裂（桥已 end_turn，runtime 的轮还在
// 跑或在等用户回答），用户再发消息就撞上它。见 Send 的 busy 自愈与 manager_test。
func activeTurnBusy(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "already has an active Turn") ||
		strings.Contains(msg, "local_session_busy") ||
		strings.Contains(msg, "SESSION_BUSY") ||
		// MiniMax 0.7.4 问卷挂起时换了个错法：轮次停在等用户输入，
		// session/cancel 不认（它不在 active turn 上），只能重建连接。
		strings.Contains(msg, "waiting for user input") ||
		strings.Contains(msg, "local_turn_waiting_for_user") ||
		strings.Contains(msg, "cannot be continued")
}

// Entry 是投影对话记录里的一条消息。
type Entry struct {
	Role   string    `json:"role"` // user | assistant | note
	Text   string    `json:"text"`
	At     time.Time `json:"at"`
	Images int       `json:"images,omitempty"` // 随消息发送的图片数（旧数据只有数量）
	Files  []string  `json:"files,omitempty"`  // 图片的上传 ID，前端经 /api/upload/:id 回显原图
	In     int64     `json:"in,omitempty"`
	Out    int64     `json:"out,omitempty"`
	Ms     int64     `json:"ms,omitempty"`
	// CacheRead/CacheWrite 是 agent 在 PromptResponse.Usage 里自报的缓存读/写
	// token（不上报就是 0）；会话头部的缓存命中率按有读值的轮次统计。
	CacheRead  int64  `json:"cacheRead,omitempty"`
	CacheWrite int64  `json:"cacheWrite,omitempty"`
	Stopped    string `json:"stopped,omitempty"` // end_turn | cancelled | error…
	// Changes 是这一轮的改动摘要（不含逐文件 diff；详情按 turnId 单独取）。
	Changes *TurnChanges `json:"changes,omitempty"`
	// Blocks 是这一轮的时间线留档（思考/工具调用/正文）。旧数据没有这个字段，
	// 前端就退回「只有正文」——那是留档之前的形态，不是新数据缺失。
	Blocks []Block `json:"blocks,omitempty"`
}

// Thread 是工作区里的一个会话（协议层叫 thread：一个 agent 会话 + 一条投影）。
type Thread struct {
	ID          string `json:"id"`
	WorkspaceID string `json:"workspaceId,omitempty"`
	Agent       string `json:"agent"`
	// MeetingID 非空表示这条会话是某个会议的参会者/裁判席位：它不在工作区
	// 列表里露出，轮前也不做改动快照（会议只读，不产生可还原的改动）。
	MeetingID string `json:"meetingId,omitempty"`
	// Cwd 是这个会话锚定的主目录（session/new 的 cwd）：创建时从工作区的目录里
	// 选定，之后不可切换（D1 的纪律没变）；工作区后来增删的目录只影响扩展根。
	Cwd       string    `json:"cwd"`
	Title     string    `json:"title"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
	// ActiveAt 是「活跃时间」：最近一次用户提交新问题的时刻。会话列表按它倒序
	// （同一时刻再按 CreatedAt 倒序）。为什么不用 UpdatedAt：它是末轮落盘时刻，
	// 一轮跑几十分钟时列表要等收尾才动，而且改名/切换能力也会推到它——都不是
	// 「用户刚问过」。旧投影没有这个字段，读取时退回 UpdatedAt / CreatedAt。
	// 用指针 + omitempty：time.Time 的 omitempty 不生效，零值会序列化成
	// "0001-01-01T00:00:00Z" 落进投影（0.7.19~0.7.22 期间落盘过 102 条），前端
	// 拿它算「多久之前」就出现「24665 个月」这种时间错乱。
	ActiveAt *time.Time `json:"activeAt,omitempty"`
	// SessionID 是 agent 侧会话 ID：空闲回收/Friday 重启后经 session/load 重接的凭据。
	SessionID string  `json:"sessionId,omitempty"`
	State     string  `json:"state"`
	Degraded  bool    `json:"degraded,omitempty"` // 上次重接失败过：恢复不可靠
	Messages  []Entry `json:"messages"`
	// 上下文水位：agent 最近一次 usage_update 的自报值（M-5）——窗口总量/当前
	// 占用/会话累计花费。不是本轮 in/out（那是 Entry 上的字段）；cost 是 agent
	// 自报，仅展示，不进预算闸门（C10）。
	ContextUsed int     `json:"contextUsed,omitempty"`
	ContextSize int     `json:"contextSize,omitempty"`
	ContextCost float64 `json:"contextCost,omitempty"`
	// TurnUsage 是最近一轮的 token 用量（agent 自报的 PromptResponse.usage）。
	// 与 ContextUsed 是两件事：它说「这一轮花了多少」，ContextUsed 说「上下文
	// 窗口现在占了多少」。ACP 把两者拆成 usage_update 与 PromptResponse.usage
	// 两条通道，前端也分两栏显示，不混成一句话。
	TurnUsage *TurnUsage `json:"turnUsage,omitempty"`
	// Goal 是目标模式的状态块（nil = 未设定）：objective 挂会话，轮末由
	// finishTurn 的钩子自动续排，直到模型申报达成/预算用尽/用户暂停。见 SetGoal。
	Goal *ThreadGoal `json:"goal,omitempty"`
	// CapChoices 记用户手动选过的能力值（capID → value：模型/思考强度/审批模式等）。
	// agent 侧不一定把这些存进会话（重开后常回默认），所以 Friday 记一份"意图"，
	// 每次（重）建立会话后按它重放一遍；见 reapplyChoices。
	CapChoices map[string]string `json:"capChoices,omitempty"`
	// BriefedSession / BriefedDirs 记"哪次会话、按哪份目录清单已经跟 agent 交代过"。
	// ACP 没有系统提示词，agent 只能看到 cwd 与扩展根、并不知道工作区的成员是谁；
	// 所以每个（新/重开的）会话的第一轮会随消息附带一段工作区说明，这两个字段
	// 用来避免同一会话里重复注入、目录变了则重新交代一遍。
	BriefedSession string `json:"briefedSession,omitempty"`
	BriefedDirs    string `json:"briefedDirs,omitempty"`
	// SkillSentSession / SkillSentName 记"哪次会话已经发过哪份技能正文"。
	// 技能正文是随用户消息发过去的，外部 agent 会存进会话历史——每轮命中就叠一份，
	// 上下文线性膨胀（内置链路不存在这问题：那边技能拼在系统提示词里，不进历史）。
	// 所以同一会话里同一技能只发一次正文，之后每轮只带一行续行提醒。
	// 换会话（SessionID 变）时重新发：agent 侧上下文已重置，它需要再拿一次规范。
	SkillSentSession string `json:"skillSentSession,omitempty"`
	SkillSentName    string `json:"skillSentName,omitempty"`
	// Handoff 是上一个会话留下的交接摘要：建立下一轮时作为前置文本发给
	// agent，送达成功后清空（失败保留，重试还能带上）。
	Handoff string `json:"handoff,omitempty"`
	// HandoffFrom 是"这条会话由哪条会话交接而来"（总结并新开时写入）。
	// 记录文件的路径由 cwd + 会话 id 推导，不存字段；交接链要存，否则来源断了。
	HandoffFrom string `json:"handoffFrom,omitempty"`
	// PolicyApplied / PolicyNote 记录工作区默认审批档位在本会话的实际落地情况：
	// Applied 为空表示没有下发过；Note 说明为什么没下发（agent 没报审批模式等）。
	PolicyApplied string `json:"policyApplied,omitempty"`
	PolicyNote    string `json:"policyNote,omitempty"`
	// PolicyValue / PolicyValueName 是真正下发给 agent 的审批模式取值与它的显示名；
	// PolicyFallback 标出这次是「退让命中」（agent 没有语义等价档）。只说「已下发」不够——
	// codex 上「每次都问」只能落到 workspace-write，用户得看到实际跑的是哪一档。
	// 用户手动改审批模式（chips 或重放上次选择）后这组字段整体刷新、Applied/Note/
	// Fallback 清空（markManualApproval）：横幅只描述工作区默认档，覆盖后以 chips 为准。
	PolicyValue     string `json:"policyValue,omitempty"`
	PolicyValueName string `json:"policyValueName,omitempty"`
	PolicyFallback  bool   `json:"policyFallback,omitempty"`
	// TurnStartedAt 是当前这一轮的开始时刻（运行看板用；空闲/结束时清零）。
	TurnStartedAt time.Time `json:"turnStartedAt,omitempty"`
	// OutRate / CacheHit 是会话头部统计（List/Get 在响应副本上从逐轮 Entry
	// 现算，不落盘）：OutRate = ΣOut/ΣMs（tok/s，整轮 wall time 含工具调用——
	// ACP 只报整轮 usage，没有逐 token 时刻）；CacheHit = 缓存读 ÷（缓存读+
	// 缓存写+输入），只统计上报过缓存读的轮次，0 = 没数据（agent 没报）。
	OutRate  float64 `json:"outRate,omitempty"`
	CacheHit float64 `json:"cacheHit,omitempty"`
	// LastTurn 是最后一轮的结果摘要（List/Get 在响应副本上现算，不落盘）：
	// 列表行靠它标「失败 / 已停止」，不用把消息拉到客户端。
	LastTurn *TurnBrief `json:"lastTurn,omitempty"`
	// PendingApprovals 是这条会话待处理的审批卡数量（/api/acp/threads 在响应
	// 副本上填，不落盘）：列表行「待处理」靠它，不必让每个客户端各拉一遍审批。
	PendingApprovals int `json:"pendingApprovals,omitempty"`
}

// TurnBrief 是一条会话「最后一轮」的结果：状态词沿用 Entry.Stopped 的取值，
// At 是这一轮落盘的时刻（前端拿它当「确认过」的游标）。
type TurnBrief struct {
	Status string    `json:"status"` // end_turn | cancelled | error | max_tokens | refusal | interrupted
	At     time.Time `json:"at"`
	Error  string    `json:"error,omitempty"` // 失败原因（取投影里「本轮失败：…」那一段）
}

// UnmarshalJSON 兼容 261029 之前的投影：那时会话直接带 `workspace`（目录路径）、
// 没有 workspaceId。读进来把目录搬到 `cwd`，落盘时只写新结构（工作区由
// NewManager 的迁移补齐）。
func (t *Thread) UnmarshalJSON(b []byte) error {
	type alias Thread
	var a alias
	if err := json.Unmarshal(b, &a); err != nil {
		return err
	}
	if a.Cwd == "" {
		var legacy struct {
			Workspace string `json:"workspace"`
		}
		if err := json.Unmarshal(b, &legacy); err == nil {
			a.Cwd = legacy.Workspace
		}
	}
	*t = Thread(a)
	return nil
}

// Image 是随消息发送的一张图片（原始字节，发送时 base64 编码进 ContentBlock）。
type Image struct {
	MIME string
	Data []byte
	ID   string // 上传 ID（记录进 thread 历史供前端回显；仅供内部传递）
}

// imageIDs 取这一轮的图片上传 ID 列表：事件里只给 ID（不给二进制），前端按
// /api/upload/<id> 回显原图。排队项真开跑后补进对话的提问气泡靠它显示图片
// ——此前只广播数量，排队过的提问只剩「📷 ×1」占位。
func imageIDs(imgs []Image) []string {
	out := make([]string, 0, len(imgs))
	for _, im := range imgs {
		if im.ID != "" {
			out = append(out, im.ID)
		}
	}
	return out
}

// publishGoal 广播目标状态快照（thread.goal.updated；goal 为 nil 表示已清除）。
// 必须在 m.mu 之外调用（publish 自己要拿锁记轮内日志）。
func (m *Manager) publishGoal(id string, g *ThreadGoal) {
	var snap any
	if g != nil {
		cp := *g
		snap = &cp
	}
	m.publish(acpSession(id), eventbus.TypeThreadGoal, "", eventbus.Origin{}, map[string]any{"goal": snap})
}

// SetGoal 控制会话的目标模式（协议无关的自有 goal，见 ThreadGoal）。
// action：set（objective 必填，立即排入第一轮）/ pause / resume（立即续排）/
// clear。tokenBudget<=0 = 不限；maxRounds<=0 = 默认。暂停/清除不动正在跑的
// 轮次（那一轮照常收尾，只是收尾后不再续排）。
func (m *Manager) SetGoal(id, action, objective string, tokenBudget int64, maxRounds int) (Thread, error) {
	m.mu.Lock()
	th := m.threads[id]
	if th == nil {
		m.mu.Unlock()
		return Thread{}, fmt.Errorf("未找到会话 %s", id)
	}
	now := time.Now()
	var snap *ThreadGoal
	switch action {
	case "set":
		objective = strings.TrimSpace(objective)
		if objective == "" {
			m.mu.Unlock()
			return Thread{}, fmt.Errorf("目标内容不能为空")
		}
		th.Goal = &ThreadGoal{
			Objective: objective, Status: GoalActive,
			TokenBudget: tokenBudget, MaxRounds: maxRounds,
			CreatedAt: now, UpdatedAt: now,
		}
	case "pause":
		if th.Goal == nil || th.Goal.Status != GoalActive {
			m.mu.Unlock()
			return Thread{}, fmt.Errorf("这条会话没有正在运行的目标")
		}
		th.Goal.Status = GoalPaused
		th.Goal.UpdatedAt = now
	case "resume":
		if th.Goal == nil {
			m.mu.Unlock()
			return Thread{}, fmt.Errorf("这条会话没有设定目标")
		}
		if th.Goal.Status == GoalComplete || th.Goal.Status == GoalLimited {
			m.mu.Unlock()
			return Thread{}, fmt.Errorf("目标已经结束（%s），要继续请重新设定", th.Goal.Status)
		}
		th.Goal.Status = GoalActive
		th.Goal.BlockedRun = 0
		th.Goal.UpdatedAt = now
	case "clear":
		if th.Goal == nil {
			m.mu.Unlock()
			return Thread{}, fmt.Errorf("这条会话没有设定目标")
		}
		th.Goal = nil
	default:
		m.mu.Unlock()
		return Thread{}, fmt.Errorf("未知动作 %q（set/pause/resume/clear）", action)
	}
	if th.Goal != nil && th.Goal.MaxRounds <= 0 {
		th.Goal.MaxRounds = defaultGoalMaxRounds
	}
	if serr := m.saveLocked(); serr != nil {
		log.Printf("[智能体] 目标状态落盘失败: %v", serr)
	}
	if th.Goal != nil {
		cp := *th.Goal
		snap = &cp
	}
	m.mu.Unlock()

	if snap != nil {
		m.publishGoal(id, snap)
	}
	// set/resume：立即排入下一轮（走标准 SubmitTurn——队列、串行、双端同步、
	// 时间线可见，与用户手动提交同一条路）。同步排队失败只记日志：目标还在，
	// 用户手动发一条消息后的轮末钩子会再次尝试续排。
	if snap != nil && snap.Status == GoalActive {
		gc := *snap
		go func() {
			prompt := goal.StepPrompt(gc.Objective, gc.Rounds+1, goalMaxRounds(&gc), gc.Progress)
			if _, err := m.SubmitTurn(context.Background(), id, prompt, nil, eventbus.Origin{Device: "目标续跑"}); err != nil {
				log.Printf("[智能体] 目标续轮排入失败 thread=%s: %v", id, err)
			}
		}()
	}
	cp := *th
	return cp, nil
}

// TurnResult 是一轮对话的归集结果。
type TurnResult struct {
	Answer  string
	In, Out int64
	// CacheRead/CacheWrite 来自 PromptResponse.Usage 的缓存读/写（可能缺报）。
	CacheRead, CacheWrite int64
	Ms                    int64
	StopReason            string
	Changes               *TurnChanges
	// Blocks 是这一轮的时间线留档（思考/工具调用/正文），轮末写进投影，
	// 重启后按它还原过程行——只留正文的话回放出来是「纯结果」。
	Blocks []Block
}

// TurnUsage 是一轮的 token 用量（agent 自报）。
//
// In 是「未命中缓存的输入」：ACP 的 usage.inputTokens 不含缓存命中部分
// （minimax-code、claude-agent-acp 都是这个口径；ACP 的 End-Turn Token Usage
// RFD 仍是 Draft，语义未标准化，各家映射 lossy）。总输入 = In + CacheRead +
// CacheWrite，那才是这一轮真正送进模型的量——但它是「这一轮」的累计，不是
// 「窗口里现在有多少」，两者别混。
type TurnUsage struct {
	In         int `json:"in"`
	Out        int `json:"out"`
	CacheRead  int `json:"cacheRead,omitempty"`
	CacheWrite int `json:"cacheWrite,omitempty"`
}

// live 是一个 thread 当前的会话与运行态。进程按「agent + 主目录」共享（procState）：
// 同工作区、同 agent 的多个会话跑在同一条连接里（M-6），所以会话能力
// （configOptions/models/modes）是**会话级**的，缓存在这里而不是进程上。
type live struct {
	ps        *procState
	proc      *agentProc
	sessionID acp.SessionId

	optMu     sync.Mutex
	opts      []acp.SessionConfigOption
	models    *acp.SessionModelState
	modeState *acp.SessionModeState

	sinkMu sync.Mutex
	// sinks 是进行中那一轮的**全部**事件接收器；空 = 没有轮次，事件丢弃。
	// 为什么是集合而不是单值：以前一个 thread 同一时刻只有一个接收器，
	// 于是外部 agent 的增量只有发起端能看到，另一端连"正在跑"都看不见
	// （docs/MULTI-DEVICE-SYNC.md §3.4）。现在同一轮允许多个接收器旁观，
	// routeEvent 向全部扇出——每个接收器有自己的缓冲，互不干扰。
	sinks     map[*turnSink]struct{}
	turnID    string        // 当前正在跑的那一轮（停止/取消按它精确指认）
	turnDone  chan struct{} // 当前 turn 的结束信号（关闭后挂着的权限审批自动撤卡）
	stopTimer *time.Timer   // 用户停止后的强杀兜底
	stopping  atomic.Bool   // 用户已请求停止（强杀收尾时按 cancelled 记账）
}

// 会话级能力缓存：会话响应、config_options_update 推送、切换响应都会刷新它。
func (lv *live) setOptions(opts []acp.SessionConfigOption) {
	lv.optMu.Lock()
	lv.opts = opts
	lv.optMu.Unlock()
}

func (lv *live) getOptions() []acp.SessionConfigOption {
	lv.optMu.Lock()
	defer lv.optMu.Unlock()
	return lv.opts
}

func (lv *live) setModelState(ms *acp.SessionModelState) {
	lv.optMu.Lock()
	lv.models = ms
	lv.optMu.Unlock()
}

func (lv *live) getModelState() *acp.SessionModelState {
	lv.optMu.Lock()
	defer lv.optMu.Unlock()
	return lv.models
}

func (lv *live) setCurrentModel(value string) {
	lv.optMu.Lock()
	defer lv.optMu.Unlock()
	if lv.models != nil {
		lv.models.CurrentModelId = acp.SessionModelId(value)
	}
}

func (lv *live) setModeState(ms *acp.SessionModeState) {
	lv.optMu.Lock()
	lv.modeState = ms
	lv.optMu.Unlock()
}

func (lv *live) getModeState() *acp.SessionModeState {
	lv.optMu.Lock()
	defer lv.optMu.Unlock()
	return lv.modeState
}

func (lv *live) setCurrentMode(value string) {
	lv.optMu.Lock()
	defer lv.optMu.Unlock()
	if lv.modeState != nil {
		lv.modeState.CurrentModeId = acp.SessionModeId(value)
	}
}

// setCurrent 兜底更新某配置项的当前值：agent 在 set_config_option 的响应里
// 没回带全量 options 时，仅保 UI 一致性用。
func (lv *live) setCurrent(configID, value string) {
	lv.optMu.Lock()
	defer lv.optMu.Unlock()
	for _, o := range lv.opts {
		if o.Select != nil && string(o.Select.Id) == configID {
			o.Select.CurrentValue = acp.SessionConfigValueId(value)
		}
	}
}

// addSink 挂一个事件接收器（同一轮可以有多个：执行器 + 旁观者）。
//
// 重复挂同一个接收器是幂等的：集合按指针去重，busy 自愈重挂接收器
// （manager.go 里 Prompt 失败后重新发起的那次）不会把它算成两个。
func (lv *live) addSink(sink *turnSink) {
	if sink == nil {
		return
	}
	lv.sinkMu.Lock()
	if lv.sinks == nil {
		lv.sinks = map[*turnSink]struct{}{}
	}
	lv.sinks[sink] = struct{}{}
	lv.sinkMu.Unlock()
}

// takeSink 返回当前任一接收器（没有则 nil）。
//
// 保留它是为了 changes.go:827 的"这一轮在跑吗"判定：那里只关心有没有
// 接收器，不关心有几个。
func (lv *live) takeSink() *turnSink {
	lv.sinkMu.Lock()
	defer lv.sinkMu.Unlock()
	for s := range lv.sinks {
		return s
	}
	return nil
}

// takeSinks 返回当前全部接收器（扇出用）。
//
// 返回快照而不是持锁遍历：接收器的回调会去发事件、可能回调回管理器，
// 持锁调用容易锁倒挂。
func (lv *live) takeSinks() []*turnSink {
	lv.sinkMu.Lock()
	defer lv.sinkMu.Unlock()
	out := make([]*turnSink, 0, len(lv.sinks))
	for s := range lv.sinks {
		out = append(out, s)
	}
	return out
}

// finishSinks 收尾全部接收器并清空集合。
//
// 这是改成 fan-out 之后最容易漏的一步：以前只有一个接收器，Send 收尾时
// 调一次 sink.finish() 冲刷残余缓冲就够了；现在有多个接收器，**每一个**
// 都必须冲刷——否则某个客户端会漏掉最后一段文本（结尾文本还压在缓冲里，
// 没 flush 就随接收器一起被丢掉）。
func (lv *live) finishSinks() {
	for _, s := range lv.takeSinks() {
		s.finish()
	}
	lv.sinkMu.Lock()
	lv.sinks = nil
	lv.sinkMu.Unlock()
}

// procState 是一条 agent 连接（一个进程）与它承载的会话。复用键 = agent 名 + 主目录：
// 进程的工作目录、MCP/skill 表与登录态都是进程级的，而会话的 cwd 必须与进程一致，
// 所以不同目录的会话不能共用一个进程。
type procState struct {
	key    string
	proc   *agentProc
	idle   *time.Timer
	ready  bool // 至少一个会话已建立
	mu     sync.Mutex
	owners map[acp.SessionId]string // sessionId → threadID

	// 事件泵的暂停/恢复握手：一轮结束时要把"已入队但还没分发"的事件排空，
	// 否则 Prompt 返回后立刻摘接收器会丢掉结尾的文本/用量（实测会随机丢）。
	pause  chan struct{}
	ack    chan struct{}
	resume chan struct{}
}

func (ps *procState) setOwner(sid acp.SessionId, threadID string) {
	ps.mu.Lock()
	ps.owners[sid] = threadID
	ps.mu.Unlock()
}

func (ps *procState) owner(sid acp.SessionId) string {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return ps.owners[sid]
}

// onlyOwner 在连接上恰好只有一个会话时返回它；多于一个就无法可靠路由。
func (ps *procState) onlyOwner() string {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if len(ps.owners) != 1 {
		return ""
	}
	for _, tid := range ps.owners {
		return tid
	}
	return ""
}

// dropThread 摘掉某 thread 的会话归属，返回这条连接上还剩几个会话。
func (ps *procState) dropThread(threadID string) int {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	for sid, tid := range ps.owners {
		if tid == threadID {
			delete(ps.owners, sid)
		}
	}
	return len(ps.owners)
}

func procKey(agent, cwd string) string { return agent + "\x00" + cwd }

// boolPtrEqual 比较两个可选布尔：nil 与显式值不相等（配置里"没写"和"写了
// 跟随默认"在连接形状上可能不同），两边都有值时比值。
func boolPtrEqual(a, b *bool) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// oneSessionPerProcess 判定该 agent 是否每个会话独占一条连接。
// 显式配置 > 全局配置 > 实测名单。CodeBuddy 的 ACP 每条连接只有一个 prompt
// 渲染循环（activeRenderConnections 按 connectionId 去重，循环体串行 await），
// 同项目多会话挂在一条连接上时，第二个 prompt 只能排队到第一个 turn 跑完。
// 这类 agent 必须一会话一进程，否则「多开」等于「串行」。
func (m *Manager) oneSessionPerProcess(cfg config.AcpAgentConfig) bool {
	// 内置 Friday 是进程内桥，不存在"一条连接一条渲染循环"的串行问题，
	// 也不该为每个会话多占一个进程槽位。
	if cfg.Builtin {
		return false
	}
	if cfg.OneSessionPerProcess != nil {
		return *cfg.OneSessionPerProcess
	}
	if c := m.cfgFn(); c.OneSessionPerProcess != nil {
		return *c.OneSessionPerProcess
	}
	return agentTextContains(cfg, "codebuddy")
}

// procKeyFor 返回会话所属连接的复用键：默认按 agent+目录共享，需要独占的
// agent 再带上 threadID，一条连接只承载一个会话。顺带把「停止一个会话会强杀
// 整条连接」的连坐也解掉——独占模式下每条连接只有它自己。
func (m *Manager) procKeyFor(cfg config.AcpAgentConfig, cwd, threadID string) string {
	if m.oneSessionPerProcess(cfg) {
		return cfg.Name + "\x00" + cwd + "\x00" + threadID
	}
	return procKey(cfg.Name, cwd)
}

// Manager 管理全部工作区、thread 与存活进程。
type Manager struct {
	mu         sync.Mutex
	threads    map[string]*Thread
	order      []string
	workspaces map[string]*Workspace
	wsOrder    []string
	live       map[string]*live      // threadID → 会话与运行态
	procs      map[string]*procState // agent+cwd → 一条连接（承载多个会话）
	spawnMu    sync.Mutex            // 进程创建串行（同一 key 不并发拉两个）
	locks      map[string]*sync.Mutex
	// bus 是会话事件总线：一轮对话的增量/步骤/收尾都经它广播给所有订阅者
	// （桌面端 ⇄ 手机端各读各的那条流）。默认自带一条（见 NewManager），
	// 启动装配时用 SetBus 换成全局那一条，主会话与 ACP 才共用一个序号空间。
	bus *eventbus.Bus
	// seqs 记每条会话最近一次广播出去的事件序号：提交接口回给前端当
	// "我从哪一条之后开始收"的游标（契约 §2.1 的 seq）。
	seqs map[string]int64
	// projSeqs 记每条会话的**投影**覆盖到的事件序号（轮末落盘那一刻的最后一条
	// 广播）。客户端打开会话时按它续订：投影之后、订阅之前发生的事件由服务端重放
	// 补齐，否则「另一端正在跑的那一轮」的提问与已产出的回答会整段丢。
	// 只在内存里——事件总线本身也是内存态，进程一重启缓冲就没了。
	projSeqs map[string]int64
	// turnLog 记每条会话「正在跑的那一轮」已广播出去的事件（session key → 事件，
	// 从 user.message / turn.start 起到轮末收尾止）。轮次进行中打开或重连的
	// 客户端靠它补齐轮内已发生的内容：事件总线的环形缓冲只留 200 条，而一个
	// 长轮次（工具型 agent 跑十几分钟）能发出几百上千条事件，投影又要到轮末
	// 才落盘——只用缓冲补，中途加入的客户端永远补不齐（resync 循环）。
	// 这里的累积不受缓冲上限约束，轮末即清，内存峰值与单轮事件量同阶。
	turnLog map[string][]eventbus.Event
	// turnCancels 是在跑轮次的取消句柄（threadID → cancel）：内核关闭时
	// 统一中止，不留悬挂的 goroutine。
	turnCancels map[string]context.CancelFunc
	// queues 是每个会话的服务端 FIFO 队列（threadID → 队列）：同一时刻只跑
	// 一轮，后到的排队等着。两端看到的是同一条队列、同一份位次（见 queue.go）。
	queues map[string]*turnQueue
	// dispatching 标记该会话的队列执行器是否已起：起了就不再重复起，也表示
	// 这条会话还有排队项要处理。
	dispatching map[string]bool
	lastCfg     config.AcpConfig // Reload 的差异比较基准
	path        string           // acp-threads.json（工作区与会话同一份投影）
	// inflight 记「正在跑的那一轮」的现场（见 inflight.go）：轮中途进程退出，
	// 重启后据此把这一轮已发生的内容还原成一条「已中断」的正文，而不是凭空
	// 消失。轮末清掉。
	inflight *inflightStore
	cfgFn    func() config.AcpConfig
	// langFn 取 app 设置的回复语言（内置 agent 与外部 agent 共用同一个值）。
	// 未注入时按默认中文处理——语言规则永远要发，不能因为没装配就少一条。
	langFn   func() string
	approver *approval.Queue
	memory   *memory.WikiStore // 工作区项目记忆（可为 nil：不注入项目速览）
	// skills 是技能仓库（SetSkills 注入）：外部 agent 的技能正文随这一轮的问题
	// 带过去（见 skill.go）。nil 时不注入任何技能（技能层未启用）。
	skills *skill.Store
	// skillAuto 控制是否允许按消息内容自动匹配技能（对应配置 skills.autoTrigger）。
	// 显式点名（/skill 名）不受它影响。
	skillAuto bool
	// notifier 是系统提示桥（key 幂等，见 notification.Center.PostOnce）：只在
	// "人不在这一页上也得知道"的两个时刻用——审批卡入队、一轮结束。未注入时
	// 静默跳过（测试、或没装配通知中心的运行形态）。
	notifier func(key, text, threadID string)
	// checks 是验证面板的运行记录与取消句柄（内存态：进程重启后「在跑」无意义）。
	checks checkRegistry
	// gitOps 是 Git 面板写操作的记录与取消句柄（同 checks：内存态）。
	gitOps gitOpRegistry
	// warmAgents 记下哪些 agent 已经成功起过一次：npx 型命令只有第一次要联网装包，
	// 冷启动预算给一次就够，之后回落到常规握手值（见 handshakeBudget）。
	warmAgents map[string]bool

	// regFn 是工具注册表取用函数（SetRegistry 注入）：工具门面据此枚举与调用
	// Friday 的工具。nil 时门面不注入（mcpServers 保持空数组）。
	regFn func() *vxagent.Registry
	// guardFn 是工具门面执行前的权限判定（SetToolGuard 注入）：门面直接调
	// Tool.Call，绕过了框架的权限检查点，不注入就等于放开 deny 黑名单与审批。
	guardFn func(ctx context.Context, tool string, args map[string]any) (bool, string)
	// facade 是工具门面（facade.go）：惰性起监听，兜底白名单/鉴权开关变化时
	// 重建（逐会话的 token 白名单走 grant 表，不触发重建）。
	// facadeMu 只护这三个字段——不与 m.mu 混用，避免建会话路径上的锁倒挂。
	facadeMu       sync.Mutex
	facade         *Facade
	facadeFallback []string
	facadeAuthOff  bool

	// registryBase 官方目录数据的基目录（<数据目录>/acp）：registry-cache.json
	// 缓存与 agents/<id>/<version>/ binary 安装都在其下。空值或 registryOff=true
	// 表示只显示内置目录（基目录不可建或测试隔离）。fetchMu 串行化拉取与缓存写。
	registryBase string
	registryPath string
	registryOff  bool
	fetchMu      sync.Mutex

	// spawn 可被测试替换（fake agent 注入）。
	spawn func(cfg config.AcpAgentConfig, workspace string, handshake time.Duration,
		onPermission permissionHook, onExit func()) (*agentProc, error)
	// spawnBuiltin 是内置条目（config.BuiltinAgentName）的连接构造方式：同样可替换。
	spawnBuiltin func(cfg config.AcpAgentConfig, workspace string, handshake time.Duration,
		onPermission permissionHook, onExit func()) (*agentProc, error)
	// builtinBrain 是内置 Friday 的对话大脑（启动装配经 SetBuiltin 注入）。
	// 为 nil 时内置条目仍然出现在清单里，但拉起会给出明确错误——不静默退化成一台
	// 不存在的 agent。
	builtinBrain BuiltinRunner
}

// SetBuiltin 注入内置对话大脑：让工作区里的「friday」这一项真的能跑起来
// （见 builtin.go 的进程内 ACP 适配器）。没调用过就是「清单里有、点了会报错」。
func (m *Manager) SetBuiltin(brain BuiltinRunner) {
	m.mu.Lock()
	m.builtinBrain = brain
	m.mu.Unlock()
}

// ctor 按条目类型选连接构造方式：内置条目走进程内管道，其余拉子进程。
func (m *Manager) ctor(cfg config.AcpAgentConfig) func(config.AcpAgentConfig, string, time.Duration,
	permissionHook, func()) (*agentProc, error) {
	if cfg.Builtin {
		return m.spawnBuiltin
	}
	return m.spawn
}

// threadLock 返回该 thread 的串行锁（Send 全程持有，C3）。
func (m *Manager) threadLock(id string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	mu, ok := m.locks[id]
	if !ok {
		mu = &sync.Mutex{}
		m.locks[id] = mu
	}
	return mu
}

// ---------- thread CRUD ----------

// headStats 把逐轮 Entry 聚成会话头部的两个统计。平均输出速率用整轮 wall
// time（含工具调用与思考停顿），是"这轮活儿干得多快"的吞吐，不是模型的
// 纯生成速度；缓存命中率只算 agent 上报过缓存读的轮次，没报就是 0。
//
// 没上报用量的轮次（取消/报错最常见：agent 只回 stopReason，没有 usage）整轮
// 跳过，不能只把耗时计进分母——那样会把平均值稀释成 0，看起来像"统计时有时无"。
func headStats(msgs []Entry) (outRate, cacheHit float64) {
	var out, ms, read, denom int64
	for i := range msgs {
		e := &msgs[i]
		if e.Out == 0 && e.In == 0 && e.CacheRead == 0 && e.CacheWrite == 0 {
			continue
		}
		out += e.Out
		ms += e.Ms
		if e.CacheRead > 0 {
			read += e.CacheRead
			denom += e.CacheRead + e.CacheWrite + e.In
		}
	}
	if ms > 0 {
		outRate = float64(out) / (float64(ms) / 1000)
	}
	if denom > 0 {
		cacheHit = float64(read) / float64(denom)
	}
	return outRate, cacheHit
}

// lastTurnOf 从投影里取「最后一轮」的结果摘要。
//
// 为什么在响应副本上现算、不落新字段：投影里 assistant 的 Stopped 与随后的
// note 已经带着这一轮的全部事实（跑完/被停/失败原因），再存一份只会两边漂移。
// 列表行据此显示「失败 / 已停止」，不必把整段消息拉到客户端。
//
// At 兼作这一轮的身份：前端记住自己确认过的时刻，失败/停止的提示就保留到用户
// 真正打开会话为止（见 web/src/sessionStatus.js 的 seenTurn）。
func lastTurnOf(msgs []Entry) *TurnBrief {
	for i := len(msgs) - 1; i >= 0; i-- {
		e := msgs[i]
		if e.Role != "assistant" {
			continue
		}
		b := &TurnBrief{Status: e.Stopped, At: e.At}
		if b.Status == "" {
			b.Status = "end_turn"
		}
		// 失败原因写在紧随其后的 note 里（appendTurnLocked 的「本轮失败：…」）。
		// 只看到连续 note 为止：再往后就是下一轮的内容了。
		for j := i + 1; j < len(msgs); j++ {
			if msgs[j].Role != "note" {
				break
			}
			if strings.HasPrefix(msgs[j].Text, "本轮失败：") {
				b.Error = strings.TrimPrefix(msgs[j].Text, "本轮失败：")
			}
		}
		return b
	}
	return nil
}

// List 返回全部 thread（含动态计算的状态）。
func (m *Manager) List() []Thread {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Thread, 0, len(m.order))
	for _, id := range m.order {
		th := m.threads[id]
		if th == nil {
			continue
		}
		cp := *th
		cp.OutRate, cp.CacheHit = headStats(th.Messages)
		cp.LastTurn = lastTurnOf(th.Messages)
		cp.Messages = nil
		// Normalized：内置条目（friday）是代码注入的、不在 config.yaml 里，
		// 拿原始清单判存在会把每条内置会话都显示成「已失联」。
		if _, ok := m.cfgFn().Normalized().Agent(th.Agent); !ok {
			cp.State = StateOrphaned
		} else if cp.State == StateRunning && m.live[id] == nil {
			cp.State = StateIdle
		}
		out = append(out, cp)
	}
	// 列表顺序是「最近提问的在前」：ActiveAt 倒序，同一刻按 CreatedAt 倒序
	// （新建的会话更靠前）。旧投影缺 ActiveAt 时由 threadActiveAt 兜底，
	// 不会因为升级后老数据没有这个字段就全部沉底。
	sort.SliceStable(out, func(i, j int) bool {
		ai, aj := threadActiveAt(&out[i]), threadActiveAt(&out[j])
		if !ai.Equal(aj) {
			return ai.After(aj)
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out
}

// threadActiveAt 返回排序与展示用的「活跃时间」：用户最近一次提问的时刻。
// 老投影没有 ActiveAt 时退回 UpdatedAt（末轮落盘），再退回 CreatedAt——
// 缺失字段不该被当成「从未活跃」。
func threadActiveAt(th *Thread) time.Time {
	if th.ActiveAt != nil && !th.ActiveAt.IsZero() {
		return *th.ActiveAt
	}
	if !th.UpdatedAt.IsZero() {
		return th.UpdatedAt
	}
	return th.CreatedAt
}

// Get 返回单个 thread（含消息）。
func (m *Manager) Get(id string) (Thread, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	th, ok := m.threads[id]
	if !ok {
		return Thread{}, false
	}
	cp := *th
	cp.Messages = append([]Entry{}, th.Messages...)
	cp.OutRate, cp.CacheHit = headStats(th.Messages)
	cp.LastTurn = lastTurnOf(th.Messages)
	if _, ok := m.cfgFn().Normalized().Agent(th.Agent); !ok {
		cp.State = StateOrphaned
	}
	return cp, true
}

// ThreadOrigin 给审批卡补上来源会话：前端靠 threadId 判断"这张卡是不是我
// 正在看的会话"，不是的话收进右上角提示、点击跳过来再处理。
func (m *Manager) ThreadOrigin(threadID, agentName string) approval.Origin {
	o := approval.Origin{Source: approval.SourceACP, ThreadID: threadID, Agent: agentName}
	if th, ok := m.Get(threadID); ok {
		o.ThreadTitle = th.Title
		if o.Agent == "" {
			o.Agent = th.Agent
		}
	}
	return o
}

// OriginForSessionKey 把内置会话在 SessionPool 里的 key（acp-<会话 id>）还原成
// 它所属的工作区会话。审批队列不认识 ACP，装配时把 ctx 里的会话 key 交给这里
// 反查，内置 Friday 在工作区里的审批卡才不会被误当成主对话的卡。
func (m *Manager) OriginForSessionKey(key string) (approval.Origin, bool) {
	key = strings.TrimSpace(key)
	if !strings.HasPrefix(key, builtinKeyPrefix) {
		return approval.Origin{}, false
	}
	sid := strings.TrimPrefix(key, builtinKeyPrefix)
	if sid == "" {
		return approval.Origin{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, th := range m.threads {
		if th.SessionID == sid {
			return approval.Origin{Source: approval.SourceACP, ThreadID: th.ID,
				ThreadTitle: th.Title, Agent: th.Agent}, true
		}
	}
	return approval.Origin{}, false
}

// sessionsBaseDirFn 可被测试替换：没选目录时，临时工作区目录的父目录。
var sessionsBaseDirFn = defaultSessionsDir

// defaultSessionsDir 返回 <数据目录>/acp-sessions——与 acp/ 同族的专用目录，
// 专门存放「没选目录就开聊」的临时会话（内核 chdir 到数据目录后按相对路径使用）。
func defaultSessionsDir() (string, error) {
	return "acp-sessions", nil
}

// CreateSession 在工作区里新建一个会话（D1 的纪律仍在：会话与 agent、主目录在此刻
// 绑定，之后不可切换——换目录/换 agent = 再建一个会话）。cwd 留空用工作区的主目录
// （第一个目录），指定了就必须是工作区里的某个目录。
func (m *Manager) CreateSession(agentName, workspaceID, cwd, title string) (Thread, error) {
	c := m.cfgFn().Normalized()
	if !c.Enabled {
		return Thread{}, errors.New("智能体功能未开启（设置 → 智能体）")
	}
	agentCfg, ok := c.Agent(agentName)
	if !ok {
		return Thread{}, fmt.Errorf("没有叫 %q 的智能体（可在设置 → 智能体里添加）", agentName)
	}
	m.mu.Lock()
	ws := m.workspaces[workspaceID]
	var dirs []string
	if ws != nil {
		dirs = append([]string{}, ws.Dirs...)
	}
	m.mu.Unlock()
	if ws == nil {
		return Thread{}, fmt.Errorf("未找到工作区 %s（先在工作区列表里新建一个）", workspaceID)
	}
	want := strings.TrimSpace(cwd)
	if want == "" {
		want = dirs[0]
	} else if !containsStr(dirs, want) {
		abs, err := resolveDir(want, "")
		if err != nil {
			return Thread{}, err
		}
		if !containsStr(dirs, abs) {
			return Thread{}, fmt.Errorf("目录 %s 不在该工作区里（先用「添加目录」把它加进来）", abs)
		}
		want = abs
	}
	th := &Thread{
		ID:          randHex(8),
		WorkspaceID: ws.ID,
		Agent:       agentCfg.Name,
		Cwd:         want,
		Title:       strings.TrimSpace(title),
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
		State:       StateIdle,
		// 新会话直接沿用上次用这台 agent 时的选择（模型/思考强度等），建完就能开工，
		// 不必每条新会话重新点一遍 chips。会话建立时按这份记录重放，见 reapplyChoices。
		CapChoices: m.inheritChoices(agentCfg.Name, ws),
	}
	m.mu.Lock()
	m.threads[th.ID] = th
	m.order = append(m.order, th.ID)
	ws.UpdatedAt = time.Now()
	err := m.saveLocked()
	m.mu.Unlock()
	if err != nil {
		log.Printf("[智能体] thread 落盘失败: %v", err)
	}
	log.Printf("[智能体] 新建会话 %s（工作区=%s，agent=%s，主目录=%s）", th.ID, ws.Name, th.Agent, th.Cwd)
	return *th, nil
}

// SetThreadMeeting 把会话标记为某场会议的席位（meetingID 为空则取消标记）。
// 会议室用它把参会者/裁判会话与普通工作区会话区分开：列表不露出、轮前不拍快照、
// 权限请求直接拒绝（会议无人值守，不能等审批卡）。
func (m *Manager) SetThreadMeeting(id, meetingID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	th := m.threads[id]
	if th == nil {
		return fmt.Errorf("未找到 thread %s", id)
	}
	if th.MeetingID == meetingID {
		return nil
	}
	th.MeetingID = meetingID
	th.UpdatedAt = time.Now()
	if err := m.saveLocked(); err != nil {
		log.Printf("[智能体] 会议席位标记落盘失败: %v", err)
	}
	return nil
}

// inheritChoices 给新会话播种"上次用这台 agent 时的选择"：拿最近一条用过该 agent、
// 且手动选过能力的会话（按 updatedAt 最新）那份 capChoices 抄一份。这份记录本来就
// 存在投影里（每条会话自己那份），以前只是新建时给的是空表，于是每条新会话都要
// 重新点一遍模型和思考强度。
//
// 审批模式只有一个例外：工作区定成「只读」时不继承。只读是"这个工作区不改东西"的
// 明确意图，把上次用的「全自动」静默带进新会话等于替用户撤了这道设置；而「每次都问」
// 「自动」谈的是打扰程度，不是安全边界，那种工作区里沿用手选的档就是用户要的效果。
// 抄来的取值若这版 agent 不认，重放时照旧逐项跳过，不会把会话建不起来。
func (m *Manager) inheritChoices(agent string, ws *Workspace) map[string]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var best *Thread
	for _, id := range m.order {
		th := m.threads[id]
		if th == nil || th.Agent != agent || len(th.CapChoices) == 0 {
			continue
		}
		if best == nil || th.UpdatedAt.After(best.UpdatedAt) {
			best = th
		}
	}
	if best == nil {
		return nil
	}
	readOnly := NormalizeWorkspacePolicy(ws.Policy) == WorkspacePolicyReadOnly
	out := make(map[string]string, len(best.CapChoices))
	for k, v := range best.CapChoices {
		if k == CapKindApprovalMode && readOnly {
			continue
		}
		out[k] = v
	}
	if len(out) == 0 {
		return nil
	}
	log.Printf("[智能体] 新会话沿用 %s 上次的选择（来自会话 %s）", agent, best.ID)
	return out
}

// handoffSummary 从会话投影整理交接摘要。只使用 Friday 看得见的消息（用户原话、
// agent 最终回答与系统备注），不做模型调用；标注“可能遗漏 agent 未上报的细节”。
func handoffSummary(msgs []Entry) string {
	const maxEntries = 12
	const maxTotal = 4000
	start := len(msgs) - maxEntries
	if start < 0 {
		start = 0
	}
	var b strings.Builder
	b.WriteString("以下是上一个会话的交接摘要（由 Friday 从可见时间线整理，agent 未上报的细节可能遗漏）。请在此基础上继续，不要假设未列出的细节。\n")
	for _, e := range msgs[start:] {
		text := strings.TrimSpace(e.Text)
		if text == "" {
			continue
		}
		switch e.Role {
		case "user":
			b.WriteString("\n用户：" + truncateRunes(text, 500))
		case "assistant":
			b.WriteString("\nagent：" + truncateRunes(text, 800))
		case "note":
			b.WriteString("\n备注：" + truncateRunes(text, 300))
		}
	}
	out := b.String()
	if len([]rune(out)) > maxTotal {
		out = truncateRunes(out, maxTotal)
	}
	return out
}

// RenameThread 改会话标题：手动标题优先于首条消息派生。留空 = 回到自动
// （下一轮对话时若标题仍为空，会按那时的消息重新派生）。
func (m *Manager) RenameThread(id, title string) (Thread, error) {
	title = strings.Join(strings.Fields(strings.TrimSpace(title)), " ")
	title = truncateRunes(title, 60)
	m.mu.Lock()
	defer m.mu.Unlock()
	th := m.threads[id]
	if th == nil {
		return Thread{}, fmt.Errorf("未找到会话 %s", id)
	}
	th.Title = title
	th.UpdatedAt = time.Now()
	if err := m.saveLocked(); err != nil {
		log.Printf("[智能体] 会话改名落盘失败: %v", err)
	}
	cp := *th
	cp.Messages = append([]Entry{}, th.Messages...)
	return cp, nil
}

// Delete 删除会话：摘掉它在这条连接上的 session 归属并移除记录（含投影）。
// 进程是共享的（M-6），只有删到这条连接上最后一个会话时才回收进程。
func (m *Manager) Delete(id string) bool {
	m.mu.Lock()
	th, ok := m.threads[id]
	if !ok {
		m.mu.Unlock()
		return false
	}
	delete(m.threads, id)
	for i, v := range m.order {
		if v == id {
			m.order = append(m.order[:i], m.order[i+1:]...)
			break
		}
	}
	delete(m.locks, id)
	lv := m.live[id]
	delete(m.live, id)
	var ps *procState
	empty := true
	if lv != nil && lv.ps != nil {
		ps = lv.ps
		empty = ps.dropThread(id) == 0
	}
	_ = m.saveLocked()
	m.mu.Unlock()
	if ps != nil && empty {
		m.killProc(ps.key, "最后一个会话已删除")
	}
	// 内置会话的模型上下文在 SessionPool 里另有一份（按会话 key 落盘）。删掉这条会话
	// 就把它一起清掉，否则 acp-<id> 那份历史会留在数据目录里没人再列得出它。
	// 放在 m.mu 之外调用：Brain.Reset 要拿会话锁，别在管理器锁里等它。
	if th.Agent == config.BuiltinAgentName && m.builtinBrain != nil && th.SessionID != "" {
		if err := m.builtinBrain.Reset(builtinSessionKey(th.SessionID)); err != nil {
			log.Printf("[智能体] 内置会话 %s 的上下文清理失败: %v", id, err)
		}
	}
	if base := m.snapshotBase(); base != "" {
		_ = os.RemoveAll(filepath.Join(base, id))
	}
	// 会话记录跟着会话走：一条会话一份，删会话就删它的记录。
	deleteSessionRecord(th.Cwd, id)
	log.Printf("[智能体] 已删除会话 %s（agent=%s）", id, th.Agent)
	return true
}

// NewManager 创建管理器：加载工作区与 thread 投影（重启后 running 转 interrupted，
// D3），并把 261029 之前「thread 直接带目录」的投影迁成「工作区（1 个目录）+ 会话」。
// cfgFn 提供运行时配置快照；approver 为全局审批队列（可为 nil：权限请求自动允许）。
func NewManager(cfgFn func() config.AcpConfig, approver *approval.Queue, path string) *Manager {
	m := &Manager{
		threads:     map[string]*Thread{},
		workspaces:  map[string]*Workspace{},
		live:        map[string]*live{},
		procs:       map[string]*procState{},
		locks:       map[string]*sync.Mutex{},
		seqs:        map[string]int64{},
		projSeqs:    map[string]int64{},
		turnLog:     map[string][]eventbus.Event{},
		turnCancels: map[string]context.CancelFunc{},
		queues:      map[string]*turnQueue{},
		dispatching: map[string]bool{},
		path:        path,
		cfgFn:       cfgFn,
		approver:    approver,
		inflight:    newInflightStore(path),
	}
	// 自带一条事件总线：没装配全局总线时，ACP 侧的事件仍然有地方去
	// （订阅端点照常工作）。启动装配时用 SetBus 换成全局那一条，
	// 主会话与 ACP 才共用同一个序号空间（前端一条连接收全部）。
	m.bus = eventbus.New(0, 0)
	if base, err := acpBaseDirFn(); err == nil {
		m.registryBase = base
		m.registryPath = filepath.Join(base, "registry-cache.json")
	} else {
		m.registryOff = true // 无 HOME 环境只保留内置目录
	}
	m.spawn = spawnAgent
	m.spawnBuiltin = m.startBuiltin
	m.lastCfg = cfgFn().Normalized()
	if file, err := loadThreads(path); err != nil {
		log.Printf("[智能体] %v（原文件已保留，本次运行不加载历史 thread）", err)
	} else {
		migrated := 0
		for _, ws := range file.Workspaces {
			if ws == nil || ws.ID == "" || len(ws.Dirs) == 0 {
				continue
			}
			m.workspaces[ws.ID] = ws
			m.wsOrder = append(m.wsOrder, ws.ID)
		}
		for _, th := range file.Threads {
			if th == nil || th.ID == "" {
				continue
			}
			// "queued" 是旧版本（有并发上限时）可能落盘的排队态，现在不再产生，
			// 读到就按中断收掉，避免留成僵尸状态。
			if th.State == StateRunning || th.State == "queued" {
				th.State = StateInterrupted // 重启不恢复执行，历史仍可见
			}
			// 旧投影：会话自己带目录、没有归属 → 同目录的旧 thread 收进同一个工作区
			if th.WorkspaceID == "" || m.workspaces[th.WorkspaceID] == nil {
				if th.Cwd == "" {
					log.Printf("[智能体] thread %s 没有目录也没有工作区，跳过", th.ID)
					continue
				}
				ws := m.workspaceForDirLocked(th.Cwd)
				th.WorkspaceID = ws.ID
				migrated++
			}
			m.threads[th.ID] = th
			m.order = append(m.order, th.ID)
		}
		if migrated > 0 {
			m.mu.Lock()
			err := m.saveLocked()
			m.mu.Unlock()
			if err != nil {
				log.Printf("[智能体] 工作区迁移结果落盘失败: %v", err)
			}
			log.Printf("[智能体] 已把 %d 个旧对话归入工作区（%s）", migrated, path)
		}
		if n := len(m.order); n > 0 {
			log.Printf("[智能体] 已加载 %d 个会话、%d 个工作区（%s）", n, len(m.wsOrder), path)
		}
	}
	// 投影加载完再收尾会话记录：会话已删而记录还在的（旧版本或删在半路）当孤儿清掉。
	m.pruneSessionRecords()
	// 还原「上次跑一半被进程退出带走的那一轮」：见 restoreInflight。
	m.restoreInflight()
	return m
}

// ---------- 进程生命周期（一 agent+目录 一进程，承载多个会话） ----------

// procOf 返回 key 对应的存活进程（没有或已退出返回 nil）。
func (m *Manager) procOf(key string) *procState {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ps := m.procs[key]; ps != nil && ps.proc.alive() {
		return ps
	}
	return nil
}

// liveOf 返回某 thread 当前的会话记录。
func (m *Manager) liveOf(threadID string) *live {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.live[threadID]
}

// ensureProcess 保证该 thread 需要的（agent+目录）进程在场：先取并发槽位
// （满了先在时间线上说一声再等），再 spawn + initialize。
func (m *Manager) ensureProcess(ctx context.Context, th *Thread, agentCfg config.AcpAgentConfig, hooks TurnHooks) (*procState, error) {
	key := m.procKeyFor(agentCfg, th.Cwd, th.ID)
	if ps := m.procOf(key); ps != nil {
		m.touchProc(key)
		return ps, nil
	}
	m.spawnMu.Lock()
	defer m.spawnMu.Unlock()
	if ps := m.procOf(key); ps != nil { // 双检：等锁期间别人可能已经拉起
		m.touchProc(key)
		return ps, nil
	}
	hooks.status("正在启动 agent " + agentCfg.Name + "…")
	handshake := m.handshakeBudget(agentCfg)
	proc, err := m.ctor(agentCfg)(agentCfg, th.Cwd, handshake,
		m.permissionHookFor(key, agentCfg.Name),
		func() { m.onProcExit(key) })
	if err != nil {
		return nil, err
	}
	// 提问通道在 initialize 之后、任何 session 建立之前装配：CodeBuddy 的
	// 扩展方法与 MiniMax 的 elicitation 都按 sessionId 路由回 thread。
	proc.setInteractionHooks(
		m.elicitationHookFor(key, agentCfg.Name),
		m.extensionHookFor(key, agentCfg.Name),
	)
	m.markWarm(agentCfg.Name)
	ps := &procState{key: key, proc: proc, owners: map[acp.SessionId]string{},
		pause: make(chan struct{}, 1), ack: make(chan struct{}, 1), resume: make(chan struct{}, 1)}
	m.mu.Lock()
	m.procs[key] = ps
	m.mu.Unlock()
	go m.pumpProc(ps)
	// 拉起时就武装空闲回收：选中线程拉能力清单会建会话但未必发消息（4a43629），
	// 计时只在轮次结束武装的话，这类进程永远不被回收，把并发槽位白占到底。
	// 这里不享受 5 秒让位（建会话中途被掐），给完整 IdleKillSeconds。
	m.armIdle(key)
	return ps, nil
}

// coldStartLauncher 判断启动命令是不是包管理器拉起器（只看 basename，绝对路径也算）。
// 表下沉在 config.IsPackageLauncher：同一张表还服务于 spawn 时的 npm_config_cache
// 注入（proc.go，包缓存收进数据目录），单一判定来源。
func coldStartLauncher(command string) bool {
	return config.IsPackageLauncher(command)
}

// handshakeBudget 决定这次 initialize 给多久。
//
// 包管理器型命令（npx 等）**每次都按冷启动预算给**：这类命令每次启动都要重新
// 解析/校验包，实测 codex 走 npx 稳定 30~38s（直接 node 跑 adapter 只要 6s），
// "成功起过一次就算热"的假设对它们不成立——261110 实测：重启后第一条会话
// 拿到 90s 冷启动预算能起来，之后按 10s 常规值就全超时（日志里连着一串
// "握手超时（agent 无响应）"）。其余命令保持"热了就回落"。
func (m *Manager) handshakeBudget(agentCfg config.AcpAgentConfig) time.Duration {
	c := m.cfgFn().Normalized()
	base := time.Duration(c.HandshakeSeconds(agentCfg)) * time.Second
	cold := time.Duration(config.AcpColdStartHandshakeSeconds) * time.Second
	if !coldStartLauncher(agentCfg.Command) || cold <= base {
		return base
	}
	return cold
}

// dialBudget 是"从零把一条会话拉起来"的总预算：握手（含冷启动）+ 建会话 + 排队余量。
// Options/Capabilities 这类 UI 触发的一次性拉起用它，别拿 10s 握手值去判"能力拿不到"。
func (m *Manager) dialBudget(agentCfg config.AcpAgentConfig) time.Duration {
	c := m.cfgFn().Normalized()
	return m.handshakeBudget(agentCfg) +
		time.Duration(c.SessionSeconds(agentCfg))*time.Second + 30*time.Second
}

func (m *Manager) markWarm(name string) {
	m.mu.Lock()
	if m.warmAgents == nil {
		m.warmAgents = map[string]bool{}
	}
	m.warmAgents[name] = true
	m.mu.Unlock()
}

func (m *Manager) setThreadState(th *Thread, state string) {
	m.mu.Lock()
	th.State = state
	m.mu.Unlock()
}

// permissionHookFor 把权限请求按 sessionId 路由回它所属 thread 的审批卡：
// 一条连接上可能同时挂着多个会话，不能像一进程一会话时那样固定绑一个 thread。
func (m *Manager) permissionHookFor(key, agentName string) permissionHook {
	return func(ctx context.Context, r acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
		var thID string
		if ps := m.procOf(key); ps != nil {
			thID = ps.owner(r.SessionId)
		}
		if thID == "" {
			log.Printf("[智能体] %s 的权限请求找不到所属会话，按拒绝处理", agentName)
			return respondPermission(r, false), nil
		}
		return m.handlePermission(thID, agentName)(ctx, r)
	}
}

// pumpProc 是每个进程一条常驻事件泵（C6：SDK 的入站队列是单 goroutine，
// 读通道必须持续进行，否则会拖死整条连接）。事件按 sessionId 分发给对应会话
// 进行中的那一轮，同时刷新该会话的能力缓存；没有轮次接收的事件（重放、迟到
// 通知）直接丢弃。
func (m *Manager) pumpProc(ps *procState) {
	for {
		select {
		case <-ps.pause: // 某轮收尾要排空队列：先停读，等它处理完再继续
			ps.ack <- struct{}{}
			<-ps.resume
		case ev, ok := <-ps.proc.events:
			if !ok {
				return
			}
			m.routeEvent(ps, ev)
		}
	}
}

// routeEvent 把一条事件送到它所属会话：刷新该会话的能力缓存，再交给进行中的
// 那一轮；没有轮次在跑就丢弃（重放、迟到通知）。
func (m *Manager) routeEvent(ps *procState, ev acp.SessionNotification) {
	thID := ps.owner(ev.SessionId)
	if thID == "" {
		return
	}
	lv := m.liveOf(thID)
	if lv == nil {
		return
	}
	// CodeBuddy 的 AskUserQuestion 在工具授权通过后，会再发一条
	// session_info_update（_meta 里带 interruptionRequest）承载真正的问题；
	// 这条要异步出卡并回 resolveInterruption，不能交给时间线聚合器丢掉。
	if info := ev.Update.SessionInfoUpdate; info != nil {
		if ir := codeBuddyInterruptionFrom(info.Meta); ir != nil {
			go m.handleCodeBuddyInterruption(ps, ev.SessionId, thID, ir)
			return
		}
	}
	if ev.Update.ConfigOptionUpdate != nil {
		lv.setOptions(ev.Update.ConfigOptionUpdate.ConfigOptions)
	}
	if ev.Update.CurrentModeUpdate != nil {
		lv.setCurrentMode(string(ev.Update.CurrentModeUpdate.CurrentModeId))
	}
	// 向**全部**接收器扇出：多端旁观同一轮时，每端都要看到同样的增量
	// （单值接收器的时代只有发起端看得到，docs/MULTI-DEVICE-SYNC.md §3.4）。
	sinks := lv.takeSinks()
	if len(sinks) == 0 {
		// 轮已收尾（接收器在轮末清空）：minimax-code 0.8.4 的 usage_update 在
		// prompt 返回后才由 session.finish 异步补发，轮末落盘已经发生——把迟到
		// 的水位并进投影并落盘（只认 usage_update，其余迟到事件丢弃，时间线已
		// 收尾）。合理性检查：used > size 说明这条上报是「累计消耗」语义而非
		// 「当前占用」（0.8.4 的 getSessionUsage 就是累计），并进投影只会产出
		// 242% 这种荒谬值——丢弃，宁可缺席也不猜。
		if u := ev.Update.UsageUpdate; u != nil && u.Size > 0 && u.Used > 0 && u.Used <= u.Size {
			m.mu.Lock()
			if th := m.threads[thID]; th != nil {
				th.ContextUsed = u.Used
				th.ContextSize = u.Size
				if u.Cost != nil {
					th.ContextCost = u.Cost.Amount
				}
				if serr := m.saveLocked(); serr != nil {
					log.Printf("[智能体] 迟到水位落盘失败: %v", serr)
				}
			}
			m.mu.Unlock()
		}
		return
	}
	for _, sink := range sinks {
		sink.handle(ev)
	}
}

// contextLimitFor 从模型元数据里找上下文窗口大小。ACP 没有标准字段（SessionModelInfo
// 只有 id/name/description/_meta），实测 minimax-code 0.8.4 把它放在
// models.availableModels[]._meta["minimax-code/model"].contextLimit（按模型区分）。
// 按常见键名递归查找，找不到返回 0（调用方据此不显示水位，不猜）。
func contextLimitFor(ms *acp.SessionModelState) int {
	if ms == nil {
		return 0
	}
	for _, mm := range ms.AvailableModels {
		if mm.Id != ms.CurrentModelId {
			continue
		}
		if n := contextLimitFromMeta(mm.Meta); n > 0 {
			return n
		}
	}
	return 0
}

// contextLimitFromMeta 递归找元数据里的窗口键（各家命名不同，数值可能是 float64）。
func contextLimitFromMeta(meta map[string]any) int {
	for _, key := range []string{"contextLimit", "contextWindow", "contextWindowTokens"} {
		if v, ok := meta[key]; ok {
			switch n := v.(type) {
			case float64:
				if n > 0 {
					return int(n)
				}
			case int:
				if n > 0 {
					return n
				}
			}
		}
	}
	for _, v := range meta {
		if child, ok := v.(map[string]any); ok {
			if n := contextLimitFromMeta(child); n > 0 {
				return n
			}
		}
	}
	return 0
}

// settleTurn 是轮次收尾的"结界"：让事件泵暂停，把已经入队、还没分发的本轮事件
// 全部处理掉，然后收尾全部接收器并恢复泵。Prompt 返回只保证通知已入队（watermark），
// 不保证我们的泵已经分发——少了这一步，结尾的文本与用量会随机丢失。
//
// fan-out 之后这里多了一条纪律：接收器是**多个**，必须**每一个**都收尾
// （finishSinks 会逐个冲刷残余缓冲）。以前"只有一个 sink"本身就是收尾的
// 保证——文本只可能丢在一个地方；现在如果只收尾其中一个，另一个客户端就会
// 漏掉最后一段文本（docs/MULTI-DEVICE-SYNC.md §5 风险 4）。
func (m *Manager) settleTurn(lv *live) {
	ps := lv.ps
	ps.pause <- struct{}{}
	<-ps.ack
	for {
		select {
		case ev, ok := <-ps.proc.events:
			if !ok {
				lv.finishSinks()
				ps.resume <- struct{}{}
				return
			}
			m.routeEvent(ps, ev)
		default:
			lv.finishSinks()
			ps.resume <- struct{}{}
			return
		}
	}
}

// stopIdle 停掉一条连接的空闲回收计时。ps.idle 由 ps.mu 保护（armIdle 在别的
// goroutine 上写它），不加锁读会撞 -race。
func stopIdle(ps *procState) {
	ps.mu.Lock()
	if ps.idle != nil {
		ps.idle.Stop()
		ps.idle = nil
	}
	ps.mu.Unlock()
}

// releaseProc 杀进程、归还槽位，并清掉挂在这条连接上的会话记录。
func (m *Manager) releaseProc(ps *procState, reason string) {
	stopIdle(ps)
	m.mu.Lock()
	for thID, lv := range m.live {
		if lv.ps == ps {
			if lv.stopTimer != nil {
				lv.stopTimer.Stop()
			}
			delete(m.live, thID)
		}
	}
	delete(m.procs, ps.key)
	m.mu.Unlock()
	ps.proc.kill()
	log.Printf("[智能体] %s 进程已回收（%s）", ps.proc.agent, reason)
}

// onProcExit 进程自己退出（崩溃）时清理连接与会话记录。
func (m *Manager) onProcExit(key string) {
	m.mu.Lock()
	ps := m.procs[key]
	// 只有登记在册的这条连接真的死了才清理：旧进程退出的回调可能比新进程
	// 注册得慢（重试要重建连接，而 agent+目录 是同一个 key），这时清理会把
	// 刚拉起来的新连接一起带走——它的会话从此收不到任何事件。
	if ps != nil && !ps.proc.alive() {
		for thID, lv := range m.live {
			if lv.ps == ps {
				delete(m.live, thID)
			}
		}
		delete(m.procs, key)
	}
	m.mu.Unlock()
	if ps != nil {
		stopIdle(ps)
		log.Printf("[智能体] %s 进程已退出", ps.proc.agent)
	}
}

// killProc 主动回收一条连接（空闲回收 / 配置变更 / 建会话失败）。
func (m *Manager) killProc(key, reason string) {
	m.mu.Lock()
	ps := m.procs[key]
	m.mu.Unlock()
	if ps != nil {
		m.releaseProc(ps, reason)
	}
}

// killLive 回收某 thread 所在的那条连接（同一条连接上的其它会话会一起回收，
// 下次使用按 session/load 重接——比如本轮超时/客户端断开后的强杀）。
func (m *Manager) killLive(threadID, reason string) {
	lv := m.liveOf(threadID)
	if lv == nil || lv.ps == nil {
		return
	}
	m.killProc(lv.ps.key, reason)
}

// touchProc 停掉空闲回收计时：进程正在被用（建会话 / 一轮对话前后）。
func (m *Manager) touchProc(key string) {
	m.mu.Lock()
	ps := m.procs[key]
	m.mu.Unlock()
	if ps == nil {
		return
	}
	ps.mu.Lock()
	if ps.idle != nil {
		ps.idle.Stop()
		ps.idle = nil
	}
	ps.mu.Unlock()
}

// armIdle 武装空闲回收计时（以连接为单位：整条连接都没活了才回收）。
func (m *Manager) armIdle(key string) {
	idle := time.Duration(m.cfgFn().Normalized().IdleKillSeconds) * time.Second
	if idle <= 0 {
		return
	}
	m.mu.Lock()
	ps := m.procs[key]
	m.mu.Unlock()
	if ps == nil {
		return
	}
	ps.mu.Lock()
	if ps.idle != nil {
		ps.idle.Stop()
	}
	ps.idle = time.AfterFunc(idle, func() { m.killIdle(key, ps) })
	ps.mu.Unlock()
}

// killIdle 处理空闲计时到点：只有「还是当初武装计时的那条连接」且「没有正在
// 跑的轮次」才真正回收。
//
// 认身份是为了防旧计时器误杀：计时器按 key 回调，而旧连接留下的计时器到期时
// 按 key 查到的是后来重建的那条进程——不校验就会把一条刚拉起、正在干活的进程
// 杀掉（用户看到的是「agent 突然自己没了」）。
//
// 看轮次是因为 Options/Capabilities 也会武装计时器（见 ensureProc 的收尾），
// 而会话里那一轮可能正跑着（外部 agent 一轮几十分钟很正常）。空转的计时器到点
// 就杀，投影像还没落盘的这一轮就永远停在 running、会话只剩半截（261207 现场：
// 12:08 拉能力清单武装计时器，12:14 一轮开跑，12:18 到点把正在跑的进程回收，
// 这一轮从此没有收尾日志）。
func (m *Manager) killIdle(key string, ps *procState) {
	m.mu.Lock()
	cur := m.procs[key]
	busy := false
	if cur == ps {
		for _, lv := range m.live {
			if lv.ps == ps && lv.turnID != "" {
				busy = true
				break
			}
		}
	}
	m.mu.Unlock()
	if cur != ps {
		return // 计时器属于已被替换/回收的连接：不能拿它杀现在这条
	}
	if busy {
		// 轮次还没收尾：轮末会重新武装，这里先续上，别让回收从此停摆。
		m.armIdle(key)
		return
	}
	m.killProc(key, "空闲回收")
}

// ensureLive 保证该 thread 有进程与会话，返回会话记录与是否发生了降级。
func (m *Manager) ensureLive(ctx context.Context, th *Thread, agentCfg config.AcpAgentConfig, hooks TurnHooks) (*live, bool, error) {
	if lv := m.liveOf(th.ID); lv != nil && lv.proc != nil && lv.proc.alive() {
		m.touchProc(lv.ps.key)
		return lv, false, nil
	}
	ps, err := m.ensureProcess(ctx, th, agentCfg, hooks)
	if err != nil {
		return nil, false, err
	}
	lv := &live{ps: ps, proc: ps.proc}
	sid, degraded, err := m.ensureSession(ps, th, lv, agentCfg, hooks)
	if err != nil {
		// 会话建不起来：这条连接上可能一个会话都没有，回收进程免得白占槽位
		if ps.dropThread(th.ID) == 0 {
			m.killProc(ps.key, "会话建立失败")
		}
		return nil, false, err
	}
	lv.sessionID = acp.SessionId(sid)
	ps.mu.Lock()
	ps.ready = true
	ps.mu.Unlock()
	m.mu.Lock()
	m.live[th.ID] = lv
	// 会话 id 与降级标记写回投影：重开时靠它 session/load、Stop 也按它取消
	th.SessionID = sid
	th.Degraded = degraded
	if degraded {
		// 会话是重开的新会话：旧上下文已丢，旧水位不再适用（等 agent 下次自报）
		th.ContextUsed, th.ContextSize, th.ContextCost = 0, 0, 0
		th.TurnUsage = nil
	}
	if serr := m.saveLocked(); serr != nil {
		log.Printf("[智能体] 投影落盘失败: %v", serr)
	}
	m.mu.Unlock()
	m.touchProc(ps.key)
	return lv, degraded, nil
}

// ensureSession 保证该会话在连接里有可用的 ACP session：优先 session/resume
// （只恢复状态、不重放历史），其次 session/load（N2：协议要求 agent 全量重放
// 对话；重放事件此时没有接收轮次，由事件泵丢弃），都不可用或失败则新开并报告
// 降级。
//
// 为什么 resume 要排在 load 前面：load 的重放是一大串 session/update，历史越长
// 越多。mcode 0.8.x 实测一次 load 回放 2488 条/1.7s，而 ACP SDK 的通知队列硬上限
// 1024，溢出就直接断开连接（`peer disconnected before response`），于是「打开
// 会话」永远失败。resume 的报文只有个位数，天然避开这个瓶颈。
func (m *Manager) ensureSession(ps *procState, th *Thread, lv *live, agentCfg config.AcpAgentConfig, hooks TurnHooks) (string, bool, error) {
	proc := ps.proc
	// 建会话单独给预算：skill 表大的 agent（opencode 1.18 实测光列命令就 9.3s）
	// 在握手的 10s 里连会话都建不出来，报出来像"agent 坏了"，其实是预算太小（V-2）。
	c := m.cfgFn().Normalized()
	budget := time.Duration(c.SessionSeconds(agentCfg)) * time.Second
	// 扩展根 = 工作区里除主目录以外的目录；只在 agent 声明吃这个字段时下发。
	extra := m.extraDirsFor(proc, th)
	if th.SessionID != "" && !agentCfg.DegradeResume {
		if proc.resumeSession {
			hooks.status("正在恢复上次会话…")
			rctx, rcancel := context.WithTimeout(context.Background(), budget)
			rres, err := proc.conn.ResumeSession(rctx, acp.ResumeSessionRequest{
				SessionId: acp.SessionId(th.SessionID), Cwd: proc.cwd,
				McpServers: m.mcpServersFor(c, agentCfg), AdditionalDirectories: extra,
			})
			rcancel()
			if err == nil {
				lv.setOptions(rres.ConfigOptions)
				lv.setModelState(rres.Models)
				lv.setModeState(rres.Modes)
				lv.sessionID = acp.SessionId(th.SessionID)
				ps.setOwner(lv.sessionID, th.ID)
				// 恢复成功也把用户手动选过的能力按回去：agent 未必把这些存进会话。
				// 顺序同重接：先把 id 落到 lv 上再重放。
				m.applyWorkspacePolicy(lv, th)
				m.reapplyChoices(lv, th)
				log.Printf("[智能体] %s thread %s 已恢复会话 %s（未重放历史）", th.Agent, th.ID, th.SessionID)
				return th.SessionID, false, nil
			}
			log.Printf("[智能体] %s thread %s 恢复会话失败（%v），尝试重接", th.Agent, th.ID, err)
		}
		if proc.loadSession {
			hooks.status("正在重接上次会话…")
			lctx, lcancel := context.WithTimeout(context.Background(), budget)
			lres, err := proc.conn.LoadSession(lctx, acp.LoadSessionRequest{
				SessionId: acp.SessionId(th.SessionID), Cwd: proc.cwd, McpServers: m.mcpServersFor(c, agentCfg),
				AdditionalDirectories: extra,
			})
			lcancel()
			if err == nil {
				lv.setOptions(lres.ConfigOptions)
				lv.setModelState(lres.Models)
				lv.setModeState(lres.Modes)
				lv.sessionID = acp.SessionId(th.SessionID)
				ps.setOwner(lv.sessionID, th.ID)
				// 重接成功也把用户手动选过的能力按回去：agent 未必把这些存进会话。
				// 注意顺序：这里的请求带 sessionId，必须先把 id 落到 lv 上再重放。
				// 工作区默认档位先下发，手动选择随后覆盖它。
				m.applyWorkspacePolicy(lv, th)
				m.reapplyChoices(lv, th)
				log.Printf("[智能体] %s thread %s 已重接会话 %s", th.Agent, th.ID, th.SessionID)
				return th.SessionID, false, nil
			}
			log.Printf("[智能体] %s thread %s 重接会话失败（%v），新开会话", th.Agent, th.ID, err)
		}
	} else if th.SessionID != "" && agentCfg.DegradeResume {
		log.Printf("[智能体] %s 标记为 resume 不可靠，跳过重接", th.Agent)
	}
	nctx, ncancel := context.WithTimeout(context.Background(), budget)
	res, err := proc.conn.NewSession(nctx, acp.NewSessionRequest{
		Cwd: proc.cwd, McpServers: m.mcpServersFor(c, agentCfg),
		AdditionalDirectories: extra,
	})
	// SDK 把超时包成不带 Unwrap 链的 *RequestError，errors.Is 认不出来，
	// 只能趁 cancel 之前看 ctx 自己的状态。
	timedOut := errors.Is(nctx.Err(), context.DeadlineExceeded)
	ncancel()
	if err != nil {
		if timedOut {
			return "", false, fmt.Errorf(
				"%s 没在 %d 秒内建好会话（它首启要列 skill 表/初始化，慢是正常的）；"+
					"可在设置 → 智能体把它的「建会话超时」调大，stderr: %s",
				th.Agent, budget/time.Second, firstLine(proc.stderrTail(6)))
		}
		return "", false, fmt.Errorf("建立会话失败: %w（常见原因：未登录；stderr: %s）",
			err, firstLine(proc.stderrTail(6)))
	}
	lv.setOptions(res.ConfigOptions)
	lv.setModelState(res.Models)
	lv.setModeState(res.Modes)
	lv.sessionID = res.SessionId // 先落 id，重放请求要带它
	ps.setOwner(res.SessionId, th.ID)
	m.applyWorkspacePolicy(lv, th) // 工作区默认档位先下发
	m.reapplyChoices(lv, th)       // 新开会话（含降级）同样按上次的选择重放
	degraded := th.SessionID != "" && string(res.SessionId) != th.SessionID
	if degraded {
		log.Printf("[智能体] %s thread %s 上下文已重置（新会话 %s）", th.Agent, th.ID, res.SessionId)
	}
	return string(res.SessionId), degraded, nil
}

// ---------- 权限审批（D7） ----------

// handlePermission 构造某 thread 的权限请求钩子：强制入队人工审批（无视全局
// 权限模式——这是对话空间的独立闸门），30 分钟无人处理自动答复拒绝。
// 批准选第一个 allow* 选项；拒绝选第一个 reject* 选项；都没有则答复 cancelled。
// 审批等待绑定 turn 生命周期：turn 结束（完成/超时/用户停止/进程崩溃）即撤卡
// 并按拒绝结算——卡面向的会话已不存在，留着只会得到一张对着死进程的卡。
func (m *Manager) handlePermission(threadID, agentName string) permissionHook {
	return func(_ context.Context, r acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
		// 会议席位无人值守：参会者只能读，写/执行请求直接拒绝，绝不入审批队列
		// 干等（默认审批 5 分钟、ACP 侧 30 分钟，会把整场会议卡死）。
		m.mu.Lock()
		meeting := ""
		if th := m.threads[threadID]; th != nil {
			meeting = th.MeetingID
		}
		m.mu.Unlock()
		if meeting != "" {
			summary := permissionSummary(r)
			log.Printf("[智能体] 会议 %s 的 %s 请求权限（自动拒绝）: %s", meeting, agentName, sanitizeLog(summary))
			return respondPermission(r, false), nil
		}
		// title 缺失时从 _meta 的工具名与 rawInput 兜底（CodeBuddy 的 ACP
		// 权限请求不填 title/kind，旧逻辑一律显示"未知操作"）。
		summary := permissionSummary(r)
		detail := permissionDetail(agentName, r)
		// C11：文案来自子 agent，卡片摘要照常展示但不作为授权依据。
		log.Printf("[智能体] %s 权限请求: %s", agentName, sanitizeLog(summary))
		// CodeBuddy 把 AskUserQuestion 也套了一层工具授权（选项只有
		// allow/allow_always/reject），真正的问题随后走 interruption。这个
		// 授权本身不执行任何命令，直接放行，避免用户先批一次再答一次。
		if metaToolName(r.ToolCall.Meta) == "AskUserQuestion" {
			log.Printf("[智能体] %s 提问工具授权自动放行（问题由 interruption 呈现）", agentName)
			return respondPermission(r, true), nil
		}
		if m.approver == nil {
			log.Printf("[智能体] 未装配审批队列，自动允许（仅测试环境应出现）")
			return respondPermission(r, true), nil
		}
		m.mu.Lock()
		var turnDone chan struct{}
		if lv := m.live[threadID]; lv != nil {
			turnDone = lv.turnDone
		}
		m.mu.Unlock()
		if turnDone == nil {
			// 无进行中对话的权限请求（协议外时序）：按拒绝处理，不入队。
			log.Printf("[智能体] %s 在无进行中对话时请求权限，按拒绝处理", agentName)
			return respondPermission(r, false), nil
		}
		timeout := config.AcpPermissionTimeoutSeconds * time.Second
		// 分成两种卡：agent 其实在问用户（AskUserQuestion 这类借权限通道发选项的），
		// 走问答卡——按钮就是它给的选项，点哪条回哪条；真的授权请求保持原样。
		groups := questionGroups(r)
		question := isQuestionRequest(r)
		var card *approval.Pending
		origin := m.ThreadOrigin(threadID, agentName)
		if question {
			card = m.approver.RequestCard(approval.Card{
				Tool: "智能体提问", Summary: summary, Detail: questionDetail(agentName, groups),
				Kind: approval.KindQuestion, Options: toApprovalOptions(r.Options), Questions: groups,
				Origin: origin,
			}, timeout)
			m.notice(fmt.Sprintf("acp:%s:question:%d", threadID, card.ID()),
				fmt.Sprintf("%s 在等你回答：%s。回到 Friday 的 agent 对话页选一项；"+
					"%d 分钟内无人处理按未选择结算。", agentName, summary, timeout/time.Minute),
				threadID)
		} else {
			card = m.approver.RequestCard(approval.Card{
				Tool: "智能体权限", Summary: summary, Detail: detail, Origin: origin,
			}, timeout)
			// 等人回来批：卡入队即提示一次。审批等待最长 30 分钟，多数情况下人已经
			// 切到别的窗口，页面里的卡片看不见就等于没发生。
			m.notice(fmt.Sprintf("acp:%s:approval:%d", threadID, card.ID()),
				fmt.Sprintf("%s 在等你批准：%s。回到 Friday 的 agent 对话页处理；"+
					"%d 分钟内无人处理会自动拒绝。", agentName, summary, timeout/time.Minute),
				threadID)
		}
		go func() {
			select {
			case <-turnDone:
				card.Cancel()
			case <-card.Done():
			}
		}()
		if question {
			// 问答只认 agent 给过的那些 optionId：没答/超时/撤卡一律回 cancelled，
			// 比替用户挑一条诚实——它自己也不知道那算哪个答案。
			out, err := card.WaitDecision()
			if err != nil && !errors.Is(err, approval.ErrDenied) {
				log.Printf("[智能体] %s 提问结算异常（按未选择处理）: %v", agentName, err)
			}
			if out.OptionID == "" {
				log.Printf("[智能体] %s 提问未回答: %s", agentName, sanitizeLog(summary))
				return cancelledPermission(), nil
			}
			log.Printf("[智能体] %s 提问已回答: %s → 选项 %s", agentName,
				sanitizeLog(summary), sanitizeLog(out.OptionID))
			return selectedPermission(acp.PermissionOptionId(out.OptionID)), nil
		}
		approved, err := card.Wait()
		if err != nil {
			if !errors.Is(err, approval.ErrDenied) {
				log.Printf("[智能体] 权限审批异常（按拒绝处理）: %v", err)
			}
			return respondPermission(r, false), nil
		}
		log.Printf("[智能体] %s 权限%s: %s", agentName,
			map[bool]string{true: "已批准", false: "已拒绝"}[approved], sanitizeLog(summary))
		return respondPermission(r, approved), nil
	}
}

// respondPermission 按批准与否构造答复：选中匹配选项；没有匹配项时答复
// cancelled（agent 视为未授权）。
func respondPermission(r acp.RequestPermissionRequest, allow bool) acp.RequestPermissionResponse {
	if optID := pickOption(r.Options, allow); optID != "" {
		return selectedPermission(optID)
	}
	return cancelledPermission()
}

// pickOption 按倾向挑选项：allow 时优先 allow_once 再任意 allow*；
// deny 时优先任意 reject*。找不到返回空。
func pickOption(options []acp.PermissionOption, allow bool) acp.PermissionOptionId {
	if allow {
		for _, o := range options {
			if o.Kind == acp.PermissionOptionKindAllowOnce {
				return o.OptionId
			}
		}
		for _, o := range options {
			if strings.HasPrefix(string(o.Kind), "allow") {
				return o.OptionId
			}
		}
	} else {
		for _, o := range options {
			if strings.HasPrefix(string(o.Kind), "reject") {
				return o.OptionId
			}
		}
	}
	return ""
}

// ---------- turn 编排 ----------

// workspaceBrief 生成随首轮消息附带的工作区说明（纯文本块，不进投影时间线），
// 返回文本与"目录清单指纹"（用于判断是否需要重新交代）。
// 说明只陈述事实：工作区名、主目录、扩展根；agent 不支持 additionalDirectories
// 时明确写"其余文件夹没下发"，避免它以为能访问却在工具里报错。
func (m *Manager) workspaceBrief(th *Thread, proc *agentProc) (string, string) {
	dirs := m.workspaceDirs(th.WorkspaceID)
	if len(dirs) == 0 {
		return "", ""
	}
	name := th.WorkspaceID
	m.mu.Lock()
	if ws := m.workspaces[th.WorkspaceID]; ws != nil && ws.Name != "" {
		name = ws.Name
	}
	store := m.memory
	m.mu.Unlock()
	fp := strings.Join(dirs, "\n")

	supported := proc != nil && proc.extraRoots
	var b strings.Builder
	b.WriteString("[Friday 工作区] 本会话属于工作区「" + name + "」，它的源文件夹是：\n")
	for _, d := range dirs {
		switch {
		case d == th.Cwd:
			b.WriteString("- " + d + "（主目录，本会话的 cwd）\n")
		case supported:
			b.WriteString("- " + d + "（扩展目录，已下发）\n")
		case proc != nil && proc.builtin:
			// 内置条目没有 additionalDirectories 这条下发通道（见 builtin.go 的
			// 能力声明），说得具体些：它的读取范围=会话主目录 + config 的 file.allowDirs。
			b.WriteString("- " + d +
				"（属于本工作区，但内置 Friday 读不到它：内置对话的读取范围是会话主目录与 config.yaml 的 file.allowDirs。" +
				"要动这个目录，请把工作区主目录换成它，或把它加进 file.allowDirs）\n")
		default:
			// 不吹牛：列出来是为了让 agent 知道"它属于本工作区但现在够不到"
			b.WriteString("- " + d + "（属于本工作区，但当前 agent 不支持多目录，未下发——不要尝试访问）\n")
		}
	}
	b.WriteString("用户问「当前工作区有哪些项目/文件夹」时以上面这份列表为准，不要去上级目录扫描推断；列表之外的不属于本会话。")
	// 会话记录是 agent 能自己读到的唯一"全量历史"（投影它读不到），首轮交代一次路径。
	if _, rel := sessionRecordPath(th.Cwd, th.ID); rel != "" {
		b.WriteString("\n本会话的可见历史会随每轮结束整份重写到工作区文件 " + rel +
			"（含每轮改动过的文件清单）；需要回看更早的自己就读它，那个目录是 Friday 自己的，不要往里写东西。")
	}
	if store != nil {
		if digest := store.DigestScoped(th.WorkspaceID, 4, 1200); digest != "" {
			b.WriteString("\n\n[Friday 项目记忆] 本工作区已记下的背景（来自用户或之前的会话）：\n")
			b.WriteString(digest)
			b.WriteString("\n这些是背景事实，不必逐条复述；需要细节时按用户要求确认。")
			fp += "\n--memory--\n" + digest
		}
	}
	return b.String(), fp
}

// SetMemory 注入长期记忆仓库（启动时调用一次）：工作区首轮说明会附带该
// 工作区的项目记忆速览，所有 agent 共用同一份，避免每个 agent 各记一套。
func (m *Manager) SetMemory(store *memory.WikiStore) {
	m.mu.Lock()
	m.memory = store
	m.mu.Unlock()
}

// SetSkills 注入技能仓库与自动匹配开关（启动时调用一次）。
//
// 为什么需要它：外部 agent 收不到 Friday 的系统提示词，内置 agent 那套
// 「命中技能 → 正文注入系统提示词」的机制对它们无效（见 skill.go）。
// 这里把仓库交给 ACP 层，让命中技能的轮次把正文随问题带过去。
//
// 注入仓库而不是快照：后台增删改技能只需 Store.Reload，不必重建 Manager。
func (m *Manager) SetSkills(store *skill.Store, autoTrigger bool) {
	m.mu.Lock()
	m.skills = store
	m.skillAuto = autoTrigger
	m.mu.Unlock()
}

// skillStore 返回技能仓库与自动匹配开关（没装配时是 nil / false）。
func (m *Manager) skillStore() (*skill.Store, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.skills, m.skillAuto
}

// SetLanguage 注入回复语言的取值函数（启动时调用一次）。
//
// 为什么单独一个注入点：ACP 这边拿得到的是 AcpConfig（智能体段），而语言是全局
// 设置（顶层 language 字段）。注入取值函数而不是值，语言改了不必重启内核。
func (m *Manager) SetLanguage(fn func() string) {
	m.mu.Lock()
	m.langFn = fn
	m.mu.Unlock()
}

// language 取 app 设置的回复语言（空 = 默认中文）。
func (m *Manager) language() string {
	m.mu.Lock()
	fn := m.langFn
	m.mu.Unlock()
	if fn == nil {
		return config.DefaultLanguage
	}
	lang := strings.TrimSpace(fn())
	if lang == "" {
		return config.DefaultLanguage
	}
	return lang
}

// SetNotifier 注入系统提示桥（启动时调用一次）。key 由调用方保证身份稳定，
// 重复触发不会二次打扰——见 notification.Center.PostOnce。
func (m *Manager) SetNotifier(notify func(key, text, threadID string)) {
	m.mu.Lock()
	m.notifier = notify
	m.mu.Unlock()
}

// SetBus 注入会话事件总线（启动装配时调用一次）。
//
// 为什么要注入而不是各建各的：主会话（session=web）与 ACP 会话
// （session=acp:<threadID>）必须共用**同一个**总线实例，前端一条
// /api/events/stream 连接就能按 session 收到两边的事件，序号也才连续。
// 不调用时 Manager 自带一条（见 NewManager），ACP 侧单独可用。
func (m *Manager) SetBus(bus *eventbus.Bus) {
	if bus == nil {
		return
	}
	m.mu.Lock()
	m.bus = bus
	m.mu.Unlock()
}

// Bus 返回当前的事件总线（供订阅端点使用；不会为 nil）。
func (m *Manager) Bus() *eventbus.Bus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.bus
}

// publish 往会话事件总线投一条事件，返回它的序号。
//
// 没装配总线时静默跳过（返回 0）：事件总线是可选的同步通道，不该让它
// 阻断一轮对话本身。
//
// ACP 会话的事件同时记进 turnLog（见 Manager.turnLog）：轮次进行中打开
// 会话的客户端靠它整段补齐轮内已发生的内容。
func (m *Manager) publish(session, typ, turnID string, origin eventbus.Origin, data any) int64 {
	m.mu.Lock()
	bus := m.bus
	m.mu.Unlock()
	if bus == nil {
		return 0
	}
	seq := bus.Publish(session, typ, turnID, origin, data)
	m.mu.Lock()
	m.seqs[session] = seq
	if strings.HasPrefix(session, "acp:") {
		m.turnLog[session] = append(m.turnLog[session], eventbus.Event{
			Seq: seq, Type: typ, TurnID: turnID,
			ClientID: origin.ClientID, Device: origin.Device,
			Session: session, Data: data, At: time.Now(),
		})
	}
	m.mu.Unlock()
	return seq
}

// LiveTurn 返回这条会话「正在跑的那一轮」已广播出去的事件，与该会话最近一次
// 广播的事件序号。has=false 表示此刻没有进行中的轮次（调用方退回投影序号）。
//
// 事件与序号在同一把锁里取出，必然配套：客户端拉完这批事件按 seq 续订，
// 服务端从总线缓冲重放 >seq 的事件，衔接处不缺也不重。
func (m *Manager) LiveTurn(id string) (events []eventbus.Event, seq int64, has bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	session := acpSession(id)
	seq = m.seqs[session]
	events = m.turnLog[session]
	return events, seq, len(events) > 0
}

// clearTurnLog 清掉这条会话的轮内事件累积（轮次收尾后调用）。
func (m *Manager) clearTurnLog(id string) {
	m.mu.Lock()
	delete(m.turnLog, acpSession(id))
	m.mu.Unlock()
}

// dropStaleTurnLog 清掉这条会话里不属于 turnID 的轮内事件累积：上一轮异常
// 残留（收尾清理没跑成）、turn.queued（排队事件没有 turnId，那一轮也没真正
// 开跑）。属于 turnID 本身的事件（SubmitTurn 预先广播的 user.message）保留。
func (m *Manager) dropStaleTurnLog(id, turnID string) {
	m.mu.Lock()
	session := acpSession(id)
	evs := m.turnLog[session]
	kept := evs[:0:0]
	for _, ev := range evs {
		if ev.TurnID == turnID {
			kept = append(kept, ev)
		}
	}
	if len(kept) != len(evs) {
		m.turnLog[session] = kept
	}
	m.mu.Unlock()
}

// currentSeq 返回这条会话最近一次广播出去的事件序号（没有则 0）。
//
// 提交接口把它回给前端当订阅游标：前端拿这个 seq 去订阅，正好从下一条
// 开始收，不会漏也不会重（契约 §2.1）。
func (m *Manager) currentSeq(session string) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.seqs[session]
}

// ProjectionSeq 返回这条会话的投影覆盖到的事件序号（还没落过盘就是 0）。
//
// 客户端打开会话时用它当订阅游标：投影里的内容已经覆盖到这一条，订阅从下一条
// 开始收——不漏（投影之后、订阅之前发生的事件会被重放），也不重（投影里已有的
// 轮次不会再被重放一遍）。
func (m *Manager) ProjectionSeq(id string) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.projSeqs[id]
}

// acpSession 返回 ACP 会话的会话 key：acp:<threadID>。
//
// 与 usage 记账里的写法一致（manager.go 的 usage.Record 用 "acp:"+id），
// 也与主会话的 "web" 区分得开——事件总线按 key 路由，两边互不串扰。
func acpSession(threadID string) string { return "acp:" + threadID }

// newTurnID 生成一轮的 id：时间戳纳秒 + 线程内唯一。
//
// 它是"精确指认一轮"的凭据：停止（POST .../stop，带 turnId）按它来，
// 避免停错对象。
func newTurnID() string { return fmt.Sprintf("t%d", time.Now().UnixNano()) }

// turnHooks 把一轮的事件接到事件总线上，同时保留调用方自己的旁路钩子。
//
// 为什么在这儿接：轮次执行器（sendTurn）是唯一知道"这一轮发生了什么"的地方，
// 事件从这儿出去，订阅端点（GET /api/events/stream?session=acp:<threadID>）
// 才拿得到增量。两端读的是同一条流（同一 session key），所以不会出现"两份渲染"
// （EVENTS-API.md §五）。
func (m *Manager) turnHooks(hooks TurnHooks, session, turnID string, origin eventbus.Origin) TurnHooks {
	return TurnHooks{
		OnText: func(t string) {
			m.publish(session, eventbus.TypeDelta, turnID, origin, map[string]any{"delta": t})
			if hooks.OnText != nil {
				hooks.OnText(t)
			}
		},
		OnThought: func(t string) {
			m.publish(session, eventbus.TypeThinking, turnID, origin, map[string]any{"thinking": t})
			if hooks.OnThought != nil {
				hooks.OnThought(t)
			}
		},
		OnStep: func(st agent.Step) {
			m.publish(session, eventbus.TypeStep, turnID, origin, map[string]any{"step": st})
			if hooks.OnStep != nil {
				hooks.OnStep(st)
			}
		},
		OnStatus: func(msg string) {
			m.publish(session, eventbus.TypeStatus, turnID, origin, map[string]any{"status": msg})
			if hooks.OnStatus != nil {
				hooks.OnStatus(msg)
			}
		},
	}
}

// Observe 给**正在跑**的这一轮挂一个额外的观察者，返回解除挂载的函数。
//
// 为什么需要它：一个 thread 同一时刻可以有多个接收器（fan-out，见 live.sinks
// 与 docs/MULTI-DEVICE-SYNC.md §3.4），routeEvent 向全部扇出。执行器是其中
// 一个（它把增量投到事件总线）；观察者是进程内的旁路消费者，与执行器互不
// 干扰——每个接收器有自己的缓冲与钩子，一个客户端慢不会拖累另一个。
//
// 轮还没开始或已经结束时返回 ok=false：没有可挂的接收器。
func (m *Manager) Observe(threadID string, hooks TurnHooks) (func(), bool) {
	m.mu.Lock()
	lv := m.live[threadID]
	m.mu.Unlock()
	if lv == nil {
		return nil, false
	}
	sink := newTurnSink(hooks, "")
	lv.addSink(sink)
	var once sync.Once
	return func() {
		once.Do(func() {
			lv.sinkMu.Lock()
			delete(lv.sinks, sink)
			lv.sinkMu.Unlock()
			sink.finish()
		})
	}, true
}

// StopTurn 精确停止某一轮：turnId 必须与当前正在跑的那一轮一致。
//
// 为什么必须带 turnId：ACP 侧同一 thread 同时只有一轮在跑（threadLock），
// 但"停哪一轮"仍要说清楚——前端可能拿着一个已经结束的 turnId 来点停止，
// 那样会停错对象（docs/MULTI-DEVICE-SYNC.md §2.3 缺陷 2）。校验不过就
// 如实报错，不猜。
func (m *Manager) StopTurn(id, turnID string) error {
	turnID = strings.TrimSpace(turnID)
	if turnID == "" {
		return errors.New("缺少 turnId：停止必须指明停哪一轮")
	}
	m.mu.Lock()
	lv := m.live[id]
	cur := ""
	if lv != nil {
		cur = lv.turnID
	}
	m.mu.Unlock()
	if cur == "" {
		return errors.New("这个会话现在没有正在跑的轮次")
	}
	if cur != turnID {
		return fmt.Errorf("正在跑的不是这一轮（当前是 %s），别停错对象", cur)
	}
	if !m.Stop(id) {
		return errors.New("停止指令没有送达 agent")
	}
	// 用户手动停止：目标随之暂停（暂停归用户；resume 继续）。即使 agent 不理会
	// 取消被强杀，轮末钩子看到 stopped 也会置 paused——这里是即时反馈。
	m.mu.Lock()
	var gsnap *ThreadGoal
	if th := m.threads[id]; th != nil && th.Goal != nil && th.Goal.Status == GoalActive {
		th.Goal.Status = GoalPaused
		th.Goal.UpdatedAt = time.Now()
		if serr := m.saveLocked(); serr != nil {
			log.Printf("[智能体] 目标状态落盘失败: %v", serr)
		}
		cp := *th.Goal
		gsnap = &cp
	}
	m.mu.Unlock()
	if gsnap != nil {
		m.publishGoal(id, gsnap)
	}
	return nil
}

// SetRegistry 注入工具注册表（启动时调用一次）：工具门面据此把 Friday 的
// 只读工具以 MCP server 形态挂给外部 agent（见 facade.go）。
func (m *Manager) SetRegistry(fn func() *vxagent.Registry) {
	m.regFn = fn
}

// SetToolGuard 注入门面执行前的权限判定（启动时调用一次）：外部 agent 经
// 门面调用 Friday 工具时，先按当前权限层判一次（deny 黑名单、exec 白名单、
// 网页审批），与 Brain 里的工具调用同一套规则。fn 为 nil 时不判定。
func (m *Manager) SetToolGuard(fn func(ctx context.Context, tool string, args map[string]any) (bool, string)) {
	m.guardFn = fn
}

// facadeWhitelistFor 返回某 agent 生效的门面白名单：agent 自带
// allowedFacadeTools 优先，否则用全局 acp.facade.tools。
func facadeWhitelistFor(cfg config.AcpConfig, agentCfg config.AcpAgentConfig) []string {
	if len(agentCfg.AllowedFacadeTools) > 0 {
		return agentCfg.AllowedFacadeTools
	}
	return cfg.FacadeTools()
}

// mcpServersFor 返回挂给外部 agent 会话的 MCP server 清单：工具门面开启且
// 注册表已注入时为 friday 门面一条（携带按 agent 白名单签发的 Bearer token），
// 否则空数组。恒为非 nil——探针实测 mcpServers:null 会被 opencode 的 zod 校验
// 拒掉（cmd/acp-probe/main.go 同款注释）。内置 Friday 会话不走这里（builtin.go
// 有自己的 NewSession），它本来就有全套工具。
func (m *Manager) mcpServersFor(cfg config.AcpConfig, agentCfg config.AcpAgentConfig) []acp.McpServer {
	if !cfg.FacadeEnabled() || m.regFn == nil {
		return []acp.McpServer{}
	}
	f := m.ensureFacade(cfg)
	srv, ok := f.ServerFor(facadeWhitelistFor(cfg, agentCfg), agentCfg.Name)
	if !ok {
		return []acp.McpServer{}
	}
	return []acp.McpServer{srv}
}

// FacadeStatus 返回工具门面状态快照（admin GET /api/acp/facade 用）：配置层
// 开关 + 运行态（若门面已因某个外部会话起过监听）。为看状态而被动起监听没有
// 意义，这里不触发 ensureFacade。
func (m *Manager) FacadeStatus() FacadeStatus {
	cfg := m.cfgFn().Normalized()
	st := FacadeStatus{
		Enabled:      cfg.FacadeEnabled() && m.regFn != nil,
		AuthDisabled: cfg.FacadeAuthDisabled(),
	}
	if st.Enabled {
		st.FallbackTools = cfg.FacadeTools()
	}
	m.facadeMu.Lock()
	f := m.facade
	m.facadeMu.Unlock()
	if f != nil {
		run := f.Status()
		st.URL = run.URL
		st.Lists, st.Calls, st.Rejects = run.Lists, run.Calls, run.Rejects
		st.Grants, st.Records = run.Grants, run.Records
	}
	return st
}

// ensureFacade 返回（必要时按最新兜底白名单/鉴权开关重建的）工具门面。设置页
// 改全局配置后无需重启：下一次建会话自动换新门面（旧监听随即关闭，已建会话
// 不受影响——工具调用每次都重新走 HTTP，重建会话即恢复）。
func (m *Manager) ensureFacade(cfg config.AcpConfig) *Facade {
	m.facadeMu.Lock()
	defer m.facadeMu.Unlock()
	fallback := cfg.FacadeTools()
	authOff := cfg.FacadeAuthDisabled()
	if m.facade != nil && m.facadeAuthOff == authOff && sameStringSlice(m.facadeFallback, fallback) {
		return m.facade
	}
	if m.facade != nil {
		m.facade.Close()
	}
	m.facade = newFacade(m.regFn, fallback, authOff)
	m.facade.guard = m.guardFn
	m.facadeFallback = append([]string(nil), fallback...)
	m.facadeAuthOff = authOff
	return m.facade
}

// sameStringSlice 集合级比较（顺序无关；白名单语义下顺序与重复都无意义）。
func sameStringSlice(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[string]int, len(a))
	for _, s := range a {
		seen[s]++
	}
	for _, s := range b {
		if seen[s] == 0 {
			return false
		}
		seen[s]--
	}
	return true
}

// notice 投一条系统提示。没装配通知中心就什么都不做；桥本身出错由注入方
// 记日志，这里不拦 agent 的活。
func (m *Manager) notice(key, text, threadID string) {
	m.mu.Lock()
	fn := m.notifier
	m.mu.Unlock()
	if fn == nil {
		return
	}
	fn(key, text, threadID)
}

// noticeClip 是系统通知里"原因"一段的字数上限：通知条就一行，长 stderr 留在
// 页面和日志里，不该塞进弹窗。
const noticeClip = 120

// turnNotice 是一轮结束时该说清的事实（Send 收尾处组装）。
type turnNotice struct {
	threadID    string
	agent       string
	turnID      string
	reason      string // end_turn | cancelled | error
	elapsed     time.Duration
	changes     *TurnChanges // 可为 nil：本轮没做成快照
	userStopped bool
	note        string // 中断原因（面向用户的说法）
	errText     string // 连接级错误原文
}

// notifyTurnEnd 把"这一轮收尾了"送进系统提示。用户自己按的停止不弹——那一下
// 就是他点的，人必然在页面上；其余三种收尾（跑完/中断/连接断了）都值得把
// 正在别的窗口干活的人叫回来一眼。
func (m *Manager) notifyTurnEnd(a turnNotice) {
	if a.userStopped {
		return
	}
	files := "没有文件改动"
	if a.changes != nil && len(a.changes.Files) > 0 {
		n := len(a.changes.Files)
		files = fmt.Sprintf("改了 %d 个文件", n)
		if sum := a.changes.Additions + a.changes.Deletions; sum > 0 {
			files += fmt.Sprintf("（+%d/-%d）", a.changes.Additions, a.changes.Deletions)
		}
	}
	spent := zhDuration(a.elapsed)
	tail := ""
	if spent != "" {
		tail = " · 用时 " + spent
	}
	text := fmt.Sprintf("%s 这一轮跑完了：%s%s。", a.agent, files, tail)
	switch a.reason {
	case "error":
		text = fmt.Sprintf("%s 这一轮中断了：%s", a.agent,
			clipLine(firstNonEmpty(a.errText, a.note, "agent 连接已断开"), noticeClip))
		if files != "没有文件改动" {
			text += "（" + files + "）"
		}
	case "cancelled":
		// note 为空说明这一轮是被取消结算的，但分不清是用户按的停止还是连接断了
		// （Stop 落在 turnDone 挂上之前的极窄窗口里）——文案就按"分不清"来说。
		text = fmt.Sprintf("%s 这一轮没跑完：%s", a.agent,
			clipLine(firstNonEmpty(a.note, "本轮已取消（停止或连接中断），结果不会回到本对话"), noticeClip))
		if files != "没有文件改动" {
			text += "（" + files + "）"
		}
	}
	m.notice(fmt.Sprintf("acp:%s:%s:done", a.threadID, a.turnID), text, a.threadID)
}

// zhDuration 通知文案里的短时长：45 秒 / 1 分 20 秒 / 2 小时 3 分。
// 不到 1 秒返回空串——那种速度不值得在通知里占一句。
func zhDuration(d time.Duration) string {
	secs := int(d.Round(time.Second).Seconds())
	if secs < 1 {
		return ""
	}
	h, m, s := secs/3600, (secs%3600)/60, secs%60
	switch {
	case h > 0 && m > 0:
		return fmt.Sprintf("%d 小时 %d 分", h, m)
	case h > 0:
		return fmt.Sprintf("%d 小时", h)
	case m > 0 && s > 0:
		return fmt.Sprintf("%d 分 %d 秒", m, s)
	case m > 0:
		return fmt.Sprintf("%d 分钟", m)
	default:
		return fmt.Sprintf("%d 秒", s)
	}
}

// Send 发送一条消息并跑完一轮对话（同一 thread 串行，C3）。
// hooks 的回调在独立 pump goroutine 上调用（回调方保证并发安全）。
//
// 语义变更（docs/MULTI-DEVICE-SYNC.md §3.3）：**调用方的 ctx 取消不再中止
// 这一轮**。以前 ctx 绑着 HTTP 请求，客户端一断开请求 ctx 就被取消，
// 生成随之夭折——"手机上问一句、切走页面"就只剩半截回答。双端实时同步的
// 前提是"发起端只是众多订阅者之一"，所以关页面/断网只能让人看不见，
// 不能让这一轮停下来；中止只来自显式的停止（StopTurn）。
func (m *Manager) Send(ctx context.Context, id, text string, imgs []Image, hooks TurnHooks) (TurnResult, error) {
	mu := m.threadLock(id)
	mu.Lock()
	defer mu.Unlock()
	// 直接发送也是「用户刚提问」：列表排序按它把会话顶上去（与 SubmitTurn 同口径）。
	m.mu.Lock()
	if th := m.threads[id]; th != nil {
		now := time.Now()
		th.ActiveAt = &now
	}
	m.mu.Unlock()
	return m.sendTurn(ctx, id, newTurnID(), text, imgs, hooks, eventbus.Origin{})
}

// SubmitResult 是提交一轮的结果（提交接口的响应体）。
type SubmitResult struct {
	// TurnID 是这一轮的 id。Status=queued 时它只是占位：真正开跑的那次
	// 提交会拿到另一个 turnId，前端要用后者。
	TurnID string `json:"turnId"`
	// Status 是 "running"（已经开跑）或 "queued"（排进服务端队列等位次）。
	Status string `json:"status"`
	// Position 是排队位次（1 起），只有 Status=queued 时有意义。这是**服务端**
	// 队列的位次——手机端与桌面端看到的是同一份数字。
	Position int `json:"position,omitempty"`
	// Seq 是这条会话当前的最新事件序号：前端拿它当订阅游标（契约 §2.1）。
	Seq int64 `json:"seq"`
	// Session 是会话 key：acp:<threadID>。
	Session string `json:"session"`
}

// SubmitTurn 提交一轮对话（提交式）：入队后立刻返回——会话空闲就起后台 goroutine
// 跑这一轮（Status=running），正忙则排进**服务端队列**（Status=queued + 真实位次）。
//
// 为什么排队放在服务端：队列在前端（各端各存一份内存）时，手机端排的队桌面端
// 看不见也管不了，两套队列各放各的，位次也对不上——双端同步是硬要求，客户端队列
// 做不到。收进内核后两端看到的是同一条队列、同一份位次，发起端关掉页面也不影响
// 排队项继续跑。
//
// 排队期间这一轮**还没进入 agent**：不发 turn.start，只广播 turn.queued（带
// turnId 与位次）；真正开跑时由执行器广播 user.message。
//
// ctx 只用来带 trace 之类的值：断线/关页面不会中止这一轮（理由见 Send）。
func (m *Manager) SubmitTurn(ctx context.Context, id, text string, imgs []Image, origin eventbus.Origin) (SubmitResult, error) {
	c := m.cfgFn().Normalized()
	if !c.Enabled {
		return SubmitResult{}, errors.New("智能体功能未开启（设置 → 智能体）")
	}
	if strings.TrimSpace(text) == "" && len(imgs) == 0 {
		return SubmitResult{}, errors.New("消息为空")
	}
	m.mu.Lock()
	th, ok := m.threads[id]
	m.mu.Unlock()
	if !ok {
		return SubmitResult{}, fmt.Errorf("未找到 thread %s", id)
	}
	if _, avail := c.Agent(th.Agent); !avail {
		return SubmitResult{}, fmt.Errorf("thread 绑定的智能体 %q 已删除或停用", th.Agent)
	}
	turnID := newTurnID()
	session := acpSession(id)
	// 入队：队列空且这个会话没人在跑就立刻开跑，否则排到队尾等位次。
	//
	// 排队在服务端（见 queue.go）：入队即分配 turnId 并返回真实位次，两端看到
	// 的是同一条队列。旧实现把队列放在各客户端的内存里（WorkspaceView 的
	// enqueue/pumpQueue），手机端排的队桌面端看不见也管不了，两套队列各放各
	// 的，谁先提交谁先跑——那不叫排队，叫抢。
	status, position, err := m.enqueueTurn(ctx, id, &queuedTurn{
		id: turnID, text: text, imgs: imgs, origin: origin,
		enqueuedAt: time.Now(), ctx: ctx,
	})
	if err != nil {
		return SubmitResult{}, err
	}
	return SubmitResult{
		TurnID: turnID, Status: status, Position: position,
		Seq: m.currentSeq(session), Session: session,
	}, nil
}

// 提交状态：running = 已经开跑，queued = 排进服务端队列等位次。
const (
	statusRunning = "running"
	statusQueued  = "queued"
)

// enqueueTurn 把一轮放进会话队列：队列空且这个会话没人在跑就立刻开跑
// （status=running），否则排队（status=queued + 位次）。
//
// 不能阻塞等待——等下去的话手机端提问会像以前那样"一直思考中"，既不知道在
// 等什么也等不到结果（docs/MULTI-DEVICE-SYNC.md §2.3 缺陷 1）。
func (m *Manager) enqueueTurn(ctx context.Context, id string, t *queuedTurn) (string, int, error) {
	m.mu.Lock()
	q := m.queues[id]
	if q == nil {
		q = &turnQueue{}
		m.queues[id] = q
	}
	if q.len() >= queueMax {
		m.mu.Unlock()
		return "", 0, fmt.Errorf("排队太长了（最多 %d 条），先等前面的跑完", queueMax)
	}
	position := q.push(t)
	// 用户刚提问：活跃时间以这次提问为准（排队等待也算——用户要的是这条会话
	// 立刻浮到列表上层，而不是等前面的轮次跑完）。
	if th := m.threads[id]; th != nil {
		now := time.Now()
		th.ActiveAt = &now
	}
	busy := m.threadBusyLocked(id)
	start := !busy && !m.dispatching[id]
	if start {
		m.dispatching[id] = true
	}
	m.mu.Unlock()
	if start {
		// 没人跑：提问先广播（另一端得看到"手机端刚问了什么"），执行器立刻
		// 取走队首——就是它。广播同步做，提交响应里的 seq 才是这一条的真实
		// 序号（前端拿它当订阅游标）。
		t.announced = true
		m.publish(acpSession(id), eventbus.TypeUserMessage, t.id, t.origin, map[string]any{
			"text": t.text, "images": len(t.imgs), "imageIds": imageIDs(t.imgs),
		})
		go m.dispatchTurn(id)
		return statusRunning, position, nil
	}
	// 排队中：广播给两端——各自把这条标成「排队中 · 第 N 位」。
	m.publish(acpSession(id), eventbus.TypeTurnQueued, t.id, t.origin, map[string]any{
		"position": position, "text": t.text, "images": len(t.imgs), "imageIds": imageIDs(t.imgs),
	})
	// 再补一份队列快照：另一端的本地视图可能已经漏了别的项（它自己排过、
	// 又撤过），快照是权威的那一份。
	m.broadcastQueue(id)
	return statusQueued, position, nil
}

// dispatchTurn 是这条会话的队列执行者：串行取队首，一轮跑完再跑下一条。
// 队列空了就退出（不留常驻 goroutine）；下次有请求再起一个。
//
// 与 Send 共用同一把会话锁：同一 thread 同时只有一轮在跑（C3）。排队项的
// turnId 是入队时定的，跑的时候还是它——前端按它指认气泡、停止与撤队。
func (m *Manager) dispatchTurn(id string) {
	for {
		m.mu.Lock()
		q := m.queues[id]
		if q == nil {
			delete(m.dispatching, id)
			m.mu.Unlock()
			return
		}
		t := q.peek()
		if t == nil {
			delete(m.dispatching, id)
			m.mu.Unlock()
			return
		}
		// 队首超时：丢掉（超过十分钟还没轮到，不该突然开跑）。
		if time.Since(t.enqueuedAt) > queueTTL {
			q.pop()
			m.mu.Unlock()
			m.publish(acpSession(id), eventbus.TypeTurnCanceled, t.id, t.origin, map[string]any{
				"reason": "等太久了，已取消",
			})
			continue
		}
		// 队列暂停：停在队首前等继续（执行器退出，恢复时再起）。
		if q.isPaused() {
			delete(m.dispatching, id)
			m.mu.Unlock()
			return
		}
		q.pop()
		m.mu.Unlock()
		// 这条已经离开队列（要开跑了）：广播快照，两端把它从排队条里去掉。
		m.broadcastQueue(id)

		// 跑这一轮。先拿会话锁：Send（阻塞式那条路）可能正占着。
		mu := m.threadLock(id)
		mu.Lock()
		// 提问本身先广播——另一端得看到"手机端刚问了什么"，否则那边只会莫名
		// 其妙多出一段回答（契约 §2.4 的 user.message）。立即开跑的那一条在
		// 提交时就广播过了，这里不重复。
		if !t.announced {
			m.publish(acpSession(id), eventbus.TypeUserMessage, t.id, t.origin, map[string]any{
				"text": t.text, "images": len(t.imgs), "imageIds": imageIDs(t.imgs),
			})
		}
		rctx := t.ctx
		if rctx == nil {
			rctx = context.Background()
		}
		if _, err := m.sendTurn(rctx, id, t.id, t.text, t.imgs, TurnHooks{}, t.origin); err != nil {
			log.Printf("[智能体] thread %s 这一轮失败: %v", id, err)
		}
		mu.Unlock()
	}
}

// kickQueue 看看这条会话还有没有排队项要跑：有、没人跑、队列没暂停，就起
// 执行器。每一轮收尾时都调它——否则「跑完时队列正好暂停着」这种情况，队列
// 会一直停在原地没人接手。
func (m *Manager) kickQueue(id string) {
	m.mu.Lock()
	q := m.queues[id]
	if q == nil || q.len() == 0 || q.isPaused() ||
		m.threadBusyLocked(id) || m.dispatching[id] {
		m.mu.Unlock()
		return
	}
	m.dispatching[id] = true
	m.mu.Unlock()
	go m.dispatchTurn(id)
}

// threadBusyLocked 判断这个会话此刻有没有轮次在跑（调用方须持有 m.mu）。
func (m *Manager) threadBusyLocked(id string) bool {
	lv := m.live[id]
	return lv != nil && lv.turnID != ""
}

// QueueSnapshot 是队列快照的对外形状。
type QueueSnapshot struct {
	// Items 是排队中的问题（位次从 1 起，与入队时的位次一致）。
	Items []queuedTurnView `json:"items"`
	// Paused 为真表示队列被暂停：执行器停在队首前。
	Paused bool `json:"paused"`
}

// QueueSnapshot 返回这条会话的服务端队列快照（排队项 + 暂停状态）。
// 两端拿到的是同一份——排队状态是服务端的，不是某一端的本地内存。
func (m *Manager) QueueSnapshot(id string) QueueSnapshot {
	m.mu.Lock()
	q := m.queues[id]
	m.mu.Unlock()
	if q == nil {
		return QueueSnapshot{Items: []queuedTurnView{}}
	}
	return QueueSnapshot{Items: q.snapshot(), Paused: q.isPaused()}
}

// CancelQueued 撤掉一个还没开跑的排队项。撤不掉（已经开跑或不在队列里）
// 就如实报错，不假装成功。
func (m *Manager) CancelQueued(id, turnID string) error {
	turnID = strings.TrimSpace(turnID)
	if turnID == "" {
		return errors.New("缺少 turnId：撤队要指明撤哪一条")
	}
	m.mu.Lock()
	q := m.queues[id]
	m.mu.Unlock()
	if q == nil {
		return errors.New("这条会话没有排队中的问题")
	}
	t := q.remove(turnID)
	if t == nil {
		return errors.New("这条已经开跑了，撤不掉了")
	}
	m.publish(acpSession(id), eventbus.TypeTurnCanceled, t.id, t.origin, map[string]any{
		"reason": "已撤掉",
	})
	// 位次顺延了：广播快照，两端按同一份重画（光撤掉那一项，两端算出来的
	// 位次可能不一样）。
	m.broadcastQueue(id)
	return nil
}

// MoveQueued 把一条排队项挪到指定位次（position 从 1 起，1 = 队首）。
//
// 位次是服务端的：挪完广播一份队列快照，两端按同一份重画——不各算各的，
// 否则"提到队首"在另一端看着像没生效。
func (m *Manager) MoveQueued(id, turnID string, position int) error {
	turnID = strings.TrimSpace(turnID)
	if turnID == "" {
		return errors.New("缺少 turnId：挪哪一条得说清楚")
	}
	m.mu.Lock()
	q := m.queues[id]
	m.mu.Unlock()
	if q == nil {
		return errors.New("这条会话没有排队中的问题")
	}
	if q.moveTo(turnID, position) == nil {
		return errors.New("这条已经开跑了，挪不动了")
	}
	m.broadcastQueue(id)
	return nil
}

// EditQueued 改一条排队项的文字（turnId、位次与图片都不动）。
//
// 改的是服务端队列里的那一份：只改前端的话，另一端看到的还是旧内容。
func (m *Manager) EditQueued(id, turnID, text string) error {
	turnID = strings.TrimSpace(turnID)
	if turnID == "" {
		return errors.New("缺少 turnId：改哪一条得说清楚")
	}
	m.mu.Lock()
	q := m.queues[id]
	m.mu.Unlock()
	if q == nil {
		return errors.New("这条会话没有排队中的问题")
	}
	if strings.TrimSpace(text) == "" {
		return errors.New("内容不能为空：把这条撤掉重发吧")
	}
	if !q.editText(turnID, text) {
		return errors.New("这条已经开跑了，改不了了")
	}
	m.broadcastQueue(id)
	return nil
}

// broadcastQueue 广播这条会话的队列快照（items + paused）。
//
// 队列的结构性变化（入队、撤掉、改文字、挪位次、暂停、开跑）一律走这里：
// 两端拿到的是同一份快照，位次与内容不会各算各的。
func (m *Manager) broadcastQueue(id string) {
	snap := m.QueueSnapshot(id)
	m.publish(acpSession(id), eventbus.TypeTurnQueue, "", eventbus.Origin{}, map[string]any{
		"items": snap.Items, "paused": snap.Paused,
	})
}

// SetQueuePaused 暂停/继续这条会话的队列（暂停时执行器停在队首前）。
func (m *Manager) SetQueuePaused(id string, paused bool) error {
	m.mu.Lock()
	q := m.queues[id]
	if q == nil {
		q = &turnQueue{}
		m.queues[id] = q
	}
	q.setPaused(paused)
	m.mu.Unlock()
	m.broadcastQueue(id)
	if !paused {
		// 继续：队列里有东西且没人跑的话，把执行器叫起来。
		m.kickQueue(id)
	}
	return nil
}

// sendTurn 是 Send 的实现：轮次 id 与发起端身份由调用方给。
//
// **调用方须持有该会话的串行锁**（m.threadLock）：同一 thread 同时只有一轮
// 在跑是既有语义（C3），锁由调用方拿——Send 阻塞拿，队列执行器（dispatchTurn）
// 同样阻塞拿。放在调用方是为了让两条路共用同一把锁：排队的那一轮真正开跑时
// 要等 Send 那一轮跑完。
//
// turnID 必须由调用方定：提交式接口在提交时就把 id 发给前端了，执行时
// 用的必须还是同一个 id（停止按它精确指认，见 EVENTS-API.md §2.2）。
// origin 用来给广播出去的事件带上发起端身份（clientId / device），
// 让另一端能标"来自手机端"。
func (m *Manager) sendTurn(ctx context.Context, id, turnID, text string, imgs []Image, hooks TurnHooks, origin eventbus.Origin) (TurnResult, error) {
	c := m.cfgFn().Normalized()
	if !c.Enabled {
		return TurnResult{}, errors.New("智能体功能未开启（设置 → 智能体）")
	}
	if strings.TrimSpace(text) == "" && len(imgs) == 0 {
		return TurnResult{}, errors.New("消息为空")
	}

	// 摘掉调用方 ctx 的取消信号：断线不再中止这一轮（理由见 Send 的说明）。
	// WithoutCancel 只保留 ctx 上的值（trace id 等），取消与截止时间都去掉。
	// 真正能中止这一轮的只剩两处：内核关闭（下面把 cancel 注册进
	// m.turnCancels）与用户按停止（StopTurn → conn.Cancel）。
	tctx, tcancel := context.WithCancel(context.WithoutCancel(ctx))
	m.mu.Lock()
	m.turnCancels[id] = tcancel
	m.mu.Unlock()
	defer func() {
		tcancel()
		m.mu.Lock()
		delete(m.turnCancels, id)
		m.mu.Unlock()
	}()

	m.mu.Lock()
	th, ok := m.threads[id]
	m.mu.Unlock()
	if !ok {
		return TurnResult{}, fmt.Errorf("未找到 thread %s", id)
	}
	// 新一轮从干净的累积开始：清掉上一轮异常残留或 turn.queued 这类没开跑就
	// 终止的事件（正常情况下上一轮收尾时已清过）。只清不属于本轮的累积——
	// SubmitTurn 已在进 sendTurn 前广播了本轮的 user.message，别把它抹掉。
	m.dropStaleTurnLog(id, turnID)
	agentCfg, avail := c.Agent(th.Agent)
	if !avail {
		return TurnResult{}, fmt.Errorf("thread 绑定的智能体 %q 已删除或停用", th.Agent)
	}

	lv, degraded, err := m.ensureLive(ctx, th, agentCfg, hooks)
	if err != nil {
		return TurnResult{}, err
	}
	if !lv.proc.alive() {
		return TurnResult{}, errors.New("agent 连接已断开，请重试")
	}

	// 轮前快照：git 仓库用无侵入基线，非 git 目录退化为副本。快照失败不阻塞
	// 本轮，只把“为什么不能还原”写进改动摘要（UI 明说，不假装成功）。
	// 会议席位跳过：会议只读，且同一目录可能被多个参会者轮流跑，快照既无意义
	// 又会把大目录整份复制一遍。
	var snap *turnSnapshot
	var snapErr error
	if th.MeetingID == "" {
		snap, snapErr = beginTurnSnapshot(th.Cwd, m.snapshotBase(), id, turnID)
		if snapErr != nil {
			log.Printf("[智能体] thread %s 轮前快照失败: %v", id, snapErr)
		} else if m.workspaceBusy(th.Cwd) {
			snap.meta.Note = joinNote(snap.meta.Note, "同一目录还有别的会话在跑，本次改动的归属可能混在一起")
		}
	}

	// turn 结束信号：pump 收尾与权限审批撤卡共用（权限钩子在 SDK 的请求
	// goroutine 上读到它，感知 turn 已结束即自动撤卡）。
	turnDone := make(chan struct{})
	m.mu.Lock()
	lv.turnDone = turnDone
	// 记下当前正在跑的轮次：停止（POST .../stop）按 turnId 精确指认，
	// 传错 id 时要能说清"正在跑的不是这一轮"（EVENTS-API.md §2.2）。
	lv.turnID = turnID
	lv.stopping.Store(false)
	if lv.stopTimer != nil {
		lv.stopTimer.Stop()
		lv.stopTimer = nil
	}
	th.State = StateRunning
	th.TurnStartedAt = time.Now()
	if th.Title == "" {
		// 首轮定标题：取第一条消息的第一个非空行，去掉列表/标题符号并折叠空白，
		// 截到列表行放得下的长度。比整段前 40 字更像"标题"，也不需要额外模型调用。
		th.Title = titleFromMessage(text)
	}
	m.mu.Unlock()

	// 这一轮刚开始就记一份「现场」（见 inflight.go）：用户发了什么、agent 答到哪。
	//
	// 为什么必须提前记：这一轮的 user/assistant 正文原本要到轮末 appendTurnLocked
	// 才写进投影。轮中途进程退出（内核被杀、服务重启、崩溃）时那一段永不执行
	// → 这一轮问的什么、答到哪，整轮蒸发；重开看到的是一条空会话（历史上还留下过
	// 「有标题、messages 为空」的半截状态——标题被别处更早的 saveLocked 顺带写盘）。
	// 现场只写独立小文件，主投影的顺序与内容完全不动（正常轮次的语义不能变）。
	//
	// 放在锁外：写文件是 IO，不该占着 m.mu 让别的会话排队。
	m.writeInflight(th, turnID, text, imageFileIDs(imgs))

	// skillName 记这一轮实际带出去的技能名（空 = 没带）：送达成功后据此记账，
	// 下次同一会话命中同一技能就只发续行提醒，不再重复正文。
	var skillName string
	// prompt 块：图片在前、文本在后（与主聊天"图片先注入"的惯例一致）。
	blocks := make([]acp.ContentBlock, 0, len(imgs)+1)
	for _, img := range imgs {
		blocks = append(blocks, acp.ImageBlock(base64.StdEncoding.EncodeToString(img.Data), img.MIME))
	}
	blocks = append(blocks, acp.TextBlock(text))

	// 工作区说明：agent 看不到"工作区"这个概念，只会自己扫目录。每个会话（以及
	// 目录清单变化后）第一轮带一段说明告诉它本会话到底包含哪些文件夹。
	brief, briefFp := m.workspaceBrief(th, lv.proc)
	m.mu.Lock()
	injectBrief := brief != "" && (th.BriefedSession != th.SessionID || th.BriefedDirs != briefFp)
	handoff := th.Handoff
	m.mu.Unlock()
	if injectBrief {
		blocks = append([]acp.ContentBlock{acp.TextBlock(brief)}, blocks...)
	}
	if handoff != "" {
		blocks = append([]acp.ContentBlock{acp.TextBlock(handoff)}, blocks...)
	}
	// 回复语言：外部 agent 没有 Friday 的系统提示词，规则得随 prompt 块带过去，
	// 否则外部 agent 会按它自己的默认语言回答。内置 agent 走的是同一个 Brain
	// （规则已在系统提示词里），不重复注入——否则它的提问正文里会多出一段
	// 本该是规则的东西。
	if !agentCfg.Builtin {
		blocks = append([]acp.ContentBlock{acp.TextBlock(agent.LanguageRule(m.language()))}, blocks...)
		// 技能正文同理：外部 agent 收不到 Friday 的系统提示词，命中技能的轮次
		// 把正文随问题带过去，它不必知道 Friday 有技能这回事。
		// 内置 agent 不走这条——它的技能由 Brain 注入系统提示词（brain.go 的
		// resolveSkill），这里再带一份就成了同一份正文出现两次。
		//
		// 同一会话里同一技能只发一次正文：正文随用户消息进 agent 的会话历史，
		// 每轮叠一份会让上下文线性膨胀。之后每轮只带一行续行提醒
		// （agent 仍知道按哪份规范做事）。换会话时重新发——agent 侧上下文已重置。
		store, auto := m.skillStore()
		if e := resolveSkill(text, store, auto); e != nil {
			m.mu.Lock()
			sentSession := th.SkillSentSession
			sentName := th.SkillSentName
			m.mu.Unlock()
			var block string
			if sentSession == th.SessionID && sentName == e.Name() {
				block = skillRemindBlock(e)
			} else {
				block = skillBlock(e)
			}
			if block != "" {
				blocks = append([]acp.ContentBlock{acp.TextBlock(block)}, blocks...)
				skillName = e.Name()
			}
		}
	}
	briefSession := th.SessionID

	// 事件由进程级常驻泵按 sessionId 分发（M-6）：这里只登记本轮接收器，
	// Prompt 返回后立刻摘掉——之后迟到的通知没有接收方，泵会丢弃。
	//
	// 接收器的钩子在这里接上事件总线：一轮的增量/思考/步骤全部经总线广播，
	// 桌面端与手机端各读各的那条流（同一 session key），渲染出的时间线
	// 必然一致（EVENTS-API.md §2.4）。hooks 是调用方自己的旁路钩子
	// （进程内消费者），与总线互不影响。
	// 广播用的钩子：重试这类生命周期消息要走总线，别的端也得看见。
	turnHooks := m.turnHooks(hooks, acpSession(id), turnID, origin)
	// 回答每 flush 一段就把「已产出的正文」续写进现场（见 inflight.go）：
	// 这一轮中途进程被带走时，重启后靠它还原「答到哪」。
	// 钩子包一层：原文照投（事件总线要原样转发），另把累计正文续写进现场。
	baseOnText := turnHooks.OnText
	var answerMu sync.Mutex
	var answerBuf strings.Builder
	turnHooks.OnText = func(t string) {
		if baseOnText != nil {
			baseOnText(t)
		}
		answerMu.Lock()
		answerBuf.WriteString(t)
		answer := answerBuf.String()
		answerMu.Unlock()
		m.appendInflightAnswer(th, turnID, answer)
	}
	sink := newTurnSink(turnHooks, th.Agent)
	lv.addSink(sink)

	// 这一轮真的开始了：广播 turn.start，订阅端据此把"排队中"的气泡切到
	// "正在回答"。广播放在 Prompt 之前——排队中的那一轮与正在跑的这一轮
	// 在前端是两条不同的状态，边界要清楚。
	m.publish(acpSession(id), eventbus.TypeTurnStart, turnID, origin, nil)

	// 静默看门狗：agent 收下这一轮却迟迟不吐任何 update（opencode 实测会卡在
	// 自己的模型调用上，最后既不报错也不出字）时，先给一条"没回音"的状态帧——
	// 用户面对的不再是一片安静，而是"它在等什么、可以做什么"（V-2）。
	// 注意这只是提醒：单轮不设时限（长任务可能跑几个小时），只有用户停止或
	// 客户端断开才会中止这一轮。
	silenceTimer := time.AfterFunc(turnSilenceNotice, func() {
		if !sink.sawNothing() {
			return
		}
		if agentCfg.Builtin {
			// 内置会话没有"到终端跑一次 friday"这一步可行动作：它的等待全在模型调用上，
			// 所以把线索指向密钥/额度与「设置 → 模型服务」。
			hooks.status(fmt.Sprintf("内置 %s 收到这一轮后 %d 秒没有任何回音："+
				"多半在等模型响应，也可能是密钥或额度不可用（设置 → 模型服务）。可以先停止这一轮。",
				th.Agent, int(turnSilenceNotice/time.Second)))
			return
		}
		hooks.status(fmt.Sprintf("%s 收到这一轮后 %d 秒没有任何回音：可能在等模型响应，也可能卡在登录/额度。"+
			"可以先停止这一轮，或到终端跑一次 %s 看它是否可用。",
			th.Agent, int(turnSilenceNotice/time.Second), th.Agent))
	})
	// 尾部静默看门狗：与上面的静默看门狗互补——那边管"从头就没动静"，这边管
	// "说过话之后突然安静下来"。agent 干完活却不发 prompt 响应时，一轮会永远
	// 停在这里，最后一段文本也压在缓冲里不出现；到点先说一声，把"可以放心停止"
	// 讲清楚（停止会取消轮次并冲出残余缓冲，已收到的内容都在）。只提醒不动作。
	tailStop := make(chan struct{})
	defer close(tailStop)
	go func() {
		tick := turnTailIdleNotice / 4
		if tick < 100*time.Millisecond {
			tick = 100 * time.Millisecond // 测试把阈值改得很小时也跟得上
		}
		ticker := time.NewTicker(tick)
		defer ticker.Stop()
		for {
			select {
			case <-tailStop:
				return
			case <-turnDone:
				return
			case <-tctx.Done():
				return
			case <-ticker.C:
				if sink.sawNothing() || sink.idleFor() < turnTailIdleNotice {
					continue
				}
				hooks.status(fmt.Sprintf("%s 已 %d 分钟没有任何新输出：它可能已经干完但没正常收尾，也可能在跑一段没有输出的长任务（构建/测试）。可以先停止这一轮——已收到的内容都在，停止时会把结尾补上。",
					th.Agent, int(sink.idleFor()/time.Minute)))
				return
			}
		}
	}()
	started := time.Now()
	// 用 tctx（摘掉了调用方取消信号的）而不是 ctx：断线不该中止这一轮。
	res, promptErr := lv.proc.conn.Prompt(tctx, acp.PromptRequest{
		SessionId: lv.sessionID, Prompt: blocks,
	})
	silenceTimer.Stop()
	// busy 自愈：有的 agent 会在自己的会话里留下"活跃轮"，与 Friday 侧的轮次状态
	// 分裂（实测 MiniMax 0.7.4：ask_user 问卷回复后桥已 end_turn，runtime 却接着
	// 开新轮干活），用户再发消息就被 "Session already has an active Turn" 拒掉，
	// 从此再也说不上话。识别到这类 busy：先 session/cancel 掐掉 agent 侧的孤儿轮
	// （它的产出已经收不回来了，但落盘的文件还在），稍候把这条消息原样重发一次；
	// 仍被拒就把错误如实交回，并说明已自救过。
	if promptErr != nil && activeTurnBusy(promptErr) && tctx.Err() == nil && !lv.stopping.Load() {
		log.Printf("[智能体] %s 报会话忙（agent 侧仍有活跃轮）：先取消它再重发一次", th.Agent)
		_ = lv.proc.conn.Cancel(context.Background(), acp.CancelNotification{SessionId: lv.sessionID})
		select {
		case <-tctx.Done():
		case <-time.After(busyRetryDelay):
		}
		if tctx.Err() == nil && lv.proc.alive() {
			res, promptErr = lv.proc.conn.Prompt(tctx, acp.PromptRequest{
				SessionId: lv.sessionID, Prompt: blocks,
			})
			if promptErr == nil {
				log.Printf("[智能体] %s 取消活跃轮后重发成功", th.Agent)
			}
		}
		// 取消解不开的 busy（MiniMax 问卷挂起时停在 waiting-for-user，它不认
		// session/cancel）只能整条连接重建：杀掉进程、重新拉起并按 session/load
		// 重接这条会话，把用户从"从此再也说不上话"里捞出来。重建后同一份消息
		// 再发一次，其他会话下一轮会自动重接，不受影响。
		if promptErr != nil && activeTurnBusy(promptErr) && tctx.Err() == nil && !lv.stopping.Load() {
			log.Printf("[智能体] %s 取消后仍报会话忙，重建连接再试一次", th.Agent)
			m.killLive(id, "agent 侧轮次卡死，重建连接")
			newLv, _, lerr := m.ensureLive(tctx, th, agentCfg, hooks)
			switch {
			case lerr != nil:
				promptErr = fmt.Errorf("agent 侧轮次卡死，重建连接失败: %v（原错误: %w）", lerr, promptErr)
			case newLv == nil || !newLv.proc.alive():
				promptErr = fmt.Errorf("agent 侧轮次卡死，重建连接后进程未就绪（原错误: %w）", promptErr)
			default:
				lv = newLv
				m.mu.Lock()
				lv.turnDone = turnDone
				lv.stopping.Store(false)
				m.mu.Unlock()
				lv.addSink(sink)
				res, promptErr = lv.proc.conn.Prompt(tctx, acp.PromptRequest{
					SessionId: lv.sessionID, Prompt: blocks,
				})
				if promptErr == nil {
					log.Printf("[智能体] %s 重建连接后重发成功", th.Agent)
				} else if activeTurnBusy(promptErr) {
					promptErr = fmt.Errorf("已重建 agent 连接并重发一次，仍被拒绝: %w", promptErr)
				}
			}
		}
	}
	// 链路故障的重试：agent 进程崩了 / 对端把管道掐了时，这一轮其实没开始
	// （用户要的只是把这句话发出去）。额度用完之类的错误不重试——判据见 retry.go。
	var retries int
	if promptErr != nil {
		res, lv, promptErr, degraded, retries = m.retryPrompt(tctx, id, th, agentCfg, turnHooks,
			lv, turnID, turnDone, sink, blocks, res, promptErr, degraded)
	}
	m.settleTurn(lv) // 先把已入队的事件排空，再摘接收器（否则结尾文本会丢）
	close(turnDone)
	sink.finish()
	elapsed := time.Since(started)

	// 轮末算改动：即使本轮失败/中止也算（agent 可能已经改了盘）。
	var turnChanges *TurnChanges
	if snap != nil {
		turnChanges = snap.Finish()
		m.pruneSnapshots(id, 30)
	} else {
		note := "本轮没有快照"
		if snapErr != nil {
			note += "：" + snapErr.Error()
		}
		turnChanges = &TurnChanges{
			TurnID: turnID, At: time.Now(), Snapshot: false, Note: note,
		}
	}

	// 说明送达成功才记账：失败的那轮下次还会带
	if injectBrief && promptErr == nil {
		m.mu.Lock()
		if current, ok := m.threads[id]; ok {
			current.BriefedSession = briefSession
			current.BriefedDirs = briefFp
			if serr := m.saveLocked(); serr != nil {
				log.Printf("[智能体] 工作区说明记账失败: %v", serr)
			}
		}
		m.mu.Unlock()
	}
	// 技能正文记账同样只在送达成功后做：失败的那轮没真正送到 agent，
	// 下次还要再发一遍正文（漏发会让 agent 拿不到规范）。
	if skillName != "" && promptErr == nil {
		m.mu.Lock()
		if current, ok := m.threads[id]; ok {
			current.SkillSentSession = briefSession
			current.SkillSentName = skillName
			if serr := m.saveLocked(); serr != nil {
				log.Printf("[智能体] 技能正文记账失败: %v", serr)
			}
		}
		m.mu.Unlock()
	}
	// 交接摘要同样只在送达成功后清空；失败保留，下一轮还能带上。
	if handoff != "" && promptErr == nil {
		m.mu.Lock()
		if current, ok := m.threads[id]; ok && current.Handoff == handoff {
			current.Handoff = ""
			if serr := m.saveLocked(); serr != nil {
				log.Printf("[智能体] 交接摘要清理失败: %v", serr)
			}
		}
		m.mu.Unlock()
	}

	// 单轮不设时限：能中止这一轮的只有两处——用户按停止（Stop 的
	// session/cancel）与内核关闭（tctx 被 cancel）。**客户端断开不再算中止**
	//（语义变更见 Send 的说明）：关页面只是没人看着，生成照跑、结果照常
	// 广播给所有订阅者。
	aborted := tctx.Err() != nil
	stopped := lv.stopping.Load()
	if aborted && promptErr != nil {
		_ = lv.proc.conn.Cancel(context.Background(), acp.CancelNotification{SessionId: lv.sessionID})
		m.killLive(id, "本轮被中止，回收进程") // 内核要收了，这一轮没人接收结果
	}
	interrupted := aborted || (stopped && promptErr != nil)
	abortNote := ""
	abortNoteTail := ""
	// 一整轮什么都没吐就被中止：把 agent 自己的 stderr 尾巴带出来，否则用户只能
	// 看到"连接已断开"，猜不到是 agent 内部报错（opencode 的模型调用失败就是这样
	// 悄悄挂掉的）。
	if interrupted && sink.allText() == "" {
		if tail := firstLine(lv.proc.stderrTail(4)); tail != "" {
			abortNoteTail = "；agent 侧 stderr 尾部：" + tail
		}
	}
	switch {
	case !interrupted:
	case stopped:
		abortNote = "被用户停止"
	default:
		abortNote = "内核关闭，本轮中止"
	}
	abortNote += abortNoteTail

	m.mu.Lock()
	if lv.stopTimer != nil {
		lv.stopTimer.Stop()
		lv.stopTimer = nil
	}
	lv.turnDone = nil
	lv.turnID = ""                 // 这一轮结束了：停止接口据此判断"没有正在跑的轮次"
	current, keep := m.threads[id] // turn 进行中被删除则不再写投影
	if keep {
		current.State = StateIdle
		current.TurnStartedAt = time.Time{}
		current.UpdatedAt = time.Now()
	}
	m.mu.Unlock()
	// 这一轮腾手了：队列里还有排队的项就把它叫起来（暂停中的队列除外）。
	// 不叫的话，排队项会一直躺在队列里没人跑——比如上一轮跑完时队列正好
	// 处于暂停状态，恢复后得有人接手。
	m.kickQueue(id)

	result := TurnResult{
		Ms:      elapsed.Milliseconds(),
		Changes: turnChanges.Summary(),
		Blocks:  sink.blocks(),
	}
	if res.Usage != nil { // 错误路径下 res 为零值，Usage 为 nil
		result.In = int64(res.Usage.InputTokens)
		result.Out = int64(res.Usage.OutputTokens)
		if res.Usage.CachedReadTokens != nil {
			result.CacheRead = int64(*res.Usage.CachedReadTokens)
		}
		if res.Usage.CachedWriteTokens != nil {
			result.CacheWrite = int64(*res.Usage.CachedWriteTokens)
		}
	}
	// 响应级没有 usage 的 agent（白名单，见 usage_caps.go）：用本轮 usage_update
	// 里累加的真实用量补上——取消的轮次也能拿到已发生的那几次模型调用。
	if result.In == 0 && result.Out == 0 {
		if m := sink.metaTotals(); m.In > 0 || m.Out > 0 {
			result.In, result.Out = m.In, m.Out
			result.CacheRead, result.CacheWrite = m.CacheRead, m.CacheWrite
		}
	}
	var runErr error
	var errText string
	switch {
	case promptErr == nil:
		result.Answer = sink.allText()
		result.StopReason = string(res.StopReason) // cancelled 不判失败（C8）
	case aborted:
		result.Answer = sink.allText()
		result.StopReason = "cancelled" // 客户端断开/用户停止；单轮无时限，不再有 timeout
	case stopped:
		// 停止指令未生效、兜底强杀：按用户取消收尾，不算崩溃。
		result.Answer = sink.allText()
		result.StopReason = "cancelled"
	default:
		// 内置会话没有子进程，也没有"连接中断"这一说：把大脑给的原始错误直接端出来，
		// 附一个空的 stderr 只会让人去查根本没存在过的日志。外部 agent 同理——
		// stderr 为空时不写这段，免得报错里出现"（stderr: ）"。
		tail := firstLine(lv.proc.stderrTail(4))
		retryNote := ""
		if retries > 0 {
			retryNote = fmt.Sprintf("（已重试 %d 次仍失败）", retries)
		}
		if agentCfg.Builtin {
			runErr = fmt.Errorf("内置 %s 这一轮失败: %v%s", th.Agent, promptErr, retryNote)
		} else if tail == "" {
			runErr = fmt.Errorf("agent 连接中断: %v%s", promptErr, retryNote)
		} else {
			runErr = fmt.Errorf("agent 连接中断: %v（stderr: %s）%s", promptErr, tail, retryNote)
		}
		result.StopReason = "error"
		errText = runErr.Error()
	}

	if keep {
		m.mu.Lock()
		var files []string
		for _, img := range imgs {
			if img.ID != "" {
				files = append(files, img.ID)
			}
		}
		m.appendTurnLocked(current, text, files, result, degraded, abortNote, promptErr != nil && !interrupted, errText)
		// 投影此刻覆盖到的事件序号（轮末收尾事件 turn.end 在落盘之后才广播，不算
		// 在内）。与落盘放在同一把锁里：读投影的人拿到的「内容 + 序号」必然配套。
		m.projSeqs[id] = m.seqs[acpSession(id)]
		// 上下文占用：只认 agent 自报的 usage_update（ACP 的 M-5 通道）。
		//
		// Friday 不替 agent 推算占用，两条理由：
		// ① ACP 官方的 Session Context Size and Cost RFD 明确否决了「客户端
		//    自己算」——客户端不知道 agent 的 tokenizer、窗口大小与模型路由；
		// ② 各家 agent 的 PromptResponse.Usage 是「这一轮花了多少」（整轮内
		//    多次模型调用的累计：0.8.4 一轮 cacheRead 1.2M），不是「窗口里现在
		//    有多少」，两者混起来会算出 242% 这种荒谬值（真实教训）。
		// agent 不报就只写窗口，前端显示「占用未上报」——宁可缺一块，也不给错数。
		used, size, cost, _ := sink.context()
		if size == 0 {
			size = contextLimitFor(lv.getModelState())
		}
		if size > 0 {
			current.ContextSize = size
			if used > 0 && used <= size {
				current.ContextUsed = used
			}
		}
		if cost > 0 {
			current.ContextCost = cost
		}
		// 最近一轮的用量：与窗口占用分开放（ACP 的两条通道）。这一轮没报用量
		// （取消/失败最常见）就保留上一轮的，不清空。
		if result.In > 0 || result.Out > 0 {
			current.TurnUsage = &TurnUsage{In: int(result.In), Out: int(result.Out),
				CacheRead: int(result.CacheRead), CacheWrite: int(result.CacheWrite)}
		}
		if serr := m.saveLocked(); serr != nil {
			log.Printf("[智能体] 投影落盘失败: %v", serr)
		}
		m.mu.Unlock()
		if keep {
			// 会话记录是投影的导出物：每轮结束整份重写一次，agent 随时能读全量历史。
			m.rewriteRecordFor(id)
		}
	}
	// 这一轮已经收尾了（正文已落进投影，或会话已被删），现场可以撤掉——
	// 下次启动不该把这一轮再还原一遍。放在落盘之后：先落成功再撤现场，
	// 中途失败就留着现场（宁可多还原一次，也别把「已发生的内容」弄丢）。
	m.clearInflight(id)

	// 记账：维度 acp:<agent>。金额恒缺失（配额在对面，实测 cost.amount=0），
	// 成本页按现有未知模型口径显示。
	// 内置会话不在这里记：那一轮的 token 由框架逐次模型调用记在 origin=acp 桶里
	// （带真实模型名），这里再记一次就是双份账。
	if !agentCfg.Builtin {
		usage.Record(usage.Call{
			Model: "acp:" + th.Agent, Session: "acp:" + id, Origin: "agent",
			In: result.In, Out: result.Out,
			// 缓存读写一起记：In 是「未命中缓存的输入」，总输入 = In + 缓存读写，
			// 漏了缓存这一段，账本里的输入会低于 agent 真正送进模型的量。
			CacheRead: result.CacheRead, CacheWrite: result.CacheWrite,
		})
	}

	log.Printf("[智能体] 轮次结束 thread=%s agent=%s 用时=%s 原因=%s tokens=%d/%d",
		id, th.Agent, elapsed.Round(time.Second), result.StopReason, result.In, result.Out)
	m.notifyTurnEnd(turnNotice{threadID: id, agent: th.Agent, turnID: turnID,
		reason: result.StopReason, elapsed: elapsed, changes: turnChanges,
		userStopped: stopped, note: abortNote, errText: errText})
	m.armIdle(lv.ps.key)

	// 收尾广播：这一轮的最后一个事件。两端都靠它把"正在回答"的气泡收尾
	//（挂上 token 汇总、结束打字机）。放在最后：前面所有增量都已经投出去了。
	turn := map[string]any{"in": result.In, "out": result.Out, "ms": result.Ms}
	if result.StopReason != "" && result.StopReason != "end_turn" {
		turn["stopped"] = result.StopReason
	}
	if runErr != nil {
		m.publish(acpSession(id), eventbus.TypeTurnError, turnID, origin, map[string]any{
			"error": errText,
		})
	} else {
		m.publish(acpSession(id), eventbus.TypeTurnEnd, turnID, origin, map[string]any{
			"turn": turn,
		})
	}
	// 这一轮的正文已全部落进投影，累积的轮内事件也随之作废：中途打开的客户端
	// 从投影 + 投影序号就能拿到全部内容。放在收尾事件之后：最后一条（turn.end /
	// turn.error）也包含在内，客户端按最后的序号续订不会重放它。
	m.clearTurnLog(id)

	// 目标模式轮末钩子：只在正常收尾（end_turn / 用户停止）后推进。异常中断
	// 不自动续——目标保持原状，等用户 resume 或手动发消息后的轮末再续。
	// 预算与轮数是系统硬约束（到限即停），完成与否由模型按验收纪律申报
	//（internal/goal 的标记协议），用户手动停止置 paused（暂停归用户）。
	if keep && (runErr == nil || stopped) {
		m.mu.Lock()
		if g := current.Goal; g != nil {
			advanced := false
			if stopped {
				// 用户手动叫停：暂停归用户（Codex 同款），本轮之后不再自动续。
				// 被打断的这轮不计入轮数。
				g.Status = GoalPaused
				g.UpdatedAt = time.Now()
			} else {
				g.TokensUsed += result.In + result.Out
				g.Rounds++
				g.UpdatedAt = time.Now()
				state, body := goal.ParseAnswer(result.Answer)
				switch state {
				case goal.StateAchieved:
					g.Status = GoalComplete
				case goal.StateStalled:
					g.BlockedRun++
					if g.BlockedRun >= goal.BlockedThreshold {
						g.Status = GoalBlocked
					} else {
						advanced = true
					}
				default:
					g.BlockedRun = 0
					advanced = true
				}
				if advanced && g.TokenBudget > 0 && g.TokensUsed >= g.TokenBudget {
					g.Status = GoalLimited
					advanced = false
				}
				if advanced && g.Rounds >= goalMaxRounds(g) {
					g.Status = GoalLimited
					advanced = false
				}
				// 进展摘要喂下一轮（只留最近 6 条，防投影膨胀）。
				g.Progress = append(g.Progress, fmt.Sprintf("第 %d 轮：%s", g.Rounds, truncateRunes(body, 200)))
				if len(g.Progress) > 6 {
					g.Progress = append([]string{}, g.Progress[len(g.Progress)-6:]...)
				}
			}
			if serr := m.saveLocked(); serr != nil {
				log.Printf("[智能体] 目标状态落盘失败: %v", serr)
			}
			snap := *g
			rounds, maxRounds := g.Rounds, goalMaxRounds(g)
			objective := g.Objective
			progress := append([]string{}, g.Progress...)
			m.mu.Unlock()
			m.publishGoal(id, &snap)
			if advanced {
				// 续轮走标准提交：服务端队列、串行、双端同步、时间线可见。
				go func() {
					prompt := goal.StepPrompt(objective, rounds+1, maxRounds, progress)
					if _, err := m.SubmitTurn(context.Background(), id, prompt, nil, eventbus.Origin{Device: "目标续跑"}); err != nil {
						log.Printf("[智能体] 目标续轮失败 thread=%s: %v", id, err)
					}
				}()
			}
		} else {
			m.mu.Unlock()
		}
	}
	return result, runErr
}

// ThreadGoal 状态词。paused/blocked/complete/limited 都是终态（不自动续轮），
// 只有 active 会推进；paused 归用户（手动停止/显式暂停），limited 归系统
//（token 预算或轮数上限），blocked 需连续 BlockedThreshold 轮 [受阻]。
const (
	GoalActive   = "active"
	GoalPaused   = "paused"
	GoalBlocked  = "blocked"
	GoalComplete = "complete"
	GoalLimited  = "limited"
)

// defaultGoalMaxRounds 是轮数上限默认值（与主会话目标引擎的 defaultGoalSteps 同源语义）。
const defaultGoalMaxRounds = 8

// ThreadGoal 是一个 ACP 会话的目标状态块：objective 挂在会话上，由 Friday
// 跨轮推进（每轮末自动排入下一轮，走标准队列），直到模型申报达成、预算/轮数
// 用尽或用户暂停。协议无关——不依赖各家 agent 实现 goal（实测只有 codex-acp 有）。
type ThreadGoal struct {
	Objective   string    `json:"objective"`
	Status      string    `json:"status"`
	TokenBudget int64     `json:"tokenBudget,omitempty"` // <=0 = 不限
	TokensUsed  int64     `json:"tokensUsed"`            // 各轮 In+Out 累计
	MaxRounds   int       `json:"maxRounds,omitempty"`   // <=0 按默认
	Rounds      int       `json:"rounds"`
	Progress    []string  `json:"progress,omitempty"`   // 每轮进展摘要，喂下一轮
	BlockedRun  int       `json:"blockedRun,omitempty"` // 连续 [受阻] 轮数（审计阈值=goal.BlockedThreshold）
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

// goalMaxRounds 取有效轮数上限。
func goalMaxRounds(g *ThreadGoal) int {
	if g.MaxRounds > 0 {
		return g.MaxRounds
	}
	return defaultGoalMaxRounds
}

// imageFileIDs 取这轮随消息发出的图片的上传 ID 列表（投影里回显原图用）。
func imageFileIDs(imgs []Image) []string {
	files := make([]string, 0, len(imgs))
	for _, img := range imgs {
		if img.ID != "" {
			files = append(files, img.ID)
		}
	}
	return files
}

// appendTurnLocked 把本轮问答追加进投影（调用方须持 m.mu）。
// degraded 为真说明本轮跑在新会话里（旧上下文丢失），插入显式标注。
func (m *Manager) appendTurnLocked(th *Thread, question string, files []string, r TurnResult, degraded bool, abortNote string, crashed bool, errText string) {
	if degraded && len(th.Messages) > 0 {
		th.Messages = append(th.Messages, Entry{Role: "note", At: time.Now(),
			Text: "agent 进程已重建，旧会话无法恢复，上下文已重置（历史记录仍可见）"})
	}
	th.Messages = append(th.Messages, Entry{
		Role: "user", Text: question, At: time.Now(), Images: len(files), Files: files,
	})
	entry := Entry{Role: "assistant", Text: r.Answer, At: time.Now(),
		In: r.In, Out: r.Out, Ms: r.Ms, CacheRead: r.CacheRead, CacheWrite: r.CacheWrite,
		Stopped: r.StopReason, Changes: r.Changes, Blocks: r.Blocks}
	if entry.Text == "" {
		entry.Text = "（本轮没有产出文本）"
	}
	th.Messages = append(th.Messages, entry)
	if abortNote != "" {
		th.Messages = append(th.Messages, Entry{Role: "note", At: time.Now(),
			Text: "本轮对话在完成前中断：" + abortNote})
	}
	if crashed {
		text := "本轮失败：" + truncateRunes(errText, 160)
		if th.Agent == config.BuiltinAgentName {
			// 内置会话没有"重新拉起进程"这一步，别指向一个不存在的进程
			text += "。下一轮会直接重新调用内置对话（模型与权限看「设置 → 模型服务 / 权限」）。"
		} else {
			text += "。下次发消息将重新拉起进程并尝试重接会话。"
		}
		th.Messages = append(th.Messages, Entry{Role: "note", At: time.Now(), Text: text})
	}
}

// Stop 取消该 thread 正在进行的一轮：先显式 session/cancel（C8），Prompt 端
// 会拿到 stopReason=cancelled 正常收尾；若 agent 不理会取消，宽限 stopKillGrace
// 后强杀进程组，保证"停止"真的停。没有 PausedTurn 机制——agent 侧会话上下文
// 还在，用户直接发下一句即可续聊（强杀后下轮按 session/load 重接）。
func (m *Manager) Stop(id string) bool {
	m.mu.Lock()
	lv, ok := m.live[id]
	sid := ""
	if th, tok := m.threads[id]; tok {
		sid = th.SessionID
	}
	if ok && sid != "" && lv.turnDone != nil {
		lv.stopping.Store(true)
		if lv.stopTimer == nil {
			turnDone := lv.turnDone
			lv.stopTimer = time.AfterFunc(stopKillGrace, func() {
				select {
				case <-turnDone:
					return // 这一轮已自行收尾
				default:
				}
				m.killLive(id, "停止指令未生效，强杀进程")
			})
		}
	}
	m.mu.Unlock()
	if !ok || sid == "" {
		// 还没建会话：本来就没在跑，前端不给按钮。
		return false
	}
	return lv.proc.conn.Cancel(context.Background(), acp.CancelNotification{SessionId: acp.SessionId(sid)}) == nil
}

// procLockWait 是能力清单/切换取值等「看一眼」的请求最多等会话串行锁多久。
// 正常情况一轮在轮末放锁，等不到就说明这一轮卡住了（进程没了、agent 不再
// 应答）。此时必须给调用方一个可重试的错误：无限等会把 HTTP 请求和前端
// 「能力加载中」永远挂着——会话越卡，越拿不到能力，连改都改不了。
// 变量而不是常量：测试要把它缩短才能覆盖超时分支。
var procLockWait = 20 * time.Second

// lockWithin 在预算内拿一把 sync.Mutex，拿不到返回错误。
// 用于可能被卡死的一轮长期占住的会话串行锁（见 ensureProc）。
func lockWithin(mu *sync.Mutex, budget time.Duration) error {
	if mu.TryLock() {
		return nil
	}
	deadline := time.NewTimer(budget)
	defer deadline.Stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-deadline.C:
			return fmt.Errorf("会话正在执行一轮，%s 内没等到它收尾（可先停止这一轮再试）", budget)
		case <-tick.C:
			if mu.TryLock() {
				return nil
			}
		}
	}
}

// ensureProc 保证 thread 有存活会话并返回它（Options/SetOption 共用）。
// 全程持 thread 串行锁：与 Send 互斥，避免和 turn 里的 ensureLive 竞争；
// 返回的 unlock 在用完后调用（顺带停掉这条连接的空闲回收计时）。
func (m *Manager) ensureProc(id string) (*live, *Thread, func(), error) {
	mu := m.threadLock(id)
	// 等会话锁带预算：与 Send 互斥是必要的，但不能无限等（见 procLockWait）。
	if err := lockWithin(mu, procLockWait); err != nil {
		return nil, nil, nil, err
	}
	c := m.cfgFn().Normalized()
	if !c.Enabled {
		mu.Unlock()
		return nil, nil, nil, errors.New("智能体功能未开启（设置 → 智能体）")
	}
	m.mu.Lock()
	th, ok := m.threads[id]
	m.mu.Unlock()
	if !ok {
		mu.Unlock()
		return nil, nil, nil, fmt.Errorf("未找到 thread %s", id)
	}
	agentCfg, avail := c.Agent(th.Agent)
	if !avail {
		mu.Unlock()
		return nil, nil, nil, fmt.Errorf("thread 绑定的智能体 %q 已删除或停用", th.Agent)
	}
	// 槽位占满/冷启动都会在这里等待（ensureLive 随 ctx 等待），必须带超时兜底
	// ——否则 chip 触发的 Options 请求在并发已满时无限期挂住，前端按钮永远置灰。
	// 预算 = 握手（含冷启动）+ 建会话 + 一点排队余量：只按握手的 10s 算，
	// 首启慢的 agent（opencode 列 skill 表就要 9s）会被这条误判成"能力拿不到"。
	ctx, cancel := context.WithTimeout(context.Background(), m.dialBudget(agentCfg))
	defer cancel()
	lv, _, err := m.ensureLive(ctx, th, agentCfg, TurnHooks{})
	if err != nil {
		mu.Unlock()
		return nil, nil, nil, err
	}
	// 用完即武装回收（带排队让位）：这条 unlock 服务能力清单/切换取值，进程
	// 之后没有轮次来重新 armIdle，只 touchProc 会让计时永远停着（槽位被占死）。
	return lv, th, func() { m.armIdle(lv.ps.key); mu.Unlock() }, nil
}

// Capabilities 返回该 thread 当前会话的统一能力清单（归一化，见 options.go）。
// 协议里没有「未建会话先查列表」的方法，会话不在时这里会拉起 agent 建会话
// ——列表是静态配置（agent 装好后不变），进程随后照常空闲回收。
//
// 快路径：会话已建且能力清单已缓存时直接读缓存返回，**不拿 thread 串行锁**
// ——锁被运行中的轮次整轮持有（Send 与读接口互斥的既有语义），拿锁就意味着
// 一轮跑多久、GET /options 就要挂多久（procLockWait 超时后 400），前端
// 「配置加载中」在长轮次期间永远转不完。缓存的刷新点（会话响应、
// config_options_update 推送、切换响应）都不经过这把锁，读它是安全的。
func (m *Manager) Capabilities(id string) ([]Capability, error) {
	if caps, ok := m.cachedCapabilities(id); ok {
		return caps, nil
	}
	lv, _, unlock, err := m.ensureProc(id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return normalizeCapabilities(lv.getOptions(), lv.getModelState(), lv.getModeState()), nil
}

// cachedCapabilities 在不碰 thread 串行锁的前提下读会话能力缓存。
// 会话未建立或清单还没缓存过（optMu 下的切片为空）时返回 ok=false，调用方
// 走 ensureProc 全流程。
func (m *Manager) cachedCapabilities(id string) ([]Capability, bool) {
	m.mu.Lock()
	lv := m.live[id]
	m.mu.Unlock()
	if lv == nil {
		return nil, false
	}
	opts := lv.getOptions()
	if len(opts) == 0 {
		return nil, false
	}
	return normalizeCapabilities(opts, lv.getModelState(), lv.getModeState()), true
}

// SetCapability 切换某项能力的取值（如 id=model, value=gpt-6.1-sol）：
// 按归一化时的 source 路由到 set_config_option / set_model / set_mode。
// 切换即时生效于会话；config-option 响应回带全量配置项，session-model /
// session-mode 响应为空、本地兜底改当前值（真值靠 agent 推送刷新）。
func (m *Manager) SetCapability(id, capID, value string) ([]Capability, error) {
	lv, th, unlock, err := m.ensureProc(id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := m.applyCapability(lv, th, capID, value); err != nil {
		return nil, err
	}
	// 手动切审批模式 = 显式覆盖工作区默认档，档位落点记录跟着刷新（见 markManualApproval）
	if capID == CapKindApprovalMode {
		m.markManualApproval(lv, th, value)
	}
	// 记住这次选择：agent 不保证把选项存进会话，重开时靠这份记录重放
	m.recordChoice(th, capID, value)
	return normalizeCapabilities(lv.getOptions(), lv.getModelState(), lv.getModeState()), nil
}

// resolveCapSource 从会话缓存重建 capID → (source, 原始 configID) 的映射
// （与 normalizeCapabilities 同规则）。
func resolveCapSource(lv *live, capID string) (source, configID string) {
	for _, o := range lv.getOptions() {
		origID, cap, ok := convertConfigOption(o.Select)
		if ok && cap.ID == capID {
			return cap.Source, origID
		}
	}
	switch capID {
	case CapKindModel:
		if lv.getModelState() != nil {
			return CapSourceSessionModel, ""
		}
	case CapKindApprovalMode:
		if lv.getModeState() != nil {
			return CapSourceSessionMode, ""
		}
	}
	return "", ""
}

// applyCapability 把某项能力切到 value，按 source 路由到对应协议方法。
// 调用方须已持该 thread 的串行锁（SetCapability 走 ensureProc，重放走 ensureSession）。
func (m *Manager) applyCapability(lv *live, th *Thread, capID, value string) error {
	source, configID := resolveCapSource(lv, capID)
	if source == "" {
		// 内置条目压根没有会话级能力项（模型与权限是全局的），这句要指出去哪儿改，
		// 只说"该 agent 不支持"会让人以为是哪台外部工具没配好。
		if lv.proc != nil && lv.proc.builtin {
			return fmt.Errorf("内置 %s 的模型与权限是全局设置（设置 → 模型服务 / 运行上限与权限），没有会话级配置项", th.Agent)
		}
		return fmt.Errorf("能力项 %q 不存在或该 agent 不支持", capID)
	}
	// 切思考强度前把会话模型显式设置一遍（best-effort）：跨版本重接的会话
	// （如 0.2.7 建的会话被 0.6.12 load）agent 侧没有"已选模型"记录，直接切
	// 会被拒（"Select a Session model before changing thinking effort"）。
	// 按当前值幂等回设不改语义；探针实测此序即可解除限制。
	if capID == CapKindThoughtLevel {
		m.ensureModelSelected(lv, th)
	}
	c := m.cfgFn().Normalized()
	handshake := time.Duration(c.HandshakeTimeoutSeconds) * time.Second
	if agentCfg, ok := c.Agent(th.Agent); ok {
		handshake = time.Duration(c.HandshakeSeconds(agentCfg)) * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), handshake)
	defer cancel()
	switch source {
	case CapSourceConfigOption:
		res, err := lv.proc.conn.SetSessionConfigOption(ctx, acp.SetSessionConfigOptionRequest{
			ValueId: &acp.SetSessionConfigOptionValueId{
				ConfigId:  acp.SessionConfigId(configID),
				SessionId: lv.sessionID,
				Value:     acp.SessionConfigValueId(value),
			},
		})
		if err != nil {
			return fmt.Errorf("切换失败: %w", err)
		}
		if len(res.ConfigOptions) > 0 {
			lv.setOptions(res.ConfigOptions)
		} else {
			lv.setCurrent(configID, value)
		}
	case CapSourceSessionModel:
		if _, err := lv.proc.conn.SetSessionModel(ctx, acp.SetSessionModelRequest{
			ModelId: acp.SessionModelId(value), SessionId: lv.sessionID,
		}); err != nil {
			return fmt.Errorf("切换失败: %w", err)
		}
		lv.setCurrentModel(value)
	case CapSourceSessionMode:
		if _, err := lv.proc.conn.SetSessionMode(ctx, acp.SetSessionModeRequest{
			ModeId: acp.SessionModeId(value), SessionId: lv.sessionID,
		}); err != nil {
			return fmt.Errorf("切换失败: %w", err)
		}
		lv.setCurrentMode(value)
	}
	return nil
}

// ensureModelSelected 把会话模型按当前值显式设置一遍（best-effort，失败只记日志
// 不阻塞——目标项自己的错误照常上浮）。minimax 0.6.12 对思考强度加了一个前置：
// 会话模型必须被显式选择过（session/new 的默认展示值与跨版本 load 重接都不算），
// 否则报 "Select a Session model before changing thinking effort"。
func (m *Manager) ensureModelSelected(lv *live, th *Thread) {
	source, configID := resolveCapSource(lv, CapKindModel)
	c := m.cfgFn().Normalized()
	handshake := time.Duration(c.HandshakeTimeoutSeconds) * time.Second
	if agentCfg, ok := c.Agent(th.Agent); ok {
		handshake = time.Duration(c.HandshakeSeconds(agentCfg)) * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), handshake)
	defer cancel()
	var err error
	switch source {
	case CapSourceConfigOption:
		cur := ""
		for _, o := range lv.getOptions() {
			_, cap, ok := convertConfigOption(o.Select)
			if ok && cap.ID == CapKindModel {
				cur = cap.CurrentValue
				break
			}
		}
		if cur == "" {
			return
		}
		_, err = lv.proc.conn.SetSessionConfigOption(ctx, acp.SetSessionConfigOptionRequest{
			ValueId: &acp.SetSessionConfigOptionValueId{
				ConfigId:  acp.SessionConfigId(configID),
				SessionId: lv.sessionID,
				Value:     acp.SessionConfigValueId(cur),
			},
		})
	case CapSourceSessionModel:
		ms := lv.getModelState()
		if ms == nil || ms.CurrentModelId == "" {
			return
		}
		_, err = lv.proc.conn.SetSessionModel(ctx, acp.SetSessionModelRequest{
			ModelId: ms.CurrentModelId, SessionId: lv.sessionID,
		})
	default:
		return
	}
	if err != nil {
		log.Printf("[智能体] 思考强度前置（显式选模型 %s）失败（忽略继续）: %v", th.Agent, err)
	}
}

// recordChoice 记下用户这次的选择并落盘（只记手动选过的，不从 agent 推送反推）。
func (m *Manager) recordChoice(th *Thread, capID, value string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if th.CapChoices == nil {
		th.CapChoices = map[string]string{}
	}
	if th.CapChoices[capID] == value {
		return
	}
	th.CapChoices[capID] = value
	if err := m.saveLocked(); err != nil {
		log.Printf("[智能体] 能力选择落盘失败: %v", err)
	}
}

// reapplyChoices 会话（重）建立后把用户上次手动选的值按回去：很多 agent 不把
// 这些选项存进 session，重开后回默认——Friday 侧的记录就是"别给我忘掉"的那份意图。
// 逐项尽力而为：agent 这版不认某个能力（清单里没有）就跳过，不因此让会话建不起来。
func (m *Manager) reapplyChoices(lv *live, th *Thread) {
	m.mu.Lock()
	choices := make(map[string]string, len(th.CapChoices))
	for k, v := range th.CapChoices {
		choices[k] = v
	}
	m.mu.Unlock()
	if len(choices) == 0 {
		return
	}
	for _, cap := range normalizeCapabilities(lv.getOptions(), lv.getModelState(), lv.getModeState()) {
		want, ok := choices[cap.ID]
		if !ok || want == "" || cap.CurrentValue == want {
			continue
		}
		if err := m.applyCapability(lv, th, cap.ID, want); err != nil {
			log.Printf("[智能体] %s 重放能力选择 %s=%s 失败: %v", th.Agent, cap.ID, want, err)
			continue
		}
		// 重放的若是审批模式，同样视为用户手动选择：覆盖工作区默认档的下发记录
		if cap.ID == CapKindApprovalMode {
			m.markManualApproval(lv, th, want)
		}
		log.Printf("[智能体] %s 已按上次的选择重放 %s=%s", th.Agent, cap.ID, want)
	}
}

// applyWorkspacePolicy 把工作区默认审批档位下发给会话。它只做“能映射就映射”：
// agent 没报 approval_mode（或取值对不上）时明确记录原因，绝不假装已经只读；
// 手动在 chips 里改过的选择由 reapplyChoices 随后覆盖，工作区档位只是默认值。
//
// 映射不到精确等价值时只朝“更保守”的方向退让一档（见 approvalTiers），并把实际落点
// 记进 PolicyValue/PolicyNote：codex 只有 read-only / workspace-write / agent /
// agent-full-access，「每次都问」只能落到 workspace-write——不写清落点的话，用户会
// 以为逐条审批在跑，而它其实只是“越界才问”（V-1/V-4）。
// 手动在 chips 里改过的选择由 reapplyChoices 随后覆盖并刷新落点记录
// （见 markManualApproval），工作区档位只是默认值。
func (m *Manager) applyWorkspacePolicy(lv *live, th *Thread) {
	m.mu.Lock()
	policy := WorkspacePolicyAsk
	if ws := m.workspaces[th.WorkspaceID]; ws != nil {
		policy = NormalizeWorkspacePolicy(ws.Policy)
	}
	m.mu.Unlock()

	// 内置 Friday 没有会话级审批档位：它的模型与权限来自全局配置（设置 → 模型服务 /
	// 权限、tools.exec.mode），而那份配置是进程级的——两条工作区会话各设一档会互相
	// 打架。这里明确写"没下发"，不拿"改动仍会记录"糊过去：只读工作区里内置会话仍能
	// 写文件（每次写照旧走审批卡），要知道这一点才能决定选不选内置条目。
	if lv.proc != nil && lv.proc.builtin {
		m.setPolicyState(th, policyState{note: fmt.Sprintf(
			"内置 Friday 的模型与权限是全局设置（设置 → 模型服务 / 运行上限与权限），"+
				"工作区档位「%s」不下发给它：改动仍会记录并可还原，写文件与执行命令照旧逐条走审批卡，"+
				"但它不会因此变成只读。要按档位约束，请选一台上报审批模式的外部 agent。",
			policyLabel(policy))})
		return
	}

	var approval *Capability
	for _, cap := range normalizeCapabilities(lv.getOptions(), lv.getModelState(), lv.getModeState()) {
		if cap.Kind == CapKindApprovalMode {
			c := cap
			approval = &c
			break
		}
	}
	if approval == nil {
		m.setPolicyState(th, policyState{
			note: "该 agent 没有上报审批模式，工作区默认档位无法下发；改动仍会记录并可还原",
		})
		return
	}
	pick, ok := pickApproval(policy, approval.Values)
	if !ok {
		m.setPolicyState(th, policyState{note: fmt.Sprintf(
			"该 agent 的审批模式里没有能对应「%s」的取值（可选：%s）；没改它的设置，"+
				"它自己的默认档可能比「%s」更宽松，需要时请在档位下拉里手动选一个。改动仍会记录并可还原",
			policyLabel(policy), joinSelectValues(approval.Values, 6), policyLabel(policy))})
		return
	}
	note := policyFallbackNote(policy, pick)
	if approval.CurrentValue == pick.Value {
		m.setPolicyState(th, policyState{applied: policy, value: pick.Value, name: pick.Name,
			fallback: !pick.Exact, note: note})
		return
	}
	if err := m.applyCapability(lv, th, approval.ID, pick.Value); err != nil {
		log.Printf("[智能体] %s 应用工作区默认档位 %s 失败: %v", th.Agent, policy, err)
		m.setPolicyState(th, policyState{note: "工作区默认档位下发失败：" + err.Error() + "；改动仍会记录并可还原"})
		return
	}
	m.setPolicyState(th, policyState{applied: policy, value: pick.Value, name: pick.Name,
		fallback: !pick.Exact, note: note})
}

// policyState 是一次档位下发的结果投影。
type policyState struct {
	applied  string // 生效的工作区档位（ask/readonly/auto）；空=没下发
	value    string // 实际下发给 agent 的审批模式取值
	name     string // 该取值的显示名（agent 给的）
	fallback bool   // 是否“退让命中”（agent 没有语义等价档）
	note     string // 退让原因 / 未下发原因
}

func (m *Manager) setPolicyState(th *Thread, st policyState) {
	m.mu.Lock()
	th.PolicyApplied, th.PolicyNote = st.applied, st.note
	th.PolicyValue, th.PolicyValueName, th.PolicyFallback = st.value, st.name, st.fallback
	m.mu.Unlock()
}

// markManualApproval 记「用户显式选的审批模式」生效：清掉 Applied/Note/Fallback，
// 只留实际取值与显示名。「审批档位实际是 X」横幅描述的是工作区默认档的下发落点
// （含退让原因），手动在 chips 里改过、或重放上次选择覆盖它之后，那条横幅就成了
// 过时信息——不清会跟 chips 里的当前值自相矛盾。当前档位以 chips 为准，横幅整体消失。
func (m *Manager) markManualApproval(lv *live, th *Thread, value string) {
	name := ""
	for _, cap := range normalizeCapabilities(lv.getOptions(), lv.getModelState(), lv.getModeState()) {
		if cap.Kind != CapKindApprovalMode {
			continue
		}
		for _, v := range cap.Values {
			if v.Value == value {
				name = v.Name
				break
			}
		}
	}
	m.setPolicyState(th, policyState{value: value, name: name})
}

func policyLabel(policy string) string {
	switch policy {
	case WorkspacePolicyReadOnly:
		return "只读"
	case WorkspacePolicyAuto:
		return "自动"
	default:
		return "每次都问"
	}
}

// approvalPick 是在 agent 审批模式取值里挑中的那一项。Kind 说明它是哪一层命中：
// exact=语义等价；limited=可写但受限；readonly=只能给到只读；auto-limited=自动但不免审批。
type approvalPick struct {
	SelectValue
	Exact bool
	Kind  string
}

// approvalTier 是一层候选词。
type approvalTier struct {
	keywords []string
	kind     string
	exact    bool
}

// approvalTiers 给出每个工作区档位的候选层，按“先精确、再只朝更保守方向退让”排序。
// 各 agent 词汇不同（ask/default/manual、read-only/plan、full-access/yolo），只能按语义
// 关键词匹配。两条红线：ask 绝不命中自动档；退让绝不跨过“还能不能干活”这条线——
// 只读是另一个档位，用户想只读会显式选，不能由 ask 悄悄退过去（那会让 agent 改不了文件）。
// 所以 ask 只允许退到“可写但受限”，再挑不到就明确不下发。
func approvalTiers(policy string) []approvalTier {
	switch policy {
	case WorkspacePolicyReadOnly:
		return []approvalTier{{
			keywords: []string{"read-only", "readonly", "read only", "read_only", "只读", "plan", "计划"},
			kind:     "readonly", exact: true,
		}}
	case WorkspacePolicyAuto:
		return []approvalTier{
			{keywords: []string{"full-access", "full access", "full_access", "no-approval",
				"auto-approve", "yolo", "bypass", "免审批", "全自动"}, kind: "exact", exact: true},
			{keywords: []string{"auto", "自动", "accept", "agent"}, kind: "auto-limited"},
		}
	default: // ask
		return []approvalTier{
			{keywords: []string{"ask", "询问", "每次", "确认", "prompt", "manual",
				"default", "suggest", "建议"}, kind: "exact", exact: true},
			{keywords: []string{"workspace-write", "workspace write", "workspace_write",
				"sandbox", "工作区", "受限"}, kind: "limited"},
		}
	}
}

// pickApproval 按层顺序取第一个命中的取值。
func pickApproval(policy string, vals []SelectValue) (approvalPick, bool) {
	for _, tier := range approvalTiers(policy) {
		for _, v := range vals {
			if containsAny(strings.ToLower(v.Value+" "+v.Name), tier.keywords...) {
				return approvalPick{SelectValue: v, Exact: tier.exact, Kind: tier.kind}, true
			}
		}
	}
	return approvalPick{}, false
}

// policyFallbackNote 把“退让到了哪一档、差别是什么”讲清楚；精确命中时返回空串。
func policyFallbackNote(policy string, pick approvalPick) string {
	if pick.Exact {
		return ""
	}
	shown := pick.Value
	if pick.Name != "" && !strings.EqualFold(pick.Name, pick.Value) {
		shown = pick.Name + "（" + pick.Value + "）"
	}
	switch pick.Kind {
	case "limited":
		return "该 agent 没有「每次都问」的等价取值，已退到最接近的保守档 " + shown +
			"：它不是逐条审批，越界动作才会问你；实际行为由该 agent 决定。要更严选「只读」，要免批选「自动」。"
	case "auto-limited":
		return "该 agent 没有「全自动」的等价取值，已退到 " + shown +
			"：它仍可能向你请求审批，不是完全放行。"
	default:
		return "工作区档位「" + policyLabel(policy) + "」已下发为 " + shown + "。"
	}
}

// joinSelectValues 把可选取值拼成一句人话（截断，用于“没有对应取值”的提示）。
func joinSelectValues(vals []SelectValue, max int) string {
	parts := make([]string, 0, len(vals))
	for i, v := range vals {
		if i >= max {
			parts = append(parts, fmt.Sprintf("…共 %d 项", len(vals)))
			break
		}
		if v.Name != "" && !strings.EqualFold(v.Name, v.Value) {
			parts = append(parts, v.Name+"("+v.Value+")")
			continue
		}
		parts = append(parts, v.Value)
	}
	return strings.Join(parts, " / ")
}

func containsAny(s string, want ...string) bool {
	for _, w := range want {
		if strings.Contains(s, w) {
			return true
		}
	}
	return false
}

// Test 对指定 agent 做一次握手诊断// Test 对指定 agent 做一次握手诊断（设置页「测试」按钮）：拉起进程、initialize、
// 立即回收，报告带 stderr 尾部的错误。最常见的故障"没登录"由此变成一句话。
func (m *Manager) Test(name string) error {
	c := m.cfgFn().Normalized()
	agentCfg, ok := c.Agent(name)
	if !ok {
		return fmt.Errorf("没有叫 %q 的智能体", name)
	}
	ws, err := os.MkdirTemp("", "friday-acp-test-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(ws)
	proc, err := m.ctor(agentCfg)(agentCfg, ws, m.handshakeBudget(agentCfg), nil, nil)
	if err != nil {
		return err
	}
	m.markWarm(agentCfg.Name) // 测通了说明包已经拉下来了，下次按常规握手预算即可
	proc.kill()
	return nil
}

// Reload 配置热更新：杀掉配置变化/被删除/被停用 agent 的存活进程（上下文由
// session/load 在下次打开时尝试恢复）。
func (m *Manager) Reload(cfg config.AcpConfig) {
	// 按归一化后的清单比较：内置条目是 Normalized 注入的，原始清单里查不到
	// 「friday」，不归一化的话每次保存配置都会把内置会话的连接当成"agent 已删除"回收掉。
	cfg = cfg.Normalized()
	var toKill []*procState
	var unwarm []string
	m.mu.Lock()
	prev := m.lastCfg
	m.lastCfg = cfg
	// 连接按 agent+目录 共享：配置变了的 agent 名下的连接整条回收（会话下次
	// 使用时按 session/load 重接），没变的连接不动——重载配置不该打断别人的对话。
	// 每会话独立进程的开关（全局或逐 agent）也是连接形状的一部分，变了就整条回收，
	// 否则复用键还是旧的，新配置要等空闲回收才生效。
	globalIsolationChanged := !boolPtrEqual(prev.OneSessionPerProcess, cfg.OneSessionPerProcess)
	for _, ps := range m.procs {
		agentName := strings.SplitN(ps.key, "\x00", 2)[0]
		ac, ok := cfg.Agent(agentName)
		old, hadOld := prev.Agent(agentName)
		if globalIsolationChanged || !ok || !ac.IsEnabled() || !hadOld || agentChanged(old, ac) {
			toKill = append(toKill, ps)
			unwarm = append(unwarm, agentName)
		}
	}
	m.mu.Unlock()
	for _, ps := range toKill {
		m.releaseProc(ps, "配置变更")
	}
	// 配置变更（升级改了启动参数是常态）的 agent 撤销 warm 标记：下次拉起是
	// 新包冷启动，要重新拿 90s 冷启动握手预算，不然 10s 常规预算必超时。
	for _, name := range unwarm {
		m.mu.Lock()
		delete(m.warmAgents, name)
		m.mu.Unlock()
	}
}

// agentChanged 判断 agent 的启动参数是否变化（变化即需回收进程）。
func agentChanged(a, b config.AcpAgentConfig) bool {
	if !boolPtrEqual(a.OneSessionPerProcess, b.OneSessionPerProcess) {
		return true // 连接形状变了：共享 ⇄ 独占
	}
	if a.Command != b.Command || len(a.Args) != len(b.Args) || len(a.Env) != len(b.Env) {
		return true
	}
	for i := range a.Args {
		if a.Args[i] != b.Args[i] {
			return true
		}
	}
	for k, v := range a.Env {
		if b.Env[k] != v {
			return true
		}
	}
	return false
}

// Close 关闭全部存活进程（Friday 退出时调用）。
func (m *Manager) Close() {
	m.mu.Lock()
	all := make([]*procState, 0, len(m.procs))
	for _, ps := range m.procs {
		all = append(all, ps)
	}
	// 在跑的轮次一并中止：内核要收了，没人接收结果（客户端断开不再中止
	// 这一轮，但内核退出必须收干净，别留悬挂的 goroutine）。
	cancels := make([]context.CancelFunc, 0, len(m.turnCancels))
	for _, c := range m.turnCancels {
		cancels = append(cancels, c)
	}
	m.turnCancels = map[string]context.CancelFunc{}
	m.mu.Unlock()
	for _, c := range cancels {
		c()
	}
	for _, ps := range all {
		m.releaseProc(ps, "服务关闭")
	}
	// 工具门面随服务一起关（幂等）。
	m.facadeMu.Lock()
	fac := m.facade
	m.facade = nil
	m.facadeMu.Unlock()
	fac.Close()
}

// ---------- 持久化 ----------

type threadFile struct {
	Workspaces []*Workspace `json:"workspaces,omitempty"`
	Threads    []*Thread    `json:"threads"`
}

func loadThreads(path string) (*threadFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &threadFile{}, nil
		}
		return nil, fmt.Errorf("读取 thread 文件 %s 失败: %w", path, err)
	}
	var f threadFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("thread 文件 %s 损坏: %w", path, err)
	}
	return &f, nil
}

// saveLocked 落盘（调用方须持 m.mu）。写失败不吞：工作区与会话投影是用户数据。
func (m *Manager) saveLocked() error {
	f := threadFile{
		Workspaces: make([]*Workspace, 0, len(m.wsOrder)),
		Threads:    make([]*Thread, 0, len(m.order)),
	}
	for _, id := range m.wsOrder {
		if ws := m.workspaces[id]; ws != nil {
			f.Workspaces = append(f.Workspaces, ws)
		}
	}
	for _, id := range m.order {
		if th := m.threads[id]; th != nil {
			f.Threads = append(f.Threads, th)
		}
	}
	data, err := json.Marshal(f)
	if err != nil {
		return err
	}
	tmp := m.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.path)
}

// ---------- 小工具 ----------

// titleFromMessage 从首条消息派生会话标题：第一个非空行、去掉常见的 markdown
// 前缀（# > - * ` 与序号）与行首装饰，折叠连续空白，截 24 个 rune（列表行宽度）。
// 纯符号/纯空白行跳过；整条消息没有可读文本（例如只发了图片）时返回空，
// 留给后面某一轮再定标题。
func titleFromMessage(text string) string {
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		line = strings.TrimLeft(line, "#>-*`~+ \t")
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		line = strings.Join(strings.Fields(line), " ")
		if line == "" {
			continue
		}
		return truncateRunes(line, 24)
	}
	return ""
}

// truncateRunes 截断到 n 个 rune。
func truncateRunes(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= n {
		return string(r)
	}
	return string(r[:n]) + "…"
}
