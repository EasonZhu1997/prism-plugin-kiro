package adapter

// 本文件以进程内的 Fake ACP 代理测试 adapter.readDetail 与 detailSnapshot（任务 26.1）：基本字段、按会话的 Option_Catalog
// 给出或省略控件、审批与运行状态、只列 Kiro 已公布方法的动作，以及 readDetail 只读内存（不启动 Kiro CLI、不发 ACP 请求、
// 在 Hub 的 3 秒等待之内返回）。每次读取都经 detailTestCheckHub（detail_controls_test.go）确认 Hub 规整时不丢字段。测试
// 辅助以 detailTest 开头。

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

// detailTestHubWait 是 Hub 没有缓存详情时等待 readDetail 的时长（Hub 0.1.24 的 query_remote.go）。
const detailTestHubWait = 3 * time.Second

// detailTestCatalogKeys 是只有会话有 Option_Catalog 时才可能出现的键。
var detailTestCatalogKeys = []string{"current_model", "model_options", "current_reasoning", "reasoning_options",
	"current_permission", "permission_options", "plan_mode"}

// detailTestRead 调用 ReadDetail，断言它没有向 Kiro CLI 发请求、在 Hub 的 3 秒等待之内返回，且 Hub 规整时不丢字段；
// 返回详情。
func detailTestRead(t *testing.T, h *harness, session pluginbridge.NativeSession) map[string]any {
	t.Helper()
	mark := h.mark()
	start := time.Now()
	snap, err := h.a.ReadDetail(h.reqCtx(), session)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("ReadDetail 失败：%v", err)
	}
	if elapsed >= detailTestHubWait {
		t.Errorf("ReadDetail 用了 %v，Hub 只等 %v", elapsed, detailTestHubWait)
	}
	if reqs := h.requestsSince(mark); len(reqs) > 0 {
		t.Errorf("ReadDetail 不应向 Kiro CLI 发请求，Fake 收到了 %s", reqs[0].Method)
	}
	detailTestCheckHub(t, snap)
	return snap
}

// detailTestBasic 断言详情含需求 18.1 列出的基本字段，plugin_id、conversation_id、status 与 primary_action 为期望值，
// run 的 status 与 primary_action 与之一致；返回 run。
func detailTestBasic(t *testing.T, snap map[string]any, sessionID, status, primary string) map[string]any {
	t.Helper()
	for _, key := range []string{"plugin_id", "conversation_id", "title", "cwd", "status", "primary_action", "actions", "run", "approval", "updated_at"} {
		if _, ok := snap[key]; !ok {
			t.Errorf("Detail_Snapshot 缺少 %s：%#v", key, snap)
		}
	}
	if snap["plugin_id"] != PluginID || snap["conversation_id"] != sessionID || snap["status"] != status || snap["primary_action"] != primary {
		t.Errorf("基本字段不正确：plugin_id=%v conversation_id=%v status=%v primary_action=%v，应为 %s、%s、%s、%s",
			snap["plugin_id"], snap["conversation_id"], snap["status"], snap["primary_action"], PluginID, sessionID, status, primary)
	}
	if _, ok := snap["actions"].([]map[string]any); !ok {
		t.Errorf("actions 应为列表，实际为 %#v", snap["actions"])
	}
	run, ok := snap["run"].(map[string]any)
	if !ok {
		t.Fatalf("run 应为对象，实际为 %#v", snap["run"])
	}
	if run["status"] != status || run["primary_action"] != primary {
		t.Errorf("run 的 status 与 primary_action 应为 %s、%s，实际为 %#v", status, primary, run)
	}
	return run
}

// detailTestLoad 以一个使用计数加载会话并立即释放（会话随即关闭），让 SessionManager 得到该会话的 Option_Catalog。
func detailTestLoad(t *testing.T, h *harness, sessionID string) {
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

// detailTestActionIDs 返回详情中 actions 的 id。
func detailTestActionIDs(snap map[string]any) []string {
	list, _ := snap["actions"].([]map[string]any)
	return detailTestIDs(list)
}

// detailTestAction 返回详情中 id 为 id 的动作；没有时返回 nil。
func detailTestAction(snap map[string]any, id string) map[string]any {
	list, _ := snap["actions"].([]map[string]any)
	for _, a := range list {
		if a["id"] == id {
			return a
		}
	}
	return nil
}

// detailTestNoKeys 断言详情中没有 keys。
func detailTestNoKeys(t *testing.T, snap map[string]any, keys ...string) {
	t.Helper()
	for _, key := range keys {
		if v, ok := snap[key]; ok {
			t.Errorf("Detail_Snapshot 不应含 %s，实际为 %#v", key, v)
		}
	}
}

// 覆盖：需求 18.1（插件对会话一无所知时也返回含 plugin_id、conversation_id、title、cwd、status、primary_action、actions
// 与 run 的 Detail_Snapshot，不报错；会话记录没有工作目录时取 Hub 传入的 Cwd）、需求 18.2（没有 Kiro 报告的当前值时省略
// 全部控件）、需求 18.5（Kiro CLI 未启动时没有已公布的方法，不列 rename 与 delete）；readDetail 不启动 Kiro CLI、不发
// ACP 请求、3 秒内返回
func TestDetailReadUnknownSession(t *testing.T) {
	t.Run("Kiro CLI 未启动", func(t *testing.T) {
		const id = "sess_detail_unknown"
		h := harnessNew(t, nil, harnessNotStarted())
		snap := detailTestRead(t, h, pluginbridge.NativeSession{PluginID: PluginID, NativeSessionID: id, Cwd: "/workspace/from-hub"})
		run := detailTestBasic(t, snap, id, statusIdle, detailPrimarySend)
		if snap["title"] != "" || snap["cwd"] != "/workspace/from-hub" || snap["approval"] != nil {
			t.Errorf("title 应为空、cwd 取 Hub 传入的值、approval 为 null，实际为 %q、%q、%#v", snap["title"], snap["cwd"], snap["approval"])
		}
		if ids := detailTestActionIDs(snap); len(ids) != 0 {
			t.Errorf("Kiro CLI 未启动时不应列出动作，实际为 %v", ids)
		}
		want := map[string]any{"status": statusIdle, "active": false, "interruptible": false, "approval_blocked": false,
			"can_queue": false, "primary_action": detailPrimarySend}
		if !reflect.DeepEqual(run, want) {
			t.Errorf("run = %#v，应为 %#v", run, want)
		}
		detailTestNoKeys(t, snap, detailTestCatalogKeys...)
		if n := len(h.world.Processes()); n != 0 {
			t.Errorf("readDetail 不应启动 Kiro CLI，Fake 启动了 %d 个实例", n)
		}
	})

	t.Run("Kiro CLI 已启动，会话从未加载", func(t *testing.T) {
		const id = "sess_detail_idle"
		h := harnessNew(t, harnessSessionScenario(id))
		snap := detailTestRead(t, h, h.native(id))
		detailTestBasic(t, snap, id, statusIdle, detailPrimarySend)
		if ids := detailTestActionIDs(snap); !slices.Equal(ids, []string{actionRename, actionDelete}) {
			t.Errorf("没有目录时只应列出已公布方法的 rename 与 delete，实际为 %v", ids)
		}
		detailTestNoKeys(t, snap, detailTestCatalogKeys...)
		if n := h.log().Count(kiro.MethodSessionLoad); n != 0 {
			t.Errorf("readDetail 不应加载会话，Fake 收到了 %d 次 session/load", n)
		}
	})

	t.Run("会话 ID 为空", func(t *testing.T) {
		h := harnessNew(t, nil, harnessNotStarted())
		if _, err := h.a.ReadDetail(h.reqCtx(), pluginbridge.NativeSession{PluginID: PluginID}); err == nil || !strings.Contains(err.Error(), "参数错误") {
			t.Errorf("会话 ID 为空时应返回参数错误，实际为 %v", err)
		}
	})
}

// 覆盖：需求 18.1、18.2（加载过的会话给出 Kiro CLI 报告的当前模型、权限与模式）、需求 18.3（model_options 取自
// Option_Catalog；Kiro CLI 3.7.0 没有 effortLevel，省略推理强度的当前值、选项与 reasoning.switch）、需求 18.4（当前为 vibe
// 时 plan_mode.enabled 为 false，plan.set 切到 Spec）、需求 18.5（actions 只列能执行且方法已公布的动作）、需求 18.15
// （权限选项来自 autopilot 配置项，默认 on）；会话关闭后目录仍保留，readDetail 只读内存
func TestDetailReadCatalogAfterLoad(t *testing.T) {
	const id = "sess_detail_catalog"
	h := harnessNew(t, harnessSessionScenario(id))
	detailTestLoad(t, h, id)
	snap := detailTestRead(t, h, h.native(id))
	detailTestBasic(t, snap, id, statusIdle, detailPrimarySend)
	if snap["cwd"] != h.cwdOf(id) {
		t.Errorf("cwd = %v，应为 %s", snap["cwd"], h.cwdOf(id))
	}
	models, _ := snap["model_options"].([]map[string]any)
	wantModels := []string{"auto", "claude-sonnet-4.5", "claude-haiku-4.5", "deepseek-3.2", "minimax-m2.5", "minimax-m2.1", "glm-5", "qwen3-coder-next"}
	if ids := detailTestIDs(models); !slices.Equal(ids, wantModels) {
		t.Errorf("model_options = %v，应为 %v", ids, wantModels)
	}
	for key, want := range map[string]any{
		"current_model": detailTestChoice("auto", "auto", false),
		"permission_options": []map[string]any{
			detailTestChoice("on", permissionLabelOn, true), detailTestChoice("off", permissionLabelOff, true),
		},
		"current_permission": detailTestChoice("on", permissionLabelOn, false),
		"plan_mode":          map[string]any{"enabled": false, "available": true, "actions": []map[string]any{detailTestPlanAction(true)}},
	} {
		if !reflect.DeepEqual(snap[key], want) {
			t.Errorf("%s = %#v，应为 %#v", key, snap[key], want)
		}
	}
	detailTestNoKeys(t, snap, "current_reasoning", "reasoning_options")
	if ids := detailTestActionIDs(snap); !slices.Equal(ids, []string{actionModelSwitch, actionPermissionSwitch, actionRename, actionDelete}) {
		t.Errorf("actions = %v，应为 model.switch、permission.switch、rename、delete", ids)
	}
	if open := h.sm.OpenSessions(); len(open) != 0 {
		t.Errorf("readDetail 不应打开会话，仍打开的会话：%v", open)
	}
}

// 覆盖：需求 18.3（有 effortLevel 配置项时给出 current_reasoning、reasoning_options 与 reasoning.switch）、需求 18.16（没有
// Autopilot_Setting 时省略 current_permission、permission_options 与 permission.switch）、需求 18.13（模式目录既无 spec
// 也无 quick-spec 时省略 plan_mode）
func TestDetailReadEffortAndOmissions(t *testing.T) {
	const id = "sess_detail_effort"
	sc := &fakeacp.Scenario{
		Catalog: fakeacp.CatalogSpec{
			EffortLevel: true,
			NoAutopilot: true,
			Modes:       []fakeacp.ModeSpec{{ID: "vibe", Name: "Default"}, {ID: "plan", Name: "Plan"}},
		},
		Sessions: []fakeacp.SessionSpec{{SessionID: id, Cwd: "/workspace/detail-effort", Title: "推理强度",
			Model: "claude-sonnet-4.5", EffortLevel: "high"}},
	}
	h := harnessNew(t, sc)
	detailTestLoad(t, h, id)
	snap := detailTestRead(t, h, h.native(id))
	detailTestBasic(t, snap, id, statusIdle, detailPrimarySend)
	for key, want := range map[string]any{
		"current_model": detailTestChoice("claude-sonnet-4.5", "claude-sonnet-4.5", false),
		"reasoning_options": []map[string]any{
			detailTestChoice("low", "Low", true), detailTestChoice("medium", "Medium", true), detailTestChoice("high", "High", true),
		},
		"current_reasoning": detailTestChoice("high", "High", false),
	} {
		if !reflect.DeepEqual(snap[key], want) {
			t.Errorf("%s = %#v，应为 %#v", key, snap[key], want)
		}
	}
	detailTestNoKeys(t, snap, "current_permission", "permission_options", "plan_mode")
	if ids := detailTestActionIDs(snap); !slices.Equal(ids, []string{actionModelSwitch, actionReasoningSwitch, actionRename, actionDelete}) {
		t.Errorf("actions = %v，应为 model.switch、reasoning.switch、rename、delete", ids)
	}
}

// 覆盖：需求 18.4（模式目录同时来自 modes 与 category 为 mode 的配置项，不写死模式列表：只出现在其中一处时也给出 plan_mode，
// 当前为 spec 时 enabled 为 true，plan.set 切回 Vibe）
func TestDetailReadPlanModeSources(t *testing.T) {
	for _, c := range []struct {
		name    string
		catalog fakeacp.CatalogSpec
	}{
		{"只有 modes", fakeacp.CatalogSpec{NoModeConfigOption: true}},
		{"只有 mode 配置项", fakeacp.CatalogSpec{NoModes: true}},
	} {
		t.Run(c.name, func(t *testing.T) {
			const id = "sess_detail_modes"
			sc := &fakeacp.Scenario{Catalog: c.catalog, Sessions: []fakeacp.SessionSpec{{SessionID: id, Cwd: "/workspace/detail-modes", Mode: "spec"}}}
			h := harnessNew(t, sc)
			detailTestLoad(t, h, id)
			snap := detailTestRead(t, h, h.native(id))
			want := map[string]any{"enabled": true, "available": true, "actions": []map[string]any{detailTestPlanAction(false)}}
			if !reflect.DeepEqual(snap["plan_mode"], want) {
				t.Errorf("plan_mode = %#v，应为 %#v", snap["plan_mode"], want)
			}
		})
	}
}

// 覆盖：需求 16.3（审批待处理期间 Detail_Snapshot 展示该审批，运行状态为 waiting_approval）、需求 16.2（审批动作只来自
// Permission_Option：id 为 optionId，label 为 name）、需求 16.9（审批离开待处理列表后从 Detail_Snapshot 中移除）、需求 18.15
// （Supervised 会话的 current_permission 为 off）
func TestDetailReadWaitingApproval(t *testing.T) {
	const id = "sess_detail_approval"
	sc := harnessSessionScenario(id)
	sc.Sessions[0].Autopilot = "off"
	sc.Prompt.Default = &fakeacp.TurnSpec{Steps: []fakeacp.Step{{Type: fakeacp.StepTool, Title: "写入测试文件", Command: "echo hello > detail.txt"}}}
	h := harnessNew(t, sc)
	turn := h.prompt(id, "请执行一条命令")
	var ap kiro.Approval
	h.eventually("审批进入待处理", func() bool {
		list := h.sm.PendingApprovals(id)
		if len(list) == 0 {
			return false
		}
		ap = list[0]
		return true
	})

	snap := detailTestRead(t, h, h.native(id))
	run := detailTestBasic(t, snap, id, statusWaitingApproval, detailPrimaryApproval)
	want := map[string]any{
		"active":              true,
		"approval_request_id": ap.RequestID,
		"title":               "写入测试文件",
		"description":         "echo hello > detail.txt",
		"created_at":          ap.ReceivedAt.UnixMilli(),
		"actions": []map[string]any{
			{"id": "accept", "label": "Allow", "available": true, "style": "primary"},
			{"id": "always-accept", "label": "Always allow", "available": true},
			{"id": "reject", "label": "Deny", "available": true, "style": "danger"},
			{"id": "always-reject", "label": "Always deny", "available": true, "style": "danger"},
		},
	}
	if !reflect.DeepEqual(snap["approval"], want) {
		t.Errorf("approval = %#v\n应为 %#v", snap["approval"], want)
	}
	if run["approval_blocked"] != true || run["approval_request_id"] != ap.RequestID || run["interruptible"] != true || run["active"] != true {
		t.Errorf("等待审批时 run 应标明审批阻塞且可中断，实际为 %#v", run)
	}
	if !reflect.DeepEqual(snap["current_permission"], detailTestChoice("off", permissionLabelOff, false)) {
		t.Errorf("Supervised 会话的 current_permission = %#v", snap["current_permission"])
	}

	if err := h.sm.ResolveApproval(h.reqCtx(), ap.RequestID, "accept"); err != nil {
		t.Fatalf("回复审批失败：%v", err)
	}
	if rec := h.waitTurn(turn); rec.Status != kiro.TurnCompleted {
		t.Fatalf("回复审批后 Turn 应以 completed 结束，实际为 %s", rec.Status)
	}
	snap = detailTestRead(t, h, h.native(id))
	run = detailTestBasic(t, snap, id, statusIdle, detailPrimarySend)
	if snap["approval"] != nil || run["approval_blocked"] != false {
		t.Errorf("审批处理之后应从详情中移除，实际 approval=%#v、run=%#v", snap["approval"], run)
	}
	if _, ok := run["approval_request_id"]; ok {
		t.Errorf("没有待处理审批时 run 不应带 approval_request_id：%#v", run)
	}
}

// 覆盖：需求 18.1（有插件发起的 Active_Turn 时运行状态为 running，primary_action 为 interrupt，可以中断）、需求 18.5 与
// 19.4（有 Active_Turn 时 delete 会返回 session_busy，动作标为不可用；Turn 结束后恢复）、需求 10.7（公布 _session/steer 时
// 运行中可以排队，can_queue 为 true；3.7.0 不公布）
func TestDetailReadRunning(t *testing.T) {
	for _, steer := range []bool{false, true} {
		t.Run(fmt.Sprintf("steer=%v", steer), func(t *testing.T) {
			const id = "sess_detail_running"
			sc := harnessSessionScenario(id)
			sc.Initialize.Steer = steer
			sc.Prompt.Default = &fakeacp.TurnSpec{Steps: []fakeacp.Step{
				{Type: fakeacp.StepMessage, Text: "处理中"},
				{Type: fakeacp.StepGate, Name: "detail-running"},
			}}
			h := harnessNew(t, sc)
			turn := h.prompt(id, "开始一个长任务")

			snap := detailTestRead(t, h, h.native(id))
			run := detailTestBasic(t, snap, id, statusRunning, detailPrimaryInterrupt)
			if run["active"] != true || run["interruptible"] != true || run["approval_blocked"] != false || run["can_queue"] != steer {
				t.Errorf("运行中的 run 不正确（steer=%v）：%#v", steer, run)
			}
			if run["started_at"] != turn.StartedAt().UnixMilli() {
				t.Errorf("run.started_at = %v，应为 Turn 的开始时间 %d", run["started_at"], turn.StartedAt().UnixMilli())
			}
			if snap["approval"] != nil {
				t.Errorf("没有待处理审批时 approval 应为 null：%#v", snap["approval"])
			}
			if ids := detailTestActionIDs(snap); !slices.Equal(ids, []string{actionModelSwitch, actionPermissionSwitch, actionRename, actionDelete}) {
				t.Errorf("actions = %v，应为 model.switch、permission.switch、rename、delete", ids)
			}
			if del := detailTestAction(snap, actionDelete); del["available"] != false {
				t.Errorf("有 Active_Turn 时 delete 应不可用：%#v", del)
			}
			if ren := detailTestAction(snap, actionRename); ren["available"] != true {
				t.Errorf("rename 不需要加载会话，运行中也可用：%#v", ren)
			}

			h.world.OpenGate("detail-running")
			h.waitTurn(turn)
			snap = detailTestRead(t, h, h.native(id))
			run = detailTestBasic(t, snap, id, statusIdle, detailPrimarySend)
			if run["active"] != false || run["interruptible"] != false || run["can_queue"] != false {
				t.Errorf("Turn 结束后的 run 不正确：%#v", run)
			}
			if _, ok := run["started_at"]; ok {
				t.Errorf("空闲时 run 不应带 started_at：%#v", run)
			}
			if del := detailTestAction(snap, actionDelete); del["available"] != true {
				t.Errorf("Turn 结束后 delete 应恢复可用：%#v", del)
			}
		})
	}
}

// 覆盖：需求 18.5（actions 只列插件能执行且所需 Kiro 方法已公布的动作：rename 需要 _kiro/session/rename，delete 需要
// session/delete 或 _kiro/session/delete）
func TestDetailReadActionsFollowAdvertisedMethods(t *testing.T) {
	cases := []struct {
		name string
		init fakeacp.InitializeSpec
		want []string
	}{
		{"Kiro CLI 3.7.0：两种删除都公布", fakeacp.InitializeSpec{}, []string{actionRename, actionDelete}},
		{"只公布扩展删除", fakeacp.InitializeSpec{Delete: fakeacp.Bool(false)}, []string{actionRename, actionDelete}},
		{"只公布标准删除", fakeacp.InitializeSpec{RemoveExtensionMethods: []string{kiro.MethodKiroSessionDelete}}, []string{actionRename, actionDelete}},
		{"不公布重命名", fakeacp.InitializeSpec{RemoveExtensionMethods: []string{kiro.MethodKiroSessionRename}}, []string{actionDelete}},
		{"都不公布", fakeacp.InitializeSpec{Delete: fakeacp.Bool(false), ExtensionMethods: []string{}}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			const id = "sess_detail_actions"
			sc := harnessSessionScenario(id)
			sc.Initialize = c.init
			h := harnessNew(t, sc)
			snap := detailTestRead(t, h, h.native(id))
			if ids := detailTestActionIDs(snap); !slices.Equal(ids, c.want) {
				t.Errorf("actions = %v，应为 %v", ids, c.want)
			}
		})
	}
}

// 覆盖：需求 18.1（title 与 cwd 取自最近一次 session/list 的会话记录，readDetail 不为此调用 session/list；记录中的工作目录
// 优先于 Hub 传入的 Cwd）。依赖任务 18.1 的 refreshSessionList 与 cachedSession，它们还是桩时跳过。
func TestDetailReadTitleAndCwd(t *testing.T) {
	const id = "sess_detail_title"
	h := harnessNew(t, harnessSessionScenario(id))
	if _, err := h.a.refreshSessionList(h.reqCtx()); err != nil {
		if harnessIsNotImplemented(err) {
			t.Skip("依赖任务 18.1 的 refreshSessionList 与 cachedSession，尚为桩，跳过")
		}
		t.Fatalf("读取会话列表失败：%v", err)
	}
	if _, ok := h.a.cachedSession(id); !ok {
		t.Skip("依赖任务 18.1 的 cachedSession，尚为桩，跳过")
	}
	for _, cwd := range []string{"", "/workspace/from-hub"} {
		snap := detailTestRead(t, h, pluginbridge.NativeSession{PluginID: PluginID, NativeSessionID: id, Cwd: cwd})
		if snap["title"] != "测试会话 1" || snap["cwd"] != "/workspace/harness-1" {
			t.Errorf("Hub 传入 Cwd %q 时 title、cwd = %q、%q，应为 测试会话 1、/workspace/harness-1", cwd, snap["title"], snap["cwd"])
		}
	}
}
