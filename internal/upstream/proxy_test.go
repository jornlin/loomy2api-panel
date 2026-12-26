package upstream

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeRouter 可控的 ProxyRouter：Acquire 固定返回 exit，FallbackAllowed 可设。
type fakeRouter struct {
	mu       sync.Mutex
	exit     *ProxyExit
	fallback bool
	acquired int
	released int
	success  []string
	failure  []string
	risk     []string
	tokens   int64
}

func (f *fakeRouter) Acquire(uid string) (*ProxyExit, func()) {
	f.mu.Lock()
	exit := f.exit
	if exit != nil {
		f.acquired++
	}
	f.mu.Unlock()
	if exit == nil {
		return nil, func() {}
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			f.mu.Lock()
			f.released++
			f.mu.Unlock()
		})
	}
	return exit, release
}
func (f *fakeRouter) FallbackAllowed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fallback
}
func (f *fakeRouter) RecordSuccess(addr string, tokens int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.success = append(f.success, addr)
	f.tokens += tokens
}
func (f *fakeRouter) AddTokens(addr string, tokens int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokens += tokens
}
func (f *fakeRouter) RecordFailure(addr string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failure = append(f.failure, addr)
}
func (f *fakeRouter) RecordRisk(addr string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.risk = append(f.risk, addr)
}

// TestClientForNoRouter 未注入 router：直连（返回默认 HTTP client，代理地址为空）。
func TestClientForNoRouter(t *testing.T) {
	c := NewClient("https://example.com/api/v1", "2.0.0", "", 5*time.Second)
	cl, lease := c.clientFor("sess-1")
	if cl != c.HTTP || lease != nil {
		t.Fatalf("无 router 应直连: cl=%v lease=%v", cl, lease)
	}
}

// TestClientForRoutesThroughProxy router 返回出口 → 用该出口的代理 client（地址非空）。
func TestClientForRoutesThroughProxy(t *testing.T) {
	c := NewClient("https://example.com/api/v1", "2.0.0", "", 5*time.Second)
	c.SetAccountResolver(func(s string) string {
		if s == "sess-1" {
			return "loomy-0001"
		}
		return ""
	})
	r := &fakeRouter{exit: &ProxyExit{Addr: "10.0.0.1:8080"}, fallback: true}
	c.SetProxyRouter(r)

	cl, lease := c.clientFor("sess-1")
	if cl == nil || cl == c.HTTP {
		t.Fatalf("应返回代理 client（独立于默认 HTTP client）")
	}
	if lease.Addr() != "10.0.0.1:8080" {
		t.Fatalf("addr = %q", lease.Addr())
	}
	// 同一出口的第二次调用应命中缓存（同一 client 指针）。
	if cl2, _ := c.clientFor("sess-1"); cl2 != cl {
		t.Fatalf("同一出口应复用缓存的 client")
	}
	// 归还槽位：release 幂等（只计一次）
	lease.Release()
	lease.Release()
	r.mu.Lock()
	if r.acquired != 2 || r.released != 1 {
		t.Fatalf("槽位占用/归还计数不对: acquired=%d released=%d", r.acquired, r.released)
	}
	r.mu.Unlock()
}

// TestClientForFallbackDenied 无可用出口且不允许回退 → nil client（调用方报 503）。
func TestClientForFallbackDenied(t *testing.T) {
	c := NewClient("https://example.com/api/v1", "2.0.0", "", 5*time.Second)
	c.SetProxyRouter(&fakeRouter{exit: nil, fallback: false})
	cl, lease := c.clientFor("sess-1")
	if cl != nil || lease != nil {
		t.Fatalf("不允许回退时应返回 nil client: cl=%v lease=%v", cl, lease)
	}
}

// TestClientForFallbackAllowed 无可用出口且允许回退 → 直连。
func TestClientForFallbackAllowed(t *testing.T) {
	c := NewClient("https://example.com/api/v1", "2.0.0", "", 5*time.Second)
	c.SetProxyRouter(&fakeRouter{exit: nil, fallback: true})
	cl, lease := c.clientFor("sess-1")
	if cl != c.HTTP || lease != nil {
		t.Fatalf("允许回退应直连: cl=%v lease=%v", cl, lease)
	}
}

// TestClientForAccountProxyOverride 账号级手填出口优先于代理池。
func TestClientForAccountProxyOverride(t *testing.T) {
	c := NewClient("https://example.com/api/v1", "2.0.0", "", 5*time.Second)
	c.SetAccountResolver(func(s string) string { return "loomy-0001" })
	c.SetAccountProxyLookup(func(uid string) string { return "http://127.0.0.1:7890" })
	r := &fakeRouter{exit: &ProxyExit{Addr: "10.0.0.1:8080"}, fallback: true}
	c.SetProxyRouter(r)

	cl, lease := c.clientFor("sess-1")
	if cl == nil || lease.Addr() != "http://127.0.0.1:7890" {
		t.Fatalf("账号级 proxy 应优先: addr=%q", lease.Addr())
	}
	// 账号级出口不占池槽位（Acquire 不应被调用）
	r.mu.Lock()
	if r.acquired != 0 {
		t.Fatalf("账号级 proxy 不应占用池槽位: acquired=%d", r.acquired)
	}
	r.mu.Unlock()
}

// TestDoNoProxyExit 代理池启用 + 不回退 + 无出口：Do 返回 ErrNoProxyExit。
func TestDoNoProxyExit(t *testing.T) {
	c := NewClient("https://example.com/api/v1", "2.0.0", "", 5*time.Second)
	c.SetProxyRouter(&fakeRouter{exit: nil, fallback: false})
	_, err := c.Do(context.Background(), http.MethodGet, "models", "sess-1", nil, nil)
	if !errors.Is(err, ErrNoProxyExit) {
		t.Fatalf("应返回 ErrNoProxyExit，实际 %v", err)
	}
}

// TestRecordExitSemantics 记账口径：2xx→success；5xx→failure；401/403→risk；
// 429（繁忙）→不记账；4xx→不记账。
func TestRecordExitSemantics(t *testing.T) {
	cases := []struct {
		status  int
		success int
		failure int
		risk    int
	}{
		{200, 1, 0, 0},
		{500, 0, 1, 0},
		{502, 0, 1, 0},
		{401, 0, 0, 1},
		{403, 0, 0, 1},
		{429, 0, 0, 0}, // 上游繁忙：provider 全局拥塞，不罚出口
		{400, 0, 0, 0},
		{404, 0, 0, 0},
	}
	for _, tc := range cases {
		r := &fakeRouter{exit: &ProxyExit{Addr: "10.0.0.1:8080"}, fallback: true}
		c := NewClient("https://example.com/api/v1", "2.0.0", "", 5*time.Second)
		c.SetProxyRouter(r)
		c.recordExit("10.0.0.1:8080", tc.status, nil)
		r.mu.Lock()
		got := [3]int{len(r.success), len(r.failure), len(r.risk)}
		r.mu.Unlock()
		want := [3]int{tc.success, tc.failure, tc.risk}
		if got != want {
			t.Errorf("status %d: 记账 = success/fail/risk %v，期望 %v", tc.status, got, want)
		}
	}
}

// TestRecordExitTransportError 传输错误 → RecordFailure。
func TestRecordExitTransportError(t *testing.T) {
	r := &fakeRouter{}
	c := NewClient("https://example.com/api/v1", "2.0.0", "", 5*time.Second)
	c.SetProxyRouter(r)
	c.recordExit("10.0.0.1:8080", 0, errors.New("dial tcp: i/o timeout"))
	if len(r.failure) != 1 {
		t.Fatalf("传输错误应记 failure，实际 %v", r.failure)
	}
}

// TestDoSuccessRecordsExit 经代理走真实 HTTP（假代理 + 假上游）：2xx 记 success。
func TestDoSuccessRecordsExit(t *testing.T) {
	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"id":"m1"}]}`))
	}))
	defer upSrv.Close()
	// 假 HTTP 代理：回 200 OK（证明请求确实经代理到达）。
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"via-proxy"}]}`))
	}))
	defer proxySrv.Close()

	c := NewClient(upSrv.URL+"/api/v1", "2.0.0", "", 5*time.Second)
	r := &fakeRouter{exit: &ProxyExit{Addr: strings.TrimPrefix(proxySrv.URL, "http://")}, fallback: true}
	c.SetProxyRouter(r)
	if _, err := c.Do(context.Background(), http.MethodGet, "models", "sess-1", nil, nil); err != nil {
		t.Fatalf("Do 失败: %v", err)
	}
	if len(r.success) != 1 {
		t.Fatalf("经代理成功应记 1 次 success，实际 %v", r.success)
	}
	// 非流式 200：读完响应体即归还槽位
	r.mu.Lock()
	if r.acquired != 1 || r.released != 1 {
		t.Fatalf("非流式读完应归还槽位: acquired=%d released=%d", r.acquired, r.released)
	}
	r.mu.Unlock()
}

// TestNoteProxySuccessAddsTokensOnly 按实际出口地址补记 token 不重复计 Requests/Success。
func TestNoteProxySuccessAddsTokensOnly(t *testing.T) {
	r := &fakeRouter{exit: &ProxyExit{Addr: "10.0.0.1:8080"}, fallback: true}
	c := NewClient("https://example.com/api/v1", "2.0.0", "", 5*time.Second)
	c.SetProxyRouter(r)

	c.recordExit("10.0.0.1:8080", 200, nil) // Do 记录的 1 次成功
	c.NoteProxySuccessAddr("10.0.0.1:8080", 1234)

	r.mu.Lock()
	successCount := len(r.success)
	tokens := r.tokens
	r.mu.Unlock()
	if successCount != 1 {
		t.Fatalf("补 token 不应再记一次 success，实际 %d 次", successCount)
	}
	if tokens != 1234 {
		t.Fatalf("tokens = %d，期望 1234", tokens)
	}
}

// TestAddTokensNoRouter 无 router / 空地址时 NoteProxySuccessAddr 直接 no-op，不 panic。
func TestAddTokensNoRouter(t *testing.T) {
	c := NewClient("https://example.com/api/v1", "2.0.0", "", 5*time.Second)
	c.NoteProxySuccessAddr("10.0.0.1:8080", 100) // nil router
	c.SetProxyRouter(&fakeRouter{exit: nil, fallback: true})
	c.NoteProxySuccessAddr("", 100) // 空地址
}

// TestGlobalProxyWired 全局 config.proxy 真正设到 transport.Proxy（以前只存字段没生效）。
func TestGlobalProxyWired(t *testing.T) {
	c := NewClient("https://example.com/api/v1", "2.0.0", "http://127.0.0.1:7890", 5*time.Second)
	tr, ok := c.HTTP.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("HTTP.Transport 类型不对: %T", c.HTTP.Transport)
	}
	if tr.Proxy == nil {
		t.Fatal("全局 proxy 应设置到 transport.Proxy")
	}
	req, _ := http.NewRequest(http.MethodGet, "https://example.com/api/v1/models", nil)
	u, err := tr.Proxy(req)
	if err != nil || u == nil || u.Host != "127.0.0.1:7890" {
		t.Fatalf("proxy URL = %v err=%v", u, err)
	}
	// 空 proxy 保持 nil（直连，避免拖慢默认路径）。
	c2 := NewClient("https://example.com/api/v1", "2.0.0", "", 5*time.Second)
	if tr2, ok := c2.HTTP.Transport.(*http.Transport); ok && tr2.Proxy != nil {
		t.Error("空 proxy 不应设置 transport.Proxy")
	}
	// 非法 URL 忽略，不 panic 不设。
	c3 := NewClient("https://example.com/api/v1", "2.0.0", "://bad", 5*time.Second)
	if tr3, ok := c3.HTTP.Transport.(*http.Transport); ok && tr3.Proxy != nil {
		t.Error("非法 proxy 不应设置 transport.Proxy")
	}
}

// TestEvictProxyClientReclaimsCache 出口摘除后连接池缓存被回收（key 为 addr|user|pass）。
func TestEvictProxyClientReclaimsCache(t *testing.T) {
	c := NewClient("https://example.com/api/v1", "2.0.0", "", 5*time.Second)
	c.SetProxyRouter(&fakeRouter{exit: &ProxyExit{Addr: "10.0.0.1:8080", Username: "u", Password: "p"}, fallback: true})

	cl1, lease1 := c.clientFor("sess-1")
	if cl1 == nil || lease1.Addr() != "10.0.0.1:8080" {
		t.Fatalf("应走代理: cl=%v addr=%q", cl1, lease1.Addr())
	}
	lease1.Release()
	// 摘除该出口：缓存应被回收，下次调用拿到新的 client 实例。
	c.EvictProxyClient("10.0.0.1:8080")
	cl2, lease2 := c.clientFor("sess-1")
	if cl2 == cl1 {
		t.Fatal("摘除后应重建 client（缓存已回收）")
	}
	lease2.Release()
}

// TestDoStreamingLeaseReleasedOnBodyClose 流式响应：槽位在 body Close 时归还（不是 Do 返回时）。
func TestDoStreamingLeaseReleasedOnBodyClose(t *testing.T) {
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[]}\n\n"))
	}))
	defer proxySrv.Close()
	c := NewClient("http://upstream.invalid/api/v1", "2.0.0", "", 5*time.Second)
	r := &fakeRouter{exit: &ProxyExit{Addr: strings.TrimPrefix(proxySrv.URL, "http://")}, fallback: true}
	c.SetProxyRouter(r)

	resp, err := c.Do(context.Background(), http.MethodPost, "chat/completions", "sess-1", map[string]any{"stream": true}, nil)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	r.mu.Lock()
	if r.acquired != 1 || r.released != 0 {
		t.Fatalf("流式请求在 body Close 前不应归还: acquired=%d released=%d", r.acquired, r.released)
	}
	r.mu.Unlock()
	_ = resp.Body.Close()
	r.mu.Lock()
	if r.released != 1 {
		t.Fatalf("body Close 应归还槽位: released=%d", r.released)
	}
	r.mu.Unlock()
}

// TestDoErrorReleasesLease 连接失败（无法连接代理）时立即归还槽位。
func TestDoErrorReleasesLease(t *testing.T) {
	c := NewClient("http://upstream.invalid/api/v1", "2.0.0", "", 2*time.Second)
	r := &fakeRouter{exit: &ProxyExit{Addr: "127.0.0.1:1"}, fallback: true} // 不可达代理
	c.SetProxyRouter(r)
	if _, err := c.Do(context.Background(), http.MethodGet, "models", "sess-1", nil, nil); err == nil {
		t.Fatal("应返回连接错误")
	}
	r.mu.Lock()
	if r.acquired != 1 || r.released != 1 {
		t.Fatalf("连接失败应归还槽位: acquired=%d released=%d", r.acquired, r.released)
	}
	r.mu.Unlock()
}

// TestRecordExitAfterEnvelopeRejudge 200+业务错误信封（如会话失效 100002）改判 502 后
// 按 502 记账（RecordFailure），不能记成出口成功。
func TestRecordExitAfterEnvelopeRejudge(t *testing.T) {
	// 假代理返回 HTTP 200 + 业务错误信封（code 非零、无 choices）。
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":"100002","desc":"会话失效"}`))
	}))
	defer proxySrv.Close()

	c := NewClient("http://upstream.invalid/api/v1", "2.0.0", "", 5*time.Second)
	r := &fakeRouter{exit: &ProxyExit{Addr: strings.TrimPrefix(proxySrv.URL, "http://")}, fallback: true}
	c.SetProxyRouter(r)
	resp, err := c.Do(context.Background(), http.MethodGet, "models", "sess-1", nil, nil)
	if err != nil {
		t.Fatalf("Do 失败: %v", err)
	}
	if resp.Status != http.StatusBadGateway {
		t.Fatalf("200+错误信封应改判 502，实际 %d", resp.Status)
	}
	if len(r.success) != 0 {
		t.Errorf("错误信封不能记出口成功，success=%v", r.success)
	}
	if len(r.failure) != 1 {
		t.Errorf("改判 502 应记 1 次 failure，实际 %v", r.failure)
	}
}

// TestRecordExitIgnoresCallerCanceled 调用方取消（context.Canceled，499）不是出口故障，
// 不记 RecordFailure（否则客户端超时会把 IP 的失败数刷高）。
func TestRecordExitIgnoresCallerCanceled(t *testing.T) {
	r := &fakeRouter{}
	c := NewClient("https://example.com/api/v1", "2.0.0", "", 5*time.Second)
	c.SetProxyRouter(r)
	c.recordExit("10.0.0.1:8080", 0, context.Canceled)
	if len(r.failure) != 0 {
		t.Fatalf("context.Canceled 不应记 failure，实际 %v", r.failure)
	}
	// 真实传输错误仍然记
	c.recordExit("10.0.0.1:8080", 0, errors.New("dial tcp: i/o timeout"))
	if len(r.failure) != 1 {
		t.Fatalf("真实传输错误应记 1 次 failure，实际 %v", r.failure)
	}
}
