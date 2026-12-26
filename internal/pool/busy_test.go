package pool

import (
	"testing"
	"time"
)

// TestModelBusyCooldownBackoffAndReset 模型级繁忙冷却：连续命中逐次加倍封顶 max，
// 冷却窗口内重复命中不叠次数，成功一次清零。
func TestModelBusyCooldownBackoffAndReset(t *testing.T) {
	a := &Account{Name: "acc", Enabled: true, Session: "sess"}
	// 第一次：base=5s
	until1 := a.CoolModelBusy("qwen3.8-flash", 5, 60, "busy")
	if d := until1 - nowF(); d < 4 || d > 6 {
		t.Fatalf("首次忙冷却应约 5s，实际 %.2fs", d)
	}
	if got := a.BusyStreakFor("qwen3.8-flash"); got != 1 {
		t.Fatalf("首次后连续次数应为 1，实际 %d", got)
	}
	// 冷却窗口内重复命中：不叠次数、不延长。
	until2 := a.CoolModelBusy("qwen3.8-flash", 5, 60, "busy")
	if until2 != until1 {
		t.Fatalf("冷却窗口内重复命中不应延长：%v → %v", until1, until2)
	}
	if got := a.BusyStreakFor("qwen3.8-flash"); got != 1 {
		t.Fatalf("冷却窗口内重复命中不应叠次数，实际 %d", got)
	}

	// 人为让冷却过期后再次命中：次数 +1，时长加倍（10s）。
	a.rt.mu.Lock()
	a.rt.modelCool[modelCoolKey("qwen3.8-flash")] = modelCooldown{Until: nowF() - 1, Busy: true}
	a.rt.mu.Unlock()
	until3 := a.CoolModelBusy("qwen3.8-flash", 5, 60, "busy")
	if d := until3 - nowF(); d < 9 || d > 11 {
		t.Fatalf("第二次忙冷却应约 10s，实际 %.2fs", d)
	}
	if got := a.BusyStreakFor("qwen3.8-flash"); got != 2 {
		t.Fatalf("第二次后连续次数应为 2，实际 %d", got)
	}

	// 多次连续后封顶 max。
	for i := 0; i < 10; i++ {
		a.rt.mu.Lock()
		a.rt.modelCool[modelCoolKey("qwen3.8-flash")] = modelCooldown{Until: nowF() - 1, Busy: true}
		a.rt.mu.Unlock()
		a.CoolModelBusy("qwen3.8-flash", 5, 60, "busy")
	}
	untilCap := a.CoolModelBusy("qwen3.8-flash", 5, 60, "busy")
	if d := untilCap - nowF(); d > 61 {
		t.Fatalf("忙冷却应封顶 60s，实际 %.2fs", d)
	}

	// 成功一次：撤掉繁忙冷却并清零连续次数。
	a.ClearModelBusy("qwen3.8-flash")
	if a.ModelCooled("qwen3.8-flash") {
		t.Error("成功一次后应撤掉繁忙冷却")
	}
	if got := a.BusyStreakFor("qwen3.8-flash"); got != 0 {
		t.Fatalf("成功一次后连续次数应清零，实际 %d", got)
	}
}

// TestBusyCooldownIsPerModelNotAccount 繁忙冷却只锁「该号 × 该模型」，账号仍可接别的模型。
func TestBusyCooldownIsPerModelNotAccount(t *testing.T) {
	p := New("")
	defer p.Close()
	bal := int64(1000)
	a := &Account{Name: "acc", Enabled: true, Session: "sess", Available: &bal}
	p.Add(a)

	a.CoolModelBusy("deepseek-v4-flash-0731", 5, 60, "上游繁忙")
	if a.HealthyForModel("deepseek-v4-flash-0731") {
		t.Error("刚忙的模型应被模型级冷却挡住")
	}
	if !a.HealthyForModel("qwen3.8-flash") {
		t.Error("别的模型不应受影响")
	}
	if got, err := p.Acquire(nil, "qwen3.8-flash", ""); err != nil || got.Name != "acc" {
		t.Fatalf("换模型应可用，得到 %v %v", got, err)
	}
	// 账号整体健康（不是整号冷却）。
	if !a.Healthy() {
		t.Error("繁忙冷却不应把整号判为不健康")
	}
}

// TestReportFailureBusyAppliesModelBusyCool 繁忙 429 走 ReportFailure：主处置是
// 「账号 × 模型」级繁忙冷却（不罚整号），且不累计熔断失败。
func TestReportFailureBusyAppliesModelBusyCool(t *testing.T) {
	p := New("")
	defer p.Close()
	p.SetOptions(Options{BusyLadder: true})
	a := &Account{Name: "acc", Enabled: true, Session: "sess"}
	p.Add(a)

	body := `{"error":{"message":"模型服务当前繁忙，请稍候","type":"rate_limit_error","code":429}}`
	p.ReportFailure(a, 429, body, "", "deepseek-v4-flash-0731")

	if !a.ModelCooled("deepseek-v4-flash-0731") {
		t.Fatal("繁忙 429 应给该模型记模型级冷却")
	}
	if got := a.BusyStreakFor("deepseek-v4-flash-0731"); got != 1 {
		t.Fatalf("连续繁忙次数应为 1，实际 %d", got)
	}
	a.rt.mu.Lock()
	kind := a.rt.coolKind
	left := a.rt.cooldownUntil - nowF()
	breaker := a.rt.breakerUntil - nowF()
	a.rt.mu.Unlock()
	if left > 0 || kind != "" {
		t.Fatalf("启用模型级繁忙冷却后不应再罚整号（account cooldown），实际 kind=%q left=%.2fs", kind, left)
	}
	if !a.HealthyForModel("qwen3.8-flash") {
		t.Error("别的模型不应受影响")
	}
	if breaker > 0 {
		t.Error("繁忙 429 不应触发熔断")
	}
}

// TestReportFailureBusyLadderDisabledLeavesAccountUntouched busy_ladder=false：
// 繁忙 429 不碰账号（不计失败、不解绑粘性、不写冷却），只由 server 层 busyGate 错峰。
func TestReportFailureBusyLadderDisabledLeavesAccountUntouched(t *testing.T) {
	p := New("")
	defer p.Close()
	p.SetOptions(Options{BusyLadder: false, StickyTTL: 1800, StickyMaxEntries: 100})
	a := &Account{Name: "acc", Enabled: true, Session: "sess"}
	p.Add(a)
	p.Sticky().Bind("sess", "a")

	body := `{"error":{"message":"模型服务当前繁忙，请稍候","type":"rate_limit_error","code":429}}`
	p.ReportFailure(a, 429, body, "sess", "deepseek-v4-flash-0731")
	if a.ModelCooled("deepseek-v4-flash-0731") {
		t.Error("busy_ladder=false 时不应记模型级冷却")
	}
	if got := p.Sticky().Get("sess"); got != "a" {
		t.Errorf("busy 429 不应解绑粘性，实际 %q", got)
	}
	if a.Failures != 0 {
		t.Errorf("busy 429 不应计入失败数，实际 %d", a.Failures)
	}
	if a.InCooldown() || a.InBreaker() {
		t.Error("busy 429 不应冷却/熔断账号")
	}
}

// TestBusyCooldownPersistence 繁忙冷却随状态快照持久化，重启后不丢。
func TestBusyCooldownPersistence(t *testing.T) {
	a := &Account{Name: "acc", Enabled: true}
	a.CoolModelBusy("qwen3.8-flash", 30, 60, "上游繁忙")
	snap := a.ModelCooldownsSnapshot()
	item, ok := snap[modelCoolKey("qwen3.8-flash")]
	if !ok || !item.Busy {
		t.Fatalf("快照应保留 busy 标记，得到 %+v", snap)
	}
	b := &Account{Name: "acc", Enabled: true}
	b.RestoreModelCooldowns(snap)
	if !b.ModelCooled("qwen3.8-flash") {
		t.Error("重启恢复后繁忙冷却应仍生效")
	}
	if time.Until(time.Unix(int64(item.Until), 0)) > 61*time.Second {
		t.Error("繁忙冷却不应超过上限")
	}
}

// TestAcquirePrefersLessInflightForModel 同模型在途更少的号优先：选号不会继续压
// 已经背着该模型在途请求的号。
func TestAcquirePrefersLessInflightForModel(t *testing.T) {
	p := New("")
	defer p.Close()
	p.SetOptions(Options{Strategy: "round_robin", PickTopN: 5, MaxInFlight: 0})
	a := newTestAccount("a", 1000, true)
	b := newTestAccount("b", 1000, true)
	c := newTestAccount("c", 1000, true)
	p.Add(a)
	p.Add(b)
	p.Add(c)

	// a 已经背着该模型 1 个在途请求，b/c 空闲 → 不应再选 a。
	if !a.AcquireInflightModel(0, "m") {
		t.Fatal("预置在途失败")
	}
	got, err := p.Acquire(nil, "m", "")
	if err != nil {
		t.Fatalf("选号失败：%v", err)
	}
	if got.Name == "a" {
		t.Fatalf("不应再选同模型已在途的 a，得到 %s", got.Name)
	}
	if got.InflightForModel("m") != 1 {
		t.Fatalf("新账号在途模型计数应为 1，实际 %d", got.InflightForModel("m"))
	}
	// 换一个模型则 a 的空闲不受影响：仍可被选中（a 在 m 上的在途不阻塞别的模型）。
	p.ReleaseModel(got, "m")
	got2, err := p.Acquire([]string{"b", "c"}, "q", "")
	if err != nil || got2.Name != "a" {
		t.Fatalf("不同模型应能选 a，得到 %v %v", got2, err)
	}
	p.ReleaseModel(got2, "q")
}

// TestAcquireFallbackAllowsBusyCooledButNotMismatchCooled 全池无候选时：
//   - 上游繁忙冷却（瞬时负载）的号：BusyLadder 开启时**不再兜底借用**（阶梯的意义
//     就是不打回刚被限流的号，由请求层 NextBusyRecovery 等到最早恢复）；关闭时
//     保留旧行为兜底借用；
//   - 模型回落 / 限流冷却（这个号对该模型就是坏的）仍必须排除。
func TestAcquireFallbackAllowsBusyCooledButNotMismatchCooled(t *testing.T) {
	// BusyLadder 默认开：busy 冷却不再兜底借用。
	p := New("")
	defer p.Close()
	a := newTestAccount("a", 1000, true)
	p.Add(a)
	a.CoolModelBusy("m", 5, 60, "上游繁忙")
	if !a.ModelBusyCooled("m") {
		t.Fatal("应处于 busy 模型级冷却")
	}
	if _, err := p.Acquire(nil, "m", ""); err == nil {
		t.Fatalf("BusyLadder 开启时不应兜底借用 busy 退避中的号")
	}
	if wait := p.NextBusyRecovery("m", nil); wait <= 0 || wait > 6 {
		t.Fatalf("NextBusyRecovery 应给出约 5s 的最早恢复时间，得到 %.2f", wait)
	}

	// BusyLadder 关闭（旧行为）：busy 冷却 → 兜底可用。
	pOld := New("")
	defer pOld.Close()
	pOld.SetOptions(Options{BusyLadder: false, StickyTTL: 0, StickyMaxEntries: 10})
	aOld := newTestAccount("a", 1000, true)
	pOld.Add(aOld)
	aOld.CoolModelBusy("m", 5, 60, "上游繁忙")
	got, err := pOld.Acquire(nil, "m", "")
	if err != nil || got.Name != "a" {
		t.Fatalf("关闭 BusyLadder 时全池 busy 冷却应兜底选出 a，得到 %v %v", got, err)
	}
	pOld.ReleaseModel(got, "m")

	// 模型回落冷却 → 兜底仍不可用
	p2 := New("")
	defer p2.Close()
	b := newTestAccount("b", 1000, true)
	p2.Add(b)
	b.CoolModel("m", 600, "模型回落：spark")
	if _, err := p2.Acquire(nil, "m", ""); err == nil {
		t.Fatal("模型回落冷却的号不应被兜底选中")
	}
}

// TestBusyStreakPersistsAcrossRestart 连续繁忙次数随状态快照落盘：重启后退避进度
// 不归零（5s → 10s 不会重头开始）。
func TestBusyStreakPersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	stateFile := dir + "/state.json"

	p := New(stateFile)
	p.Add(newTestAccount("a", 1000, true))
	a := p.Get("a")
	a.CoolModelBusy("m", 5, 60, "busy")
	if a.BusyStreakFor("m") != 1 {
		t.Fatalf("连续繁忙次数应为 1，实际 %d", a.BusyStreakFor("m"))
	}
	p.Flush()
	p.Close()

	p2 := New(stateFile)
	defer p2.Close()
	p2.Add(newTestAccount("a", 1000, true))
	p2.ApplyState()
	got := p2.Get("a")
	if got.BusyStreakFor("m") != 1 {
		t.Fatalf("重启后连续繁忙次数应恢复为 1，实际 %d", got.BusyStreakFor("m"))
	}
	if !got.ModelBusyCooled("m") {
		t.Error("重启后 busy 模型级冷却应仍生效")
	}
}

// TestReleaseModelTracksInflightPerModel 按模型释放只扣对应模型的在途计数。
func TestReleaseModelTracksInflightPerModel(t *testing.T) {
	a := newTestAccount("a", 1000, true)
	a.AcquireInflightModel(0, "m")
	a.AcquireInflightModel(0, "q")
	if a.Inflight() != 2 || a.InflightForModel("m") != 1 || a.InflightForModel("q") != 1 {
		t.Fatalf("预置在途异常: total=%d m=%d q=%d", a.Inflight(), a.InflightForModel("m"), a.InflightForModel("q"))
	}
	a.ReleaseInflightModel("m")
	if a.Inflight() != 1 || a.InflightForModel("m") != 0 || a.InflightForModel("q") != 1 {
		t.Fatalf("释放 m 后异常: total=%d m=%d q=%d", a.Inflight(), a.InflightForModel("m"), a.InflightForModel("q"))
	}
	a.ReleaseInflightModel("q")
	if a.Inflight() != 0 || a.InflightForModel("q") != 0 {
		t.Fatalf("释放 q 后异常: total=%d q=%d", a.Inflight(), a.InflightForModel("q"))
	}
}

// TestBusyStreakDecay 隔了很久（> busyStreakDecay）再命中，不接着上次的退避进度：
// 连续计数从头算，冷却回到基数而不是翻倍。
func TestBusyStreakDecay(t *testing.T) {
	a := &Account{Name: "acc", Enabled: true, Session: "sess"}
	a.CoolModelBusy("m", 5, 60, "busy")
	if a.BusyStreakFor("m") != 1 {
		t.Fatalf("首次后 streak 应为 1，实际 %d", a.BusyStreakFor("m"))
	}
	// 把上次繁忙时间拨到衰减窗口之前，冷却也已过期 → 再次命中应按新一轮算 base=5s。
	a.rt.mu.Lock()
	a.rt.busyAt[modelCoolKey("m")] = nowF() - busyStreakDecay - 10
	a.rt.modelCool[modelCoolKey("m")] = modelCooldown{Until: nowF() - 1, Busy: true}
	a.rt.mu.Unlock()
	until := a.CoolModelBusy("m", 5, 60, "busy")
	if d := until - nowF(); d < 4 || d > 6 {
		t.Fatalf("衰减后再次命中应回到基数 5s，实际 %.2fs", d)
	}
	if got := a.BusyStreakFor("m"); got != 1 {
		t.Fatalf("衰减后 streak 应从 1 重新算，实际 %d", got)
	}
	// ModelCoolLeft 返回剩余冷却秒数（约 5s）。
	if left := a.ModelCoolLeft("m"); left < 4 || left > 6 {
		t.Fatalf("ModelCoolLeft 应约 5s，实际 %.2f", left)
	}
}

// TestOverviewCountsBusyModelLocked Overview 的 model_busy_accounts 统计处于
// 上游繁忙模型级冷却中的账号数（瞬时负载指标）。
func TestOverviewCountsBusyModelLocked(t *testing.T) {
	p := New("")
	defer p.Close()
	a := newTestAccount("a", 1000, true)
	b := newTestAccount("b", 1000, true)
	p.Add(a)
	p.Add(b)
	a.CoolModelBusy("m", 5, 60, "上游繁忙")
	b.CoolModelBusy("m", 5, 60, "上游繁忙")
	if got := p.Overview()["model_busy_accounts"]; got != 2 {
		t.Fatalf("model_busy_accounts 应为 2，实际 %v", got)
	}
	a.ClearModelBusy("m")
	if got := p.Overview()["model_busy_accounts"]; got != 1 {
		t.Fatalf("清掉 a 后应为 1，实际 %v", got)
	}
}

// TestReportFailureBusyDefaultLeavesAccountUntouched 默认配置下（繁忙冷却关闭）：
// provider 全局繁忙 429 不摸账号状态——不计失败、不解绑粘性、不写冷却，
// 避免上游繁忙波峰污染整个号池。
func TestReportFailureBusyDefaultLeavesAccountUntouched(t *testing.T) {
	p := New("")
	defer p.Close()
	p.SetOptions(Options{StickyTTL: 1800, StickyMaxEntries: 100})
	a := newTestAccount("a", 1000, true)
	p.Add(a)
	p.Sticky().Bind("sess", "a")

	body := `{"error":{"message":"模型服务当前繁忙，请稍候","type":"rate_limit_error","code":429}}`
	p.ReportFailure(a, 429, body, "sess", "deepseek-v4.1-flash-1214")

	if a.Failures != 0 {
		t.Errorf("全局繁忙不应计入账号失败数，实际 %d", a.Failures)
	}
	if got := p.Sticky().Get("sess"); got != "a" {
		t.Errorf("全局繁忙不应解绑会话粘性，实际绑定到 %q", got)
	}
	if a.ModelCooled("deepseek-v4.1-flash-1214") || a.BusyStreakFor("deepseek-v4.1-flash-1214") != 0 {
		t.Error("默认不应写账号×模型繁忙冷却/连续计数")
	}
	if !a.Healthy() {
		t.Error("账号不应被冷却")
	}
}

// TestBusyLadderDefaultIncrements 默认（base=0,max=0）走递增退避阶梯：
// 首次 15s，连续命中逐级 30s→60s→180s→300s…封顶 12h；同窗口重复命中不升档；
// 成功一次清零。
func TestBusyLadderDefaultIncrements(t *testing.T) {
	a := &Account{Name: "acc", Enabled: true, Session: "sess"}
	want := []float64{15, 30, 60, 180, 300, 600, 900, 1800, 3600, 10800, 21600, 43200, 43200}
	for i, w := range want {
		until := a.CoolModelBusy("m", 0, 0, "繁忙")
		if d := until - nowF(); d < w-1 || d > w+1 {
			t.Fatalf("第 %d 档应为约 %.0fs，实际 %.1fs", i+1, w, d)
		}
		if got := a.BusyStreakFor("m"); got != i+1 && i+1 < len(want) {
			t.Fatalf("第 %d 次后 streak 应为 %d，实际 %d", i+1, i+1, got)
		}
		// 窗口内重复命中：不延长、不升档。
		if u2 := a.CoolModelBusy("m", 0, 0, "繁忙"); u2 != until {
			t.Fatalf("窗口内重复命中不应延长：%v → %v", until, u2)
		}
		// 模拟到期。
		a.rt.mu.Lock()
		a.rt.modelCool[modelCoolKey("m")] = modelCooldown{Until: nowF() - 1, Busy: true}
		a.rt.mu.Unlock()
	}
	// 成功清零。
	a.ClearModelBusy("m")
	if a.BusyStreakFor("m") != 0 {
		t.Fatalf("成功后 streak 应清零，实际 %d", a.BusyStreakFor("m"))
	}
	until := a.CoolModelBusy("m", 0, 0, "繁忙")
	if d := until - nowF(); d < 14 || d > 16 {
		t.Fatalf("清零后再次命中应回到第 1 档 15s，实际 %.1fs", d)
	}
}

// TestBusyLadderRetryAfter 上游给了 Retry-After：比阶梯更长时取更长，窗口内命中只把
// 截止时刻推到 Retry-After。
func TestBusyLadderRetryAfter(t *testing.T) {
	a := &Account{Name: "acc", Enabled: true, Session: "sess"}
	until := a.CoolModelBusyRetryAfter("m", 0, 0, 120, "繁忙")
	if d := until - nowF(); d < 119 || d > 121 {
		t.Fatalf("Retry-After=120 应覆盖 15s 档，实际 %.1fs", d)
	}
	// 更短的 Retry-After 不缩。
	until2 := a.CoolModelBusyRetryAfter("m", 0, 0, 5, "繁忙")
	if until2 != until {
		t.Fatalf("更短的 Retry-After 不应缩短退避：%v → %v", until, until2)
	}
	// 到期后再次命中：阶梯升档（30s）与 Retry-After 取更长。
	a.rt.mu.Lock()
	a.rt.modelCool[modelCoolKey("m")] = modelCooldown{Until: nowF() - 1, Busy: true}
	a.rt.mu.Unlock()
	until3 := a.CoolModelBusyRetryAfter("m", 0, 0, 0, "繁忙")
	if d := until3 - nowF(); d < 29 || d > 31 {
		t.Fatalf("第二档应约 30s，实际 %.1fs", d)
	}
	if got := a.BusyStreakFor("m"); got != 2 {
		t.Fatalf("streak 应为 2，实际 %d", got)
	}
}

// TestBusyProbeHalfOpen 退避到期后进入半开探测：同号同模型同时只放 1 个并发；
// 成功后清零、探测租约释放。
func TestBusyProbeHalfOpen(t *testing.T) {
	a := &Account{Name: "acc", Enabled: true, Session: "sess"}
	a.CoolModelBusy("m", 0, 0, "繁忙")
	if a.BusyProbeBusy("m") {
		t.Fatal("退避窗口内不应有探测租约")
	}
	// 到期。
	a.rt.mu.Lock()
	a.rt.modelCool[modelCoolKey("m")] = modelCooldown{Until: nowF() - 1, Busy: true}
	a.rt.mu.Unlock()
	if !a.AcquireBusyProbe("m") {
		t.Fatal("到期后第一个请求应拿到探测租约")
	}
	if a.AcquireBusyProbe("m") {
		t.Fatal("探测租约已被占用时第二个请求不应拿到")
	}
	if !a.BusyProbeBusy("m") {
		t.Fatal("租约应处于占用态")
	}
	// 释放后再拿得到。
	a.ReleaseBusyProbe("m")
	if !a.AcquireBusyProbe("m") {
		t.Fatal("释放后应能再拿租约")
	}
	// 成功清零也会清租约。
	a.ClearModelBusy("m")
	if a.BusyProbeBusy("m") {
		t.Fatal("成功后应清掉探测租约")
	}
}

// TestAcquireSkipsProbeOccupied busy 退避到期但探测租约被占用时，选号跳过该号
// （有别的号时选别的），避免多个并发请求一起打回刚被限流的号。
func TestAcquireSkipsProbeOccupied(t *testing.T) {
	p := New("")
	defer p.Close()
	p.SetOptions(Options{Strategy: "round_robin", PickTopN: 5, StickyTTL: 0, StickyMaxEntries: 10, BusyLadder: true})
	a := newTestAccount("a", 1000, true)
	b := newTestAccount("b", 1000, true)
	p.Add(a)
	p.Add(b)
	a.CoolModelBusy("m", 0, 0, "繁忙")
	// a 退避到期，但探测租约被别人占着。
	a.rt.mu.Lock()
	a.rt.modelCool[modelCoolKey("m")] = modelCooldown{Until: nowF() - 1, Busy: true}
	a.rt.mu.Unlock()
	if !a.AcquireBusyProbe("m") {
		t.Fatal("预置探测租约失败")
	}
	for i := 0; i < 5; i++ {
		got, err := p.Acquire(nil, "m", "")
		if err != nil {
			t.Fatalf("选号失败：%v", err)
		}
		if got.Name == "a" {
			t.Fatalf("a 的探测租约被占用，不应再选中它")
		}
		p.ReleaseModel(got, "m")
	}
}

// TestAcquirePrefersAccountNotRecentlyRateLimited 近期被非繁忙 429 打回的号
// 在候选里排到后面（有干净的号时优先选干净的）。
func TestAcquirePrefersAccountNotRecentlyRateLimited(t *testing.T) {
	p := New("")
	defer p.Close()
	p.SetOptions(Options{Strategy: "round_robin", PickTopN: 5, StickyTTL: 0, StickyMaxEntries: 10, BusyLadder: true, BusyRateAvoid: 60})
	a := newTestAccount("a", 1000, true)
	b := newTestAccount("b", 1000, true)
	p.Add(a)
	p.Add(b)
	a.NoteUpstreamRate(60)
	for i := 0; i < 5; i++ {
		got, err := p.Acquire(nil, "m", "")
		if err != nil {
			t.Fatalf("选号失败：%v", err)
		}
		if got.Name == "a" {
			t.Fatalf("a 刚被 429 过，有干净的 b 时应优先选 b")
		}
		p.ReleaseModel(got, "m")
	}
	// 全部都被 429 过：仍可选（不阻塞）。
	b.NoteUpstreamRate(60)
	if got, err := p.Acquire(nil, "m", ""); err != nil || got == nil {
		t.Fatalf("全是被 429 过的号时仍应可选，得到 %v %v", got, err)
	}
}

// TestNextBusyRecovery 全池 busy 退避时给出最早的恢复等待秒数。
func TestNextBusyRecovery(t *testing.T) {
	p := New("")
	defer p.Close()
	p.SetOptions(Options{StickyTTL: 0, StickyMaxEntries: 10, BusyLadder: true})
	a := newTestAccount("a", 1000, true)
	b := newTestAccount("b", 1000, true)
	p.Add(a)
	p.Add(b)
	if w := p.NextBusyRecovery("m", nil); w != 0 {
		t.Fatalf("无退避时应返回 0，得到 %.2f", w)
	}
	a.CoolModelBusy("m", 0, 0, "繁忙") // 15s
	a.rt.mu.Lock()
	a.rt.modelCool[modelCoolKey("m")] = modelCooldown{Until: nowF() + 20, Busy: true}
	a.rt.mu.Unlock()
	b.CoolModelBusy("m", 0, 0, "繁忙") // 15s
	a.rt.mu.Lock()
	a.rt.modelCool[modelCoolKey("m")] = modelCooldown{Until: nowF() + 20, Busy: true}
	a.rt.mu.Unlock()
	if w := p.NextBusyRecovery("m", nil); w < 14 || w > 21 {
		t.Fatalf("最早恢复应约 15s，得到 %.2f", w)
	}
	if w := p.NextBusyRecovery("m", []string{"a", "b"}); w != 0 {
		t.Fatalf("排除全部账号后应返回 0，得到 %.2f", w)
	}
}

// TestBusyLadderEscalatesPastDecayWindow 阶梯高档（≥30m）到期后再次命中必须继续升档：
// 固定的 10 分钟衰减窗口不能把「30 分钟后才再次被拒」误判成新一轮（回到 15s）。
func TestBusyLadderEscalatesPastDecayWindow(t *testing.T) {
	a := &Account{Name: "acc", Enabled: true, Session: "sess"}
	var prev float64
	for i := 1; i <= len(busyCooldownLadder); i++ {
		until := a.CoolModelBusy("m", 0, 0, "繁忙")
		prev = until - nowF()
		if got := a.BusyStreakFor("m"); got != i {
			t.Fatalf("第 %d 次后 streak 应为 %d，实际 %d", i, i, got)
		}
		// 模拟「退避完整到期后」再被拒：把 busyAt 拨回到 lastAt 的对应位置，
		// 让 n-t ≈ 上次退避时长（而不是瞬间到期）。
		a.rt.mu.Lock()
		a.rt.modelCool[modelCoolKey("m")] = modelCooldown{Until: nowF() - 1, Busy: true, Dur: prev}
		a.rt.busyAt[modelCoolKey("m")] = nowF() - prev - 1
		a.rt.mu.Unlock()
	}
	if last := busyCooldownLadder[len(busyCooldownLadder)-1]; prev < last-1 || prev > last+1 {
		t.Fatalf("最高档应为 %.0fs，实际 %.0fs", last, prev)
	}
}

// TestBusyProbeReleasedOnAttemptEnd 半开探测租约必须在 attempt 结束时释放：
//   - 429 → CoolModelBusy 升档时释放；
//   - 非 busy 失败（400/502/客户端取消）→ ReleaseModel 释放，不能冻结 30s；
//   - 成功 → ClearModelBusy 释放（已有测试）。
func TestBusyProbeReleasedOnAttemptEnd(t *testing.T) {
	p := New("")
	defer p.Close()
	p.SetOptions(Options{Strategy: "round_robin", PickTopN: 5, StickyTTL: 0, StickyMaxEntries: 10, BusyLadder: true})
	a := newTestAccount("a", 1000, true)
	p.Add(a)

	// 429 场景：到期后拿探测租约 → 再被 429 → CoolModelBusy 释放租约。
	a.CoolModelBusy("m", 0, 0, "繁忙")
	a.rt.mu.Lock()
	a.rt.modelCool[modelCoolKey("m")] = modelCooldown{Until: nowF() - 1, Busy: true}
	a.rt.mu.Unlock()
	if !a.AcquireBusyProbe("m") {
		t.Fatal("到期后应能拿探测租约")
	}
	a.CoolModelBusy("m", 0, 0, "繁忙")
	if a.BusyProbeBusy("m") {
		t.Fatal("CoolModelBusy（429）应释放探测租约")
	}

	// 非 busy 失败场景：到期 → 拿探测租约 → ReleaseModel → 租约释放，账号立刻可选。
	a.rt.mu.Lock()
	a.rt.modelCool[modelCoolKey("m")] = modelCooldown{Until: nowF() - 1, Busy: true}
	a.rt.mu.Unlock()
	if !a.AcquireBusyProbe("m") {
		t.Fatal("到期后应能再拿探测租约")
	}
	if a.BusyProbeBusy("m") != true {
		t.Fatal("租约应处于占用态")
	}
	// 模拟 attempt 结束（400 / 502 / 客户端取消）：调用 ReleaseModel。
	p.ReleaseModel(a, "m")
	if a.BusyProbeBusy("m") {
		t.Fatal("ReleaseModel 应释放探测租约（否则该号会被冻结 30s）")
	}
	// 释放后立即可被选中（streak>0, cooled=false, 无租约）。
	if !a.HealthyForModel("m") {
		t.Fatal("冷却已过期应健康")
	}
	if got, err := p.Acquire(nil, "m", ""); err != nil || got.Name != "a" {
		t.Fatalf("释放租约后应能再选中 a，得到 %v %v", got, err)
	}
	p.ReleaseModel(a, "m")
}

// TestNextBusyRecoveryIncludesProbeWait 恢复等待应把「正被别的请求探测」的号算进去
// （等它出结论，通常几百毫秒），不能因为它在探测中就认为「无可等待」→ 立即 429。
func TestNextBusyRecoveryIncludesProbeWait(t *testing.T) {
	p := New("")
	defer p.Close()
	p.SetOptions(Options{StickyTTL: 0, StickyMaxEntries: 10, BusyLadder: true})
	a := newTestAccount("a", 1000, true)
	p.Add(a)

	a.CoolModelBusy("m", 0, 0, "繁忙")
	a.rt.mu.Lock()
	a.rt.modelCool[modelCoolKey("m")] = modelCooldown{Until: nowF() - 1, Busy: true}
	a.rt.mu.Unlock()
	// 到期后另一请求正在探测（租约占满）。
	if !a.AcquireBusyProbe("m") {
		t.Fatal("预置探测租约失败")
	}
	if w := p.NextBusyRecovery("m", nil); w <= 0 || w > 31 {
		t.Fatalf("探测占用中也应作为等待目标（约 30s 租约剩余），得到 %.2f", w)
	}
	// 冷却中的号即便探测租约残留（异常态）也要按冷却到期算等待。
	b := newTestAccount("b", 1000, true)
	p.Add(b)
	b.CoolModelBusy("m", 0, 0, "繁忙")
	b.rt.mu.Lock()
	if b.rt.busyProbe == nil {
		b.rt.busyProbe = map[string]float64{}
	}
	b.rt.busyProbe[modelCoolKey("m")] = nowF() + 30
	b.rt.mu.Unlock()
	if w := p.NextBusyRecovery("m", []string{"a"}); w < 14 || w > 16 {
		t.Fatalf("应取 b 的冷却到期（约 15s），得到 %.2f", w)
	}
}
