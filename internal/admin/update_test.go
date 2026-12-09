package admin

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/capyflow/friday/internal/update"
)

// updateManifest 给当前测试机可能命中的所有平台都放一份资产，避免测试
// 依赖 runner 的 GOOS/GOARCH。
func updateManifest(t *testing.T, base string, payload []byte) []byte {
	t.Helper()
	sum := sha256.Sum256(payload)
	sha := hex.EncodeToString(sum[:])
	asset := func(key string) string {
		return fmt.Sprintf(`{"name":"Friday_0.7.8_%s.dmg","url":"%s/pkg","size":%d,"sha256":"%s"}`,
			key, base, len(payload), sha)
	}
	body := fmt.Sprintf(`{
		"schema": 1,
		"version": "0.7.8",
		"tag": "v0.7.8",
		"notes": "测试版本",
		"assets": {
			"darwin-aarch64": %s,
			"linux-x86_64": %s,
			"linux-aarch64": %s,
			"windows-x86_64": %s,
			"android": %s
		}
	}`, asset("darwin-aarch64"), asset("linux-x86_64"), asset("linux-aarch64"), asset("windows-x86_64"), asset("android"))
	return []byte(body)
}

func TestUpdateRoutes(t *testing.T) {
	payload := []byte("fake dmg payload")
	var manifestBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest.json":
			w.Header().Set("Content-Type", "application/json")
			w.Write(manifestBody)
		case "/pkg":
			w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	manifestBody = updateManifest(t, srv.URL, payload)

	dir := t.TempDir()
	accounts := NewAccountStore(filepath.Join(dir, "account.json"))
	if err := accounts.Err(); err != nil {
		t.Fatal(err)
	}
	eng := update.New(update.Options{
		CurrentVersion: "0.7.7",
		Source:         srv.URL + "/latest.json",
		DataDir:        dir,
	})
	s := New(Options{Accounts: accounts, Update: eng})
	handler := s.Handler()
	if err := s.accounts.Initialize("owner", "secret-password"); err != nil {
		t.Fatal(err)
	}
	token := loginToken(t, handler, "owner", "secret-password")

	r := setupTestRequest(handler, "GET", "/api/update", nil, "127.0.0.1:1234", "localhost", "", token)
	if r.Code != http.StatusOK {
		t.Fatalf("检查更新: %d %s", r.Code, r.Body)
	}
	var got struct {
		Body update.State `json:"body"`
	}
	if err := json.Unmarshal(r.Body.Bytes(), &got); err != nil {
		t.Fatalf("解析响应: %v %s", err, r.Body)
	}
	if got.Body.Available == nil || !*got.Body.Available {
		t.Fatalf("应提示有更新: %s", r.Body)
	}
	if got.Body.Latest != "0.7.8" || got.Body.Asset == nil {
		t.Fatalf("新版信息不完整: %s", r.Body)
	}

	// 浏览器直访：从内核同域下发 APK（不依赖清单里的境外地址）。
	r = setupTestRequest(handler, "GET", "/api/update/apk?platform=android", nil, "127.0.0.1:1234", "localhost", "", token)
	if r.Code != http.StatusOK {
		t.Fatalf("下载 APK: %d %s", r.Code, r.Body)
	}
	if string(r.Body.Bytes()) != string(payload) {
		t.Fatalf("APK 内容不对: %q", r.Body.Bytes())
	}
	if ct := r.Header().Get("Content-Type"); ct != "application/vnd.android.package-archive" {
		t.Fatalf("Content-Type 不符: %q", ct)
	}
	if disp := r.Header().Get("Content-Disposition"); !strings.Contains(disp, "attachment") {
		t.Fatalf("应带 attachment: %q", disp)
	}

	// 页面里的 <a href> 带不了 Authorization 头：token 走查询参数也要能下。
	req := httptest.NewRequest("GET", "http://localhost/api/update/apk?platform=android&token="+token, nil)
	req.RemoteAddr, req.Host = "127.0.0.1:1234", "localhost"
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != string(payload) {
		t.Fatalf("查询参数 token 下载失败: %d %q", rec.Code, rec.Body.String())
	}

	// 无 token 的下载必须拒绝（走 wrapMedia：头与查询参数都认，缺了就不放行）。
	r = setupTestRequest(handler, "GET", "/api/update/apk?platform=android", nil, "127.0.0.1:1234", "localhost", "", "")
	if r.Code != http.StatusForbidden {
		t.Fatalf("未登录下载应 403，实际 %d", r.Code)
	}

	r = setupTestRequest(handler, "POST", "/api/update/download", nil, "127.0.0.1:1234", "localhost", "", token)
	if r.Code != http.StatusOK {
		t.Fatalf("开始下载: %d %s", r.Code, r.Body)
	}

	deadline := time.Now().Add(3 * time.Second)
	var st update.State
	for time.Now().Before(deadline) {
		r = setupTestRequest(handler, "GET", "/api/update", nil, "127.0.0.1:1234", "localhost", "", token)
		if err := json.Unmarshal(r.Body.Bytes(), &got); err != nil {
			t.Fatalf("解析响应: %v %s", err, r.Body)
		}
		st = got.Body
		if st.Download.State == update.DownloadReady {
			break
		}
		if st.Download.State == update.DownloadError {
			t.Fatalf("下载失败: %+v", st.Download)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if st.Download.State != update.DownloadReady {
		t.Fatalf("等待下载完成超时: %+v", st.Download)
	}
	b, err := os.ReadFile(st.Download.Path)
	if err != nil {
		t.Fatalf("读取产物: %v", err)
	}
	if string(b) != string(payload) {
		t.Fatalf("产物内容不对: %q", b)
	}
	if !strings.HasPrefix(st.Download.Path, filepath.Join(dir, "updates")) {
		t.Fatalf("产物应落在数据目录 updates/ 下: %s", st.Download.Path)
	}
}

// TestUpdateRemoteDownloadMarksRemote 手机端远程请求更新桌面端：下载任务带
// remote 标记，桌面壳据此自己替换重启（见 web/src/remote-update.js）。
// 不带 remote 的普通下载仍由人在界面上点「重启并更新」。
func TestUpdateRemoteDownloadMarksRemote(t *testing.T) {
	payload := []byte("fake dmg payload")
	var manifestBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest.json":
			w.Header().Set("Content-Type", "application/json")
			w.Write(manifestBody)
		case "/pkg":
			w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	manifestBody = updateManifest(t, srv.URL, payload)

	dir := t.TempDir()
	accounts := NewAccountStore(filepath.Join(dir, "account.json"))
	if err := accounts.Err(); err != nil {
		t.Fatal(err)
	}
	eng := update.New(update.Options{
		CurrentVersion: "0.7.7",
		Source:         srv.URL + "/latest.json",
		DataDir:        dir,
	})
	s := New(Options{Accounts: accounts, Update: eng})
	handler := s.Handler()
	if err := s.accounts.Initialize("owner", "secret-password"); err != nil {
		t.Fatal(err)
	}
	token := loginToken(t, handler, "owner", "secret-password")

	r := setupTestRequest(handler, "POST", "/api/update/download?remote=1", nil, "127.0.0.1:1234", "localhost", "", token)
	if r.Code != http.StatusOK {
		t.Fatalf("发起远程更新: %d %s", r.Code, r.Body)
	}
	var got struct {
		Body update.DownloadState `json:"body"`
	}
	if err := json.Unmarshal(r.Body.Bytes(), &got); err != nil {
		t.Fatalf("解析响应: %v %s", err, r.Body)
	}
	if !got.Body.Remote {
		t.Fatalf("远程下载应带 remote 标记: %s", r.Body)
	}

	// 标记要一路跟到下载就绪：桌面壳是那时才动手替换的。
	deadline := time.Now().Add(3 * time.Second)
	var st update.State
	for time.Now().Before(deadline) {
		r = setupTestRequest(handler, "GET", "/api/update", nil, "127.0.0.1:1234", "localhost", "", token)
		var box struct {
			Body update.State `json:"body"`
		}
		if err := json.Unmarshal(r.Body.Bytes(), &box); err != nil {
			t.Fatalf("解析响应: %v %s", err, r.Body)
		}
		st = box.Body
		if st.Download.State == update.DownloadReady {
			break
		}
		if st.Download.State == update.DownloadError {
			t.Fatalf("下载失败: %+v", st.Download)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if st.Download.State != update.DownloadReady {
		t.Fatalf("等待下载完成超时: %+v", st.Download)
	}
	if !st.Download.Remote {
		t.Fatalf("就绪后仍应带 remote 标记: %+v", st.Download)
	}
}
