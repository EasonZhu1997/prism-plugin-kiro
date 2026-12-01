package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"
)

// run 是插件发起的一个 Turn。
type run struct {
	id, sid  string
	reply    strings.Builder
	ackOnce  sync.Once
	ackCh    chan struct{}
	done     chan struct{}
	terminal pluginbridge.PluginEvent
	errText  string
}

func (r *run) ack() { r.ackOnce.Do(func() { close(r.ackCh) }) }

// acked 报告 Turn 是否已被 Kiro 受理。
func (r *run) acked() bool {
	select {
	case <-r.ackCh:
		return true
	default:
		return false
	}
}

// approval 是待处理的 Approval_Request。
type approval struct {
	id, sid, runID     string
	reqID              json.RawMessage
	title, description string
	options            [][2]string // optionId、name
}

func (ap *approval) actions() []map[string]any {
	var out []map[string]any
	for _, o := range ap.options {
		out = append(out, map[string]any{"id": o[0], "label": o[1]})
	}
	return out
}

func (ap *approval) view() map[string]any {
	return map[string]any{"approval_request_id": ap.id, "title": ap.title, "actions": ap.actions()}
}

func (a *adapter) Send(ctx context.Context, session pluginbridge.NativeSession, msg pluginbridge.InboundMessage) (pluginbridge.SendReceipt, error) {
	var none pluginbridge.SendReceipt
	if strings.TrimSpace(msg.Text) == "" && len(msg.Attachments) == 0 {
		return none, errors.New("消息既没有文本也没有附件")
	}
	s, err := a.known(ctx, session.NativeSessionID)
	if err != nil {
		return none, err
	}
	lock := a.sessLock(s.id)
	lock.Lock()
	a.mu.Lock()
	busy, open := s.run != nil, s.open
	a.mu.Unlock()
	if busy {
		lock.Unlock()
		return none, errors.New("session_busy：会话正在执行任务，请等待结束或先中断")
	}
	if !open {
		if _, _, _, err := a.load(ctx, s); err != nil {
			lock.Unlock()
			return none, err
		}
	}
	return a.prompt(ctx, s, msg, lock)
}

// prompt 登记 Turn 并写出 session/prompt，随即释放会话的操作锁，再等待 Prompt_Acknowledgement。
func (a *adapter) prompt(ctx context.Context, s *sess, msg pluginbridge.InboundMessage, lock *sync.Mutex) (pluginbridge.SendReceipt, error) {
	a.mu.Lock()
	r := &run{id: a.newIDLocked("run"), sid: s.id, ackCh: make(chan struct{}), done: make(chan struct{})}
	s.run = r
	a.runs[r.id] = r
	a.lastRun[s.id] = r.id
	conn := a.conn
	a.mu.Unlock()
	ch, err := conn.start("session/prompt", map[string]any{"sessionId": s.id, "prompt": []any{map[string]any{"type": "text", "text": msg.Text}}})
	lock.Unlock()
	if err != nil {
		a.finishRun(r, "", err.Error())
		return pluginbridge.SendReceipt{}, fmt.Errorf("发送消息失败：%v", err)
	}
	go func() {
		reply, ok := <-ch
		switch {
		case !ok:
			a.finishRun(r, "", "kiro-cli 意外退出")
		case reply.err != nil:
			a.finishRun(r, "", reply.err.Message)
		default:
			var res struct {
				StopReason string `json:"stopReason"`
			}
			_ = json.Unmarshal(reply.result, &res)
			a.finishRun(r, res.StopReason, "")
		}
	}()
	receipt := pluginbridge.SendReceipt{NativeMessageID: r.id, CanonicalNativeSessionID: s.id, Accepted: true}
	select {
	case <-r.ackCh:
		receipt.Visible, receipt.Detail = true, "Kiro 已受理"
	case <-r.done:
		if r.errText != "" {
			return pluginbridge.SendReceipt{}, fmt.Errorf("Kiro 拒绝了这条消息：%s", r.errText)
		}
		receipt.Visible, receipt.Detail = true, "Kiro 已受理"
	case <-time.After(25 * time.Second):
		receipt.Detail = "Kiro 尚未确认收到消息"
	}
	return receipt, nil
}

// finishRun 在 prompt 的响应或错误到达后收尾：推送终态事件，以 cancelled 回复仍待处理的审批，最后关闭会话。
func (a *adapter) finishRun(r *run, stop, errText string) {
	lock := a.sessLock(r.sid)
	lock.Lock()
	defer lock.Unlock()
	a.mu.Lock()
	s := a.sessions[r.sid]
	ev := pluginbridge.PluginEvent{ID: a.newIDLocked("event"), Summary: clipRunes(r.reply.String(), 600)}
	switch {
	case errText != "":
		ev.Type, ev.Status, ev.Summary = "run.failed", "failed", "Kiro 返回错误："+errText
	case stop == "end_turn":
		ev.Type, ev.Status = "run.completed", "completed"
	case stop == "cancelled":
		ev.Type, ev.Status = "run.interrupted", "interrupted"
	default:
		ev.Type, ev.Status, ev.Summary = "run.failed", "failed", "Kiro 结束了任务："+stop
	}
	var payload map[string]any
	if s != nil {
		if s.run == r {
			s.run = nil
		}
		payload = a.basePayloadLocked(s)
		payload["session_hint"] = a.sessionHintLocked(s)
		payload["detail_snapshot"] = a.detailLocked(s)
	} else {
		payload = map[string]any{"session_id": r.sid}
	}
	payload["run_id"] = r.id
	ev.Payload = payload
	r.terminal, r.errText = ev, errText
	var pending []*approval
	for id, ap := range a.approvals {
		if ap.sid == r.sid {
			pending = append(pending, ap)
			delete(a.approvals, id)
		}
	}
	open := s != nil && s.open
	conn := a.conn
	a.mu.Unlock()
	if a.fault != faultDropTerminal {
		a.push(r.sid, ev)
	}
	for _, ap := range pending {
		_ = conn.reply(ap.reqID, map[string]any{"outcome": map[string]any{"outcome": "cancelled"}})
		a.pushResolve(ap)
	}
	if open && a.fault != faultKeepOpen {
		a.closeSession(s)
	}
	close(r.done)
}

func clipRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

func (a *adapter) WaitForRun(ctx context.Context, session pluginbridge.NativeSession, runID string) (pluginbridge.PluginEvent, error) {
	a.mu.Lock()
	if runID == "" {
		runID = a.lastRun[session.NativeSessionID]
	}
	r := a.runs[runID]
	a.mu.Unlock()
	if r == nil {
		return pluginbridge.PluginEvent{}, fmt.Errorf("Run_ID %q 不存在", runID)
	}
	select {
	case <-r.done:
		return r.terminal, nil
	case <-ctx.Done():
		return pluginbridge.PluginEvent{}, ctx.Err()
	case <-time.After(15 * time.Minute):
		return pluginbridge.PluginEvent{}, errors.New("等待 Turn 结束超过 15 分钟")
	}
}

func (a *adapter) Interrupt(ctx context.Context, session pluginbridge.NativeSession, taskID string) error {
	sid := session.NativeSessionID
	a.mu.Lock()
	s := a.sessions[sid]
	active := s != nil && s.run != nil
	var pending []*approval
	if active {
		for id, ap := range a.approvals {
			if ap.sid == sid {
				pending = append(pending, ap)
				delete(a.approvals, id)
			}
		}
	}
	conn := a.conn
	a.mu.Unlock()
	if !active {
		return nil
	}
	for _, ap := range pending {
		_ = conn.reply(ap.reqID, map[string]any{"outcome": map[string]any{"outcome": "cancelled"}})
		a.pushResolve(ap)
	}
	return conn.notify("session/cancel", map[string]any{"sessionId": sid})
}

func (a *adapter) ResolveApproval(ctx context.Context, req pluginbridge.ApprovalResolutionRequest) error {
	a.mu.Lock()
	ap := a.approvals[req.ApprovalRequestID]
	valid := false
	if ap != nil {
		for _, o := range ap.options {
			if o[0] == req.ActionID {
				valid = true
			}
		}
	}
	if valid {
		delete(a.approvals, ap.id)
	}
	conn := a.conn
	a.mu.Unlock()
	if !valid {
		return errStale("审批 %q 不在待处理中，或动作 %q 不是它的选项", req.ApprovalRequestID, req.ActionID)
	}
	if req.Input != "" {
		logf("msg=Kiro 不支持在任务进行中追加消息，补充说明未发送，请在任务结束后再发送")
	}
	if err := conn.reply(ap.reqID, map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": req.ActionID}}); err != nil {
		return err
	}
	a.pushResolve(ap)
	return nil
}

// pushResolve 推送 approval.resolve。
func (a *adapter) pushResolve(ap *approval) {
	a.mu.Lock()
	s := a.sessions[ap.sid]
	payload := map[string]any{"session_id": ap.sid}
	if s != nil {
		payload = a.basePayloadLocked(s)
		payload["detail_snapshot"] = a.detailLocked(s)
	}
	payload["approval_request_id"], payload["run_id"] = ap.id, ap.runID
	a.mu.Unlock()
	a.push(ap.sid, pluginbridge.PluginEvent{Type: "approval.resolve", Status: "completed", Payload: payload})
}

// sessionUpdate 是 session/update 中与桩插件有关的字段。
type sessionUpdate struct {
	SessionUpdate string          `json:"sessionUpdate"`
	Content       json.RawMessage `json:"content"`
	ToolCallID    string          `json:"toolCallId"`
	Title         string          `json:"title"`
	Status        string          `json:"status"`
	Kind          string          `json:"kind"`
	ConfigOptions json.RawMessage `json:"configOptions"`
	Meta          struct {
		Kiro struct {
			Kind      string `json:"kind"`
			Replay    bool   `json:"replay"`
			MessageID string `json:"messageId"`
			Timestamp string `json:"timestamp"`
			Title     string `json:"title"`
		} `json:"kiro"`
	} `json:"_meta"`
}

func contentText(raw json.RawMessage) (typ, text, mime string) {
	var c struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		MimeType string `json:"mimeType"`
	}
	_ = json.Unmarshal(raw, &c)
	return c.Type, c.Text, c.MimeType
}

// onNotify 在 ACP 读取 goroutine 中处理通知；只持有 a.mu，不等待任何 ACP 响应。
func (a *adapter) onNotify(method string, params json.RawMessage) {
	if method != "session/update" {
		return
	}
	var p struct {
		SessionID string          `json:"sessionId"`
		Update    json.RawMessage `json:"update"`
	}
	if json.Unmarshal(params, &p) != nil {
		return
	}
	var u sessionUpdate
	_ = json.Unmarshal(p.Update, &u)
	a.mu.Lock()
	s := a.sessions[p.SessionID]
	if s == nil {
		a.mu.Unlock()
		return
	}
	if s.loading {
		if u.Meta.Kiro.Replay {
			s.replay = append(s.replay, p.Update)
		}
		a.mu.Unlock()
		return
	}
	if u.Meta.Kiro.Replay {
		a.mu.Unlock()
		return
	}
	r := s.run
	var events []pluginbridge.PluginEvent
	var reply *pluginbridge.PluginEvent // 回复片段的进度事件，经 pushReply 合并推送（设计决定 D15）
	progress := func(extra map[string]any) pluginbridge.PluginEvent {
		payload := a.basePayloadLocked(s)
		payload["run_id"] = r.id
		for k, v := range extra {
			payload[k] = v
		}
		return pluginbridge.PluginEvent{Type: "session.updated", Status: "running", Summary: clipRunes(r.reply.String(), 600), Payload: payload}
	}
	switch u.SessionUpdate {
	case "config_option_update":
		s.cat = parseCatalog(p.Update, s.cat)
		a.catalog = s.cat
		payload := a.basePayloadLocked(s)
		payload["session_hint"] = a.sessionHintLocked(s)
		payload["detail_snapshot"] = a.detailLocked(s)
		events = append(events, a.refreshEventLocked(s, "Kiro 会话的模式、模型或权限设置已更新", payload))
	case "agent_message_chunk":
		if r != nil {
			r.ack()
			_, text, _ := contentText(u.Content)
			r.reply.WriteString(text)
			ev := progress(nil)
			reply = &ev
		}
	case "agent_thought_chunk":
		if r != nil {
			r.ack()
		}
	case "tool_call", "tool_call_update":
		if u.Title != "" && u.SessionUpdate == "tool_call" {
			s.toolTitles[u.ToolCallID] = u.Title
		}
		if r != nil {
			r.ack()
			status := "running"
			if u.Status == "completed" || u.Status == "failed" {
				status = u.Status
			}
			events = append(events, progress(map[string]any{"tool_call_id": u.ToolCallID, "tool_title": s.toolTitles[u.ToolCallID], "tool_kind": u.Kind, "step_status": status}))
		}
	case "session_info_update":
		switch u.Meta.Kiro.Kind {
		case "user_message_id_assigned", "turn_start":
			if r != nil {
				r.ack()
			}
		case "focus_update":
			if u.Meta.Kiro.Title != "" {
				s.title = u.Meta.Kiro.Title
			}
		}
	}
	a.mu.Unlock()
	for _, ev := range events {
		a.push(p.SessionID, ev)
	}
	if reply != nil {
		a.pushReply(p.SessionID, *reply)
	}
}

// onRequest 处理 kiro-cli 发来的请求：session/request_permission 记为待处理审批并推送 approval.required。
func (a *adapter) onRequest(id json.RawMessage, method string, params json.RawMessage) {
	a.mu.Lock()
	conn := a.conn
	a.mu.Unlock()
	if method != "session/request_permission" {
		_ = conn.replyError(id, -32601, "Method not found: "+method)
		return
	}
	var p struct {
		SessionID string `json:"sessionId"`
		Options   []struct {
			OptionID string `json:"optionId"`
			Name     string `json:"name"`
		} `json:"options"`
		ToolCall struct {
			Title      string `json:"title"`
			ToolCallID string `json:"toolCallId"`
		} `json:"toolCall"`
	}
	_ = json.Unmarshal(params, &p)
	a.mu.Lock()
	s := a.sessions[p.SessionID]
	if s == nil || s.run == nil {
		a.mu.Unlock()
		_ = conn.reply(id, map[string]any{"outcome": map[string]any{"outcome": "cancelled"}})
		return
	}
	ap := &approval{id: a.newIDLocked("approval"), sid: s.id, runID: s.run.id, reqID: id, description: p.ToolCall.Title, title: s.toolTitles[p.ToolCall.ToolCallID]}
	if ap.title == "" {
		ap.title = p.ToolCall.Title
	}
	for _, o := range p.Options {
		ap.options = append(ap.options, [2]string{o.OptionID, o.Name})
	}
	a.approvals[ap.id] = ap
	payload := a.basePayloadLocked(s)
	payload["approval_request_id"], payload["run_id"], payload["title"], payload["description"] = ap.id, ap.runID, ap.title, ap.description
	payload["actions"] = ap.actions()
	payload["detail_snapshot"] = a.detailLocked(s)
	a.mu.Unlock()
	a.push(s.id, pluginbridge.PluginEvent{Type: "approval.required", Status: "waiting_approval", Summary: ap.title, Payload: payload})
}

// hTurn 是从回放与历史更新中组装出的一个 Turn。
type hTurn struct {
	userID, userText, ts string
	images               []string
	reply                strings.Builder
	steps                []*hStep
}

type hStep struct{ callID, title, status string }

// assemble 按更新的顺序组装 Turn：同一 messageId 的 user_message_chunk 开始一个 Turn，回复片段与工具调用归入其中，
// 思考片段与 session_info_update 不进入正文。
func assemble(updates []json.RawMessage) []*hTurn {
	var turns []*hTurn
	var cur *hTurn
	for _, raw := range updates {
		var u sessionUpdate
		if json.Unmarshal(raw, &u) != nil {
			continue
		}
		switch u.SessionUpdate {
		case "user_message_chunk":
			if cur == nil || cur.userID != u.Meta.Kiro.MessageID {
				cur = &hTurn{userID: u.Meta.Kiro.MessageID, ts: u.Meta.Kiro.Timestamp}
				turns = append(turns, cur)
			}
			typ, text, mime := contentText(u.Content)
			if typ == "text" {
				cur.userText += text
			} else if typ == "image" {
				cur.images = append(cur.images, mime)
			}
		case "agent_message_chunk":
			if cur != nil {
				_, text, _ := contentText(u.Content)
				cur.reply.WriteString(text)
			}
		case "tool_call":
			if cur != nil {
				cur.steps = append(cur.steps, &hStep{callID: u.ToolCallID, title: u.Title, status: "running"})
			}
		case "tool_call_update":
			if cur == nil || strings.HasSuffix(u.Meta.Kiro.MessageID, "-synthetic") {
				continue
			}
			for _, st := range cur.steps {
				if st.callID == u.ToolCallID && (u.Status == "completed" || u.Status == "failed") {
					st.status = u.Status
				}
			}
		}
	}
	return turns
}

func (t *hTurn) history() *pluginbridge.HistoryTurn {
	user := pluginbridge.HistoryMessage{ID: t.userID, Role: "user", Type: "message", Content: t.userText, Status: "completed"}
	if len(t.images) > 0 {
		var atts []map[string]any
		for i, mime := range t.images {
			atts = append(atts, map[string]any{"name": fmt.Sprintf("图片 %d", i+1), "mime_type": mime, "kind": "image"})
		}
		user.Metadata = map[string]any{"attachments": atts}
	}
	progress := &pluginbridge.HistoryProgress{Status: "completed"}
	for _, st := range t.steps {
		progress.Steps = append(progress.Steps, pluginbridge.HistoryProgressStep{ID: st.callID, Kind: "tool", CallID: st.callID, Title: st.title, Status: st.status})
	}
	assistant := pluginbridge.HistoryMessage{ID: t.userID + "-assistant", Role: "assistant", Type: "message", Content: t.reply.String(), Status: "completed", Progress: progress}
	return &pluginbridge.HistoryTurn{TurnID: t.userID, OrderKey: t.ts + "|" + t.userID, Revision: 1, Messages: []pluginbridge.HistoryMessage{user, assistant}}
}

func (a *adapter) ReadHistoryStream(ctx context.Context, session pluginbridge.NativeSession, req pluginbridge.HistoryStreamRequest) (<-chan pluginbridge.HistoryStreamEvent, error) {
	n := req.Limit
	if n < 1 || n > 20 {
		n = 20
	}
	s, err := a.known(ctx, session.NativeSessionID)
	if err != nil {
		return nil, err
	}
	lock := a.sessLock(s.id)
	lock.Lock()
	defer lock.Unlock()
	a.mu.Lock()
	open := s.open
	a.mu.Unlock()
	if open {
		return nil, errors.New("桩插件不支持读取已打开会话的历史")
	}
	updates, hasMore, oldest, err := a.load(ctx, s)
	if err != nil {
		return nil, err
	}
	turns := assemble(updates)
	for len(turns) < n && hasMore && oldest != "" {
		raw, err := a.call(ctx, "_kiro/session/history", map[string]any{"sessionId": s.id, "beforeMessageId": oldest, "limit": replayLimit})
		if err != nil {
			a.closeSession(s)
			return nil, fmt.Errorf("读取历史失败：%v", err)
		}
		var page struct {
			Updates               []json.RawMessage `json:"updates"`
			HasMore               bool              `json:"hasMore"`
			OldestLoadedMessageID string            `json:"oldestLoadedMessageId"`
		}
		_ = json.Unmarshal(raw, &page)
		updates = append(page.Updates, updates...)
		turns = assemble(updates)
		hasMore, oldest = page.HasMore, page.OldestLoadedMessageID
	}
	a.closeSession(s)
	ch := make(chan pluginbridge.HistoryStreamEvent, n+1)
	for i := len(turns) - 1; i >= 0 && i >= len(turns)-n; i-- {
		ch <- pluginbridge.HistoryStreamEvent{Type: "turn", Source: "initial", Operation: "append", Turn: turns[i].history()}
	}
	end := "end"
	if req.Live {
		end = "page_end"
	}
	ch <- pluginbridge.HistoryStreamEvent{Type: end}
	if !req.Live {
		close(ch)
	}
	return ch, nil
}
