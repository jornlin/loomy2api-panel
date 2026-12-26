package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/misakano7545/loomy2api-panel/internal/config"
	"github.com/misakano7545/loomy2api-panel/internal/usage"
)

// TestBusyLadderAvoidsSameAccounts：上游繁忙 429 后，被拒的「账号×模型」进入递增
// 退避阶梯（首次 15s），换号重试不会再挑到它；池里还有别的号时会立刻换到不同的号。
func TestBusyLadderAvoidsSameAccounts(t *testing.T) {
	busy := `{"error":{"message":"模型服务当前繁忙，请稍候","type":"rate_limit_error","code":429}}`
	fs := newFakeUpstream(t, jsonHandler(429, busy), jsonHandler(429, busy), jsonHandler(200, okJSON))
	h, p := newRetryHandler(t, 6, fs.srv.URL, nil)

	w := postChat(t, h)
	if w.Code != http.StatusOK {
		t.Fatalf("状态码 %d，期望 200（换号后成功）；body=%s", w.Code, w.Body.String())
	}
	recs := h.Ledger.Recent(10, usage.RecordFilter{})
	if len(recs) != 1 || recs[0].Attempts != 3 || len(recs[0].Trail) != 3 {
		t.Fatalf("期望 1 条记录、3 次尝试，得到 %+v", recs)
	}
	tr := recs[0].Trail
	if tr[0].Account == tr[1].Account || tr[1].Account == tr[2].Account || tr[0].Account == tr[2].Account {
		t.Fatalf("三次尝试应是三个不同账号（被打回的不该再选），trail=%+v", tr)
	}
	// 前两个号应处于账号×模型 busy 退避（15s 档），第三个成功。
	for _, name := range []string{tr[0].Account, tr[1].Account} {
		a := p.Get(name)
		if a == nil {
			t.Fatalf("找不到账号 %s", name)
		}
		streak, cooled, left := a.ModelBusyState("m")
		if streak != 1 || !cooled || left <= 0 || left > 16 {
			t.Errorf("%s 应处于 busy 退避第 1 档（15s）：streak=%d cooled=%v left=%.1f", name, streak, cooled, left)
		}
	}
}

// TestAcquireWithGraceWaitsBusyRecovery：全池都在 busy 退避里时，选号不是立刻失败，
// 而是等到最早恢复的号（受上限 5s 约束）再试；恢复后应能拿到号。
func TestAcquireWithGraceWaitsBusyRecovery(t *testing.T) {
	fs := newFakeUpstream(t, jsonHandler(200, okJSON))
	h, p := newRetryHandler(t, 2, fs.srv.URL, func(c *config.Config) { c.BusyRetries = 4 })
	for _, a := range p.All() {
		// 0.25s 短退避（旧口径 base=max=0.25）模拟「到点即恢复」的 busy 退避。
		a.CoolModelBusy("m", 0.25, 0.25, "上游繁忙")
	}
	start := time.Now()
	acc, err := h.acquireWithGrace(context.Background(), nil, "m", "")
	if err != nil || acc == nil {
		t.Fatalf("等待恢复后应能选到号，得到 %v %v", acc, err)
	}
	if d := time.Since(start); d < 150*time.Millisecond {
		t.Fatalf("应在等待退避到期后再选号（实际仅 %.0fms）", float64(d.Milliseconds()))
	}
	h.Pool.ReleaseModel(acc, "m")

	// 回归：本请求已经把所有账号都试过一遍（tried 含全部账号）后，池里只剩
	// busy 退避中的号——等待恢复必须仍然生效（旧实现把 tried 传给恢复计算，
	// 得到 0 → 1 秒内直接 429 失败，等不到恢复）。
	for _, a := range p.All() {
		a.CoolModelBusy("m", 0.25, 0.25, "上游繁忙")
	}
	all := make([]string, 0, len(p.All()))
	for _, a := range p.All() {
		all = append(all, a.Name)
	}
	start = time.Now()
	acc, err = h.acquireWithGrace(context.Background(), all, "m", "")
	if err != nil || acc == nil {
		t.Fatalf("tried 含全部账号时也应等到恢复后选到号，得到 %v %v", acc, err)
	}
	if d := time.Since(start); d < 150*time.Millisecond {
		t.Fatalf("tried 全量时也应在等待退避到期后再选号（实际仅 %.0fms）", float64(d.Milliseconds()))
	}
	h.Pool.ReleaseModel(acc, "m")
}

// TestBusyLadderDisabledKeepsOldBehavior：busy_ladder=false 时不写账号×模型退避。
func TestBusyLadderDisabledKeepsOldBehavior(t *testing.T) {
	busy := `{"error":{"message":"模型服务当前繁忙，请稍候","type":"rate_limit_error","code":429}}`
	fs := newFakeUpstream(t, jsonHandler(429, busy), jsonHandler(200, okJSON))
	h, p := newRetryHandler(t, 4, fs.srv.URL, func(c *config.Config) { c.BusyLadder = false })
	w := postChat(t, h)
	if w.Code != http.StatusOK {
		t.Fatalf("状态码 %d，期望 200；body=%s", w.Code, w.Body.String())
	}
	for _, a := range p.All() {
		if st, cooled, _ := a.ModelBusyState("m"); st != 0 || cooled {
			t.Errorf("busy_ladder=false 时不应写 busy 退避：%s streak=%d cooled=%v", a.Name, st, cooled)
		}
	}
}

// TestBusyWaveNoRepeatedHitWithinCooldown 模拟繁忙波峰：并发请求在波峰里被 429
// 打回，验证同一「账号 × 模型」在退避窗口内不会被重复打回；波峰过去（上游恢复
// 200）后请求应能成功。
func TestBusyWaveNoRepeatedHitWithinCooldown(t *testing.T) {
	busy := `{"error":{"message":"模型服务当前繁忙，请稍候","type":"rate_limit_error","code":429}}`
	var mu sync.Mutex
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		attempts++
		n := attempts
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if n <= 12 {
			w.WriteHeader(429)
			_, _ = w.Write([]byte(busy))
			return
		}
		w.WriteHeader(200)
		_, _ = w.Write([]byte(okJSON))
	}))
	defer srv.Close()

	h, _ := newRetryHandler(t, 20, srv.URL, func(c *config.Config) {
		c.BusyRetries = 12
		c.BusyRetryDelayMS = 0
		c.BusyRetryBudgetMS = 5000
	})

	const nreq = 4
	var wg sync.WaitGroup
	codes := make([]int, nreq)
	for i := 0; i < nreq; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = postChat(t, h).Code
		}(i)
	}
	wg.Wait()

	for i, c := range codes {
		if c != http.StatusOK {
			t.Errorf("请求 %d 状态码 %d，期望 200（波峰后上游恢复应成功）", i, c)
		}
	}
	recs := h.Ledger.Recent(20, usage.RecordFilter{})
	busyHits := map[string]int{} // 仅统计被 429 打回的次数
	for _, rec := range recs {
		seen := map[string]bool{}
		for _, tr := range rec.Trail {
			if seen[tr.Account] {
				t.Errorf("同一请求内账号 %s 被重复尝试（退避窗口内不应回选）", tr.Account)
			}
			seen[tr.Account] = true
			if tr.Kind == "busy" {
				busyHits[tr.Account]++
			}
		}
	}
	// 跨请求：同一账号被 429 打回的次数不应过多（并发请求在同一波繁忙里
	// 各自选号，可能同时选中同一个号，但每次命中都会进入退避，不会反复打回）。
	for name, n := range busyHits {
		if n > 3 {
			t.Errorf("账号 %s 在 %d 个并发请求中被 429 打回 %d 次（退避窗口内不应反复命中）", name, nreq, n)
		}
	}
}

// TestPoolBusyReturns429Not503 全池都在 busy 退避、预算内等不到恢复时，应回 429
// 「模型服务当前繁忙」（带 Retry-After），而不是 503「没有可用账号」。
func TestPoolBusyReturns429Not503(t *testing.T) {
	fs := newFakeUpstream(t, jsonHandler(200, okJSON))
	h, p := newRetryHandler(t, 1, fs.srv.URL, func(c *config.Config) {
		c.BusyRetries = 4
		c.BusyRetryBudgetMS = 150 // 预算很短：等不到恢复
		c.BusyRetryDelayMS = 0
	})
	// 唯一账号处于 1s 的 busy 退避（旧口径 base=max=1，保证一次请求内等不到）。
	for _, a := range p.All() {
		a.CoolModelBusy("m", 1, 1, "上游繁忙")
	}
	w := postChat(t, h)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("全池 busy 退避等不到恢复应回 429，实际 %d body=%s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Retry-After"); got == "" {
		t.Error("429 应带 Retry-After")
	}
}
