package meeting

import "testing"

// Create 只信自己分配的东西：客户端传进来的 workspaceId 必须被丢弃。
// Delete 会按这个字段回收工作区（连它下面的所有会话一起删），而它只该由 run
// 在真正建好隐藏工作区后写入——信任入参等于让一次构造请求删掉用户真实的工作区。
func TestCreateIgnoresClientWorkspaceID(t *testing.T) {
	m, _ := newTestManager(t, func(string) string { return "【立场】同意\n【必须修改】无\n【阻塞】否" })
	in := testMeeting()
	in.WorkspaceID = "ws-user-real" // 用户真实工作区
	created, err := m.Create(in)
	if err != nil {
		t.Fatalf("创建失败: %v", err)
	}
	if created.WorkspaceID != "" {
		t.Fatalf("workspaceId 应被清空，得到 %q", created.WorkspaceID)
	}
	again, ok := m.Get(created.ID)
	if !ok || again.WorkspaceID != "" {
		t.Fatalf("落盘的会议仍带着 workspaceId: %+v", again.WorkspaceID)
	}
}
