package acp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/capyflow/friday/internal/config"
)

func TestCatalogEntriesValid(t *testing.T) {
	seen := map[string]bool{}
	for _, e := range catalog {
		if e.ID == "" || e.Check == "" || e.InstallCmd == "" {
			t.Fatalf("目录条目字段不全: %+v", e)
		}
		if seen[e.ID] {
			t.Fatalf("目录 ID 重复: %s", e.ID)
		}
		seen[e.ID] = true
		if e.Template.Name == "" || e.Template.Command == "" {
			t.Fatalf("条目 %s 的启动模板不全", e.ID)
		}
	}
	if len(catalog) < 3 {
		t.Fatalf("目录至少应有 3 个条目，实际 %d", len(catalog))
	}
}

// TestCatalogLatestVersionMatchesUpdateAvailable 守护「升级徽标的两个版本号同源」。
//
// 场景：官方注册表说 2.180.0（已装 2.179.3），npm 缓存里还是旧的 2.179.2。
// 后端算出「可升级到 2.180.0」，但若 LatestVersion 仍报 npm 的旧值 2.179.2，
// 前端就会显示「可升级（v2.179.3 → v2.179.2）」——高版本向低版本升级
// （2026-11-06 实测）。所以 LatestVersion 必须取与 UpdateAvailable 同一个 avail。
func TestCatalogLatestVersionMatchesUpdateAvailable(t *testing.T) {
	// 官方注册表：codebuddy-code 最新 2.180.0
	regSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"version": "1",
			"agents": []map[string]any{{
				"id":      "codebuddy-code",
				"name":    "Codebuddy Code",
				"version": "2.180.0",
				"distribution": map[string]any{
					"npx": map[string]any{
						"package": "@tencent-ai/codebuddy-code@2.180.0",
						"args":    []string{"--acp"},
					},
				},
			}},
		})
	}))
	defer regSrv.Close()
	oldURL, oldHTTP := registryURLFn, registryHTTP
	registryURLFn = func() string { return regSrv.URL }
	registryHTTP = regSrv.Client()
	defer func() { registryURLFn, registryHTTP = oldURL, oldHTTP }()

	// npm 真值：故意给旧的 2.179.2（模拟 npm 缓存滞后于注册表）
	var fail atomic.Bool
	npmSrv, _ := newNpmTestSrv(t, map[string]string{"@tencent-ai/codebuddy-code": "2.179.2"}, &fail)
	withNpmSrv(t, npmSrv)

	cfg := testConfig(t)
	cfg.Agents = []config.AcpAgentConfig{{
		Name:    "codebuddy-code",
		Command: "npx",
		Args:    []string{"-y", "@tencent-ai/codebuddy-code@2.179.3", "--acp"},
		Version: "2.179.3",
	}}
	m := newTestManager(t, &cfg, nil, nil)
	m.registryBase = t.TempDir()

	var found *CatalogView
	for i := range m.Catalog(context.Background(), true) {
		v := m.Catalog(context.Background(), true)[i]
		if v.ID == "codebuddy-code" {
			found = &v
			break
		}
	}
	if found == nil {
		t.Fatal("目录里应有 codebuddy-code 条目")
	}
	if !found.UpdateAvailable {
		t.Fatalf("2.180.0 相对已装 2.179.3 应判为可升级，got LatestVersion=%q", found.LatestVersion)
	}
	// 关键断言：LatestVersion 必须是最终 avail（2.180.0），不能是 npm 的旧值。
	if found.LatestVersion != "2.180.0" {
		t.Fatalf("LatestVersion = %q，want 2.180.0（npm 旧值不得成为升级目标）", found.LatestVersion)
	}
}
func TestCatalogViewAndInstallUnknown(t *testing.T) {
	m := NewManager(func() config.AcpConfig { return config.AcpConfig{} }, nil, t.TempDir()+"/t.json")
	defer m.Close()
	m.registryOff = true // 离线：只验证内置目录
	views := m.Catalog(context.Background(), false)
	if len(views) != len(catalog) {
		t.Fatal("目录视图数量不符")
	}
	if _, err := m.Install(context.Background(), "no-such-agent"); err == nil {
		t.Fatal("未知条目应报错")
	} else if !strings.Contains(err.Error(), "目录中没有") {
		t.Fatalf("错误信息不符: %v", err)
	}
}

func TestZcodeEntryIsDirectAdapter(t *testing.T) {
	var e *CatalogEntry
	for i := range catalog {
		if catalog[i].ID == "zcode" {
			e = &catalog[i]
		}
	}
	if e == nil {
		t.Fatal("目录里没有 zcode 条目")
	}
	// zcode 无原生 ACP，接入面就是适配器本身：模板命令必须与 Check 一致，
	// 这样 templateWithPath 才会回填绝对路径（不能是 npx 启动器形态）。
	if e.Template.Command != e.Check {
		t.Fatalf("zcode 模板命令 %q 应与 Check %q 一致", e.Template.Command, e.Check)
	}
	if got := templateWithPath(e.Template, e.Check, "/usr/local/bin/zcode-acp-server"); got.Command != "/usr/local/bin/zcode-acp-server" {
		t.Fatalf("zcode 模板应回填绝对路径，实际 %q", got.Command)
	}
}

func TestTemplateWithPath(t *testing.T) {
	orig := lookPathFn
	t.Cleanup(func() { lookPathFn = orig })

	// CLI 形态：模板命令就是被探测的二进制，回填探测路径。
	cli := config.AcpAgentConfig{Name: "opencode", Command: "opencode", Args: []string{"acp"}}
	if got := templateWithPath(cli, "opencode", "/usr/local/bin/opencode"); got.Command != "/usr/local/bin/opencode" {
		t.Fatalf("CLI 模板应回填绝对路径，实际 %q", got.Command)
	}

	adapter := config.AcpAgentConfig{Name: "codex", Command: "npx", Args: []string{"-y", "@agentclientprotocol/codex-acp"}}
	// 启动器形态：绝不替换成被探测 CLI 的路径（参数会被当成 CLI 子命令），
	// 但要把启动器本身锚定成绝对路径（daemon 运行时 PATH 可能与安装时不同）。
	lookPathFn = func(string) (string, error) { return "/opt/node/bin/npx", nil }
	if got := templateWithPath(adapter, "codex", "/usr/local/bin/codex"); got.Command != "/opt/node/bin/npx" {
		t.Fatalf("启动器应锚定自身绝对路径，实际 %q", got.Command)
	}
	// 解析失败保留原名（spawn 失败会提示写绝对路径）。
	lookPathFn = func(string) (string, error) { return "", exec.ErrNotFound }
	if got := templateWithPath(adapter, "codex", "/usr/local/bin/codex"); got.Command != "npx" {
		t.Fatalf("解析失败应保留启动器原名，实际 %q", got.Command)
	}
	if got := templateWithPath(adapter, "codex", ""); got.Command != "npx" {
		t.Fatalf("未探测到路径且解析失败时应保留模板命令，实际 %q", got.Command)
	}
}

// scoped 包不能直接 npx <包名>：npx 会去找一个名字带斜杠的命令，报
// "sh: @scope/name: No such file or directory"。目录里凡是 scoped 的 npx 条目，
// 都必须用 npx -p <包> <bin> 显式点名包里的 bin。
func TestCatalogScopedNpxEntriesUseBinForm(t *testing.T) {
	for _, e := range catalog {
		if e.Template.Command != "npx" {
			continue
		}
		args := e.Template.Args
		scoped := ""
		for _, a := range args {
			if strings.HasPrefix(a, "@") {
				scoped = a
				break
			}
		}
		if scoped == "" {
			continue // 非 scoped 包（claude-code-acp 那种）不受这条约束
		}
		hasP := false
		for _, a := range args {
			if a == "-p" || a == "--package" {
				hasP = true
			}
		}
		if !hasP {
			t.Fatalf("%s 用的是 scoped 包 %s，必须写成 npx -p <包> <bin>：%v", e.ID, scoped, args)
		}
		last := args[len(args)-1]
		if strings.HasPrefix(last, "@") || strings.HasPrefix(last, "-") {
			t.Fatalf("%s 的最后一段应是包里的 bin 名，实际 %q：%v", e.ID, last, args)
		}
	}
}

// TestCatalogRegistryPackageDedup 守护「内置精选已覆盖的包不再从注册表出卡」。
//
// 场景：@agentclientprotocol/codex-acp 同时是内置 Codex（OpenAI）与注册表
// codex-acp 的底层包。两张卡都能各自「添加」，清单里就出现两个指向同一个
// 适配器包的 agent（2026-11-18 实测：codex 2.6.0 与 codex-acp 2.7.0 并存，
// 26 个会话绑前者、后者零绑定）。与内置同包的注册表条目必须直接跳过，
// 不同包的注册表条目不受影响。
func TestCatalogRegistryPackageDedup(t *testing.T) {
	regSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"version": "1",
			"agents": []map[string]any{
				{
					"id":      "codex-acp",
					"name":    "Codex",
					"version": "2.7.0",
					"distribution": map[string]any{
						"npx": map[string]any{
							"package": "@agentclientprotocol/codex-acp@2.7.0",
						},
					},
				},
				{
					"id":      "codebuddy-code",
					"name":    "Codebuddy Code",
					"version": "2.185.0",
					"distribution": map[string]any{
						"npx": map[string]any{
							"package": "@tencent-ai/codebuddy-code@2.185.0",
						},
					},
				},
			},
		})
	}))
	defer regSrv.Close()
	oldURL, oldHTTP := registryURLFn, registryHTTP
	registryURLFn = func() string { return regSrv.URL }
	registryHTTP = regSrv.Client()
	defer func() { registryURLFn, registryHTTP = oldURL, oldHTTP }()

	var fail atomic.Bool
	npmSrv, _ := newNpmTestSrv(t, map[string]string{
		"@agentclientprotocol/codex-acp": "2.7.0",
		"@tencent-ai/codebuddy-code":     "2.185.0",
	}, &fail)
	withNpmSrv(t, npmSrv)

	cfg := testConfig(t)
	m := newTestManager(t, &cfg, nil, nil)
	m.registryBase = t.TempDir()

	ids := map[string]bool{}
	for _, v := range m.Catalog(context.Background(), true) {
		ids[v.ID] = true
	}
	if ids["codex-acp"] {
		t.Fatal("注册表 codex-acp 与内置 Codex（OpenAI）同包，不应再出卡")
	}
	if !ids["codex"] {
		t.Fatal("内置 Codex（OpenAI）条目应保留")
	}
	if !ids["codebuddy-code"] {
		t.Fatal("不同包的注册表条目不受去重影响")
	}
}

// TestTemplatePkg 守护包名提取的两种形态：带版本 token 与 -p 裸 scoped 包
//（npxPackageToken 的 at > 0 守卫会跳过裸 scoped 包名，必须由 -p 分支兜住）。
func TestTemplatePkg(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"-y", "-p", "@agentclientprotocol/codex-acp", "codex-acp"}, "@agentclientprotocol/codex-acp"},
		{[]string{"-y", "-p", "@agentclientprotocol/codex-acp@2.7.0", "codex-acp"}, "@agentclientprotocol/codex-acp"},
		{[]string{"-y", "@tencent-ai/codebuddy-code@2.185.0", "--acp"}, "@tencent-ai/codebuddy-code"},
		{[]string{"acp"}, ""},
		{[]string{"--experimental-acp"}, ""},
	}
	for _, c := range cases {
		if got := templatePkg(c.args); got != c.want {
			t.Errorf("templatePkg(%v) = %q, want %q", c.args, got, c.want)
		}
	}
}

// TestCatalogBuiltinUpgradeBadge 守护「内置卡也能报可升级」。
//
// 注册表同包条目被去重后（见 TestCatalogRegistryPackageDedup），内置卡是该
// 适配器包唯一的升级入口。内置模板不带版本号，升级目标取 npm 真值，已装
// 版本取清单 version 戳 / 参数里的 <pkg>@ver token——codex 钉在 2.6.0 而
// npm 已 2.7.0 时必须亮徽标，否则适配器出新版用户没有任何入口可见。
func TestCatalogBuiltinUpgradeBadge(t *testing.T) {
	regSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"version": "1", "agents": []map[string]any{}})
	}))
	defer regSrv.Close()
	oldURL, oldHTTP := registryURLFn, registryHTTP
	registryURLFn = func() string { return regSrv.URL }
	registryHTTP = regSrv.Client()
	defer func() { registryURLFn, registryHTTP = oldURL, oldHTTP }()

	var fail atomic.Bool
	npmSrv, _ := newNpmTestSrv(t, map[string]string{"@agentclientprotocol/codex-acp": "2.7.0"}, &fail)
	withNpmSrv(t, npmSrv)

	cfg := testConfig(t)
	cfg.Agents = []config.AcpAgentConfig{{
		Name:    "codex",
		Command: "npx",
		Args:    []string{"-y", "-p", "@agentclientprotocol/codex-acp@2.6.0", "codex-acp"},
		Version: "2.6.0",
	}}
	m := newTestManager(t, &cfg, nil, nil)
	m.registryBase = t.TempDir()

	var found *CatalogView
	for _, v := range m.Catalog(context.Background(), true) {
		if v.ID == "codex" {
			found = &v
			break
		}
	}
	if found == nil {
		t.Fatal("目录里应有内置 codex 条目")
	}
	if !found.UpdateAvailable {
		t.Fatalf("钉在 2.6.0 而 npm 已 2.7.0，内置卡应报可升级，got LatestVersion=%q", found.LatestVersion)
	}
	if found.LatestVersion != "2.7.0" {
		t.Fatalf("LatestVersion = %q, want 2.7.0（升级目标必须与徽标同源）", found.LatestVersion)
	}
}

// TestCatalogUnpinnedAgentNoBadge 守护「unpinned 的常青 agent 不报可升级」。
// npx -p <包>（无版本号）每次启动解析最新，天然跟随新版；旧逻辑在
// a.Version=="" 时一律判可升级，会把这类 agent 永远标成有新版。
func TestCatalogUnpinnedAgentNoBadge(t *testing.T) {
	regSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"version": "1", "agents": []map[string]any{}})
	}))
	defer regSrv.Close()
	oldURL, oldHTTP := registryURLFn, registryHTTP
	registryURLFn = func() string { return regSrv.URL }
	registryHTTP = regSrv.Client()
	defer func() { registryURLFn, registryHTTP = oldURL, oldHTTP }()

	var fail atomic.Bool
	npmSrv, _ := newNpmTestSrv(t, map[string]string{"@zed-industries/claude-code-acp": "9.9.9"}, &fail)
	withNpmSrv(t, npmSrv)

	cfg := testConfig(t)
	cfg.Agents = []config.AcpAgentConfig{{
		Name:    "claude",
		Command: "npx",
		Args:    []string{"-y", "-p", "@zed-industries/claude-code-acp", "claude-code-acp"},
	}}
	m := newTestManager(t, &cfg, nil, nil)
	m.registryBase = t.TempDir()

	for _, v := range m.Catalog(context.Background(), true) {
		if v.ID == "claude-code" {
			if v.UpdateAvailable {
				t.Fatalf("claude 未钉版本（npx 启动即最新），不应报可升级")
			}
			return
		}
	}
	t.Fatal("目录里应有内置 claude-code 条目")
}

// TestInstallBuiltinUpgradesInPlace 守护「内置卡一键升级走原位 token 替换」。
// 升级必须改现有 codex 条目的版本 token 并保留参数形态，而不是照模板新建
// codex-acp 条目——后者正是 2026-11-18 清单里 codex/codex-acp 并存的成因。
func TestInstallBuiltinUpgradesInPlace(t *testing.T) {
	var fail atomic.Bool
	npmSrv, _ := newNpmTestSrv(t, map[string]string{"@agentclientprotocol/codex-acp": "2.7.0"}, &fail)
	withNpmSrv(t, npmSrv)

	cfg := testConfig(t)
	cfg.Agents = []config.AcpAgentConfig{{
		Name:    "codex",
		Command: "npx",
		Args:    []string{"-y", "-p", "@agentclientprotocol/codex-acp@2.6.0", "codex-acp"},
		Version: "2.6.0",
	}}
	m := newTestManager(t, &cfg, nil, nil)
	m.registryBase = t.TempDir()

	res, err := m.Install(context.Background(), "codex")
	if err != nil {
		t.Fatalf("内置条目对已注册钉版 agent 应原位升级: %v", err)
	}
	if !res.AlreadyRegistered {
		t.Fatal("应复用现有条目（AlreadyRegistered），不得新建")
	}
	if res.Version != "2.7.0" || res.Template.Version != "2.7.0" {
		t.Fatalf("升级目标应为 npm latest 2.7.0，got res=%q template=%q", res.Version, res.Template.Version)
	}
	if res.Template.Name != "codex" {
		t.Fatalf("升级应落在 codex 条目上，got %q", res.Template.Name)
	}
	want := []string{"-y", "-p", "@agentclientprotocol/codex-acp@2.7.0", "codex-acp"}
	if strings.Join(res.Template.Args, " ") != strings.Join(want, " ") {
		t.Fatalf("参数应只换版本 token，形态原样保留：got %v, want %v", res.Template.Args, want)
	}
}
