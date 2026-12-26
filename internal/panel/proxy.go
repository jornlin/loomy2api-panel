package panel

import (
	"encoding/json"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/misakano7545/loomy2api-panel/internal/config"
	"github.com/misakano7545/loomy2api-panel/internal/proxy"
)

// proxyPoolToMap 把当前 proxy_pool 配置转成 map（保存时合并部分 patch 用）。
// 走 JSON 往返保证与 config.ProxyPoolConfig 的 json 键完全一致。
func proxyPoolToMap(cfg config.ProxyPoolConfig) map[string]any {
	raw, _ := json.Marshal(cfg)
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	return out
}

// ProxyConfigOf 把配置翻成代理池运行参数（panel 与 main 共用同一份映射）。
func ProxyConfigOf(c *config.Config) proxy.Config {
	return proxy.Config{
		Enabled:               c.ProxyPool.Enabled,
		DirectMaxConcurrency:  c.ProxyPool.DirectMaxConcurrency,
		IPCapacityConcurrency: c.ProxyPool.IPCapacityConcurrency,
		MaxIPs:                c.ProxyPool.MaxIPs,
		TTLSeconds:            c.ProxyPool.TTLSeconds,
		CheckIntervalSeconds:  c.ProxyPool.CheckIntervalSeconds,
		ProbeURL:              c.ProxyPool.ProbeURL,
		FallbackDirect:        c.ProxyPool.FallbackDirect,
	}
}

// restoreMaskedSecret 面板回传的脱敏占位符还原成当前真实值。
func restoreMaskedSecret(pp map[string]any, key, current string) {
	if s, _ := pp[key].(string); s == config.MaskedSecret {
		pp[key] = current
	}
}

// proxyStatus 代理池运行快照：GET /panel/api/proxy/status
func (p *Panel) proxyStatus(w http.ResponseWriter, r *http.Request) {
	if p.proxyPool == nil {
		msg := "代理池未启用（proxy_pool.enabled=false）"
		if p.cfg != nil && p.cfg.ProxyPool.Provider != "kuaidaili" {
			// provider=none：代理池根本没有构造（main 只在 kuaidaili 时建池），
			// 与「开关没开」是两回事，文案要说清（改 provider 需重启）。
			msg = "代理池未配置：provider=" + p.cfg.ProxyPool.Provider + "（切换回 kuaidaili 后需重启生效）"
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "enabled": false, "message": msg})
		return
	}
	snap := p.proxyPool.Snapshot()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "enabled": p.proxyPool.Config().Enabled, "snapshot": snap})
}

// proxyRefreshBalance 立即向供应商拉取余额/剩余提取量：POST /panel/api/proxy/balance
func (p *Panel) proxyRefreshBalance(w http.ResponseWriter, r *http.Request) {
	if p.proxyPool == nil {
		msg := "代理池未启用（请先在「代理设置」填写供应商凭据并启用）"
		if p.cfg != nil && p.cfg.ProxyPool.Provider != "kuaidaili" {
			msg = "代理池未配置（provider=" + p.cfg.ProxyPool.Provider + "，切换回 kuaidaili 后需重启生效）"
		}
		writeErr(w, http.StatusBadRequest, msg)
		return
	}
	if err := p.proxyPool.RefreshBalance(); err != nil {
		// 失败也回快照，面板能同时看到上次成功值与错误原因。
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": false, "error": err.Error(), "snapshot": p.proxyPool.Snapshot(),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "snapshot": p.proxyPool.Snapshot()})
}

// proxyCheck 立即对活跃 IP 执行一次验活（自测）：POST /panel/api/proxy/check
// body={"addr":"1.2.3.4:5678"}（单个）或空 / {"all":true}（全部活跃 IP）。
// 验活失败的 IP 标 invalid 并从活跃列表摘除，需要人工释放才退出。
func (p *Panel) proxyCheck(w http.ResponseWriter, r *http.Request) {
	if p.proxyPool == nil {
		writeErr(w, http.StatusBadRequest, "代理池未启用")
		return
	}
	var body struct {
		Addr string `json:"addr"`
		All  bool   `json:"all"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	addr := strings.TrimSpace(body.Addr)
	if body.All {
		addr = ""
	}
	p.proxyPool.CheckNow(addr)
	p.Logf("代理池：立即自测（%s）", map[bool]string{true: "全部活跃 IP", false: addr}[addr == ""])
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "snapshot": p.proxyPool.Snapshot()})
}

// proxyRelease 人工释放 IP：POST /panel/api/proxy/release body={"addr":"1.2.3.4:5678"} 或 {"all":true}
// 只允许释放确实不可用的 IP（已失效 / 已到期）；健康活跃 IP 在生命周期内始终可用，不允许释放。
// 释放后立即不再分配（state=released），不自动补位（等下次按需扩容再取新 IP）。
func (p *Panel) proxyRelease(w http.ResponseWriter, r *http.Request) {
	if p.proxyPool == nil {
		writeErr(w, http.StatusBadRequest, "代理池未启用")
		return
	}
	var body struct {
		Addr string `json:"addr"`
		All  bool   `json:"all"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体解析失败: "+err.Error())
		return
	}
	if body.All {
		n := p.proxyPool.ReleaseAll()
		if n == 0 {
			writeErr(w, http.StatusConflict, "当前没有不可用（已失效 / 已到期）的 IP 可释放")
			return
		}
		p.Logf("代理池：人工释放全部不可用 IP（%d 个）", n)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "released": n, "snapshot": p.proxyPool.Snapshot()})
		return
	}
	addr := strings.TrimSpace(body.Addr)
	if addr == "" {
		writeErr(w, http.StatusBadRequest, "缺少 addr（或传 all=true 释放全部不可用 IP）")
		return
	}
	if !p.proxyPool.ReleaseIP(addr) {
		writeErr(w, http.StatusConflict, "只能释放不可用（已失效 / 已到期）的 IP，活跃且健康的 IP 在生命周期内始终可用，不可释放："+addr)
		return
	}
	p.Logf("代理池：人工释放 IP %s", addr)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "snapshot": p.proxyPool.Snapshot()})
}

// proxyEvents 代理 IP 生命周期日志（JSONL 尾部）：GET /panel/api/proxy/events?lines=200
func (p *Panel) proxyEvents(w http.ResponseWriter, r *http.Request) {
	lines := 200
	if v := r.URL.Query().Get("lines"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 2000 {
			lines = n
		}
	}
	path := ""
	if p.proxyPool != nil {
		path = p.proxyPool.LogPath()
	}
	if path == "" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": "", "events": []string{}})
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": path, "events": []string{}})
		return
	}
	all := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(all) > lines {
		all = all[len(all)-lines:]
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": path, "events": all})
}
