package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"
)

// errStale 以 control_target_stale: 开头，Hub 据此识别过期目标。
func errStale(format string, args ...any) error {
	return fmt.Errorf("control_target_stale: "+format, args...)
}

// sess 是桩插件已知的一个会话。
type sess struct {
	id, cwd, title, updatedAt, agentMode, status string
	open, loading                                bool
	replay                                       []json.RawMessage
	cat                                          *catalog
	run                                          *run
	toolTitles                                   map[string]string
}

// configOption 是 configOptions 中的一项。
type configOption struct {
	ID           string `json:"id"`
	Category     string `json:"category"`
	CurrentValue string `json:"currentValue"`
	Options      []struct {
		Value string `json:"value"`
		Name  string `json:"name"`
	} `json:"options"`
}

// catalog 是会话的 Option_Catalog：configOptions 与模式。
type catalog struct {
	options []configOption
	modes   []string
}

func (c *catalog) option(id string) *configOption {
	if c == nil {
		return nil
	}
	for i := range c.options {
		if c.options[i].ID == id {
			return &c.options[i]
		}
	}
	return nil
}

func (c *catalog) has(id, value string) bool {
	opt := c.option(id)
	if opt == nil {
		return false
	}
	for _, o := range opt.Options {
		if o.Value == value {
			return true
		}
	}
	return false
}

func (c *catalog) hasMode(id string) bool {
	if c == nil {
		return false
	}
	for _, m := range c.modes {
		if m == id {
			return true
		}
	}
	return false
}

// currentMode 返回当前模式（mode 配置项的 currentValue）。
func (c *catalog) currentMode() string {
	if opt := c.option("mode"); opt != nil {
		return opt.CurrentValue
	}
	return ""
}

// current 返回配置项 id 的 currentValue；没有该配置项时为空串。
func (c *catalog) current(id string) string {
	if opt := c.option(id); opt != nil {
		return opt.CurrentValue
	}
	return ""
}

// without 返回去掉配置项 id 的目录副本。
func (c *catalog) without(id string) *catalog {
	out := &catalog{modes: c.modes}
	for _, o := range c.options {
		if o.ID != id {
			out.options = append(out.options, o)
		}
	}
	return out
}

// parseCatalog 从 session/new、session/load 或 set_config_option 的结果中取出 configOptions 与 modes。
func parseCatalog(raw json.RawMessage, prev *catalog) *catalog {
	var r struct {
		ConfigOptions []configOption `json:"configOptions"`
		Modes         *struct {
			AvailableModes []struct {
				ID string `json:"id"`
			} `json:"availableModes"`
		} `json:"modes"`
	}
	_ = json.Unmarshal(raw, &r)
	c := &catalog{options: r.ConfigOptions}
	if prev != nil {
		c.modes = prev.modes
	}
	if r.Modes != nil {
		c.modes = nil
		for _, m := range r.Modes.AvailableModes {
			c.modes = append(c.modes, m.ID)
		}
	}
	if opt := c.option("mode"); opt != nil && len(c.modes) == 0 {
		for _, o := range opt.Options {
			c.modes = append(c.modes, o.Value)
		}
	}
	return c
}

// sessionEntry 是 session/list 的一项。
type sessionEntry struct {
	SessionID string `json:"sessionId"`
	Cwd       string `json:"cwd"`
	Title     string `json:"title"`
	UpdatedAt string `json:"updatedAt"`
	Meta      struct {
		Kiro struct {
			AgentMode string `json:"agentMode"`
			Source    string `json:"source"`
			Status    string `json:"status"`
		} `json:"kiro"`
	} `json:"_meta"`
}

// listAll 不带 cwd 调用 session/list 并沿 nextCursor 读完全部分页，同时更新已知会话。
func (a *adapter) listAll(ctx context.Context) ([]sessionEntry, error) {
	var all []sessionEntry
	cursor := ""
	for {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := a.call(ctx, "session/list", params)
		if err != nil {
			return nil, fmt.Errorf("读取 Kiro 会话列表失败：%v", err)
		}
		var page struct {
			Sessions   []sessionEntry `json:"sessions"`
			NextCursor string         `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Sessions...)
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	a.mu.Lock()
	for _, e := range all {
		s := a.sessions[e.SessionID]
		if s == nil {
			s = &sess{id: e.SessionID, toolTitles: map[string]string{}}
			a.sessions[e.SessionID] = s
		}
		s.cwd, s.title, s.updatedAt, s.agentMode, s.status = e.Cwd, e.Title, e.UpdatedAt, e.Meta.Kiro.AgentMode, e.Meta.Kiro.Status
	}
	a.mu.Unlock()
	return all, nil
}

func (a *adapter) ListSessions(ctx context.Context) ([]pluginbridge.NativeSessionHint, error) {
	entries, err := a.listAll(ctx)
	if err != nil {
		return nil, err
	}
	hints := []pluginbridge.NativeSessionHint{}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, e := range entries {
		if e.Meta.Kiro.Source != "local" {
			continue
		}
		at, _ := time.Parse(time.RFC3339Nano, e.UpdatedAt)
		s := a.sessions[e.SessionID]
		hints = append(hints, pluginbridge.NativeSessionHint{
			PluginID: pluginID, NativeSessionID: e.SessionID, NativeThreadID: e.SessionID, Cwd: e.Cwd, Title: e.Title,
			Active:         s.run != nil || e.Meta.Kiro.Status == "in_progress" || e.Meta.Kiro.Status == "waiting_on_user",
			LastActivityAt: at, Metadata: map[string]string{"agentMode": e.Meta.Kiro.AgentMode, "source": e.Meta.Kiro.Source},
		})
	}
	return hints, nil
}

// findSession 在 session/list 中查找会话。
func (a *adapter) findSession(ctx context.Context, sid string) (*sess, error) {
	entries, err := a.listAll(ctx)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.SessionID == sid && e.Meta.Kiro.Source == "local" {
			a.mu.Lock()
			defer a.mu.Unlock()
			return a.sessions[sid], nil
		}
	}
	return nil, errStale("会话 %s 不存在", sid)
}

// known 返回已知会话；不认识时查 session/list。
func (a *adapter) known(ctx context.Context, sid string) (*sess, error) {
	a.mu.Lock()
	s := a.sessions[sid]
	a.mu.Unlock()
	if s != nil {
		return s, nil
	}
	return a.findSession(ctx, sid)
}

func (a *adapter) AttachSession(ctx context.Context, req pluginbridge.AttachSessionRequest) (pluginbridge.NativeSession, error) {
	s, err := a.findSession(ctx, req.NativeSessionID)
	if err != nil {
		return pluginbridge.NativeSession{}, err
	}
	return a.native(s), nil
}

func (a *adapter) native(s *sess) pluginbridge.NativeSession {
	a.mu.Lock()
	defer a.mu.Unlock()
	return pluginbridge.NativeSession{PluginID: pluginID, NativeSessionID: s.id, NativeThreadID: s.id, Surface: "kiro-cli", Endpoint: "acp", Cwd: s.cwd}
}

// load 以 replayLimit 调用 session/load，返回回放的更新与 replayWindow；调用方必须持有会话的操作锁。
func (a *adapter) load(ctx context.Context, s *sess) ([]json.RawMessage, bool, string, error) {
	a.mu.Lock()
	s.loading, s.replay = true, nil
	cwd := s.cwd
	a.mu.Unlock()
	raw, err := a.call(ctx, "session/load", map[string]any{
		"sessionId": s.id, "cwd": cwd, "mcpServers": []any{}, "_meta": map[string]any{"kiro": map[string]any{"replayLimit": replayLimit}},
	})
	a.mu.Lock()
	defer a.mu.Unlock()
	s.loading = false
	replay := s.replay
	s.replay = nil
	if err != nil {
		return nil, false, "", fmt.Errorf("加载会话失败：%v", err)
	}
	s.open = true
	s.cat = parseCatalog(raw, s.cat)
	a.catalog = s.cat
	logf("msg=已打开会话 method=session/load session_id=%s", s.id)
	var r struct {
		Meta struct {
			ReplayWindow *struct {
				HasMore               bool   `json:"hasMore"`
				OldestLoadedMessageID string `json:"oldestLoadedMessageId"`
			} `json:"replayWindow"`
		} `json:"_meta"`
	}
	_ = json.Unmarshal(raw, &r)
	if w := r.Meta.ReplayWindow; w != nil {
		return replay, w.HasMore, w.OldestLoadedMessageID, nil
	}
	return replay, false, "", nil
}

// closeSession 以 session/close 关闭会话；出错时记录日志并视为已关闭。
func (a *adapter) closeSession(s *sess) {
	_, err := a.call(context.Background(), "session/close", map[string]any{"sessionId": s.id})
	a.mu.Lock()
	s.open = false
	a.mu.Unlock()
	if err != nil {
		logf("msg=关闭会话失败，视为已关闭 session=%s error=%q", s.id, err.Error())
		return
	}
	logf("msg=已关闭会话 method=session/close session_id=%s", s.id)
}

// permissionLabels 是权限选项的固定中文标签。
var permissionLabels = map[string]string{"on": "自动执行（Autopilot）", "off": "修改前请求审批（Supervised）"}

// optionList 把配置项的取值转换为控件选项。
func optionList(opt *configOption, labels map[string]string) []map[string]any {
	var out []map[string]any
	for _, o := range opt.Options {
		label := o.Name
		if l, ok := labels[o.Value]; ok {
			label = l
		}
		out = append(out, map[string]any{"id": o.Value, "label": label, "target": map[string]any{"option_id": o.Value}})
	}
	return out
}

func optionLabel(opt *configOption, value string, labels map[string]string) string {
	if l, ok := labels[value]; ok {
		return l
	}
	for _, o := range opt.Options {
		if o.Value == value {
			return o.Name
		}
	}
	return value
}

// controls 按 Option_Catalog 生成模型、推理强度、权限与计划模式控件；cur 给出各项当前值（空串表示未知或未选择）。
func controls(cat *catalog, model, effort, permission, mode string) map[string]any {
	c := map[string]any{}
	var actions []map[string]any
	if opt := cat.option("model"); opt != nil {
		c["model_options"] = optionList(opt, nil)
		if model != "" {
			c["current_model"] = map[string]any{"key": model, "value": model, "label": optionLabel(opt, model, nil)}
		}
		actions = append(actions, map[string]any{"id": "model.switch", "label": "切换模型"})
	}
	if opt := cat.option("effortLevel"); opt != nil {
		c["reasoning_options"] = optionList(opt, nil)
		if effort != "" {
			c["current_reasoning"] = map[string]any{"key": effort, "value": effort, "label": optionLabel(opt, effort, nil)}
		}
		actions = append(actions, map[string]any{"id": "reasoning.switch", "label": "切换推理强度"})
	}
	if opt := cat.option("autopilot"); opt != nil {
		c["permission_options"] = optionList(opt, permissionLabels)
		if permission != "" {
			c["current_permission"] = map[string]any{"id": permission, "label": optionLabel(opt, permission, permissionLabels)}
		}
		actions = append(actions, map[string]any{"id": "permission.switch", "label": "切换权限"})
	}
	if cat.hasMode("spec") || cat.hasMode("quick-spec") {
		enabled := mode == "spec" || mode == "quick-spec"
		var planActions []map[string]any
		if !enabled {
			planActions = append(planActions, map[string]any{"id": "plan.set", "label": "切换到 Spec 模式", "target": map[string]any{"enabled": true}, "available": true})
		} else if cat.hasMode("vibe") {
			planActions = append(planActions, map[string]any{"id": "plan.set", "label": "切换到 Vibe 模式", "target": map[string]any{"enabled": false}, "available": true})
		}
		c["plan_mode"] = map[string]any{"enabled": enabled, "available": true, "actions": planActions}
	}
	c["actions"] = actions
	return c
}

// planMode 把 plan.set 的目标映射为模式：true 为 quick-spec（未公布时为 spec），false 为 vibe。
func planMode(cat *catalog, target any) (string, error) {
	enabled, ok := asMap(target)["enabled"].(bool)
	if !ok {
		return "", errStale("plan.set 的目标应为 {\"enabled\": true|false}")
	}
	switch {
	case enabled && cat.hasMode("quick-spec"):
		return "quick-spec", nil
	case enabled && cat.hasMode("spec"):
		return "spec", nil
	case !enabled && cat.hasMode("vibe"):
		return "vibe", nil
	}
	return "", errStale("会话没有公布 plan.set 所需的模式")
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func optionID(target any) string {
	s, _ := asMap(target)["option_id"].(string)
	return s
}

// detailLocked 生成会话的 Detail_Snapshot；调用方必须持有 a.mu。
func (a *adapter) detailLocked(s *sess) map[string]any {
	cat := s.cat
	cur := func(id string) string {
		if opt := cat.option(id); opt != nil {
			return opt.CurrentValue
		}
		return ""
	}
	d := controls(cat, cur("model"), cur("effortLevel"), cur("autopilot"), cat.currentMode())
	status := "idle"
	if s.run != nil {
		status = "running"
	}
	for _, ap := range a.approvals {
		if ap.sid == s.id {
			status = "waiting_approval"
			d["approval"] = ap.view()
		}
	}
	// 与真实插件一样不含 conversation_id（设计决定 D14）。
	d["plugin_id"], d["title"], d["cwd"], d["status"], d["primary_action"] = pluginID, s.title, s.cwd, status, "send"
	d["run"] = map[string]any{"status": status, "active": s.run != nil, "interruptible": s.run != nil, "approval_blocked": status == "waiting_approval", "primary_action": "send"}
	return d
}

func (a *adapter) ReadDetail(ctx context.Context, session pluginbridge.NativeSession) (map[string]any, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.sessions[session.NativeSessionID]
	if s == nil {
		return nil, errStale("会话 %s 不存在", session.NativeSessionID)
	}
	return a.detailLocked(s), nil
}

// draft 是一个草稿与用户的选择。
type draft struct {
	id, cwd                         string
	model, effort, permission, mode string
	started                         *pluginbridge.StartSessionWithMessageResult
}

// draftModel 返回草稿的有效模型：明确选择的模型，没有选择时为目录的当前模型（设计 D11）。
func draftModel(cat *catalog, dr *draft) string {
	if dr.model != "" {
		return dr.model
	}
	return cat.current("model")
}

// draftEffortOffered 报告草稿能否选择推理强度：目录有 effortLevel 配置项，且草稿的有效模型就是目录的当前模型（设计 D11）。
func draftEffortOffered(cat *catalog, dr *draft) bool {
	return cat.option("effortLevel") != nil && draftModel(cat, dr) == cat.current("model")
}

// draftControlsLocked 按最近一次目录生成草稿控件；草稿不能选择推理强度时省略推理强度的选项、当前值与切换动作。
func (a *adapter) draftControlsLocked(dr *draft) map[string]any {
	if a.catalog == nil {
		return map[string]any{}
	}
	cat := a.catalog
	if !draftEffortOffered(cat, dr) {
		cat = cat.without("effortLevel")
	}
	return controls(cat, dr.model, dr.effort, dr.permission, dr.mode)
}

func (a *adapter) OpenDraft(ctx context.Context, req pluginbridge.DraftOpenRequest) (pluginbridge.DraftOpenResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	dr := &draft{id: req.DraftID, cwd: req.Cwd}
	a.drafts[req.DraftID] = dr
	return pluginbridge.DraftOpenResult{DraftID: dr.id, Cwd: dr.cwd, Controls: a.draftControlsLocked(dr)}, nil
}

func (a *adapter) ControlDraft(ctx context.Context, req pluginbridge.DraftControlRequest) (pluginbridge.DraftControlResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	dr := a.drafts[req.DraftID]
	if dr == nil {
		return pluginbridge.DraftControlResult{}, errors.New("draft_stale：草稿不存在")
	}
	cat := a.catalog
	value := optionID(req.Target)
	switch strings.ToLower(req.Action) {
	case "model.switch":
		if !cat.has("model", value) {
			return pluginbridge.DraftControlResult{}, errStale("模型 %q 不在目录中", value)
		}
		if value != draftModel(cat, dr) {
			dr.effort = "" // 换到另一个模型时清除已选的推理强度
		}
		dr.model = value
	case "reasoning.switch":
		if !draftEffortOffered(cat, dr) || !cat.has("effortLevel", value) {
			return pluginbridge.DraftControlResult{}, errStale("推理强度 %q 不可用", value)
		}
		dr.effort = value
	case "permission.switch":
		if !cat.has("autopilot", value) {
			return pluginbridge.DraftControlResult{}, errStale("权限 %q 不在目录中", value)
		}
		dr.permission = value
	case "plan.set":
		mode, err := planMode(cat, req.Target)
		if err != nil {
			return pluginbridge.DraftControlResult{}, err
		}
		dr.mode = mode
	default:
		return pluginbridge.DraftControlResult{}, fmt.Errorf("不支持的草稿动作 %q，支持 model.switch、reasoning.switch、permission.switch 与 plan.set", req.Action)
	}
	return pluginbridge.DraftControlResult{DraftID: dr.id, Cwd: dr.cwd, Controls: a.draftControlsLocked(dr)}, nil
}

func (a *adapter) StartDraftWithMessage(ctx context.Context, req pluginbridge.StartDraftWithMessageRequest) (pluginbridge.StartSessionWithMessageResult, error) {
	a.mu.Lock()
	dr := a.drafts[req.DraftID]
	a.mu.Unlock()
	if dr == nil {
		return pluginbridge.StartSessionWithMessageResult{}, errors.New("draft_stale：草稿不存在")
	}
	if dr.started != nil {
		return *dr.started, nil
	}
	return a.startSession(ctx, dr.cwd, dr, req.Message)
}

func (a *adapter) StartSessionWithMessage(ctx context.Context, req pluginbridge.StartSessionWithMessageRequest) (pluginbridge.StartSessionWithMessageResult, error) {
	return a.startSession(ctx, req.Cwd, &draft{}, req.Message)
}

// startSession 以 cwd 调用 session/new（_meta.kiro 只含明确选择的 modeId 与 modelId），按需应用权限与推理强度，再发送
// 首条消息。推理强度只在新会话的目录有该取值时应用，不支持或应用失败时记日志后照常发送（设计 D11）。
func (a *adapter) startSession(ctx context.Context, cwd string, dr *draft, msg pluginbridge.InboundMessage) (pluginbridge.StartSessionWithMessageResult, error) {
	var none pluginbridge.StartSessionWithMessageResult
	if info, err := os.Stat(cwd); cwd == "" || !filepath.IsAbs(cwd) || err != nil || !info.IsDir() {
		return none, errors.New("新建会话的工作目录必须是已存在的绝对路径")
	}
	kiro := map[string]any{}
	for k, v := range map[string]string{"modeId": dr.mode, "modelId": dr.model} {
		if v != "" {
			kiro[k] = v
		}
	}
	params := map[string]any{"cwd": cwd, "mcpServers": []any{}}
	if len(kiro) > 0 {
		params["_meta"] = map[string]any{"kiro": kiro}
	}
	raw, err := a.call(ctx, "session/new", params)
	if err != nil {
		return none, fmt.Errorf("新建 Kiro 会话失败：%v", err)
	}
	var created struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(raw, &created)
	s := &sess{id: created.SessionID, cwd: cwd, open: true, toolTitles: map[string]string{}}
	a.mu.Lock()
	s.cat = parseCatalog(raw, nil)
	a.catalog = s.cat
	a.sessions[s.id] = s
	a.mu.Unlock()
	logf("msg=已打开会话 method=session/new session_id=%s", s.id)
	lock := a.sessLock(s.id)
	lock.Lock()
	if dr.permission != "" {
		if _, err := a.call(ctx, "session/set_config_option", map[string]any{"sessionId": s.id, "configId": "autopilot", "value": dr.permission}); err != nil {
			a.closeSession(s)
			lock.Unlock()
			return none, fmt.Errorf("应用草稿的权限选择失败：%v", err)
		}
	}
	if dr.effort != "" {
		a.mu.Lock()
		supported := s.cat.has("effortLevel", dr.effort)
		a.mu.Unlock()
		if !supported {
			logf("msg=新会话不支持草稿选择的推理强度，未应用 session=%s", s.id)
		} else if _, err := a.call(ctx, "session/set_config_option", map[string]any{"sessionId": s.id, "configId": "effortLevel", "value": dr.effort}); err != nil {
			logf("msg=应用草稿选择的推理强度失败，照常发送首条消息 session=%s error=%q", s.id, err.Error())
		}
	}
	receipt, err := a.prompt(ctx, s, msg, lock)
	if err != nil {
		return none, err
	}
	res := pluginbridge.StartSessionWithMessageResult{
		Session: a.native(s), Receipt: receipt,
		Visibility: pluginbridge.VisibilityResult{Visible: receipt.Visible, Marker: msg.PrismMessageID, Evidence: receipt.Detail, CheckedAt: time.Now().UTC()},
	}
	dr.started = &res
	return res, nil
}

// supportedActions 是 controlSession 支持的动作。
const supportedActions = "conversation.select、model.switch、reasoning.switch、permission.switch、plan.set、rename 与 delete"

func (a *adapter) ControlSession(ctx context.Context, req pluginbridge.ControlSessionRequest) (pluginbridge.ControlSessionResult, error) {
	action := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(req.Action)), "_", ".")
	sid := req.Session.NativeSessionID
	switch action {
	case "conversation.select":
		if _, err := a.findSession(ctx, sid); err != nil {
			return pluginbridge.ControlSessionResult{}, err
		}
		return pluginbridge.ControlSessionResult{OK: true, Action: req.Action, ThreadID: sid, Details: map[string]any{"selected": true}}, nil
	case "model.switch":
		return a.switchSession(ctx, sid, req.Action, "model", optionID(req.Target), nil)
	case "reasoning.switch":
		return a.switchSession(ctx, sid, req.Action, "effortLevel", optionID(req.Target), nil)
	case "permission.switch":
		return a.switchSession(ctx, sid, req.Action, "autopilot", optionID(req.Target), nil)
	case "plan.set":
		return a.switchSession(ctx, sid, req.Action, "", "", req.Target)
	case "rename":
		return a.rename(ctx, sid, req.Name)
	case "delete":
		return a.deleteSession(ctx, sid)
	}
	return pluginbridge.ControlSessionResult{}, fmt.Errorf("不支持的动作 %q，支持 %s", req.Action, supportedActions)
}

// switchSession 执行模型、推理强度、权限（configID 非空）或计划模式（planTarget 非 nil）的切换：先按缓存的目录校验，
// 会话未打开时加载、按最新目录复核、切换后立即关闭。
func (a *adapter) switchSession(ctx context.Context, sid, action, configID, value string, planTarget any) (pluginbridge.ControlSessionResult, error) {
	var none pluginbridge.ControlSessionResult
	s, err := a.known(ctx, sid)
	if err != nil {
		return none, err
	}
	valid := func() (string, error) {
		a.mu.Lock()
		cat := s.cat
		a.mu.Unlock()
		if planTarget != nil {
			return planMode(cat, planTarget)
		}
		if !cat.has(configID, value) {
			return "", errStale("%s 的目标 %q 不在会话公布的选项中", action, value)
		}
		return value, nil
	}
	lock := a.sessLock(sid)
	lock.Lock()
	defer lock.Unlock()
	a.mu.Lock()
	cached, wasOpen := s.cat != nil, s.open
	a.mu.Unlock()
	if cached {
		if _, err := valid(); err != nil {
			return none, err
		}
	}
	if !wasOpen {
		if _, _, _, err := a.load(ctx, s); err != nil {
			return none, err
		}
		defer a.closeSession(s)
	}
	target, err := valid()
	if err != nil {
		return none, err
	}
	var raw json.RawMessage
	if planTarget != nil {
		_, err = a.call(ctx, "session/set_mode", map[string]any{"sessionId": sid, "modeId": target})
	} else {
		raw, err = a.call(ctx, "session/set_config_option", map[string]any{"sessionId": sid, "configId": configID, "value": target})
	}
	if err != nil {
		return none, fmt.Errorf("Kiro 拒绝了 %s：%v", action, err)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if raw != nil {
		s.cat = parseCatalog(raw, s.cat)
		a.catalog = s.cat
	}
	return pluginbridge.ControlSessionResult{OK: true, Action: action, ThreadID: sid, Details: a.detailLocked(s), DetailsConfirmed: true}, nil
}

func (a *adapter) sessionHintLocked(s *sess) map[string]any {
	return map[string]any{"native_session_id": s.id, "title": s.title, "cwd": s.cwd, "last_activity_at": time.Now().UTC().Format(time.RFC3339Nano)}
}

func (a *adapter) rename(ctx context.Context, sid, name string) (pluginbridge.ControlSessionResult, error) {
	var none pluginbridge.ControlSessionResult
	title := strings.TrimSpace(name)
	if title == "" {
		return none, errors.New("会话名称不能为空")
	}
	s, err := a.known(ctx, sid)
	if err != nil {
		return none, err
	}
	if _, err := a.call(ctx, "_kiro/session/rename", map[string]any{"sessionId": sid, "title": title}); err != nil {
		return none, fmt.Errorf("重命名失败：%v", err)
	}
	a.mu.Lock()
	s.title = title
	payload := a.basePayloadLocked(s)
	payload["session_hint"] = a.sessionHintLocked(s)
	payload["detail_snapshot"] = a.detailLocked(s)
	ev := a.refreshEventLocked(s, title, payload)
	a.mu.Unlock()
	a.push(sid, ev)
	return pluginbridge.ControlSessionResult{OK: true, Action: "rename", ThreadID: sid}, nil
}

// refreshEventLocked 构造只刷新目录条目或详情的事件（设计决定 D13）：会话有已受理的 Turn 时为 running 的 session.updated，
// 带 run_id 与截至此刻的回复 text（不为空时）；否则为 idle 的 session.info，Hub 不把它显示为对话消息。STUB_FAULT 为
// bare_session_updated 时改为既无 text 又无 run_id 的 idle session.updated（D13 之前的形状）。调用方必须持有 a.mu。
func (a *adapter) refreshEventLocked(s *sess, summary string, payload map[string]any) pluginbridge.PluginEvent {
	if a.fault == faultBareUpdate {
		return pluginbridge.PluginEvent{Type: "session.updated", Status: "idle", Summary: summary, Payload: payload}
	}
	if r := s.run; r != nil && r.acked() {
		payload["run_id"] = r.id
		if text := clipRunes(r.reply.String(), 600); text != "" {
			payload["text"] = text
		}
		return pluginbridge.PluginEvent{Type: "session.updated", Status: "running", Summary: summary, Payload: payload}
	}
	return pluginbridge.PluginEvent{Type: "session.info", Status: "idle", Summary: summary, Payload: payload}
}

func (a *adapter) deleteSession(ctx context.Context, sid string) (pluginbridge.ControlSessionResult, error) {
	var none pluginbridge.ControlSessionResult
	s, err := a.known(ctx, sid)
	if err != nil {
		return none, err
	}
	a.mu.Lock()
	busy := s.run != nil
	a.mu.Unlock()
	if busy {
		return none, errors.New("session_busy：会话正在执行任务，请等待结束或先中断")
	}
	if _, err := a.call(ctx, "session/delete", map[string]any{"sessionId": sid}); err != nil {
		return none, fmt.Errorf("删除失败：%v", err)
	}
	a.mu.Lock()
	payload := a.basePayloadLocked(s)
	payload["session_hint"] = map[string]any{"native_session_id": sid, "change": "deleted"}
	delete(a.sessions, sid)
	a.mu.Unlock()
	a.push(sid, pluginbridge.PluginEvent{Type: "session.deleted", Status: "completed", Payload: payload})
	return pluginbridge.ControlSessionResult{OK: true, Action: "delete", ThreadID: sid}, nil
}

// basePayloadLocked 是每个事件的 payload 都带的字段；调用方必须持有 a.mu。
func (a *adapter) basePayloadLocked(s *sess) map[string]any {
	return map[string]any{
		"session_id":     s.id,
		"native_session": map[string]any{"plugin_id": pluginID, "native_session_id": s.id, "native_thread_id": s.id, "cwd": s.cwd},
	}
}
