// Package proxy 短效代理 IP 池（与具体供应商解耦：Provider 接口 + 通用管理逻辑）。
//
// 设计目标（独立包，可直接迁移到其它项目）：
//   - Provider：负责「取 IP / 验活 / 余额」的供应商适配（内置快代理私密代理实现）；
//   - Pool：优先走 IP（池启用时只要有在飞请求就按并发取 IP，有活跃 IP 且有空闲槽位
//     时请求一定走 IP；TTL 用满不主动释放、到期后按需补新、主动验活）、**并发槽位池**
//     （每个 IP 有 ip_capacity_concurrency 个并发槽位，任何账号的请求都可占任意槽位，
//     请求结束归还）、详细生命周期日志与统计；无可用槽位时返回 nil，由调用方按
//     FallbackAllowed 回退直连（受 direct_max_concurrency 限制）或报 ErrNoProxyExit。
//
// 生命周期（IP 取到后）：
//   - active：TTL 内始终可用，**不因请求失败/风控摘除**；
//   - expired：TTL 到期；invalid：供应商验活确认失效；released：人工释放。
package proxy

import (
	"context"
	"time"
)

// ProxyIP 一个代理出口。
type ProxyIP struct {
	// Addr host:port（HTTP/HTTPS 代理）。
	Addr string `json:"addr"`
	// Username/Password 供应商鉴权（可空：IP 白名单模式）。
	// 持久化到 proxy.json（重启后仍能走该 IP）；面板 Snapshot 里会清掉不回显。
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
	// AcquiredAt/ExpiresAt 生命周期（本地时间；ExpiresAt 优先用供应商返回的真实到期时间）。
	AcquiredAt time.Time `json:"acquired_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	// State active | expired | invalid | released
	State string `json:"state"`
	// InFlight 当前占用的并发槽位数（0..Capacity）。
	InFlight int `json:"in_flight"`
	// Capacity 该 IP 的并发槽位数（取到 IP 时按配置 ip_capacity_concurrency 写入）。
	Capacity int `json:"capacity"`
	// InFlightAccounts 当前占用槽位的账号 → 占用槽位数（动态，仅展示，不参与路由）。
	InFlightAccounts map[string]int `json:"in_flight_accounts,omitempty"`
	// 统计
	Requests   int64     `json:"requests"`
	Success    int64     `json:"success"`
	Fail       int64     `json:"fail"`
	Tokens     int64     `json:"tokens"`
	RiskLocks  int64     `json:"risk_locks"`
	LastUsedAt time.Time `json:"last_used_at,omitempty"`
	// LastCheckAt/LastCheckOK 最近一次验活（自测）的时间与结果（LastCheckAt 为零 = 还没测过）。
	LastCheckAt time.Time `json:"last_check_at,omitempty"`
	LastCheckOK bool      `json:"last_check_ok"`
	// LastError 最近一次经该 IP 的请求错误（成功即清空），面板展示用。
	LastError string `json:"last_error,omitempty"`
	Source    string `json:"source,omitempty"`
	// 供应商侧剩余可提取数量（可选，面板展示用）。
	OrderLeft int `json:"order_left,omitempty"`
}

// BalanceInfo 供应商余额快照（按量付费订单）。
// Remain 剩余去重量，Fetch 剩余提取量；任一耗尽都不能继续提取（不支持时为 -1）。
type BalanceInfo struct {
	Remain int `json:"remain"`
	Fetch  int `json:"fetch"`
}

// Provider 代理供应商适配接口。实现必须并发安全。
type Provider interface {
	// Name 供应商名（kuaidaili / generic ...）。
	Name() string
	// Fetch 拉取 n 个新代理（n>0）。返回的 ProxyIP 至少填 Addr（及 Username/Password）。
	Fetch(ctx context.Context, n int) ([]ProxyIP, error)
	// CheckAlive 批量验活：返回仍可用的 addr 集合。实现可调供应商官方接口，
	// 也可走本地探测；不支持时返回 nil, nil（由 Pool 走本地探测兜底）。
	CheckAlive(ctx context.Context, addrs []string) (alive []string, err error)
	// ValidSeconds 查询指定代理的剩余有效期（秒）；不支持返回 nil, nil。
	ValidSeconds(ctx context.Context, addrs []string) (map[string]int64, error)
	// Balance 剩余可提取 IP 数（按量付费）；不支持返回 -1, nil。
	Balance(ctx context.Context) (int, error)
	// BalanceDetail 完整余额（去重量 + 提取量）；不支持返回 -1 字段。
	BalanceDetail(ctx context.Context) (BalanceInfo, error)
}

// Config 代理池运行参数（热改）。
type Config struct {
	Enabled bool `json:"enabled"`
	// DirectMaxConcurrency 直连兜底并发上限：无可用 IP/槽位时，最多允许该并发数的
	// 请求回退直连（避免过多暴露本地 IP 触发风控）；0 = 不允许直连。有 IP 时始终优先走 IP。
	DirectMaxConcurrency int `json:"direct_max_concurrency"`
	// IPCapacityConcurrency 单个代理 IP 的并发槽位数（任何账号可占）。
	IPCapacityConcurrency int `json:"ip_capacity_concurrency"`
	// MaxIPs 同时在线的最大 IP 数（0 = 不限制，但供应商配额兜底）。
	MaxIPs int `json:"max_ips"`
	// TTLSeconds 单个 IP 预期寿命兜底（真实剩余有效期以供应商 getdpsvalidtime 为准）；
	// 到期先实际验活确认：仍可用则刷新有效期继续用，不可用才标 expired。
	TTLSeconds int `json:"ttl_seconds"`
	// CheckIntervalSeconds 主动验活间隔（0 = 关闭主动验活）。
	CheckIntervalSeconds int `json:"check_interval_seconds"`
	// ProbeURL 本地验活探测地址（供应商无验活接口时兜底）；空 = 不探测。
	ProbeURL string `json:"probe_url"`
	// FallbackDirect 无可用 IP/槽位（或代理未启用）时是否回退原生直连。
	// true（默认）= 直连并发 < DirectMaxConcurrency 时允许兜底；false = 返回 503。
	// 代理未启用（Enabled=false）时始终允许直连，与 FallbackAllowed 一致。
	FallbackDirect bool `json:"fallback_direct"`
}

// DefaultConfig 默认：有请求即取 IP（优先走 IP），单 IP 15 个并发槽位，最多 8 个 IP，
// TTL 2h，每 60s 验活；无可用 IP 时最多 10 个并发直连兜底。
func DefaultConfig() Config {
	return Config{
		Enabled:               false,
		DirectMaxConcurrency:  10,
		IPCapacityConcurrency: 15,
		MaxIPs:                8,
		TTLSeconds:            7200,
		CheckIntervalSeconds:  60,
		FallbackDirect:        true,
	}
}

// Stats 运行快照（面板展示用）。
type Stats struct {
	Enabled       bool      `json:"enabled"`
	ActiveIPs     int       `json:"active_ips"`
	TotalAcq      int64     `json:"total_acquired"`
	TotalReqs     int64     `json:"total_requests"`
	TotalFail     int64     `json:"total_fail"`
	TotalRisk     int64     `json:"total_risk_locks"`
	LastAcquireAt time.Time `json:"last_acquire_at,omitempty"`
	LastError     string    `json:"last_error,omitempty"`
	Balance       int       `json:"balance"`       // 剩余去重量，-1 = 未知
	FetchBalance  int       `json:"fetch_balance"` // 剩余提取量，-1 = 未知
	BalanceAt     time.Time `json:"balance_at,omitempty"`
	BalanceError  string    `json:"balance_error,omitempty"`
}
