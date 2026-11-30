package adapter

// 本文件是会话控制（adapter.controlSession）与草稿控制（adapter.controlDraft）的动作分发，以及模型、推理强度、权限、
// 计划模式的切换与重命名、删除（设计 PluginBridge Method Map 与 Detail_Snapshot 一节；需求 8.7、9.7、18.6–18.12、
// 18.17、19）。分发、动作名与 target 的解析由任务 17.1 写好；处理函数 switchSessionOption、renameSession 与
// deleteSession 由任务 26.2 实现。骨架之后本文件归 26.2。
//
// 动作名不区分大小写，model_switch 与 model.switch 等价（SDK ControlSessionRequest 的约定），分发前经 normalizeAction
// 规范化。各动作委托给对应文件中的处理函数：
//   - conversation.select → sessions.go 的 selectConversation（18.1）
//   - model.switch、reasoning.switch、permission.switch、plan.set → 本文件的 switchSessionOption（26.2）
//   - rename、delete → 本文件的 renameSession、deleteSession（26.2）
//   - 草稿的 model.switch、reasoning.switch、permission.switch、plan.set → draft.go 的 controlDraftAction（24.1）
//
// 其余动作返回列出受支持动作的中文错误（需求 18.12），不调用 Kiro CLI。

import (
	"context"
	"maps"
	"slices"
	"strings"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

// 规范化后的动作名。
const (
	actionConversationSelect = "conversation.select"
	actionModelSwitch        = "model.switch"
	actionReasoningSwitch    = "reasoning.switch"
	actionPermissionSwitch   = "permission.switch"
	actionPlanSet            = "plan.set"
	actionRename             = "rename"
	actionDelete             = "delete"
)

// sessionControlActions 是 controlSession 支持的动作，按错误提示中的顺序排列。
var sessionControlActions = []string{
	actionConversationSelect, actionModelSwitch, actionReasoningSwitch, actionPermissionSwitch, actionPlanSet,
	actionRename, actionDelete,
}

// draftControlActions 是 controlDraft 支持的动作。
var draftControlActions = []string{actionModelSwitch, actionReasoningSwitch, actionPermissionSwitch, actionPlanSet}

// controlState 是会话控制组的状态（任务 26.2 按需补充字段）。
type controlState struct{}

func newControlState() *controlState { return &controlState{} }

// ControlSession 实现 adapter.controlSession：校验会话 ID，规范化动作名后委托给对应的处理函数（见文件开头），不支持的
// 动作返回列出受支持动作的中文错误（需求 18.12）。
func (a *Adapter) ControlSession(ctx context.Context, req pluginbridge.ControlSessionRequest) (pluginbridge.ControlSessionResult, error) {
	action := normalizeAction(req.Action)
	if !slices.Contains(sessionControlActions, action) {
		return pluginbridge.ControlSessionResult{}, unsupportedAction("会话控制", req.Action, sessionControlActions)
	}
	if sessionIDOf(req.Session) == "" {
		return pluginbridge.ControlSessionResult{}, invalidParams("会话控制请求缺少会话 ID（session.native_session_id）")
	}
	switch action {
	case actionConversationSelect:
		return a.selectConversation(ctx, req)
	case actionRename:
		return a.renameSession(ctx, req)
	case actionDelete:
		return a.deleteSession(ctx, req)
	default:
		return a.switchSessionOption(ctx, req, action)
	}
}

// ControlDraft 实现 adapter.controlDraft：规范化动作名后委托给 draft.go 的 controlDraftAction，不支持的动作返回列出受支持
// 动作的中文错误。
func (a *Adapter) ControlDraft(ctx context.Context, req pluginbridge.DraftControlRequest) (pluginbridge.DraftControlResult, error) {
	action := normalizeAction(req.Action)
	if !slices.Contains(draftControlActions, action) {
		return pluginbridge.DraftControlResult{}, unsupportedAction("草稿控制", req.Action, draftControlActions)
	}
	return a.controlDraftAction(ctx, req, action)
}

// normalizeAction 规范化动作名：去掉首尾空白、转为小写、下划线换成点，例如 "Model_Switch" 得到 "model.switch"。
func normalizeAction(action string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(action)), "_", ".")
}

// switchConfigID 返回切换动作对应的配置项 configId：model.switch 为 model，reasoning.switch 为 effortLevel，
// permission.switch 为 autopilot（需求 18.6、18.7、18.17）；plan.set 与其他动作返回 ok 为 false（plan.set 调用
// session/set_mode，见 planModeTarget）。供本文件与 draft.go 的 controlDraftAction 使用。
func switchConfigID(action string) (configID string, ok bool) {
	switch action {
	case actionModelSwitch:
		return kiro.ConfigIDModel, true
	case actionReasoningSwitch:
		return kiro.ConfigIDEffortLevel, true
	case actionPermissionSwitch:
		return kiro.ConfigIDAutopilot, true
	}
	return "", false
}

// targetOptionID 返回切换动作 target 中的选项值：target 为字符串时取它本身，为对象时依次取 option_id、id、value、key 中
// 第一个非空的字符串（Detail_Snapshot 与草稿控件的选项以 target.option_id 给出切换目标）；都没有时返回空串。
// 结果去掉首尾空白。供本文件与 draft.go 使用。
func targetOptionID(target any) string {
	switch t := target.(type) {
	case string:
		return strings.TrimSpace(t)
	case map[string]any:
		for _, key := range []string{"option_id", "id", "value", "key"} {
			if s, ok := t[key].(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

// targetEnabled 返回 plan.set 的 target.enabled（target 为布尔值时取它本身）；没有布尔类型的 enabled 时 ok 为 false。
// 供本文件与 draft.go 使用。
func targetEnabled(target any) (enabled, ok bool) {
	switch t := target.(type) {
	case bool:
		return t, true
	case map[string]any:
		enabled, ok = t["enabled"].(bool)
		return enabled, ok
	}
	return false, false
}

// ---- 切换、重命名与删除（任务 26.2）----
//
// 切换（switchSessionOption；设计 Detail_Snapshot 一节与 Session Lease Release；需求 9.7、18.6–18.11、18.17）依次：
//  1. 解析目标：model.switch、reasoning.switch 与 permission.switch 取 target.option_id（targetOptionID），plan.set 取
//     target.enabled（targetEnabled）。没有可用的目标时返回 control_target_stale:（空值不可能在公布的选项中），不调用
//     Kiro CLI。
//  2. 已有该会话的 Option_Catalog（a.sm.Catalog，会话关闭后仍保留）时先按它校验：目标不在其中时返回
//     control_target_stale:，不调用 Kiro CLI（需求 18.10）。插件从未打开过该会话、还没有目录时无法判断，先加载再校验。
//  3. 经 sessionRecord 取得 session/list 记录的 cwd（需求 9.3），以 a.sm.Acquire 取得使用计数：会话未打开时以 replayLimit
//     加载，有插件发起的 Active_Turn 时直接使用已打开的会话。按此时的最新目录复核目标，已不在其中时返回
//     control_target_stale:，不发切换请求。
//  4. 调用 session/set_config_option（configId 见 switchConfigID）或 session/set_mode（modeId 见 detail.go 的
//     planModeTarget），随即释放计数：没有其他使用者时会话立即 session/close（需求 9.7）。
//  5. Kiro CLI 拒绝时返回 mapError 的“<操作>失败：<脱敏的原始错误>”（SessionHeldElsewhereError 为 session_in_use），目录
//     不变，详情保持切换前的值（需求 18.11）。成功时 Kiro 在响应之前已推送报告新取值的 config_option_update（实测，见
//     testdata 的 session_set_config_option.json 与 session_set_mode.json；SessionManager 在连接的读取 goroutine 中按到达
//     顺序处理，响应返回时目录已经更新）：返回 OK、DetailsConfirmed 为 true、Details 为刷新后的 Detail_Snapshot，并向订阅
//     推送带它的 session.info（需求 18.9、13.4；有已受理的插件 Turn 时为 session.updated，见 controlPublishDetail）。目录
//     没有反映新的取值时（实测不会发生）DetailsConfirmed 为 false、不推送：详情不写 Kiro 未报告的值（需求 18.2），之后
//     到达的 config_option_update 由 events.go 推送。
//
// rename 与 delete 不加载会话、不计数（设计 Session Lease Release）：只在会话记录不在缓存中时调用 session/list，然后调用
// 已公布的重命名或删除方法（kiro.ACPClient 在发送前检查是否公布，需求 5.6）。

// 切换、重命名与删除的中文文本。
const (
	// controlWhatRename 与 controlWhatDelete 是错误消息中的操作名（“<操作>失败：……”）；切换动作为“切换”加
	// controlSwitchLabel。
	controlWhatRename = "重命名会话"
	controlWhatDelete = "删除会话"

	controlMsgSwitchUnreported = "Kiro 已接受切换请求，但尚未报告新的取值，会话详情稍后更新"
	controlMsgRenamed          = "已重命名 Kiro 会话"
	controlMsgDeleted          = "已删除 Kiro 会话"
	// controlMsgDeleteBusy 是删除有 Active_Turn 的会话时 session_busy 的消息（需求 19.4）。
	controlMsgDeleteBusy = "该会话正在执行任务，不能删除，请等待当前任务结束或先中断任务后再删除"
	// controlMsgEmptyName 是 rename 的名称去除首尾空白后为空时参数错误的说明（需求 19.2）。
	controlMsgEmptyName = "会话名称不能为空，请输入新的会话名称"

	controlSummaryRenamed = "Kiro 会话已重命名"
	controlSummaryDeleted = "Kiro 会话已删除"

	// controlTargetRunes 是错误消息中引用的切换目标的字符上限。
	controlTargetRunes = 200
)

// 日志消息（中文常量，会话 ID 放在 session_id 字段，错误经 errField 记录）。
const (
	controlLogSwitchFailed     redact.Message = "切换会话设置失败"
	controlLogSwitchUnreported redact.Message = "切换请求已成功，但 Kiro 尚未报告新的取值"
	controlLogRenameFailed     redact.Message = "重命名会话失败"
	controlLogDeleteFailed     redact.Message = "删除会话失败"
)

// switchSessionOption 执行 model.switch、reasoning.switch、permission.switch 与 plan.set（流程见上方“切换、重命名与删除”
// 一节；需求 9.7、18.6–18.11、18.17）。返回的错误：control_target_stale:（目标不在公布的选项中、没有给出目标，或会话不在
// session/list 中）、session/list 失败的中文原因、session_in_use（会话被其他 Kiro 客户端占用）、加载超时，以及 Kiro CLI
// 拒绝切换时的“<操作>失败：<脱敏的原始错误>”。返回时计数已经释放：没有插件发起的 Active_Turn 时会话已经关闭。
func (a *Adapter) switchSessionOption(ctx context.Context, req pluginbridge.ControlSessionRequest, action string) (pluginbridge.ControlSessionResult, error) {
	sessionID := sessionIDOf(req.Session)
	sw, err := controlParseSwitch(action, req.Target)
	if err != nil {
		return pluginbridge.ControlSessionResult{}, err
	}
	if cat, ok := a.sm.Catalog(sessionID); ok {
		if _, err := sw.resolve(cat); err != nil {
			return pluginbridge.ControlSessionResult{}, err
		}
	}
	ctx, cancel := a.withTimeout(ctx, a.responseDeadline)
	defer cancel()
	rec, found, err := a.sessionRecord(ctx, sessionID)
	if err != nil {
		return pluginbridge.ControlSessionResult{}, err
	}
	if !found {
		return pluginbridge.ControlSessionResult{}, errSessionNotFound(sessionID)
	}
	resolved, err := a.controlSwitchLoaded(ctx, sessionID, rec.Cwd, sw)
	if err != nil {
		return pluginbridge.ControlSessionResult{}, err
	}

	cat, _ := a.sm.Catalog(sessionID)
	res := pluginbridge.ControlSessionResult{
		OK:               true,
		Action:           action,
		ThreadID:         sessionID,
		Message:          sw.doneMessage(),
		Details:          a.detailSnapshot(sessionID),
		DetailsConfirmed: sw.applied(cat, resolved),
	}
	if !res.DetailsConfirmed {
		res.Message = controlMsgSwitchUnreported
		a.log.Info(controlLogSwitchUnreported, redact.String("session_id", sessionID), redact.String("action", action))
		return res, nil
	}
	a.controlPublishDetail(sessionID, "Kiro 会话的"+sw.label+"已切换", nil)
	return res, nil
}

// renameSession 执行 rename（需求 19.1、19.2、19.5）：Name 去除首尾空白后为空时返回参数错误，不调用 Kiro CLI；会话不在
// session/list 中时返回 control_target_stale:；否则以去除首尾空白后的名称调用 _kiro/session/rename（不加载会话，未公布时
// 不发送并返回中文说明）。成功后把会话记录的标题改为新名称写回缓存（取完整记录只改 Title，cwd 等保持不变），返回 OK 与
// 刷新后的 Detail_Snapshot（DetailsConfirmed 为 true），并向订阅推送带 session_hint（新标题、cwd、last_activity_at，以及
// 与 listSessions 相同的 metadata，见 sessionHintNow）与 detail_snapshot 的 session.info（需求 19.5；设计决定 D13：重命名
// 只刷新 Hub 的会话目录与缓存详情，不在 Panel 的对话中显示；有已受理的插件 Turn 时为 session.updated，见
// controlPublishDetail）。
func (a *Adapter) renameSession(ctx context.Context, req pluginbridge.ControlSessionRequest) (pluginbridge.ControlSessionResult, error) {
	sessionID := sessionIDOf(req.Session)
	title := strings.TrimSpace(req.Name)
	if title == "" {
		return pluginbridge.ControlSessionResult{}, invalidParams(controlMsgEmptyName)
	}
	ctx, cancel := a.withTimeout(ctx, a.responseDeadline)
	defer cancel()
	rec, found, err := a.sessionRecord(ctx, sessionID)
	if err != nil {
		return pluginbridge.ControlSessionResult{}, err
	}
	if !found {
		return pluginbridge.ControlSessionResult{}, errSessionNotFound(sessionID)
	}
	if err := a.client.RenameSession(ctx, sessionID, title); err != nil {
		a.log.Warn(controlLogRenameFailed, redact.String("session_id", sessionID), errField(err))
		return pluginbridge.ControlSessionResult{}, a.mapError(err, controlWhatRename)
	}
	rec.SessionID, rec.Title = sessionID, title
	a.rememberSession(rec)
	a.controlPublishDetail(sessionID, controlSummaryRenamed, map[string]any{payloadSessionHint: a.sessionHintNow(rec, "")})
	return pluginbridge.ControlSessionResult{
		OK:               true,
		Action:           actionRename,
		ThreadID:         sessionID,
		Message:          controlMsgRenamed,
		Details:          a.detailSnapshot(sessionID),
		DetailsConfirmed: true,
	}, nil
}

// deleteSession 执行 delete（需求 19.3、19.4、19.6）：会话有插件发起的 Active_Turn 时返回 session_busy，不删除（发出任何
// 请求之前检查，取得会话记录之后再检查一次）；会话不在 session/list 中时返回 control_target_stale:；否则调用已公布的删除
// 方法（kiro.Client.DeleteSession：标准 session/delete，未公布时为 _kiro/session/delete；不加载会话）。成功后从缓存中移除
// 会话记录，向订阅推送 session.deleted（session_hint 为删除前的完整记录、change 为 deleted，带与 listSessions 相同的
// metadata，native_session 的 cwd 取自该记录；类型保持 session.deleted，设计决定 D13），返回 OK。
func (a *Adapter) deleteSession(ctx context.Context, req pluginbridge.ControlSessionRequest) (pluginbridge.ControlSessionResult, error) {
	sessionID := sessionIDOf(req.Session)
	if err := a.controlDeleteBusy(sessionID); err != nil {
		return pluginbridge.ControlSessionResult{}, err
	}
	ctx, cancel := a.withTimeout(ctx, a.responseDeadline)
	defer cancel()
	rec, found, err := a.sessionRecord(ctx, sessionID)
	if err != nil {
		return pluginbridge.ControlSessionResult{}, err
	}
	if !found {
		return pluginbridge.ControlSessionResult{}, errSessionNotFound(sessionID)
	}
	if err := a.controlDeleteBusy(sessionID); err != nil {
		return pluginbridge.ControlSessionResult{}, err
	}
	if err := a.client.DeleteSession(ctx, sessionID); err != nil {
		a.log.Warn(controlLogDeleteFailed, redact.String("session_id", sessionID), errField(err))
		return pluginbridge.ControlSessionResult{}, a.mapError(err, controlWhatDelete)
	}
	rec.SessionID = sessionID
	a.forgetSession(sessionID)
	native := a.nativeSessionPayload(sessionID)
	native["cwd"] = rec.Cwd
	a.publishSessionEvent(sessionID, a.sessionEvent(sessionID, eventSessionDeleted, statusCompleted, controlSummaryDeleted, map[string]any{
		payloadNativeSession: native,
		payloadSessionHint:   a.sessionHintNow(rec, hintChangeDeleted),
	}))
	return pluginbridge.ControlSessionResult{OK: true, Action: actionDelete, ThreadID: sessionID, Message: controlMsgDeleted}, nil
}

// ---- 本文件的辅助 ----

// controlSwitch 是一次切换动作解析出的目标。
type controlSwitch struct {
	action string
	// configID 是 session/set_config_option 的 configId（model、effortLevel 或 autopilot）；plan.set 为空，调用
	// session/set_mode。
	configID string
	// value 是配置值（target.option_id）；plan.set 为空。
	value string
	// enabled 是 plan.set 的 target.enabled。
	enabled bool
	// label 是切换对象的中文名，用于错误、结果与事件的说明。
	label string
}

// controlParseSwitch 解析切换动作的目标：model.switch、reasoning.switch 与 permission.switch 取 targetOptionID，plan.set 取
// targetEnabled。没有可用的目标时返回 control_target_stale:（需求 18.10），调用方不再调用 Kiro CLI。
func controlParseSwitch(action string, target any) (controlSwitch, error) {
	sw := controlSwitch{action: action, label: controlSwitchLabel(action)}
	if configID, ok := switchConfigID(action); ok {
		sw.configID, sw.value = configID, targetOptionID(target)
		if sw.value == "" {
			return sw, staleTarget("%s 没有给出目标选项（target.option_id），请刷新会话详情后重试", action)
		}
		return sw, nil
	}
	enabled, ok := targetEnabled(target)
	if !ok {
		return sw, staleTarget("%s 没有给出布尔类型的 target.enabled，请刷新会话详情后重试", action)
	}
	sw.enabled = enabled
	return sw, nil
}

// controlSwitchLabel 返回切换对象的中文名。Vibe/Spec 在 Panel 上以计划模式开关呈现，plan.set 称为“计划模式”。
func controlSwitchLabel(action string) string {
	switch action {
	case actionModelSwitch:
		return "模型"
	case actionReasoningSwitch:
		return "推理强度"
	case actionPermissionSwitch:
		return "权限"
	}
	return "计划模式"
}

// what 返回错误消息中的操作名，例如“切换模型”。
func (sw controlSwitch) what() string { return "切换" + sw.label }

// doneMessage 返回切换成功时结果中的说明。
func (sw controlSwitch) doneMessage() string {
	switch {
	case sw.configID != "":
		return "已切换" + sw.label
	case sw.enabled:
		return "已打开计划模式"
	}
	return "已关闭计划模式"
}

// resolve 按目录 cat 校验目标（需求 18.6–18.8、18.10、18.17）：返回 session/set_config_option 的取值，或 plan.set 映射出的
// modeId（planModeTarget：true 为 quick-spec，目录中没有时为 spec；false 为 vibe）。目录中没有该配置项、配置项的选项中
// 没有该取值，或没有映射出的模式时返回 control_target_stale:。
func (sw controlSwitch) resolve(cat kiro.OptionCatalog) (string, error) {
	if sw.configID == "" {
		modeID, ok := planModeTarget(cat, sw.enabled)
		switch {
		case ok:
			return modeID, nil
		case sw.enabled:
			return "", staleTarget("该会话没有公布 Spec 模式（%s 或 %s），无法打开计划模式，请刷新会话详情", modeIDQuickSpec, modeIDSpec)
		}
		return "", staleTarget("该会话没有公布 Vibe 模式（%s），无法关闭计划模式，请刷新会话详情", modeIDVibe)
	}
	opt := controlConfigOption(cat, sw.configID)
	if opt == nil {
		return "", staleTarget("该会话没有公布可切换的%s选项，请刷新会话详情", sw.label)
	}
	for _, v := range opt.Options {
		if v.Value == sw.value {
			return sw.value, nil
		}
	}
	return "", staleTarget("%s“%s”不在该会话公布的选项中，请刷新会话详情后重试", sw.label, truncateText(sw.value, controlTargetRunes))
}

// applied 报告目录 cat 是否已反映切换结果：配置项的 currentValue（plan.set 为当前模式）等于 resolved。
func (sw controlSwitch) applied(cat kiro.OptionCatalog, resolved string) bool {
	if sw.configID == "" {
		return cat.CurrentMode == resolved
	}
	opt := controlConfigOption(cat, sw.configID)
	return opt != nil && opt.CurrentValue == resolved
}

// controlConfigOption 返回目录中 configId 为 configID 的配置项；没有时返回 nil。
func controlConfigOption(cat kiro.OptionCatalog, configID string) *kiro.ConfigOption {
	switch configID {
	case kiro.ConfigIDModel:
		return cat.Model
	case kiro.ConfigIDEffortLevel:
		return cat.EffortLevel
	case kiro.ConfigIDAutopilot:
		return cat.Autopilot
	}
	return nil
}

// controlSwitchLoaded 在会话打开期间执行切换（流程第 3、4 步）：以 a.sm.Acquire 取得使用计数（会话未打开时以 replayLimit
// 加载），按此时的最新目录复核目标，发出 session/set_config_option 或 session/set_mode，返回之前释放计数（没有其他使用者
// 时会话随即关闭）。返回切换的取值（plan.set 为映射出的 modeId）；出错时返回已映射的错误。
func (a *Adapter) controlSwitchLoaded(ctx context.Context, sessionID, cwd string, sw controlSwitch) (string, error) {
	lease, err := a.sm.Acquire(ctx, sessionID, cwd)
	if err != nil {
		a.log.Warn(controlLogSwitchFailed, redact.String("session_id", sessionID), redact.String("action", sw.action), errField(err))
		return "", a.mapError(err, sw.what())
	}
	defer lease.Release()
	cat, _ := a.sm.Catalog(sessionID)
	resolved, err := sw.resolve(cat)
	if err != nil {
		return "", err
	}
	if sw.configID == "" {
		err = a.client.SetMode(ctx, sessionID, resolved)
	} else {
		err = a.client.SetConfigOption(ctx, sessionID, sw.configID, resolved)
	}
	if err != nil {
		a.log.Warn(controlLogSwitchFailed, redact.String("session_id", sessionID), redact.String("action", sw.action), errField(err))
		return "", a.mapError(err, sw.what())
	}
	return resolved, nil
}

// controlDeleteBusy 在会话有插件发起的 Active_Turn 时返回 session_busy 的错误（需求 19.4），否则返回 nil。只读内存。
func (a *Adapter) controlDeleteBusy(sessionID string) error {
	turn, busy := a.sm.ActiveTurn(sessionID)
	if !busy {
		return nil
	}
	return sessionBusy(controlMsgDeleteBusy, &kiro.SessionBusyError{SessionID: sessionID, RunID: turn.RunID()})
}

// controlPublishDetail 向会话的订阅推送一条带最新 detail_snapshot 的刷新事件（需求 13.4、19.5；设计决定 D13）；extra 的键
// 并入 payload（例如重命名的 session_hint）。只读内存，不发 ACP 请求。
//   - 会话没有已受理的插件 Turn 时为 idle 的 session.info：切换与重命名只刷新 Hub 缓存的详情与会话目录，Hub 0.1.24 不把
//     session.info 作为对话事件转给 Panel（internal/bridge/reverse_sync.go 的 shouldSuppressConversationEvent），用
//     session.updated 时 summary 会显示为一条助手消息。
//   - 有已受理的插件 Turn 时为 running 的 session.updated，带 run_id（与 events.go 的目录事件一致，Hub 把它归入这次运行），
//     该 Turn 截至此刻的回复不为空时另带 text（前 600 个字符，与进度事件相同）：Hub 的转发路径（router.go 的
//     handleNativeEvent）把这次运行的事件都当作同一条助手消息，只有 summary 的事件会覆盖已经显示的流式回复。
func (a *Adapter) controlPublishDetail(sessionID, summary string, extra map[string]any) {
	payload := map[string]any{payloadDetailSnapshot: a.detailSnapshot(sessionID)}
	maps.Copy(payload, extra)
	eventType, status := eventSessionInfo, statusIdle
	if turn, ok := a.sm.ActiveTurn(sessionID); ok && turn.IsAcked() {
		eventType, status = eventSessionUpdated, statusRunning
		payload[payloadRunID] = turn.RunID()
		if text := eventsReplySummary(turn.Snapshot().Reply); text != "" {
			payload[payloadText] = text
		}
	}
	a.publishSessionEvent(sessionID, a.sessionEvent(sessionID, eventType, status, summary, payload))
}
