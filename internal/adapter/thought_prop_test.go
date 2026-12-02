package adapter

// Feature: prism-plugin-kiro, Property 12: 思考内容排除
// 覆盖：需求 13.3、14.3、17.6
//
// 随机交错 agent_thought_chunk、回复片段与工具调用（片段数随机），并让历史 Turn 里也带思考：Turn 结束后，助手回复正文
// （TurnRecord.Reply 与终态事件的 summary）等于回复片段的拼接，订阅收到的每个 Plugin_Event（summary 与整个 JSON）、Live
// 历史流与初始历史的每个事件都不含任何思考文本。

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
)

func TestPropertyThoughtContentExcluded(t *testing.T) {
	propDCheck(t, 100, 12, func(seed int64) error {
		r := propDRand(seed)
		const sess = "sess_prop-d-thought"
		var steps []fakeacp.Step
		var thoughts []string
		reply := ""
		for k, n := 0, propDPick(r, 1, 8); k < n; k++ {
			switch r.Intn(3) {
			case 0:
				text := fmt.Sprintf("机密思考%d-%d", seed&0xffff, k)
				thoughts = append(thoughts, text)
				steps = append(steps, fakeacp.Step{Type: fakeacp.StepThought, Text: text, Chunks: 1 + r.Intn(3)})
			case 1:
				text := fmt.Sprintf("回复%d。", k)
				reply += text
				steps = append(steps, fakeacp.Step{Type: fakeacp.StepMessage, Text: text, Chunks: 1 + r.Intn(3)})
			default:
				steps = append(steps, fakeacp.Step{Type: fakeacp.StepTool, Title: fmt.Sprintf("工具%d", k), Command: "echo", Output: "ok"})
			}
		}
		// 保证至少有一个思考与一段回复，使检查有意义。
		text := fmt.Sprintf("机密思考%d-末", seed&0xffff)
		thoughts = append(thoughts, text)
		steps = append(steps, fakeacp.Step{Type: fakeacp.StepThought, Text: text})
		steps = append(steps, fakeacp.Step{Type: fakeacp.StepMessage, Text: "结尾。"})
		reply += "结尾。"

		sc := harnessSessionScenario(sess)
		// 历史 Turn 的思考也在回放与翻页中出现（由 Fake 按 thought 步骤回放）。
		old := propDTurnSpecs(r, "旧", 1, 0)
		old[0].Steps = append([]fakeacp.Step{{Type: fakeacp.StepThought, Text: "机密思考-历史"}}, old[0].Steps...)
		sc.Sessions[0].Turns = old
		thoughts = append(thoughts, "机密思考-历史")
		sc.Prompt.Default = &fakeacp.TurnSpec{Steps: steps}
		h := harnessNew(t, sc)

		sub := h.subscribe(h.native(sess))
		hs := h.readHistory(h.native(sess), pluginbridge.HistoryStreamRequest{StreamID: historyTestStreamID, Limit: 5, Live: true})
		hs.waitFor("page_end", func(e pluginbridge.HistoryStreamEvent) bool { return e.Type == historyEventPageEnd })
		h.waitReleased(sess)

		turn := h.prompt(sess, "请回答")
		rec := h.waitTurn(turn)
		if rec.Reply != reply {
			return fmt.Errorf("回复正文应为回复片段的拼接 %q，实际 %q", reply, rec.Reply)
		}
		term := sub.waitFor("终态事件", subscribeTestIsTerminal)
		if term.Summary != reply {
			return fmt.Errorf("终态事件的 summary 应为 %q，实际 %q", reply, term.Summary)
		}
		turnID := turn.Snapshot().UserMessageID
		hs.waitFor("最终内容", func(e pluginbridge.HistoryStreamEvent) bool {
			return e.Source == historySourceLive && e.Turn != nil && e.Turn.TurnID == turnID && historyTestStatus(e) == statusCompleted
		})
		events := subscribeTestFlush(t, h, sub, sess)
		var wires []string
		for _, e := range events {
			wires = append(wires, eventsTestWire(t, e))
		}
		for _, e := range hs.snapshot() {
			data, err := json.Marshal(e)
			if err != nil {
				return err
			}
			wires = append(wires, string(data))
		}
		for _, th := range thoughts {
			for _, w := range wires {
				if strings.Contains(w, th) {
					return fmt.Errorf("思考内容 %q 不应出现在事件中：%s", th, w)
				}
			}
		}
		// 终态时的历史流内容：助手回复只含回复片段。
		for _, e := range hs.snapshot() {
			if e.Source == historySourceLive && e.Turn != nil && historyTestStatus(e) == statusCompleted && historyTestReply(e) != reply {
				return fmt.Errorf("历史流中的助手回复应为 %q，实际 %q", reply, historyTestReply(e))
			}
		}
		return nil
	})
}
