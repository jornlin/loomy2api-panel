package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// TestDeprecatedKeysStripped 失效键既不被读取，也不会在保存时写回文件。
func TestDeprecatedKeysStripped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	old := `{"identity_mode":"client","sessions_from_client":false,"log_client_info":false,` +
		`"log_dir":"./logs","busy_cooldown_seconds":5,"model_busy_cooldown_seconds":30,"model_busy_cooldown_max_seconds":60,"listen":":17890"}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.IdentityMode != "" || cfg.SessionsFromClient || cfg.SendClientInfo {
		t.Fatalf("失效键不应被读取：%q %v %v", cfg.IdentityMode, cfg.SessionsFromClient, cfg.SendClientInfo)
	}
	// 面板整表回传时旧键可能还在 patch 里：保存后必须从文件消失。
	if _, err := cfg.Save(map[string]any{"identity_mode": "client", "log_requests": true, "log_dir": "./x", "busy_cooldown_seconds": 3}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range DeprecatedKeys {
		if _, ok := m[k]; ok {
			t.Errorf("保存后文件里仍有失效键 %s", k)
		}
	}
	// 仍含失效键的旧文件也能正常启动（不因未知/失效键报错）。
	if _, err := Load(path); err != nil {
		t.Fatalf("含失效键的配置应能加载：%v", err)
	}
}

// TestIdentityKeysRequireRestart 身份头与 loomy_version 在 main 装配时写入上游客户端，
// 面板保存后必须报「需重启」，否则会显示已保存但实际不生效。
func TestIdentityKeysRequireRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, patch := range []map[string]any{
		{"loomy_version": "2.0.1"},
		{"x_loomy_client": "loomy-desktop/2.0.1"},
		{"x_loomy_kernel": "pi/1.4.0"},
		{"x_loomy_device_id": "loomy-desktop"},
	} {
		restart, err := cfg.Save(patch)
		if err != nil {
			t.Fatal(err)
		}
		for key := range patch {
			found := false
			for _, k := range restart {
				if k == key {
					found = true
				}
			}
			if !found {
				t.Errorf("%s 改动应列入需重启字段，实际 %v", key, restart)
			}
		}
	}
}

// TestClientIdentityDefaults 默认值对齐 2.0.0 客户端；另两个身份头默认不发送。
func TestClientIdentityDefaults(t *testing.T) {
	c := Defaults()
	if c.LoomyVersion != "2.0.0" {
		t.Errorf("loomy_version 默认 = %q，期望 2.0.0", c.LoomyVersion)
	}
	if c.ClientIdentity != "loomy-desktop/2.0.2" {
		t.Errorf("x_loomy_client 默认 = %q", c.ClientIdentity)
	}
	if c.LegacyHeaders {
		t.Error("legacy_headers 默认应为 false（2.0.x 原生不发 token / loomy-version）")
	}
	if c.KernelIdentity != "" || c.DeviceIdentity != "" {
		t.Errorf("kernel/device 默认应为空，实际 %q / %q", c.KernelIdentity, c.DeviceIdentity)
	}
}

// TestNormalizeIdentityRejectsIllegal 非法身份值清空（不发送），合法值保留。
func TestNormalizeIdentityRejectsIllegal(t *testing.T) {
	cases := []struct {
		client, kernel, device string
		wantClient             string
		wantKernel             string
		wantDevice             string
	}{
		{"loomy-desktop/2.0.0", "pi/1.4.0", "loomy-desktop", "loomy-desktop/2.0.0", "pi/1.4.0", "loomy-desktop"},
		{" bad value", "a b", "-leading", "", "", ""}, // 空格 / 非法首字符
		{"", "", "", "", "", ""},                 // 未配置
		{"ok_1.2~3", "", "", "ok_1.2~3", "", ""}, // 合法字符集
		{"", "", "x", "", "", "x"},               // 单个字符合法
	}
	for _, tc := range cases {
		c := Defaults()
		c.ClientIdentity, c.KernelIdentity, c.DeviceIdentity = tc.client, tc.kernel, tc.device
		c.normalize()
		if c.ClientIdentity != tc.wantClient || c.KernelIdentity != tc.wantKernel || c.DeviceIdentity != tc.wantDevice {
			t.Errorf("%+v → %q / %q / %q", tc, c.ClientIdentity, c.KernelIdentity, c.DeviceIdentity)
		}
	}
}
