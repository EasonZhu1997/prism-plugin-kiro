package bridgeserver

// 本文件是 snake_case 线边界的差分金样本测试：用桩适配器驱动 SDK 导出的 StdioServer，以 SDK 写出的行作为
// 金样本，与本包对同一载荷的编码逐字节比较；请求方向则比较 SDK 交给适配器的参数与本包的解码结果。
// sdkHarness 与 goldenAdapter 也可供服务端的整机差分测试复用。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"
)

// 编译期确认桩适配器实现了下列 SDK 接口；缺少任何一个时 SDK 会改为返回“未实现”错误。
var (
	_ pluginbridge.PluginAdapter     = (*goldenAdapter)(nil)
	_ pluginbridge.RunWaiter         = (*goldenAdapter)(nil)
	_ pluginbridge.SessionLister     = (*goldenAdapter)(nil)
	_ pluginbridge.SessionAttacher   = (*goldenAdapter)(nil)
	_ pluginbridge.DraftOpener       = (*goldenAdapter)(nil)
	_ pluginbridge.HistoryStreamer   = (*goldenAdapter)(nil)
	_ pluginbridge.DetailReader      = (*goldenAdapter)(nil)
	_ pluginbridge.SessionController = (*goldenAdapter)(nil)
	_ pluginbridge.ApprovalResolver  = (*goldenAdapter)(nil)
)

// goldenAdapter 是差分测试的桩适配器：每次调用返回 set 设置的结果与错误，并记录收到的参数。
type goldenAdapter struct {
	mu     sync.Mutex
	result any
	err    error
	calls  int
	args   []any
}

// set 设置之后调用的返回值，并清空调用记录。
func (a *goldenAdapter) set(result any, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.result, a.err, a.calls, a.args = result, err, 0, nil
}

// record 记录一次调用的参数，返回预设的结果与错误。
func (a *goldenAdapter) record(args ...any) (any, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls++
	a.args = args
	return a.result, a.err
}

// received 返回 set 之后的调用次数与最近一次调用的参数。
func (a *goldenAdapter) received() (int, []any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls, a.args
}

// take 记录一次调用，并把预设结果断言为该方法的返回类型；结果为 nil 时返回零值。
func take[T any](a *goldenAdapter, args ...any) (T, error) {
	result, err := a.record(args...)
	value, _ := result.(T)
	return value, err
}

func (a *goldenAdapter) ID() string { return "kiro" }

func (a *goldenAdapter) Probe(context.Context) (pluginbridge.Capability, error) {
	return take[pluginbridge.Capability](a)
}

func (a *goldenAdapter) Discover(context.Context) (pluginbridge.DiscoveryResult, error) {
	return take[pluginbridge.DiscoveryResult](a)
}

func (a *goldenAdapter) Send(_ context.Context, session pluginbridge.NativeSession, msg pluginbridge.InboundMessage) (pluginbridge.SendReceipt, error) {
	return take[pluginbridge.SendReceipt](a, session, msg)
}

func (a *goldenAdapter) Subscribe(_ context.Context, session pluginbridge.NativeSession) (<-chan pluginbridge.PluginEvent, error) {
	return take[chan pluginbridge.PluginEvent](a, session)
}

func (a *goldenAdapter) Interrupt(_ context.Context, session pluginbridge.NativeSession, taskID string) error {
	_, err := a.record(session, taskID)
	return err
}

func (a *goldenAdapter) VerifyVisibility(_ context.Context, session pluginbridge.NativeSession, marker string) (pluginbridge.VisibilityResult, error) {
	return take[pluginbridge.VisibilityResult](a, session, marker)
}

func (a *goldenAdapter) Close(context.Context) error { return nil }

func (a *goldenAdapter) WaitForRun(_ context.Context, session pluginbridge.NativeSession, runID string) (pluginbridge.PluginEvent, error) {
	return take[pluginbridge.PluginEvent](a, session, runID)
}

func (a *goldenAdapter) ListSessions(context.Context) ([]pluginbridge.NativeSessionHint, error) {
	return take[[]pluginbridge.NativeSessionHint](a)
}

func (a *goldenAdapter) AttachSession(_ context.Context, req pluginbridge.AttachSessionRequest) (pluginbridge.NativeSession, error) {
	return take[pluginbridge.NativeSession](a, req)
}

func (a *goldenAdapter) OpenDraft(_ context.Context, req pluginbridge.DraftOpenRequest) (pluginbridge.DraftOpenResult, error) {
	return take[pluginbridge.DraftOpenResult](a, req)
}

func (a *goldenAdapter) ReadHistoryStream(_ context.Context, session pluginbridge.NativeSession, req pluginbridge.HistoryStreamRequest) (<-chan pluginbridge.HistoryStreamEvent, error) {
	return take[chan pluginbridge.HistoryStreamEvent](a, session, req)
}

func (a *goldenAdapter) ReadDetail(_ context.Context, session pluginbridge.NativeSession) (map[string]any, error) {
	return take[map[string]any](a, session)
}

func (a *goldenAdapter) ControlSession(_ context.Context, req pluginbridge.ControlSessionRequest) (pluginbridge.ControlSessionResult, error) {
	return take[pluginbridge.ControlSessionResult](a, req)
}

func (a *goldenAdapter) ResolveApproval(_ context.Context, req pluginbridge.ApprovalResolutionRequest) error {
	_, err := a.record(req)
	return err
}

// sdkHarness 在进程内运行 SDK 导出的 StdioServer：测试经管道逐行写入请求，并逐行读取 SDK 写出的响应与事件。
type sdkHarness struct {
	in    *io.PipeWriter
	lines chan []byte
}

// startSDKHarness 启动 SDK 的 StdioServer；测试结束时关闭其 stdin、等待其退出，并确认没有未读取的输出行。
func startSDKHarness(t *testing.T, adapter pluginbridge.PluginAdapter) *sdkHarness {
	t.Helper()
	// SDK 的 Run 会校验该环境变量；固定为 SDK 实现的版本，避免受外部环境影响。
	t.Setenv("PRISM_PLUGIN_PROTOCOL_VERSION", pluginbridge.ProtocolVersion)
	inReader, inWriter := io.Pipe()
	outReader, outWriter := io.Pipe()
	server := &pluginbridge.StdioServer{Adapter: adapter, In: inReader, Out: outWriter}
	done := make(chan error, 1)
	go func() {
		err := server.Run(context.Background())
		// Run 返回后不再读取 stdin，关闭读端，让之后的写入立即失败而不是一直阻塞。
		_ = inReader.Close()
		_ = outWriter.Close()
		done <- err
	}()
	lines := make(chan []byte, 256)
	go func() {
		defer close(lines)
		reader := bufio.NewReader(outReader)
		for {
			line, err := reader.ReadBytes('\n')
			if len(line) > 0 {
				lines <- line
			}
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		_ = inWriter.Close()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("SDK StdioServer 退出时返回错误：%v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("SDK StdioServer 未在 5 秒内退出")
		}
		_ = outReader.Close()
		for line := range lines {
			t.Errorf("SDK StdioServer 写出了测试未读取的行：%s", line)
		}
	})
	return &sdkHarness{in: inWriter, lines: lines}
}

// send 写入一行请求（自动追加换行）。
func (h *sdkHarness) send(t *testing.T, request string) {
	t.Helper()
	if _, err := io.WriteString(h.in, request+"\n"); err != nil {
		t.Fatalf("向 SDK StdioServer 写入请求失败：%v", err)
	}
}

// next 返回 SDK 写出的下一行（含结尾换行）。
func (h *sdkHarness) next(t *testing.T) []byte {
	t.Helper()
	select {
	case line, ok := <-h.lines:
		if !ok {
			t.Fatal("SDK StdioServer 的输出已结束")
		}
		return line
	case <-time.After(5 * time.Second):
		t.Fatal("5 秒内没有读到 SDK StdioServer 的输出")
	}
	return nil
}

// call 写入一行请求并返回 SDK 写出的下一行。
func (h *sdkHarness) call(t *testing.T, request string) []byte {
	t.Helper()
	h.send(t, request)
	return h.next(t)
}

// ourResponse 按 SDK 的处理顺序用本包编码响应行：适配器出错时为失败响应；载荷无法编码时改写为 encode_error。
func ourResponse(id string, payload any, err error) []byte {
	if err != nil {
		return EncodeErrorResponse(id, err)
	}
	line, encodeErr := EncodeResponse(id, payload)
	if encodeErr != nil {
		return EncodeErrorResponse(id, NewError(CodeEncodeError, encodeErr.Error()))
	}
	return line
}

// assertSameLine 逐字节比较 SDK 写出的行与本包编码的行，不一致时给出第一个不同字节的位置。
func assertSameLine(t *testing.T, sdkLine, ourLine []byte) {
	t.Helper()
	if bytes.Equal(sdkLine, ourLine) {
		return
	}
	at := 0
	for at < len(sdkLine) && at < len(ourLine) && sdkLine[at] == ourLine[at] {
		at++
	}
	t.Fatalf("与 SDK 编码不一致（自第 %d 个字节起）\nSDK ：%q\n本包：%q", at, sdkLine, ourLine)
}

// assertFragments 确认 SDK 行中出现 contains 的每个片段、不出现 excludes 的任何片段，用来记录观察到的 SDK 编码细节。
func assertFragments(t *testing.T, line []byte, contains, excludes []string) {
	t.Helper()
	for _, fragment := range contains {
		if !bytes.Contains(line, []byte(fragment)) {
			t.Errorf("SDK 输出中缺少片段 %q：%s", fragment, line)
		}
	}
	for _, fragment := range excludes {
		if bytes.Contains(line, []byte(fragment)) {
			t.Errorf("SDK 输出中不应出现片段 %q：%s", fragment, line)
		}
	}
}

// 金样本数据只使用占位的会话 ID 与路径，不含任何真实用户数据。
const (
	goldenSessionID  = "sess_00000000-0000-4000-8000-000000000001"
	goldenSession2ID = "sess_00000000-0000-4000-8000-000000000002"
	// goldenSessionJSON 是请求中 session 参数的线上形状。
	goldenSessionJSON = `{"plugin_id":"kiro","native_session_id":"sess_00000000-0000-4000-8000-000000000001","native_thread_id":"sess_00000000-0000-4000-8000-000000000001","surface":"kiro-cli","endpoint":"stdio","cwd":"D:\\workspace\\demo","visible":true}`
)

// goldenTime 带纳秒与非 UTC 时区，用来检查时间按 RFC 3339 原样写出。
var goldenTime = time.Date(2026, 8, 5, 8, 30, 15, 123456789, time.FixedZone("CST", 8*60*60))

func goldenNativeSession() pluginbridge.NativeSession {
	return pluginbridge.NativeSession{
		PluginID:        "kiro",
		NativeSessionID: goldenSessionID,
		NativeThreadID:  goldenSessionID,
		Surface:         "kiro-cli",
		Endpoint:        "stdio",
		Cwd:             `D:\workspace\demo`,
		Visible:         true,
	}
}

// goldenCapabilityReady 是带 ready 诊断的 probe 结果。
func goldenCapabilityReady() pluginbridge.Capability {
	return pluginbridge.Capability{
		PluginID:                   "kiro",
		Available:                  true,
		NativeVisibleInput:         true,
		NativeVisibleOutput:        true,
		CanAttachSession:           true,
		CanStartSessionWithMessage: true,
		CanOpenDraft:               true,
		CanListSessions:            true,
		CanReadHistory:             true,
		CanInterrupt:               true,
		CanApproval:                true,
		CanForwardSync:             true,
		CanReverseSync:             true,
		CanWaitRun:                 true,
		CanControlSession:          true,
		IntegrationMode:            pluginbridge.IntegrationModeProtocolNative,
		VisibilitySurface:          "kiro-cli",
		Diagnostics: &pluginbridge.Diagnostic{
			State:         "ready",
			Component:     "Kiro CLI",
			ActualVersion: "3.7.0",
			Facts:         map[string]any{"installed": true, "running": true, "transport": "stdio", "transport_reachable": true},
		},
	}
}

// goldenCapabilityNeedsLogin 是需要登录时的 probe 结果：诊断的每个字段都有值，Facts 与 Metadata 含驼峰键，
// 文本含 HTML 字符与换行。
func goldenCapabilityNeedsLogin() pluginbridge.Capability {
	capability := goldenCapabilityReady()
	capability.Available = false
	capability.UnavailableReason = "需要登录 Kiro：请在终端运行 kiro-cli login 后重试"
	capability.Diagnostics = &pluginbridge.Diagnostic{
		State:           "needs_configuration",
		Code:            "auth_required",
		Summary:         "需要登录 Kiro",
		Detail:          "请在终端运行 `kiro-cli login`，完成后点击“重新检查”。<script>&</script>",
		Component:       "Kiro CLI",
		ActualVersion:   "3.7.0",
		RequiredVersion: ">=3.6.0",
		Actions:         []string{"recheck"},
		Facts:           map[string]any{"installed": true, "running": true, "transport": "stdio", "transport_reachable": false, "restartCount": 3, "backoffSeconds": 1.5},
		Stack:           "kiro.Supervisor.start\n\tinitialize",
		Metadata:        map[string]string{"cliPath": "~/.local/bin/kiro-cli", "source": "probe"},
	}
	return capability
}

// goldenSessionHints 是 listSessions 的结果：第一项的标题含 HTML 字符、U+2028 与无效 UTF-8，第二项各字段为零值。
func goldenSessionHints() []pluginbridge.NativeSessionHint {
	return []pluginbridge.NativeSessionHint{
		{
			PluginID:        "kiro",
			NativeSessionID: goldenSessionID,
			NativeThreadID:  goldenSessionID,
			Surface:         "kiro-cli",
			Endpoint:        "stdio",
			Cwd:             `D:\workspace\demo`,
			Title:           "修复 <登录> & \"会话\" 🚀\u2028第二行\xff",
			Active:          true,
			LastActivityAt:  goldenTime,
			Metadata:        map[string]string{"agentMode": "vibe", "source": "local"},
		},
		{
			PluginID:        "kiro",
			NativeSessionID: goldenSession2ID,
			NativeThreadID:  goldenSession2ID,
			Cwd:             "/srv/demo",
		},
	}
}

// goldenRunEvent 是 waitForRun 返回的终态事件：Payload 含嵌套对象与数组、驼峰键、超过 2^53 的整数、
// 需用指数表示的浮点数，以及动态 map 中的结构体值。
func goldenRunEvent() pluginbridge.PluginEvent {
	return pluginbridge.PluginEvent{
		ID:      "evt-run-1-completed",
		Type:    "run.completed",
		Status:  "completed",
		Summary: "已完成：<b>构建</b> & 测试",
		Payload: map[string]any{
			"run_id":     "run-1",
			"session_id": goldenSessionID,
			"native_session": map[string]any{
				"plugin_id":         "kiro",
				"native_session_id": goldenSessionID,
				"native_thread_id":  goldenSessionID,
				"cwd":               `D:\workspace\demo`,
			},
			"session_hint": map[string]any{
				"title":            "演示会话",
				"cwd":              `D:\workspace\demo`,
				"last_activity_at": goldenTime.Format(time.RFC3339Nano),
			},
			"detail_snapshot": map[string]any{
				"plugin_id": "kiro",
				"run":       map[string]any{"status": "completed", "run_id": "run-1"},
				"model_options": []any{
					map[string]any{"id": "auto", "label": "Auto"},
					map[string]any{"id": "claude-sonnet-4.5", "label": "Claude Sonnet 4.5"},
				},
			},
			"attachments":      []any{map[string]any{"name": "照片.png", "mime_type": "image/png", "kind": "image"}},
			"tokenCount":       int64(9007199254740993),
			"bigNumber":        1e21,
			"ratio":            0.1,
			"nested":           []any{[]any{1, 2}, nil, true, "x"},
			"attachedSession":  goldenNativeSession(),
			"emptyObject":      map[string]any{},
			"emptyStringSlice": []string{},
		},
		CreatedAt: goldenTime,
	}
}

// goldenDetail 是 readDetail 的结果，动态键覆盖 SDK snake_case 规则的各种情形（缩写、非 ASCII 字母、空键）。
func goldenDetail() map[string]any {
	return map[string]any{
		"conversation_id": goldenSessionID,
		"URLs":            []any{"https://example.com/a?x=1&y=<2>"},
		"HTTPStatus":      200,
		"MIMEType":        "image/png",
		"already_snake":   true,
		"ÉcoleID":         "é",
		"ΔeltaΩmega":      "希腊字母",
		"aǅb":             "标题大小写字母",
		"x1Y":             1,
		"ABC":             "全大写",
		"camelCase":       map[string]any{"innerKey": []any{map[string]any{"deepKey": nil}}},
		"":                "空键",
	}
}

// TestWireResponsesMatchSDK 用桩适配器驱动 SDK 的 StdioServer，把成功响应、错误响应与 encode_error 响应的
// 输出行和本包对同一载荷的编码逐字节比较。
// 覆盖：需求 6.3
func TestWireResponsesMatchSDK(t *testing.T) {
	adapter := &goldenAdapter{}
	sdk := startSDKHarness(t, adapter)

	cases := []struct {
		name     string
		id       string
		request  string
		result   any      // 桩适配器返回的结果
		err      error    // 桩适配器返回的错误
		payload  any      // 本包编码的载荷；SDK 对部分方法固定了载荷，例如 interrupt 为 {"ok":true}
		contains []string // SDK 行中应出现的片段
		excludes []string // SDK 行中不应出现的片段
	}{
		{
			name:    "probe 带 ready 诊断",
			id:      "probe-ready",
			request: `{"id":"probe-ready","method":"adapter.probe","params":{}}`,
			result:  goldenCapabilityReady(),
			payload: goldenCapabilityReady(),
			contains: []string{
				`{"id":"probe-ready","ok":true,"payload":{"available":true,"can_approval":true,`,
				`"diagnostics":{"actual_version":"3.7.0","component":"Kiro CLI","facts":{"installed":true,"running":true,"transport":"stdio","transport_reachable":true},"state":"ready"}`,
				`"can_open_managed_terminal":false`,
				`"unavailable_reason":""`,
			},
		},
		{
			name:    "probe 带需要登录的完整诊断",
			id:      "probe-login",
			request: `{"id":"probe-login","method":"adapter.probe"}`,
			result:  goldenCapabilityNeedsLogin(),
			payload: goldenCapabilityNeedsLogin(),
			contains: []string{
				`\u003cscript\u003e\u0026\u003c/script\u003e`,
				`"backoff_seconds":1.5`,
				`"restart_count":3`,
				`"metadata":{"cli_path":"~/.local/bin/kiro-cli","source":"probe"}`,
				`"stack":"kiro.Supervisor.start\n\tinitialize"`,
			},
		},
		{
			name:     "probe 不带诊断",
			id:       "probe-legacy",
			request:  `{"id":"probe-legacy","method":"adapter.probe","params":null}`,
			result:   pluginbridge.Capability{PluginID: "kiro", UnavailableReason: "未找到 Kiro CLI"},
			payload:  pluginbridge.Capability{PluginID: "kiro", UnavailableReason: "未找到 Kiro CLI"},
			excludes: []string{`"diagnostics"`},
		},
		{
			name:     "discover",
			id:       "discover-1",
			request:  `{"id":"discover-1","method":"adapter.discover","params":{}}`,
			result:   pluginbridge.DiscoveryResult{PluginID: "kiro", Surface: "kiro-cli", Endpoint: "stdio", ProcessID: 4242, SessionHints: map[string]string{"cliVersion": "3.7.0"}, Verified: true, Detail: "已连接 Kiro CLI 3.7.0"},
			payload:  pluginbridge.DiscoveryResult{PluginID: "kiro", Surface: "kiro-cli", Endpoint: "stdio", ProcessID: 4242, SessionHints: map[string]string{"cliVersion": "3.7.0"}, Verified: true, Detail: "已连接 Kiro CLI 3.7.0"},
			contains: []string{`"session_hints":{"cli_version":"3.7.0"}`},
		},
		{
			name:    "listSessions",
			id:      "list-1",
			request: `{"id":"list-1","method":"adapter.listSessions","params":{}}`,
			result:  goldenSessionHints(),
			payload: goldenSessionHints(),
			contains: []string{
				`"title":"修复 \u003c登录\u003e \u0026 \"会话\" 🚀\u2028第二行` + "\ufffd" + `"`,
				`"last_activity_at":"2026-08-05T08:30:15.123456789+08:00"`,
				`"metadata":{"agent_mode":"vibe","source":"local"}`,
				`"last_activity_at":"0001-01-01T00:00:00Z","metadata":null`,
			},
		},
		{
			name:     "listSessions 空列表",
			id:       "list-empty",
			request:  `{"id":"list-empty","method":"adapter.listSessions","params":{}}`,
			result:   []pluginbridge.NativeSessionHint{},
			payload:  []pluginbridge.NativeSessionHint{},
			contains: []string{`{"id":"list-empty","ok":true,"payload":[]}` + "\n"},
		},
		{
			name:     "listSessions 返回 nil",
			id:       "list-nil",
			request:  `{"id":"list-nil","method":"adapter.listSessions","params":{}}`,
			result:   []pluginbridge.NativeSessionHint(nil),
			payload:  []pluginbridge.NativeSessionHint(nil),
			contains: []string{`{"id":"list-nil","ok":true,"payload":null}` + "\n"},
		},
		{
			name:    "attachSession",
			id:      "attach-1",
			request: `{"id":"attach-1","method":"adapter.attachSession","params":{"native_session_id":"sess_00000000-0000-4000-8000-000000000001"}}`,
			result:  goldenNativeSession(),
			payload: goldenNativeSession(),
		},
		{
			name:     "send",
			id:       "send-1",
			request:  `{"id":"send-1","method":"adapter.send","params":{"session":` + goldenSessionJSON + `,"message":{"text":"你好"}}}`,
			result:   pluginbridge.SendReceipt{NativeMessageID: "run-1", CanonicalNativeSessionID: goldenSessionID, CanonicalNativeThreadID: goldenSessionID, Accepted: true, Visible: true, Detail: "Kiro 已受理"},
			payload:  pluginbridge.SendReceipt{NativeMessageID: "run-1", CanonicalNativeSessionID: goldenSessionID, CanonicalNativeThreadID: goldenSessionID, Accepted: true, Visible: true, Detail: "Kiro 已受理"},
			excludes: []string{`pending_confirmation`, `queue_pending`},
		},
		{
			name:    "waitForRun 终态事件",
			id:      "wait-1",
			request: `{"id":"wait-1","method":"adapter.waitForRun","params":{"session":` + goldenSessionJSON + `,"run_id":"run-1"}}`,
			result:  goldenRunEvent(),
			payload: goldenRunEvent(),
			contains: []string{
				`"payload":{"created_at":"2026-08-05T08:30:15.123456789+08:00","id":"evt-run-1-completed","payload":{"attached_session":{"cwd":"D:\\workspace\\demo","endpoint":"stdio",`,
				`"token_count":9007199254740992`,
				`"big_number":1e+21`,
				`"ratio":0.1`,
				`"nested":[[1,2],null,true,"x"]`,
				`"empty_object":{},"empty_string_slice":[]`,
				`"summary":"已完成：\u003cb\u003e构建\u003c/b\u003e \u0026 测试"`,
			},
		},
		{
			name:    "readDetail 动态键",
			id:      "detail-1",
			request: `{"id":"detail-1","method":"adapter.readDetail","params":{"session":` + goldenSessionJSON + `}}`,
			result:  goldenDetail(),
			payload: goldenDetail(),
			contains: []string{
				`"payload":{"":"空键","abc":"全大写",`,
				`"camel_case":{"inner_key":[{"deep_key":null}]}`,
				`"http_status":200`,
				`"mime_type":"image/png"`,
				`"ur_ls":["https://example.com/a?x=1\u0026y=\u003c2\u003e"]`,
				`"x1y":1`,
				`"école_id":"é"`,
				`"δelta_ωmega":"希腊字母"`,
				`"aǆb":"标题大小写字母"`,
			},
		},
		{
			name:    "controlSession",
			id:      "control-1",
			request: `{"id":"control-1","method":"adapter.controlSession","params":{"session":` + goldenSessionJSON + `,"action":"model.switch","target":{"option_id":"claude-sonnet-4.5"}}}`,
			result: pluginbridge.ControlSessionResult{
				OK: true, Action: "model.switch", ThreadID: goldenSessionID, ConversationID: "conv-hidden", Message: "已切换到 Claude Sonnet 4.5",
				Details: map[string]any{"plugin_id": "kiro", "current_model": "claude-sonnet-4.5", "primaryAction": "send"}, DetailsConfirmed: true,
			},
			payload: pluginbridge.ControlSessionResult{
				OK: true, Action: "model.switch", ThreadID: goldenSessionID, ConversationID: "conv-hidden", Message: "已切换到 Claude Sonnet 4.5",
				Details: map[string]any{"plugin_id": "kiro", "current_model": "claude-sonnet-4.5", "primaryAction": "send"}, DetailsConfirmed: true,
			},
			contains: []string{`"details":{"current_model":"claude-sonnet-4.5","plugin_id":"kiro","primary_action":"send"},"details_confirmed":true`},
			excludes: []string{`conv-hidden`},
		},
		{
			name:     "openDraft",
			id:       "draft-1",
			request:  `{"id":"draft-1","method":"adapter.openDraft","params":{"draft_id":"draft-1","plugin_id":"kiro","cwd":"D:\\workspace\\demo"}}`,
			result:   pluginbridge.DraftOpenResult{DraftID: "draft-1", Cwd: `D:\workspace\demo`, Controls: map[string]any{"model": map[string]any{"current": "auto"}, "plan_mode": map[string]any{"enabled": false}}, DraftFingerprint: "fp-1"},
			payload:  pluginbridge.DraftOpenResult{DraftID: "draft-1", Cwd: `D:\workspace\demo`, Controls: map[string]any{"model": map[string]any{"current": "auto"}, "plan_mode": map[string]any{"enabled": false}}, DraftFingerprint: "fp-1"},
			contains: []string{`"draft_fingerprint":"fp-1","draft_id":"draft-1"`},
		},
		{
			name:     "verifyVisibility",
			id:       "visible-1",
			request:  `{"id":"visible-1","method":"adapter.verifyVisibility","params":{"session":` + goldenSessionJSON + `,"marker":"prism-marker-1"}}`,
			result:   pluginbridge.VisibilityResult{Visible: true, Marker: "prism-marker-1", Evidence: "用户消息包含标记", CheckedAt: time.Date(2026, 8, 5, 0, 0, 0, 0, time.UTC)},
			payload:  pluginbridge.VisibilityResult{Visible: true, Marker: "prism-marker-1", Evidence: "用户消息包含标记", CheckedAt: time.Date(2026, 8, 5, 0, 0, 0, 0, time.UTC)},
			contains: []string{`"checked_at":"2026-08-05T00:00:00Z"`, `"failure_reason":""`},
		},
		{
			name:     "interrupt 成功",
			id:       "interrupt-1",
			request:  `{"id":"interrupt-1","method":"adapter.interrupt","params":{"session":` + goldenSessionJSON + `,"task_id":"run-1"}}`,
			payload:  map[string]any{"ok": true},
			contains: []string{`{"id":"interrupt-1","ok":true,"payload":{"ok":true}}` + "\n"},
		},
		{
			name:    "resolveApproval 成功",
			id:      "resolve-1",
			request: `{"id":"resolve-1","method":"adapter.resolveApproval","params":{"session":` + goldenSessionJSON + `,"approval_request_id":"appr-1","action_id":"allow_once"}}`,
			payload: map[string]any{"ok": true},
		},
		{
			name:     "send 返回普通错误",
			id:       "send-error",
			request:  `{"id":"send-error","method":"adapter.send","params":{"session":` + goldenSessionJSON + `,"message":{"text":"你好"}}}`,
			err:      errors.New(`发送失败：路径 "D:\workspace\demo" <不可用> & 'x'`),
			contains: []string{`{"id":"send-error","ok":false,"error":{"code":"adapter_error","message":"发送失败：路径 \"D:\\workspace\\demo\" \u003c不可用\u003e \u0026 'x'"}}` + "\n"},
		},
		{
			name:    "waitForRun 返回包装后的错误",
			id:      "wait-error",
			request: `{"id":"wait-error","method":"adapter.waitForRun","params":{"session":` + goldenSessionJSON + `,"run_id":"run-1"}}`,
			err:     fmt.Errorf("等待 Turn 结束失败：%w", context.DeadlineExceeded),
		},
		{
			name:     "interrupt 返回空消息的错误",
			id:       "interrupt-error",
			request:  `{"id":"interrupt-error","method":"adapter.interrupt","params":{"session":` + goldenSessionJSON + `}}`,
			err:      errors.New(""),
			contains: []string{`{"id":"interrupt-error","ok":false,"error":{"code":"adapter_error"}}` + "\n"},
		},
		{
			name:     "readDetail 载荷含 NaN 时为 encode_error",
			id:       "detail-nan",
			request:  `{"id":"detail-nan","method":"adapter.readDetail","params":{}}`,
			result:   map[string]any{"ratio": math.NaN()},
			payload:  map[string]any{"ratio": math.NaN()},
			contains: []string{`"error":{"code":"encode_error","message":"json: unsupported value: NaN"}`},
		},
		{
			name:    "waitForRun 时间超出范围时为 encode_error",
			id:      "wait-bad-time",
			request: `{"id":"wait-bad-time","method":"adapter.waitForRun","params":{}}`,
			result:  pluginbridge.PluginEvent{ID: "evt-bad", CreatedAt: time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)},
			payload: pluginbridge.PluginEvent{ID: "evt-bad", CreatedAt: time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)},
			// 错误文本来自 encoding/json 与 time 包，随 Go 版本变化，这里只核对错误码与关键字。
			contains: []string{`{"id":"wait-bad-time","ok":false,"error":{"code":"encode_error","message":"json: error calling MarshalJSON for type `, `year outside of range`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			adapter.set(tc.result, tc.err)
			got := sdk.call(t, tc.request)
			assertSameLine(t, got, ourResponse(tc.id, tc.payload, tc.err))
			assertFragments(t, got, tc.contains, tc.excludes)
		})
	}
}

// TestWireEventsMatchSDK 经 SDK 的 subscribe 与 readHistoryStream 取得 plugin.event 与 history.stream 事件行，
// 与本包对同一事件的编码逐字节比较；订阅与历史流的确认响应也一并比较。
// 覆盖：需求 6.3
func TestWireEventsMatchSDK(t *testing.T) {
	adapter := &goldenAdapter{}
	sdk := startSDKHarness(t, adapter)

	events := make(chan pluginbridge.PluginEvent)
	adapter.set(events, nil)
	got := sdk.call(t, `{"id":"subscribe-1","method":"adapter.subscribe","params":{"subscription_id":"sub-1","session":`+goldenSessionJSON+`}}`)
	assertSameLine(t, got, ourResponse("subscribe-1", map[string]any{"subscribed": true, "subscription_id": "sub-1"}, nil))
	assertFragments(t, got, []string{`{"id":"subscribe-1","ok":true,"payload":{"subscribed":true,"subscription_id":"sub-1"}}` + "\n"}, nil)

	pluginEvents := []pluginbridge.PluginEvent{
		{
			ID: "evt-1", Type: "run.progress", Status: "running", Summary: "正在运行 <npm test> & 构建",
			Payload: map[string]any{
				"run_id":         "run-1",
				"native_session": map[string]any{"plugin_id": "kiro", "native_session_id": goldenSessionID},
				"tool":           map[string]any{"toolCallId": "call-1", "title": "运行命令", "kind": "execute", "status": "running"},
			},
			CreatedAt: goldenTime,
		},
		{
			ID: "evt-2", Type: "approval.required", Status: "waiting_approval", Summary: "等待审批：执行 echo hi",
			Payload: map[string]any{
				"approval_request_id": "appr-1",
				"actions": []any{
					map[string]any{"id": "allow_once", "label": "允许一次"},
					map[string]any{"id": "reject_once", "label": "拒绝"},
				},
				"detail_snapshot": map[string]any{"approval": map[string]any{"status": "pending"}},
			},
			CreatedAt: time.Date(2026, 8, 5, 0, 0, 1, 0, time.UTC),
		},
	}
	var eventLines [][]byte
	for _, event := range pluginEvents {
		events <- event
		got := sdk.next(t)
		ours, err := EncodePluginEvent("sub-1", event)
		if err != nil {
			t.Fatalf("EncodePluginEvent 失败：%v", err)
		}
		assertSameLine(t, got, ours)
		eventLines = append(eventLines, got)
	}
	assertFragments(t, eventLines[0], []string{
		`{"event":"plugin.event","payload":{"event":{"created_at":"2026-08-05T08:30:15.123456789+08:00","id":"evt-1",`,
		`"tool":{"kind":"execute","status":"running","title":"运行命令","tool_call_id":"call-1"}`,
		`},"subscription_id":"sub-1"}}` + "\n",
	}, nil)
	close(events)

	history := make(chan pluginbridge.HistoryStreamEvent)
	adapter.set(history, nil)
	got = sdk.call(t, `{"id":"history-1","method":"adapter.readHistoryStream","params":{"session":`+goldenSessionJSON+`,"request":{"stream_id":"stream-1","limit":20,"live":true}}}`)
	assertSameLine(t, got, ourResponse("history-1", map[string]any{"stream_id": "stream-1"}, nil))

	historyEvents := []pluginbridge.HistoryStreamEvent{
		{
			// SDK 用请求中的 stream_id 改写事件自带的 StreamID。
			StreamID: "adapter-own-id", Type: "turn", Source: "initial", Operation: "append",
			Turn: &pluginbridge.HistoryTurn{
				TurnID: "turn-1", OrderKey: "0001", Revision: 1,
				Messages: []pluginbridge.HistoryMessage{
					{
						ID: "msg-user-1", Role: "user", Type: "message", Content: "请看这张图 <img>", Status: "completed",
						CreatedAt: goldenTime, UpdatedAt: goldenTime,
						Metadata: map[string]any{"attachments": []any{map[string]any{"name": "照片.png", "mime_type": "image/png", "kind": "image"}}},
					},
					{
						ID: "msg-agent-1", Role: "assistant", Type: "message", Content: "已完成 & 通过", Status: "completed",
						CreatedAt: goldenTime, UpdatedAt: goldenTime,
						Progress: &pluginbridge.HistoryProgress{
							Status: "completed", StartedAt: goldenTime,
							Steps: []pluginbridge.HistoryProgressStep{
								{ID: "step-1", Kind: "tool", CallID: "call-1", Title: "运行命令", Detail: "echo hi", Status: "completed", CreatedAt: goldenTime},
							},
						},
						Metadata: map[string]any{"possiblyRunningElsewhere": true},
					},
				},
			},
		},
		{Type: "end", Source: "initial"},
	}
	for _, event := range historyEvents {
		history <- event
		got := sdk.next(t)
		ours, err := EncodeHistoryStreamEvent("stream-1", event)
		if err != nil {
			t.Fatalf("EncodeHistoryStreamEvent 失败：%v", err)
		}
		assertSameLine(t, got, ours)
		if event.Type == "turn" {
			assertFragments(t, got, []string{
				`{"event":"history.stream","payload":{"operation":"append","source":"initial","stream_id":"stream-1","turn":{"messages":[`,
				`"completed_at":"0001-01-01T00:00:00Z"`,
				`"possibly_running_elsewhere":true`,
			}, []string{`adapter-own-id`})
		} else {
			assertFragments(t, got, []string{`{"event":"history.stream","payload":{"source":"initial","stream_id":"stream-1","type":"end"}}` + "\n"}, nil)
		}
	}

	// 第二个历史流以 error 事件结束（SDK 在 end 或 error 之后停止转发该流）。
	failing := make(chan pluginbridge.HistoryStreamEvent)
	adapter.set(failing, nil)
	got = sdk.call(t, `{"id":"history-2","method":"adapter.readHistoryStream","params":{"session":`+goldenSessionJSON+`,"request":{"stream_id":"stream-2","limit":5}}}`)
	assertSameLine(t, got, ourResponse("history-2", map[string]any{"stream_id": "stream-2"}, nil))
	errorEvent := pluginbridge.HistoryStreamEvent{Type: "error", Error: "读取历史失败：会话正由其他 Kiro 客户端打开", Retryable: true}
	failing <- errorEvent
	got = sdk.next(t)
	ours, err := EncodeHistoryStreamEvent("stream-2", errorEvent)
	if err != nil {
		t.Fatalf("EncodeHistoryStreamEvent 失败：%v", err)
	}
	assertSameLine(t, got, ours)
	assertFragments(t, got, []string{`{"event":"history.stream","payload":{"error":"读取历史失败：会话正由其他 Kiro 客户端打开","retryable":true,"stream_id":"stream-2","type":"error"}}` + "\n"}, nil)
}

// 以下参数结构体的字段与标签同 SDK StdioServer.handle 中各方法的匿名参数结构体，用于比较解码结果。
type (
	sdkSessionParams struct {
		Session pluginbridge.NativeSession `json:"Session"`
	}
	sdkSendParams struct {
		Session pluginbridge.NativeSession  `json:"Session"`
		Message pluginbridge.InboundMessage `json:"Message"`
	}
	sdkRunParams struct {
		Session pluginbridge.NativeSession `json:"Session"`
		RunID   string                     `json:"RunID"`
	}
	sdkInterruptParams struct {
		Session pluginbridge.NativeSession `json:"Session"`
		TaskID  string                     `json:"TaskID"`
	}
	sdkVisibilityParams struct {
		Session pluginbridge.NativeSession `json:"Session"`
		Marker  string                     `json:"Marker"`
	}
	sdkSubscribeParams struct {
		SubscriptionID string                     `json:"SubscriptionID"`
		Session        pluginbridge.NativeSession `json:"Session"`
	}
	sdkHistoryStreamParams struct {
		Session pluginbridge.NativeSession        `json:"Session"`
		Request pluginbridge.HistoryStreamRequest `json:"Request"`
	}
)

// TestWireDecodeMatchesSDK 把同一请求行分别交给 SDK 的 StdioServer 与本包的 DecodeRequest、DecodeParams，
// 比较 SDK 交给适配器的参数与本包解码出的参数。
// 覆盖：需求 6.3
func TestWireDecodeMatchesSDK(t *testing.T) {
	adapter := &goldenAdapter{}
	sdk := startSDKHarness(t, adapter)
	closedEvents := make(chan pluginbridge.PluginEvent)
	close(closedEvents)
	closedHistory := make(chan pluginbridge.HistoryStreamEvent)
	close(closedHistory)

	cases := []struct {
		name    string
		request string
		result  any
		decode  func(params json.RawMessage) ([]any, error) // 本包解码出的适配器参数，顺序同 SDK 的调用参数
	}{
		{
			name:    "send：会话、消息、附件、带时区的时间与 metadata",
			request: `{"id":"decode-send","method":"adapter.send","params":{"session":` + goldenSessionJSON + `,"message":{"prism_message_id":"pm-1","text":"你好 <b>&</b>\u2028","attachments":[{"name":"照片.png","mime_type":"image/png","local_path":"D:\\workspace\\tmp\\photo.png"}],"source_device":"glasses","timestamp":"2026-08-05T08:30:15.123456789+08:00","metadata":{"request_id":"r-1"}}}}`,
			result:  pluginbridge.SendReceipt{Accepted: true},
			decode: func(params json.RawMessage) ([]any, error) {
				var p sdkSendParams
				err := DecodeParams(params, &p)
				return []any{p.Session, p.Message}, err
			},
		},
		{
			name:    "waitForRun",
			request: `{"id":"decode-wait","method":"adapter.waitForRun","params":{"session":` + goldenSessionJSON + `,"run_id":"run-1"}}`,
			decode: func(params json.RawMessage) ([]any, error) {
				var p sdkRunParams
				err := DecodeParams(params, &p)
				return []any{p.Session, p.RunID}, err
			},
		},
		{
			name:    "interrupt",
			request: `{"id":"decode-interrupt","method":"adapter.interrupt","params":{"session":` + goldenSessionJSON + `,"task_id":"run-1"}}`,
			decode: func(params json.RawMessage) ([]any, error) {
				var p sdkInterruptParams
				err := DecodeParams(params, &p)
				return []any{p.Session, p.TaskID}, err
			},
		},
		{
			name:    "verifyVisibility",
			request: `{"id":"decode-visible","method":"adapter.verifyVisibility","params":{"session":` + goldenSessionJSON + `,"marker":"prism-marker-1"}}`,
			decode: func(params json.RawMessage) ([]any, error) {
				var p sdkVisibilityParams
				err := DecodeParams(params, &p)
				return []any{p.Session, p.Marker}, err
			},
		},
		{
			name:    "readDetail",
			request: `{"id":"decode-detail","method":"adapter.readDetail","params":{"session":` + goldenSessionJSON + `}}`,
			decode: func(params json.RawMessage) ([]any, error) {
				var p sdkSessionParams
				err := DecodeParams(params, &p)
				return []any{p.Session}, err
			},
		},
		{
			name:    "readDetail 的 params 为 null",
			request: `{"id":"decode-detail-null","method":"adapter.readDetail","params":null}`,
			decode: func(params json.RawMessage) ([]any, error) {
				var p sdkSessionParams
				err := DecodeParams(params, &p)
				return []any{p.Session}, err
			},
		},
		{
			name:    "subscribe",
			request: `{"id":"decode-subscribe","method":"adapter.subscribe","params":{"subscription_id":"sub-9","session":` + goldenSessionJSON + `}}`,
			result:  closedEvents,
			decode: func(params json.RawMessage) ([]any, error) {
				var p sdkSubscribeParams
				err := DecodeParams(params, &p)
				return []any{p.Session}, err
			},
		},
		{
			name:    "readHistoryStream",
			request: `{"id":"decode-history","method":"adapter.readHistoryStream","params":{"session":` + goldenSessionJSON + `,"request":{"stream_id":"stream-9","limit":5,"live":true}}}`,
			result:  closedHistory,
			decode: func(params json.RawMessage) ([]any, error) {
				var p sdkHistoryStreamParams
				err := DecodeParams(params, &p)
				return []any{p.Session, p.Request}, err
			},
		},
		{
			name:    "attachSession",
			request: `{"id":"decode-attach","method":"adapter.attachSession","params":{"prism_conversation_id":"conv-1","plugin_id":"kiro","native_session_id":"sess_00000000-0000-4000-8000-000000000001","native_thread_id":"sess_00000000-0000-4000-8000-000000000001","cwd":"D:\\workspace\\demo","source_device":"mobile","metadata":{"request_id":"r-2"}}}`,
			decode: func(params json.RawMessage) ([]any, error) {
				var req pluginbridge.AttachSessionRequest
				err := DecodeParams(params, &req)
				return []any{req}, err
			},
		},
		{
			name:    "attachSession 没有 params",
			request: `{"id":"decode-attach-empty","method":"adapter.attachSession"}`,
			decode: func(params json.RawMessage) ([]any, error) {
				var req pluginbridge.AttachSessionRequest
				err := DecodeParams(params, &req)
				return []any{req}, err
			},
		},
		{
			name:    "openDraft",
			request: `{"id":"decode-draft","method":"adapter.openDraft","params":{"draft_id":"draft-1","plugin_id":"kiro","cwd":"D:\\workspace\\demo","source_device":"glasses","metadata":{"request_id":"r-3"}}}`,
			decode: func(params json.RawMessage) ([]any, error) {
				var req pluginbridge.DraftOpenRequest
				err := DecodeParams(params, &req)
				return []any{req}, err
			},
		},
		{
			name:    "resolveApproval",
			request: `{"id":"decode-resolve","method":"adapter.resolveApproval","params":{"prism_conversation_id":"conv-1","plugin_id":"kiro","session":` + goldenSessionJSON + `,"approval_request_id":"appr-1","action_id":"allow_once","input":"只在当前目录","source_device":"glasses","metadata":{"k":"v"}}}`,
			decode: func(params json.RawMessage) ([]any, error) {
				var req pluginbridge.ApprovalResolutionRequest
				err := DecodeParams(params, &req)
				return []any{req}, err
			},
		},
		{
			name: "controlSession：不透明的 target 与 metadata 保留 snake_case 键，json:\"-\" 字段不解码",
			request: `{"id":"decode-control","method":"adapter.controlSession","params":{"prism_conversation_id":"conv-1","plugin_id":"kiro","source_device":"mobile","session":` + goldenSessionJSON +
				`,"action":"composer.control.apply","target":{"option_id":"opaque-option","menu_session_id":"menu-1","revision":9007199254740993,"items":[1,"a",null]},"metadata":{"request_id":"request-1","runtime":{"menu_session_id":"menu-1"}}}}`,
			result: pluginbridge.ControlSessionResult{OK: true},
			decode: func(params json.RawMessage) ([]any, error) {
				var req pluginbridge.ControlSessionRequest
				err := DecodeParams(params, &req)
				return []any{req}, err
			},
		},
		{
			name:    "controlSession 缺少 metadata",
			request: `{"id":"decode-control-bare","method":"adapter.controlSession","params":{"session":` + goldenSessionJSON + `,"action":"rename","name":"新标题"}}`,
			result:  pluginbridge.ControlSessionResult{OK: true},
			decode: func(params json.RawMessage) ([]any, error) {
				var req pluginbridge.ControlSessionRequest
				err := DecodeParams(params, &req)
				// SDK 的 extensibleParams 把缺省的 metadata 补为空 map（controlDraft 同样如此），
				// 分发 controlSession 与 controlDraft 时需同样补齐。
				if req.Metadata == nil {
					req.Metadata = map[string]any{}
				}
				return []any{req}, err
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			adapter.set(tc.result, nil)
			line := sdk.call(t, tc.request)
			var response struct {
				OK bool `json:"ok"`
			}
			if err := json.Unmarshal(line, &response); err != nil || !response.OK {
				t.Fatalf("SDK 没有返回成功响应：%s", line)
			}
			calls, sdkArgs := adapter.received()
			if calls != 1 {
				t.Fatalf("SDK 调用适配器 %d 次，应为 1 次", calls)
			}
			req, err := DecodeRequest([]byte(tc.request))
			if err != nil {
				t.Fatalf("DecodeRequest 失败：%v", err)
			}
			ours, err := tc.decode(req.Params)
			if err != nil {
				t.Fatalf("DecodeParams 失败：%v", err)
			}
			if !reflect.DeepEqual(sdkArgs, ours) {
				t.Fatalf("解码结果与 SDK 不一致\nSDK ：%#v\n本包：%#v", sdkArgs, ours)
			}
		})
	}
}

// TestWireRejectsLikeSDK 比较 SDK 与本包对不合规请求的处理：无法解析为请求信封的行，以及含非 snake_case 键的参数。
// 覆盖：需求 6.3
func TestWireRejectsLikeSDK(t *testing.T) {
	adapter := &goldenAdapter{}
	sdk := startSDKHarness(t, adapter)

	// SDK 跳过无法解析为请求信封的行，不写任何输出；本包的 DecodeRequest 对这些行返回错误。
	for _, line := range []string{"", "not json", `[]`, `"text"`, `{"id":1,"method":"adapter.probe"}`, `{"id":"x","method":"adapter.probe"} 多余内容`} {
		if _, err := DecodeRequest([]byte(line)); err == nil {
			t.Errorf("DecodeRequest(%q) 应返回错误", line)
		}
		sdk.send(t, line)
	}
	adapter.set(goldenCapabilityReady(), nil)
	// 紧随其后的 probe 响应就是 SDK 写出的下一行，说明前面的行都没有产生输出。
	got := sdk.call(t, `{"id":"after-invalid","method":"adapter.probe"}`)
	assertSameLine(t, got, ourResponse("after-invalid", goldenCapabilityReady(), nil))

	cases := []struct {
		name    string
		request string
		key     string
		target  any
	}{
		{
			name:    "顶层 PascalCase 键",
			request: `{"id":"bad-top","method":"adapter.attachSession","params":{"NativeSessionID":"s"}}`,
			key:     "NativeSessionID",
			target:  &pluginbridge.AttachSessionRequest{},
		},
		{
			name:    "嵌套结构体中的驼峰键",
			request: `{"id":"bad-nested","method":"adapter.send","params":{"session":{"nativeSessionId":"s"},"message":{"text":"x"}}}`,
			key:     "nativeSessionId",
			target:  &sdkSendParams{},
		},
		{
			name:    "动态 metadata 中的驼峰键",
			request: `{"id":"bad-dynamic","method":"adapter.controlSession","params":{"session":{"plugin_id":"kiro"},"action":"rename","metadata":{"requestId":"r-1"}}}`,
			key:     "requestId",
			target:  &pluginbridge.ControlSessionRequest{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			adapter.set(nil, nil)
			line := sdk.call(t, tc.request)
			var response struct {
				OK    bool `json:"ok"`
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(line, &response); err != nil {
				t.Fatalf("SDK 响应无法解析：%v（%s）", err, line)
			}
			if response.OK || response.Error.Code != CodeAdapterError || !strings.Contains(response.Error.Message, "snake_case") {
				t.Fatalf("SDK 应以 adapter_error 拒绝非 snake_case 的键：%s", line)
			}
			if calls, _ := adapter.received(); calls != 0 {
				t.Fatalf("SDK 拒绝请求前不应调用适配器，实际调用 %d 次", calls)
			}
			req, err := DecodeRequest([]byte(tc.request))
			if err != nil {
				t.Fatalf("DecodeRequest 失败：%v", err)
			}
			err = DecodeParams(req.Params, tc.target)
			if err == nil || !strings.Contains(err.Error(), "snake_case") || !strings.Contains(err.Error(), tc.key) {
				t.Fatalf("DecodeParams 应拒绝键 %q，实际错误：%v", tc.key, err)
			}
		})
	}
}

// TestMarshalWireKeyCollisionIsDeterministic 检查两个键转换后同名时，本包的结果固定，且是 SDK 可能产生的结果之一。
// 覆盖：需求 6.3
func TestMarshalWireKeyCollisionIsDeterministic(t *testing.T) {
	payload := map[string]any{"fooBar": "camel", "foo_bar": "snake"}
	for range 50 {
		got, err := MarshalWire(payload)
		if err != nil {
			t.Fatalf("MarshalWire 失败：%v", err)
		}
		if string(got) != `{"foo_bar":"snake"}` {
			t.Fatalf("键冲突时应固定取已是 snake_case 的键的值，实际为 %s", got)
		}
	}

	adapter := &goldenAdapter{}
	sdk := startSDKHarness(t, adapter)
	adapter.set(payload, nil)
	got := sdk.call(t, `{"id":"collide","method":"adapter.readDetail","params":{}}`)
	camel := ourResponse("collide", map[string]any{"foo_bar": "camel"}, nil)
	snake := ourResponse("collide", map[string]any{"foo_bar": "snake"}, nil)
	if !bytes.Equal(got, camel) && !bytes.Equal(got, snake) {
		t.Fatalf("SDK 的输出不是两种可能之一：%s", got)
	}
}
