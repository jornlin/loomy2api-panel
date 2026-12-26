// retry.go 换号重试的预算、退避与请求级尝试轨迹。
//
// 口径：
//   - 上游类错误（429「模型服务当前繁忙」、502/503、连接被拒）往往几百毫秒就返回，
//     给它单独放大预算（max_retries + busy_retries），并在每次换号之间做一次短退避。
//     注意：429「模型服务当前繁忙」是 provider 级全局拥塞（见 busygate.go），换号
//     并不能提高命中率；多试几次的价值在于跨过几十秒的繁忙窗口，重试之间由
//     busyGate 共享错峰，避免并发请求同一秒补打；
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
	"sync/atomic"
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
// 而不是撞满两个号就中断；同时受 busy_retry_budget_ms 总时长约束，避免并发
// 错峰排队 + 多次重试把请求拖进调用方 60s 超时。
// 客户端错误（400/422 等）现在也会换号重试（2026-12-20 实测：上游偶尔对单号
// 返回「请求有误，请重试」，换号往往就好），但只用 max_retries 基础预算；
// 只有「换号一定没用」的模型级 404 / 裸 404 才立即停止。
func (h *Handler) retryBudgetExhausted(t *attemptTrace, attempt int, fault pool.Fault) bool {
	if pool.BusyFault(fault) {
		if attempt >= h.maxAttempts() {
			return true
		}
		if budget := h.busyRetryBudget(); budget > 0 && t != nil && !t.started.IsZero() &&
			time.Since(t.started) >= budget {
			return true
		}
		return false
	}
	return attempt >= h.attemptLimit()
}

// busyRetryBudget 上游类重试的总时长预算（0 = 不限制）。
func (h *Handler) busyRetryBudget() time.Duration {
	if h.Cfg == nil || h.Cfg.BusyRetryBudgetMS <= 0 {
		return 0
	}
	return time.Duration(h.Cfg.BusyRetryBudgetMS) * time.Millisecond
}

// shouldRetryFault 该故障是否值得 / 允许换号重试。
//
// 关键变化（2026-12-20）：FaultClient（400/422 等）不再 fail-fast，交给基础预算
// 轮转——上游偶尔对单号返回「请求有误，请重试」，换号往往就能成功；
// 只有换号一定没用的模型级 404 / 裸 404（FaultNotFound）立即停止。
func shouldRetryFault(f pool.Fault) bool {
	return !pool.FatalRequest(f) || f == pool.FaultClient
}

// transportRetryExhausted 连接 / 断流类错误（没有上游状态码）也用宽预算、
// 同样受 busy_retry_budget_ms 总时长约束。
func (h *Handler) transportRetryExhausted(t *attemptTrace, attempt int) bool {
	if attempt >= h.maxAttempts() {
		return true
	}
	if budget := h.busyRetryBudget(); budget > 0 && t != nil && !t.started.IsZero() &&
		time.Since(t.started) >= budget {
		return true
	}
	return false
}

// errPoolBusy 全池账号都处于「上游繁忙」退避、并在请求预算内等不到恢复：
// 请求层据此回 429「模型服务当前繁忙」而不是 503「没有可用账号」。
var errPoolBusy = errors.New("模型服务当前繁忙，请稍候")

// acquireFailStatus 选号失败时的对外状态码：全池处于上游繁忙退避（预算内没等到
// 恢复）→ 429「模型服务当前繁忙」（writeUpstreamError/writeAnthropicErr 会补
// Retry-After）；其它（池真没可用号）→ 503。
func acquireFailStatus(err error) int {
	if errors.Is(err, errPoolBusy) {
		return http.StatusTooManyRequests
	}
	return http.StatusServiceUnavailable
}

// acquireWithGrace 选号失败时短暂等待再试；并在进入上游前经过全池繁忙降速闸。
//
// 高并发时单号在途上限（max_inflight_per_account）很容易瞬时占满，选号直接
// 返回「没有可用账号」——但几百毫秒后就又有空闲号了。这里只多等约 300ms，
// 让瞬时占满不至于被当成「池子空了」直接 503；真无号时也仅慢 300ms 才失败。
//
// 全池繁忙退避（BusyLadder）：若没有候选是因为「所有号都在 busy 退避里」，
// 不再立刻 503，而是等到最早一个号恢复再选（受请求预算 / ctx 限制）：
// 这正是「上游繁忙波峰中不要在几秒内用 15 次尝试反复打同一批限流号」的落点。
//
// 降速闸（poolgate.go）：当该模型滑动窗口内 429 占比偏高时，限制同时在途的
// 上游尝试数并平滑放行，避免繁忙波峰里 247 个号并发补打放大拥塞。
// 返回的账号已占用一个降速槽位，调用方在本次尝试结束后必须调用 releaseSlot。
func (h *Handler) acquireWithGrace(ctx context.Context, tried []string, model, skey string) (*pool.Account, error) {
	if err := h.acquireBusySlot(ctx, model); err != nil {
		return nil, err
	}
	a, err := h.Pool.Acquire(tried, model, skey)
	if err == nil {
		return a, nil
	}
	for i := 0; i < 2; i++ {
		t := time.NewTimer(time.Duration(120+80*i) * time.Millisecond)
		select {
		case <-ctx.Done():
			t.Stop()
			h.releaseBusySlot(model)
			return nil, err
		case <-t.C:
		}
		if a, err = h.Pool.Acquire(tried, model, skey); err == nil {
			return a, nil
		}
	}
	// 全池 busy 退避：等到最早恢复的号再试（有上限，且尊重 ctx / 请求总预算）。
	// 等待期间先归还降速槽位：否则一个在等恢复的请求会独占（满档时唯一一个）槽位，
	// 把其它本来还能打的请求都堵住。循环等待直到拿到号、预算耗尽或 ctx 取消。
	//
	// 恢复等待看的是「全部账号」而不是排除 tried 之后的名额：本请求把能试的号都
	// 试过一遍后，池里只剩退避中的号——它们退避到期后正是该再试的号（阶梯就是
	// 这么设计的：到期 → 半开探测 → 仍忙则升档）。用 tried 去算恢复等待会得到 0，
	// 于是 1 秒就 429 失败，白等不到恢复。
	// 恢复等待与再选号优先排除 tried：本请求已经打过的号（刚 429 的）在退避
	// 窗口内不能再次选中——退避阶梯的意义就是不让同一请求反复打回同一批号。
	// 只有 tried 把池子试遍、排除后已无任何候选时，才退回从全部号里等最早
	// 恢复的那一个（走完一轮退避的号正是该重试的号），避免 1 秒就 429 失败。
	// 所有候选都已试过（tried 覆盖全池）：此时只能从全部号里等最早恢复的那个
	// 再试（走完一轮退避的号正是该重试的号），否则 1 秒就 429 失败、白等不到恢复。
	exhausted := len(tried) > 0 && h.Pool.NextBusyRecovery(model, tried) <= 0
	busyWait := false // 是否因为「全池在 busy 退避」而非其它原因没有候选
	for {
		var wait float64
		if exhausted {
			wait = h.Pool.NextBusyRecovery(model, nil)
		} else {
			wait = h.Pool.NextBusyRecovery(model, tried)
		}
		if wait <= 0 {
			// 没有仍在退避的号了：若有刚到期（上面的 grace 等待期间已过）的
			// busy 号，允许从全部号里再选一次。
			if h.Pool.AnyBusyRecovered(model, tried) {
				if a2, e2 := h.Pool.Acquire(tried, model, skey); e2 == nil {
					return a2, nil
				}
			} else if exhausted {
				if a2, e2 := h.Pool.Acquire(nil, model, skey); e2 == nil {
					return a2, nil
				}
			}
			break
		}
		busyWait = true
		wait = minF64(wait, 5) // 单次最多等 5s，避免长时间占着等待
		if h.busyRetryBudget() > 0 {
			if left, known := h.busyRetryBudgetLeft(ctx); known {
				if left <= 0 {
					h.releaseBusySlot(model)
					return nil, errPoolBusy
				}
				if left < wait {
					wait = left
				}
			}
		}
		h.releaseBusySlot(model)
		if wait <= 0.05 {
			return nil, errPoolBusy
		}
		t := time.NewTimer(time.Duration(wait * float64(time.Second)))
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, err
		case <-t.C:
		}
		if err := h.acquireBusySlot(ctx, model); err != nil {
			return nil, err
		}
		exclude := tried
		if exhausted {
			exclude = nil
		}
		if a, err = h.Pool.Acquire(exclude, model, skey); err == nil {
			return a, nil
		}
	}
	h.releaseBusySlot(model)
	if busyWait {
		return nil, errPoolBusy
	}
	return nil, err
}

// busyRetryBudgetLeft 本次请求在上游类重试预算里还剩多少秒。
// known=false 表示 ctx 里没有请求轨迹（无法计算已用时），调用方按「不限制」处理。
func (h *Handler) busyRetryBudgetLeft(ctx context.Context) (float64, bool) {
	budget := h.busyRetryBudget()
	if budget <= 0 {
		return 0, false
	}
	t, ok := ctx.Value(attemptTraceKey{}).(*attemptTrace)
	if !ok || t == nil || t.started.IsZero() {
		return 0, false
	}
	return budget.Seconds() - time.Since(t.started).Seconds(), true
}

func minF64(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}

// acquireBusySlot 在全池繁忙降速闸上为一次上游尝试拿槽位；满槽时等待（尊重 ctx）。
func (h *Handler) acquireBusySlot(ctx context.Context, model string) error {
	if h.poolGate == nil {
		return nil
	}
	for {
		wait, ok := h.poolGate.acquire(model)
		if ok {
			return nil
		}
		if wait <= 0 {
			wait = 50 * time.Millisecond
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

// releaseBusySlot 归还降速槽位。
func (h *Handler) releaseBusySlot(model string) {
	if h.poolGate != nil {
		h.poolGate.release(model)
	}
}

// noteAttemptOutcome 把一次上游尝试的结果计入全池降速闸。
// kind 见 gateKind：只有真实 429 繁忙 / 上游 5xx / 200 成功会进窗口，
// 模型回落、客户端取消、业务 400 等记 gateSkip（不进分母，避免冲淡 429 占比）。
func (h *Handler) noteAttemptOutcome(model string, kind gateKind) {
	if h.poolGate != nil {
		h.poolGate.recordOutcome(model, kind)
	}
}

// noteAttemptFault 按上游错误分类把一次失败尝试计入降速闸：
// 429 繁忙 → gateBusy；5xx / 传输 → gateFault；其余（账号问题、业务 400）→ gateSkip。
func noteAttemptFaultKind(f pool.Fault) gateKind {
	switch f {
	case pool.FaultUpstreamBusy:
		return gateBusy
	case pool.FaultServer:
		return gateFault
	}
	return gateSkip
}

// transportOutcome 传输层错误（连接异常/断流/读取失败）计入降速闸的类别：
// 客户端主动取消（ctx 取消）不算上游故障；其余按上游故障计。
func transportOutcome(err error) gateKind {
	if err != nil && errors.Is(err, context.Canceled) {
		return gateSkip
	}
	return gateFault
}

// busyBackoff 上游类错误换号前的短退避，带 ±50% 抖动；并通过 busyGate 给同一模型
// 的并发重试错峰排期（见 busygate.go），避免 429 风暴里十几发重试在同一秒一起补打。
// 尊重请求 ctx：客户端已经断开就不再白等。
func (h *Handler) busyBackoff(ctx context.Context, model string, attempt int) {
	if h.Cfg == nil {
		return
	}
	base := time.Duration(h.Cfg.BusyRetryDelayMS) * time.Millisecond
	if base <= 0 {
		return
	}
	// 递增（第 2 次起 1+0.5·attempt 倍，最多 4 倍）+ ±50% 抖动。
	mult := 1.0
	if attempt > 0 {
		mult = 1 + float64(attempt)*0.5
		if mult > 4 {
			mult = 4
		}
	}
	d := time.Duration(float64(base) * mult)
	if d > 0 {
		d = time.Duration(float64(d) * (0.5 + rand.Float64()))
	}
	// 同一模型的并发重试按间隔错峰出发（spacing 取基础退避的一半）；
	// 没有并发排队时返回的就是 d，不额外增加延迟。
	if h.busyGate != nil {
		d = h.busyGate.reserve(model, d, base/2)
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
	// started 请求进入网关的时间（withAttemptTrace 挂上时），busy_retry_budget_ms
	// 用它计算当前请求已经花了多久。
	started time.Time
	// lastAt 该次尝试开始时间（account 已占好），finishAttempt 用它算耗时。
	// tokens 本次请求累计的 usage token（prompt+completion），代理池 EndRequest 用；
	// atomic 是因为成功路径可能并发写（嵌套路径/探活）。
	tokens atomic.Int64
	// proxyAddr 本次请求实际使用的代理出口地址（upstream.Do 通过 ctx 记录槽写入；
	// 直连为空）。同一请求多次 Do（换号重试）以最后一次为准。
	proxyAddr string
}

// addTokens 累加本次请求的 usage token（代理池吞吐统计用）。
func (t *attemptTrace) addTokens(n int64) {
	if t != nil && n > 0 {
		t.tokens.Add(n)
	}
}

// totalTokens 本次请求累计 usage token。
func (t *attemptTrace) totalTokens() int64 {
	if t == nil {
		return 0
	}
	return t.tokens.Load()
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
	t := &attemptTrace{started: time.Now()}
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

// SyncConfigHooks 供面板保存配置后刷新网关侧热参数（目前是 poolGate 降速闸）。
// 由 main 在装配时注入，避免 server 包反向依赖 panel。
var configSyncHook func()

// RegisterConfigSync 注册配置变更回调。
func RegisterConfigSync(fn func()) { configSyncHook = fn }

// NotifyConfigChanged 配置热更新后调用（panel.saveConfig → 这里）。
func NotifyConfigChanged() {
	if configSyncHook != nil {
		configSyncHook()
	}
}
