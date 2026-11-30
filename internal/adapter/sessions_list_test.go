package adapter

// 本文件测试 sessions.go 的 adapter.listSessions、adapter.attachSession 与 controlSession 的 conversation.select（任务
// 18.1）：分页读取、remote 会话被排除、字段映射、Active 判定与 Metadata 的运行状态 status（含插件的 Active_Turn 与待处理
// 审批）、选择与挂载的成功和过期目标、session/list 出错，以及全程不加载会话。测试辅助以 sessionsTest 开头。

import (
	"context"
	"encoding/json"
	"maps"
	"strings"
	"testing"
	"time"
	"unicode"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

// sessionsTestOnlyList 断言 mark 之后插件只向 Kiro CLI 发了 session/list（没有 session/load 或其他请求与通知），返回
// session/list 的次数。
func sessionsTestOnlyList(t *testing.T, h *harness, mark int64, what string) int {
	t.Helper()
	n := 0
	for _, r := range h.requestsSince(mark) {
		if r.Method != kiro.MethodSessionList {
			t.Errorf("%s 只应调用 session/list，Fake 还收到了 %s", what, r.Method)
			continue
		}
		n++
	}
	return n
}

// sessionsTestByID 按 NativeSessionID 索引 hints；同一会话出现多次时测试失败。
func sessionsTestByID(t *testing.T, hints []pluginbridge.NativeSessionHint) map[string]pluginbridge.NativeSessionHint {
	t.Helper()
	out := make(map[string]pluginbridge.NativeSessionHint, len(hints))
	for _, hint := range hints {
		if _, dup := out[hint.NativeSessionID]; dup {
			t.Errorf("listSessions 重复返回了会话 %s", hint.NativeSessionID)
		}
		out[hint.NativeSessionID] = hint
	}
	return out
}

// sessionsTestHasHan 报告 s 是否含汉字（错误消息是中文）。
func sessionsTestHasHan(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

// sessionsTestList 调用 ListSessions，出错时测试失败。
func sessionsTestList(t *testing.T, h *harness) []pluginbridge.NativeSessionHint {
	t.Helper()
	hints, err := h.a.ListSessions(h.reqCtx())
	if err != nil {
		t.Fatalf("ListSessions 失败：%v", err)
	}
	return hints
}

// sessionsTestHubStatus 对应 Hub 0.1.24 的会话目录读取运行状态的方式（internal/bridge/conversation_index.go 的
// conversationStatusFromHint 与 normalizeConversationIndexStatus）：取 Metadata 的 status，为空时取 task_status，
// 归一为 waiting_approval、running 或 idle。Hub 不读 Active。
func sessionsTestHubStatus(hint pluginbridge.NativeSessionHint) string {
	value := strings.TrimSpace(hint.Metadata["status"])
	if value == "" {
		value = strings.TrimSpace(hint.Metadata["task_status"])
	}
	switch strings.ToLower(value) {
	case "waiting_approval":
		return "waiting_approval"
	case "running", "waiting":
		return "running"
	default:
		return "idle"
	}
}

// sessionsTestExpectStatus 断言 hint 的 Metadata.status 为 want（为空表示没有该键），且 Hub 归一后的状态与之一致
// （没有该键时为 idle）。
func sessionsTestExpectStatus(t *testing.T, what string, hint pluginbridge.NativeSessionHint, want string) {
	t.Helper()
	got, ok := hint.Metadata[sessionsMetaStatus]
	if want == "" {
		if ok {
			t.Errorf("%s：Metadata 不应带 status，实际为 %q", what, got)
		}
	} else if got != want {
		t.Errorf("%s：Metadata.status 应为 %q，实际为 %q（有该键：%v）", what, want, got, ok)
	}
	wantHub := want
	if wantHub == "" {
		wantHub = "idle"
	}
	if hub := sessionsTestHubStatus(hint); hub != wantHub {
		t.Errorf("%s：Hub 归一后的状态应为 %s，实际为 %s", what, wantHub, hub)
	}
}

// 覆盖：需求 8.1、8.2、8.3、8.4、8.5、8.10（不带 cwd 调用 session/list 并沿 nextCursor 读完 3 页；只列出 source 为 local
// 的会话、排除 remote 会话；NativeSessionID 与 NativeThreadID 为 sessionId，Cwd、Title、LastActivityAt 取自会话，
// Metadata 含 agent_mode 与 source；没有插件 Turn 时 Active 只在 status 为 in_progress、waiting_on_user 时为 true，
// 这两种会话的 Metadata 另带 Hub 读取的运行状态 running（设计决定 D13：waiting_on_user 不显示为待审批），其他 status
// 不带；session/list 不区分创建会话的客户端，Kiro IDE 与 Kiro CLI 创建的会话同样列出；全程只调用 session/list）
func TestSessionsListConformance(t *testing.T) {
	sc := harnessConformanceScenario(t)
	h := harnessNew(t, sc)
	mark := h.mark()
	hints := sessionsTestList(t, h)

	var calls []fakeacp.Record
	for _, r := range h.requestsSince(mark) {
		if r.Method == kiro.MethodSessionList {
			calls = append(calls, r)
		}
	}
	if len(calls) != 3 {
		t.Fatalf("场景的会话分 3 页返回，listSessions 应调用 session/list 3 次，实际 %d 次", len(calls))
	}
	for i, c := range calls {
		var p map[string]json.RawMessage
		if err := json.Unmarshal(c.Params, &p); err != nil {
			t.Fatalf("第 %d 次 session/list 的参数无法解析：%s", i+1, c.Params)
		}
		if _, ok := p["cwd"]; ok {
			t.Errorf("session/list 不应带 cwd（需求 8.1）：%s", c.Params)
		}
		if _, ok := p["cursor"]; ok != (i > 0) {
			t.Errorf("第 %d 次 session/list 的参数为 %s：第一页不带 cursor，之后的每页带上一页的 nextCursor", i+1, c.Params)
		}
	}
	if n := sessionsTestOnlyList(t, h, mark, "listSessions"); n != 3 {
		t.Errorf("session/list 的次数 = %d", n)
	}

	byID := sessionsTestByID(t, hints)
	var wantOrder []string
	for _, spec := range sc.Sessions {
		hint, ok := byID[spec.SessionID]
		if spec.Source == "remote" {
			if ok {
				t.Errorf("来源为 remote 的会话 %s 不应出现在 listSessions 中（需求 8.2）", spec.SessionID)
			}
			continue
		}
		wantOrder = append(wantOrder, spec.SessionID)
		if !ok {
			t.Errorf("listSessions 缺少本机会话 %s（需求 8.1、8.5）", spec.SessionID)
			continue
		}
		updated, err := time.Parse(time.RFC3339Nano, spec.UpdatedAt)
		if err != nil {
			t.Fatalf("场景中会话 %s 的 updatedAt 无法解析：%v", spec.SessionID, err)
		}
		if hint.PluginID != PluginID || hint.NativeThreadID != spec.SessionID || hint.Cwd != spec.Cwd || hint.Title != spec.Title ||
			!hint.LastActivityAt.Equal(updated) {
			t.Errorf("会话 %s 的映射不正确（需求 8.2）：%+v", spec.SessionID, hint)
		}
		wantMeta := map[string]string{"agent_mode": spec.Mode, "source": "local"}
		switch spec.Status {
		case "in_progress", "waiting_on_user":
			// waiting_on_user 可能来自其他 Kiro 客户端，Prism 处理不了那边的等待，只显示为运行中（设计决定 D13）。
			wantMeta["status"] = "running"
		}
		if !maps.Equal(hint.Metadata, wantMeta) {
			t.Errorf("会话 %s 的 Metadata = %v，应为 %v（需求 8.3）", spec.SessionID, hint.Metadata, wantMeta)
		}
		sessionsTestExpectStatus(t, "status 为 "+spec.Status+" 的会话 "+spec.SessionID, hint, wantMeta["status"])
		wantActive := spec.Status == "in_progress" || spec.Status == "waiting_on_user"
		if hint.Active != wantActive {
			t.Errorf("会话 %s 的 status 为 %q，Active 应为 %v（需求 8.4），实际为 %v", spec.SessionID, spec.Status, wantActive, hint.Active)
		}
	}
	if len(hints) != len(wantOrder) {
		t.Fatalf("listSessions 应返回 %d 个本机会话，实际 %d 个", len(wantOrder), len(hints))
	}
	for i, hint := range hints {
		if hint.NativeSessionID != wantOrder[i] {
			t.Errorf("第 %d 个会话为 %s，应保持 session/list 的顺序（%s）", i+1, hint.NativeSessionID, wantOrder[i])
		}
	}
	if spans := h.log().Spans(""); len(spans) > 0 {
		t.Errorf("listSessions 不应打开任何会话（需求 8.10），Fake 记录了 %+v", spans)
	}
}

// 覆盖：需求 8.4、8.10（插件发起的 Active_Turn 使 Active 为 true、Metadata.status 为 running，即使 session/list 的 status
// 仍为 idle；Turn 结束后恢复为 false、不带 status；idle 与未知的 status 不算活动；listSessions 只调用 session/list）
func TestSessionsListActiveTurn(t *testing.T) {
	const busy, idle, unknown = "sess_sessions-busy", "sess_sessions-idle", "sess_sessions-unknown"
	sc := harnessSessionScenario(busy, idle, unknown)
	sc.Sessions[2].Status = "paused" // Kiro 没有的 status
	// busy 会话的 prompt 推迟 15 秒才受理：这期间插件已登记 Active_Turn，而 Fake 的 status 仍为 idle（受理时才改为
	// in_progress），因此 Active 只能来自插件的 Active_Turn。
	sc.Prompt.Rules = []fakeacp.PromptRule{{SessionID: busy, Turn: fakeacp.TurnSpec{AckDelayMs: 15_000}}}
	h := harnessNew(t, sc)

	ctx, cancel := context.WithTimeout(h.ctx, time.Second)
	turn, err := h.sm.Prompt(ctx, kiro.PromptParams{SessionID: busy, Cwd: h.cwdOf(busy), Prompt: []kiro.ContentBlock{kiro.TextBlock("推迟受理的任务")}})
	cancel()
	if err != nil {
		t.Fatalf("经 SessionManager 发起 Turn 失败：%v", err)
	}
	if turn.IsAcked() {
		t.Fatal("Fake 推迟了受理，此时 Turn 不应已受理")
	}
	if _, ok := h.sm.ActiveTurn(busy); !ok {
		t.Fatal("插件应已在 busy 会话上登记 Active_Turn")
	}

	mark := h.mark()
	byID := sessionsTestByID(t, sessionsTestList(t, h))
	if rec, ok := h.a.cachedSession(busy); !ok || rec.Status != "idle" {
		t.Fatalf("此时 session/list 报告的 status 应仍为 idle，实际为 %+v", rec)
	}
	if !byID[busy].Active {
		t.Error("插件在会话上有 Active_Turn 时 Active 应为 true（需求 8.4）")
	}
	if byID[idle].Active || byID[unknown].Active {
		t.Errorf("status 为 idle 或未知值且没有插件 Turn 的会话 Active 应为 false：%v、%v", byID[idle].Active, byID[unknown].Active)
	}
	sessionsTestExpectStatus(t, "插件有 Active_Turn 的会话", byID[busy], statusRunning)
	sessionsTestExpectStatus(t, "status 为 idle 的会话", byID[idle], "")
	sessionsTestExpectStatus(t, "status 为未知值的会话", byID[unknown], "")
	if n := sessionsTestOnlyList(t, h, mark, "listSessions"); n != 1 {
		t.Errorf("listSessions 应调用 session/list 1 次，实际 %d 次", n)
	}

	if interrupted, err := h.sm.Interrupt(h.reqCtx(), busy); err != nil || !interrupted {
		t.Fatalf("中断 busy 会话的 Turn 失败：%v（%v）", err, interrupted)
	}
	h.waitTurn(turn)
	if _, ok := h.sm.ActiveTurn(busy); ok {
		t.Fatal("Turn 结束后不应再有 Active_Turn")
	}
	byID = sessionsTestByID(t, sessionsTestList(t, h))
	if hint, ok := byID[busy]; !ok || hint.Active {
		t.Errorf("Turn 结束且 status 为 idle 后 Active 应为 false：%+v", hint)
	}
	sessionsTestExpectStatus(t, "Turn 结束后的会话", byID[busy], "")
}

// 覆盖：需求 8.4、16.3（会话列表的运行状态与 Detail_Snapshot 一致：插件在会话上有待处理的审批时 Metadata.status 为
// waiting_approval，即使 session/list 报告的 status 为 in_progress；审批处理之后 Turn 仍在进行，status 为 running；Turn
// 结束后不带 status，Active 恢复为 false）
func TestSessionsListPendingApproval(t *testing.T) {
	const id, gate = "sess_sessions-approval", "sessions-approval-gate"
	params, err := json.Marshal(map[string]any{
		"sessionId": id,
		"toolCall":  map[string]any{"toolCallId": "tooluse_sessions-approval", "title": "echo approval", "status": "pending"},
		"options": []map[string]any{
			{"optionId": "accept", "name": "Allow", "kind": "allow_once"},
			{"optionId": "reject", "name": "Reject", "kind": "reject_once"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	sc := harnessSessionScenario(id)
	// 先发一个审批请求（Fake 不等待回复，它报告的 status 保持 in_progress），再停在闸门处，Turn 一直进行到打开闸门。
	sc.Prompt.Rules = []fakeacp.PromptRule{{SessionID: id, Turn: fakeacp.TurnSpec{Steps: []fakeacp.Step{
		{Type: fakeacp.StepRequest, Method: kiro.MethodRequestPermission, Params: params},
		{Type: fakeacp.StepGate, Name: gate},
		{Type: fakeacp.StepMessage, Text: "处理完毕"},
	}}}}
	h := harnessNew(t, sc)
	turn := h.prompt(id, "需要审批的任务")
	h.eventually("审批进入待处理", func() bool { return len(h.sm.PendingApprovals(id)) == 1 })

	hint := sessionsTestByID(t, sessionsTestList(t, h))[id]
	if rec, ok := h.a.cachedSession(id); !ok || rec.Status != "in_progress" {
		t.Fatalf("此时 session/list 报告的 status 应为 in_progress，实际为 %+v", rec)
	}
	if !hint.Active {
		t.Error("有待处理审批的会话 Active 应为 true")
	}
	sessionsTestExpectStatus(t, "有待处理审批的会话", hint, statusWaitingApproval)

	ap := h.sm.PendingApprovals(id)[0]
	if err := h.sm.ResolveApproval(h.reqCtx(), ap.RequestID, "accept"); err != nil {
		t.Fatalf("回复审批失败：%v", err)
	}
	hint = sessionsTestByID(t, sessionsTestList(t, h))[id]
	if !hint.Active {
		t.Error("审批处理之后 Turn 仍在进行，Active 应为 true")
	}
	sessionsTestExpectStatus(t, "审批处理之后仍在运行的会话", hint, statusRunning)

	h.world.OpenGate(gate)
	h.waitTurn(turn)
	hint = sessionsTestByID(t, sessionsTestList(t, h))[id]
	if hint.Active {
		t.Error("Turn 结束后 Active 应为 false")
	}
	sessionsTestExpectStatus(t, "Turn 结束后的会话", hint, "")
}

// 覆盖：需求 8.7、8.8、8.9、8.10（attachSession 返回 NativeSessionID 与请求一致、Cwd 为 session/list 记录的工作目录的
// NativeSession；conversation.select 返回 OK、ThreadID 为 sessionId、Details.selected 为 true；会话不存在或不是本机会话
// 时返回以 control_target_stale: 开头的错误；每次调用都读一次 session/list，不加载会话；缺少会话 ID 时不调用 Kiro CLI）
func TestSessionsAttachAndSelect(t *testing.T) {
	const target, missing, remote = "sess_sessions-target", "sess_sessions-missing", "sess_sessions-remote"
	sc := harnessSessionScenario(target, "sess_sessions-other")
	sc.Sessions = append(sc.Sessions, fakeacp.SessionSpec{SessionID: remote, Cwd: "/workspace/remote", Title: "远程会话", Source: "remote"})
	h := harnessNew(t, sc)
	mark := h.mark()

	want := pluginbridge.NativeSession{PluginID: PluginID, NativeSessionID: target, NativeThreadID: target, Cwd: h.cwdOf(target)}
	for name, req := range map[string]pluginbridge.AttachSessionRequest{
		"完整的请求": {PrismConversationID: "conv-sessions-1", PluginID: PluginID, NativeSessionID: target, NativeThreadID: target,
			Cwd: "/workspace/stale-cwd", SourceDevice: "harness", Metadata: map[string]string{"request_id": "req-1"}},
		"只有 NativeThreadID": {PluginID: PluginID, NativeThreadID: target},
	} {
		got, err := h.a.AttachSession(h.reqCtx(), req)
		if err != nil {
			t.Fatalf("%s：attachSession 失败：%v", name, err)
		}
		if got != want {
			t.Errorf("%s：attachSession 返回 %+v，应为 %+v（Cwd 取 session/list 记录的工作目录，需求 8.8）", name, got, want)
		}
	}

	res, err := h.a.ControlSession(h.reqCtx(), pluginbridge.ControlSessionRequest{Session: h.native(target), Action: "conversation.select"})
	if err != nil {
		t.Fatalf("conversation.select 失败：%v", err)
	}
	if !res.OK || res.ThreadID != target || res.Action != actionConversationSelect || res.Details["selected"] != true || res.DetailsConfirmed {
		t.Errorf("conversation.select 应返回 OK、ThreadID 为该会话、Details.selected 为 true（需求 8.7），实际为 %+v", res)
	}

	for _, id := range []string{missing, remote} {
		_, err := h.a.AttachSession(h.reqCtx(), pluginbridge.AttachSessionRequest{PluginID: PluginID, NativeSessionID: id, NativeThreadID: id})
		if !isStaleTarget(err) || !strings.Contains(err.Error(), id) {
			t.Errorf("attachSession 指定 %s 时应返回以 control_target_stale: 开头、指出该会话的错误（需求 8.9），实际为 %v", id, err)
		}
		_, err = h.a.ControlSession(h.reqCtx(), pluginbridge.ControlSessionRequest{Session: h.native(id), Action: "conversation.select"})
		if !isStaleTarget(err) || !strings.Contains(err.Error(), id) {
			t.Errorf("conversation.select 指定 %s 时应返回以 control_target_stale: 开头、指出该会话的错误（需求 8.9），实际为 %v", id, err)
		}
	}
	if n := sessionsTestOnlyList(t, h, mark, "attachSession 与 conversation.select"); n != 7 {
		t.Errorf("7 次 attachSession 与 conversation.select 应各读一次 session/list，实际 %d 次", n)
	}

	mark = h.mark()
	if _, err := h.a.AttachSession(h.reqCtx(), pluginbridge.AttachSessionRequest{PluginID: PluginID}); err == nil || !strings.HasPrefix(err.Error(), "参数错误") {
		t.Errorf("缺少会话 ID 的 attachSession 应返回参数错误，实际为 %v", err)
	}
	if _, err := h.a.selectConversation(h.reqCtx(), pluginbridge.ControlSessionRequest{Action: "conversation.select"}); err == nil || !strings.HasPrefix(err.Error(), "参数错误") {
		t.Errorf("缺少会话 ID 的 conversation.select 应返回参数错误，实际为 %v", err)
	}
	if reqs := h.requestsSince(mark); len(reqs) > 0 {
		t.Errorf("缺少会话 ID 时不应调用 Kiro CLI，Fake 收到了 %s", reqs[0].Method)
	}
	if spans := h.log().Spans(""); len(spans) > 0 {
		t.Errorf("attachSession 与 conversation.select 不应打开任何会话（需求 8.10），Fake 记录了 %+v", spans)
	}
}

// 覆盖：需求 8.6、20.4（session/list 返回错误时 listSessions、attachSession 与 conversation.select 返回中文原因，错误中的
// 用户目录替换为 ~；需要登录时提示运行 kiro-cli login；Kiro 未公布 session/list 时不发送请求并说明原因；第 2 页出错时
// 整体失败、不返回部分结果，之后可以恢复；读取失败时缓存不变）
func TestSessionsListErrors(t *testing.T) {
	const id = "sess_sessions-error"
	t.Run("JSON-RPC 错误", func(t *testing.T) {
		sc := harnessSessionScenario(id)
		sc.Faults = []fakeacp.Fault{{Method: kiro.MethodSessionList, Error: &fakeacp.ErrorSpec{Code: -32603, Message: "无法读取 /home/tester/.kiro/sessions"}}}
		h := harnessNew(t, sc)
		_, listErr := h.a.ListSessions(h.reqCtx())
		_, attachErr := h.a.AttachSession(h.reqCtx(), pluginbridge.AttachSessionRequest{PluginID: PluginID, NativeSessionID: id})
		_, selectErr := h.a.ControlSession(h.reqCtx(), pluginbridge.ControlSessionRequest{Session: h.native(id), Action: "conversation.select"})
		for name, err := range map[string]error{"listSessions": listErr, "attachSession": attachErr, "conversation.select": selectErr} {
			if err == nil {
				t.Errorf("session/list 出错时 %s 应返回错误", name)
				continue
			}
			msg := err.Error()
			if !strings.HasPrefix(msg, "读取 Kiro 会话列表失败：") || !sessionsTestHasHan(msg) || isStaleTarget(err) {
				t.Errorf("%s 应返回说明 session/list 失败的中文原因（需求 8.6），实际为 %q", name, msg)
			}
			if strings.Contains(msg, "/home/tester") || !strings.Contains(msg, "~/.kiro/sessions") {
				t.Errorf("%s 的错误应把用户目录替换为 ~（需求 20.4）：%q", name, msg)
			}
		}
	})

	t.Run("需要登录", func(t *testing.T) {
		sc := harnessSessionScenario(id)
		sc.Auth.State = "signedOut"
		h := harnessNew(t, sc)
		_, err := h.a.ListSessions(h.reqCtx())
		if err == nil || err.Error() != "需要登录 Kiro：请在终端运行 kiro-cli login 后重试" {
			t.Errorf("未登录时 listSessions 应提示运行 kiro-cli login，实际为 %v", err)
		}
	})

	t.Run("未公布 session/list", func(t *testing.T) {
		noList := false
		sc := harnessSessionScenario(id)
		sc.Initialize.List = &noList
		h := harnessNew(t, sc)
		mark := h.mark()
		_, err := h.a.ListSessions(h.reqCtx())
		if err == nil || !strings.Contains(err.Error(), kiro.MethodSessionList) || !sessionsTestHasHan(err.Error()) {
			t.Errorf("Kiro 未公布 session/list 时应返回中文说明，实际为 %v", err)
		}
		if reqs := h.requestsSince(mark); len(reqs) > 0 {
			t.Errorf("未公布的 session/list 不应发送，Fake 收到了 %s", reqs[0].Method)
		}
	})

	t.Run("第 2 页出错", func(t *testing.T) {
		sc := harnessSessionScenario(id, "sess_sessions-error-2", "sess_sessions-error-3")
		sc.ListPageSize = 2
		sc.Faults = []fakeacp.Fault{{Method: kiro.MethodSessionList, Skip: 1, Times: 1, Error: &fakeacp.ErrorSpec{Code: -32603, Message: "分页读取失败"}}}
		h := harnessNew(t, sc)
		hints, err := h.a.ListSessions(h.reqCtx())
		if err == nil || hints != nil || !strings.HasPrefix(err.Error(), "读取 Kiro 会话列表失败：") {
			t.Fatalf("第 2 页出错时应整体失败、不返回部分结果，实际为 %d 项、%v", len(hints), err)
		}
		if _, ok := h.a.cachedSession(id); ok {
			t.Error("读取失败时不应写入缓存")
		}
		if hints := sessionsTestList(t, h); len(hints) != 3 {
			t.Errorf("恢复后 listSessions 应读完两页、返回 3 个会话，实际 %d 个", len(hints))
		}
	})

	t.Run("失败时缓存不变", func(t *testing.T) {
		sc := harnessSessionScenario(id)
		sc.Faults = []fakeacp.Fault{{Method: kiro.MethodSessionList, Skip: 1, Times: 1, Error: &fakeacp.ErrorSpec{Code: -32603, Message: "暂时无法读取"}}}
		h := harnessNew(t, sc)
		if _, err := h.a.refreshSessionList(h.reqCtx()); err != nil {
			t.Fatalf("第一次读取应成功：%v", err)
		}
		before, ok := h.a.cachedSession(id)
		if !ok {
			t.Fatal("读取成功后缓存中应有该会话")
		}
		if _, err := h.a.refreshSessionList(h.reqCtx()); err == nil || !strings.HasPrefix(err.Error(), "读取 Kiro 会话列表失败：") {
			t.Fatalf("第二次读取应返回中文原因，实际为 %v", err)
		}
		if after, ok := h.a.cachedSession(id); !ok || after != before {
			t.Errorf("读取失败时缓存应保持不变：之前 %+v，之后 %+v", before, after)
		}
	})
}
