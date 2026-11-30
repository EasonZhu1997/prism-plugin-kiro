package kiro

// 本文件实现插件发起的 Turn（设计 Session, Turn and Option State）：每个会话至多一个 Active_Turn 与 Run_ID 的
// 分配、Prompt_Acknowledgement、Turn 结束的判定与收尾顺序、终态记录的保留与中断。
//
// Prompt_Acknowledgement 由 PromptHandle.Acked 给出（client.go）：写出 prompt 之后同一 sessionId 上第一条表明受理
// 的更新（SessionUpdate.AcknowledgesPrompt），或 prompt 的成功响应。session/load 返回后尾随到达的
// config_option_update、available_commands_update 与 context_usage 不算（需求 10.2）。
//
// Turn 只在 session/prompt 的响应或错误到达时结束（需求 14.2）：session_info_update（包括 turn_end 与
// turn_completion）只是进度。收尾在该会话的分发 goroutine 中依次进行（设计 Session Lease Release）：
// SessionHooks.TurnEnded（终态事件，与 waitForRun 的返回值相同）→ 以 cancelled 回复该 Turn 仍待处理的审批并调用
// ApprovalSettled → 释放该 Turn 的使用计数（计数归零即 session/close）→ 关闭 Turn.Done。

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

// TurnStatus 是 Turn 的终态。
type TurnStatus string

const (
	// TurnCompleted：stopReason 为 end_turn（需求 14.3）。
	TurnCompleted TurnStatus = "completed"
	// TurnInterrupted：stopReason 为 cancelled（需求 14.4）。
	TurnInterrupted TurnStatus = "interrupted"
	// TurnFailed：stopReason 为 refusal、max_tokens、max_turn_requests 或其他值，session/prompt 返回错误，或
	// Kiro_ACP_Process 意外退出（需求 4.8、14.5、14.6、14.12）。
	TurnFailed TurnStatus = "failed"
)

// 失败原因的中文说明（TurnRecord.Reason）。
const (
	sessReasonProcessExited   = "Kiro CLI 进程意外退出，任务已中断"
	sessReasonRefusal         = "Kiro 拒绝执行这次请求"
	sessReasonMaxTokens       = "Kiro 的回复达到长度上限，任务已停止"
	sessReasonMaxTurnRequests = "Kiro 在这次任务中的请求次数达到上限，任务已停止"
	// sessReasonRunes 是原样带入原因的 Kiro 错误文本的字符上限。
	sessReasonRunes = 500
)

// TurnRecord 是 Turn 的终态记录，Turn 结束后保留 TurnRetention（默认 30 分钟，需求 14.8）。适配器的终态映射
// （任务 19.1）据此生成 run.completed、run.interrupted 或 run.failed。
type TurnRecord struct {
	RunID     string
	SessionID string
	Status    TurnStatus
	// StopReason 是成功响应的 stopReason；以错误结束时为空。
	StopReason string
	// Err 是已分类的错误（*SessionHeldElsewhereError、*UsageLimitReachedError、*AuthRequiredError、包装了
	// ErrConnClosed 的错误或 *ACPError 等）；成功响应时为 nil。ErrorKind 是它的分类。
	Err       error
	ErrorKind ErrorKind
	// ProcessExited 为 true 表示 Kiro_ACP_Process 意外退出（错误包装了 ErrConnClosed，需求 4.8）。
	ProcessExited bool
	// Reason 是 Status 为 failed 时的中文原因，已脱敏：额度用尽、需要认证与会话占用用 acperror.go 的固定提示，进程
	// 退出为“Kiro CLI 进程意外退出，任务已中断”，其他错误附脱敏后的原始说明；其他状态为空。
	Reason string
	// Reply 是最终的回复正文：agent_message_chunk 的文本，不含思考（需求 13.3、14.3）。
	Reply string
	// Acked 报告结束之前是否已收到 Prompt_Acknowledgement。
	Acked bool
	// Refused 为 true 表示 prompt 在受理之前以错误结束，而 Prompt 当时仍在等待受理：错误已作为 Prompt 的返回值交给
	// 调用方（例如 session_in_use，需求 9.4、10.5），不调用 SessionHooks.TurnEnded。
	Refused   bool
	StartedAt time.Time
	EndedAt   time.Time
}

// ToolCallState 是按 toolCallId 合并的一次工具调用（需求 5.8、13.2）：tool_call 给出 agent 写的标题与种类，
// tool_call_update 更新状态与输出，Approval_Request 给出命令文本。
type ToolCallState struct {
	ToolCallID string
	// Title 是 tool_call（或之后带 title 的 tool_call_update）中 agent 写的说明。
	Title string
	// Kind 是工具种类，例如 execute。
	Kind string
	// Status 是 pending、in_progress、completed 或 failed。
	Status string
	// Command 是关联的审批请求中的命令文本（_meta.kiro.command，没有时为 toolCall.title）；没有审批时为空。
	Command string
	// FailureReason 是失败的 tool_call_update 的 _meta.kiro.failureReason：cancelled、denied 或 error。
	FailureReason string
	// Content 是最近一次带输出的更新中的 content。
	Content []ToolCallContent
	// ApprovalRequestID 是最近一个关联到该工具调用的审批请求。
	ApprovalRequestID string
}

func (tc *ToolCallState) merge(u SessionUpdate) {
	if u.Title != "" {
		tc.Title = u.Title
	}
	if u.Kind != "" {
		tc.Kind = u.Kind
	}
	if u.Status != "" {
		tc.Status = u.Status
	}
	if len(u.ToolContent) > 0 {
		tc.Content = slices.Clone(u.ToolContent)
	}
	if r := u.Meta.Kiro.FailureReason; r != "" {
		tc.FailureReason = r
	}
}

func (tc *ToolCallState) clone() ToolCallState {
	c := *tc
	c.Content = slices.Clone(tc.Content)
	return c
}

// TurnSnapshot 是 Turn 此刻的可见状态，供详情与历史流的实时部分使用（任务 25.1、26.1）。
type TurnSnapshot struct {
	RunID     string
	SessionID string
	StartedAt time.Time
	// Prompt 是发出的内容块，图片已删去 base64 数据（需求 11.7）。Kiro 不回显用户消息，历史流的实时 Turn 以它为
	// 用户消息。
	Prompt []ContentBlock
	// UserMessageID 取自 user_message_id_assigned，KiroTurnID 取自 turn_start 的 turnId；还没有收到时为空。
	UserMessageID string
	KiroTurnID    string
	// KiroStartedAt 是 turn_start 的 timestamp，即 Kiro 记录的 Turn 开始时间（与之后回放中的相同，历史流的 OrderKey
	// 取它）；还没有收到、只有 Synthetic_Closure 或无法解析时为零值。StartedAt 则是插件登记 Turn 的本地时间。
	//
	// UserMessageID、KiroTurnID 与 KiroStartedAt 都在读取 goroutine 中随更新同步记下，与回复和工具调用的合并同序：
	// 快照中出现某条更新的内容时，它之前的更新也都已记下，不取决于 SessionHooks 分发的先后。
	KiroStartedAt time.Time
	// Reply 是截至此刻的回复正文（不含思考）。
	Reply string
	// Tools 是按首次出现顺序排列的工具调用。
	Tools []ToolCallState
	Acked bool
	// Ended 为 true 时 Record 有效。
	Ended  bool
	Record TurnRecord
}

// Turn 是插件发起的一次 session/prompt（需求 10、14）。从 Prompt 登记它（会话空闲时在排队等待发送锁之前，否则在取得
// 发送锁之后）到 prompt 的响应或错误到达之前，它是该会话的 Active_Turn：prompt 写出之前（排队、加载会话或正在写出）
// 收到的中断记为待取消，写出之后立即补发 session/cancel；prompt 没能写出时撤销它，不留终态记录。开始写出 prompt 时才记为
// 该会话最近一次 Turn、可以按 Run_ID 查到，结束后在保留期内仍可查到。
type Turn struct {
	m         *SessionManager
	s         *sessState
	runID     string
	sessionID string
	startedAt time.Time
	prompt    []ContentBlock

	acked    chan struct{} // Prompt_Acknowledgement
	finished chan struct{} // prompt 的响应或错误已到达，record 已写入
	done     chan struct{} // 收尾完成

	// 以下字段由 SessionManager.mu 保护。
	epoch         uint64       // 写出 prompt 时的进程代数（commitTurnLocked 记下）
	handle        PromptHandle // prompt 写出之后才有
	ackWaiting    bool         // Prompt 仍在等待受理
	cancelPending bool         // 写出 prompt 之前（排队、加载或正在写出）收到中断：写出之后补发 session/cancel
	ackedFlag     bool
	ended         bool
	record        TurnRecord
	reply         strings.Builder
	tools         []*ToolCallState
	toolIndex     map[string]*ToolCallState
	userMessageID string
	kiroTurnID    string
	kiroStartedAt time.Time // turn_start 的 timestamp（见 TurnSnapshot.KiroStartedAt）
	prevLatest    *Turn     // 写出失败时恢复的“最近一次 Turn”
}

// isPromptEntry 报告正文条目是否是本 Turn 的 prompt（见 TranscriptEntry.Prompt）。在途的回放会插到 prompt 之前，
// 因此按标识而不是按位置查找。
func (t *Turn) isPromptEntry(e *TranscriptEntry) bool { return e.Prompt && e.RunID == t.runID }

// RunID 返回 Run_ID（经 SendReceipt.NativeMessageID 返回给 Hub）。
func (t *Turn) RunID() string { return t.runID }

// SessionID 返回 Turn 所属的会话。
func (t *Turn) SessionID() string { return t.sessionID }

// StartedAt 返回登记 Turn 的时间。
func (t *Turn) StartedAt() time.Time { return t.startedAt }

// Acked 在收到 Prompt_Acknowledgement 时关闭；prompt 在受理之前以错误结束时不会关闭。
func (t *Turn) Acked() <-chan struct{} { return t.acked }

// IsAcked 报告是否已收到 Prompt_Acknowledgement。
func (t *Turn) IsAcked() bool { return sessChanClosed(t.acked) }

// Done 在收尾完成后关闭：终态已交给 TurnEnded、仍待处理的审批已以 cancelled 收敛、计数已释放（计数归零时
// session/close 已返回）。
func (t *Turn) Done() <-chan struct{} { return t.done }

// Record 返回终态记录；prompt 的响应或错误到达之前 ok 为 false。
func (t *Turn) Record() (TurnRecord, bool) {
	t.m.mu.Lock()
	defer t.m.mu.Unlock()
	return t.record, t.ended
}

// Wait 等待收尾完成（Done）并返回终态记录；ctx 先结束时返回 ctx 的错误，Turn 不受影响（需求 14.11）。
func (t *Turn) Wait(ctx context.Context) (TurnRecord, error) {
	select {
	case <-t.done:
		rec, _ := t.Record()
		return rec, nil
	case <-ctx.Done():
		return TurnRecord{}, fmt.Errorf("等待 Turn 结束时 context 已结束：%w", ctx.Err())
	}
}

// Snapshot 返回 Turn 此刻的可见状态。
func (t *Turn) Snapshot() TurnSnapshot {
	m := t.m
	m.mu.Lock()
	defer m.mu.Unlock()
	snap := TurnSnapshot{
		RunID:         t.runID,
		SessionID:     t.sessionID,
		StartedAt:     t.startedAt,
		Prompt:        slices.Clone(t.prompt),
		UserMessageID: t.userMessageID,
		KiroTurnID:    t.kiroTurnID,
		KiroStartedAt: t.kiroStartedAt,
		Reply:         t.reply.String(),
		Acked:         t.ackedFlag,
		Ended:         t.ended,
		Record:        t.record,
	}
	for _, tc := range t.tools {
		snap.Tools = append(snap.Tools, tc.clone())
	}
	return snap
}

// toolLocked 返回 toolCallID 的工具调用状态，没有时按首次出现的顺序新建。
func (t *Turn) toolLocked(toolCallID string) *ToolCallState {
	tc := t.toolIndex[toolCallID]
	if tc == nil {
		tc = &ToolCallState{ToolCallID: toolCallID}
		t.toolIndex[toolCallID] = tc
		t.tools = append(t.tools, tc)
	}
	return tc
}

// applyLocked 把一条属于本 Turn 的实时更新并入 Turn 的状态，返回合并后的工具调用（只对工具调用更新）。
func (t *Turn) applyLocked(s *sessState, u SessionUpdate) *ToolCallState {
	switch u.SessionUpdate {
	case UpdateAgentMessageChunk:
		if u.Content != nil && u.Content.Type == ContentTypeText {
			t.reply.WriteString(u.Content.Text)
		}
	case UpdateToolCall, UpdateToolCallUpdate:
		if u.ToolCallID == "" {
			return nil
		}
		tc := t.toolLocked(u.ToolCallID)
		tc.merge(u)
		c := tc.clone()
		return &c
	case UpdateSessionInfo:
		switch u.Meta.Kiro.Kind {
		case InfoUserMessageIDAssigned:
			if id := u.Meta.Kiro.UserMessageID; id != "" && t.userMessageID == "" {
				t.userMessageID = id
				t.tagPromptEntriesLocked(s, id)
			}
		case InfoTurnStart:
			if id := u.Meta.Kiro.TurnID; id != "" && t.kiroTurnID == "" {
				t.kiroTurnID = id
			}
			// 与历史流读取正文时的规则相同：取第一条可解析的 turn_start 时间，Synthetic_Closure 不算。
			if t.kiroStartedAt.IsZero() && !IsSyntheticClosure(u) {
				t.kiroStartedAt = sessParseTimestamp(u.Meta.Kiro.Timestamp)
			}
		}
	}
	return nil
}

// tagPromptEntriesLocked 给正文中本 Turn 的 prompt 条目补上 Kiro 分配的用户消息 ID。
func (t *Turn) tagPromptEntriesLocked(s *sessState, id string) {
	for i := range s.transcript {
		if e := &s.transcript[i]; t.isPromptEntry(e) {
			e.Update.Meta.Kiro.MessageID = id
		}
	}
}

// PromptParams 是 SessionManager.Prompt 的参数。
type PromptParams struct {
	SessionID string
	// Cwd 是该会话在 session/list 中记录的工作目录：会话未打开、需要加载时原样传给 session/load（需求 9.3）。
	Cwd string
	// Prompt 是 session/prompt 的内容块（text 与带 mimeType 的 base64 image，需求 11.1）。
	Prompt []ContentBlock
}

// Prompt 在会话上发起一个由插件发起的 Turn（需求 10.1–10.5、10.9）。
//
// 会话没有 Active_Turn 时立即登记 Turn 并分配 Run_ID：此后排队等待发送锁与加载会话期间，它就是该会话的 Active_Turn，
// Interrupt 可以记下待取消（需求 15.1）。然后在该会话的发送锁下依次：检查 Active_Turn（另一个 Turn 进行中时返回
// *SessionBusyError，不写出任何请求；开始时会话忙、取得发送锁时已空闲则在此登记）、确保会话已打开（未打开时以
// replayLimit 加载，并为 Turn 取得一个使用计数）、把 Turn 记为该会话最近一次 Turn、写出 session/prompt；写出之前已
// 收到中断时随即补发 session/cancel。写出之后立即释放发送锁，等待受理时不持锁（设计 Concurrency Model）。prompt
// 没能写出（等待发送锁或加载超时、加载失败、SessionManager 关闭、写出出错）时撤销 Turn，待取消随之作废。随后等待
// Prompt_Acknowledgement：
//   - 收到受理时返回 Turn（IsAcked 为 true）。
//   - ctx 先结束时返回尚未受理的 Turn（IsAcked 为 false），Turn 继续跟踪（需求 10.4）。
//   - prompt 在受理之前以错误结束时返回该错误（已分类，例如 *SessionHeldElsewhereError），Turn 记为 Refused；返回
//     之前收尾已完成，计数归零的会话已关闭（需求 9.4）。
//
// 加载未在 ctx 结束前完成时返回包装了 ErrLoadTimeout 的错误，不再为这次调用写出 prompt（需求 10.6）。Prompt 总在
// Turn 结束之前或结束时返回，从不等待 Turn 结束（需求 10.3）。
func (m *SessionManager) Prompt(ctx context.Context, p PromptParams) (*Turn, error) {
	if p.SessionID == "" {
		return nil, errEmptySessionID
	}
	if _, _, err := promptBlocks(p.Prompt); err != nil {
		return nil, err
	}
	s, queued, err := m.queueTurn(p)
	if err != nil {
		return nil, err
	}
	if err := m.lockSession(ctx, s); err != nil {
		m.withdrawTurn(queued)
		return nil, err
	}
	t, lease, err := m.startTurnLocked(ctx, s, p, queued)
	if err != nil {
		return nil, err
	}
	go m.awaitTurn(t, lease)
	return m.waitAck(ctx, t)
}

// queueTurn 在 Prompt 开始时（等待发送锁之前）取得会话的状态：会话没有 Active_Turn 时登记一个新的 Turn 并返回它，
// 否则返回 nil，取得发送锁之后再判断。SessionManager 已关闭时返回 ErrSessionManagerClosed。
func (m *SessionManager) queueTurn(p PromptParams) (*sessState, *Turn, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, nil, ErrSessionManagerClosed
	}
	s := m.stateLocked(p.SessionID)
	if s.active != nil {
		return s, nil, nil
	}
	return s, m.newTurnLocked(s, p.Prompt), nil
}

// startTurnLocked 在持有 s 的发送锁时确保 Turn 已登记（t 为 nil 时检查 Active_Turn 并登记）、确保会话已打开、把 Turn
// 记为最近一次 Turn 并写出 session/prompt；写出之前已收到中断时随即补发 session/cancel。返回之前总会释放发送锁（加载
// 超时时发送锁交给后台加载）；出错时撤销 Turn。
func (m *SessionManager) startTurnLocked(ctx context.Context, s *sessState, p PromptParams, t *Turn) (*Turn, *SessionLease, error) {
	m.mu.Lock()
	if t == nil {
		if a := s.active; a != nil {
			m.mu.Unlock()
			s.unlock()
			return nil, nil, &SessionBusyError{SessionID: s.id, RunID: a.runID}
		}
		t = m.newTurnLocked(s, p.Prompt)
	}
	m.mu.Unlock()

	lease, handedOff, err := m.openLocked(ctx, s, p.Cwd)
	if err != nil {
		m.withdrawTurn(t)
		if !handedOff {
			s.unlock()
		}
		return nil, nil, err
	}

	m.mu.Lock()
	if m.closed {
		m.dropTurnLocked(t)
		m.mu.Unlock()
		s.unlock()
		lease.Release()
		return nil, nil, ErrSessionManagerClosed
	}
	m.commitTurnLocked(t)
	m.mu.Unlock()

	h, err := m.client.Prompt(ctx, s.id, p.Prompt)
	m.mu.Lock()
	if err != nil {
		m.dropTurnLocked(t)
		var loss sessConnLoss
		if errors.Is(err, ErrConnClosed) {
			loss = m.connLostLocked(t.epoch)
		}
		m.mu.Unlock()
		m.logConnLoss(loss)
		s.unlock()
		lease.Release()
		return nil, nil, err
	}
	t.handle = h
	cancelNow := t.cancelPending
	m.mu.Unlock()
	s.unlock()
	if cancelNow {
		if err := m.client.Cancel(context.Background(), s.id); err != nil {
			m.log.Warn(msgSessCancelFailed, redact.String("run_id", t.runID), redact.Err(err))
		}
	}
	return t, lease, nil
}

// newTurnLocked 登记一个新的 Active_Turn 并分配 Run_ID（prompt 尚未写出）。写出之前由 commitTurnLocked 把它记为最近一次
// Turn 并记入会话正文；没能写出时由 dropTurnLocked 撤销。
func (m *SessionManager) newTurnLocked(s *sessState, prompt []ContentBlock) *Turn {
	m.pruneLocked()
	m.runSeq++
	t := &Turn{
		m:          m,
		s:          s,
		runID:      m.runBase + strconv.FormatUint(m.runSeq, 10),
		sessionID:  s.id,
		startedAt:  m.now(),
		prompt:     sessStripPrompt(prompt),
		acked:      make(chan struct{}),
		finished:   make(chan struct{}),
		done:       make(chan struct{}),
		ackWaiting: true,
		toolIndex:  map[string]*ToolCallState{},
	}
	s.active = t
	return t
}

// commitTurnLocked 在写出 prompt 之前（持有发送锁、会话已打开）记下当时的进程代数，把 Turn 记为该会话最近一次 Turn 并按
// Run_ID 登记，再把 prompt 记入会话正文（Kiro 不回显用户消息；加载会清空正文，所以在加载之后才记入）。
func (m *SessionManager) commitTurnLocked(t *Turn) {
	s := t.s
	t.epoch = m.epoch
	t.prevLatest = s.latest
	s.latest = t
	m.turns[t.runID] = t
	if s.opened {
		for i := range t.prompt {
			block := t.prompt[i]
			s.transcript = append(s.transcript, TranscriptEntry{
				Update: SessionUpdate{SessionUpdate: UpdateUserMessageChunk, Content: &block},
				RunID:  t.runID,
				Prompt: true,
			})
		}
	}
}

// withdrawTurn 撤销没有写出 prompt 的 Turn（见 dropTurnLocked）；t 为 nil 时不做任何事。
func (m *SessionManager) withdrawTurn(t *Turn) {
	if t == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dropTurnLocked(t)
}

// dropTurnLocked 撤销没有写出 prompt 的 Turn：让出 Active_Turn（记下的待取消随之作废），已经 commitTurnLocked 的再恢复
// 之前的最近一次 Turn、删去按 Run_ID 的登记与正文中的 prompt。
func (m *SessionManager) dropTurnLocked(t *Turn) {
	s := t.s
	if s.active == t {
		s.active = nil
	}
	if s.latest == t {
		s.latest = t.prevLatest
	}
	delete(m.turns, t.runID)
	s.transcript = slices.DeleteFunc(s.transcript, func(e TranscriptEntry) bool { return t.isPromptEntry(&e) })
}

// waitAck 等待 Turn 受理、prompt 结束或 ctx 结束（见 Prompt 的说明）。
func (m *SessionManager) waitAck(ctx context.Context, t *Turn) (*Turn, error) {
	select {
	case <-t.acked:
		return t, nil
	case <-t.finished:
	case <-ctx.Done():
		m.mu.Lock()
		if !t.ended {
			t.ackWaiting = false
			m.mu.Unlock()
			return t, nil
		}
		m.mu.Unlock()
		<-t.finished
	}
	rec, _ := t.Record()
	if !rec.Refused {
		return t, nil
	}
	select {
	case <-t.done:
	case <-ctx.Done():
	}
	return nil, rec.Err
}

// awaitTurn 等待 prompt 的响应或错误，写入终态记录并让出 Active_Turn，再把收尾排进该会话的分发队列：此前到达的
// 该会话更新都已排在前面（PromptHandle.Done 的约定）。
func (m *SessionManager) awaitTurn(t *Turn, lease *SessionLease) {
	h := t.handle
	select {
	case <-h.Acked():
		m.markAcked(t)
	case <-h.Done():
	}
	<-h.Done()
	if sessChanClosed(h.Acked()) {
		m.markAcked(t) // 成功响应同时满足两者时，select 可能先选到 Done
	}
	res, err := h.Result()

	var loss sessConnLoss
	m.mu.Lock()
	t.record = m.recordLocked(t, res, err)
	t.ended = true
	s := t.s
	if s.active == t {
		s.active = nil
	}
	m.ended = append(m.ended, t)
	if t.record.ProcessExited {
		loss = m.connLostLocked(t.epoch)
	}
	m.enqueueLocked(s, func(hooks SessionHooks) { m.endTurn(hooks, t, lease) })
	m.mu.Unlock()
	m.logConnLoss(loss)
	close(t.finished)
}

func (m *SessionManager) markAcked(t *Turn) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !t.ackedFlag {
		t.ackedFlag = true
		close(t.acked)
	}
}

// recordLocked 由 prompt 的结果生成终态记录。
func (m *SessionManager) recordLocked(t *Turn, res PromptResult, err error) TurnRecord {
	rec := TurnRecord{
		RunID:     t.runID,
		SessionID: t.sessionID,
		Reply:     t.reply.String(),
		Acked:     t.ackedFlag,
		StartedAt: t.startedAt,
		EndedAt:   m.now(),
	}
	if err != nil {
		rec.Status = TurnFailed
		rec.Err = err
		rec.ErrorKind = ClassifyError(err)
		rec.ProcessExited = errors.Is(err, ErrConnClosed)
		rec.Refused = !t.ackedFlag && t.ackWaiting
		rec.Reason = sessErrorReason(err, rec.ProcessExited)
		return rec
	}
	rec.StopReason = res.StopReason
	switch res.StopReason {
	case StopReasonEndTurn:
		rec.Status = TurnCompleted
	case StopReasonCancelled:
		rec.Status = TurnInterrupted
	default:
		rec.Status = TurnFailed
		rec.Reason = sessStopReasonText(res.StopReason)
	}
	return rec
}

// endTurn 是 Turn 的收尾，在该会话的分发 goroutine 中执行（见文件开头）。
func (m *SessionManager) endTurn(h SessionHooks, t *Turn, lease *SessionLease) {
	defer close(t.done)
	defer lease.Release()
	<-t.finished // awaitTurn 写完日志之后关闭，随即发生
	rec, _ := t.Record()
	if !rec.Refused && h.TurnEnded != nil {
		m.callHook("TurnEnded", func() { h.TurnEnded(rec) })
	}
	m.mu.Lock()
	list := m.takeApprovalsLocked(t.s, func(a *sessApproval) bool { return a.turn == t })
	m.mu.Unlock()
	if len(list) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), m.closeTimeout)
	settled := m.replyCancelled(ctx, list, SettleTurnEnded)
	cancel()
	if h.ApprovalSettled != nil {
		for _, st := range settled {
			m.callHook("ApprovalSettled", func() { h.ApprovalSettled(st) })
		}
	}
}

// Interrupt 中断会话上由插件发起的 Active_Turn（需求 15.1–15.4）：先以 cancelled 回复该会话全部待处理的审批，再
// 发送 session/cancel 通知。不获取发送锁，也不等待 Turn 结束：发出 cancel 之后该 Turn 仍是 Active_Turn，直到
// prompt 的响应或错误到达，之后照常收尾并关闭会话。prompt 还没有写出（Prompt 正在排队等待发送锁、加载会话或写出
// prompt）时只记下待取消、此刻不发请求，由 Prompt 在写出之后立即补发 session/cancel，Turn 以 interrupted 结束；prompt
// 最终没能写出时什么也不发。会话没有 Active_Turn 时返回 false，不向 Kiro CLI 发送任何请求。
func (m *SessionManager) Interrupt(ctx context.Context, sessionID string) (bool, error) {
	m.mu.Lock()
	s := m.sessions[sessionID]
	if s == nil || s.active == nil {
		m.mu.Unlock()
		return false, nil
	}
	t := s.active
	list := m.takeApprovalsLocked(s, nil)
	written := t.handle != nil
	if !written {
		t.cancelPending = true // prompt 排队、加载或正在写出：写出之后由 Prompt 补发 session/cancel
	}
	m.mu.Unlock()
	if len(list) > 0 {
		m.settleQueued(s, m.replyCancelled(ctx, list, SettleInterrupted))
	}
	if !written {
		return true, nil
	}
	return true, m.client.Cancel(ctx, sessionID)
}

// ---- 查询与保留 ----

// ActiveTurn 返回会话上由插件发起的 Active_Turn：已由 Prompt 登记（包括 prompt 写出之前排队等待发送锁、加载会话的
// 阶段）、尚未收到 prompt 的响应或错误。prompt 写出之前的 Turn 可能因没能写出而被撤销，它的 Done 不会关闭，也查不到
// 终态记录；等待 Turn 结束应按 Run_ID（Turn）或以 LatestTurn 取得，两者只返回开始写出 prompt 之后的 Turn。
func (m *SessionManager) ActiveTurn(sessionID string) (*Turn, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.sessions[sessionID]; s != nil && s.active != nil {
		return s.active, true
	}
	return nil, false
}

// Turn 按 Run_ID 返回进行中，或结束不超过保留期（默认 30 分钟）的 Turn（需求 14.8、14.10）。Kiro_ACP_Process
// 重启不影响这些记录（需求 4.11）。
func (m *SessionManager) Turn(runID string) (*Turn, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneLocked()
	t := m.turns[runID]
	if !m.retainedLocked(t) {
		return nil, false
	}
	return t, true
}

// LatestTurn 返回该会话最近一次由插件发起、仍在保留期内的 Turn（waitForRun 的 Run_ID 为空时，需求 14.9）。
func (m *SessionManager) LatestTurn(sessionID string) (*Turn, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneLocked()
	s := m.sessions[sessionID]
	if s == nil || !m.retainedLocked(s.latest) {
		return nil, false
	}
	return s.latest, true
}

func (m *SessionManager) retainedLocked(t *Turn) bool {
	return t != nil && (!t.ended || m.now().Sub(t.record.EndedAt) <= m.retention)
}

// pruneLocked 清理超过保留期的终态记录。
func (m *SessionManager) pruneLocked() {
	kept := m.ended[:0]
	for _, t := range m.ended {
		if m.retainedLocked(t) {
			kept = append(kept, t)
			continue
		}
		delete(m.turns, t.runID)
		if t.s.latest == t {
			t.s.latest = nil
		}
	}
	clear(m.ended[len(kept):])
	m.ended = kept
}

// ---- 辅助 ----

// sessStripPrompt 复制 prompt 的内容块并删去图片的 base64 数据（需求 11.7）。
func sessStripPrompt(prompt []ContentBlock) []ContentBlock {
	out := slices.Clone(prompt)
	for i := range out {
		if out[i].Type == ContentTypeImage {
			out[i].Data = ""
		}
	}
	return out
}

// sessStopReasonText 返回 refusal、max_tokens、max_turn_requests 与未知 stopReason 的中文说明（需求 14.5）。
func sessStopReasonText(stop string) string {
	switch stop {
	case StopReasonRefusal:
		return sessReasonRefusal
	case StopReasonMaxTokens:
		return sessReasonMaxTokens
	case StopReasonMaxTurnRequests:
		return sessReasonMaxTurnRequests
	}
	return "Kiro 以未知的原因结束了任务（stopReason：" + sessTruncate(redact.Text(stop), 100) + "）"
}

// sessErrorReason 返回 prompt 错误的脱敏中文原因（需求 14.6、14.12）。
func sessErrorReason(err error, exited bool) string {
	if exited {
		return sessReasonProcessExited
	}
	var held *SessionHeldElsewhereError
	var usage *UsageLimitReachedError
	var auth *AuthRequiredError
	switch {
	case errors.As(err, &held):
		return held.Error()
	case errors.As(err, &usage):
		return usage.Error()
	case errors.As(err, &auth):
		return auth.Error()
	}
	return "Kiro 任务失败：" + sessTruncate(redact.Text(err.Error()), sessReasonRunes)
}

// sessParseTimestamp 解析 Kiro 更新中的 timestamp（RFC 3339，例如 2026-11-29T13:17:51.883Z）；为空或无法解析时返回零值。
func sessParseTimestamp(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// sessTruncate 把 s 截断到 limit 个字符以内，截断时以省略号结尾。
func sessTruncate(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	r := []rune(s)
	return string(r[:limit-1]) + "…"
}
