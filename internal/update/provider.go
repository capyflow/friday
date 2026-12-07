package update

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// Provider 是更新源抽象：只负责「清单从哪来」与「安装包怎么取」。
// 版本比较、下载落盘、sha256 校验都由 Engine 完成，与来源无关。
type Provider interface {
	Name() string
	Manifest(ctx context.Context) (*Manifest, error)
	Open(ctx context.Context, a Asset) (io.ReadCloser, error)
}

// manifestProvider 是当前两种来源的共同实现：
//
//	github://owner/repo  → https://github.com/owner/repo/releases/latest/download/latest.json
//	https://host/x/latest.json → 原样读取（S3/OSS/CDN/自建静态站）
//
// 两者都只是「一个固定 URL 上的 latest.json + 相对/绝对资产地址」。
type manifestProvider struct {
	name        string
	manifestURL string
	meta        *http.Client
	file        *http.Client
}

// newProvider 解析 source。空值不在这里兜底，由配置层给默认值；
// 非法 source 返回错误，Engine 会把它变成界面可见的「更新源不可用」。
func newProvider(source string, meta, file *http.Client) (Provider, error) {
	source = strings.TrimSpace(source)
	if source == "" {
		return nil, fmt.Errorf("未配置更新源")
	}
	if meta == nil {
		meta = http.DefaultClient
	}
	if file == nil {
		file = http.DefaultClient
	}
	if strings.HasPrefix(source, "github://") {
		spec := strings.TrimPrefix(source, "github://")
		spec = strings.Trim(spec, "/")
		parts := strings.Split(spec, "/")
		if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
			return nil, fmt.Errorf("更新源 %q 格式不对，应为 github://owner/repo", source)
		}
		manifestURL := fmt.Sprintf("https://github.com/%s/%s/releases/latest/download/latest.json",
			parts[0], parts[1])
		return &manifestProvider{name: "github", manifestURL: manifestURL, meta: meta, file: file}, nil
	}
	u, err := url.Parse(source)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("更新源 %q 不是合法 URL", source)
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && isLoopback(u.Hostname())) {
		return nil, fmt.Errorf("更新源必须是 https://（本机联调除外）：%q", source)
	}
	return &manifestProvider{name: "static", manifestURL: source, meta: meta, file: file}, nil
}

func (p *manifestProvider) Name() string { return p.name }

func (p *manifestProvider) Manifest(ctx context.Context) (*Manifest, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.manifestURL, nil)
	if err != nil {
		return nil, fmt.Errorf("构造清单请求失败：%w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Friday-Updater")
	resp, err := p.meta.Do(req)
	if err != nil {
		return nil, fmt.Errorf("获取更新清单失败：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("获取更新清单失败：HTTP %d", resp.StatusCode)
	}
	var m Manifest
	if err := jsonDecodeLimited(resp.Body, &m); err != nil {
		return nil, fmt.Errorf("解析更新清单失败：%w", err)
	}
	if err := resolveAssets(&m, p.manifestURL); err != nil {
		return nil, err
	}
	if err := validateManifest(&m); err != nil {
		return nil, err
	}
	return &m, nil
}

func (p *manifestProvider) Open(ctx context.Context, a Asset) (io.ReadCloser, error) {
	if err := allowedURL(a.URL); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.URL, nil)
	if err != nil {
		return nil, fmt.Errorf("构造下载请求失败：%w", err)
	}
	req.Header.Set("User-Agent", "Friday-Updater")
	resp, err := p.file.Do(req)
	if err != nil {
		return nil, fmt.Errorf("下载安装包失败：%w", err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("下载安装包失败：HTTP %d", resp.StatusCode)
	}
	return resp.Body, nil
}

// resolveAssets 把相对资产地址基于清单地址解析成绝对地址。这样 S3/镜像是
// 一个前缀下放 latest.json 和安装包，GitHub 也能用 releases/latest/download/ 的相对名。
func resolveAssets(m *Manifest, manifestURL string) error {
	base, err := url.Parse(manifestURL)
	if err != nil {
		return fmt.Errorf("清单地址非法：%w", err)
	}
	for key, a := range m.Assets {
		ref, err := url.Parse(strings.TrimSpace(a.URL))
		if err != nil {
			return fmt.Errorf("平台 %s 的安装包地址非法：%w", key, err)
		}
		abs := ref
		if !ref.IsAbs() {
			abs = base.ResolveReference(ref)
		}
		if err := allowedURL(abs.String()); err != nil {
			return fmt.Errorf("平台 %s 的安装包地址不可用：%w", key, err)
		}
		a.URL = abs.String()
		m.Assets[key] = a
	}
	return nil
}

// allowedURL 只放行 https；本机联调允许 loopback 上的 http。
func allowedURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return fmt.Errorf("地址不合法：%q", raw)
	}
	if u.Scheme == "https" {
		return nil
	}
	if u.Scheme == "http" && isLoopback(u.Hostname()) {
		return nil
	}
	return fmt.Errorf("只允许 https 地址：%q", raw)
}

func isLoopback(host string) bool {
	switch strings.ToLower(host) {
	case "127.0.0.1", "localhost", "::1":
		return true
	}
	return false
}
