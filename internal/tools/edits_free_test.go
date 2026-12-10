package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/capyflow/friday/internal/approval"
	"github.com/capyflow/friday/internal/config"
	"github.com/capyflow/friday/internal/mcp"
)

// TestInternalApprovalGating 编辑类内部审批的开关语义：confirm 模式默认需要审批；
// 开启编辑免审（acceptEdits/fullAccess 权限模式）后放行；auto/off 模式沿用历史直行。
func TestInternalApprovalGating(t *testing.T) {
	q := approval.New(string(approval.ModeConfirm), nil, time.Second)
	if !q.InternalApprovalRequired() {
		t.Fatal("confirm 模式默认应需要编辑审批")
	}
	q.SetEditsFree(true)
	if q.InternalApprovalRequired() {
		t.Fatal("开启编辑免审后不应需要审批")
	}
	q.SetEditsFree(false)
	if !q.InternalApprovalRequired() {
		t.Fatal("关闭后应恢复审批")
	}
	for _, mode := range []approval.Mode{approval.ModeAuto, approval.ModeOff} {
		q2 := approval.New(string(mode), nil, 0)
		if q2.InternalApprovalRequired() {
			t.Fatalf("%s 模式不应需要编辑审批", mode)
		}
	}
}

// TestWriteFileEditsFree acceptEdits 权限模式下 write_file 直行（无审批卡片）。
func TestWriteFileEditsFree(t *testing.T) {
	dir := t.TempDir()
	q := approval.New(string(approval.ModeConfirm), nil, 500*time.Millisecond)
	q.SetEditsFree(true)
	ft := FileTools{AllowDirs: []string{dir}}
	tool := &WriteFileTool{FileTools: ft, Approver: q}
	out, err := tool.Call(context.Background(), map[string]any{
		"path": filepath.Join(dir, "a.txt"), "content": "hi",
	})
	if err != nil || !strings.Contains(out, "已写入") {
		t.Fatalf("编辑免审下 write_file 应直行: %q %v", out, err)
	}
	if len(q.Pending()) != 0 {
		t.Fatalf("不应产生审批卡片: %+v", q.Pending())
	}
	// 关闭免审：同样调用进入审批且超时拒绝。
	q.SetEditsFree(false)
	if _, err := tool.Call(context.Background(), map[string]any{
		"path": filepath.Join(dir, "b.txt"), "content": "hi",
	}); err == nil {
		t.Fatal("confirm 模式未批准的写入应失败")
	}
}

// TestMcpEditEditsFree acceptEdits 权限模式下 mcp_edit 变更直行。
func TestMcpEditEditsFree(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("provider:\n  name: openai\n  baseURL: https://api.example.com/v1\n  model: demo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	q := approval.New(string(approval.ModeConfirm), nil, 500*time.Millisecond)
	q.SetEditsFree(true)
	mgr := mcp.NewManager(nil)
	defer mgr.Close()
	tool := &McpEditTool{Manager: mgr, Config: cfg, ConfigPath: path, Approver: q}

	out, err := tool.Call(context.Background(), map[string]any{
		"action": "add", "name": "blinko", "url": "https://b.example.com/mcp",
	})
	if err != nil || !strings.Contains(out, "已接入") {
		t.Fatalf("编辑免审下 mcp_edit add 应直行: %q %v", out, err)
	}
	if len(q.Pending()) != 0 {
		t.Fatalf("不应产生审批卡片: %+v", q.Pending())
	}
}

// TestWriteFileRefusedForMeetingSeat 无人值守席位（会议参会者/裁判）在"编辑免审"下
// 也不许写：免审批省掉的是"问人"，不是把写权限发给没人盯着屏幕的会话。会议又跳过了
// 轮前快照，放开写就等于改坏了没法还原。
func TestWriteFileRefusedForMeetingSeat(t *testing.T) {
	dir := t.TempDir()
	q := approval.New(string(approval.ModeConfirm), nil, 500*time.Millisecond)
	q.SetEditsFree(true) // 模拟 acceptEdits / fullAccess
	q.SetAutoDenyGate(func(o approval.Origin) string {
		if o.ThreadID == "meeting-thread" {
			return "会议席位无人值守，会议只读"
		}
		return ""
	})
	q.SetOriginResolver(func(context.Context) approval.Origin {
		return approval.Origin{Source: approval.SourceACP, ThreadID: "meeting-thread"}
	})

	tool := &WriteFileTool{FileTools: FileTools{AllowDirs: []string{dir}}, Approver: q}
	path := filepath.Join(dir, "a.txt")
	if _, err := tool.Call(context.Background(), map[string]any{"path": path, "content": "hi"}); err == nil {
		t.Fatal("会议席位的写入应被拒绝")
	} else if !errors.Is(err, approval.ErrDenied) {
		t.Fatalf("期望 ErrDenied，得到 %v", err)
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("被拒绝的写入不该落盘")
	}
	if len(q.Pending()) != 0 {
		t.Fatalf("不该产生审批卡: %+v", q.Pending())
	}

	// 非会议来源仍按免审直行。
	q.SetOriginResolver(func(context.Context) approval.Origin {
		return approval.Origin{Source: approval.SourceACP, ThreadID: "normal-thread"}
	})
	if _, err := tool.Call(context.Background(), map[string]any{"path": path, "content": "hi"}); err != nil {
		t.Fatalf("普通会话应直行: %v", err)
	}
}
