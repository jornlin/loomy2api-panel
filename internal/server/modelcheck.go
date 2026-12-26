// modelcheck.go 模型一致性守卫。
//
// 背景（2026-11 实测）：Loomy 对某些账号 × 某些模型会回 200，但回包里的 model
// 被静默换成另一个模型（面板日志里抓到 qwen3.8-flash → spark-x2.6-low）。请求
// 不报错、积分按被替换的模型扣，客户端却拿到低质量答案——只看 HTTP 状态码永远
// 发现不了。
//
// 这里做三件事：
//  1. 归一化模型 id（前缀 / 大小写 / 思考档位后缀 / 已知别名），避免误报；
//  2. 在把响应交给客户端之前核对 model；不一致就丢弃并换号重试；
//  3. 计数交给 pool 记账，面板按账号展示回落率，识别低质量账号。
package server

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/misakano7545/loomy2api-panel/internal/config"
	"github.com/misakano7545/loomy2api-panel/internal/pool"
	"github.com/misakano7545/loomy2api-panel/internal/usage"
)

// defaultModelAliases 已知「同一个模型、两种写法」的 id 对。
//
// 只收经过确认的：1017 是 DeepSeek V4.1 Flash 的 2026-10-17 快照，上游 API
// 简写成 deepseek-v4-flash-1017，官方 id 是 deepseek-v4.1-flash-1017。
// 这两个必须视为同一个模型，否则每次都会误判成回落。
var defaultModelAliases = [][2]string{
	{"deepseek-v4.1-flash-1017", "deepseek-v4-flash-1017"},
}

// buildModelAliases 合并内置别名与配置里的 "a=b"。
// 键与值都按 normalizeModelID 归一化。
func buildModelAliases(extra []string) map[string]string {
	out := make(map[string]string, len(defaultModelAliases)+len(extra))
	add := func(a, b string) {
		na, nb := normalizeModelID(a), normalizeModelID(b)
		if na == "" || nb == "" || na == nb {
			return
		}
		out[na] = nb
		out[nb] = na
	}
	for _, pair := range defaultModelAliases {
		add(pair[0], pair[1])
	}
	for _, line := range extra {
		a, b, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		add(strings.TrimSpace(a), strings.TrimSpace(b))
	}
	return out
}

// normalizeModelID 归一化模型 id：去 imodel/ 前缀、小写、去思考档位后缀，
// 再去掉除「字母 / 数字 / 点」以外的分隔符。
//
// 去掉 `-`、空格、下划线是为了让 qwen3.8-flash / qwen-3.8-flash /
// Qwen 3.8 Flash 这类写法不产生假回落；**保留 `.`**，否则 v4.1 与 v41
// 会变成同一个 key（那可能是两个不同模型）。
func normalizeModelID(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	s = strings.TrimPrefix(s, "imodel/")
	s = strings.TrimSpace(s)
	// 上游会在回包 model 后附思考档位：spark-x2.6-low / -high / -xhigh...
	for _, suf := range []string{"-xhigh", "-medium", "-high", "-none", "-low"} {
		if strings.HasSuffix(s, suf) {
			s = strings.TrimSuffix(s, suf)
			break
		}
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.':
			b.WriteRune(r)
		}
	}
	return b.String()
}

// sameServedModel 回包 model 是否与请求一致。
//
// served 为空表示上游没给 model（部分兼容实现会省略）：这种情况无法核对，
// 按「一致」处理，不制造无法解决的 502。
// requested 为 auto 时上游本来就会自选模型，同样跳过。
func sameServedModel(requested, served string, aliases map[string]string) bool {
	if strings.TrimSpace(served) == "" {
		return true
	}
	r, s := normalizeModelID(requested), normalizeModelID(served)
	if r == "" || s == "" || r == s || r == "auto" {
		return true
	}
	if aliases != nil {
		if canon, ok := aliases[r]; ok && canon == s {
			return true
		}
		if canon, ok := aliases[s]; ok && canon == r {
			return true
		}
	}
	return false
}

// Model 返回聚合过程中看到的上游 model（可能为空）。
func (a *Aggregator) Model() string {
	if a == nil {
		return ""
	}
	return a.model
}

// peekedSSE 流式响应开头预读出来的帧与 model。
type peekedSSE struct {
	frames []map[string]any
	model  string
	eof    bool
	err    error
}

// peekSSEModel 预读最多 maxFrames 帧，直到拿到 model 或读到结尾。
//
// 返回的 frames 必须按原顺序转发给客户端：预读只是把「先看 model 再决定是否
// 交付」变成可能，不能吞帧。调用方在决定保留后先写这些帧，再继续读同一个
// SSEStream。
func peekSSEModel(sc *SSEStream, maxFrames int) peekedSSE {
	if maxFrames <= 0 {
		maxFrames = 1
	}
	var out peekedSSE
	for i := 0; i < maxFrames; i++ {
		obj, ok, err := sc.Next()
		if err != nil {
			out.err = err
			return out
		}
		if !ok {
			out.eof = true
			return out
		}
		out.frames = append(out.frames, obj)
		if m := str(obj["model"]); m != "" {
			out.model = m
			return out
		}
	}
	return out
}

// modelMismatchError 让聚合路径的调用方还能拿到「请求模型 / 实际模型」，
// 以便把一次被丢弃的回落写进请求台账（而不是只剩一句文本错误）。
type modelMismatchError struct {
	requested string
	served    string
}

func (e *modelMismatchError) Error() string {
	if e == nil {
		return ""
	}
	return modelMismatchMessage(e.requested, e.served)
}

// modelMismatchMessage 给客户端看的简短说明。
func modelMismatchMessage(requested, served string) string {
	if served == "" {
		return fmt.Sprintf("上游没有按请求模型 %s 执行，已丢弃该响应。", requested)
	}
	return fmt.Sprintf("上游把请求模型 %s 静默替换成了 %s，已丢弃该响应。", requested, served)
}

// modelMismatchJSON 生成给客户端的错误体（OpenAI 形态）。
func modelMismatchJSON(requested, served string) string {
	buf, _ := json.Marshal(map[string]any{"error": map[string]any{
		"code":    httpStatusBadGateway,
		"message": modelMismatchMessage(requested, served),
		"type":    "model_mismatch",
	}})
	return string(buf)
}

const httpStatusBadGateway = 502

// fallbackWindow 全局回落判定窗口：同一模型在窗口内被 N 个不同账号回落，
// 更可能是上游整体行为（模型下线 / 账号池无权限），而不是个别账号质量差。
const (
	fallbackWindow    = 10 * time.Minute
	fallbackGlobalMin = 3
)

type fallbackGuard struct {
	mu      sync.Mutex
	byModel map[string]map[string]time.Time
}

func newFallbackGuard() *fallbackGuard {
	return &fallbackGuard{byModel: map[string]map[string]time.Time{}}
}

// note 记一次回落，返回窗口内出现过的不同账号数。
func (g *fallbackGuard) note(model, account string) int {
	if g == nil || model == "" {
		return 0
	}
	now := time.Now()
	g.mu.Lock()
	defer g.mu.Unlock()
	set := g.byModel[model]
	if set == nil {
		set = map[string]time.Time{}
		g.byModel[model] = set
	}
	set[account] = now
	for name, t := range set {
		if now.Sub(t) > fallbackWindow {
			delete(set, name)
		}
	}
	return len(set)
}

// clear 成功拿到请求模型时清掉该模型的全局回落记录。
func (g *fallbackGuard) clear(model string) {
	if g == nil || model == "" {
		return
	}
	g.mu.Lock()
	delete(g.byModel, model)
	g.mu.Unlock()
}

// recordModelMismatch 把一次「被丢弃的回落响应」写进请求台账，让面板的请求记录
// 也能直接看到 model → served 的 502 行，而不是只有账号计数。
func (h *Handler) recordModelMismatch(r *http.Request, kind string, acc *pool.Account, model, served string, points int64, started time.Time) {
	if h.Ledger == nil {
		return
	}
	name := ""
	if acc != nil {
		name = acc.Name
	}
	h.record(usage.Record{
		Account: name, Model: model, Kind: kind, Status: httpStatusBadGateway,
		LatencyMs: time.Since(started).Milliseconds(),
		ClientIP:  clientIP(r), UserAgent: ua(r),
		ServedModel: served, ModelMismatch: true, WastedPoints: points,
		Error: modelMismatchMessage(model, served),
	})
}

// canonicalModelFrom 把已知别名翻译成目录里真实存在的 id。
//
// 只认别名表里明确登记的对：客户端用官方 id（deepseek-v4.1-flash-1017），
// 目录只有上游简写 id（deepseek-v4-flash-1017）时，发送前翻成目录 id；
// 否则上游认不出会静默回落，虽然会被一致性守卫拦下，但白白浪费一次请求。
func canonicalModelFrom(model string, list []config.Model, aliases map[string]string) string {
	if len(aliases) == 0 {
		return model
	}
	target, ok := aliases[normalizeModelID(model)]
	if !ok {
		return model
	}
	for _, m := range list {
		if normalizeModelID(m.ID) == target {
			return m.ID
		}
	}
	return model
}

// catalogMatch 目录里是否存在该模型（大小写 / 前缀 / 分隔符 / 已知别名都不敏感）。
//
// 别名不只是给「回包核对」用：客户端可能用官方 id（deepseek-v4.1-flash-1017），
// 而上游目录只有简写 id（deepseek-v4-flash-1017）。不认别名的话，strict_model_check
// 会先把合法请求 404 掉，根本走不到一致性核对。
func (h *Handler) catalogMatch(model string, list []config.Model) bool {
	n := normalizeModelID(model)
	if n == "" {
		return false
	}
	for _, m := range list {
		if normalizeModelID(m.ID) == n {
			return true
		}
	}
	if canon, ok := h.ModelAliases[n]; ok {
		for _, m := range list {
			if normalizeModelID(m.ID) == canon {
				return true
			}
		}
	}
	return false
}

// attemptLimit 单次请求最多尝试的账号数（首次 + 换号重试）。
//
// 模型回落时通常需要多换几个号才有机会碰到没有回落的账号，所以把
// model_mismatch_retries 叠加在 max_retries 上，而不是另开一条重试循环。
func (h *Handler) attemptLimit() int {
	if h.Cfg == nil {
		return 0
	}
	n := h.Cfg.MaxRetries + h.Cfg.ModelMismatchRetries
	if n < 0 {
		n = 0
	}
	return n
}

// modelGuard 处理一次「回包 model 核对」。
//
// 返回 mismatch=true 表示调用方必须丢弃这个响应。strict=false 时只记账放行；
// global=true 表示同一模型已被多个账号回落，别再把账号一个个锁掉。
func (h *Handler) modelGuard(acc *pool.Account, requested, served, kind, skey string) (mismatch, global bool) {
	if h.Cfg == nil || strings.TrimSpace(served) == "" {
		return false, false
	}
	if sameServedModel(requested, served, h.ModelAliases) {
		if h.Pool != nil {
			h.Pool.ReportModelCheck(acc)
		}
		if h.fallbackGuard != nil {
			h.fallbackGuard.clear(normalizeModelID(requested))
		}
		return false, false
	}

	n := 0
	if h.fallbackGuard != nil {
		name := ""
		if acc != nil {
			name = acc.Name
		}
		// 用归一化 id 做键：同一次请求可能带 imodel/ 前缀、大小写也不同。
		n = h.fallbackGuard.note(normalizeModelID(requested), name)
	}
	global = n >= fallbackGlobalMin

	if global {
		log.Printf("[model] ⚠️ 上游对 %s 出现全局回落（%d 个账号 → %s），暂停把账号逐个锁掉",
			requested, n, served)
	} else {
		name := "-"
		if acc != nil {
			name = acc.Name
		}
		log.Printf("[model] ⚠️ 模型回落：账号 %s 请求 %s，实际执行 %s（%s，丢弃该响应）",
			name, requested, served, kind)
	}
	strict := h.Cfg == nil || h.Cfg.StrictModelMatch
	pol := pool.MismatchPolicy{Cool: !global && strict}
	if h.Cfg != nil {
		pol.CooldownSeconds = float64(h.Cfg.ModelMismatchCooldownSeconds)
		pol.BlockAfter = h.Cfg.ModelMismatchBlockAfter
		pol.BlockSeconds = float64(h.Cfg.ModelMismatchBlockSeconds)
		pol.AutoPause = h.Cfg.AutoPauseLowQuality
		pol.QualityMin = h.Cfg.QualityFallbackMin
		pol.QualityRate = h.Cfg.QualityFallbackRate
	}
	if h.Pool != nil {
		paused := h.Pool.ReportModelMismatch(acc, requested, served, skey, pol)
		if paused && acc != nil {
			log.Printf("[quality] 账号 %s 回落率达到阈值，已自动暂停选号", acc.Name)
		}
	}
	// 模型回落是上游风控降级信号（走了出口 IP 的请求）：通知代理池摘除该账号当前出口。
	// 只记风险、不罚 IP 的「失败」计数——摘除后同组账号整组换新 IP。
	if !global && acc != nil && h.Upstream != nil {
		h.Upstream.NoteProxyRisk(acc.Session)
	}
	return true, global
}
