// acp_version_test.go 覆盖 /api/acp/config 的 detectedVersion 只读字段：
// 手动添加的本机二进制没有安装版本戳，接口要补一次实测版本，否则设置页
// 只能落到「版本未记录」——读起来像检测失败，其实是从来没测过。
package admin

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/capyflow/friday/internal/acp"
	"github.com/capyflow/friday/internal/config"
)

func TestAcpConfigReportsDetectedVersion(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "fakeagent")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho 'fakeagent 4.5.6'\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	s, _, token, _, _ := manageTestServer(t)
	s.cfg.Acp = config.AcpConfig{Enabled: true, Agents: []config.AcpAgentConfig{
		// 手动添加的本机二进制：没有版本戳，靠探测。
		{Name: "fake", Command: bin, Args: []string{"acp"}},
		// 安装时已登记版本戳的：不探测，直接回显戳。
		{Name: "pinned", Command: "npx", Version: "1.2.3"},
	}}
	m := acp.NewManager(func() config.AcpConfig { return s.cfg.Snapshot().Acp }, nil,
		filepath.Join(t.TempDir(), "threads.json"))
	s.acp = m
	t.Cleanup(m.Close)

	rec := setupTestRequest(s.Handler(), http.MethodGet, "/api/acp/config", nil, "127.0.0.1:1234", "localhost", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("读取配置失败: %d %s", rec.Code, rec.Body.String())
	}
	var env struct {
		Body struct {
			Acp struct {
				Agents []struct {
					Name            string `json:"name"`
					Version         string `json:"version"`
					DetectedVersion string `json:"detectedVersion"`
				} `json:"agents"`
			} `json:"acp"`
		} `json:"body"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	got := map[string][2]string{}
	for _, a := range env.Body.Acp.Agents {
		got[a.Name] = [2]string{a.Version, a.DetectedVersion}
	}
	if v, ok := got["fake"]; !ok || v[1] != "4.5.6" {
		t.Fatalf("没有版本戳的 agent 期望探测到 4.5.6，得到 %v（存在=%v）", v, ok)
	}
	if v := got["pinned"]; v[0] != "1.2.3" || v[1] != "" {
		t.Fatalf("有版本戳的 agent 不该被探测，得到 version=%q detected=%q", v[0], v[1])
	}
}
