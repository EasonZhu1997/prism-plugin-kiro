package adapter

// 本文件实现 adapter.waitForRun（任务 21.1；设计 PluginBridge Method Map、Concurrency Model、Session Lease Release 与
// Property 10；需求 9.6、14.1、14.2、14.7–14.11）。
//
// 等待的对象是 SessionManager 中的 Turn：Run_ID 非空时取 a.sm.Turn(runID)，为空时取该会话最近一次由插件发起的 Turn
// （a.sm.LatestTurn）。Turn 只在 session/prompt 的响应或错误到达后结束（需求 14.2：session_info_update，包括 turn_end 与
// turn_completion，只是进度），之后由 SessionManager 在该会话的分发 goroutine 中依次收尾：TurnEnded 钩子（events.go 的
// handleTurnEnded 推送终态事件）→ 以 cancelled 收敛该 Turn 仍待处理的审批（ApprovalSettled 钩子，approval.go 推送
// approval.resolve）→ 释放计数（计数归零即 session/close）→ 关闭 Turn.Done。WaitForRun 在 Turn.Done 关闭之后返回
// a.terminalEvent(rec)：它按 Run_ID 只构造一次并缓存，因此与推送给订阅的终态事件相同（需求 13.10），返回时会话已经关闭
// （需求 9.6）。
//
// 结束等待：bridgeserver 交给 waitForRun 的 context 没有期限，只在插件关闭时取消；Hub 放弃等待（包括它自己的 15 分钟
// 期限到达）时不通知插件。因此每次等待以 a.waitLimit（默认 15 分钟，在 a.clock 上计时）为上限，到期、ctx 结束或 a.life
// 结束（adapter.close）时结束这一次等待并返回中文错误，但不取消 Kiro 中的 Turn（需求 14.11）：之后仍可以再次等待它。
//
// 并发：只调用 SessionManager 的查询方法（短时持有它的状态锁），从不获取会话的发送锁，也不发出任何 ACP 请求；等待期间
// interrupt、resolveApproval 与 probe 照常处理（设计 Concurrency Model）。

import (
	"context"
	"fmt"
	"strings"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

// 等待组的日志消息。
const (
	msgWaitLimit    redact.Message = "等待任务结束达到上限，已停止等待，任务仍在 Kiro 中继续"
	msgWaitCanceled redact.Message = "等待任务结束的请求已结束，任务仍在 Kiro 中继续"
	msgWaitClosed   redact.Message = "插件正在关闭，已停止等待任务结束"
)

// waitIDRunes 是错误消息中引用的 Run_ID 与会话 ID 的字符上限：两者来自 Hub，长度不受插件控制。
const waitIDRunes = 128

// waitState 是等待组的状态。等待只读 SessionManager 中的 Turn 与 events.go 缓存的终态事件，本组没有需要保存的状态。
type waitState struct{}

func newWaitState() *waitState { return &waitState{} }

// WaitForRun 实现 adapter.waitForRun（需求 14.1、14.2、14.7–14.11）。runID 为空时以该会话最近一次由插件发起的 Turn 为
// 目标（需求 14.9），否则按 Run_ID 查找；Run_ID 不存在（不是插件发起的 Turn，或结束已超过 a.turnRetention）、不属于
// session 所指的会话，或该会话没有插件发起的 Turn 时返回说明原因的中文错误（需求 14.10），不调用 Kiro CLI。session 的
// NativeSessionID 与 NativeThreadID 都为空时只按 Run_ID 查找；两者与 runID 都为空时返回参数错误。
//
// 目标 Turn 已经结束（终态记录在保留期内）时立即返回已记录的终态事件（需求 14.8）；否则等待 Turn.Done，即 session/prompt
// 的响应或错误到达且收尾完成（需求 14.1、14.2），返回 a.terminalEvent(rec)：payload 含 run_id 与 session_id（需求 14.7），
// 与订阅收到的终态事件相同。ctx 结束、a.waitLimit 到期或 adapter.close 时结束这次等待并返回中文错误，不取消 Kiro 中的
// Turn（需求 14.11）。
func (a *Adapter) WaitForRun(ctx context.Context, session pluginbridge.NativeSession, runID string) (pluginbridge.PluginEvent, error) {
	turn, err := a.waitTarget(session, runID)
	if err != nil {
		return pluginbridge.PluginEvent{}, err
	}
	if ev, ok := a.waitTerminal(turn); ok {
		return ev, nil
	}
	wctx, cancel := a.withTimeout(ctx, a.waitLimit)
	defer cancel()
	select {
	case <-turn.Done():
	case <-wctx.Done():
	case <-a.life.Done():
	}
	// 与期限、取消或关闭同时结束的 Turn 仍返回它的终态。
	if ev, ok := a.waitTerminal(turn); ok {
		return ev, nil
	}
	return pluginbridge.PluginEvent{}, a.waitStopped(ctx, wctx, turn)
}

// waitTarget 返回 waitForRun 要等待的 Turn（见 WaitForRun）。只读 SessionManager 的状态，不发出请求。
func (a *Adapter) waitTarget(session pluginbridge.NativeSession, runID string) (*kiro.Turn, error) {
	sessionID := sessionIDOf(session)
	if strings.TrimSpace(runID) == "" {
		if sessionID == "" {
			return nil, invalidParams("缺少要等待的任务（会话的 NativeSessionID、NativeThreadID 与 Run_ID 都为空）")
		}
		turn, ok := a.sm.LatestTurn(sessionID)
		if !ok {
			return nil, newHubError("", fmt.Sprintf("会话 %s 没有可以等待的任务：插件没有在该会话发起过任务，或最近的任务已结束超过 %s",
				truncateText(sessionID, waitIDRunes), waitDurationText(a.turnRetention)), nil)
		}
		return turn, nil
	}
	turn, ok := a.sm.Turn(runID)
	if !ok {
		return nil, newHubError("", fmt.Sprintf("Run_ID %s 不存在：它不是插件发起的任务，或该任务已结束超过 %s",
			truncateText(runID, waitIDRunes), waitDurationText(a.turnRetention)), nil)
	}
	if sessionID != "" && turn.SessionID() != sessionID {
		return nil, newHubError("", fmt.Sprintf("Run_ID %s 不属于会话 %s",
			truncateText(runID, waitIDRunes), truncateText(sessionID, waitIDRunes)), nil)
	}
	return turn, nil
}

// waitTerminal 在 Turn 已结束且收尾完成（Turn.Done 已关闭）时返回它的终态事件；否则 ok 为 false。
func (a *Adapter) waitTerminal(turn *kiro.Turn) (pluginbridge.PluginEvent, bool) {
	select {
	case <-turn.Done():
	default:
		return pluginbridge.PluginEvent{}, false
	}
	rec, ended := turn.Record()
	if !ended {
		// 防御：Done 只在终态记录写入之后关闭。
		return pluginbridge.PluginEvent{}, false
	}
	return a.terminalEvent(rec), true
}

// waitStopped 返回提前结束等待时的中文错误并记录日志：adapter.close（a.life 结束）、请求的 ctx 结束，或 a.waitLimit 到期
// （wctx 因期限结束而 ctx 仍有效）。Turn 不受影响，错误消息提示任务仍在 Kiro 中继续。
func (a *Adapter) waitStopped(ctx, wctx context.Context, turn *kiro.Turn) error {
	fields := []redact.Field{redact.String("session_id", turn.SessionID()), redact.String("run_id", turn.RunID())}
	switch {
	case a.life.Err() != nil:
		a.log.Info(msgWaitClosed, fields...)
		return newHubError("", "插件正在关闭，已停止等待任务结束", context.Canceled)
	case ctx.Err() == nil && deadlineExceeded(wctx):
		a.log.Info(msgWaitLimit, append(fields, redact.Duration("limit", a.waitLimit))...)
		return newHubError("", fmt.Sprintf("等待任务结束已超过 %s，已停止等待；任务仍在 Kiro 中继续运行，可以稍后再次等待",
			waitDurationText(a.waitLimit)), context.DeadlineExceeded)
	}
	cause := ctx.Err()
	if cause == nil {
		cause = context.Canceled
	}
	a.log.Info(msgWaitCanceled, fields...)
	return newHubError("", "等待任务结束的请求已结束，任务仍在 Kiro 中继续运行", cause)
}

// waitDurationText 把时长写成中文，例如“15 分钟”“30 秒”；不是整小时、整分钟或整秒时用 Go 的写法（例如 1.5s）。
func waitDurationText(d time.Duration) string {
	switch {
	case d >= time.Hour && d%time.Hour == 0:
		return fmt.Sprintf("%d 小时", d/time.Hour)
	case d >= time.Minute && d%time.Minute == 0:
		return fmt.Sprintf("%d 分钟", d/time.Minute)
	case d >= time.Second && d%time.Second == 0:
		return fmt.Sprintf("%d 秒", d/time.Second)
	}
	return d.String()
}
