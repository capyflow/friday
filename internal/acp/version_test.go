package acp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/capyflow/friday/internal/config"
)

// resetVersionCache 清空探测缓存，避免用例之间互相污染。
func resetVersionCache() {
	versionMu.Lock()
	versionMemo = map[string]versionEntry{}
	versionMu.Unlock()
}

// writeFakeAgent 造一个假的 agent 可执行文件，输出 script 指定的内容。
// 返回绝对路径与"被调用次数"计数器的读取函数。
func writeFakeAgent(t *testing.T, body string) (string, func() int) {
	t.Helper()
	dir := t.TempDir()
	counter := filepath.Join(dir, "calls.txt")
	path := filepath.Join(dir, "fakeagent")
	script := "#!/bin/sh\necho x >> " + counter + "\n" + body + "\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("写假 agent 失败: %v", err)
	}
	read := func() int {
		data, err := os.ReadFile(counter)
		if err != nil {
			return 0
		}
		return strings.Count(string(data), "x")
	}
	return path, read
}

// 常规形态：输出里第一段版本号就是答案，前缀名字、后缀说明都不影响。
func TestDetectVersionParsesOutput(t *testing.T) {
	resetVersionCache()
	cases := []struct{ out, want string }{
		{"opencode 1.18.20", "1.18.20"},
		{"2.3.0", "2.3.0"},
		{"gemini 0.11 (build 8f2c)", "0.11"},
		{"zcode 1.2.0-beta.3\nextra line", "1.2.0-beta.3"},
		{"no version here", ""},
	}
	for _, c := range cases {
		path, _ := writeFakeAgent(t, "echo '"+c.out+"'")
		got := DetectVersion(config.AcpAgentConfig{Name: "fake", Command: path})
		if got != c.want {
			t.Errorf("输出 %q 解析成 %q，期望 %q", c.out, got, c.want)
		}
	}
}

// 包管理器拉起器不探测：npx 会现拉包，展示用不上这个代价。
func TestDetectVersionSkipsPackageLauncher(t *testing.T) {
	resetVersionCache()
	for _, cmd := range []string{"npx", "/opt/homebrew/bin/npx", "pnpm", "uvx"} {
		if got := DetectVersion(config.AcpAgentConfig{Name: "x", Command: cmd}); got != "" {
			t.Errorf("%s 不该被探测，得到 %q", cmd, got)
		}
	}
	if got := DetectVersion(config.AcpAgentConfig{Name: "x"}); got != "" {
		t.Errorf("空命令不该被探测，得到 %q", got)
	}
}

// 缓存：同一份二进制连问两次只跑一次进程；文件变了（升级）才重新探。
func TestDetectVersionCachesUntilBinaryChanges(t *testing.T) {
	resetVersionCache()
	path, calls := writeFakeAgent(t, "echo 'agent 7.0.0'")
	cfg := config.AcpAgentConfig{Name: "fake", Command: path}

	if got := DetectVersion(cfg); got != "7.0.0" {
		t.Fatalf("首次探测得到 %q", got)
	}
	if got := DetectVersion(cfg); got != "7.0.0" {
		t.Fatalf("二次探测得到 %q", got)
	}
	if n := calls(); n != 1 {
		t.Fatalf("缓存未命中：进程被拉起 %d 次", n)
	}

	// 覆盖内容 + 改 mtime，模拟 brew 升级。
	time.Sleep(10 * time.Millisecond)
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho x >> "+filepath.Join(filepath.Dir(path), "calls.txt")+"\necho 'agent 8.0.0'\n"), 0o755); err != nil {
		t.Fatalf("改写假 agent 失败: %v", err)
	}
	if got := DetectVersion(cfg); got != "8.0.0" {
		t.Fatalf("升级后探测得到 %q，期望 8.0.0", got)
	}
}

// 超时兜底：答不上来的 CLI 不能把设置页拖住。
func TestDetectVersionTimesOut(t *testing.T) {
	resetVersionCache()
	old := detectVersionTimeout
	detectVersionTimeout = 150 * time.Millisecond
	defer func() { detectVersionTimeout = old }()

	path, _ := writeFakeAgent(t, "sleep 5; echo '9.9.9'")
	start := time.Now()
	if got := DetectVersion(config.AcpAgentConfig{Name: "slow", Command: path}); got != "" {
		t.Fatalf("超时应返回空串，得到 %q", got)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("超时未生效，耗时 %v", elapsed)
	}
}
