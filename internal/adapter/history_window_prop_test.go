package adapter

// Feature: prism-plugin-kiro, Property 13: 历史截断、排序与初始修订
// 覆盖：需求 17.1、17.2
//
// 随机生成 Turn 数量 M（0–30，含 19、20、21 等边界）与 Limit（-5–30，含小于 1 与大于 20 的值），会话中随机混入引导消息
// （并入当前 Turn，不产生额外的 Turn）与边界标记。经 Fake 读取历史，检查：推送恰好 min(M, N) 个 Turn（1≤Limit≤20 时
// N=Limit，否则 N=20），从新到旧排列，每个都是 source=initial、operation=append、Revision=1，随后 Live 为 false 时推 end，
// 为 true 时推 page_end。

import (
	"fmt"
	"testing"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"
)

func TestPropertyHistoryWindowTruncationOrderAndRevision(t *testing.T) {
	propDCheck(t, 100, 13, func(seed int64) error {
		r := propDRand(seed)
		m := propDPick(r, 0, 30, 1, 19, 20, 21)
		limit := propDPick(r, -5, 30, 0, 1, 19, 20, 21)
		live := r.Intn(2) == 0
		const sess = "sess_prop-d-window"

		sc := harnessSessionScenario(sess)
		sc.Sessions[0].Turns = propDTurnSpecs(r, "窗口", m, 0.35)
		h := harnessNew(t, sc)
		hs := h.readHistory(h.native(sess), pluginbridge.HistoryStreamRequest{StreamID: historyTestStreamID, Limit: limit, Live: live})
		tail := historyEventEnd
		if live {
			tail = historyEventPageEnd
		}
		hs.waitFor("初始读取的收尾事件", func(e pluginbridge.HistoryStreamEvent) bool { return e.Type == tail || e.Type == historyEventError })
		if !live {
			hs.waitClosed("end 之后 channel 关闭")
		}
		events := hs.snapshot()
		turns, err := propDInitialTurns(events, tail)
		if err != nil {
			return fmt.Errorf("M=%d Limit=%d Live=%v：%w", m, limit, live, err)
		}

		n := limit
		if limit < 1 || limit > 20 {
			n = 20
		}
		want := min(m, n)
		if len(turns) != want {
			return fmt.Errorf("M=%d Limit=%d：应推送 %d 个 Turn，实际 %d 个", m, limit, want, len(turns))
		}
		for i, ev := range turns {
			if ev.Source != historySourceInitial || ev.Operation != historyOpAppend || ev.Turn.Revision != 1 {
				return fmt.Errorf("第 %d 个事件应为 initial/append/Revision 1，实际 %s/%s/%d", i+1, ev.Source, ev.Operation, ev.Turn.Revision)
			}
			if round := propDUserRound(*ev.Turn); round != m-i {
				return fmt.Errorf("M=%d Limit=%d：第 %d 个事件应是第 %d 轮（从新到旧），实际是第 %d 轮", m, limit, i+1, m-i, round)
			}
			if i > 0 && ev.Turn.OrderKey >= turns[i-1].Turn.OrderKey {
				return fmt.Errorf("OrderKey 应从新到旧严格递减：%s 之后是 %s", turns[i-1].Turn.OrderKey, ev.Turn.OrderKey)
			}
		}
		hs.stop()
		hs.waitClosed("取消之后 channel 关闭")
		return nil
	})
}
