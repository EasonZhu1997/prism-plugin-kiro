package adapter

// 本文件实现 adapter.send、adapter.verifyVisibility，以及发出 prompt 并等待 Prompt_Acknowledgement 的可复用函数（任务
// 20.2；设计 PluginBridge Method Map、Concurrency Model、Session Lease Release 与 -32000 错误分类；需求 4.6、9.3、9.4、
// 9.7、10.1–10.11、17.10）。附件的校验与编码见 attachments.go（任务 20.1），会话正文的读取见 body.go（同属 20.2）。
//
// send 依次（任一步失败即返回，之后的步骤不再执行）：
//  1. 校验消息：既无文本也无附件、或任一附件不合格时返回参数错误，不向 Kiro CLI 发任何请求（需求 10.10、11.3–11.6）。
//  2. 经 sessionRecord 取得会话在 session/list 中记录的 cwd（需求 9.3）；会话不存在时返回 control_target_stale:。
//  3. promptAndAwaitAck：SessionManager.Prompt 在该会话的发送锁下检查 Active_Turn、会话未打开时以 replayLimit 加载、登记
//     Turn、写出 session/prompt，写出之后立即释放发送锁，再等待受理。同一会话的并发 send 因此按到达顺序逐个处理，每个会话
//     至多一个 Active_Turn（需求 10.9）；interrupt、resolveApproval 与 waitForRun 从不获取发送锁（设计 Concurrency Model）。
//  4. 会话已有 Active_Turn 时：Extension_Method_List 含 _session/steer 则经 steer 追加到当前任务（QueuePending），否则
//     返回 session_busy（需求 10.7、10.8；Kiro CLI 3.7.0 不公布 steer，设计 D10）。
//
// 整个 send 以 a.responseDeadline（Hub_Response_Deadline，28 秒，在注入的时钟上计时）为期限，从不等待 Turn 结束
// （需求 10.3）：受理之后 Turn 由 SessionManager 继续跟踪，结束时推送终态事件、收敛审批、释放计数并关闭会话（设计
// Session Lease Release）。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

// 错误消息中的操作名（“<操作>失败：……”）。
const (
	sendWhat      = "发送消息"
	sendSteerWhat = "追加消息"
)

// 回执、错误与事件的中文说明。
const (
	sendDetailAcked    = "Kiro 已受理这条消息，正在处理"
	sendDetailNotAcked = "Kiro 尚未确认收到这条消息，插件会继续跟踪这次任务"
	sendDetailQueued   = "Kiro 正在执行任务，这条消息已追加到当前任务中排队处理"
	// sendMsgBusy 是忙会话且 Kiro 没有公布 _session/steer 时 session_busy 的消息（需求 10.8）。
	sendMsgBusy = "该会话正在执行任务，Kiro 不支持在任务进行中追加消息，请等待当前任务结束或先中断任务后再发送"
	// sendMsgBusyImages 是忙会话公布了 _session/steer、但消息带图片时 session_busy 的消息：steer 只能携带文本。
	sendMsgBusyImages = "该会话正在执行任务，任务进行中只能追加文字消息，带图片的消息请等待当前任务结束或先中断任务后再发送"
	// sendSummaryRefused 是 prompt 没有被受理之后、刷新会话详情的 session.info 的 summary（见 sendPublishRefresh）。
	sendSummaryRefused = "Kiro 没有受理这条消息，会话状态已刷新"
)

// verifyVisibility 的说明。
const (
	sendVisibilityNotFound   = "会话中没有包含该标记的用户消息"
	sendVisibilityIncomplete = "没有读到会话的开头，已读到的用户消息中没有该标记"
	sendVisibilityDeadline   = "在期限内没有读完会话正文，已读到的用户消息中没有该标记："
	// sendVisibilityMargin 是 verifyVisibility 为读完之后关闭会话与写出响应预留的时间：读取在 a.responseDeadline 减去它
	// （至多减去期限的四分之一）时停止（设计 History Reading：接近 28 秒期限时停止并返回 Visible 为 false）。
	sendVisibilityMargin = 2 * time.Second
)

// 日志消息（中文常量，会话 ID 放在 session_id 字段，错误经 errField 记录）。
const (
	sendLogRefused  redact.Message = "Kiro 没有受理发送的消息"
	sendLogNotAcked redact.Message = "Kiro 在期限内没有确认收到消息，继续跟踪该任务"
	sendLogSteered  redact.Message = "会话正在执行任务，消息已经 _session/steer 追加到当前任务"
)

// sendState 是发送组的状态。同一会话的并发 send 由 SessionManager 的发送锁按到达顺序串行（需求 10.9），本组不需要
// 另外的状态或锁。
type sendState struct{}

func newSendState() *sendState { return &sendState{} }

// Send 实现 adapter.send（需求 10.1–10.10，流程见文件开头）。返回的错误：参数错误与附件错误（*attachmentError，在任何
// ACP 请求之前）、control_target_stale:（会话不在 session/list 中）、session_busy（忙会话且不能 steer）、session_in_use
// （SessionHeldElsewhereError，返回时插件一侧的会话已经关闭，需求 9.4）、需要登录的提示（需求 4.6）、加载超时（需求
// 10.6）与其他按错误类型确定的脱敏中文原因（需求 10.5）。
func (a *Adapter) Send(ctx context.Context, session pluginbridge.NativeSession, msg pluginbridge.InboundMessage) (pluginbridge.SendReceipt, error) {
	sessionID := sessionIDOf(session)
	if sessionID == "" {
		return pluginbridge.SendReceipt{}, invalidParams("缺少要发送到的 Kiro 会话 ID")
	}
	ctx, cancel := a.withTimeout(ctx, a.responseDeadline)
	defer cancel()

	prompt, err := a.sendPromptBlocks(ctx, msg)
	if err != nil {
		return pluginbridge.SendReceipt{}, err
	}
	rec, found, err := a.sessionRecord(ctx, sessionID)
	if err != nil {
		return pluginbridge.SendReceipt{}, err
	}
	if !found {
		return pluginbridge.SendReceipt{}, errSessionNotFound(sessionID)
	}
	receipt, _, err := a.promptAndAwaitAck(ctx, sessionID, rec.Cwd, prompt)
	var busy *kiro.SessionBusyError
	if errors.As(err, &busy) {
		return a.sendSteer(ctx, sessionID, msg, busy)
	}
	return receipt, err
}

// VerifyVisibility 实现 adapter.verifyVisibility（需求 10.11、17.10）：经 a.readSessionBody 读取正文（找到含标记的用户
// 消息即停止翻页），只在会话中存在包含 marker 的用户消息时 Visible 为 true；助手回复、思考与工具输出中的文本不算。
// 读取在接近 a.responseDeadline 时停止，此时返回 Visible 为 false 并在 FailureReason 中说明，不返回错误。会话 ID 或
// 标记为空时返回参数错误（不发请求）；会话不在 session/list 中、加载或翻页失败时返回映射后的错误。读完之后会话的计数已
// 释放：没有插件发起的 Active_Turn 时会话已经关闭（需求 9.7）。
func (a *Adapter) VerifyVisibility(ctx context.Context, session pluginbridge.NativeSession, marker string) (pluginbridge.VisibilityResult, error) {
	sessionID := sessionIDOf(session)
	if sessionID == "" {
		return pluginbridge.VisibilityResult{}, invalidParams("缺少要校验的 Kiro 会话 ID")
	}
	if strings.TrimSpace(marker) == "" {
		return pluginbridge.VisibilityResult{}, invalidParams("可见性标记不能为空")
	}
	ctx, cancel := a.withTimeout(ctx, sendVisibilityBudget(a.responseDeadline))
	defer cancel()

	body, err := a.readSessionBody(ctx, sessionID, func(entries []kiro.TranscriptEntry) bool {
		_, found := sendFindMarker(entries, marker)
		return found
	})
	res := pluginbridge.VisibilityResult{Marker: marker, CheckedAt: a.now().UTC()}
	if hit, found := sendFindMarker(body.Entries, marker); found {
		res.Visible, res.Evidence = true, hit.evidence()
		return res, nil
	}
	switch {
	case err == nil && body.Complete:
		res.FailureReason = sendVisibilityNotFound
	case err == nil:
		res.FailureReason = sendVisibilityIncomplete
	case deadlineExceeded(ctx):
		res.FailureReason = sendVisibilityDeadline + err.Error()
	default:
		return res, err
	}
	return res, nil
}

// ---- 跨组函数 ----

// promptAndAwaitAck 以 prompt（attachments.go 组装的 text 与 image 内容块）在会话上发起一个插件 Turn，并等待
// Prompt_Acknowledgement（需求 10.1–10.6、12.6–12.8）：调用 a.sm.Prompt，会话未打开时以 replayLimit 加载，cwd 必须是
// session/list 记录的工作目录（需求 9.3）；新建会话已经打开，cwd 不会用到。ctx 的期限就是等待受理的期限，由调用方用
// a.withTimeout 设好（send 为 a.responseDeadline；新建会话为它减去 session/new 已用的时间）。从不等待 Turn 结束
// （需求 10.3），不发 steer，也不处理忙会话（调用方自行决定）。
//
// 返回：
//   - 收到受理（15.1 的判定，session/load 之后尾随的状态更新不算）时 Accepted 与 Visible 为 true、NativeMessageID 为
//     Run_ID、CanonicalNativeSessionID 与 CanonicalNativeThreadID 为 sessionId 的回执，以及 Turn。
//   - ctx 先结束、仍未受理也未出错时 Visible 为 false、Detail 说明 Kiro 尚未确认的回执，以及仍在跟踪的 Turn（需求 10.4）。
//   - 会话已有 Active_Turn、加载失败或超时（需求 10.6）、prompt 在受理之前以错误结束时返回 a.mapError 映射后的错误
//     （session_busy、session_in_use、需要登录的提示、加载超时、其他脱敏原因），Turn 为 nil。错误链上保留原始错误，
//     例如 errors.As(err, new(*kiro.SessionBusyError))、errors.As(err, new(*kiro.SessionHeldElsewhereError))。受理之前
//     被拒的 prompt 返回时收尾已经完成：计数已释放，计数归零的会话已经关闭（需求 9.4）。
//
// 除忙会话与插件正在关闭外，prompt 没有被受理时都向该会话的订阅推送一条带最新 detail_snapshot 的 session.info
// （sendPublishRefresh）：加载返回后的目录事件可能是在 Turn 登记之后构造的（详情显示为运行中），这条事件把 Hub 缓存的
// 详情纠正为当前状态。
// 调用方：Send（本文件）、draft.go 的 startDraftWithMessage 与 startSessionWithMessage（24.1）。
func (a *Adapter) promptAndAwaitAck(ctx context.Context, sessionID, cwd string, prompt []kiro.ContentBlock) (pluginbridge.SendReceipt, *kiro.Turn, error) {
	turn, err := a.sm.Prompt(ctx, kiro.PromptParams{SessionID: sessionID, Cwd: cwd, Prompt: prompt})
	if err != nil {
		var busy *kiro.SessionBusyError
		if !errors.As(err, &busy) && !errors.Is(err, kiro.ErrSessionManagerClosed) {
			a.log.Warn(sendLogRefused, redact.String("session_id", sessionID), errField(err))
			a.sendPublishRefresh(sessionID)
		}
		return pluginbridge.SendReceipt{}, nil, a.mapError(err, sendWhat)
	}
	receipt := pluginbridge.SendReceipt{
		NativeMessageID:          turn.RunID(),
		CanonicalNativeSessionID: sessionID,
		CanonicalNativeThreadID:  sessionID,
		Accepted:                 true,
		Visible:                  turn.IsAcked(),
		Detail:                   sendDetailAcked,
	}
	if !receipt.Visible {
		receipt.Detail = sendDetailNotAcked
		a.log.Warn(sendLogNotAcked, redact.String("session_id", sessionID), redact.String("run_id", turn.RunID()))
	}
	return receipt, turn, nil
}

// ---- 本文件的辅助 ----

// sendPromptBlocks 校验消息并组装 session/prompt 的内容块（需求 10.10、11.1–11.6）。图片 prompt 能力取 Kiro 已收到的
// Initialize_Result（a.client.Initialized）。消息不合格时返回 *attachmentError，不发任何请求。
//
// 消息带附件而 Kiro CLI 尚未完成 initialize（例如进程刚刚退出）时，先按支持图片校验全部附件（只读本地文件，不发请求），
// 再经 EnsureStarted 启动进程以得知能力：没有声明图片 prompt 能力时返回对应的附件错误。之后的 session/list 与
// session/load 本来也会启动进程。
func (a *Adapter) sendPromptBlocks(ctx context.Context, msg pluginbridge.InboundMessage) ([]kiro.ContentBlock, error) {
	if attachmentMessageEmpty(msg.Text, msg.Attachments) {
		return nil, attachmentErrEmptyMessage
	}
	init, initialized := a.client.Initialized()
	if len(msg.Attachments) == 0 || initialized {
		return attachmentPrompt(msg.Text, msg.Attachments, initialized && init.SupportsImagePrompt())
	}
	blocks, err := attachmentPrompt(msg.Text, msg.Attachments, true)
	if err != nil {
		return nil, err
	}
	if init, err = a.client.EnsureStarted(ctx); err != nil {
		return nil, a.mapError(err, sendWhat)
	}
	if !init.SupportsImagePrompt() {
		// 附件已通过 MIME 类型检查，attachmentPrompt 在读取文件之前就返回“未声明图片 prompt 能力”的错误。
		return attachmentPrompt(msg.Text, msg.Attachments, false)
	}
	return blocks, nil
}

// sendSteer 处理忙会话的 send（需求 10.7、10.8）：Extension_Method_List 含 _session/steer 时经 steer 把文本追加到当前
// 任务，返回 Accepted 与 QueuePending 为 true、Visible 为 false 的回执（NativeMessageID 为当前 Turn 的 Run_ID：追加的
// 消息在这次 Turn 中处理，waitForRun 等的也是它）；否则返回 session_busy。steer 只能携带文本，带图片的消息同样返回
// session_busy。
func (a *Adapter) sendSteer(ctx context.Context, sessionID string, msg pluginbridge.InboundMessage, busy *kiro.SessionBusyError) (pluginbridge.SendReceipt, error) {
	if !a.advertises(kiro.MethodSessionSteer) {
		return pluginbridge.SendReceipt{}, sessionBusy(sendMsgBusy, busy)
	}
	if len(msg.Attachments) > 0 {
		return pluginbridge.SendReceipt{}, sessionBusy(sendMsgBusyImages, busy)
	}
	if err := a.client.Steer(ctx, sessionID, msg.Text); err != nil {
		return pluginbridge.SendReceipt{}, a.mapError(err, sendSteerWhat)
	}
	a.log.Info(sendLogSteered, redact.String("session_id", sessionID), redact.String("run_id", busy.RunID))
	return pluginbridge.SendReceipt{
		NativeMessageID:          busy.RunID,
		CanonicalNativeSessionID: sessionID,
		CanonicalNativeThreadID:  sessionID,
		Accepted:                 true,
		QueuePending:             true,
		Detail:                   sendDetailQueued,
	}, nil
}

// sendPublishRefresh 向会话的订阅推送一条带最新 detail_snapshot 的 session.info（见 promptAndAwaitAck），status 与详情
// 一致（通常为 idle）。只读内存，不发 ACP 请求。
//
// 事件只用来刷新 Hub 缓存的详情，类型因此是 session.info（设计决定 D13）：Hub 0.1.24 照常应用它的 detail_snapshot，但不把
// 它作为对话事件转给 Panel（internal/bridge/reverse_sync.go 的 shouldSuppressConversationEvent）；用 session.updated 时，
// summary 会作为一条助手消息显示在 Panel 的对话中。被拒的错误已由 send 返回给 Hub。
func (a *Adapter) sendPublishRefresh(sessionID string) {
	snap := a.detailSnapshot(sessionID)
	status, _ := snap["status"].(string)
	if status == "" {
		status = statusIdle
	}
	a.publishSessionEvent(sessionID, a.sessionEvent(sessionID, eventSessionInfo, status, sendSummaryRefused,
		map[string]any{payloadDetailSnapshot: snap}))
}

// sendVisibilityBudget 返回 verifyVisibility 读取正文的期限：deadline 减去 sendVisibilityMargin，期限很短（测试）时至多
// 减去它的四分之一。
func sendVisibilityBudget(deadline time.Duration) time.Duration {
	return deadline - min(sendVisibilityMargin, deadline/4)
}

// sendMarkerHit 是 sendFindMarker 找到的用户消息。
type sendMarkerHit struct {
	// messageID 是 Kiro 分配的用户消息 ID；插件刚发出、还没有收到 user_message_id_assigned 的 prompt 为空。
	messageID string
	// runID 是插件发出的 prompt 所属的 Run_ID；回放与历史中的用户消息为空。
	runID string
}

// evidence 返回 VisibilityResult.Evidence：只说明是哪条用户消息，不含消息正文。
func (h sendMarkerHit) evidence() string {
	switch {
	case h.messageID != "":
		return fmt.Sprintf("Kiro 会话中的用户消息（messageId %s）包含该标记", h.messageID)
	case h.runID != "":
		return fmt.Sprintf("插件发出的用户消息（Run_ID %s）包含该标记", h.runID)
	}
	return "Kiro 会话中的用户消息包含该标记"
}

// sendFindMarker 在正文的用户消息中查找 marker（需求 10.11）：同一条用户消息的文本片段（相邻且 messageId 相同的
// user_message_chunk，或同一次插件 prompt 的内容块）拼接之后比较；助手回复、思考、工具调用与其他更新不算。
func sendFindMarker(entries []kiro.TranscriptEntry, marker string) (sendMarkerHit, bool) {
	var (
		hit       sendMarkerHit
		key       string
		text      strings.Builder
		inMessage bool
	)
	matched := func() bool { return inMessage && strings.Contains(text.String(), marker) }
	for _, e := range entries {
		isUser := e.Update.SessionUpdate == kiro.UpdateUserMessageChunk
		k := sendMessageKey(e)
		if inMessage && (!isUser || k != key) {
			if matched() {
				return hit, true
			}
			inMessage = false
		}
		if !isUser {
			continue
		}
		if !inMessage {
			inMessage, key, hit = true, k, sendMarkerHit{}
			text.Reset()
		}
		if id := e.Update.Meta.Kiro.MessageID; id != "" && hit.messageID == "" {
			hit.messageID = id
		}
		if e.Prompt && hit.runID == "" {
			hit.runID = e.RunID
		}
		if c := e.Update.Content; c != nil && c.Type == kiro.ContentTypeText {
			text.WriteString(c.Text)
		}
	}
	if matched() {
		return hit, true
	}
	return sendMarkerHit{}, false
}

// sendMessageKey 返回正文条目所属用户消息的标识：插件 prompt 的内容块按 Run_ID（Kiro 分配 messageId 之前也能归到一起），
// 其余按 messageId。
func sendMessageKey(e kiro.TranscriptEntry) string {
	if e.Prompt {
		return "run:" + e.RunID
	}
	return "message:" + e.Update.Meta.Kiro.MessageID
}
