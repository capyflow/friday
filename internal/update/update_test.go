package update

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeProvider struct {
	mu            sync.Mutex
	m             *Manifest
	err           error
	body          []byte
	manifestCalls int
	openCalls     int
	openFn        func(context.Context, Asset) (io.ReadCloser, error)
}

func (f *fakeProvider) Name() string { return "fake" }

func (f *fakeProvider) Manifest(context.Context) (*Manifest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.manifestCalls++
	if f.err != nil {
		return nil, f.err
	}
	return f.m, nil
}

func (f *fakeProvider) Open(ctx context.Context, a Asset) (io.ReadCloser, error) {
	f.mu.Lock()
	f.openCalls++
	fn, body := f.openFn, f.body
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, a)
	}
	return io.NopCloser(bytes.NewReader(body)), nil
}

func (f *fakeProvider) fetches() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.manifestCalls
}

func (f *fakeProvider) downloads() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.openCalls
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func testAsset(version, platform string, payload []byte) Asset {
	return Asset{
		Name:   "Friday_" + version + "_" + platform + ".dmg",
		URL:    "https://example.com/Friday_" + version + "_" + platform + ".dmg",
		Size:   int64(len(payload)),
		SHA256: digest(payload),
	}
}

func manifestFor(version, platform string, payload []byte) *Manifest {
	return &Manifest{
		Schema:  manifestSchema,
		Version: version,
		Tag:     "v" + version,
		Assets:  map[string]Asset{platform: testAsset(version, platform, payload)},
	}
}

func testEngine(t *testing.T, current string, p Provider) *Engine {
	t.Helper()
	return &Engine{
		provider: p,
		current:  current,
		dataDir:  t.TempDir(),
		now:      time.Now,
	}
}

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"0.7.7", "0.7.8", -1},
		{"0.7.10", "0.7.9", 1},
		{"v0.7.7", "0.7.7", 0},
		{"0.8.0", "0.7.99", 1},
		{"1.0.0", "0.99.99", 1},
		{"0.7.8-beta.1", "0.7.8", -1},
		{"0.7.8", "0.7.8-beta.1", 1},
	}
	for _, c := range cases {
		got, err := compareVersions(c.a, c.b)
		if err != nil {
			t.Fatalf("compareVersions(%q, %q): %v", c.a, c.b, err)
		}
		if got != c.want {
			t.Fatalf("compareVersions(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
	if _, err := compareVersions("1.0", "1.0.0"); err == nil {
		t.Fatal("两段版本号应报错")
	}
}

func TestComparableVersionSkipsDevBuilds(t *testing.T) {
	for _, s := range []string{"dev", "dev-abc", "desktop-v0.7.7", "0.7.7-dirty.261029", ""} {
		if comparableVersion(s) {
			t.Fatalf("%q 不应参与版本比较", s)
		}
	}
	for _, s := range []string{"0.7.7", "v0.7.7", "0.7.8-beta.1"} {
		if !comparableVersion(s) {
			t.Fatalf("%q 应参与版本比较", s)
		}
	}
}

func TestValidateManifest(t *testing.T) {
	payload := []byte("hello")
	good := manifestFor("0.7.8", "android", payload)
	if err := validateManifest(good); err != nil {
		t.Fatalf("合法清单被拒: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*Manifest)
	}{
		{"schema", func(m *Manifest) { m.Schema = 9 }},
		{"version", func(m *Manifest) { m.Version = "0.7" }},
		{"empty assets", func(m *Manifest) { m.Assets = nil }},
		{"name mismatch", func(m *Manifest) {
			a := m.Assets["android"]
			a.Name = "Friday_0.7.7_android.dmg"
			m.Assets["android"] = a
		}},
		{"bad sha", func(m *Manifest) {
			a := m.Assets["android"]
			a.SHA256 = "abc"
			m.Assets["android"] = a
		}},
		{"zero size", func(m *Manifest) {
			a := m.Assets["android"]
			a.Size = 0
			m.Assets["android"] = a
		}},
	}
	for _, c := range cases {
		m := manifestFor("0.7.8", "android", payload)
		c.mutate(m)
		if err := validateManifest(m); err == nil {
			t.Fatalf("%s: 应拒绝非法清单", c.name)
		}
	}
}

func TestCheckAvailable(t *testing.T) {
	payload := []byte("pkg")
	p := &fakeProvider{m: manifestFor("0.7.8", platformKey(""), payload)}
	e := testEngine(t, "0.7.7", p)

	st := e.Check(context.Background(), CheckOptions{})
	if st.Available == nil || !*st.Available {
		t.Fatalf("应提示有更新: %+v", st)
	}
	if st.Latest != "0.7.8" || st.Asset == nil || st.Asset.SHA256 != digest(payload) {
		t.Fatalf("新版信息不对: %+v", st)
	}
	if st.Mode != modeFor("") {
		t.Fatalf("mode = %q", st.Mode)
	}

	st = e.Check(context.Background(), CheckOptions{})
	if p.fetches() != 1 {
		t.Fatalf("TTL 内不应重新取清单（fetches=%d）", p.fetches())
	}
	_ = st
}

func TestCheckCacheOnly(t *testing.T) {
	payload := []byte("pkg")
	p := &fakeProvider{m: manifestFor("0.7.8", platformKey(""), payload)}
	e := testEngine(t, "0.7.7", p)

	// 还没有缓存：不发请求，只回报当前版本（界面继续显示「正在检查」）。
	st := e.Check(context.Background(), CheckOptions{CacheOnly: true})
	if p.fetches() != 0 {
		t.Fatalf("只读缓存不应取清单（fetches=%d）", p.fetches())
	}
	if st.Current != "0.7.7" || st.Latest != "" || st.Available != nil {
		t.Fatalf("无缓存时应只回报当前版本: %+v", st)
	}

	// 正常检查一次后，缓存应能立刻给出同样结果。
	if st := e.Check(context.Background(), CheckOptions{}); st.Available == nil || !*st.Available {
		t.Fatalf("首次检查失败: %+v", st)
	}
	st = e.Check(context.Background(), CheckOptions{CacheOnly: true})
	if p.fetches() != 1 {
		t.Fatalf("只读缓存不应再取清单（fetches=%d）", p.fetches())
	}
	if st.Latest != "0.7.8" || st.Available == nil || !*st.Available || st.Asset == nil {
		t.Fatalf("缓存应给出与检查一致的结果: %+v", st)
	}
}

func TestCheckNoUpdate(t *testing.T) {
	p := &fakeProvider{m: manifestFor("0.7.7", platformKey(""), []byte("x"))}
	e := testEngine(t, "0.7.8", p)
	st := e.Check(context.Background(), CheckOptions{})
	if st.Available == nil || *st.Available {
		t.Fatalf("不应提示更新: %+v", st)
	}
	if st.Asset != nil {
		t.Fatal("没有更新时不应下发资产")
	}
}

func TestCheckDevSkipsFetch(t *testing.T) {
	p := &fakeProvider{err: errors.New("不应被调用")}
	e := testEngine(t, "dev-abc", p)
	st := e.Check(context.Background(), CheckOptions{})
	if !st.Dev || st.Error != "" {
		t.Fatalf("开发版应跳过检查: %+v", st)
	}
}

func TestCheckUnknownClientVersion(t *testing.T) {
	payload := []byte("apk")
	p := &fakeProvider{m: manifestFor("0.7.8", "android", payload)}
	e := testEngine(t, "0.7.7", p)
	st := e.Check(context.Background(), CheckOptions{Platform: "android", Version: "1.0"})
	if st.Available != nil {
		t.Fatalf("版本号不可比时应返回 null: %+v", st)
	}
	if st.Latest != "0.7.8" || st.Asset == nil {
		t.Fatalf("仍应返回最新版信息: %+v", st)
	}
}

func TestCheckMissingPlatform(t *testing.T) {
	p := &fakeProvider{m: manifestFor("0.7.8", "android", []byte("x"))}
	e := testEngine(t, "0.7.7", p)
	st := e.Check(context.Background(), CheckOptions{})
	if st.Available == nil || *st.Available {
		t.Fatalf("缺平台时不应声称有更新: %+v", st)
	}
	if !strings.Contains(st.Error, "安装包") {
		t.Fatalf("应给出缺包提示: %+v", st)
	}
}

func TestCheckStaleCache(t *testing.T) {
	payload := []byte("x")
	p := &fakeProvider{m: manifestFor("0.7.8", platformKey(""), payload)}
	e := testEngine(t, "0.7.7", p)
	now := time.Now()
	e.now = func() time.Time { return now }

	if st := e.Check(context.Background(), CheckOptions{}); st.Available == nil {
		t.Fatalf("首次检查失败: %+v", st)
	}
	now = now.Add(checkTTL + time.Minute)
	p.mu.Lock()
	p.err = errors.New("断网")
	p.mu.Unlock()

	st := e.Check(context.Background(), CheckOptions{})
	if !st.Stale || st.Latest != "0.7.8" {
		t.Fatalf("应回退缓存并标记 stale: %+v", st)
	}
	if !strings.Contains(st.Error, "断网") {
		t.Fatalf("应说明检查失败: %+v", st)
	}
}

func TestDownloadSucceeds(t *testing.T) {
	payload := []byte("apk-bytes")
	p := &fakeProvider{m: manifestFor("0.7.8", platformKey(""), payload), body: payload}
	e := testEngine(t, "0.7.7", p)

	if _, err := e.StartDownload(context.Background()); err != nil {
		t.Fatalf("开始下载: %v", err)
	}
	st := waitDownload(t, e, DownloadReady)
	f, err := os.ReadFile(st.Path)
	if err != nil {
		t.Fatalf("读取产物: %v", err)
	}
	if !bytes.Equal(f, payload) {
		t.Fatalf("产物内容不对: %q", f)
	}

	// 重复调用不应再开一个任务。
	before := p.downloads()
	if _, err := e.StartDownload(context.Background()); err != nil {
		t.Fatalf("重复开始下载: %v", err)
	}
	if p.downloads() != before {
		t.Fatalf("已完成时不应重新下载")
	}
}

// TestRemoteDownloadMarksRemote 远程下载（手机端让这台电脑更新桌面端）在下载状态
// 上带 remote 标记：桌面壳据此自己替换重启（见 web/src/remote-update.js）。
// 普通下载不带这个标记——本机下的包仍由人在界面上点「重启并更新」。
func TestRemoteDownloadMarksRemote(t *testing.T) {
	payload := []byte("dmg-bytes")
	p := &fakeProvider{m: manifestFor("0.7.8", platformKey(""), payload), body: payload}
	e := testEngine(t, "0.7.7", p)

	// 本机下载：没有 remote 标记。
	if _, err := e.StartDownload(context.Background()); err != nil {
		t.Fatalf("开始下载: %v", err)
	}
	st := waitDownload(t, e, DownloadReady)
	if st.Remote {
		t.Fatalf("本机下载不该带 remote 标记: %+v", st)
	}

	// 远程请求打在同一个任务上：标记升上去（桌面端才知道下载完要自己装）。
	if _, err := e.StartRemoteDownload(context.Background()); err != nil {
		t.Fatalf("远程下载: %v", err)
	}
	st = waitDownload(t, e, DownloadReady)
	if !st.Remote {
		t.Fatalf("远程下载应带 remote 标记: %+v", st)
	}

	// 远程请求不该重新下载（同一个任务，只是标记升级）。
	before := p.downloads()
	if _, err := e.StartRemoteDownload(context.Background()); err != nil {
		t.Fatalf("重复远程下载: %v", err)
	}
	if p.downloads() != before {
		t.Fatalf("远程请求不该重新下载")
	}
}

func TestCheckResetsStaleReadyDownload(t *testing.T) {
	payload := []byte("v1-content")
	p := &fakeProvider{m: manifestFor("0.7.9", platformKey(""), payload), body: payload}
	e := testEngine(t, "0.7.8", p)

	if _, err := e.StartDownload(context.Background()); err != nil {
		t.Fatalf("开始下载: %v", err)
	}
	waitDownload(t, e, DownloadReady)

	// 发布侧重打包：同版本、内容换新（sha 变了）
	payload2 := []byte("v2-content")
	p.mu.Lock()
	p.m = manifestFor("0.7.9", platformKey(""), payload2)
	p.mu.Unlock()
	st := e.Check(context.Background(), CheckOptions{Refresh: true})
	if st.Download.State != DownloadIdle {
		t.Fatalf("sha 变了应作废旧下载: %+v", st.Download)
	}
	if st.Available == nil || !*st.Available {
		t.Fatalf("仍应提示有更新: %+v", st)
	}
}

func TestDownloadSHAMismatch(t *testing.T) {
	payload := []byte("apk-bytes")
	m := manifestFor("0.7.8", platformKey(""), payload)
	a := m.Assets[platformKey("")]
	a.SHA256 = strings.Repeat("0", 64)
	m.Assets[platformKey("")] = a
	p := &fakeProvider{m: m, body: payload}
	e := testEngine(t, "0.7.7", p)

	if _, err := e.StartDownload(context.Background()); err != nil {
		t.Fatalf("开始下载: %v", err)
	}
	st := waitDownload(t, e, DownloadError)
	if !strings.Contains(st.Error, "校验失败") {
		t.Fatalf("错误应说明校验失败: %+v", st)
	}
	wantPath := filepath.Join(e.dataDir, "updates", "0.7.8", m.Assets[platformKey("")].Name)
	if _, err := os.Stat(wantPath); err == nil {
		t.Fatal("校验失败时不应留下成品文件")
	}
	if _, err := os.Stat(wantPath + ".part"); err == nil {
		t.Fatal("校验失败时应清掉半成品")
	}
}

func waitDownload(t *testing.T, e *Engine, want string) DownloadState {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st := e.downloadSnapshot("", "")
		if st.State == want {
			return st
		}
		if st.State == DownloadError && want != DownloadError {
			t.Fatalf("下载失败: %+v", st)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("等待下载状态 %q 超时，当前 %+v", want, e.downloadSnapshot("", ""))
	return DownloadState{}
}

func TestProviderGithubURL(t *testing.T) {
	p, err := newProvider("github://capyflow/friday", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	mp, ok := p.(*manifestProvider)
	if !ok || mp.name != "github" {
		t.Fatalf("provider = %#v", p)
	}
	want := "https://github.com/capyflow/friday/releases/latest/download/latest.json"
	if mp.manifestURL != want {
		t.Fatalf("manifestURL = %q", mp.manifestURL)
	}
}

func TestProviderRejectsBadSource(t *testing.T) {
	for _, s := range []string{"", "ftp://x/y", "github://onlyowner", "http://example.com/latest.json"} {
		if _, err := newProvider(s, nil, nil); err == nil {
			t.Fatalf("%q 应被拒绝", s)
		}
	}
}

func TestManifestProviderResolvesRelativeAssets(t *testing.T) {
	payload := []byte("x")
	sha := digest(payload)
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		if r.URL.Path != "/pkg/latest.json" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{
			"schema": 1,
			"version": "0.7.8",
			"assets": {
				"android": {
					"name": "Friday-mobile-v0.7.8.apk",
					"url": "Friday-mobile-v0.7.8.apk",
					"size": 1,
					"sha256": "`+sha+`"
				}
			}
		}`)
	}))
	defer srv.Close()

	p, err := newProvider(srv.URL+"/pkg/latest.json", srv.Client(), srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	m, err := p.Manifest(context.Background())
	if err != nil {
		t.Fatalf("取清单: %v", err)
	}
	if gotPath != "/pkg/latest.json" {
		t.Fatalf("请求路径 = %q", gotPath)
	}
	want := srv.URL + "/pkg/Friday-mobile-v0.7.8.apk"
	if m.Assets["android"].URL != want {
		t.Fatalf("资产地址 = %q, want %q", m.Assets["android"].URL, want)
	}
}
