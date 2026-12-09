package config

import (
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"
)

// UpdateAdminTLS 往 config.yaml 写 admin.tls.enabled：段不存在时按需创建，
// 文件里已有的键与注释不动——这是设置页开关的持久化路径。
func TestUpdateAdminTLS(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	base := `# Friday 配置
language: 中文
admin:
  host: 127.0.0.1
  port: 8080
`
	if err := os.WriteFile(path, []byte(base), 0o600); err != nil {
		t.Fatal(err)
	}

	// 开：admin 段已存在，追加 tls.enabled=true
	if err := UpdateAdminTLS(path, true); err != nil {
		t.Fatalf("开启失败: %v", err)
	}
	var cfg struct {
		Admin struct {
			Host string `yaml:"host"`
			Port int    `yaml:"port"`
			TLS  *struct {
				Enabled *bool `yaml:"enabled"`
			} `yaml:"tls"`
		} `yaml:"admin"`
		Language string `yaml:"language"`
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("写回后解析失败: %v", err)
	}
	if cfg.Admin.Host != "127.0.0.1" || cfg.Admin.Port != 8080 {
		t.Fatalf("已有键被破坏: %+v", cfg.Admin)
	}
	if cfg.Language != "中文" {
		t.Fatalf("顶层键被破坏: %q", cfg.Language)
	}
	if cfg.Admin.TLS == nil || cfg.Admin.TLS.Enabled == nil || !*cfg.Admin.TLS.Enabled {
		t.Fatalf("tls.enabled 应为 true: %s", raw)
	}

	// 关：改成 false
	if err := UpdateAdminTLS(path, false); err != nil {
		t.Fatalf("关闭失败: %v", err)
	}
	raw, _ = os.ReadFile(path)
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Admin.TLS == nil || cfg.Admin.TLS.Enabled == nil || *cfg.Admin.TLS.Enabled {
		t.Fatalf("tls.enabled 应为 false: %s", raw)
	}

	// admin 段整个不存在：按需创建
	path2 := filepath.Join(dir, "no-admin.yaml")
	if err := os.WriteFile(path2, []byte("language: 中文\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := UpdateAdminTLS(path2, true); err != nil {
		t.Fatalf("缺 admin 段时写入失败: %v", err)
	}
	raw2, _ := os.ReadFile(path2)
	if err := yaml.Unmarshal(raw2, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Admin.TLS == nil || cfg.Admin.TLS.Enabled == nil || !*cfg.Admin.TLS.Enabled {
		t.Fatalf("缺 admin 段时应创建并写入 true: %s", raw2)
	}
}
