package adapter

// Feature: prism-plugin-kiro, Property 6: 按会话分发与隔离
// 覆盖：需求 5.7、6.7、13.1
//
// 随机生成 2 到 4 个会话，每个会话同时有一个插件发起的 Active_Turn，脚本由随机的回复片段与工具调用组成，每一步停在各自
// 的闸门上；闸门按随机的全局顺序打开，使各会话的 session/update 在同一条连接上任意交错。每个会话各有订阅、Live 历史流与
// waitForRun：它们只收到本会话的事件（session_id、native_session、run_id 与内容中的会话标记都属于本会话），同一会话的回复
// 按到达顺序增长，终态回复等于本会话各片段的顺序拼接；用别的会话与这个 Run_ID 调用 waitForRun 得到错误，不会返回别的会话的事件。

import (
	"fmt"
	"strings"
	"testing"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

// propDIsoSide 是参与隔离检查的一个会话。
type propDIsoSide struct {
	id    string
	tag   string // 出现在本会话全部回复与工具标题中的标记，其他会话的内容里没有它
	reply string // 本会话各回复片段的顺序拼接
	gates []string
	sub   *harnessCollector[pluginbridge.PluginEvent]
	hs    *harnessCollector[pluginbridge.HistoryStreamEvent]
	turn  *kiro.Turn
	wait  <-chan waitTestResult
}

func TestPropertySessionDispatchIsolation(t *testing.T) {
	propDCheck(t, 100, 6, func(seed int64) error {
		r := propDRand(seed)
		k := propDPick(r, 2, 4)
		ids := make([]string, k)
		for i := range ids {
			ids[i] = fmt.Sprintf("sess_prop-d-iso-%d", i+1)
		}
		sc := harnessSessionScenario(ids...)
		sides := make([]*propDIsoSide, k)
		for i, id := range ids {
			s := &propDIsoSide{id: id, tag: fmt.Sprintf("〔会%d〕", i+1)}
			var steps []fakeacp.Step
			for j, n := 0, propDPick(r, 1, 4); j < n; j++ {
				gate := fmt.Sprintf("propd-iso-%d-%d", i+1, j+1)
				s.gates = append(s.gates, gate)
				steps = append(steps, fakeacp.Step{Type: fakeacp.StepGate, Name: gate})
				if r.Intn(3) == 0 {
					steps = append(steps, fakeacp.Step{Type: fakeacp.StepTool, Title: fmt.Sprintf("%s工具%d", s.tag, j+1), Command: "echo", Output: "ok"})
					continue
				}
				text := fmt.Sprintf("%s%d。", s.tag, j+1)
				s.reply += text
				steps = append(steps, fakeacp.Step{Type: fakeacp.StepMessage, Text: text, Chunks: 1 + r.Intn(3)})
			}
			steps = append(steps, fakeacp.Step{Type: fakeacp.StepMessage, Text: s.tag + "完。"})
			s.reply += s.tag + "完。"
			sc.Prompt.Rules = append(sc.Prompt.Rules, fakeacp.PromptRule{SessionID: id, Turn: fakeacp.TurnSpec{Steps: steps}})
			sides[i] = s
		}
		h := harnessNew(t, sc)
		for _, s := range sides {
			s.sub = h.subscribe(h.native(s.id))
			s.hs = h.readHistory(h.native(s.id), pluginbridge.HistoryStreamRequest{StreamID: historyTestStreamID, Limit: 1, Live: true})
		}
		for _, s := range sides {
			s.hs.waitFor("page_end", func(e pluginbridge.HistoryStreamEvent) bool { return e.Type == historyEventPageEnd })
			h.waitReleased(s.id)
		}
		for _, s := range sides {
			s.turn = h.prompt(s.id, "请处理 "+s.tag)
			s.wait = waitTestStart(h, h.ctx, h.native(s.id), s.turn.RunID())
		}
		// 各会话的闸门按随机的全局顺序打开（每个会话内部仍按脚本顺序执行）。
		var order []string
		pos := make([]int, k)
		for remaining := 0; ; remaining = 0 {
			for i, s := range sides {
				remaining += len(s.gates) - pos[i]
			}
			if remaining == 0 {
				break
			}
			i := r.Intn(k)
			for pos[i] >= len(sides[i].gates) {
				i = (i + 1) % k
			}
			order = append(order, sides[i].gates[pos[i]])
			pos[i]++
		}
		for _, g := range order {
			h.world.OpenGate(g)
		}

		for i, s := range sides {
			rec := h.waitTurn(s.turn)
			if rec.Reply != s.reply {
				return fmt.Errorf("会话 %s 的回复应为各片段的顺序拼接 %q，实际 %q", s.id, s.reply, rec.Reply)
			}
			res := waitTestReceive(t, s.wait, "waitForRun")
			if res.err != nil || res.ev.Payload[payloadSessionID] != s.id || res.ev.Payload[payloadRunID] != rec.RunID || res.ev.Summary != s.reply {
				return fmt.Errorf("会话 %s 的 waitForRun 应返回本会话的终态事件，实际 %+v、%v", s.id, res.ev, res.err)
			}
			other := sides[(i+1)%k]
			if bad := waitTestReceive(t, waitTestStart(h, h.ctx, h.native(other.id), rec.RunID), "跨会话 waitForRun"); bad.err == nil {
				return fmt.Errorf("用会话 %s 与会话 %s 的 Run_ID 调用 waitForRun 应返回错误，实际返回了 %+v", other.id, s.id, bad.ev)
			}
			term := s.sub.waitFor("终态事件", subscribeTestIsTerminal)
			if term.Summary != s.reply {
				return fmt.Errorf("会话 %s 的终态事件 summary 应为 %q，实际 %q", s.id, s.reply, term.Summary)
			}
			events := subscribeTestFlush(t, h, s.sub, s.id)
			var progress []string
			for _, e := range events {
				if got := e.Payload[payloadSessionID]; got != s.id {
					return fmt.Errorf("会话 %s 的订阅收到了 session_id 为 %v 的事件", s.id, got)
				}
				if native, _ := e.Payload[payloadNativeSession].(map[string]any); native["native_session_id"] != s.id {
					return fmt.Errorf("会话 %s 的订阅收到了属于 %v 的事件", s.id, native["native_session_id"])
				}
				if got, ok := e.Payload[payloadRunID]; ok && got != rec.RunID {
					return fmt.Errorf("会话 %s 的订阅收到了 run_id 为 %v 的事件", s.id, got)
				}
				if subscribeTestToolTitle(e) == "" && strings.Contains(e.Summary, "〔") {
					progress = append(progress, e.Summary)
				}
			}
			for j := 1; j < len(progress); j++ {
				if !strings.HasPrefix(progress[j], progress[j-1]) {
					return fmt.Errorf("会话 %s 的回复应按到达顺序增长：%q 之后是 %q", s.id, progress[j-1], progress[j])
				}
			}
			turnID := s.turn.Snapshot().UserMessageID
			s.hs.waitFor("最终内容", func(e pluginbridge.HistoryStreamEvent) bool {
				return e.Source == historySourceLive && e.Turn != nil && e.Turn.TurnID == turnID && historyTestStatus(e) == statusCompleted
			})
			prev := ""
			for _, e := range s.hs.snapshot() {
				if e.Source != historySourceLive {
					continue
				}
				if e.Turn == nil || e.Turn.TurnID != turnID {
					return fmt.Errorf("会话 %s 的历史流收到了其他 Turn 的实时事件：%s", s.id, historyTestDescribe([]pluginbridge.HistoryStreamEvent{e}))
				}
				if got := historyTestReply(e); !strings.HasPrefix(got, prev) {
					return fmt.Errorf("会话 %s 的历史流回复应按到达顺序增长：%q 之后是 %q", s.id, prev, got)
				} else {
					prev = got
				}
			}
			if prev != s.reply {
				return fmt.Errorf("会话 %s 的历史流最终回复应为 %q，实际 %q", s.id, s.reply, prev)
			}
			// 本会话的订阅与历史流的全部内容里没有其他会话的标记。
			wires := make([]string, 0, len(events)+8)
			for _, e := range events {
				wires = append(wires, eventsTestWire(t, e))
			}
			for _, e := range s.hs.snapshot() {
				for _, m := range propDTurnMessages(e) {
					wires = append(wires, m)
				}
			}
			for _, o := range sides {
				if o == s {
					continue
				}
				if err := propDForbidden(fmt.Sprintf("会话 %s 的事件", s.id), wires, []string{o.tag}); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// propDTurnMessages 返回 turn 事件中各消息的正文与各步骤的标题。
func propDTurnMessages(e pluginbridge.HistoryStreamEvent) []string {
	if e.Turn == nil {
		return nil
	}
	var out []string
	for _, m := range e.Turn.Messages {
		out = append(out, m.Content)
		if m.Progress != nil {
			for _, s := range m.Progress.Steps {
				out = append(out, s.Title, s.Detail)
			}
		}
	}
	return out
}
