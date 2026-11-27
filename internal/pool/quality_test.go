package pool

import (
	"testing"
	"time"
)

// TestAcquireSkipsModelCooledInFallback 模型回落冷却必须压过「全冷却兜底」：
// 兜底只该救「整体冷却」的号，不该把已知会对该模型回落的号再送进去。
func TestAcquireSkipsModelCooledInFallback(t *testing.T) {
	p := New("")
	defer p.Close()
	bal := int64(1000)
	a := &Account{
		Name: "acc", Enabled: true, Session: "sess",
		ExpireAt: time.Now().Add(24 * time.Hour).Unix(), Available: &bal,
	}
	p.Add(a)
	a.CoolModel("qwen3.8-flash", 600, "模型回落：spark")

	if got, err := p.Acquire(nil, "qwen3.8-flash", ""); err == nil {
		t.Fatalf("模型级冷却的号不应被兜底选中，得到 %s", got.Name)
	}
	// 换一个模型仍可用：冷却只锁该模型。
	if got, err := p.Acquire(nil, "spark-x2.6", ""); err != nil || got.Name != "acc" {
		t.Fatalf("换模型应可用，得到 %v %v", got, err)
	}
}

func TestModelQualityCounters(t *testing.T) {
	a := &Account{Name: "acc", Enabled: true}
	a.NoteModelCheck()
	a.NoteModelMismatch("qwen3.8-flash", "spark-x2.6-low")
	checks, mism, last, served, requested := a.ModelQuality()
	if checks != 2 || mism != 1 || last == 0 {
		t.Fatalf("计数异常 checks=%d mism=%d last=%v", checks, mism, last)
	}
	if served["spark-x2.6-low"] != 1 || requested["qwen3.8-flash"] != 1 {
		t.Fatalf("分布异常 served=%v requested=%v", served, requested)
	}
	if !a.ModelQualityLow(1, 0.5) {
		t.Error("1/2 = 50%% 应判定低质量")
	}
	if a.ModelQualityLow(3, 0.5) {
		t.Error("样本不足 3 次不应判定低质量")
	}
}

func TestModelCooldownPersistence(t *testing.T) {
	a := &Account{Name: "acc", Enabled: true}
	a.CoolModel("qwen3.8-flash", 600, "模型回落：spark")
	snap := a.ModelCooldownsSnapshot()
	if len(snap) != 1 {
		t.Fatalf("快照应有 1 条，得到 %v", snap)
	}
	b := &Account{Name: "acc", Enabled: true}
	b.RestoreModelCooldowns(snap)
	if !b.ModelCooled("qwen3.8-flash") {
		t.Error("重启恢复后模型冷却应仍生效")
	}
	// 已过期的冷却不恢复。
	b2 := &Account{Name: "acc", Enabled: true}
	b2.RestoreModelCooldowns(map[string]modelCooldown{
		"qwen3.8-flash": {Until: nowF() - 10, Reason: "过期"},
	})
	if b2.ModelCooled("qwen3.8-flash") {
		t.Error("过期冷却不应被恢复")
	}
}

func TestModelMismatchLongBlock(t *testing.T) {
	p := New("")
	defer p.Close()
	bal := int64(1000)
	a := &Account{Name: "acc", Enabled: true, Session: "sess",
		ExpireAt: time.Now().Add(24 * time.Hour).Unix(), Available: &bal}
	p.Add(a)
	pol := MismatchPolicy{
		Cool: true, CooldownSeconds: 600,
		BlockAfter: 3, BlockSeconds: 86400,
	}
	for i := 0; i < 3; i++ {
		p.ReportModelMismatch(a, "qwen3.8-flash", "spark-x2.6-low", "", pol)
	}
	snap := a.ModelCooldownsSnapshot()
	item, ok := snap["qwen3.8-flash"]
	if !ok {
		t.Fatal("第三次回落应写入模型冷却")
	}
	if left := item.Until - nowF(); left < 80000 {
		t.Errorf("第三次回落应改成长封禁（>22h），实际剩余 %.0fs（reason=%s）", left, item.Reason)
	}
}

func TestResetModelQualityAll(t *testing.T) {
	p := New("")
	defer p.Close()
	a := &Account{Name: "acc", Enabled: true}
	p.Add(a)
	a.NoteModelCheck()
	a.NoteModelMismatch("qwen3.8-flash", "spark-x2.6-low")
	if n := p.ResetModelQualityAll(); n != 1 {
		t.Fatalf("应处理 1 个账号，得到 %d", n)
	}
	checks, mism, last, served, requested := a.ModelQuality()
	if checks != 0 || mism != 0 || last != 0 || len(served) != 0 || len(requested) != 0 {
		t.Fatalf("清零后仍有残留: %d %d %v %v %v", checks, mism, last, served, requested)
	}
}

func TestCoolModelNeverShortens(t *testing.T) {
	a := &Account{Name: "acc", Enabled: true}
	a.CoolModel("qwen3.8-flash", 86400, "长封禁")
	a.CoolModel("qwen3.8-flash", 600, "短冷却")
	item := a.ModelCooldownsSnapshot()["qwen3.8-flash"]
	if left := item.Until - nowF(); left < 80000 {
		t.Errorf("短冷却不应把 24h 长封禁改短，实际剩余 %.0fs", left)
	}
}

func TestModelCoolKeyIgnoresPrefixAndCase(t *testing.T) {
	a := &Account{Name: "acc", Enabled: true}
	a.CoolModel("imodel/Qwen3.8-Flash", 600, "回落")
	if !a.ModelCooled("qwen3.8-flash") {
		t.Error("imodel/ 前缀与大小写差异不应绕过模型冷却")
	}
	a.NoteModelMismatch("imodel/Qwen3.8-Flash", "spark-x2.6-low")
	if got := a.ModelMismatchCountFor("qwen3.8-flash"); got != 1 {
		t.Errorf("回落计数应按归一化 key 合并，得到 %d", got)
	}
}
