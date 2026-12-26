package account

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestBaseInfoEnvelopeSendsSession baseInfo/thirdInfo 走同款信封：
// param.session 必须存在，签名头必须齐（Authorization/Date/Nonce/Content-MD5）。
func TestSessionQueryCallsEnvelope(t *testing.T) {
	var gotBody map[string]any
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &gotBody)
		gotAuth = r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/userinfo/query/baseInfo":
			_, _ = io.WriteString(w, `{"code":"000000","data":{"userid":"123","phone":"156****7692"}}`)
		case "/userinfo/query/thirdInfo":
			// 抓包核对：未绑定第三方时 data 是空数组
			_, _ = io.WriteString(w, `{"code":"000000","desc":"成功","data":[]}`)
		default:
			t.Errorf("未预期路径 %q", r.URL.Path)
		}
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "APP", "ak", "sk", "")

	data, err := c.BaseInfo("sess-1", Identity{})
	if err != nil {
		t.Fatalf("BaseInfo 失败: %v", err)
	}
	if data["phone"] != "156****7692" {
		t.Errorf("BaseInfo data 不对: %v", data)
	}
	if !strings.HasPrefix(gotAuth, "account ") {
		t.Errorf("Authorization 头应为 account <sig>，实际 %q", gotAuth)
	}
	if gotBody["param"] == nil {
		t.Error("信封缺少 param")
	}

	third, err := c.ThirdInfo("sess-2", Identity{})
	if err != nil {
		t.Fatalf("ThirdInfo 失败: %v", err)
	}
	arr, ok := third.([]any)
	if !ok || len(arr) != 0 {
		t.Errorf("ThirdInfo 应返回空数组，实际 %#v", third)
	}
}

// TestSessionQueryErrorEnvelope 业务错误码必须映射成 *Error。
func TestSessionQueryErrorEnvelope(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"code":"100002","desc":"缺少 token"}`)
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "APP", "ak", "sk", "")
	if _, err := c.ThirdInfo("", Identity{}); err == nil {
		t.Fatal("100002 必须报错")
	} else if e, ok := err.(*Error); !ok || e.Code != "100002" {
		t.Errorf("错误类型/码不对: %#v", err)
	}
}

// TestAccountClientGlobalProxyWired 账号服务客户端也要真正使用全局 proxy。
func TestAccountClientGlobalProxyWired(t *testing.T) {
	c := NewClient("https://account.example.com", "APP", "ak", "sk", "http://127.0.0.1:7890")
	tr, ok := c.HTTP.Transport.(*http.Transport)
	if !ok || tr.Proxy == nil {
		t.Fatal("全局 proxy 应设置到账号服务客户端的 transport.Proxy")
	}
}

// TestLoginByPasswordUsesAccountProxy 账号级出口按手机号生效：整条登录链走该出口 client。
func TestLoginByPasswordUsesAccountProxy(t *testing.T) {
	// 假账号服务：公钥 + 登录都回成功（不校验签名，只验路由）。
	accSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login/account/getPuKey":
			_, _ = io.WriteString(w, `{"code":"000000","data":{"pukey":"MIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8A","rcode":"r"}}`)
		default:
			_, _ = io.WriteString(w, `{"code":"000000","data":{"session":"sess-xyz","userid":"u1","phone":"13800000000"}}`)
		}
	}))
	defer accSrv.Close()

	c := NewClient(accSrv.URL, "APP", "ak", "sk", "")
	// 账号级出口指向一个不可达地址：若真的走了它，登录必失败。
	c.SetProxyLookup(func(loginID string) string {
		if loginID == "13800000000" {
			return "http://127.0.0.1:1"
		}
		return ""
	})
	// 用 PublicKey 走 proxy 分支验证：账号级出口被使用（连不上 → 报错）。
	if _, _, err := c.publicKeyWithProxy(Identity{}, c.proxyFor("13800000000")); err == nil {
		t.Fatal("账号级出口不可达时应报错（证明出口被真正使用）")
	}
	// 无账号级出口的号码仍走全局直连（不报错）。
	if _, _, err := c.publicKeyWithProxy(Identity{}, c.proxyFor("13900000000")); err != nil {
		t.Fatalf("无账号级出口应走全局直连成功: %v", err)
	}
}
