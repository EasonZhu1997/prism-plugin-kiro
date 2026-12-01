package bridgeserver

// 本文件测试 2 MiB 单行上限：读取 Hub 请求时与 SDK 一致的上限，以及写出前对响应与事件的行长检查。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

// paddedRequest 返回内容恰为 size 字节（不含换行）的 readDetail 请求行，用会话的 cwd 填充长度。
func paddedRequest(t *testing.T, id string, size int) string {
	t.Helper()
	head := `{"id":"` + id + `","method":"adapter.readDetail","params":{"session":{"cwd":"`
	tail := `"}}}`
	pad := size - len(head) - len(tail)
	if pad < 0 {
		t.Fatalf("请求行长度 %d 太短", size)
	}
	return head + strings.Repeat("a", pad) + tail
}

// splitLines 按换行切分输出，每行保留结尾换行；最后一个换行之后的空串不算一行。
func splitLines(data []byte) [][]byte {
	lines := bytes.SplitAfter(data, []byte("\n"))
	if n := len(lines); n > 0 && len(lines[n-1]) == 0 {
		lines = lines[:n-1]
	}
	return lines
}

// linesByID 把响应行按 id 归类；事件行归在空串下。
func linesByID(t *testing.T, lines [][]byte) map[string][]byte {
	t.Helper()
	byID := map[string][]byte{}
	for _, line := range lines {
		byID[assertBridgeMessage(t, line).ID] = line
	}
	return byID
}

// TestServerReadLimitMatchesSDK 比较 SDK 与本包对 2 MiB 上下的请求行的处理：内容为 MaxLineBytes-1 字节的行两者都
// 接受且响应逐字节一致；内容达到 MaxLineBytes 字节时 SDK 停止服务（Run 返回 bufio.ErrTooLong），本包丢弃该行、
// 回复错误、记录日志并继续处理后续请求。
// 覆盖：需求 6.3（读取 Hub stdin 的单行上限与 SDK 一致）
func TestServerReadLimitMatchesSDK(t *testing.T) {
	adapter := &goldenAdapter{}
	adapter.set(map[string]any{"ok": true}, nil)
	input := paddedRequest(t, "edge-fit", MaxLineBytes-1) + "\n" +
		paddedRequest(t, "edge-long", MaxLineBytes) + "\n" +
		`{"id":"after","method":"adapter.readDetail","params":{}}` + "\n"

	t.Setenv("PRISM_PLUGIN_PROTOCOL_VERSION", pluginbridge.ProtocolVersion)
	var sdkOut bytes.Buffer
	sdkErr := (&pluginbridge.StdioServer{Adapter: adapter, In: strings.NewReader(input), Out: &sdkOut}).Run(context.Background())
	if !errors.Is(sdkErr, bufio.ErrTooLong) {
		t.Fatalf("SDK 遇到超长行应返回 bufio.ErrTooLong，实际为 %v", sdkErr)
	}
	sdkLines := splitLines(sdkOut.Bytes())
	if len(sdkLines) != 1 {
		t.Fatalf("SDK 应只回复第一条请求，实际输出 %d 行", len(sdkLines))
	}

	var ourOut syncBuffer
	logs := &syncBuffer{}
	srv := &Server{Adapter: adapter, In: strings.NewReader(input), Out: &ourOut, Logger: redact.NewLogger(logs, redact.New())}
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("Run 应返回 nil，实际为 %v", err)
	}
	ours := linesByID(t, splitLines(ourOut.Bytes()))
	if len(ours) != 3 {
		t.Fatalf("应回复全部 3 条请求，实际为 %q", ours)
	}
	assertSameLine(t, sdkLines[0], ours["edge-fit"])
	want := `请求过长：该行有 2097152 字节，超过 PluginBridge 的 2 MiB 单行上限，插件未处理该请求`
	if message := assertErrorResponse(t, ours["edge-long"], "edge-long", CodeAdapterError); message != want {
		t.Fatalf("超长请求的 error.message = %q，应为 %q", message, want)
	}
	if resp := responseOf(t, ours["after"]); !resp.OK {
		t.Fatalf("超长行之后的请求应正常处理：%s", ours["after"])
	}
	if !strings.Contains(logs.String(), string(msgRequestTooLong)) {
		t.Fatalf("日志中缺少“%s”：%s", msgRequestTooLong, logs.String())
	}
}

// TestServerTooLongRequestWithoutID 确认无法从行首解析出字符串 id 的超长行只被丢弃：Hub 读到 id 为空的响应会
// 终止插件进程，因此不回复。
// 覆盖：需求 6.4
func TestServerTooLongRequestWithoutID(t *testing.T) {
	h := startServer(t, &Server{Adapter: &funcAdapter{}})
	pad := strings.Repeat("a", MaxLineBytes)
	for _, line := range []string{
		`{"method":"adapter.readDetail","params":{"session":{"cwd":"` + pad + `"}}}`,
		`{"id":7,"method":"adapter.readDetail","params":{"session":{"cwd":"` + pad + `"}}}`,
		`[` + pad,
	} {
		h.send(t, line)
	}
	// 紧随其后的 probe 响应就是下一行输出，说明前面的超长行都没有产生输出。
	if resp := responseOf(t, h.call(t, `{"id":"after","method":"adapter.probe"}`)); resp.ID != "after" || !resp.OK {
		t.Fatalf("超长行之后的请求应正常处理：%+v", resp)
	}
	if count := strings.Count(h.logs.String(), string(msgRequestTooLong)); count != 3 {
		t.Fatalf("应为 3 个超长行各记录一条日志，实际 %d 条：%s", count, h.logs.String())
	}
}

// TestRequestHead 检查从请求行开头解析 id 与 method 的规则。
// 覆盖：需求 6.3
func TestRequestHead(t *testing.T) {
	cases := []struct {
		prefix, id, method string
	}{
		{`{"id":"req-1","method":"adapter.send","params":{"session":{"cwd":"aaa`, "req-1", "adapter.send"},
		{`{"ID":"req-2","Method":"adapter.probe"`, "req-2", "adapter.probe"},
		{`{"params":{"x":1},"method":"adapter.send","id":"req-3"`, "req-3", "adapter.send"},
		{`{"id":"req-4","params":{"text":"aaa`, "req-4", ""},
		{`{"id":7,"method":"adapter.send"`, "", ""},
		{`{"id":"req-5","method":{"x":1}`, "", ""},
		{`["req-6"`, "", ""},
		{`{"id":"re`, "", ""},
	}
	for _, tc := range cases {
		if id, method := requestHead([]byte(tc.prefix)); id != tc.id || method != tc.method {
			t.Errorf("requestHead(%q) = (%q, %q)，应为 (%q, %q)", tc.prefix, id, method, tc.id, tc.method)
		}
	}
}

// detailPadding 返回 readDetail 响应 {"id":id,"ok":true,"payload":{"pad":"…"}} 加换行恰为 lineBytes 字节时 pad 的长度。
func detailPadding(id string, lineBytes int) int {
	return lineBytes - len(`{"id":"`+id+`","ok":true,"payload":{"pad":""}}`+"\n")
}

// TestServerOversizeResponseBecomesError 让 readDetail 返回编码后恰为 MaxLineBytes-1 与 MaxLineBytes 字节的响应：
// 前者原样写出，后者改为 encode_error 失败响应并记录日志；过长的错误消息被截断，响应仍小于上限。
// 覆盖：需求 6.3、6.4（Hub 读取插件 stdout 的 2 MiB 单行上限）
func TestServerOversizeResponseBecomesError(t *testing.T) {
	sizes := map[string]int{
		"fit":  detailPadding("fit", MaxLineBytes-1),
		"over": detailPadding("over", MaxLineBytes),
	}
	adapter := &funcAdapter{
		readDetail: func(_ context.Context, session pluginbridge.NativeSession) (map[string]any, error) {
			if session.NativeSessionID == "long-error" {
				return nil, errors.New(strings.Repeat("错<", MaxLineBytes/2))
			}
			return map[string]any{"pad": strings.Repeat("a", sizes[session.NativeSessionID])}, nil
		},
	}
	h := startServer(t, &Server{Adapter: adapter})
	request := func(id string) string {
		return `{"id":"` + id + `","method":"adapter.readDetail","params":{"session":{"native_session_id":"` + id + `"}}}`
	}

	fit := h.call(t, request("fit"))
	if len(fit) != MaxLineBytes-1 || !responseOf(t, fit).OK {
		t.Fatalf("恰为 MaxLineBytes-1 字节的响应应原样写出，实际 %d 字节", len(fit))
	}

	over := h.call(t, request("over"))
	want := `响应过大：编码后有 2097152 字节，超过 Hub 的 2 MiB 单行上限，已改为返回错误`
	if message := assertErrorResponse(t, over, "over", CodeEncodeError); message != want {
		t.Fatalf("超限响应的 error.message = %q，应为 %q", message, want)
	}
	if !strings.Contains(h.logs.String(), string(msgResponseTooLarge)) {
		t.Fatalf("日志中缺少“%s”：%s", msgResponseTooLarge, h.logs.String())
	}

	long := h.call(t, request("long-error"))
	message := assertErrorResponse(t, long, "long-error", CodeAdapterError)
	if len(long) >= MaxLineBytes || !strings.HasSuffix(message, truncatedSuffix) || !strings.HasPrefix(message, "错<错<") {
		t.Fatalf("过长的错误消息应截断到单行上限以内：%d 字节，结尾 %q", len(long), message[max(0, len(message)-40):])
	}
	if !strings.Contains(h.logs.String(), string(msgErrorTruncated)) {
		t.Fatalf("日志中缺少“%s”：%s", msgErrorTruncated, h.logs.String())
	}
}

// TestServerOversizeEventsAreDropped 确认编码后达到单行上限或无法编码的事件被丢弃并记录日志，之后的事件照常送达；
// 历史流的终止事件无法写出时改发简短的 error 事件结束该流。
// 覆盖：需求 6.3、6.4（Hub 读取插件 stdout 的 2 MiB 单行上限）
func TestServerOversizeEventsAreDropped(t *testing.T) {
	huge := strings.Repeat("长", MaxLineBytes/3+1)
	pluginEvents := make(chan pluginbridge.PluginEvent)
	historyEvents := make(chan pluginbridge.HistoryStreamEvent)
	adapter := &funcAdapter{
		subscribe: func(context.Context, pluginbridge.NativeSession) (<-chan pluginbridge.PluginEvent, error) {
			return pluginEvents, nil
		},
		readHistory: func(context.Context, pluginbridge.NativeSession, pluginbridge.HistoryStreamRequest) (<-chan pluginbridge.HistoryStreamEvent, error) {
			return historyEvents, nil
		},
	}
	h := startServer(t, &Server{Adapter: adapter})
	if resp := responseOf(t, h.call(t, `{"id":"sub","method":"adapter.subscribe","params":{"subscription_id":"sub-1","session":`+goldenSessionJSON+`}}`)); !resp.OK {
		t.Fatalf("subscribe 失败：%+v", resp)
	}
	if resp := responseOf(t, h.call(t, `{"id":"history","method":"adapter.readHistoryStream","params":{"session":`+goldenSessionJSON+`,"request":{"stream_id":"stream-1","limit":20}}}`)); !resp.OK {
		t.Fatalf("readHistoryStream 失败：%+v", resp)
	}

	// plugin.event：超限与无法编码的事件被丢弃，之后的事件照常送达。
	pluginEvents <- pluginbridge.PluginEvent{ID: "evt-huge", Type: "run.progress", Summary: huge, CreatedAt: goldenTime}
	pluginEvents <- pluginbridge.PluginEvent{ID: "evt-nan", Type: "run.progress", Payload: map[string]any{"ratio": math.NaN()}, CreatedAt: goldenTime}
	small := pluginbridge.PluginEvent{ID: "evt-small", Type: "run.progress", Summary: "继续", CreatedAt: goldenTime}
	pluginEvents <- small
	want, err := EncodePluginEvent("sub-1", small)
	if err != nil {
		t.Fatalf("EncodePluginEvent 失败：%v", err)
	}
	assertSameLine(t, want, h.next(t))

	// history.stream：超限的 turn 被丢弃；超限的 end 改为简短的 error 事件，流随之结束。
	historyEvents <- pluginbridge.HistoryStreamEvent{Type: "turn", Source: "initial", Operation: "append", Turn: &pluginbridge.HistoryTurn{TurnID: "turn-huge", Messages: []pluginbridge.HistoryMessage{{ID: "m", Content: huge}}}}
	smallTurn := pluginbridge.HistoryStreamEvent{Type: "turn", Source: "initial", Operation: "append", Turn: &pluginbridge.HistoryTurn{TurnID: "turn-small"}}
	historyEvents <- smallTurn
	wantTurn, err := EncodeHistoryStreamEvent("stream-1", smallTurn)
	if err != nil {
		t.Fatalf("EncodeHistoryStreamEvent 失败：%v", err)
	}
	assertSameLine(t, wantTurn, h.next(t))
	historyEvents <- pluginbridge.HistoryStreamEvent{Type: "end", Source: "initial", Turn: &pluginbridge.HistoryTurn{TurnID: "turn-end", Messages: []pluginbridge.HistoryMessage{{ID: "m", Content: huge}}}}
	line := h.next(t)
	if string(line) != `{"event":"history.stream","payload":{"error":"`+historyEventDropped+`","stream_id":"stream-1","type":"error"}}`+"\n" {
		t.Fatalf("超限的 end 事件应改为简短的 error 事件，实际为 %.300s", line)
	}

	logs := h.logs.String()
	if count := strings.Count(logs, string(msgEventTooLarge)); count != 3 {
		t.Fatalf("应为 3 个超限事件各记录一条日志，实际 %d 条：%s", count, logs)
	}
	if !strings.Contains(logs, string(msgEventEncodeFailed)) {
		t.Fatalf("日志中缺少“%s”：%s", msgEventEncodeFailed, logs)
	}
	if strings.Contains(logs, "长长长") {
		t.Fatalf("日志不应含事件正文：%.300s", logs)
	}
	// 历史流在终止事件之后不再转发：它的转发 goroutine 已返回，channel 不再有人读取。
	select {
	case historyEvents <- smallTurn:
		t.Fatal("历史流结束后转发 goroutine 仍在读取事件")
	default:
	}
	var decoded map[string]any
	if err := json.Unmarshal(line, &decoded); err != nil {
		t.Fatalf("替代的 error 事件不是 JSON：%v", err)
	}
}
