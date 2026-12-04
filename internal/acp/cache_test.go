// cache_test.go 覆盖 npm 缓存目录的只读视图：物化目录的归属判定（agent /
// tooling / unknown）、版本不一致时的如实上报、物化路径的解析，以及 TTL 缓存
// 命中时不重复扫盘。
package acp

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/capyflow/friday/internal/config"
)

// withNpmCacheDir 把 npm 缓存目录指向给定路径，并清掉 TTL 缓存（测试之间互不干扰）。
func withNpmCacheDir(t *testing.T, dir string) {
	t.Helper()
	oldDir, oldScan, oldTTL := npmCacheDirFn, npmCacheScanFn, npmCacheTTL
	npmCacheDirFn = func() (string, error) { return dir, nil }
	npmCacheScanFn = cachedNpmScan
	npmCacheStore = npmCacheStoreT{}
	t.Cleanup(func() {
		npmCacheDirFn, npmCacheScanFn, npmCacheTTL = oldDir, oldScan, oldTTL
		npmCacheStore = npmCacheStoreT{}
	})
}

// writeNpxPkg 造一个物化目录里的包：<root>/_npx/<hash>/node_modules/<pkg>/package.json。
func writeNpxPkg(t *testing.T, root, hash, pkg, version string) {
	t.Helper()
	dir := filepath.Join(root, "_npx", hash, "node_modules", filepath.FromSlash(pkg))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	meta := fmt.Sprintf(`{"name":%q,"version":%q}`, pkg, version)
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(meta), 0o644); err != nil {
		t.Fatal(err)
	}
	// 附一个实体文件，让体积非零（目录体积断言才有东西可验）。
	if err := os.WriteFile(filepath.Join(dir, "index.js"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestNpxPkgOf(t *testing.T) {
	cases := []struct {
		name    string
		args    []string
		wantPkg string
		wantVer string
	}{
		{"-p 带版本", []string{"-y", "-p", "@agentclientprotocol/codex-acp@2.7.0", "codex-acp"}, "@agentclientprotocol/codex-acp", "2.7.0"},
		{"-p 裸 scoped 包", []string{"-y", "-p", "@minimax-ai/code", "mcode"}, "@minimax-ai/code", ""},
		{"-p 非 scoped 包", []string{"-y", "-p", "rea-agents@6.7.0", "rea-agents", "mcp"}, "rea-agents", "6.7.0"},
		{"裸 token", []string{"-y", "@openai/codex@0.166.0"}, "@openai/codex", "0.166.0"},
		{"--package 连写", []string{"--package=rea-agents@6.7.0", "rea-agents"}, "rea-agents", "6.7.0"},
		{"没有包", []string{"--experimental-acp"}, "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pkg, ver := npxPkgOf(c.args)
			if pkg != c.wantPkg || ver != c.wantVer {
				t.Fatalf("npxPkgOf(%v) = (%q, %q)，want (%q, %q)", c.args, pkg, ver, c.wantPkg, c.wantVer)
			}
		})
	}
}

func TestNpmCacheInfoMissingDir(t *testing.T) {
	withNpmCacheDir(t, filepath.Join(t.TempDir(), "no-such-cache"))
	info := NpmCacheInfo(nil, nil)
	if info.Exists {
		t.Fatalf("目录不存在时 exists 应为 false: %+v", info)
	}
	if info.TotalBytes != 0 || info.CacacheBytes != 0 || info.OtherBytes != 0 {
		t.Fatalf("目录不存在时体积应全为 0: %+v", info)
	}
	if info.NpxDirs == nil {
		t.Fatal("npxDirs 应为空数组而不是 null")
	}
	if len(info.NpxDirs) != 0 {
		t.Fatalf("目录不存在时不该有物化目录: %+v", info.NpxDirs)
	}
}

func TestNpmCacheInfoEmptyDir(t *testing.T) {
	root := t.TempDir()
	withNpmCacheDir(t, root)
	info := NpmCacheInfo(nil, nil)
	if !info.Exists {
		t.Fatalf("目录存在时 exists 应为 true: %+v", info)
	}
	if info.TotalBytes != 0 || len(info.NpxDirs) != 0 {
		t.Fatalf("空目录应无体积无物化目录: %+v", info)
	}
}

func TestNpmCacheInfoClassifiesDirs(t *testing.T) {
	root := t.TempDir()
	writeNpxPkg(t, root, "1ec07e5be83baeb5", "@minimax-ai/code", "0.7.7")
	writeNpxPkg(t, root, "52bcef41704d468e", "@agentclientprotocol/codex-acp", "2.7.0")
	writeNpxPkg(t, root, "a1722018f28f9df2", "rea-agents", "6.7.0")
	writeNpxPkg(t, root, "d000000000000000", "some-random-pkg", "1.0.0")
	// _cacache 与顶层其余条目也算体积（total = cacache + other + npx）。
	cacache := filepath.Join(root, "_cacache", "content-v2")
	if err := os.MkdirAll(cacache, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cacache, "blob"), make([]byte, 100), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "_logs"), make([]byte, 10), 0o644); err != nil {
		t.Fatal(err)
	}
	withNpmCacheDir(t, root)

	agents := []config.AcpAgentConfig{
		{Name: "minimax-code", Command: "npx", Args: []string{"-y", "-p", "@minimax-ai/code@0.7.7", "mcode"}},
		{Name: "codex", Command: "npx", Args: []string{"-y", "-p", "@agentclientprotocol/codex-acp@2.7.0", "codex-acp"}},
	}
	servers := []config.McpServerConfig{
		{Name: "rea", Command: "/opt/homebrew/bin/npx", Args: []string{"-y", "-p", "rea-agents@6.7.0", "rea-agents", "mcp"}},
	}
	info := NpmCacheInfo(agents, servers)

	cases := []struct {
		hash      string
		wantKind  string
		wantAgent []string
	}{
		{"1ec07e5be83baeb5", CacheKindAgent, []string{"minimax-code"}},
		{"52bcef41704d468e", CacheKindAgent, []string{"codex"}},
		{"a1722018f28f9df2", CacheKindTooling, []string{}},
		{"d000000000000000", CacheKindUnknown, []string{}},
	}
	if len(info.NpxDirs) != len(cases) {
		t.Fatalf("物化目录数不对: %+v", info.NpxDirs)
	}
	for i, c := range cases {
		got := info.NpxDirs[i]
		if got.Hash != c.hash {
			t.Fatalf("第 %d 个目录的 hash 不对: %+v", i, got)
		}
		if got.Kind != c.wantKind {
			t.Errorf("%s 的 kind = %q，want %q", c.hash, got.Kind, c.wantKind)
		}
		if len(got.Agents) != len(c.wantAgent) {
			t.Errorf("%s 的 agents = %v，want %v", c.hash, got.Agents, c.wantAgent)
			continue
		}
		for j, name := range c.wantAgent {
			if got.Agents[j] != name {
				t.Errorf("%s 的 agents = %v，want %v", c.hash, got.Agents, c.wantAgent)
			}
		}
		if got.Path == "" || got.Bytes == 0 {
			t.Errorf("%s 的路径或体积为空: %+v", c.hash, got)
		}
	}
	if info.CacacheBytes != 100 {
		t.Errorf("cacacheBytes = %d，want 100", info.CacacheBytes)
	}
	if info.OtherBytes != 10 {
		t.Errorf("otherBytes = %d，want 10", info.OtherBytes)
	}
	var npxSum int64
	for _, d := range info.NpxDirs {
		npxSum += d.Bytes
	}
	if info.TotalBytes != info.CacacheBytes+info.OtherBytes+npxSum {
		t.Errorf("totalBytes 与分项之和不符: %+v", info)
	}
}

func TestNpmCacheInfoVersionMismatch(t *testing.T) {
	root := t.TempDir()
	// 盘上是旧版本（配置钉的是 2.7.0）。
	writeNpxPkg(t, root, "52bcef41704d468e", "@agentclientprotocol/codex-acp", "2.6.0")
	withNpmCacheDir(t, root)
	agents := []config.AcpAgentConfig{
		{Name: "codex", Command: "npx", Args: []string{"-y", "-p", "@agentclientprotocol/codex-acp@2.7.0", "codex-acp"}},
	}
	info := NpmCacheInfo(agents, nil)
	if len(info.NpxDirs) != 1 {
		t.Fatalf("物化目录数不对: %+v", info.NpxDirs)
	}
	dir := info.NpxDirs[0]
	// 归属按包名判定：版本对不上也仍然是这台 agent 的。
	if dir.Kind != CacheKindAgent || len(dir.Agents) != 1 || dir.Agents[0] != "codex" {
		t.Fatalf("版本不一致时归属仍应是 agent: %+v", dir)
	}
	if len(dir.VersionMismatches) != 1 {
		t.Fatalf("应报出一条版本不一致: %+v", dir.VersionMismatches)
	}
	m := dir.VersionMismatches[0]
	if m.Agent != "codex" || m.Package != "@agentclientprotocol/codex-acp" ||
		m.Configured != "2.7.0" || m.Installed != "2.6.0" {
		t.Fatalf("版本不一致记录不对: %+v", m)
	}
	// 实际装的版本要出现在包清单里（前端显示的是盘上真值）。
	if len(dir.Packages) != 1 || dir.Packages[0] != "@agentclientprotocol/codex-acp@2.6.0" {
		t.Fatalf("包清单应带实际版本: %v", dir.Packages)
	}
}

func TestNpmCacheMaterializedPaths(t *testing.T) {
	root := t.TempDir()
	writeNpxPkg(t, root, "1ec07e5be83baeb5", "@minimax-ai/code", "0.7.7")
	withNpmCacheDir(t, root)
	agents := []config.AcpAgentConfig{
		// 走 npx 且已物化
		{Name: "minimax-code", Command: "npx", Args: []string{"-y", "-p", "@minimax-ai/code@0.7.7", "mcode"}},
		// 走 npx 但本机没跑过（没有物化目录）
		{Name: "claude", Command: "npx", Args: []string{"-y", "-p", "@zed-industries/claude-code-acp", "claude-code-acp"}},
		// 走本机二进制：没有物化目录
		{Name: "opencode", Command: "/opt/homebrew/bin/opencode", Args: []string{"acp"}},
	}
	paths := NpmCacheMaterializedPaths(agents)
	want := filepath.Join(root, "_npx", "1ec07e5be83baeb5")
	if paths["minimax-code"] != want {
		t.Fatalf("minimax-code 的物化路径 = %q，want %q", paths["minimax-code"], want)
	}
	if _, ok := paths["claude"]; ok {
		t.Fatalf("还没跑过的 agent 不该有物化路径: %+v", paths)
	}
	if _, ok := paths["opencode"]; ok {
		t.Fatalf("本机二进制的 agent 不该有物化路径: %+v", paths)
	}
}

func TestNpmCacheMaterializedPathsPrefersMatchingVersion(t *testing.T) {
	root := t.TempDir()
	writeNpxPkg(t, root, "aaaa", "@agentclientprotocol/codex-acp", "2.6.0")
	writeNpxPkg(t, root, "bbbb", "@agentclientprotocol/codex-acp", "2.7.0")
	withNpmCacheDir(t, root)
	agents := []config.AcpAgentConfig{
		{Name: "codex", Command: "npx", Args: []string{"-y", "-p", "@agentclientprotocol/codex-acp@2.7.0", "codex-acp"}},
	}
	paths := NpmCacheMaterializedPaths(agents)
	want := filepath.Join(root, "_npx", "bbbb")
	if paths["codex"] != want {
		t.Fatalf("应取版本吻合的那份: %q，want %q", paths["codex"], want)
	}
}

func TestDirBytesTimesOut(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < 200; i++ {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("f%03d", i)), make([]byte, 1024), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// 预算给 0：立刻收工，返回已扫到的字节并标 partial（宁可偏低也别挂住接口）。
	n, partial := dirBytes(root, 0)
	if !partial {
		t.Fatalf("超时扫描应标 partial: bytes=%d", n)
	}
	// 预算充足时应扫完整且不标 partial。
	n, partial = dirBytes(root, 30*time.Second)
	if partial {
		t.Fatalf("预算充足不该标 partial")
	}
	if n != 200*1024 {
		t.Fatalf("体积 = %d，want %d", n, 200*1024)
	}
}

func TestNpmCacheInfoDirWithoutPackages(t *testing.T) {
	root := t.TempDir()
	// 物化目录存在但 node_modules 是空的：包清单为空数组，归属认不出来。
	empty := filepath.Join(root, "_npx", "ffff000000000000", "node_modules")
	if err := os.MkdirAll(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	withNpmCacheDir(t, root)
	info := NpmCacheInfo([]config.AcpAgentConfig{
		{Name: "codex", Command: "npx", Args: []string{"-y", "-p", "@agentclientprotocol/codex-acp@2.7.0", "codex-acp"}},
	}, nil)
	if len(info.NpxDirs) != 1 {
		t.Fatalf("物化目录数不对: %+v", info.NpxDirs)
	}
	dir := info.NpxDirs[0]
	if dir.Kind != CacheKindUnknown || len(dir.Agents) != 0 {
		t.Fatalf("空 node_modules 不该归属任何 agent: %+v", dir)
	}
	if dir.Packages == nil || len(dir.Packages) != 0 {
		t.Fatalf("包清单应为空数组: %v", dir.Packages)
	}
}

func TestNpmCacheScanUsesTTLCache(t *testing.T) {
	root := t.TempDir()
	writeNpxPkg(t, root, "1ec07e5be83baeb5", "@minimax-ai/code", "0.7.7")
	withNpmCacheDir(t, root)

	scans := 0
	orig := npmCacheScanDirFn
	npmCacheScanDirFn = func(dir string, budget time.Duration) *npmScan {
		scans++
		return orig(dir, budget)
	}
	t.Cleanup(func() { npmCacheScanDirFn = orig })

	if got := len(NpmCacheInfo(nil, nil).NpxDirs); got != 1 {
		t.Fatalf("物化目录数不对: %d", got)
	}
	NpmCacheInfo(nil, nil)
	NpmCacheMaterializedPaths(nil)
	if scans != 1 {
		t.Fatalf("TTL 内不该重复扫盘，实际扫了 %d 次", scans)
	}
	// TTL 内看到的还是旧快照（磁盘上新增的目录不该立刻出现）。
	writeNpxPkg(t, root, "9999999999999999", "another-pkg", "1.0.0")
	if got := len(NpmCacheInfo(nil, nil).NpxDirs); got != 1 {
		t.Fatalf("TTL 内应命中缓存，实际看到 %d 个目录", got)
	}
	// TTL 过期后重扫（磁盘上的新目录这时才看得见）。
	npmCacheTTL = time.Millisecond
	time.Sleep(5 * time.Millisecond)
	if got := len(NpmCacheInfo(nil, nil).NpxDirs); got != 2 {
		t.Fatalf("TTL 过期后应重扫并看到 2 个目录，实际 %d", got)
	}
	if scans != 2 {
		t.Fatalf("TTL 过期后应重扫一次，实际扫了 %d 次", scans)
	}
}
