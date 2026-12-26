// proxy.go 短效代理池路由：按并发槽位池（Acquire/Release）选择出口，每出口独立连接池。
//
//   - 小浣熊调用方手上有 *auth.Auth（带 UID），loomy 全链路只传 session 字符串；
//     这里通过 SetAccountResolver 注入「session→账号名」的解析函数，只用于账号级手填出口。
//   - 代理池是「IP 并发槽位池」：每个 IP 有 N 个并发槽位，任何账号的请求都可占任意
//     槽位（Acquire 占、请求结束 Release 归还），不按账号固定绑定。
//   - loomy 只有一个 http.Client（Timeout=0，靠 ctx 控制），不区分 stream/非 stream。
package upstream

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// ErrNoProxyExit 代理池启用且配置为不回退直连，但当前无可用 IP。
var ErrNoProxyExit = errors.New("代理池无可用 IP，且配置为不回退直连")

// IsNoProxyExit 判断 err 是否「代理池无可用 IP 且不允许回退直连」。
// server 层据此返回 503、不罚账号、不换号重试（这是全局运维状态，换号无用）。
func IsNoProxyExit(err error) bool { return errors.Is(err, ErrNoProxyExit) }

// ProxyExit 一个代理出口（由外部 Router 返回）。
type ProxyExit struct {
	Addr     string
	Username string
	Password string
}

// ProxyRouter 代理出口路由（internal/proxy.Pool 通过适配器实现）。
//
// Acquire 占一个并发槽位并返回出口；nil = 直连（未启用/无活跃 IP/槽位已满回退）。
// 返回非 nil 出口时必须调用 release（幂等）归还槽位。Record* 只统计，不摘除 IP。
type ProxyRouter interface {
	Acquire(uid string) (exit *ProxyExit, release func())
	// FallbackAllowed 代理池启用时，无可用槽位是否允许回退直连；false 表示必须走代理
	// （无可用 IP 且不允许直连时，调用方应报 ErrNoProxyExit）。
	FallbackAllowed() bool
	RecordSuccess(addr string, tokens int64)
	// AddTokens 只累加 token 统计（不改请求/成功计数）：Do 已记过成功，调用方
	// 拿响应 usage 回来补记 token。
	AddTokens(addr string, tokens int64)
	RecordFailure(addr string, err error)
	RecordRisk(addr string)
}

// proxyLease 一次请求占用的代理出口（含并发槽位）。nil = 直连/未占用。
// Release 幂等（sync.Once）；流式响应在 body Close 时归还槽位。
type proxyLease struct {
	addr    string
	once    sync.Once
	release func()
}

func (l *proxyLease) Release() {
	if l == nil {
		return
	}
	l.once.Do(func() {
		if l.release != nil {
			l.release()
		}
	})
}

func (l *proxyLease) Addr() string {
	if l == nil {
		return ""
	}
	return l.addr
}

// releaseBody 在响应体 Close 时归还代理槽位（流式请求整条流读完/断开时 Close）。
type releaseBody struct {
	io.ReadCloser
	lease *proxyLease
}

func (b *releaseBody) Close() error {
	err := b.ReadCloser.Close()
	b.lease.Release()
	return err
}

// proxyAddrKey 请求级「本次实际代理出口地址」记录槽。
type proxyAddrKey struct{}

// WithProxyAddr 注入请求级出口地址记录槽（server 的 withAuth 用）。
// Do 每次选出口后写入（直连写空串）；record() 据此把 token 归到实际出口。
func WithProxyAddr(ctx context.Context, addr *string) context.Context {
	return context.WithValue(ctx, proxyAddrKey{}, addr)
}

func recordProxyAddr(ctx context.Context, addr string) {
	if p, _ := ctx.Value(proxyAddrKey{}).(*string); p != nil {
		*p = addr
	}
}

// SetAccountResolver 注入「session→账号名（uid）」解析器（账号级手填出口用）。
func (c *Client) SetAccountResolver(fn func(session string) string) {
	c.proxyMu.Lock()
	c.accountResolver = fn
	c.proxyMu.Unlock()
}

// SetAccountProxyLookup 注入账号级固定出口查询（Account.Proxy）。
// 非空时优先于代理池；返回空串表示该账号没有手填出口。
func (c *Client) SetAccountProxyLookup(fn func(uid string) string) {
	c.proxyMu.Lock()
	c.accountProxyLookup = fn
	c.proxyMu.Unlock()
}

// SetProxyRouter 注入代理路由（nil = 关闭代理，全部直连）。
func (c *Client) SetProxyRouter(r ProxyRouter) {
	c.proxyMu.Lock()
	c.proxyRouter = r
	c.proxyMu.Unlock()
}

// ProxyRouter 取当前路由器（nil = 未启用）。
func (c *Client) ProxyRouter() ProxyRouter {
	c.proxyMu.RLock()
	defer c.proxyMu.RUnlock()
	return c.proxyRouter
}

// ResolveAccount 用注入的解析器把 session 映射成账号名；未注入返回空串。
func (c *Client) ResolveAccount(session string) string {
	c.proxyMu.RLock()
	fn := c.accountResolver
	c.proxyMu.RUnlock()
	if fn == nil || session == "" {
		return ""
	}
	return fn(session)
}

// AccountProxy 返回账号级手填出口（可能为空）。
func (c *Client) AccountProxy(uid string) string {
	if uid == "" {
		return ""
	}
	c.proxyMu.RLock()
	fn := c.accountProxyLookup
	c.proxyMu.RUnlock()
	if fn == nil {
		return ""
	}
	return strings.TrimSpace(fn(uid))
}

// cachedProxyClient 按 key 缓存每出口独立的 *http.Client（连接池隔离）。
// 出口被 Pool 淘汰后由 EvictProxyClient 清掉对应 key。
func (c *Client) cachedProxyClient(key string, proxyURL *url.URL) *http.Client {
	if proxyURL == nil {
		return nil
	}
	c.proxyMu.Lock()
	defer c.proxyMu.Unlock()
	if c.proxyClients == nil {
		c.proxyClients = map[string]*http.Client{}
	}
	if cl, ok := c.proxyClients[key]; ok {
		return cl
	}
	tr := &http.Transport{
		Proxy: http.ProxyURL(proxyURL),
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ForceAttemptHTTP2:     true,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
	}
	c.proxyClients[key] = &http.Client{Transport: tr} // 总时长 0：靠 ctx 控制（长思考/长输出不掐断）
	return c.proxyClients[key]
}

// proxyHTTP 按出口返回缓存的 *http.Client（每出口独立连接池）。
func (c *Client) proxyHTTP(exit *ProxyExit) *http.Client {
	if exit == nil || exit.Addr == "" {
		return nil
	}
	key := exit.Addr + "|" + exit.Username + "|" + exit.Password
	var proxyURL *url.URL
	if exit.Username != "" {
		proxyURL, _ = url.Parse("http://" + url.QueryEscape(exit.Username) + ":" + url.QueryEscape(exit.Password) + "@" + exit.Addr)
	} else {
		proxyURL, _ = url.Parse("http://" + exit.Addr)
	}
	return c.cachedProxyClient(key, proxyURL)
}

// EvictProxyClient 出口被摘除后回收对应连接池，避免闲置 client 长期累积。
func (c *Client) EvictProxyClient(addr string) {
	if addr == "" {
		return
	}
	c.proxyMu.Lock()
	for key, cl := range c.proxyClients {
		if key == addr || strings.HasPrefix(key, addr+"|") {
			if tr, ok := cl.Transport.(*http.Transport); ok {
				tr.CloseIdleConnections()
			}
			delete(c.proxyClients, key)
		}
	}
	c.proxyMu.Unlock()
}

// fixedProxyClient 账号级手填出口（http://host:port 或 http://user:pass@host:port）的 client。
func (c *Client) fixedProxyClient(raw string) *http.Client {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil
	}
	return c.cachedProxyClient("fixed|"+raw, u)
}

// clientFor 返回本次出站 client 与代理租约（nil = 直连）。
//
// 优先级：账号级手填出口（Account.Proxy）> 代理池槽位（Acquire，按最少占用选 IP）> 直连。
// 代理池启用时优先走 IP；只有无可用 IP/槽位且 FallbackAllowed 才回退直连，
// 不允许回退时返回 (nil, nil)，调用方应报 ErrNoProxyExit。
func (c *Client) clientFor(session string) (*http.Client, *proxyLease) {
	uid := c.ResolveAccount(session)
	if uid != "" {
		if p := c.AccountProxy(uid); p != "" {
			if cl := c.fixedProxyClient(p); cl != nil {
				return cl, &proxyLease{addr: p}
			}
		}
	}
	if r := c.ProxyRouter(); r != nil {
		exit, release := r.Acquire(uid)
		if exit != nil && exit.Addr != "" {
			if cl := c.proxyHTTP(exit); cl != nil {
				return cl, &proxyLease{addr: exit.Addr, release: release}
			}
			release() // 客户端构造失败：归还槽位
		}
		if !r.FallbackAllowed() {
			// 代理池启用且配置「不回退」：无可用槽位时不走本机出口。
			return nil, nil
		}
	}
	return c.HTTP, nil
}

// NoteProxySuccessAddr 按本次请求的实际出口地址补记 token 统计（server 层用）。
// Pool.RecordSuccess 的 Requests 只在 Do 里加一次，这里只通过 AddTokens 累加 tokens。
func (c *Client) NoteProxySuccessAddr(addr string, tokens int64) {
	if addr == "" || tokens <= 0 {
		return
	}
	if r := c.ProxyRouter(); r != nil {
		r.AddTokens(addr, tokens)
	}
}

// recordExit 按上游结果给出口记账（仅经代理的请求）。
//
// 记账口径（详见 docs/PROXY-POOL.md「记账口径」）：
//   - 传输错误 / 5xx → RecordFailure；
//   - 401（登录态失效，100002）/ 403（账号封禁）→ RecordRisk；
//   - 2xx → RecordSuccess（token 由 NoteProxySuccessAddr 另记）；
//   - 429「模型服务当前繁忙」是 provider 全局拥塞、与出口无关 → 不记账；
//   - 调用方取消（context.Canceled，请求记录里的 499）→ 不记账（客户端超时/断开，不是出口故障）；
//   - 其余 4xx（请求/模型问题）→ 不记账。
//
// Do 在 errEnvelope 改判 502 之后按最终 status 调用它：200+业务错误信封按 502 记
// RecordFailure，不会被记成出口成功。
func (c *Client) recordExit(proxyAddr string, status int, err error) {
	if proxyAddr == "" {
		return
	}
	r := c.ProxyRouter()
	if r == nil {
		return
	}
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return // 调用方取消：不是出口故障，不记账
		}
		r.RecordFailure(proxyAddr, err)
		return
	}
	switch {
	case status >= 500:
		r.RecordFailure(proxyAddr, fmt.Errorf("upstream HTTP %d", status))
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		r.RecordRisk(proxyAddr)
	case status >= 200 && status < 300:
		r.RecordSuccess(proxyAddr, 0)
	}
}
