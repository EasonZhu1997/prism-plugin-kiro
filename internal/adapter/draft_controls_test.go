package adapter

// 本文件测试 adapter.openDraft 与 controlDraft（任务 24.1；需求 12.1–12.4、12.10、12.15–12.17；设计 Detail_Snapshot
// 一节的 Vibe/Spec 映射，以及 D11 的草稿推理强度规则）。以进程内的 Fake_ACP_Agent 为后端，用 Fake 的记录断言草稿操作不向
// Kiro CLI 发请求。测试辅助以 draftTest 开头，新建会话的测试见 draft_start_test.go。

import (
	"slices"
	"strings"
	"testing"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
)

// draftTestPrimeSession 是一致性场景中用来取得 Option_Catalog 的预置会话（等待用户的会话，没有历史 Turn；模型为场景的默认
// 模型 claude-sonnet-4.5，支持 low、medium 与 high 三档推理强度）。
const draftTestPrimeSession = "sess_c0f00002-0000-4000-8000-000000000002"

// draftTestEffortScenario 的预置会话，分别使用 claude-sonnet-4.5、claude-haiku-4.5 与 auto：加载其中一个，最近一次
// Option_Catalog 的当前模型就是它的模型。
const (
	draftTestEffortSonnet = "sess_draft-effort-sonnet"
	draftTestEffortHaiku  = "sess_draft-effort-haiku"
	draftTestEffortAuto   = "sess_draft-effort-auto"
)

// draftTestEffortScenario 返回按模型公布推理强度的场景（Kiro CLI 3.7.1 的形状：当前模型支持时 configOptions 才有
// effortLevel）：claude-sonnet-4.5 支持 low、medium 与 high（默认 medium），claude-haiku-4.5 支持 low 与 medium（默认 low），
// auto 不支持推理强度；新会话默认使用 auto。
func draftTestEffortScenario() *fakeacp.Scenario {
	sc := harnessSessionScenario(draftTestEffortSonnet, draftTestEffortHaiku, draftTestEffortAuto)
	sc.Catalog = fakeacp.CatalogSpec{
		Models: []fakeacp.ModelSpec{
			{Value: "auto", Name: "auto"},
			{Value: "claude-sonnet-4.5", Name: "Claude Sonnet 4.5", EffortLevels: []string{"low", "medium", "high"}, DefaultEffortLevel: "medium"},
			{Value: "claude-haiku-4.5", Name: "Claude Haiku 4.5", EffortLevels: []string{"low", "medium"}, DefaultEffortLevel: "low"},
		},
		DefaultModel: "auto",
	}
	for i, model := range []string{"claude-sonnet-4.5", "claude-haiku-4.5", "auto"} {
		sc.Sessions[i].Model = model
	}
	return sc
}

// draftTestNoRequests 断言 mark 之后插件没有向 Kiro CLI 发请求。
func draftTestNoRequests(t *testing.T, h *harness, mark int64, what string) {
	t.Helper()
	if reqs := h.requestsSince(mark); len(reqs) > 0 {
		t.Fatalf("%s不应向 Kiro CLI 发请求，Fake 收到了 %v", what, draftTestMethods(reqs))
	}
}

// draftTestPrimeCatalog 以一个使用计数加载预置会话并立即释放（会话随即关闭），让 SessionManager 得到最近一次
// Option_Catalog，相当于插件之前打开过某个会话。
func draftTestPrimeCatalog(t *testing.T, h *harness, sessionID string) {
	t.Helper()
	lease, err := h.sm.Acquire(h.reqCtx(), sessionID, h.cwdOf(sessionID))
	if err != nil {
		t.Fatalf("加载会话 %s 失败：%v", sessionID, err)
	}
	lease.Release()
	h.waitReleased(sessionID)
	if _, ok := h.sm.LatestCatalog(); !ok {
		t.Fatal("加载会话之后应有最近一次 Option_Catalog")
	}
}

// draftTestOpen 调用 OpenDraft，出错时测试失败。
func draftTestOpen(t *testing.T, h *harness, draftID, cwd string) pluginbridge.DraftOpenResult {
	t.Helper()
	res, err := h.a.OpenDraft(h.reqCtx(), pluginbridge.DraftOpenRequest{DraftID: draftID, PluginID: PluginID, Cwd: cwd, SourceDevice: "harness"})
	if err != nil {
		t.Fatalf("OpenDraft(%s) 失败：%v", draftID, err)
	}
	if res.DraftID != draftID || res.Cwd != cwd {
		t.Fatalf("OpenDraft 应回显 DraftID 与 Cwd，实际为 %q、%q", res.DraftID, res.Cwd)
	}
	return res
}

// draftTestControl 经 ControlDraft 的分发调用 controlDraftAction。
func draftTestControl(h *harness, draftID, action string, target any) (pluginbridge.DraftControlResult, error) {
	return h.a.ControlDraft(h.reqCtx(), pluginbridge.DraftControlRequest{DraftID: draftID, PluginID: PluginID, Action: action, Target: target})
}

// draftTestMustControl 调用 ControlDraft 并要求成功，返回更新后的控件。
func draftTestMustControl(t *testing.T, h *harness, draftID, action string, target any) map[string]any {
	t.Helper()
	res, err := draftTestControl(h, draftID, action, target)
	if err != nil {
		t.Fatalf("controlDraft %s（目标 %v）应成功：%v", action, target, err)
	}
	if res.DraftID != draftID || res.Controls == nil {
		t.Fatalf("controlDraft 应回显 DraftID 并返回控件，实际为 %+v", res)
	}
	return res.Controls
}

// draftTestStale 断言 controlDraft 返回以 control_target_stale: 开头的错误。
func draftTestStale(t *testing.T, h *harness, draftID, action string, target any) {
	t.Helper()
	if _, err := draftTestControl(h, draftID, action, target); !isStaleTarget(err) {
		t.Fatalf("controlDraft %s 的目标 %v 不在 Option_Catalog 中时应返回 control_target_stale:，实际为 %v", action, target, err)
	}
}

// draftTestIDs 返回控件中 key 对应的选项或动作列表的 id。
func draftTestIDs(controls map[string]any, key string) []string {
	list, _ := controls[key].([]map[string]any)
	out := []string{}
	for _, item := range list {
		id, _ := item["id"].(string)
		out = append(out, id)
	}
	return out
}

// draftTestCurrent 返回控件中当前值 key（current_model 等）的 id；没有当前值时为空串。
func draftTestCurrent(controls map[string]any, key string) string {
	m, _ := controls[key].(map[string]any)
	id, _ := m["id"].(string)
	return id
}

// draftTestPlan 返回 plan_mode 的 enabled，以及唯一 plan.set 动作的 target.enabled（没有动作时 hasAction 为 false）；
// 没有 plan_mode 时 ok 为 false。
func draftTestPlan(controls map[string]any) (enabled, target, hasAction, ok bool) {
	plan, ok := controls["plan_mode"].(map[string]any)
	if !ok {
		return false, false, false, false
	}
	enabled, _ = plan["enabled"].(bool)
	actions, _ := plan["actions"].([]map[string]any)
	if len(actions) == 1 && actions[0]["id"] == actionPlanSet {
		tg, _ := actions[0]["target"].(map[string]any)
		target, hasAction = tg["enabled"].(bool)
	}
	return enabled, target, hasAction, true
}

// draftTestSelection 返回草稿 draftID 此刻记录的选择（草稿不存在时为零值）。
func draftTestSelection(h *harness, draftID string) controlSelection {
	h.a.drafts.mu.Lock()
	defer h.a.drafts.mu.Unlock()
	if e := h.a.drafts.drafts[draftID]; e != nil {
		return e.sel
	}
	return controlSelection{}
}

// draftTestNoKeys 断言控件中没有 keys。
func draftTestNoKeys(t *testing.T, controls map[string]any, keys ...string) {
	t.Helper()
	for _, key := range keys {
		if v, ok := controls[key]; ok {
			t.Errorf("控件不应包含 %s，实际为 %v", key, v)
		}
	}
}

// 覆盖：需求 12.1（openDraft 返回 DraftID、Cwd 与草稿控件，不创建会话，不向 Kiro CLI 发请求）、需求 12.2（尚未从任何会话
// 得到 Option_Catalog 时省略全部选项、当前值与切换动作）、需求 12.4（目标不在目录中时返回 control_target_stale:）、需求
// 12.10（草稿不存在时返回 draft_stale）
func TestDraftOpenWithoutCatalog(t *testing.T) {
	h := harnessNew(t, nil)
	mark := h.mark()
	cwd := t.TempDir()
	res := draftTestOpen(t, h, "draft_empty", cwd)
	draftTestNoKeys(t, res.Controls, "model_options", "current_model", "reasoning_options", "current_reasoning",
		"permission_options", "current_permission", "plan_mode")
	if ids := draftTestIDs(res.Controls, draftControlsActionsKey); len(ids) != 0 || res.Controls[draftControlsActionsKey] == nil {
		t.Fatalf("没有 Option_Catalog 时 actions 应为空列表，实际为 %v", res.Controls[draftControlsActionsKey])
	}

	draftTestStale(t, h, "draft_empty", actionModelSwitch, map[string]any{"option_id": "gpt-9"})
	draftTestStale(t, h, "draft_empty", actionPermissionSwitch, map[string]any{"option_id": "off"})
	draftTestStale(t, h, "draft_empty", actionPlanSet, map[string]any{"enabled": true})
	if _, err := draftTestControl(h, "draft_none", actionModelSwitch, map[string]any{"option_id": "auto"}); !isDraftStale(err) {
		t.Fatalf("草稿不存在时 controlDraft 应返回 draft_stale，实际为 %v", err)
	}
	if _, err := h.a.OpenDraft(h.reqCtx(), pluginbridge.DraftOpenRequest{PluginID: PluginID, Cwd: cwd}); err == nil ||
		!strings.HasPrefix(err.Error(), "参数错误") {
		t.Fatalf("DraftID 为空时应返回参数错误，实际为 %v", err)
	}
	if reqs := h.requestsSince(mark); len(reqs) > 0 {
		t.Fatalf("openDraft 与 controlDraft 不应向 Kiro CLI 发请求，Fake 收到了 %v", draftTestMethods(reqs))
	}
}

// 覆盖：需求 12.1（草稿控件含最近一次 Option_Catalog 中的模型、推理强度与权限选项，以及 Vibe/Spec 的 plan_mode；用户未选择
// 的项不显示当前值，plan_mode.enabled 为 false）、需求 12.15、12.16（没有选择模型时有效模型是目录的当前模型，草稿提供它的
// 推理强度，D11）、需求 12.3（目标在目录中时记录选择并返回更新后的控件，plan.set 记为映射后的模式）、需求 12.4（目标不在
// 目录中时返回 control_target_stale: 并保持原选择）；openDraft 与 controlDraft 不发请求
func TestDraftControlsFromCatalog(t *testing.T) {
	h := harnessNew(t, harnessConformanceScenario(t))
	draftTestPrimeCatalog(t, h, draftTestPrimeSession)
	mark := h.mark()
	res := draftTestOpen(t, h, "draft_full", t.TempDir())
	c := res.Controls
	if got, want := draftTestIDs(c, "model_options"), []string{"claude-sonnet-4.5", "claude-haiku-4.5", "auto"}; !slices.Equal(got, want) {
		t.Errorf("model_options 应为目录中的模型 %v，实际为 %v", want, got)
	}
	if got, want := draftTestIDs(c, "reasoning_options"), []string{"low", "medium", "high"}; !slices.Equal(got, want) {
		t.Errorf("reasoning_options 应为 %v，实际为 %v", want, got)
	}
	if got := draftTestIDs(c, "permission_options"); !slices.Equal(got, []string{"on", "off"}) {
		t.Errorf("permission_options 应为 on 与 off，实际为 %v", got)
	}
	if perms, _ := c["permission_options"].([]map[string]any); len(perms) == 2 &&
		(perms[0]["label"] != permissionLabelOn || perms[1]["label"] != permissionLabelOff) {
		t.Errorf("权限选项的标签应为固定中文标签，实际为 %v", perms)
	}
	if got, want := draftTestIDs(c, draftControlsActionsKey), []string{actionModelSwitch, actionReasoningSwitch, actionPermissionSwitch}; !slices.Equal(got, want) {
		t.Errorf("actions 应为 %v，实际为 %v", want, got)
	}
	if enabled, target, hasAction, ok := draftTestPlan(c); !ok || enabled || !hasAction || !target {
		t.Errorf("用户未选择时 plan_mode.enabled 应为 false，并提供目标为 enabled=true 的 plan.set：%v", c["plan_mode"])
	}
	draftTestNoKeys(t, c, "current_model", "current_reasoning", "current_permission")

	// 目标不在目录中：返回 control_target_stale:，选择不变。
	draftTestStale(t, h, "draft_full", actionModelSwitch, map[string]any{"option_id": "gpt-9"})
	draftTestStale(t, h, "draft_full", actionReasoningSwitch, map[string]any{"option_id": "ultra"})
	draftTestStale(t, h, "draft_full", actionPermissionSwitch, map[string]any{"option_id": "maybe"})
	draftTestStale(t, h, "draft_full", actionModelSwitch, map[string]any{})

	// 没有选择模型：有效模型是目录的当前模型 claude-sonnet-4.5，可以选择它的推理强度（换模型的规则见
	// TestDraftEffortFollowsCurrentModel）。
	c = draftTestMustControl(t, h, "draft_full", actionReasoningSwitch, map[string]any{"option_id": "high"})
	if got := draftTestCurrent(c, "current_reasoning"); got != "high" {
		t.Fatalf("reasoning.switch 之后 current_reasoning 应为 high，实际为 %q", got)
	}
	draftTestNoKeys(t, c, "current_model", "current_permission")
	c = draftTestMustControl(t, h, "draft_full", actionModelSwitch, map[string]any{"option_id": "claude-haiku-4.5"})
	if got := draftTestCurrent(c, "current_model"); got != "claude-haiku-4.5" {
		t.Fatalf("model.switch 之后 current_model 应为 claude-haiku-4.5，实际为 %q", got)
	}
	draftTestStale(t, h, "draft_full", actionModelSwitch, map[string]any{"option_id": "gpt-9"})
	c = draftTestMustControl(t, h, "draft_full", actionPermissionSwitch, "off")
	if got := draftTestCurrent(c, "current_model"); got != "claude-haiku-4.5" {
		t.Fatalf("目标过期的 model.switch 不应改变已有的选择，current_model 实际为 %q", got)
	}
	if current, _ := c["current_permission"].(map[string]any); current["id"] != "off" || current["label"] != permissionLabelOff {
		t.Fatalf("permission.switch 之后 current_permission 应为 off 与固定标签，实际为 %v", c["current_permission"])
	}
	c = draftTestMustControl(t, h, "draft_full", actionPlanSet, map[string]any{"enabled": true})
	if enabled, target, hasAction, ok := draftTestPlan(c); !ok || !enabled || !hasAction || target {
		t.Fatalf("plan.set(true) 之后 plan_mode.enabled 应为 true，并提供目标为 enabled=false 的 plan.set：%v", c["plan_mode"])
	}
	if sel := draftTestSelection(h, "draft_full"); sel.Mode != modeIDQuickSpec {
		t.Fatalf("plan.set(true) 应记为映射后的模式 quick-spec，实际为 %q", sel.Mode)
	}
	c = draftTestMustControl(t, h, "draft_full", actionPlanSet, map[string]any{"enabled": false})
	if enabled, _, _, _ := draftTestPlan(c); enabled || draftTestSelection(h, "draft_full").Mode != modeIDVibe {
		t.Fatalf("plan.set(false) 应记为 vibe，plan_mode.enabled 为 false：%v", c["plan_mode"])
	}
	if reqs := h.requestsSince(mark); len(reqs) > 0 {
		t.Fatalf("openDraft 与 controlDraft 不应向 Kiro CLI 发请求，Fake 收到了 %v", draftTestMethods(reqs))
	}
}

// 覆盖：需求 12.2（目录缺少某类选项时连同其切换动作一并省略：Kiro CLI 3.7.0 没有 effortLevel，场景另外不公布 autopilot，
// 模式目录没有 spec 与 quick-spec）、需求 12.4（缺少的类别的目标一律返回 control_target_stale:）
func TestDraftControlsOmitMissingCategories(t *testing.T) {
	sc := harnessSessionScenario("sess_draft-partial")
	sc.Catalog = fakeacp.CatalogSpec{Modes: []fakeacp.ModeSpec{{ID: "vibe"}, {ID: "plan"}}, NoAutopilot: true}
	h := harnessNew(t, sc)
	draftTestPrimeCatalog(t, h, "sess_draft-partial")
	res := draftTestOpen(t, h, "draft_partial", t.TempDir())
	if len(draftTestIDs(res.Controls, "model_options")) == 0 {
		t.Fatalf("目录有模型配置项时应提供 model_options：%v", res.Controls)
	}
	draftTestNoKeys(t, res.Controls, "reasoning_options", "current_reasoning", "permission_options", "current_permission", "plan_mode")
	if got := draftTestIDs(res.Controls, draftControlsActionsKey); !slices.Equal(got, []string{actionModelSwitch}) {
		t.Fatalf("actions 应只有 model.switch，实际为 %v", got)
	}
	draftTestStale(t, h, "draft_partial", actionReasoningSwitch, map[string]any{"option_id": "high"})
	draftTestStale(t, h, "draft_partial", actionPermissionSwitch, map[string]any{"option_id": "off"})
	draftTestStale(t, h, "draft_partial", actionPlanSet, map[string]any{"enabled": true})
}

// 覆盖：需求 12.15（草稿的有效模型是明确选择的模型，没有选择时为最近一次目录的当前模型）、需求 12.16（只有有效模型等于这份
// 目录的当前模型、且目录有 effortLevel 配置项时，才提供推理强度的选项、当前值与 reasoning.switch；最近一次目录换成别的会话的
// 目录后，按它的当前模型重新判断）、需求 12.17（明确选择当前模型不清除已选的推理强度，换到另一个模型时清除并省略，切回后
// 重新提供）、需求 12.3、12.4（不提供推理强度时 reasoning.switch 返回 control_target_stale: 且选择不变），即 D11 的第 1、2
// 条；草稿操作不向 Kiro CLI 发请求
func TestDraftEffortFollowsCurrentModel(t *testing.T) {
	h := harnessNew(t, draftTestEffortScenario())
	draftTestPrimeCatalog(t, h, draftTestEffortSonnet)
	cwd := t.TempDir()
	mark := h.mark()
	res := draftTestOpen(t, h, "draft_effort", cwd)
	if got := draftTestIDs(res.Controls, "reasoning_options"); !slices.Equal(got, []string{"low", "medium", "high"}) {
		t.Fatalf("没有选择模型时应提供目录当前模型 claude-sonnet-4.5 的推理强度，实际为 %v", got)
	}
	c := draftTestMustControl(t, h, "draft_effort", actionReasoningSwitch, map[string]any{"option_id": "high"})
	if got := draftTestCurrent(c, "current_reasoning"); got != "high" {
		t.Fatalf("reasoning.switch 之后 current_reasoning 应为 high，实际为 %q", got)
	}
	c = draftTestMustControl(t, h, "draft_effort", actionModelSwitch, map[string]any{"option_id": "claude-sonnet-4.5"})
	if draftTestCurrent(c, "current_model") != "claude-sonnet-4.5" || draftTestCurrent(c, "current_reasoning") != "high" ||
		!slices.Contains(draftTestIDs(c, draftControlsActionsKey), actionReasoningSwitch) {
		t.Fatalf("明确选择目录的当前模型时应保留已选的推理强度并继续提供推理强度控件，实际为 %v", c)
	}

	// 换到另一个模型：清除已选的推理强度，省略推理强度的选项、当前值与切换动作。
	c = draftTestMustControl(t, h, "draft_effort", actionModelSwitch, map[string]any{"option_id": "claude-haiku-4.5"})
	draftTestNoKeys(t, c, "reasoning_options", "current_reasoning")
	if got, want := draftTestIDs(c, draftControlsActionsKey), []string{actionModelSwitch, actionPermissionSwitch}; !slices.Equal(got, want) {
		t.Fatalf("换到另一个模型后 actions 应为 %v，实际为 %v", want, got)
	}
	if sel := draftTestSelection(h, "draft_effort"); sel.Model != "claude-haiku-4.5" || sel.EffortLevel != "" {
		t.Fatalf("换到另一个模型后应清除已选的推理强度，实际选择为 %+v", sel)
	}
	draftTestStale(t, h, "draft_effort", actionReasoningSwitch, map[string]any{"option_id": "low"})
	if sel := draftTestSelection(h, "draft_effort"); sel.Model != "claude-haiku-4.5" || sel.EffortLevel != "" {
		t.Fatalf("被拒绝的 reasoning.switch 不应改变选择，实际为 %+v", sel)
	}

	// 切回目录的当前模型：再次提供推理强度；之前的选择已清除，不显示当前值。
	c = draftTestMustControl(t, h, "draft_effort", actionModelSwitch, map[string]any{"option_id": "claude-sonnet-4.5"})
	if got := draftTestIDs(c, "reasoning_options"); !slices.Equal(got, []string{"low", "medium", "high"}) {
		t.Fatalf("切回目录的当前模型后应再次提供推理强度，实际为 %v", got)
	}
	draftTestNoKeys(t, c, "current_reasoning")
	draftTestMustControl(t, h, "draft_effort", actionModelSwitch, map[string]any{"option_id": "claude-haiku-4.5"})
	draftTestNoRequests(t, h, mark, "openDraft 与 controlDraft ")

	// 最近一次目录换成当前模型为 claude-haiku-4.5 的会话：草稿明确选择的模型就是新目录的当前模型，提供它的推理强度。
	draftTestPrimeCatalog(t, h, draftTestEffortHaiku)
	mark = h.mark()
	res = draftTestOpen(t, h, "draft_effort", cwd)
	if got := draftTestIDs(res.Controls, "reasoning_options"); !slices.Equal(got, []string{"low", "medium"}) {
		t.Fatalf("有效模型等于最近一次目录的当前模型 claude-haiku-4.5 时应提供它的推理强度，实际为 %v", got)
	}
	draftTestNoKeys(t, res.Controls, "current_reasoning")
	c = draftTestMustControl(t, h, "draft_effort", actionReasoningSwitch, map[string]any{"option_id": "medium"})
	if got := draftTestCurrent(c, "current_reasoning"); got != "medium" {
		t.Fatalf("reasoning.switch 之后 current_reasoning 应为 medium，实际为 %q", got)
	}
	draftTestNoRequests(t, h, mark, "openDraft 与 controlDraft ")

	// 最近一次目录换成当前模型为 auto 的会话：目录没有 effortLevel 配置项，没有选择模型的草稿同样不提供推理强度。
	draftTestPrimeCatalog(t, h, draftTestEffortAuto)
	mark = h.mark()
	res = draftTestOpen(t, h, "draft_effort_auto", cwd)
	draftTestNoKeys(t, res.Controls, "reasoning_options", "current_reasoning")
	if got := draftTestIDs(res.Controls, draftControlsActionsKey); slices.Contains(got, actionReasoningSwitch) {
		t.Fatalf("目录没有 effortLevel 时 actions 不应含 reasoning.switch，实际为 %v", got)
	}
	draftTestStale(t, h, "draft_effort_auto", actionReasoningSwitch, map[string]any{"option_id": "low"})
	draftTestNoRequests(t, h, mark, "openDraft 与 controlDraft ")
}
