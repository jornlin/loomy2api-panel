// Package config 配置加载与持久化。
//
// 优先级：环境变量 > config.json > 内置默认。路径相对 config.json 所在目录解析，
// 这样整个项目目录可以放在任意位置。
//
// 设计对齐 workbuddy2api-panel：单文件 config.json、首次启动自动生成（含随机
// api_key）、面板可在线保存且区分「热生效」与「需重启」字段。
package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/misakano7545/loomy2api-panel/internal/safefile"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
)

// 上游默认端点（对齐 Loomy 桌面客户端 2.0.0，见 docs/PROTOCOL.md 与
// docs/CLIENT-2.0-MIGRATION.md）。
const (
	DefaultModelBase   = "https://loomyad.xunfei.cn/api/v1"
	DefaultAccountBase = "https://account.xfinfr.com"
	// DefaultWorkspaceBase 2.0 积分/签到服务（官网同一套）：
	//   GET  {WorkspaceBase}/api/workspace/auth/points-summary
	//   POST {WorkspaceBase}/api/workspace/points/daily-check-in
	DefaultWorkspaceBase = "https://loomy.xunfei.cn"
	DefaultAccountApp    = "GM3LOOMY"

	// 客户端自带的账号服务签名常量。可被配置覆盖。
	DefaultAccessKeyID     = "2thryby66wxi53sk"
	DefaultAccessKeySecret = "zsak6eadrbawz683wf5r3m2snrwj868r"

	// DefaultLoomyVersion 发给上游的 loomy-version 头。
	//
	// 2.0.0 客户端已不再发送该头，但网关仍然接受（2026-12-12 探针：旧新两种
	// 契约访问 points/records、models、chat/completions 均为 200）。保留是为了
	// 让旧部署继续工作；默认值跟随当前客户端版本，避免自报过时版本。
	DefaultLoomyVersion = "2.0.0"

	// DefaultClientIdentity 2.0 新增的 X-Loomy-Client 头值，形如
	// 「loomy-desktop/<版本>」。原生 2.0.2 发送 loomy-desktop/2.0.2（或
	// loomy-desktop/2.0.2-unmarked，当原生 mark 模块不可用时）；这里对齐当前
	// 桌面客户端版本 2.0.2，减少请求形状与官方流量的可区分性。
	DefaultClientIdentity = "loomy-desktop/2.0.2"

	// 登录态有效期：客户端明确申请 14 天，且没有 refresh token。
	SessionExpireSeconds = 14 * 24 * 3600

	DefaultListen = ":17890"
)

// DeviceIDPattern 是 2.0.0 客户端对 X-Loomy-Device-ID 的校验口径。
var DeviceIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._~-]{0,63}$`)

// IdentityValuePattern 是与客户端 VERSION 正则等价的宽松标识校验：
// 形如 loomy-desktop/2.0.0、pi/1.4.0。设备 ID 另用 DeviceIDPattern 的严格口径。
var IdentityValuePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._~/-]{0,127}$`)

// 默认模型目录（上游 /models 失败时的兜底）：对齐当前上游 /v1/models 的裸 id
// （2026-12 实测：上游已不再返回 imodel/ 前缀）。
var fallbackModels = []Model{
	{ID: "spark-x2.6", Name: "Spark X2.6", ContextLength: 1048576},
	{ID: "deepseek-v4.1-flash-1214", Name: "DeepSeek V4.1 Flash 1214", ContextLength: 1000000},
	{ID: "Hy4-Flash", Name: "Hy4.1 Flash", ContextLength: 1000000},
	{ID: "GLM-5.3-Flash", Name: "GLM 5.3 Flash", ContextLength: 1048576},
	{ID: "qwen3.8-flash", Name: "Qwen 3.8 Flash", ContextLength: 1000000},
}

// Model 上游模型目录条目。
type Model struct {
	ID             string   `json:"id"`
	Name           string   `json:"name,omitempty"`
	Multiplier     float64  `json:"multiplier,omitempty"`
	ContextLength  int      `json:"context_length,omitempty"`
	MaxOutput      int      `json:"max_output_tokens,omitempty"`
	Capabilities   []string `json:"capabilities,omitempty"`
	ReasoningTiers []string `json:"reasoning_efforts,omitempty"`
	// 以下字段来自真实 /models 响应（2026-10-21 抓包核对）：
	//   - 上游**没有** multiplier 字段，倍率与「限时免费」都写在 name 里，
	//     形如 "Spark-X2.6-preview(限时免费)(x0.0)" / "DeepSeek V4.1 Flash(x2.0)"；
	//   - type=chat|image，protocol=openai_chat，默认档 default_reasoning_effort。
	IsFree           bool   `json:"is_free,omitempty"`  // 限时免费（倍率 0 或名称标注）
	Type             string `json:"type,omitempty"`     // chat | image
	Protocol         string `json:"protocol,omitempty"` // openai_chat | …
	IsDefault        bool   `json:"is_default_model,omitempty"`
	DefaultReasoning string `json:"default_reasoning_effort,omitempty"`
}

// IsImage 是否图像生成模型（上游 type=image）。
//
// 这类模型只能走 /v1/images/generations；上游对它们的 /chat/completions
// 一律回 404「该模型暂未开放」，而 404 会触发账号短冷却 —— 客户端把图像
// 模型当对话模型选时，网关不该让上游用 404 来告知我们自己目录里写着的事。
func (m Model) IsImage() bool { return strings.EqualFold(m.Type, "image") }

// ProxyPoolConfig 短效代理池配置（与 xiaohuanxiong2api-panel 的 proxy.Config 同名同默认）。
type ProxyPoolConfig struct {
	Enabled  bool   `json:"enabled"`
	Provider string `json:"provider"` // kuaidaili（私密代理）| none
	// 快代理凭据（控制台 → API 安全 / 订单管理）
	SecretID  string `json:"secret_id"`
	SecretKey string `json:"secret_key"`
	OrderID   string `json:"order_id"`
	// 代理鉴权用户名/密码（私密代理默认用户名密码；也可留空用 IP 白名单）
	Username string `json:"username"`
	Password string `json:"password"`
	// DirectMaxConcurrency 原生直连容量：在飞并发低于该值时不取 IP。
	DirectMaxConcurrency int `json:"direct_max_concurrency"`
	// IPCapacityConcurrency 单个代理 IP 的并发承载能力（用于算需要几个 IP）。
	IPCapacityConcurrency int `json:"ip_capacity_concurrency"`
	// MaxIPs 同时在线的最大 IP 数（0 = 不限制，受供应商配额兜底）。
	MaxIPs int `json:"max_ips"`
	// TTLSeconds 单个 IP 预期寿命（未拿到真实到期时间时的兜底）。
	TTLSeconds int `json:"ttl_seconds"`
	// CheckIntervalSeconds 主动验活间隔（0 = 关闭）。
	CheckIntervalSeconds int `json:"check_interval_seconds"`
	// ProbeURL 本地验活探测地址（供应商无验活接口时兜底）；空 = 不探测。
	ProbeURL string `json:"probe_url"`
	// AccountsPerIP 账号—IP 固定分组（>0 启用稳定分组；0 = 按账号哈希直接选 IP）。
	AccountsPerIP int `json:"accounts_per_ip"`
	// FallbackDirect 代理全失效（无可用 IP）时是否回退原生直连；false = 返回 503。
	FallbackDirect bool `json:"fallback_direct"`
}

// DefaultProxyPool 经济模式默认：低峰直连（≤10 并发），超阈值才取 IP，
// 单 IP 按 18 并发估算，最多 8 个 IP，TTL 2h，每 60s 验活，40 号/IP。
func DefaultProxyPool() ProxyPoolConfig {
	return ProxyPoolConfig{
		Provider:              "kuaidaili",
		DirectMaxConcurrency:  10,
		IPCapacityConcurrency: 18,
		MaxIPs:                8,
		TTLSeconds:            7200,
		CheckIntervalSeconds:  60,
		AccountsPerIP:         40,
		FallbackDirect:        true,
	}
}

// Config 全量配置。字段名即 config.json 的键名（独立结构体便于面板表单绑定）。
//
// 标了 `json:"-"` 的字段是**已失效的遗留项**：没有任何运行时代码读取它们，
// 出现在旧 config.json 里只会误导使用者。它们不参与读写，加载时由
// DeprecatedKeys 从文件里剥离（见 normalize）。
type Config struct {
	Listen  string   `json:"listen"`
	APIKeys []string `json:"api_keys"` // 空 = 不鉴权；面板登录也用这把
	// ImageTagModels 需要把 data URI 图片转成 <image_base64> 标记的模型（子串匹配）。
	// 默认空 = 一律透传标准 image_url；详见 internal/server/imgtag.go 的实测依据。
	ImageTagModels []string `json:"image_tag_models"`
	AuthDir        string   `json:"auth_dir"`
	StateFile      string   `json:"state_file"`

	Upstream      string `json:"upstream"`
	AccountBase   string `json:"account_base"`
	WorkspaceBase string `json:"workspace_base"`
	AccountAppID  string `json:"account_appid"`
	AccessKeyID   string `json:"access_key_id"`
	AccessKeySec  string `json:"access_key_secret"`
	LoomyVersion  string `json:"loomy_version"`
	// 2.0.0 客户端的身份头。为空表示不发送，行为与 1.x 完全一致。
	ClientIdentity string `json:"x_loomy_client"`    // X-Loomy-Client，如 loomy-desktop/2.0.0
	KernelIdentity string `json:"x_loomy_kernel"`    // X-Loomy-Kernel，如 pi/1.4.0
	DeviceIdentity string `json:"x_loomy_device_id"` // X-Loomy-Device-ID
	// LegacyHeaders 是否发送 1.x 遗留头（token 双写、loomy-version）。默认 false：
	// 2.0.x 原生客户端只发 Authorization Bearer、不发 loomy-version；发这些头会
	// 让请求形状与原生流量可区分（见 docs/LOOMY-RISK-ANALYSIS.md §3.3）。显式 true 回退。
	LegacyHeaders bool   `json:"legacy_headers"`
	Proxy         string `json:"proxy"`
	// ProxyPool 短效代理池（按需弹性：低峰直连，并发超阈值才取 IP）。
	// JSON 键用 proxy_pool 而不是 proxy：旧配置里 proxy 是字符串（全局出口代理），
	// 键名冲突会让反序列化失败；两套配置并存、互不干扰。
	ProxyPool ProxyPoolConfig `json:"proxy_pool"`

	DefaultModel  string `json:"default_model"`
	StripPrefix   bool   `json:"strip_model_prefix"`
	TimeoutSecond int    `json:"timeout_seconds"`
	// MaxRetries 普通错误（400/422/业务错误）的换号重试次数（含首次，默认 2）。
	MaxRetries int `json:"max_retries"`
	// BusyRetries 上游繁忙 / 5xx / 429 时，在 max_retries 之外额外允许的换号次数。
	// 实测（2026-12-25）429「模型服务当前繁忙」是上游 provider 级全局拥塞
	// （iflytek-spark-loomy-2），换号本身不提高命中率，多试的价值是跨过几十秒
	// 的繁忙窗口：9 次尝试只覆盖约 8 秒，默认提高到 12（共 15 次尝试），
	// 配合 busyGate 错峰，可多救回约 1/4 原本会以 429 结束的请求。
	BusyRetries int `json:"busy_retries"`
	// BusyRetryDelayMS 上游类错误换号前的短退避（毫秒，带 ±50% 抖动）。
	BusyRetryDelayMS int `json:"busy_retry_delay_ms"`
	// BusyRetryBudgetMS 上游类错误重试的总时间预算（毫秒）：从请求进入开始计，
	// 超过后不再继续换号重试（0 = 不限制）。默认 20s，给 60s 客户端超时留足
	// 上游生成时间；防止并发繁忙时错峰排队 + 15 次尝试把请求拖进客户端超时。
	BusyRetryBudgetMS int `json:"busy_retry_budget_ms"`
	// PoolBusyThrottle 全池级「上游繁忙」动态降速开关（默认开）：按模型滑动窗口
	// 统计「上游不健康占比」（429 繁忙 + 5xx/传输故障 ÷ busy+fault+200 成功；
	// 模型回落/客户端取消/业务 400 不计入分母），只有偏高时才把该模型的并发上游
	// 尝试上限降档（健康态不限并发；半速 = max_concurrent/2，默认 4；
	// 最低 = min_concurrent，默认 1 + 平滑间隔），避免繁忙波峰里 247 个号并发补打。
	PoolBusyThrottle bool `json:"pool_busy_throttle"`
	// PoolBusyThrottleWindowSeconds 统计窗口（秒，默认 60）。
	PoolBusyThrottleWindowSeconds int `json:"pool_busy_throttle_window_seconds"`
	// PoolBusyThrottleMinSamples 窗口内最少样本数（默认 12），不足不降速。
	PoolBusyThrottleMinSamples int `json:"pool_busy_throttle_min_samples"`
	// PoolBusyThrottleLowRatio 上游不健康占比达到该值即降到半速（默认 0.25）。
	PoolBusyThrottleLowRatio float64 `json:"pool_busy_throttle_low_ratio"`
	// PoolBusyThrottleHighRatio 上游不健康占比达到该值即降到最低速（默认 0.60）。
	PoolBusyThrottleHighRatio float64 `json:"pool_busy_throttle_high_ratio"`
	// PoolBusyThrottleMaxConcurrent 降档基准并发（半速上限 = 该值/2，默认 8 → 4；
	// 0 = 关闭降速闸，健康态始终不限并发）。
	PoolBusyThrottleMaxConcurrent int `json:"pool_busy_throttle_max_concurrent"`
	// PoolBusyThrottleMinConcurrent 单模型最低并发上限（默认 1）。
	PoolBusyThrottleMinConcurrent int `json:"pool_busy_throttle_min_concurrent"`
	// BusyLadder 上游繁忙 429（「模型服务当前繁忙」）的「账号 × 模型」级递增退避阶梯
	// 开关（默认开）：首次 15s，连续命中逐级升到 12h，成功一次清零；同一窗口内重复
	// 命中不升档；退避到期做半开探测（同号同模型只放 1 个并发）。避免换号重试把
	// 429 反复打在同一批被限流的号上。false = 退回旧行为（只由 busyGate 错峰，不碰账号）。
	BusyLadder bool `json:"busy_ladder"`
	// ModelUnavailableCooldownSeconds 上游「该模型服务暂时不可用」时的模型级冷却。
	ModelUnavailableCooldownSeconds int `json:"model_unavailable_cooldown_seconds"`
	// 非流式且 max_tokens ≥ 该值时，内部改走流式再聚合：上游对长时间无响应的
	// 非流式请求约 60s 就回 504，流式同模型能跑几分钟。
	KeepaliveMinTokens int `json:"keepalive_min_tokens"`
	// KeepaliveEarlySeconds 非流式聚合请求等待上游首帧超过该秒数时，提前写出 200
	// 响应头并周期性写空白保活，避免调用方（常见 30s/60s 超时）在 TTFB 前断开连接。
	// 0 = 关闭早保活（仍等 model 核对通过后才发响应头）。
	KeepaliveEarlySeconds int `json:"keepalive_early_seconds"`

	CooldownSeconds     int `json:"cooldown_seconds"`
	SoftRateBaseSeconds int `json:"soft_rate_base_seconds"`
	SoftRateMaxSeconds  int `json:"soft_rate_max_seconds"`
	NotFoundCooldownSec int `json:"not_found_cooldown_seconds"`
	BreakerThreshold    int `json:"breaker_threshold"`
	BreakerBaseSeconds  int `json:"breaker_cooldown_seconds"`
	BreakerMaxSeconds   int `json:"breaker_cooldown_max_seconds"`

	Strategy         string `json:"strategy"`
	PickTopN         int    `json:"pick_top_n"`
	MaxInFlight      int    `json:"max_inflight_per_account"`
	StickyTTLSeconds int    `json:"sticky_ttl_seconds"`
	StickyMaxEntries int    `json:"sticky_max_entries"`
	// SessionNoteDays 登录态役龄播报阈值（天）：役龄到点就在日志里报一次。
	//
	// json 键沿用 `session_renew_before_days`（历史键名，面板表单与线上 config.json
	// 都在用，改名会凭空多一次迁移）；语义已从「剩余 N 天告警」改为「已服役 N 天播报」——
	// 本地 expireAt 是估计值，没有「剩余」可言，见 pool 包注释。
	SessionNoteDays     int `json:"session_renew_before_days"`
	QuotaRefreshMinutes int `json:"quota_refresh_minutes"`
	// NewAccountInviteCode 加新号时用的邀请码（空 = 不做归因）。
	// 邀请码只在"首次登录/激活"那一次生效，且绑定不可逆，所以归因必须发生在加号时；
	// 上游的奖励是给**被邀请人**的（实测 5000 分/次），也就是新号自己多得 5000。
	NewAccountInviteCode string `json:"new_account_invite_code"`
	// SessionProbeSeconds 登录态存疑窗口（秒）：上游回过 401 后先出池这么久等复核。
	SessionProbeSeconds int `json:"session_probe_seconds"`
	// SessionDropHits 连续 401 达到几次直接判死（复核拿不到结论时的兜底）。
	SessionDropHits int `json:"session_drop_hits"`
	BalanceFloor    int `json:"balance_floor"` // 可用积分低于此值停止接单（0=关闭）
	// DailyTailPoints 每日赠送余额低于此值就当作「已用尽」，选号不再用它。
	// 单笔请求的实际消耗只有发出去才知道（实测中位 10 分、p99 38、最大 402），
	// 余量只剩几十的号一旦中选，超出部分必然记到永久积分上；留条尾巴不碰更划算
	// （这点余额当天作废，而池内赠送额度本就大量用不完）。0 = 关闭这层保护。
	DailyTailPoints int `json:"daily_tail_points"`
	// PreferDaily 选号优先花「今日赠送额度」（按自然日清零），再动永久积分。
	// 上游不会因赠送额度耗尽报错（静默改扣永久积分、照常 200），只能靠排序实现。
	PreferDaily bool `json:"prefer_daily_quota"`
	// StrictModelCheck 请求的模型不在上游目录里时直接 404，不打上游。
	// 必须默认开启：Loomy 对**认不出的模型名**不报错，而是静默回落到默认模型
	// （实测 `no-such-model-xyz` → 200 且响应里 model 变成 DeepSeek-V4.1-Flash，
	// 按默认模型扣分）。客户端会拿到一个"成功"的错答案，且账单对不上。
	StrictModelCheck bool `json:"strict_model_check"`
	// DeadModelTTLDays 上游回 404「模型暂未开放」时，把该模型记多久（天）。
	// 期间 /v1/models 不列它、请求直接 404、不打上游；0 = 用内置默认 30 天。
	DeadModelTTLDays int `json:"dead_model_ttl_days"`
	// StrictModelMatch 回包 model 必须与请求 model 一致，否则丢弃该响应并换号重试。
	//
	// 与 StrictModelCheck 互补：后者拦「目录里没有的模型名」，前者拦「名字对了、
	// 但上游在执行时静默换成别的模型」——Loomy 对部分账号/模型会返回 200，却在
	// 回包里把 model 换成 spark-x2.6（实测 qwen3.8-flash → spark-x2.6-low）。
	// 这种替换不报错、按被替换模型扣分，客户端拿到的是低质量答案。
	// 默认开启：宁可 502 让调用方重试，也不静默交付错模型的结果。
	StrictModelMatch bool `json:"strict_model_match"`
	// ModelMismatchCooldownSeconds 某账号对某模型发生一次回落后，该账号在这个
	// 模型上的冷却时长（秒）。只锁模型、不锁账号，换模型仍可用。0 = 不冷却。
	ModelMismatchCooldownSeconds int `json:"model_mismatch_cooldown_seconds"`
	// ModelMismatchRetries 额外换号重试次数（叠加在 max_retries 上）。
	// 模型回落时往往要换几个号才碰到没有回落的账号；0 = 只用 max_retries。
	ModelMismatchRetries int `json:"model_mismatch_retries"`
	// ModelMismatchBlockAfter 同一「账号 × 模型」累计回落达到多少次后改成长时间
	// 封禁（只封该模型）；0 = 关闭。短期冷却到期后又回落的情况靠它兜住。
	ModelMismatchBlockAfter int `json:"model_mismatch_block_after"`
	// ModelMismatchBlockSeconds 长时间封禁时长（秒），默认 24h。
	ModelMismatchBlockSeconds int `json:"model_mismatch_block_seconds"`
	// ModelAliases 模型别名表，形如 ["a=b"]：归一化后视为同一模型的 id 对。
	// 内置已含 1017 的两种写法；只在确认两者是同一模型时添加。
	ModelAliases []string `json:"model_aliases"`
	// AutoPauseLowQuality 某个账号的模型回落率达到阈值后自动「暂停选号」
	// （保留签到/刷新额度）。默认关闭：先观察面板统计，确认是账号问题再开。
	AutoPauseLowQuality bool `json:"auto_pause_low_quality"`
	// QualityFallbackMin 判定低质量账号的最少回落次数（样本太小时不判）。
	QualityFallbackMin int `json:"quality_fallback_min"`
	// QualityFallbackRate 判定低质量账号的回落率（0~1）。
	QualityFallbackRate float64 `json:"quality_fallback_rate"`
	// UsageMaxEntries 台账内存保留条数：**它同时决定了用量页能看到的时长上限**
	// （面板只按内存汇总）。每条约 400B，实测繁忙部署单日 4 万+ 请求 —— 2 万条
	// 只覆盖几小时，「今天 / 近 7 天」会被静默截断成同一小段。默认 5 万条
	// （≈20MB，约一天多）；要看更长窗口就调大，代价是内存与每次汇总的扫描开销。
	UsageMaxEntries    int    `json:"usage_max_entries"`
	LogRequests        bool   `json:"log_requests"`
	SendClientInfo     bool   `json:"-"` // 已失效：无运行时读取，见 DeprecatedKeys
	IdentityMode       string `json:"-"` // 已失效：身份模式固定为每号一套（NewIdentity）
	SessionsFromClient bool   `json:"-"` // 已失效：镜像客户端会话头从未实现

	path string `json:"-"`
}

// DeprecatedKeys 已过期、不再生效的配置键（历史字段名）。
//
// 它们曾出现在 config.json 与面板表单里，但没有任何运行时代码读取。
// 加载时从文件中剥离并在日志里提示一次，避免操作者以为改了它有效果。
var DeprecatedKeys = []string{
	"identity_mode",                   // 身份模式固定为「每号一套设备身份」
	"sessions_from_client",            // 镜像客户端会话头的能力从未实现
	"log_client_info",                 // 请求来源记录始终开启；无开关
	"log_dir",                         // 从未被读取：日志只写 stderr + 面板环形缓冲
	"busy_cooldown_seconds",           // 旧版账号级繁忙冷却；已改走 busy_ladder 递增退避阶梯
	"model_busy_cooldown_seconds",     // 旧版繁忙指数退避基数；已改走 busy_ladder 递增退避阶梯
	"model_busy_cooldown_max_seconds", // 旧版繁忙退避上限；阶梯顶固定 12h
}

// saveMu 配置文件的写盘互斥（包级：Save 会整体替换 Config，实例级锁无从复制）。
var saveMu sync.Mutex

// Defaults 返回一份完整默认配置。
func Defaults() *Config {
	return &Config{
		Listen:    DefaultListen,
		AuthDir:   "./auths",
		StateFile: "./data/state.json",

		Upstream:       DefaultModelBase,
		AccountBase:    DefaultAccountBase,
		AccountAppID:   DefaultAccountApp,
		LoomyVersion:   DefaultLoomyVersion,
		ClientIdentity: DefaultClientIdentity,
		LegacyHeaders:  false,

		DefaultModel:  "deepseek-v4.1-flash-1214",
		StripPrefix:   true,
		TimeoutSecond: 3600,
		MaxRetries:    2,

		BusyRetries:                     12,
		BusyRetryDelayMS:                250,
		BusyRetryBudgetMS:               20000,
		PoolBusyThrottle:                true,
		PoolBusyThrottleWindowSeconds:   60,
		PoolBusyThrottleMinSamples:      12,
		PoolBusyThrottleLowRatio:        0.25,
		PoolBusyThrottleHighRatio:       0.60,
		PoolBusyThrottleMaxConcurrent:   8,
		PoolBusyThrottleMinConcurrent:   1,
		BusyLadder:                      true,
		ModelUnavailableCooldownSeconds: 90,

		KeepaliveMinTokens:    1500,
		KeepaliveEarlySeconds: 10,

		CooldownSeconds:     300,
		SoftRateBaseSeconds: 600,
		SoftRateMaxSeconds:  7200,
		NotFoundCooldownSec: 60,
		BreakerThreshold:    5,
		BreakerBaseSeconds:  60,
		BreakerMaxSeconds:   1800,

		Strategy:                     "weighted",
		PickTopN:                     5,
		StickyTTLSeconds:             1800,
		StickyMaxEntries:             2000,
		SessionNoteDays:              14, // = 客户端申请的登录态时长，超过它就该留意补号节奏
		QuotaRefreshMinutes:          30,
		NewAccountInviteCode:         "",
		SessionProbeSeconds:          120,
		SessionDropHits:              3,
		BalanceFloor:                 0,
		PreferDaily:                  true,
		DailyTailPoints:              100,
		StrictModelCheck:             true,
		DeadModelTTLDays:             30,
		StrictModelMatch:             true,
		ModelMismatchCooldownSeconds: 600,
		ModelMismatchRetries:         0,
		ModelMismatchBlockAfter:      3,
		ModelMismatchBlockSeconds:    24 * 3600,
		ModelAliases:                 nil,
		AutoPauseLowQuality:          false,
		QualityFallbackMin:           5,
		QualityFallbackRate:          0.3,
		UsageMaxEntries:              50000,
		LogRequests:                  true,
		ProxyPool:                    DefaultProxyPool(),
	}
}

// Load 读取配置：先取默认值，再叠加文件，最后叠加环境变量。
func Load(path string) (*Config, error) {
	cfg := Defaults()
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	cfg.path = abs

	raw, err := os.ReadFile(abs)
	switch {
	case err == nil:
		// 未知字段不该阻塞启动（用户可能手写了注释键），故先用宽松解码再合并。
		var loose map[string]any
		if jerr := json.Unmarshal(raw, &loose); jerr != nil {
			return nil, fmt.Errorf("config %s 解析失败: %w", abs, jerr)
		}
		for _, k := range DeprecatedKeys {
			delete(loose, k)
		}
		if jerr := mergeJSON(cfg, loose); jerr != nil {
			return nil, fmt.Errorf("config %s 字段类型错误: %w", abs, jerr)
		}
	case os.IsNotExist(err):
		// 允许「无配置文件也能起来」：调用方决定是否写默认文件。
	default:
		return nil, fmt.Errorf("读取 config %s: %w", abs, err)
	}

	cfg.applyEnv()
	cfg.normalize()
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("config %s: %w", abs, err)
	}
	return cfg, nil
}

// validate 拒绝会静默跑偏的取值：非法 strategy 以前只在选号时悄悄退回
// weighted，非法 listen 要等重启才炸。
func (c *Config) validate() error {
	switch strings.ToLower(c.Strategy) {
	case "weighted", "round_robin", "balance", "lru":
	default:
		return fmt.Errorf("strategy %q 无效（weighted / round_robin / balance / lru）", c.Strategy)
	}
	if _, _, err := net.SplitHostPort(c.Listen); err != nil {
		return fmt.Errorf("listen %q 无效（形如 :17890）: %w", c.Listen, err)
	}
	return nil
}

// mergeJSON 把磁盘上的键逐个写进结构体（跳过 _ 开头的注释键）。
func mergeJSON(cfg *Config, raw map[string]any) error {
	clean := map[string]any{}
	for k, v := range raw {
		if strings.HasPrefix(k, "_") {
			continue
		}
		clean[k] = v
	}
	buf, err := json.Marshal(clean)
	if err != nil {
		return err
	}
	return json.Unmarshal(buf, cfg)
}

var envMap = map[string]string{
	"LOOMY_LISTEN":                  "listen",
	"LOOMY_API_KEYS":                "api_keys",
	"LOOMY_AUTH_DIR":                "auth_dir",
	"LOOMY_STATE_FILE":              "state_file",
	"LOOMY_UPSTREAM":                "upstream",
	"LOOMY_ACCOUNT_BASE":            "account_base",
	"LOOMY_WORKSPACE_BASE":          "workspace_base",
	"LOOMY_AK_ID":                   "access_key_id",
	"LOOMY_AK_SECRET":               "access_key_secret",
	"LOOMY_LOOMY_VERSION":           "loomy_version",
	"LOOMY_CLIENT_IDENTITY":         "x_loomy_client",
	"LOOMY_KERNEL_IDENTITY":         "x_loomy_kernel",
	"LOOMY_DEVICE_IDENTITY":         "x_loomy_device_id",
	"LOOMY_PROXY":                   "proxy",
	"LOOMY_DEFAULT_MODEL":           "default_model",
	"LOOMY_STRATEGY":                "strategy",
	"LOOMY_PICK_TOP_N":              "pick_top_n",
	"LOOMY_MAX_INFLIGHT":            "max_inflight_per_account",
	"LOOMY_STICKY_TTL":              "sticky_ttl_seconds",
	"LOOMY_BALANCE_FLOOR":           "balance_floor",
	"LOOMY_LOG_REQUESTS":            "log_requests",
	"LOOMY_TIMEOUT_SECONDS":         "timeout_seconds",
	"LOOMY_KEEPALIVE_EARLY_SECONDS": "keepalive_early_seconds",
	"LOOMY_BUSY_RETRIES":            "busy_retries",
	"LOOMY_BUSY_RETRY_DELAY_MS":     "busy_retry_delay_ms",
	"LOOMY_BUSY_RETRY_BUDGET_MS":    "busy_retry_budget_ms",
	"LOOMY_PANEL_OFF":               "", // 占位：不接受
}

func (c *Config) applyEnv() {
	buf, _ := json.Marshal(c)
	var m map[string]any
	_ = json.Unmarshal(buf, &m)
	changed := false
	for env, key := range envMap {
		if key == "" {
			continue
		}
		if v, ok := os.LookupEnv(env); ok && v != "" {
			m[key] = coerce(m[key], v)
			changed = true
		}
	}
	// 代理池嵌套键的特殊环境变量（envMap 是扁平映射，表达不了 proxy_pool.*）。
	// 覆盖前先把 m 合并回 c 再改结构体字段，避免两次反序列化互相覆盖。
	if changed {
		buf, _ = json.Marshal(m)
		_ = json.Unmarshal(buf, c)
	}

	// proxy_pool 段：仅覆盖显式设置了的环境变量（空字符串不算设置）。
	// 独立于上面的 changed 判断：只设了 proxy_pool 环境变量时也要生效。
	for env, apply := range map[string]func(*Config, string){
		"LOOMY_PROXY_POOL_ENABLED":         func(c *Config, v string) { c.ProxyPool.Enabled = coerce(false, v).(bool) },
		"LOOMY_PROXY_POOL_PROVIDER":        func(c *Config, v string) { c.ProxyPool.Provider = v },
		"LOOMY_PROXY_POOL_SECRET_ID":       func(c *Config, v string) { c.ProxyPool.SecretID = v },
		"LOOMY_PROXY_POOL_SECRET_KEY":      func(c *Config, v string) { c.ProxyPool.SecretKey = v },
		"LOOMY_PROXY_POOL_USERNAME":        func(c *Config, v string) { c.ProxyPool.Username = v },
		"LOOMY_PROXY_POOL_PASSWORD":        func(c *Config, v string) { c.ProxyPool.Password = v },
		"LOOMY_PROXY_POOL_MAX_IPS":         func(c *Config, v string) { c.ProxyPool.MaxIPs = int(coerce(float64(0), v).(float64)) },
		"LOOMY_PROXY_POOL_DIRECT_MAX":      func(c *Config, v string) { c.ProxyPool.DirectMaxConcurrency = int(coerce(float64(0), v).(float64)) },
		"LOOMY_PROXY_POOL_IP_CAPACITY":     func(c *Config, v string) { c.ProxyPool.IPCapacityConcurrency = int(coerce(float64(0), v).(float64)) },
		"LOOMY_PROXY_POOL_TTL_SECONDS":     func(c *Config, v string) { c.ProxyPool.TTLSeconds = int(coerce(float64(0), v).(float64)) },
		"LOOMY_PROXY_POOL_ACCOUNTS_PER_IP": func(c *Config, v string) { c.ProxyPool.AccountsPerIP = int(coerce(float64(0), v).(float64)) },
		"LOOMY_PROXY_POOL_FALLBACK_DIRECT": func(c *Config, v string) { c.ProxyPool.FallbackDirect = coerce(true, v).(bool) },
	} {
		if v, ok := os.LookupEnv(env); ok && v != "" {
			apply(c, v)
		}
	}
}

// coerce 按既有值类型把环境变量字符串转成对应类型。
func coerce(prev any, v string) any {
	switch prev.(type) {
	case bool:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "0", "false", "no", "off", "":
			return false
		default:
			return true
		}
	case float64:
		var f float64
		if _, err := fmt.Sscanf(v, "%f", &f); err == nil {
			return f
		}
		return prev
	case []any:
		parts := strings.Split(v, ",")
		out := make([]any, 0, len(parts))
		for _, p := range parts {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
		return out
	default:
		return v
	}
}

// normalize 修正非法值，保证下游不必到处判空。
func (c *Config) normalize() {
	if c.Listen == "" {
		c.Listen = DefaultListen
	}
	if c.Upstream == "" {
		c.Upstream = DefaultModelBase
	}
	if c.AccountBase == "" {
		c.AccountBase = DefaultAccountBase
	}
	if c.WorkspaceBase == "" {
		c.WorkspaceBase = DefaultWorkspaceBase
	}
	if c.AccountAppID == "" {
		c.AccountAppID = DefaultAccountApp
	}
	if c.LoomyVersion == "" {
		c.LoomyVersion = DefaultLoomyVersion
	}
	// 2.0.0 身份头：非法值一律清空（不发送），宁可少报也不发一个服务端不认的值。
	if c.ClientIdentity != "" && !IdentityValuePattern.MatchString(c.ClientIdentity) {
		c.ClientIdentity = ""
	}
	if c.KernelIdentity != "" && !IdentityValuePattern.MatchString(c.KernelIdentity) {
		c.KernelIdentity = ""
	}
	if c.DeviceIdentity != "" && !DeviceIDPattern.MatchString(c.DeviceIdentity) {
		c.DeviceIdentity = ""
	}
	if c.AuthDir == "" {
		c.AuthDir = "./auths"
	}
	if c.StateFile == "" {
		c.StateFile = "./data/state.json"
	}
	if c.Strategy == "" {
		c.Strategy = "weighted"
	}
	if c.PickTopN <= 0 {
		c.PickTopN = 5
	}
	if c.MaxRetries < 0 {
		c.MaxRetries = 0
	}
	if c.BusyRetries < 0 {
		c.BusyRetries = 0
	}
	if c.BusyRetries > 20 {
		c.BusyRetries = 20
	}
	if c.BusyRetryDelayMS < 0 {
		c.BusyRetryDelayMS = 0
	}
	if c.BusyRetryDelayMS > 5000 {
		c.BusyRetryDelayMS = 5000
	}
	if c.BusyRetryBudgetMS < 0 {
		c.BusyRetryBudgetMS = 0
	}
	if c.BusyRetryBudgetMS > 120000 {
		c.BusyRetryBudgetMS = 120000
	}
	if c.PoolBusyThrottleWindowSeconds < 5 {
		c.PoolBusyThrottleWindowSeconds = 60
	}
	if c.PoolBusyThrottleWindowSeconds > 3600 {
		c.PoolBusyThrottleWindowSeconds = 3600
	}
	if c.PoolBusyThrottleMinSamples < 1 {
		c.PoolBusyThrottleMinSamples = 12
	}
	if c.PoolBusyThrottleLowRatio <= 0 || c.PoolBusyThrottleLowRatio >= 1 {
		c.PoolBusyThrottleLowRatio = 0.25
	}
	if c.PoolBusyThrottleHighRatio <= 0 || c.PoolBusyThrottleHighRatio > 1 {
		c.PoolBusyThrottleHighRatio = 0.60
	}
	if c.PoolBusyThrottleHighRatio < c.PoolBusyThrottleLowRatio {
		c.PoolBusyThrottleHighRatio = c.PoolBusyThrottleLowRatio
	}
	if c.PoolBusyThrottleMaxConcurrent < 0 {
		c.PoolBusyThrottleMaxConcurrent = 0
	}
	if c.PoolBusyThrottleMaxConcurrent > 64 {
		c.PoolBusyThrottleMaxConcurrent = 64
	}
	if c.PoolBusyThrottleMinConcurrent < 1 {
		c.PoolBusyThrottleMinConcurrent = 1
	}
	if c.PoolBusyThrottleMaxConcurrent > 0 && c.PoolBusyThrottleMinConcurrent > c.PoolBusyThrottleMaxConcurrent {
		c.PoolBusyThrottleMinConcurrent = c.PoolBusyThrottleMaxConcurrent
	}
	if c.ModelUnavailableCooldownSeconds < 0 {
		c.ModelUnavailableCooldownSeconds = 0
	}
	if c.TimeoutSecond <= 0 {
		c.TimeoutSecond = 3600
	}
	if c.KeepaliveEarlySeconds < 0 {
		c.KeepaliveEarlySeconds = 0
	}
	if c.KeepaliveEarlySeconds > 120 {
		c.KeepaliveEarlySeconds = 120
	}
	if c.SoftRateMaxSeconds < c.SoftRateBaseSeconds {
		c.SoftRateMaxSeconds = c.SoftRateBaseSeconds
	}
	if c.BreakerThreshold <= 0 {
		c.BreakerThreshold = 5
	}
	if c.DefaultModel == "" {
		c.DefaultModel = "deepseek-v4.1-flash-1214"
	}
	if c.ModelMismatchCooldownSeconds < 0 {
		c.ModelMismatchCooldownSeconds = 0
	}
	if c.ModelMismatchRetries < 0 {
		c.ModelMismatchRetries = 0
	}
	if c.ModelMismatchBlockAfter < 0 {
		c.ModelMismatchBlockAfter = 0
	}
	if c.ModelMismatchBlockSeconds <= 0 {
		c.ModelMismatchBlockSeconds = 24 * 3600
	}
	if c.QualityFallbackMin <= 0 {
		c.QualityFallbackMin = 5
	}
	if c.QualityFallbackRate <= 0 || c.QualityFallbackRate > 1 {
		c.QualityFallbackRate = 0.3
	}
	// 代理池：非法值夹取到安全默认（与源实现 normalize 一致）；FallbackDirect 是
	// 布尔缺省 true——JSON 缺键时保留默认值，显式 false 则保持 false。
	if c.ProxyPool.Provider == "" {
		c.ProxyPool.Provider = "kuaidaili"
	}
	if c.ProxyPool.DirectMaxConcurrency < 0 {
		c.ProxyPool.DirectMaxConcurrency = 0
	}
	if c.ProxyPool.IPCapacityConcurrency <= 0 {
		c.ProxyPool.IPCapacityConcurrency = 18
	}
	if c.ProxyPool.TTLSeconds <= 0 {
		c.ProxyPool.TTLSeconds = 7200
	}
	if c.ProxyPool.MaxIPs < 0 {
		c.ProxyPool.MaxIPs = 0
	}
	if c.ProxyPool.AccountsPerIP < 0 {
		c.ProxyPool.AccountsPerIP = 0
	}
}

// AccessKey 返回生效的账号服务 access key（空则用客户端内置常量）。
func (c *Config) AccessKey() (string, string) {
	id := c.AccessKeyID
	if id == "" {
		id = DefaultAccessKeyID
	}
	sec := c.AccessKeySec
	if sec == "" {
		sec = DefaultAccessKeySecret
	}
	return id, sec
}

// Resolve 把配置文件中的相对路径解析成绝对路径（相对 config.json 所在目录）。
func (c *Config) Resolve(p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	dir := filepath.Dir(c.path)
	if dir == "" || dir == "." {
		return p
	}
	return filepath.Join(dir, p)
}

// Path 返回配置文件自身的绝对路径。
func (c *Config) Path() string { return c.path }

// Save 深合并写回 config.json（保留未知键、跳过 _ 注释键），返回需重启才生效的键。
func (c *Config) Save(patch map[string]any) ([]string, error) {
	saveMu.Lock()
	defer saveMu.Unlock()

	current := map[string]any{}
	if raw, err := os.ReadFile(c.path); err == nil {
		_ = json.Unmarshal(raw, &current)
	}
	if current == nil {
		current = map[string]any{}
	}
	// 合并前的快照：后面判断「重启键是否真的变了」要用它（current 会被 patch 覆盖）。
	before := make(map[string]any, len(current))
	for k, v := range current {
		before[k] = v
	}
	for k, v := range patch {
		if strings.HasPrefix(k, "_") {
			continue
		}
		current[k] = v
	}
	// 失效键不落盘：旧版本面板可能整表回传，留着会一直误导。
	for _, k := range DeprecatedKeys {
		delete(current, k)
	}
	buf, err := json.MarshalIndent(current, "", "  ")
	if err != nil {
		return nil, err
	}
	// 先按 Config 结构校验，再落盘：类型不对的 patch 曾经写进文件后才发现，
	// 结果配置被写坏、进程重启直接起不来。
	merged := map[string]any{}
	_ = json.Unmarshal(buf, &merged)
	fresh := Defaults()
	fresh.path = c.path
	if err := mergeJSON(fresh, merged); err != nil {
		return nil, err
	}
	if err := fresh.validate(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(c.path), 0o755); err != nil {
		return nil, err
	}
	if err := safefile.Write(c.path, buf, 0o600); err != nil {
		return nil, err
	}

	// 就地更新内存配置（热生效字段立即生效）。
	fresh.applyEnv()
	fresh.normalize()

	// 只报真正变了的键：面板保存会整表提交，按「提交了就报」会让每次保存都
	// 声称 listen/upstream 要重启，用户无从判断。
	restart := []string{}
	for _, k := range restartKeys {
		v, ok := patch[k]
		if !ok {
			continue
		}
		if old, had := before[k]; had && reflect.DeepEqual(old, v) {
			continue
		}
		restart = append(restart, k)
	}
	// 嵌套键：代理池 provider 变了才需要重启（切换供应商才重新构造 provider）。
	// 旧值优先取磁盘文件里的 proxy_pool.provider；文件里没有该段（旧配置）时回落到
	// 内存当前值 c.ProxyPool.Provider —— 否则首次保存带 proxy_pool 的配置会误报重启。
	if pp, ok := patch["proxy_pool"].(map[string]any); ok {
		if nv, ok := pp["provider"].(string); ok {
			ov := c.ProxyPool.Provider
			if op, ok := before["proxy_pool"].(map[string]any); ok {
				if s, ok := op["provider"].(string); ok && s != "" {
					ov = s
				}
			}
			if nv != ov {
				restart = append(restart, "proxy_pool.provider")
			}
		}
	}

	// 保留互斥锁指针，其余整体替换。
	path := c.path
	*c = *fresh
	c.path = path
	return restart, nil
}

// restartKeys 改动后需要重启进程才生效的装配期字段。
var restartKeys = []string{"listen", "auth_dir", "state_file", "upstream", "account_base", "workspace_base",
	// 上游客户端在 main 里只装配一次（loomy_version 与 2.0.0 身份头都在装配期写入），
	// 面板改这些必须重启，否则会显示「已保存」但实际不生效。
	"loomy_version", "x_loomy_client", "x_loomy_kernel", "x_loomy_device_id", "legacy_headers",
	// 别名表在 server.New 时构建，运行中改不会生效。
	"model_aliases"}

// Public 返回给面板展示的配置（密钥脱敏，绝不回显明文）。
func (c *Config) Public() map[string]any {
	buf, _ := json.Marshal(c)
	var m map[string]any
	_ = json.Unmarshal(buf, &m)
	// api_keys 明文下发（参考面板同款）：面板有「显示」按钮，且保存时整表回传。
	// 看得见这把 key 的人本来就能用它打 /v1 与 /panel，脱敏只会让保存链路变形。
	// access_key_secret 是 Loomy 账号服务签名密钥、参考面板没有对应项，仍然脱敏。
	if sec, _ := m["access_key_secret"].(string); sec != "" {
		m["access_key_secret"] = "…（已设置）"
	}
	// 代理池供应商凭据同样脱敏：面板回传占位符时由 saveConfig 还原旧值。
	maskProxyPoolSecrets(m)
	m["api_keys_set"] = len(c.APIKeys) > 0
	return m
}

// MaskedSecret 脱敏占位符（面板回传时据此识别「未修改」并还原原值）。
const MaskedSecret = "…（已设置）"

// maskProxyPoolSecrets 把 proxy_pool 段里的 secret_key / password 替换成占位符。
func maskProxyPoolSecrets(m map[string]any) {
	pp, ok := m["proxy_pool"].(map[string]any)
	if !ok {
		return
	}
	for _, k := range []string{"secret_key", "password"} {
		if s, _ := pp[k].(string); s != "" {
			pp[k] = MaskedSecret
		}
	}
}

// Ensure 首次启动时生成一份推荐配置，返回 (路径, 新生成的 api_key)。
func Ensure(path string) (string, string, error) {
	if _, err := os.Stat(path); err == nil {
		return path, "", nil
	}
	key, err := RandomAPIKey()
	if err != nil {
		return "", "", err
	}
	cfg := Defaults()
	cfg.APIKeys = []string{key}
	cfg.path = path
	payload := map[string]any{
		"_comment": "由 loomy2api-panel 首启自动生成。listen/auth_dir/state_file/upstream 改动需重启。",
	}
	buf, _ := json.Marshal(cfg)
	_ = json.Unmarshal(buf, &payload)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", "", err
	}
	out, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return "", "", err
	}
	if err := os.WriteFile(path, out, 0o600); err != nil {
		return "", "", err
	}
	return path, key, nil
}

// EnsureAt 首次启动时生成默认配置（不返回 api_key，测试与嵌入方用）。
func EnsureAt(path string) error {
	_, _, err := Ensure(path)
	return err
}

// RandomAPIKey 生成随机网关密钥（crypto/rand）。
func RandomAPIKey() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "sk-loomy-" + hex.EncodeToString(b), nil
}

// FallbackModels 返回兜底模型目录副本。
func FallbackModels() []Model {
	out := make([]Model, len(fallbackModels))
	copy(out, fallbackModels)
	return out
}
