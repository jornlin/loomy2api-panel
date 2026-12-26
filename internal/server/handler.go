// Package server HTTP 网关：入站协议解析、账号轮转、SSE 转发与本地聚合。
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/misakano7545/loomy2api-panel/internal/account"
	"github.com/misakano7545/loomy2api-panel/internal/bridge"
	"github.com/misakano7545/loomy2api-panel/internal/config"
	"github.com/misakano7545/loomy2api-panel/internal/httpauth"
	"github.com/misakano7545/loomy2api-panel/internal/pool"
	"github.com/misakano7545/loomy2api-panel/internal/upstream"
	"github.com/misakano7545/loomy2api-panel/internal/usage"
)

// Handler 网关主 handler。
type Handler struct {
	Cfg      *config.Config
	Pool     *pool.Pool
	Upstream *upstream.Client
	Ledger   *usage.Ledger
	Models   *ModelCache

	reqSeq  atomic.Int64
	started time.Time

	// ModelAliases 归一化后的别名表（内置 + config.model_aliases），见 modelcheck.go。
	ModelAliases map[string]string
	// fallbackGuard 同一模型被多个账号回落的全局判定。
	fallbackGuard *fallbackGuard
	// busyGate 跨请求共享的上游繁忙错峰闸门（按模型），见 busygate.go。
	busyGate *busyGate
	// poolGate 全池级繁忙动态降速闸（按模型），见 poolgate.go。
	poolGate *poolGate
	// ProxyPool 可选，短效代理池：按需记录在飞并发（用于判断是否扩容 IP）。
	// 实际出站路由由 upstream 的 ProxyRouter 完成，这里只喂负载采样。
	ProxyPool ProxyLoadReporter
}

// ProxyLoadReporter 代理池负载采样接口（*proxy.Pool 实现；nil = 未启用）。
type ProxyLoadReporter interface {
	BeginRequest()
	EndRequest(tokens int64)
}

// SetProxyPool 注入代理池负载采样（main 在构造完 handler 后调用；nil 表示未启用）。
func (h *Handler) SetProxyPool(r ProxyLoadReporter) { h.ProxyPool = r }

// isGatewayPath 该入站路径会打上游（用于代理池并发采样；只读端点不算，
// 否则面板轮询/测活会虚增并发、误触发扩容）。
func isGatewayPath(p string) bool {
	switch p {
	case "/v1/chat/completions", "/chat/completions",
		"/v1/responses", "/v1/messages", "/messages",
		"/v1/embeddings", "/v1/images/generations", "/v1/search":
		return true
	}
	return false
}

// New 构造 handler。
func New(cfg *config.Config, p *pool.Pool, up *upstream.Client, ledger *usage.Ledger) *Handler {
	var aliases []string
	if cfg != nil {
		aliases = cfg.ModelAliases
	}
	h := &Handler{
		Cfg: cfg, Pool: p, Upstream: up, Ledger: ledger,
		Models:        NewModelCache(up),
		started:       time.Now(),
		ModelAliases:  buildModelAliases(aliases),
		fallbackGuard: newFallbackGuard(),
		busyGate:      newBusyGate(),
		poolGate:      newPoolGate(),
	}
	h.syncPoolGate()
	return h
}

// SyncConfig 配置热更新后由面板/启动流程调用：刷新依赖配置的运行时参数。
func (h *Handler) SyncConfig() { h.syncPoolGate() }

// syncPoolGate 把配置里的降速参数写入 poolGate（热更新时调用）。
func (h *Handler) syncPoolGate() {
	if h == nil || h.poolGate == nil || h.Cfg == nil {
		return
	}
	if !h.Cfg.PoolBusyThrottle || h.Cfg.PoolBusyThrottleMaxConcurrent <= 0 {
		// 关闭：让 acquire 直接放行（maxConcurrent=1, minSamples 极大）。
		h.poolGate.configure(1, time.Minute, 1<<31-1, 0.25, 0.6, 1)
		return
	}
	h.poolGate.configure(
		h.Cfg.PoolBusyThrottleMaxConcurrent,
		time.Duration(h.Cfg.PoolBusyThrottleWindowSeconds)*time.Second,
		h.Cfg.PoolBusyThrottleMinSamples,
		h.Cfg.PoolBusyThrottleLowRatio,
		h.Cfg.PoolBusyThrottleHighRatio,
		h.Cfg.PoolBusyThrottleMinConcurrent,
	)
}

// Routes 返回路由表。
func (h *Handler) Routes() *http.ServeMux {
	mux := http.NewServeMux()

	mux.HandleFunc("/healthz", h.healthz)
	mux.HandleFunc("/status", h.withAuth(h.status))
	mux.HandleFunc("/metrics", h.withAuth(h.metrics))

	mux.HandleFunc("/v1/chat/completions", h.withAuth(h.chatCompletions))
	mux.HandleFunc("/v1/responses", h.withAuth(h.responses))
	mux.HandleFunc("/chat/completions", h.withAuth(h.chatCompletions))
	mux.HandleFunc("/v1/messages", h.withAuth(h.anthropicMessages))
	mux.HandleFunc("/messages", h.withAuth(h.anthropicMessages))
	mux.HandleFunc("/v1/embeddings", h.withAuth(h.passthrough("embeddings", "embed")))
	mux.HandleFunc("/v1/images/generations", h.withAuth(h.passthrough("images/generations", "image")))
	mux.HandleFunc("/v1/search", h.withAuth(h.search))
	mux.HandleFunc("/v1/models", h.withAuth(h.listModels))
	mux.HandleFunc("/v1/points", h.withAuth(h.points))
	mux.HandleFunc("/v1/", h.withAuth(h.notFound))

	return mux
}

// withAuth 统一鉴权包装。
func (h *Handler) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cors(w)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if !httpauth.Verify(r, h.Cfg.APIKeys) {
			writeErr(w, http.StatusUnauthorized, "invalid api key", "authentication_error")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 256<<20)
		// 给请求挂换号重试轨迹（请求记录里展示 attempts / trail）。
		r, trace := withAttemptTrace(r)
		// 代理出口地址记录槽：upstream.Do 选出口后写入（直连写空），record() 用它把
		// token 归到实际出口、并写进 usage.Record.Proxy。
		r = r.WithContext(upstream.WithProxyAddr(r.Context(), &trace.proxyAddr))
		// 代理池按需扩容采样：请求开始/结束（并发判据；token 只作面板统计，不参与扩容判定）。
		// EndRequest 读本次请求累计的 usage token（fillAttemptTraceT 里累进 trace.tokens）。
		if h.ProxyPool != nil && isGatewayPath(r.URL.Path) {
			h.ProxyPool.BeginRequest()
			defer func() { h.ProxyPool.EndRequest(trace.totalTokens()) }()
		}
		next(w, r)
	}
}

// cors 允许浏览器端直接调用（同源之外的自托管前端）。
func cors(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, x-api-key, anthropic-version")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
}

func (h *Handler) notFound(w http.ResponseWriter, r *http.Request) {
	writeErr(w, http.StatusNotFound, "未知路径 "+r.URL.Path, "invalid_request_error")
}

// ------------------------------------------------------------- health / 状态

// healthz 健康检查：有可用账号返回 200，否则 503。
//
// 响应带 service 字段与 X-Service 头作身份标识：同端口上可能残留别的服务，
// 对方即使返回 2xx 也不会带该字段，宿主探活据此避免「假成功」。
func (h *Handler) healthz(w http.ResponseWriter, r *http.Request) {
	ov := h.Pool.Overview()
	healthy, _ := ov["healthy"].(int)
	total, _ := ov["total"].(int)
	w.Header().Set("X-Service", "loomy2api")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	code := http.StatusOK
	if healthy == 0 {
		code = http.StatusServiceUnavailable
	}
	w.WriteHeader(code)
	writeJSON(w, map[string]any{
		"healthy": healthy,
		"total":   total,
		"service": "loomy2api",
		"uptime":  int64(time.Since(h.started).Seconds()),
	})
}

// status 账号状态汇总 + 每账号详情。
func (h *Handler) status(w http.ResponseWriter, r *http.Request) {
	ov := h.Pool.Overview()
	accounts := make([]map[string]any, 0, h.Pool.Count())
	for _, a := range h.Pool.All() {
		accounts = append(accounts, a.Public())
	}
	ov["accounts"] = accounts
	ov["version"] = Version
	writeJSON(w, ov)
}

// metrics Prometheus 文本。
func (h *Handler) metrics(w http.ResponseWriter, r *http.Request) {
	ov := h.Pool.Overview()
	var b strings.Builder
	fmt.Fprintf(&b, "# HELP loomy2api_accounts_total 账号总数\n")
	fmt.Fprintf(&b, "# TYPE loomy2api_accounts_total gauge\n")
	fmt.Fprintf(&b, "loomy2api_accounts_total %v\n", ov["total"])
	fmt.Fprintf(&b, "loomy2api_accounts_healthy %v\n", ov["healthy"])
	fmt.Fprintf(&b, "loomy2api_accounts_cooling %v\n", ov["cooling"])
	fmt.Fprintf(&b, "loomy2api_requests_total %v\n", ov["requests"])
	fmt.Fprintf(&b, "loomy2api_points_used_total %v\n", ov["points_used"])
	fmt.Fprintf(&b, "loomy2api_model_checks_total %v\n", ov["model_checks"])
	fmt.Fprintf(&b, "loomy2api_model_mismatch_total %v\n", ov["model_mismatches"])
	fmt.Fprintf(&b, "loomy2api_model_busy_accounts %v\n", ov["model_busy_accounts"])

	if h.poolGate != nil {
		snap := h.poolGate.snapshot()
		models := make([]string, 0, len(snap))
		for m := range snap {
			models = append(models, m)
		}
		sort.Strings(models)
		for _, m := range models {
			v := snap[m]
			fmt.Fprintf(&b, "loomy2api_pool_busy_ratio{model=%q} %v\n", m, v["busy_ratio"])
			fmt.Fprintf(&b, "loomy2api_pool_concurrency_limit{model=%q} %v\n", m, v["limit"])
			fmt.Fprintf(&b, "loomy2api_pool_inflight{model=%q} %v\n", m, v["inflight"])
		}
	}
	if w24 := h.Ledger.Summary(map[string]int64{"24h": 86400})["24h"]; w24 != nil {
		fmt.Fprintf(&b, "loomy2api_requests_24h %d\n", w24.Total)
		fmt.Fprintf(&b, "loomy2api_prompt_tokens_24h %d\n", w24.Prompt)
		fmt.Fprintf(&b, "loomy2api_completion_tokens_24h %d\n", w24.Completion)
		fmt.Fprintf(&b, "loomy2api_model_mismatch_24h %d\n", w24.ModelMismatch)
		fmt.Fprintf(&b, "loomy2api_wasted_points_24h %d\n", w24.WastedPoints)
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	fmt.Fprintf(&b, "loomy2api_mem_alloc_bytes %d\n", ms.Alloc)

	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = io.WriteString(w, b.String())
}

// ---------------------------------------------------------------- 模型目录

// ModelCache 模型目录缓存（1h，失败 5min 负缓存）。
type ModelCache struct {
	up      *upstream.Client
	mu      sync.Mutex
	models  []config.Model
	fetched time.Time
	failed  time.Time
}

// NewModelCache 构造缓存。
func NewModelCache(up *upstream.Client) *ModelCache {
	return &ModelCache{up: up}
}

// Get 取模型目录（优先缓存，其次上游，最后兜底表）。
func (m *ModelCache) Get(ctx context.Context, session string) []config.Model {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	if len(m.models) > 0 && now.Sub(m.fetched) < time.Hour {
		return m.models
	}
	if !m.failed.IsZero() && now.Sub(m.failed) < 5*time.Minute {
		return fallbackOr(m.models)
	}
	if session == "" {
		return fallbackOr(m.models)
	}
	list, err := m.up.Models(ctx, session)
	if err != nil || len(list) == 0 {
		m.failed = now
		log.Printf("[models] 上游目录拉取失败：%v（回落到缓存/兜底表）", err)
		return fallbackOr(m.models)
	}
	m.models = list
	m.fetched = now
	m.failed = time.Time{}
	return list
}

// Cached 只返回**已从上游拉到的**目录（未拉过返回 nil，不回落到编译期兜底表）。
//
// 严格模型校验必须用这个口径：兜底表是编译期快照，拿它判"模型不存在"会把上游
// 新上的模型、以及测试里的假模型一起 404 掉。缓存为空时调用方应放行。
func (m *ModelCache) Cached() []config.Model {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.models) == 0 {
		return nil
	}
	return m.models
}

// Invalidate 强制下次重新拉取。
func (m *ModelCache) Invalidate() {
	m.mu.Lock()
	m.fetched = time.Time{}
	m.mu.Unlock()
}

func fallbackOr(cached []config.Model) []config.Model {
	if len(cached) > 0 {
		return cached
	}
	return config.FallbackModels()
}

// anySession 取任一健康账号的登录态（用于只读查询）。
func (h *Handler) anySession() string {
	for _, a := range h.Pool.All() {
		if a.Enabled && a.HasSession() {
			return a.Session
		}
	}
	return ""
}

// listModels GET /v1/models。
func (h *Handler) listModels(w http.ResponseWriter, r *http.Request) {
	models := h.Models.Get(r.Context(), h.anySession())
	data := make([]map[string]any, 0, len(models))
	now := time.Now().Unix()
	for _, m := range models {
		// 已判定下架的模型不再对外播报：列出来只会让客户端选中一个必然 404 的条目。
		if h.Pool != nil && h.Pool.ModelDead(m.ID) {
			continue
		}
		item := map[string]any{
			"id":       m.ID,
			"object":   "model",
			"created":  now,
			"owned_by": "iflytek",
		}
		if m.ContextLength > 0 {
			item["context_length"] = m.ContextLength
		}
		if m.MaxOutput > 0 {
			item["max_output_tokens"] = m.MaxOutput
		}
		if m.Multiplier > 0 {
			item["multiplier"] = m.Multiplier
		}
		if m.Name != "" {
			item["name"] = m.Name
		}
		if len(m.Capabilities) > 0 {
			item["capabilities"] = m.Capabilities
		}
		if len(m.ReasoningTiers) > 0 {
			item["reasoning_efforts"] = m.ReasoningTiers
		}
		if m.Type != "" {
			item["type"] = m.Type
		}
		if m.IsFree {
			// 限时免费（倍率 0 / 名称标注）：对外也标出来，客户端不必再解析展示名。
			item["is_free"] = true
			item["multiplier"] = 0
		}
		if m.IsImage() {
			// 图像模型只能走 images/generations：给客户端一个可直接照用的端点提示，
			// 免得只读 /v1/models 的客户端把它当对话模型选中（上游会回 404）。
			item["endpoint"] = "/v1/images/generations"
			item["supports_chat"] = false
		}
		if m.IsDefault {
			item["is_default_model"] = true
		}
		data = append(data, item)
	}
	writeJSON(w, map[string]any{"object": "list", "data": data})
}

// points GET /v1/points 聚合全池额度。
func (h *Handler) points(w http.ResponseWriter, r *http.Request) {
	out := make([]map[string]any, 0)
	for _, a := range h.Pool.All() {
		item := map[string]any{
			"name":       a.Name,
			"enabled":    a.Enabled,
			"balance":    a.Balance,
			"daily":      a.DailyBalance,
			"available":  a.AvailablePoints(),
			"updated_at": a.QuotaAt,
		}
		out = append(out, item)
	}
	writeJSON(w, map[string]any{"accounts": out})
}

// ---------------------------------------------------------------- 会话处理

// chatCompletions POST /v1/chat/completions。
func (h *Handler) chatCompletions(w http.ResponseWriter, r *http.Request) {
	req, err := readJSON(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "请求体解析失败: "+err.Error(), "invalid_request_error")
		return
	}
	msgs, _ := req["messages"].([]any)
	if len(msgs) == 0 {
		// 空 messages 直接 400 快速失败：不打上游、不占账号、不冷却。
		writeErr(w, http.StatusBadRequest, "messages 不能为空", "invalid_request_error")
		return
	}

	model := h.resolveModel(r.Context(), req)
	if h.imageOnlyModel(r.Context(), model) {
		// 图像模型走对话端点上游必回 404，且 404 会按 FaultNotFound 短冷却账号：
		// 一个选错模型的请求不该冻掉唯一可用账号，所以在这里直接 400 拦住。
		rejectImageModel(w, model)
		return
	}
	if h.rejectUnknownModel(w, model) {
		return
	}
	if h.rejectDeadModel(w, model) {
		return
	}
	stream := truthy(req["stream"])
	// 工具面观测：只数个数，不解析工具名与参数、不进日志。挂到 context 是因为
	// 失败台账在 noteFail 里组 Record，那里只有 *http.Request，拿不到请求体。
	if n := declTools(req); n > 0 {
		r = r.WithContext(context.WithValue(r.Context(), toolsKey{}, n))
	}
	skey := pool.SessionKey(req)
	extra := headerExtras(r, req)

	if !stream {
		// 非流式长任务：上游对久无响应的非流式请求约 60s 就回 504，
		// 而流式同模型能跑几分钟。故内部转流式取数再聚合，客户端无感。
		if minTok, _ := intOf(req["max_tokens"]); minTok >= h.Cfg.KeepaliveMinTokens {
			h.chatAggregated(w, r, req, model, skey, extra)
			return
		}
	}

	if stream {
		h.chatStream(w, r, req, model, skey, extra)
		return
	}
	h.chatOnce(w, r, req, model, skey, extra)
}

// chatOnce 非流式短请求：直接调上游。
func (h *Handler) chatOnce(w http.ResponseWriter, r *http.Request, req map[string]any, model, skey string, extra map[string]string) {
	started := time.Now()
	var tried []string
	var lastAcc *pool.Account
	var lastStatus int
	var lastBody string

	for attempt := 0; attempt <= h.maxAttempts(); attempt++ {
		acc, err := h.acquireWithGrace(r.Context(), tried, model, skey)
		if err != nil {
			if len(tried) == 0 {
				h.fail(w, r, "chat", model, nil, acquireFailStatus(err), err.Error(), started)
				return
			}
			break
		}
		tried = append(tried, acc.Name)
		lastAcc = acc
		trace := traceFrom(r)
		trace.beginAccount(acc)
		opts := h.Pool.Options()
		resp, err := h.Upstream.Do(r.Context(), http.MethodPost, "chat/completions", acc.Session, req, extra)
		if err != nil {
			h.Pool.ReleaseModel(acc, model)
			if upstream.IsNoProxyExit(err) {
				// 代理池无可用 IP 且不允许回退：全局运维状态，不罚账号、不换号重试。
				h.releaseBusySlot(model)
				trace.finishAttempt(http.StatusServiceUnavailable, "no_proxy_exit", err.Error())
				lastStatus, lastBody = http.StatusServiceUnavailable, err.Error()
				break
			}
			h.Pool.ReportFailure(acc, 0, err.Error(), skey, model)
			h.releaseBusySlot(model)
			h.noteAttemptOutcome(model, transportOutcome(err))
			trace.finishAttempt(0, errKindOf(err), err.Error())
			lastStatus, lastBody = http.StatusBadGateway, err.Error()
			h.logCall(acc, model, 0, time.Since(started), "sync 连接异常，换号重试: "+err.Error())
			if h.transportRetryExhausted(trace, attempt) || r.Context().Err() != nil {
				break
			}
			h.busyBackoff(r.Context(), model, attempt)
			continue
		}
		body := resp.BodyText()
		h.Pool.ReleaseModel(acc, model)
		if resp.Status == http.StatusOK {
			var obj map[string]any
			usageObj := map[string]any{}
			served := ""
			if err := json.Unmarshal([]byte(body), &obj); err == nil {
				usageObj, _ = obj["usage"].(map[string]any)
				served = str(obj["model"])
			}
			pts, prompt, completion, reasoning := usageParts(usageObj)
			mismatch, global := h.modelGuard(acc, model, served, "chat", skey)
			if mismatch && h.Cfg != nil && h.Cfg.StrictModelMatch {
				// 上游静默换了模型：这个 200 不能交付。记为本次尝试失败，
				// 用没试过的账号重试；全部账号都失败时返回明确错误，
				// 而不是把错模型的答案当成功发给客户端。
				h.releaseBusySlot(model)
				h.noteAttemptOutcome(model, gateSkip)
				lastStatus, lastBody = http.StatusBadGateway, modelMismatchJSON(model, served)
				trace.finishAttempt(http.StatusBadGateway, "model_mismatch", "上游把模型 "+model+" 换成了 "+served)
				h.logCall(acc, model, http.StatusBadGateway, time.Since(started), "模型回落，丢弃并换号")
				h.recordModelMismatch(r, "chat", acc, model, served, pts, started)
				if global || attempt >= h.attemptLimit() {
					break
				}
				continue
			}
			trace.finishAttempt(http.StatusOK, "", "")
			h.releaseBusySlot(model)
			h.noteAttemptOutcome(model, gateOK)
			h.Pool.ReportSuccess(acc, skey, model, pts)
			rec := usage.Record{
				Account: acc.Name, Model: model, Kind: "chat", Status: 200,
				Prompt: prompt, Completion: completion, Reasoning: reasoning,
				Points: pts, LatencyMs: time.Since(started).Milliseconds(),
				ClientIP: clientIP(r), UserAgent: ua(r), RequestID: rid(resp.Header),
				ToolsDeclared: declTools(req), ToolCalls: toolCallsIn(obj),
				ServedModel: served, ModelMismatch: mismatch,
			}
			fillAttemptTraceT(trace, &rec)
			h.record(rec)
			h.logCall(acc, model, 200, time.Since(started), usageSummary(prompt, completion, pts, reasoning))
			w.Header().Set("X-Loomy-Account", acc.Name)
			if served != "" {
				w.Header().Set("X-Loomy-Served-Model", served)
			}
			if mismatch {
				w.Header().Set("X-Loomy-Model-Mismatch", "1")
			}
			if id := rid(resp.Header); id != "" {
				w.Header().Set("X-Request-Id", id)
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(200)
			_, _ = io.WriteString(w, body)
			_ = opts
			return
		}

		lastStatus, lastBody = resp.Status, body
		fault := pool.Classify(resp.Status, body)
		trace.finishAttempt(resp.Status, faultKind(fault), body)
		h.Pool.ReportFailureRetryAfter(acc, resp.Status, body, skey, model, retryAfterOf(resp.Header))
		h.releaseBusySlot(model)
		h.noteAttemptOutcome(model, noteAttemptFaultKind(pool.Classify(resp.Status, body)))
		// 中间每次换号的失败细节写进请求记录的 trail；运行日志只在最终失败/成功时
		// 落一行（见 noteFail），避免并发重试时日志被大量「429 换号重试」刷屏。
		if !shouldRetryFault(fault) || h.retryBudgetExhausted(trace, attempt, fault) {
			break
		}
		if pool.BusyFault(fault) {
			h.busyBackoff(r.Context(), model, attempt)
		} else {
			// 非繁忙类（如 400「请求有误」）也换号，但退避短一点，避免空转打满上游。
			h.mildBackoff(r.Context(), attempt)
		}
	}

	if lastStatus == 0 {
		lastStatus = http.StatusBadGateway
	}
	if lastBody == "" {
		lastBody = "所有账号都失败了"
	}
	h.fail(w, r, "chat", model, lastAcc, lastStatus, lastBody, started)
}

// chatAggregated 非流式长任务：内部走流式取数再聚合。
func (h *Handler) chatAggregated(w http.ResponseWriter, r *http.Request, req map[string]any, model, skey string, extra map[string]string) {
	started := time.Now()
	sreq := cloneMap(req)
	sreq["stream"] = true

	// 200 + chunked 与保活默认要等「第一个账号的 model 核对通过」之后再发：
	// 否则模型回落时响应头已经写死 200，只能把错误塞进 200 的 body，
	// 客户端会把一次失败当成功。核对通过后照旧周期性写空白，绕开反代 504。
	//
	// 例外是「早保活」：上游首帧（TTFB）常超过调用方自己的 HTTP 超时（实测
	// 30s/60s 就断开，日志里表现为 502 + context canceled，此时换号也送不回去）。
	// 所以等待首帧超过 keepalive_early_seconds 就先写 200 头 + 空白把连接挂住；
	// 首帧到达后照常核对 model 并换号重试，最终失败时沿用「200 body 里写错误
	// 对象」的既有约定。快失败（阈值前就出结果）仍保持原来的 502 语义。
	stopKeepalive := make(chan struct{})
	done := make(chan struct{})
	var keepaliveWG sync.WaitGroup
	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			close(stopKeepalive)
			close(done)
		})
		// 等保活协程（含早保活定时器）真正退出：否则它可能正卡在 WriteString，
		// 和最终 body 并发写同一个 ResponseWriter。
		keepaliveWG.Wait()
	}
	var readyOnce sync.Once
	wroteHeader := false
	ready := func(served string) {
		readyOnce.Do(func() {
			wroteHeader = true
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			if served != "" {
				w.Header().Set("X-Loomy-Served-Model", served)
			}
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			if flusher != nil {
				flusher.Flush()
				keepaliveWG.Add(1)
				go func() {
					defer keepaliveWG.Done()
					t := time.NewTicker(15 * time.Second)
					defer t.Stop()
					for {
						select {
						case <-stopKeepalive:
							return
						case <-done:
							return
						case <-t.C:
							// JSON 合法前导空白
							_, _ = io.WriteString(w, strings.Repeat(" ", 8))
							flusher.Flush()
						}
					}
				}()
			}
		})
	}

	// 早保活：首帧迟迟不来时先把 200 头与空白保活发出去。
	// 这个协程算 keepaliveWG 的一员：stop() 会等它退出，之后读 wroteHeader
	// 不再有并发写；它调用 ready() 时自身计数仍 >0，Add 不会撞上 Wait。
	if early := h.keepaliveEarly(); early > 0 {
		keepaliveWG.Add(1)
		earlyTimer := time.NewTimer(early)
		go func() {
			defer keepaliveWG.Done()
			defer earlyTimer.Stop()
			select {
			case <-earlyTimer.C:
				ready("")
			case <-stopKeepalive:
			case <-done:
			}
		}()
	}
	defer stop()

	obj, status, err := h.collectStreamReady(r.Context(), sreq, model, skey, extra, ready)
	if err != nil {
		// 先停保活/早保活并等协程退出：之后 wroteHeader 不再变化，也没人再写 w。
		stop()
		if status == 0 {
			status = http.StatusBadGateway
		}
		// 还没发响应头 → 按真实状态码回错误；已经发过 200（保活已启动）→
		// 只能沿用现有约定，在 200 的 body 里写错误对象。
		if !wroteHeader {
			var mmErr *modelMismatchError
			if errors.As(err, &mmErr) {
				h.recordModelMismatch(r, "chat", nil, mmErr.requested, mmErr.served, 0, started)
			}
			h.fail(w, r, "chat", model, nil, status, err.Error(), started)
			return
		}
		h.noteFail(r, "chat", model, nil, status, err.Error(), started)
		writeJSON(w, map[string]any{"error": map[string]any{
			"message": err.Error(), "type": "upstream_error", "code": status,
		}})
		return
	}
	ready("")
	stop()
	h.logCall(nil, model, 200, time.Since(started), "流式聚合（长任务）")
	buf, _ := json.Marshal(obj)
	_, _ = w.Write(buf)
}

// keepaliveEarly 早保活阈值（0 = 关闭）。
func (h *Handler) keepaliveEarly() time.Duration {
	if h.Cfg == nil || h.Cfg.KeepaliveEarlySeconds <= 0 {
		return 0
	}
	return time.Duration(h.Cfg.KeepaliveEarlySeconds) * time.Second
}

// collectStream 用流式调上游并把 SSE 聚合成一条非流式响应。
//
// 内部强制 stream=true：调用方（/v1/messages、/v1/responses、长任务）传进来的
// 请求体可能是 stream:false，而这里按 SSE 解析响应——不覆盖的话上游返回普通 JSON，
// 解析器读到 0 帧，客户端会拿到一个空回答。
func (h *Handler) collectStream(ctx context.Context, req map[string]any, model, skey string, extra map[string]string) (map[string]any, int, error) {
	return h.collectStreamReady(ctx, req, model, skey, extra, nil)
}

// collectStreamReady 同 collectStream，但在一份响应的 model 核对通过、开始消耗
// 剩余流之前回调 onReady(served)。长任务聚合用它把「写 200 响应头」推迟到
// 确认不是回落之后，避免先写了 200 再只能把错误塞进成功响应体。
func (h *Handler) collectStreamReady(ctx context.Context, req map[string]any, model, skey string, extra map[string]string, onReady func(served string)) (map[string]any, int, error) {
	upReq := cloneMap(req)
	upReq["stream"] = true

	trace, _ := ctx.Value(attemptTraceKey{}).(*attemptTrace)
	var tried []string
	var lastErr error
	// 上游状态码原样带出去：/v1/responses 和 /v1/messages 都走这里，把 429 改判成
	// 502 会让 agent 侧（Codex/Claude Code）看不出该退避还是该换网关。
	status := http.StatusBadGateway

	for attempt := 0; attempt <= h.maxAttempts(); attempt++ {
		acc, err := h.acquireWithGrace(ctx, tried, model, skey)
		if err != nil {
			if len(tried) == 0 {
				return nil, acquireFailStatus(err), err
			}
			break
		}
		tried = append(tried, acc.Name)
		trace.beginAccount(acc)
		started := time.Now()

		resp, err := h.Upstream.Do(ctx, http.MethodPost, "chat/completions", acc.Session, upReq, extra)
		if err != nil {
			h.Pool.ReleaseModel(acc, model)
			if upstream.IsNoProxyExit(err) {
				h.releaseBusySlot(model)
				trace.finishAttempt(http.StatusServiceUnavailable, "no_proxy_exit", err.Error())
				lastErr = err
				status = http.StatusServiceUnavailable
				break
			}
			h.Pool.ReportFailure(acc, 0, err.Error(), skey, model)
			h.releaseBusySlot(model)
			h.noteAttemptOutcome(model, transportOutcome(err))
			trace.finishAttempt(0, errKindOf(err), err.Error())
			lastErr = err
			if h.transportRetryExhausted(trace, attempt) || ctx.Err() != nil {
				break
			}
			h.mildBackoff(ctx, attempt)
			continue
		}
		if resp.Status != http.StatusOK {
			body := resp.BodyText()
			h.Pool.ReleaseModel(acc, model)
			status = resp.Status
			fault := pool.Classify(resp.Status, body)
			trace.finishAttempt(resp.Status, faultKind(fault), body)
			h.Pool.ReportFailure(acc, resp.Status, body, skey, model)
			h.releaseBusySlot(model)
			h.noteAttemptOutcome(model, noteAttemptFaultKind(pool.Classify(resp.Status, body)))
			lastErr = fmt.Errorf("上游 HTTP %d: %s", resp.Status, truncate(body, 200))
			if !shouldRetryFault(fault) || h.retryBudgetExhausted(trace, attempt, fault) {
				break
			}
			if pool.BusyFault(fault) {
				h.busyBackoff(ctx, model, attempt)
			} else {
				h.mildBackoff(ctx, attempt)
			}
			continue
		}

		sc := newSSEStream(resp.Body)
		// 先看开头几帧的 model：长任务可能生成几分钟，等整条流结束再核对
		// 等于白等（还白烧上游额度）。不一致就尽早断开换号。
		pk := peekSSEModel(sc, 3)
		if pk.err != nil && len(pk.frames) == 0 {
			_ = resp.Body.Close()
			h.Pool.ReleaseModel(acc, model)
			h.releaseBusySlot(model)
			h.noteAttemptOutcome(model, transportOutcome(pk.err))
			status = http.StatusBadGateway
			trace.finishAttempt(http.StatusBadGateway, errKindOf(pk.err), pk.err.Error())
			lastErr = pk.err
			if h.transportRetryExhausted(trace, attempt) || ctx.Err() != nil {
				break
			}
			h.mildBackoff(ctx, attempt)
			continue
		}
		served := pk.model
		mismatch, global := h.modelGuard(acc, model, served, "chat", skey)
		if mismatch && h.Cfg != nil && h.Cfg.StrictModelMatch {
			_ = resp.Body.Close()
			h.Pool.ReleaseModel(acc, model)
			h.releaseBusySlot(model)
			h.noteAttemptOutcome(model, gateSkip)
			status = http.StatusBadGateway
			trace.finishAttempt(http.StatusBadGateway, "model_mismatch", "上游把模型 "+model+" 换成了 "+served)
			lastErr = &modelMismatchError{requested: model, served: served}
			if global || attempt >= h.attemptLimit() {
				break
			}
			continue
		}

		// 上游已 200 接收：降速槽位只约束「并发发起尝试」，不把整个流式生成期间
		// 都算进去（否则长流会独占槽位、把其它请求堵在队里）。
		h.releaseBusySlot(model)
		h.noteAttemptOutcome(model, gateOK)

		if onReady != nil {
			onReady(served)
			onReady = nil
		}

		agg := newAggregator()
		for _, obj := range pk.frames {
			agg.Feed(obj)
		}
		if !pk.eof {
			for {
				obj, ok, serr := sc.Next()
				if serr != nil {
					lastErr = serr
					break
				}
				if !ok {
					break
				}
				agg.Feed(obj)
			}
		}
		_ = resp.Body.Close()
		h.Pool.ReleaseModel(acc, model)
		out := agg.Result(model)
		pts, prompt, completion, reasoning := usageParts(agg.Usage())
		trace.finishAttempt(http.StatusOK, "", "")
		h.Pool.ReportSuccess(acc, skey, model, pts)
		rec := usage.Record{
			Account: acc.Name, Model: model, Kind: "chat", Stream: false, Status: 200,
			Prompt: prompt, Completion: completion, Reasoning: reasoning, Points: pts,
			LatencyMs:     time.Since(started).Milliseconds(),
			ToolsDeclared: declTools(req), ToolCalls: toolCallsIn(out),
			ServedModel: served, ModelMismatch: mismatch,
		}
		fillAttemptTraceT(trace, &rec)
		h.record(rec)
		return out, 0, nil
	}
	if lastErr == nil {
		lastErr = errors.New("所有账号都失败了")
	}
	return nil, status, lastErr
}

// chatStream 流式请求：把上游 SSE 原样转发给客户端。
func (h *Handler) chatStream(w http.ResponseWriter, r *http.Request, req map[string]any, model, skey string, extra map[string]string) {
	started := time.Now()
	var tried []string
	var lastStatus int
	var lastBody string
	var lastResp *upstream.Response
	var lastAcc *pool.Account
	var stream *SSEStream
	var peek peekedSSE
	var served string
	var mismatch bool

	trace := traceFrom(r)
	for attempt := 0; attempt <= h.maxAttempts(); attempt++ {
		acc, err := h.acquireWithGrace(r.Context(), tried, model, skey)
		if err != nil {
			if len(tried) == 0 {
				h.fail(w, r, "chat", model, nil, acquireFailStatus(err), err.Error(), started)
				return
			}
			break
		}
		tried = append(tried, acc.Name)
		lastAcc = acc
		trace.beginAccount(acc)
		resp, err := h.Upstream.Do(r.Context(), http.MethodPost, "chat/completions", acc.Session, req, extra)
		if err != nil {
			h.Pool.ReleaseModel(acc, model)
			if upstream.IsNoProxyExit(err) {
				// 代理池无可用 IP 且不允许回退：全局运维状态，不罚账号、不换号重试。
				h.releaseBusySlot(model)
				trace.finishAttempt(http.StatusServiceUnavailable, "no_proxy_exit", err.Error())
				lastStatus, lastBody = http.StatusServiceUnavailable, err.Error()
				break
			}
			h.Pool.ReportFailure(acc, 0, err.Error(), skey, model)
			h.releaseBusySlot(model)
			h.noteAttemptOutcome(model, transportOutcome(err))
			trace.finishAttempt(0, errKindOf(err), err.Error())
			lastStatus, lastBody = http.StatusBadGateway, err.Error()
			if h.transportRetryExhausted(trace, attempt) || r.Context().Err() != nil {
				break
			}
			h.mildBackoff(r.Context(), attempt)
			continue
		}
		if resp.Status == http.StatusOK {
			// 先预读开头几帧取 model，再决定是否交付：SSE 一旦写了 200 就
			// 没法回头换号，所以模型核对必须发生在写响应头之前。预读的帧
			// 会原样先发给客户端，不吞内容、也不多等一整条流。
			st := newSSEStream(resp.Body)
			pk := peekSSEModel(st, 3)
			if pk.err != nil && len(pk.frames) == 0 {
				_ = resp.Body.Close()
				h.Pool.ReleaseModel(acc, model)
				h.Pool.ReportFailure(acc, 0, pk.err.Error(), skey, model)
				h.releaseBusySlot(model)
				h.noteAttemptOutcome(model, transportOutcome(pk.err))
				trace.finishAttempt(http.StatusBadGateway, errKindOf(pk.err), pk.err.Error())
				lastStatus, lastBody = http.StatusBadGateway, pk.err.Error()
				if h.transportRetryExhausted(trace, attempt) || r.Context().Err() != nil {
					break
				}
				h.mildBackoff(r.Context(), attempt)
				continue
			}
			mm, global := h.modelGuard(acc, model, pk.model, "chat", skey)
			if mm && h.Cfg != nil && h.Cfg.StrictModelMatch {
				_ = resp.Body.Close()
				h.Pool.ReleaseModel(acc, model)
				h.releaseBusySlot(model)
				h.noteAttemptOutcome(model, gateSkip)
				lastStatus, lastBody = http.StatusBadGateway, modelMismatchJSON(model, pk.model)
				trace.finishAttempt(http.StatusBadGateway, "model_mismatch", "上游把模型 "+model+" 换成了 "+pk.model)
				h.logCall(acc, model, http.StatusBadGateway, time.Since(started), "模型回落，丢弃并换号")
				h.recordModelMismatch(r, "chat", acc, model, pk.model, 0, started)
				if global || attempt >= h.attemptLimit() {
					break
				}
				continue
			}
			trace.finishAttempt(http.StatusOK, "", "")
			lastResp, lastAcc, stream, peek = resp, acc, st, pk
			served, mismatch = pk.model, mm
			break
		}
		body := resp.BodyText()
		h.Pool.ReleaseModel(acc, model)
		lastStatus, lastBody = resp.Status, body
		fault := pool.Classify(resp.Status, body)
		trace.finishAttempt(resp.Status, faultKind(fault), body)
		h.Pool.ReportFailureRetryAfter(acc, resp.Status, body, skey, model, retryAfterOf(resp.Header))
		h.releaseBusySlot(model)
		h.noteAttemptOutcome(model, noteAttemptFaultKind(pool.Classify(resp.Status, body)))
		if !shouldRetryFault(fault) || h.retryBudgetExhausted(trace, attempt, fault) {
			break
		}
		if pool.BusyFault(fault) {
			h.busyBackoff(r.Context(), model, attempt)
		} else {
			h.mildBackoff(r.Context(), attempt)
		}
	}

	if lastResp == nil {
		if lastStatus == 0 {
			lastStatus = http.StatusBadGateway
		}
		h.fail(w, r, "chat", model, lastAcc, lastStatus, lastBody, started)
		return
	}
	h.releaseBusySlot(model)
	h.noteAttemptOutcome(model, gateOK)
	defer h.Pool.ReleaseModel(lastAcc, model)
	defer lastResp.Body.Close()

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("X-Loomy-Account", lastAcc.Name)
	if served != "" {
		w.Header().Set("X-Loomy-Served-Model", served)
	}
	if mismatch {
		w.Header().Set("X-Loomy-Model-Mismatch", "1")
	}
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)

	var firstAt time.Time
	agg := newAggregator()
	toolCalls := 0
	aborted := false

	emit := func(obj map[string]any) bool {
		if firstAt.IsZero() {
			firstAt = time.Now()
		}
		agg.Feed(obj)
		// 在帧发给客户端这一刻置位：之后客户端断开也算它看到过工具调用。
		if toolCallsIn(obj) > 0 {
			toolCalls = 1
		}
		buf, err := json.Marshal(obj)
		if err != nil {
			return true
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", buf); err != nil {
			return false
		}
		if flusher != nil {
			flusher.Flush()
		}
		return true
	}

	for _, obj := range peek.frames {
		if !emit(obj) {
			aborted = true
			break
		}
	}
	if !aborted && !peek.eof {
		for {
			obj, ok, err := stream.Next()
			if err != nil {
				// 上游断流：保留已拿到的部分，收尾由下面的统一兜底负责。
				break
			}
			if !ok {
				break
			}
			if !emit(obj) {
				aborted = true
				break
			}
		}
	}
	// 上游的 [DONE] 只是结束标记、不会被转发，所以这里必须补发恰好一个。
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}

	elapsed := time.Since(started)
	pts, prompt, completion, reasoning := usageParts(agg.Usage())
	h.Pool.ReportSuccess(lastAcc, skey, model, pts)
	ttfb := int64(0)
	if !firstAt.IsZero() {
		ttfb = firstAt.Sub(started).Milliseconds()
	}
	rec := usage.Record{
		Account: lastAcc.Name, Model: model, Kind: "chat", Stream: true, Status: 200,
		Prompt: prompt, Completion: completion, Reasoning: reasoning, Points: pts,
		LatencyMs: elapsed.Milliseconds(), TTFBMs: ttfb,
		ClientIP: clientIP(r), UserAgent: ua(r),
		ToolsDeclared: declTools(req), ToolCalls: toolCalls,
		ServedModel: served, ModelMismatch: mismatch,
	}
	fillAttemptTraceT(trace, &rec)
	h.record(rec)
	h.logStream(lastAcc, model, elapsed, ttfb, completion, reasoning, pts)
}

// responses POST /v1/responses（Codex Responses API → chat completions）。
func (h *Handler) responses(w http.ResponseWriter, r *http.Request) {
	req, err := readJSON(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "请求体解析失败: "+err.Error(), "invalid_request_error")
		return
	}
	chatReq, err := bridge.ResponsesToChat(req)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error(), "invalid_request_error")
		return
	}
	model := h.resolveModel(r.Context(), chatReq)
	chatReq["model"] = model
	if h.imageOnlyModel(r.Context(), model) {
		rejectImageModel(w, model)
		return
	}
	if h.rejectUnknownModel(w, model) {
		return
	}
	if h.rejectDeadModel(w, model) {
		return
	}
	skey := pool.SessionKey(chatReq)
	extra := headerExtras(r, req)

	started := time.Now()
	if truthy(req["stream"]) {
		h.responsesStream(w, r, chatReq, model, skey, extra)
		return
	}
	obj, status, err := h.collectStream(r.Context(), chatReq, model, skey, extra)
	if err != nil {
		var mmErr *modelMismatchError
		if errors.As(err, &mmErr) {
			h.recordModelMismatch(r, "responses", nil, mmErr.requested, mmErr.served, 0, started)
		}
		h.fail(w, r, "responses", model, nil, status, err.Error(), started)
		return
	}
	writeJSON(w, bridge.ChatToResponse(obj, model))
}

// responsesStream Codex Responses SSE 输出。
func (h *Handler) responsesStream(w http.ResponseWriter, r *http.Request, chatReq map[string]any, model, skey string, extra map[string]string) {
	started := time.Now()
	sreq := cloneMap(chatReq)
	sreq["stream"] = true

	var tried []string
	var acc *pool.Account
	var resp *upstream.Response
	var stream *SSEStream
	var peek peekedSSE
	var served string
	var mismatch bool
	var lastStatus int
	var lastBody string
	trace := traceFrom(r)
	for attempt := 0; attempt <= h.maxAttempts(); attempt++ {
		a, err := h.acquireWithGrace(r.Context(), tried, model, skey)
		if err != nil {
			if len(tried) == 0 {
				h.fail(w, r, "responses", model, nil, acquireFailStatus(err), err.Error(), started)
				return
			}
			break
		}
		tried = append(tried, a.Name)
		acc = a
		trace.beginAccount(a)
		rs, err := h.Upstream.Do(r.Context(), http.MethodPost, "chat/completions", a.Session, sreq, extra)
		if err != nil {
			h.Pool.ReleaseModel(a, model)
			if upstream.IsNoProxyExit(err) {
				h.releaseBusySlot(model)
				trace.finishAttempt(http.StatusServiceUnavailable, "no_proxy_exit", err.Error())
				lastStatus, lastBody = http.StatusServiceUnavailable, err.Error()
				break
			}
			h.Pool.ReportFailure(a, 0, err.Error(), skey, model)
			h.releaseBusySlot(model)
			h.noteAttemptOutcome(model, transportOutcome(err))
			trace.finishAttempt(0, errKindOf(err), err.Error())
			lastStatus, lastBody = http.StatusBadGateway, err.Error()
			if h.transportRetryExhausted(trace, attempt) || r.Context().Err() != nil {
				break
			}
			h.mildBackoff(r.Context(), attempt)
			continue
		}
		if rs.Status == http.StatusOK {
			st := newSSEStream(rs.Body)
			pk := peekSSEModel(st, 3)
			if pk.err != nil && len(pk.frames) == 0 {
				_ = rs.Body.Close()
				h.Pool.ReleaseModel(a, model)
				h.Pool.ReportFailure(a, 0, pk.err.Error(), skey, model)
				h.releaseBusySlot(model)
				h.noteAttemptOutcome(model, transportOutcome(pk.err))
				trace.finishAttempt(http.StatusBadGateway, errKindOf(pk.err), pk.err.Error())
				lastStatus, lastBody = http.StatusBadGateway, pk.err.Error()
				if h.transportRetryExhausted(trace, attempt) || r.Context().Err() != nil {
					break
				}
				h.mildBackoff(r.Context(), attempt)
				continue
			}
			mm, global := h.modelGuard(a, model, pk.model, "responses", skey)
			if mm && h.Cfg != nil && h.Cfg.StrictModelMatch {
				_ = rs.Body.Close()
				h.Pool.ReleaseModel(a, model)
				h.releaseBusySlot(model)
				h.noteAttemptOutcome(model, gateSkip)
				lastStatus, lastBody = http.StatusBadGateway, modelMismatchJSON(model, pk.model)
				trace.finishAttempt(http.StatusBadGateway, "model_mismatch", "上游把模型 "+model+" 换成了 "+pk.model)
				h.logCall(a, model, http.StatusBadGateway, time.Since(started), "模型回落，丢弃并换号")
				h.recordModelMismatch(r, "responses", a, model, pk.model, 0, started)
				if global || attempt >= h.attemptLimit() {
					break
				}
				continue
			}
			trace.finishAttempt(http.StatusOK, "", "")
			acc, resp, stream, peek = a, rs, st, pk
			served, mismatch = pk.model, mm
			break
		}
		body := rs.BodyText()
		h.Pool.ReleaseModel(a, model)
		lastStatus, lastBody = rs.Status, body
		fault := pool.Classify(rs.Status, body)
		trace.finishAttempt(rs.Status, faultKind(fault), body)
		h.Pool.ReportFailureRetryAfter(a, rs.Status, body, skey, model, retryAfterOf(rs.Header))
		h.releaseBusySlot(model)
		h.noteAttemptOutcome(model, noteAttemptFaultKind(pool.Classify(rs.Status, body)))
		if !shouldRetryFault(fault) || h.retryBudgetExhausted(trace, attempt, fault) {
			break
		}
		if pool.BusyFault(fault) {
			h.busyBackoff(r.Context(), model, attempt)
		} else {
			h.mildBackoff(r.Context(), attempt)
		}
	}
	if resp == nil {
		if lastStatus == 0 {
			lastStatus = http.StatusBadGateway
		}
		h.fail(w, r, "responses", model, acc, lastStatus, lastBody, started)
		return
	}
	h.releaseBusySlot(model)
	h.noteAttemptOutcome(model, gateOK)
	defer h.Pool.ReleaseModel(acc, model)
	defer resp.Body.Close()

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("X-Loomy-Account", acc.Name)
	if served != "" {
		w.Header().Set("X-Loomy-Served-Model", served)
	}
	if mismatch {
		w.Header().Set("X-Loomy-Model-Mismatch", "1")
	}
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	emit := func(ev bridge.SSEEvent) {
		buf, err := json.Marshal(ev.Data)
		if err != nil {
			return
		}
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Name, buf)
		if flusher != nil {
			flusher.Flush()
		}
	}

	// 回包的 model 已被核对过；翻译层用实际执行的模型，别把请求名伪装成结果。
	shown := model
	if served != "" {
		shown = served
	}
	st := bridge.NewResponsesStreamer(shown, "")
	for _, ev := range st.Start() {
		emit(ev)
	}
	for _, obj := range peek.frames {
		for _, ev := range st.Feed(obj) {
			emit(ev)
		}
	}
	if !peek.eof {
		for {
			obj, ok, err := stream.Next()
			if err != nil || !ok {
				break
			}
			for _, ev := range st.Feed(obj) {
				emit(ev)
			}
		}
	}
	for _, ev := range st.Finish() {
		emit(ev)
	}

	pts, prompt, completion, reasoning := usageParts(st.Usage())
	h.Pool.ReportSuccess(acc, skey, model, pts)
	rec := usage.Record{
		Account: acc.Name, Model: model, Kind: "responses", Stream: true, Status: 200,
		Prompt: prompt, Completion: completion, Reasoning: reasoning, Points: pts,
		LatencyMs: time.Since(started).Milliseconds(),
		ClientIP:  clientIP(r), UserAgent: ua(r),
		ServedModel: served, ModelMismatch: mismatch,
	}
	fillAttemptTraceT(trace, &rec)
	h.record(rec)
	h.logStream(acc, model, time.Since(started), 0, completion, reasoning, pts)
}

// anthropicMessages POST /v1/messages。
func (h *Handler) anthropicMessages(w http.ResponseWriter, r *http.Request) {
	req, err := readJSON(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "请求体解析失败: "+err.Error(), "invalid_request_error")
		return
	}
	msgs, _ := req["messages"].([]any)
	if len(msgs) == 0 {
		writeAnthropicErr(w, http.StatusBadRequest, "messages 不能为空")
		return
	}
	chatReq := bridge.ToOpenAI(req)
	model := h.resolveModel(r.Context(), chatReq)
	chatReq["model"] = model
	if h.imageOnlyModel(r.Context(), model) {
		writeAnthropicErr(w, http.StatusBadRequest,
			"模型 "+model+" 只支持图像生成，不能用于对话；请改调 POST /v1/images/generations")
		return
	}
	if h.Cfg != nil && h.Cfg.StrictModelCheck && !h.catalogHas(r.Context(), model) {
		writeAnthropicErr(w, http.StatusNotFound,
			"上游没有模型 "+strings.TrimPrefix(model, "imodel/")+"；可用模型见 GET /v1/models")
		return
	}
	if h.Pool.ModelDead(model) {
		writeAnthropicErr(w, http.StatusNotFound, deadModelMessage(model))
		return
	}
	skey := pool.SessionKey(chatReq)
	extra := headerExtras(r, req)

	started := time.Now()
	if truthy(req["stream"]) {
		h.anthropicStream(w, r, chatReq, model, skey, extra)
		return
	}
	obj, status, err := h.collectStream(r.Context(), chatReq, model, skey, extra)
	if err != nil {
		var mmErr *modelMismatchError
		if errors.As(err, &mmErr) {
			h.recordModelMismatch(r, "messages", nil, mmErr.requested, mmErr.served, 0, started)
		}
		h.noteFail(r, "messages", model, nil, status, err.Error(), started)
		writeAnthropicErr(w, status, err.Error())
		return
	}
	writeJSON(w, bridge.ToAnthropic(obj, model))
}

// anthropicStream Anthropic SSE 输出。
func (h *Handler) anthropicStream(w http.ResponseWriter, r *http.Request, chatReq map[string]any, model, skey string, extra map[string]string) {
	started := time.Now()
	sreq := cloneMap(chatReq)
	sreq["stream"] = true

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")

	// 先占好账号与响应头，避免把错误当成 SSE 发出去。
	var tried []string
	var acc *pool.Account
	var resp *upstream.Response
	var stream *SSEStream
	var peek peekedSSE
	var served string
	var mismatch bool
	var lastStatus int
	var lastBody string
	trace := traceFrom(r)
	for attempt := 0; attempt <= h.maxAttempts(); attempt++ {
		a, err := h.acquireWithGrace(r.Context(), tried, model, skey)
		if err != nil {
			if len(tried) == 0 {
				st := acquireFailStatus(err)
				h.noteFail(r, "messages", model, nil, st, err.Error(), started)
				writeAnthropicErr(w, st, err.Error())
				return
			}
			break
		}
		tried = append(tried, a.Name)
		acc = a
		trace.beginAccount(a)
		rs, err := h.Upstream.Do(r.Context(), http.MethodPost, "chat/completions", a.Session, sreq, extra)
		if err != nil {
			h.Pool.ReleaseModel(a, model)
			if upstream.IsNoProxyExit(err) {
				h.releaseBusySlot(model)
				trace.finishAttempt(http.StatusServiceUnavailable, "no_proxy_exit", err.Error())
				lastStatus, lastBody = http.StatusServiceUnavailable, err.Error()
				break
			}
			h.Pool.ReportFailure(a, 0, err.Error(), skey, model)
			h.releaseBusySlot(model)
			h.noteAttemptOutcome(model, transportOutcome(err))
			trace.finishAttempt(0, errKindOf(err), err.Error())
			lastStatus, lastBody = http.StatusBadGateway, err.Error()
			if h.transportRetryExhausted(trace, attempt) || r.Context().Err() != nil {
				break
			}
			h.mildBackoff(r.Context(), attempt)
			continue
		}
		if rs.Status == http.StatusOK {
			st := newSSEStream(rs.Body)
			pk := peekSSEModel(st, 3)
			if pk.err != nil && len(pk.frames) == 0 {
				_ = rs.Body.Close()
				h.Pool.ReleaseModel(a, model)
				h.Pool.ReportFailure(a, 0, pk.err.Error(), skey, model)
				h.releaseBusySlot(model)
				h.noteAttemptOutcome(model, transportOutcome(pk.err))
				trace.finishAttempt(http.StatusBadGateway, errKindOf(pk.err), pk.err.Error())
				lastStatus, lastBody = http.StatusBadGateway, pk.err.Error()
				if h.transportRetryExhausted(trace, attempt) || r.Context().Err() != nil {
					break
				}
				h.mildBackoff(r.Context(), attempt)
				continue
			}
			mm, global := h.modelGuard(a, model, pk.model, "messages", skey)
			if mm && h.Cfg != nil && h.Cfg.StrictModelMatch {
				_ = rs.Body.Close()
				h.Pool.ReleaseModel(a, model)
				h.releaseBusySlot(model)
				h.noteAttemptOutcome(model, gateSkip)
				lastStatus, lastBody = http.StatusBadGateway, modelMismatchMessage(model, pk.model)
				trace.finishAttempt(http.StatusBadGateway, "model_mismatch", "上游把模型 "+model+" 换成了 "+pk.model)
				h.logCall(a, model, http.StatusBadGateway, time.Since(started), "模型回落，丢弃并换号")
				h.recordModelMismatch(r, "messages", a, model, pk.model, 0, started)
				if global || attempt >= h.attemptLimit() {
					break
				}
				continue
			}
			trace.finishAttempt(http.StatusOK, "", "")
			acc, resp, stream, peek = a, rs, st, pk
			served, mismatch = pk.model, mm
			break
		}
		body := rs.BodyText()
		h.Pool.ReleaseModel(a, model)
		lastStatus, lastBody = rs.Status, body
		fault := pool.Classify(rs.Status, body)
		trace.finishAttempt(rs.Status, faultKind(fault), body)
		h.Pool.ReportFailureRetryAfter(a, rs.Status, body, skey, model, retryAfterOf(rs.Header))
		h.releaseBusySlot(model)
		h.noteAttemptOutcome(model, noteAttemptFaultKind(pool.Classify(rs.Status, body)))
		if !shouldRetryFault(fault) || h.retryBudgetExhausted(trace, attempt, fault) {
			break
		}
		if pool.BusyFault(fault) {
			h.busyBackoff(r.Context(), model, attempt)
		} else {
			h.mildBackoff(r.Context(), attempt)
		}
	}
	if resp == nil {
		if lastStatus == 0 {
			lastStatus = http.StatusBadGateway
		}
		h.noteFail(r, "messages", model, nil, lastStatus, lastBody, started)
		writeAnthropicErr(w, lastStatus, lastBody)
		return
	}
	h.releaseBusySlot(model)
	h.noteAttemptOutcome(model, gateOK)
	defer h.Pool.ReleaseModel(acc, model)
	defer resp.Body.Close()

	if served != "" {
		w.Header().Set("X-Loomy-Served-Model", served)
	}
	if mismatch {
		w.Header().Set("X-Loomy-Model-Mismatch", "1")
	}
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	emit := func(ev bridge.Event) {
		buf, err := json.Marshal(ev.Data)
		if err != nil {
			return
		}
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Name, buf)
		if flusher != nil {
			flusher.Flush()
		}
	}

	shown := model
	if served != "" {
		shown = served
	}
	st := bridge.NewStreamTranslator(shown, "")
	for _, ev := range st.Start() {
		emit(ev)
	}
	for _, obj := range peek.frames {
		for _, ev := range st.Feed(obj) {
			emit(ev)
		}
	}
	if !peek.eof {
		for {
			obj, ok, err := stream.Next()
			if err != nil || !ok {
				break
			}
			for _, ev := range st.Feed(obj) {
				emit(ev)
			}
		}
	}
	for _, ev := range st.Finish() {
		emit(ev)
	}

	pts, prompt, completion, reasoning := usageParts(st.Usage())
	h.Pool.ReportSuccess(acc, skey, model, pts)
	rec := usage.Record{
		Account: acc.Name, Model: model, Kind: "messages", Stream: true, Status: 200,
		Prompt: prompt, Completion: completion, Reasoning: reasoning, Points: pts,
		LatencyMs: time.Since(started).Milliseconds(),
		ClientIP:  clientIP(r), UserAgent: ua(r),
		ServedModel: served, ModelMismatch: mismatch,
	}
	fillAttemptTraceT(trace, &rec)
	h.record(rec)
}

// passthrough 图片 / 向量等固定上游端点。
func (h *Handler) passthrough(suffix, kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "读取请求体失败", "invalid_request_error")
			return
		}
		var payload map[string]any
		if len(body) > 0 {
			if err := json.Unmarshal(body, &payload); err != nil {
				writeErr(w, http.StatusBadRequest, "请求体不是合法 JSON", "invalid_request_error")
				return
			}
		}
		model := h.resolveModel(r.Context(), payload)
		if h.rejectUnknownModel(w, model) {
			return
		}

		started := time.Now()
		var tried []string
		var lastAcc *pool.Account
		var lastStatus int
		var lastBody string
		trace := traceFrom(r)
		for attempt := 0; attempt <= h.maxAttempts(); attempt++ {
			acc, err := h.acquireWithGrace(r.Context(), tried, model, "")
			if err != nil {
				if len(tried) == 0 {
					h.fail(w, r, kind, model, nil, acquireFailStatus(err), err.Error(), started)
					return
				}
				break
			}
			tried = append(tried, acc.Name)
			lastAcc = acc
			trace.beginAccount(acc)
			resp, err := h.Upstream.Do(r.Context(), http.MethodPost, suffix, acc.Session, payload, nil)
			if err != nil {
				h.Pool.ReleaseModel(acc, model)
				if upstream.IsNoProxyExit(err) {
					h.releaseBusySlot(model)
					trace.finishAttempt(http.StatusServiceUnavailable, "no_proxy_exit", err.Error())
					lastStatus, lastBody = http.StatusServiceUnavailable, err.Error()
					break
				}
				h.Pool.ReportFailure(acc, 0, err.Error(), "", model)
				h.releaseBusySlot(model)
				h.noteAttemptOutcome(model, transportOutcome(err))
				trace.finishAttempt(0, errKindOf(err), err.Error())
				lastStatus, lastBody = http.StatusBadGateway, err.Error()
				if h.transportRetryExhausted(trace, attempt) || r.Context().Err() != nil {
					break
				}
				h.mildBackoff(r.Context(), attempt)
				continue
			}
			out := resp.BodyText()
			h.Pool.ReleaseModel(acc, model)
			if resp.Status == http.StatusOK {
				var obj map[string]any
				usageObj := map[string]any{}
				served := ""
				if json.Unmarshal([]byte(out), &obj) == nil {
					usageObj, _ = obj["usage"].(map[string]any)
					served = str(obj["model"])
				}
				// embeddings / images 也可能被上游静默换模型；响应里带 model 就核对，
				// 不带（多数生图响应）则无法判断，按未知放行。
				pts, prompt, completion, reasoning := usageParts(usageObj)
				mismatch, global := h.modelGuard(acc, model, served, kind, "")
				if mismatch && h.Cfg != nil && h.Cfg.StrictModelMatch {
					lastStatus, lastBody = http.StatusBadGateway, modelMismatchJSON(model, served)
					trace.finishAttempt(http.StatusBadGateway, "model_mismatch", "上游把模型 "+model+" 换成了 "+served)
					h.logCall(acc, model, http.StatusBadGateway, time.Since(started), "模型回落，丢弃并换号")
					h.recordModelMismatch(r, kind, acc, model, served, pts, started)
					if global || attempt >= h.attemptLimit() {
						break
					}
					continue
				}
				trace.finishAttempt(http.StatusOK, "", "")
				h.releaseBusySlot(model)
				h.noteAttemptOutcome(model, gateOK)
				h.Pool.ReportSuccess(acc, "", model, pts)
				rec := usage.Record{
					Account: acc.Name, Model: model, Kind: kind, Status: 200,
					Prompt: prompt, Completion: completion, Reasoning: reasoning, Points: pts,
					LatencyMs: time.Since(started).Milliseconds(),
					ClientIP:  clientIP(r), UserAgent: ua(r),
					ServedModel: served, ModelMismatch: mismatch,
				}
				fillAttemptTraceT(trace, &rec)
				h.record(rec)
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.Header().Set("X-Loomy-Account", acc.Name)
				if served != "" {
					w.Header().Set("X-Loomy-Served-Model", served)
				}
				if mismatch {
					w.Header().Set("X-Loomy-Model-Mismatch", "1")
				}
				w.WriteHeader(200)
				_, _ = io.WriteString(w, out)
				return
			}
			lastStatus, lastBody = resp.Status, out
			fault := pool.Classify(resp.Status, out)
			trace.finishAttempt(resp.Status, faultKind(fault), out)
			h.Pool.ReportFailureRetryAfter(acc, resp.Status, out, "", model, retryAfterOf(resp.Header))
			h.releaseBusySlot(model)
			h.noteAttemptOutcome(model, noteAttemptFaultKind(pool.Classify(resp.Status, out)))
			if !shouldRetryFault(fault) || h.retryBudgetExhausted(trace, attempt, fault) {
				break
			}
			if pool.BusyFault(fault) {
				h.busyBackoff(r.Context(), model, attempt)
			} else {
				h.mildBackoff(r.Context(), attempt)
			}
		}
		if lastStatus == 0 {
			lastStatus = http.StatusBadGateway
		}
		h.fail(w, r, kind, model, lastAcc, lastStatus, lastBody, started)
	}
}

// search POST /v1/search（内置联网检索，只读，不占账号额度）。
func (h *Handler) search(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	payload, err := readJSON(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "请求体解析失败", "invalid_request_error")
		return
	}
	session := h.anySession()
	if session == "" {
		h.fail(w, r, "search", "", nil, http.StatusServiceUnavailable, "没有可用账号", started)
		return
	}
	obj, status, err := h.Upstream.Search(r.Context(), session, payload)
	if err != nil {
		h.fail(w, r, "search", "", nil, http.StatusBadGateway, err.Error(), started)
		return
	}
	if status != 200 {
		h.fail(w, r, "search", "", nil, status, toJSON(obj), started)
		return
	}
	writeJSON(w, obj)
}

// ---------------------------------------------------------------- 工具函数

func (h *Handler) resolveModel(ctx context.Context, payload map[string]any) string {
	model := str(payload["model"])
	if model == "" {
		model = h.Cfg.DefaultModel
	}
	if h.Cfg.StripPrefix {
		// 接受 "imodel/spark-x" 形态；上游本身也用 provider/model，
		// 所以只在缺前缀时补，不强行剥掉。
		//
		// 但不能无脑补：上游 /models 现在给的是裸 id（spark-x、DeepSeek-V4.1-Flash），
		// 我们对外的 /v1/models 原样透出这些 id；如果这里再补 imodel/，上游认不出
		// 就会**静默回落到默认模型**（客户端以为在用 spark-x，实际扣的是 DeepSeek 的
		// 积分，且响应里 model 字段会变）。所以已知的裸 id 一律不补前缀。
		if !strings.Contains(model, "/") && !h.knownModel(ctx, model) {
			model = "imodel/" + model
		}
	}
	// 已知别名 → 目录里的真实 id（如官方 1017 id → 上游简写 id）。
	// 放在补前缀之后：别名表两边都归一化过，不依赖 imodel/ 前缀。
	model = canonicalModelFrom(model, h.catalog(ctx), h.ModelAliases)
	if payload != nil {
		payload["model"] = model
		// 只有 image_tag_models 白名单里的模型才转 <image_base64> 标记，其余透传 image_url
		// （见 imgtag.go 的实测依据）。
		rewriteImageTags(payload, model, h.Cfg.ImageTagModels)
		liftMaxTokens(payload)
	}
	return model
}

// catalog 取模型目录，**只读缓存**：对话热路径不该为了一次类型判断去等一趟上游。
// 缓存由启动预热（WarmCatalog）、/v1/models 与面板查询填充；缓存过期时
// ModelCache 会返回上一份目录，所以预热过就有类型信息可用。
func (h *Handler) catalog(ctx context.Context) []config.Model {
	if h.Models == nil {
		return nil
	}
	return h.Models.Get(ctx, "")
}

// WarmCatalog 用任一可用登录态把模型目录拉进缓存，返回条目数。
//
// 必须在启动时调一次（见 cmd/server）：knownModel（裸 id 不补前缀）与
// imageOnlyModel（图像模型不进对话端点）都依赖目录里的元数据，冷缓存下
// 两者都会误判，而上游对认不出的模型名不会报错——它静默回落到默认模型
// （实测响应里 model 变成 DeepSeek-V4.1-Flash，扣的是默认模型的积分）。
func (h *Handler) WarmCatalog(ctx context.Context) int {
	if h.Models == nil {
		return 0
	}
	return len(h.Models.Get(ctx, h.anySession()))
}

// knownModel 判断裸 id 是否就是上游目录里的模型（命中则不补 imodel/ 前缀）。
// 目录拉不到时返回 false，退回旧的补前缀行为。
func (h *Handler) knownModel(ctx context.Context, id string) bool {
	// 这里必须用**精确**匹配：目录里是 imodel/spark-x 时，裸 spark-x 仍需补前缀，
	// 否则会把一个上游不一定认的裸 id 直接送出去。宽松匹配只用于放行校验
	// （catalogHas），两者语义不同。
	for _, m := range h.catalog(ctx) {
		if m.ID == id {
			return true
		}
	}
	return false
}

// imageOnlyModel 判断模型是否只能走生图端点（上游目录里 type=image）。
// 目录拉不到时返回 false：宁可放行让上游自己判定，也不臆测模型类型。
func (h *Handler) imageOnlyModel(ctx context.Context, model string) bool {
	id := strings.TrimPrefix(model, "imodel/")
	for _, m := range h.catalog(ctx) {
		if strings.EqualFold(m.ID, id) {
			return m.IsImage()
		}
	}
	return false
}

// deadModelMessage 模型已被上游判定「暂未开放 / 已下架」时的提示。
func deadModelMessage(model string) string {
	return "模型 " + model + " 在上游不可用（404 已下架 / 暂未开放），已从模型列表隐藏；" +
		"可等它重新上架或改用其它模型"
}

// catalogHas 判断模型是否在上游目录里（`imodel/` 前缀与大小写不敏感）。
// 目录为空（还没预热、也没兜底表）时返回 true：宁可放行，也不能因为没查到目录
// 就把所有请求 404 掉。
func (h *Handler) catalogHas(ctx context.Context, model string) bool {
	if h.Models == nil {
		return true
	}
	list := h.Models.Cached()
	if len(list) == 0 {
		return true // 目录还没拉到：放行，由上游自己判
	}
	return h.catalogMatch(model, list)
}

// rejectUnknownModel 目录里没有这个模型就直接 404（OpenAI 形态），不打上游。
//
// 为什么必须拦：Loomy 对**认不出的模型名**不报错，而是静默用默认模型执行并照常
// 返回 200（实测 `no-such-model-xyz` → `"model":"DeepSeek-V4.1-Flash"`，按默认
// 模型扣分）。不拦的话客户端会拿到一个"成功"的错答案，账单也对不上——比 404 更糟。
// 返回 true 表示已经写过响应。
func (h *Handler) rejectUnknownModel(w http.ResponseWriter, model string) bool {
	if h.Cfg == nil || !h.Cfg.StrictModelCheck || model == "" {
		return false
	}
	if h.catalogHas(context.Background(), model) {
		return false
	}
	// 文案里用客户端原本写的名字（resolveModel 可能补过 imodel/ 前缀，回显前缀
	// 会让用户以为是自己的模型名写错了）。
	writeErr(w, http.StatusNotFound,
		"上游没有模型 "+strings.TrimPrefix(model, "imodel/")+"；可用模型见 GET /v1/models",
		"not_found_error")
	return true
}

// rejectDeadModel 模型处于「已下架」台账内就直接回 404（OpenAI 形态），不打上游。
// 返回 true 表示已经写过响应。
func (h *Handler) rejectDeadModel(w http.ResponseWriter, model string) bool {
	if h.Pool == nil || !h.Pool.ModelDead(model) {
		return false
	}
	writeErr(w, http.StatusNotFound, deadModelMessage(model), "not_found_error")
	return true
}

// rejectImageModel 图像模型被当对话模型用时的 400（OpenAI 形态）。
func rejectImageModel(w http.ResponseWriter, model string) {
	writeErr(w, http.StatusBadRequest,
		"模型 "+model+" 只支持图像生成，不能用于对话；请改调 POST /v1/images/generations",
		"invalid_request_error")
}

func (h *Handler) record(r usage.Record) {
	if h.Ledger != nil {
		h.Ledger.Record(r)
	}
	// 代理池 token 统计：Do 里已按状态记过成功（Requests/Success），这里按本次实际
	// 出口地址补记 usage token（只在成功记录上补，失败不补）。
	if r.Status == http.StatusOK && r.Proxy != "" && h.Upstream != nil {
		h.Upstream.NoteProxySuccessAddr(r.Proxy, r.Prompt+r.Completion)
	}
}

// fillAttemptTrace 把本次请求的换号重试轨迹（ctx 里的 attemptTrace）写进记录。
func fillAttemptTrace(ctx context.Context, r *usage.Record) {
	if t, _ := ctx.Value(attemptTraceKey{}).(*attemptTrace); t != nil {
		fillAttemptTraceT(t, r)
	}
}

// fillAttemptTraceT 同 fillAttemptTrace，但直接拿 trace（内层函数只有 ctx 时用上面那个）。
func fillAttemptTraceT(t *attemptTrace, r *usage.Record) {
	if t == nil {
		return
	}
	// 本次请求累计 usage token（代理池吞吐统计用；withAuth 的 EndRequest 读它）。
	t.addTokens(r.Prompt + r.Completion)
	if t.proxyAddr != "" {
		r.Proxy = t.proxyAddr
	}
	attempts, trail := t.snapshot()
	if attempts == 0 {
		return
	}
	r.Attempts = attempts
	r.Trail = trail
}

// noteFail 记一条失败台账。失败不进台账的话，「请求记录」页只剩成功，
// 排障只能翻 stderr。
func (h *Handler) noteFail(r *http.Request, kind, model string, acc *pool.Account, status int, body string, started time.Time) {
	if status == 0 {
		status = http.StatusBadGateway
	}
	// 调用方在等待期间自己断开（客户端 30s/60s 超时）时，别把账记成「上游 502」：
	// 上游只是慢，换号重试也送不回去。按 nginx 约定记 499（调用方取消）。
	if status == http.StatusBadGateway && callerGone(r, body) {
		status = 499
		body = "调用方已断开（客户端超时或主动取消），未等到上游响应: " + body
	}
	name := ""
	if acc != nil {
		name = acc.Name
	}
	rec := usage.Record{
		Account: name, Model: model, Kind: kind, Status: status,
		LatencyMs: time.Since(started).Milliseconds(),
		ClientIP:  clientIP(r), UserAgent: ua(r), Error: truncate(body, 300),
		ToolsDeclared: toolsDeclared(r),
	}
	fillAttemptTrace(r.Context(), &rec)
	h.record(rec)
	if h.Cfg != nil && h.Cfg.LogRequests {
		attempts := 1
		if t := traceFrom(r); t != nil {
			if n, _ := t.snapshot(); n > 0 {
				attempts = n
			}
		}
		reason := pool.FaultMessage(body)
		if reason == "" {
			reason = body
		}
		h.logCall(acc, model, status, time.Since(started),
			fmt.Sprintf("最终失败（%d 次尝试）：%s", attempts, truncate(reason, 80)))
	}
}

// callerGone 这次失败是不是「调用方自己断开 / 超时」造成的：入站请求 ctx 已结束，
// 且错误文本就是 ctx 取消（不是上游返回的状态码）。
//
// Go 的 http.Server 只在入站连接关闭时取消请求 ctx；上游慢/断流不会动它。
func callerGone(r *http.Request, body string) bool {
	if r == nil || r.Context().Err() == nil {
		return false
	}
	return strings.Contains(body, "context canceled") || strings.Contains(body, "context deadline exceeded")
}

// fail 记失败台账并回写上游错误体。
func (h *Handler) fail(w http.ResponseWriter, r *http.Request, kind, model string, acc *pool.Account, status int, body string, started time.Time) {
	h.noteFail(r, kind, model, acc, status, body, started)
	h.writeUpstreamError(w, status, body)
}

func (h *Handler) logCall(acc *pool.Account, model string, status int, d time.Duration, note string) {
	if !h.Cfg.LogRequests {
		return
	}
	name := "-"
	if acc != nil {
		name = acc.Name
	}
	seq := h.reqSeq.Add(1)
	log.Printf("| #%03d | %s | %-11s | %3d | %s | %6dms | %s |",
		seq, time.Now().Format("15:04:05"), truncate(model, 11), status,
		truncate(name, 20), d.Milliseconds(), note)
}

func (h *Handler) logStream(acc *pool.Account, model string, d time.Duration, ttfbMs, completion, reasoning, pts int64) {
	if !h.Cfg.LogRequests {
		return
	}
	seq := h.reqSeq.Add(1)
	rate := "-"
	if gen := d.Milliseconds() - ttfbMs; gen > 0 && completion > 0 {
		rate = fmt.Sprintf("%.1ftok/s", float64(completion)/float64(gen)*1000)
	}
	name := "-"
	if acc != nil {
		name = acc.Name
	}
	extra := ""
	if reasoning > 0 {
		extra = fmt.Sprintf(" think=%d", reasoning)
	}
	log.Printf("| #%03d | %s | %-11s | stream | 200 | %s | TTFB=%dms | tok=%d%s | %s | total=%s |",
		seq, time.Now().Format("15:04:05"), truncate(model, 11), truncate(name, 20),
		ttfbMs, completion, extra, rate, d.Round(time.Millisecond))
	_ = pts
}

func (h *Handler) writeUpstreamError(w http.ResponseWriter, status int, body string) {
	if status == http.StatusTooManyRequests {
		// 上游繁忙 429 自身不带 Retry-After；补一个 2s 建议值，
		// 方便遵守该头的 SDK 退避后再试，避免立刻补打同一波拥塞。
		w.Header().Set("Retry-After", "2")
	}
	// 上游错误体尽量原样透传（信息量比自造的大）。
	var obj map[string]any
	if err := json.Unmarshal([]byte(body), &obj); err == nil && obj != nil {
		if _, ok := obj["error"]; ok {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(status)
			writeJSON(w, obj)
			return
		}
	}
	if status == 0 {
		status = http.StatusBadGateway
	}
	writeErr(w, status, truncate(body, 800), "upstream_error")
}

// SSEStream SSE 增量读取器。
type SSEStream struct {
	body    io.Reader
	buf     []byte
	eof     bool
	sawDone bool
}

func newSSEStream(body io.Reader) *SSEStream {
	return &SSEStream{body: body, buf: make([]byte, 0, 16<<10)}
}

// NewSSEStream 导出给面板测活复用同一套 SSE 解析（上游对久无响应的非流式请求
// 约 60s 就回 504，测活也必须走流式取数再聚合）。
func NewSSEStream(body io.Reader) *SSEStream { return newSSEStream(body) }

// Next 读下一个 data 帧；ok=false 表示流结束。
func (s *SSEStream) Next() (map[string]any, bool, error) {
	tmp := make([]byte, 8<<10)
	for {
		// 从缓冲里切出一行
		if i := indexByte(s.buf, '\n'); i >= 0 {
			line := trimCR(s.buf[:i])
			s.buf = s.buf[i+1:]
			if obj, done, ok := parseSSELine(line); ok {
				if done {
					s.sawDone = true
					return nil, false, nil
				}
				return obj, true, nil
			}
			continue
		}
		if s.eof {
			if len(s.buf) > 0 {
				line := trimCR(s.buf)
				s.buf = s.buf[:0]
				if obj, done, ok := parseSSELine(line); ok {
					if done {
						s.sawDone = true
						return nil, false, nil
					}
					return obj, true, nil
				}
			}
			return nil, false, nil
		}
		n, err := s.body.Read(tmp)
		if n > 0 {
			s.buf = append(s.buf, tmp[:n]...)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				s.eof = true
				continue
			}
			return nil, false, err
		}
	}
}

func parseSSELine(line []byte) (map[string]any, bool, bool) {
	if !hasPrefix(line, "data:") {
		return nil, false, false
	}
	payload := trimSpace(line[5:])
	if len(payload) == 0 {
		return nil, false, false
	}
	if string(payload) == "[DONE]" {
		return nil, true, true
	}
	var obj map[string]any
	if err := json.Unmarshal(payload, &obj); err != nil {
		return nil, false, false
	}
	return obj, false, true
}

// toolsKey 把入站 tools 声明数带进 request context，供 noteFail 组失败记录用。
type toolsKey struct{}

func toolsDeclared(r *http.Request) int {
	n, _ := r.Context().Value(toolsKey{}).(int)
	return n
}

// declTools 入站 body 顶层 tools 的个数——只数个数，不解析工具名与参数。
func declTools(req map[string]any) int {
	tools, _ := req["tools"].([]any)
	return len(tools)
}

// toolCallsIn 数一个 chat.completion 响应或流式帧里 choices[0] 的 tool_calls 个数。
// message 与 delta 都认（与聚合器一致），组包形态也有 []any / []map[string]any 两种：
// 只认一种的路径会恒记 0，停摆率直接翻倍。
func toolCallsIn(obj map[string]any) int {
	choices, _ := obj["choices"].([]any)
	if len(choices) == 0 {
		return 0
	}
	ch, _ := choices[0].(map[string]any)
	msg, _ := ch["message"].(map[string]any)
	if msg == nil {
		msg, _ = ch["delta"].(map[string]any)
	}
	switch calls := msg["tool_calls"].(type) {
	case []any:
		return len(calls)
	case []map[string]any:
		return len(calls)
	}
	return 0
}

// Aggregator 把 SSE 增量聚合成一条完整响应。
type Aggregator struct {
	content strings.Builder
	reason  strings.Builder
	tools   map[int]*toolBuf
	order   []int
	finish  string
	usage   map[string]any
	id      string
	created int64
	model   string
}

type toolBuf struct {
	ID   string
	Name string
	Args strings.Builder
}

func newAggregator() *Aggregator {
	return &Aggregator{tools: map[int]*toolBuf{}, usage: map[string]any{}}
}

// NewAggregator 导出给面板测活复用（把流式增量聚合成一条非流式响应）。
func NewAggregator() *Aggregator { return newAggregator() }

// Feed 吃一个增量。
func (a *Aggregator) Feed(obj map[string]any) {
	if id := str(obj["id"]); id != "" {
		a.id = id
	}
	if m := str(obj["model"]); m != "" {
		a.model = m
	}
	if c, ok := obj["created"].(float64); ok && c > 0 {
		a.created = int64(c)
	}
	if u, ok := obj["usage"].(map[string]any); ok && len(u) > 0 {
		for k, v := range u {
			a.usage[k] = v
		}
	}
	choices, _ := obj["choices"].([]any)
	if len(choices) == 0 {
		return
	}
	ch, _ := choices[0].(map[string]any)
	if fr := str(ch["finish_reason"]); fr != "" {
		a.finish = fr
	}
	delta, _ := ch["delta"].(map[string]any)
	if delta == nil {
		delta, _ = ch["message"].(map[string]any)
	}
	if delta == nil {
		return
	}
	if t := str(delta["content"]); t != "" {
		a.content.WriteString(t)
	}
	if r := str(delta["reasoning_content"]); r != "" {
		a.reason.WriteString(r)
	}
	if calls, ok := delta["tool_calls"].([]any); ok {
		for _, raw := range calls {
			call, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			idx, _ := intOf(call["index"])
			buf, exists := a.tools[idx]
			if !exists {
				buf = &toolBuf{}
				a.tools[idx] = buf
				a.order = append(a.order, idx)
			}
			if id := str(call["id"]); id != "" {
				buf.ID = id
			}
			fn, _ := call["function"].(map[string]any)
			if name := str(fn["name"]); name != "" {
				buf.Name = name
			}
			if args := str(fn["arguments"]); args != "" {
				buf.Args.WriteString(args)
			}
		}
	}
}

// Usage 累积的 usage。
func (a *Aggregator) Usage() map[string]any { return a.usage }

// Result 拼出非流式响应。
func (a *Aggregator) Result(model string) map[string]any {
	content := a.content.String()
	msg := map[string]any{"role": "assistant", "content": content}
	if r := a.reason.String(); r != "" {
		msg["reasoning_content"] = r
	}
	if len(a.order) > 0 {
		sort.Ints(a.order)
		calls := make([]any, 0, len(a.order))
		for _, idx := range a.order {
			buf := a.tools[idx]
			if buf.Name == "" {
				continue
			}
			id := buf.ID
			if id == "" {
				id = "call_" + randomHex(6)
			}
			args := buf.Args.String()
			if args == "" {
				args = "{}"
			}
			calls = append(calls, map[string]any{
				"id": id, "type": "function",
				"function": map[string]any{"name": buf.Name, "arguments": args},
			})
		}
		if len(calls) > 0 {
			msg["tool_calls"] = calls
			if content == "" {
				msg["content"] = nil
			}
		}
	}
	id := a.id
	if id == "" {
		id = "chatcmpl-" + randomHex(6)
	}
	finish := a.finish
	if finish == "" {
		finish = "stop"
	}
	name := a.model
	if name == "" {
		name = model
	}
	created := a.created
	if created == 0 {
		created = time.Now().Unix()
	}
	return map[string]any{
		"id": id, "object": "chat.completion", "created": created, "model": name,
		"choices": []any{map[string]any{
			"index": 0, "message": msg, "logprobs": nil, "finish_reason": finish,
		}},
		"usage": a.usage,
	}
}

// headerExtras 从请求体里摘出归属头参数（ChatId / MsgId / TurnId / purpose）。
func headerExtras(r *http.Request, payload map[string]any) map[string]string {
	extra := map[string]string{}
	for _, pair := range [][2]string{
		{"chat_id", "ChatId"}, {"msg_id", "MsgId"}, {"turn_id", "TurnId"},
	} {
		if v, ok := payload[pair[0]]; ok {
			if s := str(v); s != "" {
				extra[pair[1]] = s
			}
			delete(payload, pair[0])
		}
	}
	if v, ok := payload["request_purpose"]; ok {
		if s := str(v); s != "" {
			extra["X-Loomy-Request-Purpose"] = s
		}
		delete(payload, "request_purpose")
	}
	// 原生客户端每条执行类请求都带 X-Loomy-Request-Purpose（chat.message /
	// chat.title / kb.vision / image_generate…）。很多第三方客户端不带这个头，
	// 网关按端点补一个默认值，降低“看起来像脚本”的概率；显式传入的优先。
	if extra["X-Loomy-Request-Purpose"] == "" {
		extra["X-Loomy-Request-Purpose"] = "chat.message"
	}
	// 原生每条请求都有 MsgId / TurnId；客户端没给就每次新生成一个 UUID。
	// ChatId 表示会话：若客户端给了会话 id 就用它派生，没有则每请求生成。
	if extra["TurnId"] == "" {
		extra["TurnId"] = account.NewUUID()
	}
	if extra["MsgId"] == "" {
		extra["MsgId"] = account.NewUUID()
	}
	if extra["ChatId"] == "" {
		if cid := conversationID(payload); cid != "" {
			extra["ChatId"] = cid
		} else {
			extra["ChatId"] = account.NewUUID()
		}
	}
	// 客户端自带的 traceparent 优先（保持链路串起来）。
	if tp := r.Header.Get("traceparent"); tp != "" {
		extra["traceparent"] = tp
	}
	return extra
}

// conversationID 从请求体里取会话标识（供 ChatId 派生的稳定来源）。
func conversationID(payload map[string]any) string {
	if payload == nil {
		return ""
	}
	for _, k := range []string{"conversation_id", "conversationId", "chat_id", "chatId", "session_id", "sessionId"} {
		if v, ok := payload[k]; ok {
			if s := str(v); s != "" {
				return s
			}
		}
		if md, ok := payload["metadata"].(map[string]any); ok {
			if v, ok := md[k]; ok {
				if s := str(v); s != "" {
					return s
				}
			}
		}
	}
	return ""
}

func (h *Handler) writeUpstreamErrorPreserving(w http.ResponseWriter, status int, body string) {
	h.writeUpstreamError(w, status, body)
}

// Version 网关版本（发布时由 CI 用 -X 注入）。
var Version = "dev"
