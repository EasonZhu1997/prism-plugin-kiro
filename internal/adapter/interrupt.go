package adapter

// 本文件实现 adapter.interrupt（任务 22.2；设计 PluginBridge Method Map 与 Concurrency Model；需求 15.1–15.4）。
//
// 中断的 ACP 动作由 SessionManager.Interrupt 完成：先以 cancelled 回复该会话全部待处理的审批，再写出 session/cancel 通知。
// 它只使用短时持有的状态锁，不获取会话的发送锁，也不等待任何 ACP 响应。会话空闲时开始的 send 在排队等待发送锁之前就
// 把它的 Turn 登记为 Active_Turn：prompt 写出之前（排队、加载会话或正在写出）到达的中断只记下“待取消”，由写出 prompt
// 的一方在写出之后立即补发 session/cancel；prompt 最终没能写出时 Turn 被撤销，什么也不发。发出 cancel 之后该 Turn
// 仍是 Active_Turn，直到 session/prompt 的响应或错误到达（实测 cancel 写出后约 21 毫秒以 stopReason cancelled 返回），
// 之后由 SessionManager 照常收尾：终态事件（run.interrupted）、收敛仍待处理的审批、释放计数并关闭会话。
//
// 本文件负责 Hub 一侧：定位会话、2 秒的返回期限与错误映射。审批回复与 session/cancel 都要先取得到 Kiro CLI 的连接写锁，
// 这段等待受 ctx 约束，但写入管道本身不受 ctx 约束（kiro-cli 不读 stdin 时会一直阻塞）。为了在这种情况下也能在期限内
// 返回，中断在单独的 goroutine 中执行，期限到达时直接返回超时错误；该 goroutine 在写入结束或连接关闭后退出。
//
// taskID：Hub 传入的是它自己的任务标识（bridge-task-<Prism 消息 ID>，没有时新生成，见 Hub 的 Router.HandleInterrupt），
// 不是插件的 Run_ID（SendReceipt.NativeMessageID）。同一会话至多一个 Active_Turn，Session 本身就确定了要中断的 Turn，
// 因此 taskID 只写入日志，不用于选择或校验 Turn：为空、与当前 Run_ID 不符或是其他会话的 Run_ID 时，都中断 Session 所指
// 会话的 Active_Turn；该会话没有 Active_Turn 时直接返回成功。

import (
	"context"
	"errors"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

// 中断组的日志消息。
const (
	msgInterruptSent    redact.Message = "已请求 Kiro 中断任务"
	msgInterruptGone    redact.Message = "中断任务时 Kiro CLI 进程已退出，任务随进程结束"
	msgInterruptFailed  redact.Message = "中断任务失败"
	msgInterruptTimeout redact.Message = "中断任务超时，取消通知可能没有发出"
)

// interruptWhat 是中断失败时错误消息中的操作名（mapError 的 what）。
const interruptWhat = "中断任务"

// interruptState 是中断组的状态。中断只读写 SessionManager 中的 Turn 与审批，本组没有需要保存的状态。
type interruptState struct{}

func newInterruptState() *interruptState { return &interruptState{} }

// interruptOutcome 是一次 SessionManager.Interrupt 的结果：active 报告当时是否有 Active_Turn。
type interruptOutcome struct {
	active bool
	err    error
}

// Interrupt 实现 adapter.interrupt（需求 15.1–15.4）。Session 所指的会话有插件发起的 Active_Turn 时，经 a.sm.Interrupt
// 先以 cancelled 回复该会话全部待处理的审批，再发送 session/cancel 通知（需求 15.1），并在 a.interruptTimeout（默认
// 2 秒，在 a.clock 上计时）内返回（需求 15.2）：不获取发送锁，也不等待 prompt 的响应，同一会话上正在加载或等待受理的
// send、进行中的 waitForRun 都不会拖住它。发出 cancel 之后该 Turn 仍是 Active_Turn，直到 prompt 的响应或错误到达
// （需求 15.3），终态事件与会话关闭由 Turn 的收尾完成。
//
// 会话空闲时开始的 send 还在排队等待发送锁、加载会话或写出 prompt 时，它的 Turn 已经是 Active_Turn：此刻只记下待取消、
// 不发请求，同样在期限内返回成功；prompt 写出之后 SessionManager 立即补发 session/cancel，Turn 以 interrupted 结束，
// prompt 最终没能写出时什么也不发。
//
// 会话没有 Active_Turn 时直接返回成功，不向 Kiro CLI 发送任何请求（需求 15.4）。这包括会话从未加载、Turn 已经结束与
// 会话不存在（插件空闲时不持有会话，也不需要关闭）。
//
// taskID 只写入日志，含义见文件开头。Session 的 NativeSessionID 与 NativeThreadID 都为空时返回参数错误，不调用
// Kiro CLI。期限内没能写出取消通知时返回“中断任务超时”的错误，用户可以重试；Kiro CLI 进程恰好退出、连接已关闭时返回
// 成功：该进程上的 Turn 随之以 failed 结束（需求 4.8），没有可以取消的任务。
func (a *Adapter) Interrupt(ctx context.Context, session pluginbridge.NativeSession, taskID string) error {
	sessionID := sessionIDOf(session)
	if sessionID == "" {
		return invalidParams("缺少要中断的会话（NativeSessionID 与 NativeThreadID 都为空）")
	}
	turn, ok := a.sm.ActiveTurn(sessionID)
	if !ok {
		return nil
	}
	fields := []redact.Field{
		redact.String("session_id", sessionID),
		redact.String("run_id", turn.RunID()),
		redact.String("task_id", taskID),
	}

	ictx, cancel := a.withTimeout(ctx, a.interruptTimeout)
	defer cancel()
	done := make(chan interruptOutcome, 1)
	go func() {
		active, err := a.sm.Interrupt(ictx, sessionID)
		done <- interruptOutcome{active: active, err: err}
	}()
	select {
	case out := <-done:
		return a.interruptResult(out, fields)
	case <-ictx.Done():
	}
	select {
	case out := <-done: // 与期限同时完成
		return a.interruptResult(out, fields)
	default:
	}
	err := ictx.Err()
	a.log.Warn(msgInterruptTimeout, append(fields, errField(err))...)
	return a.mapError(err, interruptWhat)
}

// interruptResult 把 SessionManager.Interrupt 的结果转为 adapter.interrupt 的返回值并记录日志。审批回复失败只由
// SessionManager 记录，不影响返回值；返回的错误来自 session/cancel 的写出。
func (a *Adapter) interruptResult(out interruptOutcome, fields []redact.Field) error {
	switch {
	case out.err == nil:
		if out.active {
			a.log.Info(msgInterruptSent, fields...)
		}
		return nil
	case errors.Is(out.err, kiro.ErrConnClosed):
		a.log.Warn(msgInterruptGone, fields...)
		return nil
	}
	a.log.Warn(msgInterruptFailed, append(fields, errField(out.err))...)
	return a.mapError(out.err, interruptWhat)
}
