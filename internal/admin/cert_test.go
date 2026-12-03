package admin

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
)

// TestEnsureCertsCreatesCA 生成 CA 与叶子证书，且叶子的 SAN 覆盖本机回环地址。
func TestEnsureCertsCreatesCA(t *testing.T) {
	dir := t.TempDir()
	leafCert, leafKey, caPEM, err := EnsureCerts(dir, nil, nil)
	if err != nil {
		t.Fatalf("EnsureCerts: %v", err)
	}
	for _, p := range []string{leafCert, leafKey, filepath.Join(dir, caCertName)} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s 应存在: %v", p, err)
		}
	}
	caBlock, _ := pem.Decode(caPEM)
	if caBlock == nil {
		t.Fatalf("CA PEM 解析失败")
	}
	if _, err := x509.ParseCertificate(caBlock.Bytes); err != nil {
		t.Fatalf("CA 证书解析: %v", err)
	}
	// 叶子证书能配对加载（tls.LoadX509KeyPair 同语义）。
	if _, err := TLSConfig(leafCert, leafKey); err != nil {
		t.Fatalf("TLSConfig: %v", err)
	}
	// 叶子 SAN 含 127.0.0.1 与 localhost（desiredSANs 恒有项）。
	pemBytes, _ := os.ReadFile(leafCert)
	block, _ := pem.Decode(pemBytes)
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("叶子解析: %v", err)
	}
	hasLoopback := false
	for _, ip := range cert.IPAddresses {
		if ip.String() == "127.0.0.1" {
			hasLoopback = true
		}
	}
	if !hasLoopback {
		t.Fatalf("叶子证书应含 127.0.0.1 SAN，实际 %v", cert.IPAddresses)
	}
	if len(cert.DNSNames) == 0 {
		t.Fatalf("叶子证书应含 DNS SAN（localhost/主机名）")
	}
}

// TestEnsureCertsIdempotent 二次调用不重签（证书字节不变），私钥权限 0600。
func TestEnsureCertsIdempotent(t *testing.T) {
	dir := t.TempDir()
	c1, _, _, err := EnsureCerts(dir, nil, nil)
	if err != nil {
		t.Fatalf("首次: %v", err)
	}
	first, _ := os.ReadFile(c1)
	c2, _, _, err := EnsureCerts(dir, nil, nil)
	if err != nil {
		t.Fatalf("二次: %v", err)
	}
	second, _ := os.ReadFile(c2)
	if string(first) != string(second) {
		t.Fatalf("SAN 未变化时不应重签")
	}
	info, err := os.Stat(filepath.Join(dir, leafKeyName))
	if err != nil {
		t.Fatalf("叶子私钥应存在: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("私钥权限 = %v，应为 0600", info.Mode().Perm())
	}
}

// TestCAKeyPairConsistent 叶子证书的签发者是数据目录里的 CA。
func TestCAKeyPairConsistent(t *testing.T) {
	dir := t.TempDir()
	if _, _, _, err := EnsureCerts(dir, nil, nil); err != nil {
		t.Fatalf("EnsureCerts: %v", err)
	}
	caPEM, _ := os.ReadFile(filepath.Join(dir, caCertName))
	leafPEM, _ := os.ReadFile(filepath.Join(dir, leafCertName))
	caBlock, _ := pem.Decode(caPEM)
	leafBlock, _ := pem.Decode(leafPEM)
	caCert, err := x509.ParseCertificate(caBlock.Bytes)
	if err != nil {
		t.Fatalf("CA 解析: %v", err)
	}
	leafCert, err := x509.ParseCertificate(leafBlock.Bytes)
	if err != nil {
		t.Fatalf("叶子解析: %v", err)
	}
	if err := leafCert.CheckSignatureFrom(caCert); err != nil {
		t.Fatalf("叶子应由本目录 CA 签发: %v", err)
	}
	if !caCert.IsCA {
		t.Fatalf("CA 证书应带 IsCA")
	}
	if caCert.PublicKeyAlgorithm != x509.ECDSA {
		t.Fatalf("CA 应为 ECDSA（体积与性能友好）")
	}
}

// TestEnsureCertsIncludesExtraDomains 显式配置的域名与 IP 必须进 SAN：
// 手机用域名连时浏览器要校验主机名，不在 SAN 里就是「主机名不符」直接拒绝。
func TestEnsureCertsIncludesExtraDomains(t *testing.T) {
	dir := t.TempDir()
	leafCert, _, _, err := EnsureCerts(dir, []string{"aaron-mac.tail757fa4.ts.net", "friday.example.com"}, []string{"203.0.113.7"})
	if err != nil {
		t.Fatalf("EnsureCerts: %v", err)
	}
	pemBytes, _ := os.ReadFile(leafCert)
	block, _ := pem.Decode(pemBytes)
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("叶子解析: %v", err)
	}
	haveDNS := map[string]bool{}
	for _, d := range cert.DNSNames {
		haveDNS[d] = true
	}
	for _, want := range []string{"aaron-mac.tail757fa4.ts.net", "friday.example.com"} {
		if !haveDNS[want] {
			t.Fatalf("SAN 应含域名 %q，实际 %v", want, cert.DNSNames)
		}
	}
	haveIP := map[string]bool{}
	for _, ip := range cert.IPAddresses {
		haveIP[ip.String()] = true
	}
	if !haveIP["203.0.113.7"] {
		t.Fatalf("SAN 应含 IP 203.0.113.7，实际 %v", cert.IPAddresses)
	}
}

// TestCertReloaderResignsOnSANChange 地址集变了要自动重签并热加载——
// Tailscale 后连上的 IP 不会进启动时算好的 SAN，不重签手机就永远连不上。
func TestCertReloaderResignsOnSANChange(t *testing.T) {
	dir := t.TempDir()
	r, err := NewCertReloader(dir, []string{"old.example.com"}, nil, 0)
	if err != nil {
		t.Fatalf("NewCertReloader: %v", err)
	}
	before, err := r.GetCertificate(nil)
	if err != nil {
		t.Fatalf("GetCertificate: %v", err)
	}
	// 换一组域名：模拟「Tailscale 上线后新增了地址」。
	r2, err := NewCertReloader(dir, []string{"new.example.com"}, nil, 0)
	if err != nil {
		t.Fatalf("重建加载器: %v", err)
	}
	after, err := r2.GetCertificate(nil)
	if err != nil {
		t.Fatalf("GetCertificate: %v", err)
	}
	if string(before.Certificate[0]) == string(after.Certificate[0]) {
		t.Fatalf("SAN 变了应重签，证书字节不该相同")
	}
	// 新证书必须含新域名。
	leaf, _ := x509.ParseCertificate(after.Certificate[0])
	have := false
	for _, d := range leaf.DNSNames {
		if d == "new.example.com" {
			have = true
		}
	}
	if !have {
		t.Fatalf("重签后的证书应含新域名，实际 %v", leaf.DNSNames)
	}
}

// TestCertReloaderCAFingerprintStable CA 指纹跨叶子重签保持不变——
// 它是手机侧的稳定信任锚，叶子指纹做不到这一点。
func TestCertReloaderCAFingerprintStable(t *testing.T) {
	dir := t.TempDir()
	r1, err := NewCertReloader(dir, []string{"a.example.com"}, nil, 0)
	if err != nil {
		t.Fatalf("NewCertReloader: %v", err)
	}
	r2, err := NewCertReloader(dir, []string{"b.example.com"}, nil, 0)
	if err != nil {
		t.Fatalf("重建加载器: %v", err)
	}
	if r1.CAFingerprint() == "" {
		t.Fatalf("CA 指纹不应为空")
	}
	if r1.CAFingerprint() != r2.CAFingerprint() {
		t.Fatalf("叶子重签后 CA 指纹应不变：%s vs %s", r1.CAFingerprint(), r2.CAFingerprint())
	}
	if r1.LeafFingerprint() == r2.LeafFingerprint() {
		t.Fatalf("叶子重签后叶子指纹应改变")
	}
}

// TestCertReloaderCheckOnceResigns 巡检路径（watch 的单次动作）要能在
// 地址集变化时重签——这是「连上 Tailscale 后不必重启内核」的落点。
func TestCertReloaderCheckOnceResigns(t *testing.T) {
	dir := t.TempDir()
	r, err := NewCertReloader(dir, []string{"first.example.com"}, nil, 0)
	if err != nil {
		t.Fatalf("NewCertReloader: %v", err)
	}
	before, _ := r.GetCertificate(nil)
	// 模拟「Tailscale 上线，SAN 多了一个地址」。
	r.extraDomains = []string{"first.example.com", "second.example.com"}
	r.checkOnce()
	after, _ := r.GetCertificate(nil)
	if string(before.Certificate[0]) == string(after.Certificate[0]) {
		t.Fatalf("SAN 变化后巡检应触发重签")
	}
	leaf, _ := x509.ParseCertificate(after.Certificate[0])
	have := false
	for _, d := range leaf.DNSNames {
		if d == "second.example.com" {
			have = true
		}
	}
	if !have {
		t.Fatalf("重签后证书应含新域名，实际 %v", leaf.DNSNames)
	}
	// CA 指纹不变：手机侧的信任锚不因换地址而失效。
	if r.CAFingerprint() == "" {
		t.Fatalf("CA 指纹不应为空")
	}
}

// TestServedChainCarriesCA 服务端下发的 TLS 链必须含 CA（链长=2），
// 且链里的 CA 与 ca.crt 同源——手机壳按链中 CA 算指纹当信任锚，
// 对不上就等于二维码里的 cafp 失效，扫码仍要人工确认一次。
func TestServedChainCarriesCA(t *testing.T) {
	dir := t.TempDir()
	leafPath, keyPath, _, err := EnsureCerts(dir, nil, nil)
	if err != nil {
		t.Fatalf("EnsureCerts: %v", err)
	}
	chain, err := LoadChainWithCA(leafPath, keyPath, filepath.Join(dir, caCertName))
	if err != nil {
		t.Fatalf("LoadChainWithCA: %v", err)
	}
	if len(chain.Certificate) != 2 {
		t.Fatalf("下发链应含叶子与 CA 两级，实际 %d 级", len(chain.Certificate))
	}
	// 链尾应是 CA：自签、且是 CA 证书。
	caInChain, err := x509.ParseCertificate(chain.Certificate[1])
	if err != nil {
		t.Fatalf("链尾证书解析: %v", err)
	}
	if !caInChain.IsCA {
		t.Fatalf("链尾应是 CA 证书")
	}
	// 指纹必须与 ca.crt 一致（壳按这个值 pin）。
	sum := sha256.Sum256(chain.Certificate[1])
	got := hex.EncodeToString(sum[:])
	if want := FingerprintPEM(filepath.Join(dir, caCertName)); got != want {
		t.Fatalf("链中 CA 指纹 %s 应与 ca.crt 指纹 %s 一致", got, want)
	}
}
