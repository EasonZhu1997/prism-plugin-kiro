package kiro

// 本文件实现 SessionManager 中的工具审批状态（设计 Approvals，需求 5.8、16）：保存待处理的 Approval_Request，
// 按 toolCallId 关联到 Turn 中的工具调用，并保证每个审批只回复一次（需求 16.8）：要么以 ResolveApproval 指定的
// 选项回复，要么在中断、Turn 结束、会话关闭与 Close 时以 cancelled 回复；进程退出时连接已关闭，不再回复。审批
// 离开待处理列表时恰好调用一次 SessionHooks.ApprovalSettled。
//
// 回复只含 outcome，持久选项也不附带 consent 元数据（设计 D9，由 ACPClient.RespondPermission 保证）。kind 为
// interaction_resolved 的 session_info_update 经 SessionHooks.Update 送达，可用于确认审批已被 Kiro 处理，但审批
// 状态不依赖它：回复写出即视为已处理。

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

var (
	// ErrApprovalNotPending 表示审批请求不存在或已不在待处理（需求 16.7）；适配器返回以 control_target_stale: 开头的错误。
	ErrApprovalNotPending = errors.New("审批请求不存在或已经处理")
	// ErrApprovalOptionInvalid 表示所选动作不是该审批请求提供的 Permission_Option（需求 16.7）。
	ErrApprovalOptionInvalid = errors.New("审批动作不是该审批请求提供的选项")
)

// Approval 是一个待处理的 Approval_Request（需求 16.1–16.3）。
type Approval struct {
	// ApprovalRequest 是 Kiro CLI 的原始请求：RequestID（即 approval_request_id，唯一）、SessionID、ToolCall
	// （其 Title 是命令文本）、Options（审批动作只能来自这里，需求 16.2）、ToolID 与 Command。
	ApprovalRequest
	// RunID 是所属 Turn 的 Run_ID；请求到达时会话没有插件发起的 Active_Turn 时为空。
	RunID string
	// ToolTitle 与 ToolKind 取自按 toolCallId 关联到的 tool_call 更新（agent 写的说明与工具种类，需求 5.8）；
	// 还没有收到该工具调用时为空。
	ToolTitle string
	ToolKind  string
	// ReceivedAt 是收到请求的时间。
	ReceivedAt time.Time
}

// ApprovalSettleReason 说明审批为什么离开待处理列表。
type ApprovalSettleReason string

const (
	// SettleResolved：ResolveApproval 以用户选择的选项回复（需求 16.4）。
	SettleResolved ApprovalSettleReason = "resolved"
	// SettleInterrupted：Interrupt 以 cancelled 回复（需求 15.1）。
	SettleInterrupted ApprovalSettleReason = "interrupted"
	// SettleTurnEnded：Turn 结束时仍待处理，以 cancelled 回复（需求 16.9）。
	SettleTurnEnded ApprovalSettleReason = "turn_ended"
	// SettleSessionClosed：会话关闭时仍待处理（例如没有所属 Turn 的审批），以 cancelled 回复。
	SettleSessionClosed ApprovalSettleReason = "session_closed"
	// SettleManagerClosed：Close（adapter.close）时以 cancelled 回复。
	SettleManagerClosed ApprovalSettleReason = "manager_closed"
	// SettleProcessExited：Kiro_ACP_Process 已退出，连接关闭，无法再回复。
	SettleProcessExited ApprovalSettleReason = "process_exited"
)

// ApprovalSettlement 是交给 SessionHooks.ApprovalSettled 的审批收敛结果，适配器据此推送 approval.resolve 并从
// Detail_Snapshot 中移除该审批（需求 16.4、16.9）。
type ApprovalSettlement struct {
	Approval
	// Outcome 是回复的 outcome：selected 加 optionId，或 cancelled（进程退出时没有写出）。
	Outcome PermissionOutcome
	Reason  ApprovalSettleReason
	// Err 是回复写出失败的错误；审批仍视为已处理。进程退出时为 nil。
	Err error
}

// sessApproval 是待处理的审批。
type sessApproval struct {
	req        ApprovalRequest
	s          *sessState
	turn       *Turn // 所属 Turn；没有时为 nil
	receivedAt time.Time
}

// onPermissionRequest 是 Client.OnPermissionRequest 的回调，在连接的读取 goroutine 中执行：登记审批，按
// toolCallId 关联到 Active_Turn 的工具调用，并排入 ApprovalRequested。SessionManager 关闭之后到达的请求立即以
// cancelled 回复（在回调中调用 RespondPermission 是安全的，回复在后台写出）。
func (m *SessionManager) onPermissionRequest(req ApprovalRequest) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		_ = m.client.RespondPermission(context.Background(), req.RequestID, CancelledOutcome())
		return
	}
	s := m.stateLocked(req.SessionID)
	a := &sessApproval{req: req, s: s, turn: s.active, receivedAt: m.now()}
	if t := a.turn; t != nil && req.ToolCall.ToolCallID != "" {
		tc := t.toolLocked(req.ToolCall.ToolCallID)
		tc.Command = req.Command
		if tc.Command == "" {
			tc.Command = req.ToolCall.Title
		}
		if tc.Kind == "" {
			tc.Kind = req.ToolCall.Kind
		}
		if tc.Status == "" {
			tc.Status = req.ToolCall.Status
		}
		tc.ApprovalRequestID = req.RequestID
	}
	s.approvals = append(s.approvals, a)
	m.approvals[req.RequestID] = a
	snap := m.approvalLocked(a)
	m.enqueueLocked(s, func(h SessionHooks) {
		if h.ApprovalRequested != nil {
			h.ApprovalRequested(snap)
		}
	})
	m.mu.Unlock()
}

// ResolveApproval 以 optionID 回复待处理的审批（需求 16.4、16.5）：requestID 不在待处理时返回 ErrApprovalNotPending，
// optionID 不是该请求提供的选项时返回 ErrApprovalOptionInvalid，两者都不回复 Kiro CLI（需求 16.7）。回复前审批即
// 移出待处理列表，因此每个审批只回复一次；回复写出失败时同样视为已处理并返回错误。成功或失败都会调用一次
// ApprovalSettled（Reason 为 resolved）。补充说明（Input）与 _session/steer 由适配器处理（需求 16.6、16.10）。
// 不获取发送锁。
func (m *SessionManager) ResolveApproval(ctx context.Context, requestID, optionID string) error {
	m.mu.Lock()
	a := m.approvals[requestID]
	if a == nil {
		m.mu.Unlock()
		return ErrApprovalNotPending
	}
	if !hasOption(a.req.Options, optionID) {
		m.mu.Unlock()
		return ErrApprovalOptionInvalid
	}
	m.removeApprovalLocked(a)
	snap := m.approvalLocked(a)
	m.mu.Unlock()

	outcome := SelectedOutcome(optionID)
	err := m.client.RespondPermission(ctx, requestID, outcome)
	m.settleQueued(a.s, []ApprovalSettlement{{Approval: snap, Outcome: outcome, Reason: SettleResolved, Err: err}})
	return err
}

// PendingApprovals 返回会话待处理的审批，按到达顺序（供 Detail_Snapshot 使用，需求 16.3）。
func (m *SessionManager) PendingApprovals(sessionID string) []Approval {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sessions[sessionID]
	if s == nil {
		return nil
	}
	out := make([]Approval, 0, len(s.approvals))
	for _, a := range s.approvals {
		out = append(out, m.approvalLocked(a))
	}
	return out
}

// PendingApproval 按 RequestID（approval_request_id）返回待处理的审批。
func (m *SessionManager) PendingApproval(requestID string) (Approval, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a := m.approvals[requestID]
	if a == nil {
		return Approval{}, false
	}
	return m.approvalLocked(a), true
}

// approvalLocked 返回审批的快照；工具标题与种类按 toolCallId 取自所属 Turn 此刻的工具调用状态。
func (m *SessionManager) approvalLocked(a *sessApproval) Approval {
	req := a.req
	req.Options = slices.Clone(a.req.Options)
	out := Approval{ApprovalRequest: req, ReceivedAt: a.receivedAt}
	if t := a.turn; t != nil {
		out.RunID = t.runID
		if tc := t.toolIndex[req.ToolCall.ToolCallID]; tc != nil {
			out.ToolTitle, out.ToolKind = tc.Title, tc.Kind
		}
	}
	return out
}

func (m *SessionManager) removeApprovalLocked(a *sessApproval) {
	delete(m.approvals, a.req.RequestID)
	if i := slices.Index(a.s.approvals, a); i >= 0 {
		a.s.approvals = slices.Delete(a.s.approvals, i, i+1)
	}
}

// takeApprovalsLocked 把会话中满足 keep 的待处理审批（keep 为 nil 时全部）移出待处理列表，返回它们的快照。
func (m *SessionManager) takeApprovalsLocked(s *sessState, keep func(*sessApproval) bool) []Approval {
	var out []Approval
	rest := s.approvals[:0]
	for _, a := range s.approvals {
		if keep != nil && !keep(a) {
			rest = append(rest, a)
			continue
		}
		out = append(out, m.approvalLocked(a))
		delete(m.approvals, a.req.RequestID)
	}
	clear(s.approvals[len(rest):])
	s.approvals = rest
	return out
}

// replyCancelled 以 cancelled 回复 list 中的审批（按顺序），返回收敛结果；回复失败时记录中文日志。
func (m *SessionManager) replyCancelled(ctx context.Context, list []Approval, reason ApprovalSettleReason) []ApprovalSettlement {
	out := make([]ApprovalSettlement, 0, len(list))
	for _, a := range list {
		err := m.client.RespondPermission(ctx, a.RequestID, CancelledOutcome())
		if err != nil {
			m.log.Warn(msgSessApprovalReply, redact.String("request_id", a.RequestID), redact.Err(err))
		}
		out = append(out, ApprovalSettlement{Approval: a, Outcome: CancelledOutcome(), Reason: reason, Err: err})
	}
	return out
}

// settleQueued 把收敛结果排进会话的分发队列，依次调用 ApprovalSettled。
func (m *SessionManager) settleQueued(s *sessState, settled []ApprovalSettlement) {
	if len(settled) == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.settleQueuedLocked(s, settled)
}

func (m *SessionManager) settleQueuedLocked(s *sessState, settled []ApprovalSettlement) {
	m.enqueueLocked(s, func(h SessionHooks) {
		if h.ApprovalSettled == nil {
			return
		}
		for _, st := range settled {
			m.callHook("ApprovalSettled", func() { h.ApprovalSettled(st) })
		}
	})
}
