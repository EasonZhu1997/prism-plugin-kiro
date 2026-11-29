package bridgeserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"
)

// TestEncodeErrorResponseUsesErrorCode 检查错误信封的 error.code：NewError 创建的错误（包括经 %w 包装后）
// 写入自己的错误码，其余错误与 SDK 一致使用 adapter_error。
// 覆盖：需求 6.3（错误信封的 code 字段；session_in_use 与 session_busy 供需求 9.4、10.8 使用）
func TestEncodeErrorResponseUsesErrorCode(t *testing.T) {
	const inUse = "该会话正由其他 Kiro 客户端（Kiro IDE）打开，请先在那边关闭该会话，或在 Prism 中新建会话"
	cases := []struct {
		name     string
		err      error
		wantCode string
		wantLine string
	}{
		{
			name:     "session_in_use",
			err:      NewError(CodeSessionInUse, inUse),
			wantCode: CodeSessionInUse,
			wantLine: `{"id":"req-1","ok":false,"error":{"code":"session_in_use","message":"` + inUse + `"}}` + "\n",
		},
		{
			name:     "经 %w 包装的 session_busy",
			err:      fmt.Errorf("发送失败：%w", NewError(CodeSessionBusy, "会话正在执行任务，请等待结束或先中断")),
			wantCode: CodeSessionBusy,
			wantLine: `{"id":"req-1","ok":false,"error":{"code":"session_busy","message":"发送失败：会话正在执行任务，请等待结束或先中断"}}` + "\n",
		},
		{
			name:     "错误码为空白时使用 adapter_error",
			err:      NewError("  ", "未知原因"),
			wantCode: CodeAdapterError,
			wantLine: `{"id":"req-1","ok":false,"error":{"code":"adapter_error","message":"未知原因"}}` + "\n",
		},
		{
			name:     "普通错误使用 adapter_error",
			err:      errors.New("普通错误 <x>"),
			wantCode: CodeAdapterError,
			wantLine: `{"id":"req-1","ok":false,"error":{"code":"adapter_error","message":"普通错误 \u003cx\u003e"}}` + "\n",
		},
		{
			name:     "nil 错误只写错误码",
			err:      nil,
			wantCode: CodeAdapterError,
			wantLine: `{"id":"req-1","ok":false,"error":{"code":"adapter_error"}}` + "\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := CodeOf(tc.err); got != tc.wantCode {
				t.Fatalf("CodeOf = %q，应为 %q", got, tc.wantCode)
			}
			if got := string(EncodeErrorResponse("req-1", tc.err)); got != tc.wantLine {
				t.Fatalf("EncodeErrorResponse =\n%s应为\n%s", got, tc.wantLine)
			}
		})
	}
}

// TestEncodePluginEventFillsZeroCreatedAt 检查 CreatedAt 为零值的事件与 SDK 一样填入当前 UTC 时间。
// 覆盖：需求 6.3
func TestEncodePluginEventFillsZeroCreatedAt(t *testing.T) {
	line, err := EncodePluginEvent("sub-1", pluginbridge.PluginEvent{ID: "evt-1", Type: "run.started", Status: "running"})
	if err != nil {
		t.Fatalf("EncodePluginEvent 失败：%v", err)
	}
	var envelope struct {
		Event   string `json:"event"`
		Payload struct {
			SubscriptionID string `json:"subscription_id"`
			Event          struct {
				CreatedAt string `json:"created_at"`
			} `json:"event"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(line, &envelope); err != nil {
		t.Fatalf("事件行无法解析：%v（%s）", err, line)
	}
	if envelope.Event != EventPluginEvent || envelope.Payload.SubscriptionID != "sub-1" {
		t.Fatalf("事件信封不正确：%s", line)
	}
	createdAt, err := time.Parse(time.RFC3339Nano, envelope.Payload.Event.CreatedAt)
	if err != nil {
		t.Fatalf("created_at 不是 RFC 3339 时间：%q", envelope.Payload.Event.CreatedAt)
	}
	if createdAt.Location() != time.UTC {
		t.Fatalf("created_at 应为 UTC 时间：%q", envelope.Payload.Event.CreatedAt)
	}
	if drift := time.Since(createdAt); drift < -time.Second || drift > time.Minute {
		t.Fatalf("created_at 应为当前时间，实际相差 %v", drift)
	}
}

// TestSnakeWireKey 列出 SDK snake_case 规则的典型转换；规则与 SDK 一致由 wire_golden_test.go 的差分测试证明。
// 覆盖：需求 6.3
func TestSnakeWireKey(t *testing.T) {
	cases := map[string]string{
		"PluginID":                   "plugin_id",
		"CanStartSessionWithMessage": "can_start_session_with_message",
		"MIMEType":                   "mime_type",
		"HTTPStatus":                 "http_status",
		"URLs":                       "ur_ls",
		"DurationMS":                 "duration_ms",
		"already_snake":              "already_snake",
		"x1Y":                        "x1y",
		"ÉcoleID":                    "école_id",
		"":                           "",
	}
	for key, want := range cases {
		if got := snakeWireKey(key); got != want {
			t.Errorf("snakeWireKey(%q) = %q，应为 %q", key, got, want)
		}
	}
}
