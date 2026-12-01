package adapter

// Feature: prism-plugin-kiro, Property 25: 草稿控件按 Option_Catalog 省略
//
// 覆盖：需求 12.1、12.2、12.3
//
// 随机生成最近一次 Option_Catalog：缺少不同类别的组合（模型、推理强度、权限、Vibe/Spec 的模式目录，含 spec、quick-spec、vibe 的
// 各种缺失）以及从未得到过目录的空目录。目录经真实的会话更新送达：Turn 进行中 Fake 推送完整的 config_option_update，插件把它
// 记为最近一次目录（草稿据此生成控件）。然后随机执行一串 controlDraft（目标有的在目录中、有的不在，含 plan.set 与换模型），
// 每一步比较 openDraft 与 controlDraft 返回的草稿控件：恰好包含目录中存在的类别及其切换动作，缺失的类别连同切换动作一并省略；
// 推理强度还要求草稿的有效模型等于目录的当前模型；controlDraft 只记录目录内且草稿当前提供的目标，目标不可用时返回
// control_target_stale: 并保持原选择，换成另一个模型时清除已选的推理强度；草稿操作不向 Kiro CLI 发请求。

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"slices"
	"testing"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
)

const propCDraftCtlSession = "sess_propc-draft-controls"

// propCCat 是随机生成的 Option_Catalog（也是下面比较的依据）。
type propCCat struct {
	primed       bool     // 是否有过会话送来目录（false 为尚无任何目录）
	hasModel     bool     // 是否有 model 配置项
	models       []string // model 的取值
	curModel     string
	hasEffort    bool
	efforts      []string
	hasAutopilot bool
	autopilot    []string
	modes        []string // mode 配置项的取值；为空时没有 mode 配置项
	curMode      string
}

// propCSubset 按原有顺序随机取 pool 的子集，至少 min 个。
func propCSubset(r *rand.Rand, pool []string, min int) []string {
	for {
		var out []string
		for _, v := range pool {
			if r.Intn(2) == 0 {
				out = append(out, v)
			}
		}
		if len(out) >= min {
			return out
		}
	}
}

func propCGenCatalog(r *rand.Rand) propCCat {
	c := propCCat{primed: r.Intn(5) > 0}
	if !c.primed {
		return c
	}
	if c.hasModel = r.Intn(5) > 0; c.hasModel {
		c.models = propCSubset(r, []string{"auto", "claude-sonnet-4.5", "claude-haiku-4.5", "gpt-x"}, 1)
		c.curModel = propCPick(r, c.models)
	}
	if c.hasEffort = r.Intn(2) == 0; c.hasEffort {
		c.efforts = propCSubset(r, []string{"low", "medium", "high"}, 1)
	}
	if c.hasAutopilot = r.Intn(3) > 0; c.hasAutopilot {
		c.autopilot = propCSubset(r, []string{"on", "off"}, 1)
	}
	if r.Intn(5) > 0 {
		c.modes = propCSubset(r, []string{"vibe", "spec", "quick-spec", "bug-fix", "plan"}, 0)
		if len(c.modes) > 0 {
			c.curMode = propCPick(r, c.modes)
		}
	}
	return c
}

// configOptions 返回 config_option_update 的完整 configOptions 列表。
func (c propCCat) configOptions() []map[string]any {
	opts := func(values []string) []map[string]any {
		out := make([]map[string]any, 0, len(values))
		for _, v := range values {
			out = append(out, map[string]any{"value": v, "name": "名称 " + v})
		}
		return out
	}
	list := []map[string]any{}
	if len(c.modes) > 0 {
		list = append(list, map[string]any{"id": "mode", "category": "mode", "name": "Mode", "type": "select",
			"currentValue": c.curMode, "options": opts(c.modes)})
	}
	if c.hasModel {
		list = append(list, map[string]any{"id": "model", "category": "model", "name": "Model", "type": "select",
			"currentValue": c.curModel, "options": opts(c.models)})
	}
	if c.hasEffort {
		list = append(list, map[string]any{"id": "effortLevel", "category": "thought_level", "name": "Effort", "type": "select",
			"currentValue": c.efforts[0], "options": opts(c.efforts)})
	}
	if c.hasAutopilot {
		list = append(list, map[string]any{"id": "autopilot", "name": "Autopilot", "type": "select",
			"currentValue": c.autopilot[0], "options": opts(c.autopilot)})
	}
	return list
}

// effModel 返回草稿的有效模型：选择的模型，没有选择时为目录的当前模型（没有 model 配置项时为空串）。
func (c propCCat) effModel(sel controlSelection) string {
	if sel.Model != "" {
		return sel.Model
	}
	return c.curModel
}

// effortOffered 报告草稿此刻是否提供推理强度：目录有 effortLevel，且有效模型等于目录的当前模型。
func (c propCCat) effortOffered(sel controlSelection) bool {
	return c.hasEffort && c.effModel(sel) == c.curModel
}

// planTarget 返回 plan.set(enabled) 映射的 modeId。
func (c propCCat) planTarget(enabled bool) (string, bool) {
	candidates := []string{"vibe"}
	if enabled {
		candidates = []string{"quick-spec", "spec"}
	}
	for _, id := range candidates {
		if slices.Contains(c.modes, id) {
			return id, true
		}
	}
	return "", false
}

// hasPlanMode 报告目录是否提供 plan_mode：模式目录里有 spec 或 quick-spec。
func (c propCCat) hasPlanMode() bool {
	return slices.Contains(c.modes, "spec") || slices.Contains(c.modes, "quick-spec")
}

// propCDraftCheckControls 检查草稿控件恰好反映目录 c 与选择 sel。
func propCDraftCheckControls(t *testing.T, where string, controls map[string]any, c propCCat, sel controlSelection) {
	t.Helper()
	has := func(key string) bool { _, ok := controls[key]; return ok }
	listIDs := func(key string) []string { return draftTestIDs(controls, key) }
	var wantActions []string

	// 模型。
	if c.hasModel {
		if got := listIDs("model_options"); !slices.Equal(got, c.models) {
			t.Fatalf("%s：model_options 应为 %v，实际为 %v", where, c.models, got)
		}
		wantActions = append(wantActions, actionModelSwitch)
	} else if has("model_options") || has("current_model") {
		t.Fatalf("%s：目录没有模型时应省略 model_options 与 current_model：%v", where, controls)
	}
	if got := draftTestCurrent(controls, "current_model"); got != sel.Model {
		t.Fatalf("%s：current_model 应为 %q，实际为 %q", where, sel.Model, got)
	}

	// 推理强度。
	if c.effortOffered(sel) {
		if got := listIDs("reasoning_options"); !slices.Equal(got, c.efforts) {
			t.Fatalf("%s：reasoning_options 应为 %v，实际为 %v", where, c.efforts, got)
		}
		wantActions = append(wantActions, actionReasoningSwitch)
	} else if has("reasoning_options") || has("current_reasoning") {
		t.Fatalf("%s：草稿不提供推理强度（目录有=%v，有效模型 %q，目录当前模型 %q）时应省略相关控件：%v",
			where, c.hasEffort, c.effModel(sel), c.curModel, controls)
	}
	if got := draftTestCurrent(controls, "current_reasoning"); got != sel.EffortLevel {
		t.Fatalf("%s：current_reasoning 应为 %q，实际为 %q", where, sel.EffortLevel, got)
	}

	// 权限。
	if c.hasAutopilot {
		if got := listIDs("permission_options"); !slices.Equal(got, c.autopilot) {
			t.Fatalf("%s：permission_options 应为 %v，实际为 %v", where, c.autopilot, got)
		}
		wantActions = append(wantActions, actionPermissionSwitch)
	} else if has("permission_options") || has("current_permission") {
		t.Fatalf("%s：目录没有权限设置时应省略 permission_options 与 current_permission：%v", where, controls)
	}
	if got := draftTestCurrent(controls, "current_permission"); got != sel.Autopilot {
		t.Fatalf("%s：current_permission 应为 %q，实际为 %q", where, sel.Autopilot, got)
	}

	// Vibe/Spec。
	enabled, target, hasAction, ok := draftTestPlan(controls)
	switch {
	case !c.hasPlanMode():
		if ok {
			t.Fatalf("%s：模式目录没有 spec 与 quick-spec 时应省略 plan_mode：%v", where, controls["plan_mode"])
		}
	case !ok:
		t.Fatalf("%s：模式目录有 spec 或 quick-spec 时应提供 plan_mode", where)
	default:
		wantEnabled := sel.Mode == "spec" || sel.Mode == "quick-spec"
		_, canToggle := c.planTarget(!wantEnabled)
		if enabled != wantEnabled || hasAction != canToggle || (hasAction && target != !wantEnabled) {
			t.Fatalf("%s：plan_mode 应为 enabled=%v、可切换=%v，实际为 %v", where, wantEnabled, canToggle, controls["plan_mode"])
		}
	}

	// 切换动作：恰好是目录中存在的类别。
	if got := listIDs(draftControlsActionsKey); !slices.Equal(got, wantActions) && !(len(got) == 0 && len(wantActions) == 0) {
		t.Fatalf("%s：actions 应为 %v，实际为 %v", where, wantActions, got)
	}
}

// propCDraftOp 是 controlDraft 的一次随机操作。
type propCDraftOp struct {
	action string
	target any
}

func propCGenDraftOps(r *rand.Rand, c propCCat) []propCDraftOp {
	pick := func(valid []string, ghost string) string {
		if len(valid) > 0 && r.Intn(4) > 0 {
			return propCPick(r, valid)
		}
		return ghost
	}
	n := r.Intn(8)
	ops := make([]propCDraftOp, 0, n)
	for i := 0; i < n; i++ {
		switch r.Intn(4) {
		case 0:
			ops = append(ops, propCDraftOp{actionModelSwitch, map[string]any{"option_id": pick(c.models, "model-not-in-catalog")}})
		case 1:
			ops = append(ops, propCDraftOp{actionReasoningSwitch, map[string]any{"option_id": pick(c.efforts, "ultra")}})
		case 2:
			ops = append(ops, propCDraftOp{actionPermissionSwitch, map[string]any{"option_id": pick(c.autopilot, "maybe")}})
		default:
			ops = append(ops, propCDraftOp{actionPlanSet, map[string]any{"enabled": r.Intn(2) == 0}})
		}
	}
	return ops
}

// propCDraftApply 按设计规则计算 op 之后的选择；ok 为 false 表示目标不可用（应返回 control_target_stale:，选择不变）。
func propCDraftApply(c propCCat, sel controlSelection, op propCDraftOp) (controlSelection, bool) {
	value, _ := op.target.(map[string]any)["option_id"].(string)
	switch op.action {
	case actionModelSwitch:
		if !c.hasModel || !slices.Contains(c.models, value) {
			return sel, false
		}
		if value != c.effModel(sel) {
			sel.EffortLevel = ""
		}
		sel.Model = value
	case actionReasoningSwitch:
		if !c.hasEffort || !slices.Contains(c.efforts, value) || !c.effortOffered(sel) {
			return sel, false
		}
		sel.EffortLevel = value
	case actionPermissionSwitch:
		if !c.hasAutopilot || !slices.Contains(c.autopilot, value) {
			return sel, false
		}
		sel.Autopilot = value
	case actionPlanSet:
		enabled, _ := op.target.(map[string]any)["enabled"].(bool)
		mode, ok := c.planTarget(enabled)
		if !ok {
			return sel, false
		}
		sel.Mode = mode
	}
	return sel, true
}

func TestPropCDraftControlsFollowCatalog(t *testing.T) {
	propCCheck(t, 1025, func(t *testing.T, r *rand.Rand) {
		c := propCGenCatalog(r)
		sc := harnessSessionScenario(propCDraftCtlSession)
		sc.Catalog.NoModes = true // 模式目录只来自 mode 配置项
		update, err := json.Marshal(map[string]any{"sessionUpdate": "config_option_update", "configOptions": c.configOptions()})
		if err != nil {
			t.Fatalf("编码目录失败：%v", err)
		}
		sc.Prompt.Default = &fakeacp.TurnSpec{Steps: []fakeacp.Step{{Type: fakeacp.StepRaw, Update: update}}}
		h := harnessNew(t, sc)
		if c.primed {
			h.waitTurn(h.prompt(propCDraftCtlSession, "属性测试：送入 Option_Catalog"))
			h.waitReleased(propCDraftCtlSession)
			cat, ok := h.sm.LatestCatalog()
			if !ok || (cat.Model != nil) != c.hasModel || (cat.EffortLevel != nil) != c.hasEffort || (cat.Autopilot != nil) != c.hasAutopilot ||
				len(cat.Modes) != len(c.modes) {
				t.Fatalf("测试送入的目录没有被记为最近一次目录：%+v（期望 %+v）", cat, c)
			}
		} else if _, ok := h.sm.LatestCatalog(); ok {
			t.Fatal("尚未得到过任何目录时 LatestCatalog 应为空")
		}

		mark := h.mark()
		draftID := fmt.Sprintf("draft_propc_%d", r.Int63())
		res := draftTestOpen(t, h, draftID, t.TempDir())
		sel := controlSelection{}
		propCDraftCheckControls(t, "openDraft", res.Controls, c, sel)

		for i, op := range propCGenDraftOps(r, c) {
			where := fmt.Sprintf("第 %d 步 %s %v", i+1, op.action, op.target)
			next, valid := propCDraftApply(c, sel, op)
			got, err := draftTestControl(h, draftID, op.action, op.target)
			if !valid {
				if !isStaleTarget(err) {
					t.Fatalf("%s：目标不在目录中或草稿此刻不提供时应返回 control_target_stale:，实际为 %v", where, err)
				}
			} else {
				if err != nil {
					t.Fatalf("%s：目标可用时应成功，实际为 %v", where, err)
				}
				sel = next
				propCDraftCheckControls(t, where, got.Controls, c, sel)
			}
			if rec := draftTestSelection(h, draftID); rec != sel {
				t.Fatalf("%s：草稿记录的选择应为 %+v，实际为 %+v", where, sel, rec)
			}
		}
		// 无论结果如何，openDraft 再次返回的控件仍与当前选择一致。
		again := draftTestOpen(t, h, draftID, res.Cwd)
		propCDraftCheckControls(t, "重新 openDraft", again.Controls, c, sel)
		if reqs := h.requestsSince(mark); len(reqs) > 0 {
			t.Fatalf("草稿操作不应向 Kiro CLI 发请求，Fake 收到了 %v", draftTestMethods(reqs))
		}
	})
}
