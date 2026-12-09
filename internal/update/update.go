// Package update 提供应用更新检查与下载。
//
// 更新源通过 Provider 抽象：当前实现 github://（GitHub Release 里的 latest.json）
// 与 https://（S3/OSS/CDN/自建静态站的同格式清单）。版本比较、平台选包、下载、
// sha256 校验与进度都在本包，Provider 只负责把清单取回来并解析资产地址。
package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// 清单 schema 版本：以后结构不兼容时递增，旧客户端明确拒绝而不是误读。
const manifestSchema = 1

// 检查结果的缓存时长。界面上的「检查更新」带 refresh=1 可绕过。
const checkTTL = 6 * time.Hour

// 下载状态。
const (
	DownloadIdle        = "idle"
	DownloadDownloading = "downloading"
	DownloadReady       = "ready"
	DownloadError       = "error"
)

// Manifest 是各更新源归一化后的统一清单（即 latest.json）。
type Manifest struct {
	Schema      int              `json:"schema"`
	Version     string           `json:"version"`
	Tag         string           `json:"tag"`
	PublishedAt string           `json:"published_at"`
	Notes       string           `json:"notes"`
	NotesURL    string           `json:"notes_url"`
	Assets      map[string]Asset `json:"assets"`
}

// Asset 是一个平台对应的安装包。URL 可以为相对路径，Provider 取回清单后
// 会基于清单所在目录解析成绝对地址。
type Asset struct {
	Name        string `json:"name"`
	URL         string `json:"url"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256"`
	VersionCode int    `json:"versionCode,omitempty"`
}

// AssetInfo 是下发给界面的资产信息（不含内部字段）。
type AssetInfo struct {
	Name        string `json:"name"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256"`
	URL         string `json:"url"`
	VersionCode int    `json:"versionCode,omitempty"`
}

// DownloadState 是当前下载任务快照。
type DownloadState struct {
	State    string `json:"state"`
	Received int64  `json:"received"`
	Total    int64  `json:"total"`
	Path     string `json:"path,omitempty"`
	Error    string `json:"error,omitempty"`
	// Remote 为真表示这次下载是**远程**发起的：手机端在别的设备上让这台电脑
	// 更新桌面端。下载完内核不自己装（内核装不了 macOS 的 .app），而是等桌面
	// 壳看到这个标记去替换重启（见 web/src/remote-update.js）。
	Remote bool `json:"remote,omitempty"`
}

// State 是 GET /api/update 的响应。Available 为 nil 表示无法判断
// （客户端版本号不合法等）；Error 有值不代表 HTTP 失败，界面照常渲染。
type State struct {
	Current   string        `json:"current"`
	Latest    string        `json:"latest,omitempty"`
	Available *bool         `json:"available"`
	Notes     string        `json:"notes,omitempty"`
	NotesURL  string        `json:"notesUrl,omitempty"`
	Asset     *AssetInfo    `json:"asset,omitempty"`
	Download  DownloadState `json:"download"`
	Mode      string        `json:"mode"`
	CheckedAt string        `json:"checkedAt,omitempty"`
	Stale     bool          `json:"stale,omitempty"`
	Error     string        `json:"error,omitempty"`
	Dev       bool          `json:"dev,omitempty"`
}

// CheckOptions 是检查更新的参数。Platform 只决定选哪个资产（android / 其它）；
// Version 是客户端自报版本（手机壳），空则用内核版本。
//
// CacheOnly 只读内存里的清单快照，不发网络请求：界面可以先秒开上次结果，
// 同时另发一个 Refresh 请求拿最新值。没有缓存时返回空 State（只有 Current），
// 界面据此保持「正在检查」。
type CheckOptions struct {
	Platform  string
	Version   string
	Refresh   bool
	CacheOnly bool
}

// Options 是 Engine 的构造参数。
type Options struct {
	CurrentVersion string
	Source         string
	DataDir        string
	Now            func() time.Time
	MetaClient     *http.Client
	FileClient     *http.Client
}

// Engine 持有更新源、清单缓存与当前下载任务。一个进程一个实例。
type Engine struct {
	provider  Provider
	sourceErr error
	current   string
	dataDir   string
	now       func() time.Time

	mu        sync.Mutex
	fetchMu   sync.Mutex
	cache     *Manifest
	checkedAt time.Time

	dlMu sync.Mutex
	dl   *download
}

type download struct {
	version  string
	asset    Asset
	state    string
	received atomic.Int64
	total    int64
	path     string
	err      string
	cancel   context.CancelFunc
	done     chan struct{} // runDownload 收尾时关闭：换包重下前等它清理完半成品
	// remote 标记这次下载是远程请求的（手机端让电脑更新桌面端）。
	remote bool
}

// New 构造更新引擎。Source 非法不会让启动失败：错误留给 Check 以状态形式返回，
// 界面能显示「更新源不可用」，应用其它功能照常。
func New(o Options) *Engine {
	now := o.Now
	if now == nil {
		now = time.Now
	}
	meta := o.MetaClient
	if meta == nil {
		meta = &http.Client{Timeout: 30 * time.Second}
	}
	file := o.FileClient
	if file == nil {
		file = &http.Client{Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			ResponseHeaderTimeout: 30 * time.Second,
		}}
	}
	dataDir := strings.TrimSpace(o.DataDir)
	if dataDir == "" {
		dataDir = "."
	}
	if abs, err := filepath.Abs(dataDir); err == nil {
		dataDir = abs
	}
	p, err := newProvider(o.Source, meta, file)
	return &Engine{
		provider:  p,
		sourceErr: err,
		current:   strings.TrimSpace(o.CurrentVersion),
		dataDir:   dataDir,
		now:       now,
	}
}

// Check 检查更新。网络/清单错误不返回 error，而是写进 State.Error：界面据此
// 显示重试，不需要区分 HTTP 状态。
func (e *Engine) Check(ctx context.Context, o CheckOptions) State {
	clientVersion := strings.TrimSpace(o.Version)
	current := e.current
	if clientVersion != "" {
		current = clientVersion
	}
	st := State{Current: current, Mode: modeFor(o.Platform), Download: e.downloadSnapshot("", "")}
	if e.sourceErr != nil {
		st.Error = e.sourceErr.Error()
		return st
	}
	// 手机页面可能拿不到壳版本（浏览器直访或很老的壳）：仍然返回最新版信息，
	// 但不判断新旧，让用户自己下载。桌面开发版（dev-*、dirty）直接跳过检查。
	unknownClient := o.Platform == "android" && clientVersion == ""
	if clientVersion == "" && !unknownClient && !comparableVersion(current) {
		st.Dev = true
		return st
	}

	var m *Manifest
	var checkedAt time.Time
	var stale bool
	var err error
	if o.CacheOnly {
		m, checkedAt = e.cachedManifest()
		if m == nil {
			// 还没缓存过：返回只有 Current 的 State，界面继续显示「正在检查」，
			// 等随后的 Refresh 请求带结果回来。
			return st
		}
	} else {
		m, checkedAt, stale, err = e.loadManifest(ctx, o.Refresh)
		if m == nil {
			st.Error = err.Error()
			return st
		}
	}
	st.Latest = m.Version
	st.Notes = m.Notes
	st.NotesURL = m.NotesURL
	st.CheckedAt = checkedAt.Format(time.RFC3339)
	st.Stale = stale
	if stale && err != nil {
		st.Error = "检查更新失败，当前显示的是上次结果：" + err.Error()
	}

	key := platformKey(o.Platform)
	a, ok := m.Assets[key]
	if !ok {
		avail := false
		st.Available = &avail
		st.Error = fmt.Sprintf("最新版 %s 暂未提供当前平台的安装包", m.Version)
		st.Download = e.downloadSnapshot(m.Version, "")
		return st
	}
	st.Asset = &AssetInfo{Name: a.Name, Size: a.Size, SHA256: a.SHA256, URL: a.URL, VersionCode: a.VersionCode}

	if unknownClient || !comparableVersion(current) {
		// 版本号不可比：能拿出清单，但不替你判断新旧。
		st.Download = e.downloadSnapshot(m.Version, a.SHA256)
		return st
	}
	cmp, err := compareVersions(m.Version, current)
	if err != nil {
		st.Error = err.Error()
		st.Download = e.downloadSnapshot(m.Version, a.SHA256)
		return st
	}
	avail := cmp > 0
	st.Available = &avail
	if !avail {
		st.Asset = nil
	}
	st.Download = e.downloadSnapshot(m.Version, a.SHA256)
	return st
}

// OpenPlatform 按平台打开最新安装包的读取流，供浏览器直访时从内核同域下载。
//
// 不落盘也不校验：浏览器侧没有校验与安装能力，它拿到文件后交给系统安装器；
// 壳的下载仍走 StartDownload（落盘 + sha256 校验 + 安装器）。返回资产元信息
// 供响应头使用（文件名与大小）。
func (e *Engine) OpenPlatform(ctx context.Context, platform string) (io.ReadCloser, Asset, error) {
	var zero Asset
	if e.sourceErr != nil {
		return nil, zero, e.sourceErr
	}
	m, _, _, err := e.loadManifest(ctx, false)
	if err != nil && m == nil {
		return nil, zero, err
	}
	a, ok := m.Assets[platformKey(platform)]
	if !ok {
		return nil, zero, fmt.Errorf("最新版 %s 暂未提供当前平台的安装包", m.Version)
	}
	rc, err := e.provider.Open(ctx, a)
	if err != nil {
		return nil, zero, err
	}
	return rc, a, nil
}

// StartDownload 开始下载当前系统对应的安装包。重复调用在下载中或已完成时
// 只返回快照，不会开第二个任务。
func (e *Engine) StartDownload(ctx context.Context) (DownloadState, error) {
	return e.startDownload(ctx, false)
}

// StartRemoteDownload 与 StartDownload 同一个下载任务，但标记为「远程请求」。
//
// 远程请求指手机端在别的设备上让这台电脑更新桌面端：内核只负责把安装包下到
// 本机并校验，替换 .app 得桌面壳做（要退出应用、挂载 dmg、替换、重开）。所以
// 下载状态里带上 remote 标记，桌面壳看到「就绪 + 远程」就自己替换重启
// （见 web/src/remote-update.js）。
func (e *Engine) StartRemoteDownload(ctx context.Context) (DownloadState, error) {
	return e.startDownload(ctx, true)
}

func (e *Engine) startDownload(ctx context.Context, remote bool) (DownloadState, error) {
	if e.sourceErr != nil {
		return DownloadState{State: DownloadIdle}, e.sourceErr
	}
	m, _, _, err := e.loadManifest(ctx, false)
	if err != nil && m == nil {
		return DownloadState{State: DownloadIdle}, err
	}
	key := platformKey("")
	a, ok := m.Assets[key]
	if !ok {
		return DownloadState{State: DownloadIdle}, fmt.Errorf("最新版 %s 没有当前平台的安装包", m.Version)
	}

	e.dlMu.Lock()
	if e.dl != nil {
		same := e.dl.version == m.Version && strings.EqualFold(e.dl.asset.SHA256, a.SHA256)
		if (e.dl.state == DownloadDownloading || e.dl.state == DownloadReady) && same {
			// 远程请求打在已经在跑的任务上：把标记升上去——桌面端要知道这次
			// 下载完了要自己替换重启。
			if remote {
				e.dl.remote = true
			}
			st := e.dl.snapshot()
			e.dlMu.Unlock()
			return st, nil
		}
		// 版本或内容变了（发布侧重打包）：作废旧任务，等它清完半成品再开新的，
		// 避免新旧两个 goroutine 写同一个 .part。
		old := e.dl
		if old.cancel != nil {
			old.cancel()
		}
		e.dl = nil
		e.dlMu.Unlock()
		select {
		case <-old.done:
		case <-time.After(5 * time.Second):
		}
		e.dlMu.Lock()
	}
	dir := filepath.Join(e.dataDir, "updates", m.Version)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		e.dlMu.Unlock()
		return DownloadState{State: DownloadIdle}, fmt.Errorf("创建更新目录失败：%w", err)
	}
	dctx, cancel := context.WithCancel(context.Background())
	d := &download{
		version: m.Version,
		asset:   a,
		state:   DownloadDownloading,
		total:   a.Size,
		path:    filepath.Join(dir, filepath.Base(a.Name)),
		cancel:  cancel,
		done:    make(chan struct{}),
		remote:  remote,
	}
	e.dl = d
	st := d.snapshot()
	e.dlMu.Unlock()

	go e.runDownload(dctx, d)
	return st, nil
}

// CancelDownload 取消正在进行的下载；已完成的任务保留，便于直接安装。
func (e *Engine) CancelDownload() {
	e.dlMu.Lock()
	defer e.dlMu.Unlock()
	if e.dl != nil && e.dl.cancel != nil {
		e.dl.cancel()
	}
}

// runDownload 在后台下载。状态最终落在 job 上，Context 取消时清掉半成品。
func (e *Engine) runDownload(ctx context.Context, d *download) {
	defer close(d.done)
	err := e.download(ctx, d)
	e.dlMu.Lock()
	defer e.dlMu.Unlock()
	if ctx.Err() != nil {
		d.state = DownloadIdle
		d.err = ""
		return
	}
	if err != nil {
		d.state = DownloadError
		d.err = err.Error()
		return
	}
	d.state = DownloadReady
}

func (e *Engine) download(ctx context.Context, d *download) error {
	body, err := e.provider.Open(ctx, d.asset)
	if err != nil {
		return err
	}
	defer body.Close()

	part := d.path + ".part"
	f, err := os.OpenFile(part, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("创建临时文件失败：%w", err)
	}
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(part)
		}
	}()

	h := sha256.New()
	buf := make([]byte, 64*1024)
	var n int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		r, readErr := body.Read(buf)
		if r > 0 {
			if _, err := f.Write(buf[:r]); err != nil {
				return fmt.Errorf("写入安装包失败：%w", err)
			}
			if _, err := h.Write(buf[:r]); err != nil {
				return fmt.Errorf("计算校验值失败：%w", err)
			}
			n += int64(r)
			d.received.Store(n)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return fmt.Errorf("下载安装包失败：%w", readErr)
		}
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("保存安装包失败：%w", err)
	}
	if d.asset.Size > 0 && n != d.asset.Size {
		return fmt.Errorf("安装包大小不符：期望 %d，实际 %d", d.asset.Size, n)
	}
	got := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(got, d.asset.SHA256) {
		return fmt.Errorf("安装包校验失败：期望 %s，实际 %s", d.asset.SHA256, got)
	}
	if err := os.Rename(part, d.path); err != nil {
		return fmt.Errorf("保存安装包失败：%w", err)
	}
	ok = true
	return nil
}

// downloadSnapshot 返回当前任务快照。latest 非空且与任务版本不同、或同版本但
// sha256 变了（发布侧重打包）时，取消旧任务并清空，避免把过期包当成新版本装。
func (e *Engine) downloadSnapshot(latest, wantSha string) DownloadState {
	e.dlMu.Lock()
	defer e.dlMu.Unlock()
	if e.dl == nil {
		return DownloadState{State: DownloadIdle}
	}
	stale := latest != "" && e.dl.version != latest
	stale = stale || (wantSha != "" && !strings.EqualFold(e.dl.asset.SHA256, wantSha))
	if stale {
		if e.dl.cancel != nil {
			e.dl.cancel()
		}
		e.dl = nil
		return DownloadState{State: DownloadIdle}
	}
	return e.dl.snapshot()
}

func (d *download) snapshot() DownloadState {
	st := DownloadState{
		State:    d.state,
		Received: d.received.Load(),
		Total:    d.total,
		Error:    d.err,
		Remote:   d.remote,
	}
	if d.state == DownloadReady {
		st.Path = d.path
	}
	return st
}

// cachedManifest 返回内存里的清单快照，不发起网络请求。缓存只活在本进程里，
// 重启后的第一次检查仍然走网络。
func (e *Engine) cachedManifest() (*Manifest, time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cache == nil {
		return nil, time.Time{}
	}
	return e.cache, e.checkedAt
}

// loadManifest 取清单：TTL 内直接用缓存；网络失败但有缓存则返回缓存并标 stale。
func (e *Engine) loadManifest(ctx context.Context, refresh bool) (*Manifest, time.Time, bool, error) {
	e.mu.Lock()
	if !refresh && e.cache != nil && e.now().Sub(e.checkedAt) < checkTTL {
		m, t := e.cache, e.checkedAt
		e.mu.Unlock()
		return m, t, false, nil
	}
	e.mu.Unlock()

	e.fetchMu.Lock()
	defer e.fetchMu.Unlock()

	// 等锁期间可能已有别的请求刷新过。
	e.mu.Lock()
	if !refresh && e.cache != nil && e.now().Sub(e.checkedAt) < checkTTL {
		m, t := e.cache, e.checkedAt
		e.mu.Unlock()
		return m, t, false, nil
	}
	e.mu.Unlock()

	m, err := e.provider.Manifest(ctx)
	now := e.now()
	e.mu.Lock()
	defer e.mu.Unlock()
	if err != nil {
		if e.cache != nil {
			return e.cache, e.checkedAt, true, err
		}
		return nil, now, false, err
	}
	e.cache = m
	e.checkedAt = now
	return m, now, false, nil
}

// ---------- 平台与版本 ----------

func modeFor(platform string) string {
	if platform == "android" {
		return "apk"
	}
	switch runtime.GOOS {
	case "darwin":
		return "shell"
	default:
		return "manual"
	}
}

func platformKey(platform string) string {
	if platform == "android" {
		return "android"
	}
	arch := runtime.GOARCH
	switch arch {
	case "arm64":
		arch = "aarch64"
	case "amd64":
		arch = "x86_64"
	case "386":
		arch = "i686"
	}
	switch runtime.GOOS {
	case "darwin":
		return "darwin-" + arch
	case "windows":
		return "windows-" + arch
	default:
		return "linux-" + arch
	}
}

type parsedVersion struct {
	major, minor, patch int
	pre                 string
}

// comparableVersion 判断版本号是否能用于比较。桌面开发版（dev-*、dirty、
// desktop-v*）都不满足 X.Y.Z，跳过自动检查。
func comparableVersion(s string) bool {
	if strings.Contains(strings.ToLower(s), "dirty") {
		return false
	}
	_, err := parseVersion(s)
	return err == nil
}

func parseVersion(s string) (parsedVersion, error) {
	raw := strings.TrimSpace(s)
	raw = strings.TrimPrefix(raw, "v")
	if raw == "" {
		return parsedVersion{}, errors.New("版本号为空")
	}
	if i := strings.IndexByte(raw, '+'); i >= 0 {
		raw = raw[:i]
	}
	pre := ""
	if i := strings.IndexByte(raw, '-'); i >= 0 {
		pre = raw[i+1:]
		raw = raw[:i]
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return parsedVersion{}, fmt.Errorf("版本号 %q 不是 X.Y.Z 形式", s)
	}
	nums := make([]int, 3)
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return parsedVersion{}, fmt.Errorf("版本号 %q 含非法数字段", s)
		}
		nums[i] = n
	}
	return parsedVersion{major: nums[0], minor: nums[1], patch: nums[2], pre: pre}, nil
}

// compareVersions 按语义化版本比较：数值段逐位比较，有预发布标记的低于同版本正式版。
func compareVersions(a, b string) (int, error) {
	av, err := parseVersion(a)
	if err != nil {
		return 0, err
	}
	bv, err := parseVersion(b)
	if err != nil {
		return 0, err
	}
	if av.major != bv.major {
		return boolInt(av.major > bv.major), nil
	}
	if av.minor != bv.minor {
		return boolInt(av.minor > bv.minor), nil
	}
	if av.patch != bv.patch {
		return boolInt(av.patch > bv.patch), nil
	}
	switch {
	case av.pre == bv.pre:
		return 0, nil
	case av.pre == "":
		return 1, nil
	case bv.pre == "":
		return -1, nil
	default:
		return strings.Compare(av.pre, bv.pre), nil
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return -1
}

// validateManifest 拒绝结构不对或与版本对不上的清单：更新通道宁可报错，
// 也不装来源不明的包。
func validateManifest(m *Manifest) error {
	if m == nil {
		return errors.New("更新清单为空")
	}
	if m.Schema != manifestSchema {
		return fmt.Errorf("更新清单版本 %d 不受支持（需要 %d）", m.Schema, manifestSchema)
	}
	if _, err := parseVersion(m.Version); err != nil {
		return fmt.Errorf("更新清单版本号无效：%w", err)
	}
	if len(m.Assets) == 0 {
		return errors.New("更新清单没有安装包")
	}
	for key, a := range m.Assets {
		if strings.TrimSpace(key) == "" {
			return errors.New("更新清单含空平台键")
		}
		if a.Name == "" || a.Name != filepath.Base(a.Name) {
			return fmt.Errorf("平台 %s 的安装包文件名非法：%q", key, a.Name)
		}
		if !strings.Contains(a.Name, m.Version) {
			return fmt.Errorf("平台 %s 的安装包 %q 与清单版本 %s 不一致", key, a.Name, m.Version)
		}
		if a.Size <= 0 {
			return fmt.Errorf("平台 %s 的安装包大小无效", key)
		}
		if len(a.SHA256) != 64 {
			return fmt.Errorf("平台 %s 的 sha256 长度不对", key)
		}
		if _, err := hex.DecodeString(a.SHA256); err != nil {
			return fmt.Errorf("平台 %s 的 sha256 非法：%w", key, err)
		}
	}
	return nil
}

// jsonDecodeLimited 解码 JSON 并限制响应体大小，防止异常源塞爆内存。
func jsonDecodeLimited(r io.Reader, v any) error {
	dec := json.NewDecoder(io.LimitReader(r, 1<<20))
	if err := dec.Decode(v); err != nil {
		return err
	}
	return nil
}
