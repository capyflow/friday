// 手机配对：桌面端生成一次性配对码的二维码，手机扫码自动换取登录 JWT。
//
// 信任链：配对码由已登录用户（桌面端）索取、内存单条、5 分钟过期、兑换即作废；
// redeem 是公开路由但只有持有「刚生成的码」的人能用，泄露窗口与 CSRF 面都
// 收敛在 5 分钟内。配对 URL 走 TLS 局域网门（https://<LAN-IP>:<port>/mobile?pair=…）。
package admin

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/capyflow/friday/internal/config"

	vhttp "github.com/capyflow/vortexv3/server/http"
	"github.com/skip2/go-qrcode"
)

// pairTTL 配对码有效期。
const pairTTL = 5 * time.Minute

// pairCodeAlphabet 去掉易混字符（0/O、1/I/L）的码表。
const pairCodeAlphabet = "23456789ABCDEFGHJKMNPQRSTUVWXYZ"

type pairState struct {
	code    string
	expires time.Time
}

// newPairCode 生成（或刷新）当前唯一有效的配对码。
func (s *Server) newPairCode() (string, time.Time) {
	s.pairMu.Lock()
	defer s.pairMu.Unlock()
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		// crypto/rand 失败极罕见；退化为时间熵也不致卡死功能。
		for i := range buf {
			buf[i] = byte(time.Now().UnixNano() >> uint(i%8))
		}
	}
	code := make([]byte, 8)
	for i, b := range buf {
		code[i] = pairCodeAlphabet[int(b)%len(pairCodeAlphabet)]
	}
	expires := time.Now().Add(pairTTL)
	s.pair = &pairState{code: string(code), expires: expires}
	return string(code), expires
}

// redeemPairCode 校验并消费配对码（一次性）。
func (s *Server) redeemPairCode(code string) bool {
	s.pairMu.Lock()
	defer s.pairMu.Unlock()
	if s.pair == nil || time.Now().After(s.pair.expires) {
		return false
	}
	if subtle.ConstantTimeCompare([]byte(code), []byte(s.pair.code)) != 1 {
		return false
	}
	s.pair = nil
	return true
}

// handlePairInfo 生成配对码与二维码（需登录）。
//
// url 带 &fp=<叶子指纹> &cafp=<CA 指纹>：手机 APP 扫码即把指纹一并拿到（二维码来自
// 电脑屏幕，属带外可信通道），无需 TOFU 确认。cafp 是**稳定基准**——叶子证书在
// SAN 变化时会重签、指纹随之变，CA 指纹恒定，壳按它 pin 才不会每次换网络都要
// 重新人工确认。fp 保留给旧版壳。
//
// 同时下发全部可达入口（endpoints）：人在外面时电脑的局域网 IP 不可达，得换成
// 隧道地址或域名——把现成入口一次列清楚，用户照着填，不用自己猜。
func (s *Server) handlePairInfo(ctx *vhttp.Context) error {
	if !s.tlsReady() {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{
			"error": "未开启局域网门（admin.tls.enabled），无法生成手机配对链接",
		})
	}
	code, expires := s.newPairCode()
	caFP := s.caFingerprint()
	leafFP := s.leafFingerprint()

	// 每个入口配一张二维码：同一个配对码，不同入口地址。扫哪张就连哪条路。
	type epInfo struct {
		Endpoint
		URL string `json:"url"`
		QR  string `json:"qr"`
	}
	ends := s.reachableEndpoints()
	infos := make([]epInfo, 0, len(ends))
	for _, ep := range ends {
		u := fmt.Sprintf("%s?pair=%s&fp=%s&cafp=%s", ep.URL, code, leafFP, caFP)
		png, err := qrcode.Encode(u, qrcode.Medium, 512)
		if err != nil {
			continue // 单个入口出码失败不影响其余入口
		}
		infos = append(infos, epInfo{Endpoint: ep, URL: u, QR: base64.StdEncoding.EncodeToString(png)})
	}
	if len(infos) == 0 {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{
			"error": "本机没有可用地址（无网卡且未配置域名），手机无法直连",
		})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{
		"url":       infos[0].URL,
		"qr":        infos[0].QR,
		"fp":        leafFP,
		"cafp":      caFP,
		"endpoints": infos,
		"expiresAt": expires.UTC().Format(time.RFC3339),
		"caURL":     "/friday-ca.crt",
	})
}

// leafFingerprint 取当前叶子证书指纹（重签后随之更新，不下发过期值）。
func (s *Server) leafFingerprint() string {
	if s.certReloader != nil {
		if fp := s.certReloader.LeafFingerprint(); fp != "" {
			return fp
		}
	}
	return s.leafFP
}

// caFingerprint 取当前 CA 指纹（热加载器优先，回退到数据目录里的 ca.crt）。
func (s *Server) caFingerprint() string {
	if s.certReloader != nil {
		if fp := s.certReloader.CAFingerprint(); fp != "" {
			return fp
		}
	}
	return FingerprintPEM(filepath.Join(s.tlsDir, "ca.crt"))
}

// reachableEndpoints 列出当前可用的手机接入地址（局域网 / 隧道 / 域名）。
func (s *Server) reachableEndpoints() []Endpoint {
	extraDomains, extraIPs := s.tlsExtraSANs()
	return ReachableEndpoints(s.tlsPort, extraDomains, extraIPs)
}

// FingerprintPEM 证书 PEM 文件的 SHA-256 指纹（hex 小写 64 位）；文件缺失或
// 解析失败返回空串（调用方据此降级：壳走 TOFU 确认而不是扫码免确认）。
func FingerprintPEM(path string) string {
	pemBytes, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return ""
	}
	if _, err := x509.ParseCertificate(block.Bytes); err != nil {
		return ""
	}
	sum := sha256.Sum256(block.Bytes)
	return hex.EncodeToString(sum[:])
}

// handlePairRedeem 用配对码换登录 JWT（公开路由；码一次性、5 分钟过期）。
func (s *Server) handlePairRedeem(ctx *vhttp.Context) error {
	var req struct {
		Code string `json:"code"`
	}
	if err := ctx.UnmarshalBody(&req); err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "请求体须为 JSON 对象"})
	}
	if !s.redeemPairCode(req.Code) {
		return ctx.JsonResponse(vhttp.Codes.Unauthorized, map[string]string{"error": "配对码无效或已过期，请在电脑端重新生成"})
	}
	acc := s.accounts.Current()
	token, err := s.issueToken(acc.Username)
	if err != nil {
		return ctx.JsonResponse(vhttp.Codes.InternalError, map[string]string{"error": "签发登录凭据失败，请重试"})
	}
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{"token": token, "username": acc.Username})
}

// handleCACert 下发自签 CA 证书（公开静态；手机首次信任用）。TLS 未启用时 404。
func (s *Server) handleCACert(ctx *vhttp.Context) error {
	if len(s.caPEM) == 0 {
		ctx.GinContext().JSON(http.StatusNotFound, map[string]string{"error": "未开启局域网门（admin.tls.enabled）"})
		return nil
	}
	g := ctx.GinContext()
	g.Header("Content-Type", "application/x-x509-ca-cert")
	g.Header("Content-Disposition", `attachment; filename="friday-ca.crt"`)
	g.Data(http.StatusOK, "application/x-x509-ca-cert", s.caPEM)
	return nil
}

// tlsReady 局域网门是否已就绪（Start 时挂载成功）。
func (s *Server) tlsReady() bool { return s.tlsPort > 0 && len(s.caPEM) > 0 }

// handleGetTLSGate 局域网门当前状态（设置页开关的初值）：enabled 是配置意图，
// active 是门此刻是否真的在监听（证书初始化失败时两者会不一致）。
func (s *Server) handleGetTLSGate(ctx *vhttp.Context) error {
	s.tlsGateMu.Lock()
	defer s.tlsGateMu.Unlock()
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{
		"enabled": s.tlsEnabled,
		"active":  s.tlsListener != nil,
		"port":    s.tlsPortOf(),
	})
}

// handleSetTLSGate 切换局域网门：写回 config.yaml（admin.tls.enabled）并立即
// 挂/摘门，不用重启内核。证书目录与额外 SAN 仍来自启动配置（admin.tls 的
// port/extraDomains/extraIPs 改动仍需重启——它们只在启动时读）。
func (s *Server) handleSetTLSGate(ctx *vhttp.Context) error {
	var req struct {
		Enabled *bool `json:"enabled"`
	}
	if err := ctx.UnmarshalBody(&req); err != nil || req.Enabled == nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "请求体须为 {\"enabled\": true|false}"})
	}
	enabled := *req.Enabled
	if s.configPath == "" {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": "配置路径未知，无法写回；请手动改 config.yaml 的 admin.tls.enabled"})
	}
	if err := config.UpdateAdminTLS(s.configPath, enabled); err != nil {
		return ctx.JsonResponse(vhttp.Codes.BadRequest, map[string]string{"error": err.Error()})
	}
	s.tlsGateMu.Lock()
	defer s.tlsGateMu.Unlock()
	s.tlsEnabled = enabled
	var msg string
	switch {
	case enabled && s.tlsListener != nil:
		msg = "局域网门已是开启状态"
	case !enabled && s.tlsListener == nil:
		msg = "局域网门已是关闭状态"
	case enabled:
		if err := s.startTLSGate(); err != nil {
			return ctx.JsonResponse(vhttp.Codes.InternalError, map[string]string{
				"error": "配置已写回，但挂门失败（重启内核后再试）：" + err.Error()})
		}
		msg = "局域网门已开启，手机现在可以扫码配对"
	default:
		s.stopTLSGate()
		msg = "局域网门已关闭，手机直连不可用"
	}
	log.Printf("[TLS] %s（admin.tls.enabled=%v 已写回 config.yaml）", msg, enabled)
	return ctx.JsonResponse(vhttp.Codes.Success, map[string]any{
		"message": msg,
		"enabled": s.tlsEnabled,
		"active":  s.tlsListener != nil,
		"port":    s.tlsPortOf(),
	})
}

// tlsPortOf 门端口：挂着就是实际端口；没挂时用启动配置里的（显示用，可能为 0）。
func (s *Server) tlsPortOf() int {
	if s.tlsPort > 0 {
		return s.tlsPort
	}
	if s.tls != nil {
		return s.tls.Port
	}
	return 0
}
