package panel

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/misakano7545/loomy2api-panel/internal/config"
	"github.com/misakano7545/loomy2api-panel/internal/proxy"
)

// fakeProxyProvider 测试用 Provider（无网络）。alive 非 nil 时只返回其中地址（可模拟验活失败）。
type fakeProxyProvider struct{ alive map[string]bool }

func (f *fakeProxyProvider) Name() string { return "fake" }
func (f *fakeProxyProvider) Fetch(ctx context.Context, n int) ([]proxy.ProxyIP, error) {
	out := make([]proxy.ProxyIP, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, proxy.ProxyIP{Addr: "10.0.0.1:8080", Username: "u", Password: "p"})
	}
	return out, nil
}
func (f *fakeProxyProvider) CheckAlive(ctx context.Context, addrs []string) ([]string, error) {
	if f.alive == nil {
		return addrs, nil
	}
	out := make([]string, 0, len(addrs))
	for _, a := range addrs {
		if f.alive[a] {
			out = append(out, a)
		}
	}
	return out, nil
}
func (f *fakeProxyProvider) ValidSeconds(ctx context.Context, addrs []string) (map[string]int64, error) {
	return nil, nil
}
func (f *fakeProxyProvider) Balance(ctx context.Context) (int, error) { return 100, nil }
func (f *fakeProxyProvider) BalanceDetail(ctx context.Context) (proxy.BalanceInfo, error) {
	return proxy.BalanceInfo{Remain: 100, Fetch: 100}, nil
}

// TestProxyAPIWhenPoolNil 未配置代理池时三个接口的降级行为。
func TestProxyAPIWhenPoolNil(t *testing.T) {
	pl, _ := newTestPanel(t)

	// status：ok=true 但 enabled=false（面板据此显示「未启用」）。
	w := httptest.NewRecorder()
	pl.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/panel/api/proxy/status", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status 码 %d", w.Code)
	}
	var st map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &st)
	if st["ok"] != true || st["enabled"] != false {
		t.Errorf("nil pool status = %v", st)
	}

	// balance：400（未启用）。
	w = httptest.NewRecorder()
	pl.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/panel/api/proxy/balance", nil))
	if w.Code != http.StatusBadRequest {
		t.Errorf("nil pool balance 应 400，实际 %d", w.Code)
	}

	// events：ok=true，events 为空数组。
	w = httptest.NewRecorder()
	pl.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/panel/api/proxy/events", nil))
	if w.Code != http.StatusOK {
		t.Errorf("events 码 %d", w.Code)
	}
	var ev map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &ev)
	if ev["ok"] != true {
		t.Errorf("nil pool events = %v", ev)
	}
	if list, _ := ev["events"].([]any); list == nil {
		t.Errorf("events 应为数组（空），实际 %v", ev["events"])
	}
}

// TestProxyAPIWithPool 配置代理池后：status 返回快照、balance 返回快照、events 读日志尾部。
func TestProxyAPIWithPool(t *testing.T) {
	pl, _ := newTestPanel(t)
	dir := t.TempDir()
	logPath := filepath.Join(dir, "proxy-events.jsonl")
	if err := os.WriteFile(logPath, []byte(`{"event":"acquire","addr":"10.0.0.1:8080"}`+"\n"+`{"event":"expire","addr":"10.0.0.1:8080"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := proxy.DefaultConfig()
	cfg.Enabled = true
	pool := proxy.NewPool(cfg, &fakeProxyProvider{}, filepath.Join(dir, "proxy.json"), logPath)
	defer pool.Close()
	pl.SetProxyPool(pool, nil)

	w := httptest.NewRecorder()
	pl.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/panel/api/proxy/status", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status 码 %d", w.Code)
	}
	var st map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &st)
	if st["ok"] != true || st["enabled"] != true {
		t.Errorf("pool status = %v", st)
	}
	if _, ok := st["snapshot"].(map[string]any); !ok {
		t.Errorf("应带 snapshot: %v", st)
	}

	w = httptest.NewRecorder()
	pl.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/panel/api/proxy/balance", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("balance 码 %d", w.Code)
	}
	var bal map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &bal)
	if bal["ok"] != true {
		t.Errorf("balance = %v", bal)
	}

	w = httptest.NewRecorder()
	pl.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/panel/api/proxy/events?lines=1", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("events 码 %d", w.Code)
	}
	var ev map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &ev)
	list, _ := ev["events"].([]any)
	if len(list) != 1 {
		t.Fatalf("lines=1 应只返回 1 条，实际 %v", ev["events"])
	}
	if !strings.Contains(list[0].(string), `"expire"`) {
		t.Errorf("应返回最后一条事件: %v", list[0])
	}
}

// TestProxyConfigOf 配置映射：config.ProxyPoolConfig → proxy.Config 字段一一对应。
func TestProxyConfigOf(t *testing.T) {
	c := config.Defaults()
	c.ProxyPool.Enabled = true
	c.ProxyPool.DirectMaxConcurrency = 7
	c.ProxyPool.IPCapacityConcurrency = 12
	c.ProxyPool.MaxIPs = 5
	c.ProxyPool.TTLSeconds = 3600
	c.ProxyPool.CheckIntervalSeconds = 30
	c.ProxyPool.ProbeURL = "https://probe.example/x"
	c.ProxyPool.FallbackDirect = false

	pc := ProxyConfigOf(c)
	if !pc.Enabled || pc.DirectMaxConcurrency != 7 || pc.IPCapacityConcurrency != 12 ||
		pc.MaxIPs != 5 || pc.TTLSeconds != 3600 || pc.CheckIntervalSeconds != 30 ||
		pc.ProbeURL != "https://probe.example/x" || pc.FallbackDirect {
		t.Errorf("映射不对: %+v", pc)
	}
}

// TestSaveConfigRestoresMaskedProxySecrets 面板回传脱敏占位符时还原真实凭据。
func TestSaveConfigRestoresMaskedProxySecrets(t *testing.T) {
	pl, _ := newTestPanel(t)
	// 面板 cfg 来自 config.Load 才带 path；这里给临时配置文件，避免 Save 写到当前目录。
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"listen":":17890"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ProxyPool.SecretKey = "real-secret"
	cfg.ProxyPool.Password = "real-pass"
	pl.cfg = cfg

	// 模拟面板整表回传：secret_key/password 是占位符。
	body := `{"proxy_pool":{"enabled":true,"provider":"kuaidaili","secret_id":"sid","secret_key":"` + config.MaskedSecret + `","password":"` + config.MaskedSecret + `","max_ips":4}}`
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/panel/api/config", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	pl.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("保存码 %d: %s", w.Code, w.Body.String())
	}
	if pl.cfg.ProxyPool.SecretKey != "real-secret" {
		t.Errorf("占位符应还原为真实 secret_key，实际 %q", pl.cfg.ProxyPool.SecretKey)
	}
	if pl.cfg.ProxyPool.Password != "real-pass" {
		t.Errorf("占位符应还原为真实 password，实际 %q", pl.cfg.ProxyPool.Password)
	}
	if !pl.cfg.ProxyPool.Enabled || pl.cfg.ProxyPool.MaxIPs != 4 {
		t.Errorf("其它字段应正常保存: %+v", pl.cfg.ProxyPool)
	}
}

// TestFrontendHasProxyView 前端资源包含代理池视图、设置弹层与接口调用（防回归）。
func TestFrontendHasProxyView(t *testing.T) {
	pl, _ := newTestPanel(t)
	req := httptest.NewRequest(http.MethodGet, "/panel/", nil)
	w := httptest.NewRecorder()
	pl.ServeHTTP(w, req)
	html := w.Body.String()
	for _, want := range []string{`id="view-proxy"`, `id="proxySettingsVeil"`, `id="proxyForm"`, `data-view="proxy"`} {
		if !strings.Contains(html, want) {
			t.Errorf("index.html 缺少 %s", want)
		}
	}
	req = httptest.NewRequest(http.MethodGet, "/panel/app.js", nil)
	w = httptest.NewRecorder()
	pl.ServeHTTP(w, req)
	js := w.Body.String()
	for _, want := range []string{"loadProxy", "proxy/status", "proxy/events", "proxy/balance", "proxy/release", "proxy_pool"} {
		if !strings.Contains(js, want) {
			t.Errorf("app.js 缺少 %s", want)
		}
	}
}

// 避免未使用 import（context 在 fake provider 方法签名里）。
var _ = time.Second

// TestProxyStatusProviderNoneMessage provider=none 时 pool 未构造，提示应说明
// 是 provider 配置而非「开关没开」。
func TestProxyStatusProviderNoneMessage(t *testing.T) {
	pl, _ := newTestPanel(t)
	pl.cfg.ProxyPool.Provider = "none"

	w := httptest.NewRecorder()
	pl.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/panel/api/proxy/status", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status 码 %d", w.Code)
	}
	var st map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &st)
	if st["enabled"] != false {
		t.Errorf("enabled 应为 false")
	}
	msg, _ := st["message"].(string)
	if !strings.Contains(msg, "provider=none") {
		t.Errorf("提示应说明 provider=none，实际 %q", msg)
	}
}

// TestSaveConfigPartialProxyPoolKeepsOtherFields 只提交 proxy_pool 的部分字段
// （如只改 provider）时，其它字段不应被整值替换丢掉。
func TestSaveConfigPartialProxyPoolKeepsOtherFields(t *testing.T) {
	pl, _ := newTestPanel(t)
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"listen":":17890"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ProxyPool.Enabled = true
	cfg.ProxyPool.MaxIPs = 5
	cfg.ProxyPool.SecretKey = "real-secret"
	pl.cfg = cfg

	body := `{"proxy_pool":{"provider":"none"}}` // 只传 provider
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/panel/api/config", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	pl.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("保存码 %d: %s", w.Code, w.Body.String())
	}
	if !pl.cfg.ProxyPool.Enabled {
		t.Error("部分 patch 不应丢掉 enabled=true")
	}
	if pl.cfg.ProxyPool.MaxIPs != 5 {
		t.Errorf("部分 patch 不应丢掉 max_ips=5，实际 %d", pl.cfg.ProxyPool.MaxIPs)
	}
	if pl.cfg.ProxyPool.SecretKey != "real-secret" {
		t.Errorf("部分 patch 不应丢掉 secret_key，实际 %q", pl.cfg.ProxyPool.SecretKey)
	}
	if pl.cfg.ProxyPool.Provider != "none" {
		t.Errorf("provider 应更新为 none，实际 %q", pl.cfg.ProxyPool.Provider)
	}
}

// TestProxyReleaseAPI 只允许释放不可用 IP：健康活跃 IP → 409；自测失败（不可用）后可释放。
func TestProxyReleaseAPI(t *testing.T) {
	pl, _ := newTestPanel(t)
	cfg := proxy.DefaultConfig()
	cfg.Enabled = true
	cfg.DirectMaxConcurrency = 0
	cfg.IPCapacityConcurrency = 2
	pool := proxy.NewPool(cfg, &fakeProxyProvider{}, "", "")
	defer pool.Close()
	pl.SetProxyPool(pool, nil)

	// 触发扩容拿一个活跃 IP（异步）。
	pool.BeginRequest()
	defer pool.EndRequest(0)
	waitIP := func() *proxy.ProxyIP {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			snap := pool.Snapshot()
			if ips, _ := snap["ips"].([]*proxy.ProxyIP); len(ips) > 0 {
				return ips[0]
			}
			time.Sleep(10 * time.Millisecond)
		}
		return nil
	}
	ip := waitIP()
	if ip == nil {
		t.Fatal("等待扩容拿 IP 超时")
	}
	addr := ip.Addr

	// 健康活跃 IP 不允许释放 → 409
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/panel/api/proxy/release", strings.NewReader(`{"addr":"`+addr+`"}`))
	req.Header.Set("Content-Type", "application/json")
	pl.ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("健康活跃 IP 应 409，得到 %d: %s", w.Code, w.Body.String())
	}
	// 全部释放：没有不可用 IP → 409
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/panel/api/proxy/release", strings.NewReader(`{"all":true}`))
	req.Header.Set("Content-Type", "application/json")
	pl.ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("无不可用 IP 时 all 释放应 409，得到 %d: %s", w.Code, w.Body.String())
	}
	// 自测（fakeProvider 验活通过）→ 200，ip 保留在活跃列表
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/panel/api/proxy/check", strings.NewReader(`{"addr":"`+addr+`"}`))
	req.Header.Set("Content-Type", "application/json")
	pl.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("自测应 200，得到 %d: %s", w.Code, w.Body.String())
	}
	snap, _ := pool.Snapshot()["ips"].([]*proxy.ProxyIP)
	if len(snap) != 1 || !snap[0].LastCheckOK || snap[0].LastCheckAt.IsZero() {
		t.Fatalf("自测后应记录通过: %+v", snap)
	}
	// 缺 addr 且 all=false → 400
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/panel/api/proxy/release", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	pl.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("缺 addr 应 400，得到 %d", w.Code)
	}
}
