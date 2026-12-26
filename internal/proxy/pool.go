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
//   - 优先走 IP：池启用时只要有在飞请求就按并发换算需要的 IP 数（ceil(并发 / 单 IP 槽位)，
//     至少 1 个；token 只作面板展示统计），有活跃 IP 且有空闲槽位时请求一定走 IP；
//     请求热路径立即异步扩容，后台每 10s 兜底复查；需要时一次性向 Provider 取差量 IP；
//     TTL 用满不主动释放，到期后自然淘汰再按需补新；
//   - 并发槽位池：每个 IP 有 IPCapacityConcurrency 个并发槽位，任何账号的请求都可占
//     任意槽位（Acquire 占、Release 归还），不按账号固定绑定；
//   - 主动验活：每 CheckInterval 调 Provider.CheckAlive（不支持时本地探测 ProbeURL），
//     供应商确认失效的标记 invalid 不再分给请求（验活接口本身失败跳过本轮）；
//   - 请求失败/风控只统计（RecordFailure/RecordRisk），**不摘除 IP**：IP 在 TTL 生命周期
//     内始终可用，只有到期/验活确认失效/人工释放（ReleaseIP）才退出；
//   - 无空闲槽位/无 IP 时返回 nil：调用方按 FallbackAllowed 回退直连（直连并发不超过
//     DirectMaxConcurrency，避免过多暴露本机出口）或报 ErrNoProxyExit。
type Pool struct {
	cfg      Config
	provider Provider
	stateFp  string
	logPath  string

	mu     sync.Mutex
	ips    []*ProxyIP // active + expired/invalid/released 最近记录（保留用于面板/统计）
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

	// pickSeq Acquire 的轮询起点（持 p.mu 自增）：最少占用者平手时按轮询顺序选，
	// 避免串行请求永远落在同一个（可能已坏的）IP 上。
	pickSeq uint64

	// reapMu 串行化到期确认（tick 与 ensureCapacity 可能并发触发）。
	reapMu sync.Mutex
	// expireRetry 到期后验活接口失败（无法确认）的首次确认时刻（addr → 时间，持 p.mu）：
	// 超过 expireGraceWindow 仍无法确认才按到期处理。
	expireRetry map[string]time.Time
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
		byAddr: map[string]*ProxyIP{}, expireRetry: map[string]time.Time{},
		stopCh: make(chan struct{}), doneCh: make(chan struct{}),
		now: time.Now,
	}
	p.stats.Balance = -1
	p.stats.FetchBalance = -1
	p.load()
	// 旧版 proxy.json 没持久化代理鉴权（json:"-"）：加载后从 Provider 补齐，
	// 否则用了这些 IP 的请求会 407 Proxy Authentication Required。
	p.fillMissingProxyAuth()
	go p.loop()
	return p
}

// fillMissingProxyAuth 给缺鉴权的活跃 IP 补上用户名/密码（Provider 支持时）。
func (p *Pool) fillMissingProxyAuth() {
	ap, ok := p.provider.(interface {
		ProxyAuth(ctx context.Context) (username, password string)
	})
	if !ok {
		return
	}
	p.mu.Lock()
	need := false
	for _, ip := range p.ips {
		if ip.State == "active" && ip.Username == "" {
			need = true
			break
		}
	}
	p.mu.Unlock()
	if !need {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	u, pw := ap.ProxyAuth(ctx)
	if u == "" {
		return
	}
	p.mu.Lock()
	for _, ip := range p.ips {
		if ip.State == "active" && ip.Username == "" {
			ip.Username, ip.Password = u, pw
		}
	}
	p.mu.Unlock()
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

// BeginRequest 记一次请求开始（用于并发统计与按需扩容）。
func (p *Pool) BeginRequest() {
	if p == nil {
		return
	}
	p.loadMu.Lock()
	p.inflight++
	inflight := p.inflight
	p.loadMu.Unlock()
	// 请求热路径：只要有在飞请求就异步触发扩容（优先走 IP，不等并发超阈值），
	// 不必等下一轮 10s tick。ensureCapacity 内部有互斥与额度判断，重复触发无副作用；
	// 用轻量节流避免每请求都起 goroutine。
	if inflight > 0 && p.tryEnsure() {
		go p.ensureCapacity()
	}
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

// neededIPs 计算当前需要的代理 IP 数：并发全部由 IP 槽位承载（优先走 IP，
// 不再扣减直连容量）。有在飞请求时至少需要 1 个 IP；受 MaxIPs 封顶。
func (p *Pool) neededIPs() int {
	cfg := p.Config()
	if !cfg.Enabled {
		return 0
	}
	conc, _ := p.SnapshotLoad()
	if conc <= 0 {
		return 0
	}
	ipConc := cfg.IPCapacityConcurrency
	if ipConc <= 0 {
		ipConc = 15
	}
	need := (conc + ipConc - 1) / ipConc
	if need < 1 {
		need = 1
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
	// 到期 IP 先验活确认（实测仍可用则刷新有效期，不可用才标 expired），
	// 避免还没确认就补取新 IP（浪费提取量）。
	p.reapExpired()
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
		ip.Capacity = cfg.IPCapacityConcurrency
		if ip.Capacity <= 0 {
			ip.Capacity = 15
		}
		ip.InFlight = 0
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

const (
	// expireRetryWindow 到期后验活确认的顺延窗口：到期不直接摘除，先实际验活（以实测为准）。
	expireRetryWindow = 60 * time.Second
	// expireGraceWindow 验活接口持续失败（无法确认）时最多宽限多久，超过按到期处理。
	expireGraceWindow = 10 * time.Minute
)

// reapExpired 处理到期 IP：不直接摘除，先实际验活确认（以实测为准）。
//   - 实测仍可用：用供应商剩余有效期（getdpsvalidtime）刷新 ExpiresAt（拿不到则顺延
//     expireRetryWindow 再确认），继续使用；
//   - 实测不可用：标 expired 并记录 expire 事件；
//   - 验活接口失败（无法确认）：顺延 expireRetryWindow 重试，累计超过 expireGraceWindow
//     才按到期处理。
func (p *Pool) reapExpired() {
	p.reapMu.Lock()
	defer p.reapMu.Unlock()
	now := p.now()
	var due []string
	p.mu.Lock()
	for _, ip := range p.ips {
		if ip.State == "active" && !now.Before(ip.ExpiresAt) {
			due = append(due, ip.Addr)
		}
	}
	p.mu.Unlock()
	if len(due) == 0 {
		return
	}
	aliveSet, ok := p.probeAlive(due)
	if !ok {
		p.expireUnconfirmed(due, now)
		return
	}
	var alive []string
	for _, a := range due {
		if aliveSet[a] {
			alive = append(alive, a)
		}
	}
	remaining := map[string]int64{}
	if len(alive) > 0 && p.provider != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		if m, err := p.provider.ValidSeconds(ctx, alive); err == nil {
			remaining = m
		}
		cancel()
	}
	now = p.now()
	var expired []string
	p.mu.Lock()
	for _, addr := range due {
		ip := p.byAddr[addr]
		if ip == nil || ip.State != "active" {
			continue
		}
		delete(p.expireRetry, addr)
		if !aliveSet[addr] {
			ip.State = "expired"
			log.Printf("[proxy] 到期且验活不可用，标记到期: %s", addr)
			p.logEventLocked("expire", ip)
			expired = append(expired, addr)
			continue
		}
		if sec := remaining[addr]; sec > 0 {
			ip.ExpiresAt = now.Add(time.Duration(sec) * time.Second)
			log.Printf("[proxy] 到期但验活仍可用，刷新有效期 %s: +%ds", addr, sec)
		} else {
			ip.ExpiresAt = now.Add(expireRetryWindow)
			log.Printf("[proxy] 到期但验活仍可用，顺延 %s 再确认: %s", expireRetryWindow, addr)
		}
	}
	p.mu.Unlock()
	p.notifyRetired(expired)
}

// expireUnconfirmed 到期后验活接口失败（无法确认）：顺延重试，超过 expireGraceWindow
// 仍无法确认才按到期处理（避免供应商抖动时把仍可用的 IP 丢掉）。
func (p *Pool) expireUnconfirmed(due []string, now time.Time) {
	var expired []string
	p.mu.Lock()
	for _, addr := range due {
		ip := p.byAddr[addr]
		if ip == nil || ip.State != "active" {
			continue
		}
		first, seen := p.expireRetry[addr]
		if !seen {
			first = now
			p.expireRetry[addr] = now
		}
		if now.Sub(first) >= expireGraceWindow {
			ip.State = "expired"
			log.Printf("[proxy] 到期且持续无法验活确认，标记到期: %s", addr)
			p.logEventLocked("expire", ip)
			expired = append(expired, addr)
			delete(p.expireRetry, addr)
			continue
		}
		ip.ExpiresAt = now.Add(expireRetryWindow)
	}
	p.mu.Unlock()
	p.notifyRetired(expired)
}

func (p *Pool) checkAlive() { p.checkAliveFor("") }

// CheckNow 立即对活跃 IP 执行一次验活（自测）；addr 为空 = 全部活跃 IP。
// 验活不通过的 IP 会标 invalid（供应商确认失效）并从活跃列表摘除。
func (p *Pool) CheckNow(addr string) { p.checkAliveFor(addr) }

// probeAlive 实际验活：返回仍可用的 addr 集合；ok=false 表示无法确认
// （验活接口失败，或 Provider 不支持官方验活且没有配置 probe_url 本地探测）。
func (p *Pool) probeAlive(addrs []string) (map[string]bool, bool) {
	if len(addrs) == 0 {
		return map[string]bool{}, true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var alive []string
	if p.provider != nil {
		var err error
		alive, err = p.provider.CheckAlive(ctx, addrs)
		if err != nil {
			// Provider 验活接口失败（网络/限频）：本轮没有可信判据，不摘除，
			// 避免把整池 IP 在供应商抖动时全部误判为失效。
			log.Printf("[proxy] 验活接口失败，跳过本轮: %v", err)
			return nil, false
		}
	}
	if alive == nil {
		// Provider 不支持官方验活（返回 nil, nil）：走本地探测兜底（ProbeURL）。
		alive = p.localProbe(ctx, addrs)
		if alive == nil {
			return nil, false
		}
	}
	set := make(map[string]bool, len(alive))
	for _, a := range alive {
		set[a] = true
	}
	return set, true
}

// checkAliveFor 对活跃 IP（可限定 addr）执行一次验活，更新 LastCheckAt/LastCheckOK。
func (p *Pool) checkAliveFor(addr string) {
	p.mu.Lock()
	addrs := make([]string, 0, len(p.ips))
	for _, ip := range p.ips {
		if ip.State == "active" && (addr == "" || ip.Addr == addr) {
			addrs = append(addrs, ip.Addr)
		}
	}
	p.mu.Unlock()
	if len(addrs) == 0 {
		return
	}
	aliveSet, ok := p.probeAlive(addrs)
	if !ok {
		return
	}
	now := p.now()
	var retired []string
	p.mu.Lock()
	for _, ip := range p.ips {
		if ip.State != "active" {
			continue
		}
		if addr != "" && ip.Addr != addr {
			continue
		}
		ip.LastCheckAt = now
		ip.LastCheckOK = aliveSet[ip.Addr]
		log.Printf("[proxy] 验活 %s: %v", ip.Addr, ip.LastCheckOK)
		if ip.LastCheckOK {
			ip.LastError = "" // 验活通过即认为出口可用，清空上次请求错误
		} else {
			ip.State = "invalid"
			delete(p.expireRetry, ip.Addr)
			log.Printf("[proxy] 验活失败，摘除: %s", ip.Addr)
			p.logEventLocked("invalid", ip)
			retired = append(retired, ip.Addr)
		}
	}
	p.mu.Unlock()
	p.save()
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

// FallbackAllowed 代理池当前生效时，无可用槽位是否允许回退直连。
//   - 未启用（enabled=false）：始终允许直连（否则会把所有请求误判成 ErrNoProxyExit）；
//   - fallback_direct=false：不允许（宁可 503 也不走本机出口）；
//   - fallback_direct=true：仅当直连并发未达 direct_max_concurrency 时允许兜底直连
//     （0 = 不允许直连）。直连并发 = 在飞并发 - 已占用的 IP 槽位，用来限制本地 IP
//     同时暴露的并发数（避免过多直连流量触发风控）。
func (p *Pool) FallbackAllowed() bool {
	cfg := p.Config()
	if !cfg.Enabled {
		return true
	}
	if !cfg.FallbackDirect {
		return false
	}
	if cfg.DirectMaxConcurrency <= 0 {
		return false
	}
	conc, _ := p.SnapshotLoad()
	p.mu.Lock()
	used := 0
	for _, ip := range p.ips {
		if ip.State == "active" {
			used += ip.InFlight
		}
	}
	p.mu.Unlock()
	direct := conc - used
	if direct < 0 {
		direct = 0
	}
	return direct < cfg.DirectMaxConcurrency
}

// Acquire 为一次上游请求占一个并发槽位。
//
// 返回 nil = 直连（代理未启用 / 无活跃 IP / 槽位已满回退直连）。
// 返回 IP 时必须调用 release（幂等）归还槽位。
// 选槽策略：在所有 active 且 InFlight < Capacity 的 IP 里选 InFlight 最小者；
// 平手按轮询起点（pickSeq）依次选，避免串行请求永远落到同一个 IP。
func (p *Pool) Acquire(uid string) (*ProxyIP, func()) {
	noop := func() {}
	cfg := p.Config()
	if !cfg.Enabled {
		return nil, noop
	}
	capPer := cfg.IPCapacityConcurrency
	if capPer <= 0 {
		capPer = 15
	}
	p.mu.Lock()
	now := p.now()
	var chosen *ProxyIP
	n := len(p.ips)
	if n > 0 {
		start := int(p.pickSeq % uint64(n))
		p.pickSeq++
		for i := 0; i < n; i++ {
			ip := p.ips[(start+i)%n]
			if ip.State != "active" || !now.Before(ip.ExpiresAt) {
				continue
			}
			if ip.InFlight >= capPer {
				continue
			}
			if chosen == nil || ip.InFlight < chosen.InFlight {
				chosen = ip
			}
		}
	}
	if chosen == nil {
		p.mu.Unlock()
		// 没有空闲槽位：异步扩容（1s 节流），本次回退直连（上层按 fallback_direct 处理）。
		if p.tryEnsure() {
			go p.ensureCapacity()
		}
		return nil, noop
	}
	chosen.InFlight++
	if uid != "" {
		if chosen.InFlightAccounts == nil {
			chosen.InFlightAccounts = map[string]int{}
		}
		chosen.InFlightAccounts[uid]++
	}
	addr := chosen.Addr
	cp := *chosen
	if len(chosen.InFlightAccounts) > 0 {
		cp.InFlightAccounts = make(map[string]int, len(chosen.InFlightAccounts))
		for k, v := range chosen.InFlightAccounts {
			cp.InFlightAccounts[k] = v
		}
	}
	p.mu.Unlock()

	var once sync.Once
	release := func() {
		once.Do(func() { p.Release(addr, uid) })
	}
	return &cp, release
}

// Release 归还一个并发槽位（按 addr 找到 IP，InFlight-- 并递减动态占用账号）。
// 幂等/安全：addr 不存在或 InFlight 已为 0 时忽略。
func (p *Pool) Release(addr, uid string) {
	if addr == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	ip := p.byAddr[addr]
	if ip == nil {
		return
	}
	if ip.InFlight > 0 {
		ip.InFlight--
	}
	if uid != "" && ip.InFlightAccounts != nil {
		if n := ip.InFlightAccounts[uid]; n <= 1 {
			delete(ip.InFlightAccounts, uid)
		} else {
			ip.InFlightAccounts[uid] = n - 1
		}
	}
}

// ReleaseIP 人工释放一个 IP：立即标 released，不再被 Acquire 选中。
// 只允许释放确实不可用的 IP（invalid 供应商验活失败 / expired 已过有效期）；
// 活跃且健康的 IP 不允许释放（在生命周期内始终可用，等到期自然回收）。
// 不自动补位（等下次按需扩容再取新 IP）。返回是否找到并释放。
func (p *Pool) ReleaseIP(addr string) bool {
	if addr == "" {
		return false
	}
	p.mu.Lock()
	ip := p.byAddr[addr]
	if ip == nil || (ip.State != "invalid" && ip.State != "expired") {
		p.mu.Unlock()
		return false
	}
	ip.State = "released"
	ip.InFlight = 0
	ip.InFlightAccounts = nil
	delete(p.expireRetry, addr)
	p.logEventLocked("release", ip)
	p.mu.Unlock()
	p.notifyRetired([]string{addr})
	return true
}

// ReleaseAll 人工释放全部不可用 IP（invalid / expired），返回释放数量。
// 活跃且健康的 IP 不受影响（生命周期内始终可用，不因人工释放被浪费）。
func (p *Pool) ReleaseAll() int {
	p.mu.Lock()
	var addrs []string
	for _, ip := range p.ips {
		if ip.State != "invalid" && ip.State != "expired" {
			continue
		}
		ip.State = "released"
		ip.InFlight = 0
		ip.InFlightAccounts = nil
		delete(p.expireRetry, ip.Addr)
		p.logEventLocked("release", ip)
		addrs = append(addrs, ip.Addr)
	}
	p.mu.Unlock()
	p.notifyRetired(addrs)
	return len(addrs)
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
	ip.Tokens += tokens
	ip.LastError = ""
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

// RecordFailure 记一次经代理失败（连接失败/超时/5xx）。只统计，不摘除 IP
// （失败多为账号/上游问题，不是出口故障；IP 在 TTL 生命周期内始终可用）。
func (p *Pool) RecordFailure(addr string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ip := p.byAddr[addr]
	if ip == nil {
		return
	}
	ip.Requests++
	ip.Fail++
	ip.LastUsedAt = p.now()
	p.stats.TotalReqs++
	p.stats.TotalFail++
	if err != nil {
		ip.LastError = err.Error()
		p.stats.LastError = err.Error()
	}
}

// RecordRisk 记一次经代理请求命中账号级风控/降级信号（401/403/模型回落）。
// 只统计，不摘除 IP：这些是账号/模型问题，与出口无关。
func (p *Pool) RecordRisk(addr string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ip := p.byAddr[addr]
	if ip == nil {
		return
	}
	ip.RiskLocks++
	p.stats.TotalRisk++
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

// Snapshot 返回面板展示快照：当前活跃 IP + 最近不可用（已失效/已到期/已释放）+ 统计 + 槽位占用。
func (p *Pool) Snapshot() map[string]any {
	conc, _ := p.SnapshotLoad()
	needed := p.neededIPs()
	capPer := p.cfg.IPCapacityConcurrency
	if capPer <= 0 {
		capPer = 15
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	active := make([]*ProxyIP, 0, len(p.ips))
	recent := make([]*ProxyIP, 0, 8)
	usedSlots := 0
	for _, ip := range p.ips {
		cp := *ip
		cp.Capacity = capPer
		cp.Username, cp.Password = "", "" // 凭据不通过面板 API 回显
		if len(ip.InFlightAccounts) > 0 {
			cp.InFlightAccounts = make(map[string]int, len(ip.InFlightAccounts))
			for k, v := range ip.InFlightAccounts {
				cp.InFlightAccounts[k] = v
			}
		}
		if ip.State == "active" && now.Before(ip.ExpiresAt) {
			usedSlots += cp.InFlight
			active = append(active, &cp)
			continue
		}
		// 过期但状态仍标 active 的，面板按「已到期」展示（reap 周期内）。
		if cp.State == "active" {
			cp.State = "expired"
		}
		cp.InFlight = 0
		cp.InFlightAccounts = nil
		recent = append(recent, &cp)
	}
	sort.Slice(active, func(i, j int) bool { return active[i].Addr < active[j].Addr })
	sort.Slice(recent, func(i, j int) bool { return recent[i].ExpiresAt.After(recent[j].ExpiresAt) })
	if len(recent) > 20 {
		recent = recent[:20]
	}
	st := p.stats
	st.Enabled = p.cfg.Enabled
	st.ActiveIPs = len(active)
	return map[string]any{
		"stats":  st,
		"ips":    active,
		"recent": recent,
		"config": p.cfg,
		"load": map[string]any{
			"concurrency": conc, "needed_ips": needed,
			"used_slots": usedSlots, "total_slots": len(active) * capPer,
		},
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
		"in_flight":  ip.InFlight,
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
	p.mu.Lock()
	capPer := p.cfg.IPCapacityConcurrency
	if capPer <= 0 {
		capPer = 15
	}
	for _, ip := range sf.IPs {
		// 旧版本把「连续失败/风控」摘除的 IP 标成 suspicious：新规则下 IP 在 TTL
		// 生命周期内始终可用，加载时恢复为 active（TTL 内继续用）。
		if ip.State == "suspicious" {
			ip.State = "active"
		}
		// 已过期的 active 不在这里直接标 expired：交给 reapExpired 先实际验活确认
		// （实测仍可用则刷新有效期，不可用才标 expired）。
		// 进程重启后在飞请求已消失：槽位占用清零。
		ip.InFlight = 0
		ip.InFlightAccounts = nil
		ip.Capacity = capPer
		p.ips = append(p.ips, ip)
		p.byAddr[ip.Addr] = ip
	}
	p.stats = sf.Stats
	p.mu.Unlock()
}

// 编译期确保 io 被使用（避免将来裁剪时导入报错）。
var _ = io.Discard
