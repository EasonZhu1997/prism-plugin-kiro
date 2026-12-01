package adapter

// 本文件测试 adapter.interrupt（任务 22.2；需求 15.1–15.4；设计 Concurrency Model）。以进程内的 Fake_ACP_Agent 为后端，
// 用 Fake 的记录断言插件发出的请求与先后顺序。Turn 直接经 SessionManager 发起（h.prompt 或 interruptTestStartPrompt），
// 不依赖 send 与 waitForRun 的实现；终态事件属于其他任务，这里只断言 ACP 一侧的行为、Turn 的状态与返回时限。测试辅助以
// interruptTest 开头。

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

const (
	interruptTestSession = "sess_interrupt-test-1"
	interruptTestOther   = "sess_interrupt-test-2"

	// prompt 文本中的标签，选择 interruptTestScenario 的 prompt 规则。
	interruptTestLong     = "[长任务]" // 回复几段后一直挂起；收到 session/cancel 约 20 毫秒后以 cancelled 返回
	interruptTestSlow     = "[慢响应]" // 同上，但收到 session/cancel 之后经过 interruptTestSlowResponse 才返回
	interruptTestSlowAck  = "[慢受理]" // 写出 prompt 之后经过 interruptTestSlowResponse 才发受理信号（session/cancel 会打断）
	interruptTestApproval = "[审批]"  // 先发一个不等待回复的审批请求，再执行一个需要审批的工具（等待回复）

	// interruptTestSlowResponse 比 interrupt 的 2 秒期限更长：interrupt 若等待 prompt 的响应、受理或会话加载，就会超过期限。
	interruptTestSlowResponse = 2500 * time.Millisecond
	// interruptTestCancelLagMs 是让 Fake 推迟处理 session/cancel 的毫秒数。Fake 为每条入站消息各起一个 goroutine，紧跟在
	// prompt 之后到达的 session/cancel 可能在 Fake 登记该 Turn 之前就被处理而被忽略（真实 kiro-cli 对这种先后没有实测）；
	// prompt 写出之后补发的 cancel 必然紧跟 prompt，相关测试用它模拟处理 cancel 时已经登记了 Turn 的代理。
	interruptTestCancelLagMs = 300
)

// interruptTestScenario 返回预置空闲会话 ids 的场景：会话为 Supervised（autopilot 为 off），prompt 按文本中的标签选择
// 规则（见上面的常量），其余 prompt 使用 Fake 的默认回复。
func interruptTestScenario(ids ...string) *fakeacp.Scenario {
	slowMs := int(interruptTestSlowResponse / time.Millisecond)
	sc := harnessSessionScenario(ids...)
	for i := range sc.Sessions {
		sc.Sessions[i].Autopilot = "off"
	}
	sc.Prompt.Rules = []fakeacp.PromptRule{
		{TextContains: interruptTestLong, Turn: fakeacp.TurnSpec{Hang: true, CancelDelayMs: 20,
			Steps: []fakeacp.Step{{Type: fakeacp.StepMessage, Text: "1, 2, 3, ", Chunks: 3, ChunkDelayMs: 20}}}},
		{TextContains: interruptTestSlow, Turn: fakeacp.TurnSpec{Hang: true, CancelDelayMs: slowMs,
			Steps: []fakeacp.Step{{Type: fakeacp.StepMessage, Text: "1, 2, 3, "}}}},
		{TextContains: interruptTestSlowAck, Turn: fakeacp.TurnSpec{AckDelayMs: slowMs,
			Steps: []fakeacp.Step{{Type: fakeacp.StepMessage, Text: "受理之后的回复"}}}},
	}
	for _, id := range ids {
		sc.Prompt.Rules = append(sc.Prompt.Rules, fakeacp.PromptRule{TextContains: interruptTestApproval, SessionID: id,
			Turn: fakeacp.TurnSpec{Steps: []fakeacp.Step{
				{Type: fakeacp.StepRequest, Method: kiro.MethodRequestPermission, Params: interruptTestPermissionParams(id)},
				{Type: fakeacp.StepTool, Title: "写入中断测试文件", Command: "echo interrupt > interrupt.txt", Output: "done",
					Approval: fakeacp.Bool(true)},
				{Type: fakeacp.StepMessage, Text: "工具执行完毕"},
			}}})
	}
	return sc
}

// interruptTestPermissionParams 返回会话 sessionID 上一个 session/request_permission 的参数（形状同 Fake 的审批请求）。
func interruptTestPermissionParams(sessionID string) json.RawMessage {
	raw, err := json.Marshal(map[string]any{
		"sessionId": sessionID,
		"toolCall":  map[string]any{"toolCallId": "tooluse_interrupt-extra", "title": "echo extra", "status": "pending"},
		"options": []map[string]any{
			{"optionId": "accept", "name": "Allow", "kind": "allow_once"},
			{"optionId": "reject", "name": "Reject", "kind": "reject_once"},
		},
	})
	if err != nil {
		panic(err)
	}
	return raw
}

// interruptTestCall 调用 Adapter.Interrupt，返回错误与耗时（真实时间）。
func interruptTestCall(h *harness, session pluginbridge.NativeSession, taskID string) (time.Duration, error) {
	start := time.Now()
	err := h.a.Interrupt(h.reqCtx(), session, taskID)
	return time.Since(start), err
}

// interruptTestCancels 返回序号大于 mark、发往会话 sessionID 的 session/cancel 通知。
func interruptTestCancels(l *fakeacp.Log, mark int64, sessionID string) []fakeacp.Record {
	var out []fakeacp.Record
	for _, r := range l.NotificationsIn(kiro.MethodSessionCancel) {
		if r.Seq > mark && r.SessionID == sessionID {
			out = append(out, r)
		}
	}
	return out
}

// interruptTestReplies 返回序号大于 mark 的审批回复。
func interruptTestReplies(l *fakeacp.Log, mark int64) []fakeacp.Record {
	var out []fakeacp.Record
	for _, r := range l.PermissionReplies() {
		if r.Seq > mark {
			out = append(out, r)
		}
	}
	return out
}

// interruptTestOutcome 返回审批回复的 outcome 与 optionId。
func interruptTestOutcome(r fakeacp.Record) (outcome, optionID string) {
	var res struct {
		Outcome struct {
			Outcome  string `json:"outcome"`
			OptionID string `json:"optionId"`
		} `json:"outcome"`
	}
	if err := json.Unmarshal(r.Result, &res); err != nil {
		return "", ""
	}
	return res.Outcome.Outcome, res.Outcome.OptionID
}

// interruptTestTurnStarted 报告 Fake 是否已开始执行会话 sessionID 最近一个 session/prompt：Fake 登记 Turn 之后才发出该
// Turn 的第一条更新 config_option_update，此后到达的 session/cancel 一定能找到这个 Turn。
func interruptTestTurnStarted(l *fakeacp.Log, sessionID string) bool {
	var prompt int64 = -1
	for _, r := range l.CallsFor(sessionID) {
		if r.Method == kiro.MethodSessionPrompt {
			prompt = r.Seq
		}
	}
	if prompt < 0 {
		return false
	}
	for _, r := range l.NotificationsOut("session/update") {
		if r.SessionID == sessionID && r.Seq > prompt && r.UpdateKind() == kiro.UpdateConfigOption {
			return true
		}
	}
	return false
}

// interruptTestMethods 返回记录的方法名，用于失败信息。
func interruptTestMethods(recs []fakeacp.Record) []string {
	out := make([]string, 0, len(recs))
	for _, r := range recs {
		out = append(out, r.Method)
	}
	return out
}

// interruptTestPromptResult 是在后台调用 SessionManager.Prompt 的结果。
type interruptTestPromptResult struct {
	turn *kiro.Turn
	err  error
}

// interruptTestStartPrompt 在后台经 SessionManager.Prompt 发起 Turn（相当于进行中的 send：加载会话、写出 prompt、等待
// 受理），立即返回接收结果的 channel。
func interruptTestStartPrompt(h *harness, sessionID, text string) <-chan interruptTestPromptResult {
	ctx := h.reqCtx()
	params := kiro.PromptParams{SessionID: sessionID, Cwd: h.cwdOf(sessionID), Prompt: []kiro.ContentBlock{kiro.TextBlock(text)}}
	ch := make(chan interruptTestPromptResult, 1)
	go func() {
		turn, err := h.sm.Prompt(ctx, params)
		ch <- interruptTestPromptResult{turn: turn, err: err}
	}()
	return ch
}

// interruptTestAwaitPrompt 等待 interruptTestStartPrompt 的结果，返回受理（或期限内尚未受理）的 Turn。
func interruptTestAwaitPrompt(t *testing.T, ch <-chan interruptTestPromptResult) *kiro.Turn {
	t.Helper()
	select {
	case r := <-ch:
		if r.err != nil || r.turn == nil {
			t.Fatalf("经 SessionManager 发起 Turn 失败：%v", r.err)
		}
		return r.turn
	case <-time.After(harnessTimeout):
		t.Fatal("等待 SessionManager.Prompt 返回超时")
	}
	return nil
}

// interruptTestExpectIdle 断言对没有 Active_Turn 的会话调用 interrupt 时在期限内返回成功，且不向 Kiro CLI 发请求。
func interruptTestExpectIdle(t *testing.T, h *harness, session pluginbridge.NativeSession, taskID, what string) {
	t.Helper()
	mark := h.mark()
	elapsed, err := interruptTestCall(h, session, taskID)
	if err != nil {
		t.Fatalf("%s：没有 Active_Turn 时 interrupt 应返回成功，实际为 %v", what, err)
	}
	if elapsed >= DefaultInterruptTimeout {
		t.Fatalf("%s：interrupt 应在 %v 内返回，实际耗时 %v", what, DefaultInterruptTimeout, elapsed)
	}
	if reqs := h.requestsSince(mark); len(reqs) > 0 {
		t.Fatalf("%s：没有 Active_Turn 时 interrupt 不应向 Kiro CLI 发请求，Fake 收到了 %v", what, interruptTestMethods(reqs))
	}
}

// 覆盖：需求 15.1（先以 cancelled 回复该会话全部待处理的审批，再发送 session/cancel；用 Fake 记录的先后顺序断言）、需求
// 15.2（2 秒内返回）、需求 16.8（中断时以 cancelled 回复审批，不附 optionId）
func TestInterruptRepliesApprovalsBeforeCancel(t *testing.T) {
	h := harnessNew(t, interruptTestScenario(interruptTestSession))
	turn := h.prompt(interruptTestSession, interruptTestApproval+" 写入测试文件")
	h.eventually("两个审批都待处理", func() bool { return len(h.sm.PendingApprovals(interruptTestSession)) == 2 })

	mark := h.mark()
	elapsed, err := interruptTestCall(h, h.native(interruptTestSession), "bridge-task-interrupt-approval")
	if err != nil {
		t.Fatalf("有 Active_Turn 的会话的 interrupt 应返回成功，实际为 %v", err)
	}
	if elapsed >= DefaultInterruptTimeout {
		t.Fatalf("interrupt 应在 %v 内返回，实际耗时 %v", DefaultInterruptTimeout, elapsed)
	}
	if pending := h.sm.PendingApprovals(interruptTestSession); len(pending) != 0 {
		t.Fatalf("interrupt 返回时审批应已全部移出待处理列表，仍有 %d 个", len(pending))
	}
	log := h.waitLog("两个审批回复与 session/cancel", func(l *fakeacp.Log) bool {
		return len(interruptTestReplies(l, mark)) == 2 && len(interruptTestCancels(l, mark, interruptTestSession)) == 1
	})
	cancel := interruptTestCancels(log, mark, interruptTestSession)[0]
	for _, r := range interruptTestReplies(log, mark) {
		if outcome, optionID := interruptTestOutcome(r); outcome != kiro.OutcomeCancelled || optionID != "" {
			t.Errorf("审批应只以 cancelled 回复，实际为 %s", r.Result)
		}
		if r.Seq > cancel.Seq {
			t.Errorf("审批回复（序号 %d）应先于 session/cancel（序号 %d）", r.Seq, cancel.Seq)
		}
	}

	rec := h.waitTurn(turn)
	if rec.Status != kiro.TurnInterrupted || rec.StopReason != kiro.StopReasonCancelled {
		t.Fatalf("中断后 Turn 应以 cancelled 结束，实际为 %s（stopReason %q）", rec.Status, rec.StopReason)
	}
	h.waitReleased(interruptTestSession)
}

// 覆盖：需求 15.2（prompt 的响应晚于 2 秒到达时 interrupt 仍在 2 秒内返回）、需求 15.3（发出 session/cancel 之后 Turn 仍是
// Active_Turn，直到 prompt 的响应到达才结束）；设计 Concurrency Model（interrupt 只写出 session/cancel，同一 Turn 上进行中的
// 等待不影响它）
func TestInterruptKeepsTurnActiveUntilResponse(t *testing.T) {
	h := harnessNew(t, interruptTestScenario(interruptTestSession))
	turn := h.prompt(interruptTestSession, interruptTestSlow+" 逐条列出 1 到 200")
	waited := make(chan kiro.TurnRecord, 1)
	go func() {
		// 相当于同一 Turn 上进行中的 waitForRun。
		if rec, err := turn.Wait(h.ctx); err == nil {
			waited <- rec
		}
	}()

	mark := h.mark()
	elapsed, err := interruptTestCall(h, h.native(interruptTestSession), "")
	returned := time.Now()
	if err != nil {
		t.Fatalf("interrupt 应返回成功，实际为 %v", err)
	}
	if elapsed >= DefaultInterruptTimeout {
		t.Fatalf("prompt 的响应延迟 %v 时 interrupt 仍应在 %v 内返回，实际耗时 %v", interruptTestSlowResponse, DefaultInterruptTimeout, elapsed)
	}
	h.waitLog("session/cancel", func(l *fakeacp.Log) bool { return len(interruptTestCancels(l, mark, interruptTestSession)) == 1 })
	if reqs := h.requestsSince(mark); len(reqs) != 1 || reqs[0].Method != kiro.MethodSessionCancel {
		t.Fatalf("没有待处理审批时 interrupt 只应发出 session/cancel 通知，Fake 收到了 %v", interruptTestMethods(reqs))
	}
	if active, ok := h.sm.ActiveTurn(interruptTestSession); !ok || active != turn {
		t.Fatal("发出 session/cancel 之后、prompt 的响应到达之前，Turn 仍应是 Active_Turn")
	}
	if _, ended := turn.Record(); ended {
		t.Fatal("prompt 的响应到达之前 Turn 不应结束")
	}
	select {
	case <-waited:
		t.Fatal("prompt 的响应到达之前，等待该 Turn 的调用不应返回")
	default:
	}

	rec := h.waitTurn(turn)
	if rec.Status != kiro.TurnInterrupted || rec.StopReason != kiro.StopReasonCancelled {
		t.Fatalf("Turn 应以 cancelled 结束，实际为 %s（stopReason %q）", rec.Status, rec.StopReason)
	}
	if gap := rec.EndedAt.Sub(returned); gap < DefaultInterruptTimeout {
		t.Errorf("Turn 应在延迟的 prompt 响应到达时才结束（interrupt 返回之后约 %v），实际只过了 %v", interruptTestSlowResponse, gap)
	}
	select {
	case got := <-waited:
		if got.RunID != turn.RunID() || got.Status != kiro.TurnInterrupted {
			t.Errorf("等待该 Turn 的调用应得到 interrupted 的终态，实际为 %+v", got)
		}
	case <-time.After(harnessTimeout):
		t.Fatal("Turn 结束后等待该 Turn 的调用应返回")
	}
	h.waitReleased(interruptTestSession)
}

// 覆盖：需求 15.1、15.2、15.3（同一会话的 send 正在加载会话、prompt 尚未写出时到达的 interrupt：不等待发送锁与加载，在 2 秒
// 内返回成功，此刻只记下待取消、不发请求；加载完成、prompt 写出之后立即补发 session/cancel，Turn 以 interrupted 结束）；设计
// Concurrency Model
func TestInterruptWhileSendLoading(t *testing.T) {
	sc := interruptTestScenario(interruptTestSession)
	sc.Faults = []fakeacp.Fault{
		{Method: kiro.MethodSessionLoad, SessionID: interruptTestSession, Times: 1, DelayMs: int(interruptTestSlowResponse / time.Millisecond)},
		{Method: kiro.MethodSessionCancel, SessionID: interruptTestSession, DelayMs: interruptTestCancelLagMs},
	}
	h := harnessNew(t, sc)
	pending := interruptTestStartPrompt(h, interruptTestSession, interruptTestLong+" 加载会话期间发送的消息")
	h.waitLog("session/load", func(l *fakeacp.Log) bool { return l.Count(kiro.MethodSessionLoad) == 1 })

	mark := h.mark()
	elapsed, err := interruptTestCall(h, h.native(interruptTestSession), "")
	if err != nil {
		t.Fatalf("send 正在加载会话时 interrupt 应返回成功，实际为 %v", err)
	}
	if elapsed >= DefaultInterruptTimeout {
		t.Fatalf("send 加载会话（%v）期间 interrupt 不应等待发送锁，应在 %v 内返回，实际耗时 %v",
			interruptTestSlowResponse, DefaultInterruptTimeout, elapsed)
	}
	if reqs := h.requestsSince(mark); len(reqs) > 0 {
		t.Fatalf("prompt 写出之前 interrupt 只应记下待取消，不应向 Kiro CLI 发请求，Fake 收到了 %v", interruptTestMethods(reqs))
	}

	turn := interruptTestAwaitPrompt(t, pending)
	rec := h.waitTurn(turn)
	if rec.Status != kiro.TurnInterrupted || rec.StopReason != kiro.StopReasonCancelled {
		t.Fatalf("加载期间被中断的 Turn 应以 cancelled 结束，实际为 %s（stopReason %q）", rec.Status, rec.StopReason)
	}
	prompts := h.callsFor(kiro.MethodSessionPrompt, interruptTestSession)
	cancels := interruptTestCancels(h.log(), mark, interruptTestSession)
	if len(prompts) != 1 || len(cancels) != 1 || cancels[0].Seq < prompts[0].Seq {
		t.Fatalf("prompt 写出之后应立即补发一个 session/cancel：session/prompt %d 个，session/cancel %d 个", len(prompts), len(cancels))
	}
	h.waitReleased(interruptTestSession)
}

// 覆盖：需求 15.1、15.2；设计 Concurrency Model（send 已写出 prompt、正在等待受理时，interrupt 立即发出 session/cancel 并
// 返回，不等待受理）
func TestInterruptWhileSendAwaitingAck(t *testing.T) {
	h := harnessNew(t, interruptTestScenario(interruptTestSession))
	pending := interruptTestStartPrompt(h, interruptTestSession, interruptTestSlowAck+" 等待受理的消息")
	// 等 Fake 开始执行这个 Turn 再中断：只等到 Fake 记录 session/prompt 还不够，它在另一个 goroutine 中登记 Turn，
	// 抢先处理的 session/cancel 会被忽略，Turn 随后照常以 end_turn 结束（整包运行时偶发的失败即源于此）。
	h.waitLog("Fake 开始执行该 Turn", func(l *fakeacp.Log) bool { return interruptTestTurnStarted(l, interruptTestSession) })
	h.eventually("Turn 登记为 Active_Turn", func() bool {
		_, ok := h.sm.ActiveTurn(interruptTestSession)
		return ok
	})

	mark := h.mark()
	elapsed, err := interruptTestCall(h, h.native(interruptTestSession), "")
	if err != nil {
		t.Fatalf("send 等待受理时 interrupt 应返回成功，实际为 %v", err)
	}
	if elapsed >= DefaultInterruptTimeout {
		t.Fatalf("send 等待受理（%v）期间 interrupt 应在 %v 内返回，实际耗时 %v", interruptTestSlowResponse, DefaultInterruptTimeout, elapsed)
	}
	h.waitLog("session/cancel", func(l *fakeacp.Log) bool { return len(interruptTestCancels(l, mark, interruptTestSession)) == 1 })

	turn := interruptTestAwaitPrompt(t, pending)
	rec := h.waitTurn(turn)
	if rec.Status != kiro.TurnInterrupted || rec.StopReason != kiro.StopReasonCancelled {
		t.Fatalf("受理之前被中断的 Turn 应以 cancelled 结束，实际为 %s（stopReason %q）", rec.Status, rec.StopReason)
	}
	h.waitReleased(interruptTestSession)
}

// 覆盖：需求 15.4（会话没有 Active_Turn 时 interrupt 返回成功，且不向 Kiro CLI 发送任何请求：从未加载的会话、Turn 已结束
// 并关闭的会话、不存在的会话；taskID 是另一个会话进行中 Turn 的 Run_ID 时同样如此，interrupt 只看 Session，另一个会话的
// Turn 不受影响）；会话 ID 为空时返回参数错误，不调用 Kiro CLI
func TestInterruptIdleSessionSendsNothing(t *testing.T) {
	h := harnessNew(t, interruptTestScenario(interruptTestSession, interruptTestOther))
	interruptTestExpectIdle(t, h, h.native(interruptTestSession), "", "从未加载的会话")

	done := h.waitTurn(h.prompt(interruptTestSession, "普通消息"))
	h.waitReleased(interruptTestSession)
	interruptTestExpectIdle(t, h, h.native(interruptTestSession), done.RunID, "Turn 已结束的会话")
	interruptTestExpectIdle(t, h, h.native("sess_interrupt-unknown"), "", "不存在的会话")

	other := h.prompt(interruptTestOther, interruptTestLong+" 另一个会话的长任务")
	interruptTestExpectIdle(t, h, h.native(interruptTestSession), other.RunID(), "taskID 是另一个会话的 Run_ID")
	if active, ok := h.sm.ActiveTurn(interruptTestOther); !ok || active != other {
		t.Fatal("中断空闲会话不应影响另一个会话进行中的 Turn")
	}
	if err := h.a.Interrupt(h.reqCtx(), h.native(interruptTestOther), ""); err != nil {
		t.Fatalf("中断另一个会话的 Turn 应返回成功，实际为 %v", err)
	}
	if rec := h.waitTurn(other); rec.Status != kiro.TurnInterrupted {
		t.Fatalf("另一个会话的 Turn 应以 interrupted 结束，实际为 %s", rec.Status)
	}
	h.waitReleased(interruptTestOther)

	mark := h.mark()
	err := h.a.Interrupt(h.reqCtx(), pluginbridge.NativeSession{PluginID: PluginID}, "")
	if err == nil || !strings.HasPrefix(err.Error(), "参数错误") {
		t.Fatalf("会话 ID 为空时应返回参数错误，实际为 %v", err)
	}
	if reqs := h.requestsSince(mark); len(reqs) > 0 {
		t.Fatalf("会话 ID 为空时不应向 Kiro CLI 发请求，Fake 收到了 %v", interruptTestMethods(reqs))
	}
}

// 覆盖：需求 15.1（taskID 不用于选择 Turn：为空、是 Hub 自己的任务标识或是已结束 Turn 的 Run_ID 时，都中断该会话当前的
// Active_Turn）
func TestInterruptIgnoresTaskID(t *testing.T) {
	h := harnessNew(t, interruptTestScenario(interruptTestSession))
	prev := h.waitTurn(h.prompt(interruptTestSession, "普通消息"))
	h.waitReleased(interruptTestSession)
	for _, c := range []struct{ name, taskID string }{
		{"taskID 为空", ""},
		{"taskID 是 Hub 的任务标识", "bridge-task-hub-message-1"},
		{"taskID 是已结束 Turn 的 Run_ID", prev.RunID},
	} {
		turn := h.prompt(interruptTestSession, interruptTestLong+" "+c.name)
		mark := h.mark()
		if err := h.a.Interrupt(h.reqCtx(), h.native(interruptTestSession), c.taskID); err != nil {
			t.Fatalf("%s：interrupt 应返回成功，实际为 %v", c.name, err)
		}
		h.waitLog(c.name+"时的 session/cancel", func(l *fakeacp.Log) bool {
			return len(interruptTestCancels(l, mark, interruptTestSession)) == 1
		})
		if rec := h.waitTurn(turn); rec.Status != kiro.TurnInterrupted || rec.RunID == prev.RunID {
			t.Fatalf("%s：应中断当前的 Active_Turn，实际终态为 %s（Run_ID %s）", c.name, rec.Status, rec.RunID)
		}
		h.waitReleased(interruptTestSession)
	}
}
