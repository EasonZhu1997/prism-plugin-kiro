package adapter

// 本文件测试 subscribe.go 的订阅推送（任务 19.2）：插件 Turn 的事件在 1 秒内推送给本会话的订阅、会话之间隔离、终态事件只推
// 一次且与 terminalEvent（waitForRun 的返回值）相同、慢的订阅者不阻塞其他订阅与钩子、退订后 1 秒内停止推送、adapter.close
// 结束订阅且之后调用 publishSessionEvent 安全，以及积压时的丢弃规则。轮询见 subscribe_poll_test.go。测试辅助以 subscribeTest
// 开头，两个文件共用的辅助在本文件。

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

// subscribeTestFlushType 是 subscribeTestFlush 推送的标记事件的类型，各项检查都跳过它。
const subscribeTestFlushType = "subscribe.test.flush"

// subscribeTestFlushSeq 为标记事件生成不重复的 ID。
var subscribeTestFlushSeq atomic.Int64

// subscribeTestFlush 经 publishSessionEvent 向 sessionID 推送一个标记事件并等它到达 sub：同一订阅按顺序交出事件，标记到达时
// 此前推送给该订阅的事件都已收到。返回标记之前收到的事件（不含其他标记）。
func subscribeTestFlush(t *testing.T, h *harness, sub *harnessCollector[pluginbridge.PluginEvent], sessionID string) []pluginbridge.PluginEvent {
	t.Helper()
	id := fmt.Sprintf("subscribe-test-flush-%d", subscribeTestFlushSeq.Add(1))
	h.a.publishSessionEvent(sessionID, pluginbridge.PluginEvent{ID: id, Type: subscribeTestFlushType})
	sub.waitFor("标记事件", func(e pluginbridge.PluginEvent) bool { return e.ID == id })
	var before []pluginbridge.PluginEvent
	for _, e := range sub.snapshot() {
		if e.ID == id {
			break
		}
		if e.Type != subscribeTestFlushType {
			before = append(before, e)
		}
	}
	return before
}

// subscribeTestIsTerminal 匹配终态事件 run.completed、run.interrupted 与 run.failed。
func subscribeTestIsTerminal(e pluginbridge.PluginEvent) bool {
	switch e.Type {
	case eventRunCompleted, eventRunInterrupted, eventRunFailed:
		return true
	}
	return false
}

// subscribeTestTerminals 返回 events 中的终态事件。
func subscribeTestTerminals(events []pluginbridge.PluginEvent) []pluginbridge.PluginEvent {
	var out []pluginbridge.PluginEvent
	for _, e := range events {
		if subscribeTestIsTerminal(e) {
			out = append(out, e)
		}
	}
	return out
}

// subscribeTestCheckOwn 检查 events 都属于 sessionID：payload 的 session_id 与 native_session.native_session_id 都是该会话，
// 带 run_id 时等于 runID。跳过标记事件。
func subscribeTestCheckOwn(t *testing.T, events []pluginbridge.PluginEvent, sessionID, runID string) {
	t.Helper()
	for _, e := range events {
		if e.Type == subscribeTestFlushType {
			continue
		}
		if got := e.Payload[payloadSessionID]; got != sessionID {
			t.Errorf("会话 %s 的订阅收到了 session_id 为 %v 的 %s 事件", sessionID, got, e.Type)
		}
		native, _ := e.Payload[payloadNativeSession].(map[string]any)
		if got := native["native_session_id"]; got != sessionID {
			t.Errorf("会话 %s 的订阅收到的 %s 事件的 native_session 属于 %v", sessionID, e.Type, got)
		}
		if got, ok := e.Payload[payloadRunID]; ok && got != runID {
			t.Errorf("会话 %s 的订阅收到了其他 Turn 的 %s 事件：run_id %v，应为 %s", sessionID, e.Type, got, runID)
		}
	}
}

// subscribeTestSubs 返回适配器中会话当前的订阅数。
func subscribeTestSubs(h *harness, sessionID string) int {
	st := h.a.subs
	st.mu.Lock()
	defer st.mu.Unlock()
	return len(st.subs[sessionID])
}

// subscribeTestMentions 报告 events 中是否有 summary 包含 text 的事件。
func subscribeTestMentions(events []pluginbridge.PluginEvent, text string) bool {
	for _, e := range events {
		if strings.Contains(e.Summary, text) {
			return true
		}
	}
	return false
}

// subscribeTestToolTitle 返回工具步骤事件的 payload.tool.title；不是工具步骤事件时为空串。
func subscribeTestToolTitle(e pluginbridge.PluginEvent) string {
	tool, _ := e.Payload[payloadTool].(map[string]any)
	title, _ := tool["title"].(string)
	return title
}

// 覆盖：需求 13.1、13.2、13.10、6.7（两个会话同时有插件发起的 Active_Turn：回复片段与工具调用的事件在 1 秒内推送给本会话的
// 订阅；每个订阅只收到本会话的事件；Turn 结束后 1 秒内恰好推送 1 个终态事件，与 terminalEvent（waitForRun 的返回值）相同）
func TestSubscribeLiveEventsIsolated(t *testing.T) {
	const sessA, sessB = "sess_subscribe-live-a", "sess_subscribe-live-b"
	sc := harnessSessionScenario(sessA, sessB)
	script := func(name string) fakeacp.TurnSpec {
		return fakeacp.TurnSpec{Steps: []fakeacp.Step{
			{Type: fakeacp.StepMessage, Text: name + " 的第一段回复。"},
			{Type: fakeacp.StepGate, Name: "gate-" + name},
			{Type: fakeacp.StepTool, Title: name + " 的工具调用", Output: "完成"},
			{Type: fakeacp.StepMessage, Text: name + " 的第二段回复。"},
		}}
	}
	sc.Prompt.Rules = []fakeacp.PromptRule{
		{SessionID: sessA, Turn: script("A")},
		{SessionID: sessB, Turn: script("B")},
	}
	h := harnessNew(t, sc)
	type side struct {
		name, id string
		sub      *harnessCollector[pluginbridge.PluginEvent]
		turn     *kiro.Turn
	}
	sides := []*side{
		{name: "A", id: sessA, sub: h.subscribe(h.native(sessA))},
		{name: "B", id: sessB, sub: h.subscribe(h.native(sessB))},
	}
	for _, s := range sides {
		s.turn = h.prompt(s.id, "请处理 "+s.name)
	}

	for _, s := range sides {
		first := s.name + " 的第一段回复"
		s.sub.waitFor(first, func(e pluginbridge.PluginEvent) bool {
			return e.Status == statusRunning && strings.Contains(e.Summary, first)
		})
		opened := time.Now()
		h.world.OpenGate("gate-" + s.name)
		tool := s.sub.waitFor(s.name+" 的工具调用事件", func(e pluginbridge.PluginEvent) bool {
			return subscribeTestToolTitle(e) == s.name+" 的工具调用"
		})
		if d := time.Since(opened); d > time.Second {
			t.Errorf("会话 %s 的工具调用事件应在 1 秒内推送，实际用了 %v", s.name, d)
		}
		if tool.Status != statusRunning {
			t.Errorf("工具步骤事件的 status 应为 running，实际为 %q", tool.Status)
		}
	}

	for _, s := range sides {
		rec := h.waitTurn(s.turn)
		ended := time.Now()
		term := s.sub.waitFor("会话 "+s.name+" 的终态事件", subscribeTestIsTerminal)
		if d := time.Since(ended); d > time.Second {
			t.Errorf("会话 %s 的终态事件应在 Turn 结束后 1 秒内推送，实际用了 %v", s.name, d)
		}
		if want := h.a.terminalEvent(rec); !reflect.DeepEqual(term, want) {
			t.Errorf("会话 %s 的订阅收到的终态事件应与 waitForRun 的返回值相同：\n%+v\n%+v", s.name, term, want)
		}
		events := subscribeTestFlush(t, h, s.sub, s.id)
		if n := len(subscribeTestTerminals(events)); n != 1 {
			t.Errorf("会话 %s 的订阅应恰好收到 1 个终态事件，实际 %d 个", s.name, n)
		}
		subscribeTestCheckOwn(t, events, s.id, rec.RunID)
		if !subscribeTestMentions(events, s.name+" 的第二段回复") {
			t.Errorf("会话 %s 的订阅应收到第二段回复的进度事件", s.name)
		}
	}
}

// 覆盖：需求 13.1、13.2、6.7（publishSessionEvent 不阻塞：同一会话的一个订阅一直不读取时，另一个订阅照常收到全部事件，Turn
// 照常结束；不读取的订阅积压到上限后丢弃最旧的进度事件并记录中文日志，终态事件保留在末尾，积压消除时记录丢弃的总数）。回复
// 片段按设计决定 D15 合并，积压来自逐条推送的工具步骤：每个工具调用有 4 个事件（tool_call 与 3 个 tool_call_update）。
func TestSubscribeSlowConsumer(t *testing.T) {
	const sess = "sess_subscribe-slow"
	const chunks, tools = 300, 100
	sc := harnessSessionScenario(sess)
	// 片段与工具调用之间留 1 毫秒，正常读取的订阅因此总能跟上，不会因调度延迟而丢弃事件。
	steps := []fakeacp.Step{{Type: fakeacp.StepMessage, Text: strings.Repeat("很长的回复", chunks/5+1), Chunks: chunks, ChunkDelayMs: 1}}
	for i := range tools {
		steps = append(steps, fakeacp.Step{Type: fakeacp.StepTool, Title: fmt.Sprintf("积压的工具调用 %d", i+1), DelayMs: 1})
	}
	sc.Prompt.Default = &fakeacp.TurnSpec{Steps: steps}
	h := harnessNew(t, sc)
	fast := h.subscribe(h.native(sess))
	ctx, cancel := context.WithCancel(h.ctx)
	t.Cleanup(cancel)
	slow, err := h.a.Subscribe(ctx, h.native(sess))
	if err != nil {
		t.Fatalf("Subscribe 失败：%v", err)
	}

	// 钩子没有被不读取的订阅拖住：Turn 的收尾（终态交给 TurnEnded、释放计数）照常完成。
	rec := h.waitTurn(h.prompt(sess, "请写一段很长的回复"))
	want := h.a.terminalEvent(rec)
	if term := fast.waitFor("终态事件", subscribeTestIsTerminal); !reflect.DeepEqual(term, want) {
		t.Errorf("正常读取的订阅收到的终态事件应与 terminalEvent 相同：\n%+v\n%+v", term, want)
	}
	fastEvents := fast.snapshot()
	toolEvents := 0
	for _, ev := range fastEvents {
		if subscribeTestToolTitle(ev) != "" {
			toolEvents++
		}
	}
	if toolEvents != 4*tools {
		t.Fatalf("正常读取的订阅应收到每个工具步骤的事件（%d 个），实际 %d 个", 4*tools, toolEvents)
	}
	if len(fastEvents) <= subscribeQueueLimit+1 {
		t.Fatalf("前提：事件总数（%d 个）应超过积压上限，不读取的订阅才会丢弃事件", len(fastEvents))
	}

	var slowEvents []pluginbridge.PluginEvent
	deadline := time.After(harnessTimeout)
	for len(slowEvents) == 0 || !subscribeTestIsTerminal(slowEvents[len(slowEvents)-1]) {
		select {
		case ev, ok := <-slow:
			if !ok {
				t.Fatalf("不读取的订阅的 channel 不应关闭（已读出 %d 个事件）", len(slowEvents))
			}
			slowEvents = append(slowEvents, ev)
		case <-deadline:
			t.Fatalf("读取不读取的订阅积压的事件超时（已读出 %d 个事件）", len(slowEvents))
		}
	}
	// 转发 goroutine 手中的一条加上队列中的 subscribeQueueLimit 条。
	if n := len(slowEvents); n != subscribeQueueLimit+1 {
		t.Errorf("积压的订阅应只保留 %d 个事件，实际 %d 个", subscribeQueueLimit+1, n)
	}
	if last := slowEvents[len(slowEvents)-1]; !reflect.DeepEqual(last, want) {
		t.Errorf("积压时应保留终态事件，且它是最后一个：\n%+v\n%+v", last, want)
	}
	// 保留下来的事件按原顺序出现在正常读取的订阅中，被丢弃的只有进度事件。
	kept := map[string]bool{}
	pos := 0
	for _, ev := range slowEvents {
		kept[ev.ID] = true
		for pos < len(fastEvents) && fastEvents[pos].ID != ev.ID {
			pos++
		}
		if pos == len(fastEvents) {
			t.Fatalf("积压的订阅收到的事件 %s（%s）不在正常订阅的事件序列中，或顺序不同", ev.ID, ev.Type)
		}
	}
	for _, ev := range fastEvents {
		if !kept[ev.ID] && ev.Type != eventSessionUpdated && ev.Type != eventRunStarted {
			t.Errorf("积压时只应丢弃进度事件，实际丢弃了 %s", ev.Type)
		}
	}
	h.eventually("记录开始丢弃与积压消除的日志", func() bool {
		lines := strings.Join(h.logLines(), "\n")
		return strings.Contains(lines, string(subscribeMsgDropping)) && strings.Contains(lines, string(subscribeMsgDrained))
	})
	for _, line := range h.logLines() {
		if strings.Contains(line, "很长的回复") || strings.Contains(line, "积压的工具调用") {
			t.Errorf("日志不应包含回复正文与工具标题：%s", line)
		}
	}
}

// 覆盖：需求 13.8（unsubscribe 后 1 秒内停止推送：Turn 仍在进行时取消订阅的 context，channel 在 1 秒内关闭，订阅随即从适配器
// 移除，之后的事件不再交给它；同一会话的其他订阅照常收到事件）
func TestSubscribeUnsubscribeStops(t *testing.T) {
	const sess = "sess_subscribe-unsub"
	sc := harnessSessionScenario(sess)
	sc.Prompt.Default = &fakeacp.TurnSpec{Steps: []fakeacp.Step{
		{Type: fakeacp.StepMessage, Text: "第一段回复。"},
		{Type: fakeacp.StepGate, Name: "gate"},
		{Type: fakeacp.StepMessage, Text: "第二段回复。"},
	}}
	h := harnessNew(t, sc)
	stay := h.subscribe(h.native(sess))
	leave := h.subscribe(h.native(sess))
	turn := h.prompt(sess, "你好")
	isFirst := func(e pluginbridge.PluginEvent) bool { return strings.Contains(e.Summary, "第一段回复") }
	leave.waitFor("第一段回复的进度事件", isFirst)
	stay.waitFor("第一段回复的进度事件", isFirst)

	stopped := time.Now()
	leave.stop()
	leave.waitClosed("退订后 channel 关闭")
	if d := time.Since(stopped); d > time.Second {
		t.Errorf("退订后应在 1 秒内停止推送并关闭 channel，实际用了 %v", d)
	}
	h.eventually("退订的订阅从适配器移除", func() bool { return subscribeTestSubs(h, sess) == 1 })
	received := len(leave.snapshot())

	h.world.OpenGate("gate")
	rec := h.waitTurn(turn)
	stay.waitFor("终态事件", subscribeTestIsTerminal)
	events := subscribeTestFlush(t, h, stay, sess)
	if !subscribeTestMentions(events, "第二段回复") {
		t.Error("留下的订阅应收到退订之后的进度事件")
	}
	subscribeTestCheckOwn(t, events, sess, rec.RunID)
	if n := len(leave.snapshot()); n != received {
		t.Errorf("退订之后不应再推送事件：退订时已收到 %d 个，之后为 %d 个", received, n)
	}
}

// 覆盖：需求 4.12（adapter.close 结束全部订阅：channel 关闭；Close 期间才结束的 Turn 照常把终态交给钩子，之后直接调用
// publishSessionEvent 也不出错；Subscribe 返回插件正在关闭的中文错误）
func TestSubscribeCloseEndsSubscriptions(t *testing.T) {
	const sess = "sess_subscribe-close"
	sc := harnessSessionScenario(sess)
	sc.Prompt.Default = &fakeacp.TurnSpec{Hang: true}
	h := harnessNew(t, sc)
	sub := h.subscribe(h.native(sess))
	other := h.subscribe(h.native(sess))
	turn := h.prompt(sess, "一直进行的任务")
	sub.waitFor("run.started", func(e pluginbridge.PluginEvent) bool { return e.Type == eventRunStarted })

	if err := h.a.Close(h.reqCtx()); err != nil {
		t.Fatalf("adapter.close 失败：%v", err)
	}
	sub.waitClosed("adapter.close 之后订阅的 channel 关闭")
	other.waitClosed("adapter.close 之后订阅的 channel 关闭")
	// adapter.close 取消的 Turn 在 closeSubscriptions 之后才结束，收尾时 TurnEnded 照常调用 publishSessionEvent。
	rec := h.waitTurn(turn)
	h.a.publishSessionEvent(sess, h.a.terminalEvent(rec))
	h.a.closeSubscriptions()

	_, err := h.a.Subscribe(h.reqCtx(), h.native(sess))
	if err == nil || harnessIsNotImplemented(err) || !strings.Contains(err.Error(), "插件正在关闭") {
		t.Errorf("adapter.close 之后 Subscribe 应返回插件正在关闭的错误，实际为 %v", err)
	}
	if n := subscribeTestSubs(h, sess); n != 0 {
		t.Errorf("adapter.close 之后不应还有订阅，实际 %d 个", n)
	}
}

// 覆盖：需求 4.8（Kiro CLI 进程意外退出时，插件发起的 Active_Turn 以 failed 结束，订阅收到与 terminalEvent 相同的 run.failed）
func TestSubscribeProcessExitPushesFailure(t *testing.T) {
	const sess = "sess_subscribe-exit"
	sc := harnessSessionScenario(sess)
	sc.Prompt.Default = &fakeacp.TurnSpec{Hang: true}
	h := harnessNew(t, sc)
	sub := h.subscribe(h.native(sess))
	turn := h.prompt(sess, "一直进行的任务")
	sub.waitFor("run.started", func(e pluginbridge.PluginEvent) bool { return e.Type == eventRunStarted })

	h.crash()
	rec := h.waitTurn(turn)
	if rec.Status != kiro.TurnFailed || !rec.ProcessExited {
		t.Fatalf("进程退出后 Turn 应以 failed 结束并标记进程退出，实际为 %s（ProcessExited=%v）", rec.Status, rec.ProcessExited)
	}
	term := sub.waitFor("run.failed", subscribeTestIsTerminal)
	if want := h.a.terminalEvent(rec); !reflect.DeepEqual(term, want) {
		t.Errorf("订阅收到的终态事件应与 terminalEvent 相同：\n%+v\n%+v", term, want)
	}
	if term.Type != eventRunFailed || term.Payload[payloadProcessExited] != true {
		t.Errorf("进程退出的终态事件应为带 process_exited 的 run.failed，实际为 %s：%v", term.Type, term.Payload)
	}
}

// 覆盖：需求 9.5（订阅请求缺少会话 ID 时返回参数错误，不向 Kiro CLI 发请求）
func TestSubscribeRequiresSessionID(t *testing.T) {
	h := harnessNew(t, nil)
	mark := h.mark()
	ch, err := h.a.Subscribe(h.reqCtx(), pluginbridge.NativeSession{PluginID: PluginID})
	if err == nil || ch != nil || !strings.Contains(err.Error(), "参数错误") {
		t.Fatalf("缺少会话 ID 时应返回参数错误，实际为 %v", err)
	}
	if reqs := h.requestsSince(mark); len(reqs) != 0 {
		t.Errorf("参数错误时不应向 Kiro CLI 发请求，实际发了 %d 个", len(reqs))
	}
}

// 覆盖：需求 13.1（积压规则：队列满时丢弃最旧的进度事件，终态、审批、删除、session.info 与带 session_hint 的事件保留；队列里
// 只剩这类事件时丢弃最旧的一条；每次积压只报告一次开始丢弃，队列清空时报告丢弃的总数）；设计决定 D13（session.info 不论是否
// 带 session_hint，都与带 session_hint 的 session.updated 同等对待）
func TestSubscribeQueueDropPolicy(t *testing.T) {
	progress := func(i int) pluginbridge.PluginEvent {
		return pluginbridge.PluginEvent{ID: fmt.Sprintf("p%d", i), Type: eventSessionUpdated}
	}
	keep := []pluginbridge.PluginEvent{
		{ID: "k-completed", Type: eventRunCompleted},
		{ID: "k-interrupted", Type: eventRunInterrupted},
		{ID: "k-failed", Type: eventRunFailed},
		{ID: "k-approval", Type: eventApprovalRequired},
		{ID: "k-resolve", Type: eventApprovalResolve},
		{ID: "k-deleted", Type: eventSessionDeleted},
		{ID: "k-hint", Type: eventSessionUpdated, Payload: map[string]any{payloadSessionHint: map[string]any{"title": "标题"}}},
		{ID: "k-info", Type: eventSessionInfo, Payload: map[string]any{payloadDetailSnapshot: map[string]any{"status": statusIdle}}},
		{ID: "k-info-hint", Type: eventSessionInfo, Payload: map[string]any{payloadSessionHint: map[string]any{"title": "标题"}}},
	}
	for _, ev := range keep {
		if !subscribeKeep(ev) {
			t.Errorf("%s 应在积压时保留", ev.ID)
		}
	}
	for _, ev := range []pluginbridge.PluginEvent{progress(0), {Type: eventRunStarted}} {
		if subscribeKeep(ev) {
			t.Errorf("进度事件 %s 应可丢弃", ev.Type)
		}
	}

	sub := &subscribeSub{signal: make(chan struct{}, 1)}
	sub.push(keep[0])
	for i := 1; i < subscribeQueueLimit; i++ {
		if dropped, _ := sub.push(progress(i)); dropped != "" {
			t.Fatalf("队列未满时不应丢弃，第 %d 个事件丢弃了 %s", i, dropped)
		}
	}
	if dropped, first := sub.push(keep[3]); dropped != eventSessionUpdated || !first {
		t.Errorf("队列满时应丢弃最旧的进度事件并报告开始丢弃，实际丢弃 %q（first=%v）", dropped, first)
	}
	if dropped, first := sub.push(progress(subscribeQueueLimit)); dropped != eventSessionUpdated || first {
		t.Errorf("同一次积压中再次丢弃时不应重复报告，实际丢弃 %q（first=%v）", dropped, first)
	}
	var ids []string
	drained := 0
	for {
		ev, ok, n := sub.pop()
		if !ok {
			break
		}
		ids = append(ids, ev.ID)
		drained += n
	}
	if len(ids) != subscribeQueueLimit || ids[0] != keep[0].ID || ids[1] != "p3" || ids[len(ids)-2] != keep[3].ID ||
		ids[len(ids)-1] != progress(subscribeQueueLimit).ID {
		t.Errorf("应丢弃 p1 与 p2，其余按原顺序保留，实际为 %d 个：%v…%v", len(ids), ids[:3], ids[len(ids)-2:])
	}
	if drained != 2 {
		t.Errorf("队列清空时应报告丢弃了 2 个事件，实际为 %d", drained)
	}

	// 队列里只剩需要保留的事件时，丢弃其中最旧的一条。
	for i := 0; i < subscribeQueueLimit; i++ {
		sub.push(pluginbridge.PluginEvent{ID: fmt.Sprintf("t%d", i), Type: eventRunCompleted})
	}
	if dropped, first := sub.push(keep[5]); dropped != eventRunCompleted || !first {
		t.Errorf("新的一次积压应重新报告开始丢弃，实际丢弃 %q（first=%v）", dropped, first)
	}
	if ev, _, _ := sub.pop(); ev.ID != "t1" {
		t.Errorf("队列里只有需要保留的事件时应丢弃最旧的一条，队首应为 t1，实际为 %s", ev.ID)
	}

	// 队首是只带 detail_snapshot 的 session.info、其余都是进度事件时，队列满了先丢弃进度事件，session.info 留在队首。
	info := &subscribeSub{signal: make(chan struct{}, 1)}
	info.push(keep[7])
	for i := 1; i < subscribeQueueLimit; i++ {
		info.push(progress(i))
	}
	if dropped, _ := info.push(keep[8]); dropped != eventSessionUpdated {
		t.Errorf("队列满时应先丢弃进度事件而不是 session.info，实际丢弃 %q", dropped)
	}
	if ev, _, _ := info.pop(); ev.ID != keep[7].ID {
		t.Errorf("session.info 应保留在队首，实际队首为 %s", ev.ID)
	}
}
