package fakeacp

import (
	"encoding/base64"
	"encoding/json"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// 本文件实现 session/prompt 以外的方法，形状见 docs/CONTRACT.md 的对应小节。

func handleInitialize(r *request) {
	in, sc := r.in, r.in.w.sc
	spec := sc.Initialize
	if spec.NoResponse {
		return
	}
	if !in.sleep(spec.DelayMs) {
		return
	}
	if spec.Error != nil {
		r.fail(presetError(spec.Error))
		return
	}
	var p struct {
		ProtocolVersion *int `json:"protocolVersion"`
		ClientInfo      struct {
			Name string `json:"name"`
		} `json:"clientInfo"`
	}
	if !r.decode(&p) {
		return
	}
	if p.ProtocolVersion == nil {
		r.invalidParams("缺少 protocolVersion")
		return
	}
	in.w.mu.Lock()
	in.clientName = p.ClientInfo.Name
	in.initialized = true
	in.w.mu.Unlock()
	r.reply(sc.initializeResult(in.pid))
	if !spec.NoSyncStatus {
		in.noise("_kiro/memory/syncStatus", obj{"state": "notStarted"})
		in.noise("_kiro/memory/syncStatus", obj{"state": "resolving"})
	}
	for _, ir := range sc.InboundRequests {
		ir := ir
		go func() {
			if !in.sleep(ir.DelayMs) {
				return
			}
			var params any = obj{}
			if len(ir.Params) > 0 {
				params = ir.Params
			}
			in.requestOut(ir.Method, paramSessionID(ir.Params), params)
		}()
	}
}

// handleAuthenticate 只记录并返回成功：插件依赖 kiro-cli 已保存的登录状态，不应调用它。
func handleAuthenticate(r *request) { r.reply(obj{}) }

// listCursor 把分页偏移编码为不透明的游标。
func listCursor(offset int) string {
	return base64.RawURLEncoding.EncodeToString([]byte("fakeacp-list:" + itoa(offset)))
}

func parseListCursor(c string) (int, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil || !strings.HasPrefix(string(raw), "fakeacp-list:") {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimPrefix(string(raw), "fakeacp-list:"))
	return n, err == nil && n >= 0
}

func handleList(r *request) {
	var p struct {
		Cwd    string `json:"cwd"`
		Cursor string `json:"cursor"`
		Meta   struct {
			Kiro struct {
				SessionSource string `json:"sessionSource"`
			} `json:"kiro"`
		} `json:"_meta"`
	}
	if len(r.params) > 0 && !r.decode(&p) {
		return
	}
	offset := 0
	if p.Cursor != "" {
		n, ok := parseListCursor(p.Cursor)
		if !ok {
			r.invalidParams("无效的 cursor")
			return
		}
		offset = n
	}
	w := r.in.w
	w.mu.Lock()
	entries := w.listEntriesLocked(r.in, p.Cwd, p.Meta.Kiro.SessionSource)
	w.mu.Unlock()
	if offset > len(entries) {
		offset = len(entries)
	}
	end := len(entries)
	if size := w.sc.ListPageSize; size > 0 && offset+size < end {
		end = offset + size
	}
	result := obj{"sessions": entries[offset:end]}
	if end < len(entries) {
		result["nextCursor"] = listCursor(end)
	}
	r.reply(result)
}

// sessionParams 是 session/new 与 session/load 共有的参数。
type sessionParams struct {
	SessionID  string          `json:"sessionId"`
	Cwd        string          `json:"cwd"`
	McpServers json.RawMessage `json:"mcpServers"`
	Meta       struct {
		Kiro struct {
			ModeID      string `json:"modeId"`
			ModelID     string `json:"modelId"`
			EffortLevel string `json:"effortLevel"`
			ReplayLimit int    `json:"replayLimit"`
		} `json:"kiro"`
	} `json:"_meta"`
}

func (p *sessionParams) check(r *request) bool {
	if strings.TrimSpace(p.Cwd) == "" {
		r.invalidParams("缺少 cwd")
		return false
	}
	if !filepath.IsAbs(p.Cwd) && !strings.HasPrefix(p.Cwd, "/") {
		r.invalidParams("cwd 必须是绝对路径")
		return false
	}
	var servers []json.RawMessage
	if len(p.McpServers) == 0 || json.Unmarshal(p.McpServers, &servers) != nil {
		r.invalidParams("mcpServers 必须是数组")
		return false
	}
	return true
}

// newSessionMeta 构造 session/new 响应的 `_meta`（会话清单），键与实测一致；modelId 只在请求给出时出现。
func newSessionMeta(s *session, reqKiro obj, modelGiven bool) obj {
	m := obj{
		"_meta":                        obj{"kiro": reqKiro},
		"agentMode":                    s.mode,
		"createdAt":                    timestamp(s.createdAt),
		"disableAutoCompaction":        false,
		"ftaEnabled":                   false,
		"id":                           s.id,
		"kiro":                         obj{"presetStores": presetStores(s.cwd), "sessionRelationships": obj{}, "workflows": obj{"enabled": false}},
		"lastModifiedAt":               timestamp(s.updatedAt),
		"memoryConfig":                 obj{"mode": "disabled", "reflection": false},
		"schemaVersion":                "1.0.0",
		"semanticReviewEnabled":        true,
		"source":                       s.source,
		"specPlanEnabled":              false,
		"specSkipClarificationEnabled": true,
		"specWorkflow":                 "quick",
		"title":                        s.title,
		"workflowsEnabled":             false,
		"workspacePaths":               []string{s.cwd},
	}
	if modelGiven {
		m["modelId"] = s.model
	}
	return m
}

func handleNew(r *request) {
	var p sessionParams
	if !r.decode(&p) || !p.check(r) {
		return
	}
	in, w := r.in, r.in.w
	k := p.Meta.Kiro
	if k.ModeID != "" && !w.cat.hasMode(k.ModeID) {
		r.invalidParams("未知的 modeId：%s", k.ModeID)
		return
	}
	if k.ModelID != "" {
		if _, ok := w.cat.model(k.ModelID); !ok {
			r.invalidParams("未知的 modelId：%s", k.ModelID)
			return
		}
	}
	now := time.Now()
	w.mu.Lock()
	s := w.newSessionState("sess_"+newUUID(), p.Cwd)
	s.title = w.sc.NewSessionTitle
	s.createdAt, s.updatedAt = now, now
	if k.ModeID != "" {
		s.mode = k.ModeID
	}
	if k.ModelID != "" {
		s.model = k.ModelID
		s.effort = w.cat.defaultEffort(s.model)
	}
	if k.EffortLevel != "" {
		values, ok := w.cat.configValues(s, "effortLevel")
		if !ok || !contains(values, k.EffortLevel) {
			w.mu.Unlock()
			r.invalidParams("当前模型不支持 effortLevel：%s", k.EffortLevel)
			return
		}
		s.effort = k.EffortLevel
	}
	w.sessions[s.id] = s
	w.openSessionLocked(in, s, "session/new")
	options := w.cat.configOptions(s)
	reqKiro := obj{}
	if k.ModeID != "" {
		reqKiro["modeId"] = k.ModeID
	}
	if k.ModelID != "" {
		reqKiro["modelId"] = k.ModelID
	}
	if k.EffortLevel != "" {
		reqKiro["effortLevel"] = k.EffortLevel
	}
	result := obj{"sessionId": s.id, "configOptions": options, "_meta": newSessionMeta(s, reqKiro, k.ModelID != "")}
	if !w.cat.NoModes {
		result["modes"] = w.cat.modesValue(s.mode)
	}
	upsert := obj{"cwd": s.cwd, "executionTarget": obj{"kind": "local"}, "sessionId": s.id, "sessionRelationships": obj{},
		"source": s.source, "status": "idle", "title": s.title, "updatedAt": timestamp(s.updatedAt), "workflows": obj{"enabled": false}}
	w.mu.Unlock()

	sid := s.id
	in.noise("_kiro/governance/state", obj{"disabledReason": "", "features": obj{}, "gateway": obj{}, "isEnterprise": false, "policyState": "enabled", "sessionId": sid})
	in.noise("_kiro/mcp/status", obj{"servers": []any{}, "sessionId": sid})
	in.noise("_kiro/sandbox/status", obj{"sessionId": sid, "status": "disabled"})
	in.noise("_kiro/powers/items_changed", obj{"powers": []any{}, "sessionId": sid, "status": "success"})
	in.noise("_kiro/tools/didChange", obj{"sessionId": sid, "tags": []any{}})
	in.notify("_kiro/sessions/changed", sessionsChanged([]any{upsert}, nil))
	in.update(sid, configOptionUpdate(options))
	r.reply(result)
	in.noise("_kiro/steering/documents_changed", obj{"documents": []any{}, "sessionId": sid, "status": "success"})
	in.update(sid, contextUsageBreakdown(1))
	in.update(sid, availableCommandsUpdate())
	in.noise("_kiro/progressive_context/items_changed", obj{"items": []any{}, "sessionId": sid, "status": "success"})
}

func loadMeta(s *session, replayed int, window obj) obj {
	m := obj{
		"agentMode":       s.mode,
		"contextUsage":    obj{"summarizationThreshold": 80, "truncationThreshold": 95, "usagePercentage": 0.72},
		"createdAt":       timestamp(s.createdAt),
		"executionTarget": obj{"kind": "local"},
		"id":              s.id,
		"kiro": obj{
			"loadTiming": obj{"counts": obj{"events": replayed}, "phases": []any{
				obj{"endMs": 0, "id": "init-wait", "label": "Wait for agent init", "startMs": 0},
				obj{"endMs": 1, "id": "read-messages", "label": "Read transcript", "startMs": 0},
				obj{"endMs": 2, "id": "replay", "label": "Replay history to client", "startMs": 1},
			}, "schema": 1, "startedAt": time.Now().UnixMilli(), "totalMs": 2},
			"presetStores":         presetStores(s.cwd),
			"sessionRelationships": obj{},
			"workflows":            obj{"enabled": false},
		},
		"lastModifiedAt": timestamp(s.updatedAt),
		"memoryConfig":   obj{"mode": "disabled", "reflection": false},
		"source":         s.source,
		"title":          s.title,
		"workspacePaths": []string{s.cwd},
	}
	if window != nil {
		m["replayWindow"] = window
	}
	return m
}

func handleLoad(r *request) {
	var p sessionParams
	if !r.decode(&p) {
		return
	}
	if p.SessionID == "" {
		r.invalidParams("缺少 sessionId")
		return
	}
	if !p.check(r) {
		return
	}
	in, w := r.in, r.in.w
	if !in.sleep(w.sc.Load.DelayMs) {
		return
	}
	w.mu.Lock()
	s := w.lookupLocked(p.SessionID)
	if s == nil {
		w.mu.Unlock()
		r.invalidParams("会话不存在：%s", p.SessionID)
		return
	}
	if s.cwd != p.Cwd {
		w.mu.Unlock()
		r.invalidParams("cwd 与会话记录的工作目录不一致")
		return
	}
	w.openSessionLocked(in, s, "session/load")
	start := replayStart(s.rows, p.Meta.Kiro.ReplayLimit)
	replay := renderRows(s.rows[start:], true)
	now := time.Now()
	if s.running != nil && s.running.owner != in {
		for _, t := range s.running.openTools {
			replay = append(replay, withReplay(syntheticToolResult(s.running.execID, t.toolUseID, t.toolCallID, t.title, now)))
		}
		replay = append(replay, withReplay(syntheticTurnEnd(s.id, s.running.execID, now)))
	}
	if n := s.completedTurns(); n > 0 {
		replay = append(replay, withReplay(sessionUsage(float64(n)*creditsPerTurn)))
	}
	var window obj
	if start > 0 {
		window = obj{"hasMore": true, "oldestLoadedMessageId": s.rows[start].id, "remainingOlder": start}
	}
	options := w.cat.configOptions(s)
	result := obj{"configOptions": options, "_meta": loadMeta(s, len(replay), window)}
	if !w.cat.NoModes {
		result["modes"] = w.cat.modesValue(s.mode)
	}
	status := s.listStatus
	if st, ok := in.status[s.id]; ok {
		status = st
	}
	if status != "in_progress" && status != "waiting_on_user" && status != "failed" {
		status = "idle"
	}
	w.mu.Unlock()

	sid := p.SessionID
	deferred := 0
	if n := w.sc.Load.ReplayAfterResponse; n > 0 {
		deferred = min(n, len(replay))
	}
	in.noise("_kiro/mcp/status", obj{"servers": []any{}, "sessionId": sid})
	in.noise("_kiro/governance/state", obj{"disabledReason": "", "features": obj{}, "gateway": obj{}, "isEnterprise": false, "policyState": "enabled", "sessionId": sid})
	in.noise("_kiro/sandbox/status", obj{"sessionId": sid, "status": "disabled"})
	for _, u := range replay[:len(replay)-deferred] {
		in.update(sid, u)
	}
	in.noise("_kiro/tools/didChange", obj{"sessionId": sid, "tags": []any{}})
	in.noise("_kiro/powers/items_changed", obj{"powers": []any{}, "sessionId": sid, "status": "success"})
	in.update(sid, configOptionUpdate(options))
	in.update(sid, focusStatus(status, status == "in_progress" || status == "waiting_on_user"))
	in.noise("_kiro/steering/documents_changed", obj{"documents": []any{}, "sessionId": sid, "status": "success"})
	r.reply(result)
	for _, u := range replay[len(replay)-deferred:] {
		in.update(sid, u)
	}
	if w.sc.Load.NoTrailing {
		return
	}
	trailing := func() {
		repeat := w.sc.Load.TrailingRepeat
		if repeat <= 0 {
			repeat = 1
		}
		for i := 0; i < repeat; i++ {
			if w.sc.Load.TrailingConfigUpdate {
				in.update(sid, configOptionUpdate(options))
			}
			in.update(sid, contextUsageBreakdown(0.72))
			in.update(sid, availableCommandsUpdate())
		}
		in.noise("_kiro/progressive_context/items_changed", obj{"items": []any{}, "sessionId": sid, "status": "success"})
	}
	if d := w.sc.Load.TrailingDelayMs; d > 0 {
		go func() {
			if in.sleep(d) {
				trailing()
			}
		}()
		return
	}
	trailing()
}

// requireLoaded 检查会话存在且已在本实例中打开；否则回复 -32602 并返回 false。调用方不得持有 World.mu。
func requireLoaded(r *request, sessionID string) bool {
	w := r.in.w
	w.mu.Lock()
	s := w.lookupLocked(sessionID)
	loaded := r.in.loaded[sessionID]
	w.mu.Unlock()
	switch {
	case sessionID == "":
		r.invalidParams("缺少 sessionId")
	case s == nil:
		r.invalidParams("会话不存在：%s", sessionID)
	case !loaded:
		r.invalidParams("会话未在本进程中打开：%s", sessionID)
	default:
		return true
	}
	return false
}

func handleClose(r *request) {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	if !r.decode(&p) || !requireLoaded(r, p.SessionID) {
		return
	}
	in, w := r.in, r.in.w
	in.cancelTurn(p.SessionID)
	in.waitTurnGone(p.SessionID)
	w.mu.Lock()
	if s := w.sessions[p.SessionID]; s != nil {
		w.closeSessionLocked(in, s, "session/close", "")
	}
	w.mu.Unlock()
	r.reply(obj{})
}

func handleSetMode(r *request) {
	var p struct {
		SessionID string `json:"sessionId"`
		ModeID    string `json:"modeId"`
	}
	if !r.decode(&p) || !requireLoaded(r, p.SessionID) {
		return
	}
	in, w := r.in, r.in.w
	if !w.cat.hasMode(p.ModeID) {
		r.invalidParams("未知的 modeId：%s", p.ModeID)
		return
	}
	w.mu.Lock()
	s := w.sessions[p.SessionID]
	s.mode = p.ModeID
	s.updatedAt = time.Now()
	options := w.cat.configOptions(s)
	w.mu.Unlock()
	sid := p.SessionID
	in.noise("_kiro/policy/changed", obj{"presetStores": []any{}, "sessionId": sid, "status": "success"})
	in.noise("_kiro/tools/didChange", obj{"sessionId": sid, "tags": []any{}})
	in.noise("_kiro/steering/documents_changed", obj{"documents": []any{}, "sessionId": sid, "status": "success"})
	in.update(sid, contextUsage(0.72))
	in.update(sid, availableCommandsUpdate())
	in.update(sid, configOptionUpdate(options))
	if w.cat.CurrentModeUpdate {
		in.update(sid, obj{"currentModeId": p.ModeID, "sessionUpdate": "current_mode_update"})
	}
	r.reply(obj{})
}

func handleSetConfigOption(r *request) {
	var p struct {
		SessionID string          `json:"sessionId"`
		ConfigID  string          `json:"configId"`
		Value     json.RawMessage `json:"value"`
	}
	if !r.decode(&p) || !requireLoaded(r, p.SessionID) {
		return
	}
	var value string
	if json.Unmarshal(p.Value, &value) != nil {
		r.invalidParams("value 必须是字符串")
		return
	}
	in, w := r.in, r.in.w
	w.mu.Lock()
	s := w.sessions[p.SessionID]
	values, ok := w.cat.configValues(s, p.ConfigID)
	if !ok {
		w.mu.Unlock()
		r.invalidParams("未知的 configId：%s", p.ConfigID)
		return
	}
	if !contains(values, value) {
		w.mu.Unlock()
		r.invalidParams("%s 不接受取值 %s", p.ConfigID, value)
		return
	}
	switch p.ConfigID {
	case "mode":
		s.mode = value
	case "model":
		s.model = value
		if levels, has := w.cat.configValues(s, "effortLevel"); has {
			if !contains(levels, s.effort) {
				s.effort = w.cat.defaultEffort(value)
			}
		} else {
			s.effort = ""
		}
	case "effortLevel":
		s.effort = value
	case "autopilot":
		s.autopilot = value
	case "memoryReflection":
		s.memoryReflection = value
	case "sessionToolsMessaging":
		s.sessionToolsMessaging = value
	case "contentCollection":
		s.contentCollection = value
	}
	s.updatedAt = time.Now()
	options := w.cat.configOptions(s)
	w.mu.Unlock()
	in.update(p.SessionID, configOptionUpdate(options))
	r.reply(obj{"configOptions": options})
}

// handleDelete 实现标准 session/delete（响应 {}）与 `_kiro/session/delete`（响应 {"success":true}）。
func handleDelete(r *request) {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	if !r.decode(&p) {
		return
	}
	in, w := r.in, r.in.w
	w.mu.Lock()
	s := w.lookupLocked(p.SessionID)
	w.mu.Unlock()
	if s == nil {
		r.invalidParams("会话不存在：%s", p.SessionID)
		return
	}
	in.cancelTurn(p.SessionID)
	in.waitTurnGone(p.SessionID)
	w.mu.Lock()
	s.deleted = true
	for _, other := range w.insts {
		w.closeSessionLocked(other, s, r.method, "会话已删除")
	}
	s.holder = nil
	w.mu.Unlock()
	in.noise("_kiro/mcp/status", obj{"servers": []any{}, "sessionId": p.SessionID})
	in.notify("_kiro/sessions/changed", sessionsChanged(nil, []string{p.SessionID}))
	if r.method == "_kiro/session/delete" {
		r.reply(obj{"success": true})
		return
	}
	r.reply(obj{})
}

func handleRename(r *request) {
	var p struct {
		SessionID string `json:"sessionId"`
		Title     string `json:"title"`
	}
	if !r.decode(&p) {
		return
	}
	if p.Title == "" {
		r.invalidParams("title 不能为空")
		return
	}
	in, w := r.in, r.in.w
	w.mu.Lock()
	s := w.lookupLocked(p.SessionID)
	if s == nil {
		w.mu.Unlock()
		r.invalidParams("会话不存在：%s", p.SessionID)
		return
	}
	s.title = p.Title
	s.updatedAt = time.Now()
	loaded := in.loaded[s.id]
	upsert := obj{"sessionId": s.id, "title": s.title, "updatedAt": timestamp(s.updatedAt)}
	w.mu.Unlock()
	if loaded {
		in.notify("_kiro/sessions/changed", sessionsChanged([]any{upsert}, nil))
		in.update(p.SessionID, focusTitle(p.Title))
	}
	r.reply(obj{"success": true})
}

func handleHistory(r *request) {
	var p struct {
		SessionID       string `json:"sessionId"`
		BeforeMessageID string `json:"beforeMessageId"`
		Limit           int    `json:"limit"`
	}
	if !r.decode(&p) {
		return
	}
	limit := p.Limit
	if limit <= 0 {
		limit = defaultHistoryLimit
	}
	limit = min(limit, maxHistoryLimit)
	w := r.in.w
	w.mu.Lock()
	s := w.lookupLocked(p.SessionID)
	if s == nil {
		w.mu.Unlock()
		r.invalidParams("会话不存在：%s", p.SessionID)
		return
	}
	updates, hasMore, oldest, found := historyPage(s.rows, p.BeforeMessageID, limit)
	w.mu.Unlock()
	if updates == nil {
		updates = []obj{}
	}
	result := obj{"updates": updates, "hasMore": hasMore && found}
	if found && oldest != "" {
		result["oldestLoadedMessageId"] = oldest
	}
	r.reply(result)
}

// handleGetState 返回 `_kiro/configuration/getState` 的最小形状（插件按设计不调用它）。
func handleGetState(r *request) {
	var p struct {
		Observer  string `json:"observer"`
		SessionID string `json:"sessionId"`
	}
	if len(r.params) > 0 && !r.decode(&p) {
		return
	}
	view := obj{"observer": nonEmpty(p.Observer, "connection")}
	if p.SessionID != "" {
		view["sessionId"] = p.SessionID
	}
	r.reply(obj{"view": view, "layers": []any{obj{"id": "kiro-agent-defaults", "name": "Kiro defaults"}}, "settings": []any{}, "resources": []any{}})
}

// handleSteer 实现 `_session/steer`（形状为 CONTRACT 的推测，只在场景公布时可用）。
func handleSteer(r *request) {
	var p struct {
		SessionID string `json:"sessionId"`
		Message   string `json:"message"`
	}
	if !r.decode(&p) {
		return
	}
	in, w := r.in, r.in.w
	w.mu.Lock()
	t := in.turns[p.SessionID]
	w.mu.Unlock()
	if t == nil {
		r.reply(obj{"queued": false, "dropped": "no active turn"})
		return
	}
	in.update(p.SessionID, infoUpdate(obj{"kind": "steering_queued", "message": p.Message}))
	r.reply(obj{"queued": true})
}
