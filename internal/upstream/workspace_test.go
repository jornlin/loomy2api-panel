package upstream

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestQuotaWorkspaceDailyOverridesLegacy 2.0 points-summary 的 daily 是权威口径：
// 0.9 points/records 报 dailyBalance=5000（旧视图，未领取也照样给 5000），
// 2.0 summary 报 daily=0 + dailyCheckIn.status=available。Quota.Daily 必须
// 以 2.0 为准（0），并且自动调用 points/daily-check-in 领取。
func TestQuotaWorkspaceDailyOverridesLegacy(t *testing.T) {
	var claimed atomic.Bool
	var summaryCalls atomic.Int32
	ws := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/auth/points-summary"):
			n := summaryCalls.Add(1)
			if !claimed.Load() {
				_, _ = io.WriteString(w, `{"success":true,"data":{"permanent":82515,"daily":0,
					"dailyCheckIn":{"status":"available","amount":5000,"businessDate":"2026-12-16","resetsAt":"2026-12-16T16:00:00.000Z"}}}`)
			} else {
				_, _ = io.WriteString(w, `{"success":true,"data":{"permanent":82515,"daily":5000,
					"dailyCheckIn":{"status":"claimed","amount":5000,"businessDate":"2026-12-16","resetsAt":"2026-12-16T16:00:00.000Z"}}}`)
			}
			_ = n
		case strings.HasSuffix(r.URL.Path, "/points/daily-check-in"):
			if r.Method != http.MethodPost {
				t.Errorf("daily-check-in 必须 POST，实际 %s", r.Method)
			}
			body, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(body), `"businessDate":"2026-12-16"`) {
				t.Errorf("daily-check-in body 应带 businessDate，实际 %s", body)
			}
			claimed.Store(true)
			_, _ = io.WriteString(w, `{"success":true,"data":{"dailyCheckIn":{"status":"claimed","amount":5000,"businessDate":"2026-12-16","resetsAt":"2026-12-16T16:00:00.000Z"}}}`)
		default:
			t.Errorf("未预期路径 %s", r.URL.Path)
		}
	}))
	defer ws.Close()

	legacy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "first-login") {
			_, _ = io.WriteString(w, `{"code":"000000","data":{"alreadyProcessed":true,
				"currentBalance":87515,"permanentBalance":82515,"dailyBalance":5000,
				"dailyQuota":5000,"dailyConsumed":0,"dailyCycleDate":"2026-12-16"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"code":"000000","data":{"balance":82515,"dailyBalance":5000,"availableBalance":87515}}`)
	}))
	defer legacy.Close()

	c := NewClient(legacy.URL, "2.0.0", "", 5*time.Second)
	c.WorkspaceBase = ws.URL
	q, err := c.Quota(context.Background(), "sess")
	if err != nil {
		t.Fatalf("Quota 失败: %v", err)
	}
	if !q.Workspace {
		t.Error("Workspace 应为 true（2.0 口径已生效）")
	}
	if q.Daily == nil || *q.Daily != 5000 {
		t.Errorf("领取后 Daily 应为 5000（2.0 权威），实际 %v", q.Daily)
	}
	if q.Balance == nil || *q.Balance != 82515 {
		t.Errorf("Balance 应为永久 82515，实际 %v", q.Balance)
	}
	if q.Available == nil || *q.Available != 87515 {
		t.Errorf("Available 应为 permanent+daily=87515，实际 %v", q.Available)
	}
	if q.CycleDate != "2026-12-16" {
		t.Errorf("CycleDate = %q", q.CycleDate)
	}
	if !claimed.Load() {
		t.Error("日报签到状态为 available 时必须自动领取")
	}
}

// TestQuotaWorkspaceUnclaimedDailyIsZero 2.0 侧 daily=0 且领取失败时，
// Daily 必须保持 0（不能退回 0.9 的 5000 假数），Workspace 仍为 true，
// 让选号层知道「今天这个号没有每日额度可用」，避免烧永久。
func TestQuotaWorkspaceUnclaimedDailyIsZero(t *testing.T) {
	ws := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/points/daily-check-in") {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, `{"success":true,"data":{"permanent":20000,"daily":0,
			"dailyCheckIn":{"status":"available","amount":5000,"businessDate":"2026-12-16","resetsAt":"2026-12-16T16:00:00.000Z"}}}`)
	}))
	defer ws.Close()
	legacy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "first-login") {
			_, _ = io.WriteString(w, `{"code":"000000","data":{"alreadyProcessed":true,"currentBalance":25000,"permanentBalance":20000,"dailyBalance":5000,"dailyQuota":5000,"dailyConsumed":0,"dailyCycleDate":"2026-12-16"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"code":"000000","data":{"balance":20000,"dailyBalance":5000,"availableBalance":25000}}`)
	}))
	defer legacy.Close()

	c := NewClient(legacy.URL, "2.0.0", "", 5*time.Second)
	c.WorkspaceBase = ws.URL
	q, err := c.Quota(context.Background(), "sess")
	if err != nil {
		t.Fatalf("Quota 失败: %v", err)
	}
	if !q.Workspace {
		t.Error("Workspace 应为 true")
	}
	if q.Daily == nil || *q.Daily != 0 {
		t.Errorf("领取失败时 Daily 必须保持 2.0 的 0，实际 %v", q.Daily)
	}
	if q.Available == nil || *q.Available != 20000 {
		t.Errorf("Available 应为 permanent+0=20000，实际 %v", q.Available)
	}
}

// TestQuotaWorkspaceFailureFallsBackToLegacy 2.0 服务不可用时优雅降级：
// 沿用 0.9 读数且 Workspace=false（上层按旧口径运行，不全池停摆）。
func TestQuotaWorkspaceFailureFallsBackToLegacy(t *testing.T) {
	legacy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "first-login") {
			_, _ = io.WriteString(w, `{"code":"000000","data":{"alreadyProcessed":true,"currentBalance":25000,"permanentBalance":20000,"dailyBalance":5000,"dailyQuota":5000,"dailyConsumed":0,"dailyCycleDate":"2026-12-16"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"code":"000000","data":{"balance":20000,"dailyBalance":5000,"availableBalance":25000}}`)
	}))
	defer legacy.Close()

	c := NewClient(legacy.URL, "2.0.0", "", 5*time.Second)
	c.WorkspaceBase = "http://127.0.0.1:1" // 打不通
	q, err := c.Quota(context.Background(), "sess")
	if err != nil {
		t.Fatalf("2.0 不可用不应让 Quota 失败: %v", err)
	}
	if q.Workspace {
		t.Error("Workspace 应为 false（已降级到 0.9）")
	}
	if q.Daily == nil || *q.Daily != 5000 {
		t.Errorf("降级后应沿用 0.9 的 dailyBalance=5000，实际 %v", q.Daily)
	}
}
