// poolgate.go 全池级「上游繁忙」动态降速闸（按模型）。
//
// 背景（2026-12-25 实测 + 研究 docs/LOOMY-RISK-ANALYSIS.md）：
//   - 429「模型服务当前繁忙」是 Loomy 上游 provider（iflytek-spark-loomy-2）的全局
//     拥塞，白天 10:00-23:00 的尝试里 80%–88% 是 429，夜间回落到 20% 左右；
//   - 换号/换模型/换头都无法绕过，唯一变量是时间（波峰长度从几十秒到几十分钟）；
//   - 繁忙波峰里如果仍以全速把 247 个号的请求并发打上去，上游只会更满，重试只会
//     放大拥塞，还会把「多账号 + 高并发 + 无设备凭证」的流量特征暴露给风控。
//
// 这个闸门做一件简单的事：滑动窗口统计每个模型最近的尝试结果（200/429/其他），
// 只有在 429 占比超过阈值时才按比例降低该模型的并发上限（健康时不限并发；
// 只影响新请求的选号节奏，不罚账号、不留存任何账号状态）：
//
//	429 占比 < low      → 不限并发（健康态不设上限，避免正常流量被节流）
//	low ≤ 占比 < high   → 并发上限降到 max_concurrent/2（默认 4）
//	占比 ≥ high         → 并发上限降到 min_concurrent（默认 1）
//
// 下降到最低后如果持续高 429，额外做平滑退避（每次放行间隔加长到 200ms~2s）。
// 窗口结果不足样本数（默认 12）时不上闸，避免一两个偶发 429 就降速。
// 关闭方式：max_concurrent_per_model = 0 或 busy_throttle_* 配置为 0（见 config）。
package server

import (
	"sync"
	"time"
)

// poolGate 按模型维护滑动窗口结果与并发槽位。
type poolGate struct {
	mu     sync.Mutex
	models map[string]*poolGateModel

	// 配置（由 Handler 每次调用传入，热更新无需重建闸门；这里存默认值便于测试）。
	maxConcurrent int           // 384 满速时的单模型并发上限
	window        time.Duration // 统计窗口
	minSamples    int           // 少于该样本数不降速
	lowRatio      float64       // 低于该 429 占比：满速
	highRatio     float64       // 高于该 429 占比：降到最低
	minConcurrent int           // 最低并发
}

type poolGateModel struct {
	// results 最近一次尝试的结果与时间戳：busy=true 表示 429「上游繁忙」。
	results []poolGateResult
	// inflight 当前在该模型上占用并发槽的请求数。
	inflight int
	// nextRelease 降到最低档后，下一次可放行的最早时刻（平滑间隔）。
	nextRelease time.Time
	// lastLevel 上次档位（变化时清空 nextRelease）。
	lastLevel int
}

// gateKind 降速闸样本类别。
type gateKind int

const (
	// gateBusy 429「上游繁忙」——占分子。
	gateBusy gateKind = iota
	// gateOK 200 交付成功——占分母。
	gateOK
	// gateFault 上游 5xx / 传输故障——同属上游不可用，占分子（与 429 一样说明
	// 上游此刻不健康，应该降速）。
	gateFault
	// gateSkip 不计入窗口：模型回落、客户端取消、业务 400、账号自己的问题。
	// 这些既不说明上游拥塞也不说明上游健康，塞进分母会把 429 占比冲淡。
	gateSkip
)

type poolGateResult struct {
	at   time.Time
	kind gateKind
}

func newPoolGate() *poolGate {
	return &poolGate{
		models:        map[string]*poolGateModel{},
		maxConcurrent: 8,
		window:        60 * time.Second,
		minSamples:    12,
		lowRatio:      0.25,
		highRatio:     0.60,
		minConcurrent: 1,
	}
}

// configure 热更新参数（0 值表示保持当前）。
func (g *poolGate) configure(maxConcurrent int, window time.Duration, minSamples int, low, high float64, minConcurrent int) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if maxConcurrent > 0 {
		g.maxConcurrent = maxConcurrent
	}
	if window > 0 {
		g.window = window
	}
	if minSamples > 0 {
		g.minSamples = minSamples
	}
	if low > 0 && low < 1 {
		g.lowRatio = low
	}
	if high > 0 && high <= 1 {
		g.highRatio = high
	}
	if minConcurrent > 0 {
		g.minConcurrent = minConcurrent
	}
	if g.minConcurrent > g.maxConcurrent {
		g.minConcurrent = g.maxConcurrent
	}
}

// record 记录一次上游尝试的结果（busy=true 表示 429「模型服务当前繁忙」）。
// 兼容旧调用：busy=true → gateBusy，false → gateOK。
func (g *poolGate) record(model string, busy bool) {
	if busy {
		g.recordOutcome(model, gateBusy)
		return
	}
	g.recordOutcome(model, gateOK)
}

// recordOutcome 记录一次上游尝试的类别（见 gateKind）。
func (g *poolGate) recordOutcome(model string, kind gateKind) {
	if g == nil || model == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	m := g.models[model]
	if m == nil {
		m = &poolGateModel{}
		g.models[model] = m
	}
	now := time.Now()
	m.results = append(m.results, poolGateResult{at: now, kind: kind})
	cutoff := now.Add(-g.window)
	i := 0
	for i < len(m.results) && m.results[i].at.Before(cutoff) {
		i++
	}
	if i > 0 {
		m.results = m.results[i:]
	}
	if n := g.maxSamples(); n > 0 && len(m.results) > n {
		m.results = m.results[len(m.results)-n:]
	}
}

// maxSamples 窗口内最多保留的样本数。窗口时长乘以一个经验速率（每分钟最多约 300 次，
// 60s 窗口约 300 条；限制到 2000 条防极端情况内存膨胀）。
func (g *poolGate) maxSamples() int {
	n := int(g.window / (200 * time.Millisecond))
	if n < 64 {
		n = 64
	}
	if n > 2000 {
		n = 2000
	}
	return n
}

// busyRatio 当前窗口内「上游不健康占比」（429 繁忙 + 5xx/传输故障 ÷ 有效样本）与样本数。
func (g *poolGate) busyRatio(model string) (ratio float64, samples int) {
	if g == nil {
		return 0, 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	m := g.models[model]
	if m == nil || len(m.results) == 0 {
		return 0, 0
	}
	busy, n := g.countLocked(m)
	if n == 0 {
		return 0, 0
	}
	return float64(busy) / float64(n), n
}

// level 当前档位：0=满速，1=半速，2=最低速（+平滑间隔）。
// 样本数不足 minSamples 时：样本里只要出现 429/上游故障就按最低档处理
// （「一次都没成功」就是拥塞信号），全成功则维持满速。繁忙波峰里每 60s 可能
// 只有十几次尝试，旧逻辑不足样本数就放行，降速闸在真正的拥塞高峰永远不触发
// （线上实测 429 占比 90% 仍放满速）。
func (g *poolGate) level(model string) (int, int) {
	ratio, samples := g.busyRatio(model)
	if samples == 0 {
		return 0, 0
	}
	if samples < g.minSamples {
		if ratio > 0 {
			return 2, g.minConcurrent
		}
		return 0, 0
	}
	switch {
	case ratio >= g.highRatio:
		return 2, g.minConcurrent
	case ratio >= g.lowRatio:
		return 1, maxInt(1, g.maxConcurrent/2)
	default:
		return 0, 0
	}
}

// acquire 为一次上游尝试占用并发槽；满槽返回可等待时长（由调用方 sleep 后重试）。
//
// 返回 (waited=false, acquire=true) 表示拿到槽位，调用方必须在结束后 release。
// 返回 (wait=0, acquire=false) 表示当前不可用（如被限速），调用方应当 sleep 后重试。
func (g *poolGate) acquire(model string) (wait time.Duration, ok bool) {
	if g == nil {
		return 0, true
	}
	if model == "" {
		model = "_"
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	m := g.models[model]
	if m == nil {
		m = &poolGateModel{}
		g.models[model] = m
	}
	lvl, limit := g.levelLocked(model)
	if m.lastLevel != lvl {
		m.lastLevel = lvl
		m.nextRelease = time.Time{}
	}
	if lvl > 0 && limit > 0 && m.inflight >= limit {
		// 满了：等一小段时间再试（不阻塞调用线程）。
		return 100 * time.Millisecond, false
	}
	if lvl >= 2 {
		// 最低档：平滑间隔——相邻两次放行至少间隔 200~500ms，避免多个请求同时解冻一起打。
		now := time.Now()
		if now.Before(m.nextRelease) {
			return m.nextRelease.Sub(now), false
		}
		m.nextRelease = now.Add(200*time.Millisecond + time.Duration(randInt63n(300))*time.Millisecond)
	}
	m.inflight++
	return 0, true
}

// release 归还并发槽。
func (g *poolGate) release(model string) {
	if g == nil {
		return
	}
	if model == "" {
		model = "_"
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if m := g.models[model]; m != nil && m.inflight > 0 {
		m.inflight--
	}
}

// countLocked 调用方已持锁：统计当前窗口内的「上游不健康」数与有效样本数。
//
// 分子 = 429 繁忙 + 上游 5xx/传输故障；分母只算 busy/ok/fault，skip（模型回落、
// 客户端取消、业务 400 等）不计入——它们既不说明上游拥塞也不说明上游健康，
// 以前它们进分母会把 429 占比冲淡、让降速闸晚一步上闸。
func (g *poolGate) countLocked(m *poolGateModel) (busy, n int) {
	cutoff := time.Now().Add(-g.window)
	i := 0
	for i < len(m.results) && m.results[i].at.Before(cutoff) {
		i++
	}
	if i > 0 {
		m.results = m.results[i:]
	}
	for _, r := range m.results {
		switch r.kind {
		case gateBusy, gateFault:
			busy++
			n++
		case gateOK:
			n++
		}
	}
	return busy, n
}

// levelLocked 调用方已持锁。
func (g *poolGate) levelLocked(model string) (int, int) {
	m := g.models[model]
	if m == nil {
		return 0, 0
	}
	busy, n := g.countLocked(m)
	if n == 0 {
		return 0, 0
	}
	// 窗口样本数不足 minSamples 时：只要样本里出现 429/上游故障就按最低档
	// 处理（小样本下占比噪声大，但「一次都没成功」就是拥塞信号）；全成功则
	// 维持满速。这样繁忙波峰里每 60s 只有几次尝试时降速闸也能真正生效。
	if n < g.minSamples {
		if busy > 0 {
			return 2, g.minConcurrent
		}
		return 0, 0
	}
	ratio := float64(busy) / float64(n)
	switch {
	case ratio >= g.highRatio:
		return 2, g.minConcurrent
	case ratio >= g.lowRatio:
		return 1, maxInt(1, g.maxConcurrent/2)
	default:
		return 0, 0
	}
}

// snapshot 面板/指标用：返回每个模型的 429 占比、样本数与当前并发档位。
func (g *poolGate) snapshot() map[string]map[string]any {
	out := map[string]map[string]any{}
	if g == nil {
		return out
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for model, m := range g.models {
		busy, n := g.countLocked(m)
		if n == 0 {
			continue
		}
		lvl, limit := g.levelLocked(model)
		out[model] = map[string]any{
			"busy_ratio":  float64(busy) / float64(n),
			"samples":     n,
			"level":       lvl,
			"limit":       limit,
			"inflight":    m.inflight,
			"max_samples": g.maxSamples(),
		}
	}
	return out
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// randInt63n 简单伪随机（避免直接依赖 math/rand 的全局锁竞争；只用于抖动）。
func randInt63n(n int64) int64 {
	if n <= 1 {
		return 0
	}
	// time.Now().UnixNano() 的低位足够作为抖动来源，无需全局 rand 状态。
	return time.Now().UnixNano() % n
}
