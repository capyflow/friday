package admin

import (
	"strings"

	vhttp "github.com/capyflow/vortexv3/server/http"

	"github.com/capyflow/friday/internal/update"
)

// handleUpdate 检查更新（GET /api/update）。
//
// platform=android 时按手机资产选包；其余情况按内核运行平台。version 是客户端
// 自报版本（手机壳），空则用内核版本——桌面端不传。刷新参数 refresh=1 绕过 6h
// 缓存；cached=1 只读内存缓存、不发网络请求（界面先秒开上次结果）。
func (s *Server) handleUpdate(ctx *vhttp.Context) error {
	if s.update == nil {
		return ctx.JsonResponse(vhttp.Codes.Success, update.State{Error: "更新服务未启用"})
	}
	q := ctx.GinContext()
	st := s.update.Check(ctx.Context(), update.CheckOptions{
		Platform:  strings.TrimSpace(q.Query("platform")),
		Version:   strings.TrimSpace(q.Query("version")),
		Refresh:   q.Query("refresh") == "1",
		CacheOnly: q.Query("cached") == "1",
	})
	return ctx.JsonResponse(vhttp.Codes.Success, st)
}

// handleUpdateDownload 下载当前系统对应的安装包（POST /api/update/download）。
// 只负责下到数据目录并校验；安装由桌面壳/安卓壳自己做。
//
// remote=1 表示这是**远程请求**（手机端在别的设备上让这台电脑更新桌面端）：
// 下载状态里带上 remote 标记，桌面壳看到「就绪 + 远程」就自己替换重启
// （见 web/src/remote-update.js），不用人在电脑前点。
func (s *Server) handleUpdateDownload(ctx *vhttp.Context) error {
	if s.update == nil {
		return ctx.JsonResponse(vhttp.Codes.Success, update.DownloadState{
			State: update.DownloadError,
			Error: "更新服务未启用",
		})
	}
	var st update.DownloadState
	var err error
	if ctx.GinContext().Query("remote") == "1" {
		st, err = s.update.StartRemoteDownload(ctx.Context())
	} else {
		st, err = s.update.StartDownload(ctx.Context())
	}
	if err != nil {
		st.State = update.DownloadError
		st.Error = err.Error()
	}
	return ctx.JsonResponse(vhttp.Codes.Success, st)
}
