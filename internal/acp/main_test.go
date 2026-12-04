package acp

import (
	"os"
	"testing"
)

// TestMain 把包级缓存目录指到临时目录。
//
// defaultAcpBaseDir 返回的是相对路径 "acp"——内核启动时已 chdir 到数据目录，
// 相对路径落在那儿正合适。可测试里 cwd 是包目录，官方目录缓存与 npm 版本缓存
// 就会落进源码树（internal/acp/acp/），每次跑测试都留一身垃圾。这里统一挪走。
func TestMain(m *testing.M) {
	base, err := os.MkdirTemp("", "friday-acp-test-")
	if err != nil {
		panic(err)
	}
	oldBase, oldNpm := acpBaseDirFn, npmCacheDirFn
	acpBaseDirFn = func() (string, error) { return base, nil }
	npmCacheDirFn = func() (string, error) { return base + "/npm-cache", nil }
	code := m.Run()
	acpBaseDirFn, npmCacheDirFn = oldBase, oldNpm
	os.RemoveAll(base)
	os.Exit(code)
}
