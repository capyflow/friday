// meeting.go 是会议室的管理后台接口：创建议题、启动/停止、查询与删除。
// 运行事件不在这里走 SSE：统一发到 eventbus 的 meeting:<id>，前端用
// /api/events/stream?session=meeting:<id> 订阅（与主会话/ACP 同一条协议）。
package admin

import (
	"strings"

	vhttp "github.com/capyflow/vortexv3/server/http"

	"github.com/capyflow/friday/internal/meeting"
)

// handleMeetingsList 返回全部会议（新建的在前）。
func (s *Server) handleMeetingsList(ctx *vhttp.Context) error {
	// 列表只回摘要：发言正文可能上百 KB，详情页自己按 id 取。
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"meetings": s.meeting.ListSummaries()})
}

// handleMeetingCreate 新建草稿会议。
// body 直接是 meeting.Meeting 的字段：title/brief/context/participants/judge/maxRounds…
func (s *Server) handleMeetingCreate(ctx *vhttp.Context) error {
	var mt meeting.Meeting
	if err := ctx.UnmarshalBody(&mt); err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "请求体须为 JSON 对象"})
	}
	created, err := s.meeting.Create(mt)
	if err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"meeting": created})
}

// handleMeetingGet 返回单场会议。
func (s *Server) handleMeetingGet(ctx *vhttp.Context) error {
	id := strings.TrimSpace(ctx.GinContext().Param("id"))
	mt, ok := s.meeting.Get(id)
	if !ok {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "未找到该会议"})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"meeting": mt})
}

// handleMeetingStart 启动草稿会议（后台推进，立刻返回）。
func (s *Server) handleMeetingStart(ctx *vhttp.Context) error {
	id := strings.TrimSpace(ctx.GinContext().Param("id"))
	mt, err := s.meeting.Start(id)
	if err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"meeting": mt})
}

// handleMeetingStop 停止正在运行的会议（保留已产出的内容）。
func (s *Server) handleMeetingStop(ctx *vhttp.Context) error {
	id := strings.TrimSpace(ctx.GinContext().Param("id"))
	if err := s.meeting.Stop(id); err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	mt, _ := s.meeting.Get(id)
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"meeting": mt})
}

// handleMeetingDelete 删除会议（连带参会者会话与隐藏工作区）。
func (s *Server) handleMeetingDelete(ctx *vhttp.Context) error {
	id := strings.TrimSpace(ctx.GinContext().Param("id"))
	if !s.meeting.Delete(id) {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "未找到该会议"})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]string{"message": "已删除该会议"})
}
