package adapter

// 本文件实现 adapter.readDetail 与 Detail_Snapshot 的构造（任务 26.1；设计 Detail_Snapshot 一节，D3、D4、D7；需求 16.3、
// 18.1–18.5、18.13–18.16）。Detail_Snapshot 与草稿控件共用的控件构造（模型、推理强度、权限选项与 Vibe/Spec 的
// plan_mode）也在本文件：tasks.md 把 Vibe/Spec 映射写在 draft.go（24.1），为了让详情、事件、审批与控制不必等待草稿，
// 统一放在这里，24.1 与 26.2 调用。
//
// 本文件的函数只读内存状态（最近一次 session/list、Option_Catalog、SessionManager 的会话与审批状态，会话关闭后仍保留），
// 不发 ACP 请求，也不启动 Kiro CLI，可以在 SessionManager 的钩子中调用。Hub 没有缓存详情时只等 readDetail 3 秒
// （设计 Hub 0.1.24 Integration Constraints），因此 readDetail 从不等待任何 ACP 响应。
//
// 字段形状以 Hub 0.1.24 的规整规则为准（internal/bridge/detail_snapshot.go 的 canonicalDetailSnapshot），Hub 只保留下列键：
//   - 选项与动作为 {id, label, target, available}：id 是配置值或动作名，target 是 {"option_id": 配置值}；当前值为
//     {id, label, target}（canonicalControlValue、canonicalControlOptions）。
//   - plan_mode 为 {enabled, available, actions}，actions 至多一个 plan.set，其 target 只有布尔值 enabled
//     （canonicalPlanModeActions）。Hub 的 validateGoalPlanControl 要求 controlSession 请求的 target 与这里声明的一致，
//     因此 plan.set 的 target.enabled 总取 enabled 的相反值。
//   - approval 为 {active, approval_request_id, title, description, created_at, actions}，没有待处理审批时为 null。
//   - run 的 status 为 idle、running 或 waiting_approval，primary_action 为 send、interrupt 或 approval。
//   - 顶层的 status 与 run.active 是设计文档列出的字段，Hub 规整时不保留，不影响显示。
//   - conversation_id 不由插件填写（D14）：Hub 填入 Prism 会话 ID，并以它为详情缓存的键（见 detailSnapshot）。
//
// Hub 把收到的每份详情与它缓存的详情合并：插件给出的键（包括 null 与空列表）覆盖缓存，省略的键沿用缓存中的旧值。因此
// approval 总是给出，run 总带 started_at、approval_request_id 与 updated_at，得到过会话的目录时缺少的控件类别显式清空
// （见 detailSnapshot）。
//
// Manifest 把 model、reasoning 与 permission 都声明为 stable，Hub 原样透传插件给出的当前值、选项与切换动作
// （applyRuntimeControlProfile）。Kiro 没有公布某类配置项时由这里不给出该类的当前值、选项与切换动作（D3、D7；草稿控件中
// 省略，Detail_Snapshot 中显式清空，见上）；Kiro CLI 3.7.0 没有 effortLevel，推理强度控件因此不出现。

import (
	"context"
	"maps"
	"strings"
	"unicode/utf8"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

// Autopilot_Setting 取值的固定中文标签（需求 18.15）；其他取值用 Kiro 给出的名称。
const (
	permissionLabelOn  = "自动执行（Autopilot）"
	permissionLabelOff = "修改前请求审批（Supervised）"
)

// Vibe/Spec 映射用到的 modeId（设计 D4）。其他模式（plan、bug-fix、autonomous 与 agent 资源提供的模式）都不算 Spec。
const (
	modeIDVibe      = "vibe"
	modeIDSpec      = "spec"
	modeIDQuickSpec = "quick-spec"
)

// Detail_Snapshot 的 primary_action（Hub 的 canonicalPrimaryAction 接受 send、interrupt、queue 与 approval）。
const (
	detailPrimarySend      = "send"
	detailPrimaryInterrupt = "interrupt"
	detailPrimaryApproval  = "approval"
)

// 动作的中文标签。
const (
	detailLabelModelSwitch      = "切换模型"
	detailLabelReasoningSwitch  = "切换推理强度"
	detailLabelPermissionSwitch = "切换权限"
	detailLabelPlanToSpec       = "切换到 Spec 模式"
	detailLabelPlanToVibe       = "切换到 Vibe 模式"
	detailLabelRename           = "重命名"
	detailLabelDelete           = "删除"
)

// 审批卡片的文本。命令可能很长（例如写文件的 heredoc），按字符预算截断，避免事件行超过 Hub 的 2 MiB 上限。
const (
	// detailApprovalTitle 是还没有收到 agent 写的工具说明（tool_call 的标题）时审批卡片的标题。
	detailApprovalTitle      = "Kiro 请求执行工具操作"
	detailApprovalTitleRunes = 200
	detailApprovalTextRunes  = 4000
	// detailTruncatedNote 标注被截断的文本（设计 Hub 0.1.24 Integration Constraints：长文本截断并标注）。
	detailTruncatedNote = "（内容过长，已截断）"
)

// 审批动作的按钮样式。Hub 只采用插件明确给出的 style，没有时为 secondary（canonicalApprovalActions）。
const (
	detailStylePrimary = "primary"
	detailStyleDanger  = "danger"
)

// detailCatalogValueKeys 与 detailCatalogOptionKeys 是取自 Option_Catalog 的键（catalogControls 的 fields）。得到过会话的目录
// 时，目录中没有的类别在 Detail_Snapshot 中显式清空：前者为 null，后者为空列表（见 detailSnapshot）。
var (
	detailCatalogValueKeys  = []string{"current_model", "current_reasoning", "current_permission", "plan_mode"}
	detailCatalogOptionKeys = []string{"model_options", "reasoning_options", "permission_options"}
)

// detailState 是详情组的状态。Detail_Snapshot 每次都由 SessionManager 与会话记录的当前状态重新构造，不需要额外字段。
type detailState struct{}

func newDetailState() *detailState { return &detailState{} }

// ReadDetail 实现 adapter.readDetail（需求 18.1–18.5、16.3）：返回 a.detailSnapshot 的结果。只读内存状态，不发 ACP 请求、
// 不启动 Kiro CLI，立即返回（Hub 只等 3 秒）；插件对该会话一无所知时也返回基本字段，不报错。会话记录中没有工作目录时
// 取 Hub 传入的 session.Cwd。会话 ID 为空时返回参数错误。
func (a *Adapter) ReadDetail(ctx context.Context, session pluginbridge.NativeSession) (map[string]any, error) {
	sessionID := sessionIDOf(session)
	if sessionID == "" {
		return nil, invalidParams("读取会话详情缺少会话 ID（session.native_session_id）")
	}
	snap := a.detailSnapshot(sessionID)
	if cwd, _ := snap["cwd"].(string); cwd == "" && strings.TrimSpace(session.Cwd) != "" {
		snap["cwd"] = session.Cwd
	}
	return snap, nil
}

// ---- 跨组函数 ----

// detailSnapshot 构造会话的 Detail_Snapshot（设计 Detail_Snapshot 一节；需求 16.3、18.1–18.5、18.13–18.16），总含下列键：
//
//	plugin_id        kiro
//	title、cwd        取自 a.cachedSession（最近一次 session/list 或 rememberSession）；没有记录时为空串
//	status           有待处理审批时为 waiting_approval，有插件发起的 Active_Turn 时为 running，否则为 idle
//	primary_action   与 status 对应：approval、interrupt 或 send
//	actions          catalogControls 给出的切换动作，以及 Kiro 已公布所需方法的 rename（_kiro/session/rename）与 delete
//	                 （session/delete 或 _kiro/session/delete）；有 Active_Turn 时 delete 的 available 为 false（会返回
//	                 session_busy，需求 19.4）
//	approval         最早到达的待处理审批（approvalView），没有时为 nil
//	run              {status, active, interruptible, approval_blocked, approval_request_id（没有待处理审批时为空串）,
//	                 can_queue, started_at（不在运行时为 0）, updated_at, primary_action}
//	updated_at       构造时刻（毫秒），run.updated_at 相同
//
// 以及会话 Option_Catalog（a.sm.Catalog，会话关闭后仍保留）经 catalogControls 生成的 current_model、model_options、
// current_reasoning、reasoning_options、current_permission、permission_options 与 plan_mode：只填写 Kiro CLI 为该会话
// 报告过的当前值。得到过该会话的目录时，目录中没有的类别显式清空（current_* 与 plan_mode 为 nil，*_options 为空列表，
// 切换动作不列出）；从未得到该会话的目录时这些键都不出现。
//
// 不含 conversation_id（D14）。Hub 0.1.24 按 conversation_id 缓存详情：internal/bridge/detail_snapshot.go 的
// canonicalDetailSnapshot 取 firstNonEmpty(插件详情的 conversation_id, base 中的 Prism 会话 ID)，
// DetailSnapshotStore.PutForRuntime 以结果为缓存键；router.go 的 validateGoalPlanControl（plan.set）、validateApprovalAction
// 与 validateForwardSend 按 Prism 会话 ID 调 GetForRuntime 读取缓存。插件填 Kiro sessionId 时缓存键变成 sessionId，Hub 取不到
// 详情，plan.set 被以“control_target_stale: current plan_mode detail unavailable”拒绝（Panel 端到端检查中计划模式开关失败的
// 原因）。省略后 Hub 填入 Prism 会话 ID（Codex 插件同样不填）；Hub 不读取 native_conversation_id，因此也不填。
//
// 缓存命中后 Hub 不再调用 readDetail（query_remote.go 的 getConversationDetail），详情只由事件中的 detail_snapshot 与
// controlSession 的 Details 刷新，每次都与缓存合并：顶层与 run 中的键，插件给出时（包括 nil 与空列表）用插件的值，省略时
// 沿用缓存中的旧值（canonicalDetailSnapshot 的 fallbackCanonical* 与 mergedDetailMap）。上面总给出的 approval 与 run 的各键、
// 目录类别的显式清空，都是为了不让旧值留在 Hub 的缓存中。
//
// 只读内存，不发 ACP 请求，可以在钩子中调用。
// 调用方：ReadDetail（本文件）、events.go 的运行状态与选择变化事件（19.1）、approval.go 的审批事件（22.1）、control.go 的
// 切换结果（26.2）、send.go 的详情刷新（20.2）、subscribe.go 的轮询事件（19.2）。终态事件用 detailSnapshotAfterTurn。
func (a *Adapter) detailSnapshot(sessionID string) map[string]any {
	return a.detailBuild(sessionID, "")
}

// detailSnapshotAfterTurn 返回 Turn rec 结束之后的 Detail_Snapshot（形状同 detailSnapshot），用于终态事件：不计该 Turn 仍待
// 处理的审批（TurnEnded 之后随即以 cancelled 收敛，需求 16.9），liveTitle（Turn 期间 Kiro 给出的会话标题）非空时作为
// title，与同一事件的 session_hint 一致。
//
// 终态事件的详情不能带这些审批（D14）：Hub 0.1.24 的转发路径（router.go 的 waitForNativeRun 与 handleWaitResult）与反向同步
// （reverse_sync.go 的 publishWatcherProjection）并发写详情缓存，终态事件可能晚于随后的 approval.resolve 写入，缓存就停在
// 等待审批：validateForwardSend 据此拒绝之后的每条消息，审批卡片也已无法处理。
// 只读内存，不发 ACP 请求，可以在钩子中调用。
// 调用方：events.go 的 eventsBuildTerminal（19.1）。
func (a *Adapter) detailSnapshotAfterTurn(rec kiro.TurnRecord, liveTitle string) map[string]any {
	snap := a.detailBuild(rec.SessionID, rec.RunID)
	if liveTitle != "" {
		snap["title"] = liveTitle
	}
	return snap
}

// detailBuild 构造 detailSnapshot 与 detailSnapshotAfterTurn 的结果；endedRunID 非空时不计该 Turn 的待处理审批。
func (a *Adapter) detailBuild(sessionID, endedRunID string) map[string]any {
	rec, _ := a.cachedSession(sessionID)
	turn, running := a.sm.ActiveTurn(sessionID)
	var pending []kiro.Approval
	for _, ap := range a.sm.PendingApprovals(sessionID) {
		if endedRunID == "" || ap.RunID != endedRunID {
			pending = append(pending, ap)
		}
	}
	init, initialized := a.client.Initialized()
	advertised := func(method string) bool { return initialized && init.Advertises(method) }

	status, primary := statusIdle, detailPrimarySend
	switch {
	case len(pending) > 0:
		status, primary = statusWaitingApproval, detailPrimaryApproval
	case running:
		status, primary = statusRunning, detailPrimaryInterrupt
	}

	now := a.now().UnixMilli()
	snap := map[string]any{
		"plugin_id":      PluginID,
		"title":          rec.Title,
		"cwd":            rec.Cwd,
		"status":         status,
		"primary_action": primary,
		"approval":       nil,
		"updated_at":     now,
	}
	actions := []map[string]any{}
	if cat, ok := a.sm.Catalog(sessionID); ok {
		fields, switches := catalogControls(cat, catalogSelection(cat))
		detailClearMissing(fields)
		maps.Copy(snap, fields)
		actions = append(actions, switches...)
	}
	if advertised(kiro.MethodKiroSessionRename) {
		actions = append(actions, detailAction(actionRename, detailLabelRename, true))
	}
	if advertised(kiro.MethodSessionDelete) || advertised(kiro.MethodKiroSessionDelete) {
		actions = append(actions, detailAction(actionDelete, detailLabelDelete, !running))
	}
	snap["actions"] = actions

	run := map[string]any{
		"status":              status,
		"active":              running,
		"interruptible":       running,
		"approval_blocked":    len(pending) > 0,
		"approval_request_id": "",
		"can_queue":           running && advertised(kiro.MethodSessionSteer),
		"started_at":          int64(0),
		"updated_at":          now,
		"primary_action":      primary,
	}
	if running {
		run["started_at"] = turn.StartedAt().UnixMilli()
	}
	if len(pending) > 0 {
		snap["approval"] = approvalView(pending[0])
		run["approval_request_id"] = pending[0].RequestID
	}
	snap["run"] = run
	return snap
}

// approvalView 返回 Detail_Snapshot 中的 approval 对象（需求 16.1–16.3）：
//
//	active               true
//	approval_request_id  ap.RequestID（唯一）
//	title                按 toolCallId 关联到的 tool_call 中 agent 写的说明（ap.ToolTitle），还没有时为“Kiro 请求执行工具操作”
//	description          命令文本（_meta.kiro.command，没有时为 toolCall.title），可能为空
//	created_at           收到请求的时间（毫秒）；未知时省略
//	actions              只来自 ap.Options，按原顺序：id 为 optionId，label 为 name（为空时用 optionId），available 为
//	                     true；allow_once 的 style 为 primary，reject_once 与 reject_always 为 danger，其余不指定
//
// 标题与说明过长时截断并标注“内容过长，已截断”。approval.required 事件的 payload 也用它的字段。
// 调用方：detailSnapshot（本文件）、approval.go 的 handleApprovalRequested（22.1）。
func approvalView(ap kiro.Approval) map[string]any {
	command := strings.TrimSpace(ap.Command)
	if command == "" {
		command = strings.TrimSpace(ap.ToolCall.Title)
	}
	title := strings.TrimSpace(ap.ToolTitle)
	if title == "" {
		title = detailApprovalTitle
	}
	actions := make([]map[string]any, 0, len(ap.Options))
	for _, o := range ap.Options {
		label := strings.TrimSpace(o.Name)
		if label == "" {
			label = o.OptionID
		}
		action := map[string]any{"id": o.OptionID, "label": label, "available": true}
		if style := detailApprovalStyle(o.Kind); style != "" {
			action["style"] = style
		}
		actions = append(actions, action)
	}
	view := map[string]any{
		"active":              true,
		"approval_request_id": ap.RequestID,
		"title":               detailClip(title, detailApprovalTitleRunes),
		"description":         detailClip(command, detailApprovalTextRunes),
		"actions":             actions,
	}
	if !ap.ReceivedAt.IsZero() {
		view["created_at"] = ap.ReceivedAt.UnixMilli()
	}
	return view
}

// controlSelection 是控件的当前选择（需求 12.1、18.2）：会话为 Kiro CLI 报告过的当前值（Option_Catalog 中各配置项的
// currentValue 与 CurrentMode，见 catalogSelection），草稿为用户明确选择的值。空串表示未知或未选择，对应的 current_*
// 省略；草稿没有选择 plan.set 时 Mode 为空，plan_mode.enabled 为 false。
type controlSelection struct {
	Model       string // configId 为 model 的值
	EffortLevel string // configId 为 effortLevel 的值
	Autopilot   string // Autopilot_Setting 的值：on 或 off
	Mode        string // 当前模式的 modeId（草稿为 plan.set 映射后的 modeId）
}

// catalogSelection 返回会话目录中 Kiro CLI 报告的当前选择：model、effortLevel 与 autopilot 配置项的 currentValue，以及
// 当前模式（mode 配置项的 currentValue）。配置项不存在时对应字段为空。
// 调用方：detailSnapshot（本文件）；control.go 切换后刷新详情时可直接用 detailSnapshot。
func catalogSelection(cat kiro.OptionCatalog) controlSelection {
	return controlSelection{
		Model:       detailCurrentValue(cat.Model),
		EffortLevel: detailCurrentValue(cat.EffortLevel),
		Autopilot:   detailCurrentValue(cat.Autopilot),
		Mode:        cat.CurrentMode,
	}
}

// catalogControls 由 Option_Catalog 与当前选择生成 Detail_Snapshot 与草稿控件共用的字段与切换动作（需求 12.1–12.3、
// 18.2–18.4、18.13–18.16）。fields 的键：
//
//	model_options、current_model             configId 为 model 的配置项（cat.Model）
//	reasoning_options、current_reasoning     configId 为 effortLevel 的配置项（cat.EffortLevel，3.7.0 没有）
//	permission_options、current_permission   Autopilot_Setting（cat.Autopilot）：on 与 off 的标签为 permissionLabelOn、
//	                                         permissionLabelOff，其他取值用 Kiro 给出的名称
//	plan_mode                                planModeControl(cat, sel.Mode) 的结果
//
// 每个选项为 {id: 配置值, label: 名称（为空时用配置值）, target: {option_id: 配置值}, available: true}，按 Kiro 公布的顺序，
// 跳过空值与重复值（Hub 同样会丢弃它们）；当前值为 {id, label, target}，只在 sel 中对应的值非空时给出（即使它不在选项
// 中，标签也按同样的规则取）。actions 依次是有选项的类别的 model.switch、reasoning.switch 与 permission.switch，plan.set
// 在 plan_mode.actions 中。目录中没有某类配置项时省略该类的当前值、选项与动作；尚无任何目录（零值 OptionCatalog）时
// fields 与 actions 都为空（非 nil）。
// 调用方：detailSnapshot（本文件）、draft.go 的 OpenDraft 与 controlDraftAction（24.1）。
func catalogControls(cat kiro.OptionCatalog, sel controlSelection) (fields map[string]any, actions []map[string]any) {
	fields = map[string]any{}
	actions = []map[string]any{}
	for _, c := range []struct {
		option                 *kiro.ConfigOption
		current                string
		optionsKey, currentKey string
		action, label          string
		labelOf                func(kiro.ConfigOptionValue) string
	}{
		{cat.Model, sel.Model, "model_options", "current_model", actionModelSwitch, detailLabelModelSwitch, detailValueLabel},
		{cat.EffortLevel, sel.EffortLevel, "reasoning_options", "current_reasoning", actionReasoningSwitch, detailLabelReasoningSwitch, detailValueLabel},
		{cat.Autopilot, sel.Autopilot, "permission_options", "current_permission", actionPermissionSwitch, detailLabelPermissionSwitch, detailPermissionLabel},
	} {
		if c.option == nil {
			continue
		}
		if options := detailChoices(c.option, c.labelOf); len(options) > 0 {
			fields[c.optionsKey] = options
			actions = append(actions, detailAction(c.action, c.label, true))
		}
		if current := detailCurrentChoice(c.option, c.current, c.labelOf); current != nil {
			fields[c.currentKey] = current
		}
	}
	if plan, ok := planModeControl(cat, sel.Mode); ok {
		fields["plan_mode"] = plan
	}
	return fields, actions
}

// planModeControl 按 Vibe/Spec 映射（设计 D4，需求 18.4、18.13、18.14）生成 plan_mode 控件
// {enabled, available: true, actions}：模式目录 cat.Modes 既无 spec 也无 quick-spec 时 ok 为 false（省略 plan_mode）；
// enabled 为 currentMode 是 spec 或 quick-spec（vibe、plan、bug-fix、autonomous、agent 资源提供的其他模式与未知模式都为
// false）；actions 至多一个 plan.set {id, label, available: true, target: {enabled: !enabled}}，enabled 为 true 而目录中没有
// vibe 时为空列表。
// 调用方：catalogControls（本文件）。
func planModeControl(cat kiro.OptionCatalog, currentMode string) (control map[string]any, ok bool) {
	if _, hasSpec := planModeTarget(cat, true); !hasSpec {
		return nil, false
	}
	enabled := currentMode == modeIDSpec || currentMode == modeIDQuickSpec
	actions := []map[string]any{}
	if _, canToggle := planModeTarget(cat, !enabled); canToggle {
		label := detailLabelPlanToSpec
		if enabled {
			label = detailLabelPlanToVibe
		}
		action := detailAction(actionPlanSet, label, true)
		action["target"] = map[string]any{"enabled": !enabled}
		actions = append(actions, action)
	}
	return map[string]any{"enabled": enabled, "available": true, "actions": actions}, true
}

// planModeTarget 把 plan.set 的 target.enabled 映射为 modeId（需求 18.8、12.3）：true 为 quick-spec，目录中没有 quick-spec
// 时为 spec；false 为 vibe。目录中没有对应模式时 ok 为 false（调用方返回 staleTarget）。当前为其他模式时 plan.set(true)
// 同样映射到 quick-spec。模式目录取 cat.Modes（modes 与 category 为 mode 的配置项），不写死模式列表。
// 调用方：planModeControl（本文件）、control.go 的 switchSessionOption（26.2）、draft.go 的 controlDraftAction（24.1）。
func planModeTarget(cat kiro.OptionCatalog, enabled bool) (modeID string, ok bool) {
	candidates := []string{modeIDVibe}
	if enabled {
		candidates = []string{modeIDQuickSpec, modeIDSpec}
	}
	for _, id := range candidates {
		if cat.HasMode(id) {
			return id, true
		}
	}
	return "", false
}

// ---- 本文件的辅助 ----

// detailClearMissing 为 catalogControls 的 fields 补上目录中没有的类别的显式清空值（D14，见 detailSnapshot）：
// detailCatalogValueKeys 为 nil，detailCatalogOptionKeys 为空列表。Hub 0.1.24 合并缓存时，插件给出 null 或空列表才会清除旧值，
// 省略的键沿用缓存（例如换到不公布 effortLevel 的模型后，省略推理强度会让 Hub 继续显示旧的当前值与选项）。只用于
// Detail_Snapshot；草稿控件不与缓存合并（Hub 的 HandleConversationDraftControl 整体替换它们），仍然省略。
func detailClearMissing(fields map[string]any) {
	for _, key := range detailCatalogValueKeys {
		if _, ok := fields[key]; !ok {
			fields[key] = nil
		}
	}
	for _, key := range detailCatalogOptionKeys {
		if _, ok := fields[key]; !ok {
			fields[key] = []map[string]any{}
		}
	}
}

// detailAction 返回动作 {id, label, available}。
func detailAction(id, label string, available bool) map[string]any {
	return map[string]any{"id": id, "label": label, "available": available}
}

// detailChoice 返回取值为 value 的选项或当前值 {id, label, target: {option_id}}。
func detailChoice(value, label string) map[string]any {
	return map[string]any{"id": value, "label": label, "target": map[string]any{"option_id": value}}
}

// detailChoices 返回配置项的选项列表（见 catalogControls），跳过空值与重复值。
func detailChoices(o *kiro.ConfigOption, labelOf func(kiro.ConfigOptionValue) string) []map[string]any {
	out := make([]map[string]any, 0, len(o.Options))
	seen := map[string]bool{}
	for _, v := range o.Options {
		if strings.TrimSpace(v.Value) == "" || seen[v.Value] {
			continue
		}
		seen[v.Value] = true
		choice := detailChoice(v.Value, labelOf(v))
		choice["available"] = true
		out = append(out, choice)
	}
	return out
}

// detailCurrentChoice 返回当前值 current 的 {id, label, target}；current 为空时返回 nil。标签取选项中同值一项的名称，
// 不在选项中时按 labelOf 对该值本身取。
func detailCurrentChoice(o *kiro.ConfigOption, current string, labelOf func(kiro.ConfigOptionValue) string) map[string]any {
	if strings.TrimSpace(current) == "" {
		return nil
	}
	value := kiro.ConfigOptionValue{Value: current}
	for _, v := range o.Options {
		if v.Value == current {
			value = v
			break
		}
	}
	return detailChoice(current, labelOf(value))
}

// detailCurrentValue 返回配置项的 currentValue；配置项不存在时为空串。
func detailCurrentValue(o *kiro.ConfigOption) string {
	if o == nil {
		return ""
	}
	return o.CurrentValue
}

// detailValueLabel 返回选项的显示名：Kiro 给出的名称，为空时用配置值。
func detailValueLabel(v kiro.ConfigOptionValue) string {
	if name := strings.TrimSpace(v.Name); name != "" {
		return name
	}
	return v.Value
}

// detailPermissionLabel 返回 Autopilot_Setting 取值的显示名（需求 18.15）：on 与 off 用固定中文标签，其他取值同
// detailValueLabel。
func detailPermissionLabel(v kiro.ConfigOptionValue) string {
	switch v.Value {
	case "on":
		return permissionLabelOn
	case "off":
		return permissionLabelOff
	}
	return detailValueLabel(v)
}

// detailApprovalStyle 返回审批动作的按钮样式：allow_once 为 primary，reject_once 与 reject_always 为 danger，其余
// （例如 allow_always）返回空串，由 Hub 按 secondary 显示。
func detailApprovalStyle(kind string) string {
	switch kind {
	case kiro.PermissionAllowOnce:
		return detailStylePrimary
	case kiro.PermissionRejectOnce, kiro.PermissionRejectAlways:
		return detailStyleDanger
	}
	return ""
}

// detailClip 把 s 截断到 limit 个字符（rune），截断时在末尾加 detailTruncatedNote。
func detailClip(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return string([]rune(s)[:limit]) + detailTruncatedNote
}
