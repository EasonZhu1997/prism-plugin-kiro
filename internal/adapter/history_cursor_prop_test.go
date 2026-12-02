package adapter

// Feature: prism-plugin-kiro, Property 41: 历史读取的游标翻页与合成收尾
// 覆盖：需求 17.10、17.11
//
// 随机生成会话正文（0 到 30 个 Turn，随机混入引导消息与边界标记，可选地以其他客户端进行中的 Turn 收尾，即带 Synthetic_Closure）、
// session/load 的 replayLimit、_kiro/session/history 每页行数与 Limit。没有插件发起的 Active_Turn 时，readHistoryStream 与
// verifyVisibility 都先以 replayLimit 调用一次 session/load，再只以非空 beforeMessageId 向前翻页（第一个游标是回放窗口的
// oldestLoadedMessageId，之后每页游标都不同，也不是 Synthetic_Closure 的 messageId），不调用 session/new，读完以一次
// session/close 收尾；推送的 Turn 数为 min(总数, N)，按从新到旧排列；以 Synthetic_Closure 收尾的 Turn 保持进行中并标注
// “可能仍在其他客户端进行”，其他 Turn 不受影响；verifyVisibility 的结果与标记是否在用户消息中一致。

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

func TestPropertyHistoryCursorPagingAndSyntheticClosure(t *testing.T) {
	propDCheck(t, 100, 41, func(seed int64) error {
		r := propDRand(seed)
		const sess = "sess_prop-d-cursor"
		m := propDPick(r, 0, 30, 1, 19, 20, 21)
		running := r.Intn(3) == 0
		replayLimit := propDPick(r, 1, 80)
		pageLimit := propDPick(r, 1, 6)
		limit := propDPick(r, -2, 25, 0, 1, 20, 21)
		sc := harnessSessionScenario(sess)
		sc.Sessions[0].Turns = propDTurnSpecs(r, "游标", m, 0.3)
		total := m
		if running {
			total++
			sc.Sessions[0].HeldBy = &fakeacp.HolderSpec{Name: "Kiro IDE"}
			sc.Sessions[0].RunningTurn = &fakeacp.TurnSpec{User: &fakeacp.UserSpec{Text: "进行中的一轮"}, Steps: []fakeacp.Step{
				{Type: fakeacp.StepMessage, Text: "正在处理"},
				{Type: fakeacp.StepTool, Title: "进行中的工具", Command: "sleep 10"},
			}}
		}
		n := limit
		if limit < 1 || limit > historyMaxTurns {
			n = historyMaxTurns
		}
		want := min(total, n)
		h := harnessNew(t, sc)
		w := historyTestWindowReader(t, h, replayLimit, pageLimit)

		// checkCalls 检查 mark 之后 Fake 收到的这个会话的请求：一次 session/load（带 replayLimit）、若干次带非空且各不相同的
		// beforeMessageId 的 _kiro/session/history，最后一次 session/close，没有 session/new。
		checkCalls := func(what string, mark int64) error {
			h.waitReleased(sess)
			var methods []string
			for _, rec := range h.requestsSince(mark) {
				if rec.SessionID == sess {
					methods = append(methods, rec.Method)
				}
			}
			if len(methods) < 2 || methods[0] != kiro.MethodSessionLoad || methods[len(methods)-1] != kiro.MethodSessionClose {
				return fmt.Errorf("%s：应先 session/load 最后 session/close，实际 %v", what, methods)
			}
			for _, method := range methods[1 : len(methods)-1] {
				if method != kiro.MethodKiroSessionHistory {
					return fmt.Errorf("%s：加载与关闭之间只应翻页，实际 %v", what, methods)
				}
			}
			loads := historyTestRequests(h, mark, kiro.MethodSessionLoad, sess)
			if got := historyTestParam(t, loads[0], "_meta.kiro.replayLimit"); got != strconv.Itoa(replayLimit) {
				return fmt.Errorf("%s：session/load 的 replayLimit 应为 %d，实际 %q", what, replayLimit, got)
			}
			windows, cursors := historyTestPaging(t, h, mark)
			if len(windows) != 1 {
				return fmt.Errorf("%s：应加载一次，实际 %d 次", what, len(windows))
			}
			pages := historyTestRequests(h, mark, kiro.MethodKiroSessionHistory, sess)
			if len(pages) != len(cursors) {
				return fmt.Errorf("%s：翻页请求数不一致", what)
			}
			if windows[0] == "" && len(cursors) > 0 {
				return fmt.Errorf("%s：整段会话已回放，不应再翻页（游标 %v）", what, cursors)
			}
			for i, c := range cursors {
				switch {
				case c == "":
					return fmt.Errorf("%s：_kiro/session/history 必须带非空 beforeMessageId", what)
				case strings.HasSuffix(c, "-synthetic"):
					return fmt.Errorf("%s：Synthetic_Closure 的 messageId %q 不能作为游标", what, c)
				case slices.Contains(cursors[:i], c):
					return fmt.Errorf("%s：游标 %q 重复，没有前进（%v）", what, c, cursors)
				case i == 0 && c != windows[0]:
					return fmt.Errorf("%s：第一个游标应为回放窗口的 oldestLoadedMessageId %q，实际 %q", what, windows[0], c)
				}
				if got := historyTestParam(t, pages[i], "limit"); got != strconv.Itoa(pageLimit) {
					return fmt.Errorf("%s：每页行数应为 %d，实际 %q", what, pageLimit, got)
				}
			}
			return nil
		}

		// readHistoryStream。
		mark := h.mark()
		events := historyTestReadVia(t, h, w, sess, limit)
		turns, err := propDInitialTurns(events, historyEventEnd)
		if err != nil {
			return err
		}
		if len(turns) != want {
			return fmt.Errorf("M=%d running=%v replayLimit=%d 每页 %d Limit=%d：应推送 %d 个 Turn，实际 %d 个",
				m, running, replayLimit, pageLimit, limit, want, len(turns))
		}
		for i, ev := range turns {
			turn := *ev.Turn
			if len(turn.Messages) != 2 {
				return fmt.Errorf("第 %d 个 Turn 应有用户消息与助手消息，实际 %d 条", i+1, len(turn.Messages))
			}
			assistant := turn.Messages[1]
			elsewhere := assistant.Metadata[historyMetaElsewhere] == true
			if running && i == 0 {
				if assistant.Status != statusRunning || turn.Messages[0].Content != "进行中的一轮" || !elsewhere ||
					!strings.Contains(assistant.Content, "可能仍在其他客户端进行") || assistant.Progress == nil || assistant.Progress.Status != statusRunning {
					return fmt.Errorf("以 Synthetic_Closure 收尾的 Turn 应保持进行中并标注：%q %q %v", turn.Messages[0].Content, assistant.Status, assistant.Metadata)
				}
				continue
			}
			round := m - i
			if running {
				round = m - i + 1
			}
			if propDUserRound(turn) != round || assistant.Status != statusCompleted || elsewhere {
				return fmt.Errorf("第 %d 个 Turn 应是第 %d 轮且已完成：第 %d 轮、%q、%v", i+1, round, propDUserRound(turn), assistant.Status, assistant.Metadata)
			}
		}
		if err := checkCalls("readHistoryStream", mark); err != nil {
			return err
		}

		// verifyVisibility：标记在某个用户消息中，或从未出现。
		found := m > 0 && r.Intn(4) > 0
		marker := "游标 第 9999 轮"
		if found {
			marker = fmt.Sprintf("游标 第 %d 轮", 1+r.Intn(m))
		}
		mark = h.mark()
		res, err := w.VerifyVisibility(h.reqCtx(), h.native(sess), marker)
		if err != nil {
			return fmt.Errorf("verifyVisibility 应成功：%w", err)
		}
		if res.Visible != found {
			return fmt.Errorf("标记 %q 的 Visible 应为 %v，实际 %+v", marker, found, res)
		}
		return checkCalls("verifyVisibility", mark)
	})
}
