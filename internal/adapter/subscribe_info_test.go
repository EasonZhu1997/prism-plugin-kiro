package adapter

// 本文件按设计决定 D13 检查订阅收到的事件类型（任务 19.2 返工）：只刷新 Hub 目录条目或缓存详情、不带新对话内容的事件都是
// session.info，Turn 的进度与 Turn 进行中的刷新保持 session.updated 并带截至此刻的回复 text，session_hint 的 metadata 与
// listSessions 相同。依据是 Hub 0.1.24 的 internal/bridge/reverse_sync.go：只有 session.info 不作为对话事件转给 Panel，其他
// 类型都以 payload.text（没有时取 summary）显示为一条消息；session_hint 整条替换会话目录中的条目（Metadata 也取自提示）。
// 轮询与其他客户端的辅助在 subscribe_poll_test.go 与 subscribe_push_test.go；本文件的辅助以 subscribeInfoTest 开头。

import (
	"encoding/json"
	"maps"
	"testing"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

// subscribeInfoTestSwitched 是 permission.switch 成功之后刷新事件的 summary（control.go 的 switchSessionOption）。
const subscribeInfoTestSwitched = "Kiro 会话的权限已切换"

// subscribeInfoTestNoBareUpdated 检查 events 中没有只带 summary、既无 text 又无 run_id 的 session.updated：Hub 0.1.24 会把
// 这样的事件以 summary 作为一条助手消息显示在 Panel 的对话中（设计决定 D13，一致性驱动做同样的全程检查）。
func subscribeInfoTestNoBareUpdated(t *testing.T, events []pluginbridge.PluginEvent) {
	t.Helper()
	for _, e := range events {
		if e.Type != eventSessionUpdated {
			continue
		}
		text, _ := e.Payload[payloadText].(string)
		runID, _ := e.Payload[payloadRunID].(string)
		if text == "" && runID == "" {
			t.Errorf("session.updated 既无 text 又无 run_id，Hub 会把 summary %q 显示为对话消息", e.Summary)
		}
	}
}

// subscribeInfoTestBySummary 返回 events 中 summary 为 summary 的事件。
func subscribeInfoTestBySummary(events []pluginbridge.PluginEvent, summary string) []pluginbridge.PluginEvent {
	var out []pluginbridge.PluginEvent
	for _, e := range events {
		if e.Summary == summary {
			out = append(out, e)
		}
	}
	return out
}

// subscribeInfoTestMeta 返回事件 session_hint 中的 metadata；没有 session_hint 或 metadata 时测试失败。
func subscribeInfoTestMeta(t *testing.T, ev pluginbridge.PluginEvent) map[string]string {
	t.Helper()
	meta, ok := subscribeTestHint(t, ev)[hintKeyMetadata].(map[string]string)
	if !ok {
		t.Fatalf("%s 事件的 session_hint 应带 metadata：%v", ev.Type, ev.Payload[payloadSessionHint])
	}
	return meta
}

// subscribeInfoTestListMeta 调用 ListSessions，返回会话 sessionID 的 Metadata；列表中没有该会话时测试失败。
func subscribeInfoTestListMeta(t *testing.T, h *harness, sessionID string) map[string]string {
	t.Helper()
	hints, err := h.a.ListSessions(h.reqCtx())
	if err != nil {
		t.Fatalf("ListSessions 失败：%v", err)
	}
	for _, hint := range hints {
		if hint.NativeSessionID == sessionID {
			return hint.Metadata
		}
	}
	t.Fatalf("listSessions 中没有会话 %s", sessionID)
	return nil
}

// 覆盖：需求 13.6、13.11、18.9、19.5、9.4（设计决定 D13：只刷新 Hub 目录条目或缓存详情、不带新对话内容的事件都是 idle 的
// session.info，summary 与 payload 不变——session/load 返回后与切换引起的目录变化、切换成功之后的刷新、重命名、轮询发现的
// 标题变化、prompt 被拒之后的详情刷新；轮询发现的删除保持 session.deleted；重命名推送过带 session_hint 的 session.info
// 之后，下一轮轮询只在标题不同时才推送；全程没有只带 summary、既无 text 又无 run_id 的 session.updated）
func TestSubscribeInfoRefreshEvents(t *testing.T) {
	const sess, held = "sess_subscribe-info", "sess_subscribe-info-held"
	sc := harnessSessionScenario(sess)
	sc.Sessions = append(sc.Sessions, fakeacp.SessionSpec{
		SessionID: held, Cwd: "/workspace/subscribe-info-held", Title: "被占用的会话",
		HeldBy: &fakeacp.HolderSpec{Name: "Kiro IDE", PID: 4242},
	})
	h := harnessNew(t, sc, harnessManualClock())
	other := subscribeTestOther(t, h)
	sub := h.subscribe(h.native(sess))
	heldSub := h.subscribe(h.native(held))
	subscribeTestAwaitIdle(t, h, sess, held)

	// 切换：加载返回后的目录变化、config_option_update 的目录变化与切换成功之后的刷新。
	if res, err := h.a.ControlSession(h.reqCtx(), pluginbridge.ControlSessionRequest{
		Session: h.native(sess), Action: actionPermissionSwitch, Target: map[string]any{"option_id": "off"},
	}); err != nil || !res.OK {
		t.Fatalf("permission.switch 失败：%+v、%v", res, err)
	}
	sub.waitFor("切换之后的刷新", func(e pluginbridge.PluginEvent) bool { return e.Summary == subscribeInfoTestSwitched })

	// 重命名之后的刷新；之后的一轮轮询只在标题与提示不同时才推送。
	const title = "插件改的标题"
	if res, err := h.a.ControlSession(h.reqCtx(), pluginbridge.ControlSessionRequest{
		Session: h.native(sess), Action: actionRename, Name: title,
	}); err != nil || !res.OK {
		t.Fatalf("rename 失败：%+v、%v", res, err)
	}
	sub.waitFor("重命名之后的刷新", func(e pluginbridge.PluginEvent) bool { return e.Summary == controlSummaryRenamed })
	subscribeTestPollOnce(t, h, true)
	if got := subscribeTestDirectory(subscribeTestFlush(t, h, sub, sess)); len(got) != 1 {
		t.Errorf("重命名推送过带 session_hint 的 session.info 之后，标题相同的一轮轮询不应再推送，实际共有 %d 个目录事件", len(got))
	}

	// 轮询发现其他客户端改了标题。
	other.rename(sess, "其他客户端改的标题")
	subscribeTestPollOnce(t, h, true)
	sub.waitFor("轮询发现的标题变化", func(e pluginbridge.PluginEvent) bool { return e.Summary == subscribeSummaryTitleChanged })

	// prompt 被拒之后的详情刷新（会话被其他 Kiro 客户端占用）。
	if _, err := h.a.Send(h.reqCtx(), h.native(held), harnessMessage("你好")); err == nil {
		t.Fatal("会话被其他客户端占用时 send 应返回错误")
	}
	heldSub.waitFor("prompt 被拒之后的刷新", func(e pluginbridge.PluginEvent) bool { return e.Summary == sendSummaryRefused })

	// 轮询发现会话被删除：保持 session.deleted。
	other.remove(sess)
	subscribeTestPollOnce(t, h, true)
	deleted := sub.waitFor("轮询发现的删除", func(e pluginbridge.PluginEvent) bool { return e.Type == eventSessionDeleted })
	if deleted.Status != statusCompleted || subscribeTestHint(t, deleted)["change"] != hintChangeDeleted {
		t.Errorf("轮询发现的删除应为 completed、session_hint.change 为 deleted 的 session.deleted：%+v", deleted)
	}

	events := subscribeTestFlush(t, h, sub, sess)
	heldEvents := subscribeTestFlush(t, h, heldSub, held)
	for _, c := range []struct {
		what    string
		events  []pluginbridge.PluginEvent
		summary string
		min     int
		keys    []string // payload 中应有的键（类型改变之外 payload 不变）
	}{
		{"加载与切换引起的目录变化", events, eventsSummaryCatalog, 2, []string{payloadDetailSnapshot}},
		{"切换成功之后的刷新", events, subscribeInfoTestSwitched, 1, []string{payloadDetailSnapshot}},
		{"重命名之后的刷新", events, controlSummaryRenamed, 1, []string{payloadDetailSnapshot, payloadSessionHint}},
		{"轮询发现的标题变化", events, subscribeSummaryTitleChanged, 1, []string{payloadSessionHint}},
		{"被占用会话加载之后的目录变化", heldEvents, eventsSummaryCatalog, 1, []string{payloadDetailSnapshot}},
		{"prompt 被拒之后的刷新", heldEvents, sendSummaryRefused, 1, []string{payloadDetailSnapshot}},
	} {
		got := subscribeInfoTestBySummary(c.events, c.summary)
		if len(got) < c.min {
			t.Errorf("%s：应至少收到 %d 个事件，实际 %d 个", c.what, c.min, len(got))
		}
		for _, e := range got {
			if e.Type != eventSessionInfo || e.Status != statusIdle || e.Payload[payloadRunID] != nil {
				t.Errorf("%s 应为 idle、不带 run_id 的 session.info，实际为 %s、%s：%v", c.what, e.Type, e.Status, e.Payload)
			}
			for _, key := range c.keys {
				if e.Payload[key] == nil {
					t.Errorf("%s 的 payload 应带 %s：%v", c.what, key, e.Payload)
				}
			}
		}
	}
	for _, e := range append(events, heldEvents...) {
		if e.Type != eventSessionInfo && e.Type != eventSessionDeleted {
			t.Errorf("没有插件 Turn 时订阅只应收到 session.info 与 session.deleted，实际收到 %s：%q", e.Type, e.Summary)
		}
	}
	subscribeInfoTestNoBareUpdated(t, append(events, heldEvents...))
}

// 覆盖：需求 13.1、13.4、13.11、18.9、19.5（设计决定 D13：Turn 的进度事件为带 text 的 session.updated；Turn 进行中（已受理、
// 带 run_id）的目录变化、切换成功之后的刷新、重命名与 session/load 之后的目录变化保持 session.updated，带 run_id 与截至此刻的
// 回复 text，重命名的 session_hint.metadata 显示运行中；Turn 登记之后、受理之前的目录变化仍是 session.info；全程没有只带
// summary、既无 text 又无 run_id 的 session.updated）
func TestSubscribeInfoTurnKeepsSessionUpdated(t *testing.T) {
	const sess, gate, reply = "sess_subscribe-info-turn", "subscribe-info-gate", "处理中。"
	sc := harnessSessionScenario(sess)
	sc.Prompt.Default = &fakeacp.TurnSpec{Steps: []fakeacp.Step{
		{Type: fakeacp.StepMessage, Text: reply},
		{Type: fakeacp.StepGate, Name: gate},
		{Type: fakeacp.StepMessage, Text: "完成。"},
	}}
	h := harnessNew(t, sc)
	sub := h.subscribe(h.native(sess))
	turn := h.prompt(sess, "请处理")
	sub.waitFor("回复片段的进度事件", func(e pluginbridge.PluginEvent) bool {
		return e.Type == eventSessionUpdated && e.Payload[payloadText] == reply
	})
	check := func(what string, ev pluginbridge.PluginEvent) {
		t.Helper()
		if ev.Type != eventSessionUpdated || ev.Status != statusRunning || ev.Payload[payloadRunID] != turn.RunID() || ev.Payload[payloadText] != reply {
			t.Errorf("%s 应为带 run_id 与当前回复 text 的 running session.updated，实际为 %s、%s：%v", what, ev.Type, ev.Status, ev.Payload)
		}
	}

	if res, err := h.a.ControlSession(h.reqCtx(), pluginbridge.ControlSessionRequest{
		Session: h.native(sess), Action: actionPermissionSwitch, Target: map[string]any{"option_id": "off"},
	}); err != nil || !res.OK {
		t.Fatalf("permission.switch 失败：%+v、%v", res, err)
	}
	check("Turn 进行中切换成功之后的刷新",
		sub.waitFor("切换之后的刷新", func(e pluginbridge.PluginEvent) bool { return e.Summary == subscribeInfoTestSwitched }))

	const title = "Turn 进行中改的标题"
	if res, err := h.a.ControlSession(h.reqCtx(), pluginbridge.ControlSessionRequest{
		Session: h.native(sess), Action: actionRename, Name: title,
	}); err != nil || !res.OK {
		t.Fatalf("rename 失败：%+v、%v", res, err)
	}
	renamed := sub.waitFor("重命名之后的刷新", func(e pluginbridge.PluginEvent) bool { return e.Summary == controlSummaryRenamed })
	check("Turn 进行中的重命名", renamed)
	if meta := subscribeInfoTestMeta(t, renamed); meta[sessionsMetaStatus] != statusRunning {
		t.Errorf("Turn 进行中重命名的 session_hint.metadata.status 应为 running，实际为 %v", meta)
	}
	// Turn 进行中不会为它加载会话：直接构造 session/load 返回后目录变化的事件。
	check("Turn 进行中 session/load 之后的目录变化", h.a.eventsForCatalogChange(kiro.CatalogChange{SessionID: sess}))

	h.world.OpenGate(gate)
	h.waitTurn(turn)
	sub.waitFor("终态事件", subscribeTestIsTerminal)
	events := subscribeTestFlush(t, h, sub, sess)
	started, catalogDuring := -1, 0
	for i, e := range events {
		if e.Type == eventRunStarted && started < 0 {
			started = i
		}
		switch {
		case e.Summary != eventsSummaryCatalog:
		case started < 0:
			if e.Type != eventSessionInfo {
				t.Errorf("Turn 受理之前（加载返回后）的目录变化应为 session.info，实际为 %s", e.Type)
			}
		default:
			catalogDuring++
			check("Turn 进行中的目录变化", e)
		}
	}
	if started < 0 {
		t.Fatal("订阅应收到 run.started")
	}
	if catalogDuring == 0 {
		t.Error("Turn 进行中切换权限后，订阅应收到 config_option_update 引起的目录变化事件")
	}
	subscribeInfoTestNoBareUpdated(t, events)
}

// 覆盖：需求 8.3、8.4、16.3、13.6、19.5、13.10（设计决定 D13：轮询的 session.info、重命名与 Turn 终态事件的
// session_hint.metadata 都与 listSessions 同一时刻为该会话返回的 Metadata 相同：agent_mode、source 与 status；Kiro 报告的
// waiting_on_user 显示为 running；插件有待处理的审批时 listSessions 显示 waiting_approval；终态事件的 metadata 按 Turn
// 结束之后的状态给出，不计 Turn 进行中读到的 in_progress 与这次 Turn 仍待收敛的审批）
func TestSubscribeInfoHintMetadataMatchesList(t *testing.T) {
	const sess, gate = "sess_subscribe-info-meta", "subscribe-info-meta-gate"
	params, err := json.Marshal(map[string]any{
		"sessionId": sess,
		"toolCall":  map[string]any{"toolCallId": "tooluse_subscribe-info", "title": "echo info", "status": "pending"},
		"options": []map[string]any{
			{"optionId": "accept", "name": "Allow", "kind": "allow_once"},
			{"optionId": "reject", "name": "Reject", "kind": "reject_once"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	sc := harnessSessionScenario(sess)
	sc.Sessions[0].Mode, sc.Sessions[0].Status = "spec", "waiting_on_user" // Kiro 报告 waiting_on_user，插件没有记录待处理的审批
	// 审批请求之后停在闸门处（Fake 不等待回复），打开闸门后 Turn 结束，审批仍未回复，由 Turn 结束时以 cancelled 收敛。
	sc.Prompt.Rules = []fakeacp.PromptRule{{SessionID: sess, Turn: fakeacp.TurnSpec{Steps: []fakeacp.Step{
		{Type: fakeacp.StepRequest, Method: kiro.MethodRequestPermission, Params: params},
		{Type: fakeacp.StepGate, Name: gate},
		{Type: fakeacp.StepMessage, Text: "处理完毕"},
	}}}}
	h := harnessNew(t, sc, harnessManualClock())
	other := subscribeTestOther(t, h)
	sub := h.subscribe(h.native(sess))
	subscribeTestAwaitIdle(t, h, sess)
	waiting := map[string]string{"agent_mode": "spec", "source": "local", "status": statusRunning}

	other.rename(sess, "其他客户端改的标题")
	subscribeTestPollOnce(t, h, true)
	polled := sub.waitFor("轮询的 session.info", subscribeTestIsDirectory)
	if got, list := subscribeInfoTestMeta(t, polled), subscribeInfoTestListMeta(t, h, sess); !maps.Equal(got, waiting) || !maps.Equal(got, list) {
		t.Errorf("轮询事件的 session_hint.metadata = %v，应为 %v，且与 listSessions 的 %v 相同", got, waiting, list)
	}

	if res, err := h.a.ControlSession(h.reqCtx(), pluginbridge.ControlSessionRequest{
		Session: h.native(sess), Action: actionRename, Name: "插件改的标题",
	}); err != nil || !res.OK {
		t.Fatalf("rename 失败：%+v、%v", res, err)
	}
	renamed := sub.waitFor("重命名的 session.info", func(e pluginbridge.PluginEvent) bool { return e.Summary == controlSummaryRenamed })
	if got, list := subscribeInfoTestMeta(t, renamed), subscribeInfoTestListMeta(t, h, sess); !maps.Equal(got, waiting) || !maps.Equal(got, list) {
		t.Errorf("重命名事件的 session_hint.metadata = %v，应为 %v，且与 listSessions 的 %v 相同", got, waiting, list)
	}

	turn := h.prompt(sess, "需要审批的任务")
	h.eventually("审批进入待处理", func() bool { return len(h.sm.PendingApprovals(sess)) == 1 })
	if list := subscribeInfoTestListMeta(t, h, sess); list[sessionsMetaStatus] != statusWaitingApproval {
		t.Errorf("插件有待处理的审批时 listSessions 的 status 应为 waiting_approval，实际为 %v", list)
	}
	if rec, ok := h.a.cachedSession(sess); !ok || rec.Status != "in_progress" {
		t.Fatalf("测试前提：Turn 进行中读到的 status 应为 in_progress，实际为 %+v", rec)
	}
	h.world.OpenGate(gate)
	rec := h.waitTurn(turn)
	term := sub.waitFor("终态事件", subscribeTestIsTerminal)
	idle := map[string]string{"agent_mode": "spec", "source": "local"}
	if got, list := subscribeInfoTestMeta(t, term), subscribeInfoTestListMeta(t, h, sess); !maps.Equal(got, idle) || !maps.Equal(got, list) {
		t.Errorf("终态事件（%s）的 session_hint.metadata = %v，应为 Turn 结束之后的 %v，且与 listSessions 的 %v 相同", rec.Status, got, idle, list)
	}
}
