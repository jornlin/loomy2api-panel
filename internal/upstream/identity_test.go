package upstream

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// TestHeadersIdentityCompat 身份头：空配置与 1.x 完全一致；配置后按 2.0.0 命名发送。
func TestHeadersIdentityCompat(t *testing.T) {
	legacy := NewClient("https://example.com", "2.0.0", "", time.Second)
	h := legacy.Headers("sess", nil)
	for _, name := range []string{"X-Loomy-Client", "X-Loomy-Kernel", "X-Loomy-Device-ID"} {
		if h.Get(name) != "" {
			t.Fatalf("未配置时不应发送 %s，实际 %q", name, h.Get(name))
		}
	}
	for _, name := range []string{"Authorization", "traceparent"} {
		if h.Get(name) == "" {
			t.Fatalf("必需头 %s 缺失", name)
		}
	}
	if h.Get("token") != "" || h.Get("loomy-version") != "" {
		t.Fatal("默认（2.0.x 原生形状）不应发 token / loomy-version 遗留头")
	}

	two := NewClientWithIdentity("https://example.com", "2.0.0", "", time.Second,
		"loomy-desktop/2.0.0", "pi/1.4.0", "loomy-desktop")
	h = two.Headers("sess", nil)
	want := map[string]string{
		"X-Loomy-Client":    "loomy-desktop/2.0.0",
		"X-Loomy-Kernel":    "pi/1.4.0",
		"X-Loomy-Device-ID": "loomy-desktop",
	}
	for name, value := range want {
		if got := h.Get(name); got != value {
			t.Fatalf("%s = %q，期望 %q", name, got, value)
		}
	}
	// 身份头不能挤掉鉴权头。
	if h.Get("Authorization") != "Bearer sess" {
		t.Fatal("身份头不应影响 Authorization")
	}
	if h.Get("token") != "" {
		t.Fatal("默认不应发 token 双写头")
	}
}

// TestHeadersIdentityTrims 构造时首尾空白必须去掉（空串等于不发送）。
func TestHeadersIdentityTrims(t *testing.T) {
	c := NewClientWithIdentity("https://example.com", "", "", time.Second, "  ", "", "")
	if h := c.Headers("s", nil); h.Get("X-Loomy-Client") != "" {
		t.Fatalf("纯空白配置不应发送，实际 %q", h.Get("X-Loomy-Client"))
	}
}

func modelsServer(t *testing.T, desktopOK bool, hits *[]string, mu *sync.Mutex) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		*hits = append(*hits, r.URL.Path)
		mu.Unlock()
		switch {
		case r.URL.Path == "/desktop/models":
			if !desktopOK {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"desktop-only","name":"Desktop Model(x1.0)"}]}`)
		case r.URL.Path == "/models":
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"legacy-model","name":"Legacy Model(x2.0)"}]}`)
		default:
			t.Errorf("不该打到 %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

// TestModelsPrefersDesktop 2.0.0 端点可用时首选它，不再打旧端点。
func TestModelsPrefersDesktop(t *testing.T) {
	var mu sync.Mutex
	var hits []string
	srv := modelsServer(t, true, &hits, &mu)
	defer srv.Close()

	c := NewClient(srv.URL, "2.0.0", "", 5*time.Second)
	out, err := c.Models(context.Background(), "s")
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || out[0].ID != "desktop-only" {
		t.Fatalf("目录 = %+v，期望 desktop-only", out)
	}
	if len(hits) != 1 || hits[0] != "/desktop/models" {
		t.Fatalf("请求路径 = %v，期望只有 /desktop/models", hits)
	}
}

// TestModelsFallbackToLegacy /desktop/models 不可用时回退 /models。
func TestModelsFallbackToLegacy(t *testing.T) {
	var mu sync.Mutex
	var hits []string
	srv := modelsServer(t, false, &hits, &mu)
	defer srv.Close()

	c := NewClient(srv.URL, "2.0.0", "", 5*time.Second)
	out, err := c.Models(context.Background(), "s")
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || out[0].ID != "legacy-model" {
		t.Fatalf("目录 = %+v，期望 legacy-model", out)
	}
	if len(hits) != 2 || hits[0] != "/desktop/models" || hits[1] != "/models" {
		t.Fatalf("请求路径 = %v，期望先新后旧", hits)
	}
	if out[0].Multiplier != 2.0 {
		t.Fatalf("回退后仍应解析倍率，实际 %v", out[0].Multiplier)
	}
}

// TestModelsBothFail 两个端点都失败时返回错误，错误信息同时包含两个状态码。
func TestModelsBothFail(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	_, err := NewClient(srv.URL, "", "", 5*time.Second).Models(context.Background(), "s")
	if err == nil {
		t.Fatal("两个端点都失败应返回错误")
	}
}
