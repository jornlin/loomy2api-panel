package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/misakano7545/loomy2api-panel/internal/config"
	"github.com/misakano7545/loomy2api-panel/internal/pool"
	"github.com/misakano7545/loomy2api-panel/internal/usage"
)

func TestNormalizeModelID(t *testing.T) {
	cases := map[string]string{
		"DeepSeek-V4.1-Flash":      "deepseekv4.1flash",
		"imodel/qwen3.8-flash":     "qwen3.8flash",
		"Qwen 3.8 Flash":           "qwen3.8flash",
		"qwen-3.8-flash":           "qwen3.8flash",
		"spark-x2.6-low":           "sparkx2.6",
		"spark-x2.6-xhigh":         "sparkx2.6",
		"deepseek-v4.1-flash-1017": "deepseekv4.1flash1017",
		"deepseek-v4-flash-1017":   "deepseekv4flash1017",
	}
	for in, want := range cases {
		if got := normalizeModelID(in); got != want {
			t.Errorf("normalizeModelID(%q) = %q，期望 %q", in, got, want)
		}
	}
}

func TestSameServedModel(t *testing.T) {
	aliases := buildModelAliases(nil)
	cases := []struct {
		requested, served string
		want              bool
	}{
		{"qwen3.8-flash", "qwen-3.8-flash", true},
		{"qwen3.8-flash", "spark-x2.6-low", false},
		{"spark-x2.6", "spark-x2.6-low", true},
		{"deepseek-v4.1-flash-1017", "deepseek-v4-flash-1017", true},
		{"deepseek-v4-flash-1017", "deepseek-v4.1-flash-1017", true},
		{"deepseek-v4-flash-0731", "deepseek-v4-flash-1017", false},
		{"auto", "spark-x2.6-low", true},
		{"qwen3.8-flash", "", true}, // 上游没给 model：无法核对，不制造假回落
	}
	for _, c := range cases {
		if got := sameServedModel(c.requested, c.served, aliases); got != c.want {
			t.Errorf("sameServedModel(%q, %q) = %v，期望 %v", c.requested, c.served, got, c.want)
		}
	}
}

func TestModelMismatchNonStreamRetriesAnotherAccount(t *testing.T) {
	mismatch := `{"id":"c1","model":"spark-x2.6-low","choices":[{"index":0,"message":{"role":"assistant","content":"WRONG"},"finish_reason":"stop"}],"usage":{}}`
	good := `{"id":"c2","model":"qwen3.8-flash","choices":[{"index":0,"message":{"role":"assistant","content":"RIGHT"},"finish_reason":"stop"}],"usage":{}}`
	fs := newFakeUpstream(t, jsonHandler(200, mismatch), jsonHandler(200, good))
	h, p, _ := newTestHandler(t, fs.srv.URL, nil)
	bal := int64(1000)
	p.Add(&pool.Account{
		Name: "acc2", Enabled: true, Session: "sess-2",
		ExpireAt: time.Now().Add(7 * 24 * time.Hour).Unix(), Available: &bal,
	})
	o := p.Options()
	o.Strategy = "round_robin"
	p.SetOptions(o)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"imodel/qwen3.8-flash","messages":[{"role":"user","content":"hi"}],"max_tokens":10}`))
	w := httptest.NewRecorder()
	h.Routes().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("状态码 %d，期望 200（body: %s）", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "WRONG") {
		t.Errorf("回落响应不应交付给客户端: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "RIGHT") {
		t.Errorf("换号后的正确响应未交付: %s", w.Body.String())
	}
	var mismatches int64
	for _, a := range p.All() {
		_, m, _, _, _ := a.ModelQuality()
		mismatches += m
	}
	if mismatches != 1 {
		t.Errorf("回落计数 = %d，期望 1", mismatches)
	}
}

func TestModelMismatchStrictReturns502(t *testing.T) {
	body := `{"id":"c1","model":"spark-x2.6-low","choices":[{"index":0,"message":{"role":"assistant","content":"WRONG"},"finish_reason":"stop"}],"usage":{"points_consumed":7}}`
	fs := newFakeUpstream(t, jsonHandler(200, body))
	h, p, ledger := newTestHandler(t, fs.srv.URL, nil)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"imodel/qwen3.8-flash","messages":[{"role":"user","content":"hi"}],"max_tokens":10}`))
	w := httptest.NewRecorder()
	h.Routes().ServeHTTP(w, req)

	if w.Code != http.StatusBadGateway {
		t.Fatalf("状态码 %d，期望 502（body: %s）", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "静默替换") {
		t.Errorf("错误体应说明模型被替换: %s", w.Body.String())
	}
	if strings.Contains(w.Body.String(), "WRONG") {
		t.Errorf("不应交付被替换模型的响应: %s", w.Body.String())
	}
	acc := p.Get("acc")
	checks, mism, _, _, _ := acc.ModelQuality()
	if mism != 1 || checks != 1 {
		t.Errorf("质量计数 checks=%d mismatches=%d，期望 1/1", checks, mism)
	}
	if !acc.ModelCooled("imodel/qwen3.8-flash") {
		t.Error("该账号 × 该模型应被冷却，避免继续把请求送进去")
	}
	recs := ledger.Recent(10, usage.RecordFilter{})
	var sawMismatch, sawWaste bool
	for _, rec := range recs {
		if rec.ModelMismatch && rec.ServedModel == "spark-x2.6-low" && rec.Status == http.StatusBadGateway {
			sawMismatch = true
			if rec.WastedPoints == 7 {
				sawWaste = true
			}
		}
	}
	if !sawMismatch {
		t.Error("被丢弃的回落响应应写进请求台账，供面板查看")
	}
	if !sawWaste {
		t.Error("非流式回落的 usage 积分应记为白烧积分")
	}
}

func TestModelMismatchNonStrictPassesThrough(t *testing.T) {
	body := `{"id":"c1","model":"spark-x2.6-low","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{}}`
	fs := newFakeUpstream(t, jsonHandler(200, body))
	h, p, _ := newTestHandler(t, fs.srv.URL, nil)
	h.Cfg.StrictModelMatch = false

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"imodel/qwen3.8-flash","messages":[{"role":"user","content":"hi"}],"max_tokens":10}`))
	w := httptest.NewRecorder()
	h.Routes().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("非严格模式应放行，状态码 %d（body: %s）", w.Code, w.Body.String())
	}
	if got := w.Header().Get("X-Loomy-Model-Mismatch"); got != "1" {
		t.Errorf("X-Loomy-Model-Mismatch = %q，期望 1", got)
	}
	if got := w.Header().Get("X-Loomy-Served-Model"); got != "spark-x2.6-low" {
		t.Errorf("X-Loomy-Served-Model = %q", got)
	}
	_, mism, _, _, _ := p.Get("acc").ModelQuality()
	if mism != 1 {
		t.Errorf("非严格模式仍应记账，mismatches = %d", mism)
	}
}

func TestStreamMismatchReturns502BeforeSSE(t *testing.T) {
	chunk := `{"id":"c1","model":"spark-x2.6-low","choices":[{"index":0,"delta":{"content":"WRONG"},"finish_reason":"stop"}]}`
	fs := newFakeUpstream(t, sseHandler(chunk))
	h, p, _ := newTestHandler(t, fs.srv.URL, nil)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"imodel/qwen3.8-flash","messages":[{"role":"user","content":"hi"}],"stream":true}`))
	w := httptest.NewRecorder()
	h.Routes().ServeHTTP(w, req)

	if w.Code != http.StatusBadGateway {
		t.Fatalf("状态码 %d，期望 502（body: %s）", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "[DONE]") || strings.Contains(w.Body.String(), "WRONG") {
		t.Errorf("不应把回落流当 SSE 交付: %s", w.Body.String())
	}
	_, mism, _, _, _ := p.Get("acc").ModelQuality()
	if mism != 1 {
		t.Errorf("流式回落也应记账，mismatches = %d", mism)
	}
}

func TestEmbeddingMismatchStrictReturns502(t *testing.T) {
	body := `{"object":"list","model":"spark-x2.6-low","data":[],"usage":{"prompt_tokens":1,"total_tokens":1}}`
	fs := newFakeUpstream(t, jsonHandler(200, body))
	h, p, _ := newTestHandler(t, fs.srv.URL, nil)

	req := httptest.NewRequest(http.MethodPost, "/v1/embeddings",
		strings.NewReader(`{"model":"imodel/qwen3.8-flash","input":"hi"}`))
	w := httptest.NewRecorder()
	h.Routes().ServeHTTP(w, req)

	if w.Code != http.StatusBadGateway {
		t.Fatalf("embeddings 回落应 502，得到 %d（body: %s）", w.Code, w.Body.String())
	}
	_, mism, _, _, _ := p.Get("acc").ModelQuality()
	if mism != 1 {
		t.Errorf("embeddings 回落也应记账，mismatches = %d", mism)
	}
}

func TestAggregatedMismatchReturns502BeforeHeaders(t *testing.T) {
	chunk := `{"id":"c1","model":"spark-x2.6-low","choices":[{"index":0,"delta":{"content":"WRONG"},"finish_reason":"stop"}]}`
	fs := newFakeUpstream(t, sseHandler(chunk))
	h, p, _ := newTestHandler(t, fs.srv.URL, nil)

	// max_tokens >= keepalive_min_tokens（1500）会走 chatAggregated 长任务聚合。
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"imodel/qwen3.8-flash","messages":[{"role":"user","content":"hi"}],"max_tokens":2000}`))
	w := httptest.NewRecorder()
	h.Routes().ServeHTTP(w, req)

	// 关键：不能先写 200 再把错误塞进 200 的 body。
	if w.Code != http.StatusBadGateway {
		t.Fatalf("聚合路径回落应 502，得到 %d（body: %s）", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "WRONG") {
		t.Errorf("不应交付回落内容: %s", w.Body.String())
	}
	_, mism, _, _, _ := p.Get("acc").ModelQuality()
	if mism != 1 {
		t.Errorf("聚合路径回落也应记账，mismatches = %d", mism)
	}
}

func TestCatalogMatchAlias(t *testing.T) {
	h := &Handler{ModelAliases: buildModelAliases(nil)}
	list := []config.Model{{ID: "deepseek-v4-flash-1017"}}
	if !h.catalogMatch("deepseek-v4.1-flash-1017", list) {
		t.Error("官方 id 应通过别名匹配上游目录里的简写 id")
	}
	if !h.catalogMatch("imodel/DeepSeek-V4-Flash-1017", list) {
		t.Error("前缀 / 大小写 / 分隔符差异不应影响目录匹配")
	}
	if h.catalogMatch("deepseek-v4-flash-0731", list) {
		t.Error("不同快照不应被别名或归一化混为一谈")
	}
}

func TestCanonicalModelFrom(t *testing.T) {
	aliases := buildModelAliases(nil)
	list := []config.Model{{ID: "imodel/deepseek-v4-flash-1017"}}
	if got := canonicalModelFrom("deepseek-v4.1-flash-1017", list, aliases); got != "imodel/deepseek-v4-flash-1017" {
		t.Errorf("官方 id 应翻成目录 id，得到 %q", got)
	}
	if got := canonicalModelFrom("imodel/DeepSeek-V4.1-Flash-1017", list, aliases); got != "imodel/deepseek-v4-flash-1017" {
		t.Errorf("带前缀/不同大小写也应翻成目录 id，得到 %q", got)
	}
	if got := canonicalModelFrom("deepseek-v4-flash-0731", list, aliases); got != "deepseek-v4-flash-0731" {
		t.Errorf("非别名模型不应被改写，得到 %q", got)
	}
}
