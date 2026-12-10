// acp.go 是智能体对话空间的管理后台接口：thread CRUD、SSE 对话流、停止、
// 配置读写与 agent 握手诊断。SSE 帧协议与 /api/chat 完全同形
// （delta/thinking/step/done，另有 status 生命周期占位帧），前端时间线渲染组件两端共用。
package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	vhttp "github.com/capyflow/vortexv3/server/http"

	"github.com/capyflow/friday/internal/acp"
	"github.com/capyflow/friday/internal/approval"
	"github.com/capyflow/friday/internal/config"
	"github.com/capyflow/friday/internal/eventbus"
	"github.com/capyflow/friday/internal/logx"
	"github.com/capyflow/friday/internal/trace"
)

// acpConfigView 是 /api/acp/config 的回显形状：与 config.AcpConfig 同字段，
// 只是 agents 换成带只读 materializedPath 的版本。配置结构本身不动——
// config.yaml 的字段结构不能因为一个展示字段而变。
type acpConfigView struct {
	config.AcpConfig
	Agents []acpAgentView `json:"agents,omitempty"`
}

// acpAgentView 是带只读物化路径的 agent 条目。
type acpAgentView struct {
	config.AcpAgentConfig
	// MaterializedPath 该 agent 的 npx 物化目录绝对路径。走本机二进制、
	// 或本机还没跑过该 agent（尚未物化）时为空字符串。
	MaterializedPath string `json:"materializedPath"`
	// DetectedVersion 本机二进制的实测版本（`<command> --version`）。只在
	// 没有安装版本戳时才有值：手动添加的 agent 从来没走进 Friday 的安装流程，
	// 光靠 config 里的 version 界面上永远是「版本未记录」，用户读起来像故障。
	// 只读、不落盘；探测失败（无命令、包管理器拉起器、超时、没有版本号）为空。
	DetectedVersion string `json:"detectedVersion,omitempty"`
}

// handleAcpConfigGet 返回智能体配置（已归一化的默认值一并回显）。
// 每个 agent 额外带一个只读字段 materializedPath：这台 agent 在本机实际用的
// npm 物化目录在哪儿（agent 生命周期台要显示它）。
func (s *Server) handleAcpConfigGet(ctx *vhttp.Context) error {
	cfg := config.AcpConfig{}
	if s.cfg != nil {
		cfg = s.cfg.Snapshot().Acp.Normalized()
	}
	paths := acp.NpmCacheMaterializedPaths(cfg.Agents)
	view := acpConfigView{AcpConfig: cfg}
	view.Agents = make([]acpAgentView, 0, len(cfg.Agents))
	for _, a := range cfg.Agents {
		view.Agents = append(view.Agents, acpAgentView{AcpAgentConfig: a, MaterializedPath: paths[a.Name]})
	}
	// 没有版本戳的条目补一次实测版本。逐台并发、各自带超时；探测自己有缓存，
	// 没升级过时重复打开设置页不再付代价（见 acp.DetectVersion）。
	// 内置 Friday 没有启动命令，DetectVersion 会直接返回空，不必单独跳过。
	var wg sync.WaitGroup
	for i := range view.Agents {
		if view.Agents[i].Version != "" {
			continue
		}
		wg.Add(1)
		go func(v *acpAgentView) {
			defer wg.Done()
			v.DetectedVersion = acp.DetectVersion(v.AcpAgentConfig)
		}(&view.Agents[i])
	}
	wg.Wait()
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"acp": view})
}

// handleAcpCache 返回 npm 缓存目录的只读快照：缓存总体积、_cacache 与 _npx 的
// 分布、每个物化目录装了哪些包、归哪台 agent（或 Friday 自己的工具链），以及
// 配置钉的版本与盘上实际版本是否对得上。
//
// 全程只读：本接口不删、不装、不清缓存——"清理"是另一个动作，得单独评审。
func (s *Server) handleAcpCache(ctx *vhttp.Context) error {
	agents, servers := s.acpOwnershipParts()
	info := acp.NpmCacheInfo(agents, servers)
	return ctx.JsonResponse(vhttp.Codes.Success, info)
}

// acpOwnershipParts 取当前配置里的 agent 清单与 MCP 服务器清单：缓存目录的归属
// 判定要用它们（谁的包算 agent 的、谁的算 Friday 自己的工具链）。
func (s *Server) acpOwnershipParts() ([]config.AcpAgentConfig, []config.McpServerConfig) {
	if s.cfg == nil {
		return nil, nil
	}
	snap := s.cfg.Snapshot()
	return snap.Acp.Normalized().Agents, snap.Mcp.Servers
}

// handleAcpFacadeStatus 返回工具门面的运行状态、调用记录与可勾选的工具目录
// （设置页「工具门面」卡片：状态 + 最近调用列表 + 按 agent 勾选的勾选框数据）。
// 白名单的读写在 /api/acp/config（facade 段与 agents[].allowedFacadeTools 已随
// 结构体往返）；本接口只补运行态与目录。默认（白名单为空）暴露全部工具，前端
// 把"一个都没勾"渲染成全选。
func (s *Server) handleAcpFacadeStatus(ctx *vhttp.Context) error {
	st := s.acp.FacadeStatus()
	type facadeToolItem struct {
		Name        string `json:"name"`
		Description string `json:"description,omitempty"`
	}
	var tools []facadeToolItem
	if s.regFn != nil {
		if reg := s.regFn(); reg != nil {
			for _, name := range reg.Names() { // 字典序，输出稳定
				item := facadeToolItem{Name: name}
				if t, ok := reg.Get(name); ok {
					item.Description = t.Description()
				}
				tools = append(tools, item)
			}
		}
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{
		"status": st,
		"tools":  tools,
	})
}

// handleAcpConfigSet 保存智能体配置：校验 → 写回 config.yaml → Manager 热生效
// （配置变化的 agent 回收进程，上下文由下次打开时 session/load 尝试恢复）。
func (s *Server) handleAcpConfigSet(ctx *vhttp.Context) error {
	s.acpUpdateMu.Lock()
	defer s.acpUpdateMu.Unlock()
	if s.cfg == nil || s.configPath == "" {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "配置不可用"})
	}
	var req struct {
		Acp config.AcpConfig `json:"acp"`
	}
	if err := ctx.UnmarshalBody(&req); err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "请求体须为 JSON 对象"})
	}
	next := req.Acp.Normalized()
	if err := next.Validate(); err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	if err := s.cfg.Apply(func(n *config.Config) error {
		n.Acp = next
		return config.UpdateAcp(s.configPath, next)
	}); err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	s.acp.Reload(next)
	enabled := "关闭"
	if next.Enabled {
		enabled = "开启"
	}
	// 计数只算配置里的外部 agent：内置那条是代码注入的，用户没配过它，
	// 把它算进"N 个 agent"会让人以为保存时写进了 config.yaml。
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{
		"message": "智能体配置已保存（功能" + enabled + "，" +
			fmt.Sprint(len(next.WithoutBuiltin().Agents)) + " 个 agent），并已写回 config.yaml",
		"acp": next,
	})
}

// handleAcpThreads 返回会话列表（元数据，不含消息）、工作区列表与当前配置。
// 一个请求把页面骨架拉齐：左侧「工作区 → 会话」两级栏靠这一份数据渲染。
// 工作区回带 missingDirs（已被删除/移动的目录）——UI 要能明说哪个源文件夹没了。
func (s *Server) handleAcpThreads(ctx *vhttp.Context) error {
	cfg := config.AcpConfig{}
	if s.cfg != nil {
		cfg = s.cfg.Snapshot().Acp.Normalized()
	}
	threads := s.acp.List()
	// 会议席位在隐藏工作区里，不属于用户的工作区导航：列表与汇总都跳过，
	// 会议页自己按 meeting 接口取。
	visible := make([]acp.Thread, 0, len(threads))
	for _, th := range threads {
		if th.MeetingID == "" {
			visible = append(visible, th)
		}
	}
	threads = visible
	pending := s.pendingApprovalsByThread()
	// 逐条会话带上待处理数：列表行要标「待处理」，不该让每个客户端再拉一遍
	// /api/approvals 自己对齐（对齐逻辑还容易和会话列表的刷新节奏错位）。
	for i := range threads {
		threads[i].PendingApprovals = pending[threads[i].ID]
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{
		"workspaces": s.acp.WorkspaceList(),
		"threads":    threads,
		"acp":        cfg,
		// summary 是导航角标/托盘要的汇总：一次算好，别让每个客户端各自遍历。
		// needsYou = 该会话有等你处理的审批卡（同一会话多张只算一条会话）。
		"summary": acpSummary(threads, pending),
	})
}

// pendingApprovalsByThread 数出「每个会话有几张待处理审批卡」。
func (s *Server) pendingApprovalsByThread() map[string]int {
	out := map[string]int{}
	if s.approver == nil {
		return out
	}
	for _, it := range s.approver.Pending() {
		if it.Source == approval.SourceACP && it.ThreadID != "" {
			out[it.ThreadID]++
		}
	}
	return out
}

// acpSummary 汇总会话状态：running（正在执行）、needsYou（等你处理）、
// failed（末轮失败）、stopped（末轮被你停掉/异常中断）。列表行与全局角标
// 都读这一份，避免桌面、手机各算一套。
func acpSummary(threads []acp.Thread, pending map[string]int) map[string]int {
	sum := map[string]int{"running": 0, "needsYou": 0, "failed": 0, "stopped": 0}
	for _, th := range threads {
		running := th.State == acp.StateRunning
		if running {
			sum["running"]++
		}
		// 在跑的会话也可能同时挂着审批卡（agent 一边跑一边问）：两边都计数。
		if pending[th.ID] > 0 {
			sum["needsYou"]++
		}
		if running {
			continue // 在跑的会话不计末轮终态，避免「又在跑又失败」两说
		}
		lt := th.LastTurn
		if lt == nil {
			continue
		}
		switch lt.Status {
		case "error":
			sum["failed"]++
		case "cancelled", "max_tokens", "refusal", "interrupted":
			sum["stopped"]++
		}
	}
	return sum
}

// handleAcpWorkspacesCreate 新建工作区：{"name":"proj-a","dirs":["~/code/a","~/shared"]}。
// dirs 一个都不给就回退到数据目录下的临时工作区目录（acp-sessions/<工作区ID>）。
func (s *Server) handleAcpWorkspacesCreate(ctx *vhttp.Context) error {
	var req struct {
		Name string   `json:"name"`
		Dirs []string `json:"dirs"`
	}
	if err := ctx.UnmarshalBody(&req); err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "请求体须为 JSON 对象"})
	}
	ws, err := s.acp.CreateWorkspace(req.Name, req.Dirs)
	if err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"workspace": ws})
}

// handleAcpWorkspacesUpdate 改工作区的展示属性：POST /api/acp/workspaces/:id，
// 字段都可选、给哪个改哪个（缺省即不动，避免"改名字顺手把置顶洗掉"）：
//
//	{"name":"…"}          改名（留空回落主目录名）
//	{"pinned":true}       置顶/取消置顶
//	{"primaryPath":"…"}   把工作区里的某个目录提为主目录（必须是已有目录之一）
//	{"policy":"ask"}      默认审批档位：ask / readonly / auto
func (s *Server) handleAcpWorkspacesUpdate(ctx *vhttp.Context) error {
	var req struct {
		Name        *string `json:"name"`
		Pinned      *bool   `json:"pinned"`
		PrimaryPath *string `json:"primaryPath"`
		Policy      *string `json:"policy"`
	}
	if err := ctx.UnmarshalBody(&req); err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "请求体须为 JSON 对象"})
	}
	id := ctx.GinContext().Param("id")
	if req.Name == nil && req.Pinned == nil && req.PrimaryPath == nil && req.Policy == nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest,
			map[string]string{"error": `至少给一个字段：{"name": "..."}、{"pinned": true}、{"primaryPath": "目录"} 或 {"policy": "ask|readonly|auto"}`})
	}
	if req.Pinned != nil {
		if err := s.acp.SetPinned(id, *req.Pinned); err != nil {
			return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
		}
	}
	if req.PrimaryPath != nil {
		if _, err := s.acp.SetPrimaryDir(id, *req.PrimaryPath); err != nil {
			return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
		}
	}
	if req.Policy != nil {
		if err := s.acp.SetPolicy(id, *req.Policy); err != nil {
			return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
		}
	}
	if req.Name != nil {
		if err := s.acp.RenameWorkspace(id, *req.Name); err != nil {
			return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
		}
	}
	ws, _ := s.acp.GetWorkspace(id)
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"workspace": ws})
}

// handleAcpWorkspaceDirAdd 往工作区追加一个目录：{"path":"~/ref/b"}。
func (s *Server) handleAcpWorkspaceDirAdd(ctx *vhttp.Context) error {
	var req struct {
		Path string `json:"path"`
	}
	if err := ctx.UnmarshalBody(&req); err != nil || strings.TrimSpace(req.Path) == "" {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": `请求体须为 {"path": "目录绝对路径"}`})
	}
	ws, err := s.acp.AddWorkspaceDir(ctx.GinContext().Param("id"), req.Path)
	if err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"workspace": ws})
}

// handleAcpWorkspaceDirRemove 从工作区移出一个目录（DELETE ?path=…）：只解除分组，
// 磁盘上的目录与文件不动；锚在它上面的会话继续用自己的主目录。
func (s *Server) handleAcpWorkspaceDirRemove(ctx *vhttp.Context) error {
	path := strings.TrimSpace(ctx.GinContext().Query("path"))
	if path == "" {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "缺少参数 path"})
	}
	ws, err := s.acp.RemoveWorkspaceDir(ctx.GinContext().Param("id"), path)
	if err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"workspace": ws})
}

// handleAcpWorkspaceDelete 删除工作区（连带它的会话；磁盘目录不动）。
// 回带被删掉的会话 id，前端好收起各自的缓冲与在途请求。
func (s *Server) handleAcpWorkspaceDelete(ctx *vhttp.Context) error {
	id := ctx.GinContext().Param("id")
	ids := s.acp.ThreadsInWorkspace(id)
	if !s.acp.DeleteWorkspace(id) {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "未找到该工作区"})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{
		"message": "已删除该工作区及其会话", "threadIds": ids,
	})
}

// handleAcpThreadGet 返回单个 thread（含投影消息与该会话的目录视图）。
//
// 消息用带在途提问的视图：另一端正在跑的那一轮，投影要轮末才落盘，事件流又可能
// 错过（since=0 订阅跳过缓冲）——少了这一步，客户端在轮次进行中打开会话就只看得见
// 回答、看不见提问（见 acp.Manager.GetWithInflight）。
func (s *Server) handleAcpThreadGet(ctx *vhttp.Context) error {
	id := ctx.GinContext().Param("id")
	th, ok := s.acp.GetWithInflight(id)
	if !ok {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "未找到该对话"})
	}
	body := map[string]any{
		"thread": th, "session": sessionDirs(s.acp, id),
		// 投影覆盖到的事件序号：客户端拉完投影按它续订，投影之后、订阅之前发生
		// 的事件（含另一端正在跑的那一轮）由服务端重放补齐。
		"seq": s.acp.ProjectionSeq(id),
	}
	// 有轮次正在跑时改用「轮内累积」：事件总线的环形缓冲只有 200 条，长轮次
	// 发出的事件远超缓冲，投影序号落在缓冲之外——按它续订必然 resync 循环，
	// 中途打开的客户端永远看不到这一轮已产出的内容。轮内累积不受缓冲上限约束
	// （见 acp.Manager.turnLog），seq 也推进到最近一次广播：客户端拉完这批事件
	// 按 seq 续订，缓冲重放衔接处不缺不重。
	events, seq, has := s.acp.LiveTurn(id)
	if has {
		frames := make([]map[string]any, 0, len(events))
		for _, ev := range events {
			frames = append(frames, eventFrame(ev))
		}
		body["seq"] = seq
		body["liveTurn"] = map[string]any{"events": frames}
	}
	return ctx.JsonResponse(vhttp.Codes.Success, body)
}

// sessionDirs 把 Manager.SessionDirs 折成前端要的 JSON 形状：主目录、工作区全部
// 目录、实际下发的扩展根，以及 agent 是否声明吃 additionalDirectories
// （known=false 表示进程不在场、能力未知，前端不下结论）。
func sessionDirs(m *acp.Manager, id string) map[string]any {
	cwd, dirs, extra, known, supported := m.SessionDirs(id)
	return map[string]any{"cwd": cwd, "dirs": dirs, "extra": extra,
		"known": known, "additionalDirectories": supported}
}

// handleAcpThreadRename 改会话标题：POST /api/acp/threads/:id {"title":"…"}。
// 手动标题优先；留空 = 回到自动（下一轮若仍为空会按那时的消息重新派生）。
func (s *Server) handleAcpThreadRename(ctx *vhttp.Context) error {
	var req struct {
		Title *string `json:"title"`
	}
	if err := ctx.UnmarshalBody(&req); err != nil || req.Title == nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest,
			map[string]string{"error": `请求体须为 {"title": "新标题"}（留空字符串 = 回到自动标题）`})
	}
	th, err := s.acp.RenameThread(ctx.GinContext().Param("id"), *req.Title)
	if err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"thread": th})
}

// handleAcpThreadCreate 新建会话：{"workspaceId":"…","agent":"codex","cwd":"可选（默认主目录）","title":"可选"}。
// agent 与主目录在此刻绑定，之后不可切换（D1）；换 = 再建一个会话。
func (s *Server) handleAcpThreadCreate(ctx *vhttp.Context) error {
	var req struct {
		WorkspaceID string `json:"workspaceId"`
		Agent       string `json:"agent"`
		Cwd         string `json:"cwd"`
		Title       string `json:"title"`
	}
	if err := ctx.UnmarshalBody(&req); err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "请求体须为 JSON 对象"})
	}
	if strings.TrimSpace(req.WorkspaceID) == "" {
		return ctx.JsonResponse(vhttp.Codes.BadRequest,
			map[string]string{"error": "请先选一个工作区（左侧「工作区」里新建或点选）"})
	}
	th, err := s.acp.CreateSession(strings.TrimSpace(req.Agent), req.WorkspaceID, req.Cwd, req.Title)
	if err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"thread": th})
}

// handleAcpThreadDelete 删除 thread（连同投影记录与存活进程）。
func (s *Server) handleAcpThreadDelete(ctx *vhttp.Context) error {
	if !s.acp.Delete(ctx.GinContext().Param("id")) {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "未找到该对话"})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]string{"message": "已删除该对话"})
}

// handleAcpThreadsBatchDelete 批量删除 thread（POST /api/acp/threads/batch-delete，
// {"ids":["…"]}）。逐条走单删的同一套回收（投影记录与存活进程），返回实删数与
// 没找到的 id：多选删除在多端并发改动下允许部分命中，不必整批失败。
func (s *Server) handleAcpThreadsBatchDelete(ctx *vhttp.Context) error {
	var req struct {
		IDs []string `json:"ids"`
	}
	if err := ctx.UnmarshalBody(&req); err != nil || len(req.IDs) == 0 {
		return ctx.JsonResponse(vhttp.Codes.BadRequest,
			map[string]string{"error": `请求体须为 {"ids": ["…"]}（至少一个会话 id）`})
	}
	deleted, missing := 0, make([]string, 0)
	seen := make(map[string]bool, len(req.IDs))
	for _, id := range req.IDs {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		if s.acp.Delete(id) {
			deleted++
		} else {
			missing = append(missing, id)
		}
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"deleted": deleted, "missing": missing})
}

// handleAcpStop 停止**正在跑**的那一轮：POST /api/acp/threads/:id/stop，
// 请求体 {"turnId":"t1731..."}（turnId 必填）。
//
// 为什么必须带 turnId：以前按 thread 停，同一 thread 上任何一轮都可能被停掉
// ——包括另一端刚发的那一轮（docs/MULTI-DEVICE-SYNC.md §2.3 缺陷 2）。
// 现在按 turnId 精确指认，对不上就如实报错，不猜。
func (s *Server) handleAcpStop(ctx *vhttp.Context) error {
	var req struct {
		TurnID string `json:"turnId"`
	}
	if err := ctx.UnmarshalBody(&req); err != nil || strings.TrimSpace(req.TurnID) == "" {
		return ctx.JsonResponse(vhttp.Codes.BadRequest,
			map[string]string{"error": `请求体须为 {"turnId": "t1731..."}（turnId 必填：停止必须指明停哪一轮）`})
	}
	if err := s.acp.StopTurn(ctx.GinContext().Param("id"), req.TurnID); err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]string{"message": "已发送停止指令"})
}

// handleAcpGoal 控制会话的目标模式（POST /api/acp/threads/:id/goal）。
// body {"action":"set|pause|resume|clear", "objective":"...", "tokenBudget":120000, "maxRounds":8}。
// set/resume 会立即排入目标的第一/下一轮（走标准队列）；成功返回最新 goal 快照。
func (s *Server) handleAcpGoal(ctx *vhttp.Context) error {
	var req struct {
		Action      string `json:"action"`
		Objective   string `json:"objective"`
		TokenBudget int64  `json:"tokenBudget"`
		MaxRounds   int    `json:"maxRounds"`
	}
	if err := ctx.UnmarshalBody(&req); err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "请求体须为 JSON 对象"})
	}
	th, err := s.acp.SetGoal(ctx.GinContext().Param("id"), req.Action, req.Objective, req.TokenBudget, req.MaxRounds)
	if err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"goal": th.Goal})
}

// handleAcpOptionsGet 返回该 thread 会话的统一能力清单（GET
// /api/acp/threads/:id/options）。清单是归一化产物（configOptions/models/modes
// 三种来源收敛，见 internal/acp/options.go）：agent 不支持的能力直接缺席，前端
// 据此隐藏对应 chip。会话不在时后端会拉起 agent 建会话——清单是 agent 侧的
// 静态配置，进程随后照常空闲回收。
func (s *Server) handleAcpOptionsGet(ctx *vhttp.Context) error {
	id := ctx.GinContext().Param("id")
	caps, err := s.acp.Capabilities(id)
	if err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	// 清单这条路径必然已经拉起过进程：顺带回带目录生效情况（扩展根有没有被吃）。
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{
		"capabilities": caps, "session": sessionDirs(s.acp, id),
	})
}

// handleAcpOptionsSet 切换某项能力的取值（POST /api/acp/threads/:id/options，
// {"id":"model","value":"…"}）：后端按能力的 source 路由到 set_config_option /
// set_model / set_mode，返回切换后的全量能力清单。切换即时生效于会话，无需
// 重启对话。
func (s *Server) handleAcpOptionsSet(ctx *vhttp.Context) error {
	var req struct {
		ID    string `json:"id"`
		Value string `json:"value"`
	}
	if err := ctx.UnmarshalBody(&req); err != nil || strings.TrimSpace(req.ID) == "" {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": `请求体须为 {"id": "...", "value": "..."}`})
	}
	caps, err := s.acp.SetCapability(ctx.GinContext().Param("id"), strings.TrimSpace(req.ID), req.Value)
	if err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"capabilities": caps})
}

// handleAcpCatalog 返回可安装 agent 目录（内置精选 + 官方注册表合并）与本机
// 状态（设置页「安装 agent」用）。?refresh=1 强制重拉官方目录（默认缓存 TTL 1h，
// 拉取失败回退过期缓存；离线时仅内置目录）。
func (s *Server) handleAcpCatalog(ctx *vhttp.Context) error {
	views := s.acp.Catalog(ctx.Context(), ctx.GinContext().Query("refresh") == "1")
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"catalog": views})
}

// handleAcpDirs 列出某目录下的子目录（新建对话「选择目录」用，浏览器与桌面壳共用）。
// GET /api/acp/dirs?path=~/projects，path 缺省 = HOME。只读、只列目录、逐层懒列举
// （不递归、不读文件内容）；返回绝对路径供 thread 创建用作工作目录。
func (s *Server) handleAcpDirs(ctx *vhttp.Context) error {
	raw := strings.TrimSpace(ctx.GinContext().Query("path"))
	target := raw
	if target == "" || target == "~" || strings.HasPrefix(target, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "解析 HOME 失败"})
		}
		target = filepath.Join(home, strings.TrimPrefix(target, "~"))
	}
	abs, err := filepath.Abs(target)
	if err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "解析路径失败"})
	}
	info, err := os.Stat(abs)
	if err != nil || !info.IsDir() {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "目录不存在或不可读"})
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "读取目录失败: " + err.Error()})
	}
	type dirItem struct {
		Name string `json:"name"`
		Path string `json:"path"`
	}
	dirs := make([]dirItem, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			dirs = append(dirs, dirItem{Name: e.Name(), Path: filepath.Join(abs, e.Name())})
		}
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].Name < dirs[j].Name })
	parent := filepath.Dir(abs)
	if parent == abs {
		parent = "" // 已到根
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{
		"path": abs, "parent": parent, "dirs": dirs,
	})
}

// handleAcpInstall 执行目录中指定 agent 的官方安装命令（同步，最长 5 分钟），
// 成功后自动注册进智能体清单（写回 config.yaml 并热生效）——安装即入列，无需二次操作。
// 命令为内置目录固定串，不经任何外部输入拼接。
func (s *Server) handleAcpInstall(ctx *vhttp.Context) error {
	s.acpUpdateMu.Lock()
	defer s.acpUpdateMu.Unlock()
	var req struct {
		ID string `json:"id"`
	}
	if err := ctx.UnmarshalBody(&req); err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "请求体须为 JSON 对象"})
	}
	if s.cfg == nil || s.configPath == "" {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "配置不可用"})
	}
	res, err := s.acp.Install(ctx.Context(), req.ID)
	if err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error(), "output": res.Output})
	}
	registered := false
	upgraded := false
	if !res.AlreadyRegistered {
		if err := s.cfg.Apply(func(n *config.Config) error {
			n.Acp = n.Acp.Normalized()
			n.Acp.Agents = append(n.Acp.Agents, res.Template)
			return config.UpdateAcp(s.configPath, n.Acp)
		}); err != nil {
			return ctx.JsonResponse(vhttp.Codes.BadRequest,
				map[string]string{"error": "安装成功，但写入清单失败: " + err.Error(), "output": res.Output})
		}
		s.acp.Reload(s.cfg.Snapshot().Acp)
		registered = true
	} else if res.Version != "" {
		// 升级时同步启动命令与参数，避免 binary 仍指向旧版本目录、npx
		// 仍带旧版本包名；用户自定义环境、目录等配置保留。
		if err := s.cfg.Apply(func(n *config.Config) error {
			next := n.Acp.Normalized()
			for i := range next.Agents {
				if next.Agents[i].Name == res.Template.Name {
					next.Agents[i].Version = res.Version
					next.Agents[i].Command = res.Template.Command
					next.Agents[i].Args = res.Template.Args
				}
			}
			n.Acp = next
			return config.UpdateAcp(s.configPath, next)
		}); err != nil {
			return ctx.JsonResponse(vhttp.Codes.BadRequest,
				map[string]string{"error": "安装成功，但更新版本戳失败: " + err.Error(), "output": res.Output})
		}
		s.acp.Reload(s.cfg.Snapshot().Acp)
		upgraded = true
	}
	msg := "安装完成，已加入智能体清单并生效"
	if !registered && !upgraded {
		msg = "安装完成（清单中已有同名 agent，未重复添加）"
	} else if upgraded {
		msg = "安装/升级完成（版本 " + res.Version + " 已登记）"
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{
		"message": msg, "output": res.Output, "registered": registered, "agent": res.Template,
	})
}

// handleAcpTest 对指定 agent 做握手诊断（设置页「测试」按钮）。
func (s *Server) handleAcpTest(ctx *vhttp.Context) error {
	var req struct {
		Name string `json:"name"`
	}
	if err := ctx.UnmarshalBody(&req); err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "请求体须为 JSON 对象"})
	}
	if err := s.acp.Test(strings.TrimSpace(req.Name)); err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]string{"message": "握手成功：agent 可正常拉起并响应 initialize"})
}

// handleAcpThreadFiles 列出会话工作区下的直接子项（文件树懒加载）：
// GET /api/acp/threads/:id/files?path=src。path 是相对主目录的路径，缺省为根。
func (s *Server) handleAcpThreadFiles(ctx *vhttp.Context) error {
	entries, full, truncated, err := s.acp.Files(
		ctx.GinContext().Param("id"), ctx.GinContext().Query("path"))
	if err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{
		"path": full, "entries": entries, "truncated": truncated,
	})
}

// handleAcpThreadChanges 读取某一轮的改动详情（含逐文件 diff）：
// GET /api/acp/threads/:id/changes?turn=t123。
func (s *Server) handleAcpThreadChanges(ctx *vhttp.Context) error {
	turn := strings.TrimSpace(ctx.GinContext().Query("turn"))
	if turn == "" {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "缺少 turn 参数"})
	}
	ch, err := s.acp.Changes(ctx.GinContext().Param("id"), turn)
	if err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"changes": ch})
}

// handleAcpThreadChangesRevert 还原本轮改动：POST /api/acp/threads/:id/changes/revert
// body {"turn":"t123"}。还原前会拒绝“本轮之后又被改过”的文件与同目录仍在跑的会话。
func (s *Server) handleAcpThreadChangesRevert(ctx *vhttp.Context) error {
	var req struct {
		Turn string `json:"turn"`
	}
	if err := ctx.UnmarshalBody(&req); err != nil || strings.TrimSpace(req.Turn) == "" {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": `请求体须为 {"turn": "..."}`})
	}
	ch, err := s.acp.Revert(ctx.GinContext().Param("id"), strings.TrimSpace(req.Turn))
	if err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{
		"changes": ch.Summary(), "message": "已还原本轮改动",
	})
}

// handleAcpThreadHandoff 从当前会话生成交接摘要并新开一条同工作区/主目录的
// “续”会话：POST /api/acp/threads/:id/handoff，body {"agent":"codex"}（留空或
// 缺省 = 交给原来那台）。旧会话保留，摘要随后续首轮下发。
func (s *Server) handleAcpThreadHandoff(ctx *vhttp.Context) error {
	// 空 body（老前端发 {}）与非法 body 都不拦：这里只是可选的目标 agent，
	// 拿不到就按"同 agent"走，不把它变成一次报错。
	var req struct {
		Agent string `json:"agent"`
	}
	if err := ctx.UnmarshalBody(&req); err != nil {
		req.Agent = ""
	}
	th, err := s.acp.Handoff(ctx.GinContext().Param("id"), strings.TrimSpace(req.Agent))
	if err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{
		"thread": th, "message": "已新开续会话：交接摘要会随下一轮发给 agent",
	})
}

// ---------- Git 面板（工作区「Git 管理」标签页） ----------

// handleAcpThreadGitStatus 读仓库状态：GET /api/acp/threads/:id/git/status。
func (s *Server) handleAcpThreadGitStatus(ctx *vhttp.Context) error {
	st, err := s.acp.GitStatus(ctx.GinContext().Param("id"))
	if err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"status": st})
}

// handleAcpThreadGitLog 读提交历史：GET /api/acp/threads/:id/git/log?limit=30。
func (s *Server) handleAcpThreadGitLog(ctx *vhttp.Context) error {
	limit := 0
	if v := ctx.GinContext().Query("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			limit = n
		}
	}
	commits, err := s.acp.GitLog(ctx.GinContext().Param("id"), limit)
	if err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"commits": commits})
}

// handleAcpThreadGitBranches 列出分支：GET /api/acp/threads/:id/git/branches。
func (s *Server) handleAcpThreadGitBranches(ctx *vhttp.Context) error {
	branches, err := s.acp.GitBranches(ctx.GinContext().Param("id"))
	if err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"branches": branches})
}

// handleAcpThreadGitWorktrees 列出 worktree：GET /api/acp/threads/:id/git/worktrees。
func (s *Server) handleAcpThreadGitWorktrees(ctx *vhttp.Context) error {
	worktrees, err := s.acp.GitWorktrees(ctx.GinContext().Param("id"))
	if err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"worktrees": worktrees})
}

// handleAcpThreadGitOps 读 Git 写操作记录：GET /api/acp/threads/:id/git/ops。
func (s *Server) handleAcpThreadGitOps(ctx *vhttp.Context) error {
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{
		"ops": s.acp.GitOps(ctx.GinContext().Param("id")),
	})
}

// handleAcpThreadGitOpStart 提交一次 Git 写操作：POST /api/acp/threads/:id/git/ops。
// body {"op":"checkout","arg":"main"}，复合操作还会带 params（如新增 worktree 的
// 目录名与分支名）。命令先进审批队列，批准后才执行。
func (s *Server) handleAcpThreadGitOpStart(ctx *vhttp.Context) error {
	var req struct {
		Op     string            `json:"op"`
		Arg    string            `json:"arg"`
		Params map[string]string `json:"params"`
	}
	if err := ctx.UnmarshalBody(&req); err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": `请求体须为 {"op":"...","arg":"..."}`})
	}
	run, err := s.acp.StartGitOp(ctx.GinContext().Param("id"),
		acp.GitOpRequest{Op: req.Op, Arg: req.Arg, Params: req.Params})
	if err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{
		"op": run, "message": "已提交，等你在审批卡上批准后执行",
	})
}

// handleAcpThreadGitOpStop 取消一次写操作：POST /api/acp/threads/:id/git/ops/:op/stop。
func (s *Server) handleAcpThreadGitOpStop(ctx *vhttp.Context) error {
	if err := s.acp.StopGitOp(ctx.GinContext().Param("id"), ctx.GinContext().Param("op")); err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]string{"message": "已停止这次操作"})
}

// handleAcpThreadChecks 返回会话的验证命令记录与建议命令：
// GET /api/acp/threads/:id/checks。记录是内存态（重启即清，不留假「在跑」），
// 建议按主目录的标志文件推断（package.json scripts / go.mod / Makefile 等）。
func (s *Server) handleAcpThreadChecks(ctx *vhttp.Context) error {
	id := ctx.GinContext().Param("id")
	suggestions, err := s.acp.CheckSuggestions(id)
	if err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	runs := s.acp.Checks(id)
	// 列表只带状态与说明，不带输出（10 条 × 64 KB 太肥）；选中那条走 GET .../checks/:run。
	for i := range runs {
		runs[i].Output = ""
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{
		"runs":        runs,
		"suggestions": suggestions,
	})
}

// handleAcpThreadCheckStart 提交一条验证命令：POST /api/acp/threads/:id/checks
// body {"command":"npm test","timeoutSec":300}。命令先进审批队列（与 agent 权限卡
// 同源），返回记录初始为 awaiting，前端轮询 GET .../checks 看后续状态。
func (s *Server) handleAcpThreadCheckStart(ctx *vhttp.Context) error {
	var req struct {
		Command    string `json:"command"`
		TimeoutSec int    `json:"timeoutSec"`
	}
	if err := ctx.UnmarshalBody(&req); err != nil || strings.TrimSpace(req.Command) == "" {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": `请求体须为 {"command": "..."}`})
	}
	run, err := s.acp.StartCheck(ctx.GinContext().Param("id"), req.Command,
		time.Duration(req.TimeoutSec)*time.Second)
	if err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{
		"run": run, "message": "已提交，等你在审批卡上批准后执行",
	})
}

// handleAcpThreadCheckRun 读取单次验证运行的状态与输出尾部：
// GET /api/acp/threads/:id/checks/:run。
func (s *Server) handleAcpThreadCheckRun(ctx *vhttp.Context) error {
	run, err := s.acp.Check(ctx.GinContext().Param("id"), ctx.GinContext().Param("run"))
	if err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"run": run})
}

// handleAcpThreadCheckStop 停止一次验证运行：POST /api/acp/threads/:id/checks/:run/stop。
// 待批的撤卡，在跑的杀掉整个进程组。
func (s *Server) handleAcpThreadCheckStop(ctx *vhttp.Context) error {
	if err := s.acp.StopCheck(ctx.GinContext().Param("id"), ctx.GinContext().Param("run")); err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"message": "已停止这次验证"})
}

// handleAcpWorkspaceMemoryList 列出工作区项目记忆页（不含正文）。
func (s *Server) handleAcpWorkspaceMemoryList(ctx *vhttp.Context) error {
	scope, err := s.workspaceMemoryScope(ctx.GinContext().Param("id"))
	if err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"pages": s.memory.PagesScoped(scope)})
}

// handleAcpWorkspaceMemoryGet 读取一页项目记忆正文。
func (s *Server) handleAcpWorkspaceMemoryGet(ctx *vhttp.Context) error {
	scope, err := s.workspaceMemoryScope(ctx.GinContext().Param("id"))
	if err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	p, ok := s.memory.ReadScoped(scope, ctx.GinContext().Param("page"))
	if !ok {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "未找到这页项目记忆"})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"page": p})
}

// handleAcpWorkspaceMemorySave 新建或更新一页项目记忆：
// POST /api/acp/workspaces/:id/memory {"id?","title","body"}。
func (s *Server) handleAcpWorkspaceMemorySave(ctx *vhttp.Context) error {
	scope, err := s.workspaceMemoryScope(ctx.GinContext().Param("id"))
	if err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	var req struct {
		ID    string `json:"id"`
		Title string `json:"title"`
		Body  string `json:"body"`
	}
	if err := ctx.UnmarshalBody(&req); err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": `请求体须为 {"title":"…","body":"…"}`})
	}
	p, created, err := s.memory.SaveScoped(scope, req.ID, req.Title, req.Body, "admin")
	if err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	msg := "项目记忆已更新"
	if created {
		msg = "已新建项目记忆"
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"page": p, "created": created, "message": msg})
}

// handleAcpWorkspaceMemoryDelete 删除一页项目记忆。
func (s *Server) handleAcpWorkspaceMemoryDelete(ctx *vhttp.Context) error {
	scope, err := s.workspaceMemoryScope(ctx.GinContext().Param("id"))
	if err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	if !s.memory.DeleteScoped(scope, ctx.GinContext().Param("page")) {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "未找到这页项目记忆"})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"message": "项目记忆已删除"})
}

// workspaceMemoryScope 校验工作区存在且记忆仓库可用，返回 scope（工作区 id）。
func (s *Server) workspaceMemoryScope(workspaceID string) (string, error) {
	if s.acp == nil {
		return "", fmt.Errorf("智能体功能未启用")
	}
	if s.memory == nil {
		return "", fmt.Errorf("长期记忆未启用")
	}
	if _, ok := s.acp.GetWorkspace(workspaceID); !ok {
		return "", fmt.Errorf("未找到工作区 %s", workspaceID)
	}
	return workspaceID, nil
}

// handleAcpChat 提交一轮智能体对话：POST /api/acp/threads/:id/chat，
// 请求体 {"message":"...", "attachments":["<上传id>"], "clientId":"c-xxx",
// "device":"手机端"}。
//
// **语义变更**：本接口不再返回 SSE 流，而是立刻返回 JSON
// {turnId, status, seq, session}（契约 docs/EVENTS-API.md §2.1）。这一轮在
// 后台执行，增量/步骤/收尾全部经事件总线广播到 session=acp:<threadID>；
// 两端都从 /api/events/stream?session=acp:<threadID> 读同一条流，不再是
// "发起端独占"（以前只有发起请求的那条连接看得到）。
//
// 撞上正在跑的一轮时：这一轮排进**服务端**队列（internal/acp/queue.go），
// 回 202 + status=queued + position（服务端队列里的真实位次）。服务端依次
// 开跑，两端看到的是同一条队列——不再各排各的。
func (s *Server) handleAcpChat(ctx *vhttp.Context) error {
	var req struct {
		Message     string   `json:"message"`
		Attachments []string `json:"attachments"`
		ClientID    string   `json:"clientId"`
		Device      string   `json:"device"`
	}
	if err := ctx.UnmarshalBody(&req); err != nil ||
		(strings.TrimSpace(req.Message) == "" && len(req.Attachments) == 0) {
		return ctx.JsonResponse(vhttp.Codes.BadRequest,
			map[string]string{"error": `请求体须为 {"message": "...", "attachments": [...]}`})
	}
	if s.chat == nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "聊天服务未启用（图片上传链路不可用）"})
	}
	threadID := ctx.GinContext().Param("id")

	// 附件 → 图片内容（复用聊天页的上传链路与目录）。
	var imgs []acp.Image
	for _, id := range req.Attachments {
		path, ok := s.chat.ResolveUpload(id)
		if !ok {
			return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "非法的附件 ID: " + id})
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "附件不存在或已过期"})
		}
		imgs = append(imgs, acp.Image{MIME: detectImageMIME(data), Data: data, ID: id})
	}

	question := strings.TrimSpace(req.Message)
	rctx := logx.WithID(ctx.Context(), logx.NextID())
	trace.Begin(logx.IDFrom(rctx), "agent", "acp:"+threadID, question)
	defer trace.End(logx.IDFrom(rctx), "")
	// 提交即返回：这一轮在后台继续跑。客户端断开也不影响它——"关页面 =
	// 中止"的旧语义已废弃（docs/MULTI-DEVICE-SYNC.md §3.3），关页面只是
	// 没人看着，结果照常广播给所有订阅者。
	res, err := s.acp.SubmitTurn(rctx, threadID, question, imgs,
		eventbus.Origin{ClientID: req.ClientID, Device: req.Device})
	if err != nil {
		logx.Printf(rctx, "[智能体] 提交失败: %v", err)
		trace.Record(rctx, "acp", "提交失败: %v", err)
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	trace.Record(rctx, "acp", "已提交 turn=%s status=%s", res.TurnID, res.Status)
	body := map[string]any{
		"turnId":  res.TurnID,
		"status":  res.Status,
		"seq":     res.Seq,
		"session": res.Session,
	}
	if res.Status == "queued" {
		// 202：正忙，这一轮排进了**服务端**队列（契约 §2.1）。
		// position 是服务端队列里的真实位次：两端看到的是同一份数字。
		body["position"] = res.Position
		return ctx.JsonResponse(vhttp.Code{Code: http.StatusAccepted, MsgKey: "accepted"}, body)
	}
	return ctx.JsonResponse(vhttp.Codes.Success, body)
}

// handleAcpQueue 返回这条会话的服务端队列快照：GET /api/acp/threads/:id/queue。
//
// 排队在服务端（internal/acp/queue.go），两端拿到的是同一份——手机端与桌面端
// 看到的排队项与位次完全一致，不需要各自再排一遍。
func (s *Server) handleAcpQueue(ctx *vhttp.Context) error {
	threadID := ctx.GinContext().Param("id")
	return ctx.JsonResponse(vhttp.Codes.Success, s.acp.QueueSnapshot(threadID))
}

// handleAcpQueueCancel 撤掉一个还没开跑的排队项：
// POST /api/acp/threads/:id/queue/cancel，body {"turnId":"..."}。
//
// 撤的是服务端队列里的那一条，两端同时生效（广播 turn.canceled）。
func (s *Server) handleAcpQueueCancel(ctx *vhttp.Context) error {
	var req struct {
		TurnID string `json:"turnId"`
	}
	if err := ctx.UnmarshalBody(&req); err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest,
			map[string]string{"error": `请求体须为 {"turnId": "..."}`})
	}
	threadID := ctx.GinContext().Param("id")
	if err := s.acp.CancelQueued(threadID, req.TurnID); err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"ok": true})
}

// handleAcpQueueMove 把一条排队项挪到指定位次：POST /api/acp/threads/:id/queue/move，
// body {"turnId":"...","position":1}（position 从 1 起，1 = 队首）。
//
// 挪的是服务端队列里的那一条：两端看到的是同一份新位次，不是各挪各的。
func (s *Server) handleAcpQueueMove(ctx *vhttp.Context) error {
	var req struct {
		TurnID   string `json:"turnId"`
		Position int    `json:"position"`
	}
	if err := ctx.UnmarshalBody(&req); err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest,
			map[string]string{"error": `请求体须为 {"turnId": "...", "position": 1}`})
	}
	threadID := ctx.GinContext().Param("id")
	if err := s.acp.MoveQueued(threadID, req.TurnID, req.Position); err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"ok": true})
}

// handleAcpQueueEdit 改一条排队项的文字：POST /api/acp/threads/:id/queue/edit，
// body {"turnId":"...","text":"改后的内容"}。
//
// 改的是服务端队列里的那一份（turnId、位次与图片不动）：只改前端的话，另一端
// 看到的还是旧内容。
func (s *Server) handleAcpQueueEdit(ctx *vhttp.Context) error {
	var req struct {
		TurnID string `json:"turnId"`
		Text   string `json:"text"`
	}
	if err := ctx.UnmarshalBody(&req); err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest,
			map[string]string{"error": `请求体须为 {"turnId": "...", "text": "..."}`})
	}
	threadID := ctx.GinContext().Param("id")
	if err := s.acp.EditQueued(threadID, req.TurnID, req.Text); err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"ok": true})
}

// handleAcpQueuePause 暂停/继续这条会话的队列：
// POST /api/acp/threads/:id/queue/pause，body {"paused":true|false}。
//
// 暂停是**服务端**状态：执行器停在队首前，两端都看到这个状态。
func (s *Server) handleAcpQueuePause(ctx *vhttp.Context) error {
	var req struct {
		Paused bool `json:"paused"`
	}
	if err := ctx.UnmarshalBody(&req); err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest,
			map[string]string{"error": `请求体须为 {"paused": true|false}`})
	}
	threadID := ctx.GinContext().Param("id")
	if err := s.acp.SetQueuePaused(threadID, req.Paused); err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"ok": true, "paused": req.Paused})
}

// sseIdleTimeout 是事件流连接的空闲上限：这么久一个事件都没有就主动断开，
// 好让服务端回收那些客户端已经忘了的「僵尸订阅」（见 handleEventStream 里的说明）。
//
// 做成变量而不是常量：测试要把它调小，才能验证「空闲到上限真的会被断开」。
var sseIdleTimeout = 15 * time.Minute

// handleEventStream 订阅会话事件流：GET /api/events/stream?session=<key>&since=<seq>。
//
// session 取值：主会话 "web"、ACP 会话 "acp:<threadID>"——两种都支持，
// 前端一套代码读两边的会话。事件源是会话事件总线（internal/eventbus），
// 主会话与 ACP 共用同一个实例，所以两端读到的是同一串事件，不会出现"两份渲染"。
//
// 帧格式与契约 §2.4 一致：顶层平铺的 JSON，一帧一行
// {"seq","type","turnId","clientId","device","session","at",...载荷}。
//
// since 是客户端已收到的最后一条 seq；缺省 0 = 只要新事件（契约 §2.4：
// 首屏已经全量拉过历史，再补一遍旧增量只会让同一段话显示两遍）。
func (s *Server) handleEventStream(ctx *vhttp.Context) error {
	bus := s.bus
	if bus == nil && s.acp != nil {
		// 兜底：没显式装配总线时用 ACP 管理器那条（同一实例，见 SetBus）。
		bus = s.acp.Bus()
	}
	if bus == nil {
		return ctx.JsonResponse(vhttp.Codes.InternalError, map[string]string{"error": "事件总线未就绪"})
	}
	session := strings.TrimSpace(ctx.GinContext().Query("session"))
	if session == "" {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "缺少参数 session"})
	}
	// ACP 会话要认一下 thread 存不存在：session 拼错时早点报错，
	// 别让客户端干等一条永远不来的流。
	if strings.HasPrefix(session, "acp:") && s.acp != nil {
		threadID := strings.TrimPrefix(session, "acp:")
		if _, ok := s.acp.Get(threadID); !ok {
			return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "未找到该对话"})
		}
	}
	since, _ := strconv.ParseInt(strings.TrimSpace(ctx.GinContext().Query("since")), 10, 64)
	sub, backlog, needResync := bus.Subscribe(session, since)
	defer sub.Close()

	gin := ctx.GinContext()
	gin.Header("Content-Type", "text/event-stream; charset=utf-8")
	gin.Header("Cache-Control", "no-cache")
	gin.Header("X-Accel-Buffering", "no")
	gin.Writer.WriteHeader(http.StatusOK)
	flusher, ok := gin.Writer.(http.Flusher)
	if !ok {
		return ctx.JsonResponse(vhttp.Codes.InternalError, map[string]string{"error": "连接不支持流式响应"})
	}
	write := func(frame map[string]any) bool {
		b, err := json.Marshal(frame)
		if err != nil {
			return false
		}
		if _, err := fmt.Fprintf(gin.Writer, "data: %s\n\n", b); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}
	// 第一帧 hello：告诉客户端这条会话当前最新序号（契约 §2.4）。
	if !write(eventFrame(eventbus.Event{Seq: sub.Current(), Type: eventbus.TypeHello, Session: session})) {
		return nil
	}
	if needResync {
		// 缺口太大补不齐：明说"请全量重拉"（主会话 GET /api/chat/history，
		// ACP GET /api/acp/threads/:id），不假装事件是连续的。seq 带上当前值，
		// 客户端据此校准游标（否则下一条事件会被当成缺口，陷入反复重拉）。
		if !write(eventFrame(eventbus.Event{Seq: sub.Current(), Type: eventbus.TypeResync, Session: session})) {
			return nil
		}
	}
	skip := 0
	if since <= 0 {
		skip = backlog // 只要新事件：缓冲里的旧增量跳过
	}
	events := sub.Events()
	idle := time.NewTimer(sseIdleTimeout)
	defer idle.Stop()
	// 客户端断开时请求上下文会被取消。盯着它，才能在客户端一走就退订——
	// 否则这条订阅会一直挂在内核里（每次刷新页面就多一条），而浏览器那边的
	// 连接位早就还回去了。
	reqDone := ctx.GinContext().Request.Context().Done()
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				return nil
			}
			if skip > 0 {
				skip--
				continue
			}
			if !write(eventFrame(ev)) {
				return nil // 客户端断开：退订即可，不影响这一轮的执行
			}
			// 有事件就重置空闲计时：这条连接还在被用着。
			if !idle.Stop() {
				select {
				case <-idle.C:
				default:
				}
			}
			idle.Reset(sseIdleTimeout)
		case <-reqDone:
			return nil // 客户端断开：立刻退订，别把订阅留在内核里
		case <-idle.C:
			// 空闲太久：主动断开这条连接。
			//
			// 为什么需要：客户端漏关的旧连接（僵尸）在服务端看仍是「活着的订阅」，
			// 浏览器那边却早把它忘了——它一直占着浏览器的同源连接池（上限 6 条），
			// 池子满了之后新连接建不起来，页面就再也收不到事件，只能刷新。
			// 断开后客户端会带 since 重连（退避 1s 起），内容从环形缓冲补齐：
			// 空闲窗口里本来就没有新事件，所以不会丢内容。
			return nil
		}
	}
}

// eventFrame 把总线事件摊平成契约里的顶层平铺帧。
//
// 为什么摊平而不是塞进 data 字段：前端的时间线渲染按 ev.delta / ev.step
// 这样的顶层键取载荷（web/src/turnevents.js），摊平后与旧的 SSE 帧键名
// 完全一致，前端改动最小（契约 §2.4）。
func eventFrame(ev eventbus.Event) map[string]any {
	frame := map[string]any{
		"seq":     ev.Seq,
		"type":    ev.Type,
		"session": ev.Session,
		"at":      ev.At,
	}
	if ev.TurnID != "" {
		frame["turnId"] = ev.TurnID
	}
	if ev.ClientID != "" {
		frame["clientId"] = ev.ClientID
	}
	if ev.Device != "" {
		frame["device"] = ev.Device
	}
	// 载荷摊平到顶层。Data 可能是 map（ACP 侧就是这么发的），也可能是别的
	// 发布方给的结构体——那就在这儿转成 map 再摊，别让某一端的载荷形状
	// 悄悄不同（前端只认顶层键）。
	if m, ok := ev.Data.(map[string]any); ok {
		for k, v := range m {
			frame[k] = v
		}
	} else if ev.Data != nil {
		if b, err := json.Marshal(ev.Data); err == nil {
			var m map[string]any
			if json.Unmarshal(b, &m) == nil {
				for k, v := range m {
					frame[k] = v
				}
			}
		}
	}
	return frame
}

// handleUploadGet 回读一张已上传的图片（智能体对话历史回显原图用）：
// GET /api/upload/:id，仅限 uploads 目录内合法 ID，登录后可读；ID 随机生成
// 不可枚举，内容不可变，允许长缓存。
func (s *Server) handleUploadGet(ctx *vhttp.Context) error {
	if s.chat == nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "聊天服务未启用"})
	}
	path, ok := s.chat.ResolveUpload(ctx.GinContext().Param("id"))
	if !ok {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "非法的附件 ID"})
	}
	if _, err := os.Stat(path); err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "附件不存在或已过期"})
	}
	gin := ctx.GinContext()
	gin.Header("Cache-Control", "private, max-age=86400")
	gin.File(path)
	return nil
}

// detectImageMIME 嗅探图片类型（与聊天页上传白名单一致：png/jpeg/webp）。
func detectImageMIME(data []byte) string {
	if len(data) >= 8 && string(data[:8]) == "\x89PNG\r\n\x1a\n" {
		return "image/png"
	}
	if len(data) >= 3 && string(data[:3]) == "\xff\xd8\xff" {
		return "image/jpeg"
	}
	if len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		return "image/webp"
	}
	return "application/octet-stream"
}

// handleAcpAuthStatus 返回某个 agent 的登录态与可用认证方式（设置页「认证」面板）。
// GET /api/acp/auth?agent=codex。默认会拉起一次 agent 进程做完整探测，因此比普通
// 读接口慢；带 quick=1 时只读本机信号（环境变量 / 凭据文件 / 配置里的密钥），
// 给列表里的状态徽章用——八台 agent 各拉一次进程既慢又有副作用。
func (s *Server) handleAcpAuthStatus(ctx *vhttp.Context) error {
	name := strings.TrimSpace(ctx.GinContext().Query("agent"))
	if name == "" {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "缺少 agent 参数"})
	}
	// mode=safe：拉起 agent 握手 + 建会话，但绝不调 authenticate（无副作用），
	// 给设置页的后台巡检用。
	if ctx.GinContext().Query("mode") == "safe" {
		st, err := s.acp.AuthStatusSafe(ctx.Context(), name)
		if err != nil {
			return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
		}
		return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"status": st})
	}
	if ctx.GinContext().Query("quick") == "1" {
		st, err := s.acp.AuthQuickStatus(name)
		if err != nil {
			return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
		}
		return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"status": st})
	}
	st, err := s.acp.AuthStatus(ctx.Context(), name)
	if err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"status": st})
}

// handleAcpAuth 执行一次认证（设置页「认证」面板的「认证」按钮）。
// POST /api/acp/auth {"name":"codex","methodId":"…","vars":{"OPENAI_API_KEY":"…"}}
//
// env_var 型认证要先把用户填的变量写进该 agent 的环境变量（落 config.yaml 的
// acp.agents[].env），否则下次拉起进程时这些凭据不在——这是"填了就生效"的关键。
// 密钥以明文存在 config.yaml 里，与设置页「额外环境变量」是同一条通道。
func (s *Server) handleAcpAuth(ctx *vhttp.Context) error {
	s.acpUpdateMu.Lock()
	defer s.acpUpdateMu.Unlock()
	var req struct {
		Name     string            `json:"name"`
		MethodID string            `json:"methodId"`
		Vars     map[string]string `json:"vars"`
	}
	if err := ctx.UnmarshalBody(&req); err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "请求体须为 JSON 对象"})
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "缺少 name 参数"})
	}
	if len(req.Vars) > 0 {
		if s.cfg == nil || s.configPath == "" {
			return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "配置不可用"})
		}
		found := false
		if err := s.cfg.Apply(func(n *config.Config) error {
			next := n.Acp.Normalized()
			for i := range next.Agents {
				if next.Agents[i].Name != name {
					continue
				}
				found = true
				if next.Agents[i].Env == nil {
					next.Agents[i].Env = map[string]string{}
				}
				for k, v := range req.Vars {
					next.Agents[i].Env[k] = v
				}
			}
			n.Acp = next
			return config.UpdateAcp(s.configPath, next)
		}); err != nil {
			return ctx.JsonResponse(vhttp.Codes.BadRequest,
				map[string]string{"error": "保存认证信息失败: " + err.Error()})
		}
		if !found {
			return ctx.JsonResponse(vhttp.Codes.BadRequest,
				map[string]string{"error": "清单里没有叫 " + name + " 的智能体"})
		}
		// 凭据变了：回收该 agent 的存活进程（配置变了就该重起），下次拉起带新环境变量。
		s.acp.Reload(s.cfg.Snapshot().Acp)
	}
	// methodId 为空 = 只存凭据不做认证（agent 没声明认证方式时，人自己填
	// 环境变量就够了，不必再调一次 authenticate）。
	if strings.TrimSpace(req.MethodID) == "" {
		return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{
			"result": acp.AuthResult{State: acp.AuthStateLoggedIn, Message: "凭据已保存到该 agent 的环境变量（下次拉起进程时生效）"},
		})
	}
	res, err := s.acp.Authenticate(ctx.Context(), name, strings.TrimSpace(req.MethodID), req.Vars)
	if err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"result": res})
}
