package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// KuaidailiProvider 快代理私密代理（短效）适配。
//
// 官方接口（https://www.kuaidaili.com/doc/api/getdps）：
//   - 取 IP：GET https://dps.kdlapi.com/api/getdps?secret_id=<id>&num=<n>&format=json&signature=<sig>
//     sign_type=token 时 signature 是 secret_token（由 auth.kdlapi.com/api/get_secret_token 用
//     secret_id+secret_key 换取，带过期）；sign_type=hmacsha1 时是 HMAC-SHA1 签名。
//     老版用 orderid 参数；两种鉴权都兼容：配置里 secret_id 必填，secret_key 可选（为空时按
//     orderid/signature 直传模式）。
//   - 验活：GET https://dps.kdlapi.com/api/checkdpsvalid?secret_id=...&proxy=a:1,b:2
//   - 有效期：GET https://dps.kdlapi.com/api/getdpsvalidtime?secret_id=...&proxy=...
//   - 余额：GET https://dps.kdlapi.com/api/getipbalance?secret_id=...
//
// 返回 JSON：{code:0,msg:"",data:{count,dedup_count,order_left_count,proxy_list:["ip:port"]}}；
// 错误 code 非 0（-51 每分钟提取超限等）。
type KuaidailiProvider struct {
	SecretID  string
	SecretKey string
	// Username/Password 代理鉴权（私密代理在快代理控制台「代理鉴权信息」里查看；
	// 也可用 IP 白名单模式留空，二者都不填时使用 getproxyauthorization 自动获取）。
	Username string
	Password string
	// OrderID 老版接口参数（可选）。
	OrderID string
	// Endpoint 可覆盖（测试用）；默认 https://dps.kdlapi.com。
	Endpoint string
	// TokenEndpoint 默认 https://auth.kdlapi.com。
	TokenEndpoint string
	// HTTPClient 可选。
	HTTPClient *http.Client

	// cfgMu 保护凭据字段（配置热更新时与读取并发）。
	cfgMu    sync.RWMutex
	mu       sync.Mutex
	token    string
	tokenExp time.Time
}

// UpdateConfig 热更新供应商凭据（配置保存时调用）；凭据变化后清掉缓存的 secret_token。
func (p *KuaidailiProvider) UpdateConfig(secretID, secretKey, orderID, username, password string) {
	p.cfgMu.Lock()
	p.SecretID, p.SecretKey, p.OrderID, p.Username, p.Password = secretID, secretKey, orderID, username, password
	p.cfgMu.Unlock()
	p.mu.Lock()
	p.token = ""
	p.tokenExp = time.Time{}
	p.mu.Unlock()
}

func (p *KuaidailiProvider) creds() (secretID, secretKey, orderID, username, password string) {
	p.cfgMu.RLock()
	defer p.cfgMu.RUnlock()
	return p.SecretID, p.SecretKey, p.OrderID, p.Username, p.Password
}

func (p *KuaidailiProvider) Name() string { return "kuaidaili" }

func (p *KuaidailiProvider) endpoint() string {
	if p.Endpoint != "" {
		return strings.TrimRight(p.Endpoint, "/")
	}
	return "https://dps.kdlapi.com"
}
func (p *KuaidailiProvider) tokenEndpoint() string {
	if p.TokenEndpoint != "" {
		return strings.TrimRight(p.TokenEndpoint, "/")
	}
	return "https://auth.kdlapi.com"
}
func (p *KuaidailiProvider) client() *http.Client {
	if p.HTTPClient != nil {
		return p.HTTPClient
	}
	return &http.Client{Timeout: 15 * time.Second}
}

// secretToken 获取并缓存 secret_token（提前 3 分钟刷新）。
func (p *KuaidailiProvider) secretToken(ctx context.Context) (string, error) {
	secretID, secretKey, _, _, _ := p.creds()
	p.mu.Lock()
	if p.token != "" && time.Now().Before(p.tokenExp.Add(-3*time.Minute)) {
		t := p.token
		p.mu.Unlock()
		return t, nil
	}
	p.mu.Unlock()
	if secretKey == "" {
		return "", nil // 直传 signature 模式（配置里给了固定 signature 或用 orderid）
	}
	form := url.Values{}
	form.Set("secret_id", secretID)
	form.Set("secret_key", secretKey)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.tokenEndpoint()+"/api/get_secret_token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := p.client().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var out struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			SecretToken string `json:"secret_token"`
			Expire      any    `json:"expire"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("kuaidaili token 响应解析失败: %w", err)
	}
	if out.Code != 0 {
		return "", fmt.Errorf("kuaidaili token 失败 code=%d: %s", out.Code, out.Msg)
	}
	expSec := 3600
	switch v := out.Data.Expire.(type) {
	case float64:
		expSec = int(v)
	case string:
		if n, err := strconv.Atoi(v); err == nil {
			expSec = n
		}
	}
	p.mu.Lock()
	p.token = out.Data.SecretToken
	p.tokenExp = time.Now().Add(time.Duration(expSec) * time.Second)
	p.mu.Unlock()
	return p.token, nil
}

func (p *KuaidailiProvider) authParams(ctx context.Context, q url.Values) error {
	secretID, _, orderID, _, _ := p.creds()
	q.Set("secret_id", secretID)
	if orderID != "" {
		q.Set("orderid", orderID)
	}
	tok, err := p.secretToken(ctx)
	if err != nil {
		return err
	}
	if tok != "" {
		q.Set("signature", tok)
	}
	return nil
}

// Fetch 拉取 n 个私密代理 IP。返回的 ProxyIP 带本地 AcquiredAt，ExpiresAt 留零值
// （由 Pool 按 ttl_seconds 兜底，真实剩余有效期由 ValidSeconds/getdpsvalidtime 补齐）。
func (p *KuaidailiProvider) Fetch(ctx context.Context, n int) ([]ProxyIP, error) {
	if n <= 0 {
		n = 1
	}
	q := url.Values{}
	if err := p.authParams(ctx, q); err != nil {
		return nil, err
	}
	q.Set("num", strconv.Itoa(n))
	q.Set("format", "json")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.endpoint()+"/api/getdps?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := p.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	var out struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			Count          int      `json:"count"`
			DedupCount     int      `json:"dedup_count"`
			OrderLeftCount int      `json:"order_left_count"`
			ProxyList      []string `json:"proxy_list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("kuaidaili getdps 响应解析失败: %s", truncate(string(raw), 200))
	}
	if out.Code != 0 {
		return nil, fmt.Errorf("kuaidaili getdps 失败 code=%d: %s", out.Code, out.Msg)
	}
	now := time.Now()
	_, _, _, username, password := p.creds()
	if username == "" {
		if u, pw, aerr := p.fetchProxyAuthorization(ctx); aerr == nil && u != "" {
			username, password = u, pw
		}
	}
	outList := make([]ProxyIP, 0, len(out.Data.ProxyList))
	for _, a := range out.Data.ProxyList {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		outList = append(outList, ProxyIP{
			Addr: a, Username: username, Password: password,
			AcquiredAt: now, // ExpiresAt 留零值：由 Pool 按 ttl_seconds 兜底，随后 getdpsvalidtime 覆盖
			State:      "active", Source: p.Name(), OrderLeft: out.Data.OrderLeftCount,
		})
	}
	if len(outList) == 0 {
		return nil, fmt.Errorf("kuaidaili getdps 未返回代理")
	}
	return outList, nil
}

// CheckAlive 官方验活接口：GET /api/checkdpsvalid?proxy=a:1,b:2。
func (p *KuaidailiProvider) CheckAlive(ctx context.Context, addrs []string) ([]string, error) {
	if len(addrs) == 0 {
		return nil, nil
	}
	q := url.Values{}
	if err := p.authParams(ctx, q); err != nil {
		return nil, err
	}
	q.Set("proxy", strings.Join(addrs, ","))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.endpoint()+"/api/checkdpsvalid?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := p.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var out struct {
		Code int            `json:"code"`
		Msg  string         `json:"msg"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	if out.Code != 0 {
		return nil, fmt.Errorf("kuaidaili checkdpsvalid 失败 code=%d: %s", out.Code, out.Msg)
	}
	alive := make([]string, 0, len(out.Data))
	for k, v := range out.Data {
		if b, ok := v.(bool); ok && b {
			alive = append(alive, k)
		}
	}
	return alive, nil
}

// ValidSeconds 官方剩余有效期接口：GET /api/getdpsvalidtime?proxy=a:1,b:2。
func (p *KuaidailiProvider) ValidSeconds(ctx context.Context, addrs []string) (map[string]int64, error) {
	if len(addrs) == 0 {
		return nil, nil
	}
	q := url.Values{}
	if err := p.authParams(ctx, q); err != nil {
		return nil, err
	}
	q.Set("proxy", strings.Join(addrs, ","))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.endpoint()+"/api/getdpsvalidtime?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := p.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var out struct {
		Code int            `json:"code"`
		Msg  string         `json:"msg"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	if out.Code != 0 {
		return nil, fmt.Errorf("kuaidaili getdpsvalidtime 失败 code=%d: %s", out.Code, out.Msg)
	}
	res := map[string]int64{}
	for k, v := range out.Data {
		switch x := v.(type) {
		case float64:
			res[k] = int64(x)
		case string:
			if n, err := strconv.ParseInt(x, 10, 64); err == nil {
				res[k] = n
			}
		}
	}
	return res, nil
}

// Balance 按量付费订单剩余可提取 IP 数：GET /api/getipbalance。
func (p *KuaidailiProvider) Balance(ctx context.Context) (int, error) {
	b, err := p.BalanceDetail(ctx)
	if err != nil {
		return -1, err
	}
	return b.Remain, nil
}

// BalanceDetail 快代理 getipbalance 完整响应：
// balance = 剩余去重量（按量付费为当前剩余，集中提取型为今日剩余）；
// fetch_balance = 剩余提取量（重复 IP 只计提取量，两个余额任一耗尽即不能继续提取）。
// 字段缺失时对应值返回 -1（表示供应商未返回，不是 0）。
func (p *KuaidailiProvider) BalanceDetail(ctx context.Context) (BalanceInfo, error) {
	info := BalanceInfo{Remain: -1, Fetch: -1}
	q := url.Values{}
	if err := p.authParams(ctx, q); err != nil {
		return info, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.endpoint()+"/api/getipbalance?"+q.Encode(), nil)
	if err != nil {
		return info, err
	}
	resp, err := p.client().Do(req)
	if err != nil {
		return info, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var out struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			Balance      any `json:"balance"`
			FetchBalance any `json:"fetch_balance"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return info, err
	}
	if out.Code != 0 {
		return info, fmt.Errorf("kuaidaili getipbalance 失败 code=%d: %s", out.Code, out.Msg)
	}
	info.Remain = intAny(out.Data.Balance, -1)
	info.Fetch = intAny(out.Data.FetchBalance, -1)
	return info, nil
}

// intAny 兼容快代理把数值返回成 number 或 string 两种形态。
func intAny(v any, fallback int) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(x)); err == nil {
			return n
		}
	}
	return fallback
}

// ProxyAuth 返回当前生效的代理鉴权用户名/密码（配置优先；留空自动从快代理获取）。
// 供 Pool 在重启加载旧状态（未持久化凭据）时补齐。
func (p *KuaidailiProvider) ProxyAuth(ctx context.Context) (string, string) {
	_, _, _, u, pw := p.creds()
	if u != "" {
		return u, pw
	}
	if u, pw, err := p.fetchProxyAuthorization(ctx); err == nil && u != "" {
		return u, pw
	}
	return "", ""
}

// fetchProxyAuthorization 自动获取订单的代理鉴权用户名/密码（GET /api/getproxyauthorization?plaintext=1）。
// 用户在面板填了用户名/密码时优先用配置值，不调用此接口。
func (p *KuaidailiProvider) fetchProxyAuthorization(ctx context.Context) (string, string, error) {
	q := url.Values{}
	if err := p.authParams(ctx, q); err != nil {
		return "", "", err
	}
	q.Set("plaintext", "1")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.endpoint()+"/api/getproxyauthorization?"+q.Encode(), nil)
	if err != nil {
		return "", "", err
	}
	resp, err := p.client().Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var out struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			Username string `json:"username"`
			Password string `json:"password"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", "", err
	}
	if out.Code != 0 {
		return "", "", fmt.Errorf("kuaidaili getproxyauthorization 失败 code=%d: %s", out.Code, out.Msg)
	}
	return out.Data.Username, out.Data.Password, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
