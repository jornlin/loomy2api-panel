package panel

import (
	"regexp"
	"strings"
	"testing"

	"github.com/misakano7545/loomy2api-panel/internal/config"
)

var (
	reNameInput = regexp.MustCompile(`<(?:input|select)[^>]*\sname="([A-Za-z0-9_-]+)"`)
	reCfgEntry  = regexp.MustCompile(`([A-Za-z0-9_]+):\s*'([A-Za-z0-9_]+)'`)
)

// configForm 只截取配置视图里的 <form id="cfgForm"> 区块，避开加号/短信等其它表单。
func configForm(t *testing.T) string {
	t.Helper()
	html := string(indexHTML)
	start := strings.Index(html, `<form id="cfgForm">`)
	end := strings.Index(html, `</form>`)
	if start < 0 || end < start {
		t.Fatal("index.html 里找不到 cfgForm 区块")
	}
	return html[start:end]
}

// TestConfigFormFieldsAreKnown 配置表单里每个字段名都必须是 config.json 的真实键，
// 否则会出现「页面能填、保存后不生效」的静默失败。
func TestConfigFormFieldsAreKnown(t *testing.T) {
	known := map[string]bool{}
	for k := range config.Defaults().Public() {
		known[k] = true
	}
	// api_keys 在后端是 []string，Public 里被替换成 api_keys_set，但表单用单值输入。
	known["api_keys"] = true

	seen := 0
	for _, m := range reNameInput.FindAllStringSubmatch(configForm(t), -1) {
		name := m[1]
		seen++
		for _, k := range config.DeprecatedKeys {
			if name == k {
				t.Errorf("配置表单仍包含已失效字段 %s，应移除", name)
			}
		}
		if !known[name] {
			t.Errorf("配置表单字段 %s 不是 config.json 的已知键", name)
		}
	}
	if seen < 30 {
		t.Fatalf("只抓到 %d 个配置字段，正则可能失效", seen)
	}
}

// TestCfgMapMatchesForm CFG_MAP 与表单字段一一对应：表单里有的、CFG_MAP 里必须有，
// 否则该字段不会被读取或提交。
func TestCfgMapMatchesForm(t *testing.T) {
	js := string(appJS)
	start := regexp.MustCompile(`const CFG_MAP = \{`).FindStringIndex(js)
	if start == nil {
		t.Fatal("app.js 里找不到 CFG_MAP")
	}
	end := regexp.MustCompile(`\n\};`).FindStringIndex(js[start[1]:])
	if end == nil {
		t.Fatal("CFG_MAP 没有正常结束")
	}
	block := js[start[1] : start[1]+end[0]]
	// api_keys 由 collectConfig 单独收集（单值 → 数组），不在 CFG_MAP 里。
	mapped := map[string]bool{"api_keys": true}
	for _, m := range reCfgEntry.FindAllStringSubmatch(block, -1) {
		mapped[m[1]] = true
		if m[1] != m[2] {
			t.Errorf("CFG_MAP 键值不一致：%s → %s", m[1], m[2])
		}
	}
	for _, m := range reNameInput.FindAllStringSubmatch(configForm(t), -1) {
		if !mapped[m[1]] {
			t.Errorf("表单字段 %s 不在 CFG_MAP 中，保存时会被丢弃", m[1])
		}
	}
	for name := range mapped {
		re := regexp.MustCompile(`name="` + regexp.QuoteMeta(name) + `"`)
		if !re.Match(indexHTML) {
			t.Errorf("CFG_MAP 里的 %s 在表单里找不到对应控件", name)
		}
	}
}

// TestConfigFormHasIdentityHeaders 2.0.0 身份头必须在面板上可配置。
func TestConfigFormHasIdentityHeaders(t *testing.T) {
	html := string(indexHTML)
	for _, name := range []string{"x_loomy_client", "x_loomy_kernel", "x_loomy_device_id"} {
		re := regexp.MustCompile(`name="` + regexp.QuoteMeta(name) + `"`)
		if !re.MatchString(html) {
			t.Errorf("配置表单缺少 2.0.0 身份头字段 %s", name)
		}
	}
}
