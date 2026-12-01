package adapter

// 本文件测试 adapter.waitForRun（任务 21.1；需求 9.6、14.1、14.2、14.7–14.11；设计 Concurrency Model）。以进程内的
// Fake_ACP_Agent 为后端：Turn 直接经 SessionManager 发起（h.prompt），用闸门（h.world.OpenGate）控制 prompt 响应到达的
// 时刻，因此“等待开始之后 Turn 才结束”是确定的。WaitForRun 的返回值与 a.terminalEvent(rec) 比较（events.go 保证它与推送
// 给订阅的终态事件相同），不依赖订阅（任务 19.2）。测试辅助以 waitTest 开头。

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

const (
	waitTestSession = "sess_wait-test-1"
	waitTestOther   = "sess_wait-test-2"
	waitTestIdle    = "sess_wait-test-3" // 插件从未在其上发起 Turn

	// 闸门名，也是 prompt 文本中选择规则的标签（见 waitTestText）：Turn 执行完步骤后停在闸门处，闸门打开才响应。
	waitTestGateCompleted = "wait-gate-completed" // 回复 waitTestReply，以 end_turn 结束
	waitTestGateRefusal   = "wait-gate-refusal"   // 以 stopReason refusal 结束
	waitTestGateUsage     = "wait-gate-usage"     // 受理之后以 UsageLimitReachedError 结束
	waitTestGateInternal  = "wait-gate-internal"  // 受理之后以 -32603 内部错误结束
	waitTestGateExit      = "wait-gate-exit"      // 闸门从不打开，测试强制结束 Fake 进程
	waitTestGateTurnEnd   = "wait-gate-turn-end"  // 先发误导性的 turn_completion（aborted）与 turn_end（cancelled）
	waitTestGateLatest    = "wait-gate-latest"    // 空 Run_ID 的目标

	// prompt 文本中的标签，选择没有闸门的规则。
	waitTestLong       = "[长任务]" // 回复后一直挂起；收到 session/cancel 约 20 毫秒后以 cancelled 返回
	waitTestSlowCancel = "[慢取消]" // 同上，但收到 session/cancel 之后经过 waitTestSlowCancelDelay 才返回

	waitTestReply = "这是最终回复。"
	// waitTestSlowCancelDelay 比 interrupt 的 2 秒期限更长：中断返回之后 Turn 仍要过一阵才结束。
	waitTestSlowCancelDelay = 2500 * time.Millisecond
	// waitTestGrace 是断言“WaitForRun 尚未返回”之前等待的真实时间。
	waitTestGrace = 100 * time.Millisecond
	// waitTestUsageText 是额度用尽时 run.failed 的固定 summary（需求 14.12）。
	waitTestUsageText = "Kiro 账户本月用量已达上限，请升级套餐或下月再试"
)

// waitTestScenario 返回预置空闲会话 ids 的场景，prompt 按文本中的标签选择规则（见上面的常量），其余 prompt 使用 Fake 的
// 默认回复（“好的，已收到。”）。
func waitTestScenario(ids ...string) *fakeacp.Scenario {
	sc := harnessSessionScenario(ids...)
	gated := func(gate string, spec fakeacp.TurnSpec) fakeacp.PromptRule {
		spec.Steps = append(spec.Steps, fakeacp.Step{Type: fakeacp.StepGate, Name: gate})
		return fakeacp.PromptRule{TextContains: "[" + gate + "]", Turn: spec}
	}
	message := func(text string) fakeacp.Step { return fakeacp.Step{Type: fakeacp.StepMessage, Text: text} }
	raw := func(update string) fakeacp.Step {
		return fakeacp.Step{Type: fakeacp.StepRaw, Update: json.RawMessage(update)}
	}
	sc.Prompt.Rules = []fakeacp.PromptRule{
		gated(waitTestGateCompleted, fakeacp.TurnSpec{Steps: []fakeacp.Step{message(waitTestReply)}}),
		gated(waitTestGateRefusal, fakeacp.TurnSpec{StopReason: kiro.StopReasonRefusal}),
		gated(waitTestGateUsage, fakeacp.TurnSpec{Error: &fakeacp.ErrorSpec{Preset: fakeacp.PresetUsageLimit}}),
		gated(waitTestGateInternal, fakeacp.TurnSpec{Error: &fakeacp.ErrorSpec{Preset: fakeacp.PresetInternal}}),
		gated(waitTestGateExit, fakeacp.TurnSpec{Steps: []fakeacp.Step{message("回复到一半")}}),
		gated(waitTestGateTurnEnd, fakeacp.TurnSpec{Steps: []fakeacp.Step{
			message(waitTestReply),
			raw(`{"sessionUpdate":"session_info_update","_meta":{"kiro":{"kind":"turn_completion","status":"aborted"}}}`),
			raw(`{"sessionUpdate":"session_info_update","_meta":{"kiro":{"kind":"turn_end","stopReason":"cancelled","boundarySource":"observed"}}}`),
		}}),
		gated(waitTestGateLatest, fakeacp.TurnSpec{Steps: []fakeacp.Step{message("最近一次任务的回复")}}),
		{TextContains: waitTestLong, Turn: fakeacp.TurnSpec{Hang: true, CancelDelayMs: 20, Steps: []fakeacp.Step{message("处理中")}}},
		{TextContains: waitTestSlowCancel, Turn: fakeacp.TurnSpec{Hang: true, CancelDelayMs: int(waitTestSlowCancelDelay / time.Millisecond),
			Steps: []fakeacp.Step{message("处理中")}}},
	}
	return sc
}

// waitTestText 返回选择闸门 gate 对应规则的 prompt 文本。
func waitTestText(gate string) string { return "[" + gate + "] 等待测试" }

// waitTestResult 是一次 WaitForRun 的结果。
type waitTestResult struct {
	ev      pluginbridge.PluginEvent
	err     error
	elapsed time.Duration
}

// waitTestStart 在后台调用 Adapter.WaitForRun，立即返回接收结果的 channel。ctx 相当于 bridgeserver 交给 waitForRun 的
// context（没有期限，只在关闭时取消），通常传 h.ctx。
func waitTestStart(h *harness, ctx context.Context, session pluginbridge.NativeSession, runID string) <-chan waitTestResult {
	ch := make(chan waitTestResult, 1)
	go func() {
		start := time.Now()
		ev, err := h.a.WaitForRun(ctx, session, runID)
		ch <- waitTestResult{ev: ev, err: err, elapsed: time.Since(start)}
	}()
	return ch
}

// waitTestReceive 等待 WaitForRun 返回；超过 harnessTimeout 时测试失败。
func waitTestReceive(t *testing.T, ch <-chan waitTestResult, what string) waitTestResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(harnessTimeout):
		t.Fatalf("%s：WaitForRun 没有在 %v 内返回", what, harnessTimeout)
	}
	return waitTestResult{}
}

// waitTestCall 调用 WaitForRun 并等待它返回（以 harnessTimeout 为保护）。
func waitTestCall(t *testing.T, h *harness, session pluginbridge.NativeSession, runID string) waitTestResult {
	t.Helper()
	return waitTestReceive(t, waitTestStart(h, h.ctx, session, runID), "调用 WaitForRun")
}

// waitTestPending 断言 WaitForRun 在 waitTestGrace 内没有返回。
func waitTestPending(t *testing.T, ch <-chan waitTestResult, what string) {
	t.Helper()
	select {
	case r := <-ch:
		t.Fatalf("%s：WaitForRun 不应返回，实际返回 %q（%s）、%v", what, r.ev.Type, r.ev.Status, r.err)
	case <-time.After(waitTestGrace):
	}
}

// waitTestExpectTerminal 断言 WaitForRun 成功返回 Turn 的终态事件：Turn 已结束，返回值与 a.terminalEvent(rec) 相同（因而与
// 推送给订阅的相同），type 与 status 符合预期，payload 含 run_id 与 session_id；返回时该会话在 Fake 中已经关闭（收尾完成、
// 计数已释放）。返回终态记录。
func waitTestExpectTerminal(t *testing.T, h *harness, r waitTestResult, turn *kiro.Turn, wantType, wantStatus, what string) kiro.TurnRecord {
	t.Helper()
	if r.err != nil {
		t.Fatalf("%s：WaitForRun 应返回终态事件，实际返回错误 %v", what, r.err)
	}
	rec, ended := turn.Record()
	if !ended || !waitTestDone(turn) {
		t.Fatalf("%s：WaitForRun 返回时 Turn 应已结束并完成收尾", what)
	}
	if open := h.log().OpenSessions(); slices.Contains(open, turn.SessionID()) {
		t.Errorf("%s：WaitForRun 返回时会话应已关闭（收尾释放计数之后才返回），Fake 中仍打开 %v", what, open)
	}
	if want := h.a.terminalEvent(rec); !reflect.DeepEqual(r.ev, want) {
		t.Errorf("%s：WaitForRun 的返回值应与终态映射相同：\n得到 %+v\n应为 %+v", what, r.ev, want)
	}
	if r.ev.Type != wantType || r.ev.Status != wantStatus {
		t.Errorf("%s：终态事件为 %q、%q，应为 %q、%q（记录 %s，stopReason %q）", what, r.ev.Type, r.ev.Status, wantType, wantStatus,
			rec.Status, rec.StopReason)
	}
	if r.ev.Payload[payloadRunID] != turn.RunID() || r.ev.Payload[payloadSessionID] != turn.SessionID() {
		t.Errorf("%s：终态事件的 payload 应含 run_id 与 session_id：%v", what, r.ev.Payload)
	}
	return rec
}

// waitTestDone 报告 Turn 的收尾是否已完成（Done 已关闭）。
func waitTestDone(turn *kiro.Turn) bool {
	select {
	case <-turn.Done():
		return true
	default:
		return false
	}
}

// waitTestExpectError 断言 WaitForRun 返回了包含 want 的错误，且没有向 Kiro CLI 发请求（自 mark 起）。
func waitTestExpectError(t *testing.T, h *harness, r waitTestResult, mark int64, want, what string) {
	t.Helper()
	if r.err == nil || !strings.Contains(r.err.Error(), want) {
		t.Errorf("%s：应返回含“%s”的错误，实际为 %v（事件 %q）", what, want, r.err, r.ev.Type)
	}
	if reqs := h.requestsSince(mark); len(reqs) > 0 {
		t.Errorf("%s：WaitForRun 不应向 Kiro CLI 发请求，Fake 收到了 %s", what, reqs[0].Method)
	}
}

// waitTestStillRunning 断言提前结束等待没有影响 Kiro 中的 Turn：它仍是 Active_Turn、尚未结束，且自 mark 起插件没有向
// Kiro CLI 发出任何请求（包括 session/cancel）。
func waitTestStillRunning(t *testing.T, h *harness, turn *kiro.Turn, mark int64, what string) {
	t.Helper()
	if active, ok := h.sm.ActiveTurn(turn.SessionID()); !ok || active != turn {
		t.Errorf("%s：Turn 应仍是 Active_Turn", what)
	}
	if _, ended := turn.Record(); ended {
		t.Errorf("%s：Turn 不应结束", what)
	}
	if reqs := h.requestsSince(mark); len(reqs) > 0 {
		t.Errorf("%s：结束等待不应向 Kiro CLI 发请求（例如 session/cancel），Fake 收到了 %s", what, reqs[0].Method)
	}
}

// waitTestTranscriptHas 报告会话缓存的正文中是否有属于 runID 的、kind 为 kind 的 session_info_update。
func waitTestTranscriptHas(h *harness, sessionID, runID, kind string) bool {
	tr, ok := h.sm.Transcript(sessionID)
	if !ok {
		return false
	}
	for _, e := range tr.Entries {
		if e.RunID == runID && e.Update.SessionUpdate == kiro.UpdateSessionInfo && e.Update.Meta.Kiro.Kind == kind {
			return true
		}
	}
	return false
}

// waitTestTimers 等待 ManualClock 上至少有 n 个待触发的计时器。
func waitTestTimers(t *testing.T, h *harness, n int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(h.ctx, harnessTimeout)
	defer cancel()
	if err := h.manual.WaitPending(ctx, n); err != nil {
		t.Fatalf("等待 WaitForRun 建立 15 分钟的计时器超时（当前 %v）", h.manual.Pending())
	}
}

// 覆盖：需求 14.1（session/prompt 的响应到达后才返回终态事件）、需求 14.2（session_info_update 只是进度：等待中途到达的
// turn_completion 与 turn_end——即使写着 aborted、cancelled——都不会让等待提前结束，终态只由 prompt 的响应决定）
func TestWaitIgnoresTurnEndUpdates(t *testing.T) {
	h := harnessNew(t, waitTestScenario(waitTestSession))
	turn := h.prompt(waitTestSession, waitTestText(waitTestGateTurnEnd))
	ch := waitTestStart(h, h.ctx, h.native(waitTestSession), turn.RunID())

	h.eventually("插件收到 prompt 响应之前的 turn_completion 与 turn_end", func() bool {
		return waitTestTranscriptHas(h, waitTestSession, turn.RunID(), kiro.InfoTurnCompletion) &&
			waitTestTranscriptHas(h, waitTestSession, turn.RunID(), kiro.InfoTurnEnd)
	})
	waitTestPending(t, ch, "收到 turn_end 之后、prompt 的响应到达之前")
	if _, ended := turn.Record(); ended {
		t.Fatal("prompt 的响应到达之前 Turn 不应结束")
	}

	h.world.OpenGate(waitTestGateTurnEnd)
	r := waitTestReceive(t, ch, "prompt 的响应到达")
	rec := waitTestExpectTerminal(t, h, r, turn, eventRunCompleted, statusCompleted, "提前收到 turn_end 的 Turn")
	if rec.StopReason != kiro.StopReasonEndTurn || r.ev.Summary != waitTestReply {
		t.Errorf("终态应取自 prompt 的响应（end_turn）与最终回复，实际 stopReason %q、summary %q", rec.StopReason, r.ev.Summary)
	}
}

// 覆盖：需求 14.1、14.3–14.7、14.12（等待中的 Turn 以各种方式结束时，WaitForRun 返回的终态事件与终态映射相同：完成为
// run.completed，中断为 run.interrupted，refusal、额度用尽、其他 JSON-RPC 错误与进程意外退出为 run.failed；payload 含
// run_id 与 session_id）、需求 9.6（返回时收尾已完成，会话已关闭）
func TestWaitTerminalEvents(t *testing.T) {
	h := harnessNew(t, waitTestScenario(waitTestSession))
	native := h.native(waitTestSession)

	// 同一个装置依次运行各个 Turn（不用子测试：装置的辅助函数在失败时调用外层测试的 Fatalf）。
	for _, c := range []struct {
		name, gate, typ, status, summary string
	}{
		{"完成", waitTestGateCompleted, eventRunCompleted, statusCompleted, waitTestReply},
		{"refusal", waitTestGateRefusal, eventRunFailed, statusFailed, ""},
		{"额度用尽", waitTestGateUsage, eventRunFailed, statusFailed, waitTestUsageText},
		{"其他 JSON-RPC 错误", waitTestGateInternal, eventRunFailed, statusFailed, ""},
	} {
		turn := h.prompt(waitTestSession, waitTestText(c.gate))
		ch := waitTestStart(h, h.ctx, native, turn.RunID())
		waitTestPending(t, ch, c.name+"：prompt 的响应到达之前")
		h.world.OpenGate(c.gate)
		r := waitTestReceive(t, ch, c.name)
		waitTestExpectTerminal(t, h, r, turn, c.typ, c.status, c.name)
		if c.summary != "" && r.ev.Summary != c.summary {
			t.Errorf("%s：summary 为 %q，应为 %q", c.name, r.ev.Summary, c.summary)
		}
		if c.status == statusFailed && (r.ev.Summary == "" || strings.Contains(r.ev.Summary, "refusal")) {
			t.Errorf("%s：run.failed 的 summary 应为中文原因，实际为 %q", c.name, r.ev.Summary)
		}
	}

	turn := h.prompt(waitTestSession, waitTestLong+" 等待期间被中断的任务")
	ch := waitTestStart(h, h.ctx, native, turn.RunID())
	waitTestPending(t, ch, "中断之前")
	if err := h.a.Interrupt(h.reqCtx(), native, ""); err != nil {
		t.Fatalf("interrupt 应返回成功，实际为 %v", err)
	}
	waitTestExpectTerminal(t, h, waitTestReceive(t, ch, "中断"), turn, eventRunInterrupted, statusInterrupted, "中断")

	turn = h.prompt(waitTestSession, waitTestText(waitTestGateExit))
	ch = waitTestStart(h, h.ctx, native, turn.RunID())
	waitTestPending(t, ch, "进程退出之前")
	h.crash()
	r := waitTestReceive(t, ch, "进程意外退出")
	waitTestExpectTerminal(t, h, r, turn, eventRunFailed, statusFailed, "进程意外退出")
	if exited, _ := r.ev.Payload[payloadProcessExited].(bool); !exited || r.ev.Summary != "Kiro CLI 进程意外退出，任务已中断" {
		t.Errorf("进程意外退出的终态应带 process_exited 并说明原因：%q、%v", r.ev.Summary, r.ev.Payload[payloadProcessExited])
	}
}

// 覆盖：需求 14.8（结束不超过 30 分钟的 Turn 立即返回已记录的终态事件，不等待、不调用 Kiro CLI；重复调用得到相同的事件；
// 超过 30 分钟后按 Run_ID 返回说明 Run_ID 不存在的错误）、需求 14.10
func TestWaitEndedTurn(t *testing.T) {
	h := harnessNew(t, waitTestScenario(waitTestSession), harnessManualClock())
	native := h.native(waitTestSession)
	rec := h.waitTurn(h.prompt(waitTestSession, "已经结束的任务"))
	h.waitReleased(waitTestSession)
	mark := h.mark()

	// ManualClock 不前进：若 WaitForRun 等待计时器而不是立即返回，waitTestCall 会超时。
	first := waitTestCall(t, h, native, rec.RunID)
	turn, _ := h.sm.Turn(rec.RunID)
	waitTestExpectTerminal(t, h, first, turn, eventRunCompleted, statusCompleted, "刚结束的 Turn")
	if first.elapsed >= time.Second || first.ev.Summary != "好的，已收到。" {
		t.Errorf("已结束的 Turn 应立即返回已记录的终态，实际耗时 %v、summary %q", first.elapsed, first.ev.Summary)
	}

	h.manual.Advance(kiro.DefaultTurnRetention)
	for _, c := range []struct{ name, runID string }{{"结束 30 分钟时按 Run_ID", rec.RunID}, {"结束 30 分钟时以空 Run_ID", ""}} {
		again := waitTestCall(t, h, native, c.runID)
		if again.err != nil || !reflect.DeepEqual(again.ev, first.ev) {
			t.Errorf("%s：应再次返回相同的终态事件，实际为 %+v、%v", c.name, again.ev, again.err)
		}
	}

	h.manual.Advance(time.Millisecond)
	waitTestExpectError(t, h, waitTestCall(t, h, native, rec.RunID), mark, "Run_ID "+rec.RunID+" 不存在", "结束超过 30 分钟后按 Run_ID")
	waitTestExpectError(t, h, waitTestCall(t, h, native, ""), mark, "没有可以等待的任务", "结束超过 30 分钟后以空 Run_ID")
}

// 覆盖：需求 14.9（空 Run_ID 以该会话最近一次由插件发起的 Turn 为目标：进行中时等待它结束，结束后立即返回它的终态；其他
// 会话的 Turn 不影响目标；会话从未有插件发起的 Turn 时返回说明错误，不调用 Kiro CLI）
func TestWaitEmptyRunID(t *testing.T) {
	h := harnessNew(t, waitTestScenario(waitTestSession, waitTestOther, waitTestIdle))
	native := h.native(waitTestSession)
	earlier := h.waitTurn(h.prompt(waitTestSession, "更早的任务"))
	latest := h.prompt(waitTestSession, waitTestText(waitTestGateLatest))

	ch := waitTestStart(h, h.ctx, native, "")
	waitTestPending(t, ch, "最近一次 Turn 进行中")
	h.waitTurn(h.prompt(waitTestOther, "另一个会话的任务"))
	waitTestPending(t, ch, "另一个会话的 Turn 结束之后")

	h.world.OpenGate(waitTestGateLatest)
	r := waitTestReceive(t, ch, "最近一次 Turn 结束")
	waitTestExpectTerminal(t, h, r, latest, eventRunCompleted, statusCompleted, "空 Run_ID")
	if r.ev.Payload[payloadRunID] == earlier.RunID {
		t.Error("空 Run_ID 应以最近一次 Turn 为目标，而不是更早的 Turn")
	}
	if again := waitTestCall(t, h, native, ""); again.err != nil || !reflect.DeepEqual(again.ev, r.ev) {
		t.Errorf("最近一次 Turn 结束后空 Run_ID 应立即返回它的终态，实际为 %+v、%v", again.ev, again.err)
	}

	mark := h.mark()
	waitTestExpectError(t, h, waitTestCall(t, h, h.native(waitTestIdle), ""), mark, "没有可以等待的任务", "从未发起 Turn 的会话")
	waitTestExpectError(t, h, waitTestCall(t, h, h.native(waitTestIdle), "  "), mark, "没有可以等待的任务", "Run_ID 只有空白")
}

// 覆盖：需求 14.10（Run_ID 不存在或不属于该会话时返回说明错误，不调用 Kiro CLI）；会话与 Run_ID 都为空时返回参数错误；
// Run_ID 全局唯一，会话为空时只按 Run_ID 查找
func TestWaitUnknownRunID(t *testing.T) {
	h := harnessNew(t, waitTestScenario(waitTestSession, waitTestOther))
	other := h.waitTurn(h.prompt(waitTestOther, "另一个会话的任务"))
	native := h.native(waitTestSession)
	mark := h.mark()

	waitTestExpectError(t, h, waitTestCall(t, h, native, "run-unknown-0001"), mark, "Run_ID run-unknown-0001 不存在", "未知的 Run_ID")
	waitTestExpectError(t, h, waitTestCall(t, h, native, other.RunID), mark, "不属于会话 "+waitTestSession, "另一个会话的 Run_ID")
	empty := waitTestCall(t, h, pluginbridge.NativeSession{PluginID: PluginID}, "")
	waitTestExpectError(t, h, empty, mark, "参数错误", "会话与 Run_ID 都为空")
	if empty.err != nil && !strings.HasPrefix(empty.err.Error(), "参数错误") {
		t.Errorf("会话与 Run_ID 都为空时应返回参数错误，实际为 %v", empty.err)
	}

	byRunID := waitTestCall(t, h, pluginbridge.NativeSession{PluginID: PluginID}, other.RunID)
	turn, _ := h.sm.Turn(other.RunID)
	waitTestExpectTerminal(t, h, byRunID, turn, eventRunCompleted, statusCompleted, "会话为空时按 Run_ID")
}

// 覆盖：需求 14.11（每次等待以 15 分钟为上限，在注入的时钟上计时：到期时结束这次等待并返回中文错误；Hub 一侧的请求
// context 结束时同样结束等待；两者都不取消 Kiro 中的 Turn，之后仍可再次等待并得到终态）
func TestWaitLimit(t *testing.T) {
	h := harnessNew(t, waitTestScenario(waitTestSession), harnessManualClock())
	native := h.native(waitTestSession)
	turn := h.prompt(waitTestSession, waitTestLong+" 超过等待上限的任务")
	mark := h.mark()

	timers := len(h.manual.Pending())
	ch := waitTestStart(h, h.ctx, native, turn.RunID())
	waitTestTimers(t, h, timers+1)
	h.manual.Advance(DefaultWaitLimit - time.Millisecond)
	waitTestPending(t, ch, "距 15 分钟上限还差 1 毫秒")
	h.manual.Advance(time.Millisecond)
	r := waitTestReceive(t, ch, "15 分钟上限到达")
	if r.err == nil || !errors.Is(r.err, context.DeadlineExceeded) || !strings.Contains(r.err.Error(), "15 分钟") ||
		!strings.Contains(r.err.Error(), "继续运行") {
		t.Errorf("上限到达时应返回说明已停止等待、任务仍在继续的中文错误，实际为 %v（事件 %q）", r.err, r.ev.Type)
	}
	waitTestStillRunning(t, h, turn, mark, "等待上限到达之后")

	ctx, cancel := context.WithCancel(h.ctx)
	ch = waitTestStart(h, ctx, native, turn.RunID())
	waitTestPending(t, ch, "请求 context 结束之前")
	cancel()
	r = waitTestReceive(t, ch, "请求 context 结束")
	if r.err == nil || !errors.Is(r.err, context.Canceled) || !strings.Contains(r.err.Error(), "继续运行") {
		t.Errorf("请求 context 结束时应返回说明任务仍在继续的中文错误，实际为 %v（事件 %q）", r.err, r.ev.Type)
	}
	waitTestStillRunning(t, h, turn, mark, "请求 context 结束之后")

	ch = waitTestStart(h, h.ctx, native, "")
	waitTestPending(t, ch, "再次等待")
	if err := h.a.Interrupt(h.reqCtx(), native, ""); err != nil {
		t.Fatalf("interrupt 应返回成功，实际为 %v", err)
	}
	waitTestExpectTerminal(t, h, waitTestReceive(t, ch, "中断之后"), turn, eventRunInterrupted, statusInterrupted, "再次等待")
}

// 覆盖：需求 14.11、4.12（adapter.close 结束进行中的等待并返回中文错误，不必等 Turn 结束）
func TestWaitEndsOnClose(t *testing.T) {
	h := harnessNew(t, waitTestScenario(waitTestSession))
	turn := h.prompt(waitTestSession, waitTestSlowCancel+" 插件关闭时仍在进行的任务")
	ch := waitTestStart(h, h.ctx, h.native(waitTestSession), turn.RunID())
	waitTestPending(t, ch, "adapter.close 之前")

	closed := make(chan error, 1)
	go func() { closed <- h.a.Close(h.reqCtx()) }()
	r := waitTestReceive(t, ch, "adapter.close")
	if r.err == nil || !strings.Contains(r.err.Error(), "插件正在关闭") {
		t.Errorf("adapter.close 时应返回说明插件正在关闭的错误，实际为 %v（事件 %q）", r.err, r.ev.Type)
	}
	if _, ended := turn.Record(); ended {
		t.Error("WaitForRun 应在 Turn 结束之前（收到 session/cancel 之后 Fake 还要 2.5 秒才响应）就因关闭而返回")
	}
	select {
	case <-closed:
	case <-time.After(harnessTimeout):
		t.Fatal("adapter.close 没有返回")
	}
}

// 覆盖：设计 Concurrency Model（waitForRun 阻塞期间 probe 立即返回、interrupt 在 2 秒内返回，二者都不等待该 Turn）、需求
// 15.2、15.3（发出 session/cancel 之后等待继续，直到 prompt 的响应到达才返回 run.interrupted）
func TestWaitDoesNotBlockInterruptOrProbe(t *testing.T) {
	h := harnessNew(t, waitTestScenario(waitTestSession))
	native := h.native(waitTestSession)
	turn := h.prompt(waitTestSession, waitTestSlowCancel+" 等待期间被中断的任务")
	ch := waitTestStart(h, h.ctx, native, turn.RunID())
	waitTestPending(t, ch, "probe 与 interrupt 之前")

	start := time.Now()
	caps, err := h.a.Probe(h.reqCtx())
	if elapsed := time.Since(start); err != nil || !caps.Available || elapsed >= time.Second {
		t.Fatalf("waitForRun 阻塞期间 probe 应立即返回可用，实际 %v、Available=%v、耗时 %v", err, caps.Available, elapsed)
	}

	mark := h.mark()
	start = time.Now()
	if err := h.a.Interrupt(h.reqCtx(), native, ""); err != nil {
		t.Fatalf("waitForRun 阻塞期间 interrupt 应返回成功，实际为 %v", err)
	}
	if elapsed := time.Since(start); elapsed >= DefaultInterruptTimeout {
		t.Fatalf("waitForRun 阻塞期间 interrupt 应在 %v 内返回，实际耗时 %v", DefaultInterruptTimeout, elapsed)
	}
	h.waitLog("session/cancel", func(l *fakeacp.Log) bool {
		for _, rec := range l.NotificationsIn(kiro.MethodSessionCancel) {
			if rec.Seq > mark && rec.SessionID == waitTestSession {
				return true
			}
		}
		return false
	})
	waitTestPending(t, ch, "发出 session/cancel 之后、prompt 的响应到达之前")
	waitTestExpectTerminal(t, h, waitTestReceive(t, ch, "被中断的 Turn 结束"), turn, eventRunInterrupted, statusInterrupted, "中断")
}
