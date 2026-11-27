// classify.go 上游错误分类与账号处置语义。
package pool

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// 错误分类。
type Fault int

const (
	FaultUnknown    Fault = iota
	FaultQuota            // 额度/积分耗尽 → 硬冷却
	FaultModelLimit       // 模型级限流 → 只锁该模型
	FaultRateLimit        // 频控 → 软冷却
	FaultNotFound         // 404 → 模型级失效台账（不罚账号，见 deadmodel.go）
	FaultSession          // 登录态失效 → 需重登
	FaultServer           // 5xx → 喂熔断
	FaultClient           // 客户端问题 → 不罚账号
	// FaultUpstreamBusy 上游服务端全局限流（429「模型服务当前繁忙」等）。
	//
	// 与具体账号无关：实测 815 次同类 429 里换号后几乎全部仍 429，而旧实现把它
	// 当账号软冷却（600s 起），几十个并发请求就能把 247 个号逐个冻住，随后全线
	// 返回「没有可用账号」（6343 次）。处置：极短冷却（只为避免并发立刻再撞同
	// 一个号）+ 立即换号 / 短暂退避重试，不累计熔断。
	FaultUpstreamBusy
	// FaultModelUnavailable 上游回「该模型服务暂时不可用 / no_provider_error」：
	// 是模型级故障，只锁该模型，不罚账号；冷却要短，上游恢复后能尽快重新可用。
	FaultModelUnavailable
)

var (
	reQuotaWords = []string{
		"积分不足", "余额不足", "额度不足", "额度已用完", "insufficient", "quota exceeded",
		"points", "balance",
	}
	reSessionWords = []string{
		"session not found", "session 失效", "session invalid", "unauthorized",
		"invalid token", "登录已过期", "登录已失效", "登录失效", "登录态", "token expired", "401", "100002", "020002",
	}
	reRateWords = []string{
		"rate limit", "too many requests", "frequency", "限流", "请求过于频繁", "qps",
	}
	reModelLimit = regexp.MustCompile(`(?i)(model[^,;]{0,24}(limit|exceed|unavailable)|模型[^,;]{0,12}(限流|超限|不可用)|queue\.full|6021)`)
	reResetAt    = regexp.MustCompile(`(?:将在|重置于|reset at|until)\s*(\d{4}-\d{2}-\d{2}[ T]\d{2}:\d{2}(?::\d{2})?)`)

	// 上游服务端整体繁忙 / 全局限流。实测报文：
	//   {"error":{"message":"模型服务当前繁忙，请稍候","type":"rate_limit_error",...}}
	// 这类错误与账号无关，罚账号会把号池冻干。
	reUpstreamBusy = regexp.MustCompile(`(?i)(模型服务当前繁忙|模型服务繁忙|当前繁忙|请稍候|请稍后重试|rate_limit_error|server is busy|service is busy)`)
	// 上游某个模型暂无可用 provider。实测报文：
	//   {"error":{"message":"该模型服务暂时不可用，请切换其他模型试试","type":"no_provider_error",...}}
	reModelUnavailable = regexp.MustCompile(`(?i)(no_provider_error|该模型服务暂时不可用|模型服务暂时不可用|no available provider)`)

	// 「模型级 404」必须带明确的模型语义。裸的 `404 page not found` 是**路由不存在**
	// （实测：POST /v1/embeddings 时上游返回它），若也记进模型失效台账，一个打错
	// 端点的请求就会把正在用的对话模型拉黑 30 天 —— 2026-11-27 实测 GLM-5.3-Flash
	// 就这样被误标成「已下架」，之后所有请求 404。
	reModelGone = regexp.MustCompile(`(?i)(该模型暂未开放|该模型不存在|该模型已下架|模型暂未开放|模型不存在|模型已下架|no such model|model[^,;]{0,24}(not found|unavailable|decommission|deprecated))`)
)

// Classify 判定一次失败的错误类别。判定优先级：
// 额度耗尽 → 登录态失效 → 模型级限流 → 限流文案 → 状态码兜底。
func Classify(status int, body string) Fault {
	lower := strings.ToLower(body)

	for _, w := range reQuotaWords {
		if strings.Contains(lower, w) && status >= 400 {
			// 「points」太泛（如 points_consumed 回显），只在 402/403/429 下当真。
			if w == "points" || w == "balance" {
				if status != 402 && status != 403 && status != 429 {
					continue
				}
			}
			return FaultQuota
		}
	}
	if status == 402 {
		return FaultQuota
	}

	if status == 401 {
		return FaultSession
	}
	for _, w := range reSessionWords {
		if w == "401" {
			continue
		}
		if strings.Contains(lower, w) {
			return FaultSession
		}
	}

	// 上游整体繁忙 / 模型暂无 provider：都不是账号问题，必须先于模型级限流判定，
	// 否则会被 reModelLimit 的「模型…不可用」吃掉，进而按账号故障处理。
	if (status == 429 || status == 503) && reUpstreamBusy.MatchString(body) {
		return FaultUpstreamBusy
	}
	if status >= 500 && reModelUnavailable.MatchString(body) {
		return FaultModelUnavailable
	}

	if status == 429 || status == 403 {
		if reModelLimit.MatchString(body) {
			return FaultModelLimit
		}
	}
	if reModelLimit.MatchString(body) && status >= 400 {
		return FaultModelLimit
	}

	if status == 429 {
		return FaultRateLimit
	}
	for _, w := range reRateWords {
		if strings.Contains(lower, w) {
			return FaultRateLimit
		}
	}

	switch {
	case status == 404:
		// 只有「模型暂未开放」这类带模型语义的 404 才算模型失效；
		// 路由不存在的裸 404（`404 page not found`）是客户端打错端点，
		// 不能记进模型失效台账，也不能换号重试。
		if reModelGone.MatchString(body) {
			return FaultNotFound
		}
		return FaultClient
	case status >= 500:
		return FaultServer
	case status >= 400:
		return FaultClient
	}
	return FaultUnknown
}

// ResetAtFromBody 从错误文案里解析上游给出的重置墙钟（解析失败返回 0）。
func ResetAtFromBody(body string) float64 {
	m := reResetAt.FindStringSubmatch(body)
	if len(m) < 2 {
		return 0
	}
	layouts := []string{"2006-01-02 15:04:05", "2006-01-02 15:04", "2006-01-02T15:04:05", "2006-01-02T15:04"}
	for _, layout := range layouts {
		if t, err := time.ParseInLocation(layout, m[1], time.Local); err == nil {
			return float64(t.Unix())
		}
	}
	return 0
}

// NextDailyReset 次日 00:00 的时间戳（额度耗尽硬冷却终点）。
//
// ⚠️ 是**自然日 24:00**，不是本地 04:00：上游的每日赠送额度按自然日重置
// （实测 0 点后就能继续用），按 04:00 冷却会让 23:50 烧空额度的账号白等到次日
// 04:00 —— 白丢 4 小时可用时间。这个口径来自 dsh-providers-hub 对同一个上游的
// 实测结论（Gitee IKL80H），与 WorkBuddy 的 04:00 只是巧合、不可互抄。
func NextDailyReset() float64 {
	now := time.Now()
	return float64(time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).
		AddDate(0, 0, 1).Unix())
}

// FaultMessage 从上游错误体里取一句人能读的原因（台账 / 面板展示用）。
//
// 直接存整段 body 会把 "{\"error\":{\"code\":404,...}}" 原样塞进面板台账里，
// 既难认也没必要；取不到就退回截断的原文，至少不丢信息。
func FaultMessage(body string) string {
	var env struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
		Desc    string `json:"desc"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal([]byte(body), &env); err == nil {
		for _, s := range []string{env.Error.Message, env.Desc, env.Message} {
			if s != "" {
				return s
			}
		}
	}
	return truncate(body, 120)
}

// AccountFault 该分类是否算「账号自身的问题」（换号可能有效）。
func AccountFault(f Fault) bool {
	switch f {
	case FaultQuota, FaultSession, FaultRateLimit, FaultModelLimit, FaultModelUnavailable:
		return true
	}
	return false
}

// BusyFault 上游侧、值得「换号 + 短暂退避」再试的故障。
//
// 与 FatalRequest 互补：这些分类既不是客户端错误、也不是换号一定没用的模型级
// 404，换一个号（或等几百毫秒）往往就能成功；调用方应优先用更宽的重试预算。
func BusyFault(f Fault) bool {
	switch f {
	case FaultUpstreamBusy, FaultRateLimit, FaultServer, FaultModelLimit, FaultModelUnavailable:
		return true
	}
	return false
}

// FatalRequest 该分类不该换号重试。
//
// 两类都算：客户端请求本身有问题（FaultClient），以及**换号也不会好**的
// 模型级 404（FaultNotFound）。后者尤其要停：旧实现把 404 当账号故障去罚账号
// 并换下一个号，一个打错模型名的请求会接连冻掉池里所有账号，最后还是 404。
func FatalRequest(f Fault) bool {
	return f == FaultClient || f == FaultNotFound
}

// StatusFromBody 尽力从上游错误体里取 HTTP 状态（有些网关把状态塞进 body）。
func StatusFromBody(body string) int {
	for _, key := range []string{`"status":`, `"code":`} {
		if i := strings.Index(body, key); i >= 0 {
			rest := strings.TrimLeft(body[i+len(key):], " ")
			end := 0
			for end < len(rest) && (rest[end] >= '0' && rest[end] <= '9') {
				end++
			}
			if end > 0 {
				if n, err := strconv.Atoi(rest[:end]); err == nil && n >= 100 && n < 600 {
					return n
				}
			}
		}
	}
	return 0
}
