package kiro

// 本文件测试 SessionManager 的使用计数与关闭时机（设计 Session Lease Release）、Kiro_ACP_Process 意外退出、中断、
// Close 与按会话分发的隔离（任务 15.1）。测试辅助见 session_test.go。

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
)

// 覆盖：需求 9.6、9.7、9.8（使用计数：计数从 0 变 1 且会话未打开时以 replayLimit 加载，已打开时只加计数；计数归零时
// 立即 session/close；有进行中的读取时 Turn 结束不关闭会话；每次打开都与一次 session/close 配对，静止时没有打开的
// 会话）、需求 10.6（加载超过期限时返回 ErrLoadTimeout，迟到打开的会话立即关闭）；session/close 出错时记录不含方法名的
// 中文日志并视为已关闭
func TestSessionLeaseCountAndClose(t *testing.T) {
	const (
		sidA = "sess_lease-a" // 计数
		sidB = "sess_lease-b" // 读取期间的 Turn
		sidC = "sess_lease-c" // 加载超时
		sidD = "sess_lease-d" // 关闭出错
	)
	r := sessTestNewRig(t, &fakeacp.Scenario{Quiet: true,
		Sessions: []fakeacp.SessionSpec{
			{SessionID: sidA, Cwd: "/workspace/a", Title: "A"},
			{SessionID: sidB, Cwd: "/workspace/b", Title: "B"},
			{SessionID: sidC, Cwd: "/workspace/c", Title: "C"},
			{SessionID: sidD, Cwd: "/workspace/d", Title: "D"},
		},
		Faults: []fakeacp.Fault{
			{Method: MethodSessionLoad, SessionID: sidC, Times: 1, DelayMs: 300},
			{Method: MethodSessionClose, SessionID: sidD, Times: 1, Error: &fakeacp.ErrorSpec{Preset: fakeacp.PresetInternal}},
		},
	})
	list, err := r.client.SessionList(r.ctx)
	if err != nil {
		t.Fatalf("SessionList 失败：%v", err)
	}
	cwd := map[string]string{}
	for _, s := range list {
		cwd[s.SessionID] = s.Cwd
	}
	loads := func(sid string) int { return len(sessTestCallsFor(r.world.Log(), MethodSessionLoad, sid)) }
	closes := func(sid string) int { return len(sessTestCallsFor(r.world.Log(), MethodSessionClose, sid)) }

	t.Run("计数从 0 变 1 时加载、归零时关闭", func(t *testing.T) {
		l1, err := r.m.Acquire(r.ctx, sidA, cwd[sidA])
		if err != nil {
			t.Fatalf("Acquire 失败：%v", err)
		}
		l2, err := r.m.Acquire(r.ctx, sidA, cwd[sidA])
		if err != nil {
			t.Fatalf("Acquire 失败：%v", err)
		}
		if l1.SessionID() != sidA || loads(sidA) != 1 || r.m.Usage(sidA) != 2 || !r.m.IsOpen(sidA) {
			t.Fatalf("已打开的会话不应重复加载：loads=%d usage=%d", loads(sidA), r.m.Usage(sidA))
		}
		l1.Release()
		l1.Release() // 重复调用不再计数
		if r.m.Usage(sidA) != 1 || !r.m.IsOpen(sidA) || closes(sidA) != 0 {
			t.Fatalf("还有使用者时不应关闭：usage=%d closes=%d", r.m.Usage(sidA), closes(sidA))
		}
		l2.Release()
		if r.m.Usage(sidA) != 0 || r.m.IsOpen(sidA) || closes(sidA) != 1 || !sessTestClosedBy(r.world.Log(), sidA) {
			t.Fatalf("计数归零时应立即关闭：usage=%d closes=%d", r.m.Usage(sidA), closes(sidA))
		}
		if slices.Contains(r.m.OpenSessions(), sidA) {
			t.Error("关闭后不应再列为 Loaded_Session")
		}
	})

	t.Run("读取期间 Turn 结束不关闭", func(t *testing.T) {
		reader, err := r.m.Acquire(r.ctx, sidB, cwd[sidB])
		if err != nil {
			t.Fatalf("Acquire 失败：%v", err)
		}
		turn, err := r.prompt(sidB, cwd[sidB], "你好")
		if err != nil {
			t.Fatalf("Prompt 失败：%v", err)
		}
		if _, err := turn.Wait(r.ctx); err != nil {
			t.Fatalf("Wait 失败：%v", err)
		}
		if !r.m.IsOpen(sidB) || r.m.Usage(sidB) != 1 || closes(sidB) != 0 || loads(sidB) != 1 {
			t.Fatalf("还有进行中的读取时不应关闭：usage=%d closes=%d loads=%d", r.m.Usage(sidB), closes(sidB), loads(sidB))
		}
		reader.Release()
		if r.m.IsOpen(sidB) || closes(sidB) != 1 {
			t.Fatalf("读取完成后应立即关闭：closes=%d", closes(sidB))
		}
	})

	t.Run("加载超时后迟到打开的会话立即关闭", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(r.ctx, 50*time.Millisecond)
		lease, err := r.m.Acquire(ctx, sidC, cwd[sidC])
		cancel()
		if lease != nil || !errors.Is(err, ErrLoadTimeout) {
			t.Fatalf("Acquire = %v, %v，应返回 ErrLoadTimeout", lease, err)
		}
		sessTestWaitLog(t, r.world, "迟到的会话被关闭", func(l *fakeacp.Log) bool { return sessTestClosedBy(l, sidC) })
		sessTestEventually(t, "会话标记为已关闭", func() bool { return !r.m.IsOpen(sidC) })
		if !strings.Contains(strings.Join(r.logs.lines(), "\n"), string(msgSessLateLoad)) {
			t.Error("应记录迟到打开的会话已关闭的日志")
		}
		// 后台加载结束后发送锁已释放，之后的使用照常加载。
		lease, err = r.m.Acquire(r.ctx, sidC, cwd[sidC])
		if err != nil {
			t.Fatalf("Acquire 失败：%v", err)
		}
		lease.Release()
		if loads(sidC) != 2 || closes(sidC) != 2 {
			t.Errorf("loads=%d closes=%d，应各为 2", loads(sidC), closes(sidC))
		}
	})

	t.Run("关闭出错视为已关闭", func(t *testing.T) {
		lease, err := r.m.Acquire(r.ctx, sidD, cwd[sidD])
		if err != nil {
			t.Fatalf("Acquire 失败：%v", err)
		}
		lease.Release()
		if r.m.IsOpen(sidD) {
			t.Fatal("session/close 出错时应视为已关闭")
		}
		var line string
		for _, l := range r.logs.lines() {
			if strings.Contains(l, string(msgSessCloseFailed)) {
				line = l
			}
		}
		if !strings.Contains(line, sidD) || strings.Contains(line, MethodSessionClose) {
			t.Errorf("关闭失败的日志应含会话 ID、不含方法名（真实冒烟按方法名判断关闭）：%q", line)
		}
		lease, err = r.m.Acquire(r.ctx, sidD, cwd[sidD])
		if err != nil {
			t.Fatalf("Acquire 失败：%v", err)
		}
		lease.Release()
		if loads(sidD) != 2 || r.m.IsOpen(sidD) {
			t.Errorf("视为已关闭之后应重新加载：loads=%d", loads(sidD))
		}
	})

	if open := r.world.OpenSessions(); len(open) != 0 {
		t.Errorf("静止时 Fake 中不应有打开的会话：%v", open)
	}
	for _, sid := range []string{sidA, sidB, sidC} {
		if !sessTestClosedBy(r.world.Log(), sid) {
			t.Errorf("%s 的每次打开都应以 session/close 关闭：%+v", sid, r.world.Log().Spans(sid))
		}
	}
	if open := r.m.OpenSessions(); len(open) != 0 {
		t.Errorf("静止时不应有 Loaded_Session：%v", open)
	}
}

// 覆盖：需求 4.8（Kiro_ACP_Process 意外退出时以 failed 结束其上的 Active_Turn，附中文原因，并调用 TurnEnded）、需求 4.11
// （保留终态记录，不重发 prompt）；进程退出后该进程上打开的会话视为已释放：之前的计数失效，不再发 session/close，之后
// 在新进程上重新加载
func TestSessionProcessExitFailsActiveTurn(t *testing.T) {
	const (
		sidA = "sess_exit-a"
		sidB = "sess_exit-b"
	)
	r := sessTestNewRig(t, &fakeacp.Scenario{Quiet: true,
		Sessions: []fakeacp.SessionSpec{{SessionID: sidA, Cwd: "/workspace/a", Title: "A"}, {SessionID: sidB, Cwd: "/workspace/b", Title: "B"}},
		Prompt:   fakeacp.PromptSpec{Default: &fakeacp.TurnSpec{Hang: true, Steps: []fakeacp.Step{{Type: fakeacp.StepMessage, Text: "处理中"}}}},
	})
	cwdA, cwdB := r.cwdOf(sidA), r.cwdOf(sidB)
	reader, err := r.m.Acquire(r.ctx, sidB, cwdB)
	if err != nil {
		t.Fatalf("Acquire 失败：%v", err)
	}
	turn, err := r.prompt(sidA, cwdA, "长任务")
	if err != nil || !turn.IsAcked() {
		t.Fatalf("Prompt = %v, %v", turn, err)
	}
	r.rec.wait(t, "回复片段", func(events []sessTestEvent) bool {
		for _, e := range sessTestOf(events, sessTestUpdate, sidA) {
			if e.update.Reply == "处理中" {
				return true
			}
		}
		return false
	})

	r.prov.crash(t)
	rec, err := turn.Wait(r.ctx)
	if err != nil || rec.Status != TurnFailed || !rec.ProcessExited || rec.Reason != sessReasonProcessExited ||
		!errors.Is(rec.Err, ErrConnClosed) || rec.Reply != "处理中" || rec.Refused {
		t.Fatalf("终态记录 = %+v, %v", rec, err)
	}
	ends := sessTestOf(r.rec.snapshot(), sessTestTurnEnded, sidA)
	if len(ends) != 1 || ends[0].record.Status != TurnFailed || !ends[0].record.ProcessExited {
		t.Fatalf("应以 failed 调用一次 TurnEnded：%+v", ends)
	}
	if r.m.IsOpen(sidA) || r.m.IsOpen(sidB) || r.m.Usage(sidB) != 0 {
		t.Fatalf("进程上打开的会话应视为已释放：A=%v B=%v usageB=%d", r.m.IsOpen(sidA), r.m.IsOpen(sidB), r.m.Usage(sidB))
	}
	reader.Release() // 进程退出之前取得的计数已失效
	if n := r.world.Log().Count(MethodSessionClose); n != 0 {
		t.Fatalf("占用已随进程释放，不应再发 session/close（发了 %d 次）", n)
	}
	if got, ok := r.m.Turn(turn.RunID()); !ok || got != turn {
		t.Fatal("进程退出后仍应保留该 Turn 的终态记录")
	}
	if !strings.Contains(strings.Join(r.logs.lines(), "\n"), string(msgSessConnLost)) {
		t.Error("应记录进程退出、会话视为已释放的日志")
	}

	lease, err := r.m.Acquire(r.ctx, sidA, cwdA)
	if err != nil {
		t.Fatalf("重启后 Acquire 失败：%v", err)
	}
	lease.Release()
	log := r.world.Log()
	if n := len(log.Starts()); n != 2 {
		t.Errorf("应在新进程上重新加载，启动了 %d 个实例", n)
	}
	if n := len(sessTestCallsFor(log, MethodSessionLoad, sidA)); n != 2 {
		t.Errorf("A 应加载 2 次，实际 %d 次", n)
	}
	if n := log.Count(MethodSessionPrompt); n != 1 {
		t.Errorf("重启后不应重发 prompt，Fake 收到 %d 个", n)
	}
	if open := r.world.OpenSessions(); len(open) != 0 {
		t.Errorf("不应有打开的会话：%v", open)
	}
}

// 覆盖：需求 9.6–9.8（进程在没有进行中请求时退出：ProcessExited（接到 Supervisor.OnExit）把该进程上打开的会话视为
// 已释放，失效的计数释放时不发 session/close，之后在新进程上重新加载，而不是把请求发到没有打开该会话的新进程）
func TestSessionProcessExitedHook(t *testing.T) {
	const sid = "sess_idle-exit"
	r := sessTestNewRig(t, &fakeacp.Scenario{Quiet: true, Sessions: []fakeacp.SessionSpec{{SessionID: sid, Cwd: "/workspace/idle", Title: "空闲退出"}}})
	cwd := r.cwdOf(sid)
	stale, err := r.m.Acquire(r.ctx, sid, cwd)
	if err != nil {
		t.Fatalf("Acquire 失败：%v", err)
	}
	r.prov.crash(t)
	r.m.ProcessExited()
	if r.m.IsOpen(sid) || r.m.Usage(sid) != 0 {
		t.Fatalf("进程退出后会话应视为已释放：open=%v usage=%d", r.m.IsOpen(sid), r.m.Usage(sid))
	}
	r.m.ProcessExited() // 同一次退出重复通知没有影响
	fresh, err := r.m.Acquire(r.ctx, sid, cwd)
	if err != nil {
		t.Fatalf("重启后 Acquire 失败：%v", err)
	}
	stale.Release()
	if !r.m.IsOpen(sid) || r.m.Usage(sid) != 1 || r.world.Log().Count(MethodSessionClose) != 0 {
		t.Fatalf("失效的计数不应影响新进程上的会话：open=%v usage=%d", r.m.IsOpen(sid), r.m.Usage(sid))
	}
	fresh.Release()
	log := r.world.Log()
	if len(log.Starts()) != 2 || len(sessTestCallsFor(log, MethodSessionLoad, sid)) != 2 || log.Count(MethodSessionClose) != 1 {
		t.Errorf("应在新进程上重新加载并关闭一次：starts=%d loads=%d closes=%d",
			len(log.Starts()), len(sessTestCallsFor(log, MethodSessionLoad, sid)), log.Count(MethodSessionClose))
	}
	if open := r.world.OpenSessions(); len(open) != 0 {
		t.Errorf("不应有打开的会话：%v", open)
	}
}

// 覆盖：需求 15.1（先以 cancelled 回复该会话全部待处理的审批，再发送 session/cancel）、需求 15.3（发出 cancel 之后 Turn
// 仍是 Active_Turn，直到 prompt 的响应到达）、需求 15.4（没有 Active_Turn 时返回 false，不发送任何请求）、需求 16.8
func TestSessionInterrupt(t *testing.T) {
	const sid = "sess_int-1"
	r := sessTestNewRig(t, &fakeacp.Scenario{Quiet: true,
		Sessions: []fakeacp.SessionSpec{{SessionID: sid, Cwd: "/workspace/int", Title: "中断", Autopilot: "off"}},
		Prompt: fakeacp.PromptSpec{Default: &fakeacp.TurnSpec{CancelDelayMs: 300, Steps: []fakeacp.Step{
			{Type: fakeacp.StepTool, Title: "清理构建目录", Command: "rm -rf build"},
		}}},
	})
	turn, err := r.prompt(sid, r.cwdOf(sid), "清理")
	if err != nil {
		t.Fatalf("Prompt 失败：%v", err)
	}
	r.rec.wait(t, "审批请求", func(events []sessTestEvent) bool { return len(sessTestOf(events, sessTestApproval, sid)) == 1 })
	interrupted, err := r.m.Interrupt(r.ctx, sid)
	if err != nil || !interrupted {
		t.Fatalf("Interrupt = %v, %v", interrupted, err)
	}
	if active, ok := r.m.ActiveTurn(sid); !ok || active != turn {
		t.Fatal("发出 cancel 之后 Turn 仍应是 Active_Turn")
	}
	if _, ended := turn.Record(); ended {
		t.Fatal("prompt 的响应到达之前 Turn 不应结束")
	}
	log := sessTestWaitLog(t, r.world, "取消通知", func(l *fakeacp.Log) bool { return len(l.NotificationsIn(MethodSessionCancel)) == 1 })
	replies, cancels := log.PermissionReplies(), log.NotificationsIn(MethodSessionCancel)
	if len(replies) != 1 || !strings.Contains(string(replies[0].Result), `"cancelled"`) || replies[0].Seq > cancels[0].Seq {
		t.Fatalf("应先以 cancelled 回复审批、再发送 session/cancel：回复 %+v，取消 %+v", replies, cancels)
	}
	rec, err := turn.Wait(r.ctx)
	if err != nil || rec.Status != TurnInterrupted {
		t.Fatalf("终态记录 = %+v, %v", rec, err)
	}
	settled := sessTestOf(r.rec.snapshot(), sessTestSettled, sid)
	if len(settled) != 1 || settled[0].settled.Reason != SettleInterrupted {
		t.Errorf("审批收敛 = %+v", settled)
	}

	before := len(r.world.Log().Requests()) + len(r.world.Log().NotificationsIn(""))
	for _, id := range []string{sid, "sess_unknown"} {
		if interrupted, err := r.m.Interrupt(r.ctx, id); interrupted || err != nil {
			t.Errorf("没有 Active_Turn 的会话 %s：Interrupt = %v, %v", id, interrupted, err)
		}
	}
	if after := len(r.world.Log().Requests()) + len(r.world.Log().NotificationsIn("")); after != before {
		t.Errorf("没有 Active_Turn 时不应向 Kiro CLI 发送请求：%d → %d", before, after)
	}
}

// 覆盖：需求 4.12（Close 对每个 Active_Turn 发送 session/cancel、对每个 Loaded_Session 调用 session/close，之后拒绝新的
// 操作）
func TestSessionCloseClosesEverything(t *testing.T) {
	const (
		sidA = "sess_close-a"
		sidB = "sess_close-b"
	)
	r := sessTestNewRig(t, &fakeacp.Scenario{Quiet: true,
		Sessions: []fakeacp.SessionSpec{{SessionID: sidA, Cwd: "/workspace/a", Title: "A"}, {SessionID: sidB, Cwd: "/workspace/b", Title: "B"}},
		Prompt:   fakeacp.PromptSpec{Default: &fakeacp.TurnSpec{Hang: true}},
	})
	reader, err := r.m.Acquire(r.ctx, sidA, r.cwdOf(sidA))
	if err != nil {
		t.Fatalf("Acquire 失败：%v", err)
	}
	turn, err := r.prompt(sidB, r.cwdOf(sidB), "长任务")
	if err != nil {
		t.Fatalf("Prompt 失败：%v", err)
	}
	if err := r.m.Close(r.ctx); err != nil {
		t.Fatalf("Close 失败：%v", err)
	}
	log := r.world.Log()
	if cancels := log.NotificationsIn(MethodSessionCancel); len(cancels) != 1 || cancels[0].SessionID != sidB {
		t.Errorf("应对 Active_Turn 发送 session/cancel：%+v", cancels)
	}
	if !sessTestClosedBy(log, sidA) || !sessTestClosedBy(log, sidB) || len(r.world.OpenSessions()) != 0 || len(r.m.OpenSessions()) != 0 {
		t.Errorf("应关闭全部 Loaded_Session：Fake 中仍打开 %v", r.world.OpenSessions())
	}
	if _, err := r.m.Acquire(r.ctx, sidA, "/workspace/a"); !errors.Is(err, ErrSessionManagerClosed) {
		t.Errorf("Close 之后 Acquire 应返回 ErrSessionManagerClosed：%v", err)
	}
	if _, err := r.prompt(sidA, "/workspace/a", "再来"); !errors.Is(err, ErrSessionManagerClosed) {
		t.Errorf("Close 之后 Prompt 应返回 ErrSessionManagerClosed：%v", err)
	}
	if _, _, err := r.m.NewSession(r.ctx, NewSessionParams{Cwd: "/workspace/new"}); !errors.Is(err, ErrSessionManagerClosed) {
		t.Errorf("Close 之后 NewSession 应返回 ErrSessionManagerClosed：%v", err)
	}
	if rec, err := turn.Wait(r.ctx); err != nil || rec.Status != TurnInterrupted {
		t.Errorf("被取消的 Turn 照常收尾：%+v, %v", rec, err)
	}
	reader.Release()
	if n := r.world.Log().Count(MethodSessionClose); n != 2 {
		t.Errorf("Close 之后释放计数不应再发 session/close：共 %d 次", n)
	}
	if err := r.m.Close(r.ctx); err != nil {
		t.Errorf("Close 可重复调用：%v", err)
	}
}

// 覆盖：需求 5.7（按 sessionId 分发，同一会话的更新按到达顺序交给回调）、需求 6.7（不同会话的事件互不影响：一个会话的
// 回调阻塞时，另一个会话的事件与收尾照常进行）
func TestSessionDispatchPerSessionOrder(t *testing.T) {
	const (
		sidA = "sess_order-a"
		sidB = "sess_order-b"
	)
	r := sessTestNewRig(t, &fakeacp.Scenario{Quiet: true,
		Sessions: []fakeacp.SessionSpec{{SessionID: sidA, Cwd: "/workspace/a", Title: "A"}, {SessionID: sidB, Cwd: "/workspace/b", Title: "B"}},
		Load:     fakeacp.LoadSpec{NoTrailing: true},
		Prompt: fakeacp.PromptSpec{Rules: []fakeacp.PromptRule{
			{SessionID: sidA, Turn: fakeacp.TurnSpec{Steps: []fakeacp.Step{
				{Type: fakeacp.StepMessage, Text: "一"}, {Type: fakeacp.StepMessage, Text: "二"}, {Type: fakeacp.StepMessage, Text: "三"},
			}}},
			{SessionID: sidB, Turn: fakeacp.TurnSpec{Steps: []fakeacp.Step{{Type: fakeacp.StepMessage, Text: "乙"}}}},
		}},
	})
	gate := make(chan struct{})
	r.rec.block(sidA, gate)
	released := false
	defer func() {
		if !released {
			close(gate)
		}
	}()
	turnA, err := r.prompt(sidA, r.cwdOf(sidA), "数数")
	if err != nil || !turnA.IsAcked() {
		t.Fatalf("A 的 Prompt = %v, %v（受理不依赖回调）", turnA, err)
	}
	turnB, err := r.prompt(sidB, r.cwdOf(sidB), "说一个字")
	if err != nil {
		t.Fatalf("B 的 Prompt 失败：%v", err)
	}
	if rec, err := turnB.Wait(r.ctx); err != nil || rec.Reply != "乙" {
		t.Fatalf("A 的回调阻塞时 B 应照常结束：%+v, %v", rec, err)
	}
	if n := len(sessTestOf(r.rec.snapshot(), sessTestTurnEnded, sidB)); n != 1 {
		t.Fatalf("B 的 TurnEnded 应已送达（%d 次）", n)
	}
	if n := len(sessTestOf(r.rec.snapshot(), sessTestUpdate, sidA)); n != 0 || sessChanClosed(turnA.Done()) {
		t.Fatalf("A 的回调阻塞期间它的事件与收尾都应排队：已送达 %d 条，done=%v", n, sessChanClosed(turnA.Done()))
	}

	close(gate)
	released = true
	if rec, err := turnA.Wait(r.ctx); err != nil || rec.Reply != "一二三" {
		t.Fatalf("A 的终态记录 = %+v, %v", rec, err)
	}
	var got []string
	for _, e := range sessTestOf(r.rec.snapshot(), sessTestUpdate, sidA) {
		if e.update.RunID == turnA.RunID() {
			got = append(got, sessTestKindOf(e.update.Update))
		}
	}
	log := r.world.Log()
	prompt := sessTestCallsFor(log, MethodSessionPrompt, sidA)[0]
	var want []string
	for _, rec := range log.NotificationsOut("session/update") {
		if rec.SessionID == sidA && rec.Seq > prompt.Seq {
			want = append(want, rec.UpdateKind())
		}
	}
	if len(want) == 0 || !slices.Equal(got, want) {
		t.Errorf("A 的更新应按到达顺序送达：\n得到 %v\n应为 %v", got, want)
	}
}
