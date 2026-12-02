package adapter

// Feature: prism-plugin-kiro, Property 31: 审批只回复一次且终局收敛
//
// 覆盖：需求 16.8、16.9
//
// 一个 Turn 发出 1–3 个不等回复的审批请求（Fake 的 StepRequest）。随机地先用随机选项处理其中一部分（含对同一审批的重复
// 回复），然后以三种方式之一收尾：Turn 自然结束、interrupt、Adapter.Close。检查：
//   - 每个审批恰好回复一次：用户处理的以所选 optionId（selected）回复，其余以 cancelled 回复，没有重复回复；
//   - 收尾之后审批不再待处理，Detail_Snapshot 的 approval 为 null、run.approval_blocked 为 false，再回复任何审批都返回
//     control_target_stale: 且不再回复；
//   - Turn 自然结束或 interrupt 时每个审批恰好推送一次 approval.resolve（reason 依次为 resolved、turn_ended 或
//     interrupted），其 detail_snapshot 已不含该审批（Adapter.Close 先关闭订阅，不检查事件）。

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"slices"
	"testing"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

// propEApprovalOptions 是 Fake 审批请求提供的四个 optionId（与 Kiro CLI 实测一致）。
var propEApprovalOptions = []string{"accept", "always-accept", "reject", "always-reject"}

// propEApprovalParams 返回第 i 个不等回复的审批请求的 session/request_permission 参数。
func propEApprovalParams(i int) json.RawMessage {
	raw, err := json.Marshal(map[string]any{
		"sessionId": approvalTestSession,
		"toolCall":  map[string]any{"toolCallId": fmt.Sprintf("tooluse_prop-%d", i), "title": fmt.Sprintf("echo %d", i), "status": "pending"},
		"options": []map[string]any{
			{"optionId": "accept", "name": "Allow", "kind": "allow_once"},
			{"optionId": "always-accept", "name": "Always allow", "kind": "allow_always"},
			{"optionId": "reject", "name": "Deny", "kind": "reject_once"},
			{"optionId": "always-reject", "name": "Always deny", "kind": "reject_always"},
		},
		"_meta": map[string]any{"kiro": map[string]any{"toolId": "run_command", "command": fmt.Sprintf("echo %d", i)}},
	})
	if err != nil {
		panic(err)
	}
	return raw
}

// propEApprovalScenario 返回 Turn 先发出 n 个审批请求、再停在闸门的场景（会话为 Supervised）。
func propEApprovalScenario(n int) *fakeacp.Scenario {
	sc := harnessSessionScenario(approvalTestSession)
	sc.Sessions[0].Autopilot = "off"
	var steps []fakeacp.Step
	for i := range n {
		steps = append(steps, fakeacp.Step{Type: fakeacp.StepRequest, Method: kiro.MethodRequestPermission, Params: propEApprovalParams(i)})
	}
	steps = append(steps, fakeacp.Step{Type: fakeacp.StepGate, Name: approvalTestGate}, fakeacp.Step{Type: fakeacp.StepMessage, Text: "收尾"})
	sc.Prompt.Default = &fakeacp.TurnSpec{Steps: steps}
	return sc
}

func TestPropApprovalRepliedOnceAndSettled(t *testing.T) {
	propECheck(t, 3101, func(t *testing.T, r *rand.Rand) {
		n := 1 + r.Intn(3)
		ending := r.Intn(3) // 0：Turn 自然结束，1：interrupt，2：Adapter.Close
		h := harnessNew(t, propEApprovalScenario(n))
		sub := h.subscribe(h.native(approvalTestSession))
		turn := h.prompt(approvalTestSession, "发出若干审批")
		h.eventually("全部审批进入待处理", func() bool { return len(h.sm.PendingApprovals(approvalTestSession)) == n })
		pending := h.sm.PendingApprovals(approvalTestSession)

		// 先处理一部分审批，每个用随机选项，并随机重复回复一次。
		chosen := map[string]string{}
		for _, ap := range pending {
			if r.Intn(2) == 0 {
				continue
			}
			option := propEPick(r, propEApprovalOptions)
			if err := h.a.ResolveApproval(h.reqCtx(), approvalTestRequest(h, ap.RequestID, option)); err != nil {
				t.Fatalf("回复审批 %s 失败：%v", ap.RequestID, err)
			}
			chosen[ap.RequestID] = option
			if r.Intn(2) == 0 {
				if err := h.a.ResolveApproval(h.reqCtx(), approvalTestRequest(h, ap.RequestID, propEPick(r, propEApprovalOptions))); !isStaleTarget(err) {
					t.Errorf("重复回复已处理的审批应返回 control_target_stale:，实际为 %v", err)
				}
			}
		}

		switch ending {
		case 0:
			h.world.OpenGate(approvalTestGate)
		case 1:
			if err := h.a.Interrupt(h.reqCtx(), h.native(approvalTestSession), ""); err != nil {
				t.Fatalf("interrupt 失败：%v", err)
			}
		default:
			if err := h.a.Close(h.reqCtx()); err != nil {
				t.Fatalf("Close 失败：%v", err)
			}
		}
		h.waitTurn(turn)

		// 每个审批恰好回复一次：用户处理的以所选选项，其余以 cancelled。
		var want []string
		for _, ap := range pending {
			if option, ok := chosen[ap.RequestID]; ok {
				want = append(want, approvalTestSelected(option))
			} else {
				want = append(want, approvalTestCancelled)
			}
		}
		slices.Sort(want)
		log := h.waitLog("全部审批的回复", func(l *fakeacp.Log) bool { return len(l.PermissionReplies()) >= n })
		var got []string
		ids := map[string]bool{}
		for _, rec := range log.PermissionReplies() {
			got = append(got, approvalTestCompact(t, rec.Result))
			if ids[string(rec.ID)] {
				t.Errorf("审批请求 %s 被回复了不止一次", rec.ID)
			}
			ids[string(rec.ID)] = true
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("审批回复应为 %v（结束方式 %d），实际为 %v", want, ending, got)
		}

		// 终局：没有待处理的审批，Detail_Snapshot 已移除，再回复都是 control_target_stale:。
		if list := h.sm.PendingApprovals(approvalTestSession); len(list) != 0 {
			t.Errorf("收尾之后不应有待处理的审批，实际为 %+v", list)
		}
		detail := controlTestDetail(t, h, approvalTestSession)
		if v, ok := detail["approval"]; !ok || v != nil {
			t.Errorf("收尾之后 Detail_Snapshot 的 approval 应为 null，实际为 %#v", detail["approval"])
		}
		if run, _ := detail["run"].(map[string]any); run["approval_blocked"] != false || run["approval_request_id"] != "" {
			t.Errorf("收尾之后 run 不应再等待审批，实际为 %#v", run)
		}
		for _, ap := range pending {
			if err := h.a.ResolveApproval(h.reqCtx(), approvalTestRequest(h, ap.RequestID, "accept")); !isStaleTarget(err) {
				t.Errorf("收尾之后回复审批 %s 应返回 control_target_stale:，实际为 %v", ap.RequestID, err)
			}
		}
		if again := h.log().PermissionReplies(); len(again) != n {
			t.Errorf("收尾之后不应再有审批回复，实际共 %d 条（应为 %d）", len(again), n)
		}

		if ending == 2 {
			return // Adapter.Close 先关闭订阅，之后不再推送事件
		}
		h.eventually("每个审批的 approval.resolve", func() bool { return len(propEResolveEvents(sub.snapshot())) >= n })
		h.waitTurn(turn)
		events := propEResolveEvents(sub.snapshot())
		wantReason := string(kiro.SettleTurnEnded)
		if ending == 1 {
			wantReason = string(kiro.SettleInterrupted)
		}
		for _, ap := range pending {
			var mine []pluginbridge.PluginEvent
			for _, e := range events {
				if e.Payload[payloadApprovalRequestID] == ap.RequestID {
					mine = append(mine, e)
				}
			}
			if len(mine) != 1 {
				t.Errorf("审批 %s 应恰好推送一次 approval.resolve，实际 %d 次", ap.RequestID, len(mine))
				continue
			}
			reason := wantReason
			if _, ok := chosen[ap.RequestID]; ok {
				reason = string(kiro.SettleResolved)
			}
			if mine[0].Payload[approvalPayloadReason] != reason {
				t.Errorf("审批 %s 的 approval.resolve 的 reason 应为 %s，实际为 %v", ap.RequestID, reason, mine[0].Payload[approvalPayloadReason])
			}
			snap, _ := mine[0].Payload[payloadDetailSnapshot].(map[string]any)
			if view, _ := snap["approval"].(map[string]any); view != nil && view["approval_request_id"] == ap.RequestID {
				t.Errorf("审批 %s 的 approval.resolve 的 detail_snapshot 应已移除该审批", ap.RequestID)
			}
		}
	})
}

// propEResolveEvents 返回事件中的 approval.resolve。
func propEResolveEvents(events []pluginbridge.PluginEvent) []pluginbridge.PluginEvent {
	var out []pluginbridge.PluginEvent
	for _, e := range events {
		if e.Type == eventApprovalResolve {
			out = append(out, e)
		}
	}
	return out
}
