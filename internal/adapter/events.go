package adapter

// 本文件把 SessionManager 的实时更新与 Turn 终态映射为 Plugin_Event，并提供各组构造事件所用的函数（任务 19.1；设计
// Plugin_Event 类型一节与 Hub 0.1.24 Integration Constraints；需求 4.8、11.7、13.1–13.4、13.11、14.3–14.7、14.12）。
// 推送给订阅经 subscribe.go 的 publishSessionEvent；回复片段的进度事件经 publishReplyProgress 按会话合并（设计决定 D15）。
//
// 事件约定（各组构造事件时遵守）：每个事件的 payload 带 session_id 与 native_session（sessionEvent 自动加入）；
// 会话目录信息变化的事件（轮询发现的变化与删除、重命名、删除）与 run.* 终态事件另带 session_hint（含与 listSessions
// 相同的 metadata）；运行状态、审批或当前选择（模型、推理强度、模式、权限）变化的事件带最新的 detail_snapshot（detail.go
// 的 detailSnapshot）。图片附件只带 name、mime_type 与 kind=image。
//
// 事件类型（设计决定 D13）。Hub 0.1.24 的反向同步（internal/bridge/reverse_sync.go 的 handleEvent）先应用 payload 中的
// detail_snapshot 与 session_hint（publishWatcherProjection，任何类型都执行），再把 session.info 以外的事件作为对话事件转给
// Panel（shouldSuppressConversationEvent 只屏蔽 session.info），消息文本依次取 payload 的 text、delta、message、content、
// item，都没有时取 summary（router.go 的 assistantTextFromEvent）。因此只刷新 Hub 目录条目或缓存详情、不带新对话内容的
// 事件一律用 session.info（eventSessionInfo），status、summary 与 payload 不变：没有已受理插件 Turn 时的目录变化（本文件）、
// 轮询发现的标题、updatedAt 与 status 变化（subscribe.go）、prompt 被拒之后的详情刷新（send.go）、切换成功与重命名之后的
// 刷新（control.go）。Turn 的进度、Turn 进行中（已受理、带 run_id）的目录变化与刷新、run.* 终态、approval.* 与
// session.deleted 保持原类型。Turn 进行中的 session.updated 在已有回复时带截至此刻的回复 payload.text：Hub 的转发路径
// （router.go 的 handleNativeEvent）把这次运行的事件都当作同一条助手消息转给 Panel，只有 summary 的事件会用 summary
// 覆盖已经显示的流式回复。
//
// 映射（eventsForUpdate、eventsForCatalogChange 与 terminalEvent 只构造事件、不推送；handle* 构造之后交给
// publishSessionEvent，回复片段的进度事件交给 publishReplyProgress 合并，见下文）：
//
//   - 插件 Turn 的第一条表明受理的更新（SessionUpdate.AcknowledgesPrompt：user_message_id_assigned、turn_start、回复或思考
//     片段、工具调用）→ run.started（running）。运行状态由此变为 running，因此带 detail_snapshot，另带 prompt 中图片的
//     元数据。session/load 之后尾随的 config_option_update 不算受理：受理之前就被拒的 prompt（例如会话被其他客户端占用）
//     不产生进度事件，SessionManager 也不为它调用 TurnEnded，因此也没有终态事件。
//   - agent_message_chunk → session.updated（running），summary 为截至此刻的回复（不含思考）的前 600 个字符。每个片段都
//     构造事件，推送经 subscribe.go 的 publishReplyProgress 按会话合并（设计决定 D15）：静默之后的第一条立即推送，之后每
//     200 毫秒至多一条、只推可见内容有变化的最新一条；同一会话的其他事件与终态事件推送之前先推出待推送的一条。Hub 用每个
//     事件的 text 整条替换助手消息，不依赖逐片段的事件；逐片段推送时一轮长回复有数百个事件，Panel 的渲染明显滞后。
//   - tool_call 与 tool_call_update → session.updated（running），payload.tool 含 tool_call_id、title、kind 与步骤状态
//     status（running、completed、failed）。事件本身的 status 保持 running：Hub 把 status 为 failed 或 interrupted 的事件
//     当作 Turn 的终态。
//   - agent_thought_chunk 与 session_info_update（包括 turn_end 与 turn_completion）只是进度：除了上面的 run.started 不产生
//     事件，思考内容从不进入 summary 与 payload.text（需求 13.3、14.2）。插件 Turn 期间 session_info_update 给出的会话标题
//     记作该 Turn 的标题（终态事件的 session_hint 与 detail_snapshot 优先用它），同时写入会话记录缓存（eventsRememberTitle，
//     设计决定 D14），之后各组构造的 detail_snapshot 也取新标题。
//   - config_option_update 或 current_mode_update 改变了目录（LiveUpdate.CatalogChanged），以及 session/load 返回后目录与
//     加载前不同（CatalogChange）→ 带 detail_snapshot 的 session.info（idle）；该会话有已受理的插件 Turn 时为带 run_id、
//     有回复时另带 text 的 session.updated（running）（需求 13.4、13.11；D13）。
//   - Turn 结束 → terminalEvent 的 run.completed、run.interrupted 或 run.failed，按 Run_ID 只构造一次。
//
// 进度事件的 payload.text 是回复摘要（回复为空时省略）：Hub 把它（没有时取 summary）当作会话事件中助手消息的文本，工具
// 步骤的事件因此不会替换已经显示的回复。进度事件与目录事件都不带 session_hint：Hub 用 session_hint 整条替换远端会话目录
// 中的条目，只有终态事件才带（它的 metadata 按 Turn 结束之后的状态给出，见 eventsTerminalHint）。
//
// 长度上限：summary 与 payload.text 至多 600 个字符，工具标题至多 200 个字符，图片元数据至多 32 项；sessionEvent 对任何
// 事件检查编码后的大小，接近 bridgeserver 的 2 MiB 单行上限时依次省略 detail_snapshot、图片元数据、text 与 tool。

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/bridgeserver"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

// Plugin_Event 的 type（设计 Plugin_Event 类型一节；session.info 见设计决定 D13）。
const (
	eventRunStarted     = "run.started"
	eventSessionUpdated = "session.updated"
	// eventSessionInfo 是只刷新 Hub 会话目录条目或缓存详情、不带新对话内容的事件（设计决定 D13，见文件开头）：Hub 0.1.24
	// 照常应用它的 detail_snapshot 与 session_hint，但不把它作为对话事件转给 Panel（reverse_sync.go 的
	// shouldSuppressConversationEvent 只屏蔽这一种类型），其他类型都会以 text（没有时取 summary）显示为一条消息。
	eventSessionInfo      = "session.info"
	eventSessionDeleted   = "session.deleted"
	eventApprovalRequired = "approval.required"
	eventApprovalResolve  = "approval.resolve"
	eventRunCompleted     = "run.completed"
	eventRunInterrupted   = "run.interrupted"
	eventRunFailed        = "run.failed"
)

// Plugin_Event 与 Detail_Snapshot 的 status。
const (
	statusRunning         = "running"
	statusIdle            = "idle"
	statusWaitingApproval = "waiting_approval"
	statusCompleted       = "completed"
	statusInterrupted     = "interrupted"
	statusFailed          = "failed"
)

// Plugin_Event payload 的键（snake_case，bridgeserver 原样写出）。
const (
	payloadSessionID         = "session_id"
	payloadRunID             = "run_id"
	payloadNativeSession     = "native_session"
	payloadSessionHint       = "session_hint"
	payloadDetailSnapshot    = "detail_snapshot"
	payloadApprovalRequestID = "approval_request_id"
	// payloadText 是进度事件中截至此刻的回复摘要（不含思考）。
	payloadText = "text"
	// payloadTool 是工具步骤：tool_call_id、title、kind、status（running、completed、failed），失败时另有 failure_reason
	// （Kiro 的 cancelled、denied 或 error）。
	payloadTool = "tool"
	// payloadStopReason、payloadErrorKind 与 payloadProcessExited 是终态事件的结束信号：成功响应的 stopReason、错误的分类
	// （kiro.ErrorKind）与 Kiro CLI 进程是否意外退出。
	payloadStopReason    = "stop_reason"
	payloadErrorKind     = "error_kind"
	payloadProcessExited = "process_exited"
)

// hintChangeDeleted 是 session_hint.change 表示删除的取值，Hub 据此从远端会话目录中移除该会话（需求 13.7、19.6）。
const hintChangeDeleted = "deleted"

// hintKeyMetadata 是 session_hint 中会话元数据的键：agent_mode、source 与运行状态 status，与 listSessions 的
// NativeSessionHint.Metadata 由同一个函数生成（sessions.go 的 sessionsHintMetadata；设计决定 D13）。
const hintKeyMetadata = "metadata"

// 长度上限与保留期。
const (
	// eventsSummaryRunes 是回复摘要的字符（rune）数：run.completed 的 summary 恰为最终回复的前 600 个字符（需求 14.3），
	// 进度事件的 summary 与 payload.text 用同一规则，不加省略号。
	eventsSummaryRunes = 600
	// eventsMaxSummaryRunes 是 sessionEvent 对任意 summary 的上限（其他组传入的说明通常很短），超出时以省略号结尾。
	eventsMaxSummaryRunes = 2000
	// eventsMaxReasonRunes 是失败原因的字符上限。
	eventsMaxReasonRunes = 600
	// eventsMaxToolTitleRunes 与 eventsMaxToolKindRunes 是工具标题与种类的字符上限。
	eventsMaxToolTitleRunes = 200
	eventsMaxToolKindRunes  = 64
	// eventsMaxHintTitleRunes 是 session_hint.title 的字符上限。
	eventsMaxHintTitleRunes = 500
	// eventsMaxAttachments 是一个事件中图片元数据的条数上限。
	eventsMaxAttachments = 32
	// eventsEncodedBudget 是单个事件按线协议编码后的字节上限：bridgeserver 写出的行（含信封、订阅 ID 与换行）与
	// waitForRun 的响应行都必须小于 2 MiB，这里留出 64 KiB 余量。
	eventsEncodedBudget = bridgeserver.MaxLineBytes - 64<<10
	// eventsRunMaxAge 是进行中 Turn 的事件状态的最长保留时间。正常情况下 Turn 结束（终态事件构造完成）时移除，这里只回收
	// 没有终态的记录，例如受理之前被拒的 prompt。
	eventsRunMaxAge = 24 * time.Hour
)

// 事件的中文说明。
const (
	eventsSummaryRunStarted     = "Kiro 正在处理这条消息"
	eventsSummaryCatalog        = "Kiro 会话的模式、模型或权限设置已更新"
	eventsSummaryInterrupted    = "Kiro 任务已中断"
	eventsSummaryFailed         = "Kiro 任务失败"
	eventsReasonProcessExited   = "Kiro CLI 进程意外退出，任务已中断"
	eventsToolRunningPrefix     = "正在调用工具："
	eventsToolCompletedPrefix   = "工具调用完成："
	eventsToolFailedPrefix      = "工具调用失败："
	eventsToolTitleFallback     = "工具调用"
	eventsFailedWithCausePrefix = "Kiro 任务失败："
)

// msgEventsTrimmed 是事件过大、省略了附加字段时的日志。
const msgEventsTrimmed redact.Message = "事件编码后接近 2 MiB 单行上限，已省略部分附加字段"

// eventsState 是事件映射组的状态：事件 ID 的随机前缀与计数、按 Run_ID 缓存的终态事件（保留 a.turnRetention），以及进行中
// 插件 Turn 的事件状态（是否已推送 run.started、Turn 期间看到的会话标题）。
type eventsState struct {
	// idBase 是事件 ID 的随机前缀：Hub 按事件 ID 去重并持久化，插件重启后计数从头开始，前缀保证 ID 不与之前的重复。
	idBase string
	idSeq  atomic.Uint64

	mu        sync.Mutex
	terminals map[string]eventsTerminal // 键为 Run_ID
	runs      map[string]*eventsRun     // 键为 Run_ID
}

// eventsTerminal 是缓存的终态事件。
type eventsTerminal struct {
	ev     pluginbridge.PluginEvent
	stored time.Time
}

// eventsRun 是进行中插件 Turn 的事件状态。
type eventsRun struct {
	// started 为 true 表示已经推送了 run.started：同一会话的更新按到达顺序处理，它也表示该 Turn 已被受理。
	started bool
	// title 是 Turn 进行中 session_info_update（focus_update）给出的最新会话标题，终态事件的 session_hint 优先用它：
	// 新会话的标题在首条消息之后才生成。有缓存的会话记录时 eventsRememberTitle 同时更新记录的标题；没有记录时只有这里有。
	title   string
	created time.Time
}

func newEventsState() *eventsState {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return &eventsState{
		idBase:    "kiro-evt-" + hex.EncodeToString(b[:]) + "-",
		terminals: map[string]eventsTerminal{},
		runs:      map[string]*eventsRun{},
	}
}

// ---- SessionManager 钩子的处理函数（New 接线，在会话的分发 goroutine 中调用，必须很快返回）----

// handleLiveUpdate 处理 SessionHooks.Update（需求 13.1–13.4）：经 eventsForUpdate 构造事件，按顺序推送。回复片段的进度事件
// （eventsIsReplyProgress）交给 a.publishReplyProgress 按会话合并（设计决定 D15：同一会话每 200 毫秒至多推送一条，变化最晚
// 在窗口结束时推出），其余事件交给 a.publishSessionEvent，后者先推出待推送的回复进度，保持同一会话事件的顺序。只读内存，
// 不发 ACP 请求。
func (a *Adapter) handleLiveUpdate(u kiro.LiveUpdate) {
	for _, ev := range a.eventsForUpdate(u) {
		if eventsIsReplyProgress(u, ev) {
			a.publishReplyProgress(u.SessionID, u.RunID, ev)
			continue
		}
		a.publishSessionEvent(u.SessionID, ev)
	}
}

// eventsIsReplyProgress 报告 ev 是否是插件 Turn 的回复片段（agent_message_chunk）对应的进度事件：session.updated，不带工具
// 步骤、detail_snapshot 与 session_hint。只有这类事件按设计决定 D15 合并；run.started（带 detail_snapshot，运行状态由此
// 变为 running）、工具步骤（状态变化不能丢）与目录事件都逐条推送。
func eventsIsReplyProgress(u kiro.LiveUpdate, ev pluginbridge.PluginEvent) bool {
	if u.RunID == "" || u.Update.SessionUpdate != kiro.UpdateAgentMessageChunk || ev.Type != eventSessionUpdated {
		return false
	}
	for _, key := range []string{payloadTool, payloadDetailSnapshot, payloadSessionHint} {
		if _, ok := ev.Payload[key]; ok {
			return false
		}
	}
	return true
}

// handleTurnEnded 处理 SessionHooks.TurnEnded（需求 4.8、13.10）：把 a.terminalEvent(rec) 推送给该会话的订阅，与 waitForRun
// 的返回值相同。之后 SessionManager 以 cancelled 收敛该 Turn 仍待处理的审批（approval.go 推送 approval.resolve），再释放
// 计数（计数归零即 session/close）。
func (a *Adapter) handleTurnEnded(rec kiro.TurnRecord) {
	if rec.Refused {
		// 防御：受理之前被拒的 prompt 的错误已由 send 返回，SessionManager 不为它调用 TurnEnded。
		return
	}
	a.publishSessionEvent(rec.SessionID, a.terminalEvent(rec))
}

// handleCatalogChanged 处理 SessionHooks.CatalogChanged（需求 13.11）：session/load 返回后当前选择或 Option_Catalog 与
// 加载前不同，推送 eventsForCatalogChange 构造的带 detail_snapshot 的事件。加载发生在 prompt 写出之前，通常还没有已受理的
// 插件 Turn，事件为 session.info（设计决定 D13：Hub 0.1.24 只用它刷新缓存详情，不在 Panel 的对话中显示）。
func (a *Adapter) handleCatalogChanged(c kiro.CatalogChange) {
	a.publishSessionEvent(c.SessionID, a.eventsForCatalogChange(c))
}

// ---- 跨组函数 ----

// sessionEvent 构造属于 sessionID 的 Plugin_Event：ID 唯一，CreatedAt 取 a.now()（UTC），Type、Status 与 Summary 取参数
// （Summary 至多 2000 个字符），Payload 总含 session_id 与 native_session（nativeSessionPayload），extra 的键并入 Payload
// （run_id、detail_snapshot、session_hint、approval_request_id 等由调用方给出，同名时 extra 优先；值为 nil 的键省略，
// 因此可以直接传入可能为 nil 的 a.detailSnapshot(id)）。编码后接近 2 MiB 时依次省略 detail_snapshot、attachments、text
// 与 tool，仍然过大时只保留 session_id、native_session、run_id、approval_request_id 与 session_hint，并记录中文日志。
// 只读内存，可以在钩子中调用。
// 调用方：本文件、approval.go（22.1）、control.go 的切换、rename 与 delete（26.2）、subscribe.go 的轮询（19.2）、send.go 的
// 详情刷新（20.2）。
func (a *Adapter) sessionEvent(sessionID, eventType, status, summary string, extra map[string]any) pluginbridge.PluginEvent {
	payload := make(map[string]any, len(extra)+2)
	payload[payloadSessionID] = sessionID
	payload[payloadNativeSession] = a.nativeSessionPayload(sessionID)
	for key, value := range extra {
		if eventsIsNil(value) {
			continue
		}
		payload[key] = value
	}
	ev := pluginbridge.PluginEvent{
		ID:        a.events.idBase + strconv.FormatUint(a.events.idSeq.Add(1), 10),
		Type:      eventType,
		Status:    status,
		Summary:   eventsTruncate(summary, eventsMaxSummaryRunes),
		Payload:   payload,
		CreatedAt: a.now().UTC(),
	}
	return a.eventsFit(ev)
}

// nativeSessionPayload 返回 payload 中的 native_session：plugin_id、native_session_id、native_thread_id 与 cwd（取
// a.cachedSession，没有记录时为空串）。
// 调用方：sessionEvent（本文件）；单独构造 native_session（cwd 改取已删除会话的记录）的 subscribe.go 轮询的 session.deleted
// （19.2）与 control.go 的 delete（26.2）。
func (a *Adapter) nativeSessionPayload(sessionID string) map[string]any {
	cwd := ""
	if rec, ok := a.cachedSession(sessionID); ok {
		cwd = rec.Cwd
	}
	return map[string]any{
		"plugin_id":         PluginID,
		"native_session_id": sessionID,
		"native_thread_id":  sessionID,
		"cwd":               cwd,
	}
}

// sessionHint 返回 payload 中的 session_hint：title（至多 500 个字符）、cwd 与 last_activity_at（rec.UpdatedAt 的
// RFC 3339 UTC 时间，为零值时省略），plugin_id 与 rec.SessionID 非空时的 native_session_id、native_thread_id，以及
// metadata（sessions.go 的 sessionsHintMetadata：agent_mode、source 与只按会话记录的 status 得出的运行状态）；change 非空时
// 附带 change（删除时为 hintChangeDeleted）。Hub 据此增量更新远端会话目录（需求 13.6、13.7、19.5、19.6）：目录条目被整条
// 替换，Metadata 同样取自提示（Hub 0.1.24 reverse_sync.go 的 indexHintFromPluginEvent），标题、cwd 与 metadata 缺少的部分在
// 目录中随之清空，所以调用方要传入完整的会话记录（设计决定 D13：提示不带 metadata 时，每个轮询事件都会抹掉 listSessions
// 给出的 agent_mode、source 与 status，会话列表的状态来回跳）。这里的 metadata 不计插件自己的 Active_Turn 与待处理审批：
// 推送事件时用 sessionHintNow，终态事件见 eventsTerminalHint。
// 调用方：本文件的 sessionHintNow 与 run.* 终态事件、subscribe.go 比较标题（19.2）。
func sessionHint(rec kiro.SessionSummary, change string) map[string]any {
	hint := map[string]any{
		"plugin_id":     PluginID,
		"title":         eventsTruncate(rec.Title, eventsMaxHintTitleRunes),
		"cwd":           rec.Cwd,
		hintKeyMetadata: sessionsHintMetadata(rec, false, false),
	}
	if rec.SessionID != "" {
		hint["native_session_id"] = rec.SessionID
		hint["native_thread_id"] = rec.SessionID
	}
	if !rec.UpdatedAt.IsZero() {
		hint["last_activity_at"] = rec.UpdatedAt.UTC().Format(time.RFC3339Nano)
	}
	if change != "" {
		hint["change"] = change
	}
	return hint
}

// sessionHintNow 返回 sessionHint(rec, change)，其中 metadata 按插件此刻在该会话上的状态给出（sessions.go 的
// hintMetadata：插件有待处理的审批时 status 为 waiting_approval，有 Active_Turn 时为 running），与同一时刻 listSessions 为
// 这条记录返回的 NativeSessionHint.Metadata 相同（设计决定 D13）。只读内存，不发 ACP 请求，可以在钩子中调用。
// 调用方：subscribe.go 轮询的 session.info 与 session.deleted（19.2）、control.go 的 rename 与 delete（26.2）。
func (a *Adapter) sessionHintNow(rec kiro.SessionSummary, change string) map[string]any {
	hint := sessionHint(rec, change)
	hint[hintKeyMetadata] = a.hintMetadata(rec, "")
	return hint
}

// terminalEvent 把 Turn 的终态记录映射为终态 Plugin_Event（设计 Property 10 的单一映射；需求 4.8、13.10、14.3–14.7、
// 14.12）：end_turn 为 run.completed（summary 为最终回复的前 600 个字符）；cancelled 为 run.interrupted；refusal、
// max_tokens、max_turn_requests 与 prompt 的错误、进程意外退出为 run.failed（summary 为脱敏的中文原因：额度用尽、需要
// 认证与会话占用用固定提示）。payload 恒含 run_id、session_id 与 native_session；会话记录已缓存时带 session_hint
// （last_activity_at 不早于 Turn 结束的时间，metadata 按 Turn 结束之后的状态，见 eventsTerminalHint）；另带
// detail_snapshot、stop_reason、error_kind、process_exited 与 prompt
// 中图片的元数据（各自有值时）。ID 为“<Run_ID>:<status>”，CreatedAt 为 Turn 结束的时间。
// 同一 Run_ID 只构造一次并缓存（保留 a.turnRetention），之后的调用返回缓存的副本：handleTurnEnded 推送的事件与 waitForRun
// 的返回值因此相同。并发调用同样得到同一份结果。
// 调用方：handleTurnEnded（本文件）、wait.go 的 WaitForRun（21.1）。
func (a *Adapter) terminalEvent(rec kiro.TurnRecord) pluginbridge.PluginEvent {
	if rec.RunID == "" {
		return a.eventsBuildTerminal(rec, "")
	}
	if ev, ok := a.eventsCachedTerminal(rec.RunID); ok {
		return ev
	}
	// 构造时会调用其他组的函数（detailSnapshot、cachedSession）与 SessionManager，不能持有本组的锁；并发构造时以先存入
	// 缓存的一份为准。
	ev := a.eventsBuildTerminal(rec, a.eventsRunTitle(rec.RunID))
	return a.eventsStoreTerminal(rec.RunID, ev)
}

// ---- 实时更新的映射 ----

// eventsForUpdate 返回一条实时更新对应的 Plugin_Event，按推送顺序排列；没有对应事件时返回 nil。同一会话的更新必须按
// 到达顺序传入（钩子保证），run.started 才会是该 Turn 的第一个进度事件。只读内存，不发 ACP 请求。
func (a *Adapter) eventsForUpdate(u kiro.LiveUpdate) []pluginbridge.PluginEvent {
	var out []pluginbridge.PluginEvent
	upd := u.Update
	if u.CatalogChanged {
		runID, reply := "", ""
		if u.RunID != "" && a.eventsStarted(u.RunID) {
			runID, reply = u.RunID, u.Reply
		}
		out = append(out, a.eventsCatalog(u.SessionID, runID, reply))
	}
	if u.RunID == "" {
		return out
	}
	if upd.SessionUpdate == kiro.UpdateSessionInfo {
		title := eventsInfoTitle(upd)
		a.eventsNoteTitle(u.RunID, title)
		a.eventsRememberTitle(u.SessionID, title)
	}
	if !upd.AcknowledgesPrompt() {
		return out
	}
	isTool := u.Tool != nil && (upd.SessionUpdate == kiro.UpdateToolCall || upd.SessionUpdate == kiro.UpdateToolCallUpdate)
	switch {
	case a.eventsMarkStarted(u.RunID):
		out = append(out, a.eventsRunStarted(u, isTool))
	case upd.SessionUpdate == kiro.UpdateAgentMessageChunk:
		out = append(out, a.sessionEvent(u.SessionID, eventSessionUpdated, statusRunning,
			eventsOr(eventsReplySummary(u.Reply), eventsSummaryRunStarted), eventsProgressExtra(u)))
	case isTool:
		extra := eventsProgressExtra(u)
		extra[payloadTool] = eventsToolPayload(u.Tool)
		out = append(out, a.sessionEvent(u.SessionID, eventSessionUpdated, statusRunning, eventsToolSummary(u.Tool), extra))
	}
	return out
}

// eventsForCatalogChange 构造 session/load 返回后目录变化的事件（需求 13.11），带 detail_snapshot。加载发生在 prompt 写出
// 之前，此时插件的 Turn 还没有被受理，事件通常为 idle 的 session.info、不带 run_id；会话已有受理过的插件 Turn 时为带 run_id
// 与该 Turn 截至此刻回复的 session.updated（见 eventsCatalog；设计决定 D13）。
func (a *Adapter) eventsForCatalogChange(c kiro.CatalogChange) pluginbridge.PluginEvent {
	runID, reply := "", ""
	if t, ok := a.sm.ActiveTurn(c.SessionID); ok && a.eventsStarted(t.RunID()) {
		runID, reply = t.RunID(), t.Snapshot().Reply
	}
	return a.eventsCatalog(c.SessionID, runID, reply)
}

// eventsRunStarted 构造 Turn 的第一个进度事件 run.started：运行状态变为 running，带 detail_snapshot 与 prompt 中图片的
// 元数据；触发它的更新是回复片段或工具调用时，summary 与 payload 同时带上该更新的内容。
func (a *Adapter) eventsRunStarted(u kiro.LiveUpdate, isTool bool) pluginbridge.PluginEvent {
	extra := eventsProgressExtra(u)
	summary := eventsSummaryRunStarted
	switch {
	case isTool:
		summary = eventsToolSummary(u.Tool)
		extra[payloadTool] = eventsToolPayload(u.Tool)
	case u.Update.SessionUpdate == kiro.UpdateAgentMessageChunk:
		summary = eventsOr(eventsReplySummary(u.Reply), summary)
	}
	extra[payloadDetailSnapshot] = a.detailSnapshot(u.SessionID)
	if atts := a.eventsRunAttachments(u.RunID); len(atts) > 0 {
		extra[attachmentMetadataKey] = atts
	}
	return a.sessionEvent(u.SessionID, eventRunStarted, statusRunning, summary, extra)
}

// eventsCatalog 构造目录或当前选择变化的事件（需求 13.4、13.11；设计决定 D13），带 detail_snapshot：
//   - runID 为空（该会话没有已受理的插件 Turn）时为 idle 的 session.info：它只刷新 Hub 缓存的详情，Hub 0.1.24 不把
//     session.info 作为对话事件转给 Panel（reverse_sync.go 的 shouldSuppressConversationEvent），否则“设置已更新”的 summary
//     会显示为一条助手消息。
//   - runID 非空时为 running 的 session.updated 并带 run_id（Hub 把它归入这次运行，不重复显示），reply 是该 Turn 截至此刻的
//     回复，不为空时前 600 个字符放进 payload.text：Hub 的转发路径（router.go 的 handleNativeEvent）把这次运行的事件都当作
//     同一条助手消息，消息文本取 text、没有时取 summary（assistantTextFromEvent），不带 text 会用 summary 覆盖流式回复。
func (a *Adapter) eventsCatalog(sessionID, runID, reply string) pluginbridge.PluginEvent {
	extra := map[string]any{payloadDetailSnapshot: a.detailSnapshot(sessionID)}
	if runID == "" {
		return a.sessionEvent(sessionID, eventSessionInfo, statusIdle, eventsSummaryCatalog, extra)
	}
	extra[payloadRunID] = runID
	if text := eventsReplySummary(reply); text != "" {
		extra[payloadText] = text
	}
	return a.sessionEvent(sessionID, eventSessionUpdated, statusRunning, eventsSummaryCatalog, extra)
}

// eventsProgressExtra 返回进度事件共有的 payload：run_id，以及回复不为空时的回复摘要 text。
func eventsProgressExtra(u kiro.LiveUpdate) map[string]any {
	extra := map[string]any{payloadRunID: u.RunID}
	if text := eventsReplySummary(u.Reply); text != "" {
		extra[payloadText] = text
	}
	return extra
}

// eventsReplySummary 返回回复摘要：回复的前 eventsSummaryRunes 个字符，不加省略号。
func eventsReplySummary(reply string) string { return eventsPrefix(reply, eventsSummaryRunes) }

// eventsToolPayload 返回 payload.tool：tool_call_id、title、kind 与步骤状态 status，失败原因非空时另有 failure_reason。
func eventsToolPayload(tc *kiro.ToolCallState) map[string]any {
	tool := map[string]any{
		"tool_call_id": tc.ToolCallID,
		"title":        eventsToolTitle(tc),
		"kind":         eventsTruncate(strings.TrimSpace(tc.Kind), eventsMaxToolKindRunes),
		"status":       eventsStepStatus(tc.Status),
	}
	if reason := strings.TrimSpace(tc.FailureReason); reason != "" {
		tool["failure_reason"] = eventsTruncate(reason, eventsMaxToolKindRunes)
	}
	return tool
}

// eventsToolSummary 返回工具步骤事件的 summary，例如“正在调用工具：<标题>”。
func eventsToolSummary(tc *kiro.ToolCallState) string {
	prefix := eventsToolRunningPrefix
	switch eventsStepStatus(tc.Status) {
	case statusCompleted:
		prefix = eventsToolCompletedPrefix
	case statusFailed:
		prefix = eventsToolFailedPrefix
	}
	return prefix + eventsToolTitle(tc)
}

// eventsToolTitle 返回工具标题：agent 写的说明，没有时依次取审批中的命令文本、工具种类与“工具调用”；空白折叠为单个
// 空格，至多 200 个字符。
func eventsToolTitle(tc *kiro.ToolCallState) string {
	for _, candidate := range []string{tc.Title, tc.Command, tc.Kind} {
		if title := eventsOneLine(candidate, eventsMaxToolTitleRunes); title != "" {
			return title
		}
	}
	return eventsToolTitleFallback
}

// eventsStepStatus 把 Kiro 的工具状态映射为步骤状态（需求 13.2）：completed 与 failed 原样保留，pending、in_progress
// 与未知值为 running。
func eventsStepStatus(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "completed":
		return statusCompleted
	case "failed":
		return statusFailed
	}
	return statusRunning
}

// eventsInfoTitle 返回 session_info_update 携带的会话标题：顶层 title，没有时取 _meta.kiro.title。
func eventsInfoTitle(u kiro.SessionUpdate) string {
	if title := strings.TrimSpace(u.Title); title != "" {
		return title
	}
	return strings.TrimSpace(u.Meta.Kiro.Title)
}

// eventsRunAttachments 返回该 Turn 的 prompt 中图片的元数据（name、mime_type、kind=image，不含数据与路径，需求 11.7），
// 至多 eventsMaxAttachments 项；Turn 不在保留期内或没有图片时返回 nil。
func (a *Adapter) eventsRunAttachments(runID string) []map[string]any {
	t, ok := a.sm.Turn(runID)
	if !ok {
		return nil
	}
	atts := attachmentBlockMetadata(t.Snapshot().Prompt)
	if len(atts) > eventsMaxAttachments {
		atts = atts[:eventsMaxAttachments]
	}
	return atts
}

// ---- 终态事件 ----

// eventsBuildTerminal 按终态记录构造终态事件（见 terminalEvent），不读写缓存。liveTitle 是 Turn 期间看到的会话标题。
func (a *Adapter) eventsBuildTerminal(rec kiro.TurnRecord, liveTitle string) pluginbridge.PluginEvent {
	eventType, status, summary := eventRunFailed, statusFailed, ""
	switch rec.Status {
	case kiro.TurnCompleted:
		eventType, status, summary = eventRunCompleted, statusCompleted, eventsReplySummary(rec.Reply)
	case kiro.TurnInterrupted:
		eventType, status, summary = eventRunInterrupted, statusInterrupted, eventsSummaryInterrupted
	default:
		summary = a.eventsFailureReason(rec)
	}
	extra := map[string]any{payloadRunID: rec.RunID}
	if rec.StopReason != "" {
		extra[payloadStopReason] = eventsTruncate(rec.StopReason, eventsMaxToolKindRunes)
	}
	if status == statusFailed && rec.ErrorKind != kiro.ErrorKindNone {
		extra[payloadErrorKind] = string(rec.ErrorKind)
	}
	if rec.ProcessExited {
		extra[payloadProcessExited] = true
	}
	if hint := a.eventsTerminalHint(rec, liveTitle); hint != nil {
		extra[payloadSessionHint] = hint
	}
	// 详情按 Turn 结束之后的状态给出：不计随即收敛的审批，标题同 session_hint（detail.go 的 detailSnapshotAfterTurn，D14）。
	extra[payloadDetailSnapshot] = a.detailSnapshotAfterTurn(rec, liveTitle)
	if atts := a.eventsRunAttachments(rec.RunID); len(atts) > 0 {
		extra[attachmentMetadataKey] = atts
	}
	ev := a.sessionEvent(rec.SessionID, eventType, status, summary, extra)
	if rec.RunID != "" {
		ev.ID = rec.RunID + ":" + status
	}
	if !rec.EndedAt.IsZero() {
		ev.CreatedAt = rec.EndedAt.UTC()
	}
	return ev
}

// eventsFailureReason 返回 run.failed 的 summary：脱敏的中文原因（需求 14.5、14.6、14.12、4.8）。额度用尽、需要认证与会话
// 占用用 kiro 包的固定提示（额度用尽恰为“Kiro 账户本月用量已达上限，请升级套餐或下月再试”）；进程意外退出、refusal、
// max_tokens、max_turn_requests 与其他错误用 SessionManager 记录的原因，没有时由错误或 stopReason 补出。
func (a *Adapter) eventsFailureReason(rec kiro.TurnRecord) string {
	var held *kiro.SessionHeldElsewhereError
	switch {
	case rec.ProcessExited:
		return eventsOr(a.eventsReasonText(rec.Reason), eventsReasonProcessExited)
	case rec.ErrorKind == kiro.ErrorKindUsageLimitReached:
		return (&kiro.UsageLimitReachedError{}).Error()
	case rec.ErrorKind == kiro.ErrorKindAuthRequired:
		return (&kiro.AuthRequiredError{}).Error()
	case errors.As(rec.Err, &held):
		return held.Error()
	case rec.ErrorKind == kiro.ErrorKindSessionHeldElsewhere:
		return (&kiro.SessionHeldElsewhereError{}).Error()
	}
	if reason := a.eventsReasonText(rec.Reason); reason != "" {
		return reason
	}
	switch {
	case rec.Err != nil:
		return a.eventsReasonText(eventsFailedWithCausePrefix + rec.Err.Error())
	case rec.StopReason != "":
		return a.eventsReasonText(eventsFailedWithCausePrefix + "stopReason " + rec.StopReason)
	}
	return eventsSummaryFailed
}

// eventsReasonText 脱敏并截断一条失败原因。
func (a *Adapter) eventsReasonText(reason string) string {
	return eventsTruncate(strings.TrimSpace(a.red.Text(reason)), eventsMaxReasonRunes)
}

// eventsTerminalHint 返回终态事件的 session_hint：取缓存的会话记录，标题优先用 Turn 期间看到的 liveTitle，
// last_activity_at 不早于 Turn 结束的时间。没有缓存的记录时返回 nil：Hub 会用 session_hint 整条替换目录条目，缺少标题与
// cwd 的提示会把它们清空。
//
// metadata 按 Turn 结束之后的状态给出（设计决定 D13）：缓存的 status 可能是 Turn 进行中读到的 in_progress（session/list
// 报告本进程的运行状态），这次 Turn 仍待处理的审批要在 TurnEnded 之后才以 cancelled 收敛，二者都不计入；否则 Hub 的会话
// 目录在 Turn 结束后仍显示运行中或待审批，而带过 session_hint 之后的轮询只在标题不同时才推送，不会把它纠正过来。
func (a *Adapter) eventsTerminalHint(rec kiro.TurnRecord, liveTitle string) map[string]any {
	cached, ok := a.cachedSession(rec.SessionID)
	if !ok {
		return nil
	}
	if cached.SessionID == "" {
		cached.SessionID = rec.SessionID
	}
	if liveTitle != "" {
		cached.Title = liveTitle
	}
	if rec.EndedAt.After(cached.UpdatedAt) {
		cached.UpdatedAt = rec.EndedAt
	}
	cached.Status = ""
	hint := sessionHint(cached, "")
	hint[hintKeyMetadata] = a.hintMetadata(cached, rec.RunID)
	return hint
}

// ---- 本组的状态 ----

// eventsCachedTerminal 返回缓存的终态事件的副本；没有或已超过保留期时 ok 为 false。
func (a *Adapter) eventsCachedTerminal(runID string) (pluginbridge.PluginEvent, bool) {
	now := a.now()
	st := a.events
	st.mu.Lock()
	defer st.mu.Unlock()
	cur, ok := st.terminals[runID]
	if !ok || now.Sub(cur.stored) > a.turnRetention {
		return pluginbridge.PluginEvent{}, false
	}
	return eventsCloneEvent(cur.ev), true
}

// eventsStoreTerminal 缓存 runID 的终态事件并返回其副本；已有缓存时（并发构造）返回已缓存的一份。同时清理超过保留期的
// 终态事件，并移除该 Turn 的进行中状态。
func (a *Adapter) eventsStoreTerminal(runID string, ev pluginbridge.PluginEvent) pluginbridge.PluginEvent {
	now := a.now()
	st := a.events
	st.mu.Lock()
	defer st.mu.Unlock()
	delete(st.runs, runID)
	if cur, ok := st.terminals[runID]; ok && now.Sub(cur.stored) <= a.turnRetention {
		return eventsCloneEvent(cur.ev)
	}
	for id, t := range st.terminals {
		if now.Sub(t.stored) > a.turnRetention {
			delete(st.terminals, id)
		}
	}
	st.terminals[runID] = eventsTerminal{ev: eventsCloneEvent(ev), stored: now}
	return eventsCloneEvent(ev)
}

// eventsMarkStarted 记录 runID 已推送 run.started；第一次调用返回 true。
func (a *Adapter) eventsMarkStarted(runID string) bool {
	now := a.now()
	st := a.events
	st.mu.Lock()
	defer st.mu.Unlock()
	r := a.eventsRunLocked(runID, now)
	if r.started {
		return false
	}
	r.started = true
	return true
}

// eventsStarted 报告 runID 是否已推送 run.started（即该 Turn 已被受理）。
func (a *Adapter) eventsStarted(runID string) bool {
	st := a.events
	st.mu.Lock()
	defer st.mu.Unlock()
	r := st.runs[runID]
	return r != nil && r.started
}

// eventsNoteTitle 记下 Turn 期间看到的会话标题；title 为空时不做任何事。
func (a *Adapter) eventsNoteTitle(runID, title string) {
	if title == "" {
		return
	}
	now := a.now()
	st := a.events
	st.mu.Lock()
	defer st.mu.Unlock()
	a.eventsRunLocked(runID, now).title = title
}

// eventsRememberTitle 把插件 Turn 期间 Kiro 给出的会话标题写入会话记录缓存（sessions.go 的 rememberSession：取 cachedSession
// 的完整记录，只改 Title；之后读取的 session/list 以 Kiro 的结果为准）。Detail_Snapshot 的 title 取缓存的记录（detail.go）：
// 不更新时，Turn 期间与之后构造的详情仍带缓存中的旧标题（例如新建会话时按首条消息记下的暂定标题），Turn 结束之后才以
// cancelled 收敛的审批的 approval.resolve 会把 Hub 缓存详情的标题从终态事件给出的新标题改回旧值（设计决定 D14）。title 为空、
// 与缓存相同或没有缓存的记录（无法给出完整记录）时不做任何事。只短暂持有会话列表组的锁，可以在钩子中调用。
func (a *Adapter) eventsRememberTitle(sessionID, title string) {
	if title == "" {
		return
	}
	rec, ok := a.cachedSession(sessionID)
	if !ok || rec.Title == title {
		return
	}
	rec.Title = title
	a.rememberSession(rec)
}

// eventsRunTitle 返回 Turn 期间看到的最新会话标题；没有时为空串。
func (a *Adapter) eventsRunTitle(runID string) string {
	st := a.events
	st.mu.Lock()
	defer st.mu.Unlock()
	if r := st.runs[runID]; r != nil {
		return r.title
	}
	return ""
}

// eventsRunLocked 返回 runID 的进行中状态，没有时新建，并回收超过 eventsRunMaxAge 的旧状态。调用方持有 a.events.mu。
func (a *Adapter) eventsRunLocked(runID string, now time.Time) *eventsRun {
	st := a.events
	r := st.runs[runID]
	if r == nil {
		for id, old := range st.runs {
			if now.Sub(old.created) > eventsRunMaxAge {
				delete(st.runs, id)
			}
		}
		r = &eventsRun{created: now}
		st.runs[runID] = r
	}
	return r
}

// ---- 大小控制 ----

// eventsFit 检查 ev 按线协议编码后的大小（bridgeserver.MarshalWire），不小于 eventsEncodedBudget 或无法编码时依次省略
// detail_snapshot、attachments、text 与 tool；仍然不行时只保留必含的键并截断 summary。省略时记录中文日志。ev.Payload
// 必须是调用方自己的 map（sessionEvent 新建的）。
func (a *Adapter) eventsFit(ev pluginbridge.PluginEvent) pluginbridge.PluginEvent {
	size, ok := eventsEncodedSize(ev)
	if ok {
		return ev
	}
	for _, key := range []string{payloadDetailSnapshot, attachmentMetadataKey, payloadText, payloadTool} {
		if _, present := ev.Payload[key]; !present {
			continue
		}
		delete(ev.Payload, key)
		if size, ok = eventsEncodedSize(ev); ok {
			a.log.Warn(msgEventsTrimmed, redact.String("event_type", ev.Type), redact.Int("bytes", size))
			return ev
		}
	}
	kept := make(map[string]any, 5)
	for _, key := range []string{payloadSessionID, payloadNativeSession, payloadRunID, payloadApprovalRequestID, payloadSessionHint} {
		if value, present := ev.Payload[key]; present {
			kept[key] = value
		}
	}
	ev.Payload = kept
	ev.Summary = eventsTruncate(ev.Summary, eventsSummaryRunes)
	size, _ = eventsEncodedSize(ev)
	a.log.Warn(msgEventsTrimmed, redact.String("event_type", ev.Type), redact.Int("bytes", size))
	return ev
}

// eventsEncodedSize 返回 ev 按线协议编码后的字节数，以及它是否能编码且小于 eventsEncodedBudget。
func eventsEncodedSize(ev pluginbridge.PluginEvent) (int, bool) {
	data, err := bridgeserver.MarshalWire(ev)
	if err != nil {
		return 0, false
	}
	return len(data), len(data) < eventsEncodedBudget
}

// ---- 辅助 ----

// eventsPrefix 返回 s 的前 n 个字符（rune），不加省略号；只扫描前 n 个字符，长回复也不必整段遍历。
func eventsPrefix(s string, n int) string {
	if n <= 0 {
		return ""
	}
	count := 0
	for pos := range s {
		if count == n {
			return s[:pos]
		}
		count++
	}
	return s
}

// eventsTruncate 把 s 截断到 n 个字符以内，截断时以省略号结尾（同 truncateText，但只扫描前 n 个字符）。
func eventsTruncate(s string, n int) string {
	head := eventsPrefix(s, n)
	if len(head) == len(s) {
		return s
	}
	return eventsPrefix(head, n-1) + "…"
}

// eventsOneLine 把 s 的空白折叠为单个空格并去掉首尾空白，结果至多 n 个字符。
func eventsOneLine(s string, n int) string {
	return eventsTruncate(strings.Join(strings.Fields(eventsPrefix(s, 4*n)), " "), n)
}

// eventsOr 返回 s，为空时返回 fallback。
func eventsOr(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

// eventsIsNil 报告 v 是否为 nil 或装着 nil 的 map、切片、指针等。
func eventsIsNil(v any) bool {
	if v == nil {
		return true
	}
	switch rv := reflect.ValueOf(v); rv.Kind() {
	case reflect.Map, reflect.Slice, reflect.Pointer, reflect.Interface, reflect.Func, reflect.Chan:
		return rv.IsNil()
	}
	return false
}

// eventsCloneEvent 返回 ev 的副本：Payload 中的 map 与切片逐层复制，其余值共享（字符串、数字等不可变值）。
func eventsCloneEvent(ev pluginbridge.PluginEvent) pluginbridge.PluginEvent {
	ev.Payload = eventsCloneMap(ev.Payload)
	return ev
}

func eventsCloneMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for key, value := range m {
		out[key] = eventsCloneValue(value)
	}
	return out
}

func eventsCloneValue(v any) any {
	switch typed := v.(type) {
	case map[string]any:
		return eventsCloneMap(typed)
	case []any:
		if typed == nil {
			return typed
		}
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = eventsCloneValue(item)
		}
		return out
	case []map[string]any:
		if typed == nil {
			return typed
		}
		out := make([]map[string]any, len(typed))
		for i, item := range typed {
			out[i] = eventsCloneMap(item)
		}
		return out
	case map[string]string:
		if typed == nil {
			return typed
		}
		out := make(map[string]string, len(typed))
		for key, value := range typed {
			out[key] = value
		}
		return out
	case []string:
		if typed == nil {
			return typed
		}
		out := make([]string, len(typed))
		copy(out, typed)
		return out
	}
	return v
}
