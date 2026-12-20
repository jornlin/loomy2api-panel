// retry.go 换号重试的预算、退避与请求级尝试轨迹。
//
// 口径：
//   - 上游类错误（429「模型服务当前繁忙」、502/503、连接被拒）往往几百毫秒就返回，
//     换一个号大概率就能成功，所以给它单独放大预算（max_retries + busy_retries），
//     并在每次换号之间做一次短退避；
//   - 客户端类错误（400/422 等）同样换号重试（只走 max_retries 基础预算），
//     只有换号一定没用的模型级 404 / 裸 404（FaultNotFound）立即停止；
//   - 记录逐次尝试轨迹（账号 / 上游状态 / 分类 / 耗时），供面板「请求记录」展示与筛选。
package server

import (
	"context"
	"errors"
	"math/rand"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/misakano7545/loomy2api-panel/internal/pool"
	"github.com/misakano7545/loomy2api-panel/internal/usage"
)

// busyRetries 上游类错误额外允许的换号次数。
func (h *Handler) busyRetries() int {
	if h.Cfg == nil {
		return 0
	}
	n := h.Cfg.BusyRetries
	if n < 0 {
		n = 0
	}
	if n > 20 {
		n = 20
	}
	return n
}

// maxAttempts 本请求允许的最大尝试次数（含首次）。
func (h *Handler) maxAttempts() int { return h.attemptLimit() + h.busyRetries() }

// retryBudgetExhausted 在第 attempt 次尝试失败后，判断是否不能再换号了。
//
// 上游类（429/5xx/繁忙）额外消耗 busy_retries 预算，让一次请求能试更多账号，
// 而不是撞满两个号就中断。客户端错误（400/422 等）现在也会换号重试（2026-12-20
// 实测：上游偶尔对单号返回「请求有误，请重试」，换号往往就好），但只用
// max_retries 基础预算；只有「换号一定没用」的模型级 404 / 裸 404 才立即停止。
func (h *Handler) retryBudgetExhausted(attempt int, fault pool.Fault) bool {
	if pool.BusyFault(fault) {
		return attempt >= h.maxAttempts()
	}
	return attempt >= h.attemptLimit()
}

// shouldRetryFault 该故障是否值得 / 允许换号重试。
//
// 关键变化（2026-12-20）：FaultClient（400/422 等）不再 fail-fast，交给基础预算
// 轮转——上游偶尔对单号返回「请求有误，请重试」，换号往往就能成功；
// 只有换号一定没用的模型级 404 / 裸 404（FaultNotFound）立即停止。
func shouldRetryFault(f pool.Fault) bool {
	return !pool.FatalRequest(f) || f == pool.FaultClient
}

// transportRetryExhausted 连接 / 断流类错误（没有上游状态码）也用宽预算：
// 这类失败同样与账号无关，换号重试通常有效。
func (h *Handler) transportRetryExhausted(attempt int) bool {
	return attempt >= h.maxAttempts()
}

// acquireWithGrace 选号失败时短暂等待再试。
//
// 高并发时单号在途上限（max_inflight_per_account）很容易瞬时占满，选号直接
// 返回「没有可用账号」——但几百毫秒后就又有空闲号了。这里只多等约 300ms，
// 让瞬时占满不至于被当成「池子空了」直接 503；真无号时也仅慢 300ms 才失败。
func (h *Handler) acquireWithGrace(ctx context.Context, tried []string, model, skey string) (*pool.Account, error) {
	a, err := h.Pool.Acquire(tried, model, skey)
	if err == nil {
		return a, nil
	}
	for i := 0; i < 2; i++ {
		t := time.NewTimer(time.Duration(120+80*i) * time.Millisecond)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, err
		case <-t.C:
		}
		if a, err = h.Pool.Acquire(tried, model, skey); err == nil {
			return a, nil
		}
	}
	return nil, err
}

// busyBackoff 上游类错误换号前的短退避，带 ±50% 抖动，避免并发请求同步撞上游。
// 尊重请求 ctx：客户端已经断开就不再白等。
func (h *Handler) busyBackoff(ctx context.Context, attempt int) {
	if h.Cfg == nil {
		return
	}
	base := time.Duration(h.Cfg.BusyRetryDelayMS) * time.Millisecond
	if base <= 0 {
		return
	}
	// 轻微递增（第 2 次起 1.5x、2x…），最多放大 4 倍。
	mult := 1.0
	if attempt > 0 {
		mult = 1 + float64(attempt)*0.5
		if mult > 4 {
			mult = 4
		}
	}
	d := time.Duration(float64(base) * mult)
	// ±50% 抖动
	if d > 0 {
		d = time.Duration(float64(d) * (0.5 + rand.Float64()))
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// ---------------------------------------------------------------------------
// 换号重试轨迹：给请求记录/运行日志留下「换了几个号、每次为什么失败」的证据。
//
// 用 context 承载而不是改函数签名：各入口（chat/responses/messages/passthrough）
// 共用同一份 trace，collectStream / anthropicStream / responsesStream 这些内层函数
// 也拿得到，不用层层传参。

type attemptTraceKey struct{}

// attemptTrace 一次请求的尝试轨迹（加锁保护：请求内嵌套路径/探活可能并发）。
type attemptTrace struct {
	mu     sync.Mutex
	trail  []usage.Attempt
	lastAt time.Time
	// started 该次尝试开始时间（account 已占好），finishAttempt 用它算耗时。
}

func traceFrom(r *http.Request) *attemptTrace {
	if r == nil {
		return nil
	}
	t, _ := r.Context().Value(attemptTraceKey{}).(*attemptTrace)
	return t
}

// withAttemptTrace 给入站请求挂一份轨迹（withAuth 之后调用；幂等）。
func withAttemptTrace(r *http.Request) (*http.Request, *attemptTrace) {
	if t := traceFrom(r); t != nil {
		return r, t
	}
	t := &attemptTrace{}
	return r.WithContext(context.WithValue(r.Context(), attemptTraceKey{}, t)), t
}

// beginAccount 记一次账号尝试开始（账号已选好），该尝试在结尾由
// finishAttempt 回填结果。每次 acquire 成功都要调用。
func (t *attemptTrace) beginAccount(acc *pool.Account) {
	if t == nil {
		return
	}
	name := ""
	if acc != nil {
		name = acc.Name
	}
	t.mu.Lock()
	t.trail = append(t.trail, usage.Attempt{Account: name})
	t.lastAt = time.Now()
	t.mu.Unlock()
}

// finishAttempt 回填最近一次尝试的结果。status=0 表示传输/本地错误。
func (t *attemptTrace) finishAttempt(status int, kind, msg string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.trail) == 0 {
		return
	}
	a := &t.trail[len(t.trail)-1]
	if ms := time.Since(t.lastAt).Milliseconds(); ms > 0 {
		a.Ms = ms
	} else if a.Ms == 0 {
		a.Ms = 1
	}
	a.Status = status
	a.Kind = kind
	a.Msg = clipAttemptMsg(msg)
}

// snapshot 取当前轨迹与尝试次数（Attempts 为 nil 时 0）。
func (t *attemptTrace) snapshot() (attempts int, trail []usage.Attempt) {
	if t == nil {
		return 0, nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.trail), append([]usage.Attempt(nil), t.trail...)
}

// faultKind 把 pool.Fault 变成面板可读的短标签。
func faultKind(f pool.Fault) string {
	switch f {
	case pool.FaultQuota:
		return "quota"
	case pool.FaultModelLimit:
		return "model_limit"
	case pool.FaultRateLimit:
		return "rate_limit"
	case pool.FaultNotFound:
		return "not_found"
	case pool.FaultSession:
		return "session"
	case pool.FaultServer:
		return "server"
	case pool.FaultClient:
		return "client"
	case pool.FaultUpstreamBusy:
		return "busy"
	case pool.FaultModelUnavailable:
		return "model_unavailable"
	}
	return "unknown"
}

// errKindOf 把 Go error（网络/解析错误）变成短标签。
func errKindOf(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "canceled"
	}
	return "error"
}

// mildBackoff 非繁忙类错误（400/422 等）换号前的短退避：比 busyBackoff 更短，
// 避免「立即换号」变成对上游的同步补打；带 ±50% 抖动。
func (h *Handler) mildBackoff(ctx context.Context, attempt int) {
	if h.Cfg == nil {
		return
	}
	base := time.Duration(h.Cfg.BusyRetryDelayMS) * time.Millisecond
	if base <= 0 {
		base = 250 * time.Millisecond
	}
	// 取 busy 退避的四分之一（约 60ms 起），封顶 500ms，再带抖动。
	d := base / 4
	if d < 20*time.Millisecond {
		d = 20 * time.Millisecond
	}
	if attempt > 0 {
		mult := 1 + float64(attempt)*0.5
		if mult > 2 {
			mult = 2
		}
		d = time.Duration(float64(d) * mult)
	}
	if d > 500*time.Millisecond {
		d = 500 * time.Millisecond
	}
	if d > 0 {
		d = time.Duration(float64(d) * (0.5 + rand.Float64()))
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// clipAttemptMsg 截断单次尝试的错误原因（按 rune，避免切坏中文），
// 避免归档/面板被上游长报文撑大。
func clipAttemptMsg(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
	r := []rune(s)
	if len(r) <= 160 {
		return s
	}
	return string(r[:160]) + "…"
}
