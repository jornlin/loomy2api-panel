package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/misakano7545/loomy2api-panel/internal/upstream"
	"github.com/misakano7545/loomy2api-panel/internal/usage"
)

// fakeLoadReporter 记录 Begin/End 调用次数。
type fakeLoadReporter struct {
	mu     sync.Mutex
	begin  int
	end    int
	tokens int64
}

func (f *fakeLoadReporter) BeginRequest() {
	f.mu.Lock()
	f.begin++
	f.mu.Unlock()
}
func (f *fakeLoadReporter) EndRequest(tokens int64) {
	f.mu.Lock()
	f.end++
	f.tokens += tokens
	f.mu.Unlock()
}

// TestProxyLoadSamplingOnlyGatewayPaths 采样只在会打上游的网关端点生效；
// /v1/models、/healthz 等只读端点不应触发 BeginRequest（否则面板轮询会虚增并发）。
func TestProxyLoadSamplingOnlyGatewayPaths(t *testing.T) {
	fs := newFakeUpstream(t, jsonHandler(200,
		`{"id":"x","choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],"usage":{}}`))
	h, _, _ := newTestHandler(t, fs.srv.URL, nil)
	rep := &fakeLoadReporter{}
	h.SetProxyPool(rep)

	// 网关端点：/v1/chat/completions → 采样一次。
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"messages":[{"role":"user","content":"hi"}],"max_tokens":10}`))
	w := httptest.NewRecorder()
	h.Routes().ServeHTTP(w, req)
	if rep.begin != 1 || rep.end != 1 {
		t.Fatalf("chat 应采样 1 次: begin=%d end=%d", rep.begin, rep.end)
	}

	// 只读端点：/v1/models → 不采样（不会打上游对话）。
	req = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	w = httptest.NewRecorder()
	h.Routes().ServeHTTP(w, req)
	if rep.begin != 1 {
		t.Fatalf("/v1/models 不应触发采样: begin=%d", rep.begin)
	}
}

// TestProxyLoadSamplingNotForUnknownPaths /v1/ 未匹配路径不采样。
func TestProxyLoadSamplingNotForUnknownPaths(t *testing.T) {
	fs := newFakeUpstream(t, jsonHandler(200, `{}`))
	h, _, _ := newTestHandler(t, fs.srv.URL, nil)
	rep := &fakeLoadReporter{}
	h.SetProxyPool(rep)

	w := httptest.NewRecorder()
	h.Routes().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/nope", nil))
	if rep.begin != 0 {
		t.Fatalf("未知路径不应触发采样: begin=%d", rep.begin)
	}
}

// TestProxyLoadSamplingCarriesUsageTokens 成功请求的 usage token 应传到 EndRequest。
func TestProxyLoadSamplingCarriesUsageTokens(t *testing.T) {
	fs := newFakeUpstream(t, jsonHandler(200,
		`{"id":"x","choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":120,"completion_tokens":30}}`))
	h, _, _ := newTestHandler(t, fs.srv.URL, nil)
	rep := &fakeLoadReporter{}
	h.SetProxyPool(rep)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"messages":[{"role":"user","content":"hi"}],"max_tokens":10}`))
	w := httptest.NewRecorder()
	h.Routes().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("状态码 %d: %s", w.Code, w.Body.String())
	}
	rep.mu.Lock()
	got := rep.tokens
	rep.mu.Unlock()
	if got != 150 {
		t.Fatalf("EndRequest tokens = %d，期望 150（prompt 120 + completion 30）", got)
	}
}

// noExitRouter 模拟代理池启用且不允许回退、当前无可用 IP。
type noExitRouter struct{}

func (noExitRouter) Acquire(string) (*upstream.ProxyExit, func()) { return nil, func() {} }
func (noExitRouter) FallbackAllowed() bool                        { return false }
func (noExitRouter) RecordSuccess(string, int64)                  {}
func (noExitRouter) AddTokens(string, int64)                      {}
func (noExitRouter) RecordFailure(string, error)                  {}
func (noExitRouter) RecordRisk(string)                            {}

// TestNoProxyExitReturns503WithoutPenalizingAccount 代理池无可用 IP 且不回退：
// 返回 503、不罚账号（不冷却/不计失败），不白打上游。
func TestNoProxyExitReturns503WithoutPenalizingAccount(t *testing.T) {
	fs := newFakeUpstream(t, jsonHandler(200, okJSON))
	h, p, _ := newTestHandler(t, fs.srv.URL, nil)
	h.Upstream.SetProxyRouter(noExitRouter{})

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"messages":[{"role":"user","content":"hi"}],"max_tokens":10}`))
	w := httptest.NewRecorder()
	h.Routes().ServeHTTP(w, req)

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("状态码 %d，期望 503（body=%s）", w.Code, w.Body.String())
	}
	if len(fs.seen) != 0 {
		t.Errorf("无可用出口不应打到上游，实际 %d 次", len(fs.seen))
	}
	for _, a := range p.All() {
		if a.InCooldown() || a.InBreaker() {
			t.Errorf("账号不应被罚冷却/熔断: cooldown=%v breaker=%v", a.InCooldown(), a.InBreaker())
		}
	}
}

// slotRouter 固定返回一个出口，记录槽位占用/归还与 token 统计（验证 record.Proxy 归属）。
type slotRouter struct {
	mu       sync.Mutex
	exit     *upstream.ProxyExit
	acquired int
	released int
	tokens   int64
}

func (r *slotRouter) Acquire(string) (*upstream.ProxyExit, func()) {
	r.mu.Lock()
	r.acquired++
	exit := r.exit
	r.mu.Unlock()
	var once sync.Once
	return exit, func() { once.Do(func() { r.mu.Lock(); r.released++; r.mu.Unlock() }) }
}
func (r *slotRouter) FallbackAllowed() bool       { return true }
func (r *slotRouter) RecordSuccess(string, int64) {}
func (r *slotRouter) AddTokens(_ string, n int64) { r.mu.Lock(); r.tokens += n; r.mu.Unlock() }
func (r *slotRouter) RecordFailure(string, error) {}
func (r *slotRouter) RecordRisk(string)           {}

// TestProxySlotUsageAttributedToActualExit 请求经代理池槽位出站：usage.Record.Proxy 记录
// 实际出口地址、token 按该地址补记、请求结束归还槽位。
func TestProxySlotUsageAttributedToActualExit(t *testing.T) {
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 回包 model 与请求一致（避免触发 strict_model_match 回落丢弃）。
		raw, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(raw, &req)
		model, _ := req["model"].(string)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "x", "model": model,
			"choices": []any{map[string]any{"message": map[string]any{"content": "ok"}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 1, "completion_tokens": 1},
		})
	}))
	defer proxySrv.Close()
	addr := strings.TrimPrefix(proxySrv.URL, "http://")

	h, _, ledger := newTestHandler(t, "http://upstream.invalid", nil)
	router := &slotRouter{exit: &upstream.ProxyExit{Addr: addr}}
	h.Upstream.SetProxyRouter(router)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"messages":[{"role":"user","content":"hi"}],"max_tokens":10}`))
	w := httptest.NewRecorder()
	h.Routes().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("状态码 %d: %s", w.Code, w.Body.String())
	}
	recs := ledger.Recent(10, usage.RecordFilter{})
	if len(recs) != 1 {
		t.Fatalf("应有 1 条台账记录，得到 %d", len(recs))
	}
	if recs[0].Proxy != addr {
		t.Errorf("usage.Record.Proxy = %q，期望 %q", recs[0].Proxy, addr)
	}
	router.mu.Lock()
	acq, rel, tok := router.acquired, router.released, router.tokens
	router.mu.Unlock()
	if acq != 1 || rel != 1 {
		t.Errorf("槽位应占 1 归 1: acquired=%d released=%d", acq, rel)
	}
	if tok != 2 { // okJSON: prompt 1 + completion 1
		t.Errorf("token 应记到实际出口 2，得到 %d", tok)
	}
}
