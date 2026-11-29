package bridgeserver

// 本文件是与 SDK StdioServer 的整机差分测试：同一个桩适配器先后接在 SDK 的 StdioServer 与本包的 Server 上，
// 逐条发送相同的请求，比较两边写出的行（逐字节）与适配器收到的参数。并发的 waitForRun 与带错误码的错误是本包
// 有意与 SDK 不同的行为，不在比较范围内，分别由 server_test.go 中的测试覆盖。

import (
	"context"
	"errors"
	"math"
	"reflect"
	"regexp"
	"testing"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

// uuidPattern 匹配 UUID v4 字符串。
var uuidPattern = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}`)

// 编译期确认 fullAdapter 实现了 SDK 方法表中的全部可选接口（goldenAdapter 已实现其余的）。
var (
	_ pluginbridge.SessionStarter          = (*fullAdapter)(nil)
	_ pluginbridge.DraftController         = (*fullAdapter)(nil)
	_ pluginbridge.DraftStarter            = (*fullAdapter)(nil)
	_ pluginbridge.HistoryReader           = (*fullAdapter)(nil)
	_ pluginbridge.AgentUsageReader        = (*fullAdapter)(nil)
	_ pluginbridge.StatusReader            = (*fullAdapter)(nil)
	_ pluginbridge.ManagedTerminalLauncher = (*fullAdapter)(nil)
	_ pluginbridge.PluginWideSubscriber    = (*fullAdapter)(nil)
)

// fullAdapter 在 goldenAdapter 之上补齐 SDK 方法表中其余的可选接口，每次调用返回 set 设置的结果并记录参数。
type fullAdapter struct{ goldenAdapter }

func (a *fullAdapter) StartSessionWithMessage(_ context.Context, req pluginbridge.StartSessionWithMessageRequest) (pluginbridge.StartSessionWithMessageResult, error) {
	return take[pluginbridge.StartSessionWithMessageResult](&a.goldenAdapter, req)
}

func (a *fullAdapter) ControlDraft(_ context.Context, req pluginbridge.DraftControlRequest) (pluginbridge.DraftControlResult, error) {
	return take[pluginbridge.DraftControlResult](&a.goldenAdapter, req)
}

func (a *fullAdapter) StartDraftWithMessage(_ context.Context, req pluginbridge.StartDraftWithMessageRequest) (pluginbridge.StartSessionWithMessageResult, error) {
	return take[pluginbridge.StartSessionWithMessageResult](&a.goldenAdapter, req)
}

func (a *fullAdapter) ReadHistory(_ context.Context, session pluginbridge.NativeSession, limit int) ([]pluginbridge.HistoryMessage, error) {
	return take[[]pluginbridge.HistoryMessage](&a.goldenAdapter, session, limit)
}

func (a *fullAdapter) ReadAgentUsage(context.Context) (*pluginbridge.AgentUsage, error) {
	return take[*pluginbridge.AgentUsage](&a.goldenAdapter)
}

func (a *fullAdapter) ReadStatus(_ context.Context, session pluginbridge.NativeSession, runID string) (pluginbridge.RunStatus, error) {
	return take[pluginbridge.RunStatus](&a.goldenAdapter, session, runID)
}

func (a *fullAdapter) OpenManagedTerminal(_ context.Context, req pluginbridge.ManagedTerminalRequest) (pluginbridge.ManagedTerminalResult, error) {
	return take[pluginbridge.ManagedTerminalResult](&a.goldenAdapter, req)
}

func (a *fullAdapter) SubscribePlugin(context.Context) (<-chan pluginbridge.PluginEvent, error) {
	return take[chan pluginbridge.PluginEvent](&a.goldenAdapter)
}

// diffPair 把同一个适配器同时接在 SDK 的 StdioServer 与本包的 Server 上。
type diffPair struct {
	adapter *fullAdapter
	sdk     *sdkHarness
	ours    *serverHarness
}

// call 把同一请求先后交给 SDK 与本包，适配器每次都返回 result 与 err；比较两边的响应行与适配器收到的参数。
func (p *diffPair) call(t *testing.T, request string, result any, err error) []byte {
	t.Helper()
	p.adapter.set(result, err)
	sdkLine := p.sdk.call(t, request)
	sdkCalls, sdkArgs := p.adapter.received()
	p.adapter.set(result, err)
	ourLine := p.ours.call(t, request)
	ourCalls, ourArgs := p.adapter.received()
	assertSameLine(t, sdkLine, ourLine)
	if sdkCalls != ourCalls || !reflect.DeepEqual(sdkArgs, ourArgs) {
		t.Fatalf("适配器收到的调用不一致\nSDK ：%d 次 %#v\n本包：%d 次 %#v", sdkCalls, sdkArgs, ourCalls, ourArgs)
	}
	return ourLine
}

// TestServerMatchesSDKEndToEnd 覆盖 SDK 方法表中的每个方法：参数解码（含 controlSession 与 controlDraft 的不透明
// target、缺省时补为空 map 的 metadata）、载荷编码、普通错误与 encode_error、被忽略的参数、无法解析的请求行、
// 订阅与历史流的确认和事件、未提供 ID 时生成的 UUID、未知的流 ID，以及 adapter.close。
// 覆盖：需求 6.3、6.5
func TestServerMatchesSDKEndToEnd(t *testing.T) {
	adapter := &fullAdapter{}
	pair := &diffPair{
		adapter: adapter,
		sdk:     startSDKHarness(t, adapter),
		ours:    startServer(t, &Server{Adapter: adapter, Redactor: redact.New()}),
	}
	session := `"session":` + goldenSessionJSON
	message := `"message":{"prism_message_id":"pm-1","text":"你好 <b>&</b>","attachments":[{"name":"照片.png","mime_type":"image/png","local_path":"D:\\workspace\\tmp\\photo.png"}],"source_device":"glasses","timestamp":"2026-08-05T08:30:15.123456789+08:00","metadata":{"request_id":"r-1"}}`
	startResult := pluginbridge.StartSessionWithMessageResult{
		Session:    goldenNativeSession(),
		Receipt:    pluginbridge.SendReceipt{NativeMessageID: "run-1", CanonicalNativeSessionID: goldenSessionID, Accepted: true, Visible: true, Detail: "Kiro 已受理"},
		Visibility: pluginbridge.VisibilityResult{Visible: true, Marker: "prism-marker-1", CheckedAt: goldenTime},
	}

	steps := []struct {
		name    string
		request string
		result  any
		err     error
	}{
		{"probe", `{"id":"d-probe","method":"adapter.probe","params":{}}`, goldenCapabilityReady(), nil},
		{"probe 需要登录", `{"id":"d-probe-login","method":"adapter.probe"}`, goldenCapabilityNeedsLogin(), nil},
		{"probe 忽略不合规的 params", `{"id":"d-probe-pascal","method":"adapter.probe","params":{"PluginID":"x"}}`, goldenCapabilityReady(), nil},
		{"discover", `{"id":"d-discover","method":"adapter.discover","params":{}}`, pluginbridge.DiscoveryResult{PluginID: "kiro", Surface: "kiro-cli", Endpoint: "stdio", ProcessID: 4242, SessionHints: map[string]string{"cliVersion": "3.7.0"}, Verified: true, Detail: "已连接 Kiro CLI 3.7.0"}, nil},
		{"listSessions", `{"id":"d-list","method":"adapter.listSessions","params":{}}`, goldenSessionHints(), nil},
		{"listSessions 返回 nil", `{"id":"d-list-nil","method":"adapter.listSessions"}`, []pluginbridge.NativeSessionHint(nil), nil},
		{"attachSession", `{"id":"d-attach","method":"adapter.attachSession","params":{"prism_conversation_id":"conv-1","plugin_id":"kiro","native_session_id":"` + goldenSessionID + `","cwd":"D:\\workspace\\demo","metadata":{"request_id":"r-2"}}}`, goldenNativeSession(), nil},
		{"openDraft", `{"id":"d-draft","method":"adapter.openDraft","params":{"draft_id":"draft-1","plugin_id":"kiro","cwd":"D:\\workspace\\demo","source_device":"glasses"}}`, pluginbridge.DraftOpenResult{DraftID: "draft-1", Cwd: `D:\workspace\demo`, Controls: map[string]any{"model": map[string]any{"current": "auto"}}, DraftFingerprint: "fp-1"}, nil},
		{"controlDraft 带 target 与 metadata", `{"id":"d-cdraft","method":"adapter.controlDraft","params":{"draft_id":"draft-1","plugin_id":"kiro","action":"plan.set","target":{"enabled":true,"menu_session_id":"m-1","revision":9007199254740993},"metadata":{"request_id":"r-3","runtime":{"menu_session_id":"m-1"}}}}`, pluginbridge.DraftControlResult{DraftID: "draft-1", Cwd: `D:\workspace\demo`, Controls: map[string]any{"plan_mode": map[string]any{"enabled": true}}}, nil},
		{"controlDraft 缺少 metadata", `{"id":"d-cdraft-bare","method":"adapter.controlDraft","params":{"draft_id":"draft-1","action":"model.switch","target":"auto"}}`, pluginbridge.DraftControlResult{DraftID: "draft-1"}, nil},
		{"controlDraft 的 metadata 为空对象", `{"id":"d-cdraft-empty","method":"adapter.controlDraft","params":{"draft_id":"draft-1","action":"model.switch","metadata":{}}}`, pluginbridge.DraftControlResult{DraftID: "draft-1"}, nil},
		{"startDraftWithMessage", `{"id":"d-sdraft","method":"adapter.startDraftWithMessage","params":{"draft_id":"draft-1","plugin_id":"kiro","cwd":"D:\\workspace\\demo",` + message + `,"source_device":"glasses","metadata":{"request_id":"r-4"}}}`, startResult, nil},
		{"startSessionWithMessage", `{"id":"d-start","method":"adapter.startSessionWithMessage","params":{"plugin_id":"kiro","cwd":"D:\\workspace\\demo",` + message + `}}`, startResult, nil},
		{"send", `{"id":"d-send","method":"adapter.send","params":{` + session + `,` + message + `}}`, pluginbridge.SendReceipt{NativeMessageID: "run-1", CanonicalNativeSessionID: goldenSessionID, CanonicalNativeThreadID: goldenSessionID, Accepted: true, Visible: true, Detail: "Kiro 已受理"}, nil},
		{"send 返回普通错误", `{"id":"d-send-err","method":"adapter.send","params":{` + session + `,"message":{"text":"你好"}}}`, nil, errors.New(`发送失败：路径 "D:\workspace\demo" <不可用> & 'x'`)},
		{"send 参数类型错误", `{"id":"d-send-type","method":"adapter.send","params":{"session":{"plugin_id":1}}}`, nil, nil},
		{"readDetail", `{"id":"d-detail","method":"adapter.readDetail","params":{` + session + `}}`, goldenDetail(), nil},
		{"readDetail 载荷含 NaN", `{"id":"d-detail-nan","method":"adapter.readDetail","params":null}`, map[string]any{"ratio": math.NaN()}, nil},
		{"controlSession", `{"id":"d-control","method":"adapter.controlSession","params":{"prism_conversation_id":"conv-1","plugin_id":"kiro","source_device":"mobile",` + session + `,"action":"composer.control.apply","target":{"option_id":"opaque","items":[1,"a",null]},"metadata":{"request_id":"request-1"}}}`, pluginbridge.ControlSessionResult{OK: true, Action: "composer.control.apply", ThreadID: goldenSessionID, Details: map[string]any{"currentModel": "auto"}, DetailsConfirmed: true}, nil},
		{"controlSession 缺少 metadata", `{"id":"d-control-bare","method":"adapter.controlSession","params":{` + session + `,"action":"rename","name":"新标题"}}`, pluginbridge.ControlSessionResult{OK: true, Action: "rename"}, nil},
		{"resolveApproval", `{"id":"d-resolve","method":"adapter.resolveApproval","params":{"plugin_id":"kiro",` + session + `,"approval_request_id":"appr-1","action_id":"allow_once","input":"只在当前目录","metadata":{"k":"v"}}}`, nil, nil},
		{"resolveApproval 返回错误", `{"id":"d-resolve-err","method":"adapter.resolveApproval","params":{` + session + `,"approval_request_id":"appr-2","action_id":"reject_once"}}`, nil, errors.New("审批请求已失效")},
		{"interrupt", `{"id":"d-interrupt","method":"adapter.interrupt","params":{` + session + `,"task_id":"run-1"}}`, nil, nil},
		{"interrupt 返回错误", `{"id":"d-interrupt-err","method":"adapter.interrupt","params":{` + session + `}}`, nil, errors.New("没有进行中的任务")},
		{"verifyVisibility", `{"id":"d-visible","method":"adapter.verifyVisibility","params":{` + session + `,"marker":"prism-marker-1"}}`, pluginbridge.VisibilityResult{Visible: true, Marker: "prism-marker-1", Evidence: "用户消息包含标记", CheckedAt: goldenTime}, nil},
		{"waitForRun", `{"id":"d-wait","method":"adapter.waitForRun","params":{` + session + `,"run_id":"run-1"}}`, goldenRunEvent(), nil},
		{"waitForRun 返回错误", `{"id":"d-wait-err","method":"adapter.waitForRun","params":{` + session + `,"run_id":"run-x"}}`, nil, errors.New("Run_ID run-x 不存在")},
		{"readHistory", `{"id":"d-history-old","method":"adapter.readHistory","params":{` + session + `,"limit":5}}`, []pluginbridge.HistoryMessage{{ID: "m-1", Role: "user", Type: "message", Content: "你好", Status: "completed", CreatedAt: goldenTime}}, nil},
		{"readAgentUsage 返回 nil", `{"id":"d-usage-nil","method":"adapter.readAgentUsage","params":{}}`, (*pluginbridge.AgentUsage)(nil), nil},
		{"readAgentUsage", `{"id":"d-usage","method":"adapter.readAgentUsage","params":{}}`, &pluginbridge.AgentUsage{FiveHour: &pluginbridge.AgentUsageFiveHour{UsedPercent: 42, WindowMinutes: 300}, UpdatedAt: 1754352615}, nil},
		{"readStatus", `{"id":"d-status","method":"adapter.readStatus","params":{` + session + `,"run_id":"run-1"}}`, pluginbridge.RunStatus{Status: "running", Phase: map[string]any{"kind": "tool"}, Steps: []map[string]any{{"title": "运行命令"}}, DurationMS: 1500}, nil},
		{"openManagedTerminal", `{"id":"d-terminal","method":"adapter.openManagedTerminal","params":{"plugin_id":"kiro","cwd":"D:\\workspace\\demo","native_session_id":"` + goldenSessionID + `"}}`, pluginbridge.ManagedTerminalResult{OK: true, Message: "已打开"}, nil},
		{"subscribe 返回错误", `{"id":"d-sub-err","method":"adapter.subscribe","params":{"subscription_id":"sub-x",` + session + `}}`, nil, errors.New("订阅失败")},
		{"readHistoryStream 返回错误", `{"id":"d-hs-err","method":"adapter.readHistoryStream","params":{` + session + `,"request":{"stream_id":"stream-x","limit":20}}}`, nil, errors.New("读取历史失败")},
		{"unsubscribe 未知订阅", `{"id":"d-unsub-unknown","method":"adapter.unsubscribe","params":{"subscription_id":"nope"}}`, nil, nil},
		{"cancelHistoryStream 未知历史流", `{"id":"d-cancel-unknown","method":"adapter.cancelHistoryStream","params":{"stream_id":"nope"}}`, nil, nil},
		{"未知方法", `{"id":"d-unknown","method":"adapter.ackEvent","params":{}}`, nil, nil},
	}
	for _, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			pair.call(t, step.request, step.result, step.err)
		})
	}

	t.Run("无法解析的请求行不产生输出", func(t *testing.T) {
		for _, line := range []string{"", "not json", `[]`, `{"id":1,"method":"adapter.probe"}`, `{"id":"x","method":"adapter.probe"} 多余内容`} {
			pair.sdk.send(t, line)
			pair.ours.send(t, line)
		}
		pair.call(t, `{"id":"d-after-invalid","method":"adapter.probe"}`, goldenCapabilityReady(), nil)
	})

	events := []pluginbridge.PluginEvent{
		{ID: "evt-1", Type: "run.progress", Status: "running", Summary: "正在运行 <npm test>", Payload: map[string]any{"toolCallId": "call-1", "native_session": map[string]any{"plugin_id": "kiro"}}, CreatedAt: goldenTime},
		{ID: "evt-2", Type: "approval.required", Status: "waiting_approval", Summary: "等待审批", Payload: map[string]any{"approval_request_id": "appr-1"}, CreatedAt: time.Date(2026, 8, 5, 0, 0, 1, 0, time.UTC)},
	}
	// pluginStream 打开一个订阅：两边各拿到一个新的 channel，确认响应、随后的每个事件与关闭的响应逐字节一致。
	pluginStream := func(t *testing.T, open, closeRequest string) {
		t.Helper()
		sdkEvents, ourEvents := make(chan pluginbridge.PluginEvent), make(chan pluginbridge.PluginEvent)
		adapter.set(sdkEvents, nil)
		sdkAck := pair.sdk.call(t, open)
		adapter.set(ourEvents, nil)
		ourAck := pair.ours.call(t, open)
		assertSameLine(t, sdkAck, ourAck)
		for _, event := range events {
			sdkEvents <- event
			sdkLine := pair.sdk.next(t)
			ourEvents <- event
			assertSameLine(t, sdkLine, pair.ours.next(t))
		}
		assertSameLine(t, pair.sdk.call(t, closeRequest), pair.ours.call(t, closeRequest))
	}
	t.Run("subscribe 与 unsubscribe", func(t *testing.T) {
		pluginStream(t, `{"id":"d-sub","method":"adapter.subscribe","params":{"subscription_id":"sub-1",`+session+`}}`,
			`{"id":"d-unsub","method":"adapter.unsubscribe","params":{"subscription_id":"sub-1"}}`)
	})
	t.Run("subscribePlugin 与 unsubscribe", func(t *testing.T) {
		pluginStream(t, `{"id":"d-wide","method":"adapter.subscribePlugin","params":{"subscription_id":"wide-1"}}`,
			`{"id":"d-unwide","method":"adapter.unsubscribe","params":{"subscription_id":"wide-1"}}`)
	})

	t.Run("readHistoryStream 与 cancelHistoryStream", func(t *testing.T) {
		open := `{"id":"d-hs","method":"adapter.readHistoryStream","params":{` + session + `,"request":{"stream_id":"stream-1","limit":20,"live":true}}}`
		sdkEvents, ourEvents := make(chan pluginbridge.HistoryStreamEvent), make(chan pluginbridge.HistoryStreamEvent)
		adapter.set(sdkEvents, nil)
		sdkAck := pair.sdk.call(t, open)
		_, sdkArgs := adapter.received()
		adapter.set(ourEvents, nil)
		ourAck := pair.ours.call(t, open)
		_, ourArgs := adapter.received()
		assertSameLine(t, sdkAck, ourAck)
		if !reflect.DeepEqual(sdkArgs, ourArgs) {
			t.Fatalf("readHistoryStream 的参数不一致\nSDK ：%#v\n本包：%#v", sdkArgs, ourArgs)
		}
		for _, event := range []pluginbridge.HistoryStreamEvent{
			{StreamID: "adapter-own-id", Type: "turn", Source: "initial", Operation: "append", Turn: &pluginbridge.HistoryTurn{TurnID: "turn-1", OrderKey: "0001", Revision: 1, Messages: []pluginbridge.HistoryMessage{{ID: "m-1", Role: "user", Content: "你好", CreatedAt: goldenTime}}}},
			{Type: "end", Source: "initial"},
		} {
			sdkEvents <- event
			sdkLine := pair.sdk.next(t)
			ourEvents <- event
			assertSameLine(t, sdkLine, pair.ours.next(t))
		}
		cancelRequest := `{"id":"d-hs-cancel","method":"adapter.cancelHistoryStream","params":{"stream_id":"stream-1"}}`
		assertSameLine(t, pair.sdk.call(t, cancelRequest), pair.ours.call(t, cancelRequest))
	})

	t.Run("未提供 ID 时生成 UUID", func(t *testing.T) {
		normalize := func(line []byte) []byte { return uuidPattern.ReplaceAll(line, []byte("<uuid>")) }
		const closed = `{"id":"d-auto-close","ok":true,"payload":{"ok":true}}` + "\n"
		for _, tc := range []struct{ open, closeMethod, closeKey string }{
			{`{"id":"d-sub-auto","method":"adapter.subscribe","params":{` + session + `}}`, "adapter.unsubscribe", "subscription_id"},
			{`{"id":"d-hs-auto","method":"adapter.readHistoryStream","params":{` + session + `,"request":{"limit":5}}}`, "adapter.cancelHistoryStream", "stream_id"},
		} {
			adapter.set(nil, nil)
			sdkAck := pair.sdk.call(t, tc.open)
			adapter.set(nil, nil)
			ourAck := pair.ours.call(t, tc.open)
			assertSameLine(t, normalize(sdkAck), normalize(ourAck))
			sdkID, ourID := uuidPattern.Find(sdkAck), uuidPattern.Find(ourAck)
			if sdkID == nil || ourID == nil {
				t.Fatalf("确认中缺少生成的 UUID\nSDK ：%s本包：%s", sdkAck, ourAck)
			}
			closeRequest := func(id []byte) string {
				return `{"id":"d-auto-close","method":"` + tc.closeMethod + `","params":{"` + tc.closeKey + `":"` + string(id) + `"}}`
			}
			if got := pair.sdk.call(t, closeRequest(sdkID)); string(got) != closed {
				t.Fatalf("SDK 关闭自动生成 ID 的流失败：%s", got)
			}
			if got := pair.ours.call(t, closeRequest(ourID)); string(got) != closed {
				t.Fatalf("关闭自动生成 ID 的流失败：%s", got)
			}
		}
	})

	t.Run("adapter.close", func(t *testing.T) {
		pair.call(t, `{"id":"d-close","method":"adapter.close","params":{}}`, nil, nil)
	})
}
