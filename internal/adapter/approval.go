package adapter

// 本文件实现工具审批：adapter.resolveApproval 与审批事件的推送（任务 22.1；设计 Approvals，D9、D10；需求 5.8、9.6、
// 16.1–16.10）。待处理审批的保存、按 toolCallId 关联工具调用、每个审批只回复一次，以及中断、Turn 结束、会话关闭、
// adapter.close 与进程退出时的 cancelled 收敛都由 SessionManager 完成（kiro/session_approval.go）；本组负责 Hub 一侧：
// resolveApproval 的校验、补充说明（Input）的处理与两种事件。
//
// 事件（经 publishSessionEvent 推送给该会话的订阅，payload 另有 sessionEvent 加入的 session_id 与 native_session）：
//
//   - approval.required，status 为 waiting_approval：收到 Approval_Request 时推送一次（SessionHooks.ApprovalRequested）。
//     payload 的 approval_request_id、title、description、actions 与 created_at 取自 approvalView，与 Detail_Snapshot 中的
//     approval 一致（动作只来自 Permission_Option：id 为 optionId，label 为 name）；另有 run_id 与含该审批和 run 状态的
//     detail_snapshot。
//   - approval.resolve：审批离开待处理列表时推送一次（SessionHooks.ApprovalSettled，每个审批恰好调用一次：用户回复、中断、
//     Turn 结束、会话关闭、adapter.close 或进程退出），resolveApproval 自己不另推。payload 有 approval_request_id、outcome
//     （selected 或 cancelled）、reason（kiro.ApprovalSettleReason）、选中时的 action_id 与 action_label、message（同
//     summary）、updated_at、run_id 与已移除该审批的 detail_snapshot。Turn 结束时仍待处理的审批在终态事件之后才收敛；终态
//     事件的 detail_snapshot 已不计这些审批（detail.go 的 detailSnapshotAfterTurn，D14），与这条事件的 detail_snapshot 一致，
//     Hub 以哪一条最后写入缓存都不会留下已收敛的审批。两者的标题也相同：Turn 期间 Kiro 给出的新标题已写入会话记录缓存
//     （events.go 的 eventsRememberTitle），这条事件不会把 Hub 缓存详情的标题改回旧值。
//
// approval.resolve 的 status：所属 Turn 仍是该会话的 Active_Turn 时为 running，否则为 completed。Hub 0.1.24 转发自己发起的
// 运行时（Router.handleNativeEvent），把 status 为 completed 的非终态事件转成“已完成”的任务事件，Turn 仍在进行时因此用
// running（与 Hub 在 resolveApproval 成功后自己写入的 approval.resolve 相同）。它从不为 waiting_approval：Hub 会把这种
// status 的事件当作新的审批请求。
//
// 两种事件在回复不为空时都带 payload.text（截至此刻的回复摘要，不含思考，与 events.go 的进度事件相同）：Hub 把 text（没有时
// 取 summary）当作这次运行中助手消息的文本，审批事件因此不会替换已经显示的回复。
//
// 补充说明（Input，去除首尾空白后非空才处理）：Extension_Method_List 含 _session/steer 时先 steer 投递再回复（需求 16.6）；
// steer 失败时不回复审批并返回错误，审批保持待处理，用户可以重试（补充说明可能是放行的前提，不能在它没有送达时放行）。
// 未公布 steer（Kiro CLI 3.7.0）时仍按所选动作回复、不发送 Input，记录中文日志“Kiro 不支持在任务进行中追加消息，补充说明
// 未发送，请在任务结束后再发送”，并把同一句话作为这次 approval.resolve 的 summary（需求 16.10，D10）：SDK 的
// ResolveApproval 只返回 error，Hub 也不读取响应载荷，说明只能放在事件里。日志与事件都不含 Input 原文。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

// 审批组的日志消息。
const (
	// msgApprovalInputDropped 是需求 16.10 规定的日志原文：未公布 _session/steer 时补充说明不发送。
	msgApprovalInputDropped redact.Message = "Kiro 不支持在任务进行中追加消息，补充说明未发送，请在任务结束后再发送"
	msgApprovalSteered      redact.Message = "审批的补充说明已投递给 Kiro"
	msgApprovalSteerFailed  redact.Message = "投递审批的补充说明失败，没有回复该审批"
	msgApprovalResolved     redact.Message = "已回复工具审批"
	msgApprovalReplyFailed  redact.Message = "回复工具审批失败"
)

// 错误消息中的操作名（mapError 的 what）。
const (
	approvalReplyWhat = "回复审批"
	approvalSteerWhat = "发送补充说明"
)

// 审批事件的 summary。
const (
	approvalSummaryRequiredPrefix = "Kiro 正在等待审批："
	approvalSubjectFallback       = "执行工具操作"
	// approvalSummarySelected 的参数是所选动作的标签（Permission_Option 的 name）。
	approvalSummarySelected      = "审批已处理：已选择“%s”"
	approvalSummarySteeredSuffix = "，补充说明已发送给 Kiro"
	approvalSummaryInputDropped  = string(msgApprovalInputDropped)
	approvalSummaryReplyFailed   = "审批结果未能发送给 Kiro CLI"
	approvalSummaryInterrupted   = "任务已中断，审批已取消"
	approvalSummaryTurnEnded     = "任务已结束，未处理的审批已取消"
	approvalSummarySessionClosed = "会话已关闭，未处理的审批已取消"
	approvalSummaryManagerClosed = "插件正在关闭，未处理的审批已取消"
	approvalSummaryProcessExited = "Kiro CLI 进程已退出，未处理的审批已取消"
	approvalSummaryCancelled     = "审批已取消"
)

// resolveApproval 自己判断的目标过期原因（staleTarget 的说明）。审批不存在或已处理、动作不是请求提供的选项时用
// mapError 映射 kiro.ErrApprovalNotPending 与 kiro.ErrApprovalOptionInvalid。
const (
	approvalErrInFlight        = "该审批正在处理中，请勿重复提交"
	approvalErrSessionMismatch = "该审批不属于当前会话，请刷新会话详情"
)

// 审批事件 payload 中本组的键（Hub 0.1.24 的 approvalFromPluginEvent 与 approvalResolutionPayloadFromEvent 读取其中的
// title、description、actions、created_at、action_id、action_label、message 与 updated_at；outcome 与 reason 供排查）。
const (
	approvalPayloadTitle       = "title"
	approvalPayloadDescription = "description"
	approvalPayloadActions     = "actions"
	approvalPayloadCreatedAt   = "created_at"
	approvalPayloadOutcome     = "outcome"
	approvalPayloadReason      = "reason"
	approvalPayloadActionID    = "action_id"
	approvalPayloadActionLabel = "action_label"
	approvalPayloadMessage     = "message"
	approvalPayloadUpdatedAt   = "updated_at"
)

const (
	// approvalSubjectRunes 是 approval.required 的 summary 中工具说明的字符上限。
	approvalSubjectRunes = 200
	// approvalInputTTL 是补充说明处理结果的最长保留时间，见 approvalInputNote。
	approvalInputTTL = 10 * time.Minute
)

// approvalInput 是一次 resolveApproval 对补充说明（Input）的处理结果，由 approval.resolve 的 summary 说明。
type approvalInput int

const (
	approvalInputNone    approvalInput = iota // 没有补充说明
	approvalInputSteered                      // 已经 _session/steer 投递
	approvalInputDropped                      // 未公布 _session/steer，没有发送
)

// approvalState 是审批组的状态：正在处理的 resolveApproval（同一审批同一时刻至多一个，避免重复 steer），以及
// resolveApproval 记下、等 approval.resolve 取走的补充说明处理结果。两者的键都是 approval_request_id。
type approvalState struct {
	mu       sync.Mutex
	inflight map[string]bool
	inputs   map[string]approvalInputNote
}

// approvalInputNote 是记下的补充说明处理结果。approval.resolve 推送时取走；stored 只用来回收没有被取走的记录（例如钩子被
// 替换），超过 approvalInputTTL 的在下一次记录时清理。
type approvalInputNote struct {
	input  approvalInput
	stored time.Time
}

func newApprovalState() *approvalState {
	return &approvalState{inflight: map[string]bool{}, inputs: map[string]approvalInputNote{}}
}

// ResolveApproval 实现 adapter.resolveApproval（需求 16.4–16.8、16.10）：ActionID 等于待处理审批的某个 optionId 时经
// a.sm.ResolveApproval 以 {"outcome":{"outcome":"selected","optionId":<所选>}} 回复，allow_always 与 reject_always 同样只
// 回复 outcome，不附 consent 元数据（D9，由 kiro.ACPClient.RespondPermission 保证）。补充说明的处理见文件开头。
//
// 审批不存在或已不在待处理、ActionID 不是该审批的选项、Session 指向另一个会话，或同一审批的另一次 resolveApproval 仍在
// 处理时，返回以 control_target_stale: 开头的错误，不回复 Kiro CLI（需求 16.7）。approval.resolve 由 handleApprovalSettled
// 推送，这里不另外推送。不获取会话的发送锁；只有 steer 与审批回复两次 ACP 写出，都受 ctx 约束。
func (a *Adapter) ResolveApproval(ctx context.Context, req pluginbridge.ApprovalResolutionRequest) error {
	requestID := strings.TrimSpace(req.ApprovalRequestID)
	actionID := strings.TrimSpace(req.ActionID)
	ap, ok := a.sm.PendingApproval(requestID)
	if requestID == "" || !ok {
		return a.mapError(kiro.ErrApprovalNotPending, "")
	}
	if sid := sessionIDOf(req.Session); sid != "" && sid != ap.SessionID {
		return staleTarget(approvalErrSessionMismatch)
	}
	option, ok := approvalOption(ap, actionID)
	if !ok {
		return a.mapError(kiro.ErrApprovalOptionInvalid, "")
	}
	if !a.approvalBegin(requestID) {
		return staleTarget(approvalErrInFlight)
	}
	defer a.approvalEnd(requestID)

	fields := []redact.Field{
		redact.String("session_id", ap.SessionID),
		redact.String("approval_request_id", requestID),
		redact.String("option_id", option.OptionID),
		redact.String("option_kind", option.Kind),
	}
	input := approvalInputNone
	if text := strings.TrimSpace(req.Input); text != "" {
		if a.advertises(kiro.MethodSessionSteer) {
			if err := a.client.Steer(ctx, ap.SessionID, text); err != nil {
				a.log.Warn(msgApprovalSteerFailed, append(fields, errField(err))...)
				return a.mapError(err, approvalSteerWhat)
			}
			a.log.Info(msgApprovalSteered, fields...)
			input = approvalInputSteered
		} else {
			a.log.Warn(msgApprovalInputDropped, append(fields, redact.Int("input_runes", utf8.RuneCountInString(text)))...)
			input = approvalInputDropped
		}
	}

	// 先记下补充说明的处理结果再回复：回复写出之后 approval.resolve 随时可能在会话的分发 goroutine 中构造。
	a.approvalPutInput(requestID, input)
	if err := a.sm.ResolveApproval(ctx, requestID, actionID); err != nil {
		if errors.Is(err, kiro.ErrApprovalNotPending) || errors.Is(err, kiro.ErrApprovalOptionInvalid) {
			// 审批在校验之后被中断或 Turn 结束收敛了：不会再有 reason 为 resolved 的 approval.resolve 来取走记录。
			a.approvalDropInput(requestID)
		} else {
			a.log.Warn(msgApprovalReplyFailed, append(fields, errField(err))...)
		}
		return a.mapError(err, approvalReplyWhat)
	}
	a.log.Info(msgApprovalResolved, fields...)
	return nil
}

// ---- SessionManager 钩子的处理函数（New 接线，在会话的分发 goroutine 中调用，必须很快返回）----

// handleApprovalRequested 处理 SessionHooks.ApprovalRequested（需求 16.1–16.3）：推送 approvalRequiredEvent 构造的
// approval.required。只读内存，不发 ACP 请求。
func (a *Adapter) handleApprovalRequested(ap kiro.Approval) {
	a.publishSessionEvent(ap.SessionID, a.approvalRequiredEvent(ap))
}

// handleApprovalSettled 处理 SessionHooks.ApprovalSettled（需求 16.4、16.8、16.9）：推送 approvalSettledEvent 构造的
// approval.resolve。Turn 结束时 SessionManager 先以 cancelled 回复仍待处理的审批、调用本函数，之后才释放计数（需求 9.6）。
// 只读内存，不发 ACP 请求。
func (a *Adapter) handleApprovalSettled(st kiro.ApprovalSettlement) {
	a.publishSessionEvent(st.SessionID, a.approvalSettledEvent(st))
}

// ---- 事件构造 ----

// approvalRequiredEvent 构造审批 ap 的 approval.required（status 为 waiting_approval，payload 见文件开头）。summary 为
// “Kiro 正在等待审批：<工具说明>”。detail_snapshot 取构造时刻的状态：审批仍待处理时其中的 approval 是最早到达的待处理
// 审批，status 为 waiting_approval；审批在钩子调用之前就被收敛时（例如紧接着的中断）照常构造，快照反映此刻的状态，随后的
// approval.resolve 收尾。
func (a *Adapter) approvalRequiredEvent(ap kiro.Approval) pluginbridge.PluginEvent {
	view := approvalView(ap)
	extra := map[string]any{
		payloadApprovalRequestID:   ap.RequestID,
		approvalPayloadTitle:       view["title"],
		approvalPayloadDescription: view["description"],
		approvalPayloadActions:     view["actions"],
		approvalPayloadCreatedAt:   view["created_at"],
		payloadDetailSnapshot:      a.detailSnapshot(ap.SessionID),
	}
	a.approvalRunExtra(extra, ap.RunID)
	return a.sessionEvent(ap.SessionID, eventApprovalRequired, statusWaitingApproval,
		approvalSummaryRequiredPrefix+approvalSubject(ap), extra)
}

// approvalSettledEvent 构造收敛结果 st 的 approval.resolve（payload 与 status 见文件开头）。reason 为 resolved 时取走
// ResolveApproval 为该审批记下的补充说明处理结果，写进 summary（approvalResolveSummary）；因此每个收敛结果只应构造一次。
func (a *Adapter) approvalSettledEvent(st kiro.ApprovalSettlement) pluginbridge.PluginEvent {
	input := approvalInputNone
	if st.Reason == kiro.SettleResolved {
		input = a.approvalTakeInput(st.RequestID)
	}
	summary := approvalResolveSummary(st, input)
	extra := map[string]any{
		payloadApprovalRequestID: st.RequestID,
		approvalPayloadOutcome:   st.Outcome.Outcome,
		approvalPayloadReason:    string(st.Reason),
		approvalPayloadMessage:   summary,
		approvalPayloadUpdatedAt: a.now().UnixMilli(),
		payloadDetailSnapshot:    a.detailSnapshot(st.SessionID),
	}
	if st.Outcome.Outcome == kiro.OutcomeSelected && st.Outcome.OptionID != "" {
		extra[approvalPayloadActionID] = st.Outcome.OptionID
		extra[approvalPayloadActionLabel] = approvalOptionLabel(st.Approval, st.Outcome.OptionID)
	}
	a.approvalRunExtra(extra, st.RunID)
	return a.sessionEvent(st.SessionID, eventApprovalResolve, a.approvalResolveStatus(st), summary, extra)
}

// approvalRunExtra 在 runID 非空时向 extra 加入 run_id，以及该 Turn 不为空的回复摘要 text（与进度事件同一规则：
// eventsReplySummary）。
func (a *Adapter) approvalRunExtra(extra map[string]any, runID string) {
	if runID == "" {
		return
	}
	extra[payloadRunID] = runID
	if t, ok := a.sm.Turn(runID); ok {
		if text := eventsReplySummary(t.Snapshot().Reply); text != "" {
			extra[payloadText] = text
		}
	}
}

// approvalResolveStatus 返回 approval.resolve 的 status：审批所属的 Turn（没有所属 Turn 时为该会话任意的 Active_Turn）仍在
// 进行时为 running，否则为 completed。
func (a *Adapter) approvalResolveStatus(st kiro.ApprovalSettlement) string {
	if t, ok := a.sm.ActiveTurn(st.SessionID); ok && (st.RunID == "" || t.RunID() == st.RunID) {
		return statusRunning
	}
	return statusCompleted
}

// approvalResolveSummary 返回 approval.resolve 的 summary：用户的选择（“审批已处理：已选择“<标签>””，补充说明已投递时
// 另加说明）、未公布 steer 时需求 16.10 规定的说明、回复写出失败的提示，或按收敛原因说明审批为何被取消。
func approvalResolveSummary(st kiro.ApprovalSettlement, input approvalInput) string {
	switch st.Reason {
	case kiro.SettleResolved:
		switch {
		case st.Err != nil:
			return approvalSummaryReplyFailed
		case input == approvalInputDropped:
			return approvalSummaryInputDropped
		}
		summary := fmt.Sprintf(approvalSummarySelected, approvalOptionLabel(st.Approval, st.Outcome.OptionID))
		if input == approvalInputSteered {
			summary += approvalSummarySteeredSuffix
		}
		return summary
	case kiro.SettleInterrupted:
		return approvalSummaryInterrupted
	case kiro.SettleTurnEnded:
		return approvalSummaryTurnEnded
	case kiro.SettleSessionClosed:
		return approvalSummarySessionClosed
	case kiro.SettleManagerClosed:
		return approvalSummaryManagerClosed
	case kiro.SettleProcessExited:
		return approvalSummaryProcessExited
	}
	return approvalSummaryCancelled
}

// ---- 辅助 ----

// approvalOption 返回审批 ap 中 optionId 为 optionID 的 Permission_Option；optionID 为空或不是请求提供的选项时 ok 为 false。
func approvalOption(ap kiro.Approval, optionID string) (kiro.PermissionOption, bool) {
	if optionID == "" {
		return kiro.PermissionOption{}, false
	}
	for _, o := range ap.Options {
		if o.OptionID == optionID {
			return o, true
		}
	}
	return kiro.PermissionOption{}, false
}

// approvalOptionLabel 返回选项的标签，规则与 approvalView 的动作相同：name，为空时用 optionId。
func approvalOptionLabel(ap kiro.Approval, optionID string) string {
	if o, ok := approvalOption(ap, optionID); ok {
		if label := strings.TrimSpace(o.Name); label != "" {
			return label
		}
	}
	return optionID
}

// approvalSubject 返回审批针对的操作：按 toolCallId 关联到的、agent 写的工具说明，没有时依次取命令文本与 toolCall.title，
// 都没有时为“执行工具操作”。与工具步骤事件的标题一样经 eventsOneLine 处理：空白折叠为单个空格，至多 approvalSubjectRunes
// 个字符，只扫描开头一段，很长的命令（例如写文件的 heredoc）也不必整段遍历。
func approvalSubject(ap kiro.Approval) string {
	for _, s := range []string{ap.ToolTitle, ap.Command, ap.ToolCall.Title} {
		if one := eventsOneLine(s, approvalSubjectRunes); one != "" {
			return one
		}
	}
	return approvalSubjectFallback
}

// approvalBegin 登记对 requestID 的一次 resolveApproval；同一审批已有一次在处理时返回 false。
func (a *Adapter) approvalBegin(requestID string) bool {
	st := a.approvals
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.inflight[requestID] {
		return false
	}
	st.inflight[requestID] = true
	return true
}

// approvalEnd 撤销 approvalBegin 的登记。
func (a *Adapter) approvalEnd(requestID string) {
	st := a.approvals
	st.mu.Lock()
	defer st.mu.Unlock()
	delete(st.inflight, requestID)
}

// approvalPutInput 记下 requestID 的补充说明处理结果（approvalInputNone 时不记），并清理超过 approvalInputTTL 的记录。
func (a *Adapter) approvalPutInput(requestID string, input approvalInput) {
	if input == approvalInputNone {
		return
	}
	now := a.now()
	st := a.approvals
	st.mu.Lock()
	defer st.mu.Unlock()
	for id, n := range st.inputs {
		if now.Sub(n.stored) > approvalInputTTL {
			delete(st.inputs, id)
		}
	}
	st.inputs[requestID] = approvalInputNote{input: input, stored: now}
}

// approvalTakeInput 取走 requestID 的补充说明处理结果；没有记录时返回 approvalInputNone。
func (a *Adapter) approvalTakeInput(requestID string) approvalInput {
	st := a.approvals
	st.mu.Lock()
	defer st.mu.Unlock()
	n, ok := st.inputs[requestID]
	if !ok {
		return approvalInputNone
	}
	delete(st.inputs, requestID)
	return n.input
}

// approvalDropInput 删除 requestID 的补充说明处理结果。
func (a *Adapter) approvalDropInput(requestID string) {
	st := a.approvals
	st.mu.Lock()
	defer st.mu.Unlock()
	delete(st.inputs, requestID)
}
