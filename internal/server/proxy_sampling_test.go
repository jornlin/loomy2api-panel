package server

import (
	"github.com/misakano7545/loomy2api-panel/internal/upstream"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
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

func (noExitRouter) PickForAccount(string) *upstream.ProxyExit { return nil }
func (noExitRouter) FallbackAllowed() bool                     { return false }
func (noExitRouter) RecordSuccess(string, int64)               {}
func (noExitRouter) AddTokens(string, int64)                   {}
func (noExitRouter) RecordFailure(string, error)               {}
func (noExitRouter) RecordRisk(string)                         {}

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
