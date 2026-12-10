// catalog_featured_test.go 守护「明确支持的 agent 名单」：默认只展示这几家，
// 注册表里几十条没验证过的 agent 折起来（2026-12-10 收敛范围）。
package acp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestFeaturedAgentListExplicit(t *testing.T) {
	want := []string{"opencode", "codex", "claude-code", "zcode", "minimax-code", "codebuddy-code", "qoder"}
	for _, id := range want {
		if !featuredAgentIDs[id] {
			t.Errorf("精选名单缺少 %s：它会被折叠到「显示全部」后面", id)
		}
	}
	// 名单外的（注册表里没人验证过的）不得混进来，否则收敛等于没做。
	for _, id := range []string{"cursor", "cline", "goose", "gemini", "opencode-v2"} {
		if featuredAgentIDs[id] {
			t.Errorf("%s 不该在精选名单里", id)
		}
	}
	if len(featuredAgentIDs) != len(want) {
		t.Errorf("精选名单有 %d 项，期望 %d 项（新增一家要显式改这里）", len(featuredAgentIDs), len(want))
	}
}

func TestCatalogMarksFeaturedEntries(t *testing.T) {
	regSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"version": "1",
			"agents": []map[string]any{
				{"id": "qoder", "name": "Qoder CLI", "version": "1.1.109", "distribution": map[string]any{
					"npx": map[string]any{"package": "qoder-cli@1.1.109", "args": []string{"--acp"}},
				}},
				{"id": "cursor", "name": "Cursor", "version": "9.9.9", "distribution": map[string]any{
					"npx": map[string]any{"package": "cursor-acp@9.9.9", "args": []string{"--acp"}},
				}},
			},
		})
	}))
	defer regSrv.Close()
	oldURL, oldHTTP := registryURLFn, registryHTTP
	registryURLFn = func() string { return regSrv.URL }
	registryHTTP = regSrv.Client()
	t.Cleanup(func() { registryURLFn, registryHTTP = oldURL, oldHTTP })

	var fail atomic.Bool
	npmSrv, _ := newNpmTestSrv(t, map[string]string{}, &fail)
	withNpmSrv(t, npmSrv)

	m := newTestManager(t, nil, nil, nil)
	m.registryBase = t.TempDir()

	got := map[string]bool{}
	for _, v := range m.Catalog(context.Background(), true) {
		got[v.ID] = v.Featured
	}
	// 内置条目：只有名单内的才算精选。
	if !got["opencode"] || !got["codex"] {
		t.Errorf("内置的 opencode/codex 应为精选，got opencode=%v codex=%v", got["opencode"], got["codex"])
	}
	if !got["qoder"] {
		t.Error("registry 里的 qoder 应为精选")
	}
	if got["cursor"] {
		t.Error("registry 里的 cursor 不该是精选")
	}
}
