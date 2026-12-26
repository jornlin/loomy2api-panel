package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeProvider 可控的测试 Provider。
type fakeProvider struct {
	mu       sync.Mutex
	n        int
	failAll  bool
	alive    map[string]bool
	checkErr error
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
	if f.checkErr != nil {
		return nil, f.checkErr
	}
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
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.validSec <= 0 {
		return nil, nil
	}
	out := make(map[string]int64, len(addrs))
	for _, a := range addrs {
		out[a] = f.validSec
	}
	return out, nil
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

// 优先走 IP：有在飞请求即需要 IP（低峰也取 1 个），无在飞请求才不取。
func TestNeededIPsPrefersProxy(t *testing.T) {
	prov := &fakeProvider{}
	cfg := DefaultConfig()
	cfg.Enabled = true
	p := newTestPool(t, cfg, prov)
	if n := p.neededIPs(); n != 0 {
		t.Fatalf("无在飞请求不应需要 IP，得到 %d", n)
	}
	p.BeginRequest()
	defer p.EndRequest(500_000)
	if n := p.neededIPs(); n != 1 {
		t.Fatalf("有在飞请求应至少需要 1 个 IP，得到 %d", n)
	}
}

// 并发全部由 IP 槽位承载：ceil(并发 / 单 IP 槽位)，受 MaxIPs 封顶（token 不参与扩容）。
func TestNeededIPsCoversConcurrency(t *testing.T) {
	prov := &fakeProvider{}
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.IPCapacityConcurrency = 18
	cfg.MaxIPs = 8
	p := newTestPool(t, cfg, prov)
	// 并发 47：47/18 → 3 个 IP
	for i := 0; i < 47; i++ {
		p.BeginRequest()
	}
	if n := p.neededIPs(); n != 3 {
		t.Fatalf("并发 47 应需 3 个 IP，得到 %d", n)
	}
	// 并发回落到 20：20/18 → 2 个 IP
	for i := 0; i < 27; i++ {
		p.EndRequest(0)
	}
	if n := p.neededIPs(); n != 2 {
		t.Fatalf("并发 20 应需 2 个 IP，得到 %d", n)
	}
	// 并发 1：1 个 IP
	for i := 0; i < 19; i++ {
		p.EndRequest(0)
	}
	if n := p.neededIPs(); n != 1 {
		t.Fatalf("并发 1 应需 1 个 IP，得到 %d", n)
	}
	// 并发归零：不需要 IP
	p.EndRequest(0)
	if n := p.neededIPs(); n != 0 {
		t.Fatalf("并发归零不应需要 IP，得到 %d", n)
	}
	// MaxIPs 封顶
	cfg.MaxIPs = 2
	p.ApplyConfig(cfg)
	for i := 0; i < 100; i++ {
		p.BeginRequest()
	}
	if n := p.neededIPs(); n != 2 {
		t.Fatalf("应受 MaxIPs=2 封顶，得到 %d", n)
	}
	for i := 0; i < 100; i++ {
		p.EndRequest(0)
	}
}

// ensureCapacity 在需要时拉取 IP；验活失败摘除；失败/风控只统计不摘除；TTL 用满不主动释放。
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
	// 取一个活跃 IP：风控只统计、不摘除（IP 在 TTL 生命周期内始终可用）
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
	if p.byAddr[addr].State != "active" {
		t.Fatalf("风控只统计不应摘除，状态 %s", p.byAddr[addr].State)
	}
	if p.byAddr[addr].RiskLocks != 1 {
		t.Fatalf("风控计数应为 1，得到 %d", p.byAddr[addr].RiskLocks)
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
	cfg.CheckIntervalSeconds = 0 // 关闭后台验活，避免干扰事件条数
	p := NewPool(cfg, prov, dir+"/proxy.json", logPath)
	defer p.Close()
	p.BeginRequest()
	p.ensureCapacity()
	p.EndRequest(1)
	time.Sleep(50 * time.Millisecond)
	p.mu.Lock()
	addr := p.ips[0].Addr
	p.ips[0].State = "invalid" // 只有不可用 IP 才能被人工释放
	p.mu.Unlock()
	p.ReleaseIP(addr)
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("日志未写: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) < 2 {
		t.Fatalf("应记录 acquire 与 release 两条事件，得到: %s", raw)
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
	if ev["event"] != "release" || ev["addr"] != addr {
		t.Fatalf("日志内容不对: %v", ev)
	}
}

// 代理全失效时是否允许回退直连：由 fallback_direct 与直连兜底并发上限决定；
// 未启用时始终允许回退。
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
	if ip, release := p.Acquire("u-1"); ip != nil {
		t.Fatalf("无活跃 IP 应返回 nil，得到 %v", ip)
	} else {
		release()
	}

	// fallback_direct=true + 直连兜底上限：直连并发 < 上限才允许
	cfg.FallbackDirect = true
	cfg.DirectMaxConcurrency = 2
	p.ApplyConfig(cfg)
	if !p.FallbackAllowed() {
		t.Fatal("直连并发 0 应允许兜底直连")
	}
	p.BeginRequest()
	p.BeginRequest()
	if p.FallbackAllowed() {
		t.Fatal("直连并发已达上限 2 不应允许回退")
	}
	// 占用一个 IP 槽位后，直连并发 = 2 - 1 = 1 < 2 → 允许
	p.mu.Lock()
	p.ips = []*ProxyIP{{Addr: "a:1", State: "active", ExpiresAt: time.Now().Add(time.Hour), Capacity: 2, InFlight: 1}}
	p.byAddr["a:1"] = p.ips[0]
	p.mu.Unlock()
	if !p.FallbackAllowed() {
		t.Fatal("扣除已占 IP 槽位后直连并发 1 < 2 应允许回退")
	}
	p.EndRequest(0)
	p.EndRequest(0)

	// 直连上限 0 = 不允许直连
	cfg.DirectMaxConcurrency = 0
	p.ApplyConfig(cfg)
	if p.FallbackAllowed() {
		t.Fatal("直连上限 0 不应允许回退")
	}
	// enabled=false 时即使 fallback_direct=false 也应允许直连（修正边界）。
	cfg.Enabled = false
	p.ApplyConfig(cfg)
	if !p.FallbackAllowed() {
		t.Fatal("代理池未启用时应允许直连")
	}
}

// 并发槽位池：每 IP 有 Capacity 个槽位，Acquire 选最少占用者，Release 归还；
// 槽位满返回 nil（回退直连）；不按账号绑定。
func TestAcquireSlotPool(t *testing.T) {
	p := newTestPool(t, DefaultConfig(), nil)
	p.mu.Lock()
	now := time.Now()
	p.ips = []*ProxyIP{
		{Addr: "a:1", State: "active", ExpiresAt: now.Add(time.Hour), Capacity: 2},
		{Addr: "b:2", State: "active", ExpiresAt: now.Add(time.Hour), Capacity: 2},
	}
	p.byAddr["a:1"] = p.ips[0]
	p.byAddr["b:2"] = p.ips[1]
	p.cfg.Enabled = true
	p.cfg.IPCapacityConcurrency = 2
	p.mu.Unlock()

	// 第 1 个：两个都空，轮询起点 0 → 选 a:1
	ip1, rel1 := p.Acquire("u-1")
	if ip1 == nil || ip1.Addr != "a:1" {
		t.Fatalf("首次应选 a:1，得到 %v", ip1)
	}
	// 第 2 个：b:2 占用更少 → 选 b:2（负载均衡）
	ip2, rel2 := p.Acquire("u-2")
	if ip2 == nil || ip2.Addr != "b:2" {
		t.Fatalf("应选占用更少的 b:2，得到 %v", ip2)
	}
	// 第 3 个：a 与 b 都 1/2 → 按 addr 选 a:1
	ip3, rel3 := p.Acquire("u-3")
	if ip3 == nil || ip3.Addr != "a:1" {
		t.Fatalf("应选 a:1，得到 %v", ip3)
	}
	// 第 4 个：b:2 占 1/2 → 选 b:2
	ip4, rel4 := p.Acquire("u-4")
	if ip4 == nil || ip4.Addr != "b:2" {
		t.Fatalf("应选 b:2，得到 %v", ip4)
	}
	// 第 5 个：两个都满（2/2）→ nil
	ip5, rel5 := p.Acquire("u-5")
	if ip5 != nil {
		t.Fatalf("槽位满应返回 nil，得到 %v", ip5)
	}
	rel5()
	// 归还一个 a:1 槽位 → 又能拿到 a:1
	rel1()
	ip6, rel6 := p.Acquire("u-6")
	if ip6 == nil || ip6.Addr != "a:1" {
		t.Fatalf("归还后应能再选到 a:1，得到 %v", ip6)
	}
	// release 幂等：重复调用不把 InFlight 减成负数
	rel1()
	p.mu.Lock()
	inflight := p.byAddr["a:1"].InFlight
	p.mu.Unlock()
	if inflight != 2 {
		t.Fatalf("a:1 InFlight 应为 2（3 占 - 1 归还 + 1 再占 - 重复归还忽略），得到 %d", inflight)
	}
	rel2()
	rel3()
	rel4()
	rel6()
	p.mu.Lock()
	for _, ip := range p.ips {
		if ip.InFlight != 0 {
			t.Errorf("%s 归还后 InFlight 应为 0，得到 %d", ip.Addr, ip.InFlight)
		}
	}
	p.mu.Unlock()
}

// 连续失败 / 风控不摘除 IP（只统计）。
func TestRecordFailureAndRiskDoNotRetire(t *testing.T) {
	p := newTestPool(t, DefaultConfig(), nil)
	p.mu.Lock()
	ip := &ProxyIP{Addr: "a:1", State: "active", ExpiresAt: time.Now().Add(time.Hour), Capacity: 2}
	p.ips = []*ProxyIP{ip}
	p.byAddr["a:1"] = ip
	p.cfg.Enabled = true
	p.mu.Unlock()
	for i := 0; i < 5; i++ {
		p.RecordFailure("a:1", context.DeadlineExceeded)
		p.RecordRisk("a:1")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if ip.State != "active" {
		t.Fatalf("失败/风控后 IP 应仍 active，得到 %s", ip.State)
	}
	if ip.Fail != 5 || ip.RiskLocks != 5 {
		t.Fatalf("统计应为 5/5，得到 %d/%d", ip.Fail, ip.RiskLocks)
	}
	if p.stats.TotalFail != 5 || p.stats.TotalRisk != 5 {
		t.Fatalf("总统计应为 5/5，得到 %d/%d", p.stats.TotalFail, p.stats.TotalRisk)
	}
}

// 人工释放：只能释放确实不可用的 IP（invalid / expired）；健康活跃 IP 不允许释放。
// ReleaseIP 后不再被 Acquire 选中；ReleaseAll 只释放不可用 IP。
func TestReleaseIP(t *testing.T) {
	p := newTestPool(t, DefaultConfig(), nil)
	p.mu.Lock()
	now := time.Now()
	p.ips = []*ProxyIP{
		{Addr: "a:1", State: "invalid", ExpiresAt: now.Add(time.Hour), Capacity: 1},
		{Addr: "b:2", State: "active", ExpiresAt: now.Add(time.Hour), Capacity: 1},
		{Addr: "c:3", State: "expired", ExpiresAt: now.Add(-time.Hour), Capacity: 1},
	}
	for _, x := range p.ips {
		p.byAddr[x.Addr] = x
	}
	p.cfg.Enabled = true
	p.cfg.IPCapacityConcurrency = 1
	p.mu.Unlock()

	// 健康活跃 IP 不允许释放
	if p.ReleaseIP("b:2") {
		t.Fatal("活跃且健康的 IP 不应允许释放")
	}
	if !p.ReleaseIP("a:1") {
		t.Fatal("ReleaseIP 应返回 true")
	}
	if p.ReleaseIP("a:1") {
		t.Fatal("重复释放应返回 false")
	}
	// 释放后 a:1 不再被选中，只剩 b:2 可用
	ip, rel := p.Acquire("u-1")
	if ip == nil || ip.Addr != "b:2" {
		t.Fatalf("释放 a:1 后应只选 b:2，得到 %v", ip)
	}
	rel()
	// 释放全部不可用 IP：只剩 c:3 可释放，b:2 保持 active
	if n := p.ReleaseAll(); n != 1 {
		t.Fatalf("ReleaseAll 应释放 1 个（c:3），得到 %d", n)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, x := range p.ips {
		want := map[string]string{"a:1": "released", "b:2": "active", "c:3": "released"}[x.Addr]
		if x.State != want {
			t.Errorf("%s 状态应为 %s，得到 %s", x.Addr, want, x.State)
		}
	}
}

// CheckNow 立即自测：更新 LastCheckAt/LastCheckOK，失败标 invalid 并记录；成功清空 LastError。
func TestCheckNowRecordsResult(t *testing.T) {
	prov := &fakeProvider{alive: map[string]bool{}}
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.CheckIntervalSeconds = 0
	p := newTestPool(t, cfg, prov)
	p.mu.Lock()
	now := time.Now()
	p.ips = []*ProxyIP{
		{Addr: "a:1", State: "active", ExpiresAt: now.Add(time.Hour), Capacity: 1},
		{Addr: "b:2", State: "active", ExpiresAt: now.Add(time.Hour), Capacity: 1, LastError: "old"},
	}
	p.byAddr["a:1"] = p.ips[0]
	p.byAddr["b:2"] = p.ips[1]
	p.mu.Unlock()

	// a:1 验活失败 → invalid + LastCheckOK=false
	prov.mu.Lock()
	prov.alive = map[string]bool{"b:2": true}
	prov.mu.Unlock()
	p.CheckNow("a:1")
	p.mu.Lock()
	a, b := p.byAddr["a:1"], p.byAddr["b:2"]
	if a.State != "invalid" || a.LastCheckOK || a.LastCheckAt.IsZero() {
		t.Fatalf("a:1 应标 invalid 且记录失败: %+v", a)
	}
	if !b.LastCheckAt.IsZero() {
		t.Fatalf("只自测 a:1 时不应更新 b:2 的自测时间: %+v", b)
	}
	p.mu.Unlock()

	// 全部自测：b:2 通过 → LastCheckOK=true，LastError 清空
	p.CheckNow("")
	p.mu.Lock()
	b = p.byAddr["b:2"]
	if !b.LastCheckOK || b.LastCheckAt.IsZero() || b.LastError != "" {
		t.Fatalf("b:2 应通过自测并清空 LastError: %+v", b)
	}
	p.mu.Unlock()
}

// RecordFailure 记录 LastError，RecordSuccess 清空。
func TestLastErrorTracking(t *testing.T) {
	p := newTestPool(t, DefaultConfig(), nil)
	p.mu.Lock()
	p.ips = []*ProxyIP{{Addr: "a:1", State: "active", ExpiresAt: time.Now().Add(time.Hour)}}
	p.byAddr["a:1"] = p.ips[0]
	p.mu.Unlock()
	p.RecordFailure("a:1", errors.New("upstream 502"))
	p.mu.Lock()
	if got := p.byAddr["a:1"].LastError; got != "upstream 502" {
		t.Fatalf("LastError = %q", got)
	}
	p.mu.Unlock()
	p.RecordSuccess("a:1", 10)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.byAddr["a:1"].LastError != "" {
		t.Fatalf("成功后应清空 LastError，得到 %q", p.byAddr["a:1"].LastError)
	}
}

// 旧状态文件里的 suspicious（连续失败/风控摘除）加载时恢复为 active（TTL 内继续可用），
// 重启后在飞槽位清零。
func TestLoadMigratesSuspiciousAndResetsInFlight(t *testing.T) {
	dir := t.TempDir()
	stateFp := dir + "/proxy.json"
	now := time.Now()
	sf := map[string]any{
		"ips": []map[string]any{
			{"addr": "a:1", "state": "suspicious", "expires_at": now.Add(time.Hour), "in_flight": 3},
			{"addr": "b:2", "state": "active", "expires_at": now.Add(-time.Hour), "in_flight": 1},
		},
	}
	raw, _ := json.Marshal(sf)
	if err := os.WriteFile(stateFp, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	p := NewPool(DefaultConfig(), nil, stateFp, "")
	defer p.Close()
	p.mu.Lock()
	defer p.mu.Unlock()
	if got := p.byAddr["a:1"]; got == nil || got.State != "active" {
		t.Fatalf("suspicious 应恢复 active，得到 %+v", got)
	}
	if got := p.byAddr["a:1"]; got != nil && got.InFlight != 0 {
		t.Fatalf("重启后 InFlight 应清零，得到 %d", got.InFlight)
	}
	if got := p.byAddr["b:2"]; got == nil || got.State != "active" {
		t.Fatalf("已过期的 active 加载后应保持 active（等 reapExpired 先验活确认），得到 %+v", got)
	}
}

// 到期先实际验活确认（以实测为准）：仍可用则刷新有效期继续用；不可用才标 expired。
func TestReapExpiredConfirmsByProbe(t *testing.T) {
	prov := &fakeProvider{alive: map[string]bool{"a:1": true}}
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.CheckIntervalSeconds = 0
	p := newTestPool(t, cfg, prov)
	now := time.Now()
	p.mu.Lock()
	p.ips = []*ProxyIP{
		{Addr: "a:1", State: "active", ExpiresAt: now.Add(-time.Minute), Capacity: 1},
		{Addr: "b:2", State: "active", ExpiresAt: now.Add(-time.Minute), Capacity: 1},
	}
	p.byAddr["a:1"] = p.ips[0]
	p.byAddr["b:2"] = p.ips[1]
	p.mu.Unlock()

	p.reapExpired()
	p.mu.Lock()
	defer p.mu.Unlock()
	a, b := p.byAddr["a:1"], p.byAddr["b:2"]
	if a.State != "active" || !a.ExpiresAt.After(time.Now()) {
		t.Fatalf("验活仍可用的到期 IP 应保持 active 并顺延有效期: %+v", a)
	}
	if b.State != "expired" {
		t.Fatalf("验活不可用的到期 IP 应标 expired: %+v", b)
	}
}

// 到期验活仍可用且供应商返回剩余有效期：用 getdpsvalidtime 刷新 ExpiresAt。
func TestReapExpiredRefreshesValidSeconds(t *testing.T) {
	prov := &fakeProvider{alive: map[string]bool{"a:1": true}, validSec: 1800}
	cfg := DefaultConfig()
	cfg.Enabled = true
	p := newTestPool(t, cfg, prov)
	now := time.Now()
	p.mu.Lock()
	p.ips = []*ProxyIP{{Addr: "a:1", State: "active", ExpiresAt: now.Add(-time.Minute), Capacity: 1}}
	p.byAddr["a:1"] = p.ips[0]
	p.mu.Unlock()
	p.reapExpired()
	p.mu.Lock()
	defer p.mu.Unlock()
	got := p.byAddr["a:1"]
	if got.State != "active" {
		t.Fatalf("应保持 active: %+v", got)
	}
	if d := time.Until(got.ExpiresAt); d < 29*time.Minute || d > 31*time.Minute {
		t.Fatalf("应按 ValidSeconds=1800 刷新有效期，实际剩余 %v", d)
	}
}

// 到期验活接口失败（无法确认）：顺延重试；超过宽限仍无法确认才标 expired。
func TestReapExpiredUnconfirmedGrace(t *testing.T) {
	prov := &fakeProvider{checkErr: errors.New("kuaidaili checkdpsvalid 失败 code=-51")}
	cfg := DefaultConfig()
	cfg.Enabled = true
	p := newTestPool(t, cfg, prov)
	now := time.Now()
	p.now = func() time.Time { return now }
	p.mu.Lock()
	p.ips = []*ProxyIP{{Addr: "a:1", State: "active", ExpiresAt: now.Add(-time.Minute), Capacity: 1}}
	p.byAddr["a:1"] = p.ips[0]
	p.mu.Unlock()

	p.reapExpired()
	p.mu.Lock()
	ip := p.byAddr["a:1"]
	if ip.State != "active" || !ip.ExpiresAt.After(now) {
		t.Fatalf("无法确认时应顺延重试而非直接摘除: %+v", ip)
	}
	p.mu.Unlock()

	// 宽限期内再次到期确认（仍失败）→ 继续顺延
	now = now.Add(expireRetryWindow + time.Second)
	p.reapExpired()
	p.mu.Lock()
	if p.byAddr["a:1"].State != "active" {
		t.Fatalf("宽限期内应保持 active: %+v", p.byAddr["a:1"])
	}
	p.mu.Unlock()

	// 超过宽限 → 标 expired
	now = now.Add(expireGraceWindow + time.Second)
	p.reapExpired()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.byAddr["a:1"].State != "expired" {
		t.Fatalf("超过宽限仍无法确认应标 expired: %+v", p.byAddr["a:1"])
	}
}

// 并发 Acquire/Release 槽位池：并发安全（配合 -race），结束后槽位全部归还。
func TestAcquireReleaseConcurrent(t *testing.T) {
	p := newTestPool(t, DefaultConfig(), nil)
	p.mu.Lock()
	now := time.Now()
	p.ips = []*ProxyIP{
		{Addr: "a:1", State: "active", ExpiresAt: now.Add(time.Hour), Capacity: 2},
		{Addr: "b:2", State: "active", ExpiresAt: now.Add(time.Hour), Capacity: 2},
	}
	p.byAddr["a:1"] = p.ips[0]
	p.byAddr["b:2"] = p.ips[1]
	p.cfg.Enabled = true
	p.cfg.IPCapacityConcurrency = 2
	p.mu.Unlock()

	var wg sync.WaitGroup
	var ok int64
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ip, rel := p.Acquire("u-" + itoa(i))
			if ip != nil {
				atomic.AddInt64(&ok, 1)
				time.Sleep(time.Millisecond)
				rel()
				rel() // 幂等
			}
		}(i)
	}
	wg.Wait()
	if ok == 0 {
		t.Fatal("应至少成功占用一次槽位")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, ip := range p.ips {
		if ip.InFlight != 0 {
			t.Errorf("%s 并发归还后 InFlight 应为 0，得到 %d", ip.Addr, ip.InFlight)
		}
		if len(ip.InFlightAccounts) != 0 {
			t.Errorf("%s 并发归还后 InFlightAccounts 应为空，得到 %v", ip.Addr, ip.InFlightAccounts)
		}
	}
}

// authProvider 实现 ProxyAuth 的测试 Provider（模拟快代理重启后补凭据）。
type authProvider struct {
	fakeProvider
	user, pass string
}

func (a *authProvider) ProxyAuth(ctx context.Context) (string, string) { return a.user, a.pass }

// 代理鉴权凭据持久化到 proxy.json（重启后仍可用）；Snapshot 不回显凭据。
func TestProxyCredentialsPersistedAndHiddenInSnapshot(t *testing.T) {
	dir := t.TempDir()
	stateFp := dir + "/proxy.json"
	cfg := DefaultConfig()
	cfg.Enabled = true
	p := NewPool(cfg, &fakeProvider{}, stateFp, "")
	p.mu.Lock()
	now := time.Now()
	ip := &ProxyIP{Addr: "a:1", State: "active", ExpiresAt: now.Add(time.Hour), Capacity: 15,
		Username: "kuai-user", Password: "kuai-pass"}
	p.ips = []*ProxyIP{ip}
	p.byAddr["a:1"] = ip
	p.mu.Unlock()
	p.save()
	p.Close()

	// 重新加载：凭据应还在
	p2 := NewPool(cfg, &fakeProvider{}, stateFp, "")
	defer p2.Close()
	p2.mu.Lock()
	got := p2.byAddr["a:1"]
	p2.mu.Unlock()
	if got == nil || got.Username != "kuai-user" || got.Password != "kuai-pass" {
		t.Fatalf("重启后凭据丢失: %+v", got)
	}
	// Snapshot 不回显凭据
	snap := p2.Snapshot()
	ips := snap["ips"].([]*ProxyIP)
	if len(ips) != 1 || ips[0].Username != "" || ips[0].Password != "" {
		t.Fatalf("Snapshot 不应回显凭据: %+v", ips)
	}
}

// 旧 proxy.json 没有持久化凭据：NewPool 加载后从 Provider 补齐（避免 407）。
func TestFillMissingProxyAuthOnLoad(t *testing.T) {
	dir := t.TempDir()
	stateFp := dir + "/proxy.json"
	now := time.Now()
	raw, _ := json.Marshal(map[string]any{
		"ips": []map[string]any{{"addr": "a:1", "state": "active", "expires_at": now.Add(time.Hour)}},
	})
	if err := os.WriteFile(stateFp, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	prov := &authProvider{user: "u-fill", pass: "p-fill"}
	cfg := DefaultConfig()
	cfg.Enabled = true
	p := NewPool(cfg, prov, stateFp, "")
	defer p.Close()
	p.mu.Lock()
	got := p.byAddr["a:1"]
	p.mu.Unlock()
	if got == nil || got.Username != "u-fill" || got.Password != "p-fill" {
		t.Fatalf("应从 Provider 补齐凭据，得到 %+v", got)
	}
}
