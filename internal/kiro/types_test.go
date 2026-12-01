package kiro

// 本文件用 conformance/fakeacp/testdata 中的实测夹具（Kiro CLI 3.7.0，已脱敏）检查 types.go 的字段与
// docs/CONTRACT.md 一致：Initialize_Result、session/new 与 session/load 的响应、审批请求、各类 session/update
// 与 _kiro/session/history 的响应。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// clientTestFixture 是实测夹具的结构（docs/CONTRACT.md 的“夹具清单与格式”）。
type clientTestFixture struct {
	Exchanges []struct {
		Step                       string            `json:"step"`
		Kind                       string            `json:"kind"`
		Request                    json.RawMessage   `json:"request"`
		Result                     json.RawMessage   `json:"result"`
		Notifications              []json.RawMessage `json:"notifications"`
		NotificationsAfterResponse []json.RawMessage `json:"notificationsAfterResponse"`
	} `json:"exchanges"`
}

func clientTestLoadFixture(t *testing.T, name string) clientTestFixture {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "conformance", "fakeacp", "testdata", name))
	if err != nil {
		t.Fatalf("读取夹具 %s 失败：%v", name, err)
	}
	var f clientTestFixture
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatalf("解析夹具 %s 失败：%v", name, err)
	}
	if len(f.Exchanges) == 0 {
		t.Fatalf("夹具 %s 没有 exchanges", name)
	}
	return f
}

// result 返回指定步骤的响应。
func (f clientTestFixture) result(t *testing.T, step string) json.RawMessage {
	t.Helper()
	for _, e := range f.Exchanges {
		if e.Step == step {
			return e.Result
		}
	}
	t.Fatalf("夹具中没有步骤 %s", step)
	return nil
}

// updates 按出现顺序解码夹具中全部 session/update 通知。
func (f clientTestFixture) updates(t *testing.T) []clientTestUpdate {
	t.Helper()
	var out []clientTestUpdate
	for _, e := range f.Exchanges {
		for _, raw := range append(append([]json.RawMessage(nil), e.Notifications...), e.NotificationsAfterResponse...) {
			var n struct {
				Method string `json:"method"`
				Params struct {
					SessionID string        `json:"sessionId"`
					Update    SessionUpdate `json:"update"`
				} `json:"params"`
			}
			if err := decodeLenient(raw, &n); err != nil {
				t.Fatalf("解析通知失败：%v", err)
			}
			if n.Method == MethodSessionUpdate {
				out = append(out, clientTestUpdate{n.Params.SessionID, n.Params.Update})
			}
		}
	}
	return out
}

// 覆盖：需求 5.6、9.3、16.2（按实测夹具解码 Initialize_Result（没有 agentInfo，能力与 Extension_Method_List 决定可调用
// 的方法）、session/new 与带 replayLimit 的 session/load 响应（modes、configOptions、_meta.replayWindow），以及
// session/request_permission 的参数（toolCall、Permission_Option 与 _meta.kiro）
func TestClientTypesDecodeFixtures(t *testing.T) {
	var init InitializeResult
	if err := decodeLenient(clientTestLoadFixture(t, "initialize.json").result(t, "p1.initialize"), &init); err != nil {
		t.Fatalf("解码 Initialize_Result 失败：%v", err)
	}
	if init.ProtocolVersion != 1 || !init.AgentCapabilities.LoadSession || !init.SupportsImagePrompt() || len(init.AuthMethods) != 2 {
		t.Errorf("Initialize_Result = %+v", init)
	}
	for _, m := range []string{MethodSessionList, MethodSessionLoad, MethodSessionClose, MethodSessionDelete, MethodSessionNew,
		MethodSessionPrompt, MethodKiroSessionHistory, MethodKiroSessionRename, MethodKiroSessionDelete} {
		if !init.Advertises(m) {
			t.Errorf("实测公布了 %s", m)
		}
	}
	for _, m := range []string{MethodSessionSteer, "session/resume", "_kiro/session/unknown"} {
		if init.Advertises(m) {
			t.Errorf("实测没有公布 %s", m)
		}
	}
	if n := len(init.ExtensionMethods()); n != 55 {
		t.Errorf("Extension_Method_List 实测 55 个，解码得到 %d 个", n)
	}

	var created SessionConfig
	if err := decodeLenient(clientTestLoadFixture(t, "session_new.json").result(t, "p1.session_new"), &created); err != nil {
		t.Fatalf("解码 session/new 响应失败：%v", err)
	}
	if created.SessionID != "sess_00000001-0000-4000-8000-000000000001" || created.Modes == nil || created.Modes.CurrentModeID != "vibe" {
		t.Errorf("session/new 响应 = %+v", created)
	}
	byID := map[string]ConfigOption{}
	for _, o := range created.ConfigOptions {
		byID[o.ID] = o
	}
	if o := byID[ConfigIDMode]; o.Category != ConfigCategoryMode || o.CurrentValue != "vibe" || len(o.Options) < 3 {
		t.Errorf("mode 配置项 = %+v", o)
	}
	if o := byID[ConfigIDModel]; o.Category != "model" || o.CurrentValue != "auto" {
		t.Errorf("model 配置项 = %+v", o)
	}
	if o := byID[ConfigIDAutopilot]; o.CurrentValue != "on" || len(o.Options) != 2 {
		t.Errorf("autopilot 配置项 = %+v", o)
	}
	if _, ok := byID[ConfigIDEffortLevel]; ok {
		t.Errorf("3.7.0 没有 effortLevel 配置项")
	}

	var loaded loadSessionResponse
	if err := decodeLenient(clientTestLoadFixture(t, "session_load_replay_limit.json").result(t, "p4.session_load_after_exit.1"), &loaded); err != nil {
		t.Fatalf("解码 session/load 响应失败：%v", err)
	}
	if w := loaded.Meta.ReplayWindow; w == nil || !w.HasMore || w.RemainingOlder != 1 || w.OldestLoadedMessageID != "4beb3eb1-ff66-4674-8524-ee426f77bd4b" {
		t.Errorf("replayWindow = %+v", w)
	}
	if loaded.Modes == nil || len(loaded.ConfigOptions) == 0 {
		t.Errorf("session/load 响应缺少 modes 或 configOptions")
	}

	var w wirePermissionRequest
	if err := decodeLenient(clientTestLoadFixture(t, "session_request_permission.json").Exchanges[0].Request, &w); err != nil {
		t.Fatalf("解码审批请求失败：%v", err)
	}
	req := w.approval("perm-test-1")
	if req.RequestID != "perm-test-1" || req.SessionID != "sess_00000001-0000-4000-8000-000000000001" ||
		req.ToolCall.ToolCallID != "run_command_toolu_bdrk_01Atuv7tp5Zx9Q8x2NQ5y8EB" || req.ToolCall.Title != "echo hello > acpprobe.txt" ||
		req.Command != "echo hello > acpprobe.txt" || req.ToolID != "run_command" {
		t.Errorf("审批请求 = %+v", req)
	}
	wantKinds := []string{PermissionAllowOnce, PermissionAllowAlways, PermissionRejectOnce, PermissionRejectAlways}
	if len(req.Options) != len(wantKinds) {
		t.Fatalf("选项 = %+v", req.Options)
	}
	for i, k := range wantKinds {
		if req.Options[i].Kind != k || req.Options[i].OptionID == "" || req.Options[i].Name == "" {
			t.Errorf("第 %d 个选项 = %+v", i+1, req.Options[i])
		}
	}
}

// 覆盖：需求 5.5、5.8、13.5、17.11（按实测夹具解码 session/update：session_info_update 的 kind、messageId、
// boundarySource 与 userMessageId；消息片段的内容块；工具调用的 toolCallId、标题、种类、状态与输出；回放标记；
// 合成收尾可由 boundarySource 为 recovered 与以 -synthetic 结尾的 messageId 识别；受理判定只认表明受理的实时更新）
func TestClientTypesDecodeUpdates(t *testing.T) {
	live := clientTestLoadFixture(t, "session_prompt_end_turn.json").updates(t)
	seen := map[string]bool{}
	for _, u := range live {
		k := u.update.SessionUpdate
		if ik := u.update.InfoKind(); ik != "" {
			k += "/" + ik
		}
		seen[k] = true
		switch k {
		case UpdateSessionInfo + "/" + InfoUserMessageIDAssigned:
			if u.update.Meta.Kiro.UserMessageID == "" || !u.update.AcknowledgesPrompt() {
				t.Errorf("user_message_id_assigned = %+v", u.update)
			}
		case UpdateSessionInfo + "/" + InfoTurnStart:
			if u.update.Meta.Kiro.BoundarySource != BoundaryObserved || !strings.HasSuffix(u.update.Meta.Kiro.MessageID, "-turn-start") {
				t.Errorf("turn_start = %+v", u.update.Meta.Kiro)
			}
		case UpdateSessionInfo + "/" + InfoTurnEnd:
			if u.update.Meta.Kiro.StopReason != StopReasonEndTurn || u.update.AcknowledgesPrompt() {
				t.Errorf("turn_end = %+v", u.update.Meta.Kiro)
			}
		case UpdateSessionInfo + "/" + InfoContextUsage, UpdateConfigOption, UpdateAvailableCommands:
			if u.update.AcknowledgesPrompt() {
				t.Errorf("%s 不算受理", k)
			}
		case UpdateAgentMessageChunk:
			if u.update.Content == nil || u.update.Content.Type != ContentTypeText || u.update.Content.Text == "" || !u.update.AcknowledgesPrompt() {
				t.Errorf("agent_message_chunk = %+v", u.update)
			}
		case UpdateToolCall:
			if !strings.HasPrefix(u.update.ToolCallID, "run_command_") || u.update.Title == "" || u.update.Kind != "execute" || u.update.Status != "pending" {
				t.Errorf("tool_call = %+v", u.update)
			}
		case UpdateToolCallUpdate:
			if u.update.Status == "completed" && (len(u.update.ToolContent) == 0 || u.update.ToolContent[0].Content == nil || len(u.update.RawOutput) == 0) {
				t.Errorf("完成的 tool_call_update 应带输出：%+v", u.update)
			}
		}
		if u.sessionID != "sess_00000001-0000-4000-8000-000000000001" || u.update.IsReplay() {
			t.Errorf("实时更新 = %+v", u)
		}
	}
	for _, k := range []string{UpdateSessionInfo + "/" + InfoUserMessageIDAssigned, UpdateSessionInfo + "/" + InfoTurnStart,
		UpdateSessionInfo + "/" + InfoTurnEnd, UpdateAgentMessageChunk, UpdateToolCall, UpdateToolCallUpdate, UpdateConfigOption} {
		if !seen[k] {
			t.Errorf("夹具中应有 %s", k)
		}
	}

	var replayed, synthetic int
	for _, u := range clientTestLoadFixture(t, "session_load_during_turn.json").updates(t) {
		if !u.update.IsReplay() {
			continue
		}
		replayed++
		if u.update.AcknowledgesPrompt() {
			t.Errorf("回放更新不算受理：%+v", u.update)
		}
		kiro := u.update.Meta.Kiro
		if kiro.BoundarySource == BoundaryRecovered || strings.HasSuffix(kiro.MessageID, "-synthetic") {
			synthetic++
			if u.update.SessionUpdate == UpdateToolCallUpdate && u.update.Status != "failed" {
				t.Errorf("合成的工具结果应为 failed：%+v", u.update)
			}
			if u.update.InfoKind() == InfoTurnEnd && (kiro.BoundarySource != BoundaryRecovered || kiro.StopReason != StopReasonCancelled) {
				t.Errorf("合成的 turn_end = %+v", kiro)
			}
		}
	}
	if replayed == 0 || synthetic == 0 {
		t.Errorf("回放 %d 条，合成收尾 %d 条：都应大于 0", replayed, synthetic)
	}

	var page HistoryPage
	history := clientTestLoadFixture(t, "kiro_session_history_with_turns.json")
	if err := decodeLenient(history.result(t, "p1.session_history_before_turn_end.limit2.page1"), &page); err != nil {
		t.Fatalf("解码 history 响应失败：%v", err)
	}
	if !page.HasMore || page.OldestLoadedMessageID != "4beb3eb1-ff66-4674-8524-ee426f77bd4b" || len(page.Updates) == 0 {
		t.Errorf("history 响应 = %+v", page)
	}
	var withID int
	for _, u := range page.Updates {
		if u.IsReplay() {
			t.Errorf("history 的更新不带回放标记：%+v", u)
		}
		if u.Meta.Kiro.MessageID != "" {
			withID++
		}
		if u.SessionUpdate == UpdateUserMessageChunk && (u.Content == nil || u.Meta.Kiro.MessageID == "") {
			t.Errorf("history 中的用户消息应带内容块与 messageId：%+v", u)
		}
	}
	if withID == 0 {
		t.Errorf("history 的更新应带可作游标的 messageId")
	}
}

// 覆盖：需求 5.5、17.3（按 Kiro CLI 3.8.0 的实测夹具解码经 _session/steer 投递的用户消息：引导消息与边界标记的 source
// 都为 steer、都没有 userMessageTag；边界标记的文本为空、steeringClearedIds 列出引导消息；普通用户消息与 history 中的
// 引导消息照常识别；source 或 steeringClearedIds 的类型不符时其余字段照常解码）
func TestClientTypesDecodeSteer(t *testing.T) {
	const steerID = "steer-fd5238cf-9d0d-47ec-9879-bb134397cea8"
	var users, steers, boundaries int
	for _, u := range clientTestLoadFixture(t, "kiro-3.8.0/session_load_replay_limit.json").updates(t) {
		up := u.update
		k := up.Meta.Kiro
		if up.SessionUpdate != UpdateUserMessageChunk {
			if up.IsSteer() || up.IsSteeringBoundary() {
				t.Errorf("只有 user_message_chunk 可能是引导消息：%+v", up)
			}
			continue
		}
		switch {
		case up.IsSteeringBoundary():
			boundaries++
			if !up.IsSteer() || !strings.HasPrefix(k.MessageID, SteeringBoundaryPrefix) || len(k.SteeringClearedIDs) != 1 ||
				k.SteeringClearedIDs[0] != steerID || k.UserMessageTag != "" || up.Content == nil || up.Content.Text != "" {
				t.Errorf("引导边界标记 = %+v，内容 %+v", k, up.Content)
			}
		case up.IsSteer():
			steers++
			if k.MessageID != steerID || k.UserMessageTag != "" || !k.Replay || up.Content == nil || up.Content.Text == "" {
				t.Errorf("引导消息 = %+v，内容 %+v", k, up.Content)
			}
		default:
			users++
			if k.Source != "" || k.UserMessageTag == "" {
				t.Errorf("普通用户消息 = %+v", k)
			}
		}
	}
	if users != 1 || steers != 1 || boundaries != 1 {
		t.Fatalf("回放中普通用户消息、引导消息与边界标记应各 1 条，实际 %d、%d、%d", users, steers, boundaries)
	}

	var page HistoryPage
	history := clientTestLoadFixture(t, "kiro-3.8.0/kiro_session_history_with_turns.json")
	if err := decodeLenient(history.result(t, "p1.session_history_before_turn_end_limit100"), &page); err != nil {
		t.Fatalf("解码 history 响应失败：%v", err)
	}
	steers = 0
	for _, u := range page.Updates {
		if u.IsSteer() {
			steers++
			if u.IsSteeringBoundary() || u.IsReplay() || u.Meta.Kiro.MessageID != steerID {
				t.Errorf("history 中的引导消息 = %+v", u.Meta.Kiro)
			}
		}
	}
	if steers != 1 {
		t.Errorf("history 中应有 1 条引导消息，实际 %d 条", steers)
	}

	var u SessionUpdate
	raw := `{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":""},"_meta":{"kiro":{"messageId":"steering_boundary_1","source":"steer","steeringClearedIds":"steer-1","futureKey":{"x":1}}}}`
	if err := decodeLenient([]byte(raw), &u); err != nil {
		t.Fatalf("字段类型不符时应宽松解码：%v", err)
	}
	if !u.IsSteeringBoundary() || u.Meta.Kiro.SteeringClearedIDs != nil || u.Meta.Kiro.MessageID != "steering_boundary_1" || u.Content == nil {
		t.Errorf("steeringClearedIds 类型不符时按 messageId 仍应识别为边界标记：%+v", u)
	}
	u = SessionUpdate{}
	raw = `{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"补充"},"_meta":{"kiro":{"messageId":"steer-1","source":7,"timestamp":"2026-12-01T05:46:40.446Z"}}}`
	if err := decodeLenient([]byte(raw), &u); err != nil {
		t.Fatalf("字段类型不符时应宽松解码：%v", err)
	}
	if u.IsSteer() || u.Meta.Kiro.MessageID != "steer-1" || u.Meta.Kiro.Timestamp == "" || u.Content == nil || u.Content.Text != "补充" {
		t.Errorf("source 类型不符时该字段为空、其余字段照常解码：%+v", u)
	}
}

// 覆盖：需求 5.5（未知的 sessionUpdate 类型与字段一律忽略；字段类型与预期不符时保留其余字段；content 形状不符时忽略 content）
func TestClientTypesDecodeTolerance(t *testing.T) {
	var u SessionUpdate
	raw := `{"sessionUpdate":"tool_call","toolCallId":"run_1","title":42,"status":"pending","content":{"type":"text"},"futureField":{"x":1},"_meta":{"kiro":{"replay":true,"kind":7}}}`
	if err := decodeLenient([]byte(raw), &u); err != nil {
		t.Fatalf("字段类型不符时应宽松解码：%v", err)
	}
	if u.SessionUpdate != UpdateToolCall || u.ToolCallID != "run_1" || u.Status != "pending" || u.Title != "" || !u.IsReplay() || u.ToolContent != nil {
		t.Errorf("宽松解码结果 = %+v", u)
	}
	if err := json.Unmarshal([]byte(`{"sessionUpdate":"brand_new_update","whatever":[1,2,3]}`), &u); err != nil || u.SessionUpdate != "brand_new_update" {
		t.Errorf("未知类型应原样解码：%+v, %v", u, err)
	}
	var caps SessionCapabilities
	if err := json.Unmarshal([]byte(`{"list":{},"close":{"_meta":{"x":1}},"delete":null,"fork":false}`), &caps); err != nil {
		t.Fatal(err)
	}
	if !caps.List || !caps.Close || caps.Delete || caps.Fork || caps.Resume {
		t.Errorf("能力 = %+v：键存在且不为 null、false 时才算公布", caps)
	}
}
