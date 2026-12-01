package main

import (
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"
)

// replyWindow 是回复进度事件的合并窗口，与插件相同（设计决定 D15）：同一会话每个窗口至多推送一条回复进度事件。
const replyWindow = 200 * time.Millisecond

// replyState 是一个会话的回复进度合并状态，由 a.mu 保护：静默之后的第一条立即推送并开始窗口，窗口内只保留最新的一条，
// 窗口结束时回复有变化才推送；其他事件推送之前先推出待推送的一条，终态事件之后结束合并。
type replyState struct {
	pending *pluginbridge.PluginEvent
	sent    string // 最近一次推送的回复（summary）
	hasSent bool
	timer   *time.Timer
	gen     int
}

// pushReply 按设计决定 D15 推送回复片段的进度事件（不阻塞）。
func (a *adapter) pushReply(sid string, ev pluginbridge.PluginEvent) {
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = time.Now().UTC()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if ev.ID == "" {
		ev.ID = a.newIDLocked("event")
	}
	p := a.replies[sid]
	if p == nil {
		p = &replyState{}
		a.replies[sid] = p
	}
	switch {
	case p.timer != nil:
		p.pending = &ev
	case !p.hasSent || p.sent != ev.Summary:
		a.deliverLocked(sid, ev)
		p.sent, p.hasSent = ev.Summary, true
		a.openReplyWindowLocked(sid, p)
	}
}

// openReplyWindowLocked 开始新的窗口；调用方必须持有 a.mu。
func (a *adapter) openReplyWindowLocked(sid string, p *replyState) {
	p.gen++
	gen := p.gen
	p.timer = time.AfterFunc(replyWindow, func() { a.replyWindowEnd(sid, p, gen) })
}

// replyWindowEnd 是窗口计时器的回调：有待推送的一条且回复有变化时推送它并开始下一个窗口，否则回到静默。
func (a *adapter) replyWindowEnd(sid string, p *replyState, gen int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.replies[sid] != p || p.gen != gen {
		return
	}
	p.timer = nil
	ev := p.pending
	p.pending = nil
	if ev != nil && (!p.hasSent || p.sent != ev.Summary) {
		a.deliverLocked(sid, *ev)
		p.sent, p.hasSent = ev.Summary, true
		a.openReplyWindowLocked(sid, p)
	}
}

// flushReplyLocked 在推送会话的其他事件之前推出待推送的回复进度事件（回复与上次推送的相同时丢弃）；调用方必须持有 a.mu。
func (a *adapter) flushReplyLocked(sid string) {
	p := a.replies[sid]
	if p == nil || p.pending == nil {
		return
	}
	ev := p.pending
	p.pending = nil
	if p.hasSent && p.sent == ev.Summary {
		return
	}
	a.deliverLocked(sid, *ev)
	p.sent, p.hasSent = ev.Summary, true
}

// endReplyLocked 在终态事件之后结束会话的合并并停止窗口；调用方必须持有 a.mu。
func (a *adapter) endReplyLocked(sid string) {
	if p := a.replies[sid]; p != nil {
		if p.timer != nil {
			p.timer.Stop()
		}
		p.gen++
		delete(a.replies, sid)
	}
}
