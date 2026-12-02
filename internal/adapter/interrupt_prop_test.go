package adapter

// Feature: prism-plugin-kiro, Property 28: 中断顺序与保活
//
// 覆盖：需求 15.1、15.2、15.3、15.4
//
// 随机生成会话的状态与并发操作，对同一会话调用 adapter.interrupt：
//   - 有 Active_Turn 且已受理（active）：随机个数（0 到 3）的待处理审批、随机的 prompt 响应延迟（Fake 收到 session/cancel
//     之后经过该延迟才响应），以及是否有同一 Turn 上进行中的 waitForRun。先以 cancelled 回复全部待处理审批，再发
//     session/cancel；2 秒内返回；cancel 发出之后 Turn 保持 Active，直到 prompt 的响应到达。
//   - send 正在等待受理（ack）：同样在 2 秒内返回并发出 session/cancel，Turn 以 interrupted 结束。
//   - send 正在加载会话（loading）：返回时不向 Kiro CLI 发请求，prompt 写出之后补发 session/cancel。
//   - 没有 Active_Turn（idle，从未加载或 Turn 已结束）：返回成功，不向 CLI 发任何请求。
// “保活”的断言不依赖等待多久：Fake 在收到 cancel 之后至少经过延迟 d 才响应，所以 interrupt 开始后不足 d 的时刻读到的状态必须
// 仍是 Active；“加载中不发请求”同理，只在距 Fake 收到 session/load 不足加载延迟的时刻断言。

import (
	"math/rand"
	"testing"
	"time"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

const (
	propCIntSession = "sess_propc-interrupt"
	// propCIntLoadDelay 是 loading 场景中 Fake 处理 session/load 的延迟；interrupt 在此期间到达。
	propCIntLoadDelay = 300 * time.Millisecond
	// propCIntLoadMargin 是断言“prompt 尚未写出”的时限：距 Fake 收到 session/load 不足它时，加载一定还没有完成。
	propCIntLoadMargin = 240 * time.Millisecond
	// propCIntAckDelay 是 ack 场景中 Fake 发出受理信号之前的延迟（session/cancel 会打断它）。
	propCIntAckDelay = 1500
)

type propCIntCase struct {
	kind      string // active、ack、loading、idle
	approvals int    // active：待处理审批数
	delay     time.Duration
	waiting   bool // 同一 Turn 上是否有进行中的 waitForRun
	afterTurn bool // idle：会话上的 Turn 已经结束（否则从未加载）
}

func propCGenInterrupt(r *rand.Rand) propCIntCase {
	c := propCIntCase{
		approvals: r.Intn(4),
		delay:     time.Duration(propCPick(r, []int{15, 40, 80, 150})) * time.Millisecond,
		waiting:   r.Intn(2) == 0,
		afterTurn: r.Intn(2) == 0,
	}
	switch n := r.Intn(100); {
	case n < 58:
		c.kind = "active"
	case n < 76:
		c.kind = "ack"
	case n < 82:
		c.kind = "loading"
	default:
		c.kind = "idle"
	}
	return c
}

// propCPermissionRequest 返回一个不等待回复的 session/request_permission 步骤（Fake 发出后继续执行，回复记入日志）。
func propCPermissionRequest(t *testing.T, sessionID, toolCallID, command string, options []fakeacp.PermissionOption) fakeacp.Step {
	t.Helper()
	opts := make([]map[string]any, 0, len(options))
	for _, o := range options {
		opts = append(opts, map[string]any{"optionId": o.OptionID, "name": o.Name, "kind": o.Kind})
	}
	params := propCJSON(t, map[string]any{
		"sessionId": sessionID,
		"toolCall":  map[string]any{"toolCallId": toolCallID, "title": command, "status": "pending"},
		"options":   opts,
		"_meta":     map[string]any{"kiro": map[string]any{"toolId": "run_command", "command": command}},
	})
	return fakeacp.Step{Type: fakeacp.StepRequest, Method: kiro.MethodRequestPermission, Params: params}
}

// propCStandardOptions 是常见的四个 Permission_Option。
func propCStandardOptions() []fakeacp.PermissionOption {
	return []fakeacp.PermissionOption{
		{OptionID: "accept", Name: "Allow", Kind: "allow_once"},
		{OptionID: "always-accept", Name: "Always allow", Kind: "allow_always"},
		{OptionID: "reject", Name: "Deny", Kind: "reject_once"},
		{OptionID: "always-reject", Name: "Always deny", Kind: "reject_always"},
	}
}

func TestPropCInterruptOrderAndKeepalive(t *testing.T) {
	propCCheck(t, 1028, func(t *testing.T, r *rand.Rand) {
		c := propCGenInterrupt(r)
		sc := harnessSessionScenario(propCIntSession)
		switch c.kind {
		case "active":
			steps := make([]fakeacp.Step, 0, c.approvals+1)
			for i := 0; i < c.approvals; i++ {
				steps = append(steps, propCPermissionRequest(t, propCIntSession, "tooluse_propc-int-"+string(rune('a'+i)),
					"echo "+string(rune('a'+i)), propCStandardOptions()))
			}
			steps = append(steps, fakeacp.Step{Type: fakeacp.StepMessage, Text: "处理中"})
			sc.Prompt.Default = &fakeacp.TurnSpec{Hang: true, CancelDelayMs: int(c.delay / time.Millisecond), Steps: steps}
		case "ack":
			sc.Prompt.Default = &fakeacp.TurnSpec{AckDelayMs: propCIntAckDelay, Steps: []fakeacp.Step{{Type: fakeacp.StepMessage, Text: "受理之后的回复"}}}
		case "loading":
			sc.Prompt.Default = &fakeacp.TurnSpec{Hang: true, CancelDelayMs: 20, Steps: []fakeacp.Step{{Type: fakeacp.StepMessage, Text: "处理中"}}}
		}
		if c.kind == "loading" {
			// Fake 为每条入站消息各起一个 goroutine，紧跟 prompt 补发的 cancel 可能先于 Fake 登记 Turn 而被忽略；推迟处理它。
			sc.Faults = append(sc.Faults, fakeacp.Fault{Method: kiro.MethodSessionCancel, SessionID: propCIntSession, DelayMs: 100})
			sc.Faults = append(sc.Faults, fakeacp.Fault{Method: kiro.MethodSessionLoad, SessionID: propCIntSession, Times: 1,
				DelayMs: int(propCIntLoadDelay / time.Millisecond)})
		}
		h := harnessNew(t, sc)
		native := h.native(propCIntSession)

		if c.kind == "idle" {
			if c.afterTurn {
				h.waitTurn(h.prompt(propCIntSession, "已经结束的任务"))
				h.waitReleased(propCIntSession)
			}
			interruptTestExpectIdle(t, h, native, "", "没有 Active_Turn 的会话")
			return
		}

		// 建立 Active_Turn 与（可选的）同一 Turn 上的 waitForRun。
		var (
			turn    *kiro.Turn
			pending <-chan interruptTestPromptResult
			loaded  time.Time
		)
		text := "属性测试：中断顺序与保活"
		switch c.kind {
		case "active":
			turn = h.prompt(propCIntSession, text)
			h.eventually("待处理审批", func() bool { return len(h.sm.PendingApprovals(propCIntSession)) == c.approvals })
		case "ack":
			pending = interruptTestStartPrompt(h, propCIntSession, text)
			h.waitLog("Fake 开始执行该 Turn", func(l *fakeacp.Log) bool { return interruptTestTurnStarted(l, propCIntSession) })
		case "loading":
			pending = interruptTestStartPrompt(h, propCIntSession, text)
			h.waitLog("session/load", func(l *fakeacp.Log) bool { return l.Count(kiro.MethodSessionLoad) == 1 })
			loaded = time.Now()
		}
		if turn == nil {
			h.eventually("Turn 登记为 Active_Turn", func() bool {
				active, ok := h.sm.ActiveTurn(propCIntSession)
				if ok {
					turn = active
				}
				return ok
			})
		}
		var waitCh <-chan waitTestResult
		// 加载期间 Turn 还没有写出 prompt，Hub 也还不知道它的 Run_ID：此时没有可以等待的 Run_ID，等待在加载结束之后开始。
		if c.waiting && c.kind != "loading" {
			waitCh = waitTestStart(h, h.ctx, native, turn.RunID())
		}

		mark := h.mark()
		start := time.Now()
		err := h.a.Interrupt(h.reqCtx(), native, "bridge-task-propc")
		returned := time.Since(start)
		// 先读状态、再读时间：读状态的时刻早于 start+延迟，就一定还没有收到 prompt 的响应。
		active, isActive := h.sm.ActiveTurn(propCIntSession)
		_, ended := turn.Record()
		var (
			waitDone bool
			waitRes  waitTestResult
		)
		if waitCh != nil {
			select {
			case waitRes = <-waitCh:
				waitDone = true
			default:
			}
		}
		pendingLeft := len(h.sm.PendingApprovals(propCIntSession))
		reqsAtReturn := propCWithoutClose(h.requestsSince(mark))
		sinceStart := time.Since(start)
		sinceLoad := time.Since(loaded)

		if err != nil {
			t.Fatalf("%s：interrupt 应返回成功，实际为 %v", c.kind, err)
		}
		if returned >= DefaultInterruptTimeout {
			t.Fatalf("%s：interrupt 应在 %v 内返回，实际耗时 %v", c.kind, DefaultInterruptTimeout, returned)
		}
		if pendingLeft != 0 {
			t.Fatalf("%s：interrupt 返回时审批应已全部收敛，仍有 %d 个待处理", c.kind, pendingLeft)
		}

		switch c.kind {
		case "active":
			log := h.waitLog("审批回复与 session/cancel", func(l *fakeacp.Log) bool {
				return len(interruptTestReplies(l, mark)) == c.approvals && len(interruptTestCancels(l, mark, propCIntSession)) == 1
			})
			cancel := interruptTestCancels(log, mark, propCIntSession)[0]
			for _, rep := range interruptTestReplies(log, mark) {
				if outcome, optionID := interruptTestOutcome(rep); outcome != kiro.OutcomeCancelled || optionID != "" {
					t.Fatalf("待处理审批应只以 cancelled 回复，实际为 %s", rep.Result)
				}
				if rep.Seq > cancel.Seq {
					t.Fatalf("审批回复（序号 %d）应先于 session/cancel（序号 %d）", rep.Seq, cancel.Seq)
				}
			}
			if reqs := propCWithoutClose(h.requestsSince(mark)); len(reqs) != 1 || reqs[0].Method != kiro.MethodSessionCancel {
				t.Fatalf("interrupt 只应发出一个 session/cancel，Fake 收到了 %v", interruptTestMethods(reqs))
			}
			// 保活：cancel 发出之后、prompt 的响应到达之前，Turn 仍是 Active，waitForRun 仍在等待。
			if sinceStart < c.delay {
				if !isActive || active != turn || ended || waitDone {
					t.Fatalf("响应延迟 %v、距 interrupt 开始 %v 时 Turn 应仍是 Active_Turn（active=%v ended=%v waitReturned=%v）",
						c.delay, sinceStart, isActive && active == turn, ended, waitDone)
				}
			}
		case "ack":
			h.waitLog("session/cancel", func(l *fakeacp.Log) bool { return len(interruptTestCancels(l, mark, propCIntSession)) == 1 })
			if reqs := propCWithoutClose(h.requestsSince(mark)); len(reqs) != 1 || reqs[0].Method != kiro.MethodSessionCancel {
				t.Fatalf("interrupt 只应发出一个 session/cancel，Fake 收到了 %v", interruptTestMethods(reqs))
			}
		case "loading":
			// 加载未完成（距 Fake 收到 session/load 不足加载延迟）时，prompt 尚未写出，interrupt 只记下待取消。
			if sinceLoad < propCIntLoadMargin && len(reqsAtReturn) > 0 {
				t.Fatalf("加载会话期间 interrupt 不应向 Kiro CLI 发请求，Fake 收到了 %v", interruptTestMethods(reqsAtReturn))
			}
		}

		// 响应到达之后：Turn 以 cancelled 结束，waitForRun 返回 run.interrupted，会话关闭。
		if pending != nil {
			interruptTestAwaitPrompt(t, pending)
		}
		if c.waiting && c.kind == "loading" {
			waitCh = waitTestStart(h, h.ctx, native, turn.RunID())
		}
		rec := h.waitTurn(turn)
		if rec.Status != kiro.TurnInterrupted || rec.StopReason != kiro.StopReasonCancelled {
			t.Fatalf("%s：被中断的 Turn 应以 cancelled 结束，实际为 %s（stopReason %q）", c.kind, rec.Status, rec.StopReason)
		}
		if c.kind == "active" && rec.EndedAt.Sub(start) < c.delay-2*time.Millisecond {
			t.Fatalf("Turn 应在 prompt 的响应到达（cancel 之后至少 %v）时才结束，实际在 interrupt 开始后 %v", c.delay, rec.EndedAt.Sub(start))
		}
		if waitCh != nil {
			res := waitRes
			if !waitDone {
				res = waitTestReceive(t, waitCh, "被中断的 Turn 结束")
			}
			if res.err != nil || res.ev.Type != eventRunInterrupted || res.ev.Status != statusInterrupted {
				t.Fatalf("waitForRun 应返回 run.interrupted，实际为 %q、%q、%v", res.ev.Type, res.ev.Status, res.err)
			}
		}
		h.waitReleased(propCIntSession)
	})
}

// propCWithoutClose 去掉记录中的 session/close：Turn 很快结束时，收尾关闭会话的请求可能先于检查出现，不属于 interrupt 发出的请求。
func propCWithoutClose(recs []fakeacp.Record) []fakeacp.Record {
	var out []fakeacp.Record
	for _, rec := range recs {
		if rec.Method != kiro.MethodSessionClose {
			out = append(out, rec)
		}
	}
	return out
}
