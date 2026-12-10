// version.go 负责回答一个展示用问题：这台 agent 现在到底是哪个版本。
//
// config.yaml 里的 version 是「安装时登记的版本戳」（M-4）：只有经 Friday 的
// 目录安装/升级才会写入。手动添加的本机二进制（homebrew 装的 opencode、
// gemini 之类）永远不会走进那条路，界面上只能落到「版本未记录」这个兜底分支
// ——用户看到的像是「检测失败」，其实是从没测过。
//
// 这里补一次实测：对没有版本戳的本机二进制跑 `<command> --version`，解析出
// 版本号。三条纪律：
//  1. 只对非包管理器拉起器（npx/npm/pnpm/bunx/uvx 等）探测——它们会现拉包，
//     既慢又可能改动磁盘，展示用不上这个代价；
//  2. 每次探测带超时（detectVersionTimeout），超时即当没探测到，绝不拖住设置页；
//  3. 按「可执行文件路径 + size + mtime」缓存：brew 升级后自动失效重新探测，
//     没换版本时重复打开设置页一分钱不花。
package acp

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/capyflow/friday/internal/config"
)

// detectVersionTimeout 单次 `--version` 的等待上限。实测三台本机二进制都在
// 1 秒内返回（opencode 0.49s、gemini 0.97s、claude 1.00s），3 秒留足冷盘缓存
// 与首次执行的余量；再慢就当它答不上来，不值得为一行展示文字继续等。
var detectVersionTimeout = 3 * time.Second

// detectVersionTTL 探测结果的保鲜期。二进制本身没变（路径+size+mtime 相同）
// 时直接复用；超过这个时长再问一次，兜住 mtime 没变的奇怪升级方式。
var detectVersionTTL = 10 * time.Minute

// versionPattern 取输出里第一段像版本号的文本：`1.18.20`、`2.3`、
// `0.8.7-beta.2` 都认。只看形状，不校验语义版本——各家的自称五花八门。
var versionPattern = regexp.MustCompile(`\b\d+\.\d+(?:\.\d+)?(?:[-+][0-9A-Za-z][0-9A-Za-z.]*)?`)

type versionEntry struct {
	version string
	at      time.Time
}

var (
	versionMu   sync.Mutex
	versionMemo = map[string]versionEntry{}
)

// DetectVersion 返回该 agent 本机二进制的实测版本，探测不到返回空串。
//
// 调用方负责判断「要不要探测」（已有版本戳、内置 agent 不必探）；这里只做
// 探测本身的过滤与缓存，保证对任何配置都不会 panic、不会挂住。
func DetectVersion(a config.AcpAgentConfig) string {
	command := strings.TrimSpace(a.Command)
	if command == "" || config.IsPackageLauncher(command) {
		return ""
	}
	bin, err := lookPathFn(command)
	if err != nil {
		return ""
	}
	if abs, err := filepath.Abs(bin); err == nil {
		bin = abs
	}
	key := versionCacheKey(bin)
	if key == "" {
		return ""
	}
	versionMu.Lock()
	if e, ok := versionMemo[key]; ok && time.Since(e.at) < detectVersionTTL {
		versionMu.Unlock()
		return e.version
	}
	versionMu.Unlock()

	version := runVersionProbe(bin)

	versionMu.Lock()
	// 目录里换了无数个二进制也不会让这张表无限长：超过上限就整表丢掉重建，
	// 代价只是下一轮重新猜一次。
	if len(versionMemo) > 64 {
		versionMemo = map[string]versionEntry{}
	}
	versionMemo[key] = versionEntry{version: version, at: time.Now()}
	versionMu.Unlock()
	return version
}

// versionCacheKey 用文件身份当缓存键：同一路径换了内容（升级）就换 key。
// 文件不存在或 stat 失败返回空串（不缓存，下次再试）。
func versionCacheKey(bin string) string {
	info, err := os.Stat(bin)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%s|%d|%d", bin, info.Size(), info.ModTime().UnixNano())
}

// runVersionProbe 真的跑一次 `<bin> --version`，从合并后的输出里抓版本号。
//
// 用独立进程组 + 自定义 Cancel：超时要把整棵子进程树带走（agent 的可执行文件
// 常是 node 壳脚本，只 kill 壳会留下孙进程）。
func runVersionProbe(bin string) string {
	ctx, cancel := context.WithTimeout(context.Background(), detectVersionTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, bin, "--version")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	// 拒绝交互：个别 CLI 在没有 TTY 时会等确认，超时兜底之外再堵一次。
	cmd.Stdin = strings.NewReader("")

	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return ""
	}
	// 有的实现先打版本再把退出码置成非零，能抓到版本号就认（err 只影响兜底）。
	if m := versionPattern.FindString(string(out)); m != "" {
		return m
	}
	if err != nil {
		return ""
	}
	return ""
}
