// acp_cache_test.go 覆盖 npm 缓存目录的只读接口：/api/acp/cache 的体积与归属，
// 以及 /api/acp/config 里每个 agent 的 materializedPath（只读字段）。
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

// writeNpxPkgForTest 造一个物化目录里的包（<root>/_npx/<hash>/node_modules/<pkg>）。
func writeNpxPkgForTest(t *testing.T, root, hash, pkg, version string) {
	t.Helper()
	dir := filepath.Join(root, "_npx", hash, "node_modules", filepath.FromSlash(pkg))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	meta := "{\"name\":\"" + pkg + "\",\"version\":\"" + version + "\"}"
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(meta), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.js"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestAcpCacheReportsNpmCacheLayout(t *testing.T) {
	// 内核启动已 chdir 到数据目录：这里 chdir 到临时目录，npm-cache/ 就落在它下面。
	tmp := t.TempDir()
	t.Chdir(tmp)
	cacheRoot := filepath.Join(tmp, "npm-cache")
	writeNpxPkgForTest(t, cacheRoot, "52bcef41704d468e", "@agentclientprotocol/codex-acp", "2.7.0")
	writeNpxPkgForTest(t, cacheRoot, "a1722018f28f9df2", "rea-agents", "6.7.0")

	s, _, token, _, _ := manageTestServer(t)
	s.cfg.Acp = config.AcpConfig{Enabled: true, Agents: []config.AcpAgentConfig{{
		Name: "codex", Command: "npx",
		Args: []string{"-y", "-p", "@agentclientprotocol/codex-acp@2.7.0", "codex-acp"},
	}}}
	s.cfg.Mcp.Servers = []config.McpServerConfig{{
		Name: "rea", Command: "/opt/homebrew/bin/npx",
		Args: []string{"-y", "-p", "rea-agents@6.7.0", "rea-agents", "mcp"},
	}}
	m := acp.NewManager(func() config.AcpConfig { return s.cfg.Snapshot().Acp }, nil, filepath.Join(t.TempDir(), "threads.json"))
	s.acp = m
	t.Cleanup(m.Close)

	rec := setupTestRequest(s.Handler(), http.MethodGet, "/api/acp/cache", nil, "127.0.0.1:1234", "localhost", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("读取缓存信息失败: %d %s", rec.Code, rec.Body.String())
	}
	var env struct {
		Body struct {
			Dir        string `json:"dir"`
			Exists     bool   `json:"exists"`
			TotalBytes int64  `json:"totalBytes"`
			NpxDirs    []struct {
				Hash     string   `json:"hash"`
				Kind     string   `json:"kind"`
				Agents   []string `json:"agents"`
				Packages []string `json:"packages"`
			} `json:"npxDirs"`
		} `json:"body"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("解析缓存响应 %s: %v", rec.Body.String(), err)
	}
	if env.Body.Dir != cacheRoot {
		t.Fatalf("dir = %q，want %q", env.Body.Dir, cacheRoot)
	}
	if !env.Body.Exists || env.Body.TotalBytes == 0 {
		t.Fatalf("缓存目录应存在且有体积: %+v", env.Body)
	}
	if len(env.Body.NpxDirs) != 2 {
		t.Fatalf("物化目录数不对: %+v", env.Body.NpxDirs)
	}
	kinds := map[string]string{}
	for _, d := range env.Body.NpxDirs {
		kinds[d.Hash] = d.Kind
	}
	if kinds["52bcef41704d468e"] != "agent" {
		t.Errorf("codex 的物化目录应归 agent: %+v", env.Body.NpxDirs)
	}
	if kinds["a1722018f28f9df2"] != "tooling" {
		t.Errorf("MCP 服务器的物化目录应归 tooling: %+v", env.Body.NpxDirs)
	}
}

func TestAcpConfigCarriesMaterializedPath(t *testing.T) {
	tmp := t.TempDir()
	t.Chdir(tmp)
	cacheRoot := filepath.Join(tmp, "npm-cache")
	writeNpxPkgForTest(t, cacheRoot, "52bcef41704d468e", "@agentclientprotocol/codex-acp", "2.7.0")

	s, _, token, _, _ := manageTestServer(t)
	s.cfg.Acp = config.AcpConfig{Enabled: true, Agents: []config.AcpAgentConfig{
		{Name: "codex", Command: "npx",
			Args: []string{"-y", "-p", "@agentclientprotocol/codex-acp@2.7.0", "codex-acp"}},
		{Name: "opencode", Command: "/opt/homebrew/bin/opencode", Args: []string{"acp"}},
	}}
	m := acp.NewManager(func() config.AcpConfig { return s.cfg.Snapshot().Acp }, nil, filepath.Join(t.TempDir(), "threads.json"))
	s.acp = m
	t.Cleanup(m.Close)

	rec := setupTestRequest(s.Handler(), http.MethodGet, "/api/acp/config", nil, "127.0.0.1:1234", "localhost", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("读取配置失败: %d %s", rec.Code, rec.Body.String())
	}
	var env struct {
		Body struct {
			Acp struct {
				Enabled bool `json:"enabled"`
				Agents  []struct {
					Name             string   `json:"name"`
					Command          string   `json:"command"`
					Args             []string `json:"args"`
					MaterializedPath string   `json:"materializedPath"`
				} `json:"agents"`
			} `json:"acp"`
		} `json:"body"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("解析配置响应 %s: %v", rec.Body.String(), err)
	}
	// 顶层字段必须原样保留（前端设置页还在用），不能因为多带一个只读字段而丢。
	var raw struct {
		Body struct {
			Acp map[string]any `json:"acp"`
		} `json:"body"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("解析配置响应 %s: %v", rec.Body.String(), err)
	}
	for _, key := range []string{"enabled", "idleKillSeconds", "handshakeTimeoutSeconds", "sessionTimeoutSeconds", "facade"} {
		if _, ok := raw.Body.Acp[key]; !ok {
			t.Fatalf("配置响应少了原有字段 %q: %v", key, raw.Body.Acp)
		}
	}
	got := map[string]string{}
	for _, a := range env.Body.Acp.Agents {
		got[a.Name] = a.MaterializedPath
		// 只读字段之外，原有字段必须原样回显（前端还在用）。
		if a.Name == "codex" && (a.Command != "npx" || len(a.Args) != 4) {
			t.Fatalf("agent 条目的原有字段被改动了: %+v", a)
		}
	}
	want := filepath.Join(cacheRoot, "_npx", "52bcef41704d468e")
	if got["codex"] != want {
		t.Fatalf("codex 的 materializedPath = %q，want %q", got["codex"], want)
	}
	if got["opencode"] != "" {
		t.Fatalf("本机二进制的 agent 不该有物化路径: %q", got["opencode"])
	}
}
