package adapter

// 本文件实现 adapter.readHistoryStream 与实时历史流（任务 25.1；设计 History Reading 与 Hub 0.1.24 Integration
// Constraints；需求 9.7、11.7、17.1–17.11）。正文的读取（加载、带游标翻页与释放计数）在 body.go 的 readSessionBody
// （任务 20.2），本文件在其上组装 Turn 并推送 history.stream 事件。
//
// 流程：ReadHistoryStream 立即返回 channel，其余工作在后台进行。
//  1. 以 readSessionBody 读取正文，凑够 N 个 Turn（N 为 Limit 与 20 中的较小值，Limit 小于 1 时为 20）或到达会话开头
//     即停，以 Hub_Response_Deadline 为上限；返回时计数已释放，没有其他使用者时会话已关闭（需求 9.7、17.10）。
//  2. 按从新到旧推送最近 N 个 Turn，每个 Turn 一个 source 为 initial、operation 为 append、Revision 为 1 的 turn 事件；
//     随后 Live 为 false 时推 end 并结束，为 true 时推 page_end 并进入实时阶段（需求 17.1、17.2）。读取失败时推送含
//     中文原因与 retryable 的 error 事件并结束（需求 17.7、17.8）。
//  3. 实时阶段：钩子 historyLiveUpdate 与 historyTurnEnded 只在内存中记下哪个插件 Turn 有变化并唤醒该流；流的
//     goroutine 取 Turn 的快照组装 Turn，可见内容变化时推送 source 为 live 的 turn 事件：本流没有推送过的 Turn 用
//     append，推送过的用 replace，同一 Turn 的 Revision 严格递增（需求 17.5）。相邻两次推送至少间隔
//     historyLiveInterval，Turn 结束时立即推送，因此变化后 1 秒内送达。回放从不经过钩子，之后的 send 重新加载会话时
//     不会重复推送。
//  4. cancelHistoryStream（bridgeserver 取消流的 context）或 adapter.close 时立即停止推送并关闭 channel，进行中的读取
//     随 context 结束并释放计数（需求 17.9）。
//
// Turn 的组织（需求 17.3、17.6、11.7）：一条用户消息（同一 messageId 的文本与图片内容块，图片只带 name、mime_type 与
// kind=image 的元数据，放在 metadata.attachments）加一条助手消息：正文为回复片段的拼接（不含 agent_thought_chunk），
// Progress 的步骤是按 toolCallId 合并的工具调用（Kind 为 tool、CallID 为 toolCallId，含标题、状态与输出）。插件发起的
// Turn（正文中带 Run_ID 的 prompt 条目，以及实时阶段）取 SessionManager 的 Turn 快照组装，两种来源得到相同的形状。
//
// 引导消息（CONTRACT 的“Kiro CLI 3.8.0 复核”）：Kiro 自带客户端在 Turn 进行中经 _session/steer 投递的引导消息（source
// 为 steer 的用户消息）并入当前 Turn，不开始新 Turn，也不改变 TurnID 与 OrderKey：它的文本是助手消息 Progress 中 Kind
// 为 status 的步骤（标题为“用户追加：”加折叠成一行的文本，Detail 为全文，与工具输出一样受截断规则约束），和工具步骤
// 按出现顺序排列；其中的图片（实测没有）与用户消息的图片一样只带元数据。Turn 结束后写入的边界标记（文本为空）被跳过。
// 正文开头的引导消息属于窗口之前的 Turn，与其他没有用户消息的开头一样处理，继续向前翻页即可读到完整的 Turn。
//
// TurnID 与 OrderKey（需求 17.4）：TurnID 为用户消息的 messageId（插件 Turn 为 user_message_id_assigned 分配的 ID，
// 与之后回放中的 messageId 相同）；OrderKey 为 Turn 开始时间（turn_start 的 timestamp，实时与回放相同；没有时取用户
// 消息的时间）的 Unix 毫秒数，补零到 16 位，按字符串与数值排序都是时间顺序。同一流中一个 Turn 的 TurnID 与 OrderKey
// 一经推送就不再改变。插件 Turn 的用户消息 ID 与 turn_start 时间取自 SessionManager 的 Turn 快照：两者与回复在读取
// goroutine 中按到达顺序同步记下，不取决于钩子分发的先后；钩子记下的 turn_start 时间只作后备。
//
// 合成收尾（需求 17.11）：Synthetic_Closure 条目被跳过，以它收尾的 Turn 保持进行中（工具保持各自的状态），正文附
// “（可能仍在其他客户端进行）”，metadata 另有 possibly_running_elsewhere。
//
// 大小：Hub 读取插件 stdout 的单行上限为 2 MiB。工具输出先截到 historyMaxDetailRunes 个字符；整个 turn 事件编码后
// 仍不小于 historyEventBudget 时，按比例截短消息正文与工具输出，再省略较早的工具步骤，截断处标注“内容过长，已截断”，
// 消息的 metadata.truncated 为 true。图片按删去数据后的大小计入。

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/bridgeserver"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

// history.stream 事件与历史消息的取值。
const (
	historyEventTurn      = "turn"
	historyEventPageEnd   = "page_end"
	historyEventEnd       = "end"
	historyEventError     = "error"
	historySourceInitial  = "initial"
	historySourceLive     = "live"
	historyOpAppend       = "append"
	historyOpReplace      = "replace"
	historyRoleUser       = "user"
	historyRoleAssistant  = "assistant"
	historyMessageText    = "text"
	historyStepKindTool   = "tool"
	historyStepKindStatus = "status" // 引导消息的步骤（SDK 与 Hub 的步骤种类之一）
)

// 上限与时间。
const (
	// historyMaxTurns 是 Hub 请求的历史窗口上限（需求 17.1）。
	historyMaxTurns = 20
	// historyLiveInterval 是同一历史流相邻两次实时推送的最小间隔：回复片段很碎（实测 4 秒 179 个），逐个推送会让整个
	// Turn 反复重发。Turn 结束时不受它限制。
	historyLiveInterval = 200 * time.Millisecond
	// historyLiveSettle 是实时阶段新 Turn 等待用户消息 ID 与 turn_start 的最长时间：两者到达之后 TurnID 与 OrderKey 才与
	// 之后的回放一致（实测分别在 20 与 49 毫秒内到达）；回复或工具调用先到时不再等待：Kiro 在回复之前发出两者，快照按
	// 到达顺序记下更新，快照中已有回复时两者也已在其中。
	historyLiveSettle = 300 * time.Millisecond
	// historyEventBudget 是单个 turn 事件编码成 history.stream 行之后的字节上限：bridgeserver 写出的行必须小于 2 MiB，
	// 这里留出 64 KiB 余量（流 ID 由 bridgeserver 生成时更长）。
	historyEventBudget = bridgeserver.MaxLineBytes - 64<<10
	// historyMaxTitleRunes 是工具标题的字符上限；historyMaxDetailRunes 是单个工具输出的字符上限。
	historyMaxTitleRunes  = 200
	historyMaxDetailRunes = 4000
	// historyMaxErrorRunes 是 error 事件中原因的字符上限。
	historyMaxErrorRunes = 1000
	// historyFitFloorRunes 与 historyFitRounds 是按比例截短时每段至少保留的字符数与最多的轮数。
	historyFitFloorRunes = 256
	historyFitRounds     = 8
)

// 历史中的中文说明。
const (
	historyNoteElsewhere     = "（可能仍在其他客户端进行）"
	historyTruncatedMark     = "…（内容过长，已截断）"
	historyToolFallbackTitle = "工具调用"
	historySteerTitle        = "用户追加：" // 引导消息步骤的标题前缀，后接折叠成一行的文本
	historyErrorFallback     = "读取会话历史失败"
	// historyWhat 是同步返回的错误中的操作名。
	historyWhat = "读取会话历史"
)

// HistoryMessage.Metadata 的键（snake_case）：truncated 与 omitted_count 在 Hub 转发给 Remote_Client 的白名单中；
// possibly_running_elsewhere 供结构化的使用方识别合成收尾（Hub 0.1.24 不转发它，说明同时写在正文中）。
const (
	historyMetaTruncated = "truncated"
	historyMetaOmitted   = "omitted_count"
	historyMetaElsewhere = "possibly_running_elsewhere"
)

// historyMsgTrimmed 是 turn 事件过大、截断了部分内容时的日志。
const historyMsgTrimmed redact.Message = "历史流的 turn 事件接近 2 MiB 单行上限，已截断部分内容"

// historyState 是历史流组的状态：进行中的全部历史流（closeHistoryStreams 结束它们），以及按会话 ID 登记的 Live 历史流
// （钩子据此唤醒它们）。每个流已推送 Turn 的 Revision 记在流自己的 historyRun 中。
type historyState struct {
	mu      sync.Mutex
	closed  bool
	streams map[*historyStream]struct{}
	live    map[string]map[*historyStream]struct{}
}

func newHistoryState() *historyState {
	return &historyState{streams: map[*historyStream]struct{}{}, live: map[string]map[*historyStream]struct{}{}}
}

// historyStream 是一个历史流。
type historyStream struct {
	sessionID string
	streamID  string
	limit     int
	live      bool
	// ctx 派生自 bridgeserver 交来的流 context：cancelHistoryStream、adapter.close 或流结束时取消。
	ctx    context.Context
	cancel context.CancelFunc
	out    chan pluginbridge.HistoryStreamEvent
	// wake 唤醒实时阶段的 goroutine（容量 1，满时丢弃）。
	wake chan struct{}

	mu   sync.Mutex
	runs map[string]*historyRun // 键为 Run_ID
}

// historyRun 是 Live 历史流中一个插件 Turn 的状态。
type historyRun struct {
	firstSeen time.Time // 钩子第一次报告变化的时间（historyLiveSettle 从这里计时）
	startAt   time.Time // turn_start 的 timestamp：钩子或初始读取看到，没有时为零值；快照的 KiroStartedAt 优先于它
	dirty     bool      // 有尚未处理的变化
	final     bool      // Turn 已结束：立即推送，不受 historyLiveInterval 限制
	done      bool      // 终态已推送（或 Turn 被拒绝），不再推送
	pushed    bool      // 本流已推送过它：之后用 replace
	turnID    string
	orderKey  string
	revision  int64
	signature [sha256.Size]byte // 最近一次推送的可见内容
}

// poke 唤醒实时阶段的 goroutine，不阻塞。
func (st *historyStream) poke() {
	select {
	case st.wake <- struct{}{}:
	default:
	}
}

// send 推送一个事件；流的 context 已结束时返回 false，不再推送。
func (st *historyStream) send(ev pluginbridge.HistoryStreamEvent) bool {
	if st.ctx.Err() != nil {
		return false
	}
	select {
	case st.out <- ev:
		return true
	case <-st.ctx.Done():
		return false
	}
}

// ReadHistoryStream 实现 adapter.readHistoryStream（需求 17.1–17.11）：校验会话 ID 后立即返回 channel，读取与推送在后台
// 进行（见文件开头）。ctx 是 bridgeserver 的流 context，没有 28 秒期限，cancelHistoryStream 时取消；adapter.close 之后
// 返回插件正在关闭的错误。
func (a *Adapter) ReadHistoryStream(ctx context.Context, session pluginbridge.NativeSession, req pluginbridge.HistoryStreamRequest) (<-chan pluginbridge.HistoryStreamEvent, error) {
	sessionID := sessionIDOf(session)
	if sessionID == "" {
		return nil, invalidParams("读取历史缺少会话 ID（native_session_id）")
	}
	sctx, cancel := context.WithCancel(ctx)
	st := &historyStream{
		sessionID: sessionID,
		streamID:  req.StreamID,
		limit:     historyLimit(req.Limit),
		live:      req.Live,
		ctx:       sctx,
		cancel:    cancel,
		out:       make(chan pluginbridge.HistoryStreamEvent),
		wake:      make(chan struct{}, 1),
		runs:      map[string]*historyRun{},
	}
	if !a.history.add(st) {
		cancel()
		return nil, a.mapError(kiro.ErrSessionManagerClosed, historyWhat)
	}
	go a.historyServe(st)
	return st.out, nil
}

// historyLimit 返回要推送的 Turn 数 N：Limit 与 20 中的较小值，Limit 小于 1 时为 20（需求 17.1）。
func historyLimit(limit int) int {
	if limit < 1 || limit > historyMaxTurns {
		return historyMaxTurns
	}
	return limit
}

// historyServe 是历史流的 goroutine：初始读取与推送，Live 时再进入实时阶段。返回时登记已撤销、channel 已关闭。
func (a *Adapter) historyServe(st *historyStream) {
	stop := context.AfterFunc(a.life, st.cancel) // adapter.close 也结束它（closeHistoryStreams 之外的保险）
	defer close(st.out)
	defer a.history.remove(st)
	defer st.cancel()
	defer stop()

	events, err := a.historyInitial(st)
	if st.ctx.Err() != nil {
		return
	}
	if err != nil {
		st.send(a.historyErrorEvent(st, err))
		return
	}
	for _, ev := range events {
		if !st.send(ev) {
			return
		}
	}
	if !st.live {
		st.send(pluginbridge.HistoryStreamEvent{StreamID: st.streamID, Type: historyEventEnd, Source: historySourceInitial})
		return
	}
	if !st.send(pluginbridge.HistoryStreamEvent{StreamID: st.streamID, Type: historyEventPageEnd, Source: historySourceInitial}) {
		return
	}
	a.historyLiveLoop(st)
}

// historyInitial 读取正文并返回初始的 turn 事件（从新到旧）。读取在另一个 goroutine 中进行：流的 context 结束时立即
// 返回，读取随之结束并自行释放计数（迟到的加载由 SessionManager 关闭），流不必等它。
func (a *Adapter) historyInitial(st *historyStream) ([]pluginbridge.HistoryStreamEvent, error) {
	type result struct {
		body sessionBody
		err  error
	}
	done := make(chan result, 1)
	go func() {
		ctx, cancel := a.withTimeout(st.ctx, a.responseDeadline)
		defer cancel()
		body, err := a.readSessionBody(ctx, st.sessionID, func(entries []kiro.TranscriptEntry) bool {
			return historyCountTurns(entries) >= st.limit
		})
		done <- result{body, err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			return nil, r.err
		}
		return a.historyInitialEvents(st, r.body), nil
	case <-st.ctx.Done():
		return nil, st.ctx.Err()
	}
}

// historyInitialEvents 把正文组装成最近 N 个 Turn 的 turn 事件，从新到旧，Revision 都为 1。正文中带 Run_ID 的插件 Turn
// 取 SessionManager 的快照组装（与实时阶段相同）；Live 时把它们登记到流中，之后的变化以 replace 推送。
func (a *Adapter) historyInitialEvents(st *historyStream, body sessionBody) []pluginbridge.HistoryStreamEvent {
	segs := historySelect(body.Entries, historySegments(body.Entries), st.limit, body.Complete)
	events := make([]pluginbridge.HistoryStreamEvent, 0, len(segs))
	used := map[string]bool{}
	for i := len(segs) - 1; i >= 0; i-- {
		d := historyEntriesData(body.Entries[segs[i].start:segs[i].end])
		ended := true
		if d.runID != "" {
			if snap, ok := a.historyTurnSnapshot(st.sessionID, d.runID); ok {
				if snap.Ended && snap.Record.Refused {
					continue // 受理之前就被拒绝的 prompt 不是会话中的 Turn
				}
				// turn_start 的时间依次取快照（随更新同步记下，可能比读到的正文新）、正文与钩子记下的时间。
				startAt := historyFirstTime(snap.KiroStartedAt, d.startAt, st.runStart(d.runID))
				d, ended = historySnapshotData(snap, startAt), snap.Ended
			}
		}
		turnID, orderKey := historyTurnKey(&d)
		turnID = historyUniqueID(used, turnID)
		turn := historyBuildTurn(&d, turnID, orderKey)
		turn.Revision = 1
		if st.live && d.runID != "" {
			st.register(d.runID, turnID, orderKey, historySignature(turn), d.startAt, ended, a.now())
		}
		events = append(events, a.historyTurnEvent(st, historySourceInitial, historyOpAppend, turn))
	}
	return events
}

// historyTurnSnapshot 返回插件 Turn 的快照：按 Run_ID 查找（进行中或保留期内），prompt 尚未开始写出时取会话的
// Active_Turn。
func (a *Adapter) historyTurnSnapshot(sessionID, runID string) (kiro.TurnSnapshot, bool) {
	if t, ok := a.sm.Turn(runID); ok {
		return t.Snapshot(), true
	}
	if t, ok := a.sm.ActiveTurn(sessionID); ok && t.RunID() == runID {
		return t.Snapshot(), true
	}
	return kiro.TurnSnapshot{}, false
}

// historyTurnEvent 返回 turn 事件，必要时截短到 historyEventBudget 以内并记录日志。
func (a *Adapter) historyTurnEvent(st *historyStream, source, op string, turn pluginbridge.HistoryTurn) pluginbridge.HistoryStreamEvent {
	ev := pluginbridge.HistoryStreamEvent{StreamID: st.streamID, Type: historyEventTurn, Source: source, Operation: op, Turn: &turn}
	if size, trimmed := historyFit(st.streamID, &ev); trimmed {
		a.log.Warn(historyMsgTrimmed, redact.String("stream_id", st.streamID), redact.Int("bytes", size))
	}
	return ev
}

// historyErrorEvent 返回读取失败的 error 事件（需求 17.7、17.8）：原因是映射后的中文说明（会话占用时为需求 9.4 的提示），
// 去掉 control_target_stale: 前缀并脱敏；retryable 见 historyRetryable。
func (a *Adapter) historyErrorEvent(st *historyStream, err error) pluginbridge.HistoryStreamEvent {
	text := strings.TrimSpace(err.Error())
	if isStaleTarget(err) {
		text = strings.TrimSpace(strings.TrimPrefix(text, staleTargetPrefix))
	}
	text = truncateText(a.red.Text(text), historyMaxErrorRunes)
	if text == "" {
		text = historyErrorFallback
	}
	return pluginbridge.HistoryStreamEvent{StreamID: st.streamID, Type: historyEventError, Source: historySourceInitial,
		Error: text, Retryable: historyRetryable(err)}
}

// historyRetryable 报告读取失败之后是否值得重试：会话不存在、所需方法未公布与插件正在关闭时为 false；其余（超时、连接
// 断开、会话正被其他 Kiro 客户端使用、需要登录等，处理之后重试即可）为 true。
func historyRetryable(err error) bool {
	var notAdv *kiro.NotAdvertisedError
	switch {
	case isStaleTarget(err), errors.As(err, &notAdv), errors.Is(err, kiro.ErrSessionManagerClosed):
		return false
	}
	return true
}

// ---- 正文分段 ----

// historySegment 是一个 Turn 在正文中的条目范围 entries[start:end]。
type historySegment struct {
	start, end int
	// user 为 true 表示以用户消息开头；只有正文开头的一段可能没有用户消息（窗口之前的 Turn 的后半段，可能以引导消息
	// 开头）。
	user bool
}

// historySegments 把正文切分为 Turn：每条用户消息开始一个新 Turn（同一 messageId 或同一次插件 prompt 的相邻内容块
// 属于同一条消息），之后的条目归入该 Turn。Synthetic_Closure 与引导消息（source 为 steer）不开始新 Turn，引导消息
// 归入它之前的 Turn；引导边界标记被跳过，不影响分段。
func historySegments(entries []kiro.TranscriptEntry) []historySegment {
	var segs []historySegment
	key, inUser := "", false
	for i := range entries {
		e := &entries[i]
		switch {
		case e.Update.IsSteeringBoundary():
			continue
		case e.Update.SessionUpdate == kiro.UpdateUserMessageChunk && !e.SyntheticClosure && !e.Update.IsSteer():
			k := historyUserKey(e)
			if len(segs) == 0 || !inUser || k != key {
				segs = append(segs, historySegment{start: i, user: true})
			}
			key, inUser = k, true
		default:
			if len(segs) == 0 {
				segs = append(segs, historySegment{start: i})
			}
			inUser = false
		}
		segs[len(segs)-1].end = i + 1
	}
	return segs
}

// historyUserKey 返回用户消息内容块所属消息的标识：插件 prompt 的条目按 Run_ID（user_message_id_assigned 之前没有
// messageId），其余按 messageId。
func historyUserKey(e *kiro.TranscriptEntry) string {
	if e.Prompt {
		return "run:" + e.RunID
	}
	return "msg:" + e.Update.Meta.Kiro.MessageID
}

// historyCountTurns 返回正文中以用户消息开头的 Turn 数：达到 N 时最近的 N 个 Turn 都已完整（窗口按消息边界对齐）。
// 窗口从引导消息开始时，开头一段属于更早的 Turn，不计入，读取会继续向前翻页。
func historyCountTurns(entries []kiro.TranscriptEntry) int {
	n := 0
	for _, s := range historySegments(entries) {
		if s.user {
			n++
		}
	}
	return n
}

// historySelect 返回最近的 limit 个 Turn（从旧到新）。开头没有用户消息的一段（包括从引导消息开始的一段）只在正文已
// 到达会话开头、且有可见内容时保留，否则它是被窗口截断的 Turn。
func historySelect(entries []kiro.TranscriptEntry, segs []historySegment, limit int, complete bool) []historySegment {
	kept := make([]historySegment, 0, len(segs))
	for i, s := range segs {
		if s.user || (i == 0 && complete && historyVisible(entries[s.start:s.end])) {
			kept = append(kept, s)
		}
	}
	if len(kept) > limit {
		kept = kept[len(kept)-limit:]
	}
	return kept
}

// historyVisible 报告条目中是否有组装后可见的内容：回复文本、工具调用或有文本的引导消息（Synthetic_Closure 与引导
// 边界标记除外）。
func historyVisible(entries []kiro.TranscriptEntry) bool {
	for i := range entries {
		e := &entries[i]
		if e.SyntheticClosure {
			continue
		}
		switch c := e.Update.Content; e.Update.SessionUpdate {
		case kiro.UpdateAgentMessageChunk:
			if c != nil && c.Type == kiro.ContentTypeText && c.Text != "" {
				return true
			}
		case kiro.UpdateToolCall, kiro.UpdateToolCallUpdate:
			if e.Update.ToolCallID != "" {
				return true
			}
		case kiro.UpdateUserMessageChunk:
			if e.Update.IsSteer() && !e.Update.IsSteeringBoundary() && c != nil && c.Type == kiro.ContentTypeText &&
				strings.TrimSpace(c.Text) != "" {
				return true
			}
		}
	}
	return false
}

// ---- Turn 的组装 ----

// historyTurnData 是组装一个 Turn 所需的内容，取自正文条目（historyEntriesData）或插件 Turn 的快照
// （historySnapshotData）。
type historyTurnData struct {
	runID      string // 插件发起的 Turn 的 Run_ID；回放与历史中的 Turn 为空
	userID     string // 用户消息的 messageId；没有时为空
	fallbackID string // 没有用户消息 ID 与 Run_ID 时派生 TurnID 用的标识（该段第一条带 messageId 的条目）
	hasUser    bool
	userText   string
	userBlocks []kiro.ContentBlock // 用户消息中的图片内容块（数据已删去）
	userAt     time.Time           // 用户消息的时间（插件 Turn 为登记 Turn 的时间）
	startAt    time.Time           // turn_start 的 timestamp
	firstAt    time.Time           // 该段最早与最晚的 timestamp
	lastAt     time.Time
	endedAt    time.Time
	reply      string // 回复片段的拼接，不含思考（需求 17.6）
	tools      []historyTool
	steers     []historySteer // 并入该 Turn 的引导消息，按出现顺序
	status     string         // statusRunning、statusCompleted、statusInterrupted 或 statusFailed
	elsewhere  bool           // 以 Synthetic_Closure 收尾：可能仍在其他客户端进行（需求 17.11）
}

// historySteer 是并入 Turn 的一条引导消息（source 为 steer 的用户消息）。只有正文条目有它：插件 Turn 期间会话由插件
// 持有，其他客户端无法 steer。
type historySteer struct {
	id    string // messageId（实测形如 steer-<uuid>）
	texts []string
	at    time.Time
	after int // 它之前已出现的工具调用数：组装时排在这些工具步骤之后
}

// historyTool 是按 toolCallId 合并的一次工具调用。
type historyTool struct {
	id      string
	title   string // agent 写的说明
	command string // 审批请求中的命令文本（只有插件 Turn 的快照有）
	kind    string
	status  string // Kiro 的 pending、in_progress、completed 或 failed
	output  string
	at      time.Time
}

// historyEntriesData 由一个 Turn 的正文条目得到组装所需的内容：跳过 Synthetic_Closure、引导边界标记与思考片段，工具调用按
// toolCallId 合并（与 kiro.ToolCallState 的合并规则相同），引导消息另记（historySteer，不算用户消息），状态取 turn_end
// 的 stopReason，没有时取 turn_completion 的 status。
func historyEntriesData(entries []kiro.TranscriptEntry) historyTurnData {
	var (
		d                historyTurnData
		texts            []string
		reply            strings.Builder
		index            = map[string]int{}
		ended            bool
		stop, completion string
	)
	for i := range entries {
		e := &entries[i]
		u := &e.Update
		k := &u.Meta.Kiro
		if e.SyntheticClosure {
			d.elsewhere = true
			continue
		}
		if u.IsSteeringBoundary() {
			continue // 不影响 Turn 的内容、时间与 TurnID
		}
		at := historyTime(k.Timestamp)
		if !at.IsZero() {
			if d.firstAt.IsZero() {
				d.firstAt = at
			}
			if at.After(d.lastAt) {
				d.lastAt = at
			}
		}
		if d.fallbackID == "" {
			d.fallbackID = k.MessageID
		}
		switch u.SessionUpdate {
		case kiro.UpdateUserMessageChunk:
			if u.IsSteer() {
				historyAddSteer(&d, k.MessageID, at, u.Content) // 引导消息不是该 Turn 的用户消息
				break
			}
			d.hasUser = true
			if e.Prompt && d.runID == "" {
				d.runID = e.RunID
			}
			if d.userID == "" {
				d.userID = k.MessageID
			}
			if d.userAt.IsZero() {
				d.userAt = at
			}
			if c := u.Content; c != nil && c.Type == kiro.ContentTypeText {
				texts = append(texts, c.Text)
			} else if c != nil && c.Type == kiro.ContentTypeImage {
				d.userBlocks = append(d.userBlocks, *c)
			}
		case kiro.UpdateAgentMessageChunk:
			if c := u.Content; c != nil && c.Type == kiro.ContentTypeText {
				reply.WriteString(c.Text)
			}
		case kiro.UpdateToolCall, kiro.UpdateToolCallUpdate:
			if u.ToolCallID == "" {
				continue
			}
			j, ok := index[u.ToolCallID]
			if !ok {
				j = len(d.tools)
				index[u.ToolCallID] = j
				d.tools = append(d.tools, historyTool{id: u.ToolCallID, at: at})
			}
			historyMergeTool(&d.tools[j], u)
		case kiro.UpdateSessionInfo:
			switch k.Kind {
			case kiro.InfoTurnStart:
				if d.startAt.IsZero() {
					d.startAt = at
				}
			case kiro.InfoTurnEnd:
				ended, stop = true, k.StopReason
				if !at.IsZero() {
					d.endedAt = at
				}
			case kiro.InfoTurnCompletion:
				completion = k.Status
			}
		}
	}
	d.userText = strings.Join(texts, "\n")
	d.reply = reply.String()
	switch {
	case d.elsewhere:
		d.status = statusRunning
	case ended:
		d.status = historyStopStatus(stop)
	case completion != "":
		d.status = historyCompletionStatus(completion)
	case d.runID != "":
		d.status = statusRunning // 插件 Turn 的快照不可用时（不应发生）按进行中处理
	default:
		d.status = statusCompleted
	}
	return d
}

// historyAddSteer 把引导消息的一个内容块记入 d：与上一条引导消息的 messageId 相同时并入它，否则新起一条，记下它之前
// 已出现的工具调用数。文本块记为引导消息的文本；图片块（数据已删去）与用户消息的图片一样只作为元数据列在用户消息中。
func historyAddSteer(d *historyTurnData, messageID string, at time.Time, c *kiro.ContentBlock) {
	n := len(d.steers)
	if n == 0 || messageID == "" || d.steers[n-1].id != messageID {
		d.steers = append(d.steers, historySteer{id: messageID, at: at, after: len(d.tools)})
		n++
	}
	switch {
	case c == nil:
	case c.Type == kiro.ContentTypeText:
		d.steers[n-1].texts = append(d.steers[n-1].texts, c.Text)
	case c.Type == kiro.ContentTypeImage:
		d.userBlocks = append(d.userBlocks, *c)
	}
}

// historyMergeTool 把一条工具调用更新并入 t：非空的标题、种类与状态覆盖之前的值，带输出的更新替换之前的输出。
func historyMergeTool(t *historyTool, u *kiro.SessionUpdate) {
	if u.Title != "" {
		t.title = u.Title
	}
	if u.Kind != "" {
		t.kind = u.Kind
	}
	if u.Status != "" {
		t.status = u.Status
	}
	if len(u.ToolContent) > 0 {
		t.output = historyToolOutput(u.ToolContent)
	}
}

// historyToolOutput 返回工具输出中的文本（多段以换行连接）；图片与其他类型的内容被跳过。
func historyToolOutput(content []kiro.ToolCallContent) string {
	var parts []string
	for _, c := range content {
		if b := c.Content; b != nil && b.Type == kiro.ContentTypeText && b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// historySnapshotData 由插件 Turn 的快照得到组装所需的内容：用户消息是发出的 prompt（Kiro 不回显用户消息），回复与工具
// 调用是 SessionManager 合并的结果，状态取终态记录。startAt 是 turn_start 的 timestamp：调用方优先取快照的
// KiroStartedAt，没有时取正文或钩子记下的时间。
func historySnapshotData(snap kiro.TurnSnapshot, startAt time.Time) historyTurnData {
	d := historyTurnData{
		runID:   snap.RunID,
		userID:  snap.UserMessageID,
		hasUser: true,
		userAt:  snap.StartedAt,
		startAt: startAt,
		firstAt: snap.StartedAt,
		reply:   snap.Reply,
		status:  statusRunning,
	}
	var texts []string
	for _, b := range snap.Prompt {
		switch b.Type {
		case kiro.ContentTypeText:
			texts = append(texts, b.Text)
		case kiro.ContentTypeImage:
			d.userBlocks = append(d.userBlocks, b)
		}
	}
	d.userText = strings.Join(texts, "\n")
	for _, tc := range snap.Tools {
		d.tools = append(d.tools, historyTool{id: tc.ToolCallID, title: tc.Title, command: tc.Command, kind: tc.Kind,
			status: tc.Status, output: historyToolOutput(tc.Content)})
	}
	if snap.Ended {
		d.status = historyRecordStatus(snap.Record)
		d.endedAt, d.lastAt = snap.Record.EndedAt, snap.Record.EndedAt
	}
	return d
}

// historyStopStatus 把 turn_end 的 stopReason 映射为 Turn 的状态：end_turn（或缺失）为 completed，cancelled 为
// interrupted，其余（refusal、max_tokens、max_turn_requests、error 等）为 failed。
func historyStopStatus(stop string) string {
	switch stop {
	case "", kiro.StopReasonEndTurn:
		return statusCompleted
	case kiro.StopReasonCancelled:
		return statusInterrupted
	}
	return statusFailed
}

// historyCompletionStatus 把 turn_completion 的 status 映射为 Turn 的状态：aborted 为 interrupted，failed 为 failed，其余
// （success 与未知值）为 completed。
func historyCompletionStatus(status string) string {
	switch status {
	case "aborted":
		return statusInterrupted
	case "failed":
		return statusFailed
	}
	return statusCompleted
}

// historyRecordStatus 把插件 Turn 的终态映射为 Turn 的状态。
func historyRecordStatus(rec kiro.TurnRecord) string {
	switch rec.Status {
	case kiro.TurnCompleted:
		return statusCompleted
	case kiro.TurnInterrupted:
		return statusInterrupted
	}
	return statusFailed
}

// historyTurnKey 派生 TurnID 与 OrderKey（需求 17.4）：TurnID 依次取用户消息的 messageId、插件 Turn 的 Run_ID（尚未
// 收到 user_message_id_assigned 时）与该段第一条带 messageId 的条目；OrderKey 见 historyOrderKey，时间依次取 turn_start、
// 用户消息与该段最早的 timestamp。两者只依赖会话中持久化的标识与时间，多次读取结果相同。
func historyTurnKey(d *historyTurnData) (turnID, orderKey string) {
	orderKey = historyOrderKey(historyFirstTime(d.startAt, d.userAt, d.firstAt))
	switch {
	case d.userID != "":
		turnID = d.userID
	case d.runID != "":
		turnID = d.runID
	case d.fallbackID != "":
		turnID = "turn:" + d.fallbackID
	default:
		turnID = "turn:" + orderKey
	}
	return turnID, orderKey
}

// historyOrderKey 返回 at 的 Unix 毫秒数，补零到 16 位；at 为零值时为 16 个 0。
func historyOrderKey(at time.Time) string {
	var ms int64
	if !at.IsZero() {
		ms = max(at.UnixMilli(), 0)
	}
	return fmt.Sprintf("%016d", ms)
}

// historyUniqueID 返回在 used 中尚未出现的 TurnID 并记下它：同一页中两个 Turn 派生出相同的 ID（不应发生）时，后者加
// 序号后缀，避免 Hub 按 TurnID 去重时丢掉它。
func historyUniqueID(used map[string]bool, id string) string {
	if used[id] {
		for n := 2; ; n++ {
			if candidate := id + "#" + strconv.Itoa(n); !used[candidate] {
				id = candidate
				break
			}
		}
	}
	used[id] = true
	return id
}

// historyTime 解析 Kiro 的 timestamp（RFC 3339，例如 2026-11-29T13:17:51.883Z）；无法解析时返回零值。
func historyTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// historyFirstTime 返回第一个非零的时间；都为零值时返回零值。
func historyFirstTime(ts ...time.Time) time.Time {
	for _, t := range ts {
		if !t.IsZero() {
			return t
		}
	}
	return time.Time{}
}

// historyBuildTurn 由 d 组装 HistoryTurn（Revision 由调用方填写）：一条用户消息（有用户消息时）加一条助手消息，工具调用
// 是助手消息 Progress 中 Kind 为 tool 的步骤（需求 17.3），引导消息是 Kind 为 status 的步骤（historySteerStep），两者按
// 出现顺序排列。图片只带元数据（需求 11.7）；以合成收尾结束的 Turn 在助手正文中附说明（需求 17.11）。
func historyBuildTurn(d *historyTurnData, turnID, orderKey string) pluginbridge.HistoryTurn {
	started := historyFirstTime(d.startAt, d.userAt, d.firstAt).UTC()
	turn := pluginbridge.HistoryTurn{TurnID: turnID, OrderKey: orderKey}
	if d.hasUser {
		at := historyFirstTime(d.userAt, d.startAt, d.firstAt).UTC()
		user := pluginbridge.HistoryMessage{ID: d.userID, Role: historyRoleUser, Type: historyMessageText,
			Content: d.userText, Status: statusCompleted, CreatedAt: at, UpdatedAt: at}
		if user.ID == "" {
			user.ID = turnID + ":user"
		}
		if atts := attachmentBlockMetadata(d.userBlocks); len(atts) > 0 {
			user.Metadata = map[string]any{attachmentMetadataKey: atts}
		}
		turn.Messages = append(turn.Messages, user)
	}

	updated := historyFirstTime(d.endedAt, d.lastAt, started).UTC()
	progress := &pluginbridge.HistoryProgress{Status: d.status, StartedAt: started}
	if d.status != statusRunning {
		progress.CompletedAt = updated
	}
	meta := map[string]any{}
	steered := 0 // 已排入步骤的引导消息数
	addSteers := func(tools int) {
		for ; steered < len(d.steers) && d.steers[steered].after <= tools; steered++ {
			step, clipped, ok := historySteerStep(d.steers[steered], steered+1, started)
			if !ok {
				continue
			}
			if clipped {
				meta[historyMetaTruncated] = true
			}
			progress.Steps = append(progress.Steps, step)
		}
	}
	for j, t := range d.tools {
		addSteers(j) // 在第 j 个工具调用之前出现的引导消息
		detail, clipped := historyClip(t.output, historyMaxDetailRunes)
		if clipped {
			meta[historyMetaTruncated] = true
		}
		progress.Steps = append(progress.Steps, pluginbridge.HistoryProgressStep{ID: t.id, Kind: historyStepKindTool,
			CallID: t.id, Title: historyToolTitle(t), Detail: detail, Status: historyStepStatus(t.status),
			CreatedAt: historyFirstTime(t.at, started).UTC()})
	}
	addSteers(len(d.tools))
	content := d.reply
	if d.elsewhere {
		content = historyAppendNote(content, historyNoteElsewhere)
		meta[historyMetaElsewhere] = true
	}
	assistant := pluginbridge.HistoryMessage{ID: turnID + ":assistant", Role: historyRoleAssistant, Type: historyMessageText,
		Content: content, Status: d.status, CreatedAt: started, UpdatedAt: updated, Progress: progress}
	if len(meta) > 0 {
		assistant.Metadata = meta
	}
	turn.Messages = append(turn.Messages, assistant)
	return turn
}

// historyAppendNote 在正文末尾另起一段附上说明。
func historyAppendNote(content, note string) string {
	if strings.TrimSpace(content) == "" {
		return note
	}
	return content + "\n\n" + note
}

// historyStepStatus 把 Kiro 的工具状态映射为步骤状态：completed 与 failed 原样保留，pending、in_progress 与未知值为
// running（与进度事件的规则相同）。
func historyStepStatus(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "completed":
		return statusCompleted
	case "failed":
		return statusFailed
	}
	return statusRunning
}

// historyToolTitle 返回步骤标题：agent 写的说明，没有时依次取命令文本、工具种类与“工具调用”；空白折叠为单个空格，
// 至多 historyMaxTitleRunes 个字符。
func historyToolTitle(t historyTool) string {
	for _, candidate := range []string{t.title, t.command, t.kind} {
		if title := historyOneLine(candidate, historyMaxTitleRunes); title != "" {
			return title
		}
	}
	return historyToolFallbackTitle
}

// historySteerStep 返回引导消息的步骤：Kind 为 status，ID 为 messageId（没有时以它在 Turn 中的序号 seq 派生），标题为
// “用户追加：”加折叠成一行的文本（整个标题至多 historyMaxTitleRunes 个字符），Detail 为全文，与工具输出一样至多
// historyMaxDetailRunes 个字符（截断时第二个返回值为 true），状态为 completed。没有文本的引导消息不成为步骤，第三个
// 返回值为 false。
func historySteerStep(s historySteer, seq int, started time.Time) (pluginbridge.HistoryProgressStep, bool, bool) {
	text := strings.Join(s.texts, "\n")
	if strings.TrimSpace(text) == "" {
		return pluginbridge.HistoryProgressStep{}, false, false
	}
	id := s.id
	if id == "" {
		id = "steer:" + strconv.Itoa(seq)
	}
	detail, clipped := historyClip(text, historyMaxDetailRunes)
	title := historySteerTitle + historyOneLine(text, historyMaxTitleRunes-utf8.RuneCountInString(historySteerTitle))
	return pluginbridge.HistoryProgressStep{ID: id, Kind: historyStepKindStatus, Title: title, Detail: detail,
		Status: statusCompleted, CreatedAt: historyFirstTime(s.at, started).UTC()}, clipped, true
}

// historyClip 把 s 截到 n 个字符：超出时保留前 n 个字符并附“内容过长，已截断”，第二个返回值为 true。n 不大于 0 时
// 截断后只剩说明。
func historyClip(s string, n int) (string, bool) {
	head := historyPrefix(s, max(n, 0))
	if len(head) == len(s) {
		return s, false
	}
	return head + historyTruncatedMark, true
}

// historyPrefix 返回 s 的前 n 个字符（rune），只扫描前 n 个字符。
func historyPrefix(s string, n int) string {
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

// historyOneLine 把 s 的空白折叠为单个空格并去掉首尾空白，结果至多 n 个字符（截断时以省略号结尾）。
func historyOneLine(s string, n int) string {
	line := strings.Join(strings.Fields(historyPrefix(s, 4*n)), " ")
	if head := historyPrefix(line, n); len(head) < len(line) {
		return historyPrefix(line, n-1) + "…"
	}
	return line
}

// historySignature 返回 Turn 可见内容的摘要，用于判断实时阶段是否需要推送：不含 Revision 与各消息的 UpdatedAt。
func historySignature(turn pluginbridge.HistoryTurn) [sha256.Size]byte {
	msgs := slices.Clone(turn.Messages)
	for i := range msgs {
		msgs[i].UpdatedAt = time.Time{}
	}
	data, _ := json.Marshal(msgs) // 只含字符串、时间与基本类型，不会失败
	return sha256.Sum256(data)
}

// ---- 单行大小 ----

// historyFitText 是 historyFit 可以截短的一段文本：消息正文或工具输出。
type historyFitText struct {
	ptr   *string
	orig  string
	runes int
	limit int // 当前保留的字符数，不小于 runes 时未截短
	msg   int // 所属消息在 Turn 中的下标
}

// historyFit 让 turn 事件编码成 history.stream 行之后小于 historyEventBudget（Hub 的单行上限是 2 MiB）：依次按比例截短
// 消息正文与工具输出（每段至少保留 historyFitFloorRunes 个字符）、从最早的开始省略工具步骤（metadata.omitted_count）、
// 最后只留下截断说明；截断的消息 metadata.truncated 为 true。返回编码后的大小与是否截短过。ev.Turn 必须是调用方自己的
// 值（historyBuildTurn 新建的）。粗略估计已经足够小时不编码。
func historyFit(streamID string, ev *pluginbridge.HistoryStreamEvent) (int, bool) {
	turn := ev.Turn
	if turn == nil || historyRoughSize(streamID, turn) < historyEventBudget {
		return 0, false
	}
	size, ok := historyEncodedSize(streamID, *ev)
	if ok {
		return size, false
	}
	texts := historyFitTexts(turn)
	for round := 0; round < historyFitRounds && !ok; round++ {
		if !historyShrink(turn, texts, float64(historyEventBudget)/float64(size)*0.9, historyFitFloorRunes) {
			break
		}
		size, ok = historyEncodedSize(streamID, *ev)
	}
	for !ok && historyDropSteps(turn) {
		size, ok = historyEncodedSize(streamID, *ev)
	}
	if !ok {
		historyShrink(turn, historyFitTexts(turn), 0, 0)
		size, _ = historyEncodedSize(streamID, *ev)
	}
	return size, true
}

// historyFitTexts 返回 turn 中可以截短的文本：各消息的正文与工具步骤的输出。
func historyFitTexts(turn *pluginbridge.HistoryTurn) []*historyFitText {
	var out []*historyFitText
	add := func(ptr *string, msg int) {
		n := len([]rune(*ptr))
		out = append(out, &historyFitText{ptr: ptr, orig: *ptr, runes: n, limit: n, msg: msg})
	}
	for i := range turn.Messages {
		m := &turn.Messages[i]
		add(&m.Content, i)
		if m.Progress != nil {
			for j := range m.Progress.Steps {
				add(&m.Progress.Steps[j].Detail, i)
			}
		}
	}
	return out
}

// historyShrink 把每段文本保留的字符数乘以 ratio（不少于 floor），截短的文本附“内容过长，已截断”并标注所属消息；
// 返回是否有文本被截短。
func historyShrink(turn *pluginbridge.HistoryTurn, texts []*historyFitText, ratio float64, floor int) bool {
	changed := false
	for _, t := range texts {
		cur := min(t.limit, t.runes)
		next := max(floor, int(float64(cur)*ratio))
		if next >= cur {
			continue // 已经不长于下限
		}
		t.limit = next
		*t.ptr, _ = historyClip(t.orig, next)
		historyMarkTruncated(&turn.Messages[t.msg])
		changed = true
	}
	return changed
}

// historyMarkTruncated 在消息的 metadata 中标注 truncated。
func historyMarkTruncated(m *pluginbridge.HistoryMessage) {
	if m.Metadata == nil {
		m.Metadata = map[string]any{}
	}
	m.Metadata[historyMetaTruncated] = true
}

// historyDropSteps 省略每条消息中较早的一半工具步骤，把累计省略的数目记在 metadata.omitted_count；没有步骤可省略时
// 返回 false。
func historyDropSteps(turn *pluginbridge.HistoryTurn) bool {
	dropped := false
	for i := range turn.Messages {
		m := &turn.Messages[i]
		if m.Progress == nil || len(m.Progress.Steps) == 0 {
			continue
		}
		n := (len(m.Progress.Steps) + 1) / 2
		m.Progress.Steps = m.Progress.Steps[n:]
		historyMarkTruncated(m)
		omitted, _ := m.Metadata[historyMetaOmitted].(int)
		m.Metadata[historyMetaOmitted] = omitted + n
		dropped = true
	}
	return dropped
}

// historyRoughSize 返回 turn 事件编码后大小的上界：JSON 中每个字节至多转义为 6 个字节，结构与时间按固定的余量计。
func historyRoughSize(streamID string, turn *pluginbridge.HistoryTurn) int {
	n := 1024 + 6*(len(streamID)+len(turn.TurnID)+len(turn.OrderKey))
	for i := range turn.Messages {
		m := &turn.Messages[i]
		n += 1024 + 6*(len(m.ID)+len(m.Role)+len(m.Type)+len(m.Content)+len(m.Status))
		if len(m.Metadata) > 0 {
			data, _ := json.Marshal(m.Metadata)
			n += 64 + 6*len(data)
		}
		if p := m.Progress; p != nil {
			n += 512 + 6*len(p.Status)
			for _, s := range p.Steps {
				n += 512 + 6*(len(s.ID)+len(s.Kind)+len(s.CallID)+len(s.Title)+len(s.Detail)+len(s.Status))
			}
		}
	}
	return n
}

// historyEncodedSize 返回 ev 按 bridgeserver 的方式编码成一行之后的字节数，以及它是否小于 historyEventBudget。
func historyEncodedSize(streamID string, ev pluginbridge.HistoryStreamEvent) (int, bool) {
	line, err := bridgeserver.EncodeHistoryStreamEvent(streamID, ev)
	if err != nil {
		return 2 * historyEventBudget, false // 不应发生：按过大处理，继续截短
	}
	return len(line), len(line) < historyEventBudget
}

// ---- 登记 ----

// add 登记历史流；adapter.close 之后返回 false。
func (h *historyState) add(st *historyStream) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return false
	}
	h.streams[st] = struct{}{}
	if st.live {
		set := h.live[st.sessionID]
		if set == nil {
			set = map[*historyStream]struct{}{}
			h.live[st.sessionID] = set
		}
		set[st] = struct{}{}
	}
	return true
}

// remove 撤销历史流的登记，之后钩子不再唤醒它。
func (h *historyState) remove(st *historyStream) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.streams, st)
	if set := h.live[st.sessionID]; set != nil {
		delete(set, st)
		if len(set) == 0 {
			delete(h.live, st.sessionID)
		}
	}
}

// liveFor 返回会话的 Live 历史流；没有时返回 nil，不分配内存。
func (h *historyState) liveFor(sessionID string) []*historyStream {
	h.mu.Lock()
	defer h.mu.Unlock()
	set := h.live[sessionID]
	if len(set) == 0 {
		return nil
	}
	out := make([]*historyStream, 0, len(set))
	for st := range set {
		out = append(out, st)
	}
	return out
}

// closeHistoryStreams 在 adapter.close 时结束全部历史流（需求 4.12）：取消每个流的 context，流的 goroutine 随即停止推送
// 并关闭 channel，进行中的读取随之结束并释放计数；之后的 ReadHistoryStream 返回插件正在关闭的错误。可以重复调用。
// 调用方：probe.go 的 Close（17.2）。
func (a *Adapter) closeHistoryStreams() {
	h := a.history
	h.mu.Lock()
	h.closed = true
	list := make([]*historyStream, 0, len(h.streams))
	for st := range h.streams {
		list = append(list, st)
	}
	h.mu.Unlock()
	for _, st := range list {
		st.cancel()
	}
}

// ---- 实时阶段 ----

// register 记下初始读取中已推送的插件 Turn（Revision 为 1）：之后的变化以 replace 推送。ended 为 true 时它的终态已推送。
func (st *historyStream) register(runID, turnID, orderKey string, sig [sha256.Size]byte, startAt time.Time, ended bool, now time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	r := st.runs[runID]
	if r == nil {
		r = &historyRun{firstSeen: now}
		st.runs[runID] = r
	}
	r.pushed, r.turnID, r.orderKey, r.revision, r.signature = true, turnID, orderKey, 1, sig
	if r.startAt.IsZero() {
		r.startAt = startAt
	}
	if ended {
		r.done, r.dirty = true, false
	}
}

// touch 记下插件 Turn runID 有变化并唤醒流（钩子调用，只做内存操作）。startAt 非零时是 turn_start 的 timestamp；final
// 表示 Turn 已结束。
func (st *historyStream) touch(runID string, startAt time.Time, final bool, now time.Time) {
	st.mu.Lock()
	r := st.runs[runID]
	if r == nil {
		r = &historyRun{firstSeen: now}
		st.runs[runID] = r
	}
	if r.startAt.IsZero() && !startAt.IsZero() {
		r.startAt = startAt
	}
	if !r.done {
		r.dirty = true
		r.final = r.final || final
	}
	st.mu.Unlock()
	st.poke()
}

// dirtyRuns 返回有待处理变化的插件 Turn（按 Run_ID 排序），以及其中是否有已结束的。
func (st *historyStream) dirtyRuns() ([]string, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	var ids []string
	final := false
	for id, r := range st.runs {
		if r.dirty && !r.done {
			ids = append(ids, id)
			final = final || r.final
		}
	}
	slices.Sort(ids)
	return ids, final
}

// runStart 返回钩子为插件 Turn 记下的 turn_start 时间；没有时为零值（非 Live 的流从不记录）。
func (st *historyStream) runStart(runID string) time.Time {
	st.mu.Lock()
	defer st.mu.Unlock()
	if r := st.runs[runID]; r != nil {
		return r.startAt
	}
	return time.Time{}
}

// mark 设置插件 Turn 的处理结果：done 为 true 时不再推送，否则 dirty 决定是否仍待处理。
func (st *historyStream) mark(runID string, dirty, done bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if r := st.runs[runID]; r != nil && !r.done {
		r.dirty, r.done = dirty && !done, done
	}
}

// historyLiveLoop 是 Live 历史流的实时阶段：被钩子或计时器唤醒时推送有变化的插件 Turn，直到流的 context 结束。
func (a *Adapter) historyLiveLoop(st *historyStream) {
	var (
		timer    kiro.Timer
		due      time.Time
		lastPush time.Time
	)
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		select {
		case <-st.ctx.Done():
			return
		case <-st.wake:
		}
		wait, ok := a.historyLiveFlush(st, &lastPush)
		if !ok {
			return
		}
		if wait <= 0 {
			continue
		}
		now := a.now()
		at := now.Add(wait)
		if timer != nil && due.After(now) && !due.After(at) {
			continue // 已有不晚于它的计时器
		}
		if timer != nil {
			timer.Stop()
		}
		timer, due = a.clock.AfterFunc(wait, st.poke), at
	}
}

// historyLiveFlush 处理有变化的插件 Turn：距上次推送不足 historyLiveInterval、且其中没有已结束的 Turn 时等到间隔届满，
// 否则逐个推送可见内容有变化的 Turn。返回下次需要检查的等待时长（0 表示等钩子唤醒）；流的 context 结束时第二个返回值为
// false。
func (a *Adapter) historyLiveFlush(st *historyStream, lastPush *time.Time) (time.Duration, bool) {
	ids, final := st.dirtyRuns()
	if len(ids) == 0 {
		return 0, true
	}
	now := a.now()
	if !final && !lastPush.IsZero() {
		if since := now.Sub(*lastPush); since < historyLiveInterval {
			return historyLiveInterval - since, true
		}
	}
	var wait time.Duration
	for _, runID := range ids {
		ev, push, next := a.historyLiveTurn(st, runID, now)
		if next > 0 && (wait == 0 || next < wait) {
			wait = next
		}
		if !push {
			continue
		}
		if !st.send(ev) {
			return 0, false
		}
		*lastPush = a.now()
	}
	return wait, true
}

// historyLiveTurn 组装插件 Turn runID 此刻的内容（需求 17.5）：本流没有推送过的 Turn 在 Kiro 受理之前不推送（可能被拒绝），
// 受理之后等到用户消息 ID 与 turn_start 都已到达（至多 historyLiveSettle）再以 append 推送；推送过的 Turn 在可见内容
// 变化时以 replace 推送，Revision 加一。返回要推送的事件、是否推送，以及还需等待的时长。
func (a *Adapter) historyLiveTurn(st *historyStream, runID string, now time.Time) (pluginbridge.HistoryStreamEvent, bool, time.Duration) {
	var none pluginbridge.HistoryStreamEvent
	st.mu.Lock()
	r := st.runs[runID]
	if r == nil || r.done || !r.dirty {
		st.mu.Unlock()
		return none, false, 0
	}
	r.dirty = false // 在取快照之前清除：之后的变化会重新标记
	state := *r
	st.mu.Unlock()

	snap, ok := a.historyTurnSnapshot(st.sessionID, runID)
	switch {
	case !ok:
		return none, false, 0 // prompt 尚未开始写出，或已过保留期：之后的变化会再次唤醒
	case snap.Ended && snap.Record.Refused:
		st.mark(runID, false, true) // 受理之前就被拒绝：不是会话中的 Turn
		return none, false, 0
	}
	// turn_start 的时间优先取快照：它与回复在读取 goroutine 中按到达顺序同步记下。钩子经分发队列异步执行，快照中已有回复
	// 时 state.startAt 可能还没记下，退回登记 Turn 的本地时间会让 OrderKey 与之后的读取不同（需求 17.4）。
	startAt := historyFirstTime(snap.KiroStartedAt, state.startAt)
	if !state.pushed {
		if !historyAcked(snap) {
			st.mark(runID, true, false)
			return none, false, 0
		}
		if !historyLiveReady(snap, startAt) {
			if waited := now.Sub(state.firstSeen); waited < historyLiveSettle {
				st.mark(runID, true, false)
				return none, false, historyLiveSettle - waited
			}
		}
	}
	d := historySnapshotData(snap, startAt)
	turnID, orderKey := state.turnID, state.orderKey
	if !state.pushed {
		turnID, orderKey = historyTurnKey(&d)
	}
	turn := historyBuildTurn(&d, turnID, orderKey)
	sig := historySignature(turn)

	st.mu.Lock()
	if snap.Ended {
		r.done, r.dirty = true, false
	}
	if r.pushed && r.signature == sig {
		st.mu.Unlock()
		return none, false, 0
	}
	op := historyOpReplace
	if !r.pushed {
		op = historyOpAppend
		r.pushed, r.turnID, r.orderKey = true, turnID, orderKey
	}
	r.revision++
	r.signature = sig
	turn.Revision = r.revision
	st.mu.Unlock()
	return a.historyTurnEvent(st, historySourceLive, op, turn), true, 0
}

// historyAcked 报告插件 Turn 是否已被 Kiro 受理：快照记下了受理、用户消息 ID、turn_start、回复或工具调用，或已结束（被拒
// 的 Turn 由调用方先行排除）。
func historyAcked(snap kiro.TurnSnapshot) bool {
	return snap.Acked || snap.Ended || snap.UserMessageID != "" || snap.KiroTurnID != "" || snap.Reply != "" || len(snap.Tools) > 0
}

// historyLiveReady 报告新 Turn 是否可以推送：用户消息 ID 与 turn_start 都已到达（此后 TurnID 与 OrderKey 与之后的回放
// 一致），或已有可见的助手内容，或已结束。startAt 是快照或钩子记下的 turn_start 时间。
func historyLiveReady(snap kiro.TurnSnapshot, startAt time.Time) bool {
	return snap.Ended || snap.Reply != "" || len(snap.Tools) > 0 || (snap.UserMessageID != "" && !startAt.IsZero())
}

// ---- SessionManager 钩子的处理函数（New 接线，在会话的分发 goroutine 中调用，必须很快返回）----

// historyLiveUpdate 处理 SessionHooks.Update 中与实时历史流有关的部分（需求 17.5、17.6）：更新属于插件发起的 Turn（u.RunID
// 非空）且该会话有 Live 历史流时，记下该 Turn 有变化并唤醒这些流，turn_start 另记下它的 timestamp（OrderKey 的后备，快照
// 的 KiroStartedAt 优先）。
// agent_thought_chunk 不改变可见内容，不唤醒。只做内存操作，不阻塞。与 events.go 的 handleLiveUpdate 在同一个钩子中
// 先后调用。
func (a *Adapter) historyLiveUpdate(u kiro.LiveUpdate) {
	if u.RunID == "" || u.Update.SessionUpdate == kiro.UpdateAgentThoughtChunk {
		return
	}
	streams := a.history.liveFor(u.SessionID)
	if len(streams) == 0 {
		return
	}
	var startAt time.Time
	if u.Update.InfoKind() == kiro.InfoTurnStart && !kiro.IsSyntheticClosure(u.Update) {
		startAt = historyTime(u.Update.Meta.Kiro.Timestamp)
	}
	now := a.now()
	for _, st := range streams {
		st.touch(u.RunID, startAt, false, now)
	}
}

// historyTurnEnded 处理 SessionHooks.TurnEnded 中与实时历史流有关的部分（需求 17.5）：记下该 Turn 已结束，流随即推送它的
// 最终内容（推送过的用 replace），不受推送间隔限制。只做内存操作，不阻塞。与 events.go 的 handleTurnEnded 在同一个钩子中
// 先后调用。
func (a *Adapter) historyTurnEnded(rec kiro.TurnRecord) {
	if rec.RunID == "" {
		return
	}
	now := a.now()
	for _, st := range a.history.liveFor(rec.SessionID) {
		st.touch(rec.RunID, time.Time{}, true, now)
	}
}
