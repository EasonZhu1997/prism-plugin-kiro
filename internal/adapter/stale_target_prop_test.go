package adapter

// Feature: prism-plugin-kiro, Property 18: 过期目标一律 control_target_stale 且零 CLI 调用
//
// 覆盖：需求 8.9、12.4、16.7、18.10
//
// 在一个有待处理审批、已得到 Option_Catalog 的 Supervised 会话上，随机生成不在各自权威集合中的目标：
//   - 不在 session/list 中的会话：conversation.select 与 attachSession（这两者只允许读取 session/list，不得加载、新建
//     或写入任何会话）；
//   - 不在 Option_Catalog 中的草稿目标：草稿的 model.switch、reasoning.switch、permission.switch 与映射不到公布模式的
//     plan.set（模式目录既无 vibe 也无 spec；没有布尔目标的草稿 plan.set 按代码返回参数错误而不是 control_target_stale:，
//     同样不发请求）；
//   - 不是待处理审批的 optionId 的 ActionID，以及不存在的审批请求 ID；
//   - 不在该会话公布选项中的切换目标（含空目标）：model.switch、reasoning.switch、permission.switch，以及没有布尔目标或映射不到公布模式的 plan.set。
// 每个操作都返回以 control_target_stale: 开头的错误；除 session/list 之外不向 Kiro CLI 发请求，也不回复审批。最后以有效
// 的 ActionID 回复一次，Fake 恰好收到这一次回复，说明之前的过期调用没有回复过审批。

import (
	"math/rand"
	"strings"
	"testing"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

// propEUnknown 返回一定不在任何权威集合中的 ID：以 zz- 开头（Kiro 的模型、模式、选项与会话 ID 都不以它开头）。
func propEUnknown(r *rand.Rand) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789-_"
	b := make([]byte, 1+r.Intn(12))
	for i := range b {
		b[i] = alphabet[r.Intn(len(alphabet))]
	}
	return "zz-" + string(b)
}

// propEStaleTarget 返回随机的切换目标：不在选项中的值、空白值、没有目标，或类型不对的目标。
func propEStaleTarget(r *rand.Rand) any {
	switch r.Intn(5) {
	case 0:
		return nil
	case 1:
		return controlTestOption("  ")
	case 2:
		return map[string]any{"option_id": 42}
	case 3:
		return propEUnknown(r)
	}
	return controlTestOption(propEUnknown(r))
}

// propEStalePlan 返回随机的、不合法的 plan.set 目标。
func propEStalePlan(r *rand.Rand) any {
	return propEPick(r, []any{nil, map[string]any{}, map[string]any{"enabled": "true"}, map[string]any{"enabled": 1}, "yes"})
}

func TestPropStaleTargetsNeverReachKiro(t *testing.T) {
	propECheck(t, 1801, func(t *testing.T, r *rand.Rand) {
		// 模式目录既无 vibe 也无 spec 与 quick-spec：任何合法的 plan.set 目标都映射不到公布的模式。
		sc := approvalTestScenario(false)
		sc.Catalog.Modes = []fakeacp.ModeSpec{{ID: "plan"}, {ID: "bug-fix"}}
		sc.Catalog.DefaultMode = "plan"
		h := harnessNew(t, sc)
		turn := h.prompt(approvalTestSession, approvalTestTool+" 看看目录")
		ap := approvalTestWaitPending(h, approvalTestSession)
		native := h.native(approvalTestSession)
		if _, ok := h.sm.Catalog(approvalTestSession); !ok {
			t.Fatal("测试前提：会话已得到 Option_Catalog")
		}

		// 每个操作检查一次：返回 control_target_stale:。
		stale := func(what string, err error) {
			t.Helper()
			if !isStaleTarget(err) {
				t.Errorf("%s：应返回以 control_target_stale: 开头的错误，实际为 %v", what, err)
			}
		}
		mark := h.mark()
		noRequests := func(what string, allowList bool) {
			t.Helper()
			for _, req := range h.requestsSince(mark) {
				if allowList && req.Method == kiro.MethodSessionList {
					continue
				}
				t.Errorf("%s：不应向 Kiro CLI 发出 %s", what, req.Method)
			}
			mark = h.mark()
		}

		// 会话不在 session/list 中。
		ghost := propEUnknown(r)
		ghostSession := pluginbridge.NativeSession{PluginID: PluginID, NativeSessionID: ghost, NativeThreadID: ghost}
		_, err := h.a.ControlSession(h.reqCtx(), pluginbridge.ControlSessionRequest{Session: ghostSession, Action: actionConversationSelect})
		stale("conversation.select", err)
		noRequests("conversation.select", true)
		_, err = h.a.AttachSession(h.reqCtx(), pluginbridge.AttachSessionRequest{PluginID: PluginID, NativeSessionID: ghost})
		stale("attachSession", err)
		noRequests("attachSession", true)

		// 草稿目标不在 Option_Catalog 中。
		draftID := "draft_" + propEUnknown(r)
		draftTestOpen(t, h, draftID, t.TempDir())
		mark = h.mark()
		for _, action := range []string{actionModelSwitch, actionReasoningSwitch, actionPermissionSwitch} {
			_, err := draftTestControl(h, draftID, action, propEStaleTarget(r))
			stale("草稿 "+action, err)
		}
		_, err = draftTestControl(h, draftID, actionPlanSet, map[string]any{"enabled": r.Intn(2) == 0})
		stale("草稿 plan.set（模式未公布）", err)
		// 草稿的 plan.set 没有布尔目标时是参数错误（draftTarget），同样不发请求。
		if _, err = draftTestControl(h, draftID, actionPlanSet, propEStalePlan(r)); err == nil || !strings.HasPrefix(err.Error(), "参数错误") {
			t.Errorf("草稿 plan.set 没有布尔目标时应返回参数错误，实际为 %v", err)
		}
		noRequests("草稿控制", false)

		// 审批：ActionID 不是待处理审批的 optionId，或审批请求不存在。
		bad := func() string {
			if r.Intn(3) == 0 {
				return ""
			}
			return propEUnknown(r)
		}
		for range 1 + r.Intn(3) {
			req := approvalTestRequest(h, ap.RequestID, bad())
			stale("resolveApproval（ActionID 过期）", h.a.ResolveApproval(h.reqCtx(), req))
			req = approvalTestRequest(h, propEUnknown(r), "accept")
			stale("resolveApproval（审批不存在）", h.a.ResolveApproval(h.reqCtx(), req))
		}
		noRequests("resolveApproval", false)
		if list := h.sm.PendingApprovals(approvalTestSession); len(list) != 1 || list[0].RequestID != ap.RequestID {
			t.Errorf("过期的调用不应影响待处理的审批，实际为 %+v", list)
		}

		// 切换目标不在该会话公布的选项中。
		for _, action := range []string{actionModelSwitch, actionReasoningSwitch, actionPermissionSwitch} {
			_, err := h.a.ControlSession(h.reqCtx(), pluginbridge.ControlSessionRequest{Session: native, Action: action, Target: propEStaleTarget(r)})
			stale(action, err)
		}
		for _, target := range []any{propEStalePlan(r), map[string]any{"enabled": r.Intn(2) == 0}} {
			_, err = h.a.ControlSession(h.reqCtx(), pluginbridge.ControlSessionRequest{Session: native, Action: actionPlanSet, Target: target})
			stale("plan.set", err)
		}
		noRequests("切换", false)

		// 有效的回复恰好一次：之前的过期调用没有回复过审批。
		if err := h.a.ResolveApproval(h.reqCtx(), approvalTestRequest(h, ap.RequestID, "accept")); err != nil {
			t.Fatalf("有效的回复应成功：%v", err)
		}
		approvalTestFinish(h, turn)
		replies := approvalTestReplies(t, h.log(), 0)
		if len(replies) != 1 || !strings.Contains(replies[0], `"optionId":"accept"`) {
			t.Errorf("整个过程应只回复一次审批（accept），实际为 %v", replies)
		}
	})
}
