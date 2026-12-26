// Package pool 账号池：账号模型、选号、冷却/熔断、会话粘性、在途租约与状态持久化。
//
// 语义对齐 workbuddy2api-panel 的账号池，按 Loomy 的凭证形态重写：
//   - Loomy 没有 refresh token，登录态失效只能重新登录；
//     因此账号以「手机号 + 密码」为长期凭证，session 是可再生的工作凭证。
//   - 上游额度是积分（points）；余额耗尽属于硬冷却，等日额度重置。
//
// 登录态判据（对齐 loomy2api 的 v2 模型，2026-11-13 迁移）：
//   - 上游登录响应**不返回过期时间**，`expire_at` 是按客户端申请值（14 天）编出来的
//     估计值，只用于展示与役龄播报，**绝不参与路由判定**。旧的「本地到期就摘号」
//     会让上游还活着的凭证提前离开轮换（loomy-3147 实锤：本地过期 6 小时后仍可用）。
//   - 「手里有 session」才是本地上唯一的可用判据；凭证死活的唯一权威是上游 401/403。
//   - 一次 401 不等于判死（可能是抖动），先「存疑出池 + 轻量复核」，复核确认后才清
//     session —— 无密码的号被误清就无法自救，判死必须谨慎。
package pool

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/misakano7545/loomy2api-panel/internal/account"
	"github.com/misakano7545/loomy2api-panel/internal/safefile"
	"github.com/misakano7545/loomy2api-panel/internal/upstream"
)

// coolKind 冷却种类。
const (
	CoolNone = ""
	CoolSoft = "soft" // 限流类，有界指数退避
	CoolHard = "hard" // 额度耗尽，等到恢复墙钟
)

// suspectErrPrefix 「登录态存疑」错误描述的固定前缀：复核通过时据此判断
// 该不该把这条描述清掉（不清别的错误）。
const suspectErrPrefix = "登录态存疑"

// SuspectReason 上游 401 后写入的存疑描述（面板「状态」列下面那行灰字）。
const SuspectReason = suspectErrPrefix + "（上游 401，复核中）"

// Account 一个 Loomy 账号及其运行态。
type Account struct {
	Name    string `json:"name"`
	LoginID string `json:"loginid,omitempty"`
	// Remark 账号备注：纯展示，不参与选号 / 计费 / 鉴权。
	// 早期版本把它放在浏览器 localStorage，换浏览器、换入口（127.0.0.1 与局域网 IP
	// 是两个 origin）、清站点数据都会丢；落进 auths/<账号>.json 后与账号一起备份。
	Remark   string `json:"remark,omitempty"`
	Password string `json:"password,omitempty"`
	Enabled  bool   `json:"enabled"`
	Paused   bool   `json:"paused,omitempty"` // 暂停选号：不参与转发，但照常签到/刷额度（保号）
	Proxy    string `json:"proxy,omitempty"`

	Session string `json:"session,omitempty"`
	UserID  string `json:"userid,omitempty"`
	// ExpireAt 本地估计的登录态到期墙钟（= ObtainedAt + 客户端申请的 14 天）。
	// 上游没有下发过期时间，所以这是**编出来的估计值，只用于展示**，不作判据。
	ExpireAt   int64 `json:"expireAt,omitempty"`
	ObtainedAt int64 `json:"obtainedAt,omitempty"`
	// ObservedLifetime 实测登录态寿命（秒）：某份 session 被上游 401/403 拒绝时，
	// 记下「被拒那一刻的役龄」。这是唯一能学到真实 TTL 的时刻，落盘且只记一次
	// （字段名沿用 loomy2api 的 observedLifetime，两边凭证文件可以互搬）。
	ObservedLifetime int64 `json:"observedLifetime,omitempty"`

	Identity account.Identity `json:"identity,omitempty"`

	// 额度缓存（来自 /points/records + /points/first-login）
	Balance        *int64 `json:"balance,omitempty"`
	DailyBalance   *int64 `json:"daily_balance,omitempty"`
	Available      *int64 `json:"available,omitempty"`
	Permanent      *int64 `json:"permanent,omitempty"`
	DailyQuota     *int64 `json:"daily_quota,omitempty"`
	DailyUsed      *int64 `json:"daily_used,omitempty"`
	DailyCycleDate string `json:"daily_cycle_date,omitempty"`
	QuotaAt        int64  `json:"quota_updated_at,omitempty"`
	// WorkspaceVerified 这份额度快照的 daily 是否来自 2.0 points-summary（权威）。
	// true  → DailyBalance 是 2.0 的 daily，可信（0 就是今天真没有，不能当可用）。
	// false → 2.0 不可用，DailyBalance 是 0.9 records 的旧视图（可能虚高 5000），
	//         只能用旧口径兜底（此时视为「有每日」以免 2.0 故障时全池停摆）。
	WorkspaceVerified bool `json:"workspace_verified,omitempty"`

	// 邀请码与激活状态（邀请页用；都是长期事实，落盘）。
	//   Invites      —— 这个号**自己的**码，随每次额度刷新（first-login）更新；
	//   Activated    —— 是否已激活（nil = 还没查过），激活一次性、绑了不能改；
	//   AppliedInvite—— 已绑定的那个码（别人给的），用于排查"这批号归谁"。
	Invites       []upstream.InviteCode `json:"invites,omitempty"`
	Activated     *bool                 `json:"activated,omitempty"`
	AppliedInvite string                `json:"applied_invite_code,omitempty"`
	ActivationAt  int64                 `json:"activation_checked_at,omitempty"`

	// 累计计数（落盘，重启不清零——用户对账要用）
	Requests   int64 `json:"requests"`
	PointsUsed int64 `json:"pointsUsed"`
	Failures   int64 `json:"failures"`

	// 运行态（不落盘的部分由 Runtime 承载）
	rt runtime
}

// runtime 非持久化的运行态。
type runtime struct {
	mu sync.Mutex

	cooldownUntil float64
	coolKind      string
	softStreak    int

	breakerUntil   float64
	breakerFails   int
	breakerRetries int

	modelCool map[string]modelCooldown
	// busyStreak 该「账号 × 模型」连续被上游繁忙 429 打回的次数（成功即清零）。
	// 仅在模型级 busy 冷却里用来控制退避，不罚整号。
	busyStreak map[string]int
	// busyAt 该「账号 × 模型」最近一次被繁忙 429 打回的墙钟（unix 秒）。
	// 用于「隔了很久再命中不接着上次的退避进度」的衰减判断（见 busyStreakDecay）。
	busyAt map[string]float64

	// upstreamRateUntil 该账号最近一次**非繁忙类** 429（上游账号级频控 / 无报文 429）
	// 的墙钟。纯粹用于选号排序：同一批限流窗口里优先挑更久没被 429 打回的号，
	// 避免请求反复落到刚被拒的那批号上（上游按账号频控时，冷却窗内的号不该被
	// 「换号重试」立刻再选中）。到期自然失效，不做持久化。
	upstreamRateUntil float64
	// busyProbe 繁忙退避到期后的「半开探测」租约（账号×模型 → 到期墙钟）：
	// 到期瞬间只放 1 个并发去试，避免多个并发请求一起打回已被限流的号。
	busyProbe map[string]float64

	lastUsed float64
	inflight int
	// inflightModel 当前在途请求所用的模型（inflightModel[model] = 计数）。
	// 选号时按「该模型在途数」低者优先，避免高流量时几十个请求同时堆在一个号上
	// （单号并发会把号放大成上游的热点，也放大了 429 的集中度）。
	inflightModel map[string]int

	lastError     string
	dailyConsumed int64
	// dayKey 本地当日计数所属的自然日（YYYY-MM-DD）；跨日时下面两个计数清零。
	dayKey string
	// permBurned 当日有多少分是从**永久积分**里扣的（本地记账口径，见 Charge）。
	// 每日赠送按自然日清零，所以这个数越接近 0 越好：它不是 0 就说明选号把流量
	// 送到了「今天赠送已用尽」的号上。
	permBurned int64

	// suspectUntil 登录态存疑截止墙钟：上游回过 401、但复核还没结论。
	// 存疑期间不参与选号（Healthy 为假），窗口自然到期也会自动回池 ——
	// 复核本身失败（网络问题）不该把号永久关在外面。
	suspectUntil float64
	// suspectHits 连续「上游 401」次数（一次成功调用即清零）：累计到阈值直接判死，
	// 避免复核一直拿不到结论时反复出池-回池。
	suspectHits int

	// 模型一致性质量计数（持久化，见 persisted / AccountFromMap）：
	//   modelChecks     回包带 model 且能核对的成功响应数
	//   modelMismatches 其中「回包 model ≠ 请求 model」的次数
	// 回落率 = modelMismatches / modelChecks，面板据此标出低质量账号。
	// 计数放在 runtime 里是为了和 Public()/落盘读取共用一把锁，避免并发写丢计数。
	modelChecks       int64
	modelMismatches   int64
	mismatchLast      float64
	mismatchServed    map[string]int64
	mismatchRequested map[string]int64
}

type modelCooldown struct {
	Until  float64 `json:"until"`
	Reason string  `json:"reason"`
	Hits   int     `json:"hits"`
	// Busy 是否为「上游繁忙 429」的模型级冷却（相对模型回落/限流而言）。
	// 用于：兜底借用判断（ModelBusyCooled）、面板/ModelLockView 区分展示、重启恢复。
	// 旧状态文件没有该键时按 false 处理。
	Busy bool `json:"busy,omitempty"`
	// Dur 上一次「账号 × 模型」繁忙退避的时长（秒）：用于判断「隔了很久再命中」时
	// 是否把连续计数清零（衰减窗口 = max(busyStreakDecay, Dur×2)，否则 30 分钟档
	// 之后的命中会被 10 分钟的固定衰减窗口误判成新一轮，退避永远升不上去）。
	Dur float64 `json:"dur,omitempty"`
}

// absorb 把另一份运行态搬过来（runtime 内含互斥锁，只能逐字段复制）。
// 调用方须持有目标与源的锁：这里只在池的写锁内、对刚构造的空 runtime 调用。
func (r *runtime) absorb(src *runtime) {
	src.mu.Lock()
	defer src.mu.Unlock()
	r.cooldownUntil = src.cooldownUntil
	r.coolKind = src.coolKind
	r.softStreak = src.softStreak
	r.breakerUntil = src.breakerUntil
	r.breakerFails = src.breakerFails
	r.breakerRetries = src.breakerRetries
	if len(src.modelCool) > 0 {
		r.modelCool = make(map[string]modelCooldown, len(src.modelCool))
		for k, v := range src.modelCool {
			r.modelCool[k] = v
		}
	}
	if len(src.busyStreak) > 0 {
		r.busyStreak = make(map[string]int, len(src.busyStreak))
		for k, v := range src.busyStreak {
			r.busyStreak[k] = v
		}
	}
	if len(src.inflightModel) > 0 {
		r.inflightModel = make(map[string]int, len(src.inflightModel))
		for k, v := range src.inflightModel {
			r.inflightModel[k] = v
		}
	}
	if len(src.busyAt) > 0 {
		r.busyAt = make(map[string]float64, len(src.busyAt))
		for k, v := range src.busyAt {
			r.busyAt[k] = v
		}
	}
	r.upstreamRateUntil = src.upstreamRateUntil
	r.lastUsed = src.lastUsed
	r.inflight = src.inflight
	r.lastError = src.lastError
	r.dailyConsumed = src.dailyConsumed
	r.dayKey = src.dayKey
	r.permBurned = src.permBurned
	r.suspectUntil = src.suspectUntil
	r.suspectHits = src.suspectHits
	r.modelChecks = src.modelChecks
	r.modelMismatches = src.modelMismatches
	r.mismatchLast = src.mismatchLast
	if len(src.mismatchServed) > 0 {
		r.mismatchServed = make(map[string]int64, len(src.mismatchServed))
		for k, v := range src.mismatchServed {
			r.mismatchServed[k] = v
		}
	}
	if len(src.mismatchRequested) > 0 {
		r.mismatchRequested = make(map[string]int64, len(src.mismatchRequested))
		for k, v := range src.mismatchRequested {
			r.mismatchRequested[k] = v
		}
	}
}

// HasSession 手里是否有凭证 —— 本地上唯一的「能不能用」判据。
//
// 不看 expire_at：那是按客户端申请值编出来的估计值（见包注释）。真死只有一种表现，
// 就是上游 401/403 之后被 DropSession 清空。
func (a *Account) HasSession() bool {
	return a.Session != ""
}

// SessionAgeDays 当前凭证已服役天数（无凭证或不知签发时间返回 -1）。
//
// 面板与日志一律报「已服役 N 天」而不报「剩余 N 天」：前者是事实，后者是估计。
func (a *Account) SessionAgeDays() float64 {
	if a.Session == "" || a.ObtainedAt <= 0 {
		return -1
	}
	return float64(time.Now().Unix()-a.ObtainedAt) / 86400
}

// SessionStale 役龄是否已超过客户端申请的 14 天（**仅展示**，不参与任何判定）。
func (a *Account) SessionStale() bool {
	age := a.SessionAgeDays()
	return age >= 0 && age >= float64(account.SessionExpireSeconds)/86400
}

// DaysLeft 本地估计的登录态剩余天数（无估计返回 -1）。**仅展示**。
func (a *Account) DaysLeft() float64 {
	if a.ExpireAt == 0 {
		return -1
	}
	return float64(a.ExpireAt-time.Now().Unix()) / 86400
}

// InBreaker 是否处于熔断。
func (a *Account) InBreaker() bool {
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	return a.rt.breakerUntil > nowF()
}

// InCooldown 是否处于冷却（含熔断）。
func (a *Account) InCooldown() bool {
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	return a.rt.cooldownUntil > nowF() || a.rt.breakerUntil > nowF()
}

// Healthy 能否参与选号（不看额度）。
func (a *Account) Healthy() bool {
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	n := nowF()
	return a.Enabled && !a.Paused && a.HasSession() &&
		a.rt.cooldownUntil <= n && a.rt.breakerUntil <= n && a.rt.suspectUntil <= n
}

// ---------------------------------------------------------- 登录态存疑与判死

// MarkSessionSuspect 标记「登录态存疑」：上游刚回过 401，但结论未定。
//
// 存疑期间不参与选号，避免每一次客户端请求都去踩一遍这个号；窗口到期（或复核
// 通过 ClearSessionSuspect）自动回池。返回累计的连续 401 次数，供调用方决定
// 是否直接判死。
func (a *Account) MarkSessionSuspect(window float64, reason string) int {
	if window < 1 {
		window = 1
	}
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	a.rt.suspectHits++
	a.rt.suspectUntil = nowF() + window
	if reason != "" {
		a.rt.lastError = reason
	}
	return a.rt.suspectHits
}

// ClearSessionSuspect 复核通过：撤销存疑，回到轮换。
//
// 连带清掉「登录态存疑（复核中）」那条描述 —— 它描述的是复核中的状态，复核既然
// 通过就不再成立（与 lastError 一律表示当前状态的约定一致）。
func (a *Account) ClearSessionSuspect() {
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	a.rt.suspectUntil = 0
	if strings.HasPrefix(a.rt.lastError, suspectErrPrefix) {
		a.rt.lastError = ""
	}
}

// InSessionSuspect 是否处于登录态存疑期。
func (a *Account) InSessionSuspect() bool {
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	return a.rt.suspectUntil > nowF()
}

// SessionSuspectLeft 存疑剩余秒数（0 = 不在存疑）。
func (a *Account) SessionSuspectLeft() float64 {
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	if d := a.rt.suspectUntil - nowF(); d > 0 {
		return d
	}
	return 0
}

// SessionSuspectHits 连续 401 次数（一次成功调用清零）。
func (a *Account) SessionSuspectHits() int {
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	return a.rt.suspectHits
}

// RecordObservedLifetime 记下这份凭证的实测寿命（只记第一次被上游拒绝的那次）。
func (a *Account) RecordObservedLifetime() {
	if a.ObtainedAt <= 0 || a.ObservedLifetime > 0 {
		return
	}
	d := time.Now().Unix() - a.ObtainedAt
	if d < 0 {
		d = 0
	}
	a.ObservedLifetime = d
}

// DropSession 判死：清空凭证（立即退出轮换），保留账号本身与计数。
//
// 只有两种情况下调用：复核调用也被上游 401/403 拒绝，或连续 401 次数达阈值。
// 清空后账号只能靠人工重登（有密码可点面板「登录」，无密码只能短信重登），
// 所以这一步必须由证据支撑。
func (a *Account) DropSession(reason string) {
	a.RecordObservedLifetime()
	a.Session = ""
	a.ExpireAt = 0
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	a.rt.suspectUntil = 0
	a.rt.cooldownUntil = 0
	a.rt.coolKind = ""
	a.rt.breakerUntil = 0
	a.rt.breakerFails = 0
	a.rt.lastError = reason
}

// HealthyForModel 模型感知的健康判定：被该模型限流的账号换模型仍可用。
func (a *Account) HealthyForModel(model string) bool {
	if !a.Healthy() {
		return false
	}
	return !a.ModelCooled(model)
}

// ModelCooled 该模型是否仍在冷却中。
func (a *Account) ModelCooled(model string) bool {
	model = modelCoolKey(model)
	if model == "" {
		return false
	}
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	item, ok := a.rt.modelCool[model]
	if !ok {
		return false
	}
	if item.Until <= nowF() {
		delete(a.rt.modelCool, model)
		return false
	}
	return true
}

// busyStreakDecay 连续繁忙计数的衰减窗口（秒）：两次繁忙间隔超过它就不再累计连续次数。
const busyStreakDecay = 600.0

// HasBusyModelCool 是否至少有 1 个模型处于「上游繁忙」的模型级冷却（Overview 用）。
func (a *Account) HasBusyModelCool() bool {
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	n := nowF()
	for _, mc := range a.rt.modelCool {
		if mc.Busy && mc.Until > n {
			return true
		}
	}
	return false
}

// ModelCoolLeft 该模型冷却还剩多少秒（无冷却返回 0）。
func (a *Account) ModelCoolLeft(model string) float64 {
	model = modelCoolKey(model)
	if model == "" {
		return 0
	}
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	item, ok := a.rt.modelCool[model]
	if !ok {
		return 0
	}
	if d := item.Until - nowF(); d > 0 {
		return d
	}
	return 0
}

// ModelBusyCooled 该模型是否处于「上游繁忙」的模型级冷却（与模型回落 / 模型限流不同：
// 繁忙是瞬时的上游负载，不是「这个号对这个模型坏了」，全池无候选时可以被兜底借用）。
func (a *Account) ModelBusyCooled(model string) bool {
	model = modelCoolKey(model)
	if model == "" {
		return false
	}
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	item, ok := a.rt.modelCool[model]
	if !ok || item.Until <= nowF() || !item.Busy {
		return false
	}
	return true
}

// Cool 冷却到 now+seconds（固定时长，不叠加）。
func (a *Account) Cool(seconds float64, kind, reason string) {
	if seconds < 1 {
		seconds = 1
	}
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	a.rt.cooldownUntil = nowF() + seconds
	a.rt.coolKind = kind
	if reason != "" {
		a.rt.lastError = reason
	}
}

// CoolUntil 冷却到指定墙钟（上游给了权威重置时间时用它）。
func (a *Account) CoolUntil(until float64, kind, reason string) {
	if until <= nowF() {
		until = nowF() + 0.001
	}
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	a.rt.cooldownUntil = until
	a.rt.coolKind = kind
	if reason != "" {
		a.rt.lastError = reason
	}
}

// CoolSoft 429/限流类软冷却，返回本次截止时间。
//
//   - 上游给了重置墙钟 → 对齐到该墙钟（截断到 max），不做指数放大；
//   - 没给 → 有界指数退避 base × 2^(streak-1)，封顶 max；
//   - 已在软冷却中再次命中 → 不推进 streak、不延长（防「越重试越冷」）。
func (a *Account) CoolSoft(baseSeconds, maxSeconds float64, reason string, resetAt float64) float64 {
	n := nowF()
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	if resetAt > 0 {
		until := resetAt
		if lim := n + maxSeconds; until > lim {
			until = lim
		}
		if until <= n {
			until = n + 0.001
		}
		a.rt.cooldownUntil = until
		a.rt.coolKind = CoolSoft
		if reason != "" {
			a.rt.lastError = reason
		}
		return until
	}
	if a.rt.coolKind == CoolSoft && n < a.rt.cooldownUntil {
		return a.rt.cooldownUntil
	}
	a.rt.softStreak++
	shift := a.rt.softStreak - 1
	if shift > 6 {
		shift = 6
	}
	d := baseSeconds * float64(int64(1)<<uint(shift))
	if d < 1 {
		d = 1
	}
	if d > maxSeconds {
		d = maxSeconds
	}
	a.rt.cooldownUntil = n + d
	a.rt.coolKind = CoolSoft
	if reason != "" {
		a.rt.lastError = reason
	}
	return a.rt.cooldownUntil
}

// CoolHard 硬冷却（额度耗尽）。
func (a *Account) CoolHard(until float64, reason string) {
	a.CoolUntil(until, CoolHard, reason)
}

// ---------------------------------------------------------------------------
// 上游繁忙 429（「模型服务当前繁忙」）的「账号 × 模型」级递增退避阶梯。
//
// 背景（2026-12-25/26 实测）：繁忙 429 是上游集群的全局拥塞，按账号隔离
// 单独短暂「退避」而不是「处罚」：同一批号在繁忙波峰里被反复选中 → 反复 429，
// 既放大上游拥塞，也让请求的尝试全打在已被限流的号上。
//
// 规则（与参考项目 xiaohuanxiong2api-panel 的风控阶梯同一思路）：
//   - 首次命中：短退避（第 1 档），不是 6h 重罚；
//   - 连续命中（冷却到期后再次被拒，期间没有一次成功）：逐级升档到封顶；
//   - 同一冷却窗口内重复命中：不升档、不延长；
//   - 成功一次（同一账号 × 模型）：档位清零，撤销未到期退避；
//   - 上游明确给了 Retry-After：以它为准（只取更长，不缩）；
//   - 冷却到期后进入「半开探测」：只放 1 个并发，探针失败即升档并重新退避，
//     成功则清零。避免到期瞬间多个并发请求一起打回已被限流的号。
// 只锁「该号 × 该模型」，不罚整号，其它模型照用。

// busyCooldownLadder 上游繁忙 429 的递增退避阶梯（秒），逐级封顶。
var busyCooldownLadder = []float64{
	15,    // 第 1 档：15s
	30,    // 第 2 档：30s
	60,    // 第 3 档：1min
	180,   // 第 4 档：3min
	300,   // 第 5 档：5min
	600,   // 第 6 档：10min
	900,   // 第 7 档：15min
	1800,  // 第 8 档：30min
	3600,  // 第 9 档：1h
	10800, // 第 10 档：3h
	21600, // 第 11 档：6h
	43200, // 第 12 档：12h
}

// BusyCooldownSteps 暴露繁忙 429 递增退避阶梯（面板文案 / 测试引用）。
func BusyCooldownSteps() []float64 {
	out := make([]float64, len(busyCooldownLadder))
	copy(out, busyCooldownLadder)
	return out
}

// busyCooldownStep 第 streak 档的退避时长（秒）。streak<1 按第 1 档；超过封顶按最高档。
func busyCooldownStep(streak int) float64 {
	if streak < 1 {
		streak = 1
	}
	if streak > len(busyCooldownLadder) {
		streak = len(busyCooldownLadder)
	}
	return busyCooldownLadder[streak-1]
}

// ModelBusyState 返回「账号 × 模型」繁忙退避的当前档位与是否处于退避窗口。
// 用于面板展示、选号排序与请求层判断是否需要等待/换号。
func (a *Account) ModelBusyState(model string) (streak int, cooled bool, left float64) {
	model = modelCoolKey(model)
	if model == "" {
		return 0, false, 0
	}
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	n := nowF()
	streak = a.rt.busyStreak[model]
	if item, ok := a.rt.modelCool[model]; ok && item.Busy && item.Until > n {
		return streak, true, item.Until - n
	}
	return streak, false, 0
}

// BusyProbeBusy 该「账号 × 模型」当前是否有探测租约（有则本次不要再选它）。
func (a *Account) BusyProbeBusy(model string) bool {
	model = modelCoolKey(model)
	if model == "" {
		return false
	}
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	until := a.rt.busyProbe[model]
	return until > nowF()
}

// BusyProbeLeft 探测租约剩余秒数（无租约返回 0）。
func (a *Account) BusyProbeLeft(model string) float64 {
	model = modelCoolKey(model)
	if model == "" {
		return 0
	}
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	if d := a.rt.busyProbe[model] - nowF(); d > 0 {
		return d
	}
	return 0
}

// AcquireBusyProbe 繁忙退避到期后的「半开探测」租约：同一账号×模型同时只放 1 个。
// 返回 true 表示可以发起这次尝试；失败会被 CoolModelBusy 升档，成功由
// ClearModelBusy 清零。探针失败但没来得及释放（如进程崩溃）时按 TTL 过期兜底。
func (a *Account) AcquireBusyProbe(model string) bool {
	model = modelCoolKey(model)
	if model == "" {
		return true
	}
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	if a.rt.busyProbe == nil {
		a.rt.busyProbe = map[string]float64{}
	}
	now := nowF()
	if until := a.rt.busyProbe[model]; until > now {
		return false
	}
	a.rt.busyProbe[model] = now + 30 // 30s 租约，防崩溃后永久占位
	return true
}

// ReleaseBusyProbe 释放半开探测租约。
func (a *Account) ReleaseBusyProbe(model string) {
	model = modelCoolKey(model)
	if model == "" {
		return
	}
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	delete(a.rt.busyProbe, model)
}

// NoteUpstreamRate 记录该账号最近一次「非繁忙类」429（账号级频控 / 无报文 429），
// 仅用于选号排序：同一批限流窗口里优先挑更久没被 429 打回的号。windowSeconds<=0 关闭。
func (a *Account) NoteUpstreamRate(windowSeconds float64) {
	if windowSeconds <= 0 {
		return
	}
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	a.rt.upstreamRateUntil = nowF() + windowSeconds
}

// UpstreamRateLeft 该账号距上次「非繁忙类 429」的优先避让窗口还剩多少秒。
func (a *Account) UpstreamRateLeft() float64 {
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	if d := a.rt.upstreamRateUntil - nowF(); d > 0 {
		return d
	}
	return 0
}

// ModelCooldownsSnapshot 导出仍在生效的模型级冷却（用于池状态落盘）。
//
// 模型回落冷却如果只存内存，每次重启（包括一次部署）都会把「已知这个号对这个
// 模型会回落」忘掉，下一次请求又被送进去撞一次。实测 loomy-0140 在多次重启后
// 反复被选中，所以冷却必须跟着状态快照一起持久化。
func (a *Account) ModelCooldownsSnapshot() map[string]modelCooldown {
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	n := nowF()
	out := map[string]modelCooldown{}
	for k, v := range a.rt.modelCool {
		if v.Until > n {
			out[k] = v
		}
	}
	return out
}

// RestoreModelCooldowns 恢复未到期的模型级冷却（只增不减，重启不会缩短冷却）。
func (a *Account) RestoreModelCooldowns(src map[string]modelCooldown) {
	if len(src) == 0 {
		return
	}
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	if a.rt.modelCool == nil {
		a.rt.modelCool = map[string]modelCooldown{}
	}
	n := nowF()
	for k, v := range src {
		k = modelCoolKey(k)
		if k == "" || v.Until <= n {
			continue
		}
		if cur, ok := a.rt.modelCool[k]; !ok || v.Until > cur.Until {
			a.rt.modelCool[k] = v
		}
	}
}

// NoteModelCheck 记一次「回包带了 model、已做核对」的成功响应。
func (a *Account) NoteModelCheck() {
	a.rt.mu.Lock()
	a.rt.modelChecks++
	a.rt.mu.Unlock()
}

// NoteModelMismatch 记一次模型回落：请求 requested，上游实际执行 served。
//
// 这是**账号级质量指标**，不碰 Failures / 熔断：回落不是 HTTP 失败，账号还能用，
// 只是这个模型在该号上可能被上游换掉。冷却由 Pool.ReportModelMismatch 负责。
func (a *Account) NoteModelMismatch(requested, served string) {
	a.rt.mu.Lock()
	a.rt.modelChecks++
	a.rt.modelMismatches++
	a.rt.mismatchLast = nowF()
	if served != "" {
		if a.rt.mismatchServed == nil {
			a.rt.mismatchServed = map[string]int64{}
		}
		a.rt.mismatchServed[served]++
	}
	if key := modelCoolKey(requested); key != "" {
		if a.rt.mismatchRequested == nil {
			a.rt.mismatchRequested = map[string]int64{}
		}
		a.rt.mismatchRequested[key]++
	}
	a.rt.mu.Unlock()
}

// ModelMismatchCountFor 该账号对指定请求模型的累计回落次数。
func (a *Account) ModelMismatchCountFor(model string) int64 {
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	return a.rt.mismatchRequested[modelCoolKey(model)]
}

// ResetModelQuality 清零模型一致性计数（不动模型冷却）。
//
// 上游全局故障会抬高一整批账号的计数；没有清零入口的话，面板上的「低质量」
// 标记会一直挂着，无法区分「历史事故」和「当前质量」。
func (a *Account) ResetModelQuality() {
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	a.rt.modelChecks = 0
	a.rt.modelMismatches = 0
	a.rt.mismatchLast = 0
	a.rt.mismatchServed = nil
	a.rt.mismatchRequested = nil
}

// ModelQuality 返回模型一致性质量快照（副本）。
func (a *Account) ModelQuality() (checks, mismatches int64, last float64, served, requested map[string]int64) {
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	checks, mismatches, last = a.rt.modelChecks, a.rt.modelMismatches, a.rt.mismatchLast
	served = map[string]int64{}
	requested = map[string]int64{}
	for k, v := range a.rt.mismatchServed {
		served[k] = v
	}
	for k, v := range a.rt.mismatchRequested {
		requested[k] = v
	}
	return
}

// RestoreModelQuality 从池状态快照恢复质量计数（与账号文件取较大值）。
//
// 账号文件只在回落时写，成功核对只进内存/池状态；重启时两边都可能比对方新，
// 所以逐项取 max，避免把已经累计的样本冲小、把回落率算高。
func (a *Account) RestoreModelQuality(checks, mismatches int64, last float64, served, requested map[string]int64) {
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	if checks > a.rt.modelChecks {
		a.rt.modelChecks = checks
	}
	if mismatches > a.rt.modelMismatches {
		a.rt.modelMismatches = mismatches
	}
	if last > a.rt.mismatchLast {
		a.rt.mismatchLast = last
	}
	if a.rt.mismatchServed == nil {
		a.rt.mismatchServed = map[string]int64{}
	}
	for k, v := range served {
		if v > a.rt.mismatchServed[k] {
			a.rt.mismatchServed[k] = v
		}
	}
	if a.rt.mismatchRequested == nil {
		a.rt.mismatchRequested = map[string]int64{}
	}
	for k, v := range requested {
		if v > a.rt.mismatchRequested[k] {
			a.rt.mismatchRequested[k] = v
		}
	}
}

// ModelQualityLow 是否已达到「低质量」判定：样本足够且回落率达到阈值。
func (a *Account) ModelQualityLow(min int, rate float64) bool {
	checks, mismatches, _, _, _ := a.ModelQuality()
	if min <= 0 {
		min = 1
	}
	if checks < int64(min) || mismatches == 0 {
		return false
	}
	return float64(mismatches)/float64(checks) >= rate
}

// CoolModel 记录一次模型级限流（换模型即可继续用）。
func (a *Account) CoolModel(model string, seconds float64, reason string) {
	model = modelCoolKey(model)
	if model == "" {
		return
	}
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	if a.rt.modelCool == nil {
		a.rt.modelCool = map[string]modelCooldown{}
	}
	item := a.rt.modelCool[model]
	until := nowF() + seconds
	// 只延不缩：24h 长封禁不应被之后一次 600s 的短期回落/限流改短。
	if until > item.Until {
		item.Until = until
		item.Reason = reason
	}
	item.Hits++
	a.rt.modelCool[model] = item
}

// CoolModelBusy 上游对该「账号 × 模型」回繁忙 429 时的模型级退避，返回截止墙钟。
//
// 退避按递增阶梯 busyCooldownLadder 取值（15s→30s→1m→3m→5m→10m→15m→30m→1h→3h→6h→12h），
// 逐级封顶；baseSeconds/maxSeconds 仅作测试/微调旋钮（0 值走内置阶梯）：
//   - 冷却已过期（新一轮忙）：busyStreak++ 后取下一档；
//   - 仍在冷却中再次命中（并发/同批重试撞到同一窗口）：不升档、不延长；
//   - 隔了超过衰减窗口（固定 10 分钟 与 上次退避×2 取大）再命中：连续计数从头算；
//   - 只做「账号 × 模型」级，不罚整号 —— 这个模型忙，别的模型照用。
//
// 与 CoolModel（模型限流/回落）不同，这里用 busyStreak 而不是 softStreak，
// 且成功一次就归零（ClearModelBusy）。
func (a *Account) CoolModelBusy(model string, baseSeconds, maxSeconds float64, reason string) float64 {
	model = modelCoolKey(model)
	if model == "" {
		return 0
	}
	n := nowF()
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	if a.rt.modelCool == nil {
		a.rt.modelCool = map[string]modelCooldown{}
	}
	if a.rt.busyStreak == nil {
		a.rt.busyStreak = map[string]int{}
	}
	item := a.rt.modelCool[model]
	// 本次命中意味着「在途那次探测」已得出结论（429），探测租约随之释放；
	// 否则租约（30s TTL）会在这个已冷却的号上残留，干扰恢复等待的推算。
	delete(a.rt.busyProbe, model)
	if item.Until > n {
		// 冷却窗口内的重复命中：同一波繁忙的余波，不叠加退避、不延长。
		return item.Until
	}
	// 隔了很久再命中：不接着上次的退避进度，连续计数从头算。
	// 衰减窗口 = max(固定窗口, 上次退避时长×2)——阶梯高档（30m/1h/3h…）之后的命中
	// 必须能接着升档，不能被固定的 10 分钟窗口误判成新一轮。
	if a.rt.busyAt != nil {
		if t := a.rt.busyAt[model]; t > 0 {
			decay := busyStreakDecay
			if prev := item.Dur * 2; prev > decay {
				decay = prev
			}
			if n-t > decay {
				a.rt.busyStreak[model] = 0
			}
		}
	}
	if a.rt.busyAt == nil {
		a.rt.busyAt = map[string]float64{}
	}
	a.rt.busyAt[model] = n
	a.rt.busyStreak[model]++
	d := busyCooldownStep(a.rt.busyStreak[model])
	// baseSeconds > 0：把阶梯整体缩到 baseSeconds 为首档（测试用，保持「短退避」可控）；
	// maxSeconds > 0：把阶梯整体封顶到 maxSeconds（测试用）。
	if baseSeconds > 0 {
		// 按首档比例缩放：d = baseSeconds × (阶梯档位 / 首档)。
		d = baseSeconds * (d / busyCooldownLadder[0])
	}
	if maxSeconds > 0 && d > maxSeconds {
		d = maxSeconds
	}
	item.Until = n + d
	item.Dur = d
	item.Busy = true
	if reason != "" {
		item.Reason = reason
	}
	item.Hits++
	a.rt.modelCool[model] = item
	return item.Until
}

// CoolModelBusyRetryAfter 同 CoolModelBusy，但上游给了 Retry-After（秒）时以它为准
// （只取更长：阶梯给的退避不会被缩短）。同一窗口内重复命中同样不升档，只把截止
// 时刻推到 Retry-After（如果更长）。
func (a *Account) CoolModelBusyRetryAfter(model string, baseSeconds, maxSeconds, retryAfterSeconds float64, reason string) float64 {
	if retryAfterSeconds <= 0 {
		return a.CoolModelBusy(model, baseSeconds, maxSeconds, reason)
	}
	model = modelCoolKey(model)
	if model == "" {
		return 0
	}
	n := nowF()
	a.rt.mu.Lock()
	item := a.rt.modelCool[model]
	if item.Busy && item.Until > n {
		delete(a.rt.busyProbe, model)
		if until := n + retryAfterSeconds; until > item.Until {
			item.Until = until
			item.Dur = retryAfterSeconds
			a.rt.modelCool[model] = item
		}
		until := item.Until
		a.rt.mu.Unlock()
		return until
	}
	a.rt.mu.Unlock()
	until := a.CoolModelBusy(model, baseSeconds, maxSeconds, reason)
	a.rt.mu.Lock()
	if item, ok := a.rt.modelCool[model]; ok && n+retryAfterSeconds > item.Until {
		item.Until = n + retryAfterSeconds
		item.Dur = retryAfterSeconds
		a.rt.modelCool[model] = item
		until = item.Until
	}
	a.rt.mu.Unlock()
	return until
}

// BusyStreakSnapshot 导出仍有效的连续繁忙计数（用于池状态落盘；重启不丢退避进度）。
func (a *Account) BusyStreakSnapshot() map[string]int {
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	if len(a.rt.busyStreak) == 0 {
		return nil
	}
	out := make(map[string]int, len(a.rt.busyStreak))
	for k, v := range a.rt.busyStreak {
		if v > 0 {
			out[k] = v
		}
	}
	return out
}

// RestoreBusyStreaks 恢复连续繁忙计数（只增不减）。
func (a *Account) RestoreBusyStreaks(src map[string]int) {
	if len(src) == 0 {
		return
	}
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	if a.rt.busyStreak == nil {
		a.rt.busyStreak = map[string]int{}
	}
	for k, v := range src {
		k = modelCoolKey(k)
		if k == "" || v <= 0 {
			continue
		}
		if a.rt.busyStreak[k] < v {
			a.rt.busyStreak[k] = v
			if a.rt.busyAt == nil {
				a.rt.busyAt = map[string]float64{}
			}
			a.rt.busyAt[k] = nowF()
		}
	}
}

// BusyStreakFor 该「账号 × 模型」当前连续繁忙次数（面板/测试用）。
func (a *Account) BusyStreakFor(model string) int {
	model = modelCoolKey(model)
	if model == "" {
		return 0
	}
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	return a.rt.busyStreak[model]
}

// ClearModelBusy 该「账号 × 模型」成功一次：连续繁忙计数归零，并撤掉尚未到期的
// 繁忙冷却（成功就是上游负载已恢复的证据）。模型回落类冷却不在此列，仍由 CoolModel 管。
func (a *Account) ClearModelBusy(model string) {
	model = modelCoolKey(model)
	if model == "" {
		return
	}
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	if a.rt.busyStreak != nil {
		delete(a.rt.busyStreak, model)
	}
	if a.rt.busyAt != nil {
		delete(a.rt.busyAt, model)
	}
	if item, ok := a.rt.modelCool[model]; ok && item.Busy {
		delete(a.rt.modelCool, model)
	}
	delete(a.rt.busyProbe, model)
}

// NoteError 记一次「账号自身」的失败，达阈值则熔断（逐次加倍，封顶 cap）。
func (a *Account) NoteError(threshold int, base, cap float64) bool {
	if threshold < 1 {
		threshold = 1
	}
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	a.rt.breakerFails++
	if a.rt.breakerFails < threshold {
		return false
	}
	d := base * float64(int64(1)<<uint(minInt(a.rt.breakerRetries, 6)))
	if d > cap {
		d = cap
	}
	a.rt.breakerFails = 0
	a.rt.breakerRetries++
	a.rt.breakerUntil = nowF() + d
	return true
}

// NoteSuccess 成功一次：清熔断 + 清软冷却退避 + 清上次错误描述。
//
// lastError 是「当前状态」而非历史：这次调用既然成功了，之前那条错误
// 就不再描述该账号此刻的状态，留着会让面板一直挂一条早已过期的红字。
// 失败历史另有 Failures 计数与日志，不靠这个字段留档。
func (a *Account) NoteSuccess() {
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	a.rt.breakerFails = 0
	a.rt.breakerRetries = 0
	a.rt.breakerUntil = 0
	a.rt.softStreak = 0
	if a.rt.coolKind == CoolSoft {
		a.rt.cooldownUntil = 0
		a.rt.coolKind = ""
	}
	// 这次请求真的成功了 = 登录态没问题，撤掉存疑与计数。
	a.rt.suspectUntil = 0
	a.rt.suspectHits = 0
	a.rt.lastError = ""
}

// ResetCooldowns 人工解冻：清掉全部冷却、熔断与上次错误（不动 disabled）。
func (a *Account) ResetCooldowns() {
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	a.rt.cooldownUntil = 0
	a.rt.coolKind = ""
	a.rt.softStreak = 0
	a.rt.breakerUntil = 0
	a.rt.breakerFails = 0
	a.rt.breakerRetries = 0
	a.rt.modelCool = nil
	a.rt.busyStreak = nil
	a.rt.busyAt = nil
	// 解冻意味着「已恢复正常」，留着解冻前那条错误只会误导。
	// 登录成功、余额恢复自动解冻也都走这里，所以错误描述随之自动消除。
	a.rt.lastError = ""
	// 登录态存疑同理：人工解冻 / 重登成功就是「这个号没问题」的表态。
	a.rt.suspectUntil = 0
	a.rt.suspectHits = 0
}

// Touch 记录一次使用。
func (a *Account) Touch() {
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	a.rt.lastUsed = nowF()
}

// AcquireInflight 尝试占一个在途名额；limit<=0 表示不限。
func (a *Account) AcquireInflight(limit int) bool {
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	if limit <= 0 {
		a.rt.inflight++
		return true
	}
	if a.rt.inflight >= limit {
		return false
	}
	a.rt.inflight++
	return true
}

// AcquireInflightModel 占一个在途名额并记下本次请求的模型。
func (a *Account) AcquireInflightModel(limit int, model string) bool {
	if !a.AcquireInflight(limit) {
		return false
	}
	model = modelCoolKey(model)
	if model != "" {
		a.rt.mu.Lock()
		if a.rt.inflightModel == nil {
			a.rt.inflightModel = map[string]int{}
		}
		a.rt.inflightModel[model]++
		a.rt.mu.Unlock()
	}
	return true
}

// ReleaseInflightModel 释放在途名额（并扣掉对应模型的在途计数）。
func (a *Account) ReleaseInflightModel(model string) {
	model = modelCoolKey(model)
	a.rt.mu.Lock()
	if a.rt.inflight > 0 {
		a.rt.inflight--
	}
	if model != "" && a.rt.inflightModel != nil {
		if n := a.rt.inflightModel[model]; n > 0 {
			if n == 1 {
				delete(a.rt.inflightModel, model)
			} else {
				a.rt.inflightModel[model] = n - 1
			}
		}
	}
	a.rt.mu.Unlock()
}

// ReleaseInflight 释放在途名额（不知道模型时的旧入口：扣总数；在途模型计数
// 在无模型信息时退化为清掉任一条，避免计数泄漏）。
func (a *Account) ReleaseInflight() {
	a.rt.mu.Lock()
	if a.rt.inflight > 0 {
		a.rt.inflight--
	}
	if len(a.rt.inflightModel) > 0 {
		for k, n := range a.rt.inflightModel {
			if n <= 1 {
				delete(a.rt.inflightModel, k)
			} else {
				a.rt.inflightModel[k] = n - 1
			}
			break
		}
	}
	a.rt.mu.Unlock()
}

// InflightForModel 该账号当前在途的该模型请求数。
func (a *Account) InflightForModel(model string) int {
	model = modelCoolKey(model)
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	if model == "" || a.rt.inflightModel == nil {
		return 0
	}
	return a.rt.inflightModel[model]
}

// Inflight 当前在途数。
func (a *Account) Inflight() int {
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	return a.rt.inflight
}

// LastUsed 最近使用时间（unix 秒，含小数）。
func (a *Account) LastUsed() float64 {
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	return a.rt.lastUsed
}

// LastError 最近一次错误描述。
func (a *Account) LastError() string {
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	return a.rt.lastError
}

// SetLastError 记录最近错误。
func (a *Account) SetLastError(msg string) {
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	a.rt.lastError = msg
}

// Charge 记一次实际扣费（成功请求的 points）。
//
// 除了累计，还按上游口径把本地缓存的「当日赠送余额」扣掉：上游是**先扣当日赠送、
// 再扣永久积分**（FEFO，同一个号内部不用我们操心），本地照同一口径记账，才能在
// 两次额度刷新（默认 30 分钟）之间就知道某个号的当天赠送已经用尽 —— 及时换成
// 还有赠送的号，而不是继续用它静默烧永久积分（上游不会因为赠送耗尽报错）。
// 下一次额度刷新会用上游真值覆盖本地估计，误差不会累积。
func (a *Account) Charge(n int64) {
	if n <= 0 {
		return
	}
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	if now := todayKey(); a.rt.dayKey != now {
		// 跨日：每日赠送按自然日清零，本地当日计数也跟着归零。
		a.rt.dayKey = now
		a.rt.dailyConsumed = 0
		a.rt.permBurned = 0
	}
	a.rt.dailyConsumed += n
	a.PointsUsed += n
	if a.DailyBalance == nil {
		return // 余额未知：不猜（档位判定本来就会把它排到后面）
	}
	bal := *a.DailyBalance
	if bal >= n {
		*a.DailyBalance = bal - n
		if a.DailyUsed != nil {
			*a.DailyUsed += n
		}
		return
	}
	// 赠送额度不够这次扣费：差额上游改扣永久积分（不报错、照常 200）。
	a.rt.permBurned += n - bal
	if a.DailyUsed != nil {
		*a.DailyUsed += bal
	}
	*a.DailyBalance = 0
}

// DailyConsumed 当日累计消耗（本地口径，跨日自动归零）。
func (a *Account) DailyConsumed() int64 {
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	if a.rt.dayKey != todayKey() {
		return 0
	}
	return a.rt.dailyConsumed
}

// PermBurnedToday 当日从永久积分里扣掉的分数（本地口径）。
func (a *Account) PermBurnedToday() int64 {
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	if a.rt.dayKey != todayKey() {
		return 0
	}
	return a.rt.permBurned
}

// todayKey 本地自然日键（与 CheckinDone 同口径）。
func todayKey() string { return time.Now().Format("2006-01-02") }

// DailyUsableToday 今天这份「每日赠送额度」是否还有余额可用。
//
// 两个条件缺一不可：余额 > 0 **且**快照周期日就是今天。只看余额会被跨日的旧快照
// 骗到：每日赠送按自然日清零，昨天的余额今天一分不算。
//
// 口径以 2.0 points-summary 为权威（WorkspaceVerified=true）：2.0 的 daily 未领时
// 恒为 0，所以「daily<=0」就是真的没有，绝不能当可用（否则流量打到它身上就静默
// 改扣永久积分，上游不报错、照常 200）。只有 2.0 服务不可用时（WorkspaceVerified
// = false）才回退 0.9 的旧判定，避免全池停摆。
func (a *Account) DailyUsableToday() bool {
	if a.DailyBalance == nil || *a.DailyBalance <= 0 {
		return false
	}
	if a.WorkspaceVerified && a.DailyCycleDate == todayKey() {
		// 2.0 权威口径：daily > 0 ⇔ 今天真的领到了（未领时 2.0 daily=0）。
		return true
	}
	if !a.WorkspaceVerified {
		// 2.0 不可用（降级）：沿用 0.9 旧口径，避免全池停摆。
		return a.DailyCycleDate == todayKey()
	}
	return false
}

// CheckinDone 今日是否已完成签到（额度快照的周期日 == 今天）。
// 周期日来自 2.0 points-summary 的 dailyCheckIn.businessDate（未领 2.0 时该字段
// 仍会给出当天日期，所以只作展示用；是否真的领到以 DailyUsableToday 为准）。
func (a *Account) CheckinDone() bool {
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	if a.DailyCycleDate == "" {
		return false
	}
	return a.DailyCycleDate == todayKey()
}

// Public 面板/接口视图（无秘密）。
func (a *Account) Public() map[string]any {
	a.rt.mu.Lock()
	n := nowF()
	coolLeft := a.rt.cooldownUntil - n
	breakerLeft := a.rt.breakerUntil - n
	kind := a.rt.coolKind
	softStreak := a.rt.softStreak
	inflight := a.rt.inflight
	lastErr := a.rt.lastError
	dailyConsumed := a.rt.dailyConsumed
	if a.rt.dayKey != todayKey() {
		dailyConsumed = 0
	}
	modelCool := map[string]any{}
	for k, v := range a.rt.modelCool {
		if v.Until > n {
			item := map[string]any{
				"seconds_left": round1(v.Until - n),
				"reason":       v.Reason,
				"busy":         v.Busy,
			}
			if st := a.rt.busyStreak[k]; st > 0 {
				item["busy_streak"] = st
			}
			modelCool[k] = item
		}
	}
	breakerFails := a.rt.breakerFails
	suspectLeft := a.rt.suspectUntil - n
	suspectHits := a.rt.suspectHits
	modelChecks := a.rt.modelChecks
	modelMismatches := a.rt.modelMismatches
	mismatchLast := a.rt.mismatchLast
	mismatchServed := map[string]int64{}
	for k, v := range a.rt.mismatchServed {
		mismatchServed[k] = v
	}
	mismatchRequested := map[string]int64{}
	for k, v := range a.rt.mismatchRequested {
		mismatchRequested[k] = v
	}
	permBurned := int64(0)
	if a.rt.dayKey == todayKey() {
		permBurned = a.rt.permBurned
	}
	invites := a.Invites
	activated := a.Activated
	a.rt.mu.Unlock()

	sess := ""
	if a.Session != "" {
		// 不管长短一律只露前 8 位：短会话原样返回等于把凭证直接吐给浏览器。
		if len(a.Session) > 8 {
			sess = a.Session[:8] + "…"
		} else {
			sess = strings.Repeat("•", len(a.Session))
		}
	}
	out := map[string]any{
		"name":         a.Name,
		"uid":          a.Name, // 面板统一身份键（蓝本 workbuddy 用 uid，Loomy 用账号名）
		"nickname":     a.Name,
		"remark":       a.Remark,
		"loginid":      a.LoginID,
		"userid":       a.UserID,
		"enabled":      a.Enabled,
		"paused":       a.Paused,
		"disabled":     !a.Enabled,
		"has_password": a.Password != "",
		"proxy":        a.Proxy,
		"session":      sess,
		// session_valid = 手里还有凭证。真死（上游拒绝后清空）才会变 false；
		// 本地上「到期」不再是判据，所以它不再会因为役龄而翻成 false。
		"session_valid":          a.HasSession(),
		"session_days_left":      nil, // 本地估计的剩余天数（仅展示，见 session_age_days）
		"session_age_days":       nil, // 役龄：面板一律报这个，不报「剩余」
		"session_stale":          a.SessionStale(),
		"session_suspect":        suspectLeft > 0,
		"session_suspect_left":   maxF(round1(suspectLeft), 0),
		"session_suspect_hits":   suspectHits,
		"observed_lifetime_days": nil,
		"expire_at":              a.ExpireAt,
		"checkin_done":           a.CheckinDone(),
		"balance":                nil,
		"daily_balance":          nil,
		"available":              nil,
		"permanent":              nil,
		"daily_quota":            nil,
		"daily_used":             nil,
		"daily_cycle_date":       "",
		"invites":                invites,
		"activated":              activated,
		"applied_invite":         a.AppliedInvite,
		"activation_at":          a.ActivationAt,
		"quota_updated_at":       a.QuotaAt,
		"requests":               a.Requests,
		"points_used":            a.PointsUsed,
		"daily_consumed":         dailyConsumed,
		"daily_usable":           a.DailyUsableToday(),
		"perm_burned_today":      permBurned,
		"failures":               a.Failures,
		// 模型一致性质量：checks = 已核对次数；mismatches = 回包 model ≠ 请求 model。
		"model_checks":             modelChecks,
		"model_mismatches":         modelMismatches,
		"model_mismatch_rate":      mismatchRate(modelMismatches, modelChecks),
		"model_mismatch_last":      mismatchLast,
		"model_mismatch_served":    mismatchServed,
		"model_mismatch_requested": mismatchRequested,
		"in_cooldown":              coolLeft > 0 || breakerLeft > 0,
		"cooldown_seconds_left":    maxF(round1(coolLeft), 0),
		"cooldown_kind":            kind,
		"soft_streak":              softStreak,
		"in_breaker":               breakerLeft > 0,
		"breaker_seconds_left":     maxF(round1(breakerLeft), 0),
		"breaker_fails":            breakerFails,
		"model_cooldowns":          modelCool,
		"inflight":                 inflight,
		"last_error":               lastErr,
		"identity": map[string]any{
			"devid":            a.Identity.DevID,
			"ua":               a.Identity.UA,
			"modelid":          a.Identity.ModelID,
			"version":          a.Identity.Version,
			"campus_device_id": clip(a.Identity.CampusDev, 32),
			"bound":            a.Identity.DevID != "",
		},
	}
	if d := a.DaysLeft(); d >= 0 {
		out["session_days_left"] = round2(d)
	}
	if age := a.SessionAgeDays(); age >= 0 {
		out["session_age_days"] = round2(age)
	}
	if a.ObservedLifetime > 0 {
		out["observed_lifetime_days"] = round2(float64(a.ObservedLifetime) / 86400)
	}
	if a.Balance != nil {
		out["balance"] = *a.Balance
	}
	if a.DailyBalance != nil {
		out["daily_balance"] = *a.DailyBalance
	}
	if a.Available != nil {
		out["available"] = *a.Available
	}
	if a.Permanent != nil {
		out["permanent"] = *a.Permanent
	}
	if a.DailyQuota != nil {
		out["daily_quota"] = *a.DailyQuota
	}
	if a.DailyUsed != nil {
		out["daily_used"] = *a.DailyUsed
	}
	out["daily_cycle_date"] = a.DailyCycleDate
	out["workspace_verified"] = a.WorkspaceVerified
	return out
}

// SetInvites 更新这个号自己的邀请码（first-login 下发，随额度刷新一起更新）。
func (a *Account) SetInvites(list []upstream.InviteCode) {
	if len(list) == 0 {
		return
	}
	a.rt.mu.Lock()
	a.Invites = list
	a.rt.mu.Unlock()
}

// SetActivation 记录激活状态（GET /points/activation 的结果）。
//
// 只有"查到了"才写：网络失败不能把状态冲成未激活，否则面板会把已激活的号
// 重新算进"可绑定"名单里，而绑定是不可逆的。
func (a *Account) SetActivation(act *upstream.Activation) {
	if act == nil {
		return
	}
	yes := act.Activated
	a.rt.mu.Lock()
	a.Activated = &yes
	if act.Applied != "" {
		a.AppliedInvite = act.Applied
	}
	a.ActivationAt = time.Now().Unix()
	a.rt.mu.Unlock()
}

// Invite 取主邀请码（每号一个；没有返回零值）。
func (a *Account) Invite() upstream.InviteCode {
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	if len(a.Invites) == 0 {
		return upstream.InviteCode{}
	}
	return a.Invites[0]
}

// IsActivated 激活状态（未查询过返回 nil）。
func (a *Account) IsActivated() *bool {
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	if a.Activated == nil {
		return nil
	}
	v := *a.Activated
	return &v
}

// SetQuota 更新额度缓存（来自 upstream.Quota 的真实快照）。
func (a *Account) SetQuota(q *upstream.Quota) {
	if q == nil {
		return
	}
	a.rt.mu.Lock()
	a.Balance, a.DailyBalance, a.Available = q.Balance, q.Daily, q.Available
	a.Permanent, a.DailyQuota, a.DailyUsed = q.Permanent, q.DailyQuota, q.DailyUsed
	a.DailyCycleDate, a.QuotaAt = q.CycleDate, q.RefreshedAt
	a.WorkspaceVerified = q.Workspace
	if len(q.Invitations) > 0 {
		a.Invites = q.Invitations
	}
	a.rt.mu.Unlock()
}

// AvailablePoints 可用积分（未知返回 nil）。
func (a *Account) AvailablePoints() *int64 {
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	if a.Available != nil {
		return a.Available
	}
	// 上游没给 availableBalance 时用 balance+daily 估。
	if a.Balance == nil && a.DailyBalance == nil {
		return nil
	}
	var sum int64
	if a.Balance != nil {
		sum += *a.Balance
	}
	if a.DailyBalance != nil {
		sum += *a.DailyBalance
	}
	return &sum
}

// AccountFromMap 从持久化 JSON 还原账号。
func AccountFromMap(raw map[string]any, index int) *Account {
	name := strOf(raw["name"], raw["loginid"])
	if name == "" {
		name = "account" + itoa(index+1)
	}
	acc := &Account{
		Name:          name,
		LoginID:       strOf(raw["loginid"], raw["phone"]),
		Password:      strOf(raw["password"]),
		Proxy:         strOf(raw["proxy"]),
		Remark:        strOf(raw["remark"]),
		Session:       strOf(raw["session"]),
		UserID:        strOf(raw["userid"]),
		ExpireAt:      int64Of(raw["expireAt"], raw["expire_at"]),
		ObtainedAt:    int64Of(raw["obtainedAt"], raw["obtained_at"]),
		Invites:       inviteListFrom(raw["invites"]),
		Activated:     boolPtrFrom(raw["activated"]),
		AppliedInvite: strOf(raw["applied_invite_code"], raw["appliedInviteCode"]),
		ActivationAt:  int64Of(raw["activation_checked_at"], raw["activationAt"]),
		// 兼容 loomy2api 的 observedLifetime（两边凭证文件可互搬）。
		ObservedLifetime: int64Of(raw["observedLifetime"], raw["observed_lifetime"]),
		Requests:         int64Of(raw["requests"]),
		PointsUsed:       int64Of(raw["pointsUsed"], raw["points_used"]),
		Failures:         int64Of(raw["failures"]),
	}
	// 模型一致性质量计数（兼容 camelCase / snake_case 两种写法）。
	acc.rt.modelChecks = int64Of(raw["modelChecks"], raw["model_checks"])
	acc.rt.modelMismatches = int64Of(raw["modelMismatches"], raw["model_mismatches"])
	acc.rt.mismatchLast = numOf(raw["modelMismatchLast"])
	if m, ok := raw["modelMismatchServed"].(map[string]any); ok {
		acc.rt.mismatchServed = int64MapFrom(m)
	}
	if m, ok := raw["modelMismatchRequested"].(map[string]any); ok {
		acc.rt.mismatchRequested = int64MapFrom(m)
	}
	acc.Enabled = true
	if v, ok := raw["enabled"]; ok {
		acc.Enabled = toBool(v)
	}
	if v, ok := raw["paused"]; ok {
		acc.Paused = toBool(v)
	}
	if ident, ok := raw["identity"].(map[string]any); ok {
		acc.Identity = account.Identity{
			DevID:     strOf(ident["devid"]),
			UA:        strOf(ident["ua"]),
			ModelID:   strOf(ident["modelid"]),
			Version:   strOf(ident["version"]),
			CampusDev: strOf(ident["campus_device_id"]),
			CreatedAt: int64Of(ident["created_at"]),
		}
	}
	// 额度快照（见 persisted 注释：重启后不该归零）。
	acc.Balance = ptrFrom(raw, "balance")
	acc.DailyBalance = ptrFrom(raw, "daily_balance")
	acc.Available = ptrFrom(raw, "available")
	acc.Permanent = ptrFrom(raw, "permanent")
	acc.DailyQuota = ptrFrom(raw, "daily_quota")
	acc.DailyUsed = ptrFrom(raw, "daily_used")
	acc.DailyCycleDate = strOf(raw["daily_cycle_date"])
	acc.WorkspaceVerified, _ = raw["workspace_verified"].(bool)
	acc.QuotaAt = int64Of(raw["quota_updated_at"])
	return acc
}

// inviteListFrom 从落盘 JSON 里取邀请码列表。
func inviteListFrom(v any) []upstream.InviteCode {
	list, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]upstream.InviteCode, 0, len(list))
	for _, it := range list {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		out = append(out, upstream.InviteCode{
			Code:   strOf(m["inviteCode"]),
			Status: strOf(m["status"]),
			Used:   int64Of(m["usedCount"]),
			Max:    int64Of(m["maxUses"]),
		})
	}
	return out
}

// boolPtrFrom 取可选的布尔（区分「false」与「没查过」）。
func boolPtrFrom(v any) *bool {
	b, ok := v.(bool)
	if !ok {
		return nil
	}
	return &b
}

// ptrFrom 从落盘 JSON 里取可选整数（缺失返回 nil——「未知」与「0」必须能区分，
// 0 积分是真实状态，nil 是还没查过）。
func ptrFrom(raw map[string]any, key string) *int64 {
	v, ok := raw[key]
	if !ok {
		return nil
	}
	n, ok := v.(float64)
	if !ok {
		return nil
	}
	i := int64(n)
	return &i
}

// ------------------------------------------------------------- persistence

// persisted 落盘的账号形态（只存长期凭证与计数，不存运行态）。
func (a *Account) persisted() map[string]any {
	out := map[string]any{
		"name":       a.Name,
		"enabled":    a.Enabled,
		"requests":   a.Requests,
		"pointsUsed": a.PointsUsed,
		"failures":   a.Failures,
	}
	if a.Paused {
		out["paused"] = true
	}
	if a.LoginID != "" {
		out["loginid"] = a.LoginID
	}
	if a.Password != "" {
		out["password"] = a.Password
	}
	if a.Proxy != "" {
		out["proxy"] = a.Proxy
	}
	// 备注必须写进快照：SaveAccount 是先 MarshalIndent 快照再整体覆盖文件，
	// 漏一个字段就会被下一次额度刷新（每 30 分钟全量 persist）静默冲掉。
	if a.Remark != "" {
		out["remark"] = a.Remark
	}
	if a.Session != "" {
		out["session"] = a.Session
	}
	if a.UserID != "" {
		out["userid"] = a.UserID
	}
	if a.ExpireAt != 0 {
		out["expireAt"] = a.ExpireAt
	}
	if a.ObtainedAt != 0 {
		out["obtainedAt"] = a.ObtainedAt
	}
	// 邀请码与激活状态：都是长期事实（激活一次性），落盘后重启不用重查。
	if len(a.Invites) > 0 {
		out["invites"] = a.Invites
	}
	if a.Activated != nil {
		out["activated"] = *a.Activated
	}
	if a.AppliedInvite != "" {
		out["applied_invite_code"] = a.AppliedInvite
	}
	if a.ActivationAt != 0 {
		out["activation_checked_at"] = a.ActivationAt
	}
	// 实测寿命必须落盘：这是唯一学到的真实 TTL，重启后还得用来指导补号节奏。
	if a.ObservedLifetime != 0 {
		out["observedLifetime"] = a.ObservedLifetime
	}
	if a.Identity.DevID != "" {
		out["identity"] = a.Identity
	}
	// 额度快照：面板的「积分 / 每日签到 / 周期日」全靠它，不落盘就会在重启后
	// 全部归零（面板显示 0 积分、未签到，直到下一次刷新）。上游查询很便宜但
	// 重启瞬间没有它，用户会以为额度丢了。
	a.rt.mu.Lock()
	for key, v := range map[string]*int64{
		"balance":       a.Balance,
		"daily_balance": a.DailyBalance,
		"available":     a.Available,
		"permanent":     a.Permanent,
		"daily_quota":   a.DailyQuota,
		"daily_used":    a.DailyUsed,
	} {
		if v != nil {
			out[key] = *v
		}
	}
	if a.DailyCycleDate != "" {
		out["daily_cycle_date"] = a.DailyCycleDate
	}
	if a.QuotaAt != 0 {
		out["quota_updated_at"] = a.QuotaAt
	}
	if a.WorkspaceVerified {
		out["workspace_verified"] = true
	}
	// 模型一致性计数必须落盘：面板的「模型回落」列是账号质量判据，
	// 重启归零会让一个长期回落的号重新看起来「干净」。
	if a.rt.modelChecks > 0 {
		out["modelChecks"] = a.rt.modelChecks
	}
	if a.rt.modelMismatches > 0 {
		out["modelMismatches"] = a.rt.modelMismatches
		out["modelMismatchLast"] = a.rt.mismatchLast
		if len(a.rt.mismatchServed) > 0 {
			out["modelMismatchServed"] = a.rt.mismatchServed
		}
		if len(a.rt.mismatchRequested) > 0 {
			out["modelMismatchRequested"] = a.rt.mismatchRequested
		}
	}
	a.rt.mu.Unlock()
	return out
}

// LoadAccounts 读取账号目录（*.json，文件名即账号名兜底）。
func LoadAccounts(dir string) ([]*Account, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []*Account
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			continue
		}
		// 支持单账号对象与账号数组两种形态。
		if arr, ok := m["accounts"].([]any); ok {
			for i, item := range arr {
				if am, ok := item.(map[string]any); ok {
					out = append(out, AccountFromMap(am, len(out)+i))
				}
			}
			continue
		}
		out = append(out, AccountFromMap(m, len(out)))
	}
	return out, nil
}

// SaveAccount 原子写回单个账号凭证（0600）。
func SaveAccount(dir string, a *Account) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	buf, err := json.MarshalIndent(a.persisted(), "", "  ")
	if err != nil {
		return err
	}
	name := safeFileName(a.Name)
	if name == "" {
		name = safeFileName(a.LoginID)
	}
	if name == "" {
		name = "account"
	}
	target := filepath.Join(dir, name+".json")
	// 用 safefile.Write：临时文件名唯一 + fsync 后 rename。固定 `target+".tmp"`
	// 在「额度刷新 / 回落记账 / 面板备注」并发写同一个号时会互相覆盖临时文件，
	// 极端情况下 rename 到一半的残缺内容。
	return safefile.Write(target, buf, 0o600)
}

// RemoveAccountFile 删除账号凭证文件。
func RemoveAccountFile(dir string, name string) error {
	target := filepath.Join(dir, safeFileName(name)+".json")
	err := os.Remove(target)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func safeFileName(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '-', r == '_', r == '.':
			b.WriteRune(r)
		case r == '@':
			b.WriteRune('_')
		}
	}
	return b.String()
}
