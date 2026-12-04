// cache.go 是 npm 包缓存目录的只读视图：缓存总体积、_cacache（tarball 缓存）与
// _npx（物化目录）的分布，以及每个物化目录的归属——归哪台 agent、归 Friday 自己的
// 工具链、还是认不出来。全程只读：不删、不装、不清缓存（页面上"清理"那类动作
// 不在本文件职责内）。
//
// 为什么要单独一个文件：agent 管理页要显示"这台 agent 到底跑在本机哪份 npm 包上"，
// 答案只在 _npx/<hash>/node_modules 里（npx 的物化目录按包名+版本分目录），而配置
// 里只有包名与版本号。两者对不上时（配置钉 2.7.0、盘上是旧版本）必须如实说，不能猜。
package acp

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/capyflow/friday/internal/config"
)

// 物化目录的归属分类。
const (
	// CacheKindAgent 归属到至少一台已配置的 agent。
	CacheKindAgent = "agent"
	// CacheKindTooling 不是任何 agent 的包——Friday 自己的工具链（MCP 服务器、
	// computer-use 侧的浏览器驱动等）。
	CacheKindTooling = "tooling"
	// CacheKindUnknown 既不属 agent 也不属已知工具链：认不出来就如实说。
	CacheKindUnknown = "unknown"
)

// CacheInfo 是 npm 缓存目录的只读快照。
type CacheInfo struct {
	// Dir 缓存根目录绝对路径（数据目录下的 npm-cache/）。
	Dir string `json:"dir"`
	// Exists 目录是否存在。目录不存在时其余字段全为零——只读接口不报错，
	// 页面照常渲染"还没有缓存"。
	Exists bool `json:"exists"`
	// TotalBytes 缓存目录总体积（_cacache + _npx + 其余顶层条目）。
	TotalBytes int64 `json:"totalBytes"`
	// CacacheBytes _cacache（tarball 缓存）体积。
	CacacheBytes int64 `json:"cacacheBytes"`
	// OtherBytes 既不属于 _cacache 也不属于 _npx 的部分（日志、状态文件等）。
	OtherBytes int64 `json:"otherBytes"`
	// NpxDirs 物化目录清单（按 hash 排序，输出稳定）。
	NpxDirs []NpxDir `json:"npxDirs"`
	// Partial true 表示有目录没扫完（超时），体积是已扫到的部分值。
	Partial bool `json:"partial,omitempty"`
}

// NpxDir 是一个 _npx/<hash> 物化目录。
type NpxDir struct {
	// Hash 物化目录名（npx 按包名+版本算出来的 hash）。
	Hash string `json:"hash"`
	// Path 物化目录绝对路径。
	Path string `json:"path"`
	// Bytes 该目录体积（扫描超时则偏小，见 Partial）。
	Bytes int64 `json:"bytes"`
	// Kind 归属分类：agent / tooling / unknown。
	Kind string `json:"kind"`
	// Agents 占用这个物化目录的 agent 名（可能多台共用同一个包）。
	Agents []string `json:"agents"`
	// Packages 该目录下 node_modules 第一层的包（<name>@<version>，已排序）。
	Packages []string `json:"packages"`
	// Partial true 表示这个目录没扫完（超时）。
	Partial bool `json:"partial,omitempty"`
	// VersionMismatches 配置里钉的版本与盘上实际版本不一致的记录。
	VersionMismatches []VersionMismatch `json:"versionMismatches,omitempty"`
}

// VersionMismatch 记录"配置里钉的版本"与"物化目录里实际装的版本"不一致。
//
// 归属仍按**包名**判定：npx 的物化目录按包名+版本分目录，配置钉的版本没跑过时
// 盘上只有旧版本那份目录，它仍然是这台 agent 的（下次启动会另拉一份新的）。
// 但版本差异必须说出来——否则界面会显示"这台 agent 跑的是 2.7.0"，而盘上其实
// 是旧版本。
type VersionMismatch struct {
	// Agent 相关 agent 名。
	Agent string `json:"agent"`
	// Package 包名。
	Package string `json:"package"`
	// Configured 配置里钉的版本（未钉版本则为空）。
	Configured string `json:"configured"`
	// Installed 物化目录里实际装的版本。
	Installed string `json:"installed"`
}

// npmCacheDirFn 可被测试替换：npm 缓存根目录。默认走 config.NpmCacheDir()
// ——与 spawn 时注入 npm_config_cache 的位置是同一个，别自己另算一套路径。
var npmCacheDirFn = config.NpmCacheDir

// npmCacheTTL 是扫描结果的存活时间。递归算体积要走上万文件，页面轮询不该
// 每次都重来一遍。只缓存**扫描原料**（体积与包清单），归属判定每次现做——
// agent 清单刚改完不必等 TTL 过期才见效。
var npmCacheTTL = 45 * time.Second

// npmCacheDirBudget 是单个目录体积扫描的上限：_npx/<hash> 下有上万个文件，
// 全量扫可能到秒级。超时就按已扫到的字节返回并标 partial——宁可给个偏低但
// 诚实的数，也不让一个只读接口把请求挂住。
var npmCacheDirBudget = 2 * time.Second

// npmCacheScanFn 是扫描入口（测试可替换以统计扫描次数）。
var npmCacheScanFn = cachedNpmScan

// npmCacheScanDirFn 是真正落盘扫盘的入口（测试可替换以统计扫盘次数——
// 缓存命中时它不该被调用）。
var npmCacheScanDirFn = scanNpmCache

// npmCacheStoreT 是带 TTL 的扫描缓存（测试要能整块重置，所以用具名类型）。
type npmCacheStoreT struct {
	mu   sync.Mutex
	at   time.Time
	dir  string
	scan *npmScan
}

// npmCacheStore 是带 TTL 的扫描缓存。
var npmCacheStore npmCacheStoreT

// npmScan 是一次扫描的结果：体积与包清单（归属判定在扫描之外现做）。
type npmScan struct {
	dir     string
	exists  bool
	total   int64
	cacache int64
	other   int64
	npx     []npxScan
	partial bool
}

// npxScan 是一个物化目录的扫描结果。
type npxScan struct {
	hash     string
	path     string
	bytes    int64
	packages []pkgInfo
	partial  bool
}

// pkgInfo 是一个包的 name/version。
type pkgInfo struct {
	name    string
	version string
}

// NpmCacheInfo 返回 npm 缓存目录的只读快照：体积分布、物化目录清单与归属。
// agents/mcpServers 只用来判归属，不参与扫描。
func NpmCacheInfo(agents []config.AcpAgentConfig, mcpServers []config.McpServerConfig) CacheInfo {
	scan := npmCacheScanFn()
	refs := agentPkgRefs(agents)
	tooling := toolingPkgSet(mcpServers)
	info := CacheInfo{
		Dir:          scan.dir,
		Exists:       scan.exists,
		TotalBytes:   scan.total,
		CacacheBytes: scan.cacache,
		OtherBytes:   scan.other,
		Partial:      scan.partial,
		NpxDirs:      make([]NpxDir, 0, len(scan.npx)),
	}
	for _, d := range scan.npx {
		info.NpxDirs = append(info.NpxDirs, classifyNpxDir(d, refs, tooling))
	}
	return info
}

// NpmCacheMaterializedPaths 返回 agent 名 → 物化目录绝对路径。
//
// 走本机二进制的 agent 没有这一项（它压根不经包管理器）；走 npx 但本机还没跑过
// 该 agent（没有物化目录）也没有——如实说"还没物化"，不要拿别的目录凑数。
func NpmCacheMaterializedPaths(agents []config.AcpAgentConfig) map[string]string {
	scan := npmCacheScanFn()
	refs := agentPkgRefs(agents)
	out := map[string]string{}
	if len(refs) == 0 {
		return out
	}
	for _, ref := range refs {
		best := ""
		for _, d := range scan.npx {
			ver, ok := npxPkgVersion(d, ref.pkg)
			if !ok {
				continue
			}
			if best == "" {
				best = d.path
			}
			// 版本吻合的那份优先：同一台 agent 可能留了旧版本的物化目录。
			if ref.version != "" && ver == ref.version {
				best = d.path
				break
			}
		}
		if best != "" {
			out[ref.agent] = best
		}
	}
	return out
}

// cachedNpmScan 是带 TTL 缓存的扫描入口。锁持到扫完：并发的两个请求只扫一次
// （缓存命中的语义就是"不重复扫"），代价是第二个请求要等第一个扫完。
func cachedNpmScan() *npmScan {
	dir, err := npmCacheDirFn()
	if err != nil {
		return &npmScan{}
	}
	npmCacheStore.mu.Lock()
	defer npmCacheStore.mu.Unlock()
	if npmCacheStore.scan != nil && npmCacheStore.dir == dir &&
		time.Since(npmCacheStore.at) < npmCacheTTL {
		return npmCacheStore.scan
	}
	scan := npmCacheScanDirFn(dir, npmCacheDirBudget)
	npmCacheStore.at = time.Now()
	npmCacheStore.dir = dir
	npmCacheStore.scan = scan
	return scan
}

// scanNpmCache 扫一次缓存目录：只碰 _cacache 与 _npx（外加顶层其余条目），
// 不扫整个数据目录。目录不存在或读不了时如实报"不存在"，其余字段留零。
func scanNpmCache(dir string, budget time.Duration) *npmScan {
	res := &npmScan{dir: dir}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return res
	}
	res.exists = true
	for _, e := range entries {
		name := e.Name()
		switch name {
		case "_cacache":
			n, partial := dirBytes(filepath.Join(dir, name), budget)
			res.cacache += n
			res.partial = res.partial || partial
		case "_npx":
			for _, d := range npxHashDirs(filepath.Join(dir, name)) {
				n, partial := dirBytes(d.path, budget)
				res.npx = append(res.npx, npxScan{
					hash: d.hash, path: d.path, bytes: n,
					packages: readNpxPackages(d.path), partial: partial,
				})
				res.partial = res.partial || partial
				res.total += n
			}
		default:
			n, partial := dirBytes(filepath.Join(dir, name), budget)
			res.other += n
			res.partial = res.partial || partial
		}
	}
	res.total += res.cacache + res.other
	return res
}

// npxHashDirs 列出 _npx 下的物化目录（按 hash 排序，输出稳定）。
func npxHashDirs(npxDir string) []npxScan {
	entries, err := os.ReadDir(npxDir)
	if err != nil {
		return nil
	}
	var out []npxScan
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		out = append(out, npxScan{hash: e.Name(), path: filepath.Join(npxDir, e.Name())})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].hash < out[j].hash })
	return out
}

// dirBytes 递归求目录字节数。budget 是上限：扫不完就按已扫到的字节返回并标
// partial（一个坏文件不该毁掉整次统计）。
func dirBytes(root string, budget time.Duration) (int64, bool) {
	deadline := time.Now().Add(budget)
	var total int64
	partial := false
	files := 0
	// 根目录读不到时直接放弃这个目录（返回 0），子项读不到就跳过。
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == root {
				return err
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += info.Size()
		}
		files++
		// 每 64 个文件查一次时钟：stat 本身比取时间贵，频繁取时间反而拖慢扫描。
		if files%64 == 0 && time.Now().After(deadline) {
			partial = true
			return filepath.SkipAll
		}
		return nil
	})
	return total, partial
}

// readNpxPackages 列出物化目录 node_modules 第一层的包（scoped 包在
// @scope/<name>）。只取这一层：传递依赖占了绝大多数文件，递归读它们纯属浪费——
// 界面要的是"这个物化目录里装了哪些直接依赖"。
func readNpxPackages(dir string) []pkgInfo {
	nm := filepath.Join(dir, "node_modules")
	entries, err := os.ReadDir(nm)
	if err != nil {
		return nil
	}
	var out []pkgInfo
	for _, e := range entries {
		if !e.IsDir() || e.Name() == ".bin" {
			continue
		}
		if strings.HasPrefix(e.Name(), "@") {
			subs, err := os.ReadDir(filepath.Join(nm, e.Name()))
			if err != nil {
				continue
			}
			for _, sub := range subs {
				if !sub.IsDir() {
					continue
				}
				out = append(out, readPkgInfo(filepath.Join(nm, e.Name(), sub.Name())))
			}
			continue
		}
		out = append(out, readPkgInfo(filepath.Join(nm, e.Name())))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

// readPkgInfo 读一个包目录的 package.json，取 name/version。读不到就退回目录名
// （版本为空）——不能因为一个包.json 坏了就丢掉整个目录。
func readPkgInfo(dir string) pkgInfo {
	info := pkgInfo{name: filepath.Base(dir)}
	data, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil {
		return info
	}
	var meta struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(data, &meta); err != nil {
		return info
	}
	if meta.Name != "" {
		info.name = meta.Name
	}
	info.version = meta.Version
	return info
}

// agentPkgRef 是一台 agent 的包引用：包名 + 配置里钉的版本。
type agentPkgRef struct {
	agent   string
	pkg     string
	version string
}

// agentPkgRefs 收集清单里走包管理器拉起的 agent 及其包。本机二进制形态
// （command 是 CLI 或绝对路径）没有物化目录，不收。
func agentPkgRefs(agents []config.AcpAgentConfig) []agentPkgRef {
	var out []agentPkgRef
	for _, a := range agents {
		if a.Builtin {
			continue // 内置 Friday 是进程内适配器，不拉子进程
		}
		if !config.IsPackageLauncher(a.Command) {
			continue // 本机二进制：没有 npx 物化目录
		}
		pkg, ver := npxPkgOf(a.Args)
		if pkg == "" {
			continue
		}
		out = append(out, agentPkgRef{agent: a.Name, pkg: pkg, version: ver})
	}
	return out
}

// toolingPkgSet 收集 Friday 自己工具链的包名：MCP 服务器也是 npx 拉起的
// （config.mcp.servers[].args），它们占的物化目录不是任何 agent 的。
func toolingPkgSet(servers []config.McpServerConfig) map[string]bool {
	set := map[string]bool{}
	for _, s := range servers {
		if !config.IsPackageLauncher(s.Command) {
			continue
		}
		if pkg, _ := npxPkgOf(s.Args); pkg != "" {
			set[pkg] = true
		}
	}
	return set
}

// toolingPackages 是 Friday 自己的工具链包名（computer-use 侧的浏览器驱动等）：
// 它们不是任何 agent 的包，但确实是 Friday 自己拉起来的，归 tooling 比归 unknown
// 准确。范围外的包不硬套分类。
var toolingPackages = map[string]bool{
	"playwright-core": true,
	"cua-driver":      true,
}

// classifyNpxDir 给物化目录定归属：先看是不是某台已配置 agent 的包（agent），
// 再看是不是 Friday 自己的工具链（tooling），都不是就如实说 unknown。
func classifyNpxDir(d npxScan, refs []agentPkgRef, tooling map[string]bool) NpxDir {
	out := NpxDir{
		Hash:     d.hash,
		Path:     d.path,
		Bytes:    d.bytes,
		Kind:     CacheKindUnknown,
		Partial:  d.partial,
		Agents:   []string{},
		Packages: []string{},
	}
	for _, p := range d.packages {
		out.Packages = append(out.Packages, pkgLabel(p))
	}
	for _, ref := range refs {
		ver, ok := npxPkgVersion(d, ref.pkg)
		if !ok {
			continue
		}
		out.Agents = append(out.Agents, ref.agent)
		if ref.version != "" && ver != ref.version {
			out.VersionMismatches = append(out.VersionMismatches, VersionMismatch{
				Agent:      ref.agent,
				Package:    ref.pkg,
				Configured: ref.version,
				Installed:  ver,
			})
		}
	}
	sort.Strings(out.Agents)
	if len(out.Agents) > 0 {
		out.Kind = CacheKindAgent
		return out
	}
	for _, p := range d.packages {
		if tooling[p.name] || toolingPackages[p.name] || strings.HasPrefix(p.name, "@trycua/") {
			out.Kind = CacheKindTooling
			return out
		}
	}
	return out
}

// npxPkgVersion 取物化目录里某个包的版本；目录里没有这个包则返回 false。
func npxPkgVersion(d npxScan, pkg string) (string, bool) {
	for _, p := range d.packages {
		if p.name == pkg {
			return p.version, true
		}
	}
	return "", false
}

// pkgLabel 包标签：<name>@<version>（版本读不到就只有名字）。
func pkgLabel(p pkgInfo) string {
	if p.version == "" {
		return p.name
	}
	return p.name + "@" + p.version
}

// npxPkgOf 从 npx 启动参数里取出包名与锁定版本。两种形态都要认：
//   - `-p <pkg>@<ver>`（现在的主形态：scoped 包必须显式点名，否则 npx 会去找
//     一个名字带斜杠的命令）
//   - 裸 `<pkg>@<ver>`（老形态）
//
// `-p <pkg>` 不带版本是常青形态（每次启动解析 latest），版本记空。
func npxPkgOf(args []string) (pkg, version string) {
	token := ""
	for i := 1; i < len(args); i++ {
		switch {
		case args[i-1] == "-p" || args[i-1] == "--package":
			token = args[i]
		case strings.HasPrefix(args[i-1], "--package="):
			token = strings.TrimPrefix(args[i-1], "--package=")
		}
		if token != "" {
			break
		}
	}
	if token == "" {
		if _, idx := npxPackageToken(args); idx >= 0 {
			token = args[idx]
		}
	}
	if token == "" {
		return "", ""
	}
	return splitPkgVersion(token)
}

// splitPkgVersion 拆 <pkg>@<ver>：scoped 包的 @ 在开头，版本号在第二个 @ 之后。
func splitPkgVersion(token string) (pkg, version string) {
	at := strings.LastIndex(token, "@")
	if at <= 0 {
		return token, "" // 裸 scoped 包名（无版本）
	}
	return token[:at], token[at+1:]
}
