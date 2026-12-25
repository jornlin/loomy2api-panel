package server

import (
	"testing"
	"time"
)

// TestPoolGateLevels 窗口内 429 占比决定档位：低占比满速，高占比最低速。
func TestPoolGateLevels(t *testing.T) {
	g := newPoolGate()
	g.configure(8, time.Minute, 4, 0.25, 0.60, 2)

	// 样本不足：满速
	for i := 0; i < 2; i++ {
		g.record("m", true)
	}
	if lvl, lim := g.level("m"); lvl != 0 || lim != 0 {
		t.Fatalf("样本不足应不限并发（level=0 limit=0），实际 level=%d limit=%d", lvl, lim)
	}
	for i := 0; i < 2; i++ {
		g.record("m", false)
	}
	if lvl, lim := g.level("m"); lvl != 1 || lim != 4 {
		t.Fatalf("占比 50%% 应半速（level=1 limit=4），实际 level=%d limit=%d", lvl, lim)
	}
	for i := 0; i < 4; i++ {
		g.record("m", true)
	}
	if lvl, lim := g.level("m"); lvl != 2 || lim != 2 {
		t.Fatalf("占比 75%% 应最低速，实际 level=%d limit=%d", lvl, lim)
	}
	// 全是 200 → 回健康态（不限并发）
	for i := 0; i < 20; i++ {
		g.record("m", false)
	}
	if lvl, lim := g.level("m"); lvl != 0 || lim != 0 {
		t.Fatalf("恢复正常应不限并发（level=0 limit=0），实际 level=%d limit=%d", lvl, lim)
	}
}

// TestPoolGateAcquireRelease 半速档并发槽位占用与释放。
func TestPoolGateAcquireRelease(t *testing.T) {
	g := newPoolGate()
	g.configure(4, time.Minute, 1, 0.25, 0.60, 1)
	// 50% 429 → 半速档（limit=2）。
	g.record("m", true)
	g.record("m", false)

	if w, ok := g.acquire("m"); !ok || w != 0 {
		t.Fatalf("首个槽位应可立即获取，wait=%v ok=%v", w, ok)
	}
	if w, ok := g.acquire("m"); !ok || w != 0 {
		t.Fatalf("第二个槽位应可立即获取，wait=%v ok=%v", w, ok)
	}
	if _, ok := g.acquire("m"); ok {
		t.Fatal("满槽时不应再获取到")
	}
	g.release("m")
	if w, ok := g.acquire("m"); !ok || w != 0 {
		t.Fatalf("释放后应可获取，wait=%v ok=%v", w, ok)
	}
	g.release("m")
	g.release("m")
}

// TestPoolGateMinLevelSpacing 最低档下连续放行要有平滑间隔（nextRelease 生效）。
func TestPoolGateMinLevelSpacing(t *testing.T) {
	g := newPoolGate()
	g.configure(8, time.Minute, 1, 0.25, 0.60, 4) // 最低档并发 4
	g.record("m", true)
	// 最低档：第一次放行后 nextRelease 生效，后续请求要等间隔。
	if _, ok := g.acquire("m"); !ok {
		t.Fatal("首个槽位应可获取")
	}
	if w, ok := g.acquire("m"); ok {
		t.Fatal("最低档平滑间隔应让后续请求等待")
	} else if w <= 0 {
		t.Fatalf("应返回正等待时长，实际 %v", w)
	}
	g.release("m")
}

// TestPoolGateHealthyUnlimited 健康态（无样本或 429 占比低于阈值）不限制并发。
func TestPoolGateHealthyUnlimited(t *testing.T) {
	g := newPoolGate()
	g.configure(2, time.Minute, 4, 0.25, 0.60, 1)
	// 样本不足：不应限流
	for i := 0; i < 50; i++ {
		if _, ok := g.acquire("m"); !ok {
			t.Fatalf("健康态第 %d 个并发不应被拒", i)
		}
	}
	// 全是成功：仍不限流
	for i := 0; i < 20; i++ {
		g.record("m", false)
	}
	for i := 0; i < 50; i++ {
		if _, ok := g.acquire("m"); !ok {
			t.Fatalf("全成功时第 %d 个并发不应被拒", i)
		}
	}
}
