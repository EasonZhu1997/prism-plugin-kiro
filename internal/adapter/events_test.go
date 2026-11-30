package adapter

// 本文件测试 events.go 的事件构造与映射（任务 19.1），输入是直接构造的 LiveUpdate 与 TurnRecord，不经过 Fake 的 Turn；
// 以 Fake 驱动真实 Turn 的测试见 events_flow_test.go。测试辅助以 eventsTest 开头。

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/bridgeserver"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

// eventsTestMap 返回 v 作为 map[string]any；不是时测试失败。
func eventsTestMap(t *testing.T, what string, v any) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("%s 应为 map[string]any，实际为 %T：%v", what, v, v)
	}
	return m
}

// eventsTestCheckBase 检查每个事件都要满足的约定：payload 的 session_id 为 sessionID，native_session 的 plugin_id 为
// kiro、native_session_id 与 native_thread_id 为 sessionID，并有字符串 cwd。
func eventsTestCheckBase(t *testing.T, ev pluginbridge.PluginEvent, sessionID string) {
	t.Helper()
	if got := ev.Payload[payloadSessionID]; got != sessionID {
		t.Errorf("%s 事件的 payload.session_id = %v，应为 %s", ev.Type, got, sessionID)
	}
	native := eventsTestMap(t, ev.Type+" 事件的 native_session", ev.Payload[payloadNativeSession])
	if native["plugin_id"] != PluginID || native["native_session_id"] != sessionID || native["native_thread_id"] != sessionID {
		t.Errorf("%s 事件的 native_session 应属于会话 %s，实际为 %v", ev.Type, sessionID, native)
	}
	if _, ok := native["cwd"].(string); !ok {
		t.Errorf("%s 事件的 native_session 应有字符串 cwd，实际为 %v", ev.Type, native)
	}
	if ev.ID == "" {
		t.Errorf("%s 事件应有 ID", ev.Type)
	}
}

// eventsTestWire 返回事件按 PluginBridge 线协议编码后的 plugin.event 行。
func eventsTestWire(t *testing.T, ev pluginbridge.PluginEvent) string {
	t.Helper()
	line, err := bridgeserver.EncodePluginEvent("sub-events-test", ev)
	if err != nil {
		t.Fatalf("事件无法编码：%v", err)
	}
	if len(line) >= bridgeserver.MaxLineBytes {
		t.Fatalf("事件编码后有 %d 字节，超过 2 MiB 单行上限", len(line))
	}
	return string(line)
}

// eventsTestHasHan 报告 s 是否含汉字（中文说明）。
func eventsTestHasHan(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return unicode.Is(unicode.Han, r) })
}

// 覆盖：需求 6.7（事件只属于本会话）与设计 Hub 0.1.24 Integration Constraints（每个事件的 payload 带 native_session）；
// 另确认事件 ID 唯一且重启后不重复、CreatedAt 取注入的时钟、extra 并入 payload 且 nil 值省略、summary 有长度上限。
func TestEventsSessionEvent(t *testing.T) {
	h := harnessNew(t, nil, harnessNotStarted(), harnessManualClock())
	h.manual.Advance(90 * time.Minute)
	ev := h.a.sessionEvent("sess_evt", eventSessionUpdated, statusIdle, "会话已更新", map[string]any{
		payloadRunID:          "run-1",
		payloadDetailSnapshot: map[string]any(nil),
		payloadSessionHint:    nil,
		"custom":              7,
	})
	eventsTestCheckBase(t, ev, "sess_evt")
	if ev.Type != eventSessionUpdated || ev.Status != statusIdle || ev.Summary != "会话已更新" {
		t.Errorf("Type、Status 与 Summary 应取参数，实际为 %q、%q、%q", ev.Type, ev.Status, ev.Summary)
	}
	if !ev.CreatedAt.Equal(h.manual.Now()) || ev.CreatedAt.Location() != time.UTC {
		t.Errorf("CreatedAt 应为注入时钟的当前时间（UTC），实际为 %v，时钟为 %v", ev.CreatedAt, h.manual.Now())
	}
	if ev.Payload[payloadRunID] != "run-1" || ev.Payload["custom"] != 7 {
		t.Errorf("extra 的键应并入 payload：%v", ev.Payload)
	}
	for _, key := range []string{payloadDetailSnapshot, payloadSessionHint} {
		if _, ok := ev.Payload[key]; ok {
			t.Errorf("值为 nil 的 %s 应省略：%v", key, ev.Payload)
		}
	}

	seen := map[string]bool{}
	for i := 0; i < 500; i++ {
		id := h.a.sessionEvent("sess_evt", eventSessionUpdated, statusIdle, "", nil).ID
		if seen[id] || !strings.HasPrefix(id, "kiro-evt-") {
			t.Fatalf("事件 ID 应唯一且以 kiro-evt- 开头，第 %d 个为 %q", i, id)
		}
		seen[id] = true
	}
	if a, b := newEventsState().idBase, newEventsState().idBase; a == b {
		t.Errorf("每次启动的事件 ID 前缀应不同（Hub 按事件 ID 去重），两次都是 %q", a)
	}

	long := h.a.sessionEvent("sess_evt", eventSessionUpdated, statusIdle, strings.Repeat("长", 3000), nil)
	if n := utf8.RuneCountInString(long.Summary); n != eventsMaxSummaryRunes || !strings.HasSuffix(long.Summary, "…") {
		t.Errorf("过长的 summary 应截断到 %d 个字符并以省略号结尾，实际 %d 个字符", eventsMaxSummaryRunes, n)
	}
}

// 覆盖：需求 13.6、13.7、19.5、19.6（session_hint 的 title、cwd 与 last_activity_at，删除时 change 为 deleted）、需求 8.3、
// 8.4（session_hint 带 metadata，与 listSessions 的 NativeSessionHint.Metadata 由同一个函数生成：agent_mode、source 与按
// 会话记录得出的 status；设计决定 D13）
func TestEventsSessionHint(t *testing.T) {
	at := time.Date(2026, 11, 30, 8, 30, 0, 123456789, time.FixedZone("CST", 8*3600))
	rec := kiro.SessionSummary{SessionID: "sess_h", Cwd: "/workspace/h", Title: "标题", UpdatedAt: at}
	want := map[string]any{
		"plugin_id":         PluginID,
		"native_session_id": "sess_h",
		"native_thread_id":  "sess_h",
		"title":             "标题",
		"cwd":               "/workspace/h",
		"last_activity_at":  at.UTC().Format(time.RFC3339Nano),
		hintKeyMetadata:     map[string]string{"source": "local"},
	}
	if got := sessionHint(rec, ""); !reflect.DeepEqual(got, want) {
		t.Errorf("sessionHint = %v，应为 %v", got, want)
	}
	full := rec
	full.AgentMode, full.Source, full.Status = "quick-spec", "local", "waiting_on_user"
	wantMeta := map[string]string{"agent_mode": "quick-spec", "source": "local", "status": statusRunning}
	if got := sessionHint(full, "")[hintKeyMetadata]; !reflect.DeepEqual(got, wantMeta) ||
		!reflect.DeepEqual(got, sessionsHint(full, false, false).Metadata) {
		t.Errorf("session_hint.metadata = %v，应为 %v，且与 listSessions 的 Metadata 相同", got, wantMeta)
	}
	parsed, err := time.Parse(time.RFC3339Nano, want["last_activity_at"].(string))
	if err != nil || !parsed.Equal(at) {
		t.Errorf("last_activity_at 应能按 RFC 3339 解析回原时间（Hub 的解析方式）：%v、%v", parsed, err)
	}
	if got := sessionHint(rec, hintChangeDeleted); got["change"] != "deleted" {
		t.Errorf("删除时 change 应为 deleted，实际为 %v", got)
	}
	bare := sessionHint(kiro.SessionSummary{Title: "只有标题"}, "")
	for _, key := range []string{"last_activity_at", "native_session_id", "change"} {
		if _, ok := bare[key]; ok {
			t.Errorf("记录中没有对应字段时 session_hint 不应带 %s：%v", key, bare)
		}
	}
}

// eventsTestEnded 是构造终态记录用的结束时间。
var eventsTestEnded = time.Date(2026, 11, 30, 9, 0, 0, 0, time.FixedZone("CST", 8*3600))

// 覆盖：需求 4.8、14.3、14.4、14.5、14.6、14.7、14.12（每种 Stop_Reason、JSON-RPC 错误的各类错误与进程意外退出到终态
// 事件的映射；summary 为最终回复的前 600 个字符或脱敏的中文原因；payload 恒含 run_id 与 session_id）
func TestEventsTerminalMapping(t *testing.T) {
	h := harnessNew(t, nil, harnessNotStarted())
	const sid = "sess_term"
	long := strings.Repeat("回复a", 300) // 900 个字符，含多字节字符
	held := &kiro.SessionHeldElsewhereError{Holder: "Kiro IDE", ACP: &kiro.ACPError{Code: kiro.CodeServerError,
		Message: "This session is loaded in another program, Kiro IDE (pid 4242), which owns its execution."}}
	other := &kiro.ACPError{Method: kiro.MethodSessionPrompt, Code: -32603, Message: `无法写入 C:\Users\tester\proj\x.json`}
	cases := []struct {
		name          string
		rec           kiro.TurnRecord
		typ, status   string
		summary       string // 为空时另行检查
		wantErrorKind string
	}{
		{name: "end_turn", rec: kiro.TurnRecord{Status: kiro.TurnCompleted, StopReason: kiro.StopReasonEndTurn, Reply: "好的，已收到。"},
			typ: eventRunCompleted, status: statusCompleted, summary: "好的，已收到。"},
		{name: "end_turn 长回复截取前 600 个字符", rec: kiro.TurnRecord{Status: kiro.TurnCompleted, StopReason: kiro.StopReasonEndTurn, Reply: long},
			typ: eventRunCompleted, status: statusCompleted, summary: string([]rune(long)[:600])},
		{name: "cancelled", rec: kiro.TurnRecord{Status: kiro.TurnInterrupted, StopReason: kiro.StopReasonCancelled, Reply: "半截"},
			typ: eventRunInterrupted, status: statusInterrupted, summary: eventsSummaryInterrupted},
		{name: "refusal", rec: kiro.TurnRecord{Status: kiro.TurnFailed, StopReason: kiro.StopReasonRefusal, Reason: "Kiro 拒绝执行这次请求"},
			typ: eventRunFailed, status: statusFailed, summary: "Kiro 拒绝执行这次请求"},
		{name: "max_tokens", rec: kiro.TurnRecord{Status: kiro.TurnFailed, StopReason: kiro.StopReasonMaxTokens, Reason: "Kiro 的回复达到长度上限，任务已停止"},
			typ: eventRunFailed, status: statusFailed, summary: "Kiro 的回复达到长度上限，任务已停止"},
		{name: "max_turn_requests", rec: kiro.TurnRecord{Status: kiro.TurnFailed, StopReason: kiro.StopReasonMaxTurnRequests, Reason: "Kiro 在这次任务中的请求次数达到上限，任务已停止"},
			typ: eventRunFailed, status: statusFailed, summary: "Kiro 在这次任务中的请求次数达到上限，任务已停止"},
		{name: "额度用尽（D6）", rec: kiro.TurnRecord{Status: kiro.TurnFailed, Err: &kiro.UsageLimitReachedError{ACP: &kiro.ACPError{Code: kiro.CodeServerError}},
			ErrorKind: kiro.ErrorKindUsageLimitReached, Reason: "与固定提示不同的原因"},
			typ: eventRunFailed, status: statusFailed, summary: "Kiro 账户本月用量已达上限，请升级套餐或下月再试", wantErrorKind: "usage_limit_reached"},
		{name: "需要登录", rec: kiro.TurnRecord{Status: kiro.TurnFailed, Err: &kiro.AuthRequiredError{}, ErrorKind: kiro.ErrorKindAuthRequired},
			typ: eventRunFailed, status: statusFailed, summary: "需要登录 Kiro：请在终端运行 kiro-cli login 后重试", wantErrorKind: "auth_required"},
		{name: "会话被其他客户端占用", rec: kiro.TurnRecord{Status: kiro.TurnFailed, Err: held, ErrorKind: kiro.ErrorKindSessionHeldElsewhere},
			typ: eventRunFailed, status: statusFailed, summary: "该会话正由其他 Kiro 客户端（Kiro IDE）打开，请先在那边关闭该会话，或在 Prism 中新建会话",
			wantErrorKind: "session_held_elsewhere"},
		{name: "进程意外退出", rec: kiro.TurnRecord{Status: kiro.TurnFailed, Err: fmt.Errorf("调用失败：%w", kiro.ErrConnClosed), ErrorKind: kiro.ErrorKindOther,
			ProcessExited: true, Reason: "Kiro CLI 进程意外退出，任务已中断"},
			typ: eventRunFailed, status: statusFailed, summary: "Kiro CLI 进程意外退出，任务已中断", wantErrorKind: "other"},
		{name: "进程意外退出且没有记录原因", rec: kiro.TurnRecord{Status: kiro.TurnFailed, Err: kiro.ErrConnClosed, ErrorKind: kiro.ErrorKindOther, ProcessExited: true},
			typ: eventRunFailed, status: statusFailed, summary: eventsReasonProcessExited, wantErrorKind: "other"},
		{name: "其他 JSON-RPC 错误（原因脱敏）", rec: kiro.TurnRecord{Status: kiro.TurnFailed, Err: other, ErrorKind: kiro.ErrorKindOther,
			Reason: `Kiro 任务失败：无法写入 C:\Users\tester\proj\x.json`},
			typ: eventRunFailed, status: statusFailed, summary: `Kiro 任务失败：无法写入 ~\proj\x.json`, wantErrorKind: "other"},
		{name: "没有记录原因的错误", rec: kiro.TurnRecord{Status: kiro.TurnFailed, Err: errors.New("boom"), ErrorKind: kiro.ErrorKindOther},
			typ: eventRunFailed, status: statusFailed, summary: "Kiro 任务失败：boom", wantErrorKind: "other"},
		{name: "未知的终态", rec: kiro.TurnRecord{},
			typ: eventRunFailed, status: statusFailed, summary: eventsSummaryFailed},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := c.rec
			rec.RunID = fmt.Sprintf("run-term-%d", i)
			rec.SessionID = sid
			rec.EndedAt = eventsTestEnded
			ev := h.a.terminalEvent(rec)
			if ev.Type != c.typ || ev.Status != c.status {
				t.Errorf("type 与 status = %q、%q，应为 %q、%q", ev.Type, ev.Status, c.typ, c.status)
			}
			if c.summary != "" && ev.Summary != c.summary {
				t.Errorf("summary = %q，应为 %q", ev.Summary, c.summary)
			}
			if c.status == statusFailed {
				if !eventsTestHasHan(ev.Summary) || strings.Contains(ev.Summary, "4242") || strings.Contains(ev.Summary, `C:\Users\tester`) {
					t.Errorf("run.failed 的 summary 应为脱敏的中文原因，不含 pid 与家目录：%q", ev.Summary)
				}
			}
			if ev.ID != rec.RunID+":"+c.status || !ev.CreatedAt.Equal(eventsTestEnded) {
				t.Errorf("ID 应为 <Run_ID>:<status>、CreatedAt 应为 Turn 结束的时间，实际为 %q、%v", ev.ID, ev.CreatedAt)
			}
			eventsTestCheckBase(t, ev, sid)
			if ev.Payload[payloadRunID] != rec.RunID {
				t.Errorf("payload.run_id = %v，应为 %s", ev.Payload[payloadRunID], rec.RunID)
			}
			if got, _ := ev.Payload[payloadErrorKind].(string); got != c.wantErrorKind {
				t.Errorf("payload.error_kind = %q，应为 %q", got, c.wantErrorKind)
			}
			if got, _ := ev.Payload[payloadStopReason].(string); got != rec.StopReason {
				t.Errorf("payload.stop_reason = %q，应为 %q", got, rec.StopReason)
			}
			if exited, _ := ev.Payload[payloadProcessExited].(bool); exited != rec.ProcessExited {
				t.Errorf("payload.process_exited = %v，应为 %v", exited, rec.ProcessExited)
			}
			if _, ok := ev.Payload[payloadSessionHint]; ok {
				t.Errorf("会话记录没有缓存时终态事件不应带 session_hint（会清空 Hub 目录中的标题）：%v", ev.Payload)
			}
			eventsTestWire(t, ev)
		})
	}
	if ev := h.a.terminalEvent(kiro.TurnRecord{RunID: "run-term-1", SessionID: sid, Status: kiro.TurnCompleted, Reply: "新的回复"}); ev.Summary != string([]rune(long)[:600]) {
		t.Errorf("同一 Run_ID 应返回缓存的终态事件，summary 为 %q", ev.Summary)
	}
}

// 覆盖：需求 13.10、14.1、14.8（终态事件按 Run_ID 只构造一次：推送给订阅的事件与 waitForRun 的返回值相同，返回的副本
// 互不影响，并发调用得到同一份结果，超过保留期后才重新构造）；另确认需求 10.5 的配套行为：受理之前的错误由 send 返回，
// 钩子不为它推送终态事件
func TestEventsTerminalCache(t *testing.T) {
	h := harnessNew(t, nil, harnessNotStarted(), harnessManualClock())
	rec := kiro.TurnRecord{RunID: "run-cache-1", SessionID: "sess_cache", Status: kiro.TurnCompleted,
		StopReason: kiro.StopReasonEndTurn, Reply: "第一次", EndedAt: h.manual.Now()}
	want := h.a.terminalEvent(rec)
	changed := rec
	changed.Reply = "第二次"
	again := h.a.terminalEvent(changed)
	if !reflect.DeepEqual(want, again) || again.Summary != "第一次" {
		t.Fatalf("同一 Run_ID 的第二次调用应返回相同的终态事件：%+v 与 %+v", want, again)
	}

	again.Payload[payloadRunID] = "被改动"
	delete(again.Payload, payloadSessionID)
	eventsTestMap(t, "native_session", again.Payload[payloadNativeSession])["cwd"] = "/被改动"
	if third := h.a.terminalEvent(rec); !reflect.DeepEqual(third, want) {
		t.Errorf("改动返回的副本不应影响缓存：%+v，应为 %+v", third, want)
	}

	concurrent := kiro.TurnRecord{RunID: "run-cache-2", SessionID: "sess_cache", Status: kiro.TurnFailed,
		Reason: "Kiro 拒绝执行这次请求", StopReason: kiro.StopReasonRefusal, EndedAt: h.manual.Now()}
	results := make([]pluginbridge.PluginEvent, 16)
	var wg sync.WaitGroup
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = h.a.terminalEvent(concurrent)
		}()
	}
	wg.Wait()
	for i := range results {
		if !reflect.DeepEqual(results[i], results[0]) {
			t.Fatalf("并发调用应得到同一份终态事件：第 %d 个为 %+v，第 0 个为 %+v", i, results[i], results[0])
		}
	}

	// 副本与原件 reflect.DeepEqual 相等（空切片与 nil 不混淆），改动副本的嵌套值不影响原件。
	payload := map[string]any{
		"list": []any{map[string]any{"x": 1}}, "maps": []map[string]any{}, "strs": []string{},
		"dict": map[string]string{"k": "v"}, "nilMaps": []map[string]any(nil), "none": nil,
	}
	clone := eventsCloneEvent(pluginbridge.PluginEvent{Payload: payload})
	if !reflect.DeepEqual(clone.Payload, payload) {
		t.Errorf("副本应与原件相等：%#v 与 %#v", clone.Payload, payload)
	}
	clone.Payload["list"].([]any)[0].(map[string]any)["x"] = 2
	clone.Payload["dict"].(map[string]string)["k"] = "改动"
	if payload["list"].([]any)[0].(map[string]any)["x"] != 1 || payload["dict"].(map[string]string)["k"] != "v" {
		t.Errorf("改动副本的嵌套值不应影响原件：%v", payload)
	}

	// 受理之前被拒的 prompt 的错误已由 send 返回：钩子收到这样的记录（防御）时既不推送也不缓存终态事件。
	h.a.handleTurnEnded(kiro.TurnRecord{RunID: "run-cache-refused", SessionID: "sess_cache", Status: kiro.TurnFailed, Refused: true})
	if _, ok := h.a.eventsCachedTerminal("run-cache-refused"); ok {
		t.Error("受理之前被拒的 Turn 不应产生终态事件")
	}

	h.manual.Advance(h.a.turnRetention + time.Second)
	if _, ok := h.a.eventsCachedTerminal(rec.RunID); ok {
		t.Error("超过保留期后终态事件不应再从缓存返回")
	}
	if ev := h.a.terminalEvent(changed); ev.Summary != "第二次" {
		t.Errorf("超过保留期后应按新的记录重新构造，summary 为 %q", ev.Summary)
	}
}

// eventsTestInfo 返回 kind 为 kind 的 session_info_update。
func eventsTestInfo(kind string) kiro.SessionUpdate {
	return kiro.SessionUpdate{SessionUpdate: kiro.UpdateSessionInfo, Meta: kiro.UpdateMeta{Kiro: kiro.KiroUpdateMeta{Kind: kind}}}
}

// eventsTestChunk 返回 kind 为 kind（回复或思考片段）的文本片段更新。
func eventsTestChunk(kind, text string) kiro.SessionUpdate {
	return kiro.SessionUpdate{SessionUpdate: kind, Content: &kiro.ContentBlock{Type: kiro.ContentTypeText, Text: text}}
}

// eventsTestTool 返回工具调用更新与合并后的工具状态。
func eventsTestTool(kind string, tc kiro.ToolCallState) (kiro.SessionUpdate, *kiro.ToolCallState) {
	return kiro.SessionUpdate{SessionUpdate: kind, ToolCallID: tc.ToolCallID, Title: tc.Title, Kind: tc.Kind, Status: tc.Status}, &tc
}

// 覆盖：需求 13.1、13.2、13.3、13.4、14.2（回复片段为 running 且 summary 为回复摘要；工具调用含标题、种类、toolCallId 与
// 步骤状态；思考片段与 session_info_update 不产生进度事件；Turn 的第一条受理信号为 run.started）；设计决定 D13（Turn
// 进度为带 text 的 session.updated；目录变化在 Turn 进行中为带 run_id 与当前回复 text 的 session.updated，没有已受理的插件
// Turn 时为 idle 的 session.info）
func TestEventsProgressMapping(t *testing.T) {
	h := harnessNew(t, nil, harnessNotStarted())
	const sid, run = "sess_prog", "run-prog-1"
	live := func(u kiro.SessionUpdate, reply string, tool *kiro.ToolCallState) []pluginbridge.PluginEvent {
		t.Helper()
		evs := h.a.eventsForUpdate(kiro.LiveUpdate{SessionID: sid, Update: u, RunID: run, Reply: reply, Tool: tool})
		for _, ev := range evs {
			eventsTestCheckBase(t, ev, sid)
			if ev.Payload[payloadRunID] != run {
				t.Errorf("插件 Turn 的进度事件应带 run_id %s：%v", run, ev.Payload)
			}
			if ev.Status != statusRunning {
				t.Errorf("进度事件的 status 应为 running（Hub 把 failed 当作终态），实际为 %q", ev.Status)
			}
			if strings.Contains(ev.Summary, "机密思考") || strings.Contains(fmt.Sprint(ev.Payload[payloadText]), "机密思考") {
				t.Errorf("思考内容不应进入 summary 与 text：%+v", ev)
			}
			eventsTestWire(t, ev)
		}
		return evs
	}
	one := func(evs []pluginbridge.PluginEvent, what string) pluginbridge.PluginEvent {
		t.Helper()
		if len(evs) != 1 {
			t.Fatalf("%s 应产生 1 个事件，实际为 %d 个：%+v", what, len(evs), evs)
		}
		return evs[0]
	}

	// 受理之前尾随的状态更新不产生事件，也不算 Turn 开始。
	if evs := live(kiro.SessionUpdate{SessionUpdate: kiro.UpdateConfigOption}, "", nil); len(evs) != 0 {
		t.Fatalf("没有改变目录的 config_option_update 不应产生事件：%+v", evs)
	}
	started := one(live(eventsTestInfo(kiro.InfoUserMessageIDAssigned), "", nil), "user_message_id_assigned")
	if started.Type != eventRunStarted || started.Summary != eventsSummaryRunStarted {
		t.Errorf("第一条受理信号应产生 run.started，实际为 %q：%q", started.Type, started.Summary)
	}
	if _, ok := started.Payload[payloadText]; ok {
		t.Errorf("回复为空时不应带 text：%v", started.Payload)
	}
	for _, u := range []kiro.SessionUpdate{eventsTestInfo(kiro.InfoTurnStart), eventsTestChunk(kiro.UpdateAgentThoughtChunk, "机密思考")} {
		if evs := live(u, "", nil); len(evs) != 0 {
			t.Errorf("%s 不应产生进度事件：%+v", u.SessionUpdate, evs)
		}
	}

	reply := one(live(eventsTestChunk(kiro.UpdateAgentMessageChunk, "你好"), "你好", nil), "agent_message_chunk")
	if reply.Type != eventSessionUpdated || reply.Summary != "你好" || reply.Payload[payloadText] != "你好" {
		t.Errorf("回复片段应为 session.updated，summary 与 text 为当前回复，实际为 %q：%q、%v", reply.Type, reply.Summary, reply.Payload[payloadText])
	}

	toolCase := []struct {
		kind, status, wantStep, wantSummary, failure string
	}{
		{kiro.UpdateToolCall, "pending", statusRunning, "正在调用工具：写入 hello.txt", ""},
		{kiro.UpdateToolCallUpdate, "in_progress", statusRunning, "正在调用工具：写入 hello.txt", ""},
		{kiro.UpdateToolCallUpdate, "completed", statusCompleted, "工具调用完成：写入 hello.txt", ""},
		{kiro.UpdateToolCallUpdate, "failed", statusFailed, "工具调用失败：写入 hello.txt", "denied"},
	}
	for _, c := range toolCase {
		u, tc := eventsTestTool(c.kind, kiro.ToolCallState{ToolCallID: "write_toolu_1", Title: "写入  hello.txt\n", Kind: "edit", Status: c.status, FailureReason: c.failure})
		ev := one(live(u, "你好", tc), c.kind+" "+c.status)
		tool := eventsTestMap(t, "payload.tool", ev.Payload[payloadTool])
		want := map[string]any{"tool_call_id": "write_toolu_1", "title": "写入 hello.txt", "kind": "edit", "status": c.wantStep}
		if c.failure != "" {
			want["failure_reason"] = c.failure
		}
		if ev.Type != eventSessionUpdated || ev.Summary != c.wantSummary || !reflect.DeepEqual(tool, want) {
			t.Errorf("%s（%s）应为 session.updated、summary %q、tool %v，实际为 %q、%q、%v", c.kind, c.status, c.wantSummary, want, ev.Type, ev.Summary, tool)
		}
		if ev.Payload[payloadText] != "你好" {
			t.Errorf("工具步骤的事件应带当前回复摘要 text，实际为 %v", ev.Payload[payloadText])
		}
	}
	u, tc := eventsTestTool(kiro.UpdateToolCall, kiro.ToolCallState{ToolCallID: "run_command_toolu_2", Command: "echo  hi\n  there", Status: "pending"})
	if ev := one(live(u, "", tc), "没有标题的工具调用"); eventsTestMap(t, "payload.tool", ev.Payload[payloadTool])["title"] != "echo hi there" {
		t.Errorf("没有标题时应取审批中的命令文本并折叠空白：%v", ev.Payload[payloadTool])
	}
	u, tc = eventsTestTool(kiro.UpdateToolCall, kiro.ToolCallState{ToolCallID: "t3", Title: strings.Repeat("标", 500), Status: "pending"})
	if ev := one(live(u, "", tc), "过长标题的工具调用"); utf8.RuneCountInString(eventsTestMap(t, "payload.tool", ev.Payload[payloadTool])["title"].(string)) != eventsMaxToolTitleRunes {
		t.Errorf("工具标题应截断到 %d 个字符", eventsMaxToolTitleRunes)
	}

	for _, kind := range []string{kiro.InfoTurnEnd, kiro.InfoTurnCompletion, kiro.InfoContextUsage} {
		if evs := live(eventsTestInfo(kind), "你好", nil); len(evs) != 0 {
			t.Errorf("kind 为 %s 的 session_info_update 只是进度，不应产生事件：%+v", kind, evs)
		}
	}

	longReply := strings.Repeat("长回复", 400)
	ev := one(live(eventsTestChunk(kiro.UpdateAgentMessageChunk, "复"), longReply, nil), "长回复片段")
	if ev.Summary != string([]rune(longReply)[:600]) || ev.Payload[payloadText] != ev.Summary {
		t.Errorf("回复摘要应为回复的前 600 个字符，实际 %d 个字符", utf8.RuneCountInString(ev.Summary))
	}

	evs := h.a.eventsForUpdate(kiro.LiveUpdate{SessionID: sid, Update: kiro.SessionUpdate{SessionUpdate: kiro.UpdateConfigOption}, RunID: run, Reply: "你好", CatalogChanged: true})
	if len(evs) != 1 || evs[0].Type != eventSessionUpdated || evs[0].Status != statusRunning || evs[0].Payload[payloadRunID] != run ||
		evs[0].Payload[payloadText] != "你好" || evs[0].Summary != eventsSummaryCatalog {
		t.Errorf("Turn 进行中改变目录的 config_option_update 应产生带 run_id 与当前回复 text 的 running session.updated：%+v", evs)
	}
	evs = h.a.eventsForUpdate(kiro.LiveUpdate{SessionID: sid, Update: kiro.SessionUpdate{SessionUpdate: kiro.UpdateCurrentMode, CurrentModeID: "spec"}, CatalogChanged: true})
	if len(evs) != 1 || evs[0].Type != eventSessionInfo || evs[0].Status != statusIdle || evs[0].Summary != eventsSummaryCatalog ||
		evs[0].Payload[payloadRunID] != nil || evs[0].Payload[payloadText] != nil {
		t.Errorf("没有插件 Turn 时改变目录的 current_mode_update 应产生 idle、不带 run_id 与 text 的 session.info：%+v", evs)
	}
	eventsTestCheckBase(t, evs[0], sid)
	// 受理之前（run.started 之前）就改变目录的更新同样只是刷新：Turn 还没有被受理，不归入这次运行。
	evs = h.a.eventsForUpdate(kiro.LiveUpdate{SessionID: sid, Update: kiro.SessionUpdate{SessionUpdate: kiro.UpdateConfigOption}, RunID: "run-prog-unacked", CatalogChanged: true})
	if len(evs) != 1 || evs[0].Type != eventSessionInfo || evs[0].Status != statusIdle || evs[0].Payload[payloadRunID] != nil {
		t.Errorf("尚未受理的 Turn 期间改变目录的更新应产生 idle 的 session.info：%+v", evs)
	}
	if evs := h.a.eventsForUpdate(kiro.LiveUpdate{SessionID: sid, Update: eventsTestChunk(kiro.UpdateAgentMessageChunk, "x")}); len(evs) != 0 {
		t.Errorf("不属于插件 Turn 的更新不应产生进度事件：%+v", evs)
	}

	// 第一条受理信号是回复片段或工具调用时，run.started 同时带上它的内容。
	first := h.a.eventsForUpdate(kiro.LiveUpdate{SessionID: sid, Update: eventsTestChunk(kiro.UpdateAgentMessageChunk, "直接回复"), RunID: "run-prog-2", Reply: "直接回复"})
	if len(first) != 1 || first[0].Type != eventRunStarted || first[0].Summary != "直接回复" || first[0].Payload[payloadText] != "直接回复" {
		t.Errorf("以回复片段开始的 Turn 应产生 summary 为回复的 run.started：%+v", first)
	}
	u, tc = eventsTestTool(kiro.UpdateToolCall, kiro.ToolCallState{ToolCallID: "t4", Title: "读取文件", Kind: "read", Status: "pending"})
	first = h.a.eventsForUpdate(kiro.LiveUpdate{SessionID: sid, Update: u, RunID: "run-prog-3", Tool: tc})
	if len(first) != 1 || first[0].Type != eventRunStarted || first[0].Summary != "正在调用工具：读取文件" || first[0].Payload[payloadTool] == nil {
		t.Errorf("以工具调用开始的 Turn 应产生带 tool 的 run.started：%+v", first)
	}
}

// 覆盖：设计 Hub 0.1.24 Integration Constraints（事件编码后每行必须小于 2 MiB，摘要与附加字段有长度上限）
func TestEventsSizeLimits(t *testing.T) {
	h := harnessNew(t, nil, harnessNotStarted())
	huge := strings.Repeat("x", 3<<20)
	ev := h.a.sessionEvent("sess_big", eventRunStarted, statusRunning, "开始", map[string]any{
		payloadRunID:          "run-big",
		payloadDetailSnapshot: map[string]any{"title": huge},
		payloadText:           "回复",
	})
	if _, ok := ev.Payload[payloadDetailSnapshot]; ok {
		t.Error("过大的 detail_snapshot 应被省略")
	}
	if ev.Payload[payloadText] != "回复" || ev.Payload[payloadRunID] != "run-big" {
		t.Errorf("省略 detail_snapshot 后已够小，其余字段应保留：%v", ev.Payload)
	}
	eventsTestCheckBase(t, ev, "sess_big")
	eventsTestWire(t, ev)
	logged := false
	for _, line := range h.logLines() {
		logged = logged || strings.Contains(line, string(msgEventsTrimmed))
	}
	if !logged {
		t.Errorf("省略字段时应记录中文日志：%q", h.logLines())
	}

	ev = h.a.sessionEvent("sess_big", eventSessionUpdated, statusIdle, strings.Repeat("长", 5000), map[string]any{
		payloadRunID:       "run-big",
		payloadSessionHint: map[string]any{"title": "标题"},
		"custom":           huge,
	})
	if _, ok := ev.Payload["custom"]; ok || ev.Payload[payloadRunID] != "run-big" || ev.Payload[payloadSessionHint] == nil {
		t.Errorf("仍然过大时只保留必含的键：%v", ev.Payload)
	}
	if n := utf8.RuneCountInString(ev.Summary); n > eventsSummaryRunes {
		t.Errorf("仍然过大时 summary 应截断到 %d 个字符以内，实际 %d 个", eventsSummaryRunes, n)
	}
	eventsTestCheckBase(t, ev, "sess_big")
	eventsTestWire(t, ev)

	bigReply := strings.Repeat("回复内容", 1<<18) // 1M 个字符
	evs := h.a.eventsForUpdate(kiro.LiveUpdate{SessionID: "sess_big", Update: eventsTestChunk(kiro.UpdateAgentMessageChunk, "容"), RunID: "run-big-2", Reply: bigReply})
	if len(evs) != 1 || utf8.RuneCountInString(evs[0].Summary) != eventsSummaryRunes || utf8.RuneCountInString(evs[0].Payload[payloadText].(string)) != eventsSummaryRunes {
		t.Fatalf("很长的回复的进度事件 summary 与 text 应为前 %d 个字符：%d 个事件", eventsSummaryRunes, len(evs))
	}
	if line := eventsTestWire(t, evs[0]); len(line) > 64<<10 {
		t.Errorf("回复很长时进度事件仍应很小，实际 %d 字节", len(line))
	}
}
