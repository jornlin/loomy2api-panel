package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestProxyPoolDefaults 代理池默认值必须与源实现（xiaohuanxiong）一致。
func TestProxyPoolDefaults(t *testing.T) {
	c := Defaults()
	pp := c.ProxyPool
	if pp.Enabled {
		t.Error("默认应关闭代理池")
	}
	if pp.Provider != "kuaidaili" {
		t.Errorf("默认 provider = %q", pp.Provider)
	}
	if pp.DirectMaxConcurrency != 10 || pp.IPCapacityConcurrency != 18 || pp.MaxIPs != 8 {
		t.Errorf("容量默认不对: %+v", pp)
	}
	if pp.TTLSeconds != 7200 || pp.CheckIntervalSeconds != 60 || pp.AccountsPerIP != 40 {
		t.Errorf("生命周期默认不对: %+v", pp)
	}
	if !pp.FallbackDirect {
		t.Error("fallback_direct 默认应为 true")
	}
}

// TestProxyPoolNormalize 非法值夹取到安全默认（与源实现 normalize 一致）。
func TestProxyPoolNormalize(t *testing.T) {
	c := Defaults()
	c.ProxyPool.Provider = ""
	c.ProxyPool.DirectMaxConcurrency = -5
	c.ProxyPool.IPCapacityConcurrency = 0
	c.ProxyPool.TTLSeconds = -1
	c.ProxyPool.MaxIPs = -2
	c.ProxyPool.AccountsPerIP = -3
	c.normalize()
	pp := c.ProxyPool
	if pp.Provider != "kuaidaili" {
		t.Errorf("空 provider 应回落 kuaidaili，实际 %q", pp.Provider)
	}
	if pp.DirectMaxConcurrency != 0 {
		t.Errorf("负直连容量应夹成 0，实际 %d", pp.DirectMaxConcurrency)
	}
	if pp.IPCapacityConcurrency != 18 {
		t.Errorf("单 IP 承载应回落 18，实际 %d", pp.IPCapacityConcurrency)
	}
	if pp.TTLSeconds != 7200 {
		t.Errorf("TTL 应回落 7200，实际 %d", pp.TTLSeconds)
	}
	if pp.MaxIPs != 0 || pp.AccountsPerIP != 0 {
		t.Errorf("负数应夹成 0: max=%d acc=%d", pp.MaxIPs, pp.AccountsPerIP)
	}
}

// TestProxyPoolPublicMasksSecrets 面板下发的配置里凭据脱敏（secret_key/password），
// 其余字段原样；且旧 proxy 字符串字段不受影响。
func TestProxyPoolPublicMasksSecrets(t *testing.T) {
	c := Defaults()
	c.Proxy = "http://127.0.0.1:7890"
	c.ProxyPool.SecretID = "sid-123"
	c.ProxyPool.SecretKey = "sk-456"
	c.ProxyPool.Password = "pw-789"
	pub := c.Public()

	pp, ok := pub["proxy_pool"].(map[string]any)
	if !ok {
		t.Fatalf("Public() 缺 proxy_pool 段: %v", pub["proxy_pool"])
	}
	if pp["secret_key"] != MaskedSecret {
		t.Errorf("secret_key 应脱敏，实际 %v", pp["secret_key"])
	}
	if pp["password"] != MaskedSecret {
		t.Errorf("password 应脱敏，实际 %v", pp["password"])
	}
	if pp["secret_id"] != "sid-123" {
		t.Errorf("secret_id 无需脱敏，实际 %v", pp["secret_id"])
	}
	if pub["proxy"] != "http://127.0.0.1:7890" {
		t.Errorf("旧 proxy 字段不应被 proxy_pool 影响，实际 %v", pub["proxy"])
	}
}

// TestProxyPoolSaveRestartKeys 只有 proxy_pool.provider 变化才报需重启；
// 同 provider 改容量参数不应报重启。
func TestProxyPoolSaveRestartKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	cfg := Defaults()
	cfg.path = path
	if err := os.WriteFile(path, []byte(`{"proxy":"","proxy_pool":{"enabled":false,"provider":"kuaidaili"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.Save(map[string]any{}); err != nil { // 初始化加载
		t.Fatal(err)
	}

	// 改容量参数：同 provider，不应报重启。
	rk, err := cfg.Save(map[string]any{
		"proxy_pool": map[string]any{"enabled": true, "provider": "kuaidaili", "max_ips": 4, "direct_max_concurrency": 6},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range rk {
		if strings.HasPrefix(k, "proxy_pool") {
			t.Errorf("同 provider 改参数不应报重启，实际 %v", rk)
		}
	}
	if !cfg.ProxyPool.Enabled || cfg.ProxyPool.MaxIPs != 4 || cfg.ProxyPool.DirectMaxConcurrency != 6 {
		t.Errorf("保存未生效: %+v", cfg.ProxyPool)
	}

	// 改 provider：必须报重启。
	rk, err = cfg.Save(map[string]any{
		"proxy_pool": map[string]any{"provider": "none"},
	})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, k := range rk {
		if k == "proxy_pool.provider" {
			found = true
		}
	}
	if !found {
		t.Errorf("provider 变更应报 proxy_pool.provider 需重启，实际 %v", rk)
	}
	if cfg.ProxyPool.Provider != "none" {
		t.Errorf("provider 未更新: %q", cfg.ProxyPool.Provider)
	}
}

// TestProxyPoolLoadCompat 旧配置（只有字符串 proxy、无 proxy_pool）必须正常加载，
// proxy_pool 取默认值。
func TestProxyPoolLoadCompat(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	raw := `{"listen":":17890","proxy":"http://127.0.0.1:7890","default_model":"m"}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("旧配置加载失败: %v", err)
	}
	if cfg.Proxy != "http://127.0.0.1:7890" {
		t.Errorf("旧 proxy 字段值丢: %q", cfg.Proxy)
	}
	if cfg.ProxyPool.Enabled || cfg.ProxyPool.MaxIPs != 8 || cfg.ProxyPool.Provider != "kuaidaili" {
		t.Errorf("无 proxy_pool 时应取默认值: %+v", cfg.ProxyPool)
	}
}

// TestProxyPoolJSONRoundTrip proxy_pool 段 JSON 键名与源实现一致。
func TestProxyPoolJSONRoundTrip(t *testing.T) {
	c := Defaults()
	c.ProxyPool.Enabled = true
	c.ProxyPool.SecretID = "sid"
	c.ProxyPool.FallbackDirect = false
	raw, err := json.Marshal(c.ProxyPool)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	for _, key := range []string{
		`"enabled"`, `"provider"`, `"secret_id"`, `"secret_key"`, `"order_id"`,
		`"username"`, `"password"`, `"direct_max_concurrency"`, `"ip_capacity_concurrency"`,
		`"max_ips"`, `"ttl_seconds"`, `"check_interval_seconds"`, `"probe_url"`,
		`"accounts_per_ip"`, `"fallback_direct"`,
	} {
		if !strings.Contains(s, key) {
			t.Errorf("缺少 JSON 键 %s（源实现同名）", key)
		}
	}
	var back ProxyPoolConfig
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if !back.Enabled || back.SecretID != "sid" || back.FallbackDirect {
		t.Errorf("往返丢了字段: %+v", back)
	}
}

// TestProxyPoolEnvOverrides 环境变量覆盖 proxy_pool 段（只设了 proxy_pool 环境变量时也生效）。
func TestProxyPoolEnvOverrides(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	raw := `{"listen":":17890","proxy_pool":{"enabled":false,"provider":"kuaidaili","max_ips":8}}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOMY_PROXY_POOL_ENABLED", "true")
	t.Setenv("LOOMY_PROXY_POOL_MAX_IPS", "3")
	t.Setenv("LOOMY_PROXY_POOL_SECRET_KEY", "env-secret")
	t.Setenv("LOOMY_PROXY_POOL_FALLBACK_DIRECT", "false")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	pp := cfg.ProxyPool
	if !pp.Enabled {
		t.Error("LOOMY_PROXY_POOL_ENABLED=true 应生效")
	}
	if pp.MaxIPs != 3 {
		t.Errorf("LOOMY_PROXY_POOL_MAX_IPS=3 应生效，实际 %d", pp.MaxIPs)
	}
	if pp.SecretKey != "env-secret" {
		t.Errorf("LOOMY_PROXY_POOL_SECRET_KEY 应生效，实际 %q", pp.SecretKey)
	}
	if pp.FallbackDirect {
		t.Error("LOOMY_PROXY_POOL_FALLBACK_DIRECT=false 应生效")
	}
	if pp.Provider != "kuaidaili" {
		t.Errorf("未设置的环境变量不应改变 provider，实际 %q", pp.Provider)
	}
}

// TestProxyPoolSaveNoFalseRestart 首次保存带 proxy_pool 的配置（磁盘上还没有该段）不应误报
// proxy_pool.provider 需重启；provider 与默认值相同时也不应报。
func TestProxyPoolSaveNoFalseRestart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(`{"listen":":17890"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	rk, err := cfg.Save(map[string]any{
		"proxy_pool": map[string]any{"enabled": true, "provider": "kuaidaili", "max_ips": 4},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range rk {
		if strings.HasPrefix(k, "proxy_pool") {
			t.Errorf("首次保存默认 provider 不应报重启，实际 %v", rk)
		}
	}
}
