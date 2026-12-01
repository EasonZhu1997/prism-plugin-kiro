package adapter

// 本文件实现 adapter.subscribe、按会话的事件推送与订阅的 session/list 轮询（任务 19.2；需求 4.8、6.7、9.5、13.1、13.2、
// 13.6–13.10）。subscribe 不加载会话，也不等待任何请求：登记订阅后立即返回 channel，读取会话列表在后台进行。
//
// 推送。每个订阅有一个有界队列和一个转发 goroutine（subscribePump）。publishSessionEvent 只把事件追加到该会话各订阅的队列
// （短暂持锁，从不等待消费方），转发 goroutine 按到达顺序把事件交给 Subscribe 返回的 channel：SessionManager 的钩子因此不会
// 被慢的消费方拖住，各订阅之间也互不影响（需求 6.7、13.1）。事件原样交出，不修改 payload（同一事件交给同一会话的多个订阅
// 时共享 payload，消费方只读），终态事件因此与 waitForRun 的返回值相同（需求 13.10）。队列积压到 subscribeQueueLimit 条时
// 丢弃最旧的进度事件（run.started 与不带 session_hint 的 session.updated：之后的进度事件带着截至当时的回复摘要）；终态、
// 审批、删除、session.info 与带 session_hint 的 session.updated 尽量保留（session.info 只刷新 Hub 的目录条目或缓存详情，
// 丢掉它详情就停在旧值，设计决定 D13），队列里只剩这类事件时才丢弃其中最旧的一条。每次积压只在开始丢弃时记录一条中文
// 日志，积压消除时再记录丢弃的总数。
//
// 合并（设计决定 D15）。回复片段（agent_message_chunk）很碎：实测一轮 1091 个字符的回复在 1.1 秒内有约 587 个片段，逐个推送
// 时 Hub 0.1.24 对每个事件都写库，并在 Panel 发起的运行中把它转成一条对话事件与一条任务事件发往云端（router.go 的
// handleNativeEvent），Panel 因此比实际进度晚约 7 秒才渲染完。Hub 用每个事件的 payload.text 整条替换同一条助手消息
// （conversation_events.go 的 buildConversationEventEnvelope），不依赖逐片段的事件。回复片段的 session.updated 因此经
// publishReplyProgress 按会话合并，与其他事件在 subscribeState.mu 下排队：
//   - 静默之后的第一条立即推送，同时开始 subscribeProgressWindow（200 毫秒，在 a.clock 上计时）的窗口；窗口内到达的只保留
//     最新的一条，窗口结束时可见内容（type、status、summary 与 payload，忽略 ID 与 CreatedAt）与上次推送的不同才推送，并开始
//     下一个窗口，相同就丢弃（例如回复超过 600 个字符、摘要不再变化之后）并回到静默。回复的变化因此最晚在 200 毫秒后推出。
//   - 同一会话的其他事件（run.started、工具步骤、目录变化与刷新、approval.*、run.*、session.info 与 session.deleted）推送
//     之前，先推出待推送的这一条（可见内容与上次推送的相同时丢弃），顺序与片段到达的顺序一致；工具步骤与其他事件不合并。
//   - 终态事件（run.*）之后停止窗口，该 Turn 的回复进度一律丢弃。
//   - 会话的最后一个订阅结束（没有订阅时也不保留）或 adapter.close 时，丢弃待推送的事件并停止窗口，之后不再推送。
//
// 计时器的回调在新的 goroutine 中执行，取得 mu 之后按会话的合并状态与窗口代数判断是否已经过期（终态、退订、新的 Turn 或
// adapter.close 都会让它失效）。Live 历史流的 turn 事件另由 history.go 按流节流（historyLiveInterval），不经过这里。
//
// 退订。bridgeserver 在 unsubscribe、stdout 不可写或服务端关闭时取消订阅的 context：转发 goroutine 随即移除订阅并关闭
// channel，之后不再推送（需求 13.8）。closeSubscriptions（adapter.close）结束全部订阅、停止轮询并丢弃待推送的回复进度；之后
// Subscribe 返回错误，publishSessionEvent 与 publishReplyProgress 直接丢弃事件（Close 期间结束的 Turn 仍会调用它们）。
//
// 轮询（需求 9.5、13.6、13.7、13.9）。全部订阅共用一个轮询 goroutine，同一时刻至多一次 refreshSessionList（session/list，
// 不加载会话），一次读取覆盖全部被订阅的会话。有新会话被订阅时立即读一次作为基线，之后每隔 a.pollInterval（默认 25 秒，
// 在 a.clock 上计时）读一次，单次读取以 a.responseDeadline 为限；没有任何订阅时不读取，也不计时。每轮只比较没有插件发起
// Active_Turn 的被订阅会话（Turn 进行中由实时更新推送事件）：
//   - 与上一次看到的记录相比标题、updatedAt 或 status 变化时，推送 status 为 idle、带 session_hint 的 session.info；
//   - 之前看到过、这次不在列表中时，推送 session.deleted，session_hint 取上一次看到的完整记录、change 为 deleted，之后不再
//     重复；之后又出现在列表中时推送 session.info，让 Hub 恢复目录条目；
//   - 从未在列表中看到过的会话（例如插件刚新建、尚未出现在列表中）等它出现时才记录基线，不判为删除。
//
// 轮询发现的变化只用来刷新 Hub 的会话目录，事件类型因此是 session.info（设计决定 D13）：Hub 0.1.24 照常应用它的
// session_hint，但不把它作为对话事件转给 Panel（internal/bridge/reverse_sync.go 的 shouldSuppressConversationEvent）。用
// session.updated 时，Hub 把 summary（“Kiro 会话已更新”）当作一条助手消息显示：会话在其他 Kiro 客户端（例如 Kiro IDE）中
// 持续更新时，Panel 里每个轮询间隔就多出一条。session_hint 的 metadata 与 listSessions 相同（sessionHintNow），目录条目被
// 整条替换时不会抹掉 agent_mode、source 与 status。
//
// 上一次看到的记录由本文件保存，listSessions 等刷新会话缓存不影响比较。其他组推送带 session_hint 的事件（run.* 终态、重命名）
// 或 session.deleted 之后，Hub 的会话目录已是最新：下一次比较只在标题与该提示不同时推送 session.info，插件自己的 Turn 带来
// 的 updatedAt 与 status 变化不再重复推送；session/list 读取期间收到这类事件的会话本轮不比较（列表可能早于该事件）。
//
// 轮询事件在取得 mu 之前构造（构造要调用其他组的函数）。构造期间该会话又推送了其他事件时（例如插件新 Turn 的 run.started），
// 轮询事件按构造时的状态给出的 detail_snapshot 与 session_hint 可能比它们旧：排在 run.started 之后的空闲详情会让 Hub 缓存的
// 详情在整个 Turn 内显示为空闲（Panel 因此可能不显示“停止生成”），直到终态事件才纠正。轮询事件只是幂等的刷新，这时放弃推送，
// 并把该会话的轮询状态恢复到这次比较之前：会话空闲之后的下一轮重新比较（其间其他组推送了目录提示时以提示为准，见上一段），
// 变化仍在时照常推送（subscribeDeliver）。

import (
	"context"
	"reflect"
	"slices"
	"sync"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

const (
	// subscribeQueueLimit 是每个订阅最多积压的事件数（不含转发 goroutine 正在交出的一条）。
	subscribeQueueLimit = 256
	// subscribeProgressWindow 是回复进度合并的窗口（设计决定 D15，见文件开头）：同一会话每个窗口至多推送一条回复进度事件，
	// 回复的变化最晚在窗口结束时推出，远小于需求 13.1 的 1 秒。
	subscribeProgressWindow = 200 * time.Millisecond
	// subscribeWhat 是订阅失败时错误消息中的操作名。
	subscribeWhat = "订阅 Kiro 会话"
)

// 轮询发现变化时推送的事件说明（固定文本，不含会话内容）。
const (
	subscribeSummaryUpdated      = "Kiro 会话已更新"
	subscribeSummaryTitleChanged = "Kiro 会话标题已更新"
	subscribeSummaryDeleted      = "Kiro 会话已删除"
)

// 日志消息（字段 session_id、event_type、limit 与 dropped）。
const (
	subscribeMsgDropping redact.Message = "订阅的事件积压已达上限，开始丢弃最旧的事件（先丢弃进度事件）"
	subscribeMsgDrained  redact.Message = "订阅的事件积压已消除"
)

// subscribeState 是订阅组的状态：按会话 ID 的订阅表、回复进度的合并状态、被订阅会话的轮询状态与轮询 goroutine 的控制。mu
// 只短暂持有，持有期间只读写本组状态、把事件追加到订阅的队列、建立或停止合并窗口的计时器（a.clock 的方法不回调本组），不调用
// 其他组的函数，也不写日志。
type subscribeState struct {
	mu     sync.Mutex
	closed bool
	done   chan struct{} // closeSubscriptions 时关闭

	subs     map[string]map[*subscribeSub]struct{} // 按会话 ID
	progress map[string]*subscribeProgress         // 回复进度的合并状态（设计决定 D15），按会话 ID；只为有订阅的会话保留
	watches  map[string]*subscribeWatch            // 被订阅会话的轮询状态，按会话 ID；会话的最后一个订阅结束时移除

	// hintSeq 是其他组推送目录提示（带 session_hint 的事件或 session.deleted）的次数，用来判断提示与 session/list 读取的先后。
	hintSeq uint64
	// needBaseline 表示有新被订阅的会话等待基线：轮询 goroutine 立即读一次 session/list。
	needBaseline bool
	polling      bool               // 轮询 goroutine 已启动（直到 closeSubscriptions 或 adapter.close 才退出）
	pollCancel   context.CancelFunc // 取消轮询 goroutine 的 context
	wake         chan struct{}      // 容量为 1：订阅增减时唤醒轮询 goroutine

	pumps sync.WaitGroup // 各订阅的转发 goroutine
}

func newSubscribeState() *subscribeState {
	return &subscribeState{
		done:     make(chan struct{}),
		subs:     map[string]map[*subscribeSub]struct{}{},
		progress: map[string]*subscribeProgress{},
		watches:  map[string]*subscribeWatch{},
		wake:     make(chan struct{}, 1),
	}
}

// subscribeProgress 是一个会话的回复进度合并状态（设计决定 D15，见文件开头），由 subscribeState.mu 保护。
type subscribeProgress struct {
	// runID 是正在合并的插件 Turn；ended 表示它的终态事件已经推送，之后它的回复进度事件一律丢弃。
	runID string
	ended bool
	// pending 是窗口内最新、尚未推送的回复进度事件；sent 是最近一次推送的回复进度事件，用来比较可见内容。
	pending *pluginbridge.PluginEvent
	sent    *pluginbridge.PluginEvent
	// timer 是窗口的计时器（在 a.clock 上计时），为 nil 表示静默；gen 是窗口的代数，过期的回调据此放弃。
	timer kiro.Timer
	gen   uint64
}

// sameAsSent 报告 ev 的可见内容是否与最近一次推送的回复进度事件相同。
func (p *subscribeProgress) sameAsSent(ev pluginbridge.PluginEvent) bool {
	return p.sent != nil && subscribeSameContent(*p.sent, ev)
}

// stop 结束当前窗口：停止计时器、丢弃待推送的事件，并让已经触发、尚未执行的回调失效。
func (p *subscribeProgress) stop() {
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
	}
	p.pending = nil
	p.gen++
}

// subscribeWatch 是一个被订阅会话的轮询状态，由 subscribeState.mu 保护。
type subscribeWatch struct {
	// seen 表示已在某次 session/list 结果中看到过该会话；last 是上一次看到的记录。
	seen bool
	last kiro.SessionSummary
	// gone 表示已推送 session.deleted（本文件或其他组），之后不再重复。
	gone bool
	// hinted 表示上次比较之后其他组推送过带 session_hint 的事件，hintTitle 是该提示的标题；hintSeq 是最近一次提示的序号。
	hinted    bool
	hintTitle string
	hintSeq   uint64
	// pushed 是推送给该会话订阅的事件数（deliverLocked 计数）：轮询事件构造期间它变化时放弃推送（subscribeDeliver）。
	pushed uint64
}

// subscribeSub 是一个订阅：有界队列，以及把队列中的事件交给 out 的转发 goroutine（subscribePump）。
type subscribeSub struct {
	sessionID string
	ctx       context.Context // bridgeserver 的流 context，取消即退订
	out       chan pluginbridge.PluginEvent
	signal    chan struct{} // 容量为 1：队列有新事件

	mu      sync.Mutex
	queue   []pluginbridge.PluginEvent
	dropped int // 本次积压中丢弃的事件数
}

// Subscribe 实现 adapter.subscribe（需求 9.5、13.1、13.6–13.9）：登记该会话的订阅并立即返回 channel，不加载会话、不等待
// 任何请求。ctx 是 bridgeserver 的流 context，unsubscribe、stdout 不可写或服务端关闭时取消：取消后立即停止推送并关闭
// channel。该会话的实时事件与 Turn 的终态事件经 publishSessionEvent 推送；会话第一次被订阅时，轮询 goroutine 在后台读一次
// session/list 作为基线，之后按 a.pollInterval 轮询（见文件开头）。会话 ID 为空时返回参数错误；adapter.close 之后返回
// 插件正在关闭的错误。
func (a *Adapter) Subscribe(ctx context.Context, session pluginbridge.NativeSession) (<-chan pluginbridge.PluginEvent, error) {
	id := sessionIDOf(session)
	if id == "" {
		return nil, invalidParams("订阅请求缺少会话 ID（native_session_id）")
	}
	sub := &subscribeSub{
		sessionID: id,
		ctx:       ctx,
		out:       make(chan pluginbridge.PluginEvent),
		signal:    make(chan struct{}, 1),
	}
	st := a.subs
	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		return nil, a.mapError(kiro.ErrSessionManagerClosed, subscribeWhat)
	}
	set := st.subs[id]
	if set == nil {
		set = map[*subscribeSub]struct{}{}
		st.subs[id] = set
	}
	set[sub] = struct{}{}
	if st.watches[id] == nil {
		st.watches[id] = &subscribeWatch{}
		st.needBaseline = true
	}
	var pollCtx context.Context
	if !st.polling {
		st.polling = true
		pollCtx, st.pollCancel = context.WithCancel(a.life)
	}
	st.pumps.Add(1)
	st.mu.Unlock()

	st.wakePoller()
	if pollCtx != nil {
		go a.subscribePollLoop(pollCtx)
	}
	go a.subscribePump(sub)
	return sub.out, nil
}

// ---- 跨组函数 ----

// publishSessionEvent 把 ev 原样推送给 sessionID 的每个订阅（需求 6.7、13.1、13.10）；没有订阅或 adapter.close 之后丢弃。
// 从不阻塞：只把事件追加到各订阅的有界队列，积压时按文件开头的规则丢弃并记录中文日志。推送之前先推出该会话待推送的回复进度
// 事件（设计决定 D15）；ev 是终态事件（run.*）时，推送之后结束该 Turn 的合并。带 session_hint 的事件与 session.deleted 同时
// 告诉轮询 Hub 的会话目录已是最新（见文件开头）。SessionHooks 的处理函数在会话的分发 goroutine 中调用它。
// 调用方：events.go（19.1）、approval.go（22.1）、control.go 的切换、rename 与 delete（26.2）、send.go 的详情刷新（20.2）。
func (a *Adapter) publishSessionEvent(sessionID string, ev pluginbridge.PluginEvent) {
	st := a.subs
	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		return
	}
	drops := st.flushProgressLocked(sessionID)
	st.noteLocked(sessionID, ev)
	drops = append(drops, st.deliverLocked(sessionID, ev)...)
	if subscribeTerminal(ev) {
		runID, _ := ev.Payload[payloadRunID].(string)
		st.endProgressLocked(sessionID, runID)
	}
	st.mu.Unlock()
	a.subscribeLogDrops(sessionID, drops)
}

// publishReplyProgress 推送插件 Turn runID 的回复进度事件（agent_message_chunk 对应的 session.updated），按设计决定 D15 合并
// （见文件开头）：静默之后的第一条立即推送并开始窗口，窗口内只保留最新的一条，窗口结束时可见内容与上次推送的不同才推送；
// 同一会话的其他事件推送之前先推出待推送的一条；该 Turn 的终态事件之后一律丢弃。没有订阅或 adapter.close 之后丢弃，也不保留
// 合并状态。与 publishSessionEvent 一样从不阻塞，可以在钩子中调用。
// 调用方：events.go 的 handleLiveUpdate（19.1）。
func (a *Adapter) publishReplyProgress(sessionID, runID string, ev pluginbridge.PluginEvent) {
	st := a.subs
	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		return
	}
	if len(st.subs[sessionID]) == 0 {
		st.dropProgressLocked(sessionID)
		st.mu.Unlock()
		return
	}
	var drops []string
	p := st.progress[sessionID]
	if p != nil && p.runID != runID {
		// 同一会话的另一个 Turn（上一个 Turn 的状态通常已由它的终态结束）：先按顺序推出上一个 Turn 待推送的事件。
		drops = st.flushProgressLocked(sessionID)
		p.stop()
		p = nil
	}
	if p == nil {
		p = &subscribeProgress{runID: runID}
		st.progress[sessionID] = p
	}
	switch {
	case p.ended:
		// 终态之后到达的同一 Turn 的进度：不再推送（SessionManager 按顺序分发同一会话的更新，正常不会出现）。
	case p.timer != nil:
		p.pending = &ev // 窗口内：只保留最新的一条
	case !p.sameAsSent(ev):
		drops = append(drops, st.deliverLocked(sessionID, ev)...)
		p.sent = &ev
		a.subscribeOpenWindowLocked(sessionID, p)
	}
	st.mu.Unlock()
	a.subscribeLogDrops(sessionID, drops)
}

// closeSubscriptions 在 adapter.close 时停止轮询并结束全部订阅：返回时各订阅的 channel 都已关闭。待推送的回复进度事件随之
// 丢弃，合并窗口的计时器停止。之后的 Subscribe 返回错误，publishSessionEvent 与 publishReplyProgress 丢弃事件。可以重复调用。
// 调用方：probe.go 的 Close（17.2）。
func (a *Adapter) closeSubscriptions() {
	st := a.subs
	st.mu.Lock()
	if !st.closed {
		st.closed = true
		close(st.done)
	}
	for id := range st.progress {
		st.dropProgressLocked(id)
	}
	cancel := st.pollCancel
	st.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	st.wakePoller()
	st.pumps.Wait()
}

// ---- 推送 ----

// wakePoller 唤醒轮询 goroutine（不阻塞）：它据此读取新会话的基线，或在没有订阅时停止计时。
func (st *subscribeState) wakePoller() {
	select {
	case st.wake <- struct{}{}:
	default:
	}
}

// deliverLocked 把 ev 追加到 sessionID 每个订阅的队列，返回其中开始丢弃事件的订阅所丢弃的事件类型（调用方解锁后记录日志）。
// 同时为该会话的轮询状态计数（subscribeWatch.pushed）。调用方持有 st.mu。
func (st *subscribeState) deliverLocked(sessionID string, ev pluginbridge.PluginEvent) []string {
	if w := st.watches[sessionID]; w != nil {
		w.pushed++
	}
	var drops []string
	for sub := range st.subs[sessionID] {
		if dropped, first := sub.push(ev); first {
			drops = append(drops, dropped)
		}
	}
	return drops
}

// noteLocked 记下其他组推送的目录提示（带 session_hint 的事件或 session.deleted），供轮询判断 Hub 的会话目录是否已是最新。
// 只处理被订阅的会话。调用方持有 st.mu。
func (st *subscribeState) noteLocked(sessionID string, ev pluginbridge.PluginEvent) {
	w := st.watches[sessionID]
	if w == nil {
		return
	}
	hint, _ := ev.Payload[payloadSessionHint].(map[string]any)
	change, _ := hint["change"].(string)
	deleted := ev.Type == eventSessionDeleted || change == hintChangeDeleted
	if hint == nil && !deleted {
		return
	}
	st.hintSeq++
	w.hintSeq = st.hintSeq
	if deleted {
		w.gone, w.hinted = true, false
		return
	}
	title, _ := hint["title"].(string)
	w.gone, w.hinted, w.hintTitle = false, true, title
}

// subscribeLogDrops 为开始丢弃事件的订阅各记录一条日志。
func (a *Adapter) subscribeLogDrops(sessionID string, drops []string) {
	for _, eventType := range drops {
		a.log.Warn(subscribeMsgDropping, redact.String("session_id", sessionID), redact.String("event_type", eventType),
			redact.Int("limit", subscribeQueueLimit))
	}
}

// ---- 回复进度的合并（设计决定 D15，见文件开头）----

// subscribeOpenWindowLocked 为 p 开始一个新的窗口：subscribeProgressWindow 之后在 a.clock 上调用 subscribeProgressWindowEnd。
// 调用方持有 st.mu。
func (a *Adapter) subscribeOpenWindowLocked(sessionID string, p *subscribeProgress) {
	p.gen++
	gen := p.gen
	p.timer = a.clock.AfterFunc(subscribeProgressWindow, func() { a.subscribeProgressWindowEnd(sessionID, p, gen) })
}

// subscribeProgressWindowEnd 是窗口计时器的回调（在新的 goroutine 中执行）：窗口内有待推送的事件、且可见内容与上次推送的不同
// 时推送它并开始下一个窗口，否则丢弃它并回到静默。窗口已被终态、退订、新的 Turn 或 adapter.close 结束（合并状态已换掉或代数
// 已变）时什么也不做。
func (a *Adapter) subscribeProgressWindowEnd(sessionID string, p *subscribeProgress, gen uint64) {
	st := a.subs
	st.mu.Lock()
	if st.closed || st.progress[sessionID] != p || p.gen != gen {
		st.mu.Unlock()
		return
	}
	p.timer = nil
	ev := p.pending
	p.pending = nil
	var drops []string
	if ev != nil && !p.sameAsSent(*ev) {
		drops = st.deliverLocked(sessionID, *ev)
		p.sent = ev
		a.subscribeOpenWindowLocked(sessionID, p)
	}
	st.mu.Unlock()
	a.subscribeLogDrops(sessionID, drops)
}

// flushProgressLocked 在推送 sessionID 的其他事件之前推出待推送的回复进度事件，保持同一会话事件的顺序；可见内容与上次推送的
// 相同时丢弃它。窗口照常计时。返回开始丢弃事件的订阅所丢弃的事件类型。调用方持有 st.mu。
func (st *subscribeState) flushProgressLocked(sessionID string) []string {
	p := st.progress[sessionID]
	if p == nil || p.pending == nil {
		return nil
	}
	ev := p.pending
	p.pending = nil
	if p.sameAsSent(*ev) {
		return nil
	}
	p.sent = ev
	return st.deliverLocked(sessionID, *ev)
}

// endProgressLocked 在 sessionID 的终态事件推送之后结束 Turn runID 的合并：停止窗口，之后该 Turn 的回复进度一律丢弃。
// 调用方持有 st.mu。
func (st *subscribeState) endProgressLocked(sessionID, runID string) {
	if p := st.progress[sessionID]; p != nil {
		p.stop()
	}
	if runID == "" || len(st.subs[sessionID]) == 0 {
		delete(st.progress, sessionID)
		return
	}
	st.progress[sessionID] = &subscribeProgress{runID: runID, ended: true}
}

// dropProgressLocked 丢弃 sessionID 的合并状态与待推送的事件并停止窗口：会话的最后一个订阅结束、没有订阅或 adapter.close。
// 调用方持有 st.mu。
func (st *subscribeState) dropProgressLocked(sessionID string) {
	if p := st.progress[sessionID]; p != nil {
		p.stop()
		delete(st.progress, sessionID)
	}
}

// subscribeTerminal 报告 ev 是否是终态事件 run.completed、run.interrupted 或 run.failed。
func subscribeTerminal(ev pluginbridge.PluginEvent) bool {
	switch ev.Type {
	case eventRunCompleted, eventRunInterrupted, eventRunFailed:
		return true
	}
	return false
}

// subscribeSameContent 报告两个事件的可见内容是否相同：type、status、summary 与 payload 都相同，忽略每个事件都不同的 ID 与
// CreatedAt（设计决定 D15）。
func subscribeSameContent(x, y pluginbridge.PluginEvent) bool {
	return x.Type == y.Type && x.Status == y.Status && x.Summary == y.Summary && reflect.DeepEqual(x.Payload, y.Payload)
}

// push 把 ev 追加到队列，从不阻塞。队列已满时先丢弃一条（subscribeDropIndex），返回被丢弃事件的类型，以及它是否是本次
// 积压中第一条被丢弃的事件。
func (s *subscribeSub) push(ev pluginbridge.PluginEvent) (dropped string, first bool) {
	s.mu.Lock()
	if len(s.queue) >= subscribeQueueLimit {
		i := subscribeDropIndex(s.queue)
		dropped = s.queue[i].Type
		s.queue = slices.Delete(s.queue, i, i+1)
		s.dropped++
		first = s.dropped == 1
	}
	s.queue = append(s.queue, ev)
	s.mu.Unlock()
	select {
	case s.signal <- struct{}{}:
	default:
	}
	return dropped, first
}

// pop 取出队首的事件；队列为空时 ok 为 false。队列因此变空、且本次积压中丢弃过事件时，drained 为丢弃的总数（计数随之清零）。
func (s *subscribeSub) pop() (ev pluginbridge.PluginEvent, ok bool, drained int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.queue) == 0 {
		return pluginbridge.PluginEvent{}, false, 0
	}
	ev = s.queue[0]
	s.queue[0] = pluginbridge.PluginEvent{}
	s.queue = s.queue[1:]
	if len(s.queue) == 0 {
		s.queue = nil
		drained, s.dropped = s.dropped, 0
	}
	return ev, true, drained
}

// subscribeDropIndex 返回队列满时要丢弃的事件的下标：最旧的进度事件；队列里没有进度事件时为最旧的一条。
func subscribeDropIndex(queue []pluginbridge.PluginEvent) int {
	for i, ev := range queue {
		if !subscribeKeep(ev) {
			return i
		}
	}
	return 0
}

// subscribeKeep 报告事件在积压时是否尽量保留：终态、审批与删除事件，session.info（只刷新 Hub 的目录条目或缓存详情，与带
// session_hint 的 session.updated 同等对待，设计决定 D13），以及带 session_hint 的目录事件。
func subscribeKeep(ev pluginbridge.PluginEvent) bool {
	switch ev.Type {
	case eventRunCompleted, eventRunInterrupted, eventRunFailed, eventApprovalRequired, eventApprovalResolve, eventSessionDeleted,
		eventSessionInfo:
		return true
	}
	_, hinted := ev.Payload[payloadSessionHint]
	return hinted
}

// subscribePump 是订阅的转发 goroutine：按顺序把队列中的事件交给 sub.out，直到订阅的 context 取消或 closeSubscriptions；
// 退出时移除订阅并关闭 channel。
func (a *Adapter) subscribePump(sub *subscribeSub) {
	st := a.subs
	defer st.pumps.Done()
	defer close(sub.out)
	defer a.subscribeRemove(sub)
	for {
		ev, ok, drained := sub.pop()
		if drained > 0 {
			a.log.Info(subscribeMsgDrained, redact.String("session_id", sub.sessionID), redact.Int("dropped", drained))
		}
		if !ok {
			select {
			case <-sub.signal:
				continue
			case <-sub.ctx.Done():
				return
			case <-st.done:
				return
			}
		}
		if sub.ctx.Err() != nil || subscribeChanClosed(st.done) {
			return
		}
		select {
		case sub.out <- ev:
		case <-sub.ctx.Done():
			return
		case <-st.done:
			return
		}
	}
}

// subscribeRemove 移除订阅；会话的最后一个订阅结束时一并移除它的轮询状态，并丢弃待推送的回复进度事件、停止合并窗口（设计
// 决定 D15）。随后唤醒轮询 goroutine：没有任何订阅时它停止计时。
func (a *Adapter) subscribeRemove(sub *subscribeSub) {
	st := a.subs
	st.mu.Lock()
	if set := st.subs[sub.sessionID]; set != nil {
		delete(set, sub)
		if len(set) == 0 {
			delete(st.subs, sub.sessionID)
			delete(st.watches, sub.sessionID)
			st.dropProgressLocked(sub.sessionID)
		}
	}
	st.mu.Unlock()
	st.wakePoller()
}

// ---- 轮询 ----

// subscribePollLoop 是轮询 goroutine：按 subscribePollWait 给出的时机读取 session/list 并比较，直到 closeSubscriptions 或
// adapter.close（ctx 派生自 a.life）。
func (a *Adapter) subscribePollLoop(ctx context.Context) {
	for a.subscribePollWait(ctx) {
		a.subscribePollOnce(ctx)
	}
}

// subscribePollWait 等到下一轮轮询的时机：有新被订阅的会话等待基线时立即返回 true；有订阅时在 a.clock 上计时 a.pollInterval
// （订阅增减不重新计时）；没有任何订阅时停止计时，只等新的订阅（需求 13.9）。ctx 结束或订阅已全部关闭时返回 false。
func (a *Adapter) subscribePollWait(ctx context.Context) bool {
	st := a.subs
	var timer kiro.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		st.mu.Lock()
		closed, need, active := st.closed, st.needBaseline, len(st.watches) > 0
		st.mu.Unlock()
		switch {
		case closed:
			return false
		case need:
			return true
		case active && timer == nil:
			timer = a.clock.NewTimer(a.pollInterval)
		case !active && timer != nil:
			timer.Stop()
			timer = nil
		}
		var fire <-chan time.Time
		if timer != nil {
			fire = timer.C()
		}
		select {
		case <-fire:
			return true
		case <-st.wake:
		case <-ctx.Done():
			return false
		}
	}
}

// subscribeChange 是一轮比较发现的一处变化。
type subscribeChange struct {
	sessionID string
	watch     *subscribeWatch
	// seq 是比较时的 watch.hintSeq：构造事件期间其他组又推送了该会话的目录提示时放弃推送。
	seq uint64
	// rec 是 session.info 的最新记录，或 session.deleted 时上一次看到的记录。
	rec      kiro.SessionSummary
	deleted  bool
	retitled bool
	// prev 是这次比较之前的轮询状态（副本）：构造期间该会话推送了其他事件、放弃推送时据此恢复，下一轮重新比较。
	prev subscribeWatch
}

// subscribePollOnce 读一次 session/list 并比较（subscribePollChanges），逐个推送发现的变化（subscribeEmit）。
func (a *Adapter) subscribePollOnce(ctx context.Context) {
	for _, c := range a.subscribePollChanges(ctx) {
		a.subscribeEmit(c)
	}
}

// subscribePollChanges 读一次 session/list（以 a.responseDeadline 为限），比较全部被订阅、没有插件发起 Active_Turn 的会话，
// 返回发现的变化。没有需要比较的会话时不读取；读取出错时（refreshSessionList 已记录日志）基线不变，下一轮再试。
func (a *Adapter) subscribePollChanges(ctx context.Context) []subscribeChange {
	st := a.subs
	st.mu.Lock()
	st.needBaseline = false
	start := st.hintSeq
	ids := make([]string, 0, len(st.watches))
	for id := range st.watches {
		ids = append(ids, id)
	}
	st.mu.Unlock()

	if ids = a.subscribeIdle(ids); len(ids) == 0 {
		return nil
	}
	lctx, cancel := a.withTimeout(ctx, a.responseDeadline)
	list, err := a.refreshSessionList(lctx)
	cancel()
	if err != nil {
		return nil
	}
	listed := make(map[string]kiro.SessionSummary, len(list))
	for _, rec := range list {
		if _, dup := listed[rec.SessionID]; !dup {
			listed[rec.SessionID] = rec
		}
	}
	// 读取期间开始了 Turn 的会话本轮不比较：Turn 的进度由实时更新推送。
	ids = a.subscribeIdle(ids)
	titles := make(map[string]string, len(ids))
	for _, id := range ids {
		if rec, ok := listed[id]; ok {
			titles[id] = subscribeHintTitle(rec)
		}
	}
	return a.subscribeCompare(ids, listed, titles, start)
}

// subscribeIdle 返回 ids 中没有插件发起 Active_Turn 的会话。
func (a *Adapter) subscribeIdle(ids []string) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, busy := a.sm.ActiveTurn(id); !busy {
			out = append(out, id)
		}
	}
	return out
}

// subscribeCompare 把这一轮的列表与各会话上一次看到的记录比较（规则见文件开头），更新基线并返回需要推送的变化。titles 是
// 列表中各会话在 session_hint 中的标题，用来与其他组推送的提示比较；start 是读取开始时的 hintSeq。
func (a *Adapter) subscribeCompare(ids []string, listed map[string]kiro.SessionSummary, titles map[string]string, start uint64) []subscribeChange {
	st := a.subs
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed {
		return nil
	}
	var out []subscribeChange
	for _, id := range ids {
		w := st.watches[id]
		if w == nil || w.hintSeq > start {
			continue // 已退订，或读取期间其他组推送了该会话的目录提示（列表可能早于它），下一轮再比较
		}
		cur, present := listed[id]
		change := subscribeChange{sessionID: id, watch: w, seq: w.hintSeq, rec: cur, prev: *w}
		switch {
		case !w.seen:
			// 第一次看到：只记录基线。从未看到过的会话不判为删除。
			if present {
				w.seen, w.last, w.gone = true, cur, false
			}
			w.hinted = false
			continue
		case !present:
			w.hinted = false
			if w.gone {
				continue
			}
			w.gone = true
			change.rec, change.deleted = w.last, true
		case w.gone:
			// 推送过删除后又出现在列表中：推送 session.info，让 Hub 恢复目录条目。
			change.retitled = cur.Title != w.last.Title
			w.gone, w.last, w.hinted = false, cur, false
		case w.hinted:
			// Hub 刚从其他组的事件得到目录提示：只有标题与提示不同时才推送。
			retitled := titles[id] != w.hintTitle
			w.last, w.hinted = cur, false
			if !retitled {
				continue
			}
			change.retitled = true
		default:
			changed := subscribeChanged(w.last, cur)
			change.retitled = cur.Title != w.last.Title
			w.last = cur
			if !changed {
				continue
			}
		}
		out = append(out, change)
	}
	return out
}

// subscribeEmit 构造并推送一处变化的事件（subscribeBuild 与 subscribeDeliver）。
func (a *Adapter) subscribeEmit(c subscribeChange) {
	if ev, mark, ok := a.subscribeBuild(c); ok {
		a.subscribeDeliver(c, ev, mark)
	}
}

// subscribeBuild 构造一处变化的事件：session.info（idle，设计决定 D13，见文件开头）带最新记录的 session_hint 与
// detail_snapshot（D14：Hub 0.1.24 的详情缓存命中后只由事件刷新，其他客户端改的标题随之更新）；session.deleted（completed）
// 带上一次看到的完整记录、change 为 deleted 的 session_hint，native_session 的 cwd 同样取自该记录（会话已不在缓存中）。两者的
// session_hint 都经 sessionHintNow 带上与 listSessions 相同的 metadata。mark 是构造之前推送给该会话的事件数
// （subscribeWatch.pushed），交给 subscribeDeliver 判断构造期间是否推送了其他事件。构造要调用其他组的函数，因此不持有
// st.mu；会话已退订或 adapter.close 之后 ok 为 false，不构造。
func (a *Adapter) subscribeBuild(c subscribeChange) (ev pluginbridge.PluginEvent, mark uint64, ok bool) {
	st := a.subs
	st.mu.Lock()
	if ok = !st.closed && st.watches[c.sessionID] == c.watch; ok {
		mark = c.watch.pushed
	}
	st.mu.Unlock()
	if !ok {
		return ev, 0, false
	}
	if c.deleted {
		native := a.nativeSessionPayload(c.sessionID)
		if c.rec.Cwd != "" {
			native["cwd"] = c.rec.Cwd
		}
		ev = a.sessionEvent(c.sessionID, eventSessionDeleted, statusCompleted, subscribeSummaryDeleted, map[string]any{
			payloadNativeSession: native,
			payloadSessionHint:   a.sessionHintNow(c.rec, hintChangeDeleted),
		})
	} else {
		summary := subscribeSummaryUpdated
		if c.retitled {
			summary = subscribeSummaryTitleChanged
		}
		ev = a.sessionEvent(c.sessionID, eventSessionInfo, statusIdle, summary, map[string]any{
			payloadSessionHint:    a.sessionHintNow(c.rec, ""),
			payloadDetailSnapshot: a.detailSnapshot(c.sessionID),
		})
	}
	return ev, mark, true
}

// subscribeDeliver 推送 subscribeBuild 构造的事件 ev（mark 是构造之前推送给该会话的事件数）。与 publishSessionEvent 相同，先推出
// 待推送的回复进度事件（设计决定 D15；轮询只比较没有插件 Turn 的会话，通常没有）。下列情况放弃推送：
//   - 会话已退订或 adapter.close；
//   - 构造期间其他组推送了该会话的目录提示（比这次的列表新），之后的比较以该提示为准；
//   - 构造期间该会话推送了其他事件（见文件开头）：ev 可能比它们旧，排在后面会把 Hub 缓存的详情或目录条目改回旧值。这时把轮询
//     状态恢复到这次比较之前（c.prev），下一轮重新比较。
func (a *Adapter) subscribeDeliver(c subscribeChange, ev pluginbridge.PluginEvent, mark uint64) {
	st := a.subs
	st.mu.Lock()
	var drops []string
	w := st.watches[c.sessionID]
	switch {
	case st.closed || w != c.watch || w.hintSeq != c.seq:
		// 已退订、正在关闭，或有更新的目录提示：放弃。
	case w.pushed != mark:
		// 比较只改动了这三项；比较之后没有新的目录提示（hintSeq 未变），其他组也没有改动它们。
		w.last, w.gone, w.hinted = c.prev.last, c.prev.gone, c.prev.hinted
	default:
		drops = st.flushProgressLocked(c.sessionID)
		drops = append(drops, st.deliverLocked(c.sessionID, ev)...)
	}
	st.mu.Unlock()
	a.subscribeLogDrops(c.sessionID, drops)
}

// subscribeChanged 报告两次 session/list 之间会话的标题、updatedAt 或 status 是否变化（需求 13.6）。
func subscribeChanged(prev, cur kiro.SessionSummary) bool {
	return prev.Title != cur.Title || !prev.UpdatedAt.Equal(cur.UpdatedAt) || prev.Status != cur.Status
}

// subscribeHintTitle 返回 rec 在 session_hint 中的标题（sessionHint 会截断过长的标题），用来与其他组推送的提示比较。
func subscribeHintTitle(rec kiro.SessionSummary) string {
	title, _ := sessionHint(rec, "")["title"].(string)
	return title
}

// subscribeChanClosed 报告 ch 是否已关闭。
func subscribeChanClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}
