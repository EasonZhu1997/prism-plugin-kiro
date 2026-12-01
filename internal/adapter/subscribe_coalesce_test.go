package adapter

// 本文件测试回复进度事件的合并（设计决定 D15；subscribe.go 的 publishReplyProgress，events.go 的 handleLiveUpdate）：同一会话
// 静默之后的第一条立即推送，之后每 200 毫秒的窗口至多推送一条、只推可见内容有变化的最新一条，回复的变化最晚在窗口结束时推出
// （需求 13.1 的 1 秒以内）；同一会话的其他事件与终态事件推送之前先推出待推送的一条，工具步骤逐条推送（需求 13.2、13.10）；
// 终态之后、退订与 adapter.close 之后不再推送（需求 13.8）；各会话互不影响（需求 6.7）。与详情缓存（设计决定 D14）的组合：
// 轮询推送的带 detail_snapshot 的 session.info 之前同样先推出待推送的一条，终态事件的 detail_snapshot 按 Turn 结束之后的状态
// 给出（Hub 的缓存由 detail_hub_cache_test.go 的 detailTestHubStore 模拟）。窗口在 kiro.ManualClock 上计时，测试只推进虚拟
// 时间，不依赖真实的等待时长。测试辅助以 subscribeCoalesceTest 开头；subscribeTest 开头的辅助在 subscribe_push_test.go 与
// subscribe_poll_test.go。

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

// subscribeCoalesceTestChunk 返回插件 Turn runID 的一条回复片段的实时更新，截至这条更新的回复为 reply（与 SessionManager
// 交给 SessionHooks.Update 的形状相同）。
func subscribeCoalesceTestChunk(sessionID, runID, reply string) kiro.LiveUpdate {
	return kiro.LiveUpdate{SessionID: sessionID, RunID: runID, Reply: reply,
		Update: kiro.SessionUpdate{SessionUpdate: kiro.UpdateAgentMessageChunk}}
}

// subscribeCoalesceTestIsReply 匹配 Turn runID 的回复进度事件：带该 run_id 的 session.updated，不带工具步骤与 detail_snapshot。
func subscribeCoalesceTestIsReply(e pluginbridge.PluginEvent, runID string) bool {
	_, tool := e.Payload[payloadTool]
	_, snap := e.Payload[payloadDetailSnapshot]
	return e.Type == eventSessionUpdated && e.Payload[payloadRunID] == runID && !tool && !snap
}

// subscribeCoalesceTestText 返回事件的 payload.text（没有时为空串）。
func subscribeCoalesceTestText(e pluginbridge.PluginEvent) string {
	text, _ := e.Payload[payloadText].(string)
	return text
}

// subscribeCoalesceTestTexts 返回 events 中 Turn runID 的回复进度事件的 payload.text，按推送顺序。
func subscribeCoalesceTestTexts(events []pluginbridge.PluginEvent, runID string) []string {
	var out []string
	for _, e := range events {
		if subscribeCoalesceTestIsReply(e, runID) {
			out = append(out, subscribeCoalesceTestText(e))
		}
	}
	return out
}

// subscribeCoalesceTestReplyIs 返回匹配 Turn runID 中 payload.text 为 text 的回复进度事件的函数。
func subscribeCoalesceTestReplyIs(runID, text string) func(pluginbridge.PluginEvent) bool {
	return func(e pluginbridge.PluginEvent) bool {
		return subscribeCoalesceTestIsReply(e, runID) && subscribeCoalesceTestText(e) == text
	}
}

// subscribeCoalesceTestView 是会话合并状态的快照。
type subscribeCoalesceTestView struct {
	runID      string
	ended      bool
	hasPending bool
	pending    string // 待推送事件的 payload.text
	window     bool   // 窗口的计时器正在计时
}

// subscribeCoalesceTestState 返回会话的合并状态；会话没有合并状态时 ok 为 false。
func subscribeCoalesceTestState(h *harness, sessionID string) (v subscribeCoalesceTestView, ok bool) {
	st := h.a.subs
	st.mu.Lock()
	defer st.mu.Unlock()
	p := st.progress[sessionID]
	if p == nil {
		return v, false
	}
	v = subscribeCoalesceTestView{runID: p.runID, ended: p.ended, window: p.timer != nil}
	if p.pending != nil {
		v.hasPending, v.pending = true, subscribeCoalesceTestText(*p.pending)
	}
	return v, true
}

// subscribeCoalesceTestNoWindowTimer 检查 ManualClock 上没有不长于一个窗口的计时器（合并窗口的计时器已停止；轮询的计时器为
// 25 秒，不受影响）。
func subscribeCoalesceTestNoWindowTimer(t *testing.T, h *harness, what string) {
	t.Helper()
	for _, d := range h.manual.Pending() {
		if d <= subscribeProgressWindow {
			t.Errorf("%s应已停止合并窗口的计时器，实际待触发的计时器为 %v", what, h.manual.Pending())
			return
		}
	}
}

// subscribeCoalesceTestSince 返回 sub 第 n 个之后收到的事件（不含标记事件）。
func subscribeCoalesceTestSince(sub *harnessCollector[pluginbridge.PluginEvent], n int) []pluginbridge.PluginEvent {
	var out []pluginbridge.PluginEvent
	for _, e := range sub.snapshot()[n:] {
		if e.Type != subscribeTestFlushType {
			out = append(out, e)
		}
	}
	return out
}

// subscribeCoalesceTestRun 返回 events 中 payload.run_id 为 runID 的事件。
func subscribeCoalesceTestRun(events []pluginbridge.PluginEvent, runID string) []pluginbridge.PluginEvent {
	var out []pluginbridge.PluginEvent
	for _, e := range events {
		if e.Payload[payloadRunID] == runID {
			out = append(out, e)
		}
	}
	return out
}

// 覆盖：需求 13.1、13.10（设计决定 D15：一轮 300 个回复片段的突发，与 Panel 检查中 1.1 秒内约 587 个进度事件的那一轮相当。
// 虚拟时间不前进时窗口不会结束，回复进度事件恰好 2 条——静默之后的第一条立即推送，最新的一条在终态之前推出——逐片段推送时
// 为 300 条；最后一条回复进度与终态的 summary 都是完整回复的前 600 个字符；run.started 在前、终态在后，终态之后没有该 Turn 的
// 进度事件，窗口的计时器已停止，推进时钟也不再推送）
func TestSubscribeCoalesceBurst(t *testing.T) {
	const sess, chunks = "sess_coalesce-burst", 300
	var b strings.Builder
	for i := 1; i <= chunks; i++ {
		fmt.Fprintf(&b, "%d\n", i)
	}
	reply := b.String() // 1092 个字符，每个数字一行
	sc := harnessSessionScenario(sess)
	sc.Prompt.Default = &fakeacp.TurnSpec{Steps: []fakeacp.Step{{Type: fakeacp.StepMessage, Text: reply, Chunks: chunks}}}
	h := harnessNew(t, sc, harnessManualClock())
	sub := h.subscribe(h.native(sess))
	subscribeTestAwaitIdle(t, h, sess)

	rec := h.waitTurn(h.prompt(sess, "从 1 数到 300，每个数字一行"))
	if rec.Status != kiro.TurnCompleted || rec.Reply != reply {
		t.Fatalf("Turn 应以 completed 结束并得到完整回复，实际为 %s（%d 个字符）", rec.Status, len(rec.Reply))
	}
	term := sub.waitFor("终态事件", subscribeTestIsTerminal)
	events := subscribeCoalesceTestRun(subscribeTestFlush(t, h, sub, sess), rec.RunID)

	full := eventsReplySummary(reply)
	texts := subscribeCoalesceTestTexts(events, rec.RunID)
	if len(texts) != 2 {
		t.Fatalf("%d 个片段的突发应只产生 2 条回复进度事件（静默之后的第一条与终态之前推出的一条），实际 %d 条", chunks, len(texts))
	}
	if first := texts[0]; first == "" || !strings.HasPrefix(reply, first) || len(first) >= len(full) {
		t.Errorf("第一条回复进度应为第一个片段之后的回复，实际为 %q", first)
	}
	if texts[1] != full {
		t.Errorf("最后一条回复进度应带完整回复的前 600 个字符，实际 %d 个字符", len([]rune(texts[1])))
	}
	if term.Summary != full {
		t.Errorf("终态事件的 summary 应为完整回复的前 600 个字符，实际 %d 个字符", len([]rune(term.Summary)))
	}
	if len(events) == 0 || events[0].Type != eventRunStarted || !subscribeTestIsTerminal(events[len(events)-1]) {
		t.Errorf("该 Turn 的事件应以 run.started 开始、以终态事件结束，实际为 %s", subscribeCoalesceTestTypes(events))
	}
	if n := len(events); n != 4 {
		t.Errorf("该 Turn 应恰好有 4 个事件（run.started、2 条回复进度与终态），实际为 %s", subscribeCoalesceTestTypes(events))
	}

	// 终态之后窗口已停止：推进时钟不再推送该 Turn 的进度。
	if v, ok := subscribeCoalesceTestState(h, sess); !ok || !v.ended || v.window || v.hasPending || v.runID != rec.RunID {
		t.Errorf("终态之后合并状态应标记该 Turn 已结束且没有窗口与待推送的事件，实际为 %+v（ok=%v）", v, ok)
	}
	subscribeCoalesceTestNoWindowTimer(t, h, "终态之后")
	seen := len(sub.snapshot())
	h.manual.Advance(time.Second)
	// SessionManager 不会在终态之后分发该 Turn 的片段；这里直接交给合并，确认终态之后的回复进度一律丢弃。
	late := eventsReplySummary(reply + "迟到的片段")
	h.a.publishReplyProgress(sess, rec.RunID, h.a.sessionEvent(sess, eventSessionUpdated, statusRunning, late,
		map[string]any{payloadRunID: rec.RunID, payloadText: late}))
	subscribeTestFlush(t, h, sub, sess)
	if after := subscribeCoalesceTestSince(sub, seen); len(after) != 0 {
		t.Errorf("终态之后不应再推送该 Turn 的事件，实际推送了 %s", subscribeCoalesceTestTypes(after))
	}
}

// 覆盖：需求 13.1（设计决定 D15 的窗口：静默之后的第一条立即推送；窗口内只保留最新的一条，窗口结束之前不推送、结束时推出，
// 回复的变化因此最晚在 200 毫秒后推出；可见内容与上次推送的相同（只有 ID 与时间不同，或回复超过 600 个字符、摘要不再变化）
// 时不推送，窗口结束后回到静默，之后的第一条又立即推送）
func TestSubscribeCoalesceWindow(t *testing.T) {
	const sess, runID = "sess_coalesce-window", "run-coalesce-window"
	h := harnessNew(t, harnessSessionScenario(sess), harnessManualClock())
	sub := h.subscribe(h.native(sess))
	subscribeTestAwaitIdle(t, h, sess)
	h.a.eventsMarkStarted(runID) // run.started 已推送：之后的回复片段只产生回复进度事件
	chunk := func(reply string) { h.a.handleLiveUpdate(subscribeCoalesceTestChunk(sess, runID, reply)) }
	state := func() subscribeCoalesceTestView {
		v, _ := subscribeCoalesceTestState(h, sess)
		return v
	}

	chunk("一")
	sub.waitFor("静默之后的第一条", subscribeCoalesceTestReplyIs(runID, "一"))
	chunk("一二")
	chunk("一二三")
	if v := state(); !v.window || v.pending != "一二三" {
		t.Fatalf("窗口内应只保留最新的一条并继续计时，实际为 %+v", v)
	}
	if !slices.Contains(h.manual.Pending(), subscribeProgressWindow) {
		t.Fatalf("窗口应在注入的时钟上计时 %v，实际待触发的计时器为 %v", subscribeProgressWindow, h.manual.Pending())
	}
	h.manual.Advance(subscribeProgressWindow - time.Millisecond)
	if v := state(); v.pending != "一二三" {
		t.Fatalf("窗口结束之前不应推送待推送的一条，实际状态为 %+v", v)
	}
	h.manual.Advance(time.Millisecond)
	sub.waitFor("窗口结束时推出的最新一条", subscribeCoalesceTestReplyIs(runID, "一二三"))
	if v := state(); !v.window || v.hasPending {
		t.Errorf("推出之后应开始下一个窗口，实际为 %+v", v)
	}

	// 可见内容相同的更新（新的事件 ID 与时间）不推送，窗口结束后回到静默。
	chunk("一二三")
	h.manual.Advance(subscribeProgressWindow)
	h.eventually("窗口结束后回到静默", func() bool { v := state(); return !v.window && !v.hasPending })
	chunk("一二三四")
	sub.waitFor("回到静默之后的第一条", subscribeCoalesceTestReplyIs(runID, "一二三四"))

	// 回复超过 600 个字符之后摘要不再变化：只推送一次。
	long := strings.Repeat("长", eventsSummaryRunes)
	chunk(long + "甲")
	h.manual.Advance(subscribeProgressWindow)
	sub.waitFor("超过 600 个字符的回复", subscribeCoalesceTestReplyIs(runID, long))
	chunk(long + "甲乙")
	h.manual.Advance(subscribeProgressWindow)
	h.eventually("摘要不变时窗口结束后回到静默", func() bool { v := state(); return !v.window && !v.hasPending })
	chunk(long + "甲乙丙")
	if v := state(); v.window || v.hasPending {
		t.Errorf("静默时可见内容与上次推送的相同，不应推送也不应开始窗口，实际为 %+v", v)
	}

	events := subscribeTestFlush(t, h, sub, sess)
	want := []string{"一", "一二三", "一二三四", long}
	if got := subscribeCoalesceTestTexts(events, runID); !slices.Equal(got, want) {
		t.Errorf("回复进度事件的 text 应依次为 %q，实际为 %q", subscribeCoalesceTestClip(want), subscribeCoalesceTestClip(got))
	}
}

// 覆盖：需求 13.1、13.2、13.10、16.1（设计决定 D15 的保序：真实 Turn 中，工具步骤、approval.required 与终态事件推送之前都先推出
// 待推送的回复进度，事件带的回复不倒退；工具步骤逐条推送，running、running、running、completed 一个不少；终态之后没有该 Turn
// 的回复进度，窗口的计时器已停止。虚拟时间不前进，第一条之后的回复片段都只能由这些事件推出）
func TestSubscribeCoalesceFlushesBeforeOtherEvents(t *testing.T) {
	const sess, gate = "sess_coalesce-order", "coalesce-order-gate"
	params, err := json.Marshal(map[string]any{
		"sessionId": sess,
		"toolCall":  map[string]any{"toolCallId": "tooluse_coalesce-order", "title": "echo order", "status": "pending"},
		"options": []map[string]any{
			{"optionId": "accept", "name": "Allow", "kind": "allow_once"},
			{"optionId": "reject", "name": "Reject", "kind": "reject_once"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	const first, second, third = "第一段回复。", "第二段回复。", "第三段回复。"
	sc := harnessSessionScenario(sess)
	// 审批请求之后停在闸门处（Fake 不等待回复），打开闸门后继续回复并结束 Turn，审批由 Turn 结束时以 cancelled 收敛。
	sc.Prompt.Default = &fakeacp.TurnSpec{Steps: []fakeacp.Step{
		{Type: fakeacp.StepMessage, Text: first, Chunks: 3},
		{Type: fakeacp.StepTool, Title: "合并测试的工具", Output: "ok"},
		{Type: fakeacp.StepMessage, Text: second, Chunks: 3},
		{Type: fakeacp.StepRequest, Method: kiro.MethodRequestPermission, Params: params},
		{Type: fakeacp.StepGate, Name: gate},
		{Type: fakeacp.StepMessage, Text: third, Chunks: 3},
	}}
	h := harnessNew(t, sc, harnessManualClock())
	sub := h.subscribe(h.native(sess))
	subscribeTestAwaitIdle(t, h, sess)

	turn := h.prompt(sess, "请按顺序处理")
	sub.waitFor("approval.required", func(e pluginbridge.PluginEvent) bool { return e.Type == eventApprovalRequired })
	h.world.OpenGate(gate)
	rec := h.waitTurn(turn)
	sub.waitFor("终态事件", subscribeTestIsTerminal)
	events := subscribeCoalesceTestRun(subscribeTestFlush(t, h, sub, sess), rec.RunID)
	if rec.Reply != first+second+third {
		t.Fatalf("前提：回复应为三段相连，实际为 %q", rec.Reply)
	}

	last, terminal := "", false
	var steps []string
	var approvals int
	for _, e := range events {
		switch {
		case subscribeCoalesceTestIsReply(e, rec.RunID):
			if terminal {
				t.Errorf("终态之后不应再推送回复进度：%q", subscribeCoalesceTestText(e))
			}
			text := subscribeCoalesceTestText(e)
			if !strings.HasPrefix(text, last) {
				t.Errorf("回复进度不应倒退：%q 之后为 %q", last, text)
			}
			last = text
		case e.Type == eventSessionUpdated && e.Payload[payloadTool] != nil:
			if len(steps) == 0 && last != first {
				t.Errorf("第一个工具步骤之前应已推出第一段回复，实际最近的回复进度为 %q", last)
			}
			if text := subscribeCoalesceTestText(e); text != first {
				t.Errorf("工具步骤事件应带截至此刻的回复 %q，实际为 %q", first, text)
			}
			tool, _ := e.Payload[payloadTool].(map[string]any)
			status, _ := tool["status"].(string)
			steps = append(steps, status)
		case e.Type == eventApprovalRequired:
			approvals++
			if last != first+second {
				t.Errorf("approval.required 之前应已推出前两段回复，实际最近的回复进度为 %q", last)
			}
		case subscribeTestIsTerminal(e):
			terminal = true
			if last != rec.Reply {
				t.Errorf("终态之前应已推出完整回复，实际最近的回复进度为 %q", last)
			}
		}
	}
	if want := []string{statusRunning, statusRunning, statusRunning, statusCompleted}; !slices.Equal(steps, want) {
		t.Errorf("工具步骤应逐条推送 %v，实际为 %v", want, steps)
	}
	if approvals != 1 || !terminal {
		t.Errorf("应收到 1 个 approval.required 与终态事件，实际为 %s", subscribeCoalesceTestTypes(events))
	}
	// 虚拟时间不前进：第一个片段立即推送，其余都由下一个事件之前的推出带出（工具步骤、审批与终态之前各一条）。
	want := []string{"第一", first, first + second, first + second + third}
	if got := subscribeCoalesceTestTexts(events, rec.RunID); !slices.Equal(got, want) {
		t.Errorf("回复进度事件的 text 应依次为 %q，实际为 %q", want, got)
	}
	subscribeCoalesceTestNoWindowTimer(t, h, "终态之后")
}

// 覆盖：需求 13.8、4.12（设计决定 D15：会话还有其他订阅时，退订的订阅之后不再收到事件，待推送的一条照常推给留下的订阅；
// 最后一个订阅结束时丢弃待推送的事件并停止窗口，重新订阅不会收到之前待推送的事件；adapter.close 同样丢弃待推送的事件）
func TestSubscribeCoalesceUnsubscribeAndClose(t *testing.T) {
	const sess, runID = "sess_coalesce-unsub", "run-coalesce-unsub"
	h := harnessNew(t, harnessSessionScenario(sess), harnessManualClock())
	stay := h.subscribe(h.native(sess))
	leave := h.subscribe(h.native(sess))
	subscribeTestAwaitIdle(t, h, sess)
	h.a.eventsMarkStarted(runID)
	chunk := func(reply string) { h.a.handleLiveUpdate(subscribeCoalesceTestChunk(sess, runID, reply)) }

	chunk("一")
	stay.waitFor("第一条", subscribeCoalesceTestReplyIs(runID, "一"))
	leave.waitFor("第一条", subscribeCoalesceTestReplyIs(runID, "一"))
	chunk("一二")
	leave.stop()
	leave.waitClosed("退订后 channel 关闭")
	received := len(leave.snapshot())
	h.manual.Advance(subscribeProgressWindow)
	stay.waitFor("窗口结束时推给留下的订阅", subscribeCoalesceTestReplyIs(runID, "一二"))
	if n := len(leave.snapshot()); n != received {
		t.Errorf("退订之后不应再收到事件：退订时 %d 个，之后 %d 个", received, n)
	}

	chunk("一二三") // 窗口内：待推送
	stay.stop()
	stay.waitClosed("最后一个订阅退订后 channel 关闭")
	if v, ok := subscribeCoalesceTestState(h, sess); ok {
		t.Errorf("最后一个订阅结束后应丢弃合并状态，实际为 %+v", v)
	}
	subscribeCoalesceTestNoWindowTimer(t, h, "最后一个订阅结束后")

	again := h.subscribe(h.native(sess))
	subscribeTestAwaitIdle(t, h, sess)
	h.manual.Advance(subscribeProgressWindow)
	chunk("一二三四")
	again.waitFor("重新订阅后静默之后的第一条", subscribeCoalesceTestReplyIs(runID, "一二三四"))
	if got := subscribeCoalesceTestTexts(subscribeTestFlush(t, h, again, sess), runID); !slices.Equal(got, []string{"一二三四"}) {
		t.Errorf("重新订阅之后只应收到之后的回复进度，实际为 %q", got)
	}
	for _, e := range stay.snapshot() {
		if subscribeCoalesceTestText(e) == "一二三" {
			t.Error("最后一个订阅结束时待推送的一条应被丢弃，却推给了该订阅")
		}
	}

	chunk("一二三四五") // 窗口内：待推送
	h.a.closeSubscriptions()
	again.waitClosed("adapter.close 之后 channel 关闭")
	h.a.subs.mu.Lock()
	left := len(h.a.subs.progress)
	h.a.subs.mu.Unlock()
	if left != 0 {
		t.Errorf("adapter.close 之后应丢弃全部合并状态，实际还有 %d 个", left)
	}
	subscribeCoalesceTestNoWindowTimer(t, h, "adapter.close 之后")
	chunk("一二三四五六") // 关闭之后直接丢弃
	if _, ok := subscribeCoalesceTestState(h, sess); ok {
		t.Error("adapter.close 之后不应再建立合并状态")
	}
}

// 覆盖：需求 6.7（设计决定 D15：两个会话的合并互不影响——一个会话的窗口不推迟另一个会话的第一条，一个会话的终态只推出并结束
// 本会话待推送的一条，另一个会话的窗口照常结束并推出；每个订阅只收到本会话的事件）
func TestSubscribeCoalesceSessionsIsolated(t *testing.T) {
	const sessA, sessB, runA, runB = "sess_coalesce-iso-a", "sess_coalesce-iso-b", "run-coalesce-iso-a", "run-coalesce-iso-b"
	h := harnessNew(t, harnessSessionScenario(sessA, sessB), harnessManualClock())
	subA, subB := h.subscribe(h.native(sessA)), h.subscribe(h.native(sessB))
	subscribeTestAwaitIdle(t, h, sessA, sessB)
	h.a.eventsMarkStarted(runA)
	h.a.eventsMarkStarted(runB)

	h.a.handleLiveUpdate(subscribeCoalesceTestChunk(sessA, runA, "甲"))
	h.a.handleLiveUpdate(subscribeCoalesceTestChunk(sessA, runA, "甲乙"))
	h.a.handleLiveUpdate(subscribeCoalesceTestChunk(sessB, runB, "子"))
	h.a.handleLiveUpdate(subscribeCoalesceTestChunk(sessB, runB, "子丑"))
	subA.waitFor("会话 A 的第一条", subscribeCoalesceTestReplyIs(runA, "甲"))
	subB.waitFor("会话 B 的第一条（不受会话 A 的窗口影响）", subscribeCoalesceTestReplyIs(runB, "子"))

	rec := kiro.TurnRecord{RunID: runA, SessionID: sessA, Status: kiro.TurnCompleted, StopReason: kiro.StopReasonEndTurn,
		Reply: "甲乙", StartedAt: h.manual.Now(), EndedAt: h.manual.Now()}
	h.a.handleTurnEnded(rec)
	subA.waitFor("会话 A 的终态事件", subscribeTestIsTerminal)
	if v, _ := subscribeCoalesceTestState(h, sessB); !v.window || v.pending != "子丑" {
		t.Errorf("会话 A 的终态不应推出或结束会话 B 的窗口，会话 B 的状态为 %+v", v)
	}
	h.manual.Advance(subscribeProgressWindow)
	subB.waitFor("会话 B 窗口结束时推出的一条", subscribeCoalesceTestReplyIs(runB, "子丑"))

	eventsA := subscribeTestFlush(t, h, subA, sessA)
	eventsB := subscribeTestFlush(t, h, subB, sessB)
	if got := subscribeCoalesceTestTexts(eventsA, runA); !slices.Equal(got, []string{"甲", "甲乙"}) {
		t.Errorf("会话 A 的回复进度应为 [甲 甲乙]（终态之前推出待推送的一条），实际为 %q", got)
	}
	if last := eventsA[len(eventsA)-1]; !subscribeTestIsTerminal(last) {
		t.Errorf("会话 A 的终态事件应在最后，实际最后为 %s", last.Type)
	}
	if got := subscribeCoalesceTestTexts(eventsB, runB); !slices.Equal(got, []string{"子", "子丑"}) {
		t.Errorf("会话 B 的回复进度应为 [子 子丑]，实际为 %q", got)
	}
	subscribeTestCheckOwn(t, eventsA, sessA, runA)
	subscribeTestCheckOwn(t, eventsB, sessB, runB)
}

// 覆盖：需求 13.6、13.1（设计决定 D15 与 D14：轮询发现变化时推送的 session.info 带 detail_snapshot，推送之前同样先推出待推送的
// 回复进度，顺序与到达的顺序一致；窗口照常计时，结束时不重复推送已推出的一条）。轮询只比较没有插件发起 Active_Turn 的会话，
// 这里把回复片段直接交给 handleLiveUpdate，会话因此仍算空闲，相当于 Turn 在轮询判断会话空闲之后才开始。轮询间隔设为窗口的
// 四分之三：推进一个轮询间隔时窗口还没有结束，待推送的一条只能由轮询事件之前的推出带出。
func TestSubscribeCoalescePollInfoFlushesFirst(t *testing.T) {
	const sess, runID, title = "sess_coalesce-poll", "run-coalesce-poll", "其他客户端改的标题"
	h := harnessNew(t, harnessSessionScenario(sess), harnessManualClock(),
		harnessConfig(func(c *Config) { c.PollInterval = subscribeProgressWindow * 3 / 4 }))
	other := subscribeTestOther(t, h)
	sub := h.subscribe(h.native(sess))
	subscribeTestAwaitIdle(t, h, sess)
	h.a.eventsMarkStarted(runID) // run.started 已推送：之后的回复片段只产生回复进度事件
	chunk := func(reply string) { h.a.handleLiveUpdate(subscribeCoalesceTestChunk(sess, runID, reply)) }
	state := func() subscribeCoalesceTestView {
		v, _ := subscribeCoalesceTestState(h, sess)
		return v
	}

	chunk("一")
	sub.waitFor("静默之后的第一条", subscribeCoalesceTestReplyIs(runID, "一"))
	chunk("一二")
	if v := state(); !v.window || v.pending != "一二" {
		t.Fatalf("前提：窗口内应有待推送的一条，实际为 %+v", v)
	}

	other.rename(sess, title)
	subscribeTestPollOnce(t, h, true)
	info := sub.waitFor("轮询推送的 session.info", subscribeTestIsDirectory)
	if info.Type != eventSessionInfo {
		t.Fatalf("标题变化应推送 session.info，实际为 %s", info.Type)
	}
	if snap := detailTestEventDetail(t, info); snap["title"] != title {
		t.Errorf("轮询事件的 detail_snapshot 应带新标题 %q，实际为 %#v", title, snap["title"])
	}
	events := subscribeCoalesceTestSince(sub, 0)
	at := slices.IndexFunc(events, subscribeTestIsDirectory)
	if at < 1 || !subscribeCoalesceTestReplyIs(runID, "一二")(events[at-1]) ||
		!slices.Equal(subscribeCoalesceTestTexts(events[:at], runID), []string{"一", "一二"}) {
		t.Fatalf("session.info 之前应依次推出“一”与待推送的“一二”，实际为 %s", subscribeCoalesceTestTypes(events))
	}
	if v := state(); !v.window || v.hasPending {
		t.Errorf("推出待推送的一条之后窗口应照常计时、没有待推送的事件，实际为 %+v", v)
	}

	// 窗口结束时没有待推送的事件：不重复推送已推出的一条，回到静默（推进的时长不到一个轮询间隔，不会再轮询）。
	h.manual.Advance(subscribeProgressWindow - h.a.pollInterval)
	h.eventually("窗口结束后回到静默", func() bool { v := state(); return !v.window && !v.hasPending })
	events = subscribeTestFlush(t, h, sub, sess)
	if got := subscribeCoalesceTestTexts(events, runID); !slices.Equal(got, []string{"一", "一二"}) {
		t.Errorf("回复进度事件的 text 应为 [一 一二]，窗口结束时不应重复推送，实际为 %q", got)
	}
	if n := len(subscribeTestDirectory(events)); n != 1 {
		t.Errorf("应恰好推送 1 个目录事件，实际为 %d 个", n)
	}
}

// 覆盖：需求 13.10、14.3、16.9（设计决定 D15 与 D14：真实 Turn 中，终态事件推送之前先推出待推送的回复进度，带完整回复；终态事件
// 的 detail_snapshot 按 Turn 结束之后的状态给出，不计随即以 cancelled 收敛的审批，标题取 Turn 期间 Kiro 给出的标题，与
// session_hint 一致；推送的终态事件与 waitForRun 的返回值相同；终态之后只有该审批的 approval.resolve，没有进度事件，窗口的
// 计时器已停止。把推送的各事件的 detail_snapshot 按推送顺序写入模拟的 Hub 缓存，或让终态事件最后写入，缓存都没有已收敛的
// 审批，Hub 照常接受新消息。虚拟时间不前进，第一条之后的回复片段只能由审批与终态事件之前的推出带出）
func TestSubscribeCoalesceTerminalDetailAfterTurn(t *testing.T) {
	const sess, gate = "sess_coalesce-terminal", "coalesce-terminal-gate"
	params, err := json.Marshal(map[string]any{
		"sessionId": sess,
		"toolCall":  map[string]any{"toolCallId": "tooluse_coalesce-terminal", "title": "echo dangling", "status": "pending"},
		"options": []map[string]any{
			{"optionId": "accept", "name": "Allow", "kind": "allow_once"},
			{"optionId": "reject", "name": "Reject", "kind": "reject_once"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	const first, second = "第一段回复。", "第二段回复。"
	sc := harnessSessionScenario(sess)
	sc.Sessions[0].Title = "" // 没有标题：Fake 在首条消息之后生成，Turn 期间以 focus_update 给出
	// 审批请求不等待回复，Turn 停在闸门处；打开闸门后继续回复并结束 Turn，审批在终态事件之后以 cancelled 收敛。
	sc.Prompt.Default = &fakeacp.TurnSpec{Steps: []fakeacp.Step{
		{Type: fakeacp.StepMessage, Text: first, Chunks: 3},
		{Type: fakeacp.StepRequest, Method: kiro.MethodRequestPermission, Params: params},
		{Type: fakeacp.StepGate, Name: gate},
		{Type: fakeacp.StepMessage, Text: second, Chunks: 3},
	}}
	h := harnessNew(t, sc, harnessManualClock())
	sub := h.subscribe(h.native(sess))
	subscribeTestAwaitIdle(t, h, sess)

	turn := h.prompt(sess, "回复两段，中间发一个不等回复的审批")
	ap := approvalTestWaitPending(h, sess)
	sub.waitFor("approval.required", func(e pluginbridge.PluginEvent) bool { return e.Type == eventApprovalRequired })
	h.world.OpenGate(gate)
	rec := h.waitTurn(turn)
	if rec.Status != kiro.TurnCompleted || rec.Reply != first+second {
		t.Fatalf("前提：Turn 应以 end_turn 完成，回复为两段相连，实际为 %s、%q", rec.Status, rec.Reply)
	}
	info, _ := h.world.Session(sess)
	if info.Title == "" {
		t.Fatal("前提：Fake 应在首条消息之后为会话生成标题")
	}
	events := subscribeTestFlush(t, h, sub, sess)
	at := slices.IndexFunc(events, func(e pluginbridge.PluginEvent) bool {
		return subscribeTestIsTerminal(e) && e.Payload[payloadRunID] == rec.RunID
	})
	if at < 1 {
		t.Fatalf("应收到该 Turn 的终态事件，且它之前有其他事件，实际为 %s", subscribeCoalesceTestTypes(events))
	}
	term := events[at]

	// 回复进度：静默之后的第一条立即推送，审批与终态事件之前各推出一条；终态事件之前紧接着的就是带完整回复的一条。
	if got, want := subscribeCoalesceTestTexts(events, rec.RunID), []string{"第一", first, first + second}; !slices.Equal(got, want) {
		t.Errorf("回复进度事件的 text 应依次为 %q，实际为 %q", want, got)
	}
	if prev := events[at-1]; !subscribeCoalesceTestReplyIs(rec.RunID, rec.Reply)(prev) {
		t.Errorf("终态事件之前应紧接着推出带完整回复的回复进度，实际为 %s（%q）", prev.Type, prev.Summary)
	}

	// 终态事件的详情按 Turn 结束之后的状态给出，与 waitForRun 的返回值相同。
	snap := detailTestEventDetail(t, term)
	approvalTestExpectCleared(t, "终态事件的 detail_snapshot", snap, statusIdle)
	if run := detailTestMap(snap["run"]); run["approval_request_id"] != "" {
		t.Errorf("终态事件的 detail_snapshot 不应带随即收敛的审批：%#v", run)
	}
	if hint, _ := term.Payload[payloadSessionHint].(map[string]any); snap["title"] != info.Title || hint["title"] != info.Title {
		t.Errorf("终态事件的 detail_snapshot 与 session_hint 的标题都应为 Turn 期间给出的 %q，实际为 %#v、%#v", info.Title, snap["title"], hint["title"])
	}
	if waited, err := h.a.WaitForRun(h.reqCtx(), h.native(sess), rec.RunID); err != nil || !reflect.DeepEqual(waited, term) {
		t.Errorf("推送的终态事件应与 waitForRun 的返回值相同（错误 %v）：\n%+v\n%+v", err, term, waited)
	}

	// 终态之后：没有进度事件，只有该审批以 cancelled 收敛的 approval.resolve；合并已结束，窗口的计时器已停止。
	resolved := 0
	for _, e := range events[at+1:] {
		switch {
		case e.Type == eventSessionUpdated || e.Type == eventRunStarted:
			t.Errorf("终态之后不应再推送进度事件：%s（%q）", e.Type, e.Summary)
		case e.Type == eventApprovalResolve && e.Payload[payloadApprovalRequestID] == ap.RequestID:
			resolved++
			if e.Payload[approvalPayloadOutcome] != kiro.OutcomeCancelled {
				t.Errorf("Turn 结束时仍待处理的审批应以 cancelled 收敛，实际为 %#v", e.Payload[approvalPayloadOutcome])
			}
		}
	}
	if resolved != 1 {
		t.Errorf("终态之后应恰好推送 1 个该审批的 approval.resolve，实际为 %d 个（%s）", resolved, subscribeCoalesceTestTypes(events[at+1:]))
	}
	if v, ok := subscribeCoalesceTestState(h, sess); !ok || !v.ended || v.window || v.hasPending || v.runID != rec.RunID {
		t.Errorf("终态之后合并状态应标记该 Turn 已结束且没有窗口与待推送的事件，实际为 %+v（ok=%v）", v, ok)
	}
	subscribeCoalesceTestNoWindowTimer(t, h, "终态之后")

	// Hub 的转发路径与反向同步并发写详情缓存：按推送顺序写入，或终态事件最后写入，缓存都没有已收敛的审批。
	terminalLast := append(slices.Delete(slices.Clone(events), at, at+1), term)
	for name, order := range map[string][]pluginbridge.PluginEvent{"按推送顺序写入": events, "终态事件最后写入": terminalLast} {
		store := detailTestHubStore{}
		for _, e := range order {
			if live, ok := e.Payload[payloadDetailSnapshot].(map[string]any); ok {
				store.apply(t, detailTestPrismConversationID, live)
			}
		}
		cached, _ := store.get(t, detailTestPrismConversationID)
		if cached["approval"] != nil || cached["title"] != info.Title {
			t.Errorf("%s：缓存不应留下已收敛的审批，标题应为 %q，实际 approval=%#v、title=%#v", name, info.Title, cached["approval"], cached["title"])
		}
		if err := store.forwardSend(t, detailTestPrismConversationID); err != nil {
			t.Errorf("%s：Hub 应接受新消息，实际为 %v", name, err)
		}
	}
}

// subscribeCoalesceTestTypes 描述事件序列的类型，用于失败说明。
func subscribeCoalesceTestTypes(events []pluginbridge.PluginEvent) string {
	types := make([]string, 0, len(events))
	for _, e := range events {
		types = append(types, e.Type)
	}
	return fmt.Sprintf("%d 个事件 %v", len(events), types)
}

// subscribeCoalesceTestClip 把过长的文本缩写为前 8 个字符加长度，用于失败说明。
func subscribeCoalesceTestClip(texts []string) []string {
	out := make([]string, 0, len(texts))
	for _, s := range texts {
		if r := []rune(s); len(r) > 8 {
			s = fmt.Sprintf("%s…（%d 个字符）", string(r[:8]), len(r))
		}
		out = append(out, s)
	}
	return out
}
