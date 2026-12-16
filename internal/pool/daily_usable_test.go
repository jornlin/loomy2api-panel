package pool

import "testing"

// DailyUsableToday 必须区分两种口径：
//   - WorkspaceVerified=true（2.0 points-summary 权威）：daily>0 才算可用，0 就是真的没有；
//   - WorkspaceVerified=false（2.0 不可用降级）：沿用 0.9 旧口径，避免全池停摆。
func TestDailyUsableTodayWorkspaceVerified(t *testing.T) {
	today := todayKey()
	daily := int64(5000)
	zero := int64(0)

	a := &Account{DailyBalance: &daily, DailyCycleDate: today, WorkspaceVerified: true}
	if !a.DailyUsableToday() {
		t.Error("2.0 daily=5000 当天 → 可用")
	}

	// 关键回归：2.0 报 daily=0（今天未领/已用完）时必须判不可用；
	// 旧逻辑只看 DailyBalance>0 会把它当可用，流量就烧永久积分了。
	b := &Account{DailyBalance: &zero, DailyCycleDate: today, WorkspaceVerified: true}
	if b.DailyUsableToday() {
		t.Error("2.0 daily=0 → 不可用")
	}

	// 2.0 不可用（降级）且 0.9 说 5000 → 旧口径可用
	c := &Account{DailyBalance: &daily, DailyCycleDate: today, WorkspaceVerified: false}
	if !c.DailyUsableToday() {
		t.Error("降级口径下 0.9 dailyBalance=5000 → 可用")
	}

	// 日期不是今天（跨日旧快照）→ 永远不可用
	d := &Account{DailyBalance: &daily, DailyCycleDate: "2000-01-01", WorkspaceVerified: true}
	if d.DailyUsableToday() {
		t.Error("非今日周期日 → 不可用")
	}
}
