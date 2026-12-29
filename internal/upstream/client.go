// Package upstream Loomy 模型网关客户端（OpenAI 兼容上游）。
//
// 上游是 OpenAI 兼容的，但它对请求头有硬要求：
//   - Authorization 与 token 都要带（客户端用 useSessionAuth，网关两者都收）；
//   - traceparent 缺失会让上游挂死到超时（客户端源码里实测的结论）；
//   - loomy-version 只做存在性检查（2.0.0 客户端已不再发送，网关仍接受）。
//
// 2.0.0 客户端新增的身份头（X-Loomy-Client / X-Loomy-Kernel / X-Loomy-Device-ID）
// 均为可选：为空即不发送，行为与 1.x 一致。见 docs/CLIENT-2.0-MIGRATION.md。
package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/misakano7545/loomy2api-panel/internal/account"
	"github.com/misakano7545/loomy2api-panel/internal/config"
)

// 真实 /models 响应把「倍率」和「限时免费」都写在展示名里，没有结构化字段：
//
//	"Spark-X2.6-preview(限时免费)(x0.0)" → 限免，倍率 0
//	"DeepSeek V4.1 Flash(x2.0)"          → 倍率 2.0
//	"MiniMax M3 （x4.0）"                → 全角括号，倍率 4.0
//
// 不解析就会让面板倍率列永远是「—」，也看不出哪些模型限免（抓包核对）。
var (
	reModelMult = regexp.MustCompile(`[（(]\s*[xX×]\s*([0-9]+(?:\.[0-9]+)?)\s*[）)]`)
	reModelFree = regexp.MustCompile(`限时免费|限免`)
)

// Client 上游模型网关客户端。
type Client struct {
	BaseURL string
	Version string
	Proxy   string
	Timeout time.Duration

	// WorkspaceBase 2.0 积分/签到服务的根（https://loomy.xunfei.cn），
	// 与模型网关 BaseURL 是两套服务；空则跳过 2.0 侧的额度读取/领取。
	WorkspaceBase string

	// 2.0.0 身份头，空表示不发送。
	ClientIdentity string
	KernelIdentity string
	DeviceIdentity string

	// LegacyHeaders 是否发送 1.x 遗留头（`token` 双写、`loomy-version`）。
	// 2.0.x 原生客户端只发 Authorization: Bearer，且不再发 loomy-version；
	// 默认 false 让请求形状更接近原生，减少与官方流量的差异。显式开启可回退。
	LegacyHeaders bool

	HTTP *http.Client

	// 代理池接线（见 proxy.go）：代理路由、session→账号解析、账号级手填出口。
	proxyMu            sync.RWMutex
	proxyRouter        ProxyRouter
	proxyClients       map[string]*http.Client
	accountResolver    func(session string) string
	accountProxyLookup func(uid string) string
}

// NewClient 构造客户端。
func NewClient(base, version, proxy string, timeout time.Duration) *Client {
	return NewClientWithIdentity(base, version, proxy, timeout, "", "", "")
}

// NewClientWithIdentity 构造带 2.0.0 身份头的客户端；任一项为空即不发送对应头。
func NewClientWithIdentity(base, version, proxy string, timeout time.Duration, client, kernel, device string) *Client {
	transport := &http.Transport{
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
	}
	// 全局出口代理（config.proxy，旧字段）：以前只存字段没接 transport，现在真正生效。
	// 账号级 proxy / 代理池优先级更高（见 proxy.go clientFor）；这是「直连」时的兜底出口。
	if strings.TrimSpace(proxy) != "" {
		if u, err := url.Parse(strings.TrimSpace(proxy)); err == nil && u.Host != "" {
			transport.Proxy = http.ProxyURL(u)
		}
	}
	return &Client{
		BaseURL:        strings.TrimRight(base, "/"),
		Version:        version,
		Proxy:          proxy,
		Timeout:        timeout,
		ClientIdentity: strings.TrimSpace(client),
		KernelIdentity: strings.TrimSpace(kernel),
		DeviceIdentity: strings.TrimSpace(device),
		HTTP: &http.Client{
			Transport: transport,
			// 总时长不设上限：长思考 / 长输出不能被掐断。
			Timeout: 0,
		},
	}
}

// Headers 生成上游请求头。
func (c *Client) Headers(session string, extra map[string]string) http.Header {
	h := http.Header{}
	h.Set("Accept", "application/json")
	h.Set("Content-Type", "application/json")
	h.Set("Authorization", "Bearer "+session)
	// 1.x 遗留头：`token` 双写与 `loomy-version`。2.0.x 原生客户端均不再发送；
	// 默认不发（LegacyHeaders=false），保持与原生的请求形状一致。
	if c.LegacyHeaders {
		h.Set("token", session)
	}
	h.Set("traceparent", "00-"+account.RandomHex(16)+"-"+account.RandomHex(8)+"-01")
	if c.LegacyHeaders && c.Version != "" {
		h.Set("loomy-version", c.Version)
	}
	// 2.0.0 身份头：只在配置了值时发送，空值等于 1.x 行为。
	if c.ClientIdentity != "" {
		h.Set("X-Loomy-Client", c.ClientIdentity)
	}
	if c.KernelIdentity != "" {
		h.Set("X-Loomy-Kernel", c.KernelIdentity)
	}
	if c.DeviceIdentity != "" {
		h.Set("X-Loomy-Device-ID", c.DeviceIdentity)
	}
	for k, v := range extra {
		if v != "" {
			h.Set(k, v)
		}
	}
	return h
}

// needsLegacyToken 0.9 时代端点（points/*、onboarding/*、/models）上游只认 `token` 头；
// 2.0 端点（chat/completions、desktop/models、workspace/*）只认 Authorization: Bearer。
func needsLegacyToken(suffix string) bool {
	s := strings.TrimLeft(suffix, "/")
	switch {
	case strings.HasPrefix(s, "points/"), strings.HasPrefix(s, "onboarding/"):
		return true
	case s == "models" || strings.HasPrefix(s, "models?"):
		return true
	}
	return false
}

// Response 一次上游响应的封装。
type Response struct {
	Status int
	Header http.Header
	Body   io.ReadCloser
}

// JSON 读取完整响应体。
func (r *Response) JSON() (map[string]any, error) {
	defer r.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("上游响应不是 JSON（HTTP %d）: %s", r.Status, truncate(string(raw), 200))
	}
	return out, nil
}

// BodyText 读取完整响应体为字符串。
func (r *Response) BodyText() string {
	defer r.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	return string(raw)
}

// Do 发一次上游请求。
func (c *Client) Do(ctx context.Context, method, suffix, session string, payload any, extra map[string]string) (*Response, error) {
	var body io.Reader
	if payload != nil {
		buf, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		body = strings.NewReader(string(buf))
	}
	url := c.BaseURL + "/" + strings.TrimLeft(suffix, "/")
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, err
	}
	req.Header = c.Headers(session, extra)
	// 0.9 时代的 points/* / onboarding/* / models 端点只认 `token` 头（只发 Authorization: Bearer
	// 会回 100002 缺少 token）；2.0 端点（chat/completions、desktop/models、workspace/*）
	// 只认 Bearer，保持不发 token 以贴近原生 2.0 请求形状。
	if session != "" && needsLegacyToken(suffix) && req.Header.Get("token") == "" {
		req.Header.Set("token", session)
	}

	client, lease := c.clientFor(session)
	if client == nil {
		return nil, ErrNoProxyExit
	}
	recordProxyAddr(ctx, lease.Addr())
	resp, err := client.Do(req)
	if err != nil {
		lease.Release()
		c.recordExit(lease.Addr(), 0, err)
		return nil, err
	}
	// 先不改记账：200+业务错误信封会被下面改判，改判后的最终状态才是真实的。
	// 上游把业务错误（如登录态失效）塞进 200 的 body 里，状态码仍是 200。
	// 流式响应不能预读，其余预读整包后按错误信封改判状态码，交给调用方的
	// 状态码分类逻辑处理，避免错误被当成成功放行。
	if resp.StatusCode == http.StatusOK && !strings.Contains(resp.Header.Get("Content-Type"), "event-stream") {
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
		_ = resp.Body.Close()
		lease.Release()
		if readErr != nil {
			// 读响应体失败：出口可能在传输中断了，按传输错误记一笔。
			c.recordExit(lease.Addr(), 0, readErr)
			return nil, readErr
		}
		status := resp.StatusCode
		if errEnvelope(raw) {
			status = http.StatusBadGateway
		}
		c.recordExit(lease.Addr(), status, nil)
		return &Response{Status: status, Header: resp.Header, Body: io.NopCloser(bytes.NewReader(raw))}, nil
	}
	c.recordExit(lease.Addr(), resp.StatusCode, nil)
	// 流式/非 200：body 读完或 Close 时归还槽位（调用方各路径都会 Close）。
	if lease != nil {
		resp.Body = &releaseBody{ReadCloser: resp.Body, lease: lease}
	}
	return &Response{Status: resp.StatusCode, Header: resp.Header, Body: resp.Body}, nil
}

const maxBodyBytes = 32 << 20

// errEnvelope 判定「HTTP 200 + 业务错误」响应：顶层有非零 code、且没有正常
// 响应的数据键（choices/output/object）。错误信封自己也带 data:{}，故不排除 data。
//
// 成功码必须按上游真实取值判断：至少有两种形态（抓包核对 2026-10-21）
//   - 模型网关 /points/*：code = "000000"（"成功"）
//   - 部分端点：code = 0 / 200 / "success" / "ok"
//
// 早期只认 "0" 和 "200"，导致所有 code="000000" 的成功响应被误判成
// 业务错误、状态码被改判 502，额度刷新与积分查询整条链路永久失败。
func errEnvelope(raw []byte) bool {
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil {
		return false
	}
	for _, k := range []string{"choices", "output", "object"} {
		if _, ok := obj[k]; ok {
			return false
		}
	}
	code, ok := obj["code"]
	if !ok {
		return false
	}
	s := strings.TrimSpace(fmt.Sprint(code))
	// 去掉前导零后判零，"000000" / "0" / 0 都算成功。
	trimmed := strings.TrimLeft(s, "0")
	switch {
	case trimmed == "": // "0" / "000000"
		return false
	case trimmed == "200": // "200"
		return false
	case s == "success", s == "ok": // 文本成功码
		return false
	case strings.EqualFold(s, "success"), strings.EqualFold(s, "ok"):
		return false
	}
	return true
}

// GetJSON 便捷：GET 并解析 JSON。
func (c *Client) GetJSON(ctx context.Context, suffix, session string) (map[string]any, int, error) {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout)
	defer cancel()
	resp, err := c.Do(ctx, http.MethodGet, suffix, session, nil, nil)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, resp.Status, err
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return map[string]any{"_raw": string(raw)}, resp.Status, nil
	}
	return out, resp.Status, nil
}

// PostJSON 便捷：POST 并解析 JSON（状态码非 2xx 也解析，交给调用方分类）。
func (c *Client) PostJSON(ctx context.Context, suffix, session string, payload any, extra map[string]string) (map[string]any, int, error) {
	resp, err := c.Do(ctx, http.MethodPost, suffix, session, payload, extra)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, resp.Status, err
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return map[string]any{"_raw": string(raw)}, resp.Status, nil
	}
	return out, resp.Status, nil
}

// ------------------------------------------------------------------ 端点

// Models 拉取模型目录。
//
// 2.0.0 桌面客户端改用 GET /desktop/models（见 docs/CLIENT-2.0-MIGRATION.md），
// 旧 /models 仍然在线（2026-12-12 探针两者均为 200）。这里先打新端点，非 200
// 或结构不符时回退旧端点，保证任一上游版本下都能拿到目录。
func (c *Client) Models(ctx context.Context, session string) ([]config.Model, error) {
	out, status, ok := c.modelsFrom(ctx, "desktop/models", session)
	if ok {
		log.Printf("[models] 来源 /desktop/models（2.0.0）")
		return out, nil
	}
	oldOut, oldStatus, oldOK := c.modelsFrom(ctx, "models", session)
	if oldOK {
		log.Printf("[models] /desktop/models 不可用（HTTP %d），回退 /models", status)
		return oldOut, nil
	}
	return nil, fmt.Errorf("/desktop/models HTTP %d；/models HTTP %d", status, oldStatus)
}

// modelsFrom 请求单个模型目录端点；返回 ok=false 表示应回退。
func (c *Client) modelsFrom(ctx context.Context, suffix, session string) ([]config.Model, int, bool) {
	resp, err := c.Do(ctx, http.MethodGet, suffix, session, nil, nil)
	if err != nil {
		return nil, 0, false
	}
	obj, err := resp.JSON()
	if err != nil {
		return nil, resp.Status, false
	}
	if resp.Status != 200 {
		return nil, resp.Status, false
	}
	list, _ := obj["data"].([]any)
	if list == nil {
		list, _ = obj["models"].([]any)
	}
	out := make([]config.Model, 0, len(list))
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		model := config.Model{
			ID:               str(m["id"]),
			Name:             str(m["name"]),
			Multiplier:       num(m["multiplier"]),
			ContextLength:    int(num(m["context_length"])),
			MaxOutput:        int(num(m["max_output_tokens"])),
			Type:             str(m["type"]),
			Protocol:         str(m["protocol"]),
			IsDefault:        boolOf(m["is_default_model"]),
			DefaultReasoning: str(m["default_reasoning_effort"]),
		}
		// 倍率/限免没有结构化字段，只能从展示名解析（见 reModelMult 注释）。
		if mm := reModelMult.FindStringSubmatch(model.Name); mm != nil {
			if f, err := strconv.ParseFloat(mm[1], 64); err == nil {
				model.Multiplier = f
			}
			model.IsFree = model.Multiplier == 0
		}
		if reModelFree.MatchString(model.Name) {
			model.IsFree = true
		}
		if caps, ok := m["capabilities"].(map[string]any); ok {
			for k, v := range caps {
				if b, _ := v.(bool); b {
					model.Capabilities = append(model.Capabilities, k)
				}
			}
		}
		if efforts, ok := m["reasoning_efforts"].([]any); ok {
			for _, e := range efforts {
				model.ReasoningTiers = append(model.ReasoningTiers, str(e))
			}
		}
		if model.ID != "" {
			out = append(out, model)
		}
	}
	// 两个端点都回 {"object":"list","data":[...]}；目录为空视为响应不符，触发回退。
	return out, resp.Status, len(out) > 0
}

// Quota 额度快照。字段全部来自上游真实响应，不做本地推算：
//
//	GET  points/records                → balance / dailyBalance / availableBalance
//	POST points/first-login            → permanentBalance / dailyQuota / dailyConsumed / dailyCycleDate
//	GET  {workspace}/auth/points-summary → permanent / daily / dailyCheckIn（权威）
//	POST {workspace}/points/daily-check-in → 领当日每日积分（Quota 内自动，幂等）
//
// 每日额度以 2.0 points-summary 为准：0.9 的 dailyBalance 未领 2.0 时也报 5000，
// 不能用来判断「今天有没有每日可用」。2.0 不可用时回退 0.9 读数并置 Workspace=false。
// 扣费时先扣每日赠送，再扣普通长期积分（permanentBalance）。
type Quota struct {
	Balance     *int64 // 普通长期积分余额（2.0 permanent，= 0.9 balance）
	Daily       *int64 // 每日赠送剩余（2.0 daily；2.0 不可用时回退 0.9 dailyBalance）
	Available   *int64 // 可用总额（2.0：permanent + daily）
	Permanent   *int64 // 长期积分（2.0 permanent / 0.9 first-login.permanentBalance）
	DailyQuota  *int64 // 每日赠送上限，通常 5000（2.0 dailyCheckIn.amount / 0.9 first-login.dailyQuota）
	DailyUsed   *int64 // 当日已消耗（dailyQuota − daily）
	CycleDate   string // 每日额度所属日期，形如 2026-12-16（2.0 dailyCheckIn.businessDate）
	RefreshedAt int64  // 快照取得时间（unix 秒）
	// Invitations 这个号**自己的**邀请码（first-login.invitationCodes）。
	// 每号一个，带 usedCount/maxUses；只有 first-login 会下发，records 不给。
	Invitations []InviteCode
	// Workspace 本次额度是否已用 2.0 points-summary 的权威口径覆盖
	// （daily=2.0 daily、balance=permanent、available=permanent+daily）。
	// false = 2.0 侧不可用，回退 0.9 读数。
	Workspace bool
	// DailyClaimError 本次 Quota 顺手领取 2.0 每日积分时上游返回的错误
	// （例如 403 FREE_REWARD_REJECTED）。非空 = 今天没领到，不是「已领过」。
	// 此时 daily 仍是 2.0 的权威读数（0），不能退回 0.9 的假 5000。
	DailyClaimError string
}

// available 取可用总额；上游没给 availableBalance 时按 balance+daily 估。
func (q *Quota) available() *int64 {
	if q == nil {
		return nil
	}
	if q.Available != nil {
		return q.Available
	}
	if q.Balance == nil && q.Daily == nil {
		return nil
	}
	var sum int64
	if q.Balance != nil {
		sum += *q.Balance
	}
	if q.Daily != nil {
		sum += *q.Daily
	}
	return &sum
}

// dailyRemaining 每日赠送剩余：优先用上游 dailyBalance，
// 否则用 dailyQuota - dailyConsumed 推算（不会小于 0）。
func (q *Quota) dailyRemaining() *int64 {
	if q == nil {
		return nil
	}
	if q.Daily != nil {
		return q.Daily
	}
	if q.DailyQuota == nil {
		return nil
	}
	used := int64(0)
	if q.DailyUsed != nil {
		used = *q.DailyUsed
	}
	left := *q.DailyQuota - used
	if left < 0 {
		left = 0
	}
	return &left
}

// ProbeSession 一次最便宜的凭证探活：只读 /points/records 第一页，返回状态码与
// （截断的）响应体，交由调用方用 pool.Classify 判定。
//
// 用途是「登录态存疑」复核：账号因 401 出池后，需要在不消耗积分、不产生副作用的
// 前提下确认凭证到底死没死。传输层失败返回 0 —— 那表示「没拿到结论」，不是判死依据。
func (c *Client) ProbeSession(ctx context.Context, session string) (int, string) {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout)
	defer cancel()
	resp, err := c.Do(ctx, http.MethodGet, "points/records?record_type=all&pageNo=1&pageSize=1", session, nil, nil)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
	return resp.Status, string(raw)
}

// InviteCode 一个邀请码（上游 first-login 的 invitationCodes 元素）。
//
// 字段名对齐上游 JSON，面板可以直接把它塞进响应体。
type InviteCode struct {
	Code   string `json:"inviteCode"`
	Status string `json:"status"` // active 等
	Used   int64  `json:"usedCount"`
	Max    int64  `json:"maxUses"` // 上游每号上限 20
}

// parseInviteCodes 从 first-login 的 data 里取邀请码列表。
func parseInviteCodes(data map[string]any) []InviteCode {
	list, _ := data["invitationCodes"].([]any)
	out := make([]InviteCode, 0, len(list))
	for _, it := range list {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		out = append(out, InviteCode{
			Code:   str(m["inviteCode"]),
			Status: str(m["status"]),
			Used:   int64(num(m["usedCount"])),
			Max:    int64(num(m["maxUses"])),
		})
	}
	return out
}

// Activation 激活（邀请）状态：GET /points/activation。
//
// 实测响应：{"code":"000000","data":{"activated":true,"appliedInvitationCode":"4FQAYF"}}。
// 绑定是一次性的，所以 activated=true 之后再用别的码绑也不会有收益。
type Activation struct {
	Activated bool   `json:"activated"`
	Applied   string `json:"appliedInvitationCode"`
}

// Activation 查询激活状态（只读）。返回 ErrNoSession 之外的错误时调用方按网络问题处理。
func (c *Client) Activation(ctx context.Context, session string) (*Activation, error) {
	obj, status, err := c.GetJSON(ctx, "points/activation", session)
	if err != nil {
		return nil, err
	}
	if status != 200 {
		return nil, fmt.Errorf("/points/activation HTTP %d", status)
	}
	data := mapOfAny(obj["data"])
	if data == nil {
		data = obj
	}
	return &Activation{
		Activated: boolOf(data["activated"]),
		Applied:   str(data["appliedInvitationCode"]),
	}, nil
}

// BindInvite 绑定邀请码：POST /points/activation body={inviteCode, deviceId?}。
//
// 客户端语义（Python 版注释 + 客户端 JS 一致）：带校园设备号时会一并上报。
// **一次性、不可逆** —— 已激活的号再绑不会有收益，调用方必须先确认激活状态。
func (c *Client) BindInvite(ctx context.Context, session, inviteCode, deviceID string) (map[string]any, error) {
	body := map[string]any{"inviteCode": strings.TrimSpace(inviteCode)}
	if d := strings.TrimSpace(deviceID); d != "" {
		body["deviceId"] = d
	}
	obj, status, err := c.PostJSON(ctx, "points/activation", session, body, nil)
	if err != nil {
		return nil, err
	}
	if status != 200 {
		return nil, fmt.Errorf("/points/activation HTTP %d", status)
	}
	return obj, nil
}

// Redeem 兑换积分码：POST /points/redemption-codes/redeem body={code}。
func (c *Client) Redeem(ctx context.Context, session, code string) (map[string]any, error) {
	obj, status, err := c.PostJSON(ctx, "points/redemption-codes/redeem", session,
		map[string]any{"code": strings.TrimSpace(code)}, nil)
	if err != nil {
		return nil, err
	}
	if status != 200 {
		return nil, fmt.Errorf("/points/redemption-codes/redeem HTTP %d", status)
	}
	return obj, nil
}

// Quota 查询积分余额。上游只认 camelCase 的 pageSize（下划线会被静默忽略）。
//
// 三个来源依次打：
//  1. 0.9 records 给余额（balance / dailyBalance / availableBalance）；
//  2. 0.9 first-login 给每日额度口径与邀请码（幂等，已领过回 alreadyProcessed=true）；
//  3. 2.0 points-summary（权威每日口径）：必要时自动 daily-check-in 领取，覆盖 daily。
//
// 2.0 不可用时保留 0.9 读数并置 Workspace=false，由上层降级判断。
func (c *Client) Quota(ctx context.Context, session string) (*Quota, error) {
	q := &Quota{}
	// 该端点上游只挂 GET，POST 会直接 404（额度刷新曾因此永久失败）。
	suffix := "points/records?record_type=all&pageNo=1&pageSize=1"
	obj, status, err := c.GetJSON(ctx, suffix, session)
	if err != nil {
		return nil, err
	}
	if status != 200 {
		return nil, fmt.Errorf("/points/records HTTP %d", status)
	}
	if data, _ := obj["data"].(map[string]any); data != nil {
		q.Balance = ptrI64(data["balance"])
		q.Daily = ptrI64(data["dailyBalance"])
		q.Available = ptrI64(data["availableBalance"])
	}

	// 每日额度明细。失败不致命：余额已经拿到，面板退化成只显示余额。
	if fl, err := c.FirstLogin(ctx, session); err == nil {
		// FirstLogin 返回的是完整信封，字段在 data 里。
		data := mapOfAny(fl["data"])
		if data == nil {
			data = fl
		}
		q.Permanent = ptrI64(data["permanentBalance"])
		q.DailyQuota = ptrI64(data["dailyQuota"])
		q.Invitations = parseInviteCodes(data)
		q.DailyUsed = ptrI64(data["dailyConsumed"])
		q.CycleDate = str(data["dailyCycleDate"])
		if q.Balance == nil {
			q.Balance = ptrI64(data["permanentBalance"])
		}
		if q.Daily == nil {
			q.Daily = ptrI64(data["dailyBalance"])
		}
		if q.Available == nil {
			q.Available = ptrI64(data["currentBalance"])
		}
	}

	// ── 2.0 每日积分口径（权威） ──────────────────────────────────────
	//
	// 0.9 的 points/records.dailyBalance 是「登录即给满」的旧视图，它不看 2.0
	// 的领取状态：2.0 侧 daily 还停在 0 时，它照样报 5000。gateway 按那个数
	// 放流量，上游却按 2.0 的 daily 扣费 → 静默烧永久积分。
	//
	// 所以这里必须问 2.0：
	//   1) GET points-summary → daily / permanent / dailyCheckIn
	//   2) dailyCheckIn.status == "available" → POST daily-check-in 领取（幂等）
	//   3) 用 2.0 的 daily 覆盖 q.Daily（今日真正可用的每日额度）
	//      q.Balance 用 permanent（两边同值，取 2.0 更权威）
	//
	// 2.0 失败不致命：回退 0.9 读数，但会在 DailySource 上标明，供上层降级判断。
	//
	// 注意：只要 points-summary 读到了（ws != nil）就采用它的权威口径——即使
	// daily-check-in 被拒（403 FREE_REWARD_REJECTED），daily=0 仍是真值，不能
	// 退回 0.9 的假 5000。但领取失败必须记进 DailyClaimError，不能当成功。
	if ws, _, werr := c.ensureWorkspaceDaily(ctx, session); ws != nil {
		if ws.CheckIn.BusinessDate != "" {
			q.CycleDate = ws.CheckIn.BusinessDate
		}
		q.Daily = &ws.Daily
		q.Balance = &ws.Permanent
		if ws.CheckIn.Amount > 0 && q.DailyQuota == nil {
			amount := ws.CheckIn.Amount
			q.DailyQuota = &amount
		}
		avail := ws.Permanent + ws.Daily
		q.Available = &avail
		q.Workspace = true
		if werr != nil {
			q.DailyClaimError = werr.Error()
		}
	}
	q.RefreshedAt = time.Now().Unix()
	return q, nil
}

// ensureWorkspaceDaily 读 2.0 当日额度；若今日签到状态是 available 则代领。
//
// 这是「每日积分真的到账」的唯一正确方式：0.9 的 first-login 只刷新 0.9 侧
// 视图，不会让 2.0 的 daily 从 0 变 5000。幂等：已 claimed 不会再给分。
//
// 返回值：ws 是 points-summary 的权威读数（读不到为 nil）；claimed 表示本次
// 真正把 available 领成了 claimed；err 非空表示**领取失败**（如 403
// FREE_REWARD_REJECTED）——调用方必须把它当失败处理，不能当成「已领过」。
// 读 summary 失败时 ws 为 nil、err 非空（走 0.9 降级）。
func (c *Client) ensureWorkspaceDaily(ctx context.Context, session string) (*WorkspacePoints, bool, error) {
	if strings.TrimSpace(c.WorkspaceBase) == "" {
		return nil, false, fmt.Errorf("workspace base 未配置")
	}
	ws, err := c.WorkspaceSummary(ctx, session)
	if err != nil {
		return nil, false, err
	}
	claimed := false
	if ws.CheckIn.Status == "available" && ws.CheckIn.BusinessDate != "" {
		if _, derr := c.DailyCheckIn(ctx, session, ws.CheckIn.BusinessDate); derr != nil {
			// 领取被拒（403 FREE_REWARD_REJECTED 等）：把错误原样回传，上层
			// 据此记录「签到失败」，不能当成「本周期已领过」。
			return ws, false, derr
		}
		claimed = true
		// 领取成功后重读，拿到真正的 daily（≈5000）
		if ws2, err2 := c.WorkspaceSummary(ctx, session); err2 == nil {
			ws = ws2
		}
	}
	return ws, claimed, nil
}

// Points 查询积分流水汇总（面板额度页）。
func (c *Client) Points(ctx context.Context, session string, pages int) (map[string]any, error) {
	if pages < 1 {
		pages = 5
	}
	var records []map[string]any
	var first map[string]any
	seen := map[string]bool{}
	var debits, credits int64
	for p := 1; p <= pages; p++ {
		suffix := fmt.Sprintf("points/records?record_type=all&pageNo=%d&pageSize=100", p)
		obj, status, err := c.GetJSON(ctx, suffix, session)
		if err != nil {
			return nil, err
		}
		if status != 200 {
			return nil, fmt.Errorf("/points/records HTTP %d", status)
		}
		data, _ := obj["data"].(map[string]any)
		if data == nil {
			break
		}
		if p == 1 {
			first = data
		}
		list, _ := data["list"].([]any)
		if list == nil {
			list, _ = data["records"].([]any)
		}
		for _, item := range list {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			key := str(m["ledgerId"])
			if key == "" {
				key = str(m["createdAt"]) + str(m["modelName"]) + str(m["pointsActual"])
			}
			if seen[key] {
				continue
			}
			seen[key] = true
			dir := str(m["direction"])
			pts := int64(num(m["pointsActual"]))
			switch dir {
			case "debit":
				debits += pts
			case "credit":
				credits += pts
			}
			records = append(records, map[string]any{
				"direction":     dir,
				"source":        str(m["consumeSource"]),
				"model":         str(m["modelName"]),
				"points":        pts,
				"balance_after": m["balanceAfter"],
				"time":          str(m["createdAt"]),
				"desc":          truncate(str(m["description"]), 80),
			})
		}
		if len(list) < 100 {
			break
		}
	}
	if first == nil {
		first = map[string]any{}
	}
	out := map[string]any{
		"balance":       first["balance"],
		"daily_balance": first["dailyBalance"],
		"available":     first["availableBalance"],
		"records":       records,
		"debits":        debits,
		"credits":       credits,
		"pages":         pages,
	}
	// dailyQuota / dailyConsumed 不在 points/records 响应里，只有 first-login 提供。
	// 这里只调 first-login（不调 Quota，否则会重复请求一轮 records）。
	if fl, err := c.FirstLogin(ctx, session); err == nil {
		data := mapOfAny(fl["data"])
		if data == nil {
			data = fl
		}
		if v := ptrI64(data["dailyQuota"]); v != nil {
			out["daily_quota"] = *v
		}
		if v := ptrI64(data["dailyConsumed"]); v != nil {
			out["daily_consumed"] = *v
		}
		if v := ptrI64(data["permanentBalance"]); v != nil {
			out["permanent"] = *v
		}
		out["daily_cycle_date"] = str(data["dailyCycleDate"])
	}
	return out, nil
}

// FirstLogin 触发每日首次登录奖励（幂等：已领过返回 alreadyProcessed）。
func (c *Client) FirstLogin(ctx context.Context, session string) (map[string]any, error) {
	return c.FirstLoginWith(ctx, session, "", "")
}

// FirstLoginWith 同上，但可以带上邀请码 —— **新号首登即归因**的唯一时机。
//
// 客户端语义：带 inviteCode 时**必须**同时带 deviceId（校园风控设备号），
// 两者成对出现；响应里会多出 registerReward / inviteeReward / inviterReward。
// 对已激活的号再带码没有收益（激活一次性），所以只该用于新号。
func (c *Client) FirstLoginWith(ctx context.Context, session, inviteCode, deviceID string) (map[string]any, error) {
	body := map[string]any{}
	if code := strings.TrimSpace(inviteCode); code != "" {
		body["inviteCode"] = code
		if d := strings.TrimSpace(deviceID); d != "" {
			body["deviceId"] = d
		}
	}
	obj, status, err := c.PostJSON(ctx, "points/first-login", session, body, nil)
	if err != nil {
		return nil, err
	}
	if status != 200 {
		return nil, fmt.Errorf("/points/first-login HTTP %d", status)
	}
	return obj, nil
}

// CheckinResult 一次「签到/领取每日积分」的结构化结果（抓包核对过的字段）。
type CheckinResult struct {
	AlreadyProcessed bool         // 本周期已领过（重复调用不会重复给分）
	DailyGranted     bool         // 本次调用真正替号领到了 2.0 当日每日积分（status available→claimed）
	DailyClaimError  string       // 2.0 daily-check-in 领取失败的原因（如 403 FREE_REWARD_REJECTED）；非空 = 今天没领到
	Workspace        bool         // 额度已用 2.0 points-summary 权威口径覆盖（daily/permanent/current）
	CurrentBalance   int64        // 当前可用总额
	PermanentBalance int64        // 普通长期积分
	DailyBalance     int64        // 每日赠送剩余
	DailyQuota       int64        // 每日赠送上限（登录后自动刷新为 5000）
	DailyConsumed    int64        // 当日已消耗
	CycleDate        string       // 每日额度所属日期
	Invitations      []InviteCode // 邀请码列表（inviteCode/usedCount/maxUses/status）
	Quota            *Quota       // 可直接喂给 pool.Account.SetQuota 的快照
}

// Checkin 模拟客户端每日登录领积分：打的正是官方客户端每次启动都会调的
// POST /points/first-login（幂等）。口径（官方说明）：
//   - 每日赠送积分在每日登录后自动刷新为 5000；
//   - 消耗顺序：活动/兑换码积分 → 普通长期积分（上游侧执行，网关只镜像展示）。
func (c *Client) Checkin(ctx context.Context, session string) (*CheckinResult, error) {
	return c.checkin(ctx, session, "", "")
}

// CheckinWithInvite 同上，但首登时带上邀请码（新号归因用）。
func (c *Client) CheckinWithInvite(ctx context.Context, session, inviteCode, deviceID string) (*CheckinResult, error) {
	return c.checkin(ctx, session, inviteCode, deviceID)
}

func (c *Client) checkin(ctx context.Context, session, inviteCode, deviceID string) (*CheckinResult, error) {
	obj, err := c.FirstLoginWith(ctx, session, inviteCode, deviceID)
	if err != nil {
		return nil, err
	}
	data := mapOfAny(obj["data"])
	if data == nil {
		data = obj
	}
	res := &CheckinResult{
		AlreadyProcessed: boolOf(data["alreadyProcessed"]),
		CurrentBalance:   int64(num(data["currentBalance"])),
		PermanentBalance: int64(num(data["permanentBalance"])),
		DailyBalance:     int64(num(data["dailyBalance"])),
		DailyQuota:       int64(num(data["dailyQuota"])),
		DailyConsumed:    int64(num(data["dailyConsumed"])),
		CycleDate:        str(data["dailyCycleDate"]),
	}
	res.Invitations = parseInviteCodes(data)
	// first-login 自带全部额度口径，直接构造快照（不必再打 records）。
	res.Quota = &Quota{
		Balance:     ptrI64(data["permanentBalance"]),
		Daily:       ptrI64(data["dailyBalance"]),
		Available:   ptrI64(data["currentBalance"]),
		Permanent:   ptrI64(data["permanentBalance"]),
		DailyQuota:  ptrI64(data["dailyQuota"]),
		DailyUsed:   ptrI64(data["dailyConsumed"]),
		CycleDate:   res.CycleDate,
		RefreshedAt: time.Now().Unix(),
		Invitations: res.Invitations,
	}
	// 2.0 每日积分才是权威：0.9 的 first-login 不会让 2.0 的 daily 从 0 变 5000。
	// 这里顺手调 2.0 points-summary + daily-check-in（幂等），把结果覆盖进来。
	// 只要 summary 读到了（ws != nil）就采用 2.0 口径；领取失败（403）记进
	// DailyClaimError，不能当成「本周期已领过」。
	if ws, claimed, werr := c.ensureWorkspaceDaily(ctx, session); ws != nil {
		res.Workspace = true
		res.DailyGranted = claimed
		if werr != nil {
			res.DailyClaimError = werr.Error()
		}
		if ws.CheckIn.BusinessDate != "" {
			res.CycleDate = ws.CheckIn.BusinessDate
		}
		res.DailyBalance = ws.Daily
		res.PermanentBalance = ws.Permanent
		res.CurrentBalance = ws.Permanent + ws.Daily
		if ws.CheckIn.Amount > 0 {
			res.DailyQuota = ws.CheckIn.Amount
		}
		res.DailyConsumed = res.DailyQuota - ws.Daily
		if res.DailyConsumed < 0 {
			res.DailyConsumed = 0
		}
		res.Quota.Daily = &ws.Daily
		res.Quota.Balance = &ws.Permanent
		res.Quota.Permanent = &ws.Permanent
		avail := ws.Permanent + ws.Daily
		res.Quota.Available = &avail
		res.Quota.DailyQuota = &res.DailyQuota
		res.Quota.DailyUsed = &res.DailyConsumed
		res.Quota.CycleDate = res.CycleDate
		res.Quota.Workspace = true
		res.Quota.DailyClaimError = res.DailyClaimError
	}
	return res, nil
}

// ---------------------------------------------------------------- 新手任务

// OnboardingPoints 新手任务 key → 积分（合计 10000）。
//
// 来源：Loomy 客户端内置的 TASK_POINTS 表（8 项之和 = 10000）。服务端响应里的
// earned 是**累计已领**、不是本次增量，且官方客户端自己也按本地表现算，
// 所以这里一律按表计分，不采信响应体的数字（只采信 alreadyCompleted 判幂等）。
var OnboardingPoints = map[string]int64{
	"first_message":    500,
	"pick_skill":       1000,
	"generate_ppt":     1500,
	"set_schedule":     1000,
	"install_skill":    1500,
	"configure_remote": 1000,
	"create_soul":      1500,
	"share_soul":       2000,
}

// OnboardingTitles 任务 key 的中文标题（面板展示用）。
var OnboardingTitles = map[string]string{
	"first_message":    "发送你的第一条消息",
	"pick_skill":       "试试选择一个技能",
	"generate_ppt":     "生成第一份 PPT",
	"set_schedule":     "设置定时任务",
	"install_skill":    "在技能广场安装一个技能",
	"configure_remote": "配置远程控制",
	"create_soul":      "创建你的第一个搭子",
	"share_soul":       "把搭子分享给朋友",
}

// OnboardingTotal 全部新手任务积分合计。
const OnboardingTotal int64 = 10000

// OnboardingTasks GET /onboarding/tasks：8 个任务的完成状态。
//
// 返回的 tasks 已按本地表归一（缺的补 false、服务端多给的忽略），earned 按本地
// 表现算 —— 这样面板与「本次领了多少」永远自洽。
func (c *Client) OnboardingTasks(ctx context.Context, session string) (map[string]bool, int64, error) {
	obj, status, err := c.GetJSON(ctx, "onboarding/tasks", session)
	if err != nil {
		return nil, 0, err
	}
	if status != 200 {
		return nil, 0, fmt.Errorf("/onboarding/tasks HTTP %d", status)
	}
	data := mapOfAny(obj["data"])
	if data == nil {
		data = obj
	}
	raw, _ := data["tasks"].(map[string]any)
	tasks := make(map[string]bool, len(OnboardingPoints))
	var earned int64
	for key := range OnboardingPoints {
		done := false
		if raw != nil {
			done = boolOf(raw[key])
		}
		tasks[key] = done
		if done {
			earned += OnboardingPoints[key]
		}
	}
	return tasks, earned, nil
}

// OnboardingComplete POST /onboarding/tasks/complete，body 只有 {"key":...}。
//
// 服务端**不校验前置行为**（实测：不真的发对话/生成 PPT 也能拿满 10000），
// 且幂等判据是响应体的 alreadyCompleted —— 不是 HTTP 码、不是信封里的 code。
// 返回 already=true 表示此前已完成（本次没加分）。
func (c *Client) OnboardingComplete(ctx context.Context, session, key string) (already bool, balance int64, err error) {
	obj, status, err := c.PostJSON(ctx, "onboarding/tasks/complete", session,
		map[string]any{"key": key}, nil)
	if err != nil {
		return false, 0, err
	}
	if status != 200 {
		return false, 0, fmt.Errorf("/onboarding/tasks/complete HTTP %d", status)
	}
	data := mapOfAny(obj["data"])
	if data == nil {
		data = obj
	}
	return boolOf(data["alreadyCompleted"]), int64(num(data["balance"])), nil
}

// ClaimOnboarding 领完所有未完成的新手任务，返回本次新领的任务与积分。
//
// 先 GET 一次状态，只对未完成的 key 发 complete —— 已完成的重复 POST 虽然幂等，
// 但每次 8 个请求没必要（这个方法会被签到链路定期调到）。
func (c *Client) ClaimOnboarding(ctx context.Context, session string) (claimed []string, points int64, err error) {
	tasks, _, err := c.OnboardingTasks(ctx, session)
	if err != nil {
		return nil, 0, err
	}
	for key, done := range tasks {
		if done {
			continue
		}
		already, _, cerr := c.OnboardingComplete(ctx, session, key)
		if cerr != nil {
			// 单个任务失败不放弃其余：8 个任务各自独立结算。
			continue
		}
		if already {
			continue
		}
		claimed = append(claimed, key)
		points += OnboardingPoints[key]
	}
	sort.Strings(claimed)
	return claimed, points, nil
}

// Search 内置联网检索（腾讯搜索通道）。
func (c *Client) Search(ctx context.Context, session string, payload map[string]any) (map[string]any, int, error) {
	return c.PostJSON(ctx, "search/tencent", session, payload, nil)
}

// ---------------------------------------------------------------- helpers

func str(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		if t == float64(int64(t)) {
			return fmt.Sprintf("%d", int64(t))
		}
		return fmt.Sprintf("%v", t)
	case json.Number:
		return t.String()
	}
	return ""
}

func num(v any) float64 {
	switch t := v.(type) {
	case float64:
		return t
	case int64:
		return float64(t)
	case int:
		return float64(t)
	case string:
		var f float64
		_, _ = fmt.Sscanf(t, "%f", &f)
		return f
	case json.Number:
		f, _ := t.Float64()
		return f
	}
	return 0
}

func ptrI64(v any) *int64 {
	if v == nil {
		return nil
	}
	n := int64(num(v))
	return &n
}

// boolOf 宽松取布尔（兼容 JSON true/false 与 "true" 字符串）。
func boolOf(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		return t == "true" || t == "1"
	}
	return false
}

// mapOfAny 安全取嵌套对象（缺失或类型不符返回 nil）。
func mapOfAny(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func truncate(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// ------------------------------------------------------------------ 2.0 积分/签到
//
// 2.0 桌面客户端把「每日积分」拆成两步：
//   GET  {ws}/api/workspace/auth/points-summary   读永久/每日/签到状态
//   POST {ws}/api/workspace/points/daily-check-in  按 businessDate 领取当天 5000
//
// 与 0.9 的 points/records(dailyBalance) + points/first-login 是**同一份每日
// 额度**的两套视图（实测：2.0 领完后 legacy dailyBalance 立刻同步）。但只有
// 2.0 的 daily-check-in 能把 daily 从 0 变 5000；gateway 之前只打 first-login，
// 2.0 侧 daily 一直停在 0，请求就静默改扣永久积分（上游不报错、照常 200）。

// WorkspaceDailyCheckIn 2.0 签到状态。
type WorkspaceDailyCheckIn struct {
	Status       string // available | claimed | inactive
	Amount       int64
	BusinessDate string
	ResetsAt     string
}

// WorkspacePoints 2.0 points-summary 的 data。
type WorkspacePoints struct {
	Permanent int64
	Daily     int64
	CheckIn   WorkspaceDailyCheckIn
}

func wsURL(base, path string) string {
	return strings.TrimRight(base, "/") + "/api/workspace/" + strings.TrimLeft(path, "/")
}

// WorkspaceSummary 读 2.0 auth/points-summary（返回 data 里的结构化字段）。
func (c *Client) WorkspaceSummary(ctx context.Context, session string) (*WorkspacePoints, error) {
	if strings.TrimSpace(c.WorkspaceBase) == "" {
		return nil, fmt.Errorf("workspace base 未配置")
	}
	ctx, cancel := context.WithTimeout(ctx, c.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, wsURL(c.WorkspaceBase, "auth/points-summary"), nil)
	if err != nil {
		return nil, err
	}
	req.Header = c.Headers(session, nil)
	client, lease := c.clientFor(session)
	if client == nil {
		return nil, ErrNoProxyExit
	}
	resp, err := client.Do(req)
	if err != nil {
		lease.Release()
		c.recordExit(lease.Addr(), 0, err)
		return nil, err
	}
	defer lease.Release()
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		c.recordExit(lease.Addr(), resp.StatusCode, nil)
		return nil, fmt.Errorf("/auth/points-summary HTTP %d", resp.StatusCode)
	}
	var env struct {
		Success bool           `json:"success"`
		Data    map[string]any `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		c.recordExit(lease.Addr(), resp.StatusCode, nil)
		return nil, err
	}
	if !env.Success || env.Data == nil {
		c.recordExit(lease.Addr(), resp.StatusCode, nil)
		return nil, fmt.Errorf("/auth/points-summary 业务失败")
	}
	c.recordExit(lease.Addr(), resp.StatusCode, nil)
	wp := &WorkspacePoints{
		Permanent: int64(num(env.Data["permanent"])),
		Daily:     int64(num(env.Data["daily"])),
	}
	if ci, ok := env.Data["dailyCheckIn"].(map[string]any); ok {
		wp.CheckIn = WorkspaceDailyCheckIn{
			Status:       str(ci["status"]),
			Amount:       int64(num(ci["amount"])),
			BusinessDate: str(ci["businessDate"]),
			ResetsAt:     str(ci["resetsAt"]),
		}
	}
	return wp, nil
}

// DailyCheckIn 2.0 领取当天每日积分：POST points/daily-check-in {businessDate}。
// 上游幂等：已领过返回 status=claimed，不会重复给分。
func (c *Client) DailyCheckIn(ctx context.Context, session, businessDate string) (*WorkspaceDailyCheckIn, error) {
	if strings.TrimSpace(c.WorkspaceBase) == "" {
		return nil, fmt.Errorf("workspace base 未配置")
	}
	if strings.TrimSpace(businessDate) == "" {
		return nil, fmt.Errorf("businessDate 为空")
	}
	ctx, cancel := context.WithTimeout(ctx, c.Timeout)
	defer cancel()
	body, _ := json.Marshal(map[string]any{"businessDate": businessDate})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, wsURL(c.WorkspaceBase, "points/daily-check-in"), strings.NewReader(string(body)))
	if err != nil {
		return nil, err
	}
	req.Header = c.Headers(session, nil)
	client, lease := c.clientFor(session)
	if client == nil {
		return nil, ErrNoProxyExit
	}
	resp, err := client.Do(req)
	if err != nil {
		lease.Release()
		c.recordExit(lease.Addr(), 0, err)
		return nil, err
	}
	defer lease.Release()
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		// 业务拒绝（403 FREE_REWARD_REJECTED 等）的错误码/文案在响应体里，
		// 带上才能让上层区分「被拒」与「网络/HTTP 异常」。
		c.recordExit(lease.Addr(), resp.StatusCode, nil)
		return nil, fmt.Errorf("/points/daily-check-in HTTP %d%s", resp.StatusCode, wsErrorSuffix(raw))
	}
	var env struct {
		Success bool           `json:"success"`
		Data    map[string]any `json:"data"`
		Code    string         `json:"code"`
		Error   string         `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		c.recordExit(lease.Addr(), resp.StatusCode, nil)
		return nil, err
	}
	if !env.Success {
		c.recordExit(lease.Addr(), resp.StatusCode, nil)
		return nil, fmt.Errorf("/points/daily-check-in 业务失败%s", wsErrorSuffix(raw))
	}
	c.recordExit(lease.Addr(), resp.StatusCode, nil)
	ci, _ := env.Data["dailyCheckIn"].(map[string]any)
	out := &WorkspaceDailyCheckIn{
		Status:       str(ci["status"]),
		Amount:       int64(num(ci["amount"])),
		BusinessDate: str(ci["businessDate"]),
		ResetsAt:     str(ci["resetsAt"]),
	}
	return out, nil
}

// wsErrorSuffix 从 workspace 错误响应里提取 "（CODE: 文案）" 后缀，便于把
// 403 FREE_REWARD_REJECTED 这类业务拒绝写进错误信息；解析不到就返回空串。
func wsErrorSuffix(raw []byte) string {
	var env struct {
		Code  string `json:"code"`
		Error string `json:"error"`
	}
	if json.Unmarshal(raw, &env) != nil {
		return ""
	}
	code := strings.TrimSpace(env.Code)
	msg := strings.TrimSpace(env.Error)
	switch {
	case code != "" && msg != "":
		return fmt.Sprintf("（%s: %s）", code, msg)
	case code != "":
		return fmt.Sprintf("（%s）", code)
	case msg != "":
		return fmt.Sprintf("（%s）", msg)
	}
	return ""
}
