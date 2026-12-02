package adapter

// Feature: prism-plugin-kiro, Property 32: 切换目标在集合内则调用正确 ACP 方法并刷新
//
// 覆盖：需求 18.6、18.7、18.8、18.9、18.17
//
// 随机生成会话公布的选项集合（模型、推理强度、权限、模式目录与当前选择）以及集合内的切换目标（model.switch、
// reasoning.switch、permission.switch 与 plan.set），经 ControlSession 执行：恰好发出一个切换请求，方法与参数正确
// （model、effortLevel、autopilot 的 session/set_config_option，plan.set 的 session/set_mode：为 true 时取 quick-spec，
// 未公布时取 spec；为 false 时取 vibe）；返回 OK、DetailsConfirmed 与已是新值的详情；订阅收到带该详情的事件（没有已受理
// 的 Turn 时为 idle 的 session.info，有时为带 run_id 的运行中 session.updated）。目标一律取不同于当前值的选项，使推送的
// 事件一定来自这次切换。

import (
	"math/rand"
	"slices"
	"testing"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

// propESwitch 是一次生成的切换：动作、目标、期望的 ACP 方法与参数，以及判断详情是否已是新值的函数。
type propESwitch struct {
	action string
	target any
	method string
	params map[string]any
	check  func(snap map[string]any) bool
}

// propEGenSwitch 在目录 c 公布的选项中随机选一个与当前值不同的切换目标。权限切换总是存在，所以总能生成。
func propEGenSwitch(r *rand.Rand, c propECatalog) propESwitch {
	var list []propESwitch
	for _, m := range c.models {
		if m.Value != c.model {
			list = append(list, propESwitch{
				action: actionModelSwitch, target: controlTestOption(m.Value),
				method: kiro.MethodSessionSetConfigOption, params: map[string]any{"configId": kiro.ConfigIDModel, "value": m.Value},
				check: func(snap map[string]any) bool { return controlTestCurrent(snap, "current_model") == m.Value },
			})
		}
	}
	if c.supportsEffort() {
		for _, lv := range propEEfforts {
			for _, m := range c.models {
				if m.Value == c.model && lv != c.effort && slices.Contains(m.EffortLevels, lv) {
					list = append(list, propESwitch{
						action: actionReasoningSwitch, target: controlTestOption(lv),
						method: kiro.MethodSessionSetConfigOption, params: map[string]any{"configId": kiro.ConfigIDEffortLevel, "value": lv},
						check: func(snap map[string]any) bool { return controlTestCurrent(snap, "current_reasoning") == lv },
					})
				}
			}
		}
	}
	perm := "on"
	if c.autopilot == "on" {
		perm = "off"
	}
	list = append(list, propESwitch{
		action: actionPermissionSwitch, target: controlTestOption(perm),
		method: kiro.MethodSessionSetConfigOption, params: map[string]any{"configId": kiro.ConfigIDAutopilot, "value": perm},
		check: func(snap map[string]any) bool { return controlTestCurrent(snap, "current_permission") == perm },
	})
	inSpec := c.mode == modeIDSpec || c.mode == modeIDQuickSpec
	if !inSpec && (c.hasMode(modeIDQuickSpec) || c.hasMode(modeIDSpec)) {
		mode := modeIDSpec
		if c.hasMode(modeIDQuickSpec) {
			mode = modeIDQuickSpec
		}
		list = append(list, propESwitch{
			action: actionPlanSet, target: map[string]any{"enabled": true},
			method: kiro.MethodSessionSetMode, params: map[string]any{"modeId": mode},
			check: func(snap map[string]any) bool {
				enabled, hasPlan, _, _ := controlTestPlan(snap)
				return hasPlan && enabled
			},
		})
	}
	if inSpec && c.hasMode(modeIDVibe) {
		list = append(list, propESwitch{
			action: actionPlanSet, target: map[string]any{"enabled": false},
			method: kiro.MethodSessionSetMode, params: map[string]any{"modeId": modeIDVibe},
			check: func(snap map[string]any) bool {
				enabled, hasPlan, _, _ := controlTestPlan(snap)
				return hasPlan && !enabled
			},
		})
	}
	return propEPick(r, list)
}

func TestPropControlSwitchInSetCallsACP(t *testing.T) {
	propECheck(t, 3201, func(t *testing.T, r *rand.Rand) {
		const id = controlTestSession
		c := propEGenCatalog(r)
		sw := propEGenSwitch(r, c)
		active := r.Intn(2) == 0
		sc := c.scenario(id)
		if active {
			sc.Prompt.Default = &fakeacp.TurnSpec{Steps: []fakeacp.Step{
				{Type: fakeacp.StepMessage, Text: "处理中"},
				{Type: fakeacp.StepGate, Name: controlTestGate},
			}}
		}
		h := harnessNew(t, sc)
		sub := h.subscribe(h.native(id))
		var turn *kiro.Turn
		if active {
			turn = h.prompt(id, "开始一个长任务")
			h.eventually("Turn 被受理", turn.IsAcked)
			sub.waitFor("回复片段的进度事件", func(e pluginbridge.PluginEvent) bool { return e.Payload[payloadText] == "处理中" })
		}
		mark := h.mark()

		res, err := controlTestControl(h, id, sw.action, sw.target, "")
		if err != nil {
			t.Fatalf("目录 %+v：%s（目标 %v）失败：%v", c, sw.action, sw.target, err)
		}
		if !res.OK || !res.DetailsConfirmed || res.Action != sw.action || res.ThreadID != id {
			t.Errorf("%s 应返回 OK、details_confirmed 为 true，实际为 %+v", sw.action, res)
		}
		if !sw.check(res.Details) {
			t.Errorf("%s 返回的详情不是新值：%#v", sw.action, res.Details)
		}
		reqs := controlTestRequests(h.requestsSince(mark), controlTestSwitchMethods...)
		if len(reqs) != 1 || reqs[0].Method != sw.method {
			t.Fatalf("%s 应恰好调用一次 %s，实际为 %v", sw.action, sw.method, reqs)
		}
		params := controlTestParams(t, reqs[0])
		if params["sessionId"] != id {
			t.Errorf("sessionId = %v，应为 %s", params["sessionId"], id)
		}
		for key, want := range sw.params {
			if params[key] != want {
				t.Errorf("%s 的 %s = %v，应为 %v", sw.method, key, params[key], want)
			}
		}

		if active {
			sub.waitFor("运行中、带新值详情的 session.updated", func(e pluginbridge.PluginEvent) bool {
				snap, _ := e.Payload[payloadDetailSnapshot].(map[string]any)
				return e.Type == eventSessionUpdated && e.Status == statusRunning && e.Payload[payloadRunID] == turn.RunID() &&
					snap != nil && sw.check(snap)
			})
			h.world.OpenGate(controlTestGate)
			h.waitTurn(turn)
			h.waitReleased(id)
			return
		}
		sub.waitFor("带新值详情的 session.info", func(e pluginbridge.PluginEvent) bool {
			snap, _ := e.Payload[payloadDetailSnapshot].(map[string]any)
			return e.Type == eventSessionInfo && e.Status == statusIdle && e.Payload[payloadRunID] == nil && snap != nil && sw.check(snap)
		})
		if snap := controlTestDetail(t, h, id); !sw.check(snap) {
			t.Errorf("%s 之后 readDetail 不是新值：%#v", sw.action, snap)
		}
		h.waitReleased(id)
	})
}
