package fakeacp

import (
	"encoding/json"
	"strings"
	"sync"
	"time"
)

// 本文件实现 session/prompt 与 session/cancel。实时更新的顺序逐项对照 session_prompt_end_turn.json：
//
//	config_option_update → user_message_id_assigned → focus_update(标题) → _kiro/sessions/changed(标题、状态)
//	→ focus_update(in_progress) → turn_start → focus_update(标题) → 各步骤（工具调用、审批、回复片段）
//	→ context_usage → turn_completion → session_usage → _kiro/sessions/changed(idle) → turn_end
//	→ focus_update(idle) → context_usage → prompt 响应
//
// Turn 只以 prompt 的响应或错误结束；turn_end 总比响应早到（ResponseDelayMs 可拉开间隔）。

// activeTurn 是实例上一个进行中的 Turn。
type activeTurn struct {
	sessionID  string
	cancelCh   chan struct{}
	cancelOnce sync.Once
	done       chan struct{}
}

func (t *activeTurn) cancel() { t.cancelOnce.Do(func() { close(t.cancelCh) }) }

// cancelTurn 处理 session/cancel：会话没有进行中的 Turn 时忽略。
func (in *instance) cancelTurn(sessionID string) {
	in.w.mu.Lock()
	t := in.turns[sessionID]
	in.w.mu.Unlock()
	if t != nil {
		t.cancel()
	}
}

// waitTurnGone 等待会话上进行中的 Turn 结束（或进程退出）。
func (in *instance) waitTurnGone(sessionID string) {
	in.w.mu.Lock()
	t := in.turns[sessionID]
	in.w.mu.Unlock()
	if t == nil {
		return
	}
	select {
	case <-t.done:
	case <-in.ctx.Done():
	}
}

func handlePrompt(r *request) {
	var p struct {
		SessionID string            `json:"sessionId"`
		Prompt    []json.RawMessage `json:"prompt"`
	}
	if !r.decode(&p) {
		return
	}
	if p.SessionID == "" {
		r.invalidParams("缺少 sessionId")
		return
	}
	if p.Prompt == nil {
		r.invalidParams("缺少 prompt（session/prompt 的内容字段名为 prompt）")
		return
	}
	in, w := r.in, r.in.w
	pc, ok := parsePrompt(r, p.Prompt)
	if !ok {
		return
	}
	w.mu.Lock()
	s := w.lookupLocked(p.SessionID)
	switch {
	case s == nil:
		w.mu.Unlock()
		r.invalidParams("会话不存在：%s", p.SessionID)
		return
	case !in.loaded[s.id]:
		w.mu.Unlock()
		r.invalidParams("会话未在本进程中打开：%s", p.SessionID)
		return
	case in.turns[s.id] != nil:
		w.mu.Unlock()
		r.invalidParams("该会话已有进行中的 prompt")
		return
	}
	var held *rpcError
	switch {
	case s.holder == nil:
		s.holder = &holder{inst: in}
	case s.holder.inst != in:
		held = heldElsewhereError(s.holder.clientName(), s.holder.processID())
	}
	w.mu.Unlock()
	if held != nil {
		// 实测：12 ms 内返回，之前没有任何更新，不调用模型、不产生 Turn。
		if in.sleep(2) {
			r.fail(held)
		}
		return
	}
	runTurn(r, s, pc, w.pickTurn(s.id, pc.text))
}

// parsePrompt 检查 prompt 内容块：text、image（需要公布图片能力，数据必须是 base64）、resource 与 resource_link。
func parsePrompt(r *request, blocks []json.RawMessage) (promptContent, bool) {
	var pc promptContent
	var texts []string
	if len(blocks) == 0 {
		r.invalidParams("prompt 不能为空")
		return pc, false
	}
	imageOK := boolOr(r.in.w.sc.Initialize.Image, true)
	for i, raw := range blocks {
		var b struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			MimeType string `json:"mimeType"`
			Data     string `json:"data"`
		}
		if json.Unmarshal(raw, &b) != nil {
			r.invalidParams("prompt[%d] 不是对象", i)
			return pc, false
		}
		switch b.Type {
		case "text":
			texts = append(texts, b.Text)
		case "image":
			if !imageOK {
				r.invalidParams("未公布图片 prompt 能力")
				return pc, false
			}
			if b.MimeType == "" || !decodeImage(b.Data) {
				r.invalidParams("prompt[%d] 的图片缺少 mimeType 或 data 不是 base64", i)
				return pc, false
			}
			pc.images = append(pc.images, obj{"data": b.Data, "mimeType": b.MimeType, "type": "image"})
		case "resource", "resource_link":
		default:
			r.invalidParams("prompt[%d] 的类型不受支持：%q", i, b.Type)
			return pc, false
		}
	}
	pc.text = strings.Join(texts, "\n")
	return pc, true
}

// turnRun 是一次 Turn 的执行状态。
type turnRun struct {
	r         *request
	in        *instance
	w         *World
	s         *session
	sid       string
	t         *activeTurn
	turnIdx   int
	execID    string
	agentMode string
	started   time.Time
	cancelled bool
	usedTools []string
}

func runTurn(r *request, s *session, pc promptContent, script TurnSpec) {
	in, w := r.in, r.in.w
	if script.ErrorBeforeAck && script.Error != nil {
		if in.sleep(script.ErrorDelayMs) {
			r.fail(presetError(script.Error))
		}
		return
	}
	t := &activeTurn{sessionID: s.id, cancelCh: make(chan struct{}), done: make(chan struct{})}
	tr := &turnRun{r: r, in: in, w: w, s: s, sid: s.id, t: t, execID: newUUID(), started: time.Now()}
	userMsgID, tag := newUUID(), "prompt_"+newUUID()

	w.mu.Lock()
	in.turns[s.id] = t
	tr.turnIdx = s.turnCount
	s.turnCount++
	tr.agentMode = s.mode
	needTitle := s.title == ""
	options := w.cat.configOptions(s)
	s.running = &liveTurnState{execID: tr.execID, owner: in}
	s.appendRow(buildUserRow(tr.turnIdx, userMsgID, tag, tr.started, pc))
	s.appendRow(&row{id: tr.execID + "-turn-start", turn: tr.turnIdx, updates: []obj{turnStartUpdate(tr.execID, tag, tr.started)}})
	s.updatedAt = tr.started
	w.mu.Unlock()

	// unregister 在写出 prompt 响应之前注销进行中的 Turn：客户端收到响应后立即发出的下一个 prompt 不会被误拒。
	// finished 为 false（进程中途退出）时保留正文中的进行中状态，之后的加载会看到合成收尾。
	unregister := func(finished bool) {
		w.mu.Lock()
		if in.turns[s.id] == t {
			delete(in.turns, s.id)
		}
		if finished && s.running != nil && s.running.execID == tr.execID {
			s.running = nil
		}
		w.mu.Unlock()
	}
	defer func() {
		unregister(false)
		close(t.done)
	}()

	sid := s.id
	if !script.NoLeadingConfigUpdate {
		in.update(sid, configOptionUpdate(options))
	}
	ackKind := nonEmpty(script.Ack, AckUserMessageID)
	if tr.pause(script.AckDelayMs) {
		if ackKind == AckUserMessageID {
			in.update(sid, userMessageIDAssigned(userMsgID))
		}
		title := ""
		if needTitle {
			title = titleFrom(pc.text, len(pc.images) > 0)
			w.mu.Lock()
			s.title = title
			w.mu.Unlock()
			in.update(sid, focusTitle(title))
			in.notify("_kiro/sessions/changed", sessionsChanged([]any{obj{"sessionId": sid, "title": title, "updatedAt": timestamp(time.Now())}}, nil))
		}
		tr.setStatus("in_progress")
		if ackKind != AckNone {
			in.update(sid, turnStartUpdate(tr.execID, tag, tr.started))
		}
		// 模型生成的标题稍后再推送一次；以错误结束的 Turn 没有这一次（与实测一致）。
		if needTitle && script.Error == nil {
			in.update(sid, focusTitle(title))
			in.notify("_kiro/sessions/changed", sessionsChanged([]any{obj{"sessionId": sid, "title": title, "updatedAt": timestamp(time.Now())}}, nil))
		}
		for _, st := range script.Steps {
			if !tr.runStep(st) {
				break
			}
		}
		if script.Hang && !tr.cancelled && !in.exited.Load() {
			select {
			case <-t.cancelCh:
				tr.cancelled = true
			case <-in.ctx.Done():
			}
		}
	}
	if in.exited.Load() {
		return
	}
	stop := nonEmpty(script.StopReason, "end_turn")
	switch {
	case tr.cancelled:
		if !tr.sleepIgnoringCancel(script.CancelDelayMs) {
			return
		}
		tr.finish("aborted", "cancelled", nil)
		unregister(true)
		r.reply(obj{"stopReason": "cancelled"})
	case script.Error != nil:
		e := presetError(script.Error)
		tr.finish("failed", "error", e)
		unregister(true)
		if tr.sleepIgnoringCancel(script.ResponseDelayMs) {
			r.fail(e)
		}
	default:
		status := "success"
		if stop == "cancelled" {
			status = "aborted"
		}
		tr.finish(status, stop, nil)
		unregister(true)
		if tr.sleepIgnoringCancel(script.ResponseDelayMs) {
			r.reply(obj{"stopReason": stop})
		}
	}
}

// pause 等待 ms 毫秒；Turn 被取消或进程退出时返回 false（取消时记下 cancelled）。
func (tr *turnRun) pause(ms int) bool {
	if tr.cancelled || tr.in.exited.Load() {
		return false
	}
	select {
	case <-tr.t.cancelCh:
		tr.cancelled = true
		return false
	default:
	}
	if ms <= 0 {
		return true
	}
	timer := time.NewTimer(time.Duration(ms) * time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-tr.t.cancelCh:
		tr.cancelled = true
		return false
	case <-tr.in.ctx.Done():
		return false
	}
}

// sleepIgnoringCancel 等待 ms 毫秒，只在进程退出时返回 false。
func (tr *turnRun) sleepIgnoringCancel(ms int) bool { return tr.in.sleep(ms) }

// setStatus 记录本实例观察到的会话状态，并推送 `_kiro/sessions/changed` 与 focus_update。
func (tr *turnRun) setStatus(status string) {
	tr.w.mu.Lock()
	tr.in.status[tr.sid] = status
	tr.w.mu.Unlock()
	tr.in.notify("_kiro/sessions/changed", sessionsChanged([]any{obj{"sessionId": tr.sid, "status": status, "updatedAt": timestamp(time.Now())}}, nil))
	tr.in.update(tr.sid, focusStatus(status, status == "in_progress" || status == "waiting_on_user"))
}

func (tr *turnRun) persist(r *row) {
	tr.w.mu.Lock()
	tr.s.appendRow(r)
	tr.w.mu.Unlock()
}

// runStep 执行一个步骤；返回 false 表示 Turn 被取消、以审批取消结束或进程已退出，不再执行后续步骤。
func (tr *turnRun) runStep(st Step) bool {
	in, sid := tr.in, tr.sid
	if !tr.pause(st.DelayMs) {
		return false
	}
	switch st.Type {
	case StepThought, StepMessage:
		kind := "agent_message_chunk"
		if st.Type == StepThought {
			kind = "agent_thought_chunk"
		}
		id := newUUID() + "-say"
		var emitted strings.Builder
		ok := true
		for i, c := range splitChunks(st.Text, st.Chunks) {
			if i > 0 && !tr.pause(st.ChunkDelayMs) {
				ok = false
				break
			}
			in.update(sid, liveChunk(kind, tr.execID, id, c))
			emitted.WriteString(c)
		}
		tr.persist(&row{id: id, turn: tr.turnIdx, updates: []obj{storedChunk(kind, tr.agentMode, tr.execID, id, emitted.String(), time.Now())}})
		return ok
	case StepTool:
		return tr.runTool(st)
	case StepWait:
		return tr.pause(st.Ms)
	case StepGate:
		if err := tr.w.waitGate(in.ctx, tr.t.cancelCh, st.Name); err != nil {
			if err == errCancelled {
				tr.cancelled = true
			}
			return false
		}
	case StepRaw:
		in.notify("session/update", obj{"sessionId": sid, "update": json.RawMessage(st.Update)})
	case StepNotify:
		in.notify(st.Method, rawOrEmpty(st.Params))
	case StepRequest:
		in.requestOut(st.Method, sid, rawOrEmpty(st.Params))
	case StepBadLine:
		in.writeRaw(nonEmpty(st.Text, "this line is not JSON"))
	case StepHuge:
		in.update(sid, liveChunk("agent_message_chunk", tr.execID, newUUID()+"-say", strings.Repeat("x", st.Bytes)))
	case StepExit:
		in.exit(st.Code, "场景步骤：意外退出")
		return false
	case StepStderr:
		in.stderrLine(st.Text)
	}
	return true
}

func rawOrEmpty(raw json.RawMessage) any {
	if len(raw) == 0 {
		return obj{}
	}
	return raw
}

// runTool 执行工具调用：tool_call →（Supervised 时）审批 → tool_call_update in_progress → completed。
func (tr *turnRun) runTool(st Step) bool {
	in, w, sid := tr.in, tr.w, tr.sid
	t := toolFromStep(st)
	tr.usedTools = append(tr.usedTools, "execute_pwsh")
	in.update(sid, liveToolCall(t))
	callRow := &row{id: t.toolUseID + "-call", turn: tr.turnIdx, updates: []obj{storedToolCall(t, tr.agentMode, tr.execID, time.Now()), contextUsage(0.7335)}}
	w.mu.Lock()
	tr.s.appendRow(callRow)
	if tr.s.running != nil {
		tr.s.running.openTools = append(tr.s.running.openTools, t)
	}
	autopilot := tr.s.autopilot
	cwd := tr.s.cwd
	w.mu.Unlock()
	in.update(sid, contextUsage(0.7335))
	in.update(sid, contextUsageBreakdown(0.7335))

	closeTool := func(status, output, reason string) {
		w.mu.Lock()
		tr.s.appendRow(&row{id: t.toolUseID + "-result", turn: tr.turnIdx,
			updates: []obj{storedToolResult(t, tr.agentMode, tr.execID, status, output, reason, time.Now())}})
		if tr.s.running != nil {
			kept := tr.s.running.openTools[:0]
			for _, o := range tr.s.running.openTools {
				if o.toolUseID != t.toolUseID {
					kept = append(kept, o)
				}
			}
			tr.s.running.openTools = kept
		}
		w.mu.Unlock()
	}

	needApproval := autopilot == "off"
	if st.Approval != nil {
		needApproval = *st.Approval
	}
	if needApproval {
		outcome, kind, alive := tr.askPermission(t, st, callRow, cwd)
		if !alive {
			return false
		}
		switch {
		case outcome == "cancelled":
			in.update(sid, liveToolRejected(t, "cancelled"))
			closeTool("failed", "", "cancelled")
			tr.cancelled = true
			return false
		case strings.HasPrefix(kind, "reject"):
			in.update(sid, liveToolRejected(t, "denied"))
			closeTool("failed", "", "denied")
			return true
		}
	}
	output := nonEmpty(st.Output, "hello")
	in.update(sid, liveToolProgress(t))
	in.noise("_kiro/sandbox/status", obj{"sessionId": sid, "status": "disabled"})
	in.update(sid, liveToolProgress(t))
	in.update(sid, liveToolDone(t, output, st.Fail))
	if st.Fail {
		closeTool("failed", output, "error")
	} else {
		closeTool("completed", output, "")
	}
	return true
}

// askPermission 发出 session/request_permission 并等待回复；返回 outcome（selected 或 cancelled）、
// 所选选项的 kind，以及进程是否仍在运行。
func (tr *turnRun) askPermission(t toolInfo, st Step, callRow *row, cwd string) (outcome, kind string, alive bool) {
	in, w, sid := tr.in, tr.w, tr.sid
	opts := st.Options
	if len(opts) == 0 {
		opts = defaultPermissionOptions
	}
	scopes := st.Scopes
	if scopes == nil {
		scopes = []string{"session", "workspace", "user"}
	}
	askID := "pr-" + newUUID()
	meta := permissionMeta(t, sid, askID, cwd, nonEmpty(st.AskType, "implicit"), scopes)
	pending := pendingInteraction(t, meta, opts)
	in.update(sid, pending)
	w.mu.Lock()
	callRow.updates = append(callRow.updates, pending)
	w.mu.Unlock()
	p := in.requestOut("session/request_permission", sid, requestPermissionParams(t, sid, meta, opts))
	if p == nil {
		return "", "", false
	}
	tr.setStatus("waiting_on_user")
	selected := ""
	select {
	case m := <-p.ch:
		var res struct {
			Outcome struct {
				Outcome  string `json:"outcome"`
				OptionID string `json:"optionId"`
			} `json:"outcome"`
		}
		if len(m.Error) > 0 || json.Unmarshal(m.Result, &res) != nil {
			outcome = "cancelled"
			break
		}
		outcome = res.Outcome.Outcome
		if outcome == "selected" {
			selected = res.Outcome.OptionID
			kind = "reject_once" // 未知的 optionId 按拒绝处理
			for _, o := range opts {
				if o.OptionID == selected {
					kind = o.Kind
				}
			}
		} else {
			outcome = "cancelled"
		}
	case <-tr.t.cancelCh:
		tr.cancelled = true
		outcome = "cancelled"
	case <-in.ctx.Done():
		return "", "", false
	}
	tr.setStatus("in_progress")
	resolved := interactionResolved(t, sid, askID, outcome, selected, kind)
	in.update(sid, resolved)
	w.mu.Lock()
	callRow.updates = append(callRow.updates, resolved)
	w.mu.Unlock()
	return outcome, kind, true
}

// finish 推送 Turn 的收尾更新并写入正文：turn_completion、session_usage、状态、turn_end 与 context_usage。
func (tr *turnRun) finish(completion, stopReason string, e *rpcError) {
	in, w, sid := tr.in, tr.w, tr.sid
	now := time.Now()
	elapsed := now.Sub(tr.started)
	var stored []obj
	switch {
	case e != nil:
		de := displayError(e)
		in.update(sid, de)
		stored = append(stored, de)
	case completion == "success":
		in.update(sid, contextUsage(0.7387))
		in.update(sid, contextUsageBreakdown(0.7387))
	}
	tc := turnCompletion(tr.execID, completion, elapsed, tr.usedTools)
	in.update(sid, tc)
	credits := 0.0
	if completion == "success" {
		credits = creditsPerTurn
	}
	in.update(sid, sessionUsage(credits))
	final := "idle"
	if e != nil {
		final = "failed"
	}
	tr.w.mu.Lock()
	tr.in.status[sid] = final
	tr.w.mu.Unlock()
	in.notify("_kiro/sessions/changed", sessionsChanged([]any{obj{"sessionId": sid, "status": final, "updatedAt": timestamp(now)}}, nil))
	end := turnEndUpdate(tr.execID, stopReason, now)
	in.update(sid, end)
	in.update(sid, focusStatus(final, false))
	if e == nil {
		in.update(sid, contextUsageBreakdown(0.7387))
	}

	w.mu.Lock()
	if last := tr.s.lastRow(); last != nil && last.turn == tr.turnIdx && strings.HasSuffix(last.id, "-say") {
		last.updates = append(last.updates, contextUsage(0.7387))
	}
	stored = append(stored, withStoredID(tc, tr.execID+"-usage", now))
	tr.s.appendRow(&row{id: tr.execID + "-usage", turn: tr.turnIdx, updates: stored})
	tr.s.appendRow(&row{id: tr.execID + "-turn-end", turn: tr.turnIdx, updates: []obj{end}})
	tr.s.updatedAt = now
	w.mu.Unlock()
}
