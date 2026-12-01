package adapter

// 本文件按 Hub 0.1.24 详情缓存的规则合并插件给出的详情，测试设计决定 D14：Detail_Snapshot 不含 conversation_id，Hub 以
// Prism 会话 ID 为缓存键；缓存命中后 Hub 不再调用 readDetail，详情只由事件与切换结果刷新，每份都与缓存合并，插件因此显式清空
// 不再适用的值，终态事件的详情按 Turn 结束之后的状态给出，轮询发现的变化也带详情。detailTestHubStore 模拟 Hub 的缓存
// （internal/bridge/detail_snapshot.go 的 DetailSnapshotStore；合并经 detail_controls_test.go 的 detailTestHubCanonical，对应
// canonicalDetailSnapshot），以及 Hub 依据缓存做的校验（router.go 的 validateGoalPlanControl 与 validateForwardSend）。测试辅助
// 以 detailTest 开头。

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/bridgeserver"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

// detailTestHubStore 模拟 Hub 的 DetailSnapshotStore：PutForRuntime 以 plugin_id 与详情的 conversation_id 为键保存，
// GetForRuntime 按会话 ID 取出副本。值是线编码再解码后的详情。
type detailTestHubStore map[string]map[string]any

// detailTestHubKey 对应 Hub 的 detailSnapshotKey：去掉首尾空白，任一为空时没有键。
func detailTestHubKey(pluginID, conversationID string) string {
	pluginID, conversationID = strings.TrimSpace(pluginID), strings.TrimSpace(conversationID)
	if pluginID == "" || conversationID == "" {
		return ""
	}
	return pluginID + "\x00" + conversationID
}

// put 对应 PutForRuntime：以 snap 的 conversation_id 为键保存副本；键为空时不保存。
func (s detailTestHubStore) put(t *testing.T, snap map[string]any) {
	t.Helper()
	if key := detailTestHubKey(PluginID, detailTestStr(snap["conversation_id"])); key != "" {
		s[key] = detailTestWire(t, snap)
	}
}

// get 对应 GetForRuntime：返回会话 conversationID 的缓存详情的副本。
func (s detailTestHubStore) get(t *testing.T, conversationID string) (map[string]any, bool) {
	t.Helper()
	snap, ok := s[detailTestHubKey(PluginID, conversationID)]
	if !ok {
		return nil, false
	}
	return detailTestWire(t, snap), true
}

// apply 模拟 Hub 收到插件给出的详情 live（readDetail 的返回值、事件中的 detail_snapshot 或 controlSession 的 Details）之后的
// 处理（query_remote.go 的 detailSnapshotEnvelope、live_detail_emit.go 的 buildLiveConversationDetailSnapshot）：base 为按 Prism
// 会话 ID conversationID 取出的缓存（没有时为空），再写入 conversationID 与 plugin_id；与 live（经线编码与解码，即 Hub 从插件
// stdout 读到的内容）按 canonicalDetailSnapshot 合并，再以结果的 conversation_id 为键写回缓存。返回合并结果。
func (s detailTestHubStore) apply(t *testing.T, conversationID string, live map[string]any) map[string]any {
	t.Helper()
	base := map[string]any{}
	if cached, ok := s.get(t, conversationID); ok {
		maps.Copy(base, cached)
	}
	base["conversation_id"], base["plugin_id"] = conversationID, PluginID
	merged := detailTestWire(t, detailTestHubCanonical(base, detailTestWire(t, live)))
	s.put(t, merged)
	return merged
}

// planSet 模拟 router.go 的 validateGoalPlanControl 对 plan.set 的校验：按 Prism 会话 ID 取缓存的详情，plan_mode 中须有可用的
// plan.set，且它声明的 target.enabled 与请求相同。错误文本同 Hub。
func (s detailTestHubStore) planSet(t *testing.T, conversationID string, enabled bool) error {
	t.Helper()
	detail, ok := s.get(t, conversationID)
	if !ok {
		return errors.New("control_target_stale: current plan_mode detail unavailable")
	}
	for _, declared := range detailTestList(detailTestMap(detail["plan_mode"])["actions"]) {
		if detailTestStr(declared["id"]) != actionPlanSet || detailTestHasFalse(declared, "available") {
			continue
		}
		if want, ok := detailTestMap(declared["target"])["enabled"].(bool); !ok || want != enabled {
			return errors.New("control_target_stale: plan target changed")
		}
		return nil
	}
	return errors.New("control_target_stale: plan.set action is no longer available")
}

// forwardSend 模拟 router.go 的 validateForwardSend：缓存的详情有待处理审批（approval.approval_request_id）或 primary_action
// 为 approval 时拒绝新消息；没有缓存时放行。错误文本同 Hub。
func (s detailTestHubStore) forwardSend(t *testing.T, conversationID string) error {
	t.Helper()
	detail, ok := s.get(t, conversationID)
	if !ok {
		return nil
	}
	primary := detailTestFirst(detailTestStr(detail["primary_action"]), detailTestStr(detailTestMap(detail["run"])["primary_action"]))
	if detailTestStr(detailTestMap(detail["approval"])["approval_request_id"]) != "" || primary == detailPrimaryApproval {
		return errors.New("conversation is waiting for approval; resolve approval before sending")
	}
	return nil
}

// detailTestWire 返回 v 经 PluginBridge 线编码（bridgeserver.MarshalWire）后再解码的 JSON 对象，也用来复制详情。
func detailTestWire(t *testing.T, v any) map[string]any {
	t.Helper()
	data, err := bridgeserver.MarshalWire(v)
	if err != nil {
		t.Fatalf("线编码失败：%v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("解码线编码的结果失败：%v", err)
	}
	return out
}

// detailTestEventDetail 返回事件 payload 中的 detail_snapshot；没有时测试失败。
func detailTestEventDetail(t *testing.T, ev pluginbridge.PluginEvent) map[string]any {
	t.Helper()
	snap, ok := ev.Payload[payloadDetailSnapshot].(map[string]any)
	if !ok {
		t.Fatalf("%s 事件应带 detail_snapshot：%#v", ev.Type, ev.Payload)
	}
	return snap
}

// 覆盖：设计决定 D14 与需求 18.1、18.4、18.14（Panel 端到端检查 6b：计划模式开关失败）。Hub 0.1.24 以
// firstNonEmpty(插件详情的 conversation_id, Prism 会话 ID) 作详情缓存的键（canonicalDetailSnapshot 与 PutForRuntime），
// plan.set 的校验按 Prism 会话 ID 读缓存（router.go 的 validateGoalPlanControl）。插件曾把 conversation_id 设为 Kiro
// sessionId，缓存键因此是 sessionId，Hub 以“control_target_stale: current plan_mode detail unavailable”拒绝了 Panel 的每次
// plan.set，请求没有到达插件。现在 readDetail 的返回值与事件中的 detail_snapshot 都不含 conversation_id：按 Hub 的规则合并后
// 会话 ID 为 Prism 会话 ID，按它取得到缓存，plan_mode 可用并带 plan.set，plan.set 通过校验，sessionId 不是缓存键。最后以带
// sessionId 的详情（D14 之前的行为）作对照，确认模拟的 Hub 规则复现了这次失败。
func TestDetailHubCacheKeyedByPrismConversation(t *testing.T) {
	const id = "sess_detail_hub_key"
	h := harnessNew(t, harnessSessionScenario(id))
	sub := h.subscribe(h.native(id))
	detailTestLoad(t, h, id)
	ev := sub.waitFor("加载后带 detail_snapshot 的 session.info", func(e pluginbridge.PluginEvent) bool {
		_, ok := e.Payload[payloadDetailSnapshot].(map[string]any)
		return e.Type == eventSessionInfo && ok
	})
	read := detailTestRead(t, h, h.native(id))
	for _, c := range []struct {
		name string
		live map[string]any
	}{
		{"readDetail 的返回值", read},
		{"session.info 的 detail_snapshot", detailTestEventDetail(t, ev)},
	} {
		t.Run(c.name, func(t *testing.T) {
			detailTestAbsent(t, c.live, "conversation_id", "native_conversation_id")
			store := detailTestHubStore{}
			if merged := store.apply(t, detailTestPrismConversationID, c.live); merged["conversation_id"] != detailTestPrismConversationID {
				t.Fatalf("Hub 合并后的 conversation_id 应为 Prism 会话 ID %s，实际为 %#v", detailTestPrismConversationID, merged["conversation_id"])
			}
			cached, ok := store.get(t, detailTestPrismConversationID)
			if !ok {
				t.Fatalf("按 Prism 会话 ID 应取得到缓存的详情，缓存的键为 %q", slices.Collect(maps.Keys(store)))
			}
			if _, ok := store.get(t, id); ok {
				t.Error("插件的 sessionId 不应成为缓存键")
			}
			plan := detailTestMap(cached["plan_mode"])
			actions := detailTestList(plan["actions"])
			if plan["available"] != true || plan["enabled"] != false || len(actions) != 1 || actions[0]["id"] != actionPlanSet ||
				detailTestMap(actions[0]["target"])["enabled"] != true {
				t.Errorf("缓存的 plan_mode 应可用、enabled 为 false，并带目标为 enabled=true 的 plan.set，实际为 %#v", cached["plan_mode"])
			}
			if err := store.planSet(t, detailTestPrismConversationID, true); err != nil {
				t.Errorf("Panel 的 plan.set（enabled=true）应通过 Hub 的校验，实际为 %v", err)
			}
		})
	}

	legacy := maps.Clone(read)
	legacy["conversation_id"] = id
	store := detailTestHubStore{}
	store.apply(t, detailTestPrismConversationID, legacy)
	if _, ok := store.get(t, id); !ok {
		t.Error("对照：详情带 conversation_id 时 Hub 应以它（sessionId）为缓存键")
	}
	if err := store.planSet(t, detailTestPrismConversationID, true); err == nil || !strings.Contains(err.Error(), "current plan_mode detail unavailable") {
		t.Errorf("对照：详情带 sessionId 时 plan.set 应被以 current plan_mode detail unavailable 拒绝，实际为 %v", err)
	}
}

// 覆盖：设计决定 D14 与需求 18.3、16.9（Hub 缓存命中后详情只由事件与切换结果刷新，每份都与缓存合并，插件省略的键沿用缓存中的
// 旧值）。插件显式清空不再适用的值，合并之后缓存中不留旧值：换到不公布 effortLevel 的模型后，推理强度的当前值与选项被清空
// （Panel 端到端检查 6a：“推理”分组随模型消失）；审批处理、Turn 结束之后，run.approval_request_id 与 run.started_at 回到零值，
// Hub 照常接受新消息。
func TestDetailHubCacheDropsStaleValues(t *testing.T) {
	t.Run("换到不公布推理强度的模型", func(t *testing.T) {
		const id = "sess_detail_hub_effort"
		sc := harnessSessionScenario(id)
		sc.Catalog.Models = []fakeacp.ModelSpec{
			{Value: "auto", Name: "auto"},
			{Value: "claude-sonnet-4.5", Name: "Claude Sonnet 4.5", EffortLevels: []string{"low", "medium", "high"}, DefaultEffortLevel: "medium"},
		}
		sc.Sessions[0].Model, sc.Sessions[0].EffortLevel = "claude-sonnet-4.5", "high"
		h := harnessNew(t, sc)
		detailTestLoad(t, h, id)
		store := detailTestHubStore{}
		before := store.apply(t, detailTestPrismConversationID, detailTestRead(t, h, h.native(id)))
		if got := detailTestStr(detailTestMap(before["current_reasoning"])["id"]); got != "high" || len(detailTestList(before["reasoning_options"])) != 3 {
			t.Fatalf("前提：缓存中应有推理强度 high 与 3 个选项，实际为 %#v、%#v", before["current_reasoning"], before["reasoning_options"])
		}

		res, err := h.a.ControlSession(h.reqCtx(), pluginbridge.ControlSessionRequest{
			Session: h.native(id), Action: actionModelSwitch, Target: map[string]any{"option_id": "auto"},
		})
		if err != nil || !res.OK || !res.DetailsConfirmed {
			t.Fatalf("model.switch 到 auto 应成功并返回确认的详情，实际为 %+v、%v", res, err)
		}
		after := store.apply(t, detailTestPrismConversationID, res.Details)
		if got := detailTestStr(detailTestMap(after["current_model"])["id"]); got != "auto" {
			t.Errorf("缓存的 current_model 应为 auto，实际为 %q", got)
		}
		if after["current_reasoning"] != nil || len(detailTestList(after["reasoning_options"])) != 0 {
			t.Errorf("换到 auto 之后缓存不应留下推理强度，实际 current_reasoning=%#v、reasoning_options=%#v",
				after["current_reasoning"], after["reasoning_options"])
		}
		if ids := detailTestIDs(detailTestList(after["actions"])); slices.Contains(ids, actionReasoningSwitch) {
			t.Errorf("换到 auto 之后缓存的 actions 不应含 reasoning.switch，实际为 %v", ids)
		}
	})

	t.Run("审批处理、Turn 结束之后的 run", func(t *testing.T) {
		const id = "sess_detail_hub_run"
		sc := harnessSessionScenario(id)
		sc.Sessions[0].Autopilot = "off"
		sc.Prompt.Default = &fakeacp.TurnSpec{Steps: []fakeacp.Step{{Type: fakeacp.StepTool, Title: "写入测试文件", Command: "echo hello > hub.txt"}}}
		h := harnessNew(t, sc)
		turn := h.prompt(id, "请执行一条命令")
		ap := approvalTestWaitPending(h, id)
		store := detailTestHubStore{}
		waiting := detailTestMap(store.apply(t, detailTestPrismConversationID, detailTestRead(t, h, h.native(id)))["run"])
		if waiting["approval_request_id"] != ap.RequestID || detailTestInt(waiting["started_at"]) == 0 {
			t.Fatalf("前提：缓存的 run 应带待处理审批 %s 与 Turn 的开始时间，实际为 %#v", ap.RequestID, waiting)
		}
		if err := store.forwardSend(t, detailTestPrismConversationID); err == nil {
			t.Fatal("前提：等待审批时 Hub 应拒绝新消息")
		}

		if err := h.sm.ResolveApproval(h.reqCtx(), ap.RequestID, "accept"); err != nil {
			t.Fatalf("回复审批失败：%v", err)
		}
		h.waitTurn(turn)
		idle := store.apply(t, detailTestPrismConversationID, detailTestRead(t, h, h.native(id)))
		run := detailTestMap(idle["run"])
		if idle["approval"] != nil || run["status"] != statusIdle || run["approval_blocked"] != false || run["approval_request_id"] != "" ||
			detailTestInt(run["started_at"]) != 0 {
			t.Errorf("Turn 结束之后缓存中不应留下审批与开始时间，实际 approval=%#v、run=%#v", idle["approval"], run)
		}
		if err := store.forwardSend(t, detailTestPrismConversationID); err != nil {
			t.Errorf("Turn 结束之后 Hub 应接受新消息，实际为 %v", err)
		}
	})
}

// 覆盖：设计决定 D14 与需求 16.9、13.10（终态事件的 detail_snapshot 按 Turn 结束之后的状态给出）。Turn 结束时仍待处理的审批要在
// TurnEnded 之后才以 cancelled 收敛：终态事件（订阅推送的与 waitForRun 返回的相同）的详情不计它，标题取 Turn 期间 Kiro 给出的
// 标题，与同一事件的 session_hint 一致。Hub 0.1.24 的转发路径（router.go 的 waitForNativeRun）与反向同步（reverse_sync.go）
// 并发写缓存，终态事件可能晚于 approval.resolve 写入：两种顺序合并之后缓存都没有待处理审批，Hub 照常接受新消息
// （validateForwardSend）。
func TestDetailTerminalSnapshotAfterTurn(t *testing.T) {
	sc := approvalTestScenario(false)
	sc.Sessions[0].Title = "" // 没有标题：Fake 在首条消息之后生成，Turn 期间以 focus_update 给出
	h := harnessNew(t, sc)
	h.a.rememberSession(kiro.SessionSummary{SessionID: approvalTestSession, Cwd: h.cwdOf(approvalTestSession), Source: "local"})
	sub := h.subscribe(h.native(approvalTestSession))
	turn := h.prompt(approvalTestSession, approvalTestDangling+" 发一个不等回复的审批")
	ap := approvalTestWaitPending(h, approvalTestSession)
	h.world.OpenGate(approvalTestGate)
	rec := h.waitTurn(turn)
	if rec.Status != kiro.TurnCompleted {
		t.Fatalf("Turn 应以 end_turn 完成，实际为 %s", rec.Status)
	}
	approvalEvent := func(eventType string) pluginbridge.PluginEvent {
		return sub.waitFor(eventType, func(e pluginbridge.PluginEvent) bool {
			return e.Type == eventType && e.Payload[payloadApprovalRequestID] == ap.RequestID
		})
	}
	required, resolve := approvalEvent(eventApprovalRequired), approvalEvent(eventApprovalResolve)
	terminal := sub.waitFor("终态事件", func(e pluginbridge.PluginEvent) bool {
		return e.Type == eventRunCompleted && e.Payload[payloadRunID] == rec.RunID
	})
	approvalTestExpectWaiting(t, "approval.required 的 detail_snapshot", detailTestEventDetail(t, required), ap.RequestID)

	waited, err := h.a.WaitForRun(h.reqCtx(), h.native(approvalTestSession), rec.RunID)
	if err != nil {
		t.Fatalf("waitForRun 失败：%v", err)
	}
	info, _ := h.world.Session(approvalTestSession)
	if info.Title == "" {
		t.Fatal("前提：Fake 应在首条消息之后为会话生成标题")
	}
	for name, ev := range map[string]pluginbridge.PluginEvent{"推送的终态事件": terminal, "waitForRun 返回的终态事件": waited} {
		snap := detailTestEventDetail(t, ev)
		approvalTestExpectCleared(t, name+"的 detail_snapshot", snap, statusIdle)
		if run := detailTestMap(snap["run"]); run["approval_request_id"] != "" {
			t.Errorf("%s的 detail_snapshot 不应带随即收敛的审批：%#v", name, run)
		}
		hint, _ := ev.Payload[payloadSessionHint].(map[string]any)
		if snap["title"] != info.Title || hint["title"] != info.Title {
			t.Errorf("%s的 detail_snapshot 与 session_hint 的标题都应为 Turn 期间给出的 %q，实际为 %#v、%#v", name, info.Title, snap["title"], hint["title"])
		}
	}

	for name, order := range map[string][]pluginbridge.PluginEvent{
		"终态事件先于 approval.resolve 写入": {required, terminal, resolve},
		"终态事件晚于 approval.resolve 写入": {required, resolve, terminal},
	} {
		store := detailTestHubStore{}
		for _, ev := range order {
			store.apply(t, detailTestPrismConversationID, detailTestEventDetail(t, ev))
		}
		if cached, _ := store.get(t, detailTestPrismConversationID); cached["approval"] != nil {
			t.Errorf("%s：缓存不应留下已收敛的审批，实际为 %#v", name, cached["approval"])
		}
		if err := store.forwardSend(t, detailTestPrismConversationID); err != nil {
			t.Errorf("%s：Hub 应接受新消息，实际为 %v", name, err)
		}
	}
}

// 覆盖：设计决定 D14 与需求 13.6（轮询发现的变化以带 detail_snapshot 的 session.info 推送）。Hub 缓存命中后不再调用
// readDetail，其他 Kiro 客户端（例如 Kiro IDE）改了标题之后，缓存的详情只能由这条事件刷新。
func TestDetailHubCachePollRefreshesTitle(t *testing.T) {
	const sess = "sess_detail_hub_poll"
	h := harnessNew(t, harnessSessionScenario(sess), harnessManualClock())
	other := subscribeTestOther(t, h)
	sub := h.subscribe(h.native(sess))
	subscribeTestAwaitIdle(t, h, sess)
	store := detailTestHubStore{}
	if got := store.apply(t, detailTestPrismConversationID, detailTestRead(t, h, h.native(sess))); got["title"] != "测试会话 1" {
		t.Fatalf("前提：缓存的标题应为 测试会话 1，实际为 %#v", got["title"])
	}

	const title = "其他客户端改的标题"
	other.rename(sess, title)
	subscribeTestPollOnce(t, h, true)
	ev := sub.waitFor("轮询推送的 session.info", subscribeTestIsDirectory)
	if ev.Type != eventSessionInfo {
		t.Fatalf("标题变化应推送 session.info，实际为 %s", ev.Type)
	}
	snap := detailTestEventDetail(t, ev)
	if snap["title"] != title {
		t.Errorf("轮询事件的 detail_snapshot 应带新标题 %q，实际为 %#v", title, snap["title"])
	}
	if got := store.apply(t, detailTestPrismConversationID, snap); got["title"] != title {
		t.Errorf("Hub 合并之后缓存的标题应为 %q，实际为 %#v", title, got["title"])
	}
}

// 覆盖：设计决定 D14 与需求 13.10、16.9（Turn 期间 Kiro 给出的会话标题写入会话记录缓存）。插件缓存的会话记录可能带着旧的
// 非空标题（例如新建会话时按首条消息记下的暂定标题，或其他客户端改名之后、下一轮轮询之前的标题）；Hub 按 firstNonEmpty
// 合并标题，非空的旧标题会覆盖缓存中的新标题。Turn 期间 Kiro 以 focus_update 给出新标题之后，approval.required、终态事件与
// Turn 结束之后才以 cancelled 收敛的审批的 approval.resolve 的 detail_snapshot 都取新标题：按推送顺序写入模拟的 Hub 缓存，
// 或让终态事件最后写入，缓存的标题都是新标题；会话记录缓存只改了标题。虚拟时间不前进，基线之后轮询不再读取 session/list。
func TestDetailTurnTitleRemembered(t *testing.T) {
	const stale = "插件缓存的旧标题"
	sc := approvalTestScenario(false)
	sc.Sessions[0].Title = "" // 没有标题：Fake 在首条消息之后生成，Turn 期间以 focus_update 给出
	h := harnessNew(t, sc, harnessManualClock())
	sub := h.subscribe(h.native(approvalTestSession))
	subscribeTestAwaitIdle(t, h, approvalTestSession)
	rec, ok := h.a.cachedSession(approvalTestSession)
	if !ok {
		t.Fatal("前提：基线的 session/list 应已写入会话记录缓存")
	}
	rec.Title = stale
	h.a.rememberSession(rec)
	base := detailTestRead(t, h, h.native(approvalTestSession))
	if base["title"] != stale {
		t.Fatalf("前提：Turn 之前详情的标题应为缓存的 %q，实际为 %#v", stale, base["title"])
	}

	turn := h.prompt(approvalTestSession, approvalTestDangling+" 发一个不等回复的审批")
	ap := approvalTestWaitPending(h, approvalTestSession)
	h.world.OpenGate(approvalTestGate)
	if got := h.waitTurn(turn); got.Status != kiro.TurnCompleted {
		t.Fatalf("前提：Turn 应以 end_turn 完成，实际为 %s", got.Status)
	}
	info, _ := h.world.Session(approvalTestSession)
	if info.Title == "" || info.Title == stale {
		t.Fatalf("前提：Fake 应已为会话生成新标题，实际为 %q", info.Title)
	}
	isApproval := func(eventType string) func(pluginbridge.PluginEvent) bool {
		return func(e pluginbridge.PluginEvent) bool {
			return e.Type == eventType && e.Payload[payloadApprovalRequestID] == ap.RequestID
		}
	}
	sub.waitFor("approval.resolve", isApproval(eventApprovalResolve))
	events := subscribeTestFlush(t, h, sub, approvalTestSession)
	required := slices.IndexFunc(events, isApproval(eventApprovalRequired))
	terminal := slices.IndexFunc(events, subscribeTestIsTerminal)
	resolve := slices.IndexFunc(events, isApproval(eventApprovalResolve))
	if required < 0 || terminal < required || resolve < terminal {
		t.Fatalf("前提：应依次推送 approval.required、终态事件与 approval.resolve，实际为 %s", subscribeCoalesceTestTypes(events))
	}
	for name, at := range map[string]int{"approval.required": required, "终态事件": terminal, "终态之后的 approval.resolve": resolve} {
		if got := detailTestEventDetail(t, events[at])["title"]; got != info.Title {
			t.Errorf("%s 的 detail_snapshot 应带 Turn 期间给出的标题 %q，实际为 %#v", name, info.Title, got)
		}
	}
	if cached, _ := h.a.cachedSession(approvalTestSession); cached.Title != info.Title || cached.Cwd != rec.Cwd ||
		cached.Source != rec.Source || cached.AgentMode != rec.AgentMode || cached.Status != rec.Status || !cached.UpdatedAt.Equal(rec.UpdatedAt) {
		t.Errorf("会话记录缓存应只把标题改为 %q（cwd、source、agentMode、status 与 updatedAt 不变），实际标题为 %q", info.Title, cached.Title)
	}

	terminalLast := slices.Concat(events[:terminal], events[terminal+1:], events[terminal:terminal+1])
	for name, order := range map[string][]pluginbridge.PluginEvent{"按推送顺序写入": events, "终态事件最后写入": terminalLast} {
		store := detailTestHubStore{}
		store.apply(t, detailTestPrismConversationID, base)
		for _, e := range order {
			if snap, ok := e.Payload[payloadDetailSnapshot].(map[string]any); ok {
				store.apply(t, detailTestPrismConversationID, snap)
			}
		}
		if cached, _ := store.get(t, detailTestPrismConversationID); cached["title"] != info.Title {
			t.Errorf("%s：Hub 缓存的标题应为 Turn 期间给出的 %q，实际为 %#v", name, info.Title, cached["title"])
		}
	}
}
