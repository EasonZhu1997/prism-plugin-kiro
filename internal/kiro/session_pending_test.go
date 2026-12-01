package kiro

// 本文件测试 prompt 写出之前到达的中断（任务 22.2 发现、随任务 21.1 修正）：Prompt 排队等待发送锁或正在加载会话时，
// Turn 已登记为 Active_Turn，Interrupt 只记下待取消、此刻不发请求，prompt 写出之后立即补发 session/cancel；prompt 最终
// 没能写出时什么也不发。测试辅助见 session_test.go，本文件的辅助以 sessPendingTest 开头。
//
// Fake 为每条入站消息各起一个 goroutine：紧跟在 prompt 之后到达的 session/cancel 可能在 Fake 登记该 Turn 之前就被处理
// 而被忽略（真实 kiro-cli 对这种先后没有实测）。补发的 cancel 必然紧跟 prompt，因此这里的场景让 Fake 推迟
// sessPendingTestCancelLag 再处理 session/cancel，模拟处理 cancel 时已经登记了 Turn 的代理。

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
)

const (
	// sessPendingTestLoadDelay 是 Fake 处理 session/load 之前的延迟：中断在这段时间内到达。
	sessPendingTestLoadDelay = 500 * time.Millisecond
	// sessPendingTestCancelLag 是 Fake 处理 session/cancel 之前的延迟（见文件开头）。
	sessPendingTestCancelLag = 300 * time.Millisecond
	// sessPendingTestLong 是 prompt 文本中的标签：回复一段后等待 5 秒（session/cancel 会打断）再以 end_turn 结束，因此丢失
	// 的 cancel 表现为 completed 而不是 interrupted。其余 prompt 使用 Fake 的默认回复，立即结束。
	sessPendingTestLong = "[长任务]"
)

// sessPendingTestScenario 返回预置空闲会话 sid 的场景：loads 是依次作用于该会话 session/load 的异常（各生效一次），Fake
// 处理 session/cancel 之前延迟 sessPendingTestCancelLag，文本含 sessPendingTestLong 的 prompt 是长任务。
func sessPendingTestScenario(sid string, loads ...fakeacp.Fault) *fakeacp.Scenario {
	faults := []fakeacp.Fault{{Method: MethodSessionCancel, SessionID: sid, DelayMs: int(sessPendingTestCancelLag / time.Millisecond)}}
	for _, f := range loads {
		f.Method, f.SessionID, f.Times = MethodSessionLoad, sid, 1
		faults = append(faults, f)
	}
	return &fakeacp.Scenario{Quiet: true,
		Sessions: []fakeacp.SessionSpec{{SessionID: sid, Cwd: "/workspace/" + sid, Title: "写出之前的中断"}},
		Faults:   faults,
		Prompt: fakeacp.PromptSpec{Rules: []fakeacp.PromptRule{{TextContains: sessPendingTestLong, Turn: fakeacp.TurnSpec{
			Steps: []fakeacp.Step{{Type: fakeacp.StepMessage, Text: "开始处理"}, {Type: fakeacp.StepWait, Ms: 5000}},
		}}}},
	}
}

// sessPendingTestSlowLoad 返回让 session/load 延迟 d 的异常（loadErr 为 true 时延迟之后以 -32603 失败）。
func sessPendingTestSlowLoad(d time.Duration, loadErr bool) fakeacp.Fault {
	f := fakeacp.Fault{DelayMs: int(d / time.Millisecond)}
	if loadErr {
		f.Error = &fakeacp.ErrorSpec{Preset: fakeacp.PresetInternal}
	}
	return f
}

// sessPendingTestResult 是在后台调用 Prompt 的结果。
type sessPendingTestResult struct {
	turn *Turn
	err  error
}

// sessPendingTestStart 在后台以 ctx 调用 Prompt（相当于进行中的 send），立即返回接收结果的 channel。
func sessPendingTestStart(ctx context.Context, r *sessTestRig, sid, cwd, text string) <-chan sessPendingTestResult {
	ch := make(chan sessPendingTestResult, 1)
	go func() {
		turn, err := r.m.Prompt(ctx, PromptParams{SessionID: sid, Cwd: cwd, Prompt: []ContentBlock{TextBlock(text)}})
		ch <- sessPendingTestResult{turn: turn, err: err}
	}()
	return ch
}

// sessPendingTestAwait 等待后台 Prompt 的结果。
func sessPendingTestAwait(t *testing.T, ch <-chan sessPendingTestResult, what string) sessPendingTestResult {
	t.Helper()
	select {
	case res := <-ch:
		return res
	case <-time.After(sessTestTimeout):
		t.Fatalf("等待%s超时：Prompt 没有返回", what)
	}
	return sessPendingTestResult{}
}

// sessPendingTestWaitLoads 等待 Fake 收到会话 sid 的第 n 个 session/load。
func sessPendingTestWaitLoads(t *testing.T, r *sessTestRig, sid string, n int) {
	t.Helper()
	sessTestWaitLog(t, r.world, "session/load", func(l *fakeacp.Log) bool { return len(sessTestCallsFor(l, MethodSessionLoad, sid)) >= n })
}

// sessPendingTestSent 返回 Fake 至今收到的请求与通知的条数。
func sessPendingTestSent(l *fakeacp.Log) int { return len(l.Requests()) + len(l.NotificationsIn("")) }

// sessPendingTestCancels 返回 Fake 收到的、会话 sid 的 session/cancel 通知。
func sessPendingTestCancels(l *fakeacp.Log, sid string) []fakeacp.Record {
	var out []fakeacp.Record
	for _, rec := range l.NotificationsIn(MethodSessionCancel) {
		if rec.SessionID == sid {
			out = append(out, rec)
		}
	}
	return out
}

// sessPendingTestInterruptQuietly 断言会话此刻有 Active_Turn，Interrupt 返回 true 与 nil 且没有向 Kiro CLI 发出任何请求
// （prompt 还没有写出），返回被中断的 Turn。
func sessPendingTestInterruptQuietly(t *testing.T, r *sessTestRig, sid, what string) *Turn {
	t.Helper()
	queued, ok := r.m.ActiveTurn(sid)
	if !ok {
		t.Fatalf("%s：Prompt 登记的 Turn 应是 Active_Turn", what)
	}
	if _, found := r.m.Turn(queued.RunID()); found {
		t.Errorf("%s：prompt 写出之前不应能按 Run_ID 查到该 Turn", what)
	}
	before := sessPendingTestSent(r.world.Log())
	if interrupted, err := r.m.Interrupt(r.ctx, sid); err != nil || !interrupted {
		t.Fatalf("%s：Interrupt = %v, %v，应为 true 与 nil", what, interrupted, err)
	}
	if after := sessPendingTestSent(r.world.Log()); after != before {
		t.Fatalf("%s：prompt 写出之前 Interrupt 不应发出任何请求：%d → %d", what, before, after)
	}
	return queued
}

// sessPendingTestExpectCancelAfterPrompt 断言 Turn 以 interrupted 结束，且 Fake 恰好收到一个 session/prompt 与在它之后的
// 一个 session/cancel。
func sessPendingTestExpectCancelAfterPrompt(t *testing.T, r *sessTestRig, turn *Turn, sid string) {
	t.Helper()
	rec, err := turn.Wait(r.ctx)
	if err != nil || rec.Status != TurnInterrupted || rec.StopReason != StopReasonCancelled {
		t.Fatalf("写出之前被中断的 Turn 应以 interrupted 结束：%+v, %v", rec, err)
	}
	log := r.world.Log()
	prompts, cancels := sessTestCallsFor(log, MethodSessionPrompt, sid), sessPendingTestCancels(log, sid)
	if len(prompts) != 1 || len(cancels) != 1 || cancels[0].Seq < prompts[0].Seq {
		t.Fatalf("应写出一个 session/prompt，并在它之后发出一个 session/cancel：prompt %d 个，cancel %d 个", len(prompts), len(cancels))
	}
}

// 覆盖：需求 15.1、15.4（Prompt 正在为会话加载、prompt 尚未写出时到达的中断：此刻返回 true 且不发请求；加载完成后照常
// 写出 prompt，并在它之后立即发出 session/cancel，Turn 以 interrupted 结束）、需求 10.9（加载期间登记的 Turn 让同一会话的
// 并发 Prompt 在取得发送锁后返回 ErrSessionBusy，只写出一个 session/prompt）
func TestSessionInterruptWhileLoading(t *testing.T) {
	const sid = "sess_pending-load"
	r := sessTestNewRig(t, sessPendingTestScenario(sid, sessPendingTestSlowLoad(sessPendingTestLoadDelay, false)))
	cwd := r.cwdOf(sid)
	first := sessPendingTestStart(r.ctx, r, sid, cwd, sessPendingTestLong+" 加载期间发出的消息")
	sessPendingTestWaitLoads(t, r, sid, 1)
	second := sessPendingTestStart(r.ctx, r, sid, cwd, "并发的第二条消息")
	queued := sessPendingTestInterruptQuietly(t, r, sid, "加载期间")

	res := sessPendingTestAwait(t, first, "加载期间发出的消息")
	if res.err != nil || res.turn != queued {
		t.Fatalf("Prompt = %v, %v，应返回加载期间登记的 Turn", res.turn, res.err)
	}
	busy := sessPendingTestAwait(t, second, "并发的第二条消息")
	var be *SessionBusyError
	if busy.turn != nil || !errors.As(busy.err, &be) || be.RunID != queued.RunID() {
		t.Errorf("并发的 Prompt 应返回 ErrSessionBusy（RunID 为进行中的 Turn）：%v, %v", busy.turn, busy.err)
	}
	sessPendingTestExpectCancelAfterPrompt(t, r, res.turn, sid)
	sessTestWaitLog(t, r.world, "会话关闭", func(l *fakeacp.Log) bool { return sessTestClosedBy(l, sid) })
}

// 覆盖：需求 15.1、15.4（Prompt 排队等待发送锁——锁被另一个读取的加载占用——时到达的中断：此刻不发请求；取得发送锁后
// 写出 prompt 并立即发出 session/cancel，Turn 以 interrupted 结束；读取仍持有计数，Turn 结束不关闭会话）
func TestSessionInterruptWhileQueued(t *testing.T) {
	const sid = "sess_pending-queue"
	r := sessTestNewRig(t, sessPendingTestScenario(sid, sessPendingTestSlowLoad(sessPendingTestLoadDelay, false)))
	cwd := r.cwdOf(sid)
	type acquired struct {
		lease *SessionLease
		err   error
	}
	reader := make(chan acquired, 1)
	go func() {
		lease, err := r.m.Acquire(r.ctx, sid, cwd)
		reader <- acquired{lease, err}
	}()
	sessPendingTestWaitLoads(t, r, sid, 1)
	pending := sessPendingTestStart(r.ctx, r, sid, cwd, sessPendingTestLong+" 排队等待发送锁的消息")
	sessTestEventually(t, "排队的 Turn 登记为 Active_Turn", func() bool {
		_, ok := r.m.ActiveTurn(sid)
		return ok
	})
	sessPendingTestInterruptQuietly(t, r, sid, "排队等待发送锁时")

	var got acquired
	select {
	case got = <-reader:
	case <-time.After(sessTestTimeout):
		t.Fatal("等待读取的 Acquire 返回超时")
	}
	if got.err != nil {
		t.Fatalf("Acquire 失败：%v", got.err)
	}
	res := sessPendingTestAwait(t, pending, "排队的消息")
	if res.err != nil {
		t.Fatalf("Prompt 失败：%v", res.err)
	}
	sessPendingTestExpectCancelAfterPrompt(t, r, res.turn, sid)
	if n := len(sessTestCallsFor(r.world.Log(), MethodSessionLoad, sid)); n != 1 || !r.m.IsOpen(sid) {
		t.Errorf("Prompt 应使用读取打开的会话（加载了 %d 次），读取持有计数时 Turn 结束不关闭会话（open=%v）", n, r.m.IsOpen(sid))
	}
	got.lease.Release()
	if r.m.IsOpen(sid) || !sessTestClosedBy(r.world.Log(), sid) {
		t.Errorf("读取释放计数后应关闭会话：%+v", r.world.Log().Spans(sid))
	}
}

// 覆盖：需求 15.4（待取消只作用于当时排队或加载中的那次 Prompt：它的加载失败或超时、prompt 没有写出时什么也不发送，
// Turn 被撤销——不再是 Active_Turn，也查不到终态记录；之后的新消息照常执行，不会被这次中断取消）、需求 10.6
func TestSessionInterruptedPromptNeverWritten(t *testing.T) {
	const sid = "sess_pending-fail"
	r := sessTestNewRig(t, sessPendingTestScenario(sid,
		sessPendingTestSlowLoad(sessPendingTestLoadDelay, true), // 第一次加载失败
		sessPendingTestSlowLoad(time.Second, false),             // 第二次加载超过 Prompt 的期限
	))
	cwd := r.cwdOf(sid)
	checkWithdrawn := func(turn *Turn, what string) {
		t.Helper()
		if _, ok := r.m.ActiveTurn(sid); ok {
			t.Errorf("%s：prompt 没能写出时 Turn 应被撤销，不再是 Active_Turn", what)
		}
		if _, found := r.m.Turn(turn.RunID()); found {
			t.Errorf("%s：撤销的 Turn 不应留下终态记录", what)
		}
		if _, found := r.m.LatestTurn(sid); found {
			t.Errorf("%s：撤销的 Turn 不应成为该会话最近一次 Turn", what)
		}
	}

	failed := sessPendingTestStart(r.ctx, r, sid, cwd, sessPendingTestLong+" 加载会失败的消息")
	sessPendingTestWaitLoads(t, r, sid, 1)
	first := sessPendingTestInterruptQuietly(t, r, sid, "加载失败之前")
	if res := sessPendingTestAwait(t, failed, "加载失败的消息"); res.turn != nil || res.err == nil || errors.Is(res.err, ErrLoadTimeout) {
		t.Fatalf("加载失败时 Prompt 应返回加载的错误：%v, %v", res.turn, res.err)
	}
	checkWithdrawn(first, "加载失败")

	ctx, cancel := context.WithTimeout(r.ctx, 300*time.Millisecond)
	defer cancel()
	timedOut := sessPendingTestStart(ctx, r, sid, cwd, sessPendingTestLong+" 加载超时的消息")
	sessPendingTestWaitLoads(t, r, sid, 2)
	second := sessPendingTestInterruptQuietly(t, r, sid, "加载超时之前")
	if res := sessPendingTestAwait(t, timedOut, "加载超时的消息"); res.turn != nil || !errors.Is(res.err, ErrLoadTimeout) {
		t.Fatalf("加载超时时 Prompt 应返回 ErrLoadTimeout：%v, %v", res.turn, res.err)
	}
	checkWithdrawn(second, "加载超时")

	// 迟到的加载完成并关闭会话之后，新消息照常加载与执行。
	next, err := r.prompt(sid, cwd, "中断之后的新消息")
	if err != nil {
		t.Fatalf("中断之后的新消息应照常发出：%v", err)
	}
	if rec, err := next.Wait(r.ctx); err != nil || rec.Status != TurnCompleted {
		t.Fatalf("中断之后的新消息不应被取消：%+v, %v", rec, err)
	}
	log := r.world.Log()
	if prompts, cancels := sessTestCallsFor(log, MethodSessionPrompt, sid), sessPendingTestCancels(log, sid); len(prompts) != 1 || len(cancels) != 0 {
		t.Errorf("只应写出新消息的 session/prompt、不发 session/cancel：prompt %d 个，cancel %d 个", len(prompts), len(cancels))
	}
	if !sessTestClosedBy(log, sid) {
		t.Errorf("每次打开都应以 session/close 关闭：%+v", log.Spans(sid))
	}
}
