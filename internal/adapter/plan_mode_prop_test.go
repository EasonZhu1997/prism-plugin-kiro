package adapter

// Feature: prism-plugin-kiro, Property 39: Vibe/Spec 计划模式映射
//
// 覆盖：需求 12.1、12.3、18.4、18.8、18.13、18.14
//
// 随机生成会话公布的模式集合 M（可缺 vibe、spec 或 quick-spec，含 agent 资源提供的模式，顺序随机）与当前模式 c，检查：
//   - Detail_Snapshot 的 plan_mode：M 含 spec 或 quick-spec 时才不为 null（不含时显式为 null，D14）；enabled 当且仅当 c 是
//     spec 或 quick-spec；enabled 为 false 时恰有一个 target.enabled 为 true 的 plan.set，enabled 为 true 时仅当 M 含 vibe
//     才有一个 target.enabled 为 false 的 plan.set；
//   - plan.set(true) 以 quick-spec（M 含 quick-spec 时，否则 spec）调用 session/set_mode，plan.set(false) 以 vibe 调用；
//     M 中没有映射出的模式时返回 control_target_stale:，不发请求；
//   - 草稿控件按同一映射提供 plan_mode（草稿没有选择模式时 enabled 为 false，M 不含 spec 与 quick-spec 时省略），草稿的
//     plan.set 记为映射后的模式，并在 session/new 的 _meta.kiro.modeId 中传入。

import (
	"math/rand"
	"testing"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

// propEPlanMapped 返回 plan.set(enabled) 按 M 映射出的 modeId；M 中没有对应模式时 ok 为 false。
func propEPlanMapped(c propECatalog, enabled bool) (modeID string, ok bool) {
	switch {
	case !enabled:
		return modeIDVibe, c.hasMode(modeIDVibe)
	case c.hasMode(modeIDQuickSpec):
		return modeIDQuickSpec, true
	}
	return modeIDSpec, c.hasMode(modeIDSpec)
}

// propEPlanExpect 断言 plan_mode 控件符合映射：enabledWant 是 plan_mode.enabled 的期望值（当前模式是 spec 或 quick-spec）。
// 模式目录不含 spec 与 quick-spec 时，详情（nilKey 为 true）的 plan_mode 应显式为 null，草稿控件应省略该键。
func propEPlanExpect(t *testing.T, what string, c propECatalog, controls map[string]any, enabledWant, nilKey bool) {
	t.Helper()
	hasSpec := c.hasMode(modeIDSpec) || c.hasMode(modeIDQuickSpec)
	v, exists := controls["plan_mode"]
	if !hasSpec {
		if nilKey && (!exists || v != nil) {
			t.Errorf("%s：模式目录没有 spec 与 quick-spec（%v）时 plan_mode 应显式为 null，实际为 %#v（存在 %v）", what, c.modes, v, exists)
		}
		if !nilKey && exists {
			t.Errorf("%s：模式目录没有 spec 与 quick-spec（%v）时应省略 plan_mode，实际为 %#v", what, c.modes, v)
		}
		return
	}
	enabled, hasPlan, next, hasAction := controlTestPlan(controls)
	if !hasPlan {
		t.Fatalf("%s：模式目录含 spec 或 quick-spec（%v）时应提供 plan_mode，实际为 %#v", what, c.modes, v)
	}
	if enabled != enabledWant {
		t.Errorf("%s：plan_mode.enabled = %v，应为 %v（模式目录 %v）", what, enabled, enabledWant, c.modes)
	}
	plan, _ := controls["plan_mode"].(map[string]any)
	actions, _ := plan["actions"].([]map[string]any)
	switch {
	case !enabledWant:
		if !hasAction || !next {
			t.Errorf("%s：enabled 为 false 时应恰有一个 target.enabled 为 true 的 plan.set，实际为 %v", what, actions)
		}
	case c.hasMode(modeIDVibe):
		if !hasAction || next {
			t.Errorf("%s：enabled 为 true 且有 vibe 时应恰有一个 target.enabled 为 false 的 plan.set，实际为 %v", what, actions)
		}
	default:
		if len(actions) != 0 {
			t.Errorf("%s：enabled 为 true 而没有 vibe 时不应有 plan.set，实际为 %v", what, actions)
		}
	}
}

func TestPropPlanModeMapping(t *testing.T) {
	propECheck(t, 3901, func(t *testing.T, r *rand.Rand) {
		const id = controlTestSession
		c := propEGenCatalog(r)
		h := harnessNew(t, c.scenario(id))
		controlTestLoadCatalog(t, h, id)
		inSpec := c.mode == modeIDSpec || c.mode == modeIDQuickSpec

		// Detail_Snapshot 的 plan_mode。
		propEPlanExpect(t, "readDetail", c, controlTestDetail(t, h, id), inSpec, true)

		// plan.set 以映射出的 modeId 调用 session/set_mode；没有映射出的模式时 control_target_stale: 且不发请求。
		target := r.Intn(2) == 0
		mode, mapped := propEPlanMapped(c, target)
		mark := h.mark()
		res, err := controlTestControl(h, id, actionPlanSet, map[string]any{"enabled": target}, "")
		if !mapped {
			if !isStaleTarget(err) {
				t.Errorf("plan.set(%v) 的模式未公布（%v），应返回 control_target_stale:，实际为 %v", target, c.modes, err)
			}
			if reqs := h.requestsSince(mark); len(reqs) != 0 {
				t.Errorf("plan.set(%v) 的模式未公布时不应调用 Kiro CLI，Fake 收到了 %s", target, reqs[0].Method)
			}
		} else {
			if err != nil || !res.OK || !res.DetailsConfirmed {
				t.Fatalf("plan.set(%v) 应成功并确认详情（模式目录 %v），实际 res=%+v err=%v", target, c.modes, res, err)
			}
			reqs := controlTestRequests(h.requestsSince(mark), controlTestSwitchMethods...)
			if len(reqs) != 1 || reqs[0].Method != kiro.MethodSessionSetMode {
				t.Fatalf("plan.set(%v) 应恰好调用一次 session/set_mode，实际为 %v", target, reqs)
			}
			if p := controlTestParams(t, reqs[0]); p["modeId"] != mode || p["sessionId"] != id {
				t.Errorf("session/set_mode 的参数应为 modeId=%s，实际为 %v", mode, p)
			}
			propEPlanExpect(t, "plan.set 之后的详情", c, res.Details, target, true)
			h.waitReleased(id)
		}

		// 草稿控件与 session/new 的 _meta.kiro.modeId。
		cwd := t.TempDir()
		const draftID = "draft_plan"
		controls := draftTestOpen(t, h, draftID, cwd).Controls
		propEPlanExpect(t, "草稿控件", c, controls, false, false)
		draftTarget := r.Intn(2) == 0
		draftMode, draftMapped := propEPlanMapped(c, draftTarget)
		res2, err := draftTestControl(h, draftID, actionPlanSet, map[string]any{"enabled": draftTarget})
		if !draftMapped {
			if !isStaleTarget(err) {
				t.Errorf("草稿 plan.set(%v) 的模式未公布（%v），应返回 control_target_stale:，实际为 %v", draftTarget, c.modes, err)
			}
			return
		}
		if err != nil {
			t.Fatalf("草稿 plan.set(%v) 应成功（模式目录 %v）：%v", draftTarget, c.modes, err)
		}
		if sel := draftTestSelection(h, draftID); sel.Mode != draftMode {
			t.Errorf("草稿 plan.set(%v) 应记为 %s，实际为 %q", draftTarget, draftMode, sel.Mode)
		}
		propEPlanExpect(t, "草稿 plan.set 之后的控件", c, res2.Controls, draftTarget, false)

		mark = h.mark()
		start, err := draftTestStartDraft(h, draftID, cwd, harnessMessage("计划模式映射"))
		if err != nil {
			t.Fatalf("开始草稿失败：%v", err)
		}
		turn := draftTestVisible(t, h, start, cwd)
		news := draftTestNews(h, mark)
		if len(news) != 1 {
			t.Fatalf("应调用一次 session/new，实际 %d 次", len(news))
		}
		if _, meta := draftTestNewParams(t, news[0]); meta["modeId"] != draftMode {
			t.Errorf("session/new 的 _meta.kiro.modeId 应为 %s，实际为 %v", draftMode, meta)
		}
		h.waitTurn(turn)
		draftTestReleased(t, h, start.Session.NativeSessionID)
	})
}
