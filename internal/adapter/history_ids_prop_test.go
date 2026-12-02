package adapter

// Feature: prism-plugin-kiro, Property 14: TurnID/OrderKey 稳定
// 覆盖：需求 17.4（并涉及 17.3、17.10 中引导消息并入当前 Turn 的规则）
//
// 随机生成会话正文（1–25 个 Turn，随机混入思考、工具、回复、引导消息与 Turn 之后的边界标记），对同一会话读取两次，再以随机的
// replayLimit 与翻页大小（让回放窗口与翻页游标随机地落在引导消息、边界标记之间）用另一个 Adapter 读取一次，检查同一 Turn 的
// TurnID 与 OrderKey 逐项相同，TurnID 互不相同且等于用户消息的 messageId，引导消息与边界标记不产生额外的 Turn。

import (
	"fmt"
	"slices"
	"testing"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"
)

func TestPropertyHistoryTurnIDOrderKeyStable(t *testing.T) {
	propDCheck(t, 100, 14, func(seed int64) error {
		r := propDRand(seed)
		m := propDPick(r, 1, 25, 1, 2, 20)
		const sess = "sess_prop-d-ids"
		sc := harnessSessionScenario(sess)
		sc.Sessions[0].Turns = propDTurnSpecs(r, "标识", m, 0.5)
		h := harnessNew(t, sc)

		read := func(a *Adapter, limit int) ([]pluginbridge.HistoryTurn, error) {
			events := historyTestReadVia(t, h, a, sess, limit)
			turns, err := propDInitialTurns(events, historyEventEnd)
			if err != nil {
				return nil, err
			}
			out := make([]pluginbridge.HistoryTurn, len(turns))
			for i, ev := range turns {
				out[i] = *ev.Turn
			}
			return out, nil
		}
		first, err := read(h.a, 0)
		if err != nil {
			return err
		}
		second, err := read(h.a, 0)
		if err != nil {
			return err
		}
		if want := min(m, historyMaxTurns); len(first) != want {
			return fmt.Errorf("M=%d：应读到 %d 个 Turn，实际 %d 个（引导消息或边界标记产生了额外的 Turn？）", m, want, len(first))
		}
		if a, b := historyTestKeys(first), historyTestKeys(second); !slices.Equal(a, b) {
			return fmt.Errorf("两次读取的 TurnID 与 OrderKey 应相同：\n  第一次 %v\n  第二次 %v", a, b)
		}
		seen := map[string]bool{}
		for _, turn := range first {
			if len(turn.Messages) == 0 || turn.TurnID != turn.Messages[0].ID || seen[turn.TurnID] {
				return fmt.Errorf("TurnID 应等于用户消息的 messageId 且互不相同：%s", historyTestKeys(first))
			}
			seen[turn.TurnID] = true
		}

		// 回放窗口与翻页游标随机落在引导消息处：另一个 Adapter 以小的 replayLimit 与翻页大小读取，结果与整段读取相同。
		replayLimit, pageLimit, limit := propDPick(r, 1, 60), propDPick(r, 1, 6), propDPick(r, 1, 20, 20)
		w := historyTestWindowReader(t, h, replayLimit, pageLimit)
		windowed, err := read(w, limit)
		if err != nil {
			return err
		}
		wantN := min(len(first), limit)
		if got, want := historyTestKeys(windowed), historyTestKeys(first[:wantN]); !slices.Equal(got, want) {
			return fmt.Errorf("replayLimit=%d、翻页 %d 行、Limit=%d 读取的 TurnID 与 OrderKey 应与整段读取相同：\n  整段 %v\n  这次 %v",
				replayLimit, pageLimit, limit, want, got)
		}
		return nil
	})
}
