// account.go 讯飞账号服务（login / userinfo）客户端与登录流程。
package account

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// SessionExpireSeconds 客户端固定申请 14 天登录态。
const SessionExpireSeconds = 14 * 24 * 3600

// 客户端固定身份常量（全部平台一致，自创格式反而显眼）。
const (
	WebModelID    = "Web"
	ClientVersion = "1.0.0"
	ClientUA      = "Loomy|Desktop|Electron|macOS"
	DeviceID      = "web"
	CampusPrefix  = "loomy-campus-"
)

// Error 账号服务业务错误。
type Error struct {
	Path      string
	Code      string
	Message   string
	Retryable bool
}

func (e *Error) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("%s failed: %s (code=%s)", e.Path, e.Message, e.Code)
	}
	return fmt.Sprintf("%s failed: %s", e.Path, e.Message)
}

// Identity 一个账号的设备身份。
type Identity struct {
	DevID     string `json:"devid"`
	UA        string `json:"ua"`
	ModelID   string `json:"modelid"`
	Version   string `json:"version"`
	CampusDev string `json:"campus_device_id,omitempty"`
	CreatedAt int64  `json:"created_at,omitempty"`
}

// NewIdentity 生成一份账号身份。
//
// devid 必须是固定常量 "web"：官方全平台客户端都发这个值，自创格式（如
// web-<hex>）在全部真实流量里都是异类。设备区分由 promotions 侧的
// campus_device_id 承担（客户端每台机器一个），这里保持 per-account。
func NewIdentity() Identity {
	return Identity{
		DevID:     DeviceID,
		UA:        ClientUA,
		ModelID:   WebModelID,
		Version:   ClientVersion,
		CampusDev: CampusPrefix + NewUUID(),
		CreatedAt: time.Now().Unix(),
	}
}

func (i Identity) orDefault() Identity {
	if i.DevID == "" {
		return NewIdentity()
	}
	return i
}

// Client 账号服务客户端。
type Client struct {
	BaseURL  string
	AppID    string
	AKID     string
	AKSecret string
	Proxy    string
	HTTP     *http.Client

	// 账号级出口（登录链路按手机号固定出口）：proxyLookup 手机号→出口，proxyClients 缓存。
	proxyMu      sync.RWMutex
	proxyLookup  func(loginID string) string
	proxyClients map[string]*http.Client
}

// proxyClient 账号级出口的独立 client（按出口 URL 缓存，连接池隔离）。
func (c *Client) proxyClient(proxy string) *http.Client {
	u, err := url.Parse(strings.TrimSpace(proxy))
	if err != nil || u.Host == "" {
		return nil
	}
	c.proxyMu.Lock()
	defer c.proxyMu.Unlock()
	if c.proxyClients == nil {
		c.proxyClients = map[string]*http.Client{}
	}
	if cl, ok := c.proxyClients[proxy]; ok {
		return cl
	}
	tr := &http.Transport{
		Proxy: http.ProxyURL(u),
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	c.proxyClients[proxy] = &http.Client{Timeout: 30 * time.Second, Transport: tr}
	return c.proxyClients[proxy]
}

// NewClient 构造账号服务客户端。
func NewClient(base, appID, akID, akSecret, proxy string) *Client {
	tr := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	// 全局出口代理（config.proxy）：以前只存字段没接 transport，现在真正生效。
	if strings.TrimSpace(proxy) != "" {
		if u, err := url.Parse(strings.TrimSpace(proxy)); err == nil && u.Host != "" {
			tr.Proxy = http.ProxyURL(u)
		}
	}
	return &Client{
		BaseURL:  strings.TrimRight(base, "/"),
		AppID:    appID,
		AKID:     akID,
		AKSecret: akSecret,
		Proxy:    proxy,
		HTTP:     &http.Client{Timeout: 30 * time.Second, Transport: tr},
	}
}

// envelope 账号服务统一请求信封。
func (c *Client) envelope(ident Identity, param map[string]any) map[string]any {
	body := map[string]any{
		"base": map[string]string{
			"appid":   c.AppID,
			"modelid": ident.ModelID,
			"version": ident.Version,
			"devid":   ident.DevID,
			"ua":      ident.UA,
			"traceid": RandomHex(16), // 客户端每个请求都重新生成
		},
	}
	if param != nil {
		body["param"] = param
	}
	return body
}

// Call 发送一次签名请求，返回解析后的 JSON。
func (c *Client) Call(path string, body map[string]any) (map[string]any, error) {
	return c.CallWithProxy(path, body, "")
}

// SetProxyLookup 注入「账号手机号 → 账号级出口」查询（Account.Proxy）。
// 登录链路（账号服务域，与模型网关不同域）按账号固定出口；空 = 用全局 proxy / 直连。
func (c *Client) SetProxyLookup(fn func(loginID string) string) {
	c.proxyMu.Lock()
	c.proxyLookup = fn
	c.proxyMu.Unlock()
}

// proxyFor 按手机号查账号级出口（空 = 无）。
func (c *Client) proxyFor(loginID string) string {
	c.proxyMu.RLock()
	fn := c.proxyLookup
	c.proxyMu.RUnlock()
	if fn == nil || loginID == "" {
		return ""
	}
	return strings.TrimSpace(fn(loginID))
}

// CallWithProxy 同 Call，但可指定出口（空 = 用 c.HTTP 的全局 proxy/直连）。
// 账号级出口按 raw 字符串缓存独立 client（连接池隔离），与 upstream 同款做法。
func (c *Client) CallWithProxy(path string, body map[string]any, proxy string) (map[string]any, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	payload := string(raw)
	headers := BuildHeaders(c.AKID, c.AKSecret, "POST", path, payload, nil)

	req, err := http.NewRequest(http.MethodPost, c.BaseURL+path, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := c.HTTP
	if proxy != "" {
		if cl := c.proxyClient(proxy); cl != nil {
			client = cl
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, &Error{Path: path, Code: "NETWORK", Message: err.Error(), Retryable: true}
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))

	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, &Error{
			Path:      path,
			Code:      fmt.Sprintf("HTTP_%d", resp.StatusCode),
			Message:   trunc(string(data), 200),
			Retryable: resp.StatusCode >= 500,
		}
	}
	code := strOf(out["code"], out["errorCode"])
	if code != "" && code != "000000" {
		msg := strOf(out["desc"], out["message"])
		if msg == "" {
			msg = code
		}
		return out, &Error{Path: path, Code: code, Message: msg}
	}
	if resp.StatusCode >= 400 {
		msg := strOf(out["message"])
		if msg == "" {
			msg = trunc(string(data), 200)
		}
		return out, &Error{
			Path: path, Code: fmt.Sprintf("HTTP_%d", resp.StatusCode),
			Message: msg, Retryable: resp.StatusCode >= 500,
		}
	}
	return out, nil
}

// PublicKey 取 RSA 公钥与 rcode（无副作用，适合做连通性探测）。
func (c *Client) PublicKey(ident Identity) (pubkey, rcode string, err error) {
	return c.publicKeyWithProxy(ident, "")
}

// publicKeyWithProxy 同 PublicKey，但按账号出口发（登录链路账号级 proxy）。
func (c *Client) publicKeyWithProxy(ident Identity, proxy string) (pubkey, rcode string, err error) {
	out, err := c.CallWithProxy("/login/account/getPuKey", c.envelope(ident.orDefault(), nil), proxy)
	if err != nil {
		return "", "", err
	}
	data := mapOf(out["data"])
	pubkey = strOf(data["pukey"])
	rcode = strOf(data["rcode"])
	if pubkey == "" {
		return "", "", &Error{Path: "/login/account/getPuKey", Code: "NO_PUKEY", Message: "服务端未返回公钥"}
	}
	return pubkey, rcode, nil
}

// LoginResult 登录成功后的凭证。
type LoginResult struct {
	Session string
	UserID  string
	Phone   string
}

// LoginByPassword 手机号 + 密码登录（全自动，无需验证码）。
// 账号级出口（Account.Proxy）优先：按 loginID 查，整条登录链（公钥 + 登录）同一出口。
func (c *Client) LoginByPassword(loginID, password string, ident Identity) (*LoginResult, error) {
	ident = ident.orDefault()
	proxy := c.proxyFor(loginID)
	pubkey, rcode, err := c.publicKeyWithProxy(ident, proxy)
	if err != nil {
		return nil, err
	}
	enc, err := RSAEncrypt(pubkey, password)
	if err != nil {
		return nil, err
	}
	out, err := c.CallWithProxy("/login/account/byPwd", c.envelope(ident, map[string]any{
		"loginid":  loginID,
		"password": enc,
		"rcode":    rcode,
		"type":     1,
		"expire":   SessionExpireSeconds,
	}), proxy)
	if err != nil {
		return nil, err
	}
	return extractSession(out)
}

// SendSmsCode 发送短信验证码。账号级出口（Account.Proxy）按手机号优先。
func (c *Client) SendSmsCode(phone string, ident Identity) (map[string]any, error) {
	return c.CallWithProxy("/login/phone/sendMsgCode", c.envelope(ident.orDefault(), map[string]any{
		"ccode": "86", "phone": phone, "expire": 300,
	}), c.proxyFor(phone))
}

// LoginBySms 短信验证码登录。账号级出口（Account.Proxy）按手机号优先。
func (c *Client) LoginBySms(phone, code, msgID string, ident Identity) (*LoginResult, error) {
	out, err := c.CallWithProxy("/login/phone/checkCode", c.envelope(ident.orDefault(), map[string]any{
		"ccode": "86", "phone": phone, "mcode": code, "msgid": msgID,
		"expire": SessionExpireSeconds,
	}), c.proxyFor(phone))
	if err != nil {
		return nil, err
	}
	return extractSession(out)
}

// BaseInfo 查询账号基本信息（用于验证登录态是否还有效）。
func (c *Client) BaseInfo(session string, ident Identity) (map[string]any, error) {
	out, err := c.Call("/userinfo/query/baseInfo", c.envelope(ident.orDefault(),
		map[string]any{"session": session}))
	if err != nil {
		return nil, err
	}
	return mapOf(out["data"]), nil
}

// ThirdInfo 查询第三方绑定信息（抓包核对：客户端登录成功后与 baseInfo 同批调用，
// 未绑定时 data 为空数组）。
func (c *Client) ThirdInfo(session string, ident Identity) (any, error) {
	out, err := c.Call("/userinfo/query/thirdInfo", c.envelope(ident.orDefault(),
		map[string]any{"session": session}))
	if err != nil {
		return nil, err
	}
	return out["data"], nil
}

// Logout 注销登录态。
func (c *Client) Logout(session string, ident Identity) error {
	_, err := c.Call("/login/account/logout", c.envelope(ident.orDefault(),
		map[string]any{"session": session}))
	return err
}

func extractSession(payload map[string]any) (*LoginResult, error) {
	node := mapOf(payload["data"])
	if len(node) == 0 {
		node = payload
	}
	session := strOf(node["session"])
	if session == "" {
		return nil, &Error{Code: "NO_SESSION", Message: "登录成功但未返回 session"}
	}
	return &LoginResult{
		Session: session,
		UserID:  strOf(node["userid"], node["userId"]),
		Phone:   strOf(node["phone"], node["loginid"]),
	}, nil
}

// ---------------------------------------------------------------- helpers

func mapOf(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return nil
}

func strOf(vals ...any) string {
	for _, v := range vals {
		switch t := v.(type) {
		case string:
			if t != "" {
				return t
			}
		case float64:
			return fmt.Sprintf("%.0f", t)
		case json.Number:
			return t.String()
		}
	}
	return ""
}

func trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
