package adapter

// 本文件以进程内的 Fake_ACP_Agent 驱动真实的工具审批，检查 approval.go（任务 22.1；设计 Approvals，D9、D10）。Turn 直接经
// SessionManager 发起（h.prompt），不依赖 send 与 waitForRun。订阅推送（subscribe.go，任务 19.2）实现之前，approvalTestRecord
// 替换 SessionManager 的审批钩子，把 Approval_Request 与收敛结果交给 approvalRequiredEvent 与 approvalSettledEvent 并记录
// 构造出的事件（与 handleApprovalRequested、handleApprovalSettled 推送的事件相同）；经真实钩子与订阅的检查见
// TestApprovalPublishToSubscribers。测试辅助以 approvalTest 开头。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

const (
	approvalTestSession = "sess_approval-test-1"

	// prompt 文本中的标签，选择 approvalTestScenario 的 prompt 规则。
	approvalTestTool     = "[审批]"   // 先回复一段，再执行需要审批的工具（Fake 等待回复），之后在闸门处等待
	approvalTestDangling = "[挂起审批]" // 发出一个不等待回复的审批请求，之后在闸门处等待：Turn 结束时该审批仍待处理

	// approvalTestGate 是两条规则共用的闸门：打开之前 Turn 一直进行，便于检查审批处理之后、Turn 结束之前的状态。
	approvalTestGate = "approval-test-gate"

	approvalTestReply           = "先看一下目录。"
	approvalTestToolTitle       = "列出当前目录"
	approvalTestCommand         = "ls -la"
	approvalTestDanglingCommand = "echo dangling"
	approvalTestInput           = "只在当前目录执行，不要删除任何文件"
)

// approvalTestScenario 返回预置一个 Supervised 会话（autopilot 为 off，工具调用需要审批）的场景；steer 为 true 时
// Extension_Method_List 另含 _session/steer。prompt 规则见上面的标签常量，其余 prompt 使用 Fake 的默认回复。
func approvalTestScenario(steer bool) *fakeacp.Scenario {
	sc := harnessSessionScenario(approvalTestSession)
	sc.Sessions[0].Autopilot = "off"
	sc.Initialize.Steer = steer
	sc.Prompt.Rules = []fakeacp.PromptRule{
		{TextContains: approvalTestTool, Turn: fakeacp.TurnSpec{Steps: []fakeacp.Step{
			{Type: fakeacp.StepMessage, Text: approvalTestReply},
			{Type: fakeacp.StepTool, Title: approvalTestToolTitle, Command: approvalTestCommand, Output: "total 0"},
			{Type: fakeacp.StepGate, Name: approvalTestGate},
			{Type: fakeacp.StepMessage, Text: "目录是空的。"},
		}}},
		{TextContains: approvalTestDangling, Turn: fakeacp.TurnSpec{Steps: []fakeacp.Step{
			{Type: fakeacp.StepRequest, Method: kiro.MethodRequestPermission, Params: approvalTestDanglingParams()},
			{Type: fakeacp.StepGate, Name: approvalTestGate},
			{Type: fakeacp.StepMessage, Text: "没有等到审批结果。"},
		}}},
	}
	return sc
}

// approvalTestDanglingParams 返回“挂起审批”规则发出的 session/request_permission 参数（形状同 Fake 的审批请求；没有对应的
// tool_call 更新，因此没有 agent 写的工具说明）。
func approvalTestDanglingParams() json.RawMessage {
	raw, err := json.Marshal(map[string]any{
		"sessionId": approvalTestSession,
		"toolCall":  map[string]any{"toolCallId": "tooluse_approval-dangling", "title": approvalTestDanglingCommand, "status": "pending"},
		"options": []map[string]any{
			{"optionId": "accept", "name": "Allow", "kind": "allow_once"},
			{"optionId": "reject", "name": "Deny", "kind": "reject_once"},
		},
		"_meta": map[string]any{"kiro": map[string]any{"toolId": "run_command", "command": approvalTestDanglingCommand}},
	})
	if err != nil {
		panic(err)
	}
	return raw
}

// ---- 事件记录 ----

// approvalTestEntry 是记录下的一个审批事件。
type approvalTestEntry struct {
	ev      pluginbridge.PluginEvent
	settled bool                    // approval.resolve
	st      kiro.ApprovalSettlement // settled 为 true 时是收敛结果
	open    bool                    // 钩子被调用时会话是否仍是 Loaded_Session
}

// approvalTestRecorder 记录 approvalTestRecord 构造出的事件，按钩子调用的顺序。
type approvalTestRecorder struct {
	mu      sync.Mutex
	entries []approvalTestEntry
}

// approvalTestRecord 替换 h.sm 的钩子（在任何会话加载之前调用），返回记录器：ApprovalRequested 与 ApprovalSettled 分别交给
// approvalRequiredEvent 与 approvalSettledEvent，其余钩子不再调用（本文件只检查审批事件）。
func approvalTestRecord(h *harness) *approvalTestRecorder {
	r := &approvalTestRecorder{}
	h.sm.SetHooks(kiro.SessionHooks{
		ApprovalRequested: func(ap kiro.Approval) {
			r.add(approvalTestEntry{ev: h.a.approvalRequiredEvent(ap), open: h.sm.IsOpen(ap.SessionID)})
		},
		ApprovalSettled: func(st kiro.ApprovalSettlement) {
			r.add(approvalTestEntry{ev: h.a.approvalSettledEvent(st), settled: true, st: st, open: h.sm.IsOpen(st.SessionID)})
		},
	})
	return r
}

func (r *approvalTestRecorder) add(e approvalTestEntry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries = append(r.entries, e)
}

// find 返回 type 为 eventType、approval_request_id 为 requestID 的事件。
func (r *approvalTestRecorder) find(eventType, requestID string) []approvalTestEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []approvalTestEntry
	for _, e := range r.entries {
		if e.ev.Type == eventType && e.ev.Payload[payloadApprovalRequestID] == requestID {
			out = append(out, e)
		}
	}
	return out
}

// waitOne 等待出现这样的事件并返回第一个；超过 harnessTimeout 时测试失败。
func (r *approvalTestRecorder) waitOne(h *harness, eventType, requestID string) approvalTestEntry {
	h.t.Helper()
	var got []approvalTestEntry
	h.eventually(eventType+" 事件", func() bool {
		got = r.find(eventType, requestID)
		return len(got) > 0
	})
	return got[0]
}

// only 断言恰好有一个这样的事件并返回它。
func (r *approvalTestRecorder) only(t *testing.T, eventType, requestID string) approvalTestEntry {
	t.Helper()
	got := r.find(eventType, requestID)
	if len(got) != 1 {
		t.Fatalf("审批 %s 应恰好有 1 个 %s 事件，实际为 %d 个", requestID, eventType, len(got))
	}
	return got[0]
}

// ---- 其他辅助 ----

// approvalTestWaitPending 等待会话有待处理的审批，返回最早到达的一个。
func approvalTestWaitPending(h *harness, sessionID string) kiro.Approval {
	h.t.Helper()
	var ap kiro.Approval
	h.eventually("审批进入待处理", func() bool {
		list := h.sm.PendingApprovals(sessionID)
		if len(list) == 0 {
			return false
		}
		ap = list[0]
		return true
	})
	return ap
}

// approvalTestRequest 构造 Hub 发来的 resolveApproval 请求（Session 为 approvalTestSession）。
func approvalTestRequest(h *harness, requestID, actionID string) pluginbridge.ApprovalResolutionRequest {
	return pluginbridge.ApprovalResolutionRequest{
		PrismConversationID: "conv_approval-test",
		PluginID:            PluginID,
		Session:             h.native(approvalTestSession),
		ApprovalRequestID:   requestID,
		ActionID:            actionID,
		SourceDevice:        "harness",
		Metadata:            map[string]string{"request_id": "approval-test"},
	}
}

// approvalTestSelected 与 approvalTestCancelled 是期望的审批回复（只含 outcome，设计 D9）。
func approvalTestSelected(optionID string) string {
	return `{"outcome":{"outcome":"selected","optionId":"` + optionID + `"}}`
}

const approvalTestCancelled = `{"outcome":{"outcome":"cancelled"}}`

// approvalTestReplyRecords 返回序号大于 mark 的审批回复记录（包括被 Fake 记为“重复回复”的）。
func approvalTestReplyRecords(l *fakeacp.Log, mark int64) []fakeacp.Record {
	var out []fakeacp.Record
	for _, r := range l.PermissionReplies() {
		if r.Seq > mark {
			out = append(out, r)
		}
	}
	return out
}

// approvalTestReplies 返回序号大于 mark 的审批回复的 result（压缩后的 JSON 文本）。
func approvalTestReplies(t *testing.T, l *fakeacp.Log, mark int64) []string {
	t.Helper()
	var out []string
	for _, r := range approvalTestReplyRecords(l, mark) {
		out = append(out, approvalTestCompact(t, r.Result))
	}
	return out
}

func approvalTestCompact(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		t.Fatalf("审批回复不是合法的 JSON：%v（%s）", err, raw)
	}
	return buf.String()
}

// approvalTestRequests 返回序号大于 mark、方法为 method 的请求与通知。
func approvalTestRequests(h *harness, mark int64, method string) []fakeacp.Record {
	var out []fakeacp.Record
	for _, r := range h.requestsSince(mark) {
		if r.Method == method {
			out = append(out, r)
		}
	}
	return out
}

// approvalTestMap 返回 v 中的 map；不是 map 时测试失败。
func approvalTestMap(t *testing.T, what string, v any) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("%s 应是 map，实际为 %#v", what, v)
	}
	return m
}

// approvalTestExpectWaiting 断言 Detail_Snapshot 展示待处理的审批 requestID，运行状态为 waiting_approval（需求 16.3）。
func approvalTestExpectWaiting(t *testing.T, what string, snap map[string]any, requestID string) {
	t.Helper()
	if snap["status"] != statusWaitingApproval || snap["primary_action"] != detailPrimaryApproval {
		t.Errorf("%s：status 应为 waiting_approval、primary_action 为 approval，实际为 %v、%v", what, snap["status"], snap["primary_action"])
	}
	approval := approvalTestMap(t, what+" 的 approval", snap["approval"])
	if approval["approval_request_id"] != requestID || approval["active"] != true {
		t.Errorf("%s：approval 应为待处理的审批 %s，实际为 %#v", what, requestID, approval)
	}
	run := approvalTestMap(t, what+" 的 run", snap["run"])
	if run["status"] != statusWaitingApproval || run["approval_blocked"] != true || run["approval_request_id"] != requestID {
		t.Errorf("%s：run 应标明等待审批 %s，实际为 %#v", what, requestID, run)
	}
}

// approvalTestExpectCleared 断言 Detail_Snapshot 已移除审批（approval 为 null），status 为 want（需求 16.9）。
func approvalTestExpectCleared(t *testing.T, what string, snap map[string]any, want string) {
	t.Helper()
	if v, ok := snap["approval"]; !ok || v != nil {
		t.Errorf("%s：approval 应为 null，实际为 %#v", what, snap["approval"])
	}
	if snap["status"] != want {
		t.Errorf("%s：status 应为 %s，实际为 %v", what, want, snap["status"])
	}
	run := approvalTestMap(t, what+" 的 run", snap["run"])
	if run["approval_blocked"] != false {
		t.Errorf("%s：run.approval_blocked 应为 false，实际为 %#v", what, run)
	}
}

// approvalTestFinish 打开闸门并等待 Turn 收尾完成，返回终态记录。
func approvalTestFinish(h *harness, turn *kiro.Turn) kiro.TurnRecord {
	h.t.Helper()
	h.world.OpenGate(approvalTestGate)
	return h.waitTurn(turn)
}

// ---- 测试 ----

// 覆盖：需求 16.1（approval.required：status 为 waiting_approval，payload 含唯一的 approval_request_id、工具标题、说明与动作
// 列表）、需求 16.2（动作只来自 Permission_Option，按原顺序，id 为 optionId，label 为 name）、需求 16.3（待处理期间 readDetail
// 与事件附带的 detail_snapshot 都展示该审批，运行状态为 waiting_approval）、需求 5.8（工具标题按 toolCallId 取自 tool_call 中
// agent 写的说明，说明为审批请求中的命令文本）
func TestApprovalRequiredEvent(t *testing.T) {
	h := harnessNew(t, approvalTestScenario(false))
	r := approvalTestRecord(h)
	turn := h.prompt(approvalTestSession, approvalTestTool+" 看看目录里有什么")
	ap := approvalTestWaitPending(h, approvalTestSession)
	e := r.waitOne(h, eventApprovalRequired, ap.RequestID)

	ev := e.ev
	if ev.Type != eventApprovalRequired || ev.Status != statusWaitingApproval {
		t.Fatalf("事件应为 approval.required、status 为 waiting_approval，实际为 %s、%s", ev.Type, ev.Status)
	}
	p := ev.Payload
	if ap.RequestID == "" || p[payloadApprovalRequestID] != ap.RequestID {
		t.Errorf("approval_request_id 应为待处理审批的 ID %q，实际为 %#v", ap.RequestID, p[payloadApprovalRequestID])
	}
	if p[payloadSessionID] != approvalTestSession || p[payloadRunID] != turn.RunID() {
		t.Errorf("session_id 与 run_id 应为 %s 与 %s，实际为 %#v 与 %#v", approvalTestSession, turn.RunID(), p[payloadSessionID], p[payloadRunID])
	}
	if _, ok := p[payloadNativeSession].(map[string]any); !ok {
		t.Errorf("payload 应带 native_session：%#v", p)
	}
	if p["title"] != approvalTestToolTitle || p["description"] != approvalTestCommand {
		t.Errorf("title 应为 agent 写的工具说明 %q、description 为命令 %q，实际为 %#v、%#v",
			approvalTestToolTitle, approvalTestCommand, p["title"], p["description"])
	}
	wantActions := []map[string]any{
		{"id": "accept", "label": "Allow", "available": true, "style": detailStylePrimary},
		{"id": "always-accept", "label": "Always allow", "available": true},
		{"id": "reject", "label": "Deny", "available": true, "style": detailStyleDanger},
		{"id": "always-reject", "label": "Always deny", "available": true, "style": detailStyleDanger},
	}
	if !reflect.DeepEqual(p["actions"], wantActions) {
		t.Errorf("actions = %#v\n应为 %#v", p["actions"], wantActions)
	}
	if want := ap.ReceivedAt.UnixMilli(); p["created_at"] != want {
		t.Errorf("created_at 应为收到请求的时间 %d，实际为 %#v", want, p["created_at"])
	}
	if p[payloadText] != approvalTestReply {
		t.Errorf("payload.text 应为截至此刻的回复 %q，实际为 %#v", approvalTestReply, p[payloadText])
	}
	if want := approvalSummaryRequiredPrefix + approvalTestToolTitle; ev.Summary != want {
		t.Errorf("summary 应为 %q，实际为 %q", want, ev.Summary)
	}
	approvalTestExpectWaiting(t, "事件的 detail_snapshot", approvalTestMap(t, "detail_snapshot", p[payloadDetailSnapshot]), ap.RequestID)
	detail, err := h.a.ReadDetail(h.reqCtx(), h.native(approvalTestSession))
	if err != nil {
		t.Fatalf("readDetail 失败：%v", err)
	}
	approvalTestExpectWaiting(t, "readDetail", detail, ap.RequestID)

	if err := h.a.ResolveApproval(h.reqCtx(), approvalTestRequest(h, ap.RequestID, "accept")); err != nil {
		t.Fatalf("回复审批失败：%v", err)
	}
	approvalTestFinish(h, turn)

	// 下一个 Turn 的审批有新的 approval_request_id。
	next := h.prompt(approvalTestSession, approvalTestTool+" 再看一次")
	ap2 := approvalTestWaitPending(h, approvalTestSession)
	if ap2.RequestID == ap.RequestID {
		t.Fatalf("两个审批的 approval_request_id 相同：%s", ap.RequestID)
	}
	r.waitOne(h, eventApprovalRequired, ap2.RequestID)
	r.only(t, eventApprovalRequired, ap.RequestID)
	if err := h.a.ResolveApproval(h.reqCtx(), approvalTestRequest(h, ap2.RequestID, "accept")); err != nil {
		t.Fatalf("回复第二个审批失败：%v", err)
	}
	h.waitTurn(next)
}

// 覆盖：需求 16.4（ActionID 是待处理审批的 optionId 时，以 outcome 为 selected 与该 optionId 回复，回复恰为
// {"outcome":{"outcome":"selected","optionId":"accept"}}，并推送 approval.resolve）、需求 16.7（ActionID 不是该审批的选项或
// 为空、审批不存在、Session 指向其他会话，以及审批处理后的重复回复，都返回以 control_target_stale: 开头的错误，且不回复
// Kiro CLI）、需求 16.8（每个审批只回复一次，Turn 结束时不再以 cancelled 回复已处理的审批）、需求 16.9（approval.resolve
// 的 detail_snapshot 已移除该审批）
func TestApprovalResolveSelectedOnce(t *testing.T) {
	h := harnessNew(t, approvalTestScenario(false))
	r := approvalTestRecord(h)
	turn := h.prompt(approvalTestSession, approvalTestTool+" 看看目录")
	ap := approvalTestWaitPending(h, approvalTestSession)

	mark := h.mark()
	other := approvalTestRequest(h, ap.RequestID, "accept")
	other.Session = pluginbridge.NativeSession{PluginID: PluginID, NativeSessionID: "sess_approval-other", NativeThreadID: "sess_approval-other"}
	for _, c := range []struct {
		name     string
		req      pluginbridge.ApprovalResolutionRequest
		sentinel error
	}{
		{"ActionID 不是请求提供的选项", approvalTestRequest(h, ap.RequestID, "allow"), kiro.ErrApprovalOptionInvalid},
		{"ActionID 为空", approvalTestRequest(h, ap.RequestID, ""), kiro.ErrApprovalOptionInvalid},
		{"审批请求不存在", approvalTestRequest(h, "perm-unknown", "accept"), kiro.ErrApprovalNotPending},
		{"审批请求 ID 为空", approvalTestRequest(h, "", "accept"), kiro.ErrApprovalNotPending},
		{"Session 指向其他会话", other, nil},
	} {
		err := h.a.ResolveApproval(h.reqCtx(), c.req)
		if !isStaleTarget(err) {
			t.Errorf("%s：应返回以 control_target_stale: 开头的错误，实际为 %v", c.name, err)
		}
		if c.sentinel != nil && !errors.Is(err, c.sentinel) {
			t.Errorf("%s：错误应包装 %v，实际为 %v", c.name, c.sentinel, err)
		}
	}
	if reqs := h.requestsSince(mark); len(reqs) > 0 {
		t.Fatalf("目标过期时不应向 Kiro CLI 发请求，Fake 收到了 %d 个", len(reqs))
	}
	if replies := approvalTestReplies(t, h.log(), mark); len(replies) > 0 {
		t.Fatalf("目标过期时不应回复审批，实际回复了 %v", replies)
	}
	if list := h.sm.PendingApprovals(approvalTestSession); len(list) != 1 || list[0].RequestID != ap.RequestID {
		t.Fatalf("目标过期的调用不应影响待处理的审批，实际为 %+v", list)
	}

	if err := h.a.ResolveApproval(h.reqCtx(), approvalTestRequest(h, ap.RequestID, "accept")); err != nil {
		t.Fatalf("回复审批失败：%v", err)
	}
	log := h.waitLog("审批回复", func(l *fakeacp.Log) bool { return len(approvalTestReplyRecords(l, mark)) == 1 })
	if got := approvalTestReplies(t, log, mark); got[0] != approvalTestSelected("accept") {
		t.Errorf("审批回复应恰为 %s，实际为 %s", approvalTestSelected("accept"), got[0])
	}
	for _, action := range []string{"accept", "reject"} {
		err := h.a.ResolveApproval(h.reqCtx(), approvalTestRequest(h, ap.RequestID, action))
		if !isStaleTarget(err) || !errors.Is(err, kiro.ErrApprovalNotPending) {
			t.Errorf("审批处理之后再以 %s 回复应返回 control_target_stale:（审批已不在待处理），实际为 %v", action, err)
		}
	}

	e := r.waitOne(h, eventApprovalResolve, ap.RequestID)
	p := e.ev.Payload
	if e.ev.Status != statusRunning {
		t.Errorf("Turn 仍在进行时 approval.resolve 的 status 应为 running，实际为 %s", e.ev.Status)
	}
	if p["outcome"] != kiro.OutcomeSelected || p["action_id"] != "accept" || p["action_label"] != "Allow" ||
		p["reason"] != string(kiro.SettleResolved) || p[payloadRunID] != turn.RunID() {
		t.Errorf("approval.resolve 的 payload 不正确：%#v", p)
	}
	if want := "审批已处理：已选择“Allow”"; e.ev.Summary != want || p["message"] != want {
		t.Errorf("summary 与 message 应为 %q，实际为 %q 与 %#v", want, e.ev.Summary, p["message"])
	}
	approvalTestExpectCleared(t, "approval.resolve 的 detail_snapshot", approvalTestMap(t, "detail_snapshot", p[payloadDetailSnapshot]), statusRunning)

	if rec := approvalTestFinish(h, turn); rec.Status != kiro.TurnCompleted {
		t.Fatalf("Turn 应正常完成，实际为 %s", rec.Status)
	}
	if replies := approvalTestReplies(t, h.log(), mark); len(replies) != 1 {
		t.Errorf("每个审批只应回复一次，实际回复了 %v", replies)
	}
	r.only(t, eventApprovalResolve, ap.RequestID)
}

// 覆盖：需求 16.5（所选选项的 kind 为 allow_always 或 reject_always 时，同样只回复 outcome 为 selected 与该 optionId，不附带
// consent 元数据）
func TestApprovalResolvePersistentOptions(t *testing.T) {
	for _, option := range []string{"always-accept", "always-reject"} {
		t.Run(option, func(t *testing.T) {
			h := harnessNew(t, approvalTestScenario(false))
			r := approvalTestRecord(h)
			turn := h.prompt(approvalTestSession, approvalTestTool+" 看看目录")
			ap := approvalTestWaitPending(h, approvalTestSession)

			mark := h.mark()
			if err := h.a.ResolveApproval(h.reqCtx(), approvalTestRequest(h, ap.RequestID, option)); err != nil {
				t.Fatalf("回复审批失败：%v", err)
			}
			log := h.waitLog("审批回复", func(l *fakeacp.Log) bool { return len(approvalTestReplyRecords(l, mark)) == 1 })
			if got := approvalTestReplies(t, log, mark)[0]; got != approvalTestSelected(option) {
				t.Errorf("持久选项的回复应恰为 %s（不附 consent），实际为 %s", approvalTestSelected(option), got)
			}
			if e := r.waitOne(h, eventApprovalResolve, ap.RequestID); e.ev.Payload["action_id"] != option {
				t.Errorf("approval.resolve 的 action_id 应为 %s，实际为 %#v", option, e.ev.Payload["action_id"])
			}
			approvalTestFinish(h, turn)
		})
	}
}

// 覆盖：需求 15.1 与 16.8（中断时以 {"outcome":{"outcome":"cancelled"}} 回复待处理的审批，只回复一次）、需求 16.9（审批离开
// 待处理列表后只推送一次 approval.resolve，其 detail_snapshot 已移除该审批）、需求 16.7（中断之后再回复该审批返回
// control_target_stale:）
func TestApprovalInterruptSettlesOnce(t *testing.T) {
	h := harnessNew(t, approvalTestScenario(false))
	r := approvalTestRecord(h)
	turn := h.prompt(approvalTestSession, approvalTestTool+" 看看目录")
	ap := approvalTestWaitPending(h, approvalTestSession)

	mark := h.mark()
	if err := h.a.Interrupt(h.reqCtx(), h.native(approvalTestSession), ""); err != nil {
		t.Fatalf("interrupt 失败：%v", err)
	}
	if rec := h.waitTurn(turn); rec.Status != kiro.TurnInterrupted {
		t.Fatalf("中断后 Turn 应以 interrupted 结束，实际为 %s", rec.Status)
	}
	if replies := approvalTestReplies(t, h.log(), mark); len(replies) != 1 || replies[0] != approvalTestCancelled {
		t.Errorf("中断时应只以 %s 回复一次，实际为 %v", approvalTestCancelled, replies)
	}
	// 中断的收敛结果排在会话的分发队列中，可能与 Turn 的收尾同时进行：先等它出现，再断言只有一个。
	r.waitOne(h, eventApprovalResolve, ap.RequestID)
	e := r.only(t, eventApprovalResolve, ap.RequestID)
	p := e.ev.Payload
	if e.st.Reason != kiro.SettleInterrupted || p["outcome"] != kiro.OutcomeCancelled || p["reason"] != string(kiro.SettleInterrupted) {
		t.Errorf("中断收敛的 approval.resolve 不正确：reason=%s，payload=%#v", e.st.Reason, p)
	}
	if _, ok := p["action_id"]; ok {
		t.Errorf("以 cancelled 收敛的审批不应带 action_id：%#v", p)
	}
	if e.ev.Summary != "任务已中断，审批已取消" {
		t.Errorf("summary = %q", e.ev.Summary)
	}
	snap := approvalTestMap(t, "detail_snapshot", p[payloadDetailSnapshot])
	if v, ok := snap["approval"]; !ok || v != nil {
		t.Errorf("approval.resolve 的 detail_snapshot 应已移除该审批，实际为 %#v", snap["approval"])
	}

	if err := h.a.ResolveApproval(h.reqCtx(), approvalTestRequest(h, ap.RequestID, "accept")); !isStaleTarget(err) {
		t.Errorf("中断之后回复该审批应返回 control_target_stale:，实际为 %v", err)
	}
	if replies := approvalTestReplies(t, h.log(), mark); len(replies) != 1 {
		t.Errorf("中断之后不应再回复该审批，实际回复了 %v", replies)
	}
}

// 覆盖：需求 16.9（Turn 结束时仍待处理的审批推送一次 approval.resolve，并从 Detail_Snapshot 中移除）、需求 16.8（Turn 结束时
// 以 {"outcome":{"outcome":"cancelled"}} 回复，只回复一次）、需求 9.6（审批收敛在释放会话的使用计数之前：构造 approval.resolve
// 时会话仍是 Loaded_Session，cancelled 回复先于 session/close）；approval.required 在没有 agent 写的工具说明时的标题
func TestApprovalTurnEndSettlesOnce(t *testing.T) {
	h := harnessNew(t, approvalTestScenario(false))
	r := approvalTestRecord(h)
	turn := h.prompt(approvalTestSession, approvalTestDangling+" 发一个不等回复的审批")
	ap := approvalTestWaitPending(h, approvalTestSession)
	required := r.waitOne(h, eventApprovalRequired, ap.RequestID).ev
	if required.Payload["title"] != detailApprovalTitle || required.Payload["description"] != approvalTestDanglingCommand {
		t.Errorf("没有工具说明时 title 应为 %q、description 为命令，实际为 %#v、%#v",
			detailApprovalTitle, required.Payload["title"], required.Payload["description"])
	}
	if want := approvalSummaryRequiredPrefix + approvalTestDanglingCommand; required.Summary != want {
		t.Errorf("没有工具说明时 summary 应为 %q，实际为 %q", want, required.Summary)
	}

	mark := h.mark()
	if rec := approvalTestFinish(h, turn); rec.Status != kiro.TurnCompleted {
		t.Fatalf("Turn 应以 end_turn 完成，实际为 %s", rec.Status)
	}
	e := r.only(t, eventApprovalResolve, ap.RequestID)
	p := e.ev.Payload
	if e.st.Reason != kiro.SettleTurnEnded || p["outcome"] != kiro.OutcomeCancelled || p["reason"] != string(kiro.SettleTurnEnded) {
		t.Errorf("Turn 结束收敛的 approval.resolve 不正确：reason=%s，payload=%#v", e.st.Reason, p)
	}
	if e.ev.Status != statusCompleted || e.ev.Summary != "任务已结束，未处理的审批已取消" {
		t.Errorf("Turn 结束之后的 approval.resolve 应为 completed，实际为 %s（summary %q）", e.ev.Status, e.ev.Summary)
	}
	if !e.open {
		t.Error("Turn 结束时应先收敛审批、推送 approval.resolve，再释放计数关闭会话")
	}
	approvalTestExpectCleared(t, "approval.resolve 的 detail_snapshot", approvalTestMap(t, "detail_snapshot", p[payloadDetailSnapshot]), statusIdle)

	h.waitReleased(approvalTestSession)
	log := h.log()
	replies := approvalTestReplyRecords(log, mark)
	if len(replies) != 1 || approvalTestCompact(t, replies[0].Result) != approvalTestCancelled {
		t.Fatalf("Turn 结束时应只以 %s 回复一次，实际为 %d 次", approvalTestCancelled, len(replies))
	}
	closes := approvalTestRequests(h, mark, kiro.MethodSessionClose)
	if len(closes) != 1 || closes[0].Seq < replies[0].Seq {
		t.Errorf("cancelled 回复（序号 %d）应先于 session/close（%d 个）", replies[0].Seq, len(closes))
	}
	detail, err := h.a.ReadDetail(h.reqCtx(), h.native(approvalTestSession))
	if err != nil {
		t.Fatalf("readDetail 失败：%v", err)
	}
	approvalTestExpectCleared(t, "Turn 结束后的 readDetail", detail, statusIdle)
}

// 覆盖：需求 16.10（Extension_Method_List 不含 _session/steer 而 Input 非空时，仍按 ActionID 回复、不向 Kiro CLI 发送 Input，
// 记录中文日志“Kiro 不支持在任务进行中追加消息，补充说明未发送，请在任务结束后再发送”，这次 approval.resolve 的 summary 为
// 同一句话）、需求 20.2（日志与事件都不含 Input 原文）
func TestApprovalInputWithoutSteer(t *testing.T) {
	h := harnessNew(t, approvalTestScenario(false))
	r := approvalTestRecord(h)
	turn := h.prompt(approvalTestSession, approvalTestTool+" 看看目录")
	ap := approvalTestWaitPending(h, approvalTestSession)

	mark := h.mark()
	req := approvalTestRequest(h, ap.RequestID, "accept")
	req.Input = approvalTestInput
	if err := h.a.ResolveApproval(h.reqCtx(), req); err != nil {
		t.Fatalf("未公布 steer 时带补充说明的回复应成功，实际为 %v", err)
	}
	log := h.waitLog("审批回复", func(l *fakeacp.Log) bool { return len(approvalTestReplyRecords(l, mark)) == 1 })
	if got := approvalTestReplies(t, log, mark)[0]; got != approvalTestSelected("accept") {
		t.Errorf("审批回复应恰为 %s，实际为 %s", approvalTestSelected("accept"), got)
	}
	if steers := approvalTestRequests(h, mark, kiro.MethodSessionSteer); len(steers) > 0 {
		t.Errorf("未公布 _session/steer 时不应调用它，实际调用了 %d 次", len(steers))
	}
	const note = "Kiro 不支持在任务进行中追加消息，补充说明未发送，请在任务结束后再发送"
	logged := false
	for _, line := range h.logLines() {
		logged = logged || strings.Contains(line, note)
		if strings.Contains(line, approvalTestInput) {
			t.Errorf("日志不应含补充说明原文：%s", line)
		}
	}
	if !logged {
		t.Errorf("应记录中文日志“%s”，实际日志为 %q", note, h.logLines())
	}

	e := r.waitOne(h, eventApprovalResolve, ap.RequestID)
	if e.ev.Summary != note || e.ev.Payload["message"] != note {
		t.Errorf("approval.resolve 的 summary 与 message 应为 %q，实际为 %q 与 %#v", note, e.ev.Summary, e.ev.Payload["message"])
	}
	if e.ev.Payload["action_id"] != "accept" {
		t.Errorf("approval.resolve 的 action_id 应为 accept，实际为 %#v", e.ev.Payload["action_id"])
	}
	if raw, err := json.Marshal(e.ev); err != nil || strings.Contains(string(raw), approvalTestInput) {
		t.Errorf("approval.resolve 不应含补充说明原文（编码错误 %v）", err)
	}
	approvalTestFinish(h, turn)
}

// 覆盖：需求 16.6（Extension_Method_List 含 _session/steer 且 Input 非空时，先经 _session/steer 投递 Input，再回复审批）；
// steer 失败时不回复审批、返回错误，审批保持待处理，重试可以成功
func TestApprovalInputWithSteer(t *testing.T) {
	sc := approvalTestScenario(true)
	sc.Faults = []fakeacp.Fault{{Method: kiro.MethodSessionSteer, Times: 1, Error: &fakeacp.ErrorSpec{Preset: fakeacp.PresetInternal}}}
	h := harnessNew(t, sc)
	r := approvalTestRecord(h)
	turn := h.prompt(approvalTestSession, approvalTestTool+" 看看目录")
	ap := approvalTestWaitPending(h, approvalTestSession)
	req := approvalTestRequest(h, ap.RequestID, "reject")
	req.Input = approvalTestInput

	mark := h.mark()
	err := h.a.ResolveApproval(h.reqCtx(), req)
	if err == nil || isStaleTarget(err) {
		t.Fatalf("steer 失败时应返回投递失败的错误，实际为 %v", err)
	}
	if replies := approvalTestReplies(t, h.log(), mark); len(replies) > 0 {
		t.Fatalf("steer 失败时不应回复审批，实际回复了 %v", replies)
	}
	if _, ok := h.sm.PendingApproval(ap.RequestID); !ok {
		t.Fatal("steer 失败之后审批应仍待处理")
	}

	mark = h.mark()
	if err := h.a.ResolveApproval(h.reqCtx(), req); err != nil {
		t.Fatalf("重试应成功，实际为 %v", err)
	}
	log := h.waitLog("审批回复", func(l *fakeacp.Log) bool { return len(approvalTestReplyRecords(l, mark)) == 1 })
	replies := approvalTestReplyRecords(log, mark)
	if got := approvalTestCompact(t, replies[0].Result); got != approvalTestSelected("reject") {
		t.Errorf("审批回复应恰为 %s，实际为 %s", approvalTestSelected("reject"), got)
	}
	steers := approvalTestRequests(h, mark, kiro.MethodSessionSteer)
	if len(steers) != 1 {
		t.Fatalf("应调用一次 _session/steer，实际为 %d 次", len(steers))
	}
	var params struct {
		SessionID string `json:"sessionId"`
		Message   string `json:"message"`
	}
	if err := json.Unmarshal(steers[0].Params, &params); err != nil || params.SessionID != approvalTestSession || params.Message != approvalTestInput {
		t.Errorf("_session/steer 的参数应为该会话与补充说明，实际为 %s（%v）", steers[0].Params, err)
	}
	if steers[0].Seq > replies[0].Seq {
		t.Errorf("_session/steer（序号 %d）应先于审批回复（序号 %d）", steers[0].Seq, replies[0].Seq)
	}

	e := r.waitOne(h, eventApprovalResolve, ap.RequestID)
	if want := fmt.Sprintf(approvalSummarySelected, "Deny") + approvalSummarySteeredSuffix; e.ev.Summary != want {
		t.Errorf("summary 应为 %q，实际为 %q", want, e.ev.Summary)
	}
	approvalTestFinish(h, turn)
	r.only(t, eventApprovalResolve, ap.RequestID)
}

// 覆盖：需求 16.8 与 16.7（同一审批的两次 resolveApproval 同时到达：第一次仍在投递补充说明时，第二次返回
// control_target_stale:；只 steer 一次、只回复一次）
func TestApprovalConcurrentResolve(t *testing.T) {
	sc := approvalTestScenario(true)
	// 第一次的 steer 延迟返回，第二次调用在这段时间内到达；即使机器很慢、第一次已经完成，第二次同样得到 control_target_stale:
	// （审批已不在待处理），断言不受影响。
	sc.Faults = []fakeacp.Fault{{Method: kiro.MethodSessionSteer, Times: 1, DelayMs: 500}}
	h := harnessNew(t, sc)
	turn := h.prompt(approvalTestSession, approvalTestTool+" 看看目录")
	ap := approvalTestWaitPending(h, approvalTestSession)

	mark := h.mark()
	first := approvalTestRequest(h, ap.RequestID, "accept")
	first.Input = approvalTestInput
	done := make(chan error, 1)
	go func() { done <- h.a.ResolveApproval(h.reqCtx(), first) }()
	h.waitLog("_session/steer", func(l *fakeacp.Log) bool { return l.Count(kiro.MethodSessionSteer) == 1 })
	if err := h.a.ResolveApproval(h.reqCtx(), approvalTestRequest(h, ap.RequestID, "reject")); !isStaleTarget(err) {
		t.Errorf("同一审批正在处理时，另一次回复应返回 control_target_stale:，实际为 %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("第一次回复应成功，实际为 %v", err)
	}
	log := h.waitLog("审批回复", func(l *fakeacp.Log) bool { return len(approvalTestReplyRecords(l, mark)) == 1 })
	if got := approvalTestReplies(t, log, mark); got[0] != approvalTestSelected("accept") {
		t.Errorf("审批应以第一次的选项回复，实际为 %s", got[0])
	}
	approvalTestFinish(h, turn)
	if n := len(approvalTestReplies(t, h.log(), mark)); n != 1 {
		t.Errorf("每个审批只应回复一次，实际为 %d 次", n)
	}
	if n := len(approvalTestRequests(h, mark, kiro.MethodSessionSteer)); n != 1 {
		t.Errorf("补充说明只应投递一次，实际为 %d 次", n)
	}
}

// 覆盖：需求 16.1、16.4、16.9（经真实钩子与订阅：收到带 detail_snapshot 的 approval.required，以及恰好 1 个 approval.resolve，
// resolveApproval 自己不另推）
func TestApprovalPublishToSubscribers(t *testing.T) {
	h := harnessNew(t, approvalTestScenario(false))
	ctx, cancel := context.WithCancel(h.ctx)
	t.Cleanup(cancel)
	ch, err := h.a.Subscribe(ctx, h.native(approvalTestSession))
	if harnessIsNotImplemented(err) {
		cancel()
		t.Skip("依赖任务 19.2 的订阅推送（adapter.subscribe 与 publishSessionEvent）")
	}
	if err != nil {
		t.Fatalf("Subscribe 失败：%v", err)
	}
	sub := harnessCollect(t, cancel, ch)
	turn := h.prompt(approvalTestSession, approvalTestTool+" 看看目录")
	required := sub.waitFor("approval.required", func(e pluginbridge.PluginEvent) bool { return e.Type == eventApprovalRequired })
	id, _ := required.Payload[payloadApprovalRequestID].(string)
	if required.Status != statusWaitingApproval || id == "" {
		t.Fatalf("approval.required 不正确：status=%s，payload=%#v", required.Status, required.Payload)
	}
	approvalTestExpectWaiting(t, "推送的 detail_snapshot", approvalTestMap(t, "detail_snapshot", required.Payload[payloadDetailSnapshot]), id)

	if err := h.a.ResolveApproval(h.reqCtx(), approvalTestRequest(h, id, "accept")); err != nil {
		t.Fatalf("回复审批失败：%v", err)
	}
	sub.waitFor("approval.resolve", func(e pluginbridge.PluginEvent) bool { return e.Type == eventApprovalResolve })
	approvalTestFinish(h, turn)
	sub.waitFor("终态事件", func(e pluginbridge.PluginEvent) bool { return e.Type == eventRunCompleted })

	counts := map[string]int{}
	for _, e := range sub.snapshot() {
		if e.Payload[payloadApprovalRequestID] == id {
			counts[e.Type]++
		}
	}
	if counts[eventApprovalRequired] != 1 || counts[eventApprovalResolve] != 1 {
		t.Errorf("每个审批应恰好推送 1 个 approval.required 与 1 个 approval.resolve，实际为 %v", counts)
	}
}
