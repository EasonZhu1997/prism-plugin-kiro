package adapter

// Feature: prism-plugin-kiro, Property 15: Live 修订严格递增
// 覆盖：需求 17.5
//
// 随机生成 Active_Turn 的可见内容变化序列（回复片段、工具调用与不可见的思考，每一步停在各自的闸门上），经 Live 历史流读取：
// 新 Turn 的第一个实时事件用 append、Revision 为 1；读取时 Turn 已在进行中（初始页以 Revision 1 推送过）则第一个实时
// 事件用 replace、Revision 为 2。此后同一 TurnID 的事件都用 replace，Revision 严格递增，内容只增不减。推送间隔与
// 等待 turn_start 的计时都在注入的时钟上推进，不依赖真实 sleep。

import (
	"fmt"
	"strings"
	"testing"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

// propDLiveStage 是 Active_Turn 的一步：kind 为 message、tool 或 thought；可见的两种使本步之后的内容变化。
type propDLiveStage struct {
	kind string
	text string
}

func TestPropertyHistoryLiveRevisionsStrictlyIncrease(t *testing.T) {
	propDCheck(t, 100, 15, func(seed int64) error {
		r := propDRand(seed)
		const sess = "sess_prop-d-live"
		n := propDPick(r, 1, 6)
		early := r.Intn(3) == 0 // 读取时 Turn 已在进行中
		var stages []propDLiveStage
		var steps []fakeacp.Step
		for k := 1; k <= n; k++ {
			gate := fmt.Sprintf("propd-live-%d", k)
			steps = append(steps, fakeacp.Step{Type: fakeacp.StepGate, Name: gate})
			switch r.Intn(3) {
			case 0:
				text := fmt.Sprintf("片段%d。", k)
				stages = append(stages, propDLiveStage{"message", text})
				steps = append(steps, fakeacp.Step{Type: fakeacp.StepMessage, Text: text, Chunks: 1 + r.Intn(3)})
			case 1:
				title := fmt.Sprintf("工具%d", k)
				stages = append(stages, propDLiveStage{"tool", title})
				steps = append(steps, fakeacp.Step{Type: fakeacp.StepTool, Title: title, Command: "echo", Output: "ok"})
			default:
				stages = append(stages, propDLiveStage{"thought", fmt.Sprintf("机密思考%d", k)})
				steps = append(steps, fakeacp.Step{Type: fakeacp.StepThought, Text: stages[len(stages)-1].text, Chunks: 1 + r.Intn(2)})
			}
		}
		sc := harnessSessionScenario(sess)
		if r.Intn(2) == 0 {
			sc.Sessions[0].Turns = propDTurnSpecs(r, "实时", 1, 0)
		}
		sc.Prompt.Default = &fakeacp.TurnSpec{Steps: steps}
		h := harnessNew(t, sc, harnessManualClock())

		var active *kiro.Turn
		if early {
			active = h.prompt(sess, "请开始")
			h.eventually("Turn 已受理", func() bool { return active.Snapshot().UserMessageID != "" })
		}
		hs := h.readHistory(h.native(sess), pluginbridge.HistoryStreamRequest{StreamID: historyTestStreamID, Limit: 5, Live: true})
		hs.waitFor("page_end", func(e pluginbridge.HistoryStreamEvent) bool { return e.Type == historyEventPageEnd })

		var turnID string
		if !early {
			active = h.prompt(sess, "请开始")
		}
		if early {
			turnID = active.Snapshot().UserMessageID
		} else {
			first := propDAwaitLive(h, hs, "新 Turn 的 append", func(e pluginbridge.HistoryStreamEvent) bool { return e.Source == historySourceLive })
			turnID = first.Turn.TurnID
		}
		reply, tools := "", 0
		for k, st := range stages {
			h.world.OpenGate(fmt.Sprintf("propd-live-%d", k+1))
			switch st.kind {
			case "message":
				reply += st.text
			case "tool":
				tools++
			default:
				continue // 思考不改变可见内容，不要求有推送
			}
			wantReply, wantTools := reply, tools
			propDAwaitLive(h, hs, fmt.Sprintf("第 %d 步之后的内容", k+1), func(e pluginbridge.HistoryStreamEvent) bool {
				return e.Source == historySourceLive && e.Turn != nil && e.Turn.TurnID == turnID &&
					historyTestReply(e) == wantReply && len(historyTestSteps(e)) == wantTools
			})
		}
		h.waitTurn(active)
		propDAwaitLive(h, hs, "最终内容", func(e pluginbridge.HistoryStreamEvent) bool {
			return e.Source == historySourceLive && e.Turn != nil && e.Turn.TurnID == turnID && historyTestStatus(e) == statusCompleted
		})

		// 检查 page_end 之后推送的全部实时事件。
		var live []pluginbridge.HistoryStreamEvent
		for i, ev := range hs.snapshot() {
			if ev.Type == historyEventPageEnd {
				live = hs.snapshot()[i+1:]
				break
			}
		}
		if len(live) == 0 {
			return fmt.Errorf("没有实时事件")
		}
		prev, prevReply, prevTools := int64(1), "", 0
		if !early {
			prev = 0
		}
		for i, ev := range live {
			if ev.Type != historyEventTurn || ev.Turn == nil || ev.Source != historySourceLive || ev.Turn.TurnID != turnID {
				return fmt.Errorf("实时阶段只应推送该 Turn 的 live turn 事件：%s", historyTestDescribe(live))
			}
			wantOp := historyOpReplace
			if i == 0 && !early {
				wantOp = historyOpAppend
			}
			if ev.Operation != wantOp {
				return fmt.Errorf("第 %d 个实时事件应为 %s，实际为 %s", i+1, wantOp, ev.Operation)
			}
			if i == 0 && ev.Turn.Revision != prev+1 {
				return fmt.Errorf("第一个实时事件的 Revision 应为 %d，实际为 %d", prev+1, ev.Turn.Revision)
			}
			if ev.Turn.Revision <= prev {
				return fmt.Errorf("Revision 应严格递增：%d 之后是 %d（%s）", prev, ev.Turn.Revision, historyTestDescribe(live))
			}
			prev = ev.Turn.Revision
			if got := historyTestReply(ev); !strings.HasPrefix(got, prevReply) || len(historyTestSteps(ev)) < prevTools {
				return fmt.Errorf("可见内容只应增加：%q 之后是 %q", prevReply, got)
			}
			prevReply, prevTools = historyTestReply(ev), len(historyTestSteps(ev))
			for _, m := range ev.Turn.Messages {
				if strings.Contains(m.Content, "机密思考") {
					return fmt.Errorf("实时事件含思考内容：%q", m.Content)
				}
			}
		}
		if prevReply != reply || prevTools != tools {
			return fmt.Errorf("最终内容应为 %q 与 %d 个工具，实际 %q 与 %d 个", reply, tools, prevReply, prevTools)
		}
		hs.stop()
		hs.waitClosed("取消之后 channel 关闭")
		return nil
	})
}
