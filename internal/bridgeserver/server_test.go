package bridgeserver

// 本文件是并发服务端的单元测试与公共测试辅助：serverHarness 在进程内运行 Server，funcAdapter 与 bareAdapter
// 是桩适配器。与 SDK 的整机差分见 server_diff_test.go，单行上限见 server_limits_test.go。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

// syncBuffer 是可并发写入的缓冲，用于收集日志与输出。
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *syncBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return bytes.Clone(b.buf.Bytes())
}

// serverHarness 在进程内运行本包的 Server：测试经管道逐行写入请求，并逐行读取写出的响应与事件。
type serverHarness struct {
	in    *io.PipeWriter
	lines chan []byte
	logs  *syncBuffer
	done  chan error

	once   sync.Once
	exited bool
	err    error
}

// startServer 以 context.Background() 启动 srv，见 startServerContext。
func startServer(t *testing.T, srv *Server) *serverHarness {
	t.Helper()
	return startServerContext(t, context.Background(), srv)
}

// startServerContext 用管道作为 srv 的 In 与 Out 并启动 Run；srv.Logger 为 nil 时日志写入 h.logs。测试结束时
// 关闭 stdin、等待 Run 返回，并确认没有未读取的输出行。
func startServerContext(t *testing.T, ctx context.Context, srv *Server) *serverHarness {
	t.Helper()
	inReader, inWriter := io.Pipe()
	outReader, outWriter := io.Pipe()
	h := &serverHarness{in: inWriter, lines: make(chan []byte, 256), logs: &syncBuffer{}, done: make(chan error, 1)}
	srv.In, srv.Out = inReader, outWriter
	if srv.Logger == nil {
		srv.Logger = redact.NewLogger(h.logs, redact.New())
	}
	go func() {
		err := srv.Run(ctx)
		// Run 返回后不再读取 stdin，关闭读端，让测试之后的写入立即失败而不是一直阻塞。
		_ = inReader.Close()
		_ = outWriter.Close()
		h.done <- err
	}()
	go func() {
		defer close(h.lines)
		reader := bufio.NewReader(outReader)
		for {
			line, err := reader.ReadBytes('\n')
			if len(line) > 0 {
				h.lines <- line
			}
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		_ = inWriter.Close()
		if !h.awaitExit() {
			t.Error("服务端未在 5 秒内退出")
			return
		}
		_ = outReader.Close()
		for line := range h.lines {
			t.Errorf("服务端写出了测试未读取的行：%.300s", line)
		}
	})
	return h
}

// awaitExit 等待 Run 返回，最多 5 秒；返回 Run 是否已返回。
func (h *serverHarness) awaitExit() bool {
	h.once.Do(func() {
		select {
		case h.err = <-h.done:
			h.exited = true
		case <-time.After(5 * time.Second):
		}
	})
	return h.exited
}

// wait 等待 Run 返回并返回其结果。
func (h *serverHarness) wait(t *testing.T) error {
	t.Helper()
	if !h.awaitExit() {
		t.Fatal("服务端未在 5 秒内退出")
	}
	return h.err
}

// send 写入一行请求（自动追加换行）。
func (h *serverHarness) send(t *testing.T, request string) {
	t.Helper()
	if _, err := io.WriteString(h.in, request+"\n"); err != nil {
		t.Fatalf("向服务端写入请求失败：%v", err)
	}
}

// closeInput 关闭服务端的 stdin。
func (h *serverHarness) closeInput() { _ = h.in.Close() }

// next 返回服务端写出的下一行（含结尾换行）。
func (h *serverHarness) next(t *testing.T) []byte {
	t.Helper()
	select {
	case line, ok := <-h.lines:
		if !ok {
			t.Fatal("服务端的输出已结束")
		}
		return line
	case <-time.After(5 * time.Second):
		t.Fatal("5 秒内没有读到服务端的输出")
	}
	return nil
}

// call 写入一行请求并返回服务端写出的下一行。
func (h *serverHarness) call(t *testing.T, request string) []byte {
	t.Helper()
	h.send(t, request)
	return h.next(t)
}

// rest 在 Run 返回后读出全部剩余的输出行。
func (h *serverHarness) rest(t *testing.T) [][]byte {
	t.Helper()
	var lines [][]byte
	timeout := time.After(5 * time.Second)
	for {
		select {
		case line, ok := <-h.lines:
			if !ok {
				return lines
			}
			lines = append(lines, line)
		case <-timeout:
			t.Fatal("服务端的输出未在 5 秒内结束")
		}
	}
}

// wireLine 是一行 PluginBridge 输出：响应或事件。
type wireLine struct {
	ID      string          `json:"id"`
	OK      bool            `json:"ok"`
	Payload json.RawMessage `json:"payload"`
	Error   *wireError      `json:"error"`
	Event   string          `json:"event"`
}

type wireError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// assertBridgeMessage 确认 line 是一行 PluginBridge 消息（需求 6.4）：以唯一的换行结尾，内容是带非空 id 与 ok 的
// 响应信封，或 event 为 plugin.event、history.stream 且带 payload 的事件信封，没有其他字段。
func assertBridgeMessage(t *testing.T, line []byte) wireLine {
	t.Helper()
	if !bytes.HasSuffix(line, []byte("\n")) || bytes.Count(line, []byte("\n")) != 1 {
		t.Fatalf("输出不是以换行结尾的单行：%.300q", line)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(line, &fields); err != nil {
		t.Fatalf("输出行不是 JSON 对象：%v（%.300q）", err, line)
	}
	var parsed wireLine
	if err := json.Unmarshal(line, &parsed); err != nil {
		t.Fatalf("输出行不是 PluginBridge 信封：%v（%.300q）", err, line)
	}
	allowed := map[string]bool{"id": true, "ok": true, "payload": true, "error": true}
	switch {
	case parsed.ID != "":
		if _, ok := fields["ok"]; !ok {
			t.Fatalf("响应缺少 ok 字段：%.300s", line)
		}
	case parsed.Event == EventPluginEvent || parsed.Event == EventHistoryStream:
		allowed = map[string]bool{"event": true, "payload": true}
		if len(parsed.Payload) == 0 {
			t.Fatalf("事件缺少 payload：%.300s", line)
		}
	default:
		t.Fatalf("输出行既不是响应也不是 PluginBridge 事件：%.300s", line)
	}
	for key := range fields {
		if !allowed[key] {
			t.Fatalf("输出行含有信封之外的字段 %q：%.300s", key, line)
		}
	}
	return parsed
}

// responseOf 确认 line 是响应并返回解析结果。
func responseOf(t *testing.T, line []byte) wireLine {
	t.Helper()
	parsed := assertBridgeMessage(t, line)
	if parsed.ID == "" {
		t.Fatalf("应为响应，实际为事件：%.300s", line)
	}
	return parsed
}

// assertErrorResponse 确认 line 是 id 为 id、error.code 为 code 的失败响应，并返回 error.message。
func assertErrorResponse(t *testing.T, line []byte, id, code string) string {
	t.Helper()
	resp := responseOf(t, line)
	if resp.ID != id || resp.OK || resp.Error == nil || resp.Error.Code != code {
		t.Fatalf("应为 id=%s、error.code=%s 的失败响应：%.500s", id, code, line)
	}
	return resp.Error.Message
}

// funcAdapter 是可编排的桩适配器：实现 PluginAdapter 以及 RunWaiter、HistoryStreamer、DetailReader、
// ApprovalResolver 与 SessionController，各方法调用同名的函数字段，字段为 nil 时返回零值。
type funcAdapter struct {
	probe           func(ctx context.Context) (pluginbridge.Capability, error)
	send            func(ctx context.Context, session pluginbridge.NativeSession, msg pluginbridge.InboundMessage) (pluginbridge.SendReceipt, error)
	subscribe       func(ctx context.Context, session pluginbridge.NativeSession) (<-chan pluginbridge.PluginEvent, error)
	interrupt       func(ctx context.Context, session pluginbridge.NativeSession, taskID string) error
	waitForRun      func(ctx context.Context, session pluginbridge.NativeSession, runID string) (pluginbridge.PluginEvent, error)
	readHistory     func(ctx context.Context, session pluginbridge.NativeSession, req pluginbridge.HistoryStreamRequest) (<-chan pluginbridge.HistoryStreamEvent, error)
	readDetail      func(ctx context.Context, session pluginbridge.NativeSession) (map[string]any, error)
	resolveApproval func(ctx context.Context, req pluginbridge.ApprovalResolutionRequest) error
	controlSession  func(ctx context.Context, req pluginbridge.ControlSessionRequest) (pluginbridge.ControlSessionResult, error)
	close           func(ctx context.Context) error

	closeCalls atomic.Int32
}

var (
	_ pluginbridge.RunWaiter         = (*funcAdapter)(nil)
	_ pluginbridge.HistoryStreamer   = (*funcAdapter)(nil)
	_ pluginbridge.DetailReader      = (*funcAdapter)(nil)
	_ pluginbridge.ApprovalResolver  = (*funcAdapter)(nil)
	_ pluginbridge.SessionController = (*funcAdapter)(nil)
)

func (a *funcAdapter) ID() string { return "kiro" }

func (a *funcAdapter) Probe(ctx context.Context) (pluginbridge.Capability, error) {
	if a.probe == nil {
		return pluginbridge.Capability{PluginID: "kiro"}, nil
	}
	return a.probe(ctx)
}

func (a *funcAdapter) Discover(context.Context) (pluginbridge.DiscoveryResult, error) {
	return pluginbridge.DiscoveryResult{PluginID: "kiro"}, nil
}

func (a *funcAdapter) Send(ctx context.Context, session pluginbridge.NativeSession, msg pluginbridge.InboundMessage) (pluginbridge.SendReceipt, error) {
	if a.send == nil {
		return pluginbridge.SendReceipt{}, nil
	}
	return a.send(ctx, session, msg)
}

func (a *funcAdapter) Subscribe(ctx context.Context, session pluginbridge.NativeSession) (<-chan pluginbridge.PluginEvent, error) {
	if a.subscribe == nil {
		return nil, nil
	}
	return a.subscribe(ctx, session)
}

func (a *funcAdapter) Interrupt(ctx context.Context, session pluginbridge.NativeSession, taskID string) error {
	if a.interrupt == nil {
		return nil
	}
	return a.interrupt(ctx, session, taskID)
}

func (a *funcAdapter) VerifyVisibility(context.Context, pluginbridge.NativeSession, string) (pluginbridge.VisibilityResult, error) {
	return pluginbridge.VisibilityResult{}, nil
}

func (a *funcAdapter) Close(ctx context.Context) error {
	a.closeCalls.Add(1)
	if a.close == nil {
		return nil
	}
	return a.close(ctx)
}

func (a *funcAdapter) WaitForRun(ctx context.Context, session pluginbridge.NativeSession, runID string) (pluginbridge.PluginEvent, error) {
	if a.waitForRun == nil {
		return pluginbridge.PluginEvent{}, nil
	}
	return a.waitForRun(ctx, session, runID)
}

func (a *funcAdapter) ReadHistoryStream(ctx context.Context, session pluginbridge.NativeSession, req pluginbridge.HistoryStreamRequest) (<-chan pluginbridge.HistoryStreamEvent, error) {
	if a.readHistory == nil {
		return nil, nil
	}
	return a.readHistory(ctx, session, req)
}

func (a *funcAdapter) ReadDetail(ctx context.Context, session pluginbridge.NativeSession) (map[string]any, error) {
	if a.readDetail == nil {
		return map[string]any{}, nil
	}
	return a.readDetail(ctx, session)
}

func (a *funcAdapter) ResolveApproval(ctx context.Context, req pluginbridge.ApprovalResolutionRequest) error {
	if a.resolveApproval == nil {
		return nil
	}
	return a.resolveApproval(ctx, req)
}

func (a *funcAdapter) ControlSession(ctx context.Context, req pluginbridge.ControlSessionRequest) (pluginbridge.ControlSessionResult, error) {
	if a.controlSession == nil {
		return pluginbridge.ControlSessionResult{OK: true}, nil
	}
	return a.controlSession(ctx, req)
}

// bareAdapter 只实现 PluginAdapter，没有任何可选接口。
type bareAdapter struct{}

func (bareAdapter) ID() string { return "kiro" }
func (bareAdapter) Probe(context.Context) (pluginbridge.Capability, error) {
	return pluginbridge.Capability{PluginID: "kiro"}, nil
}
func (bareAdapter) Discover(context.Context) (pluginbridge.DiscoveryResult, error) {
	return pluginbridge.DiscoveryResult{PluginID: "kiro"}, nil
}
func (bareAdapter) Send(context.Context, pluginbridge.NativeSession, pluginbridge.InboundMessage) (pluginbridge.SendReceipt, error) {
	return pluginbridge.SendReceipt{}, nil
}
func (bareAdapter) Subscribe(context.Context, pluginbridge.NativeSession) (<-chan pluginbridge.PluginEvent, error) {
	return nil, nil
}
func (bareAdapter) Interrupt(context.Context, pluginbridge.NativeSession, string) error { return nil }
func (bareAdapter) VerifyVisibility(context.Context, pluginbridge.NativeSession, string) (pluginbridge.VisibilityResult, error) {
	return pluginbridge.VisibilityResult{}, nil
}
func (bareAdapter) Close(context.Context) error { return nil }

// receive 在 5 秒内从 ch 读取一个值。
func receive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatalf("5 秒内没有等到%s", what)
	}
	var zero T
	return zero
}

// TestServerUnimplementedMethodsMatchSDK 用只实现 PluginAdapter 的适配器，比较 SDK 与本包对每个可选方法、
// Hub 会调用而 SDK 方法表中没有的 adapter.ackEvent 以及未知方法的响应：均为 ok 为 false 的错误响应，逐字节一致。
// 覆盖：需求 6.5、6.3
func TestServerUnimplementedMethodsMatchSDK(t *testing.T) {
	sdk := startSDKHarness(t, bareAdapter{})
	ours := startServer(t, &Server{Adapter: bareAdapter{}})
	session := `"session":` + goldenSessionJSON
	cases := []struct{ id, method, params, message string }{
		{"u-1", "adapter.startSessionWithMessage", `{"plugin_id":"kiro","cwd":"D:\\workspace\\demo","message":{"text":"你好"}}`, "adapter does not implement startSessionWithMessage"},
		{"u-2", "adapter.openDraft", `{"draft_id":"draft-1"}`, "adapter does not implement openDraft"},
		{"u-3", "adapter.controlDraft", `{"draft_id":"draft-1","action":"model.switch"}`, "adapter does not implement controlDraft"},
		{"u-4", "adapter.startDraftWithMessage", `{"draft_id":"draft-1"}`, "adapter does not implement startDraftWithMessage"},
		{"u-5", "adapter.listSessions", `{}`, "adapter does not implement listSessions"},
		{"u-6", "adapter.attachSession", `{"native_session_id":"` + goldenSessionID + `"}`, "adapter does not implement attachSession"},
		{"u-7", "adapter.readHistory", `{` + session + `,"limit":5}`, "adapter does not implement readHistory"},
		{"u-8", "adapter.readAgentUsage", `{}`, "adapter does not implement readAgentUsage"},
		{"u-9", "adapter.readDetail", `{` + session + `}`, "adapter does not implement readDetail"},
		{"u-10", "adapter.readHistoryStream", `{` + session + `,"request":{"stream_id":"s-1","limit":20}}`, "adapter does not implement readHistoryStream"},
		{"u-11", "adapter.resolveApproval", `{` + session + `,"approval_request_id":"appr-1","action_id":"allow_once"}`, "adapter does not implement resolveApproval"},
		{"u-12", "adapter.readStatus", `{` + session + `,"run_id":"run-1"}`, "adapter does not implement readStatus"},
		{"u-13", "adapter.controlSession", `{` + session + `,"action":"rename","name":"新标题"}`, "adapter does not implement controlSession"},
		{"u-14", "adapter.openManagedTerminal", `{"plugin_id":"kiro"}`, "adapter does not implement openManagedTerminal"},
		{"u-15", "adapter.subscribePlugin", `{"subscription_id":"wide-1"}`, "adapter does not implement subscribePlugin"},
		{"u-16", "adapter.waitForRun", `{` + session + `,"run_id":"run-1"}`, "adapter does not implement waitForRun"},
		{"u-17", "adapter.ackEvent", `{` + session + `,"event_id":"evt-1"}`, "unknown adapter method adapter.ackEvent"},
		{"u-18", "adapter.noSuchMethod", `{}`, "unknown adapter method adapter.noSuchMethod"},
	}
	for _, tc := range cases {
		t.Run(tc.method, func(t *testing.T) {
			request := `{"id":"` + tc.id + `","method":"` + tc.method + `","params":` + tc.params + `}`
			want := sdk.call(t, request)
			got := ours.call(t, request)
			assertSameLine(t, want, got)
			if message := assertErrorResponse(t, got, tc.id, CodeAdapterError); message != tc.message {
				t.Fatalf("error.message = %q，应为 %q", message, tc.message)
			}
		})
	}
}

// TestServerWaitForRunDoesNotBlockOtherRequests 让 waitForRun 一直阻塞，确认随后的 interrupt、resolveApproval 与
// probe 仍立即得到响应；它们的 context 带 28 秒期限，waitForRun 的 context 没有期限。这是本服务端存在的理由：
// SDK 的 StdioServer 在 waitForRun 返回之前不会读取下一条请求。
// 覆盖：需求 6.1、6.2
func TestServerWaitForRunDoesNotBlockOtherRequests(t *testing.T) {
	type observed struct {
		method      string
		at          time.Time
		deadline    time.Time
		hasDeadline bool
	}
	calls := make(chan observed, 8)
	record := func(method string, ctx context.Context) {
		deadline, ok := ctx.Deadline()
		calls <- observed{method: method, at: time.Now(), deadline: deadline, hasDeadline: ok}
	}
	waiting := make(chan struct{})
	release := make(chan struct{})
	adapter := &funcAdapter{
		waitForRun: func(ctx context.Context, _ pluginbridge.NativeSession, runID string) (pluginbridge.PluginEvent, error) {
			record("waitForRun", ctx)
			close(waiting)
			select {
			case <-release:
				return pluginbridge.PluginEvent{ID: "evt-" + runID, Type: "run.completed", Status: "completed", CreatedAt: goldenTime}, nil
			case <-ctx.Done():
				return pluginbridge.PluginEvent{}, ctx.Err()
			}
		},
		interrupt: func(ctx context.Context, _ pluginbridge.NativeSession, _ string) error {
			record("interrupt", ctx)
			return nil
		},
		resolveApproval: func(ctx context.Context, _ pluginbridge.ApprovalResolutionRequest) error {
			record("resolveApproval", ctx)
			return nil
		},
		probe: func(ctx context.Context) (pluginbridge.Capability, error) {
			record("probe", ctx)
			return pluginbridge.Capability{PluginID: "kiro", Available: true}, nil
		},
	}
	h := startServer(t, &Server{Adapter: adapter})

	h.send(t, `{"id":"wait-1","method":"adapter.waitForRun","params":{"session":`+goldenSessionJSON+`,"run_id":"run-1"}}`)
	receive(t, waiting, "WaitForRun 被调用")

	start := time.Now()
	h.send(t, `{"id":"interrupt-1","method":"adapter.interrupt","params":{"session":`+goldenSessionJSON+`,"task_id":"run-1"}}`)
	h.send(t, `{"id":"resolve-1","method":"adapter.resolveApproval","params":{"session":`+goldenSessionJSON+`,"approval_request_id":"appr-1","action_id":"allow_once"}}`)
	h.send(t, `{"id":"probe-1","method":"adapter.probe","params":{}}`)
	got := map[string]wireLine{}
	for range 3 {
		resp := responseOf(t, h.next(t))
		got[resp.ID] = resp
	}
	if elapsed := time.Since(start); elapsed >= DefaultRequestTimeout {
		t.Fatalf("waitForRun 阻塞期间的请求用了 %v 才全部返回", elapsed)
	}
	for _, id := range []string{"interrupt-1", "resolve-1", "probe-1"} {
		if resp, ok := got[id]; !ok || !resp.OK {
			t.Fatalf("waitForRun 阻塞期间 %s 应得到成功响应，实际收到 %+v", id, got)
		}
	}

	for range 4 {
		call := receive(t, calls, "适配器调用记录")
		if call.method == "waitForRun" {
			if call.hasDeadline {
				t.Fatalf("waitForRun 的 context 不应有期限，实际期限为 %v", call.deadline)
			}
			continue
		}
		remaining := call.deadline.Sub(call.at)
		if !call.hasDeadline || remaining > DefaultRequestTimeout || remaining < DefaultRequestTimeout-5*time.Second {
			t.Fatalf("%s 的 context 应带 %v 的期限，实际剩余 %v（有期限：%v）", call.method, DefaultRequestTimeout, remaining, call.hasDeadline)
		}
	}

	close(release)
	if resp := responseOf(t, h.next(t)); resp.ID != "wait-1" || !resp.OK {
		t.Fatalf("waitForRun 应在 Turn 结束后成功返回：%+v", resp)
	}
}

// TestServerRequestTimeoutBoundsSlowRequests 把 RequestTimeout 缩短为 100 毫秒，确认只等待 context 的 readDetail
// 在期限到达后得到错误响应。
// 覆盖：需求 6.2
func TestServerRequestTimeoutBoundsSlowRequests(t *testing.T) {
	const timeout = 100 * time.Millisecond
	adapter := &funcAdapter{
		readDetail: func(ctx context.Context, _ pluginbridge.NativeSession) (map[string]any, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	h := startServer(t, &Server{Adapter: adapter, RequestTimeout: timeout})
	start := time.Now()
	message := assertErrorResponse(t, h.call(t, `{"id":"slow-1","method":"adapter.readDetail","params":{}}`), "slow-1", CodeAdapterError)
	if elapsed := time.Since(start); elapsed < timeout {
		t.Fatalf("响应在期限之前就返回了（%v）", elapsed)
	}
	if message != context.DeadlineExceeded.Error() {
		t.Fatalf("error.message = %q，应为 context 期限错误", message)
	}
}

// interleaveDetector 是检测并发写出的 io.Writer：每次 Write 分成小块写入并让出调度，没有串行化时并发的 Write
// 会在缓冲中交织；同时记录是否出现过重叠的 Write 调用。
type interleaveDetector struct {
	active  atomic.Int32
	overlap atomic.Bool
	mu      sync.Mutex
	buf     bytes.Buffer
}

func (d *interleaveDetector) Write(p []byte) (int, error) {
	if d.active.Add(1) > 1 {
		d.overlap.Store(true)
	}
	defer d.active.Add(-1)
	for start := 0; start < len(p); start += 512 {
		end := min(start+512, len(p))
		d.mu.Lock()
		d.buf.Write(p[start:end])
		d.mu.Unlock()
		runtime.Gosched()
	}
	return len(p), nil
}

// waitLines 等待缓冲中累计至少 n 行，返回全部行。
func (d *interleaveDetector) waitLines(t *testing.T, n int) [][]byte {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		d.mu.Lock()
		data := bytes.Clone(d.buf.Bytes())
		d.mu.Unlock()
		if count := bytes.Count(data, []byte("\n")); count >= n {
			// 只取完整的行：最后一个换行之后可能是正在写出的下一行。
			return splitLines(data[:bytes.LastIndexByte(data, '\n')+1])
		}
		if time.Now().After(deadline) {
			t.Fatalf("10 秒内只收到 %d 行输出，应为 %d 行", bytes.Count(data, []byte("\n")), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestServerConcurrentWritesDoNotInterleave 让多个订阅持续推送事件，同时并发处理大量带较大载荷的请求，确认
// Out.Write 从不被并发调用、每行都是完整的 PluginBridge 消息、事件不丢失且每个订阅内保持顺序。
// 覆盖：需求 6.1、6.4
func TestServerConcurrentWritesDoNotInterleave(t *testing.T) {
	const (
		subscriptions = 4
		eventsPerSub  = 50
		requests      = 40
	)
	start := make(chan struct{})
	adapter := &funcAdapter{
		subscribe: func(ctx context.Context, session pluginbridge.NativeSession) (<-chan pluginbridge.PluginEvent, error) {
			events := make(chan pluginbridge.PluginEvent)
			go func() {
				defer close(events)
				<-start
				for seq := range eventsPerSub {
					event := pluginbridge.PluginEvent{
						ID: fmt.Sprintf("%s-%d", session.NativeSessionID, seq), Type: "run.progress", Status: "running",
						Payload:   map[string]any{"seq": seq, "text": strings.Repeat("进度<&>", 200+seq*20)},
						CreatedAt: goldenTime,
					}
					select {
					case events <- event:
					case <-ctx.Done():
						return
					}
				}
			}()
			return events, nil
		},
		readDetail: func(_ context.Context, session pluginbridge.NativeSession) (map[string]any, error) {
			return map[string]any{"session": session.NativeSessionID, "body": strings.Repeat("详情", 3000)}, nil
		},
	}
	out := &interleaveDetector{}
	inReader, inWriter := io.Pipe()
	logs := &syncBuffer{}
	srv := &Server{Adapter: adapter, In: inReader, Out: out, Logger: redact.NewLogger(logs, redact.New())}
	done := make(chan error, 1)
	go func() { done <- srv.Run(context.Background()) }()
	t.Cleanup(func() { _ = inWriter.Close() })

	write := func(request string) {
		if _, err := io.WriteString(inWriter, request+"\n"); err != nil {
			t.Errorf("写入请求失败：%v", err)
		}
	}
	for sub := range subscriptions {
		write(fmt.Sprintf(`{"id":"sub-req-%d","method":"adapter.subscribe","params":{"subscription_id":"sub-%d","session":{"native_session_id":"s%d"}}}`, sub, sub, sub))
	}
	close(start)
	for req := range requests {
		write(fmt.Sprintf(`{"id":"detail-%d","method":"adapter.readDetail","params":{"session":{"native_session_id":"d%d"}}}`, req, req))
	}
	lines := out.waitLines(t, subscriptions+subscriptions*eventsPerSub+requests)
	_ = inWriter.Close()
	if err := receive(t, done, "Run 返回"); err != nil {
		t.Fatalf("Run 返回错误：%v", err)
	}

	if out.overlap.Load() {
		t.Fatal("Out.Write 被并发调用")
	}
	if len(lines) != subscriptions+subscriptions*eventsPerSub+requests {
		t.Fatalf("共收到 %d 行，应为 %d 行", len(lines), subscriptions+subscriptions*eventsPerSub+requests)
	}
	responses := map[string]bool{}
	nextSeq := map[string]int{}
	for _, line := range lines {
		parsed := assertBridgeMessage(t, line)
		if parsed.ID != "" {
			if !parsed.OK || responses[parsed.ID] {
				t.Fatalf("响应失败或重复：%.300s", line)
			}
			responses[parsed.ID] = true
			continue
		}
		var payload struct {
			SubscriptionID string `json:"subscription_id"`
			Event          struct {
				Payload struct {
					Seq int `json:"seq"`
				} `json:"payload"`
			} `json:"event"`
		}
		if err := json.Unmarshal(parsed.Payload, &payload); err != nil || parsed.Event != EventPluginEvent {
			t.Fatalf("事件无法解析：%v（%.300s）", err, line)
		}
		if payload.Event.Payload.Seq != nextSeq[payload.SubscriptionID] {
			t.Fatalf("订阅 %s 的事件乱序：收到 %d，应为 %d", payload.SubscriptionID, payload.Event.Payload.Seq, nextSeq[payload.SubscriptionID])
		}
		nextSeq[payload.SubscriptionID]++
	}
	if len(responses) != subscriptions+requests {
		t.Fatalf("收到 %d 个响应，应为 %d 个", len(responses), subscriptions+requests)
	}
	for sub := range subscriptions {
		if id := fmt.Sprintf("sub-%d", sub); nextSeq[id] != eventsPerSub {
			t.Fatalf("订阅 %s 收到 %d 个事件，应为 %d 个", id, nextSeq[id], eventsPerSub)
		}
	}
}

// streamProbe 记录桩适配器收到的流与等待的 context，供关闭流程的测试检查。
type streamProbe struct {
	mu   sync.Mutex
	ctxs map[string]context.Context
}

func (p *streamProbe) record(name string, ctx context.Context) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ctxs == nil {
		p.ctxs = map[string]context.Context{}
	}
	p.ctxs[name] = ctx
}

// live 返回尚未取消的 context 的名称。
func (p *streamProbe) live() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var names []string
	for name, ctx := range p.ctxs {
		if ctx.Err() == nil {
			names = append(names, name)
		}
	}
	return names
}

// closingAdapter 返回一个桩适配器：subscribe、readHistoryStream 与 waitForRun 记录各自的 context（waitForRun 一直
// 等到 context 取消），Close 检查调用时这些 context 是否都已取消，并把检查结果与 Close 的 context 发到 closed。
func closingAdapter(probe *streamProbe, waiting chan<- struct{}, closed chan<- closeObservation) *funcAdapter {
	return &funcAdapter{
		subscribe: func(ctx context.Context, _ pluginbridge.NativeSession) (<-chan pluginbridge.PluginEvent, error) {
			probe.record("subscribe", ctx)
			return make(chan pluginbridge.PluginEvent), nil
		},
		readHistory: func(ctx context.Context, _ pluginbridge.NativeSession, _ pluginbridge.HistoryStreamRequest) (<-chan pluginbridge.HistoryStreamEvent, error) {
			probe.record("readHistoryStream", ctx)
			return make(chan pluginbridge.HistoryStreamEvent), nil
		},
		waitForRun: func(ctx context.Context, _ pluginbridge.NativeSession, _ string) (pluginbridge.PluginEvent, error) {
			probe.record("waitForRun", ctx)
			close(waiting)
			<-ctx.Done()
			return pluginbridge.PluginEvent{}, ctx.Err()
		},
		close: func(ctx context.Context) error {
			deadline, hasDeadline := ctx.Deadline()
			closed <- closeObservation{live: probe.live(), ctxErr: ctx.Err(), remaining: time.Until(deadline), hasDeadline: hasDeadline}
			return nil
		},
	}
}

// closeObservation 是 Adapter.Close 被调用时观察到的状态。
type closeObservation struct {
	live        []string // 调用时仍未取消的流与等待
	ctxErr      error
	remaining   time.Duration
	hasDeadline bool
}

// assertCloseObservation 确认 Adapter.Close 调用时流与等待都已取消，且它的 context 未取消、带 RequestTimeout 期限。
func assertCloseObservation(t *testing.T, got closeObservation) {
	t.Helper()
	if len(got.live) != 0 {
		t.Fatalf("调用 Adapter.Close 时这些 context 还未取消：%v", got.live)
	}
	if got.ctxErr != nil || !got.hasDeadline || got.remaining > DefaultRequestTimeout || got.remaining < DefaultRequestTimeout-5*time.Second {
		t.Fatalf("Adapter.Close 应拿到未取消、带 %v 期限的 context：%+v", DefaultRequestTimeout, got)
	}
}

// openStreamsAndWait 依次打开订阅与历史流，再发出一个一直等待的 waitForRun。
func openStreamsAndWait(t *testing.T, h *serverHarness, waiting <-chan struct{}) {
	t.Helper()
	if resp := responseOf(t, h.call(t, `{"id":"sub-1","method":"adapter.subscribe","params":{"subscription_id":"sub-1","session":`+goldenSessionJSON+`}}`)); !resp.OK {
		t.Fatalf("subscribe 失败：%+v", resp)
	}
	if resp := responseOf(t, h.call(t, `{"id":"history-1","method":"adapter.readHistoryStream","params":{"session":`+goldenSessionJSON+`,"request":{"stream_id":"stream-1","limit":20,"live":true}}}`)); !resp.OK {
		t.Fatalf("readHistoryStream 失败：%+v", resp)
	}
	h.send(t, `{"id":"wait-1","method":"adapter.waitForRun","params":{"session":`+goldenSessionJSON+`,"run_id":"run-1"}}`)
	receive(t, waiting, "WaitForRun 被调用")
}

// TestServerStdinCloseCancelsStreamsAndClosesAdapter 关闭 stdin 后确认：订阅、历史流与等待中的 waitForRun 在调用
// Adapter.Close 之前都已取消，Adapter.Close 只调用一次且拿到可用的 context，waitForRun 得到错误响应，Run 返回 nil。
// 覆盖：需求 4.12（服务端部分：stdin 关闭时取消订阅、历史流与等待并调用 Adapter.Close）、需求 6.4
func TestServerStdinCloseCancelsStreamsAndClosesAdapter(t *testing.T) {
	probe := &streamProbe{}
	waiting := make(chan struct{})
	closed := make(chan closeObservation, 2)
	adapter := closingAdapter(probe, waiting, closed)
	h := startServer(t, &Server{Adapter: adapter})
	openStreamsAndWait(t, h, waiting)

	h.closeInput()
	if err := h.wait(t); err != nil {
		t.Fatalf("stdin 关闭后 Run 应返回 nil，实际为 %v", err)
	}
	assertCloseObservation(t, receive(t, closed, "Adapter.Close 被调用"))
	if calls := adapter.closeCalls.Load(); calls != 1 {
		t.Fatalf("Adapter.Close 被调用 %d 次，应为 1 次", calls)
	}
	rest := h.rest(t)
	if len(rest) != 1 {
		t.Fatalf("stdin 关闭后应只写出 waitForRun 的响应，实际为 %q", rest)
	}
	if message := assertErrorResponse(t, rest[0], "wait-1", CodeAdapterError); message != context.Canceled.Error() {
		t.Fatalf("waitForRun 应因取消而失败，实际为 %q", message)
	}
}

// TestServerAdapterCloseRequest 发送 adapter.close：订阅、历史流与等待先被取消，再调用一次 Adapter.Close，完成后
// 回复与 SDK 相同的 {"ok":true}；之后的请求不再交给适配器，stdin 关闭时也不再调用 Adapter.Close。
// 覆盖：需求 4.12（服务端部分：adapter.close 时取消订阅、历史流与等待并调用 Adapter.Close）、需求 6.4
func TestServerAdapterCloseRequest(t *testing.T) {
	probe := &streamProbe{}
	waiting := make(chan struct{})
	closed := make(chan closeObservation, 2)
	adapter := closingAdapter(probe, waiting, closed)
	probeCalls := atomic.Int32{}
	adapter.probe = func(context.Context) (pluginbridge.Capability, error) {
		probeCalls.Add(1)
		return pluginbridge.Capability{PluginID: "kiro"}, nil
	}
	h := startServer(t, &Server{Adapter: adapter})
	openStreamsAndWait(t, h, waiting)

	h.send(t, `{"id":"close-1","method":"adapter.close","params":{}}`)
	got := map[string][]byte{}
	for range 2 {
		line := h.next(t)
		got[responseOf(t, line).ID] = line
	}
	assertCloseObservation(t, receive(t, closed, "Adapter.Close 被调用"))
	if string(got["close-1"]) != `{"id":"close-1","ok":true,"payload":{"ok":true}}`+"\n" {
		t.Fatalf("adapter.close 的响应不正确：%q", got["close-1"])
	}
	if message := assertErrorResponse(t, got["wait-1"], "wait-1", CodeAdapterError); message != context.Canceled.Error() {
		t.Fatalf("waitForRun 应因取消而失败，实际为 %q", message)
	}

	for _, request := range []string{
		`{"id":"after-1","method":"adapter.probe","params":{}}`,
		`{"id":"after-2","method":"adapter.close","params":{}}`,
	} {
		id := request[len(`{"id":"`):strings.Index(request, `","method"`)]
		if message := assertErrorResponse(t, h.call(t, request), id, CodeAdapterError); message != errServerClosed.Error() {
			t.Fatalf("关闭后的请求应被拒绝，实际 error.message 为 %q", message)
		}
	}
	if calls := probeCalls.Load(); calls != 0 {
		t.Fatalf("关闭后的 probe 不应交给适配器，实际调用 %d 次", calls)
	}

	h.closeInput()
	if err := h.wait(t); err != nil {
		t.Fatalf("Run 应返回 nil，实际为 %v", err)
	}
	if calls := adapter.closeCalls.Load(); calls != 1 {
		t.Fatalf("Adapter.Close 被调用 %d 次，应为 1 次", calls)
	}
}

// TestServerAdapterCloseReportsError 确认 Adapter.Close 返回的错误经脱敏后写入 adapter.close 的失败响应。
// 覆盖：需求 20.4
func TestServerAdapterCloseReportsError(t *testing.T) {
	adapter := &funcAdapter{close: func(context.Context) error {
		return errors.New(`Kiro CLI 未在 5 秒内退出：C:\Users\tester\AppData\Local\Kiro-Cli\kiro-cli.exe`)
	}}
	h := startServer(t, &Server{Adapter: adapter, Redactor: redact.New(`C:\Users\tester`)})
	message := assertErrorResponse(t, h.call(t, `{"id":"close-err","method":"adapter.close"}`), "close-err", CodeAdapterError)
	if want := `Kiro CLI 未在 5 秒内退出：~\AppData\Local\Kiro-Cli\kiro-cli.exe`; message != want {
		t.Fatalf("error.message = %q，应为 %q", message, want)
	}
}

// TestServerContextCancelStopsServer 取消 Run 的 ctx：等待中的 waitForRun 被取消，Adapter.Close 被调用一次，
// Run 返回 context.Canceled。
// 覆盖：需求 4.12（服务端部分）
func TestServerContextCancelStopsServer(t *testing.T) {
	probe := &streamProbe{}
	waiting := make(chan struct{})
	closed := make(chan closeObservation, 2)
	adapter := closingAdapter(probe, waiting, closed)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := startServerContext(t, ctx, &Server{Adapter: adapter})
	openStreamsAndWait(t, h, waiting)

	cancel()
	if err := h.wait(t); !errors.Is(err, context.Canceled) {
		t.Fatalf("ctx 取消后 Run 应返回 context.Canceled，实际为 %v", err)
	}
	assertCloseObservation(t, receive(t, closed, "Adapter.Close 被调用"))
	if calls := adapter.closeCalls.Load(); calls != 1 {
		t.Fatalf("Adapter.Close 被调用 %d 次，应为 1 次", calls)
	}
	if rest := h.rest(t); len(rest) != 1 || responseOf(t, rest[0]).ID != "wait-1" {
		t.Fatalf("应只写出 waitForRun 的取消响应，实际为 %q", rest)
	}
}

// TestServerReturnsWhenAdapterIgnoresContext 让 Adapter.Close 与一个 readDetail 都不理会 context、一直阻塞，
// 确认 stdin 关闭后 Run 仍在有限时间内返回并记录中文日志，之后迟到的响应不会写出。
// 覆盖：需求 6.4（Run 返回后不再写 stdout）
func TestServerReturnsWhenAdapterIgnoresContext(t *testing.T) {
	unblock := make(chan struct{})
	detailStarted := make(chan struct{})
	adapter := &funcAdapter{
		readDetail: func(context.Context, pluginbridge.NativeSession) (map[string]any, error) {
			close(detailStarted)
			<-unblock
			return map[string]any{"late": true}, nil
		},
		close: func(context.Context) error {
			<-unblock
			return nil
		},
	}
	defer close(unblock)
	srv := &Server{Adapter: adapter, RequestTimeout: 50 * time.Millisecond, drainTimeout: 50 * time.Millisecond}
	h := startServer(t, srv)
	h.send(t, `{"id":"stuck-1","method":"adapter.readDetail","params":{}}`)
	receive(t, detailStarted, "ReadDetail 被调用")

	start := time.Now()
	h.closeInput()
	if err := h.wait(t); err != nil {
		t.Fatalf("Run 应返回 nil，实际为 %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("适配器不理会 context 时 Run 用了 %v 才返回", elapsed)
	}
	if rest := h.rest(t); len(rest) != 0 {
		t.Fatalf("Run 返回后不应再写出：%q", rest)
	}
	logs := h.logs.String()
	for _, message := range []redact.Message{msgCloseTimeout, msgDrainTimeout} {
		if !strings.Contains(logs, string(message)) {
			t.Fatalf("日志中缺少“%s”：%s", message, logs)
		}
	}
}

// TestServerStreamsStopAfterCancel 让订阅与历史流持续产生事件，确认 unsubscribe 与 cancelHistoryStream 的响应之后
// 不再出现该流的事件，且流的 context 已取消。
// 覆盖：需求 13.8、17.9（服务端部分：停止推送）
func TestServerStreamsStopAfterCancel(t *testing.T) {
	probe := &streamProbe{}
	adapter := &funcAdapter{
		subscribe: func(ctx context.Context, _ pluginbridge.NativeSession) (<-chan pluginbridge.PluginEvent, error) {
			probe.record("subscribe", ctx)
			events := make(chan pluginbridge.PluginEvent)
			go func() {
				for seq := 0; ; seq++ {
					select {
					case events <- pluginbridge.PluginEvent{ID: fmt.Sprint(seq), Type: "run.progress", CreatedAt: goldenTime}:
					case <-ctx.Done():
						return
					}
				}
			}()
			return events, nil
		},
		readHistory: func(ctx context.Context, _ pluginbridge.NativeSession, _ pluginbridge.HistoryStreamRequest) (<-chan pluginbridge.HistoryStreamEvent, error) {
			probe.record("readHistoryStream", ctx)
			events := make(chan pluginbridge.HistoryStreamEvent)
			go func() {
				for seq := 0; ; seq++ {
					event := pluginbridge.HistoryStreamEvent{Type: "turn", Source: "live", Operation: "append", Turn: &pluginbridge.HistoryTurn{TurnID: fmt.Sprint(seq)}}
					select {
					case events <- event:
					case <-ctx.Done():
						return
					}
				}
			}()
			return events, nil
		},
	}
	h := startServer(t, &Server{Adapter: adapter})

	cases := []struct {
		name, open, openID, cancel, cancelID, event, streamKey, streamID string
	}{
		{
			name:   "unsubscribe",
			open:   `{"id":"open-sub","method":"adapter.subscribe","params":{"subscription_id":"sub-1","session":` + goldenSessionJSON + `}}`,
			openID: "open-sub", cancel: `{"id":"cancel-sub","method":"adapter.unsubscribe","params":{"subscription_id":"sub-1"}}`, cancelID: "cancel-sub",
			event: EventPluginEvent, streamKey: "subscribe",
		},
		{
			name:   "cancelHistoryStream",
			open:   `{"id":"open-history","method":"adapter.readHistoryStream","params":{"session":` + goldenSessionJSON + `,"request":{"stream_id":"stream-1","limit":20,"live":true}}}`,
			openID: "open-history", cancel: `{"id":"cancel-history","method":"adapter.cancelHistoryStream","params":{"stream_id":"stream-1"}}`, cancelID: "cancel-history",
			event: EventHistoryStream, streamKey: "readHistoryStream",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h.send(t, tc.open)
			// 先读到确认与至少 3 个事件，说明事件在持续推送。
			acked, events := false, 0
			for !acked || events < 3 {
				line := assertBridgeMessage(t, h.next(t))
				switch {
				case line.ID == tc.openID && line.OK:
					acked = true
				case line.Event == tc.event:
					events++
				default:
					t.Fatalf("意外的输出：%+v", line)
				}
			}
			h.send(t, tc.cancel)
			for {
				line := assertBridgeMessage(t, h.next(t))
				if line.ID == tc.cancelID {
					if !line.OK {
						t.Fatalf("%s 失败：%+v", tc.name, line)
					}
					break
				}
				if line.Event != tc.event {
					t.Fatalf("意外的输出：%+v", line)
				}
			}
			// 之后的输出只应是 probe 的响应：取消在响应写出之前完成，事件只在流未取消时写出。
			if line := responseOf(t, h.call(t, `{"id":"after-`+tc.name+`","method":"adapter.probe"}`)); line.ID != "after-"+tc.name {
				t.Fatalf("%s 的响应之后仍有该流的输出：%+v", tc.name, line)
			}
			for _, name := range probe.live() {
				if name == tc.streamKey {
					t.Fatalf("%s 之后流的 context 应已取消", tc.name)
				}
			}
		})
	}
}

// TestServerCodedErrors 确认适配器返回带错误码的错误（包括经 %w 包装的）时写入该错误码，其余错误为 adapter_error，
// 错误消息都先经脱敏。
// 覆盖：需求 9.4、10.8（session_in_use 与 session_busy 写入 error.code）、需求 20.4（返回 Hub 的错误消息脱敏）
func TestServerCodedErrors(t *testing.T) {
	const home = `C:\Users\tester`
	errs := map[string]error{
		"in-use": NewError(CodeSessionInUse, "该会话正由其他 Kiro 客户端（Kiro IDE）打开，请先在那边关闭该会话，或在 Prism 中新建会话"),
		"busy":   fmt.Errorf("发送失败：%w", NewError(CodeSessionBusy, `会话正在执行任务（`+home+`\demo），请等待当前任务结束或先中断任务`)),
		"plain":  fmt.Errorf("读取 %s 失败：%w", home+`\.kiro\sessions`, errors.New("拒绝访问")),
		"blank":  NewError("  ", "错误码为空白"),
	}
	adapter := &funcAdapter{
		send: func(_ context.Context, _ pluginbridge.NativeSession, msg pluginbridge.InboundMessage) (pluginbridge.SendReceipt, error) {
			return pluginbridge.SendReceipt{}, errs[msg.Text]
		},
		controlSession: func(_ context.Context, req pluginbridge.ControlSessionRequest) (pluginbridge.ControlSessionResult, error) {
			return pluginbridge.ControlSessionResult{}, errs[req.Name]
		},
	}
	h := startServer(t, &Server{Adapter: adapter, Redactor: redact.New(home)})
	cases := []struct {
		key, code, message string
	}{
		{"in-use", CodeSessionInUse, "该会话正由其他 Kiro 客户端（Kiro IDE）打开，请先在那边关闭该会话，或在 Prism 中新建会话"},
		{"busy", CodeSessionBusy, `发送失败：会话正在执行任务（~\demo），请等待当前任务结束或先中断任务`},
		{"plain", CodeAdapterError, `读取 ~\.kiro\sessions 失败：拒绝访问`},
		{"blank", CodeAdapterError, "错误码为空白"},
	}
	for _, tc := range cases {
		t.Run(tc.key, func(t *testing.T) {
			for _, request := range []string{
				`{"id":"send-` + tc.key + `","method":"adapter.send","params":{"session":` + goldenSessionJSON + `,"message":{"text":"` + tc.key + `"}}}`,
				`{"id":"control-` + tc.key + `","method":"adapter.controlSession","params":{"session":` + goldenSessionJSON + `,"action":"rename","name":"` + tc.key + `"}}`,
			} {
				line := h.call(t, request)
				id := responseOf(t, line).ID
				if message := assertErrorResponse(t, line, id, tc.code); message != tc.message {
					t.Fatalf("%s 的 error.message = %q，应为 %q", id, message, tc.message)
				}
				if strings.Contains(string(line), "tester") {
					t.Fatalf("返回 Hub 的错误含有家目录：%s", line)
				}
			}
		})
	}
}

// TestNewStreamIDIsUUIDv4 确认 Hub 没有提供流 ID 时生成的 ID 与 SDK 使用的 uuid.NewString 格式相同且不重复。
// 覆盖：需求 6.3
func TestNewStreamIDIsUUIDv4(t *testing.T) {
	seen := map[string]bool{}
	for range 100 {
		id := newStreamID()
		if !uuidPattern.MatchString(id) || seen[id] {
			t.Fatalf("生成的 ID 不是 UUID v4 或重复：%q", id)
		}
		seen[id] = true
	}
}
