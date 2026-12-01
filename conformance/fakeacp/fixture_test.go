package fakeacp

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// 本文件把 Fake 的输出与 testdata 中的实测夹具逐项比对：响应与通知的形状（键路径与取值类型）、
// 更新的先后顺序，以及关键取值。

const fixtureSession = "sess_00000001-0000-4000-8000-000000000001"

// replayOnly 取出带 `_meta.kiro.replay` 标记的 session/update。
func replayOnly(msgs []tmsg) []tmsg {
	var out []tmsg
	for _, m := range msgs {
		if m.Method != "session/update" {
			continue
		}
		meta, _ := m.update()["_meta"].(map[string]any)
		kiro, _ := meta["kiro"].(map[string]any)
		if kiro["replay"] == true {
			out = append(out, m)
		}
	}
	return out
}

func updateRaw(m tmsg) json.RawMessage {
	var p struct {
		Update json.RawMessage `json:"update"`
	}
	_ = json.Unmarshal(m.Params, &p)
	return p.Update
}

func kiroField(update json.RawMessage, key string) string {
	var u struct {
		Meta struct {
			Kiro map[string]any `json:"kiro"`
		} `json:"_meta"`
	}
	_ = json.Unmarshal(update, &u)
	s, _ := u.Meta.Kiro[key].(string)
	return s
}

// modelsFromFixture 从夹具的 configOptions 中取出模型目录，让 Fake 使用与夹具相同的模型。
func modelsFromFixture(t *testing.T, result json.RawMessage) []ModelSpec {
	t.Helper()
	var r struct {
		ConfigOptions []struct {
			ID      string `json:"id"`
			Options []struct {
				Value       string `json:"value"`
				Name        string `json:"name"`
				Description string `json:"description"`
				Meta        struct {
					Kiro struct {
						EffortLevels           []string `json:"effortLevels"`
						DefaultEffortLevel     string   `json:"defaultEffortLevel"`
						ThinkingToggleable     bool     `json:"thinkingToggleable"`
						DefaultThinkingEnabled bool     `json:"defaultThinkingEnabled"`
					} `json:"kiro"`
				} `json:"_meta"`
			} `json:"options"`
		} `json:"configOptions"`
	}
	if err := json.Unmarshal(result, &r); err != nil {
		t.Fatal(err)
	}
	var models []ModelSpec
	for _, o := range r.ConfigOptions {
		if o.ID != "model" {
			continue
		}
		for _, m := range o.Options {
			k := m.Meta.Kiro
			models = append(models, ModelSpec{Value: m.Value, Name: m.Name, Description: m.Description,
				EffortLevels: k.EffortLevels, DefaultEffortLevel: k.DefaultEffortLevel,
				ThinkingToggleable: k.ThinkingToggleable, DefaultThinkingEnabled: k.DefaultThinkingEnabled})
		}
	}
	if len(models) == 0 {
		t.Fatal("夹具中没有模型目录")
	}
	return models
}

// 覆盖：需求 21.1（initialize 与 Extension_Method_List）；与 initialize.json 比对。
func TestFixtureInitialize(t *testing.T) {
	fx := fixtureStep(t, "initialize.json", "p1.initialize")
	c := newClient(t, MustWorld(nil))
	res, _ := c.mustCall("initialize", fx.Request)
	assertSameShape(t, "Initialize_Result", fx.Result, res)

	var got, want struct {
		AgentInfo         json.RawMessage `json:"agentInfo"`
		AgentCapabilities struct {
			Meta struct {
				Kiro struct {
					ExtensionMethods []string `json:"extensionMethods"`
				} `json:"kiro"`
			} `json:"_meta"`
			SessionCapabilities map[string]json.RawMessage `json:"sessionCapabilities"`
		} `json:"agentCapabilities"`
	}
	_ = json.Unmarshal(res, &got)
	_ = json.Unmarshal(fx.Result, &want)
	if got.AgentInfo != nil {
		t.Errorf("Initialize_Result 不应有 agentInfo")
	}
	if !equalStrings(got.AgentCapabilities.Meta.Kiro.ExtensionMethods, want.AgentCapabilities.Meta.Kiro.ExtensionMethods) {
		t.Errorf("Extension_Method_List 与实测不一致：%v", got.AgentCapabilities.Meta.Kiro.ExtensionMethods)
	}
	if contains(got.AgentCapabilities.Meta.Kiro.ExtensionMethods, "_session/steer") {
		t.Errorf("默认不应公布 _session/steer")
	}
	for _, k := range []string{"list", "delete", "close"} {
		if _, ok := got.AgentCapabilities.SessionCapabilities[k]; !ok {
			t.Errorf("sessionCapabilities 缺少 %s", k)
		}
	}
	after := c.afterLastResponse("_kiro/memory/syncStatus")
	wantAfter := kinds(fixtureMsgs(fx.NotificationsAfterResponse), false)
	if got := kinds(after, false); got[0] != wantAfter[0] {
		t.Errorf("initialize 之后的通知 = %v，夹具为 %v", got, wantAfter)
	}
}

// 覆盖：需求 21.1（session/new 的 modes 与 configOptions：mode、model、effortLevel、autopilot）；与 session_new.json 比对。
func TestFixtureSessionNew(t *testing.T) {
	fxC := fixtureStep(t, "session_new.json", "p1.session_new_c")
	fxB := fixtureStep(t, "session_new.json", "p1.session_new_with_meta")
	w := MustWorld(&Scenario{Catalog: CatalogSpec{Models: modelsFromFixture(t, fxB.Result)}})
	c := newClient(t, w)
	c.initialize()
	c.settle()

	resC, during := c.mustCall("session/new", fxC.Request)
	assertSameShape(t, "session/new 响应（不带 _meta）", fxC.Result, resC)
	if got, want := kinds(during, false), kinds(fixtureMsgs(fxC.Notifications), false); !equalStrings(got, want) {
		t.Errorf("session/new 响应之前的通知 = %v，夹具为 %v", got, want)
	}
	assertSameShape(t, "_kiro/sessions/changed", fixtureMsgs(fxC.Notifications)[5].Params, during[5].Params, "$.upserted[].sessionId")
	after := c.afterLastResponse("available_commands_update")
	if got, want := kinds(after, true), kinds(fixtureMsgs(fxC.NotificationsAfterResponse), true); !equalStrings(got, want) {
		t.Errorf("session/new 响应之后的 session/update = %v，夹具为 %v", got, want)
	}

	resB, _ := c.mustCall("session/new", fxB.Request)
	assertSameShape(t, "session/new 响应（带 _meta.kiro.modeId 与 modelId）", fxB.Result, resB)
	var r struct {
		Modes struct {
			CurrentModeID string `json:"currentModeId"`
		} `json:"modes"`
		ConfigOptions []struct {
			ID           string `json:"id"`
			Category     string `json:"category"`
			CurrentValue string `json:"currentValue"`
		} `json:"configOptions"`
		Meta struct {
			ModelID string `json:"modelId"`
		} `json:"_meta"`
	}
	_ = json.Unmarshal(resB, &r)
	values := map[string]string{}
	for _, o := range r.ConfigOptions {
		values[o.ID] = o.CurrentValue
	}
	if r.Modes.CurrentModeID != "spec" || values["mode"] != "spec" || values["model"] != "claude-opus-5.5" || r.Meta.ModelID != "claude-opus-5.5" {
		t.Errorf("_meta.kiro 的 modeId 与 modelId 没有生效：%+v", values)
	}
	if values["effortLevel"] != "medium" || values["autopilot"] != "on" {
		t.Errorf("effortLevel 应取模型默认值 medium、autopilot 默认 on：%+v", values)
	}
}

// 覆盖：需求 21.1（session/load 的回放、_meta.kiro.replay、replayLimit 与 replayWindow，以及响应之后尾随的更新）；
// 与 session_load_replay_limit.json 比对。
func TestFixtureLoadReplayLimit(t *testing.T) {
	fx := fixtureStep(t, "session_load_replay_limit.json", "p4.session_load_after_exit.1")
	w := MustWorld(&Scenario{Sessions: []SessionSpec{{
		SessionID: fixtureSession, Cwd: "/workspace/project", Title: "示例", Mode: "quick-spec",
		Turns: []TurnSpec{{User: &UserSpec{Text: "请只回复一个字"}, Steps: []Step{{Type: StepMessage, Text: "好"}}}},
	}}})
	c := newClient(t, w)
	c.initialize()
	res, during := c.mustCall("session/load", fx.Request)
	assertSameShape(t, "session/load 响应", fx.Result, res, "$.configOptions", "$.modes")

	fxReplay, fakeReplay := replayOnly(fixtureMsgs(fx.Notifications)), replayOnly(during)
	if got, want := kinds(fakeReplay, false), kinds(fxReplay, false); !equalStrings(got, want) {
		t.Fatalf("回放的类型序列 = %v，夹具为 %v", got, want)
	}
	for i := range fxReplay {
		got, want := kiroKeys(updateRaw(fakeReplay[i])), kiroKeys(updateRaw(fxReplay[i]))
		if !equalStrings(got, want) {
			t.Errorf("回放第 %d 条（%s）的 _meta.kiro 键 = %v，夹具为 %v", i, fxReplay[i].kind(), got, want)
		}
	}
	var r struct {
		SessionID *string `json:"sessionId"`
		Meta      struct {
			ReplayWindow struct {
				HasMore               bool   `json:"hasMore"`
				RemainingOlder        int    `json:"remainingOlder"`
				OldestLoadedMessageID string `json:"oldestLoadedMessageId"`
			} `json:"replayWindow"`
			AgentMode string `json:"agentMode"`
		} `json:"_meta"`
	}
	_ = json.Unmarshal(res, &r)
	if r.SessionID != nil {
		t.Errorf("session/load 响应不应回显 sessionId")
	}
	userMsgID := kiroField(updateRaw(fakeReplay[0]), "messageId")
	if win := r.Meta.ReplayWindow; !win.HasMore || win.RemainingOlder != 1 || win.OldestLoadedMessageID != userMsgID {
		t.Errorf("replayWindow = %+v，期望 hasMore=true、remainingOlder=1、oldestLoadedMessageId=%s", win, userMsgID)
	}
	if r.Meta.AgentMode != "quick-spec" {
		t.Errorf("_meta.agentMode = %q", r.Meta.AgentMode)
	}
	after := c.afterLastResponse("available_commands_update")
	if got, want := kinds(after, true), kinds(fixtureMsgs(fx.NotificationsAfterResponse), true); !equalStrings(got, want) {
		t.Errorf("响应之后尾随的更新 = %v，夹具为 %v", got, want)
	}
	for _, m := range after {
		if len(replayOnly([]tmsg{m})) > 0 {
			t.Errorf("尾随的状态更新不应带 replay 标记：%s", m.kind())
		}
	}
}

// 覆盖：需求 21.1（session/prompt 的字段名 prompt、受理信号、工具调用与 end_turn）；与 session_prompt_end_turn.json 比对。
// 覆盖：需求 21.1（session/request_permission 的 options 与 consent）；与 session_request_permission.json 比对。
func TestFixturePromptEndTurnWithApproval(t *testing.T) {
	fx := fixtureStep(t, "session_prompt_end_turn.json", "p1.session_prompt_approval")
	fxPerm := fixtureStep(t, "session_request_permission.json", "p1.session_prompt_approval.request_permission.reply1")
	w := MustWorld(&Scenario{Prompt: PromptSpec{Default: &TurnSpec{Steps: []Step{
		{Type: StepTool, Title: "Write hello to acpprobe.txt", Command: "echo hello > acpprobe.txt", Output: ""},
		{Type: StepMessage, Text: "已把 hello 写入 acpprobe.txt。", Chunks: 6},
	}}}})
	c := newClient(t, w)
	c.setPermission(acceptOnce)
	c.initialize()
	sid := c.newSession("/workspace/project", nil)
	c.mustCall("session/set_config_option", map[string]any{"sessionId": sid, "configId": "autopilot", "value": "off"})
	c.settle()

	res, during := c.mustCall("session/prompt", textPrompt(sid, "请执行 echo hello > acpprobe.txt"))
	assertSameShape(t, "session/prompt 响应", fx.Result, res)
	if string(res) != `{"stopReason":"end_turn"}` {
		t.Errorf("响应 = %s", res)
	}
	fxMsgs := fixtureMsgs(fx.Notifications)
	want := collapse(normalizeKinds(kinds(fxMsgs, true)))
	got := collapse(normalizeKinds(kinds(during, true)))
	if !equalStrings(got, want) {
		t.Errorf("Turn 的更新顺序与夹具不一致：\n  Fake：%v\n  夹具：%v", got, want)
	}
	fxBy, fakeBy := updatesByKind(fxMsgs), updatesByKind(during)
	for kind, list := range fxBy {
		missing, extra := diffShapes(withoutPrefixes(unionShape(list), "$.configOptions[]"),
			withoutPrefixes(unionShape(fakeBy[kind]), "$.configOptions[]"))
		if len(missing) > 0 || len(extra) > 0 {
			t.Errorf("%s 的形状与夹具不一致：\n  Fake 缺少：%v\n  Fake 多出：%v", kind, missing, extra)
		}
	}

	var permReq tmsg
	for _, m := range during {
		if m.kind() == "REQ:session/request_permission" {
			permReq = m
		}
	}
	assertSameShape(t, "session/request_permission 参数", fxPerm.Request, permReq.Params)
	var perm struct {
		Options []PermissionOption `json:"options"`
		Meta    struct {
			Kiro struct {
				Consent map[string]json.RawMessage `json:"consent"`
			} `json:"kiro"`
		} `json:"_meta"`
		ToolCall struct {
			Title string `json:"title"`
		} `json:"toolCall"`
	}
	var fxReq struct {
		Options []PermissionOption `json:"options"`
	}
	_ = json.Unmarshal(permReq.Params, &perm)
	_ = json.Unmarshal(fxPerm.Request, &fxReq)
	if fmt.Sprint(perm.Options) != fmt.Sprint(fxReq.Options) {
		t.Errorf("Permission_Option = %v，夹具为 %v", perm.Options, fxReq.Options)
	}
	if _, ok := perm.Meta.Kiro.Consent["persistableConsent"]; ok {
		t.Errorf("consent 不应含 persistableConsent")
	}
	if string(perm.Meta.Kiro.Consent["askType"]) != `"implicit"` || perm.Meta.Kiro.Consent["scopes"] == nil {
		t.Errorf("consent 应含 scopes 与 askType：%v", perm.Meta.Kiro.Consent)
	}
	if perm.ToolCall.Title != "echo hello > acpprobe.txt" {
		t.Errorf("审批请求的 toolCall.title 应为命令文本：%q", perm.ToolCall.Title)
	}
	replies := w.Log().PermissionReplies()
	if len(replies) != 1 {
		t.Fatalf("审批回复次数 = %d", len(replies))
	}
	assertSameShape(t, "审批回复", fxPerm.Result, replies[0].Result)
}

// 覆盖：需求 21.1（_kiro/session/history 的 beforeMessageId 游标、hasMore 与 oldestLoadedMessageId，未加载也可读）；
// 与 kiro_session_history_with_turns.json 比对。
func TestFixtureHistoryWithTurns(t *testing.T) {
	file := "kiro_session_history_with_turns.json"
	fxNone := fixtureStep(t, file, "p1.session_history_full")
	fxPage1 := fixtureStep(t, file, "p1.session_history_before_turn_end.limit2.page1")
	fxPage2 := fixtureStep(t, file, "p1.session_history_before_turn_end.limit2.page2")
	fx100 := fixtureStep(t, file, "p1.session_history_before_turn_end_limit100")
	w := MustWorld(&Scenario{Sessions: []SessionSpec{{
		SessionID: fixtureSession, Cwd: "/workspace/project",
		Turns: []TurnSpec{{User: &UserSpec{Text: "请只回复一个字"}, Steps: []Step{{Type: StepMessage, Text: "好"}}}},
	}}})

	// 先由另一个实例加载，取得回放中的消息 ID（游标只能从回放或实时更新中取得）。
	loader := newClient(t, w)
	loader.initialize()
	_, replay := loader.load(fixtureSession, "/workspace/project", 0)
	var turnEndID, userMsgID string
	for _, m := range replayOnly(replay) {
		switch m.kind() {
		case "session_info_update/turn_end":
			turnEndID = kiroField(updateRaw(m), "messageId")
		case "user_message_chunk":
			userMsgID = kiroField(updateRaw(m), "messageId")
		}
	}
	loader.mustCall("session/close", map[string]any{"sessionId": fixtureSession})

	// 在从未加载过该会话的实例中读取历史。
	c := newClient(t, w)
	c.initialize()
	history := func(before string, limit int) json.RawMessage {
		params := map[string]any{"sessionId": fixtureSession, "limit": limit}
		if before != "" {
			params["beforeMessageId"] = before
		}
		res, _ := c.mustCall("_kiro/session/history", params)
		return res
	}
	type page struct {
		Updates               []json.RawMessage `json:"updates"`
		HasMore               bool              `json:"hasMore"`
		OldestLoadedMessageID *string           `json:"oldestLoadedMessageId"`
	}
	parse := func(raw json.RawMessage) page {
		var p page
		_ = json.Unmarshal(raw, &p)
		return p
	}

	none := history("", 100)
	assertSameShape(t, "不带游标的 history", fxNone.Result, none)
	if string(none) != `{"hasMore":false,"updates":[]}` {
		t.Errorf("不带游标的 history = %s", none)
	}

	res1 := history(turnEndID, 2)
	assertSameShape(t, "history 第一页", fxPage1.Result, res1, "$.updates[]")
	p1, fp1 := parse(res1), parse(fxPage1.Result)
	if len(p1.Updates) != len(fp1.Updates) || !p1.HasMore || p1.OldestLoadedMessageID == nil || *p1.OldestLoadedMessageID != userMsgID {
		t.Fatalf("history 第一页 = %d 条、hasMore=%v、oldest=%v；期望 %d 条、hasMore=true、oldest=%s",
			len(p1.Updates), p1.HasMore, p1.OldestLoadedMessageID, len(fp1.Updates), userMsgID)
	}
	for i := range fp1.Updates {
		if got, want := kiroKeys(p1.Updates[i]), kiroKeys(fp1.Updates[i]); !equalStrings(got, want) {
			t.Errorf("history 第 %d 条的 _meta.kiro 键 = %v，夹具为 %v", i, got, want)
		}
		if kiroField(p1.Updates[i], "replay") != "" || strings.Contains(string(p1.Updates[i]), `"replay"`) {
			t.Errorf("history 的更新不应带 replay 标记")
		}
	}

	res2 := history(*p1.OldestLoadedMessageID, 2)
	assertSameShape(t, "history 第二页", fxPage2.Result, res2)
	p2 := parse(res2)
	if len(p2.Updates) != 0 || p2.HasMore || p2.OldestLoadedMessageID == nil || !strings.HasPrefix(*p2.OldestLoadedMessageID, "context_snapshot_") {
		t.Errorf("history 第二页 = %s", res2)
	}

	res100 := history(turnEndID, 100)
	p100, f100 := parse(res100), parse(fx100.Result)
	if len(p100.Updates) != len(f100.Updates) || p100.HasMore || p100.OldestLoadedMessageID == nil ||
		!strings.HasPrefix(*p100.OldestLoadedMessageID, "context_snapshot_") {
		t.Errorf("limit 100 的 history = %s", res100)
	}
	if got := w.Log().ForProc(c.p.Name()).Count("session/load"); got != 0 {
		t.Errorf("读取历史的实例不应加载会话，session/load 次数 = %d", got)
	}
}

// 覆盖：需求 21.1（Kiro 自带客户端在 Turn 进行中经 _session/steer 投递后，回放与 history 中多出 source 为 steer、没有
// userMessageTag 的 user_message_chunk：引导消息在投递时的位置；边界标记紧跟 turn_end，文本为空，steeringClearedIds
// 列出该 Turn 的引导消息；history 中两者都不带回放标记；窗口默认只对齐到普通用户消息，标为 WindowEdge 的引导消息也可以
// 作为窗口起点）；与 kiro-3.8.0/session_load_replay_limit.json、kiro-3.8.0/kiro_session_history_with_turns.json 比对。
func TestFixtureSteerEntries(t *testing.T) {
	fxLoad := fixtureStep(t, "kiro-3.8.0/session_load_replay_limit.json", "p4.session_load_after_exit.1")
	fxHist := fixtureStep(t, "kiro-3.8.0/kiro_session_history_with_turns.json", "p1.session_history_before_turn_end_limit100")
	find := func(updates []json.RawMessage, prefix string) json.RawMessage {
		for _, u := range updates {
			if strings.HasPrefix(kiroField(u, "messageId"), prefix) {
				return u
			}
		}
		return nil
	}
	raws := func(msgs []tmsg) []json.RawMessage {
		var out []json.RawMessage
		for _, m := range msgs {
			out = append(out, updateRaw(m))
		}
		return out
	}
	var fxPage struct {
		Updates []json.RawMessage `json:"updates"`
	}
	_ = json.Unmarshal(fxHist.Result, &fxPage)
	fxReplay := raws(replayOnly(fixtureMsgs(fxLoad.Notifications)))
	fxSteer, fxBoundary, fxHistSteer := find(fxReplay, "steer-"), find(fxReplay, "steering_boundary_"), find(fxPage.Updates, "steer-")
	if fxSteer == nil || fxBoundary == nil || fxHistSteer == nil {
		t.Fatal("夹具中应有引导消息与边界标记")
	}

	world := func(edge bool) (*tclient, []json.RawMessage) {
		w := MustWorld(&Scenario{Sessions: []SessionSpec{{SessionID: fixtureSession, Cwd: "/workspace/project", Turns: []TurnSpec{
			{User: &UserSpec{Text: "写文件"}, Steps: []Step{
				{Type: StepTool, Title: "Write hello to acpprobe.txt", Command: "echo hello > acpprobe.txt"},
				{Type: StepSteer, Text: "补充说明", WindowEdge: edge},
				{Type: StepMessage, Text: "好"},
			}},
			{User: &UserSpec{Text: "第二轮"}, Steps: []Step{{Type: StepMessage, Text: "好"}}},
		}}}})
		c := newClient(t, w)
		c.initialize()
		_, during := c.load(fixtureSession, "/workspace/project", 0)
		c.mustCall("session/close", map[string]any{"sessionId": fixtureSession})
		return c, raws(replayOnly(during))
	}
	c, replay := world(false)
	steer, boundary := find(replay, "steer-"), find(replay, "steering_boundary_")
	for _, x := range []struct {
		what     string
		fx, fake json.RawMessage
	}{{"回放中的引导消息", fxSteer, steer}, {"回放中的边界标记", fxBoundary, boundary}} {
		if x.fake == nil {
			t.Fatalf("Fake 的回放中没有%s", x.what)
		}
		if got, want := kiroKeys(x.fake), kiroKeys(x.fx); !equalStrings(got, want) {
			t.Errorf("%s的 _meta.kiro 键 = %v，夹具为 %v", x.what, got, want)
		}
		assertSameShape(t, x.what, x.fx, x.fake)
	}
	steerID := kiroField(steer, "messageId")
	var b struct {
		Content struct {
			Text string `json:"text"`
		} `json:"content"`
		Meta struct {
			Kiro struct {
				SteeringClearedIDs []string `json:"steeringClearedIds"`
			} `json:"kiro"`
		} `json:"_meta"`
	}
	_ = json.Unmarshal(boundary, &b)
	if b.Content.Text != "" || len(b.Meta.Kiro.SteeringClearedIDs) != 1 || b.Meta.Kiro.SteeringClearedIDs[0] != steerID {
		t.Errorf("边界标记的文本应为空、steeringClearedIds 列出 %s：%s", steerID, boundary)
	}
	// firstTurnEnd 返回回放中第一轮 turn_end 的 messageId 与它的下标。
	firstTurnEnd := func(replay []json.RawMessage) (string, int) {
		for i, u := range replay {
			if id := kiroField(u, "messageId"); strings.HasSuffix(id, "-turn-end") {
				return id, i
			}
		}
		t.Fatal("回放中没有 turn_end")
		return "", -1
	}
	turnEnd, at := firstTurnEnd(replay)
	if at+1 >= len(replay) || kiroField(replay[at+1], "messageId") != kiroField(boundary, "messageId") {
		t.Errorf("边界标记应紧跟第一轮的 turn_end")
	}
	var users []string
	for _, u := range replay {
		var v struct {
			SessionUpdate string `json:"sessionUpdate"`
		}
		_ = json.Unmarshal(u, &v)
		if v.SessionUpdate == "user_message_chunk" && kiroField(u, "userMessageTag") != "" {
			users = append(users, kiroField(u, "messageId"))
		}
	}
	if len(users) != 2 {
		t.Fatalf("回放应有两条普通用户消息（带 userMessageTag），实际 %v", users)
	}

	history := func(c *tclient, before string, limit int) ([]json.RawMessage, string) {
		res, _ := c.mustCall("_kiro/session/history", map[string]any{"sessionId": fixtureSession, "beforeMessageId": before, "limit": limit})
		var p struct {
			Updates []json.RawMessage `json:"updates"`
			Oldest  string            `json:"oldestLoadedMessageId"`
		}
		_ = json.Unmarshal(res, &p)
		return p.Updates, p.Oldest
	}
	// 与实测一致：以 turn_end 为游标、limit 为 2 时窗口越过引导消息，从该 Turn 的用户消息开始。
	page, oldest := history(c, turnEnd, 2)
	histSteer := find(page, "steer-")
	if oldest != users[0] || len(page) == 0 || kiroField(page[0], "messageId") != users[0] || histSteer == nil {
		t.Fatalf("history 窗口应从第一轮的用户消息开始并含引导消息：oldest %q，%d 条", oldest, len(page))
	}
	if got, want := kiroKeys(histSteer), kiroKeys(fxHistSteer); !equalStrings(got, want) {
		t.Errorf("history 中引导消息的 _meta.kiro 键 = %v，夹具为 %v", got, want)
	}
	page, _ = history(c, users[1], 100)
	var wantKeys []string
	for _, k := range kiroKeys(fxBoundary) {
		if k != "replay" {
			wantKeys = append(wantKeys, k)
		}
	}
	if hb := find(page, "steering_boundary_"); hb == nil || !equalStrings(kiroKeys(hb), wantKeys) {
		t.Errorf("第二轮之前的 history 应带第一轮的边界标记（不带回放标记，键为 %v）", wantKeys)
	}

	// 回放窗口：没有 WindowEdge 时任何 replayLimit 都不会从引导消息开始；有 WindowEdge 时某些 replayLimit 会。
	starts := func(c *tclient) map[string]bool {
		set := map[string]bool{}
		for limit := 1; limit <= 30; limit++ {
			res, _ := c.load(fixtureSession, "/workspace/project", limit)
			c.mustCall("session/close", map[string]any{"sessionId": fixtureSession})
			var r struct {
				Meta struct {
					ReplayWindow struct {
						OldestLoadedMessageID string `json:"oldestLoadedMessageId"`
					} `json:"replayWindow"`
				} `json:"_meta"`
			}
			_ = json.Unmarshal(res, &r)
			set[r.Meta.ReplayWindow.OldestLoadedMessageID] = true
		}
		return set
	}
	if set := starts(c); set[steerID] {
		t.Errorf("没有 WindowEdge 时回放窗口不应从引导消息开始：%v", set)
	}
	edged, edgedReplay := world(true)
	edgedSteer := kiroField(find(edgedReplay, "steer-"), "messageId")
	if set := starts(edged); !set[edgedSteer] {
		t.Errorf("WindowEdge 的引导消息应能作为回放窗口的起点：%v", set)
	}
	edgedEnd, _ := firstTurnEnd(edgedReplay)
	if page, oldest := history(edged, edgedEnd, 2); oldest != edgedSteer || len(page) == 0 || kiroField(page[0], "messageId") != edgedSteer {
		t.Errorf("WindowEdge 时以 turn_end 为游标、limit 为 2 的 history 应从引导消息开始：oldest %q", oldest)
	}
}

// 覆盖：需求 21.2（Session_Lease 冲突：加载成功、prompt 以 SessionHeldElsewhereError 拒绝且之前没有任何更新）；
// 与 session_prompt_held_elsewhere.json 比对。
func TestFixturePromptHeldElsewhere(t *testing.T) {
	file := "session_prompt_held_elsewhere.json"
	fxLoad := fixtureStep(t, file, "p6.session_load_held")
	fxPrompt := fixtureStep(t, file, "p6.session_prompt_held")
	fxClose := fixtureStep(t, file, "p6.session_close_held")
	w := MustWorld(nil)

	p1 := newClient(t, w)
	p1.initialize()
	sid := p1.newSession("/workspace/project", nil)
	p1.mustCall("session/prompt", textPrompt(sid, "请只回复一个字"))

	p6 := newClient(t, w)
	p6.initialize()
	res, during := p6.load(sid, "/workspace/project", 0)
	assertSameShape(t, "被占用会话的 session/load 响应", fxLoad.Result, res, "$.configOptions", "$.modes", "$._meta.kiro.loadTiming")
	if got, want := kinds(replayOnly(during), false), kinds(replayOnly(fixtureMsgs(fxLoad.Notifications)), false); !equalStrings(got, want) {
		t.Errorf("回放的类型序列 = %v，夹具为 %v", got, want)
	}
	if _, e, _ := p6.call("_kiro/session/rename", map[string]any{"sessionId": sid, "title": "新标题"}); e != nil {
		t.Errorf("会话被占用时重命名应成功：%v", e.Message)
	}
	p6.settle()

	_, e, between := p6.call("session/prompt", textPrompt(sid, "你好"))
	if e == nil {
		t.Fatal("会话被其他实例持有时 prompt 应被拒绝")
	}
	assertSameShape(t, "SessionHeldElsewhereError", fxPrompt.Error, mustJSON(t, e))
	pattern := regexp.MustCompile(`^This session is loaded in another program, prism-plugin-kiro \(pid (\d+)\), which owns its execution\. Close the session there to drive it from here\.$`)
	m := pattern.FindStringSubmatch(e.Message)
	if e.Code != -32000 || m == nil || m[1] != fmt.Sprint(p1.p.Pid()) {
		t.Errorf("错误 = %d %q", e.Code, e.Message)
	}
	if data, _ := e.Data.(map[string]any); data["errorType"] != "SessionHeldElsewhereError" {
		t.Errorf("data.errorType = %v", e.Data)
	}
	for _, msg := range between {
		if msg.Method == "session/update" {
			t.Errorf("被拒的 prompt 之前不应有任何 session/update：%s", msg.kind())
		}
	}
	closeRes, _ := p6.mustCall("session/close", map[string]any{"sessionId": sid})
	assertSameShape(t, "session/close 响应", fxClose.Result, closeRes)

	spans := w.Log().ForProc(p6.p.Name()).Spans(sid)
	if len(spans) != 1 || !strings.Contains(spans[0].Open.Note, "未取得占用") || !spans[0].Closed {
		t.Errorf("p6 的打开记录 = %+v", spans)
	}
}

// 覆盖：需求 21.1（session/set_mode 只推送 config_option_update、session/set_config_option、session/close、
// 重命名与两种删除方法的响应形状）。
func TestFixtureSmallMethods(t *testing.T) {
	setMode := fixtureStep(t, "session_set_mode.json", "p1.session_set_mode")
	setCfg := fixtureStep(t, "session_set_config_option.json", "p1.session_set_config_option")
	rename := fixtureStep(t, "kiro_session_rename.json", "p1.session_rename")
	del := fixtureStep(t, "session_delete.json", "p1.session_delete_b_loaded")
	kdel := fixtureStep(t, "kiro_session_delete.json", "p4.session_delete_a_loaded")
	w := MustWorld(nil)
	c := newClient(t, w)
	c.initialize()
	sid := c.newSession("/workspace/project", nil)
	c.settle()

	res, during := c.mustCall("session/set_mode", map[string]any{"sessionId": sid, "modeId": "quick-spec"})
	assertSameShape(t, "session/set_mode 响应", setMode.Result, res)
	if got, want := kinds(during, true), kinds(fixtureMsgs(setMode.Notifications), true); !equalStrings(got, want) {
		t.Errorf("set_mode 的更新 = %v，夹具为 %v", got, want)
	}
	for _, k := range kinds(during, false) {
		if k == "current_mode_update" {
			t.Errorf("set_mode 不应推送 current_mode_update")
		}
	}

	res, during = c.mustCall("session/set_config_option", map[string]any{"sessionId": sid, "configId": "autopilot", "value": "off"})
	assertSameShape(t, "session/set_config_option 响应", setCfg.Result, res, "$.configOptions[]")
	if got, want := kinds(during, false), kinds(fixtureMsgs(setCfg.Notifications), false); !equalStrings(got, want) {
		t.Errorf("set_config_option 的更新 = %v，夹具为 %v", got, want)
	}

	c.settle()
	res, during = c.mustCall("_kiro/session/rename", map[string]any{"sessionId": sid, "title": "新标题"})
	assertSameShape(t, "_kiro/session/rename 响应", rename.Result, res)
	if got, want := kinds(during, false), kinds(fixtureMsgs(rename.Notifications), false); !equalStrings(got, want) {
		t.Errorf("rename 的通知 = %v，夹具为 %v", got, want)
	}
	for i, m := range fixtureMsgs(rename.Notifications) {
		assertSameShape(t, "rename 通知 "+m.kind(), m.Params, during[i].Params)
	}

	other := c.newSession("/workspace/project", nil)
	c.settle()
	res, during = c.mustCall("session/delete", map[string]any{"sessionId": other})
	assertSameShape(t, "session/delete 响应", del.Result, res)
	if got := kinds(during, false); got[len(got)-1] != "_kiro/sessions/changed" {
		t.Errorf("删除后应推送 _kiro/sessions/changed：%v", got)
	}
	res, _ = c.mustCall("_kiro/session/delete", map[string]any{"sessionId": sid})
	assertSameShape(t, "_kiro/session/delete 响应", kdel.Result, res)
	list, _ := c.mustCall("session/list", map[string]any{})
	if strings.Contains(string(list), sid) || strings.Contains(string(list), other) {
		t.Errorf("删除后 session/list 不应再返回该会话：%s", list)
	}
}

// 覆盖：需求 21.1（session/list 条目的形状）；与 session_list.json 比对。
func TestFixtureSessionList(t *testing.T) {
	fx := fixtureStep(t, "session_list.json", "p1.session_list_approval_pending.page1")
	w := MustWorld(nil)
	c := newClient(t, w)
	c.initialize()
	c.newSession("/workspace/project", nil)
	res, _ := c.mustCall("session/list", map[string]any{})
	assertSameShape(t, "session/list 响应", fx.Result, res, "$._fixtureNote")
}

// 覆盖：需求 21.2（额度用尽：UsageLimitReachedError 在受理之后返回）；与 session_prompt_usage_limit.json 比对。
func TestFixtureUsageLimitAfterAck(t *testing.T) {
	fx := fixtureStep(t, "session_prompt_usage_limit.json", "p1.session_prompt")
	w := MustWorld(&Scenario{Prompt: PromptSpec{Default: &TurnSpec{Error: &ErrorSpec{Preset: PresetUsageLimit}}}})
	c := newClient(t, w)
	c.initialize()
	sid := c.newSession("/workspace/project", nil)
	c.settle()
	_, e, during := c.call("session/prompt", textPrompt(sid, "你好"))
	if e == nil {
		t.Fatal("应返回额度错误")
	}
	assertSameShape(t, "UsageLimitReachedError", fx.Error, mustJSON(t, e))
	var fxErr rpcError
	_ = json.Unmarshal(fx.Error, &fxErr)
	if e.Message != fxErr.Message || e.Code != fxErr.Code {
		t.Errorf("错误 = %d %q", e.Code, e.Message)
	}
	want := collapse(normalizeKinds(kinds(fixtureMsgs(fx.Notifications), true)))
	got := collapse(normalizeKinds(kinds(during, true)))
	if !equalStrings(got, want) {
		t.Errorf("失败 Turn 的更新顺序与夹具不一致：\n  Fake：%v\n  夹具：%v", got, want)
	}
	if got[1] != "user_message_id_assigned" {
		t.Errorf("额度错误应在受理之后返回：%v", got)
	}
	fxBy, fakeBy := updatesByKind(fixtureMsgs(fx.Notifications)), updatesByKind(during)
	for _, kind := range []string{"display_error", "turn_completion", "turn_end", "session_usage"} {
		assertSameShapeList(t, kind, fxBy[kind], fakeBy[kind])
	}
}

func assertSameShapeList(t *testing.T, what string, fixture, fake []json.RawMessage) {
	t.Helper()
	missing, extra := diffShapes(unionShape(fixture), unionShape(fake))
	if len(missing) > 0 || len(extra) > 0 {
		t.Errorf("%s 的形状与夹具不一致：\n  Fake 缺少：%v\n  Fake 多出：%v", what, missing, extra)
	}
}

// 覆盖：需求 21.2（回放中的 Synthetic_Closure）；与 session_load_during_turn.json 比对。
func TestFixtureSyntheticClosure(t *testing.T) {
	fx := fixtureStep(t, "session_load_during_turn.json", "p2.session_load_approval_pending")
	w := MustWorld(&Scenario{Sessions: []SessionSpec{{
		SessionID: fixtureSession, Cwd: "/workspace/project", HeldBy: &HolderSpec{Name: "prism-plugin-kiro", PID: 5560},
		RunningTurn: &TurnSpec{User: &UserSpec{Text: "请执行命令"}, Steps: []Step{{Type: StepTool, Title: "Run Command", Command: "echo hello > acpprobe.txt"}}},
	}}})
	c := newClient(t, w)
	c.initialize()
	_, during := c.load(fixtureSession, "/workspace/project", 0)
	fxReplay, fakeReplay := replayOnly(fixtureMsgs(fx.Notifications)), replayOnly(during)
	// 夹具在审批待处理时加载，回放中另有 pending_interaction；Fake 的预置 Turn 没有审批，比对时去掉它。
	var fxKinds []string
	for _, k := range kinds(fxReplay, false) {
		if k != "session_info_update/pending_interaction" {
			fxKinds = append(fxKinds, k)
		}
	}
	if got := kinds(fakeReplay, false); !equalStrings(got, fxKinds) {
		t.Fatalf("回放的类型序列 = %v，夹具为 %v", got, fxKinds)
	}
	last, prev := updateRaw(fakeReplay[len(fakeReplay)-1]), updateRaw(fakeReplay[len(fakeReplay)-2])
	fxLast, fxPrev := updateRaw(fxReplay[len(fxReplay)-1]), updateRaw(fxReplay[len(fxReplay)-2])
	assertSameShape(t, "合成的 turn_end", fxLast, last)
	assertSameShape(t, "合成的工具结果", fxPrev, prev)
	if kiroField(last, "boundarySource") != "recovered" || !strings.HasSuffix(kiroField(last, "messageId"), "-turn-end-synthetic") {
		t.Errorf("合成的 turn_end = %s", last)
	}
	if !strings.HasSuffix(kiroField(prev, "messageId"), "-result-synthetic") || !strings.Contains(string(prev), syntheticToolOutput) {
		t.Errorf("合成的工具结果 = %s", prev)
	}
}

// 覆盖：需求 21.1、21.2（推测的形状：其他 Stop_Reason、拒绝审批后的工具结果、_session/steer 与认证错误）；
// 与 inferred.json 比对。
func TestFixtureInferred(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "inferred.json"))
	if err != nil {
		t.Fatal(err)
	}
	var inf struct {
		Items struct {
			OtherStopReasons struct {
				Results []struct {
					StopReason string `json:"stopReason"`
				} `json:"results"`
			} `json:"otherStopReasons"`
			ToolCallDenied struct {
				Example struct {
					Update json.RawMessage `json:"update"`
				} `json:"example"`
			} `json:"toolCallDenied"`
			Steer struct {
				Request json.RawMessage   `json:"request"`
				Results []json.RawMessage `json:"results"`
			} `json:"steer"`
			AuthRequired struct {
				Errors []json.RawMessage `json:"errors"`
			} `json:"authRequired"`
		} `json:"items"`
	}
	if err := json.Unmarshal(data, &inf); err != nil {
		t.Fatal(err)
	}
	items := inf.Items

	// 其他 Stop_Reason。
	var queue []TurnSpec
	for _, r := range items.OtherStopReasons.Results {
		queue = append(queue, TurnSpec{StopReason: r.StopReason})
	}
	queue = append(queue, TurnSpec{Steps: []Step{{Type: StepTool, Command: "rm x"}}})
	w := MustWorld(&Scenario{Initialize: InitializeSpec{Steer: true}, Catalog: CatalogSpec{DefaultAutopilot: "off"},
		Prompt: PromptSpec{Queue: queue, Default: &TurnSpec{Steps: []Step{{Type: StepGate, Name: "g"}}}}})
	c := newClient(t, w)
	c.initialize()
	sid := c.newSession("/workspace/project", nil)
	for _, r := range items.OtherStopReasons.Results {
		res, _ := c.mustCall("session/prompt", textPrompt(sid, "x"))
		if string(res) != `{"stopReason":"`+r.StopReason+`"}` {
			t.Errorf("stopReason %s 的响应 = %s", r.StopReason, res)
		}
	}

	// 拒绝审批后的工具结果。
	c.setPermission(func(json.RawMessage) any {
		return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "reject"}}
	})
	_, during := c.mustCall("session/prompt", textPrompt(sid, "删除"))
	var denied json.RawMessage
	for _, m := range during {
		if m.kind() == "tool_call_update" && strings.Contains(string(m.Params), "failureReason") {
			denied = updateRaw(m)
		}
	}
	assertSameShape(t, "拒绝审批后的 tool_call_update", items.ToolCallDenied.Example.Update, denied)

	// _session/steer：没有进行中的 Turn 时不排队，进行中时排队。
	res, _ := c.mustCall("_session/steer", map[string]any{"sessionId": sid, "message": "补充"})
	assertSameShape(t, "steer 未排队的结果", items.Steer.Results[1], res)
	mark := c.mark()
	c.send(map[string]any{"jsonrpc": "2.0", "id": 777, "method": "session/prompt", "params": textPrompt(sid, "开始")})
	c.waitKind(mark, "session_info_update/turn_start")
	var steerReq map[string]any
	_ = json.Unmarshal(items.Steer.Request, &steerReq)
	steerReq["sessionId"] = sid
	res, _ = c.mustCall("_session/steer", steerReq)
	assertSameShape(t, "steer 排队的结果", items.Steer.Results[0], res)
	w.OpenGate("g")

	// 认证错误。
	for i, state := range []string{AuthSignedOut, AuthTokenInvalid, AuthRefreshFailed} {
		e := presetError(&ErrorSpec{Preset: map[string]string{AuthSignedOut: PresetSignInRequired, AuthTokenInvalid: PresetTokenInvalid,
			AuthRefreshFailed: PresetRefreshFailed}[state]})
		assertSameShape(t, "认证错误 "+state, items.AuthRequired.Errors[i], mustJSON(t, e))
		var want rpcError
		_ = json.Unmarshal(items.AuthRequired.Errors[i], &want)
		prefix := strings.SplitN(want.Message, "<", 2)[0]
		if e.Code != want.Code || !strings.HasPrefix(e.Message, prefix) {
			t.Errorf("认证错误 %s = %d %q，夹具为 %d %q", state, e.Code, e.Message, want.Code, want.Message)
		}
	}
}

// 覆盖：需求 21.1（被 session/cancel 中断的 Turn 与图片 prompt 的更新顺序）；
// 与 session_prompt_cancelled.json、session_prompt_image.json 比对。
func TestFixturePromptCancelledAndImage(t *testing.T) {
	fxCancel := fixtureStep(t, "session_prompt_cancelled.json", "p1.session_prompt_cancel")
	fxImage := fixtureStep(t, "session_prompt_image.json", "p1.session_prompt_image")
	w := MustWorld(&Scenario{
		Sessions: []SessionSpec{{SessionID: fixtureSession, Cwd: "/workspace/project", Title: "已有标题"}},
		Prompt: PromptSpec{Rules: []PromptRule{{TextContains: "数数", Turn: TurnSpec{NoLeadingConfigUpdate: true, Steps: []Step{
			{Type: StepThought, Text: "思考中……", Chunks: 3},
			{Type: StepMessage, Text: "1, 2, 3", Chunks: 3},
			{Type: StepWait, Ms: 60000},
		}}}}, Default: &TurnSpec{NoLeadingConfigUpdate: true, Steps: []Step{{Type: StepMessage, Text: "红色"}}}},
	})
	c := newClient(t, w)
	c.initialize()
	c.load(fixtureSession, "/workspace/project", 0)
	c.settle()

	mark := c.mark()
	c.send(map[string]any{"jsonrpc": "2.0", "id": 800, "method": "session/prompt", "params": textPrompt(fixtureSession, "请数数")})
	c.waitKind(mark, "agent_message_chunk")
	c.notify("session/cancel", map[string]any{"sessionId": fixtureSession})
	var resp tmsg
	inbox := c.waitUntil(callTimeout, "cancelled 响应", func(inbox []tmsg, _ bool) bool {
		for _, m := range inbox[mark:] {
			if m.isResponse() && string(m.ID) == "800" {
				resp = m
				return true
			}
		}
		return false
	})
	assertSameShape(t, "中断的 prompt 响应", fxCancel.Result, resp.Result)
	want := collapse(normalizeKinds(kinds(fixtureMsgs(fxCancel.Notifications), true)))
	got := collapse(normalizeKinds(kinds(inbox[mark:resp.seq], true)))
	if !equalStrings(got, want) {
		t.Errorf("中断的 Turn 的更新顺序与夹具不一致：\n  Fake：%v\n  夹具：%v", got, want)
	}
	fxBy, fakeBy := updatesByKind(fixtureMsgs(fxCancel.Notifications)), updatesByKind(inbox[mark:resp.seq])
	for _, kind := range []string{"agent_thought_chunk", "turn_completion", "turn_end"} {
		assertSameShapeList(t, "中断的 Turn 的 "+kind, fxBy[kind], fakeBy[kind])
	}

	// 夹具的请求含占位的图片数据，这里换成真实的 base64 后原样发送。
	var req struct {
		Prompt []map[string]any `json:"prompt"`
	}
	_ = json.Unmarshal(fxImage.Request, &req)
	for _, b := range req.Prompt {
		if b["type"] == "image" {
			b["data"] = onePixelPNG
		}
	}
	c.settle()
	res, during := c.mustCall("session/prompt", map[string]any{"sessionId": fixtureSession, "prompt": req.Prompt})
	assertSameShape(t, "图片 prompt 的响应", fxImage.Result, res)
	want = collapse(normalizeKinds(kinds(fixtureMsgs(fxImage.Notifications), true)))
	got = collapse(normalizeKinds(kinds(during, true)))
	if !equalStrings(got, want) {
		t.Errorf("图片 prompt 的更新顺序与夹具不一致：\n  Fake：%v\n  夹具：%v", got, want)
	}
}
