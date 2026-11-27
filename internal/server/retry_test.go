// retry_test.go 上游类错误的换号重试行为。
package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/misakano7545/loomy2api-panel/internal/config"
	"github.com/misakano7545/loomy2api-panel/internal/pool"
	"github.com/misakano7545/loomy2api-panel/internal/upstream"
	"github.com/misakano7545/loomy2api-panel/internal/usage"
)

// newRetryHandler 构造一个带 n 个可用账号的 handler（换号重试测试用）。
func newRetryHandler(t *testing.T, n int, upURL string, mutate func(*config.Config)) (*Handler, *pool.Pool) {
	t.Helper()
	cfg := config.Defaults()
	cfg.Upstream = upURL
	cfg.APIKeys = nil
	cfg.MaxRetries = 1
	cfg.BusyRetries = 3
	cfg.BusyRetryDelayMS = 0 // 测试里不等待
	cfg.BusyCooldownSeconds = 3
	cfg.LogRequests = false
	if mutate != nil {
		mutate(cfg)
	}

	p := pool.New("")
	p.SetOptions(pool.Options{
		Strategy: "weighted", PickTopN: 5,
		SoftRateBase: 600, SoftRateMax: 7200, NotFoundCool: 60, CooldownFallback: 300,
		BreakerThreshold: 5, BreakerBase: 60, BreakerMax: 1800,
		StickyTTL: 0, StickyMaxEntries: 100,
		BusyCool: float64(cfg.BusyCooldownSeconds), ModelUnavailableCool: 90,
	})
	expire := time.Now().Add(7 * 24 * time.Hour).Unix()
	bal := int64(1000)
	for i := 0; i < n; i++ {
		p.Add(&pool.Account{
			Name: "acc-" + string(rune('a'+i)), Enabled: true,
			Session: "sess-" + string(rune('a'+i)), ExpireAt: expire,
			Available: &bal,
		})
	}
	up := upstream.NewClient(upURL, "0.9.38", "", 5*time.Second)
	h := New(cfg, p, up, usage.New("", 1000))
	return h, p
}

// postChat 发一个非流式短请求，返回响应。
func postChat(t *testing.T, h *Handler) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":8}`))
	w := httptest.NewRecorder()
	h.Routes().ServeHTTP(w, req)
	return w
}

const okJSON = `{"id":"x","model":"m","choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`

// TestRetryOnUpstreamBusy 上游回全局繁忙 429 时必须换号重试，而不是直接失败。
func TestRetryOnUpstreamBusy(t *testing.T) {
	busy := `{"error":{"message":"模型服务当前繁忙，请稍候","type":"rate_limit_error","code":429}}`
	fs := newFakeUpstream(t, jsonHandler(429, busy), jsonHandler(200, okJSON))
	h, p := newRetryHandler(t, 4, fs.srv.URL, nil)

	w := postChat(t, h)
	if w.Code != http.StatusOK {
		t.Fatalf("状态码 %d，期望 200（换号后应成功）；body=%s", w.Code, w.Body.String())
	}
	if len(fs.seen) != 2 {
		t.Errorf("上游被调用 %d 次，期望 2 次（首次 429 → 换号成功）", len(fs.seen))
	}
	// 上游全局繁忙不能按账号故障长时间冷却。
	for _, a := range p.All() {
		if left, ok := a.Public()["cooldown_seconds_left"].(float64); ok && left > 10 {
			t.Errorf("%s 冷却 %.1fs，期望 ≤10s（不能把号池冻干）", a.Name, left)
		}
	}
}

// TestRetryOn502UsesBusyBudget 502 应该用上 busy_retries 的额外预算：
// max_retries=1 + busy_retries=3 → 最多 5 次尝试。
func TestRetryOn502UsesBusyBudget(t *testing.T) {
	fs := newFakeUpstream(t, jsonHandler(502, "bad gateway"))
	h, _ := newRetryHandler(t, 8, fs.srv.URL, nil)

	w := postChat(t, h)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("状态码 %d，期望 502", w.Code)
	}
	if len(fs.seen) != 5 {
		t.Errorf("上游被调用 %d 次，期望 5 次（1 次首次 + 1 max_retries + 3 busy_retries）", len(fs.seen))
	}
}

// TestClientErrorNoRetry 400 是客户端问题，换号也不会好，只打一次上游。
func TestClientErrorNoRetry(t *testing.T) {
	fs := newFakeUpstream(t, jsonHandler(400, `{"error":{"message":"bad request"}}`))
	h, _ := newRetryHandler(t, 8, fs.srv.URL, nil)

	w := postChat(t, h)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("状态码 %d，期望 400", w.Code)
	}
	if len(fs.seen) != 1 {
		t.Errorf("上游被调用 %d 次，期望 1 次（客户端错误不换号）", len(fs.seen))
	}
}

// TestRetryStopsWhenClientGone 客户端断开后不再继续换号。
func TestRetryStopsWhenClientGone(t *testing.T) {
	// 上游响应慢：给客户端 50ms 超时，网关不应在取消后仍打下一批上游。
	slow := func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
		w.WriteHeader(504)
	}
	fs := newFakeUpstream(t, slow)
	h, _ := newRetryHandler(t, 8, fs.srv.URL, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":8}`)).WithContext(ctx)
	w := httptest.NewRecorder()
	h.Routes().ServeHTTP(w, req)

	// 允许首次请求 + 取消后至多一次立即失败，不应跑满 5 个号。
	if len(fs.seen) > 3 {
		t.Errorf("客户端断开后仍调用了 %d 次上游，期望 ≤3", len(fs.seen))
	}
}
