package server

import (
	"testing"
	"time"
)

// TestBusyGateSingleRetryUnchanged 没有并发重试排队时，闸门不额外增加延迟。
func TestBusyGateSingleRetryUnchanged(t *testing.T) {
	g := newBusyGate()
	d := 200 * time.Millisecond
	got := g.reserve("deepseek-v4.1-flash-1214", d, 125*time.Millisecond)
	if got < d || got > d+80*time.Millisecond {
		t.Fatalf("单个重试应约等 %v，实际 %v", d, got)
	}
}

// TestBusyGateSpreadsConcurrentRetries 同一模型的并发重试按间隔排队错峰，
// 越晚到的等待越久；间隔带 ±50% 抖动，只断言单调递增与边界。
func TestBusyGateSpreadsConcurrentRetries(t *testing.T) {
	g := newBusyGate()
	d := 200 * time.Millisecond
	spacing := 100 * time.Millisecond
	var waits []time.Duration
	for i := 0; i < 5; i++ {
		waits = append(waits, g.reserve("m", d, spacing))
	}
	// 第 1 个 ≈ 200ms；后续每个至少比前一个多 50ms（spacing 的 -50% 抖动）。
	if waits[0] < d || waits[0] > d+80*time.Millisecond {
		t.Fatalf("第 1 个等待 %v，期望约 %v", waits[0], d)
	}
	for i := 1; i < len(waits); i++ {
		if waits[i]-waits[i-1] < spacing/2-5*time.Millisecond {
			t.Fatalf("并发重试未错峰：waits=%v（第 %d 个只比前一个晚 %v）", waits, i, waits[i]-waits[i-1])
		}
		if waits[i]-waits[i-1] > spacing*3/2+10*time.Millisecond {
			t.Fatalf("错峰间隔过大：waits=%v", waits)
		}
	}
}

// TestBusyGateDifferentModelsIndependent 不同模型各自排队，互不加延迟。
func TestBusyGateDifferentModelsIndependent(t *testing.T) {
	g := newBusyGate()
	d := 150 * time.Millisecond
	for i := 0; i < 5; i++ {
		g.reserve("model-a", d, 100*time.Millisecond)
	}
	got := g.reserve("model-b", d, 100*time.Millisecond)
	if got < d || got > d+80*time.Millisecond {
		t.Fatalf("别的模型不应受 model-a 排队影响，等待 %v，期望约 %v", got, d)
	}
}
