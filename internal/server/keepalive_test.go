package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/misakano7545/loomy2api-panel/internal/config"
	"github.com/misakano7545/loomy2api-panel/internal/usage"
)

// TestAggregatedEarlyKeepaliveBeforeFirstFrame 非流式聚合请求：上游首帧迟到时，
// 必须先在早保活阈值处写出 200 头 + 空白保活（防止调用方 30s/60s 超时断开），
// 首帧到达后仍要交付完整的 JSON 响应。
func TestAggregatedEarlyKeepaliveBeforeFirstFrame(t *testing.T) {
	slow := func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(1200 * time.Millisecond)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		_, _ = io.WriteString(w, `data: {"id":"c1","model":"m","choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`+"\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}
	fs := newFakeUpstream(t, slow)
	h, _, _ := newTestHandler(t, fs.srv.URL, nil)
	h.Cfg.KeepaliveEarlySeconds = 1

	// max_tokens >= keepalive_min_tokens(1500) 走 chatAggregated。
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":2000}`))
	w := httptest.NewRecorder()
	started := time.Now()
	h.Routes().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("状态码 %d，期望 200（body: %s）", w.Code, w.Body.String())
	}
	if time.Since(started) < 1100*time.Millisecond {
		t.Fatalf("测试上游本应睡 1.2s，实际只用了 %s", time.Since(started))
	}
	// 早保活会先写前导空白（JSON 合法），解析时要先 TrimSpace。
	var obj map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(w.Body.String())), &obj); err != nil {
		t.Fatalf("响应体不是合法 JSON: %v (%q)", err, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "hi") {
		t.Errorf("聚合内容缺失: %s", w.Body.String())
	}
}

// TestAggregatedEarlyKeepaliveThenFailureWritesErrorBody 早保活已经把 200 头发出后
// 上游仍全部失败：沿用既有约定，在 200 body 里写错误对象（不再改状态码）。
func TestAggregatedEarlyKeepaliveThenFailureWritesErrorBody(t *testing.T) {
	busy := `{"error":{"message":"模型服务当前繁忙，请稍候","type":"rate_limit_error","code":429}}`
	fs := newFakeUpstream(t, jsonHandler(429, busy))
	h, _ := newRetryHandler(t, 2, fs.srv.URL, func(c *config.Config) {
		c.KeepaliveEarlySeconds = 1
		c.MaxRetries = 0
		c.BusyRetries = 2
		c.BusyRetryDelayMS = 1000 // 退避把总耗时拉到早保活阈值之后
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":2000}`))
	w := httptest.NewRecorder()
	h.Routes().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("早保活已发 200 头，状态码应保持 200，实际 %d（body: %s）", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"error"`) {
		t.Errorf("200 body 里应写错误对象: %s", w.Body.String())
	}
}

// TestCallerCancelRecordedAs499 调用方自己断开（客户端超时）时，台账记 499
// 「调用方已断开」，而不是记成上游 502。
func TestCallerCancelRecordedAs499(t *testing.T) {
	slow := func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = io.WriteString(w, okJSON)
	}
	fs := newFakeUpstream(t, slow)
	h, _, ledger := newTestHandler(t, fs.srv.URL, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":8}`)).WithContext(ctx)
	w := httptest.NewRecorder()
	h.Routes().ServeHTTP(w, req)

	recs := ledger.Recent(10, usage.RecordFilter{})
	if len(recs) != 1 {
		t.Fatalf("应有 1 条失败记录，实际 %d: %+v", len(recs), recs)
	}
	if recs[0].Status != 499 {
		t.Fatalf("调用方取消应记 499，实际 %d（error: %s）", recs[0].Status, recs[0].Error)
	}
	if !strings.Contains(recs[0].Error, "调用方已断开") {
		t.Errorf("错误文案应说明调用方断开: %s", recs[0].Error)
	}
}
