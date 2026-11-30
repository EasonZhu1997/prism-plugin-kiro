package adapter

// 本文件测试 Live 历史流的实时推送（任务 25.1；需求 17.4、17.5、17.6、17.9、9.8）：插件发起的 Turn 经 SessionManager 的
// 钩子在可见内容变化后以 source 为 live 推送。测试辅助以 historyTest 开头（与 history_read_test.go 共用）。

import (
	"strings"
	"sync"
	"testing"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

const (
	historyTestLive       = "sess_history-test-live"
	historyTestLiveGate   = "history-test-live-gate"
	historyTestLiveTag    = "[实时]"
	historyTestActiveGate = "history-test-active-gate"
	historyTestActiveTag  = "[进行中]"
	historyTestLagTag     = "[钩子滞后]"
	// historyTestLatency 是实时推送的时限（需求 17.5：可见内容变化后 1 秒内）。
	historyTestLatency = time.Second
)

// historyTestLiveScenario 返回 historyTestLive 的场景：一个已完成的 Turn；prompt 含 historyTestLiveTag 时先思考、回复
// “第一段”，停在闸门 historyTestLiveGate，之后调用工具并回复“第二段”；含 historyTestActiveTag 时回复“前半”，停在闸门
// historyTestActiveGate，之后回复“后半”。
func historyTestLiveScenario() *fakeacp.Scenario {
	sc := harnessSessionScenario(historyTestLive)
	sc.Sessions[0].Turns = []fakeacp.TurnSpec{{User: &fakeacp.UserSpec{Text: "之前的一轮"},
		Steps: []fakeacp.Step{{Type: fakeacp.StepMessage, Text: "之前的回复"}}}}
	sc.Prompt.Rules = []fakeacp.PromptRule{
		{TextContains: historyTestLiveTag, Turn: fakeacp.TurnSpec{Steps: []fakeacp.Step{
			{Type: fakeacp.StepThought, Text: "实时思考-不应外显", Chunks: 2},
			{Type: fakeacp.StepMessage, Text: "第一段", Chunks: 3, ChunkDelayMs: 10},
			{Type: fakeacp.StepGate, Name: historyTestLiveGate},
			{Type: fakeacp.StepTool, Title: "实时工具", Command: "echo live", Output: "live-ok"},
			{Type: fakeacp.StepMessage, Text: "第二段", Chunks: 2},
		}}},
		{TextContains: historyTestActiveTag, Turn: fakeacp.TurnSpec{Steps: []fakeacp.Step{
			{Type: fakeacp.StepMessage, Text: "前半"},
			{Type: fakeacp.StepGate, Name: historyTestActiveGate},
			{Type: fakeacp.StepMessage, Text: "后半"},
		}}},
	}
	return sc
}

// historyTestReply 返回 turn 事件中助手消息的正文；不是 turn 事件时返回空串。
func historyTestReply(e pluginbridge.HistoryStreamEvent) string {
	if e.Type != historyEventTurn || e.Turn == nil || len(e.Turn.Messages) == 0 {
		return ""
	}
	return e.Turn.Messages[len(e.Turn.Messages)-1].Content
}

// historyTestSteps 返回 turn 事件中助手消息的工具步骤；不是 turn 事件时返回 nil。
func historyTestSteps(e pluginbridge.HistoryStreamEvent) []pluginbridge.HistoryProgressStep {
	if e.Type != historyEventTurn || e.Turn == nil || len(e.Turn.Messages) == 0 {
		return nil
	}
	if p := e.Turn.Messages[len(e.Turn.Messages)-1].Progress; p != nil {
		return p.Steps
	}
	return nil
}

// historyTestStreamCount 返回仍登记的历史流数。
func historyTestStreamCount(h *harness) int {
	h.a.history.mu.Lock()
	defer h.a.history.mu.Unlock()
	return len(h.a.history.streams)
}

// historyTestStatus 返回 turn 事件中助手消息的状态。
func historyTestStatus(e pluginbridge.HistoryStreamEvent) string {
	if e.Type != historyEventTurn || e.Turn == nil || len(e.Turn.Messages) == 0 {
		return ""
	}
	return e.Turn.Messages[len(e.Turn.Messages)-1].Status
}

// historyTestLiveEvents 返回 page_end 之后的事件；没有 page_end 时测试失败。
func historyTestLiveEvents(t *testing.T, events []pluginbridge.HistoryStreamEvent) []pluginbridge.HistoryStreamEvent {
	t.Helper()
	for i, ev := range events {
		if ev.Type == historyEventPageEnd {
			return events[i+1:]
		}
	}
	t.Fatalf("Live 历史流应在初始 Turn 之后推送 page_end（需求 17.2），实际事件：%s", historyTestDescribe(events))
	return nil
}

// historyTestCheckRevisions 检查实时事件都属于 turnID、source 为 live；第一个的 operation 为 firstOp、Revision 为 firstRev，
// 之后都是 replace 且 Revision 严格递增（需求 17.5）。
func historyTestCheckRevisions(t *testing.T, live []pluginbridge.HistoryStreamEvent, turnID, firstOp string, firstRev int64) {
	t.Helper()
	if len(live) == 0 {
		t.Fatal("没有实时 turn 事件")
	}
	prev := int64(0)
	for i, ev := range live {
		if ev.Type != historyEventTurn || ev.Turn == nil || ev.Source != historySourceLive || ev.Turn.TurnID != turnID {
			t.Fatalf("实时阶段只应推送该 Turn 的 live turn 事件（回放不重复推送），实际事件：%s", historyTestDescribe(live))
		}
		wantOp := historyOpReplace
		if i == 0 {
			wantOp = firstOp
			if ev.Turn.Revision != firstRev {
				t.Errorf("第一个实时事件的 Revision 应为 %d，实际为 %d", firstRev, ev.Turn.Revision)
			}
		}
		if ev.Operation != wantOp || ev.Turn.Revision <= prev {
			t.Errorf("第 %d 个实时事件应为 %s 且 Revision 严格递增，实际事件：%s", i+1, wantOp, historyTestDescribe(live))
		}
		prev = ev.Turn.Revision
		for _, m := range ev.Turn.Messages {
			if strings.Contains(m.Content, "思考") {
				t.Errorf("实时事件中出现了思考内容（需求 17.6）：%q", m.Content)
			}
		}
	}
}

// 覆盖：需求 17.2、17.4、17.5、17.6（Live 为 true 时初始 Turn 之后推 page_end；插件发起的新 Turn 在可见内容变化后 1 秒内
// 以 source 为 live 推送，先 append 后 replace，Revision 严格递增，不含思考内容；之后的 send 重新加载会话时回放不重复
// 推送；实时推送的 TurnID 与 OrderKey 与之后的读取相同）。
func TestHistoryLiveAppendsAndReplacesNewTurn(t *testing.T) {
	h := harnessNew(t, historyTestLiveScenario())
	hs := h.readHistory(h.native(historyTestLive), pluginbridge.HistoryStreamRequest{StreamID: historyTestStreamID, Limit: 5, Live: true})
	hs.waitFor("page_end", func(e pluginbridge.HistoryStreamEvent) bool { return e.Type == historyEventPageEnd })
	if initial := hs.snapshot(); len(initial) != 2 || initial[0].Type != historyEventTurn {
		t.Fatalf("初始读取应推送 1 个 Turn 与 page_end，实际事件：%s", historyTestDescribe(initial))
	}
	h.waitReleased(historyTestLive) // 初始读取之后不持有会话

	turn := h.prompt(historyTestLive, historyTestLiveTag+" 请开始")
	first := hs.waitFor("新 Turn 的 append", func(e pluginbridge.HistoryStreamEvent) bool { return e.Source == historySourceLive })
	turnID := first.Turn.TurnID
	if snap := turn.Snapshot(); turnID != snap.UserMessageID {
		t.Errorf("实时 Turn 的 TurnID 应为 Kiro 分配的用户消息 ID %q，实际为 %q", snap.UserMessageID, turnID)
	}
	ofTurn := func(e pluginbridge.HistoryStreamEvent) bool {
		return e.Source == historySourceLive && e.Turn != nil && e.Turn.TurnID == turnID
	}
	hs.waitFor("第一段回复", func(e pluginbridge.HistoryStreamEvent) bool {
		return ofTurn(e) && historyTestReply(e) == "第一段" && historyTestStatus(e) == statusRunning
	})

	gateAt := time.Now()
	h.world.OpenGate(historyTestLiveGate)
	hs.waitFor("工具步骤", func(e pluginbridge.HistoryStreamEvent) bool {
		steps := historyTestSteps(e)
		return ofTurn(e) && len(steps) == 1 && steps[0].Title == "实时工具"
	})
	if d := time.Since(gateAt); d > historyTestLatency {
		t.Errorf("可见内容变化后应在 1 秒内推送（需求 17.5），实际用了 %v", d)
	}
	h.waitTurn(turn)
	final := hs.waitFor("最终内容", func(e pluginbridge.HistoryStreamEvent) bool {
		return ofTurn(e) && historyTestStatus(e) == statusCompleted
	})
	user, assistant := historyTestSplit(t, *final.Turn)
	if user.Content != historyTestLiveTag+" 请开始" || assistant.Content != "第一段第二段" {
		t.Errorf("最终内容不正确：用户消息 %q、回复 %q", user.Content, assistant.Content)
	}
	if steps := assistant.Progress.Steps; len(steps) != 1 || steps[0].Status != statusCompleted || steps[0].Detail != "live-ok" {
		t.Errorf("工具步骤应已完成并带输出：%+v", steps)
	}
	historyTestCheckRevisions(t, historyTestLiveEvents(t, hs.snapshot()), turnID, historyOpAppend, 1)

	h.waitReleased(historyTestLive)
	again := historyTestTurns(t, historyTestRead(t, h, historyTestLive, 1))
	if len(again) != 1 || again[0].TurnID != turnID || again[0].OrderKey != final.Turn.OrderKey {
		t.Errorf("之后读取的 TurnID 与 OrderKey 应与实时推送相同（需求 17.4）：实时 %s|%s，读取 %v", turnID, final.Turn.OrderKey, historyTestKeys(again))
	}
	hs.stop()
	hs.waitClosed("取消之后 channel 关闭")
}

// historyTestHoldTurnStart 按 New 的接线重新设置 SessionManager 的钩子，只是 turn_start 的 Update 钩子先停在闸门上，直到
// 调用返回的 release（测试结束时自动调用；最长等 harnessTimeout）。读取 goroutine 不受影响，照常把之后的回复并入 Turn 的
// 快照，由此稳定地制造“回复已进入快照而 turn_start 的钩子尚未执行”的时序。
func historyTestHoldTurnStart(t *testing.T, h *harness) (release func()) {
	t.Helper()
	gate := make(chan struct{})
	var once sync.Once
	release = func() { once.Do(func() { close(gate) }) }
	t.Cleanup(release) // 先于装置的清理执行，分发 goroutine 不会卡住 Adapter.Close
	h.sm.SetHooks(kiro.SessionHooks{
		Update: func(u kiro.LiveUpdate) {
			if u.Update.InfoKind() == kiro.InfoTurnStart {
				select {
				case <-gate:
				case <-time.After(harnessTimeout):
				}
			}
			h.a.handleLiveUpdate(u)
			h.a.historyLiveUpdate(u)
		},
		TurnEnded: func(rec kiro.TurnRecord) {
			h.a.handleTurnEnded(rec)
			h.a.historyTurnEnded(rec)
		},
		ApprovalRequested: h.a.handleApprovalRequested,
		ApprovalSettled:   h.a.handleApprovalSettled,
		CatalogChanged:    h.a.handleCatalogChanged,
	})
	return release
}

// 覆盖：需求 17.4、17.5（回复已并入 Turn 的快照、turn_start 的钩子尚未执行时，新 Turn 的实时推送仍以 Kiro 记录的
// turn_start 时间生成 OrderKey，不退回插件登记 Turn 的本地时间；实时推送的 TurnID 与 OrderKey 与之后的读取相同）。
func TestHistoryLiveOrderKeyIgnoresHookLag(t *testing.T) {
	sc := historyTestLiveScenario()
	sc.Prompt.Rules = append(sc.Prompt.Rules, fakeacp.PromptRule{TextContains: historyTestLagTag,
		Turn: fakeacp.TurnSpec{Steps: []fakeacp.Step{{Type: fakeacp.StepMessage, Text: "回复先到"}}}})
	// session/prompt 推迟 20 毫秒处理：Kiro 记录的 turn_start 比插件登记 Turn 的时间至少晚 20 毫秒，两者的 OrderKey 必然不同。
	sc.Faults = append(sc.Faults, fakeacp.Fault{Method: kiro.MethodSessionPrompt, SessionID: historyTestLive, DelayMs: 20, Times: 1})
	h := harnessNew(t, sc)
	release := historyTestHoldTurnStart(t, h)
	hs := h.readHistory(h.native(historyTestLive), pluginbridge.HistoryStreamRequest{StreamID: historyTestStreamID, Limit: 5, Live: true})
	hs.waitFor("page_end", func(e pluginbridge.HistoryStreamEvent) bool { return e.Type == historyEventPageEnd })
	h.waitReleased(historyTestLive)

	turn := h.prompt(historyTestLive, historyTestLagTag+" 请回答")
	first := hs.waitFor("新 Turn 的 append", func(e pluginbridge.HistoryStreamEvent) bool { return e.Source == historySourceLive })
	release() // 此时 turn_start 的钩子还停在闸门上：实时流只能从快照得到 turn_start 的时间
	h.waitTurn(turn)
	turnID := first.Turn.TurnID
	final := hs.waitFor("最终内容", func(e pluginbridge.HistoryStreamEvent) bool {
		return e.Source == historySourceLive && e.Turn != nil && e.Turn.TurnID == turnID && historyTestStatus(e) == statusCompleted
	})
	if got := historyTestReply(final); got != "回复先到" {
		t.Errorf("最终回复应为“回复先到”，实际为 %q", got)
	}
	historyTestCheckRevisions(t, historyTestLiveEvents(t, hs.snapshot()), turnID, historyOpAppend, 1)

	h.waitReleased(historyTestLive)
	again := historyTestTurns(t, historyTestRead(t, h, historyTestLive, 1))
	if len(again) != 1 || again[0].TurnID != turnID || again[0].OrderKey != first.Turn.OrderKey {
		t.Errorf("turn_start 的钩子滞后时，实时推送的 TurnID 与 OrderKey 也应与之后的读取相同（需求 17.4）：实时 %s|%s，读取 %v",
			turnID, first.Turn.OrderKey, historyTestKeys(again))
	}
	hs.stop()
	hs.waitClosed("取消之后 channel 关闭")
}

// 覆盖：需求 17.5、9.8（读取时会话有插件发起的 Active_Turn：不重复加载、读完不关闭会话，初始页中的该 Turn 为进行中；之后
// 内容变化以 replace 推送，Revision 从 2 起严格递增，Turn 结束后会话随之关闭）。
func TestHistoryLiveReplacesTurnFromInitialPage(t *testing.T) {
	h := harnessNew(t, historyTestLiveScenario())
	turn := h.prompt(historyTestLive, historyTestActiveTag+" 继续")
	h.eventually("回复“前半”", func() bool { return turn.Snapshot().Reply == "前半" })
	mark := h.mark()

	hs := h.readHistory(h.native(historyTestLive), pluginbridge.HistoryStreamRequest{StreamID: historyTestStreamID, Limit: 5, Live: true})
	hs.waitFor("page_end", func(e pluginbridge.HistoryStreamEvent) bool { return e.Type == historyEventPageEnd })
	initial := hs.snapshot()
	if len(initial) != 3 || initial[0].Turn == nil {
		t.Fatalf("初始读取应推送 2 个 Turn 与 page_end，实际事件：%s", historyTestDescribe(initial))
	}
	active := initial[0]
	if active.Turn.TurnID != turn.Snapshot().UserMessageID || historyTestReply(active) != "前半" || historyTestStatus(active) != statusRunning {
		t.Errorf("初始页最新的 Turn 应是进行中的插件 Turn，实际 %s、%q、%q", active.Turn.TurnID, historyTestReply(active), historyTestStatus(active))
	}
	if n := len(historyTestRequests(h, mark, kiro.MethodSessionLoad, historyTestLive)) +
		len(historyTestRequests(h, mark, kiro.MethodSessionClose, historyTestLive)); n != 0 {
		t.Errorf("会话已打开时读取不应重复加载或关闭会话（需求 9.8），实际 %d 次", n)
	}

	h.world.OpenGate(historyTestActiveGate)
	h.waitTurn(turn)
	hs.waitFor("最终内容", func(e pluginbridge.HistoryStreamEvent) bool {
		return e.Source == historySourceLive && historyTestStatus(e) == statusCompleted && historyTestReply(e) == "前半后半"
	})
	historyTestCheckRevisions(t, historyTestLiveEvents(t, hs.snapshot()), active.Turn.TurnID, historyOpReplace, 2)
	h.waitReleased(historyTestLive)
	hs.stop()
	hs.waitClosed("取消之后 channel 关闭")
}

// 覆盖：需求 17.9（Live 历史流在 cancelHistoryStream 之后 1 秒内停止并撤销登记，钩子不再唤醒它）。
func TestHistoryLiveCancelStopsWithinOneSecond(t *testing.T) {
	h := harnessNew(t, historyTestLiveScenario())
	hs := h.readHistory(h.native(historyTestLive), pluginbridge.HistoryStreamRequest{StreamID: historyTestStreamID, Live: true})
	hs.waitFor("page_end", func(e pluginbridge.HistoryStreamEvent) bool { return e.Type == historyEventPageEnd })

	start := time.Now()
	hs.stop()
	hs.waitClosed("取消之后 channel 关闭")
	if d := time.Since(start); d > time.Second {
		t.Errorf("取消之后应在 1 秒内停止（需求 17.9），实际用了 %v", d)
	}
	h.eventually("历史流撤销登记", func() bool {
		return h.a.history.liveFor(historyTestLive) == nil && historyTestStreamCount(h) == 0
	})
	turn := h.prompt(historyTestLive, "取消之后的消息")
	h.waitTurn(turn)
	if got := historyTestLiveEvents(t, hs.snapshot()); len(got) != 0 {
		t.Errorf("取消之后不应再推送，实际事件：%s", historyTestDescribe(got))
	}
}
