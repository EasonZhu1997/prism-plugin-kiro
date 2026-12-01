package adapter

// 本文件实现 adapter.listSessions、adapter.attachSession 与 controlSession 的 conversation.select（任务 18.1；需求
// 8.1–8.10），并维护会话记录缓存（sessionsState），供其他方法组查询会话的 cwd、标题、updatedAt 与 status。
//
// 三个方法都只调用 session/list（不带 cwd，沿 nextCursor 读完全部分页），不加载会话，也不计入会话的使用计数。
// 会话 ID 原样比较，不假设格式。来源为 remote 的会话不在 v0.1.0 的范围内：listSessions 不列出，attachSession 与
// conversation.select 把它当作过期目标。

import (
	"context"
	"errors"
	"sync"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

// session/list 的 _meta.kiro.source 与 status 中本文件用到的取值（docs/CONTRACT.md 的 session/list 一节）。status 只反映
// 插件自己的 kiro-cli 进程：idle、failed 与未知值都不算活动（设计 D5）。
const (
	sessionsSourceLocal         = "local"
	sessionsStatusInProgress    = "in_progress"     // 本进程的 Turn 进行中
	sessionsStatusWaitingOnUser = "waiting_on_user" // 本进程有待处理的审批
)

// NativeSessionHint.Metadata 的键（需求 8.3）。PluginBridge 线上一律 snake_case，这里直接写成线上的键名，一致性驱动
// 断言 metadata.agent_mode 与 metadata.source。
const (
	sessionsMetaAgentMode = "agent_mode"
	sessionsMetaSource    = "source"
	// sessionsMetaStatus 是会话的运行状态。Hub 0.1.24 的会话目录不读 Active，而是取 Metadata 的 status（其次
	// task_status），归一为 waiting_approval、running 或 idle（internal/bridge/conversation_index.go 的
	// normalizeConversationIndexStatus），Panel 与眼镜的会话列表按它显示状态。取值见 sessionsHintStatus。
	sessionsMetaStatus = "status"
)

// sessionsListWhat 是 session/list 失败时错误消息中的操作名，消息为“读取 Kiro 会话列表失败：<原因>”（需求 8.6）。
const sessionsListWhat = "读取 Kiro 会话列表"

// sessionsMsgListFailed 是 session/list 失败时的日志消息（字段 error 或 error_kind，见 errField）。
const sessionsMsgListFailed redact.Message = "读取 Kiro 会话列表失败"

// sessionsState 是会话列表组的状态：会话记录缓存，并发安全。只在本类型的方法中持锁，持锁期间不调用其他函数。
//
// 缓存由两部分组成：listed 是最近一次写入缓存的 session/list 结果（含 remote 会话）；edits 是之后 rememberSession 与
// forgetSession 的变化，查询时优先于 listed。每次读取开始（begin）与每次变化都分配一个递增的序号，用来判断先后：
//   - 读取完成时（apply），只有它比已写入缓存的那次读取开始得晚，结果才替换 listed：并发的读取中先开始的后完成时，
//     不用旧结果覆盖新结果（结果仍返回给发起读取的调用方）。
//   - 读取开始之前的变化已经反映在这次读取的结果中，替换时丢弃；读取开始之后的变化比结果新，继续保留。
//   - 例外：rememberSession 写入时不在 listed 中的会话（插件经 session/new 新建、尚未出现在列表中）一直保留，直到某次
//     读取的结果包含它（之后以列表为准），或 forgetSession 移除它。
type sessionsState struct {
	mu      sync.Mutex
	seq     uint64                         // 最近分配的序号
	applied uint64                         // 已写入 listed 的那次读取的开始序号；0 表示还没有读取成功过
	listed  map[string]kiro.SessionSummary // 按 sessionId 索引
	edits   map[string]sessionsEdit        // 按 sessionId 索引，每个会话只保留最近一次变化
}

// sessionsEdit 是 rememberSession 或 forgetSession 的一次变化。
type sessionsEdit struct {
	seq       uint64
	rec       kiro.SessionSummary // forgotten 为 false 时有效
	forgotten bool
	// unlisted 表示写入时该会话不在 listed 中：之后的读取结果不包含它时仍然保留。
	unlisted bool
}

func newSessionsState() *sessionsState {
	return &sessionsState{listed: map[string]kiro.SessionSummary{}, edits: map[string]sessionsEdit{}}
}

// begin 为一次 session/list 读取分配开始序号，在发出请求之前调用。
func (s *sessionsState) begin() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	return s.seq
}

// apply 以开始序号为 start 的读取结果替换 listed，并按先后规则整理 edits；返回结果是否写入了缓存（比已写入的读取开始
// 得早时不写入）。同一 sessionId 出现多次时保留第一次出现的条目（与 kiro.ACPClient.SessionList 一致）。
func (s *sessionsState) apply(start uint64, list []kiro.SessionSummary) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if start < s.applied {
		return false
	}
	listed := make(map[string]kiro.SessionSummary, len(list))
	for _, rec := range list {
		if _, dup := listed[rec.SessionID]; rec.SessionID != "" && !dup {
			listed[rec.SessionID] = rec
		}
	}
	for id, e := range s.edits {
		if e.seq > start {
			continue // 读取开始之后的变化比读取结果新
		}
		if _, inList := listed[id]; !inList && !e.forgotten && e.unlisted {
			continue // 新建、尚未出现在列表中的会话
		}
		delete(s.edits, id)
	}
	s.listed, s.applied = listed, start
	return true
}

// get 返回缓存中的会话记录：edits 中的变化优先，其次是 listed。
func (s *sessionsState) get(sessionID string) (kiro.SessionSummary, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.edits[sessionID]; ok {
		if e.forgotten {
			return kiro.SessionSummary{}, false
		}
		return e.rec, true
	}
	rec, ok := s.listed[sessionID]
	return rec, ok
}

// remember 写入会话记录（同一 sessionId 覆盖）。SessionID 为空时忽略。
func (s *sessionsState) remember(rec kiro.SessionSummary) {
	if rec.SessionID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	_, listed := s.listed[rec.SessionID]
	s.edits[rec.SessionID] = sessionsEdit{seq: s.seq, rec: rec, unlisted: !listed}
}

// forget 移除会话记录。sessionID 为空时忽略。
func (s *sessionsState) forget(sessionID string) {
	if sessionID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	s.edits[sessionID] = sessionsEdit{seq: s.seq, forgotten: true}
}

// ListSessions 实现 adapter.listSessions（需求 8.1–8.6、8.10）：经 refreshSessionList 读完 session/list 的全部分页，按
// 列表的顺序把 source 为 local 的会话（Kiro IDE 与 Kiro CLI 创建的都在其中）映射为 NativeSessionHint（sessionsHint）；
// 插件在会话上有 Active_Turn（a.sm.ActiveTurn）时 Active 为 true。Metadata 由 sessionsHintMetadata 生成，另按
// sessionsHintStatus 带上运行状态 status（插件的 Active_Turn 与待处理审批经 sessionsPluginState 取自 SessionManager），
// Hub 的会话目录只读这个键。session/list 出错时返回中文原因，不返回部分结果。
func (a *Adapter) ListSessions(ctx context.Context) ([]pluginbridge.NativeSessionHint, error) {
	list, err := a.refreshSessionList(ctx)
	if err != nil {
		return nil, err
	}
	hints := make([]pluginbridge.NativeSessionHint, 0, len(list))
	for _, rec := range list {
		if !sessionsIsLocal(rec) {
			continue // 来源为 remote 的会话不在范围内（需求 8.2）
		}
		pluginTurn, pluginApproval := a.sessionsPluginState(rec.SessionID, "")
		hints = append(hints, sessionsHint(rec, pluginTurn, pluginApproval))
	}
	return hints, nil
}

// AttachSession 实现 adapter.attachSession（需求 8.8–8.10）：确认会话出现在这次读取的 session/list 结果中（不加载会话），
// 返回 NativeSessionID 与请求一致、Cwd 为 session/list 记录的工作目录的 NativeSession（nativeSessionOf）。请求的会话 ID
// 取 NativeSessionID，为空时取 NativeThreadID；两者都为空时返回参数错误，不调用 Kiro CLI。会话不存在或不是本机会话时
// 返回以 control_target_stale: 开头的错误；session/list 出错时返回中文原因。
func (a *Adapter) AttachSession(ctx context.Context, req pluginbridge.AttachSessionRequest) (pluginbridge.NativeSession, error) {
	id := sessionIDOf(pluginbridge.NativeSession{NativeSessionID: req.NativeSessionID, NativeThreadID: req.NativeThreadID})
	if id == "" {
		return pluginbridge.NativeSession{}, invalidParams("挂载会话的请求缺少会话 ID（native_session_id）")
	}
	rec, err := a.listedLocalSession(ctx, id)
	if err != nil {
		return pluginbridge.NativeSession{}, err
	}
	return nativeSessionOf(rec), nil
}

// selectConversation 执行 controlSession 的 conversation.select（需求 8.7、8.9、8.10），由 control.go 的 ControlSession
// 分发调用：确认会话出现在这次读取的 session/list 结果中（不加载会话），返回 OK、ThreadID 为 sessionId、Details 中
// selected 为 true 的结果。Kiro 没有需要切换的前台窗口，DetailsConfirmed 为 false，详情仍由 readDetail 与事件提供。
// 会话不存在或不是本机会话时返回以 control_target_stale: 开头的错误；session/list 出错时返回中文原因。
func (a *Adapter) selectConversation(ctx context.Context, req pluginbridge.ControlSessionRequest) (pluginbridge.ControlSessionResult, error) {
	id := sessionIDOf(req.Session)
	if id == "" {
		return pluginbridge.ControlSessionResult{}, invalidParams("会话控制请求缺少会话 ID（session.native_session_id）")
	}
	if _, err := a.listedLocalSession(ctx, id); err != nil {
		return pluginbridge.ControlSessionResult{}, err
	}
	return pluginbridge.ControlSessionResult{
		OK:       true,
		Action:   actionConversationSelect,
		ThreadID: id,
		Message:  "已选择 Kiro 会话",
		Details:  map[string]any{"selected": true, "native_session_id": id},
	}, nil
}

// listedLocalSession 读取 session/list（refreshSessionList），返回其中 sessionId 为 id 的本机会话。不在结果中时返回
// errSessionNotFound，不是本机会话时同样返回以 control_target_stale: 开头的错误（需求 8.9）。
func (a *Adapter) listedLocalSession(ctx context.Context, id string) (kiro.SessionSummary, error) {
	list, err := a.refreshSessionList(ctx)
	if err != nil {
		return kiro.SessionSummary{}, err
	}
	for _, rec := range list {
		if rec.SessionID != id {
			continue
		}
		if !sessionsIsLocal(rec) {
			return kiro.SessionSummary{}, staleTarget("会话 %s 不是本机会话（来源为 %s），插件只支持本机的 Kiro 会话", id, rec.Source)
		}
		return rec, nil
	}
	return kiro.SessionSummary{}, errSessionNotFound(id)
}

// sessionsHint 把 session/list 的一项映射为 NativeSessionHint（需求 8.2–8.4，设计 D5）：PluginID 为 kiro，
// NativeSessionID 与 NativeThreadID 为 sessionId，Cwd、Title 原样取自会话，LastActivityAt 为 updatedAt，Metadata 为
// sessionsHintMetadata 的结果。pluginTurn 与 pluginApproval 表示插件在该会话上有 Active_Turn、有待处理的审批；Active 为
// true 当且仅当 pluginTurn 为 true，或 status 为 in_progress、waiting_on_user（不受待处理审批影响）。
func sessionsHint(rec kiro.SessionSummary, pluginTurn, pluginApproval bool) pluginbridge.NativeSessionHint {
	return pluginbridge.NativeSessionHint{
		PluginID:        PluginID,
		NativeSessionID: rec.SessionID,
		NativeThreadID:  rec.SessionID,
		Cwd:             rec.Cwd,
		Title:           rec.Title,
		Active:          pluginTurn || sessionsStatusActive(rec.Status),
		LastActivityAt:  rec.UpdatedAt,
		Metadata:        sessionsHintMetadata(rec, pluginTurn, pluginApproval),
	}
}

// sessionsStatusActive 报告 session/list 的 status 是否表示会话正在活动：只有 in_progress 与 waiting_on_user（按原值
// 比较），idle、failed、空串与未知值都不算。
func sessionsStatusActive(status string) bool {
	return status == sessionsStatusInProgress || status == sessionsStatusWaitingOnUser
}

// sessionsHintStatus 返回会话提示 Metadata 中 status 的取值（sessionsMetaStatus；需求 8.4、16.3；设计决定 D13）。status 是
// session/list 报告的状态（按原值比较），pluginTurn 与 pluginApproval 表示插件在该会话上有 Active_Turn、有待处理的审批：
//   - 有待处理的审批：waiting_approval；
//   - 否则有 Active_Turn，或 status 为 in_progress、waiting_on_user：running；
//   - 其余情况返回空串，调用方不设该键，Hub 显示为空闲。
//
// waiting_approval 只按插件记录的待处理审批给出：Prism 只能回复这些审批（resolveApproval）。session/list 的 status 只反映
// 插件自己的 kiro-cli 进程（docs/CONTRACT.md 的 session/list 一节），waiting_on_user 表示该进程有审批在等待回复；插件此刻
// 没有记录待处理的审批时（例如审批刚回复或刚收敛，session/list 还没有反映），Prism 没有可以回复的审批，因此只显示为运行中，
// 与 Active 的判定（设计 D5）一致。Hub 0.1.24 的会话目录只认 Metadata 的 status（其次 task_status）：waiting_approval
// 显示为待审批，running 与 waiting 为运行中，其余为空闲（internal/bridge/conversation_index.go 的
// conversationStatusFromHint 与 normalizeConversationIndexStatus）。
func sessionsHintStatus(status string, pluginTurn, pluginApproval bool) string {
	switch {
	case pluginApproval:
		return statusWaitingApproval
	case pluginTurn || sessionsStatusActive(status):
		return statusRunning
	}
	return ""
}

// sessionsHintMetadata 生成会话提示的 Metadata（需求 8.3、8.4；设计决定 D13）：source（sessionsSource）、agent_mode（会话
// 没有 agentMode 时省略）与运行状态 status（sessionsHintStatus，为空时省略）。listSessions 的 NativeSessionHint.Metadata 与
// 事件 payload 中 session_hint.metadata 都由它生成：Hub 0.1.24 收到带 session_hint 的事件时以提示整条替换会话目录中的条目，
// Metadata 也取自提示（internal/bridge/reverse_sync.go 的 indexHintFromPluginEvent），两者不一致时会话列表的状态会来回跳。
// 每次返回新的 map。
// 调用方：sessionsHint、hintMetadata（本文件），events.go 的 sessionHint（19.1）。
func sessionsHintMetadata(rec kiro.SessionSummary, pluginTurn, pluginApproval bool) map[string]string {
	meta := map[string]string{sessionsMetaSource: sessionsSource(rec)}
	if rec.AgentMode != "" {
		meta[sessionsMetaAgentMode] = rec.AgentMode
	}
	if status := sessionsHintStatus(rec.Status, pluginTurn, pluginApproval); status != "" {
		meta[sessionsMetaStatus] = status
	}
	return meta
}

// sessionsPluginState 报告插件在会话上是否有 Active_Turn、是否有待处理的审批（取自 SessionManager，只读内存）。endedRunID
// 非空时不计入该 Turn 的审批：Turn 结束时（TurnEnded）它已不是 Active_Turn，但仍待处理的审批要在 TurnEnded 之后才以
// cancelled 收敛（需求 16.9）。
func (a *Adapter) sessionsPluginState(sessionID, endedRunID string) (pluginTurn, pluginApproval bool) {
	_, pluginTurn = a.sm.ActiveTurn(sessionID)
	for _, ap := range a.sm.PendingApprovals(sessionID) {
		if endedRunID == "" || ap.RunID != endedRunID {
			return pluginTurn, true
		}
	}
	return pluginTurn, false
}

// sessionsSource 返回会话的来源。缺少 _meta.kiro.source 的条目按 local 处理：不带 sessionSource 的 session/list 只返回
// 本机会话（docs/CONTRACT.md），实测每个条目都带 source。
func sessionsSource(rec kiro.SessionSummary) string {
	if rec.Source == "" {
		return sessionsSourceLocal
	}
	return rec.Source
}

// sessionsIsLocal 报告会话是否是本机会话（需求 8.2）。
func sessionsIsLocal(rec kiro.SessionSummary) bool { return sessionsSource(rec) == sessionsSourceLocal }

// ---- 跨组函数 ----

// refreshSessionList 经 a.client.SessionList 读完全部分页（不带 cwd，含 remote 会话），把结果写入会话记录缓存并原样
// 返回（列表的顺序与内容同 Kiro 的结果，不含 rememberSession 的记录）。缓存按 sessionsState 的先后规则更新：结果替换
// 之前的列表；这次读取开始之后的 rememberSession 与 forgetSession 继续有效；插件新建、尚未出现在列表中的会话继续保留；
// 比已写入缓存的读取开始得早的结果不写入缓存。期限由调用方的 ctx 决定（bridgeserver 为请求设了 28 秒期限）。
// 出错时返回 a.mapError(err, "读取 Kiro 会话列表") 的中文原因，记录一条日志（ctx 取消时不记录），缓存不变。
// 调用方：ListSessions、AttachSession、selectConversation、sessionRecord（本文件），subscribe.go 的 session/list 轮询（19.2）。
func (a *Adapter) refreshSessionList(ctx context.Context) ([]kiro.SessionSummary, error) {
	start := a.sessions.begin()
	list, err := a.client.SessionList(ctx)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			a.log.Warn(sessionsMsgListFailed, errField(err))
		}
		return nil, a.mapError(err, sessionsListWhat)
	}
	a.sessions.apply(start, list)
	return list, nil
}

// cachedSession 返回缓存中的会话记录（最近一次写入缓存的 session/list 结果，加上之后 rememberSession 与 forgetSession
// 的变化），不发任何 ACP 请求，只短暂持有本组的锁，可以在钩子中调用；没有记录时 ok 为 false。记录可能含 remote 会话。
// 调用方：events.go 的 native_session 与 session_hint（19.1）、detail.go 的 title 与 cwd（26.1）、draft.go 的新建会话结果（24.1）。
func (a *Adapter) cachedSession(sessionID string) (rec kiro.SessionSummary, ok bool) {
	return a.sessions.get(sessionID)
}

// sessionRecord 返回会话记录：缓存中有时直接返回（不发请求），否则调用一次 refreshSessionList 后再查缓存。会话不在
// 列表中（或已被 forgetSession 移除、且之后的列表中也没有）时 found 为 false、err 为 nil，调用方按需返回
// errSessionNotFound；sessionID 为空时 found 为 false，不发请求。err 只表示 session/list 失败（已经 mapError，是中文
// 原因）。加载会话所需的 cwd 必须取自这里（需求 9.3）。记录可能是 remote 会话（rec.Source），调用方需要时自行判断。
// 调用方：send.go 的 Send（20.2）、body.go 的 readSessionBody（20.2）、draft.go 重新加载已建好的会话（24.1）、control.go 的
// 切换、重命名与删除（26.2）。
func (a *Adapter) sessionRecord(ctx context.Context, sessionID string) (rec kiro.SessionSummary, found bool, err error) {
	if sessionID == "" {
		return kiro.SessionSummary{}, false, nil
	}
	if rec, found = a.sessions.get(sessionID); found {
		return rec, true, nil
	}
	if _, err = a.refreshSessionList(ctx); err != nil {
		return kiro.SessionSummary{}, false, err
	}
	rec, found = a.sessions.get(sessionID)
	return rec, found, nil
}

// rememberSession 把会话记录写入缓存（同一 sessionId 整条覆盖之前的记录，不合并字段）：插件经 session/new 新建的会话
// 在出现在 session/list 之前也能查到 cwd（一直保留到某次列表包含它，或 forgetSession）；重命名成功后、插件 Turn 期间
// Kiro 给出新标题时更新标题（之后读取的列表以 Kiro 的结果为准）。rec 必须是完整的记录，至少含 Cwd（之后加载会话要用）：
// 更新标题时先取 cachedSession 或 sessionRecord 的记录，只改 Title；新建会话时 Source 填 local。SessionID 为空时忽略。
// 不发 ACP 请求，只短暂持有本组的锁，可以在钩子中调用。
// 调用方：draft.go 的新建会话（24.1）、control.go 的 rename（26.2）、events.go 的 Turn 期间标题（D14）。
func (a *Adapter) rememberSession(rec kiro.SessionSummary) { a.sessions.remember(rec) }

// forgetSession 从缓存中移除会话记录（删除成功后）：之后 cachedSession 查不到它；在这之前开始的 session/list 读取即使
// 仍包含它也不会把它写回缓存，之后开始的读取以 Kiro 的结果为准。不发 ACP 请求。
// 调用方：control.go 的 delete（26.2）。
func (a *Adapter) forgetSession(sessionID string) { a.sessions.forget(sessionID) }

// nativeSessionOf 由会话记录构造返回给 Hub 的 NativeSession：PluginID 为 kiro，NativeSessionID 与 NativeThreadID 为
// sessionId，Cwd 为会话工作目录；Surface、Endpoint 与 Visible 为零值。
// 调用方：AttachSession（本文件）、draft.go 的 startDraftWithMessage 与 startSessionWithMessage（24.1）。
func nativeSessionOf(rec kiro.SessionSummary) pluginbridge.NativeSession {
	return pluginbridge.NativeSession{
		PluginID:        PluginID,
		NativeSessionID: rec.SessionID,
		NativeThreadID:  rec.SessionID,
		Cwd:             rec.Cwd,
	}
}

// hintMetadata 返回会话记录 rec 在 session_hint 中的 metadata（设计决定 D13）：与 ListSessions 相同，由
// sessionsHintMetadata 生成，插件在该会话上的 Active_Turn 与待处理审批经 sessionsPluginState 取自 SessionManager
// （endedRunID 的含义同它：终态事件传入刚结束的 Turn 的 Run_ID）。只读内存，不发 ACP 请求，可以在钩子中调用。
// 调用方：events.go 的 sessionHintNow 与终态事件的 session_hint（19.1）。
func (a *Adapter) hintMetadata(rec kiro.SessionSummary, endedRunID string) map[string]string {
	pluginTurn, pluginApproval := a.sessionsPluginState(rec.SessionID, endedRunID)
	return sessionsHintMetadata(rec, pluginTurn, pluginApproval)
}
