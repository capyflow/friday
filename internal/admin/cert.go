// TLS 局域网门的证书管理：数据目录 tls/ 下自签 CA + 叶子证书。
//
// 信任模型（mkcert 同款）：CA 只在本机生成一次（私钥不出数据目录），手机端
// 首次连接时下载 /friday-ca.crt 安装并信任，之后 https 直连不再有告警，且
// PWA 的 secure context 要求（加主屏/剪贴板等）全部满足。叶子证书按 SAN 集
// 变化重签——网卡 IP 变了（换 Wi-Fi/插拔网线）自动跟进，无需人工干预。
package admin

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"log"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	caCertName   = "ca.crt"
	caKeyName    = "ca.key"
	leafCertName = "leaf.crt"
	leafKeyName  = "leaf.key"
	// leafTTL 叶子证书有效期。公共信任链 Apple 上限 398 天，私有 CA 不受限，
	// 但取 825 天对齐 Safari 宽松口径，到期随 SAN 变化或手动删除重签。
	leafTTL = 825 * 24 * time.Hour
	caTTL   = 10 * 365 * 24 * time.Hour
)

// EnsureCerts 确保 dir 下有 CA 与叶子证书，返回 (leafCert, leafKey, caPEM, err)。
// 叶子证书的 SAN 与当前机器不符（IP/主机名变化）时自动重签。
//
// extraDomains / extraIPs 是配置里显式指定的额外 SAN（见 desiredSANs 的说明）。
func EnsureCerts(dir string, extraDomains []string, extraIPs []string) (string, string, []byte, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", nil, fmt.Errorf("创建 tls 目录: %w", err)
	}
	caCertPath := filepath.Join(dir, caCertName)
	caKeyPath := filepath.Join(dir, caKeyName)
	leafCertPath := filepath.Join(dir, leafCertName)
	leafKeyPath := filepath.Join(dir, leafKeyName)

	caCert, caKey, err := loadOrCreateCA(caCertPath, caKeyPath)
	if err != nil {
		return "", "", nil, err
	}
	caPEM := certPEMBytes(caCert)

	dns, ips := desiredSANs(extraDomains, extraIPs)
	if ok, _ := leafUpToDate(leafCertPath, dns, ips); ok {
		return leafCertPath, leafKeyPath, caPEM, nil
	}
	if err := writeLeaf(leafCertPath, leafKeyPath, caCert, caKey, dns, ips); err != nil {
		return "", "", nil, err
	}
	return leafCertPath, leafKeyPath, caPEM, nil
}

// EndpointKind 标识一个可达入口的种类（界面上告诉用户「这是哪条路」）。
type EndpointKind string

const (
	// EndpointLAN 局域网地址：手机与电脑同一 Wi-Fi 时用，最省事。
	EndpointLAN EndpointKind = "局域网"
	// EndpointTailscale Tailscale 地址：外出时手机装 Tailscale 走这条，免公网 IP。
	EndpointTailscale EndpointKind = "Tailscale"
	// EndpointDomain 自定义域名：走反代或自有域名时的入口。
	EndpointDomain EndpointKind = "域名"
)

// Endpoint 是一个手机可用的接入地址。
type Endpoint struct {
	Kind EndpointKind `json:"kind"`
	Host string       `json:"host"`
	URL  string       `json:"url"`
}

// ReachableEndpoints 枚举本机当前可用的手机接入地址：局域网 IP、隧道地址
// （Tailscale 等 VPN）与配置里显式指定的域名/IP。
//
// 为什么要枚举而不是只给一个：手机连不上时，最费时间的不是「填错端口」，而是
// 「不知道该填哪个地址」——人在外面时电脑的局域网 IP 根本不可达，必须换成隧道
// 地址或域名。把所有现成入口一次列出来，用户照着填即可。
func ReachableEndpoints(port int, extraDomains []string, extraIPs []string) []Endpoint {
	out := []Endpoint{}
	add := func(kind EndpointKind, host string) {
		host = strings.TrimSpace(host)
		if host == "" {
			return
		}
		out = append(out, Endpoint{Kind: kind, Host: host,
			URL: fmt.Sprintf("https://%s:%d/mobile", host, port)})
	}
	if ip := LANIPv4(); ip != "" {
		add(EndpointLAN, ip)
	}
	for _, ip := range TunnelIPv4s() {
		add(EndpointTailscale, ip)
	}
	for _, ip := range extraIPs {
		add(EndpointDomain, ip)
	}
	for _, d := range extraDomains {
		add(EndpointDomain, d)
	}
	return out
}

// TunnelIPv4s 找出本机的「隧道地址」：非物理网卡上的 IPv4（Tailscale 等 VPN
// 会挂在 utun 上），并排除容器网段。
//
// 判据：接口名不是 en*（物理网卡）就是隧道候选；再排除 docker/bridge 这类
// 虚拟网段——它们对外不可达，列出来只会误导人。
func TunnelIPv4s() []string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	out := []string{}
	for _, iff := range ifaces {
		if iff.Flags&net.FlagUp == 0 || iff.Flags&net.FlagRunning == 0 {
			continue
		}
		name := iff.Name
		if strings.HasPrefix(name, "en") || strings.HasPrefix(name, "lo") ||
			strings.HasPrefix(name, "bridge") || strings.HasPrefix(name, "docker") ||
			strings.HasPrefix(name, "veth") || strings.HasPrefix(name, "awdl") ||
			strings.HasPrefix(name, "llw") {
			continue
		}
		addrs, err := iff.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok || ipn.IP.IsLoopback() {
				continue
			}
			if v4 := ipn.IP.To4(); v4 != nil {
				out = append(out, v4.String())
			}
		}
	}
	sort.Strings(out)
	return out
}

// CAFingerprintPEM 返回 CA 证书的 SHA-256 指纹（hex 小写 64 位）。
//
// 为什么下发 CA 指纹而不是叶子指纹：叶子证书在 SAN 变化时（换 Wi-Fi、Tailscale
// 上线、换域名）会重签，指纹随之改变——手机壳按叶子指纹 pin 的话，每次换网络
// 都要重新人工确认一次。CA 私钥不出数据目录、只在缺失时生成一次，指纹恒定，
// 拿它当信任锚才是「外出时换地址也不必重登」的稳定基准。
func CAFingerprintPEM(caCertPath string) string {
	return FingerprintPEM(caCertPath)
}

// TLSConfig 组装 HTTPS 监听用的 tls.Config（叶子证书由 EnsureCerts 落盘）。
func TLSConfig(certPath, keyPath string) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, fmt.Errorf("加载 TLS 证书: %w", err)
	}
	return &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}, nil
}

// LoadChainWithCA 加载叶子证书并把 CA 追加进下发链，返回的 tls.Certificate
// 在握手时会连同 CA 一起发给客户端（链长=2）。
//
// 为什么必须带 CA：手机壳按 CA 指纹做信任锚（CA 指纹跨叶子重签恒定，是稳定基准）。
// 只发叶子时客户端链长=1，拿不到 CA，只能退回叶子指纹——那样每换一次网络
// （地址集变 → 叶子重签）就得重新人工确认一次信任，「外出换地址」的路走不通。
func LoadChainWithCA(leafPath, keyPath, caPath string) (tls.Certificate, error) {
	cert, err := tls.LoadX509KeyPair(leafPath, keyPath)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("加载 TLS 证书: %w", err)
	}
	caPEM, err := os.ReadFile(caPath)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("读取 CA 证书: %w", err)
	}
	block, _ := pem.Decode(caPEM)
	if block == nil {
		return tls.Certificate{}, fmt.Errorf("CA 证书 PEM 解析失败")
	}
	// 链序：叶子在前、签发者在后（与常规服务端下发顺序一致）。
	cert.Certificate = append(cert.Certificate, block.Bytes)
	return cert, nil
}

// CertReloader 管着一份可热更新的叶子证书：地址集变了（换 Wi-Fi、Tailscale 上线、
// 新增域名）就重签，并让之后的新 TLS 连接用上新证书。
//
// 为什么需要它：SAN 是在**签发那一刻**算的。Tailscale 这类隧道常常是后连上的——
// 签发时那个 IP 还不存在，于是它永远进不了 SAN，手机用该地址连就是主机名不符。
// 以前只有重启内核才会重签，等于「连上 VPN 后必须重启电脑端」；现在改成定时巡检，
// 变了就重签并热加载，手机最多等一个巡检周期就能用上新地址，连接不断。
type CertReloader struct {
	dir           string
	extraDomains  []string
	extraIPs      []string
	watchInterval time.Duration
	mu            sync.RWMutex
	cert          *tls.Certificate
	leafPath      string
	leafFP        string // 当前叶子证书指纹（重签后随之更新）
	caPath        string
	lastSAN       string
}

// NewCertReloader 建好证书并返回热加载器。watchInterval<=0 时不启后台巡检
// （测试与只想用静态证书的部署用）。
func NewCertReloader(dir string, extraDomains []string, extraIPs []string, watchInterval time.Duration) (*CertReloader, error) {
	r := &CertReloader{
		dir:           dir,
		extraDomains:  extraDomains,
		extraIPs:      extraIPs,
		caPath:        filepath.Join(dir, caCertName),
		watchInterval: watchInterval,
	}
	if err := r.reload(); err != nil {
		return nil, err
	}
	return r, nil
}

// reload 重签（必要时）并把新证书装进内存。
func (r *CertReloader) reload() error {
	leafPath, keyPath, _, err := EnsureCerts(r.dir, r.extraDomains, r.extraIPs)
	if err != nil {
		return err
	}
	cert, err := LoadChainWithCA(leafPath, keyPath, r.caPath)
	if err != nil {
		return err
	}
	dns, ips := desiredSANs(r.extraDomains, r.extraIPs)
	r.mu.Lock()
	r.cert = &cert
	r.leafPath = leafPath
	// 指纹随证书一起算好存住：叶子会重签，指纹跟着变；CA 不变。
	r.leafFP = certFingerprint(&cert)
	r.lastSAN = sanFingerprint(dns, ips)
	r.mu.Unlock()
	return nil
}

// sanFingerprint 把 SAN 集压成一个可比对的短摘要：只在 SAN 真的变了时才重签，
// 避免每次巡检都换证书（换了证书手机侧又要重新确认一次信任）。
func sanFingerprint(dns []string, ips []net.IP) string {
	parts := make([]string, 0, len(dns)+len(ips))
	for _, d := range dns {
		parts = append(parts, "d:"+d)
	}
	for _, ip := range ips {
		parts = append(parts, "i:"+ip.String())
	}
	sort.Strings(parts)
	sum := sha256.Sum256([]byte(strings.Join(parts, "|")))
	return hex.EncodeToString(sum[:8])
}

// GetCertificate 供 tls.Config 使用：每次新握手取当前证书。
func (r *CertReloader) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.cert == nil {
		return nil, fmt.Errorf("证书尚未就绪")
	}
	return r.cert, nil
}

// CAFingerprint 返回当前 CA 指纹（hex 小写 64 位），供配对 URL 下发给手机做信任锚。
func (r *CertReloader) CAFingerprint() string {
	return FingerprintPEM(r.caPath)
}

// LeafFingerprint 返回当前叶子证书指纹（hex 小写 64 位）。
//
// 从内存里已加载的证书算，而不是现读磁盘：重签后磁盘上的文件已换新，但旧加载器
// 手上仍是老证书——现读会把「当前正在提供的证书」说错。
func (r *CertReloader) LeafFingerprint() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.leafFP
}

// certFingerprint 算已加载证书的 SHA-256 指纹（hex 小写 64 位）。
func certFingerprint(c *tls.Certificate) string {
	if c == nil || len(c.Certificate) == 0 {
		return ""
	}
	sum := sha256.Sum256(c.Certificate[0])
	return hex.EncodeToString(sum[:])
}

// Watch 定时巡检 SAN 集：变了就重签并热加载。ctx 取消即退出。
//
// 间隔默认 30s：Tailscale 上线、Wi-Fi 切换这类变化没有事件可订阅，只能轮询；
// 30s 足够快（手机最多等半分钟就能用上新地址），也足够省（一次就是几次文件读）。
func (r *CertReloader) Watch(ctx context.Context) {
	if r.watchInterval <= 0 {
		return
	}
	ticker := time.NewTicker(r.watchInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.checkOnce()
		}
	}
}

// checkOnce 巡检一次：SAN 集变了就重签。出错只记日志——证书暂时不可用不该拖垮服务。
func (r *CertReloader) checkOnce() {
	dns, ips := desiredSANs(r.extraDomains, r.extraIPs)
	want := sanFingerprint(dns, ips)
	r.mu.RLock()
	same := want == r.lastSAN
	r.mu.RUnlock()
	if same {
		return
	}
	if err := r.reload(); err != nil {
		log.Printf("[TLS] 证书重签失败（保留旧证书继续服务）: %v", err)
		return
	}
	log.Printf("[TLS] 证书已重签并热加载：新增地址已纳入 SAN（手机用新地址可直连）")
}

// LANIPv4 供手机直连的局域网 IPv4（配对链接用）；没有返回空串。
// 启发式要避开三类干扰源：lo0 上 VPN 工具挂的 /32 别名、utun 隧道地址、
// bridge/docker 虚拟网段——物理网卡（en*）永远优先。
func LANIPv4() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	var fallback string
	for _, iff := range ifaces {
		if iff.Flags&net.FlagUp == 0 || iff.Flags&net.FlagRunning == 0 || iff.Flags&net.FlagPointToPoint != 0 {
			continue
		}
		name := iff.Name
		if strings.HasPrefix(name, "lo") || strings.HasPrefix(name, "utun") ||
			strings.HasPrefix(name, "bridge") || strings.HasPrefix(name, "awdl") ||
			strings.HasPrefix(name, "llw") || strings.HasPrefix(name, "docker") ||
			strings.HasPrefix(name, "veth") {
			continue
		}
		addrs, err := iff.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok {
				if v4 := ipn.IP.To4(); v4 != nil {
					if strings.HasPrefix(name, "en") {
						return v4.String()
					}
					if fallback == "" {
						fallback = v4.String()
					}
				}
			}
		}
	}
	return fallback
}

// loadOrCreateCA 读取现有 CA（证书+私钥成对），缺任一侧就重新生成一对。
func loadOrCreateCA(certPath, keyPath string) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	if certPEM, err := os.ReadFile(certPath); err == nil {
		if keyPEM, err := os.ReadFile(keyPath); err == nil {
			cert, key, err := parsePair(certPEM, keyPEM)
			if err == nil {
				return cert, key, nil
			}
			// 文件损坏（截断/编码错）：删掉重生成，不让 TLS 门永久起不来。
			_ = os.Remove(certPath)
			_ = os.Remove(keyPath)
		}
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("生成 CA 密钥: %w", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          randomSerial(),
		Subject:               pkix.Name{CommonName: "Friday Local CA", Organization: []string{"capyflow"}},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(caTTL),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, fmt.Errorf("签发 CA: %w", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, fmt.Errorf("解析 CA: %w", err)
	}
	if err := writeKeyPair(certPath, keyPath, der, key); err != nil {
		return nil, nil, err
	}
	return cert, key, nil
}

// leafUpToDate 判断现有叶子证书是否仍覆盖全部期望 SAN（多一个 IP 无妨，少一个才重签）。
func leafUpToDate(certPath string, dns []string, ips []net.IP) (bool, error) {
	pemBytes, err := os.ReadFile(certPath)
	if err != nil {
		return false, err
	}
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return false, fmt.Errorf("证书 PEM 解析失败")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return false, err
	}
	if time.Now().After(cert.NotAfter) || time.Now().Before(cert.NotBefore) {
		return false, nil
	}
	haveDNS := map[string]bool{}
	for _, d := range cert.DNSNames {
		haveDNS[d] = true
	}
	for _, d := range dns {
		if !haveDNS[d] {
			return false, nil
		}
	}
	haveIP := map[string]bool{}
	for _, ip := range cert.IPAddresses {
		haveIP[ip.String()] = true
	}
	for _, ip := range ips {
		if !haveIP[ip.String()] {
			return false, nil
		}
	}
	return true, nil
}

func writeLeaf(certPath, keyPath string, ca *x509.Certificate, caKey *ecdsa.PrivateKey, dns []string, ips []net.IP) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return fmt.Errorf("生成叶子密钥: %w", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: randomSerial(),
		Subject:      pkix.Name{CommonName: "Friday Kernel", Organization: []string{"capyflow"}},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(leafTTL),
		DNSNames:     dns,
		IPAddresses:  ips,
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		return fmt.Errorf("签发叶子证书: %w", err)
	}
	return writeKeyPair(certPath, keyPath, der, key)
}

func writeKeyPair(certPath, keyPath string, certDER []byte, key *ecdsa.PrivateKey) error {
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return fmt.Errorf("编码私钥: %w", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(certPath, certPEM, 0o644); err != nil {
		return fmt.Errorf("写证书: %w", err)
	}
	// 私钥只归本用户：0600，多一位都不给。
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		return fmt.Errorf("写私钥: %w", err)
	}
	return nil
}

func parsePair(certPEM, keyPEM []byte) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	block, _ := pem.Decode(certPEM)
	if block == nil {
		return nil, nil, fmt.Errorf("证书 PEM 解析失败")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, nil, err
	}
	keyBlock, _ := pem.Decode(keyPEM)
	if keyBlock == nil {
		return nil, nil, fmt.Errorf("私钥 PEM 解析失败")
	}
	key, err := x509.ParseECPrivateKey(keyBlock.Bytes)
	if err != nil {
		return nil, nil, err
	}
	return cert, key, nil
}

func certPEMBytes(cert *x509.Certificate) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
}

// desiredSANs 期望的主机名与 IP 集：localhost、本机主机名、回环与全部非回环 IPv4，
// 外加配置里显式指定的域名/IP（extraDomains / extraIPs）。
//
// extraDomains 的存在意义：手机用**域名**连进来时，浏览器与 PWA 会校验主机名是否
// 在证书 SAN 里——不在就直接拒绝连接。局域网 IP 走的是 IP 校验，自签 CA 装好后能过；
// 但一旦换成域名（自建域名走反代、Tailscale 的 MagicDNS 名），没有 SAN 就连不上。
//
// extraIPs 同理：某些部署把入口指向一个固定 IP（如反代上游、内网固定地址），
// 该 IP 不在本机网卡上，网卡枚举扫不到，得显式写进来。
func desiredSANs(extraDomains []string, extraIPs []string) ([]string, []net.IP) {
	dns := []string{"localhost"}
	if h, err := os.Hostname(); err == nil && h != "" {
		dns = append(dns, h)
	}
	for _, d := range extraDomains {
		if d = strings.TrimSpace(d); d != "" {
			dns = append(dns, d)
		}
	}
	sort.Strings(dns)
	ips := []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if ipn, ok := a.(*net.IPNet); ok && !ipn.IP.IsLoopback() {
			if v4 := ipn.IP.To4(); v4 != nil {
				ips = append(ips, v4)
			}
		}
	}
	for _, s := range extraIPs {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if ip := net.ParseIP(s); ip != nil {
			ips = append(ips, ip)
		}
	}
	return dns, ips
}

func randomSerial() *big.Int {
	limit := new(big.Int).Lsh(big.NewInt(1), 128)
	n, err := rand.Int(rand.Reader, limit)
	if err != nil {
		return big.NewInt(time.Now().UnixNano())
	}
	return n
}

// trimSANs 便于测试比较（排序去重）。
func trimSANs(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}
