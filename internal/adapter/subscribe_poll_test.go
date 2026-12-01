package adapter

// 本文件测试 subscribe.go 的 session/list 轮询（任务 19.2）：以 kiro.ManualClock 推进轮询间隔，检查标题、updatedAt、status
// 变化与会话消失后推送的 session.info（设计决定 D13）与 session.deleted（都带 session_hint）、多个订阅共用一次读取且同一
// 时刻至多一次、没有订阅时停止轮询、插件发起的 Active_Turn 期间不比较，以及全程没有插件的 session/load。其他 Kiro 客户端
// 的改动由同一 World 中另一个 Fake 实例经 ACP 完成（subscribeTestOtherClient）。共用的辅助在 subscribe_push_test.go。

import (
	"context"
	"io"
	"slices"
	"testing"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

// subscribeTestOtherClient 是模拟其他 Kiro 客户端（例如 Kiro IDE）的 Fake 实例：与插件的实例共用同一个 World 的会话存储，
// 经 ACP 修改会话，插件只能从 session/list 看到这些变化。
type subscribeTestOtherClient struct {
	t    *testing.T
	proc *fakeacp.Process
	conn *kiro.Conn
}

// subscribeTestOther 启动一个其他客户端并完成 initialize，测试结束时结束它。
func subscribeTestOther(t *testing.T, h *harness) *subscribeTestOtherClient {
	t.Helper()
	proc := h.world.Spawn("acp", "--agent-engine=v3")
	go func() { _, _ = io.Copy(io.Discard, proc.Stderr) }()
	conn := kiro.NewConn(proc.Stdout, proc.Stdin, kiro.ConnOptions{Logger: redact.NewLogger(io.Discard, redact.New())})
	t.Cleanup(func() {
		_ = conn.Close()
		_ = proc.Stdin.Close()
		_ = proc.Kill()
	})
	c := &subscribeTestOtherClient{t: t, proc: proc, conn: conn}
	c.call(kiro.MethodInitialize, map[string]any{
		"protocolVersion":    kiro.ACPProtocolVersion,
		"clientCapabilities": map[string]any{},
		"clientInfo":         map[string]any{"name": "Kiro IDE", "version": "0.0.0"},
	})
	return c
}

func (c *subscribeTestOtherClient) call(method string, params any) {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), harnessTimeout)
	defer cancel()
	if err := c.conn.Call(ctx, method, params, nil); err != nil {
		c.t.Fatalf("其他客户端调用 %s 失败：%v", method, err)
	}
}

// rename 经 _kiro/session/rename 修改会话标题（标题与 updatedAt 都会变化）。
func (c *subscribeTestOtherClient) rename(sessionID, title string) {
	c.t.Helper()
	c.call(kiro.MethodKiroSessionRename, map[string]any{"sessionId": sessionID, "title": title})
}

// remove 经 session/delete 删除会话。
func (c *subscribeTestOtherClient) remove(sessionID string) {
	c.t.Helper()
	c.call(kiro.MethodSessionDelete, map[string]any{"sessionId": sessionID})
}

// runTurn 在会话中完成一个 Turn（session/load、session/prompt、session/close）：updatedAt 变化，标题不变；插件进程的
// session/list 中的 status 也不变（status 只反映各自的进程）。
func (c *subscribeTestOtherClient) runTurn(sessionID, cwd, text string) {
	c.t.Helper()
	c.call(kiro.MethodSessionLoad, map[string]any{"sessionId": sessionID, "cwd": cwd, "mcpServers": []any{}})
	c.call(kiro.MethodSessionPrompt, map[string]any{"sessionId": sessionID, "prompt": []any{map[string]any{"type": "text", "text": text}}})
	c.call(kiro.MethodSessionClose, map[string]any{"sessionId": sessionID})
}

// subscribeTestWatch 返回会话的轮询状态的副本；会话没有被订阅时 ok 为 false。
func subscribeTestWatch(h *harness, sessionID string) (subscribeWatch, bool) {
	st := h.a.subs
	st.mu.Lock()
	defer st.mu.Unlock()
	w := st.watches[sessionID]
	if w == nil {
		return subscribeWatch{}, false
	}
	return *w, true
}

// subscribeTestAwaitIdle 等待轮询空闲：各会话的基线都已记录（在某次 session/list 结果中看到过），轮询 goroutine 正在
// ManualClock 上计时下一轮。之后推进 a.pollInterval 即触发下一轮。
func subscribeTestAwaitIdle(t *testing.T, h *harness, sessionIDs ...string) {
	t.Helper()
	h.eventually("轮询记录基线并开始计时", func() bool {
		for _, id := range sessionIDs {
			if w, ok := subscribeTestWatch(h, id); !ok || !w.seen {
				return false
			}
		}
		return slices.Contains(h.manual.Pending(), h.a.pollInterval)
	})
}

// subscribeTestPollOnce 推进一个轮询间隔并等这一轮结束（轮询重新开始计时；推进之前到期的计时器已被移出，所以此时计时的是
// 新的一轮）。wantList 为 true 时还要求这一轮读取了 session/list。调用之前轮询必须空闲（subscribeTestAwaitIdle）。
func subscribeTestPollOnce(t *testing.T, h *harness, wantList bool) {
	t.Helper()
	before := h.log().Count(kiro.MethodSessionList)
	h.manual.Advance(h.a.pollInterval)
	h.eventually("这一轮轮询结束", func() bool {
		if wantList && h.log().Count(kiro.MethodSessionList) <= before {
			return false
		}
		return slices.Contains(h.manual.Pending(), h.a.pollInterval)
	})
}

// subscribeTestIsDirectory 匹配轮询推送的目录事件：带 session_hint 的 session.info（设计决定 D13）与 session.deleted。
func subscribeTestIsDirectory(e pluginbridge.PluginEvent) bool {
	_, hinted := e.Payload[payloadSessionHint]
	return e.Type == eventSessionDeleted || (e.Type == eventSessionInfo && hinted)
}

// subscribeTestDirectory 返回 events 中的目录事件。
func subscribeTestDirectory(events []pluginbridge.PluginEvent) []pluginbridge.PluginEvent {
	var out []pluginbridge.PluginEvent
	for _, e := range events {
		if subscribeTestIsDirectory(e) {
			out = append(out, e)
		}
	}
	return out
}

// subscribeTestHint 返回事件的 session_hint；没有时测试失败。
func subscribeTestHint(t *testing.T, ev pluginbridge.PluginEvent) map[string]any {
	t.Helper()
	hint, ok := ev.Payload[payloadSessionHint].(map[string]any)
	if !ok {
		t.Fatalf("%s 事件应带 session_hint：%v", ev.Type, ev.Payload)
	}
	return hint
}

// subscribeTestCheckHint 检查 session_hint 的标题、cwd、last_activity_at（与 Fake 记录的 RFC 3339 时间为同一时刻）与 change。
func subscribeTestCheckHint(t *testing.T, ev pluginbridge.PluginEvent, sessionID string, info fakeacp.SessionInfo, change string) {
	t.Helper()
	hint := subscribeTestHint(t, ev)
	if hint["native_session_id"] != sessionID || hint["title"] != info.Title || hint["cwd"] != info.Cwd {
		t.Errorf("session_hint 应为会话 %s 的完整记录（标题 %q、cwd %q），实际为 %v", sessionID, info.Title, info.Cwd, hint)
	}
	got, _ := hint["last_activity_at"].(string)
	gotAt, err1 := time.Parse(time.RFC3339Nano, got)
	wantAt, err2 := time.Parse(time.RFC3339Nano, info.UpdatedAt)
	if err1 != nil || err2 != nil || !gotAt.Equal(wantAt) {
		t.Errorf("session_hint.last_activity_at 应为会话的 updatedAt %s，实际为 %q", info.UpdatedAt, got)
	}
	if gotChange, _ := hint["change"].(string); gotChange != change {
		t.Errorf("session_hint.change 应为 %q，实际为 %q", change, gotChange)
	}
}

// subscribeTestPluginLoads 返回插件（other 以外的 Fake 实例）收到的 session/load 次数。
func subscribeTestPluginLoads(h *harness, other *subscribeTestOtherClient) int {
	n := 0
	for _, r := range h.log().Calls(kiro.MethodSessionLoad) {
		if other == nil || r.Proc != other.proc.Name() {
			n++
		}
	}
	return n
}

// 覆盖：需求 13.6、13.7、9.5（ManualClock 驱动的轮询：其他客户端修改标题、继续对话（只有 updatedAt 变化）或删除会话后，下一轮
// 轮询——变化后 30 秒内——推送带 session_hint 的 session.info（设计决定 D13：只刷新 Hub 的会话目录，不在 Panel 的对话中显示），
// 或 session_hint 取变化前完整记录、change 为 deleted 的 session.deleted；记录基线与没有变化时不推送，同一变化不重复推送；
// 全程没有插件的 session/load）
func TestSubscribePollDetectsChanges(t *testing.T) {
	const sess = "sess_subscribe-poll"
	cases := []struct {
		name string
		// change 以其他客户端修改会话，返回 session_hint 应反映的 Fake 会话记录：变化之后的记录，删除时为变化之前的记录。
		change     func(t *testing.T, h *harness, other *subscribeTestOtherClient, before fakeacp.SessionInfo) fakeacp.SessionInfo
		wantType   string
		wantStatus string
		summary    string
		hintChange string // session_hint.change
	}{
		{
			name: "标题变化",
			change: func(t *testing.T, h *harness, other *subscribeTestOtherClient, before fakeacp.SessionInfo) fakeacp.SessionInfo {
				other.rename(sess, "其他客户端改的标题")
				after, _ := h.world.Session(sess)
				if after.Title != "其他客户端改的标题" {
					t.Fatalf("前提：其他客户端应已改好标题，实际为 %q", after.Title)
				}
				return after
			},
			wantType: eventSessionInfo, wantStatus: statusIdle, summary: subscribeSummaryTitleChanged,
		},
		{
			name: "updatedAt 变化",
			change: func(t *testing.T, h *harness, other *subscribeTestOtherClient, before fakeacp.SessionInfo) fakeacp.SessionInfo {
				other.runTurn(sess, before.Cwd, "其他客户端继续对话")
				after, _ := h.world.Session(sess)
				if after.Title != before.Title || after.UpdatedAt == before.UpdatedAt {
					t.Fatalf("前提：其他客户端的 Turn 只应改变 updatedAt，实际为 %+v → %+v", before, after)
				}
				return after
			},
			wantType: eventSessionInfo, wantStatus: statusIdle, summary: subscribeSummaryUpdated,
		},
		{
			name: "会话消失",
			change: func(t *testing.T, h *harness, other *subscribeTestOtherClient, before fakeacp.SessionInfo) fakeacp.SessionInfo {
				other.remove(sess)
				if after, _ := h.world.Session(sess); !after.Deleted {
					t.Fatal("前提：其他客户端应已删除会话")
				}
				return before
			},
			wantType: eventSessionDeleted, wantStatus: statusCompleted, summary: subscribeSummaryDeleted, hintChange: hintChangeDeleted,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := harnessNew(t, harnessSessionScenario(sess), harnessManualClock())
			other := subscribeTestOther(t, h)
			sub := h.subscribe(h.native(sess))
			subscribeTestAwaitIdle(t, h, sess)
			if got := subscribeTestDirectory(subscribeTestFlush(t, h, sub, sess)); len(got) != 0 {
				t.Fatalf("记录基线时不应推送目录事件：%v", got)
			}
			subscribeTestPollOnce(t, h, true)
			if got := subscribeTestDirectory(subscribeTestFlush(t, h, sub, sess)); len(got) != 0 {
				t.Fatalf("会话没有变化时不应推送目录事件：%v", got)
			}

			before, _ := h.world.Session(sess)
			changedAt := h.manual.Now()
			want := tc.change(t, h, other, before)
			subscribeTestPollOnce(t, h, true)
			ev := sub.waitFor("轮询推送的 "+tc.wantType, subscribeTestIsDirectory)
			if ev.Type != tc.wantType || ev.Status != tc.wantStatus || ev.Summary != tc.summary {
				t.Errorf("应推送 status 为 %s、说明为 %q 的 %s，实际为 %s、%s、%q", tc.wantStatus, tc.summary, tc.wantType, ev.Type, ev.Status, ev.Summary)
			}
			subscribeTestCheckHint(t, ev, sess, want, tc.hintChange)
			subscribeTestCheckOwn(t, []pluginbridge.PluginEvent{ev}, sess, "")
			if native, _ := ev.Payload[payloadNativeSession].(map[string]any); native["cwd"] != before.Cwd {
				t.Errorf("native_session.cwd 应为会话的工作目录 %q，实际为 %v", before.Cwd, native["cwd"])
			}
			if d := ev.CreatedAt.Sub(changedAt); d < 0 || d > 30*time.Second {
				t.Errorf("变化后应在 30 秒内推送，实际在 %v 之后", d)
			}

			subscribeTestPollOnce(t, h, true)
			if got := subscribeTestDirectory(subscribeTestFlush(t, h, sub, sess)); len(got) != 1 {
				t.Errorf("同一变化只应推送一次，实际收到 %d 个目录事件", len(got))
			}
			if n := subscribeTestPluginLoads(h, other); n != 0 {
				t.Errorf("订阅与轮询不应加载会话，插件发了 %d 次 session/load", n)
			}
		})
	}
}

// 覆盖：需求 13.6（status 变化：插件进程的 session/list 显示 idle 之后 Kiro CLI 重启，新进程显示存储中的 failed，标题与
// updatedAt 都不变；下一轮轮询推送 session.info，设计决定 D13）
func TestSubscribePollStatusChange(t *testing.T) {
	const sess = "sess_subscribe-status"
	sc := harnessSessionScenario(sess)
	sc.Sessions[0].Status = "failed"
	h := harnessNew(t, sc, harnessManualClock())
	// 插件进程运行过 Turn 之后，它的 session/list 显示该进程观察到的 status（idle）。
	h.waitTurn(h.prompt(sess, "完成一个 Turn"))
	loads := h.log().Count(kiro.MethodSessionLoad)
	sub := h.subscribe(h.native(sess))
	subscribeTestAwaitIdle(t, h, sess)
	if w, _ := subscribeTestWatch(h, sess); w.last.Status != "idle" {
		t.Fatalf("前提：插件进程的 session/list 应显示 idle，实际为 %q", w.last.Status)
	}

	before, _ := h.world.Session(sess)
	h.crash()
	changedAt := h.manual.Now()
	subscribeTestPollOnce(t, h, true)
	ev := sub.waitFor("status 变化的 session.info", subscribeTestIsDirectory)
	if ev.Type != eventSessionInfo || ev.Status != statusIdle || ev.Summary != subscribeSummaryUpdated {
		t.Errorf("status 变化应推送 idle 的 session.info，实际为 %s、%s、%q", ev.Type, ev.Status, ev.Summary)
	}
	subscribeTestCheckHint(t, ev, sess, before, "")
	if w, _ := subscribeTestWatch(h, sess); w.last.Status != "failed" || w.last.Title != before.Title {
		t.Errorf("新进程的 session/list 应只有 status 变为 failed，实际记录为 %+v", w.last)
	}
	if d := ev.CreatedAt.Sub(changedAt); d > 30*time.Second {
		t.Errorf("变化后应在 30 秒内推送，实际在 %v 之后", d)
	}
	if n := h.log().Count(kiro.MethodSessionLoad); n != loads {
		t.Errorf("订阅与轮询不应加载会话，订阅之后多了 %d 次 session/load", n-loads)
	}
}

// 覆盖：需求 9.5、13.6（subscribe 立即返回，读取在后台进行：基线的 session/list 一直不响应时 Subscribe 照常返回；同一时刻至多
// 一次 session/list，读取以 28 秒为限（在注入的时钟上计时）；多个会话的订阅共用一次读取）
func TestSubscribePollShared(t *testing.T) {
	const sessA, sessB, sessC = "sess_subscribe-shared-a", "sess_subscribe-shared-b", "sess_subscribe-shared-c"
	sc := harnessSessionScenario(sessA, sessB, sessC)
	sc.Faults = []fakeacp.Fault{{Method: kiro.MethodSessionList, NoResponse: true, Times: 1}}
	h := harnessNew(t, sc, harnessManualClock())

	h.subscribe(h.native(sessA))
	h.waitLog("基线的 session/list", func(l *fakeacp.Log) bool { return l.Count(kiro.MethodSessionList) == 1 })
	if n := len(h.log().Responses(kiro.MethodSessionList)); n != 0 {
		t.Fatalf("前提：基线的 session/list 应没有响应，实际有 %d 个响应", n)
	}
	h.subscribe(h.native(sessB))
	h.subscribe(h.native(sessC))
	h.eventually("读取在注入的时钟上计时", func() bool {
		return slices.Contains(h.manual.Pending(), h.a.responseDeadline)
	})
	if n := h.log().Count(kiro.MethodSessionList); n != 1 {
		t.Errorf("读取进行中不应发起第二次 session/list，实际共 %d 次", n)
	}

	h.manual.Advance(h.a.responseDeadline)
	subscribeTestAwaitIdle(t, h, sessA, sessB, sessC)
	if n := h.log().Count(kiro.MethodSessionList); n != 2 {
		t.Errorf("第一次读取超时之后应只补读一次基线，三个会话共用，实际共 %d 次 session/list", n)
	}
	for range 2 {
		before := h.log().Count(kiro.MethodSessionList)
		subscribeTestPollOnce(t, h, true)
		if n := h.log().Count(kiro.MethodSessionList); n != before+1 {
			t.Errorf("每一轮应只读一次 session/list，三个会话共用，实际读了 %d 次", n-before)
		}
	}
	if n := subscribeTestPluginLoads(h, nil); n != 0 {
		t.Errorf("订阅与轮询不应加载会话，实际 %d 次 session/load", n)
	}
}

// 覆盖：需求 13.9（没有任何订阅时停止轮询：最后一个订阅结束后不再计时、推进时钟也不再读取 session/list；重新订阅后恢复）
func TestSubscribePollStopsWithoutSubscriptions(t *testing.T) {
	const sess = "sess_subscribe-stop"
	h := harnessNew(t, harnessSessionScenario(sess), harnessManualClock())
	first := h.subscribe(h.native(sess))
	second := h.subscribe(h.native(sess))
	subscribeTestAwaitIdle(t, h, sess)
	subscribeTestPollOnce(t, h, true)

	first.stop()
	first.waitClosed("退订后 channel 关闭")
	subscribeTestPollOnce(t, h, true) // 还有一个订阅：照常轮询

	second.stop()
	second.waitClosed("退订后 channel 关闭")
	h.eventually("没有订阅后停止计时", func() bool { return len(h.manual.Pending()) == 0 })
	if _, ok := subscribeTestWatch(h, sess); ok {
		t.Error("没有订阅后应移除该会话的轮询状态")
	}
	lists := h.log().Count(kiro.MethodSessionList)
	for range 3 {
		h.manual.Advance(h.a.pollInterval)
		time.Sleep(20 * time.Millisecond)
	}
	if n := h.log().Count(kiro.MethodSessionList); n != lists {
		t.Errorf("没有订阅时不应读取 session/list，实际多读了 %d 次", n-lists)
	}

	h.subscribe(h.native(sess))
	subscribeTestAwaitIdle(t, h, sess)
	if n := h.log().Count(kiro.MethodSessionList); n != lists+1 {
		t.Errorf("重新订阅后应立即读一次基线，实际多读了 %d 次", n-lists)
	}
	subscribeTestPollOnce(t, h, true)
}

// 覆盖：需求 13.6、13.10（插件发起的 Active_Turn 期间不为该会话读取与比较，事件由实时更新推送；Turn 的终态事件带 session_hint，
// 之后的轮询不再为这个 Turn 带来的 updatedAt 变化重复推送 session.info，其他客户端之后的改动照常推送）
func TestSubscribePollSkipsPluginTurn(t *testing.T) {
	const sess = "sess_subscribe-turn"
	sc := harnessSessionScenario(sess)
	sc.Prompt.Default = &fakeacp.TurnSpec{Steps: []fakeacp.Step{
		{Type: fakeacp.StepMessage, Text: "处理中。"},
		{Type: fakeacp.StepGate, Name: "gate"},
		{Type: fakeacp.StepMessage, Text: "完成。"},
	}}
	h := harnessNew(t, sc, harnessManualClock())
	sub := h.subscribe(h.native(sess))
	subscribeTestAwaitIdle(t, h, sess)

	turn := h.prompt(sess, "请处理")
	lists := h.log().Count(kiro.MethodSessionList)
	subscribeTestPollOnce(t, h, false)
	if n := h.log().Count(kiro.MethodSessionList); n != lists {
		t.Errorf("唯一被订阅的会话有插件发起的 Active_Turn 时不应读取 session/list，实际读了 %d 次", n-lists)
	}
	h.world.OpenGate("gate")
	h.waitTurn(turn)
	term := sub.waitFor("终态事件", subscribeTestIsTerminal)
	subscribeTestHint(t, term)

	subscribeTestPollOnce(t, h, true)
	if got := subscribeTestDirectory(subscribeTestFlush(t, h, sub, sess)); len(got) != 0 {
		t.Errorf("终态事件已带 session_hint，轮询不应再为插件自己的 Turn 推送目录事件：%v", got)
	}

	other := subscribeTestOther(t, h)
	other.rename(sess, "Turn 之后改的标题")
	subscribeTestPollOnce(t, h, true)
	ev := sub.waitFor("标题变化的 session.info", subscribeTestIsDirectory)
	after, _ := h.world.Session(sess)
	subscribeTestCheckHint(t, ev, sess, after, "")
}

// 覆盖：需求 13.6、13.1（设计决定 D14：轮询事件在推送之前、不持锁时构造）。构造之后、推送之前插件在该会话上发起了新的 Turn，
// run.started 先推送：按空闲状态构造的 session.info 不再推送，不会排在 run.started 之后，按推送顺序合并到模拟的 Hub 缓存之后
// 详情在 Turn 期间保持运行中（Panel 显示“停止生成”）。构造期间推送了其他事件时同样放弃，轮询状态恢复到这次比较之前，下一轮
// 照常推送这处变化。测试在自己的 goroutine 中依次调用 subscribePollChanges、subscribeBuild 与 subscribeDeliver（轮询
// goroutine 在 ManualClock 上计时，不会同时进行另一轮），在构造与推送之间注入事件，结果不依赖时序。
func TestSubscribePollDropsStaleRefresh(t *testing.T) {
	const sess, gate, title = "sess_subscribe-stale", "subscribe-stale-gate", "其他客户端改的标题"
	// build 让其他客户端修改标题，在测试的 goroutine 中完成一轮读取与比较，构造这一轮的轮询事件但不推送。
	build := func(t *testing.T, sc *fakeacp.Scenario) (*harness, *harnessCollector[pluginbridge.PluginEvent], subscribeChange, pluginbridge.PluginEvent, uint64) {
		t.Helper()
		h := harnessNew(t, sc, harnessManualClock())
		other := subscribeTestOther(t, h)
		sub := h.subscribe(h.native(sess))
		subscribeTestAwaitIdle(t, h, sess)
		other.rename(sess, title)
		changes := h.a.subscribePollChanges(h.ctx)
		if len(changes) != 1 || changes[0].sessionID != sess || !changes[0].retitled {
			t.Fatalf("前提：这一轮应只发现会话 %s 的标题变化，实际发现 %d 处", sess, len(changes))
		}
		ev, mark, ok := h.a.subscribeBuild(changes[0])
		if !ok || ev.Type != eventSessionInfo || detailTestEventDetail(t, ev)["status"] != statusIdle {
			t.Fatalf("前提：应按空闲状态构造 session.info，实际为 %v、%s、%#v", ok, ev.Type, ev.Payload[payloadDetailSnapshot])
		}
		return h, sub, changes[0], ev, mark
	}
	isStale := func(stale pluginbridge.PluginEvent) func(pluginbridge.PluginEvent) bool {
		return func(e pluginbridge.PluginEvent) bool { return e.ID == stale.ID }
	}

	t.Run("新 Turn 的 run.started", func(t *testing.T) {
		sc := harnessSessionScenario(sess)
		sc.Prompt.Default = &fakeacp.TurnSpec{Steps: []fakeacp.Step{
			{Type: fakeacp.StepMessage, Text: "处理中。"},
			{Type: fakeacp.StepGate, Name: gate},
			{Type: fakeacp.StepMessage, Text: "完成。"},
		}}
		h, sub, c, stale, mark := build(t, sc)

		turn := h.prompt(sess, "请处理")
		sub.waitFor("新 Turn 的 run.started", func(e pluginbridge.PluginEvent) bool { return e.Type == eventRunStarted })
		h.a.subscribeDeliver(c, stale, mark)

		events := subscribeTestFlush(t, h, sub, sess)
		if slices.ContainsFunc(events, isStale(stale)) {
			t.Errorf("构造之后推送了 run.started，按空闲状态构造的轮询事件不应再推送：%s", subscribeCoalesceTestTypes(events))
		}
		store := detailTestHubStore{}
		for _, e := range events {
			if snap, ok := e.Payload[payloadDetailSnapshot].(map[string]any); ok {
				store.apply(t, detailTestPrismConversationID, snap)
			}
		}
		cached, _ := store.get(t, detailTestPrismConversationID)
		if run := detailTestMap(cached["run"]); run["status"] != statusRunning || cached["primary_action"] != detailPrimaryInterrupt {
			t.Errorf("Turn 进行中 Hub 缓存的详情应为运行中、主操作为中断，实际为 %#v、%#v", run, cached["primary_action"])
		}

		h.world.OpenGate(gate)
		h.waitTurn(turn)
		term := sub.waitFor("终态事件", subscribeTestIsTerminal)
		if hint := subscribeTestHint(t, term); hint["title"] != title {
			t.Errorf("终态事件的 session_hint 应带这一轮读到的新标题 %q，实际为 %#v", title, hint["title"])
		}
	})

	t.Run("其他事件", func(t *testing.T) {
		h, sub, c, stale, mark := build(t, harnessSessionScenario(sess))

		subscribeTestFlush(t, h, sub, sess) // 构造与推送之间，该会话推送了另一个事件
		h.a.subscribeDeliver(c, stale, mark)
		events := subscribeTestFlush(t, h, sub, sess)
		if slices.ContainsFunc(events, isStale(stale)) || len(subscribeTestDirectory(events)) != 0 {
			t.Fatalf("构造期间推送了其他事件，这条轮询事件不应推送：%s", subscribeCoalesceTestTypes(events))
		}
		if w, _ := subscribeTestWatch(h, sess); w.last.Title == title || w.last.Title != c.prev.last.Title {
			t.Errorf("放弃推送之后轮询状态应恢复到这次比较之前（上次看到的标题 %q），实际为 %q", c.prev.last.Title, w.last.Title)
		}

		subscribeTestPollOnce(t, h, true)
		ev := sub.waitFor("下一轮的 session.info", subscribeTestIsDirectory)
		after, _ := h.world.Session(sess)
		subscribeTestCheckHint(t, ev, sess, after, "")
		if ev.Type != eventSessionInfo || ev.Summary != subscribeSummaryTitleChanged || detailTestEventDetail(t, ev)["title"] != title {
			t.Errorf("下一轮应推送带新标题的 session.info，实际为 %s、%q、%#v", ev.Type, ev.Summary, ev.Payload[payloadDetailSnapshot])
		}
		if n := len(subscribeTestDirectory(subscribeTestFlush(t, h, sub, sess))); n != 1 {
			t.Errorf("这处变化应恰好推送一次，实际收到 %d 个目录事件", n)
		}
	})
}

// 覆盖：需求 13.6（比较规则：标题、updatedAt 与 status 任一变化即为变化，同一时刻的不同时区表示不算变化，其他字段不参与比较）
func TestSubscribeChanged(t *testing.T) {
	at := time.Date(2026, 11, 29, 13, 17, 54, 100_000_000, time.UTC)
	base := kiro.SessionSummary{SessionID: "sess_x", Cwd: "/workspace/x", Title: "标题", UpdatedAt: at, AgentMode: "vibe", Source: "local", Status: "idle"}
	cases := []struct {
		name string
		edit func(*kiro.SessionSummary)
		want bool
	}{
		{"没有变化", func(*kiro.SessionSummary) {}, false},
		{"标题", func(s *kiro.SessionSummary) { s.Title = "新标题" }, true},
		{"updatedAt", func(s *kiro.SessionSummary) { s.UpdatedAt = at.Add(time.Millisecond) }, true},
		{"status", func(s *kiro.SessionSummary) { s.Status = "failed" }, true},
		{"同一时刻的其他时区", func(s *kiro.SessionSummary) { s.UpdatedAt = at.In(time.FixedZone("UTC+8", 8*3600)) }, false},
		{"其他字段", func(s *kiro.SessionSummary) {
			s.AgentMode, s.Source, s.ExecutionTarget = "spec", "remote", "cloud-sandbox"
		}, false},
	}
	for _, tc := range cases {
		cur := base
		tc.edit(&cur)
		if got := subscribeChanged(base, cur); got != tc.want {
			t.Errorf("%s：subscribeChanged 应为 %v，实际为 %v", tc.name, tc.want, got)
		}
	}
}
