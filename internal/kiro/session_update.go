package kiro

// 本文件实现 SessionManager 对 session/update 的处理（需求 5.7、13.5、17.11）：按 sessionId 分发，回放与
// Synthetic_Closure 的标注，以及会话打开期间的正文缓存（Transcript，供历史流与 verifyVisibility 在会话已打开时
// 使用，设计 History Reading）。
//
// 回放：某会话 session/load 返回之前收到的该会话更新，以及带 _meta.kiro.replay 标记的更新（包括 load 返回之后
// 仍在途的回放），只用于重建状态，不交给 SessionHooks.Update。Synthetic_Closure（boundarySource 为 recovered，或
// messageId 以 -synthetic 结尾）在正文中单独标注，历史流不把它当作 Turn 的结果。

import (
	"slices"
	"strings"
)

// LiveUpdate 是交给 SessionHooks.Update 的一条实时 session/update。
type LiveUpdate struct {
	SessionID string
	// Update 是更新本身，未经修改。
	Update SessionUpdate
	// RunID 是该更新到达时会话上由插件发起的 Active_Turn 的 Run_ID；没有时为空（例如加载之后尾随的状态更新）。
	RunID string
	// Reply 是该 Turn 截至这条更新的回复正文：agent_message_chunk 的文本，不含 agent_thought_chunk（需求 13.3）；
	// RunID 为空时为空串。
	Reply string
	// Tool 是 tool_call 与 tool_call_update 按 toolCallId 合并后的工具调用状态（需求 5.8、13.2）；RunID 为空或
	// 不是工具调用更新时为 nil。
	Tool *ToolCallState
	// CatalogChanged 报告这条 config_option_update 或 current_mode_update 是否改变了该会话的 Option_Catalog 或当前
	// 选择（需求 13.4）；其他更新为 false。
	CatalogChanged bool
}

// Transcript 是会话打开期间缓存的正文：最近一次 session/load 的回放与之后的实时更新（会话由本进程新建时只有实时
// 更新），以及插件发出的 prompt。会话关闭后清空，下次读取重新加载。
type Transcript struct {
	SessionID string
	// Entries 先是回放（按到达顺序，包括 load 返回之后仍在途的回放），再是插件的 prompt 与实时更新（按发生顺序）。
	Entries []TranscriptEntry
	// ReplayWindow 是最近一次加载响应的 _meta.replayWindow，其 OldestLoadedMessageID 可作为 _kiro/session/history
	// 的游标向前翻页；为 nil 表示整个会话已回放完，或会话由本进程新建。
	ReplayWindow *ReplayWindow
	// OpenedVia 是打开会话的方法：MethodSessionLoad 或 MethodSessionNew。
	OpenedVia string
}

// TranscriptEntry 是正文中的一条更新。
type TranscriptEntry struct {
	// Update 是更新本身；图片内容块的 base64 数据已删去（需求 11.7）。
	Update SessionUpdate
	// Replay 为 true 表示回放：session/load 返回之前收到，或带 _meta.kiro.replay 标记（需求 13.5）。
	Replay bool
	// SyntheticClosure 为 true 表示这是 Synthetic_Closure（需求 17.11），不代表 Turn 的真实结果。
	SyntheticClosure bool
	// RunID 是实时更新所属的插件 Turn；回放与不属于插件 Turn 的更新为空。
	RunID string
	// Prompt 为 true 表示这是插件发出的 prompt 内容块：Kiro 不回显用户消息，这里按 user_message_chunk 的形状补上，
	// 收到 user_message_id_assigned 之后 _meta.kiro.messageId 为 Kiro 分配的用户消息 ID。
	Prompt bool
}

// IsSyntheticClosure 报告 u 是否是 Synthetic_Closure：session/load 为其他客户端尚未结束的 Turn 合成的收尾，
// boundarySource 为 recovered，或 messageId 以 -synthetic 结尾（合成的工具失败结果与 turn_end）。
func IsSyntheticClosure(u SessionUpdate) bool {
	k := u.Meta.Kiro
	return k.BoundarySource == BoundaryRecovered || strings.HasSuffix(k.MessageID, "-synthetic")
}

// Transcript 返回会话打开期间缓存的正文；会话没有打开时 ok 为 false。
func (m *SessionManager) Transcript(sessionID string) (Transcript, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sessions[sessionID]
	if s == nil || !s.opened {
		return Transcript{}, false
	}
	var window *ReplayWindow
	if s.window != nil {
		w := *s.window
		window = &w
	}
	return Transcript{SessionID: s.id, Entries: slices.Clone(s.transcript), ReplayWindow: window, OpenedVia: s.openedVia}, true
}

// onSessionUpdate 是 Client.OnSessionUpdate 的回调，在连接的读取 goroutine 中按到达顺序执行：更新会话状态
// （Option_Catalog、Active_Turn 的回复与工具调用、正文缓存），实时更新排进该会话的分发队列。从不阻塞。
func (m *SessionManager) onSessionUpdate(sessionID string, u SessionUpdate) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.stateLocked(sessionID)
	marked := u.IsReplay()
	replay := marked || s.loading
	lu := LiveUpdate{SessionID: sessionID, Update: u}
	if !marked {
		// 带回放标记的历史更新不改变目录：当前目录以加载响应为准。
		lu.CatalogChanged = m.applyCatalogUpdateLocked(s, u)
	}
	if t := s.active; t != nil && !replay {
		lu.RunID = t.runID
		lu.Tool = t.applyLocked(s, u)
		lu.Reply = t.reply.String()
	}
	if s.opened || s.loading {
		e := TranscriptEntry{Update: sessStripImages(u), Replay: replay, SyntheticClosure: IsSyntheticClosure(u), RunID: lu.RunID}
		if replay {
			// load 返回之后仍在途的回放排在回放部分的末尾，不排到之后写出的 prompt 与实时更新后面。
			s.transcript = slices.Insert(s.transcript, s.replayN, e)
			s.replayN++
		} else {
			s.transcript = append(s.transcript, e)
		}
	}
	if replay {
		return
	}
	m.enqueueLocked(s, func(h SessionHooks) {
		if h.Update != nil {
			h.Update(lu)
		}
	})
}

// sessStripImages 返回删去了图片 base64 数据的 u（回放与历史中的用户图片带完整数据，需求 11.7）；u 本身不变。
func sessStripImages(u SessionUpdate) SessionUpdate {
	if c := u.Content; c != nil && c.Type == ContentTypeImage && c.Data != "" {
		block := *c
		block.Data = ""
		u.Content = &block
	}
	cloned := false
	for i := range u.ToolContent {
		c := u.ToolContent[i].Content
		if c == nil || c.Type != ContentTypeImage || c.Data == "" {
			continue
		}
		if !cloned {
			u.ToolContent = slices.Clone(u.ToolContent) // 不修改调用方的切片
			cloned = true
		}
		block := *c
		block.Data = ""
		u.ToolContent[i].Content = &block
	}
	return u
}
