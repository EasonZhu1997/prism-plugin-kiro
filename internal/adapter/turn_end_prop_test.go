package adapter

// Feature: prism-plugin-kiro, Property 11: Turn 结束仅由 prompt 响应判定
//
// 覆盖：需求 14.2
//
// 随机生成 Turn 进行中到达的更新序列：任意数量的 session_info_update（kind 为 turn_end 与 turn_completion，stopReason 与
// status 随机，常常与最终结果相反，例如 cancelled、aborted），穿插回复片段、思考片段与其他 kind 的 session_info_update。
// 在 session/prompt 的响应到达之前（Fake 停在闸门），这些更新都已被插件处理，Turn 必须仍是 Active_Turn、没有终态记录，
// waitForRun 不返回；打开闸门、响应到达之后，终态只由响应的 stopReason 决定。

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
)

const (
	propCTurnEndSession = "sess_propc-turnend"
	propCTurnEndGate    = "propc-turnend-gate"
	propCTurnEndMarker  = "【更新序列结束标记】"
	// propCTurnEndGrace 是确认 waitForRun 仍未返回之前等待的真实时间；Turn 状态本身在标记送达之后立即检查，不靠等待。
	propCTurnEndGrace = 15 * time.Millisecond
)

// propCTurnEndStops 是响应的 stopReason 与期望的终态事件类型。
var propCTurnEndStops = []struct{ stop, typ, status string }{
	{"end_turn", eventRunCompleted, statusCompleted},
	{"cancelled", eventRunInterrupted, statusInterrupted},
	{"refusal", eventRunFailed, statusFailed},
	{"max_tokens", eventRunFailed, statusFailed},
	{"max_turn_requests", eventRunFailed, statusFailed},
}

// propCTurnEndSteps 随机生成更新序列，返回步骤与其中 turn_end 与 turn_completion 的个数。
func propCTurnEndSteps(r *rand.Rand) (steps []fakeacp.Step, nEnd int) {
	raw := func(update string) {
		steps = append(steps, fakeacp.Step{Type: fakeacp.StepRaw, Update: []byte(update)})
	}
	n := r.Intn(9)
	for i := 0; i < n; i++ {
		switch r.Intn(6) {
		case 0, 1:
			raw(fmt.Sprintf(`{"sessionUpdate":"session_info_update","_meta":{"kiro":{"kind":"turn_end","stopReason":%q,"boundarySource":%q}}}`,
				propCPick(r, []string{"end_turn", "cancelled", "refusal", "max_tokens", ""}), propCPick(r, []string{"observed", "recovered"})))
			nEnd++
		case 2, 3:
			raw(fmt.Sprintf(`{"sessionUpdate":"session_info_update","_meta":{"kiro":{"kind":"turn_completion","status":%q}}}`,
				propCPick(r, []string{"completed", "aborted", "failed", "cancelled"})))
			nEnd++
		case 4:
			raw(`{"sessionUpdate":"session_info_update","_meta":{"kiro":{"kind":"context_usage","usagePercentage":0.31}}}`)
		default:
			steps = append(steps, fakeacp.Step{Type: fakeacp.StepMessage, Text: propCText(r, 1, 12)})
		}
	}
	return steps, nEnd
}

func TestPropCTurnEndOnlyByPromptResponse(t *testing.T) {
	propCCheck(t, 1011, func(t *testing.T, r *rand.Rand) {
		updates, nEnd := propCTurnEndSteps(r)
		if nEnd == 0 && r.Intn(2) == 0 {
			// 大多数轮次至少有一个 turn_end 或 turn_completion。
			updates = append(updates, fakeacp.Step{Type: fakeacp.StepRaw,
				Update: []byte(`{"sessionUpdate":"session_info_update","_meta":{"kiro":{"kind":"turn_end","stopReason":"cancelled","boundarySource":"observed"}}}`)})
			nEnd++
		}
		stop := propCPick(r, propCTurnEndStops)

		sc := harnessSessionScenario(propCTurnEndSession)
		steps := append([]fakeacp.Step{{Type: fakeacp.StepMessage, Text: "开始"}}, updates...)
		steps = append(steps,
			fakeacp.Step{Type: fakeacp.StepMessage, Text: propCTurnEndMarker},
			fakeacp.Step{Type: fakeacp.StepGate, Name: propCTurnEndGate})
		sc.Prompt.Default = &fakeacp.TurnSpec{Steps: steps, StopReason: stop.stop}
		h := harnessNew(t, sc)
		native := h.native(propCTurnEndSession)

		turn := h.prompt(propCTurnEndSession, "属性测试：Turn 结束只看 prompt 响应")
		ch := waitTestStart(h, h.ctx, native, turn.RunID())

		// 同一会话的更新按顺序处理：标记送达时，之前的 turn_end 与 turn_completion 都已处理。
		h.eventually("更新序列与标记送达", func() bool { return strings.Contains(turn.Snapshot().Reply, propCTurnEndMarker) })
		if _, ended := turn.Record(); ended {
			t.Fatalf("响应到达之前 Turn 不应结束（序列中有 %d 个 turn_end 与 turn_completion）", nEnd)
		}
		if active, ok := h.sm.ActiveTurn(propCTurnEndSession); !ok || active != turn {
			t.Fatalf("响应到达之前 Turn 应仍是 Active_Turn（序列中有 %d 个 turn_end 与 turn_completion）", nEnd)
		}
		select {
		case res := <-ch:
			t.Fatalf("响应到达之前 waitForRun 不应返回，实际返回 %q、%v", res.ev.Type, res.err)
		case <-time.After(propCTurnEndGrace):
		}

		h.world.OpenGate(propCTurnEndGate)
		res := waitTestReceive(t, ch, "prompt 的响应到达")
		if res.err != nil {
			t.Fatalf("响应到达之后 waitForRun 应返回终态事件，实际错误 %v", res.err)
		}
		if res.ev.Type != stop.typ || res.ev.Status != stop.status {
			t.Fatalf("终态应由响应的 stopReason %q 决定（%s、%s），实际为 %q、%q（序列中有 %d 个 turn_end 与 turn_completion）",
				stop.stop, stop.typ, stop.status, res.ev.Type, res.ev.Status, nEnd)
		}
		if rec := h.waitTurn(turn); rec.StopReason != stop.stop {
			t.Fatalf("终态记录的 stopReason 应为响应的 %q，实际为 %q", stop.stop, rec.StopReason)
		}
	})
}
