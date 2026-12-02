package adapter

// Feature: prism-plugin-kiro, Property 10: Stop_Reason 到终态事件的映射
//
// 覆盖：需求 4.8、13.10、14.1、14.3、14.4、14.5、14.6、14.7、14.12
//
// 随机生成 Turn 的结束信号（各 Stop_Reason、各种 JSON-RPC 错误含 UsageLimitReachedError、进程意外退出）与最终回复（长短不一，
// 含超过 600 个字符的），以进程内的 Fake_ACP_Agent 执行，比较两条出口：adapter.waitForRun 的返回值与订阅收到的终态事件。
// 二者必须相同，并符合设计中的单一映射：end_turn→run.completed（summary 为最终回复的前 600 个字符）；cancelled→run.interrupted；
// refusal、max_tokens、max_turn_requests→run.failed（中文原因）；prompt 的 JSON-RPC 错误或进程意外退出→run.failed（脱敏的中文
// 原因），UsageLimitReachedError 的 summary 恰为固定提示；payload 恒含 run_id 与 session_id。

import (
	"math/rand"
	"reflect"
	"strings"
	"testing"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

const (
	propCTerminalSession = "sess_propc-terminal"
	// propCTerminalSecret 是混在 JSON-RPC 错误消息里的邮箱：脱敏之后不得出现在 summary 中。
	propCTerminalSecret = "someone.private@example.com"
)

// propCTerminalCase 是一轮的输入：结束信号的种类与 Turn 的最终回复。
type propCTerminalCase struct {
	kind  string // end_turn、cancelled、refusal、max_tokens、max_turn_requests、usage、rpc_error、exit
	reply string
	code  int    // rpc_error 的 JSON-RPC 错误码
	msg   string // rpc_error 的错误消息（含 propCTerminalSecret）
}

var propCTerminalKinds = []string{"end_turn", "cancelled", "refusal", "max_tokens", "max_turn_requests", "usage", "rpc_error", "exit"}

func propCGenTerminal(r *rand.Rand) propCTerminalCase {
	c := propCTerminalCase{kind: propCPick(r, propCTerminalKinds)}
	switch n := r.Intn(10); {
	case n == 0:
		c.reply = "" // 没有回复
	case n < 3:
		c.reply = propCText(r, 590, 1500) // 跨过 600 个字符的边界
	default:
		c.reply = propCText(r, 1, 80)
	}
	c.code = propCPick(r, []int{-32603, -32602, -32000, -32001})
	c.msg = "Kiro 内部故障 " + propCText(r, 3, 20) + " " + propCTerminalSecret
	return c
}

// propCTerminalScenario 返回预置会话的场景，prompt 的默认脚本按 c 的结束信号构造：先给出最终回复，再以该信号结束。
func propCTerminalScenario(c propCTerminalCase) *fakeacp.Scenario {
	sc := harnessSessionScenario(propCTerminalSession)
	spec := fakeacp.TurnSpec{}
	if c.reply != "" {
		spec.Steps = append(spec.Steps, fakeacp.Step{Type: fakeacp.StepMessage, Text: c.reply})
	}
	switch c.kind {
	case "end_turn":
	case "cancelled", "refusal", "max_tokens", "max_turn_requests":
		spec.StopReason = c.kind
	case "usage":
		spec.Error = &fakeacp.ErrorSpec{Preset: fakeacp.PresetUsageLimit}
	case "rpc_error":
		spec.Error = &fakeacp.ErrorSpec{Code: c.code, Message: c.msg}
	case "exit":
		spec.Steps = append(spec.Steps, fakeacp.Step{Type: fakeacp.StepExit, Code: 3})
	}
	sc.Prompt.Default = &spec
	return sc
}

func TestPropCTerminalMapping(t *testing.T) {
	propCCheck(t, 1010, func(t *testing.T, r *rand.Rand) {
		c := propCGenTerminal(r)
		h := harnessNew(t, propCTerminalScenario(c))
		native := h.native(propCTerminalSession)
		sub := h.subscribe(native)

		turn := h.prompt(propCTerminalSession, "属性测试：终态映射")
		runID := turn.RunID()
		// 等待可能在 Turn 结束之前开始，也可能在之后：两种时机下返回值都应相同。
		got := waitTestCall(t, h, native, runID)
		if got.err != nil {
			t.Fatalf("%+v：WaitForRun 应返回终态事件，实际错误 %v", c.kind, got.err)
		}
		ev := got.ev
		pushed := sub.waitFor("订阅收到的终态事件", func(e pluginbridge.PluginEvent) bool {
			return propCOneOf(e.Type, eventRunCompleted, eventRunInterrupted, eventRunFailed)
		})

		// 两条出口取自同一映射：事件完全相同（订阅的终态事件恰有一个）。
		if !reflect.DeepEqual(ev, pushed) {
			t.Fatalf("%s：waitForRun 的返回值与订阅的终态事件应相同：\nwaitForRun %+v\n订阅       %+v", c.kind, ev, pushed)
		}
		if n := propCCountTerminal(sub.snapshot()); n != 1 {
			t.Fatalf("%s：订阅应恰好收到 1 个终态事件，实际 %d 个", c.kind, n)
		}

		// payload 恒含 run_id 与 session_id。
		if ev.Payload[payloadRunID] != runID || ev.Payload[payloadSessionID] != propCTerminalSession {
			t.Fatalf("%s：终态 payload 应含 run_id %q 与 session_id %q，实际为 %v", c.kind, runID, propCTerminalSession, ev.Payload)
		}

		switch c.kind {
		case "end_turn":
			want := propCPrefixRunes(c.reply, eventsSummaryRunes)
			if ev.Type != eventRunCompleted || ev.Status != statusCompleted || ev.Summary != want {
				t.Fatalf("end_turn 应为 run.completed、completed，summary 为最终回复的前 600 个字符：\n得到 %q、%q、%q\n应为 %q", ev.Type, ev.Status, ev.Summary, want)
			}
		case "cancelled":
			if ev.Type != eventRunInterrupted || ev.Status != statusInterrupted {
				t.Fatalf("cancelled 应为 run.interrupted、interrupted，实际为 %q、%q", ev.Type, ev.Status)
			}
		default:
			if ev.Type != eventRunFailed || ev.Status != statusFailed {
				t.Fatalf("%s 应为 run.failed、failed，实际为 %q、%q", c.kind, ev.Type, ev.Status)
			}
			if !propCHasHan(ev.Summary) {
				t.Fatalf("%s：run.failed 的 summary 应是中文原因，实际为 %q", c.kind, ev.Summary)
			}
			if strings.Contains(ev.Summary, propCTerminalSecret) {
				t.Fatalf("%s：summary 应已脱敏，实际为 %q", c.kind, ev.Summary)
			}
			if c.kind == "usage" && ev.Summary != waitTestUsageText {
				t.Fatalf("UsageLimitReachedError 的 summary 应恰为 %q，实际为 %q", waitTestUsageText, ev.Summary)
			}
			if c.kind != "usage" && ev.Summary == waitTestUsageText {
				t.Fatalf("%s 不是额度用尽，summary 不应是额度提示", c.kind)
			}
			exited, _ := ev.Payload[payloadProcessExited].(bool)
			if exited != (c.kind == "exit") {
				t.Fatalf("%s：process_exited 应为 %v，实际为 %v", c.kind, c.kind == "exit", ev.Payload[payloadProcessExited])
			}
		}

		// 记录与映射一致：事件取自 Turn 的终态记录。
		rec := h.waitTurn(turn)
		wantStatus := map[string]kiro.TurnStatus{"end_turn": kiro.TurnCompleted, "cancelled": kiro.TurnInterrupted}[c.kind]
		if wantStatus != "" && rec.Status != wantStatus {
			t.Fatalf("%s：Turn 的终态记录应为 %s，实际为 %s", c.kind, wantStatus, rec.Status)
		}
	})
}

// propCCountTerminal 返回事件中终态事件（run.completed、run.interrupted、run.failed）的个数。
func propCCountTerminal(events []pluginbridge.PluginEvent) int {
	n := 0
	for _, e := range events {
		if propCOneOf(e.Type, eventRunCompleted, eventRunInterrupted, eventRunFailed) {
			n++
		}
	}
	return n
}
