package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Pool 短效代理池管理器（Provider 无关）。
//
// 生命周期：
//   - 按需弹性：并发超过「原生直连容量」的差额才换算成需要的 IP 数（只按并发判定，
//     token 只作面板展示统计）；请求热路径跨阈值时立即异步扩容，后台每 10s 兜底复查；
//     需要时一次性向 Provider 取差量 IP；TTL 用满不主动释放，到期后自然淘汰再按需补新；
//   - 主动验活：每 CheckInterval 调 Provider.CheckAlive（不支持时本地探测 ProbeURL），
//     失效立即标记 invalid 不再分给请求；
//   - 被动兜底：请求经代理失败/风控（200109/200114）时 RecordFailure/RecordRisk 累计，
//     连续失败达阈值或命中风控立即摘除；
//   - 账号—IP 固定分组：AccountsPerIP>0 时按 uid 哈希分组，同组账号固定同一 IP，
//     换 IP 只换整组，避免同账号 IP 跳变。
type Pool struct {
	cfg      Config
	provider Provider
	stateFp  string
	logPath  string

	mu     sync.Mutex
	ips    []*ProxyIP // active + suspicious + expired 最近记录（保留用于面板/统计）
	byAddr map[string]*ProxyIP
	stats  Stats

	// 流量采样：在飞并发计数 + 近 60s token 环形窗口。
	loadMu       sync.Mutex
	inflight     int
	recentTokens []tokSample

	stopCh chan struct{}
	doneCh chan struct{}
	now    func() time.Time
	// lastCheck 主动验活上次执行时刻（实例级，避免多实例共享全局节流）。
	lastCheck time.Time
	// ensureMu 串行化扩容拉取，避免 tick 与请求热路径同时触发重复取 IP。
	ensureMu sync.Mutex
	// ensureThrottle/lastEnsure 热路径扩容触发节流。
	ensureThrottle sync.Mutex
	lastEnsure     time.Time

	// onRetire 出口被摘除/到期后的回调（main 用来回收 upstream 里该出口的连接池）。
	// retireMu 只保护回调指针本身；回调在 p.mu 之外执行，回调里可以安全访问 Pool。
	retireMu sync.RWMutex
	onRetire func(addr string)
}

// SetOnRetire 注册出口摘除回调（应在 NewPool 后、开始服务前调用）。
func (p *Pool) SetOnRetire(fn func(addr string)) {
	p.retireMu.Lock()
	p.onRetire = fn
	p.retireMu.Unlock()
}

type tokSample struct {
	at     time.Time
	tokens int64
}

// NewPool 构造代理池。stateFp 为空则只在内存（不持久化）；logPath 非空时写 JSONL 生命周期日志。
func NewPool(cfg Config, provider Provider, stateFp, logPath string) *Pool {
	p := &Pool{
		cfg: cfg, provider: provider, stateFp: stateFp, logPath: logPath,
		byAddr: map[string]*ProxyIP{},
		stopCh: make(chan struct{}), doneCh: make(chan struct{}),
		now: time.Now,
	}
	p.stats.Balance = -1
	p.stats.FetchBalance = -1
	p.load()
	go p.loop()
	return p
}

// Close 停止后台循环并落盘。
func (p *Pool) Close() {
	select {
	case <-p.stopCh:
	default:
		close(p.stopCh)
	}
	<-p.doneCh
	p.save()
}

// ApplyConfig 热改配置（Enabled / 阈值 / TTL 等）。
func (p *Pool) ApplyConfig(cfg Config) {
	wasEnabled := p.Config().Enabled
	p.mu.Lock()
	p.cfg = cfg
	p.mu.Unlock()
	// 刚启用时立即拉一次余额，面板打开即可看到订单余量。
	if cfg.Enabled && !wasEnabled && p.provider != nil {
		go p.refreshBalance()
	}
}

// LogPath 生命周期日志文件路径（空 = 未启用）。
func (p *Pool) LogPath() string { return p.logPath }

// Config 返回当前配置快照。
func (p *Pool) Config() Config {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cfg
}

func (p *Pool) loop() {
	defer close(p.doneCh)
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-p.stopCh:
			return
		case <-tick.C:
			p.tick()
		}
	}
}

func (p *Pool) tick() {
	cfg := p.Config()
	if !cfg.Enabled || p.provider == nil {
		return
	}
	p.reapExpired()
	p.ensureCapacity()
	// 主动验活：按 CheckInterval 节流。
	if cfg.CheckIntervalSeconds > 0 && p.shouldCheck() {
		p.checkAlive()
	}

	// 余额刷新（低频：约每分钟一次；面板也可手动点「刷新余额」立即拉取）。
	if p.now().Unix()%100 < 10 {
		p.refreshBalance()
	}
	p.save()
}

func (p *Pool) shouldCheck() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	cfg := p.cfg
	if cfg.CheckIntervalSeconds <= 0 || len(p.ips) == 0 {
		return false
	}
	now := p.now()
	if !p.lastCheck.IsZero() && now.Sub(p.lastCheck) < time.Duration(cfg.CheckIntervalSeconds)*time.Second {
		return false
	}
	p.lastCheck = now
	return true
}

// ---- 流量采样与需求计算 ----

// BeginRequest 记一次请求开始（用于并发统计）。
func (p *Pool) BeginRequest() {
	if p == nil {
		return
	}
	p.loadMu.Lock()
	p.inflight++
	inflight := p.inflight
	p.loadMu.Unlock()
	// 请求热路径：并发跨过直连阈值时异步触发扩容，不必等下一轮 10s tick。
	// ensureCapacity 内部有互斥与额度判断，重复触发无副作用；用轻量节流避免每请求都起 goroutine。
	if inflight > p.directThreshold() && p.tryEnsure() {
		go p.ensureCapacity()
	}
}

// directThreshold 返回触发扩容的并发阈值（读配置副本）。
func (p *Pool) directThreshold() int {
	cfg := p.Config()
	if !cfg.Enabled {
		return 1 << 30
	}
	return cfg.DirectMaxConcurrency
}

// tryEnsure 对热路径扩容做 1 秒节流，返回是否允许本次触发。
func (p *Pool) tryEnsure() bool {
	p.ensureThrottle.Lock()
	defer p.ensureThrottle.Unlock()
	now := time.Now()
	if !p.lastEnsure.IsZero() && now.Sub(p.lastEnsure) < time.Second {
		return false
	}
	p.lastEnsure = now
	return true
}

// EndRequest 记一次请求结束 + 实际 token（用于吞吐统计）。
func (p *Pool) EndRequest(tokens int64) {
	if p == nil {
		return
	}
	now := p.now()
	p.loadMu.Lock()
	if p.inflight > 0 {
		p.inflight--
	}
	if tokens > 0 {
		p.recentTokens = append(p.recentTokens, tokSample{at: now, tokens: tokens})
		// 裁剪 60s 之前的样本，避免无限增长。
		cut := now.Add(-60 * time.Second)
		i := 0
		for i < len(p.recentTokens) && p.recentTokens[i].at.Before(cut) {
			i++
		}
		if i > 0 {
			p.recentTokens = append([]tokSample(nil), p.recentTokens[i:]...)
		}
	}
	p.loadMu.Unlock()
}

// SnapshotLoad 返回当前在飞并发与近 60s token 吞吐。
func (p *Pool) SnapshotLoad() (concurrency int, tokensPerMin int64) {
	now := p.now()
	cut := now.Add(-60 * time.Second)
	p.loadMu.Lock()
	defer p.loadMu.Unlock()
	var tok int64
	for _, s := range p.recentTokens {
		if s.at.After(cut) {
			tok += s.tokens
		}
	}
	return p.inflight, tok
}

// neededIPs 计算当前需要的代理 IP 数（扣除原生直连容量）。
func (p *Pool) neededIPs() int {
	cfg := p.Config()
	if !cfg.Enabled {
		return 0
	}
	conc, _ := p.SnapshotLoad()
	ipConc := cfg.IPCapacityConcurrency
	if ipConc <= 0 {
		ipConc = 18
	}
	need := 0
	if cfg.DirectMaxConcurrency >= 0 && conc > cfg.DirectMaxConcurrency {
		over := conc - cfg.DirectMaxConcurrency
		need = (over + ipConc - 1) / ipConc
	}
	if need < 0 {
		need = 0
	}
	if cfg.MaxIPs > 0 && need > cfg.MaxIPs {
		need = cfg.MaxIPs
	}
	return need
}

func (p *Pool) activeCountLocked() int {
	n := 0
	for _, ip := range p.ips {
		if ip.State == "active" && p.now().Before(ip.ExpiresAt) {
			n++
		}
	}
	return n
}

func (p *Pool) ensureCapacity() {
	cfg := p.Config()
	if p.provider == nil || !cfg.Enabled {
		return
	}
	p.ensureMu.Lock()
	defer p.ensureMu.Unlock()
	need := p.neededIPs()
	p.mu.Lock()
	have := p.activeCountLocked()
	p.mu.Unlock()
	if need <= have {
		return
	}
	want := need - have
	if cfg.MaxIPs > 0 && have+want > cfg.MaxIPs {
		want = cfg.MaxIPs - have
	}
	if want <= 0 {
		return
	}
	// 并发拉取会触发供应商 -51 限频；这里串行小批量取（一次 want 个）。
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	list, err := p.provider.Fetch(ctx, want)
	if err != nil {
		p.mu.Lock()
		p.stats.LastError = err.Error()
		p.mu.Unlock()
		log.Printf("[proxy] 获取代理失败: %v", err)
		return
	}
	now := p.now()
	p.mu.Lock()
	for i := range list {
		ip := list[i]
		ip.State = "active"
		ip.AcquiredAt = now
		if ip.ExpiresAt.IsZero() || !ip.ExpiresAt.After(now) {
			ttl := cfg.TTLSeconds
			if ttl <= 0 {
				ttl = 7200
			}
			ip.ExpiresAt = now.Add(time.Duration(ttl) * time.Second)
		}
		cp := ip
		p.ips = append(p.ips, &cp)
		p.byAddr[cp.Addr] = &cp
		p.stats.TotalAcq++
		p.logEventLocked("acquire", &cp)
	}
	p.stats.LastAcquireAt = now
	p.stats.LastError = ""
	p.trimHistoryLocked()
	p.mu.Unlock()
	// 用供应商的真实剩余有效期修正 ExpiresAt（异步，避免阻塞）。
	go p.refreshValidTimes(list)
	log.Printf("[proxy] 获取 %d 个代理（需要 %d，已有 %d）: %s", len(list), need, have, summarizeAddrs(list))
}

func (p *Pool) refreshValidTimes(list []ProxyIP) {
	if p.provider == nil || len(list) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	addrs := make([]string, 0, len(list))
	for _, ip := range list {
		addrs = append(addrs, ip.Addr)
	}
	m, err := p.provider.ValidSeconds(ctx, addrs)
	if err != nil || len(m) == 0 {
		return
	}
	now := p.now()
	p.mu.Lock()
	for addr, sec := range m {
		if ip, ok := p.byAddr[addr]; ok && sec > 0 {
			ip.ExpiresAt = now.Add(time.Duration(sec) * time.Second)
		}
	}
	p.mu.Unlock()
}

// RefreshBalance 主动拉取供应商余额（面板「刷新余额」按钮 / 后台低频轮询共用）。
func (p *Pool) RefreshBalance() error {
	if p.provider == nil {
		return fmt.Errorf("未配置代理供应商")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	info, err := p.provider.BalanceDetail(ctx)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stats.BalanceAt = p.now()
	if err != nil {
		p.stats.BalanceError = err.Error()
		return err
	}
	if info.Remain >= 0 {
		p.stats.Balance = info.Remain
	}
	if info.Fetch >= 0 {
		p.stats.FetchBalance = info.Fetch
	}
	p.stats.BalanceError = ""
	return nil
}

// refreshBalance 后台低频刷新余额：失败只记错误，不清掉上次成功值。
func (p *Pool) refreshBalance() {
	_ = p.RefreshBalance()
}

func (p *Pool) reapExpired() {
	now := p.now()
	var retired []string
	p.mu.Lock()
	for _, ip := range p.ips {
		if ip.State == "active" && !now.Before(ip.ExpiresAt) {
			ip.State = "expired"
			log.Printf("[proxy] IP 到期: %s", ip.Addr)
			p.logEventLocked("expire", ip)
			retired = append(retired, ip.Addr)
		}
	}
	p.mu.Unlock()
	p.notifyRetired(retired)
}

func (p *Pool) checkAlive() {
	p.mu.Lock()
	addrs := make([]string, 0, len(p.ips))
	for _, ip := range p.ips {
		if ip.State == "active" {
			addrs = append(addrs, ip.Addr)
		}
	}
	p.mu.Unlock()
	if len(addrs) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var alive []string
	var err error
	if p.provider != nil {
		alive, err = p.provider.CheckAlive(ctx, addrs)
	}
	if err != nil {
		// Provider 验活接口失败（网络/限频）：本轮没有可信判据，跳过摘除，
		// 避免把整池 IP 在供应商抖动时全部误判为失效。
		log.Printf("[proxy] 验活接口失败，跳过本轮: %v", err)
		return
	}
	if alive == nil {
		// Provider 不支持官方验活（返回 nil, nil）：走本地探测兜底（ProbeURL）。
		alive = p.localProbe(ctx, addrs)
		if alive == nil {
			return
		}
	}
	aliveSet := map[string]bool{}
	for _, a := range alive {
		aliveSet[a] = true
	}
	now := p.now()
	var retired []string
	p.mu.Lock()
	for _, ip := range p.ips {
		if ip.State != "active" {
			continue
		}
		ip.LastCheckAt = now
		if !aliveSet[ip.Addr] {
			ip.State = "invalid"
			log.Printf("[proxy] 验活失败，摘除: %s", ip.Addr)
			p.logEventLocked("invalid", ip)
			retired = append(retired, ip.Addr)
		}
	}
	p.mu.Unlock()
	p.notifyRetired(retired)
}

// localProbe 本地探测：经代理访问 ProbeURL，2xx/3xx/4xx 都算可达（4xx 也证明出口能连上游）。
func (p *Pool) localProbe(ctx context.Context, addrs []string) []string {
	cfg := p.Config()
	if cfg.ProbeURL == "" {
		return nil
	}
	alive := make([]string, 0, len(addrs))
	for _, a := range addrs {
		ip := p.byAddr[a]
		u, err := p.ProxyURL(ip)
		if err != nil {
			continue
		}
		tr := &http.Transport{Proxy: http.ProxyURL(u)}
		client := &http.Client{Timeout: 8 * time.Second, Transport: tr}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, cfg.ProbeURL, nil)
		resp, err := client.Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode < 500 {
				alive = append(alive, a)
			}
		}
		tr.CloseIdleConnections()
	}
	return alive
}

// ---- 路由（账号 → 代理） ----

// ProxyURL 把 ProxyIP 转成标准 proxy URL（http://user:pass@host:port）。
func (p *Pool) ProxyURL(ip *ProxyIP) (*url.URL, error) {
	if ip == nil || ip.Addr == "" {
		return nil, fmt.Errorf("empty proxy")
	}
	if ip.Username != "" {
		return url.Parse("http://" + url.QueryEscape(ip.Username) + ":" + url.QueryEscape(ip.Password) + "@" + ip.Addr)
	}
	return url.Parse("http://" + ip.Addr)
}

// FallbackAllowed 代理池当前生效时，无可用 IP 是否允许回退直连（来自配置 fallback_direct）。
func (p *Pool) FallbackAllowed() bool {
	return p.Config().FallbackDirect
}

// PickForAccount 返回该账号当前应使用的代理 IP；nil = 直连（代理未启用/无可用 IP/未达阈值）。
// 账号—IP 固定分组：AccountsPerIP>0 时同一组账号始终映射同一个 IP，组内换 IP 整组切换。
func (p *Pool) PickForAccount(uid string) *ProxyIP {
	cfg := p.Config()
	if !cfg.Enabled {
		return nil
	}
	// 低峰：并发与吞吐都在直连容量内 → 不取代理（除非已有活跃 IP，则继续复用）。
	p.mu.Lock()
	active := p.activeIPsLocked()
	p.mu.Unlock()
	if len(active) == 0 {
		return nil
	}
	// 低峰时（need==0）已有 IP 仍复用（TTL 用满不浪费），靠天然到期淘汰。
	if cfg.AccountsPerIP <= 0 {
		// 不分组：按账号哈希稳定选一个活跃 IP（同账号尽量同一 IP）。
		return active[hashIndex(uid, len(active))]
	}
	// 稳定分组：组号 = hash(uid) % groupCount（groupCount 取 MaxIPs，至少 8），
	// 组号 → 活跃 IP 按 gid % len(active) 取模映射：只要活跃 IP 数不变，同组账号始终
	// 走同一个 IP；扩容/缩容时只有部分组整体切到新 IP（组内账号一起换，不拆散）。
	groupCount := cfg.MaxIPs
	if groupCount <= 0 {
		groupCount = 8
	}
	gid := hashIndex(uid, groupCount)
	chosen := active[gid%len(active)]
	// 记录账号绑定（去重，供面板展示；先从旧 IP 的 Accounts 里移除）。
	// uid 为空（session 解析不出账号）：照常按哈希分到一个 IP，但不写账号绑定，
	// 否则面板「绑定账号」列表里会出现无名账号。
	if uid == "" {
		return chosen
	}
	p.mu.Lock()
	for _, ip := range p.ips {
		if ip.Addr == chosen.Addr {
			continue
		}
		for i, a := range ip.Accounts {
			if a == uid {
				ip.Accounts = append(ip.Accounts[:i], ip.Accounts[i+1:]...)
				break
			}
		}
	}
	found := false
	for _, a := range chosen.Accounts {
		if a == uid {
			found = true
			break
		}
	}
	if !found {
		chosen.Accounts = append(chosen.Accounts, uid)
	}
	p.mu.Unlock()
	return chosen
}

// activeIPsLocked 返回按地址排序的活跃 IP 列表（调用方持锁）。
func (p *Pool) activeIPsLocked() []*ProxyIP {
	now := p.now()
	out := make([]*ProxyIP, 0, len(p.ips))
	for _, ip := range p.ips {
		if ip.State == "active" && now.Before(ip.ExpiresAt) {
			out = append(out, ip)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Addr < out[j].Addr })
	return out
}

func hashIndex(s string, n int) int {
	if n <= 0 {
		return 0
	}
	var h uint32 = 2166136261
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= 16777619
	}
	return int(h % uint32(n))
}

// ---- 统计与被动摘除 ----

// RecordSuccess 记一次经代理成功（tokens 可 0）。
func (p *Pool) RecordSuccess(addr string, tokens int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ip := p.byAddr[addr]
	if ip == nil {
		return
	}
	ip.Requests++
	ip.Success++
	ip.ConsecFail = 0
	ip.Tokens += tokens
	ip.LastUsedAt = p.now()
	p.stats.TotalReqs++
}

// AddTokens 只累加 token 统计（不改请求/成功计数）。调用方在 Do 已 RecordSuccess(0)
// 之后拿响应 usage 回来补记，避免 Requests/Success 被重复计数。
func (p *Pool) AddTokens(addr string, tokens int64) {
	if tokens <= 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if ip := p.byAddr[addr]; ip != nil {
		ip.Tokens += tokens
		ip.LastUsedAt = p.now()
	}
}

// RecordFailure 记一次经代理失败（连接失败/超时/5xx）。连续 3 次失败摘除。
func (p *Pool) RecordFailure(addr string, err error) {
	p.mu.Lock()
	ip := p.byAddr[addr]
	if ip == nil {
		p.mu.Unlock()
		return
	}
	ip.Requests++
	ip.Fail++
	ip.ConsecFail++
	ip.LastUsedAt = p.now()
	p.stats.TotalReqs++
	p.stats.TotalFail++
	if err != nil {
		p.stats.LastError = err.Error()
	}
	retired := false
	if ip.ConsecFail >= 3 && ip.State == "active" {
		ip.State = "suspicious"
		log.Printf("[proxy] 连续失败 %d 次，摘除: %s", ip.ConsecFail, ip.Addr)
		p.logEventLocked("suspicious", ip)
		retired = true
	}
	p.mu.Unlock()
	if retired {
		p.notifyRetired([]string{addr})
	}
}

// RecordRisk 记一次经代理请求触发风控（200109/200114）。立即摘除该 IP（同组账号整体换新）。
func (p *Pool) RecordRisk(addr string) {
	p.mu.Lock()
	ip := p.byAddr[addr]
	if ip == nil {
		p.mu.Unlock()
		return
	}
	ip.RiskLocks++
	p.stats.TotalRisk++
	retired := false
	if ip.State == "active" {
		ip.State = "suspicious"
		log.Printf("[proxy] 风控命中，摘除: %s", ip.Addr)
		p.logEventLocked("risk", ip)
		retired = true
	}
	p.mu.Unlock()
	if retired {
		p.notifyRetired([]string{addr})
	}
}

// notifyRetired 出口被摘除/到期后回调 OnRetire（调用方持锁外调用，避免死锁）。
func (p *Pool) notifyRetired(addrs []string) {
	if len(addrs) == 0 {
		return
	}
	p.retireMu.RLock()
	fn := p.onRetire
	p.retireMu.RUnlock()
	if fn == nil {
		return
	}
	for _, a := range addrs {
		fn(a)
	}
}

// Snapshot 返回面板展示快照：当前活跃 IP + 统计。
func (p *Pool) Snapshot() map[string]any {
	conc, _ := p.SnapshotLoad()
	needed := p.neededIPs()
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	active := make([]*ProxyIP, 0, len(p.ips))
	for _, ip := range p.ips {
		if ip.State == "active" && now.Before(ip.ExpiresAt) {
			cp := *ip
			active = append(active, &cp)
		}
	}
	sort.Slice(active, func(i, j int) bool { return active[i].Addr < active[j].Addr })
	st := p.stats
	st.Enabled = p.cfg.Enabled
	st.ActiveIPs = len(active)
	return map[string]any{
		"stats":  st,
		"ips":    active,
		"config": p.cfg,
		"load":   map[string]any{"concurrency": conc, "needed_ips": needed},
	}
}

// maxHistoryIPs 限制非活跃 IP 的保留条数（生命周期日志已落盘，内存/状态无需无限增长）。
const maxHistoryIPs = 64

// trimHistoryLocked 清理最旧的已结束 IP，保留活跃 IP 与最近 maxHistoryIPs 条历史（调用方持锁）。
func (p *Pool) trimHistoryLocked() {
	var dead []*ProxyIP
	for _, ip := range p.ips {
		if ip.State != "active" || !p.now().Before(ip.ExpiresAt) {
			dead = append(dead, ip)
		}
	}
	if len(dead) <= maxHistoryIPs {
		return
	}
	// 按到期时间升序，删除最旧的部分。
	sort.Slice(dead, func(i, j int) bool { return dead[i].ExpiresAt.Before(dead[j].ExpiresAt) })
	drop := make(map[string]bool, len(dead)-maxHistoryIPs)
	for _, ip := range dead[:len(dead)-maxHistoryIPs] {
		drop[ip.Addr] = true
		delete(p.byAddr, ip.Addr)
	}
	kept := p.ips[:0]
	for _, ip := range p.ips {
		if !drop[ip.Addr] {
			kept = append(kept, ip)
		}
	}
	p.ips = kept
}

func summarizeAddrs(list []ProxyIP) string {
	parts := make([]string, 0, len(list))
	for _, ip := range list {
		parts = append(parts, ip.Addr)
	}
	return strings.Join(parts, ",")
}

// ---- 生命周期日志（JSONL） ----

func (p *Pool) logEventLocked(kind string, ip *ProxyIP) {
	if p.logPath == "" {
		return
	}
	ev := map[string]any{
		"time":       p.now().Format(time.RFC3339),
		"event":      kind,
		"addr":       ip.Addr,
		"acquired":   ip.AcquiredAt.Format(time.RFC3339),
		"expires":    ip.ExpiresAt.Format(time.RFC3339),
		"requests":   ip.Requests,
		"success":    ip.Success,
		"fail":       ip.Fail,
		"tokens":     ip.Tokens,
		"risk_locks": ip.RiskLocks,
		"group":      ip.Group,
		"accounts":   ip.Accounts,
	}
	raw, _ := json.Marshal(ev)
	f, err := os.OpenFile(p.logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(raw, '\n'))
}

// ---- 持久化（重启后保留活跃 IP 与统计；过期 IP 由 reap 清理） ----

func (p *Pool) save() {
	if p.stateFp == "" {
		return
	}
	p.mu.Lock()
	sf := struct {
		IPs   []*ProxyIP `json:"ips"`
		Stats Stats      `json:"stats"`
	}{IPs: p.ips, Stats: p.stats}
	p.mu.Unlock()
	raw, err := json.MarshalIndent(sf, "", "  ")
	if err != nil {
		return
	}
	if dir := filepath.Dir(p.stateFp); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o755)
	}
	_ = os.WriteFile(p.stateFp, raw, 0o600)
}

func (p *Pool) load() {
	if p.stateFp == "" {
		return
	}
	raw, err := os.ReadFile(p.stateFp)
	if err != nil {
		return
	}
	var sf struct {
		IPs   []*ProxyIP `json:"ips"`
		Stats Stats      `json:"stats"`
	}
	if json.Unmarshal(raw, &sf) != nil {
		return
	}
	now := p.now()
	p.mu.Lock()
	for _, ip := range sf.IPs {
		if ip.State == "active" && !now.Before(ip.ExpiresAt) {
			ip.State = "expired"
		}
		p.ips = append(p.ips, ip)
		p.byAddr[ip.Addr] = ip
	}
	p.stats = sf.Stats
	p.mu.Unlock()
}

// 编译期确保 io 被使用（避免将来裁剪时导入报错）。
var _ = io.Discard
