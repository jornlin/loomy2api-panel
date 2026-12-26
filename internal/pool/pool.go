// pool.go 账号池：选号、会话粘性、在途租约、状态持久化。
package pool

import (
	"encoding/json"
	"fmt"
	"github.com/misakano7545/loomy2api-panel/internal/safefile"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Options 池的可调参数（来自 config，热更新时整体替换）。
type Options struct {
	Strategy         string
	PickTopN         int
	MaxInFlight      int
	BalanceFloor     int64
	SoftRateBase     float64
	SoftRateMax      float64
	NotFoundCool     float64
	CooldownFallback float64
	BreakerThreshold int
	BreakerBase      float64
	BreakerMax       float64
	StickyTTL        float64
	StickyMaxEntries int
	// SessionProbeSeconds 登录态存疑窗口（秒）：上游回过 401 后先出池这么久等复核。
	SessionProbeSeconds float64
	// SessionDropHits 连续 401 达到几次直接判死（复核一直没结论时的兜底）。
	SessionDropHits int
	// PreferDaily 选号时把「今日赠送额度还够用」的账号放前面（见 pickTier）。
	PreferDaily bool
	// DailyTailPoints 每日赠送余额低于此值即视为「已用尽」（选号跳过，见 pickTier）。
	DailyTailPoints int64
	// DeadModelTTL 404 模型失效记录的存活时长（0 = 用 DefaultDeadModelTTL）。
	DeadModelTTL time.Duration
	// ModelMismatchRetries 因模型回落额外重试的次数（0 = 走 max_retries）。
	ModelMismatchRetries int
	// BusyLadder 上游繁忙 429 的「账号 × 模型」级递增退避阶梯开关（默认开）。
	//
	// 开启时：首次命中退避 15s，连续命中逐级升档到 12h，成功一次清零；
	// 同一退避窗口内重复命中不升档；冷却到期进入半开探测（只放 1 个并发）。
	// 目的：同一批被限流的号不会被换号重试立刻再选中，避免把 429 重复打在
	// 同一批号上；不罚整号、不罚其它模型。
	BusyLadder bool
	// BusyRateAvoid 非繁忙类 429（账号级频控）的「选号避让窗口」（秒）：
	// 最近被这类 429 打回的号在窗口内排到候选后面，优先挑更久没被 429 的号。
	BusyRateAvoid float64
	// ModelUnavailableCool 上游「该模型暂无 provider」时的模型级冷却时长。
	ModelUnavailableCool float64
	// AutoPauseLowQuality 回落率达标的账号自动暂停选号。
	AutoPauseLowQuality bool
	QualityFallbackMin  int
	QualityFallbackRate float64
}

// DefaultOptions 返回一份默认参数。
func DefaultOptions() Options {
	return Options{
		Strategy:         "weighted",
		PickTopN:         5,
		BalanceFloor:     0,
		SoftRateBase:     600,
		SoftRateMax:      7200,
		NotFoundCool:     60,
		CooldownFallback: 300,
		BreakerThreshold: 5,
		BreakerBase:      60,
		BreakerMax:       1800,
		StickyTTL:        1800,
		StickyMaxEntries: 2000,

		BusyLadder:           true,
		BusyRateAvoid:        60,
		ModelUnavailableCool: 90,

		SessionProbeSeconds: 120,
		SessionDropHits:     3,
		DailyTailPoints:     100,

		QualityFallbackMin:  5,
		QualityFallbackRate: 0.3,
	}
}

// Pool 账号池。
type Pool struct {
	mu     sync.RWMutex
	byName map[string]*Account
	order  []string // 稳定顺序（面板展示 + round_robin）

	opts atomic.Value // Options

	sticky *Sticky

	stateFp   string
	dirty     atomic.Bool
	stopCh    chan struct{}
	closeOnce sync.Once

	// pendingState 从 state.json 读到的账号计数，待 ApplyState 合并到账号上。
	pendingState map[string]map[string]any

	// dead 模型级「已下架」台账（见 deadmodel.go）：404 罚模型、不罚账号。
	deadMu sync.Mutex
	dead   map[string]*deadEntry

	// onSave 落盘钩子（测试可替换）；nil 用默认文件写。
	onSave func(map[string]any) error
	// onAccountSave 单账号凭证落盘钩子（由 main 注入 auths 目录；nil = 不落盘）。
	onAccountSave func(*Account) error
}

// New 构造账号池（stateFp 为空则不落盘）。
func New(stateFp string) *Pool {
	p := &Pool{
		byName:  map[string]*Account{},
		stateFp: stateFp,
	}
	p.opts.Store(DefaultOptions())
	if stateFp != "" {
		p.load()
		p.startFlusher()
	}
	return p
}

// SetOptions 注入参数（非正/空值保留默认）。
func (p *Pool) SetOptions(o Options) {
	cur := p.Options()
	if o.Strategy == "" {
		o.Strategy = cur.Strategy
	}
	if o.PickTopN <= 0 {
		o.PickTopN = cur.PickTopN
	}
	if o.SoftRateBase <= 0 {
		o.SoftRateBase = cur.SoftRateBase
	}
	if o.SoftRateMax <= 0 {
		o.SoftRateMax = cur.SoftRateMax
	}
	if o.NotFoundCool <= 0 {
		o.NotFoundCool = cur.NotFoundCool
	}
	if o.CooldownFallback <= 0 {
		o.CooldownFallback = cur.CooldownFallback
	}
	if o.BreakerThreshold <= 0 {
		o.BreakerThreshold = cur.BreakerThreshold
	}
	if o.BreakerBase <= 0 {
		o.BreakerBase = cur.BreakerBase
	}
	if o.BreakerMax <= 0 {
		o.BreakerMax = cur.BreakerMax
	}
	if o.StickyTTL < 0 {
		o.StickyTTL = cur.StickyTTL
	}
	if o.StickyMaxEntries <= 0 {
		o.StickyMaxEntries = cur.StickyMaxEntries
	}
	if o.MaxInFlight < 0 {
		o.MaxInFlight = cur.MaxInFlight
	}
	if o.BalanceFloor < 0 {
		o.BalanceFloor = cur.BalanceFloor
	}
	if o.ModelMismatchRetries < 0 {
		o.ModelMismatchRetries = cur.ModelMismatchRetries
	}
	if o.QualityFallbackMin <= 0 {
		o.QualityFallbackMin = cur.QualityFallbackMin
	}
	if o.QualityFallbackRate <= 0 || o.QualityFallbackRate > 1 {
		o.QualityFallbackRate = cur.QualityFallbackRate
	}
	p.opts.Store(o)
	p.mu.Lock()
	if p.sticky == nil {
		p.sticky = NewSticky(o.StickyTTL, o.StickyMaxEntries)
	} else {
		p.sticky.Reconfigure(o.StickyTTL, o.StickyMaxEntries)
	}
	p.mu.Unlock()
}

// Options 当前参数。
func (p *Pool) Options() Options {
	if v, ok := p.opts.Load().(Options); ok {
		return v
	}
	return DefaultOptions()
}

// Sticky 返回会话粘性表。
func (p *Pool) Sticky() *Sticky {
	p.mu.RLock()
	s := p.sticky
	p.mu.RUnlock()
	if s == nil {
		p.mu.Lock()
		if p.sticky == nil {
			o := p.Options()
			p.sticky = NewSticky(o.StickyTTL, o.StickyMaxEntries)
		}
		s = p.sticky
		p.mu.Unlock()
	}
	return s
}

// Close 停止后台落盘并做最后一次 Flush（幂等）。
func (p *Pool) Close() {
	if p.stateFp == "" {
		return
	}
	p.closeOnce.Do(func() { close(p.stopCh) })
	p.Flush()
}

// Add 加入或更新一个账号（同名覆盖长期凭证，保留运行态）。
func (p *Pool) Add(a *Account) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if a.Name == "" {
		a.Name = a.LoginID
	}
	if old, ok := p.byName[a.Name]; ok {
		// 保留运行态与计数，更新凭证与身份（runtime 含互斥锁，逐字段搬运而非赋值）。
		a.rt.absorb(&old.rt)
		if a.Requests == 0 {
			a.Requests = old.Requests
		}
		if a.PointsUsed == 0 {
			a.PointsUsed = old.PointsUsed
		}
	} else {
		p.order = append(p.order, a.Name)
	}
	p.byName[a.Name] = a
	p.dirty.Store(true)
}

// Remove 移除账号并删除凭证文件。
func (p *Pool) Remove(name string) {
	p.mu.Lock()
	delete(p.byName, name)
	for i, n := range p.order {
		if n == name {
			p.order = append(p.order[:i], p.order[i+1:]...)
			break
		}
	}
	p.mu.Unlock()
	p.dirty.Store(true)
	p.Flush()
}

// Get 按名字取账号。
func (p *Pool) Get(name string) *Account {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.byName[name]
}

// UIDForSession 按登录态（session）反查账号名。upstream 全链路只传 session 字符串，
// 需要还原成 uid 才能查账号级手填出口（Account.Proxy）与展示代理槽位的占用账号。
// 找不到返回空串（调用方按直连/兜底处理）。247 个号线性扫描开销可忽略。
func (p *Pool) UIDForSession(session string) string {
	if session == "" {
		return ""
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, n := range p.order {
		if a, ok := p.byName[n]; ok && a.Session == session {
			return a.Name
		}
	}
	return ""
}

// All 返回全部账号（稳定顺序）。
func (p *Pool) All() []*Account {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]*Account, 0, len(p.order))
	for _, n := range p.order {
		if a, ok := p.byName[n]; ok {
			out = append(out, a)
		}
	}
	return out
}

// Count 账号总数。
func (p *Pool) Count() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.order)
}

// SyncToDir 与凭证目录对齐：新文件加入、已删除文件剔除（保留状态）。
func (p *Pool) SyncToDir(accounts []*Account) {
	for _, a := range accounts {
		if p.Get(a.Name) == nil {
			p.Add(a)
		}
	}
	p.dirty.Store(true)
}

// ErrNoAccount 无可用账号。
var ErrNoAccount = fmt.Errorf("没有可用账号（全部冷却 / 熔断 / 额度耗尽 / 在途占满）")

// tierOf 账号在当前池参数下的积分档位。
func (p *Pool) tierOf(a *Account) int {
	return pickTier(a, p.Options().DailyTailPoints)
}

// hasBetterDailyTier 池里是否存在「今天赠送额度还够用」的号（粘性让位的判据）。
func (p *Pool) hasBetterDailyTier(self *Account, model string, skip map[string]bool) bool {
	tail := p.Options().DailyTailPoints
	for _, a := range p.All() {
		if a == self || skip[a.Name] || !a.HealthyForModel(model) || p.floorBlocked(a, model) {
			continue
		}
		if pickTier(a, tail) == 0 {
			return true
		}
	}
	return false
}

// Acquire 选一个可用账号并占一个在途名额。exclude 为本次已失败过的账号名。
//
// 会话粘性优先：sessionKey 命中且绑定账号健康则直接用它（不参与抽签）；
// 未命中 / 绑定号不可用时走正常选号，并在调用方 reportSuccess 时写回绑定。
//
// ⚠️ 粘性不能压过「优先花每日赠送额度」：绑定号当天赠送已用尽、而池里还有别的号
// 今天有赠送时，继续粘在它身上会把每一轮对话都记到永久积分上（实测踩过：一个只剩
// 5 分赠送的号被粘住后连烧 4 笔）。这种情况按「绑定号不可用」处理，走正常选号，
// 成功后再把绑定改写到新账号（ReportSuccess 里本来就会重绑）。
func (p *Pool) Acquire(exclude []string, model string, sessionKey string) (*Account, error) {
	opts := p.Options()

	skip := make(map[string]bool, len(exclude))
	for _, n := range exclude {
		skip[n] = true
	}

	// 1) 粘性命中
	if sessionKey != "" {
		if name := p.Sticky().Get(sessionKey); name != "" && !skip[name] {
			if a := p.Get(name); a != nil && a.HealthyForModel(model) && !p.floorBlocked(a, model) && p.busyProbeAllowed(a, model) {
				if !opts.PreferDaily || pickTier(a, opts.DailyTailPoints) == 0 || !p.hasBetterDailyTier(a, model, skip) {
					if a.AcquireInflightModel(opts.MaxInFlight, model) {
						a.Touch()
						p.bumpSeq(a)
						p.claimBusyProbe(a, model)
						return a, nil
					}
				}
			}
		}
	}

	// 2) 正常选号
	all := p.All()
	candidates := make([]*Account, 0, len(all))
	for _, a := range all {
		if skip[a.Name] || !a.HealthyForModel(model) || p.floorBlocked(a, model) || !p.busyProbeAllowed(a, model) {
			continue
		}
		candidates = append(candidates, a)
	}
	// 近期被「非繁忙类 429」打回的号在候选里降层：有干净的号时只选干净的，
	// 全是被 429 过的号时才照常从全部里选（不阻塞）。
	// 上游按账号频控时，换号重试不该立刻又挑回刚被限流的同一批号。
	if opts.BusyRateAvoid > 0 && len(candidates) > 1 {
		clean := make([]*Account, 0, len(candidates))
		for _, a := range candidates {
			if a.UpstreamRateLeft() <= 0 {
				clean = append(clean, a)
			}
		}
		if len(clean) > 0 {
			candidates = clean
		}
	}

	if len(candidates) == 0 {
		// 全冷却时从「非禁用、非暂停、非额度耗尽」的软冷却/熔断账号里选最早到期者顶班。
		fallback := make([]*Account, 0)
		for _, a := range all {
			if skip[a.Name] || !a.Enabled || a.Paused || !a.HasSession() {
				continue
			}
			// 模型回落冷却与「账号整体冷却」不同：它说明这个号对这个模型就是坏的，
			// 兜底再试一次只会再交付一次错模型。宁可 503，也不绕开这层保护。
			// 「上游繁忙」的模型级冷却（Busy）：BusyLadder 开启时**不再兜底借用**——
			// 退避阶梯的意义就是不让重试在几秒内打回同一批被限流的号；全池都在退避时
			// 由请求层 NextBusyRecovery 等到最早恢复的号再试。仅当 BusyLadder 关闭
			// （旧行为）时允许兜底借用，避免高峰期直接 503。
			if a.ModelCooled(model) {
				if !a.ModelBusyCooled(model) {
					continue
				}
				if opts.BusyLadder {
					continue
				}
				if st, _, _ := a.ModelBusyState(model); st >= 3 {
					continue
				}
			}
			if p.floorBlocked(a, model) {
				continue
			}
			fallback = append(fallback, a)
		}
		// 登录态存疑的排到最后：它刚被上游 401 过，比「只是被限流」的号更可能失败。
		// 仍然留在兜底名单里 —— 全池无号可用时，试一把总好过直接 503。
		sort.SliceStable(fallback, func(i, j int) bool {
			si, sj := fallback[i].SessionSuspectLeft(), fallback[j].SessionSuspectLeft()
			if (si > 0) != (sj > 0) {
				return sj > 0
			}
			// 繁忙冷却的号放最后：它们刚被上游拒绝过，比整体软冷却的更不可靠。
			bi, bj := fallback[i].ModelBusyCooled(model), fallback[j].ModelBusyCooled(model)
			if bi != bj {
				return !bi
			}
			// 近期被非繁忙 429 打回的号也排后：优先挑更久没被限流的号。
			ri, rj := fallback[i].UpstreamRateLeft() > 0, fallback[j].UpstreamRateLeft() > 0
			if ri != rj {
				return !ri
			}
			li, lj := p.cooldownLeft(fallback[i]), p.cooldownLeft(fallback[j])
			if bi { // 兜底借用的繁忙号：优先挑离解冻最近的
				li = maxF(li, fallback[i].ModelCoolLeft(model))
				lj = maxF(lj, fallback[j].ModelCoolLeft(model))
			}
			return li < lj
		})
		for _, a := range fallback {
			if a.AcquireInflightModel(opts.MaxInFlight, model) {
				a.Touch()
				p.bumpSeq(a)
				p.claimBusyProbe(a, model)
				return a, nil
			}
		}
		return nil, ErrNoAccount
	}

	// 每日赠送优先：把「今日额度 > 0」的号提到最前，只在其内部比权重。
	//
	// 为什么必须分层而不是揉进权重：上游的每日赠送额度**按自然日清零**，
	// 永久积分不过期。平均加权会先烧永久积分、把每天会作废的赠送额度留到浪费。
	// 上游不会因为赠送额度耗尽报错（继续扣永久、照常 200），所以只能靠选号侧排序。
	if opts.PreferDaily {
		candidates = preferDailyTier(candidates, opts.DailyTailPoints)
	}

	// 在途模型少的优先：同一模型已经压了几个请求的号先让道，把请求摊到别的号上。
	// 只做一层过滤（最小在途档位），不打破原有积分分层与加权抽签。
	//
	// 2026-12-22 实测：高并发时 9 次尝试打的都是不同号，却没有避开已被引用的热点
	// 号；按模型在途数做最小档位过滤，能把新请求先分给空闲号，减少单号热点与
	// 429 的集中度。候选只剩 1 个时不打散（保持原语义）。
	usable := make([]*Account, 0, len(candidates))
	for _, a := range candidates {
		usable = append(usable, a)
	}
	if len(usable) > 1 {
		minLoad := usable[0].InflightForModel(model)
		for _, a := range usable[1:] {
			if n := a.InflightForModel(model); n < minLoad {
				minLoad = n
			}
		}
		if minLoad >= 0 {
			filtered := make([]*Account, 0, len(usable))
			for _, a := range usable {
				if a.InflightForModel(model) == minLoad {
					filtered = append(filtered, a)
				}
			}
			if len(filtered) > 0 {
				usable = filtered
			}
		}
	}

	var chosen *Account
	switch strings.ToLower(opts.Strategy) {
	case "round_robin":
		chosen = p.pickRoundRobin(usable)
	case "balance":
		chosen = maxBy(usable, func(a *Account) float64 {
			if v := a.AvailablePoints(); v != nil {
				return float64(*v)
			}
			return -1
		})
	case "lru":
		chosen = minBy(usable, func(a *Account) float64 {
			if v := a.LastUsed(); v > 0 {
				return v
			}
			return 0 // 从未使用 → 最优先
		})
	default: // weighted
		chosen = pickWeighted(usable, opts.PickTopN)
	}
	if chosen == nil {
		return nil, ErrNoAccount
	}
	// 在途名额：选中者满了就换下一个候选（不阻塞）。
	acquired := chosen.AcquireInflightModel(opts.MaxInFlight, model)
	if !acquired {
		for _, a := range shuffleCopy(usable) {
			if a != chosen && a.HealthyForModel(model) && a.AcquireInflightModel(opts.MaxInFlight, model) {
				chosen = a
				acquired = true
				break
			}
		}
	}
	if !acquired { // 候选全部在途占满
		return nil, ErrNoAccount
	}
	chosen.Touch()
	p.bumpSeq(chosen)
	p.claimBusyProbe(chosen, model)
	return chosen, nil
}

// busyProbeAllowed 该账号×模型此刻是否允许被选中。
//
// 繁忙退避阶梯（BusyLadder）下：退避到期后进入「半开探测」——同一账号×模型
// 同时只放 1 个请求去试（AcquireBusyProbe 占一个 30s 租约），其它并发请求先
// 选别的号；探测失败会立刻升档重新退避，成功则 ClearModelBusy 清零。
// 避免退避到期瞬间一批并发请求同时涌向同一个刚被限流的号。
func (p *Pool) busyProbeAllowed(a *Account, model string) bool {
	if a == nil || !p.Options().BusyLadder {
		return true
	}
	// 只有「曾经繁忙过、当前已不在退避窗口」的账号才需要探测租约。
	// 从未繁忙过的号（busyStreak==0 且无冷却）直接放行，零开销。
	streak, cooled, _ := a.ModelBusyState(model)
	if streak == 0 || cooled {
		return true
	}
	return !a.BusyProbeBusy(model)
}

// claimBusyProbe 选中后真正占探测租约（候选筛选阶段只读检查、不占位，
// 避免把没被选中的候选也锁住）。返回该账号是否因此进入了探测态，
// 调用方在本次尝试结束时若失败已由 CoolModelBusy 升档（清租约在升档前），
// 成功由 ClearModelBusy 清租约；这里只需在读租约前占位。
func (p *Pool) claimBusyProbe(a *Account, model string) {
	if a == nil || !p.Options().BusyLadder {
		return
	}
	streak, cooled, _ := a.ModelBusyState(model)
	if streak == 0 || cooled {
		return
	}
	a.AcquireBusyProbe(model)
}

// NextBusyRecovery 该模型下一个「可用时刻」的最短等待（秒）：
// 遍历候选账号，取它们 busy 退避到期时刻里最早的一个。
// 返回 0 表示没有可等待的退避（没有候选是因为其它原因，比如全部额度耗尽）。
//
// 用途：全池都处于 busy 退避时，请求层不该立刻 503，也不该硬打退避中的号，
// 而是等到最早那个号恢复再试。
//
// 两类可等待的目标：
//   - 还在 busy 退避窗口里（ModelBusyCooled）→ 等它的退避到期（取最短）；
//   - 退避已到期、正被别的请求做半开探测（probe 租约占用中）→ 等那次探测出结论
//     （取 probe 租约剩余，通常几百毫秒）；它一结束要么成功清零、要么升档。
func (p *Pool) NextBusyRecovery(model string, exclude []string) float64 {
	skip := make(map[string]bool, len(exclude))
	for _, n := range exclude {
		skip[n] = true
	}
	best := 0.0
	consider := func(left float64) {
		if left <= 0 {
			return
		}
		if best == 0 || left < best {
			best = left
		}
	}
	for _, a := range p.All() {
		if skip[a.Name] || !a.Enabled || a.Paused || !a.HasSession() {
			continue
		}
		if a.ModelBusyCooled(model) {
			consider(a.ModelCoolLeft(model))
			continue
		}
		if streak, _, _ := a.ModelBusyState(model); streak > 0 {
			if left := a.BusyProbeLeft(model); left > 0 {
				consider(left)
			}
		}
	}
	return best
}

// AnyBusyRecovered 是否有「退避已到期、可以再试」的 busy 账号（可选排除名单）：
// 用于请求层在全池退避等待结束后判断能不能再从全部号里选一次。
// 只认 streak>0 且当前不在退避窗口、也没有被别的请求占着探测租约的号。
func (p *Pool) AnyBusyRecovered(model string, exclude []string) bool {
	skip := make(map[string]bool, len(exclude))
	for _, n := range exclude {
		skip[n] = true
	}
	for _, a := range p.All() {
		if skip[a.Name] || !a.Enabled || a.Paused || !a.HasSession() {
			continue
		}
		streak, cooled, _ := a.ModelBusyState(model)
		if streak > 0 && !cooled && !a.BusyProbeBusy(model) {
			return true
		}
	}
	return false
}

// SuspectAccounts 当前处于「登录态存疑」的账号（供 server 复核）。
func (p *Pool) SuspectAccounts() []*Account {
	out := []*Account{}
	for _, a := range p.All() {
		if a.InSessionSuspect() {
			out = append(out, a)
		}
	}
	return out
}

// DropSession 复核确认凭证已死：清空登录态并立刻落盘。
//
// 判死的三种入口都走这里：复核调用被 401/403 拒绝、连续 401 达阈值、人工操作。
// 无密码的号清掉就只剩短信重登一条路，所以调用方必须先拿到证据。
func (p *Pool) DropSession(a *Account, reason string) {
	if a == nil {
		return
	}
	a.DropSession(reason)
	p.persistAccount(a)
}

// SetAccountSaver 注入「单账号凭证落盘」实现（判死要立刻落盘，而池不持有凭证目录）。
func (p *Pool) SetAccountSaver(fn func(*Account) error) { p.onAccountSave = fn }

func (p *Pool) persistAccount(a *Account) {
	if p.onAccountSave != nil {
		_ = p.onAccountSave(a)
	}
}

// Release 释放一个在途名额（必须与 Acquire 成对，defer 里调）。
// 不知道模型：扣总数并退化为清掉任意一条在途模型计数（见 Account.ReleaseInflight）。
func (p *Pool) Release(a *Account) {
	if a != nil {
		a.ReleaseInflight()
	}
}

// ReleaseModel 释放一个在途名额并扣掉该模型对应的在途计数（新入口，推荐）。
//
// 同时释放该「账号 × 模型」的半开探测租约：attempt 已结束（成功由 ClearModelBusy
// 清零、429 由 CoolModelBusy 升档），若本次非 busy 失败（400/502/客户端取消），
// 不释放会让这个号白白冻结 30s（租约 TTL）→ 池子变小 → 放大 429。
func (p *Pool) ReleaseModel(a *Account, model string) {
	if a != nil {
		a.ReleaseInflightModel(model)
		a.ReleaseBusyProbe(model)
	}
}

// ReportSuccess 成功一次：清熔断/软冷却、写会话绑定、更新额度。
func (p *Pool) ReportSuccess(a *Account, sessionKey, model string, points int64) {
	if a == nil {
		return
	}
	a.NoteSuccess()
	a.ClearModelBusy(model)
	a.Requests++
	if points > 0 {
		a.Charge(points)
	}
	if sessionKey != "" {
		p.Sticky().Bind(sessionKey, a.Name)
	}
	p.dirty.Store(true)
}

// ReportModelCheck 成功响应里带了 model、且与请求一致：只累计核对样本。
func (p *Pool) ReportModelCheck(a *Account) {
	if a == nil {
		return
	}
	a.NoteModelCheck()
	p.dirty.Store(true)
}

// MismatchPolicy 一次模型回落的处置策略（由调用方从配置映射，池不认识 config）。
type MismatchPolicy struct {
	Cool            bool
	CooldownSeconds float64
	// BlockAfter 同一「账号 × 模型」累计回落达到多少次后改成长时间封禁；
	// 0 = 关闭。BlockSeconds 是封禁时长（默认 24h）。
	BlockAfter   int
	BlockSeconds float64
	// AutoPause 回落率达到阈值后自动暂停选号（账号级）。
	AutoPause   bool
	QualityMin  int
	QualityRate float64
}

// ReportModelMismatch 上游把请求模型静默换成了另一个模型。
//
// 处置原则：**不罚账号整体**（号还能用），只锁「这个号 × 这个模型」，让后续请求
// 换号；同时累计质量计数供面板识别低质量账号。返回是否触发了自动暂停选号。
// Cool=false 用于「同一模型已被多个账号回落」的全局情形：计数照记，但不锁号。
func (p *Pool) ReportModelMismatch(a *Account, requested, served, sessionKey string, pol MismatchPolicy) bool {
	if a == nil {
		return false
	}
	a.NoteModelMismatch(requested, served)
	if pol.Cool && requested != "" {
		secs := pol.CooldownSeconds
		reason := "模型回落：" + served
		// 同一账号对同一模型反复回落：短期冷却已经挡不住，改成 24h 级封禁。
		// 只封该模型，换模型仍可用；全局回落时 Cool=false，不会误封一整批账号。
		if n := a.ModelMismatchCountFor(requested); pol.BlockAfter > 0 &&
			n >= int64(pol.BlockAfter) && pol.BlockSeconds > secs {
			secs = pol.BlockSeconds
			reason = fmt.Sprintf("模型回落累计 %d 次，暂停该模型", n)
		}
		if secs > 0 {
			a.CoolModel(requested, secs, reason)
		}
	}
	if sessionKey != "" {
		p.Sticky().Unbind(sessionKey, a.Name)
	}
	// 不在这里逐次写账号文件：质量计数已进入池状态快照（5s 一次、dirty 才写），
	// 高流量或全局回落时逐次落盘只会放大磁盘 I/O。账号文件下次保存时也会带上。
	p.dirty.Store(true)
	if pol.AutoPause && !a.Paused &&
		a.ModelQualityLow(pol.QualityMin, pol.QualityRate) {
		a.Paused = true
		p.persistAccount(a)
		return true
	}
	return false
}

// ResetModelQualityAll 清零全部账号的模型一致性计数，返回处理的账号数。
//
// 同时写回账号文件：ApplyState 恢复计数时取「账号文件 / 状态快照」的较大值，
// 只改内存会被下一次重启从旧文件里恢复回来。
func (p *Pool) ResetModelQualityAll() int {
	all := p.All()
	for _, a := range all {
		a.ResetModelQuality()
		p.persistAccount(a)
	}
	p.dirty.Store(true)
	p.Flush() // 手动操作立即落盘，避免重置后紧接着重启又从旧快照恢复
	return len(all)
}

// ReportFailure 失败一次：按错误分类决定账号处置。
func (p *Pool) ReportFailure(a *Account, status int, body, sessionKey, model string) {
	p.ReportFailureRetryAfter(a, status, body, sessionKey, model, 0)
}

// ReportFailureRetryAfter 同 ReportFailure，另带上游 Retry-After（秒，0 = 没有）。
// 仅对「上游繁忙 429」生效：Retry-After 比阶梯给的退避更长时取更长者。
func (p *Pool) ReportFailureRetryAfter(a *Account, status int, body, sessionKey, model string, retryAfter float64) {
	if a == nil {
		return
	}
	opts := p.Options()
	class := Classify(status, body)

	// 404 = 模型不在上游目录（「该模型暂未开放」），是**模型**的问题，不是账号的：
	// 换号、等冷却都不会好，罚账号还会让一个打错模型名的请求冻掉唯一可用号。
	// 故记进模型级台账（/v1/models 会隐藏它）并**完全不碰账号**——连 Failures
	// 都不加，否则 404 会污染该账号在所有模型上的成功率权重。
	if class == FaultNotFound {
		p.MarkModelDead(model, FaultMessage(body))
		return
	}

	// 429「模型服务当前繁忙」是上游 provider（iflytek-spark-loomy-2）的全局拥塞，
	// 与账号无关：2026-12-25 实测同一波繁忙里 9~15 个不同账号、不同模型、不同
	// 客户端全部 429；空闲窗口里同账号 6 并发 + 不同账号 10 并发共 19 个请求全 200。
	//
	// 处置（BusyLadder 默认开）：只做「账号 × 模型」级**递增退避阶梯**——首次 15s，
	// 连续命中逐级升档到 12h，成功一次清零；不罚整号（不计 Failures、不解绑粘性、
	// 不熔断）。这样同一批刚被限流的号不会被换号重试在几秒内反复选中（正是
	// 2026-12-25 日志里「9~15 次尝试全打在同一批 429 号上」的根因），同时不影响
	// 其它模型与同号其它请求。显式关闭（busy_ladder=false）时退回旧行为：只由
	// server 层 busyGate 错峰，不碰账号状态。
	if class == FaultUpstreamBusy {
		if model != "" && opts.BusyLadder {
			a.CoolModelBusyRetryAfter(model, 0, 0, retryAfter, truncate(body, 120))
			p.dirty.Store(true)
		}
		return
	}

	// 上游 5xx（502 Bad Gateway HTML 等）是上游网关/推理集群的全局故障：
	// 2026-12-25 的 42 次 502 尝试分散在 42 个不同账号上，不是账号问题。
	// 旧实现走 NoteError 给「连续 5 次」熔断该号——一个上游抖一轮会把好号
	// 逐个熔断，池子变小又放大 429。改为不罚账号（不熔断、不冷却、不解绑粘性、
	// 不计 Failures），由 server 层降速闸 gateFault 统一降速、重试按 busy 预算
	// 换号；只记录 last_error 供面板展示当前状态（成功即清）。
	if class == FaultServer {
		a.SetLastError(fmt.Sprintf("http %d: %s", status, truncate(body, 160)))
		return
	}

	a.Failures++
	a.SetLastError(fmt.Sprintf("http %d: %s", status, truncate(body, 160)))
	p.dirty.Store(true)
	if sessionKey != "" {
		p.Sticky().Unbind(sessionKey, a.Name)
	}

	switch class {
	case FaultQuota:
		// 额度耗尽 → 硬冷却到次日 00:00（自然日重置，见 NextDailyReset）
		a.CoolHard(NextDailyReset(), "额度耗尽")
	case FaultModelLimit:
		// 模型级限流：只锁该模型，换模型立即可用
		a.CoolModel(model, opts.SoftRateBase, "模型级限流")
	case FaultModelUnavailable:
		// 上游该模型暂时没有可用 provider：模型级故障，短冷却即可，
		// 不罚账号（旧实现走 FaultModelLimit → 600s，一个上游抖动就把
		// 全池账号在该模型上锁死 10 分钟）。
		a.CoolModel(model, opts.ModelUnavailableCool, "上游模型暂不可用")
	case FaultRateLimit:
		a.CoolSoft(opts.SoftRateBase, opts.SoftRateMax, truncate(body, 120), ResetAtFromBody(body))
		// 账号级频控：除软冷却外，在选号侧记一个短避让窗口，避免换号重试立刻
		// 又挑回刚刚被 429 的这批号（区分于「繁忙 429」的模型级退避阶梯）。
		if opts.BusyRateAvoid > 0 {
			a.NoteUpstreamRate(opts.BusyRateAvoid)
		}
	case FaultSession:
		// 登录态失效：Loomy 没有 refresh token，只能重新登录。
		//
		// 但不凭一次 401 判死：上游偶尔会因抖动/权限类原因回 401，而无密码的号一旦
		// 被误清 session 就无法自救。所以先「存疑出池」（立刻停止选它，不再消耗客户端
		// 请求），由 server 的轻量复核（/points/records）拿结论：
		//   - 复核也 401/403 → DropSession 判死，并记下实测寿命；
		//   - 复核通过 → 回池，当作一次抖动。
		// 复核窗口到期也会自动回池，所以复核机制本身挂掉不会把号永久关在外面；
		// 而连续 401 达 SessionDropHits 次时直接判死，作为兜底。
		hits := a.MarkSessionSuspect(opts.SessionProbeSeconds, SuspectReason)
		if opts.SessionDropHits > 0 && hits >= opts.SessionDropHits {
			p.DropSession(a, fmt.Sprintf("登录态失效（连续 %d 次被上游拒绝，需重新登录）", hits))
		}
	case FaultClient:
		// 客户端问题：不罚账号
	default:
		a.Cool(opts.CooldownFallback, CoolSoft, truncate(body, 120))
	}
}

// floorBlocked 余额保底：余额已知且低于阈值时停止接单（0 = 关闭）。
func (p *Pool) floorBlocked(a *Account, model string) bool {
	opts := p.Options()
	if opts.BalanceFloor <= 0 {
		return false
	}
	v := a.AvailablePoints()
	if v == nil {
		return false // 从未查过余额 → 不拦（否则新号永远进不来）
	}
	return *v <= opts.BalanceFloor
}

func (p *Pool) cooldownLeft(a *Account) float64 {
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	n := nowF()
	left := a.rt.cooldownUntil - n
	if b := a.rt.breakerUntil - n; b > left {
		left = b
	}
	return left
}

func (p *Pool) bumpSeq(a *Account) {
	a.rt.mu.Lock()
	a.rt.lastUsed = nowF()
	a.rt.mu.Unlock()
}

// pickRoundRobin 选最近最少被选中者（用 lastUsed 的严格全序近似）。
func (p *Pool) pickRoundRobin(cands []*Account) *Account {
	return minBy(cands, func(a *Account) float64 {
		if v := a.LastUsed(); v > 0 {
			return v
		}
		return 0
	})
}

// Overview 汇总统计。
func (p *Pool) Overview() map[string]any {
	all := p.All()
	var healthy, cooling, disabled, paused, inflight int
	var totalAvailable int64
	var availableKnown bool
	var dailyLeft, permBurned, dailyConsumed int64
	var dailyUsable int
	var requests, points, failures int64
	var modelChecks, modelMismatches int64
	var modelBusyLocked int
	for _, a := range all {
		if !a.Enabled {
			disabled++
		} else if a.Paused {
			paused++ // 暂停选号：单独一档（保号任务照常，但不接流量）
		} else if a.Healthy() {
			healthy++
		} else {
			cooling++
		}
		inflight += a.Inflight()
		requests += a.Requests
		points += a.PointsUsed
		failures += a.Failures
		checks, mism, _, _, _ := a.ModelQuality()
		modelChecks += checks
		modelMismatches += mism
		if v := a.AvailablePoints(); v != nil {
			totalAvailable += *v
			availableKnown = true
		}
		// 每日赠送口径：还剩多少（会作废）、今天用了多少、以及**有多少是从永久积分扣的**。
		// 最后一个是选号策略的验收指标：只要它还是 0，就说明没浪费永久额度。
		// usable 用选号口径（含尾巴阈值）统计，与「为什么还烧永久」对得上。
		if a.DailyUsableToday() {
			dailyLeft += *a.DailyBalance
		}
		if tail := p.Options().DailyTailPoints; pickTier(a, tail) == 0 {
			dailyUsable++
		}
		permBurned += a.PermBurnedToday()
		dailyConsumed += a.DailyConsumed()
		if a.HasBusyModelCool() {
			modelBusyLocked++
		}
	}
	out := map[string]any{
		"total":       len(all),
		"healthy":     healthy,
		"cooling":     cooling,
		"disabled":    disabled,
		"paused":      paused,
		"inflight":    inflight,
		"requests":    requests,
		"points_used": points,
		"failures":    failures,
		// 模型一致性：checks = 已核对的成功响应；mismatches = 上游静默换模型。
		"model_checks":     modelChecks,
		"model_mismatches": modelMismatches,
		// 今日赠送额度：usable = 还有余额的号数，left = 池内还剩多少（自然日清零）
		"daily_usable_accounts": dailyUsable,
		"daily_left":            dailyLeft,
		"daily_consumed_today":  dailyConsumed,
		"perm_burned_today":     permBurned,
		// 处于「上游繁忙 429」模型级冷却的账号数（瞬时负载指标；与 cooling 的整号冷却不同）。
		"model_busy_accounts": modelBusyLocked,
	}
	if availableKnown {
		out["available_points"] = totalAvailable
	}
	if s := p.Sticky(); s != nil {
		out["sticky"] = s.Snapshot()
	}
	return out
}

// ------------------------------------------------------------------- state

// stateSnapshot 落盘形态。
func (p *Pool) stateSnapshot() map[string]any {
	accounts := map[string]any{}
	for _, a := range p.All() {
		m := map[string]any{
			"requests":          a.Requests,
			"pointsUsed":        a.PointsUsed,
			"failures":          a.Failures,
			"enabled":           a.Enabled,
			"balance":           a.Balance,
			"dailyBalance":      a.DailyBalance,
			"available":         a.Available,
			"permanent":         a.Permanent,
			"dailyQuota":        a.DailyQuota,
			"dailyUsed":         a.DailyUsed,
			"dailyCycle":        a.DailyCycleDate,
			"workspaceVerified": a.WorkspaceVerified,
			"quotaAt":           a.QuotaAt,
			// 当日记账也落盘：否则重启后「今日赠送剩余 / 今日永久消耗」从零起算，
			// 面板上的「今日」名不副实。跨日由 dayKey 判定，旧数据不会被当今天。
			"dayKey":        a.rt.dayKey,
			"dailyConsumed": a.rt.dailyConsumed,
			"permBurned":    a.rt.permBurned,
		}
		// 模型一致性计数：成功核对不写账号文件，只靠这一次状态快照落盘；
		// 不存的话重启后回落率的分母会缩水（回落次数还在，率被算高）。
		checks, mism, last, served, requested := a.ModelQuality()
		if checks > 0 {
			m["modelChecks"] = checks
		}
		if mism > 0 {
			m["modelMismatches"] = mism
			m["modelMismatchLast"] = last
			m["modelMismatchServed"] = served
			m["modelMismatchRequested"] = requested
		}
		// 模型级冷却也要落盘（429 限流与模型回落共用）：重启不该把「这个号
		// 对这个模型有问题」忘掉。
		if mc := a.ModelCooldownsSnapshot(); len(mc) > 0 {
			m["modelCool"] = mc
		}
		// 连续繁忙次数同样落盘：重启后退避进度（5s → 10s → 20s…）不该从 1 重新开始。
		if bs := a.BusyStreakSnapshot(); len(bs) > 0 {
			m["busyStreak"] = bs
		}
		accounts[a.Name] = m
	}
	return map[string]any{
		"saved_at":    time.Now().Unix(),
		"accounts":    accounts,
		"dead_models": p.deadSnapshot(),
	}
}

// Flush 立即落盘（幂等；无变化时不写）。
func (p *Pool) Flush() {
	if p.stateFp == "" {
		return
	}
	snap := p.stateSnapshot()
	if p.onSave != nil {
		_ = p.onSave(snap)
		p.dirty.Store(false)
		return
	}
	buf, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(p.stateFp), 0o755); err != nil {
		return
	}
	// safefile.Write：临时文件 fsync 后才 rename，掉电不会留下长度对、内容全零的状态盘。
	if err := safefile.Write(p.stateFp, buf, 0o600); err == nil {
		p.dirty.Store(false)
	}
}

// SetSaver 替换落盘实现（测试注入）。
func (p *Pool) SetSaver(fn func(map[string]any) error) { p.onSave = fn }

func (p *Pool) load() {
	raw, err := os.ReadFile(p.stateFp)
	if err != nil {
		return
	}
	var snap struct {
		Accounts   map[string]map[string]any `json:"accounts"`
		DeadModels map[string]map[string]any `json:"dead_models"`
	}
	if err := json.Unmarshal(raw, &snap); err != nil {
		return
	}
	p.pendingState = snap.Accounts
	p.restoreDead(snap.DeadModels)
}

// pendingState 账号文件先加载，再由 ApplyState 合并计数（避免相互覆盖）。
func (p *Pool) ApplyState() {
	p.mu.Lock()
	pending := p.pendingState
	p.pendingState = nil
	p.mu.Unlock()
	if pending == nil {
		return
	}
	for name, st := range pending {
		a := p.Get(name)
		if a == nil {
			continue
		}
		a.Requests = int64Of(st["requests"])
		if k, _ := st["dayKey"].(string); k == todayKey() {
			a.rt.mu.Lock()
			a.rt.dayKey = k
			a.rt.dailyConsumed = int64Of(st["dailyConsumed"])
			a.rt.permBurned = int64Of(st["permBurned"])
			a.rt.mu.Unlock()
		}
		a.PointsUsed = int64Of(st["pointsUsed"])
		a.Failures = int64Of(st["failures"])
		if v, ok := st["enabled"]; ok {
			a.Enabled = toBool(v)
		}
		if st["balance"] != nil || st["dailyBalance"] != nil || st["available"] != nil {
			b := ptrInt64(st["balance"])
			d := ptrInt64(st["dailyBalance"])
			av := ptrInt64(st["available"])
			a.Balance, a.DailyBalance, a.Available = b, d, av
			a.Permanent = ptrInt64(st["permanent"])
			a.DailyQuota = ptrInt64(st["dailyQuota"])
			a.DailyUsed = ptrInt64(st["dailyUsed"])
			if v, ok := st["dailyCycle"].(string); ok {
				a.DailyCycleDate = v
			}
			if v, ok := st["workspaceVerified"].(bool); ok {
				a.WorkspaceVerified = v
			}
			a.QuotaAt = int64Of(st["quotaAt"])
		}
		served, _ := st["modelMismatchServed"].(map[string]any)
		requested, _ := st["modelMismatchRequested"].(map[string]any)
		a.RestoreModelQuality(
			int64Of(st["modelChecks"]),
			int64Of(st["modelMismatches"]),
			numOf(st["modelMismatchLast"]),
			int64MapFrom(served),
			int64MapFrom(requested),
		)
		if raw, ok := st["modelCool"].(map[string]any); ok && len(raw) > 0 {
			cools := make(map[string]modelCooldown, len(raw))
			for model, item := range raw {
				m, _ := item.(map[string]any)
				if m == nil {
					continue
				}
				cools[model] = modelCooldown{
					Until:  numOf(m["until"]),
					Reason: strOf(m["reason"]),
					Hits:   int(numOf(m["hits"])),
					Busy:   toBool(m["busy"]),
				}
			}
			a.RestoreModelCooldowns(cools)
		}
		if raw, ok := st["busyStreak"].(map[string]any); ok && len(raw) > 0 {
			streaks := make(map[string]int, len(raw))
			for model, v := range raw {
				streaks[model] = int(numOf(v))
			}
			a.RestoreBusyStreaks(streaks)
		}
	}
}

func ptrInt64(v any) *int64 {
	if v == nil {
		return nil
	}
	n := int64Of(v)
	return &n
}

func (p *Pool) startFlusher() {
	p.stopCh = make(chan struct{})
	go func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-p.stopCh:
				return
			case <-t.C:
				if p.dirty.Load() {
					p.Flush()
				}
			}
		}
	}()
}

func truncate(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) <= n {
		return s
	}
	return s[:n]
}
