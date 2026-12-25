package server

import (
	"net/http/httptest"
	"testing"
)

// TestHeaderExtrasDefaults 归属头默认值：原生客户端每条执行类请求都会带
// X-Loomy-Request-Purpose / ChatId / MsgId / TurnId；客户端没给时网关补齐。
func TestHeaderExtrasDefaults(t *testing.T) {
	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	payload := map[string]any{"conversation_id": "conv-123"}
	ex := headerExtras(r, payload)

	if ex["X-Loomy-Request-Purpose"] != "chat.message" {
		t.Errorf("默认 purpose = %q，期望 chat.message", ex["X-Loomy-Request-Purpose"])
	}
	if ex["ChatId"] != "conv-123" {
		t.Errorf("ChatId 应从 conversation_id 派生，实际 %q", ex["ChatId"])
	}
	if len(ex["MsgId"]) < 16 || len(ex["TurnId"]) < 16 {
		t.Errorf("MsgId/TurnId 应自动生成 UUID，实际 %q / %q", ex["MsgId"], ex["TurnId"])
	}
	if ex["MsgId"] == ex["TurnId"] {
		t.Error("MsgId 与 TurnId 不应相同")
	}
}

// TestHeaderExtrasExplicitWins 客户端显式给的归属头与 purpose 优先，不被默认值覆盖。
func TestHeaderExtrasExplicitWins(t *testing.T) {
	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	payload := map[string]any{
		"chat_id":         "c1",
		"msg_id":          "m1",
		"turn_id":         "t1",
		"request_purpose": "kb.vision",
	}
	ex := headerExtras(r, payload)
	if ex["ChatId"] != "c1" || ex["MsgId"] != "m1" || ex["TurnId"] != "t1" {
		t.Errorf("显式归属头被覆盖: %+v", ex)
	}
	if ex["X-Loomy-Request-Purpose"] != "kb.vision" {
		t.Errorf("显式 purpose 被覆盖: %q", ex["X-Loomy-Request-Purpose"])
	}
}

// TestHeaderExtrasNoConversationStillGetsChatId 没有会话 id 时每次生成一个合法 ChatId。
func TestHeaderExtrasNoConversationStillGetsChatId(t *testing.T) {
	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	ex := headerExtras(r, map[string]any{})
	if len(ex["ChatId"]) < 16 {
		t.Fatalf("应生成 ChatId，实际 %q", ex["ChatId"])
	}
}
