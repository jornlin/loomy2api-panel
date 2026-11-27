// retry.go 换号重试的预算与退避。
//
// 背景：上游抖动（429「模型服务当前繁忙」、502/503、连接被拒）往往几百毫秒就
// 返回，换一个号大概率就能成功。旧实现只给 max_retries（默认 2）个号，超过就
// 把错误原样丢给客户端；同时这类错误还会把号长时间冷却，最后连号都选不出来。
// 这里把「上游类错误」的重试预算单独放大，并在每次换号之间做一次短退避。
package server

import (
	"context"
	"math/rand"
	"time"

	"github.com/misakano7545/loomy2api-panel/internal/pool"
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
// 普通错误只用 max_retries；上游类（429/5xx/繁忙）额外消耗 busy_retries 预算，
// 让一次请求能试更多账号，而不是撞满两个号就中断。
func (h *Handler) retryBudgetExhausted(attempt int, fault pool.Fault) bool {
	if pool.BusyFault(fault) {
		return attempt >= h.maxAttempts()
	}
	return attempt >= h.attemptLimit()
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
