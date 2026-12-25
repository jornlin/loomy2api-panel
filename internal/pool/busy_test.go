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
	p.SetOptions(Options{ModelBusyCool: 5, ModelBusyCoolMax: 60, BusyCool: 3})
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

// TestReportFailureBusyDisabledModelBusyKeepsOldBehavior ModelBusyCool=0 时退回旧行为：
// 只做账号级极短冷却、不记模型级冷却。
func TestReportFailureBusyDisabledModelBusyKeepsOldBehavior(t *testing.T) {
	p := New("")
	defer p.Close()
	p.SetOptions(Options{ModelBusyCool: 0, ModelBusyCoolMax: 0, BusyCool: 3})
	a := &Account{Name: "acc", Enabled: true, Session: "sess"}
	p.Add(a)

	body := `{"error":{"message":"模型服务当前繁忙，请稍候","type":"rate_limit_error","code":429}}`
	p.ReportFailure(a, 429, body, "", "deepseek-v4-flash-0731")
	if a.ModelCooled("deepseek-v4-flash-0731") {
		t.Error("关闭模型繁忙冷却后不应记模型级冷却")
	}
	a.rt.mu.Lock()
	left := a.rt.cooldownUntil - nowF()
	a.rt.mu.Unlock()
	if left <= 0 || left > 4 {
		t.Fatalf("应保留账号级极短冷却，实际 left=%.2fs", left)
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
//   - 上游繁忙冷却（瞬时负载）的号允许兜底借用；
//   - 模型回落 / 限流冷却（这个号对该模型就是坏的）仍必须排除。
func TestAcquireFallbackAllowsBusyCooledButNotMismatchCooled(t *testing.T) {
	// busy 冷却 → 兜底可用
	p := New("")
	defer p.Close()
	a := newTestAccount("a", 1000, true)
	p.Add(a)
	a.CoolModelBusy("m", 5, 60, "上游繁忙")
	if !a.ModelBusyCooled("m") {
		t.Fatal("应处于 busy 模型级冷却")
	}
	got, err := p.Acquire(nil, "m", "")
	if err != nil || got.Name != "a" {
		t.Fatalf("全池 busy 冷却时应兜底选出 a，得到 %v %v", got, err)
	}
	p.ReleaseModel(got, "m")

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
	p.SetOptions(Options{ModelBusyCool: 0, BusyCool: 0, StickyTTL: 1800, StickyMaxEntries: 100})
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
