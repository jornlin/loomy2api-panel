package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeProvider 可控的测试 Provider。
type fakeProvider struct {
	mu       sync.Mutex
	n        int
	failAll  bool
	alive    map[string]bool
	validSec int64
	balance  int
}

func (f *fakeProvider) Name() string { return "fake" }
func (f *fakeProvider) Fetch(ctx context.Context, n int) ([]ProxyIP, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failAll {
		return nil, nil
	}
	out := make([]ProxyIP, 0, n)
	now := time.Now()
	for i := 0; i < n; i++ {
		f.n++
		out = append(out, ProxyIP{Addr: "10.0.0." + itoa(f.n) + ":8080", AcquiredAt: now, ExpiresAt: now.Add(2 * time.Hour), Username: "u", Password: "p"})
	}
	return out, nil
}
func (f *fakeProvider) CheckAlive(ctx context.Context, addrs []string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// 空集合以「非 nil 空切片」表达：Pool 用 nil 区分「Provider 不支持验活」。
	out := make([]string, 0, len(addrs))
	for _, a := range addrs {
		if f.alive == nil || f.alive[a] {
			out = append(out, a)
		}
	}
	return out, nil
}
func (f *fakeProvider) ValidSeconds(ctx context.Context, addrs []string) (map[string]int64, error) {
	return nil, nil
}
func (f *fakeProvider) Balance(ctx context.Context) (int, error) { return f.balance, nil }
func (f *fakeProvider) BalanceDetail(ctx context.Context) (BalanceInfo, error) {
	return BalanceInfo{Remain: f.balance, Fetch: f.balance}, nil
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	b := []byte{}
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

func newTestPool(t *testing.T, cfg Config, prov Provider) *Pool {
	t.Helper()
	p := NewPool(cfg, prov, "", "")
	t.Cleanup(func() { p.Close() })
	return p
}

// 低峰（并发与吞吐都在直连容量内）：不取 IP。
func TestNeededIPsLowLoadZero(t *testing.T) {
	prov := &fakeProvider{}
	cfg := DefaultConfig()
	cfg.Enabled = true
	p := newTestPool(t, cfg, prov)
	p.BeginRequest()
	p.BeginRequest()
	p.EndRequest(500_000)
	if n := p.neededIPs(); n != 0 {
		t.Fatalf("低峰不应需要 IP，得到 %d", n)
	}
}

// 超过直连容量：仅按并发差额计算 IP 数，并受 MaxIPs 上限约束（token 不再参与扩容）。
func TestNeededIPsAboveDirect(t *testing.T) {
	prov := &fakeProvider{}
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.DirectMaxConcurrency = 10
	cfg.IPCapacityConcurrency = 18
	cfg.MaxIPs = 8
	p := newTestPool(t, cfg, prov)
	// 并发 47：超出 37，37/18 → 3 个 IP
	for i := 0; i < 47; i++ {
		p.BeginRequest()
	}
	if n := p.neededIPs(); n != 3 {
		t.Fatalf("并发 47 应需 3 个 IP，得到 %d", n)
	}
	// 并发回落到 20：超出 10，10/18 → 1 个 IP
	for i := 0; i < 27; i++ {
		p.EndRequest(0)
	}
	if n := p.neededIPs(); n != 1 {
		t.Fatalf("并发 20 应需 1 个 IP，得到 %d", n)
	}
	// 仅 token 很高、并发不高时不应扩容
	for i := 0; i < 20; i++ {
		p.EndRequest(0)
	}
	p.BeginRequest()
	p.EndRequest(8_000_000)
	if n := p.neededIPs(); n != 0 {
		t.Fatalf("低并发高 token 不应需要 IP，得到 %d", n)
	}
}

// ensureCapacity 在需要时拉取 IP；验活失败摘除；连续失败/风控摘除；TTL 用满不主动释放。
func TestPoolAcquireCheckAndReap(t *testing.T) {
	prov := &fakeProvider{}
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.DirectMaxConcurrency = 0
	cfg.IPCapacityConcurrency = 1
	cfg.MaxIPs = 3
	p := newTestPool(t, cfg, prov)
	// 触发需要 2 个 IP（保持并发在途）
	p.BeginRequest()
	p.BeginRequest()
	p.ensureCapacity()
	p.EndRequest(2)
	// 等待异步 refreshValidTimes 完成（无操作）
	time.Sleep(50 * time.Millisecond)
	snap := p.Snapshot()
	st := snap["stats"].(Stats)
	if st.ActiveIPs < 1 {
		t.Fatalf("应至少获取 1 个 IP，得到 %d", st.ActiveIPs)
	}
	if st.TotalAcq == 0 {
		t.Fatal("TotalAcq 应为正")
	}
	// 取一个活跃 IP，模拟风控摘除
	p.mu.Lock()
	addr := ""
	for _, ip := range p.ips {
		if ip.State == "active" {
			addr = ip.Addr
			break
		}
	}
	p.mu.Unlock()
	p.RecordRisk(addr)
	p.mu.Lock()
	if p.byAddr[addr].State != "suspicious" {
		t.Fatalf("风控后应摘除，状态 %s", p.byAddr[addr].State)
	}
	p.mu.Unlock()
}

// 验活失败摘除（官方 alive 集合为空）。
func TestCheckAliveRemovesDead(t *testing.T) {
	prov := &fakeProvider{alive: map[string]bool{}}
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.DirectMaxConcurrency = 0
	cfg.IPCapacityConcurrency = 1
	p := newTestPool(t, cfg, prov)
	p.BeginRequest()
	p.ensureCapacity()
	p.EndRequest(1)
	time.Sleep(100 * time.Millisecond)
	p.checkAlive()
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.ips) == 0 {
		t.Fatal("应存在已获取 IP")
	}
	for _, ip := range p.ips {
		if ip.State == "active" {
			t.Fatalf("验活失败仍 active: %s", ip.Addr)
		}
	}
}

// 代理鉴权信息自动获取（用户名/密码留空时）。
func TestKuaidailiProxyAuthorization(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/get_secret_token", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"msg":"","data":{"secret_token":"tok-sc","expire":3600}}`))
	})
	mux.HandleFunc("/api/getproxyauthorization", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("plaintext") != "1" || r.URL.Query().Get("signature") != "tok-sc" {
			t.Errorf("getproxyauthorization 参数错误: %v", r.URL.Query())
		}
		_, _ = w.Write([]byte(`{"code":0,"msg":"","data":{"type":"Basic","username":"kd-user","password":"kd-pass"}}`))
	})
	mux.HandleFunc("/api/getdps", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"msg":"","data":{"count":1,"proxy_list":["1.2.3.4:1001"]}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	kp := &KuaidailiProvider{SecretID: "sc", SecretKey: "sk", Endpoint: srv.URL, TokenEndpoint: srv.URL}
	list, err := kp.Fetch(context.Background(), 1)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if list[0].Username != "kd-user" || list[0].Password != "kd-pass" {
		t.Fatalf("未自动获取代理鉴权: %+v", list[0])
	}
}

// 快代理 Provider：getdps / checkdpsvalid / getdpsvalidtime / getipbalance 响应解析。
func TestKuaidailiProvider(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/get_secret_token", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"msg":"","data":{"secret_token":"tok-sc","expire":3600}}`))
	})
	mux.HandleFunc("/api/getdps", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("num") != "2" || r.URL.Query().Get("signature") != "tok-sc" {
			t.Errorf("getdps 参数错误: %v", r.URL.Query())
		}
		_, _ = w.Write([]byte(`{"code":0,"msg":"","data":{"count":2,"proxy_list":["1.2.3.4:1001","5.6.7.8:1002"],"order_left_count":99}}`))
	})
	mux.HandleFunc("/api/checkdpsvalid", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"msg":"","data":{"1.2.3.4:1001":true,"5.6.7.8:1002":false}}`))
	})
	mux.HandleFunc("/api/getdpsvalidtime", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"msg":"","data":{"1.2.3.4:1001":5400}}`))
	})
	mux.HandleFunc("/api/getipbalance", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"msg":"success","data":{"balance":88,"fetch_balance":120}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	kp := &KuaidailiProvider{SecretID: "sc", SecretKey: "sk", Username: "user", Password: "pass",
		Endpoint: srv.URL, TokenEndpoint: srv.URL}
	list, err := kp.Fetch(context.Background(), 2)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(list) != 2 || list[0].Addr != "1.2.3.4:1001" || list[0].Username != "user" {
		t.Fatalf("Fetch 结果不对: %+v", list)
	}
	alive, err := kp.CheckAlive(context.Background(), []string{"1.2.3.4:1001", "5.6.7.8:1002"})
	if err != nil || len(alive) != 1 || alive[0] != "1.2.3.4:1001" {
		t.Fatalf("CheckAlive = %v, %v", alive, err)
	}
	vt, err := kp.ValidSeconds(context.Background(), []string{"1.2.3.4:1001"})
	if err != nil || vt["1.2.3.4:1001"] != 5400 {
		t.Fatalf("ValidSeconds = %v, %v", vt, err)
	}
	bal, err := kp.Balance(context.Background())
	if err != nil || bal != 88 {
		t.Fatalf("Balance = %d, %v", bal, err)
	}
	bi, err := kp.BalanceDetail(context.Background())
	if err != nil || bi.Remain != 88 || bi.Fetch != 120 {
		t.Fatalf("BalanceDetail = %+v, %v", bi, err)
	}
}

// 生命周期日志 JSONL 写入。
func TestLifecycleLog(t *testing.T) {
	dir := t.TempDir()
	logPath := dir + "/proxy-events.jsonl"
	prov := &fakeProvider{}
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.DirectMaxConcurrency = 0
	cfg.IPCapacityConcurrency = 1
	p := NewPool(cfg, prov, dir+"/proxy.json", logPath)
	defer p.Close()
	p.BeginRequest()
	p.ensureCapacity()
	p.EndRequest(1)
	time.Sleep(50 * time.Millisecond)
	p.mu.Lock()
	addr := p.ips[0].Addr
	p.mu.Unlock()
	p.RecordRisk(addr)
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("日志未写: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) < 2 {
		t.Fatalf("应记录 acquire 与 risk 两条事件，得到: %s", raw)
	}
	var first, ev map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatalf("首条日志不是 JSON: %v %s", err, lines[0])
	}
	if first["event"] != "acquire" || first["addr"] != addr {
		t.Fatalf("获取事件内容不对: %v", first)
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &ev); err != nil {
		t.Fatalf("日志不是 JSON: %v %s", err, raw)
	}
	if ev["event"] != "risk" || ev["addr"] != addr {
		t.Fatalf("日志内容不对: %v", ev)
	}
}

// 代理全失效时是否允许回退直连由 fallback_direct 决定。
func TestFallbackAllowed(t *testing.T) {
	p := newTestPool(t, DefaultConfig(), nil)
	if !p.FallbackAllowed() {
		t.Fatal("默认应允许回退直连")
	}
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.FallbackDirect = false
	p.ApplyConfig(cfg)
	if p.FallbackAllowed() {
		t.Fatal("fallback_direct=false 时不应允许回退")
	}
	if ip := p.PickForAccount("u-1"); ip != nil {
		t.Fatalf("无活跃 IP 应返回 nil，得到 %v", ip)
	}
}

// 账号分组：同账号多次选择返回同一 IP；不同组可不同。
func TestPickForAccountStable(t *testing.T) {
	p := newTestPool(t, DefaultConfig(), nil)
	p.mu.Lock()
	now := time.Now()
	p.ips = []*ProxyIP{
		{Addr: "a:1", State: "active", ExpiresAt: now.Add(time.Hour), Username: "u", Password: "p"},
		{Addr: "b:2", State: "active", ExpiresAt: now.Add(time.Hour), Username: "u", Password: "p"},
	}
	p.byAddr["a:1"] = p.ips[0]
	p.byAddr["b:2"] = p.ips[1]
	p.cfg.Enabled = true
	p.cfg.AccountsPerIP = 40
	p.mu.Unlock()
	first := p.PickForAccount("u-1")
	if first == nil {
		t.Fatal("应选中一个 IP")
	}
	for i := 0; i < 10; i++ {
		if got := p.PickForAccount("u-1"); got == nil || got.Addr != first.Addr {
			t.Fatalf("同账号应固定同一 IP: %v vs %v", got, first)
		}
	}
}
