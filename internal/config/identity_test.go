package config

import "testing"

// TestClientIdentityDefaults 默认值对齐 2.0.0 客户端；另两个身份头默认不发送。
func TestClientIdentityDefaults(t *testing.T) {
	c := Defaults()
	if c.LoomyVersion != "2.0.0" {
		t.Errorf("loomy_version 默认 = %q，期望 2.0.0", c.LoomyVersion)
	}
	if c.ClientIdentity != "loomy-desktop/2.0.0" {
		t.Errorf("x_loomy_client 默认 = %q", c.ClientIdentity)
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
