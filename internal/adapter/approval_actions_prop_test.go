package adapter

// Feature: prism-plugin-kiro, Property 29: 审批动作映射保真
//
// 覆盖：需求 16.1、16.2
//
// 随机生成 Approval_Request 的 Permission_Option 列表（个数从 0 到 6，optionId 互不相同，name 与 kind 随机，字符含引号、反斜杠、
// 中文与增补平面字符），同一个 Turn 中同时发出 1 到 3 个审批请求。经订阅收到的 approval.required 事件必须满足：动作列表与请求
// 的 Permission_Option 一一对应（个数与顺序相同，id 为 optionId，label 为 name），不合成任何未提供的选项（例如没有选项时动作为空），
// 并且每个事件的 approval_request_id 互不相同。

import (
	"fmt"
	"math/rand"
	"testing"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
)

const (
	propCActionsSession = "sess_propc-actions"
	propCActionsGate    = "propc-actions-gate"
)

var propCPermissionKinds = []string{"allow_once", "allow_always", "reject_once", "reject_always"}

// propCGenOptions 随机生成 Permission_Option 列表：0 到 6 个，optionId 互不相同，name 非空且首尾不是空白。
func propCGenOptions(r *rand.Rand) []fakeacp.PermissionOption {
	n := r.Intn(7)
	seen := map[string]bool{}
	out := make([]fakeacp.PermissionOption, 0, n)
	for len(out) < n {
		id := propCText(r, 1, 16)
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, fakeacp.PermissionOption{OptionID: id, Name: propCText(r, 1, 24), Kind: propCPick(r, propCPermissionKinds)})
	}
	return out
}

func TestPropCApprovalActionsFidelity(t *testing.T) {
	propCCheck(t, 1029, func(t *testing.T, r *rand.Rand) {
		requests := 1 + r.Intn(3)
		lists := make([][]fakeacp.PermissionOption, requests)
		steps := make([]fakeacp.Step, 0, requests+1)
		for i := range lists {
			lists[i] = propCGenOptions(r)
			steps = append(steps, propCPermissionRequest(t, propCActionsSession, fmt.Sprintf("tooluse_propc-actions-%d", i),
				fmt.Sprintf("propc-command-%d", i), lists[i]))
		}
		steps = append(steps, fakeacp.Step{Type: fakeacp.StepGate, Name: propCActionsGate})
		sc := harnessSessionScenario(propCActionsSession)
		sc.Prompt.Default = &fakeacp.TurnSpec{Steps: steps}
		h := harnessNew(t, sc)
		sub := h.subscribe(h.native(propCActionsSession))

		turn := h.prompt(propCActionsSession, "属性测试：审批动作映射")
		var required []pluginbridge.PluginEvent
		h.eventually("全部 approval.required 事件", func() bool {
			required = required[:0]
			for _, e := range sub.snapshot() {
				if e.Type == eventApprovalRequired {
					required = append(required, e)
				}
			}
			return len(required) >= requests
		})
		if len(required) != requests {
			t.Fatalf("应推送 %d 个 approval.required，实际 %d 个", requests, len(required))
		}

		ids := map[string]bool{}
		for _, ev := range required {
			id, _ := ev.Payload[payloadApprovalRequestID].(string)
			if id == "" || ids[id] {
				t.Fatalf("approval_request_id 应非空且唯一，实际为 %q（已有 %v）", id, ids)
			}
			ids[id] = true
			if ev.Status != statusWaitingApproval {
				t.Fatalf("approval.required 的 status 应为 waiting_approval，实际为 %q", ev.Status)
			}

			// 审批请求按命令文本对应到生成它的那一组选项。
			idx := -1
			for i := range lists {
				if ev.Payload[approvalPayloadDescription] == fmt.Sprintf("propc-command-%d", i) {
					idx = i
				}
			}
			if idx < 0 {
				t.Fatalf("无法把事件对应到请求：description=%v", ev.Payload[approvalPayloadDescription])
			}
			want := lists[idx]
			actions, ok := ev.Payload[approvalPayloadActions].([]map[string]any)
			if !ok {
				t.Fatalf("payload.actions 应是动作列表，实际为 %#v", ev.Payload[approvalPayloadActions])
			}
			if len(actions) != len(want) {
				t.Fatalf("动作个数应与 Permission_Option 一致（%d），实际为 %d：%v", len(want), len(actions), actions)
			}
			for i, o := range want {
				if actions[i]["id"] != o.OptionID || actions[i]["label"] != o.Name {
					t.Fatalf("第 %d 个动作应为 id=%q、label=%q，实际为 %v", i, o.OptionID, o.Name, actions[i])
				}
			}
		}

		h.world.OpenGate(propCActionsGate)
		h.waitTurn(turn)
	})
}
