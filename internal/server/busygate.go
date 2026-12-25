// busygate.go 跨请求共享的「上游繁忙」错峰闸门（按模型分组）。
//
// 背景（2026-12-25 实测）：429「模型服务当前繁忙，请稍候」带
// metadata.provider_name=iflytek-spark-loomy-2，是 Loomy 上游推理集群的全局
// 拥塞/限流，与具体账号、模型、客户端都无关：
//   - 同一波繁忙里，9 个不同账号依次尝试全部 429；12 个不同账号并发也全 429；
//   - 上游空闲窗口里，同一账号 6 并发 + 不同账号 10 并发共 19 个请求全部 200；
//   - 不同模型名（含 auto）、不同身份头版本、不同账号，错峰 3s 发也会撞上 429。
//
// 所以「换号」对这类 429 没有意义，真正能做的是别把重试打成风暴：并发请求各自
// 退避时，退避时长几乎相同，重试会在同一秒挤成十几发一起打向上游，把一次集群
// 抖动放大成更长的拥塞。这里让同一模型的并发重试共享一个出发时刻队列，
// 依次错峰放行；单个请求（没有并发排队）时退避时长不变，不增加延迟。
package server

import (
	"math/rand"
	"sync"
	"time"
)

// busyGate 按模型维护「下一次允许发起上游尝试的最早时刻」。
type busyGate struct {
	mu     sync.Mutex
	models map[string]*busyModel
}

type busyModel struct {
	// next 该模型下一个可用的出发时刻；并发重试按此排队错峰。
	next time.Time
}

func newBusyGate() *busyGate {
	return &busyGate{models: map[string]*busyModel{}}
}

// reserve 为本次重试预约出发时刻，返回需要等待的时长。
//
//   - earliest：本请求自己的退避时长（已含指数递增与抖动）；
//   - spacing：同一模型并发重试之间的最小错峰间隔（再叠加 ±50% 抖动）。
//
// 若没有别的重试在排队（next 已在过去），slot 就是 now+earliest，
// 与原来单请求退避完全一致。
func (g *busyGate) reserve(model string, earliest, spacing time.Duration) time.Duration {
	if g == nil {
		return earliest
	}
	if earliest < 0 {
		earliest = 0
	}
	now := time.Now()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.models == nil {
		g.models = map[string]*busyModel{}
	}
	if model == "" {
		model = "_"
	}
	m := g.models[model]
	if m == nil {
		m = &busyModel{}
		g.models[model] = m
	}
	slot := now.Add(earliest)
	if m.next.After(slot) {
		slot = m.next
	}
	wait := slot.Sub(now)
	if spacing > 0 {
		// ±50% 抖动：错开队列里的相邻重试，避免整批同时解冻又撞在一起。
		gap := time.Duration(float64(spacing) * (0.5 + rand.Float64()))
		m.next = slot.Add(gap)
	} else {
		m.next = slot
	}
	return wait
}
