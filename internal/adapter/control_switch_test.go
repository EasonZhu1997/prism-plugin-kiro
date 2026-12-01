package adapter

// 本文件以进程内的 Fake ACP 代理测试 control.go 的切换动作（任务 26.2）：model.switch、reasoning.switch、permission.switch
// 与 plan.set 各以正确的参数调用 session/set_config_option 或 session/set_mode；成功后返回 details_confirmed 与刷新的详情，
// 订阅在 5 秒内收到新值的 session.info（D13），会话随即关闭；切换模型后推理强度控件按最新公布的 configOptions 出现或清空；目标
// 过期时不调用 Kiro CLI；Kiro CLI 拒绝时返回中文说明与脱敏的原始错误、详情保持切换前的值；会话被其他客户端占用时返回
// session_in_use；有插件发起的 Active_Turn 时直接在已打开的会话上执行。测试辅助以 controlTest 开头，
// control_rename_delete_test.go 共用。

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/bridgeserver"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

const (
	// controlTestSession 是本组测试预置的会话（harnessSessionScenario 的第 1 个会话：标题“测试会话 1”）。
	controlTestSession = "sess_control_a"
	// controlTestEventWait 是订阅收到切换或重命名结果的时限（一致性驱动同样按 5 秒核对）。
	controlTestEventWait = 5 * time.Second
	// controlTestGate 是让 Turn 停在进行中的闸门。
	controlTestGate = "control-running"
)

// controlTestSwitchMethods 是切换请求的 ACP 方法。
var controlTestSwitchMethods = []string{kiro.MethodSessionSetConfigOption, kiro.MethodSessionSetMode}

// controlTestControl 以 Hub 的方式调用 ControlSession：Session 为 h.native(sessionID)。
func controlTestControl(h *harness, sessionID, action string, target any, name string) (pluginbridge.ControlSessionResult, error) {
	return h.a.ControlSession(h.reqCtx(), pluginbridge.ControlSessionRequest{
		Session: h.native(sessionID), Action: action, Target: target, Name: name,
	})
}

// controlTestOption 返回 Detail_Snapshot 中选项的切换目标 {"option_id": value}。
func controlTestOption(value string) map[string]any { return map[string]any{"option_id": value} }

// controlTestRunningScenario 返回预置 controlTestSession 的场景：prompt 回复一段文字后停在 controlTestGate，直到
// h.world.OpenGate 打开它。
func controlTestRunningScenario() *fakeacp.Scenario {
	sc := harnessSessionScenario(controlTestSession)
	sc.Prompt.Default = &fakeacp.TurnSpec{Steps: []fakeacp.Step{
		{Type: fakeacp.StepMessage, Text: "处理中"},
		{Type: fakeacp.StepGate, Name: controlTestGate},
	}}
	return sc
}

// controlTestParams 解码 Fake 记录的请求参数。
func controlTestParams(t *testing.T, r fakeacp.Record) map[string]any {
	t.Helper()
	var p map[string]any
	if err := json.Unmarshal(r.Params, &p); err != nil {
		t.Fatalf("解码 %s 的参数失败：%v", r.Method, err)
	}
	return p
}

// controlTestRequests 返回 reqs 中方法为 methods 之一的请求。
func controlTestRequests(reqs []fakeacp.Record, methods ...string) []fakeacp.Record {
	var out []fakeacp.Record
	for _, r := range reqs {
		if slices.Contains(methods, r.Method) {
			out = append(out, r)
		}
	}
	return out
}

// controlTestCurrent 返回详情中 key（current_model 等）的当前值 id；没有时为空串。
func controlTestCurrent(snap map[string]any, key string) string {
	cur, _ := snap[key].(map[string]any)
	id, _ := cur["id"].(string)
	return id
}

// controlTestPlan 返回详情中 plan_mode.enabled 与唯一的 plan.set 动作的 target.enabled；没有 plan_mode 或 plan.set 时对应
// 的 ok 为 false。
func controlTestPlan(snap map[string]any) (enabled, hasPlan, next, hasAction bool) {
	plan, _ := snap["plan_mode"].(map[string]any)
	if plan == nil {
		return false, false, false, false
	}
	enabled, hasPlan = plan["enabled"].(bool)
	if actions, _ := plan["actions"].([]map[string]any); len(actions) == 1 {
		target, _ := actions[0]["target"].(map[string]any)
		next, hasAction = target["enabled"].(bool)
	}
	return enabled, hasPlan, next, hasAction
}

// controlTestDetail 调用 ReadDetail 并返回详情。
func controlTestDetail(t *testing.T, h *harness, sessionID string) map[string]any {
	t.Helper()
	snap, err := h.a.ReadDetail(h.reqCtx(), h.native(sessionID))
	if err != nil {
		t.Fatalf("ReadDetail 失败：%v", err)
	}
	return snap
}

// controlTestLoadCatalog 以一个使用计数加载会话并立即释放（会话随即关闭），让 SessionManager 得到该会话的 Option_Catalog。
func controlTestLoadCatalog(t *testing.T, h *harness, sessionID string) {
	t.Helper()
	lease, err := h.sm.Acquire(h.reqCtx(), sessionID, h.cwdOf(sessionID))
	if err != nil {
		t.Fatalf("加载会话 %s 失败：%v", sessionID, err)
	}
	lease.Release()
	h.waitReleased(sessionID)
	if _, ok := h.sm.Catalog(sessionID); !ok {
		t.Fatalf("加载之后应得到会话 %s 的 Option_Catalog", sessionID)
	}
}

// controlTestLoadedAndClosed 断言 mark 之后插件为切换以 session/load 打开过会话、每次打开都已以 session/close 关闭，且此刻
// 会话没有打开（需求 9.7）。
func controlTestLoadedAndClosed(t *testing.T, h *harness, sessionID string, mark int64) {
	t.Helper()
	h.waitReleased(sessionID)
	if h.sm.IsOpen(sessionID) {
		t.Errorf("切换之后会话 %s 应已关闭", sessionID)
	}
	if n := len(controlTestRequests(h.requestsSince(mark), kiro.MethodSessionLoad)); n != 1 {
		t.Errorf("会话未打开时切换应以 session/load 加载一次，实际 %d 次", n)
	}
	opened := 0
	for _, s := range h.log().Spans(sessionID) {
		if s.Open.Seq <= mark {
			continue
		}
		opened++
		if !s.Closed || s.Close.Method != kiro.MethodSessionClose {
			t.Errorf("切换打开的会话应以 session/close 关闭，实际 closed=%v、method=%q", s.Closed, s.Close.Method)
		}
	}
	if opened == 0 {
		t.Errorf("Fake 中没有切换期间打开会话的记录")
	}
}

// 覆盖：需求 18.6、18.7、18.17、18.8（model.switch、reasoning.switch 与 permission.switch 分别以 configId 为 model、
// effortLevel 与 autopilot 调用 session/set_config_option；plan.set 为 true 时以 quick-spec（未公布时为 spec）、为 false 时以
// vibe 调用 session/set_mode）、需求 18.9（成功后返回 OK、details_confirmed 为 true 与刷新后的 Detail_Snapshot，之后的
// readDetail 同样是新值）、需求 18.14（plan.set 之后新的 plan.set 目标取相反值）、需求 18.15（权限选项 on、off 的标签）、
// 需求 13.4（订阅在 5 秒内收到 detail_snapshot 已是新值的事件：没有插件 Turn 时为 idle 的 session.info，不推送
// session.updated，设计决定 D13）、需求 9.7（会话未打开时为切换加载，切换后立即 session/close）
func TestControlSessionSwitchCallsACP(t *testing.T) {
	const id = controlTestSession
	permOn := map[string]any{"id": "on", "label": permissionLabelOn, "target": map[string]any{"option_id": "on"}, "available": true}
	permOff := map[string]any{"id": "off", "label": permissionLabelOff, "target": map[string]any{"option_id": "off"}, "available": true}
	cases := []struct {
		name   string
		setup  func(sc *fakeacp.Scenario)
		action string
		target any
		method string
		params map[string]any
		check  func(snap map[string]any) bool
	}{
		{
			name: "model.switch", action: actionModelSwitch, target: controlTestOption("claude-sonnet-4.5"),
			method: kiro.MethodSessionSetConfigOption, params: map[string]any{"configId": kiro.ConfigIDModel, "value": "claude-sonnet-4.5"},
			check: func(snap map[string]any) bool {
				return controlTestCurrent(snap, "current_model") == "claude-sonnet-4.5"
			},
		},
		{
			name: "reasoning.switch",
			setup: func(sc *fakeacp.Scenario) {
				sc.Catalog.EffortLevel = true
				sc.Sessions[0].Model, sc.Sessions[0].EffortLevel = "claude-sonnet-4.5", "medium"
			},
			action: actionReasoningSwitch, target: controlTestOption("high"),
			method: kiro.MethodSessionSetConfigOption, params: map[string]any{"configId": kiro.ConfigIDEffortLevel, "value": "high"},
			check: func(snap map[string]any) bool { return controlTestCurrent(snap, "current_reasoning") == "high" },
		},
		{
			name: "permission.switch", action: actionPermissionSwitch, target: controlTestOption("off"),
			method: kiro.MethodSessionSetConfigOption, params: map[string]any{"configId": kiro.ConfigIDAutopilot, "value": "off"},
			check: func(snap map[string]any) bool {
				return reflect.DeepEqual(snap["current_permission"], map[string]any{"id": "off", "label": permissionLabelOff, "target": map[string]any{"option_id": "off"}}) &&
					reflect.DeepEqual(snap["permission_options"], []map[string]any{permOn, permOff})
			},
		},
		{
			name: "plan.set 打开计划模式：quick-spec", action: actionPlanSet, target: map[string]any{"enabled": true},
			method: kiro.MethodSessionSetMode, params: map[string]any{"modeId": modeIDQuickSpec},
			check: func(snap map[string]any) bool {
				enabled, hasPlan, next, hasAction := controlTestPlan(snap)
				return hasPlan && enabled && hasAction && !next
			},
		},
		{
			name:   "plan.set 打开计划模式：未公布 quick-spec 时为 spec",
			setup:  func(sc *fakeacp.Scenario) { sc.Catalog.Modes = []fakeacp.ModeSpec{{ID: modeIDVibe}, {ID: modeIDSpec}} },
			action: actionPlanSet, target: map[string]any{"enabled": true},
			method: kiro.MethodSessionSetMode, params: map[string]any{"modeId": modeIDSpec},
			check: func(snap map[string]any) bool {
				enabled, hasPlan, next, hasAction := controlTestPlan(snap)
				return hasPlan && enabled && hasAction && !next
			},
		},
		{
			name:   "plan.set 关闭计划模式：vibe",
			setup:  func(sc *fakeacp.Scenario) { sc.Sessions[0].Mode = modeIDQuickSpec },
			action: actionPlanSet, target: map[string]any{"enabled": false},
			method: kiro.MethodSessionSetMode, params: map[string]any{"modeId": modeIDVibe},
			check: func(snap map[string]any) bool {
				enabled, hasPlan, next, hasAction := controlTestPlan(snap)
				return hasPlan && !enabled && hasAction && next
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sc := harnessSessionScenario(id)
			if c.setup != nil {
				c.setup(sc)
			}
			h := harnessNew(t, sc)
			sub := h.subscribe(h.native(id))
			mark := h.mark()
			start := time.Now()

			res, err := controlTestControl(h, id, c.action, c.target, "")
			if err != nil {
				t.Fatalf("%s 失败：%v", c.action, err)
			}
			if !res.OK || !res.DetailsConfirmed || res.Action != c.action || res.ThreadID != id {
				t.Errorf("%s 应返回 OK、details_confirmed 为 true、Action 与 ThreadID 为请求的值，实际为 %+v", c.action, res)
			}
			if !c.check(res.Details) {
				t.Errorf("%s 返回的详情不是新值：%#v", c.action, res.Details)
			}

			switches := controlTestRequests(h.requestsSince(mark), controlTestSwitchMethods...)
			if len(switches) != 1 || switches[0].Method != c.method {
				t.Fatalf("%s 应调用一次 %s，实际收到 %d 个切换请求：%v", c.action, c.method, len(switches), switches)
			}
			params := controlTestParams(t, switches[0])
			if params["sessionId"] != id {
				t.Errorf("%s 的 sessionId = %v，应为 %s", c.method, params["sessionId"], id)
			}
			for key, want := range c.params {
				if params[key] != want {
					t.Errorf("%s 的 %s = %v，应为 %v（全部参数 %v）", c.method, key, params[key], want, params)
				}
			}
			controlTestLoadedAndClosed(t, h, id, mark)

			sub.waitFor("detail_snapshot 已是新值的 session.info", func(e pluginbridge.PluginEvent) bool {
				snap, _ := e.Payload[payloadDetailSnapshot].(map[string]any)
				return e.Type == eventSessionInfo && e.Status == statusIdle && snap != nil && c.check(snap)
			})
			if elapsed := time.Since(start); elapsed > controlTestEventWait {
				t.Errorf("订阅在 %v 之后才收到新值的 session.info，应在 %v 之内", elapsed, controlTestEventWait)
			}
			for _, e := range sub.snapshot() {
				if e.Type == eventSessionUpdated {
					t.Errorf("没有插件 Turn 时切换只应推送 session.info，实际收到 session.updated：%q", e.Summary)
				}
			}
			if snap := controlTestDetail(t, h, id); !c.check(snap) {
				t.Errorf("%s 之后 readDetail 不是新值：%#v", c.action, snap)
			}
		})
	}
}

// 覆盖：需求 18.3（Kiro 按会话当前模型公布 effortLevel，切换模型后详情以该会话最新公布的 configOptions 为准：换到不支持
// 推理强度的模型时 current_reasoning 显式清空为 null、reasoning_options 清空为空列表（目录已知，设计决定 D14：Hub 合并缓存
// 时据此清除旧值），actions 不含 reasoning.switch，之后的 reasoning.switch 返回 control_target_stale: 且不调用 Kiro CLI；
// 换回支持推理强度的模型时再次提供，当前值取 Kiro 报告的值）、需求 18.9、18.10
func TestControlSessionModelSwitchRefreshesReasoning(t *testing.T) {
	const id = controlTestSession
	sc := harnessSessionScenario(id)
	sc.Catalog.Models = []fakeacp.ModelSpec{
		{Value: "auto", Name: "auto"},
		{Value: "claude-sonnet-4.5", Name: "Claude Sonnet 4.5", EffortLevels: []string{"low", "medium", "high"}, DefaultEffortLevel: "medium"},
	}
	sc.Sessions[0].Model, sc.Sessions[0].EffortLevel = "claude-sonnet-4.5", "high"
	h := harnessNew(t, sc)
	controlTestLoadCatalog(t, h, id)
	if snap := controlTestDetail(t, h, id); controlTestCurrent(snap, "current_reasoning") != "high" ||
		!slices.Contains(detailTestActionIDs(snap), actionReasoningSwitch) {
		t.Fatalf("测试前提：会话的当前模型支持推理强度，详情应有 current_reasoning 为 high 与 reasoning.switch，实际为 %#v", snap)
	}

	// 换到不支持推理强度的 auto：Kiro 推送的完整 configOptions 不再有 effortLevel。
	res, err := controlTestControl(h, id, actionModelSwitch, controlTestOption("auto"), "")
	if err != nil {
		t.Fatalf("model.switch 到 auto 失败：%v", err)
	}
	if !res.OK || !res.DetailsConfirmed || controlTestCurrent(res.Details, "current_model") != "auto" {
		t.Fatalf("model.switch 应返回 OK、details_confirmed 为 true 与 current_model 为 auto 的详情，实际为 %+v", res)
	}
	for name, snap := range map[string]map[string]any{"切换结果": res.Details, "readDetail": controlTestDetail(t, h, id)} {
		detailTestNoKeys(t, snap, "current_reasoning", "reasoning_options")
		if ids := detailTestActionIDs(snap); slices.Contains(ids, actionReasoningSwitch) {
			t.Errorf("%s：换到不支持推理强度的模型后 actions 不应含 reasoning.switch，实际为 %v", name, ids)
		}
	}
	mark := h.mark()
	if _, err := controlTestControl(h, id, actionReasoningSwitch, controlTestOption("high"), ""); !isStaleTarget(err) {
		t.Errorf("没有推理强度配置项时 reasoning.switch 应返回以 control_target_stale: 开头的错误，实际为 %v", err)
	}
	if reqs := h.requestsSince(mark); len(reqs) != 0 {
		t.Errorf("reasoning.switch 的目标过期时不应调用 Kiro CLI，Fake 收到了 %s", reqs[0].Method)
	}

	// 换回 claude-sonnet-4.5：configOptions 再次有 effortLevel，当前值取 Kiro 报告的值（Fake 换模型时取该模型的默认值）。
	res, err = controlTestControl(h, id, actionModelSwitch, controlTestOption("claude-sonnet-4.5"), "")
	if err != nil {
		t.Fatalf("model.switch 到 claude-sonnet-4.5 失败：%v", err)
	}
	info, _ := h.world.Session(id)
	for name, snap := range map[string]map[string]any{"切换结果": res.Details, "readDetail": controlTestDetail(t, h, id)} {
		if got := draftTestIDs(snap, "reasoning_options"); !slices.Equal(got, []string{"low", "medium", "high"}) {
			t.Errorf("%s：换回支持推理强度的模型后 reasoning_options 应为 low、medium、high，实际为 %v", name, got)
		}
		if got := controlTestCurrent(snap, "current_reasoning"); got == "" || got != info.EffortLevel {
			t.Errorf("%s：current_reasoning 应为 Kiro 报告的 %q，实际为 %q", name, info.EffortLevel, got)
		}
		if ids := detailTestActionIDs(snap); !slices.Contains(ids, actionReasoningSwitch) {
			t.Errorf("%s：换回支持推理强度的模型后 actions 应含 reasoning.switch，实际为 %v", name, ids)
		}
	}
	h.waitReleased(id)
}

// 覆盖：需求 18.10（切换目标不在该会话公布的选项中时返回以 control_target_stale: 开头的错误，且不调用 Kiro CLI：模型、权限
// 不在选项中，没有推理强度配置项，plan.set 映射出的 Spec 或 Vibe 模式未公布，或请求没有给出目标）
func TestControlSessionSwitchStaleTargetNoRequests(t *testing.T) {
	const id = controlTestSession
	type request struct {
		action string
		target any
	}
	cases := []struct {
		name  string
		modes []fakeacp.ModeSpec
		stale []request
	}{
		{"模式目录没有 Spec", []fakeacp.ModeSpec{{ID: modeIDVibe}, {ID: "plan"}}, []request{
			{actionModelSwitch, controlTestOption("gpt-9")},
			{actionReasoningSwitch, controlTestOption("high")},
			{actionPermissionSwitch, controlTestOption("maybe")},
			{actionPlanSet, map[string]any{"enabled": true}},
		}},
		{"模式目录没有 Vibe", []fakeacp.ModeSpec{{ID: modeIDSpec}, {ID: modeIDQuickSpec}}, []request{
			{actionPlanSet, map[string]any{"enabled": false}},
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sc := harnessSessionScenario(id)
			sc.Catalog.Modes = c.modes
			h := harnessNew(t, sc)
			controlTestLoadCatalog(t, h, id)
			for _, r := range c.stale {
				mark := h.mark()
				_, err := controlTestControl(h, id, r.action, r.target, "")
				if !isStaleTarget(err) {
					t.Errorf("%s（目标 %v）应返回以 control_target_stale: 开头的错误，实际为 %v", r.action, r.target, err)
				}
				if reqs := h.requestsSince(mark); len(reqs) != 0 {
					t.Errorf("%s 的目标过期时不应调用 Kiro CLI，Fake 收到了 %s", r.action, reqs[0].Method)
				}
			}
		})
	}

	t.Run("没有给出目标", func(t *testing.T) {
		h := harnessNew(t, harnessSessionScenario(id))
		for _, r := range []request{
			{actionModelSwitch, nil},
			{actionPermissionSwitch, map[string]any{"option_id": "   "}},
			{actionPlanSet, nil},
			{actionPlanSet, map[string]any{"enabled": "true"}},
		} {
			mark := h.mark()
			_, err := controlTestControl(h, id, r.action, r.target, "")
			if !isStaleTarget(err) {
				t.Errorf("%s（目标 %v）应返回以 control_target_stale: 开头的错误，实际为 %v", r.action, r.target, err)
			}
			if reqs := h.requestsSince(mark); len(reqs) != 0 {
				t.Errorf("%s 没有给出目标时不应调用 Kiro CLI，Fake 收到了 %s", r.action, reqs[0].Method)
			}
		}
	})
}

// 覆盖：需求 18.10、9.7（插件还没有该会话的目录时先加载，按加载得到的目录复核：目标不在其中时返回
// control_target_stale:，不发切换请求，会话随即关闭）
func TestControlSessionSwitchStaleAfterLoad(t *testing.T) {
	const id = controlTestSession
	h := harnessNew(t, harnessSessionScenario(id))
	if _, ok := h.sm.Catalog(id); ok {
		t.Fatal("测试前提：插件还没有该会话的目录")
	}
	mark := h.mark()
	_, err := controlTestControl(h, id, actionModelSwitch, controlTestOption("gpt-9"), "")
	if !isStaleTarget(err) {
		t.Fatalf("目标不在加载得到的目录中时应返回以 control_target_stale: 开头的错误，实际为 %v", err)
	}
	if n := len(controlTestRequests(h.requestsSince(mark), controlTestSwitchMethods...)); n != 0 {
		t.Errorf("目标过期时不应发出切换请求，实际 %d 个", n)
	}
	controlTestLoadedAndClosed(t, h, id, mark)
}

// 覆盖：需求 18.11（Kiro CLI 拒绝切换时返回由中文说明与脱敏后的原始错误组成的错误，Detail_Snapshot 保持切换前的值）、
// 需求 20.4（错误消息中的用户主目录替换为 ~）、需求 9.4（切换返回 SessionHeldElsewhereError 时返回 code 为 session_in_use 的
// 错误，消息不含 pid）、需求 9.7（失败之后会话同样立即关闭）
func TestControlSessionSwitchRejected(t *testing.T) {
	const id = controlTestSession
	cases := []struct {
		name  string
		fault fakeacp.ErrorSpec
		check func(t *testing.T, err error)
	}{
		{
			name:  "其他错误",
			fault: fakeacp.ErrorSpec{Code: -32603, Message: `无法写入 C:\Users\tester\.kiro\settings.json`},
			check: func(t *testing.T, err error) {
				msg := err.Error()
				if !strings.HasPrefix(msg, "切换模型失败：") || !strings.Contains(msg, "无法写入") || !strings.Contains(msg, "settings.json") {
					t.Errorf("错误应由中文说明与 Kiro CLI 的原始错误组成，实际为 %q", msg)
				}
				if strings.Contains(msg, "tester") || !strings.Contains(msg, "~") {
					t.Errorf("错误消息中的用户主目录应替换为 ~，实际为 %q", msg)
				}
				if code := bridgeserver.CodeOf(err); code != bridgeserver.CodeAdapterError {
					t.Errorf("error.code = %s，应为 %s", code, bridgeserver.CodeAdapterError)
				}
			},
		},
		{
			name:  "会话被其他客户端占用",
			fault: fakeacp.ErrorSpec{Preset: fakeacp.PresetHeldElsewhere, Holder: "Kiro IDE", PID: 4242},
			check: func(t *testing.T, err error) {
				if code := bridgeserver.CodeOf(err); code != bridgeserver.CodeSessionInUse {
					t.Errorf("error.code = %s，应为 %s", code, bridgeserver.CodeSessionInUse)
				}
				want := (&kiro.SessionHeldElsewhereError{Holder: "Kiro IDE"}).Error()
				if err.Error() != want || strings.Contains(err.Error(), "4242") {
					t.Errorf("错误消息应为 %q 且不含 pid，实际为 %q", want, err.Error())
				}
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sc := harnessSessionScenario(id)
			fault := c.fault
			sc.Faults = []fakeacp.Fault{{Method: kiro.MethodSessionSetConfigOption, Error: &fault}}
			h := harnessNew(t, sc)
			controlTestLoadCatalog(t, h, id)
			before := controlTestCurrent(controlTestDetail(t, h, id), "current_model")
			if before != "auto" {
				t.Fatalf("测试前提：当前模型为 auto，实际为 %q", before)
			}

			mark := h.mark()
			res, err := controlTestControl(h, id, actionModelSwitch, controlTestOption("claude-sonnet-4.5"), "")
			if err == nil || res.OK {
				t.Fatalf("Kiro CLI 拒绝切换时应返回错误，实际 res=%+v err=%v", res, err)
			}
			c.check(t, err)
			if n := len(controlTestRequests(h.requestsSince(mark), kiro.MethodSessionSetConfigOption)); n != 1 {
				t.Errorf("应向 Kiro CLI 发出一次 session/set_config_option，实际 %d 次", n)
			}
			if after := controlTestCurrent(controlTestDetail(t, h, id), "current_model"); after != before {
				t.Errorf("切换被拒后详情应保持切换前的模型 %s，实际为 %s", before, after)
			}
			if info, _ := h.world.Session(id); info.Model != before {
				t.Errorf("Fake 中会话的模型不应改变，实际为 %s", info.Model)
			}
			controlTestLoadedAndClosed(t, h, id, mark)
		})
	}
}

// 覆盖：需求 9.7、9.8（会话有插件发起的 Active_Turn 时切换直接在已打开的会话上执行：不重复加载，切换之后不关闭，Turn 结束后
// 才关闭）、需求 18.9、18.17（切换成功并返回刷新后的详情，运行状态仍为 running）、需求 13.4（订阅收到运行中的
// session.updated，detail_snapshot 已是新值；设计决定 D13：Turn 进行中的刷新事件保持 session.updated、带 run_id，并带截至
// 此刻的回复 text，Hub 的转发路径不会用 summary 覆盖流式回复）
func TestControlSessionSwitchDuringActiveTurn(t *testing.T) {
	const id = controlTestSession
	h := harnessNew(t, controlTestRunningScenario())
	sub := h.subscribe(h.native(id))
	turn := h.prompt(id, "开始一个长任务")
	h.eventually("Turn 被受理", turn.IsAcked)
	sub.waitFor("回复片段的进度事件", func(e pluginbridge.PluginEvent) bool { return e.Payload[payloadText] == "处理中" })

	mark := h.mark()
	res, err := controlTestControl(h, id, actionPermissionSwitch, controlTestOption("off"), "")
	if err != nil {
		t.Fatalf("permission.switch 失败：%v", err)
	}
	if !res.OK || !res.DetailsConfirmed || controlTestCurrent(res.Details, "current_permission") != "off" || res.Details["status"] != statusRunning {
		t.Errorf("运行中的切换应成功并返回运行中、权限为 off 的详情，实际为 %+v", res)
	}
	reqs := h.requestsSince(mark)
	if n := len(controlTestRequests(reqs, kiro.MethodSessionSetConfigOption)); n != 1 {
		t.Errorf("应调用一次 session/set_config_option，实际 %d 次", n)
	}
	if extra := controlTestRequests(reqs, kiro.MethodSessionLoad, kiro.MethodSessionClose); len(extra) != 0 {
		t.Errorf("会话已打开时切换不应加载或关闭会话，Fake 收到了 %s", extra[0].Method)
	}
	if !h.sm.IsOpen(id) || h.sm.Usage(id) != 1 {
		t.Errorf("切换之后会话应仍为 Turn 打开、计数为 1，实际 open=%v usage=%d", h.sm.IsOpen(id), h.sm.Usage(id))
	}
	ev := sub.waitFor("运行中、权限为 off 的 session.updated", func(e pluginbridge.PluginEvent) bool {
		snap, _ := e.Payload[payloadDetailSnapshot].(map[string]any)
		return e.Type == eventSessionUpdated && e.Status == statusRunning && e.Payload[payloadRunID] == turn.RunID() &&
			controlTestCurrent(snap, "current_permission") == "off"
	})
	if ev.Payload[payloadText] != "处理中" {
		t.Errorf("Turn 进行中的刷新事件应带截至此刻的回复 text，实际为 %v", ev.Payload[payloadText])
	}

	h.world.OpenGate(controlTestGate)
	h.waitTurn(turn)
	h.waitReleased(id)
}
