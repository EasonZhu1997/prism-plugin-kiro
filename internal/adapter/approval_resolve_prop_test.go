package adapter

// Feature: prism-plugin-kiro, Property 30: 审批解析与持久同意
//
// 覆盖：需求 16.4、16.5、16.10
//
// 随机生成 Permission_Option 的种类与个数（含 allow_always、reject_always）、请求的 consent 元数据（scopes 与 askType）、
// resolveApproval 的 Input（空、只有空白、非空）以及 Extension_Method_List 是否含 `_session/steer`，再随机选一个选项回复。
// 无论选项种类与 consent 元数据如何：插件都只以 {"outcome":{"outcome":"selected","optionId":<所选>}} 回复，不附带 consent
// 元数据（D9），并推送一个 approval.resolve；Input 非空而未公布 steer 时仍按所选项回复、不调用 steer，并记录说明补充说明
// 未发送的中文日志（日志不含 Input 原文）；公布了 steer 时先投递 Input（恰好一次）。

import (
	"encoding/json"
	"math/rand"
	"reflect"
	"strings"
	"testing"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

const propCResolveSession = "sess_propc-resolve"

// propCResolveNote 是需求 16.10 规定的日志原文。
const propCResolveNote = "Kiro 不支持在任务进行中追加消息，补充说明未发送，请在任务结束后再发送"

func TestPropCApprovalResolveAndConsent(t *testing.T) {
	propCCheck(t, 1030, func(t *testing.T, r *rand.Rand) {
		// 1 到 5 个选项，至少一个选项取自随机种类；consent 元数据随机。
		options := propCGenOptions(r)
		for len(options) == 0 {
			options = propCGenOptions(r)
		}
		var scopes []string // nil 时 Fake 用默认的 session、workspace、user
		if r.Intn(3) > 0 {
			scopes = []string{}
			for _, s := range []string{"session", "workspace", "user"} {
				if r.Intn(2) == 0 {
					scopes = append(scopes, s)
				}
			}
		}
		askType := propCPick(r, []string{"", "implicit", "explicit", "persistent"})
		steer := r.Intn(2) == 0
		chosen := options[r.Intn(len(options))]
		var input string
		switch r.Intn(3) {
		case 1:
			input = " \t\n "
		case 2:
			// 带独有的前缀，日志中不会偶然出现它。
			input = "【补充说明ZQ7】" + propCText(r, 3, 60)
		}
		hasInput := strings.TrimSpace(input) != ""

		sc := harnessSessionScenario(propCResolveSession)
		sc.Initialize.Steer = steer
		sc.Prompt.Default = &fakeacp.TurnSpec{Steps: []fakeacp.Step{
			{Type: fakeacp.StepTool, Title: "属性测试工具", Command: "echo propc", Approval: fakeacp.Bool(true),
				Options: options, Scopes: scopes, AskType: askType, Output: "ok"},
			{Type: fakeacp.StepMessage, Text: "完成"},
		}}
		h := harnessNew(t, sc)
		sub := h.subscribe(h.native(propCResolveSession))

		turn := h.prompt(propCResolveSession, "属性测试：审批解析")
		ap := approvalTestWaitPending(h, propCResolveSession)
		mark := h.mark()
		err := h.a.ResolveApproval(h.reqCtx(), pluginbridge.ApprovalResolutionRequest{
			PluginID:          PluginID,
			Session:           h.native(propCResolveSession),
			ApprovalRequestID: ap.RequestID,
			ActionID:          chosen.OptionID,
			Input:             input,
			SourceDevice:      "harness",
		})
		if err != nil {
			t.Fatalf("ActionID 等于待处理的 optionId %q（%s）时 resolveApproval 应成功，实际为 %v", chosen.OptionID, chosen.Kind, err)
		}

		// 回复恰好一次，只含 outcome 与 optionId，不附 consent 元数据（与所选项的 kind 无关）。
		log := h.waitLog("审批回复", func(l *fakeacp.Log) bool { return len(approvalTestReplyRecords(l, mark)) >= 1 })
		replies := approvalTestReplyRecords(log, mark)
		if len(replies) != 1 {
			t.Fatalf("应只回复一次，实际 %d 次", len(replies))
		}
		var got any
		if err := json.Unmarshal(replies[0].Result, &got); err != nil {
			t.Fatalf("审批回复不是合法的 JSON：%v（%s）", err, replies[0].Result)
		}
		want := map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": chosen.OptionID}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("选项 %q（%s，scopes=%v，askType=%q）的回复应恰为 %v，实际为 %s", chosen.OptionID, chosen.Kind, scopes, askType, want, replies[0].Result)
		}

		// 补充说明：公布了 steer 时恰好投递一次，否则从不调用；未公布而 Input 非空时记录中文日志，日志不含原文。
		steers := approvalTestRequests(h, mark, kiro.MethodSessionSteer)
		wantSteers := 0
		if steer && hasInput {
			wantSteers = 1
		}
		if len(steers) != wantSteers {
			t.Fatalf("steer=%v、Input 非空=%v 时应调用 _session/steer %d 次，实际 %d 次", steer, hasInput, wantSteers, len(steers))
		}
		noted := false
		for _, line := range h.logLines() {
			noted = noted || strings.Contains(line, propCResolveNote)
			if hasInput && strings.Contains(line, input) {
				t.Fatalf("日志不应含补充说明原文：%s", line)
			}
		}
		if noted != (hasInput && !steer) {
			t.Fatalf("未公布 steer 且 Input 非空时应记录说明补充说明未发送的日志（期望 %v，实际 %v；steer=%v，Input 非空=%v）",
				hasInput && !steer, noted, steer, hasInput)
		}

		// approval.resolve 恰好一个，带所选的 action_id 与 outcome=selected。
		resolve := sub.waitFor("approval.resolve", func(e pluginbridge.PluginEvent) bool { return e.Type == eventApprovalResolve })
		p := resolve.Payload
		if p[payloadApprovalRequestID] != ap.RequestID || p[approvalPayloadActionID] != chosen.OptionID || p[approvalPayloadOutcome] != kiro.OutcomeSelected {
			t.Fatalf("approval.resolve 应标明所选的 %q：%v", chosen.OptionID, p)
		}
		if hasInput && !steer && resolve.Summary != propCResolveNote {
			t.Fatalf("未公布 steer 且 Input 非空时 approval.resolve 的 summary 应说明补充说明未发送，实际为 %q", resolve.Summary)
		}
		h.waitTurn(turn)
		sub.waitFor("终态事件", func(e pluginbridge.PluginEvent) bool {
			return propCOneOf(e.Type, eventRunCompleted, eventRunFailed, eventRunInterrupted)
		})
		resolves := 0
		for _, e := range sub.snapshot() {
			if e.Type == eventApprovalResolve {
				resolves++
			}
		}
		if resolves != 1 {
			t.Fatalf("应只推送一个 approval.resolve，实际 %d 个", resolves)
		}
	})
}
